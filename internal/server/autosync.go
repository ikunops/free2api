package server

// 本地登录态自动同步（autosync）：被动监听各客户端的本地登录数据，发现更新的凭证
// 就自动写进 auths/，由既有的 auths 目录监听（pool/watch.go）热加载。
//
// 为什么需要它：CLI 授权流（/admin/login/start → 浏览器 → 回调）在实际使用中很脆——
// 登录页的回调经常没把 state 标记完成（上游一直返回 11217 "login ing..."），或者网关
// 在登录途中重启导致内存里的会话消失。而用户在各客户端里正常登录时，凭证本来就会落到
// 本地磁盘上，直接读它比走授权流可靠得多（wb-switch 就是这么做的）。
//
// 各来源（config autosync.sources，默认全开）：
//   - workbuddy-desktop：%APPDATA% 下 WebView 的 local_storage 快照，DPAPI + AES-GCM 信封
//     （internal/source/workbuddy_desktop.go 已有完整解密实现）
//   - wb-switch：~/.wb-switch/accounts.json 账本（明文）
//   - zcode-app：ZCode 应用登录态（internal/source/zcode_app.go）
//   - qoder-app：Qoder 应用登录态（internal/source/qoder.go）
//
// 写回策略（用户选定）：令牌更新就覆盖，但**覆盖前先验证新令牌能用**——否则一个已失效的
// 本地令牌会把池里正在用的好令牌换掉（2026-12-07 027wuhan_do 就差点这样：wb-switch 里
// 的旧令牌一直 401，而网关里的还能用）。
//
// 失败处理：某来源连续 failLimit 次读失败（文件被占用 / 格式变化）就暂停该来源，避免
// 每轮都刷日志；人工触发或进程重启后重新计数。

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"free2api/internal/auth"
	"free2api/internal/source"
	"free2api/internal/upstream"
)

const (
	// autosyncInterval 默认轮询周期（用户选定 30s）：登录后最多半分钟生效。
	// 读本地文件开销很小，但每个来源都要做一次解密，30s 是延迟与开销的折中。
	autosyncInterval = 30 * time.Second
	// autosyncFailLimit 单个来源连续读失败多少次后暂停（用户选定 3）。
	autosyncFailLimit = 3
)

// autosyncSource 一个可同步的来源。
type autosyncSource struct {
	kind string
	// read 读出该来源当前所有账号；无账号返回空切片（不是错误）。
	read func() ([]autosyncAccount, error)
}

// autosyncAccount 一个待同步的账号（明文令牌，仅进程内流转，不序列化）。
type autosyncAccount struct {
	UID          string
	Nickname     string
	Domain       string
	Realm        string
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64 // Unix 秒
	Producer     string
	// UpstreamBase 非空时写入凭据文件（OpenCode Zen 必须写 zen 端点；为空按账号自带默认）。
	UpstreamBase string
	// Extra 该来源特有的附加字段（如 zcode 的 device_token / jwt），原样并入凭证文件。
	Extra map[string]string
	// NeedsRelogin wb-switch 账本已判定该号登录失效（refresh_token 被上游吊销，
	// needs_relogin=true）：不要拿它去探测/覆盖池里凭证，也不要把它当可用来源。
	// 但账号仍算「账本管辖」（owner=external）—— 网关也别拿已吊销的 rt 去刷。
	NeedsRelogin bool
} // wb-switch 账本只作为只读来源，不写回。

// autosyncState 单个来源的运行态（失败计数 / 是否暂停 / 最近一次成功）。
type autosyncState struct {
	fails     int
	paused    bool
	lastOK    time.Time
	lastCount int
}

// autosyncRunner 自动同步器。由 gateway 在 handler 建好后启动。
type autosyncRunner struct {
	h        *Handler
	interval time.Duration
	sources  []autosyncSource

	mu     sync.Mutex
	states map[string]*autosyncState
	stop   chan struct{}
	once   sync.Once
	// stats 供 /admin/autosync 回显（累计写入/跳过数）。
	written int
	skipped int
}

// newAutosyncRunner 构造同步器。interval<=0 用默认 30s。
func newAutosyncRunner(h *Handler, interval time.Duration) *autosyncRunner {
	if interval <= 0 {
		interval = autosyncInterval
	}
	return &autosyncRunner{
		h:        h,
		interval: interval,
		states:   map[string]*autosyncState{},
		stop:     make(chan struct{}),
	}
}

