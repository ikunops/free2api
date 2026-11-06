package server

// 目录快照 / 并发读取：把「按需串行拉 6 家上游」从请求路径上拿掉。
//
// 现场（2026-11-06 实测，本机）：
//   - /admin/output 冷缓存 9.14s，热缓存 3ms；
//   - /v1/models    冷缓存 9.55s，热缓存 2ms。
// 根因不是缓存慢，而是这两个端点把**每一次**目录拉取都串行放在请求路径上：
// availableOutputModels 依次调 workbuddy / zcode / opencode / kilo / qoder，
// global 再单独探测一轮；任何一家超时（TLS 抖动、401 重试、models.dev 的 5s 有界
// 等待）都累加到最后一个字节上。用户看到的就是「输出 API 页一直停在正在读取输出配置…」。
//
// 这里提供两个口径，都不改目录语义（谁能列、谁能调完全不变）：
//   - live=true ：并发拉一轮（单飞：并发的读者共用同一轮，不重复打上游），
//                 返回值与原来的串行版一致，只是墙钟从「求和」变「取最大」；
//   - live=false：只读缓存，零上游调用；缓存全空时后台补一轮（前端重画接住）。
//
// 「过期的旧名单」继续照用：各 fetch 本来就有「失败保留旧名单」的承诺
// （见 catalog_fallback_test.go），多活一轮不引入新风险，却把等待从用户身上挪走。

import (
	"sync"

	"free2api/internal/auth"
	"free2api/internal/upstream"
)

// catalogSet 一次读到的一整套目录。
type catalogSet struct {
	workbuddy  []upstream.ModelInfo
	zcode      []upstream.ModelInfo
	opencode   []upstream.ModelInfo
	kilo       []upstream.ModelInfo
	qoder      []upstream.ModelInfo
	globalIDs  []string
	globalAcct *auth.Auth
	// live 这份快照来自实时读取（true）还是纯缓存（false）。调用方据此决定
	// 「缺一项时能不能当场补」——纯缓存路径绝不允许偷偷打上游。
	live bool
}

// 只读快照：不看 TTL，缓存里有就给（旧名单比空白有用），冷启动则是 nil。
//
// 与 handler.go 里的 zcodeCatalogSnapshot 等严格 TTL 版本**刻意分开**：那些是选号
// 热路径的「Free 字段是否可信」判据，过期就该当未知；这里是展示用的「上一份目录」，
// 让面板在目录过期时继续有东西可看，而不是空一片。
func peekWorkbuddyCatalog() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	return dynamicModelsCache.ids
}

func peekZCodeCatalog() []upstream.ModelInfo {
	zcodeCatalogCache.RLock()
	defer zcodeCatalogCache.RUnlock()
	return zcodeCatalogCache.infos
}

func peekOpenCodeCatalog() []upstream.ModelInfo {
	opencodeCatalogCache.RLock()
	defer opencodeCatalogCache.RUnlock()
	return opencodeCatalogCache.infos
}

func peekKiloCatalog() []upstream.ModelInfo {
	kiloCatalogCache.RLock()
	defer kiloCatalogCache.RUnlock()
	return kiloCatalogCache.infos
}

func peekQoderCatalog() []upstream.ModelInfo {
	qoderCatalogCache.RLock()
	defer qoderCatalogCache.RUnlock()
	return qoderCatalogCache.infos
}

// hasAnyCatalog 是否已至少有一家目录有内容（判断「要不要后台补一轮」）。
func (h *Handler) hasAnyCatalog() bool {
	if len(peekWorkbuddyCatalog()) > 0 || len(peekZCodeCatalog()) > 0 ||
		len(peekOpenCodeCatalog()) > 0 || len(peekKiloCatalog()) > 0 ||
		len(peekQoderCatalog()) > 0 {
		return true
	}
	if h.cfg.Upstream != nil && h.cfg.GlobalEnabled &&
		len(h.cfg.Upstream.GlobalModelNamesSnapshot()) > 0 {
		return true
	}
	return false
}

// catalogSource 一家来源的「补缓存」动作。
type catalogSource struct {
	producer string
	fetch    func()
}

// catalogSourcesFor 当前 Handler 上「该拉哪几家目录」的唯一口径。
//
// 与 modelList / availableOutputModels 的 producerAllowed 判据一致：某个口只服务
// zcode 时，不该替它白拉 workbuddy 的目录（多出口下每个口都会各调一次）。
// global 是 workbuddy 的另一个域，跟着 workbuddy 开关走（见 modelList 同名注释）。
func (h *Handler) catalogSourcesFor() []catalogSource {
	if h.cfg.Pool == nil || h.cfg.Upstream == nil {
		return nil
	}
	out := make([]catalogSource, 0, 6)
	if h.producerAllowed("workbuddy") {
		out = append(out, catalogSource{"workbuddy", func() { h.fetchDynamicModels() }})
		if h.cfg.GlobalEnabled {
			out = append(out, catalogSource{"global", func() { h.fetchGlobalModels() }})
		}
	}
	if h.producerAllowed(upstream.ProducerZCode) {
		out = append(out, catalogSource{upstream.ProducerZCode, func() { h.fetchZCodeCatalog() }})
	}
	if h.producerAllowed(upstream.ProducerOpenCode) {
		out = append(out, catalogSource{upstream.ProducerOpenCode, func() { h.fetchOpenCodeCatalog() }})
	}
	if h.producerAllowed(upstream.ProducerKilo) {
		out = append(out, catalogSource{upstream.ProducerKilo, func() { h.fetchKiloCatalog() }})
	}
	if h.producerAllowed(upstream.ProducerQoder) {
		out = append(out, catalogSource{upstream.ProducerQoder, func() { h.fetchQoderCatalog() }})
	}
	return out
}