// Start 启动后台轮询。首次立即跑一轮（登录后重启网关能马上同步到）。
func (r *autosyncRunner) Start() {
	r.sources = r.buildSources()
	if len(r.sources) == 0 {
		log.Printf("[autosync] 没有可用的来源，跳过自动同步")
		return
	}
	kinds := make([]string, 0, len(r.sources))
	for _, s := range r.sources {
		kinds = append(kinds, s.kind)
	}
	log.Printf("[autosync] 本地登录态自动同步已启用（每 %s，来源：%s）", r.interval, strings.Join(kinds, " / "))
	go func() {
		r.runOnce()
		t := time.NewTicker(r.interval)
		defer t.Stop()
		for {
			select {
			case <-r.stop:
				return
			case <-t.C:
				r.runOnce()
			}
		}
	}()
}

// Close 停止轮询（幂等）。
func (r *autosyncRunner) Close() {
	r.once.Do(func() { close(r.stop) })
}

// buildSources 按配置与可用性构造来源列表。任一来源初始化失败只跳过它自己。
func (r *autosyncRunner) buildSources() []autosyncSource {
	var out []autosyncSource

	// workbuddy-desktop：直读客户端自己的 .info 快照（不依赖 wb-switch 是否在跑）。
	// 路径**自动发现**：扫所有可能的安装形态（CN/国际版桌面端、IDE 扩展、userData），
	// 合并结果并按 uid 取最新快照——写死单个路径会漏掉另一种形态的客户端。
	// 配置 WbDeskAuthDir 非空时只扫该目录（显式覆盖，测试与特殊部署用）。
	deskDir := r.h.wbDeskAuthDir()
	out = append(out, autosyncSource{kind: "workbuddy-desktop", read: func() ([]autosyncAccount, error) {
		res, err := source.ListWorkBuddyDesktopAll(deskDir)
		if err != nil {
			return nil, err
		}
		accs := make([]autosyncAccount, 0, len(res.Accounts))
		for _, a := range res.Accounts {
			if strings.TrimSpace(a.UID) == "" || strings.TrimSpace(a.AccessToken) == "" {
				continue
			}
			accs = append(accs, autosyncAccount{
				UID: a.UID, Nickname: a.Nickname, Domain: a.Domain, Realm: a.Realm,
				AccessToken: a.AccessToken, RefreshToken: a.RefreshToken,
				ExpiresAt: a.ExpiresAt, Producer: "workbuddy",
			})
		}
		return accs, nil
	}})

	// wb-switch：账本 JSON 是明文，直接读（parseCandidates 不回传令牌，故不用它）。
	// 账本不存在 / 久未更新（wb-switch 已不用）都按「空来源」处理：不报错、不刷 WARN、
	// 不拿陈旧令牌覆盖池里被网关刷新过的凭证——有没有 wb-switch 都要能正常跑。
	ledger := r.h.wbLedgerPath()
	out = append(out, autosyncSource{kind: "wb-switch", read: func() ([]autosyncAccount, error) {
		accs, mod, err := readWBSwitchLedger(ledger)
		if err != nil {
			return nil, err
		}
		if mod.IsZero() || r.h.wbLedgerStale(mod) {
			// 账本缺失/陈旧（本机没在用 wb-switch）：只撤掉我们之前按账本打的失效标记，
			// 不动其他来源（401 体检/请求失败）写的失效状态。
			r.h.syncWBSwitchReloginMarks(nil, false)
			return nil, nil
		}
		// 不再回写 wb-switch 账本：两边登录态彻底分开，账本只读借用。
		// 把账本自己的 needs_relogin 同步成号池的 credential_invalid：这些号上游
		// 已不认，必须退出选号并在管理页显示「登录已失效」，和 wb-switch 对齐。
		r.h.syncWBSwitchReloginMarks(accs, true)
		return accs, nil
	}})

	// zcode-app：应用登录态（静态 key 形态）。
	out = append(out, autosyncSource{kind: "zcode-app", read: func() ([]autosyncAccount, error) {
		return readZCodeApp(r.h.zcodeAppDir())
	}})

	// qoder-app：Qoder 应用登录态。
	out = append(out, autosyncSource{kind: "qoder-app", read: func() ([]autosyncAccount, error) {
		return readQoderApp(source.QoderAppDir())
	}})

	// opencode：OpenCode CLI/TUI auth.json 当前的 Zen key + 多 key 文件（一行一把）。
	// 每把 key 独立 uid，新 key 追加成新号，旧 key 保留各自额度；没有 OpenCode 时返回空。
	openAuth := r.h.openCodeAuthPath()
	openKeys := r.h.openCodeKeysPath()
	out = append(out, autosyncSource{kind: "opencode", read: func() ([]autosyncAccount, error) {
		keys, err := source.ListOpenCodeKeyAccounts(openAuth, openKeys, r.h.cfg.AuthDir)
		if err != nil {
			return nil, err
		}
		accs := make([]autosyncAccount, 0, len(keys))
		for _, k := range keys {
			accs = append(accs, autosyncAccount{
				UID: k.UID, Nickname: k.Nickname, Domain: source.OpenCodeZenBase, Realm: "cn",
				AccessToken: k.Key, Producer: source.ProducerOpenCode, UpstreamBase: source.OpenCodeZenBase,
			})
		}
		return accs, nil
	}})

	return out
}

// runOnce 跑一轮：逐来源读取 → 与池比对 → 验证 → 写入。
func (r *autosyncRunner) runOnce() {
	for _, src := range r.sources {
		r.mu.Lock()
		st := r.states[src.kind]
		if st == nil {
			st = &autosyncState{}
			r.states[src.kind] = st
		}
		paused := st.paused
		r.mu.Unlock()
		if paused {
			continue
		}

		accs, err := src.read()
		if err != nil {
			r.noteFail(src.kind, err)
			continue
		}
		r.noteOK(src.kind, len(accs))
		for _, a := range accs {
			r.syncOne(src.kind, a)
		}
	}
}

// noteFail 记一次来源读失败；连续达阈值就暂停该来源。
func (r *autosyncRunner) noteFail(kind string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.states[kind]
	if st == nil {
		st = &autosyncState{}
		r.states[kind] = st
	}
	st.fails++
	if st.fails >= autosyncFailLimit && !st.paused {
		st.paused = true
		log.Printf("WARN: [autosync] %s 连续 %d 次读取失败，已暂停该来源（重启或人工触发后重试）：%v",
			kind, st.fails, err)
		return
	}
	if st.fails == 1 {
		log.Printf("WARN: [autosync] %s 读取失败（第 %d 次，连续 %d 次后暂停）：%v",
			kind, st.fails, autosyncFailLimit, err)
	}
}

// noteOK 记一次成功；清零失败计数并解除暂停。
func (r *autosyncRunner) noteOK(kind string, count int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.states[kind]
	if st == nil {
		st = &autosyncState{}
		r.states[kind] = st
	}
	if st.paused {
		log.Printf("[autosync] %s 已恢复（读到 %d 个账号）", kind, count)
	}
	st.fails = 0
	st.paused = false
	st.lastOK = time.Now()
	st.lastCount = count
}