// catalogRound 一轮目录拉取的单飞状态。
//
// 一次页面加载会并发打好几个读端点（/status、/admin/output、/v1/models、/admin/codex…），
// 没有单飞它们会各自起一轮外网探测：冷启动瞬间把上游打出一串 429，而且各自等各自那份
// 超时。这里让后来者直接加入同一轮，既省请求也不放大延迟。
var catalogRound struct {
	mu      sync.Mutex
	running bool
	done    chan struct{}
}

// ensureCatalogs 保证各来源目录已拉过一轮：没人拉就自己拉（并发），有人在拉就等它。
//
// 等待上限就是各 fetch 自己的超时语义（与「自己拉」完全一样），不会无限挂住。
func (h *Handler) ensureCatalogs() {
	catalogRound.mu.Lock()
	if catalogRound.running {
		ch := catalogRound.done
		catalogRound.mu.Unlock()
		<-ch
		return
	}
	sources := h.catalogSourcesFor()
	if len(sources) == 0 {
		catalogRound.mu.Unlock()
		return
	}
	catalogRound.running = true
	ch := make(chan struct{})
	catalogRound.done = ch
	catalogRound.mu.Unlock()

	// 各来源互不依赖（不同上游、不同缓存），串行纯粹是历史写法。
	var wg sync.WaitGroup
	for _, s := range sources {
		wg.Add(1)
		go func(fn func()) {
			defer wg.Done()
			fn()
		}(s.fetch)
	}
	wg.Wait()

	catalogRound.mu.Lock()
	catalogRound.running = false
	catalogRound.done = nil
	catalogRound.mu.Unlock()
	close(ch)
}

// warmCatalogAsync 后台补一轮目录，立刻返回（冷启动首屏用，绝不让用户干等）。
func (h *Handler) warmCatalogAsync() {
	go h.ensureCatalogs()
}

// readCatalogs 读一整套目录。
//
// live=true ：先 ensureCatalogs（单飞并发拉一轮），再逐家取——此时全是缓存命中，
//             所以返回内容与原串行版逐字段一致，只是冷启动耗时从「求和」变「取最大」。
// live=false：只读缓存，绝不发网络请求；一家都没有时顺手起一轮后台预热。
//
// 未接入（producerAllowed=false）的来源一律留空，与 modelList / availableOutputModels
// 的过滤同口径。
func (h *Handler) readCatalogs(live bool) catalogSet {
	set := catalogSet{live: live}
	if h.cfg.Pool == nil || h.cfg.Upstream == nil {
		return set
	}
	wantWB := h.producerAllowed("workbuddy")
	wantGlobal := wantWB && h.cfg.GlobalEnabled
	wantZCode := h.producerAllowed(upstream.ProducerZCode)
	wantOpenCode := h.producerAllowed(upstream.ProducerOpenCode)
	wantKilo := h.producerAllowed(upstream.ProducerKilo)
	wantQoder := h.producerAllowed(upstream.ProducerQoder)
	if !wantWB && !wantZCode && !wantOpenCode && !wantKilo && !wantQoder {
		return set
	}

	if !live {
		if wantWB {
			set.workbuddy = peekWorkbuddyCatalog()
		}
		if wantZCode {
			set.zcode = peekZCodeCatalog()
		}
		if wantOpenCode {
			set.opencode = peekOpenCodeCatalog()
		}
		if wantKilo {
			set.kilo = peekKiloCatalog()
		}
		if wantQoder {
			set.qoder = peekQoderCatalog()
		}
		if wantGlobal {
			set.globalIDs = h.cfg.Upstream.GlobalModelNamesSnapshot()
		}
		if !h.hasAnyCatalog() {
			// 全空 = 冷启动 / 刚重启：先按空清单出，后台补一轮，前端重画接住。
			h.warmCatalogAsync()
		}
		return set
	}

	h.ensureCatalogs()
	if wantWB {
		set.workbuddy = h.fetchDynamicModels()
	}
	if wantGlobal {
		set.globalIDs, set.globalAcct = h.fetchGlobalModels()
	}
	if wantZCode {
		set.zcode = h.fetchZCodeCatalog()
	}
	if wantOpenCode {
		set.opencode = h.fetchOpenCodeCatalog()
	}
	if wantKilo {
		set.kilo = h.fetchKiloCatalog()
	}
	if wantQoder {
		set.qoder = h.fetchQoderCatalog()
	}
	return set
}