// syncOne 同步单个账号：判断是否需要覆盖，验证后写入。
func (r *autosyncRunner) syncOne(kind string, a autosyncAccount) {
	if a.UID == "" || a.AccessToken == "" {
		return
	}
	// F2A 自己登录的号优先：即使 wb-switch 账本里也有同一个 UID，也绝不拿账本的
	// 副本覆盖 F2A 自己的登录态；两边各自独立登录、各自刷新。
	if kind == "wb-switch" {
		if cur := r.h.cfg.Pool.AuthByUID(a.UID); cur != nil && cur.CredentialOwner() == "f2a" {
			r.mu.Lock()
			r.skipped++
			r.mu.Unlock()
			return
		}
	}
	// 来源自己都标了「登录已失效」（wb-switch needs_relogin=true）：不要探测也不要
	// 覆盖——探测只会再吃一次 12153/401，拿它覆盖还会把池里还能用的凭证换掉。
	if a.NeedsRelogin {
		r.mu.Lock()
		r.skipped++
		r.mu.Unlock()
		return
	}
	// 已被上游 11140 风控标记的账号：**连探测都不做**。
	//
	// 为什么：探测本身就是一次真实 chat 请求。对已被标记的账号，每次探测都再吃一次
	// 11140——等于每 30 秒往风控计数器上浇一次油，可能让标记一直不解除。2026-12-08
	// 实测：某账号被标记后，autosync 每轮探测都触发 11140，日志 30 秒一条，账号反复
	// 从 disabled 变回 disabled（手动 revive 也撑不过一轮）。
	// 这类账号要等人工重新登录（换掉被标记的令牌）或上游自然解除，不归自动同步管。
	if st, ok := r.h.cfg.Pool.Status(a.UID); ok && st.Disabled &&
		strings.Contains(strings.ToLower(st.DisabledReason), "11140") {
		r.mu.Lock()
		r.skipped++
		r.mu.Unlock()
		return
	}
	// 池里该账号的现状（含 auths 文件里的令牌，用于比较是否真的更新了）。
	cur := r.h.cfg.Pool.AuthByUID(a.UID)
	if cur != nil {
		curTok := cur.AccessTokenValue()
		if curTok == a.AccessToken {
			// wb-switch 来源：老凭证文件可能没有 credential_owner 标记。令牌与账本
			// 一致说明它就是账本同步来的借用凭证，补写标记为只读借用，避免被当成
			// F2A 自有号去刷新。
			if kind == "wb-switch" && cur.CredentialOwner() != "wb-switch" {
				if err := r.writeAuthFile(kind, a); err != nil {
					log.Printf("WARN: [autosync] 标记 wb-switch 借用凭证失败 %s：%v", labelOf(a), err)
				}
			}
			return // 令牌一致，无需动作
		}
		// 令牌不同：只有当本地令牌的过期时间严格更晚时才考虑覆盖。
		// 相等或更早说明池里的是更新的（可能是网关自己 refresh 过），不覆盖。
		if a.ExpiresAt <= cur.ExpiresAtValue() {
			r.mu.Lock()
			r.skipped++
			r.mu.Unlock()
			return
		}
		// 池里这个账号最近真实成功过 → 说明当前凭证是好的，不覆盖。
		//
		// 为什么需要这条：上游的账号级风控（11140「账号存在异常行为」）是**按令牌**
		// 判的——同一账号的两把令牌可能一把被标记、一把正常（2026-12-07 实测
		// 某账号：desktop 快照的令牌打 chat 回 11140，而 wb-switch 那把正常）。
		// 而 billing / activity 这类接口两把都过，靠「验证令牌可用」根本分不出来，
		// 探测用哪个模型也可能刚好避开风控触发条件。最可靠的信号是：池里当前这把
		// 令牌**刚刚真实服务成功过**——那就没有任何理由拿别的去替换它。
		//
		// 例外：wb-switch 账本（kind=wb-switch）是 owner=external 账号的**权威凭证库**——
		// wb-switch 刚换过新令牌，池里那把旧的哪怕刚刚成功过也该尽快跟上（否则等到旧
		// 令牌过期才换，中间窗口里全部 401/冷却）。所以 wb-switch 来源绕过这条 24h 守卫，
		// 仍然要过下面的 verify（失效/被风控的令牌照样被拦下）。
		if kind != "wb-switch" {
			if st, ok := r.h.cfg.Pool.Status(a.UID); ok &&
				!st.LastSuccessTime.IsZero() && time.Since(st.LastSuccessTime) < 24*time.Hour {
				r.mu.Lock()
				r.skipped++
				r.mu.Unlock()
				log.Printf("[autosync] %s 最近 %s 成功过（池里凭证正常），不覆盖",
					labelOf(a), time.Since(st.LastSuccessTime).Truncate(time.Minute))
				return
			}
		}
	}

	// 覆盖前验证：新令牌必须能过上游（避免用失效令牌换掉能用的）。
	if !r.verify(kind, a) {
		r.mu.Lock()
		r.skipped++
		r.mu.Unlock()
		log.Printf("[autosync] %s 的 %s 令牌验证未通过（上游拒绝），跳过覆盖", kind, labelOf(a))
		return
	}

	if err := r.writeAuthFile(kind, a); err != nil {
		log.Printf("WARN: [autosync] 写入 %s 失败：%v", labelOf(a), err)
		return
	}
	r.mu.Lock()
	r.written++
	r.mu.Unlock()
	exp := "长期 key"
	if a.ExpiresAt > 0 {
		exp = time.Unix(a.ExpiresAt, 0).Format("2006-01-02")
	}
	log.Printf("[autosync] 已同步 %s 的登录态（来源 %s，过期 %s）",
		labelOf(a), kind, exp)
}

// verify 用新令牌确认它真的可用：先 billing（便宜），再**真实聊天探测**（决定性）。
//
// 为什么必须验聊天：2026-12-07 实测 027wuhan_do 的 desktop 快照令牌能过 billing
// （UserResource 200），但打 /v2/chat/completions 返回 403 code 11140「账号存在
// 异常行为」——只看 billing 会把这种「能查余额但不能聊天」的令牌判成可用，覆盖掉
// 池里真正能用的那把。这正是「更新就覆盖」策略下最危险的误判。
//
// 聊天探测用极小请求（max_tokens=1）且只关心「是否被上游拒绝」：能拿到任何 SSE
// 帧或 2xx 即视为通过；401/403/11140 这类鉴权/风控拒绝才判失败。
func (r *autosyncRunner) verify(kind string, a autosyncAccount) bool {
	if a.Producer != "workbuddy" {
		return true // 其它来源的验证另走各家的接口，暂不在这里做
	}
	if r.h.cfg.Upstream == nil {
		return true // 测试形态无上游客户端，跳过验证
	}
	tmp := &auth.Auth{UID: a.UID, AccessToken: a.AccessToken, Domain: a.Domain, ExpiresAt: a.ExpiresAt}
	// 第一关：余额接口（便宜、无副作用）。失败直接否决。
	if _, err := r.h.cfg.Upstream.UserResource(tmp); err != nil {
		return false
	}
	// 第二关：真实聊天探测（决定性）。只发 1 个 token，请求体最小。
	return r.probeChat(tmp)
}

// probeChat 用该账号发一次极小聊天请求，判断上游是否接受。
// 返回 false 仅当出现「鉴权/风控类拒绝」；网络抖动等不确定情况按通过处理
// （宁可放过一次可疑覆盖，也不要在网络不好时把同步完全停掉）。
func (r *autosyncRunner) probeChat(a *auth.Auth) bool {
	if r.h.cfg.Upstream == nil {
		return true
	}
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":1}`)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rc, status, respBody, err := r.h.cfg.Upstream.ChatStreamContext(ctx, a, body, "", upstream.ChatMeta{})
	if rc != nil {
		_ = rc.Close()
	}
	// 上游明确拒绝：401/403 或带 11140/12153 等业务码 → 令牌不可用。
	// err 与 respBody 都要看：ChatStreamContext 对非 2xx 会把上游 body 包进 err
	// （*upstream.Error），只查 respBody 会漏判——实测踩过（403/11140 被判成通过）。
	hay := strings.ToLower(string(respBody))
	if err != nil {
		hay += " " + strings.ToLower(err.Error())
	}
	if strings.Contains(hay, "11140") || strings.Contains(hay, "12153") ||
		strings.Contains(hay, "request illegal") || strings.Contains(hay, "restrict") ||
		status == 401 || status == 403 {
		return false
	}
	// 传输层错误（连不上 / 超时）：无法判定令牌好坏，按通过处理（不因网络问题阻断同步）。
	return true
}

// writeAuthFile 把账号写成 auths/ 下的凭证文件（扁平形，与导入同构）。
// wb-switch 来源写 credential_owner="wb-switch"（只读借用，永不刷新）；其它来源留空。
func (r *autosyncRunner) writeAuthFile(kind string, a autosyncAccount) error {
	dir := r.h.cfg.AuthDir
	if dir == "" {
		dir = "./auths"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	flat := source.Flat{
		AccessToken: a.AccessToken, RefreshToken: a.RefreshToken,
		ExpiresAt: a.ExpiresAt, Domain: a.Domain, Realm: a.Realm,
		UID: a.UID, Nickname: a.Nickname, Producer: a.Producer,
		UpstreamBase: a.UpstreamBase,
	}
	if kind == "wb-switch" {
		flat.CredentialOwner = "wb-switch"
	}
	if flat.UpstreamBase == "" && a.Producer == source.ProducerOpenCode {
		flat.UpstreamBase = a.Domain
	}
	// zcode：随登录态附带的 JWT 与设备 ID 也要落盘（以前丢了，source.Flat 里这两个字段
	// 一直是空的——影响 zcode 账号的请求指纹/接口调用）。
	flat.ZCodeJWT = a.Extra["zcode_jwt"]
	flat.ZCodeDeviceMID = a.Extra["zcode_device_mid"]
	raw, err := json.MarshalIndent(flat, "", "  ")
	if err != nil {
		return err
	}
	dest := filepath.Join(dir, source.AuthFileName(a.UID))
	tmp := dest + ".autosync"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dest) // 原子替换，pool/watch.go 会捡到
}

// wbReloginInvalidPrefix 是「因为 wb-switch needs_relogin 才标失效」的原因前缀。
// 撤标记时只撤带这个前缀的，绝不误清 401 体检/请求失败写的失效原因。
const wbReloginInvalidPrefix = "wb-switch 标记登录已失效（needs_relogin），需重新登录"

// poolCredentialSupersedesWBLedger 池里当前凭证是否比 wb-switch 账本里的更新。
// 用户在 F2A 里重新登录后，auths 里是新会话（expiry 更晚、token 不同），而 wb-switch
// 账本仍留着旧会话的 needs_relogin=true。这时不能再用旧账本把新登录打回「登录已失效」。
func (h *Handler) poolCredentialSupersedesWBLedger(a autosyncAccount) bool {
	if h.cfg.Pool == nil || a.UID == "" {
		return false
	}
	cur := h.cfg.Pool.AuthByUID(a.UID)
	if cur == nil {
		return false
	}
	curTok := strings.TrimSpace(cur.AccessTokenValue())
	if curTok == "" {
		return false
	}
	// 同一把 token：账本说它已被吊销，这个判定仍然成立。
	if lt := strings.TrimSpace(a.AccessToken); lt != "" && curTok == lt {
		return false
	}
	return credentialSupersedesLedger(cur.ExpiresAtValue(), a.ExpiresAt)
}

// syncWBSwitchReloginMarks 把 wb-switch 账本的 needs_relogin 映射到号池的
// credential_invalid。active=false（账本缺失/陈旧/本机没在用 wb-switch）时清空
// 之前按账本打的标记，这样以后彻底弃用 wb-switch 也不会留下永久的假失效。
// 池内已有比账本更新的凭证（例如刚在 F2A 里重新登录）时，旧账本的标记不生效，
// 并撤掉之前按旧账本打上的标记。
// 只动 credentialInvalid，不碰 disabled/manualDisabled。
func (h *Handler) syncWBSwitchReloginMarks(accs []autosyncAccount, active bool) {
	if h.cfg.Pool == nil {
		return
	}
	need := make(map[string]bool)
	if active {
		for _, a := range accs {
			if a.UID == "" || !a.NeedsRelogin {
				continue
			}
			// F2A 自己登录的号归 F2A 管，wb-switch 账本的失效标记只管借用的副本。
			if cur := h.cfg.Pool.AuthByUID(a.UID); cur != nil && cur.CredentialOwner() == "f2a" {
				continue
			}
			if h.poolCredentialSupersedesWBLedger(a) {
				continue
			}
			need[a.UID] = true
		}
	}
	for _, st := range h.cfg.Pool.List() {
		if !st.CredentialInvalid || !strings.HasPrefix(st.CredentialReason, "wb-switch 标记登录已失效") {
			continue
		}
		if need[st.UID] {
			continue // 账本仍要求重新登录，保留标记
		}
		h.cfg.Pool.SetCredentialInvalid(st.UID, false, "")
	}
	for uid := range need {
		st, ok := h.cfg.Pool.Status(uid)
		if !ok {
			continue // 池里没有这个号（非本实例管辖），不凭空插入
		}
		if st.CredentialInvalid && st.CredentialReason == wbReloginInvalidPrefix {
			continue
		}
		h.cfg.Pool.SetCredentialInvalid(uid, true, wbReloginInvalidPrefix)
	}
}

// labelOf 日志用显示名。
func labelOf(a autosyncAccount) string {
	if n := strings.TrimSpace(a.Nickname); n != "" {
		return n
	}
	if len(a.UID) > 8 {
		return a.UID[:8]
	}
	return a.UID
}

// readWBSwitchLedger 直读 wb-switch 账本（明文 access_token / refresh_token）。
//
// 返回值 modTime：账本文件的修改时间；账本不存在时返回零值 + nil 错误（= 本机没在用
// wb-switch，属正常状态，不是错误）。文件存在但读/解析失败时返回 modTime + err
// （调用方可用 modTime 判断「陈旧损坏文件」）。
func readWBSwitchLedger(path string) (out []autosyncAccount, modTime time.Time, err error) {
	fi, statErr := os.Stat(path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return nil, time.Time{}, nil
		}
		return nil, time.Time{}, statErr
	}
	modTime = fi.ModTime()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, modTime, err
	}
	type entry struct {
		UID          string `json:"uid"`
		Nickname     string `json:"nickname"`
		Domain       string `json:"domain"`
		Variant      string `json:"variant"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresAt    any    `json:"expiresAt"`
		NeedsRelogin bool   `json:"needs_relogin"`
	}
	// 账本顶层有两种形态：数组（新版）与 {"0":{...},"1":{...}}（旧版）。
	// 两种都要支持——只认一种会在切换版本后静默读不到账号（实测踩过）。
	var entries []entry
	if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, modTime, err
		}
	} else {
		var byKey map[string]entry
		if err := json.Unmarshal(raw, &byKey); err != nil {
			return nil, modTime, err
		}
		for _, v := range byKey {
			entries = append(entries, v)
		}
	}
	out = make([]autosyncAccount, 0, len(entries))
	for _, v := range entries {
		if v.UID == "" || (v.AccessToken == "" && !v.NeedsRelogin) {
			continue
		}
		realm := "cn"
		if v.Variant == "ai" || strings.Contains(v.Domain, "workbuddy.ai") {
			realm = "global"
		}
		out = append(out, autosyncAccount{
			UID: v.UID, Nickname: v.Nickname, Domain: v.Domain, Realm: realm,
			AccessToken: v.AccessToken, RefreshToken: v.RefreshToken,
			ExpiresAt: epochSeconds(v.ExpiresAt), Producer: "workbuddy",
			NeedsRelogin: v.NeedsRelogin,
		})
	}
	return out, modTime, nil
}

// epochSeconds 把「秒/毫秒/时间字符串」统一成 Unix 秒。
func epochSeconds(v any) int64 {
	switch t := v.(type) {
	case float64:
		n := int64(t)
		if n > 1e12 {
			return n / 1000
		}
		return n
	case string:
		if ts, err := time.Parse(time.RFC3339, t); err == nil {
			return ts.Unix()
		}
	}
	return 0
}

// readZCodeApp 读 ZCode 应用当前登录态（只覆盖应用里登录的那一个号）。
// 只有解出静态 API key（id.secret 形态）才有意义——JWT 不能当静态 key 用。
func readZCodeApp(appDir string) ([]autosyncAccount, error) {
	acc, err := source.LoadZCodeAppAccount(appDir)
	if err != nil {
		return nil, err
	}
	key, ok := acc.UsableKey()
	if !ok || strings.TrimSpace(key.APIKey) == "" {
		return nil, nil // 应用登录了但没有可用的静态 key，不算错误
	}
	extra := map[string]string{}
	if acc.JWT != "" {
		extra["zcode_jwt"] = acc.JWT
	}
	if acc.DeviceMID != "" {
		extra["zcode_device_mid"] = acc.DeviceMID
	}
	return []autosyncAccount{{
		UID: source.ZCodeUID(acc.ID), Nickname: acc.Name,
		Domain: key.BaseURL, Realm: "cn",
		AccessToken: key.APIKey, Producer: "zcode",
		ExpiresAt: 0, // 静态 key 无过期
		Extra:     extra,
	}}, nil
}

// readQoderApp 读 Qoder 桌面端当前登录态。
func readQoderApp(dir string) ([]autosyncAccount, error) {
	acc, err := source.LoadQoderAccount(dir)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(acc.DeviceToken) == "" {
		return nil, nil
	}
	return []autosyncAccount{{
		UID: source.QoderUID(acc.UID), Nickname: acc.Name,
		Domain: "https://gateway.qoder.com.cn", Realm: "cn",
		AccessToken: acc.DeviceToken, RefreshToken: acc.RefreshToken,
		ExpiresAt: acc.ExpiresAt, Producer: "qoder",
	}}, nil
}

// NewAutosyncRunner 导出构造（gateway 用）。interval<=0 走默认 30s。
func NewAutosyncRunner(h *Handler, interval time.Duration) *autosyncRunner {
	return newAutosyncRunner(h, interval)
}
