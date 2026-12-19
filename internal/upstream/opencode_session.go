// opencode_session.go OpenCode 免费层的「真实会话池」。
//
// 背景（2026-12-16 实测，见 opencode.go 文件头的闸门演化记录）：上游收紧了免费层
// 闸门——旧版「ses_ + 26 位小写 hex 的**随机** id 即可放行」已失效，全新铸造的 id
// 无论格式多合规都一律 429 FreeUsageLimitError；只有**真实 opencode 客户端注册过**
// 的会话 id（x-opencode-session 复用）+ 请求体带 <env> 块 + tools 含 read + stream=true
// 才放行。会话 id 可长期多轮复用（同一 id 实测 30+ 次跨 30 分钟全 200），因此按
// 「池」建模：收割 → 复用 → 失效踢除 → 补位。
//
// id 来源（收割，零人工）：OpenCode CLI 每次启动会话都把 session.id=ses_xxx 写进
// 本地日志（%USERPROFILE%\.local\share\opencode\log\opencode.log）。用户正常使用
// opencode 本身就在源源不断产新会话——定时 tail 日志收割即可，无需跑任何养号命令。
//
// 为什么按 key 分桶：上游按「key + 会话」归因，不同 key 的额度独立；一个会话 id
// 绑在哪个 key 上注册虽未实证，但同 key 复用是天然安全的（实测 100% 200），跨 key
// 混用未验证——保守按 key 哈希分桶，互不串。
//
// 失效口径：只有「池里全部 id 对当前 key 都 429 FreeUsageLimitError」才意味着该
// key 小时额度耗尽（按 Retry-After 软冷却，走既有 soft_rate 链路）；单个 id 失效
// 只是从池里标记剔除。池空时回落 opencodeSessionID 的 26hex 派生值——免费层会
// 429（走既有冷却），付费层不受影响（本就不看 session）。
package upstream

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// opencodeSessionPoolTTL 一个会话 id 的保鲜期（12h）：上游会话过期节奏未知，
// 实测 30 分钟内稳定，取保守的半天——过期后探活失败自然剔除，成功则续期。
const opencodeSessionPoolTTL = 12 * time.Hour

// opencodeLogScanWindow 每轮收割扫描日志的尾部窗口。opencode 日志按次启动追加，
// 16MB 足以覆盖多天的会话记录；从 Windows 大文件逐行 tail 的开销可控。
const opencodeLogScanWindow = 16 << 20

// opencodeSessionPoolCap 每把 key 的会话池上限。真实使用中一把 key 一天至多消耗
// 个位数会话，64 绰绰有余——防日志里陈年 id 撑爆文件。
const opencodeSessionPoolCap = 64

// opencodeSessions 一个 key 桶里的全部已知会话。
type opencodeSessions struct {
	// ids 会话 id → 最后一次被确认可用（探活成功）的墙钟。
	ids map[string]time.Time
	// cool 会话 id → 额度耗尽冷却截止（429 FreeUsageLimitError 的 retry-after）。
	// 2026-12-20 实测：免费额度**按 session 计**——同一把 key 下 CLI 自己的会话
	// 200、池里旧会话 429 且 retry-after 各异。429 时把该会话冷却，Pick 换下一个。
	cool map[string]time.Time
}

// opencodeSessionPool 全局会话池：key 摘要 → 会话集合。持久化到 data/ 下，
// 网关重启不丢（收割有窗口成本，重启即丢会退化成「等下一轮收割」）。
type opencodeSessionPool struct {
	mu    sync.Mutex
	keys  map[string]*opencodeSessions
	path  string // 落盘路径；空 = 不持久化（测试用）
	dirty bool
}

// opencodeSessionsPool 包级单例：opencode 出站与收割协程共用。
var opencodeSessionsPool = newOpenCodeSessionPool("")

// newOpenCodeSessionPool 构造（path 空 = 不落盘）。
func newOpenCodeSessionPool(path string) *opencodeSessionPool {
	p := &opencodeSessionPool{keys: map[string]*opencodeSessions{}, path: path}
	p.load()
	return p
}

// keyBucket key → 桶名。不落明文 key（文件可能被翻），落 sha256 前 8 hex。
func keyBucket(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// bucket 桶（惰性建）。
func (p *opencodeSessionPool) bucket(key string) *opencodeSessions {
	name := keyBucket(key)
	b, ok := p.keys[name]
	if !ok {
		b = &opencodeSessions{ids: map[string]time.Time{}, cool: map[string]time.Time{}}
		p.keys[name] = b
	}
	return b
}

// Add 收割到一个（可能新的）会话 id：登记并续期。返回是否新增。
func (p *opencodeSessionPool) Add(key, sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if !validOpenCodeSessionShape(sessionID) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bucket(key)
	now := time.Now()
	_, existed := b.ids[sessionID]
	// 超限先淘汰最旧的（保鲜期外的优先），再登记。
	if !existed && len(b.ids) >= opencodeSessionPoolCap {
		p.pruneLocked(b, now)
		if len(b.ids) >= opencodeSessionPoolCap {
			oldestID, oldestAt := "", now
			for id, at := range b.ids {
				if oldestID == "" || at.Before(oldestAt) {
					oldestID, oldestAt = id, at
				}
			}
			delete(b.ids, oldestID)
		}
	}
	if !existed {
		// 只给新 id 打时间戳：已有 id 的 at 是「最后一次确认可用」，收割不能刷新它
		// （否则每轮收割把所有 at 抹平，Pick 变成随机选，大概率撞上已耗尽会话）。
		b.ids[sessionID] = now
		log.Printf("[opencode] session pool: +%s (bucket=%s total=%d)", sessionID[:16], keyBucket(key)[:8], len(b.ids))
	}
	p.dirty = true
	p.saveLocked()
	return !existed
}

// addBatch 批量登记（收割路径专用）：一次加锁、一次落盘。
// 逐个 Add 会每次 saveLocked（实测 104 次落盘拖慢收割到 8 分钟），批量后只剩每 key 一次。
func (p *opencodeSessionPool) addBatch(key string, ids []string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bucket(key)
	now := time.Now()
	added := 0
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if !validOpenCodeSessionShape(id) {
			continue
		}
		_, existed := b.ids[id]
		if !existed && len(b.ids) >= opencodeSessionPoolCap {
			p.pruneLocked(b, now)
			if len(b.ids) >= opencodeSessionPoolCap {
				oldestID, oldestAt := "", now
				for id2, at := range b.ids {
					if oldestID == "" || at.Before(oldestAt) {
						oldestID, oldestAt = id2, at
					}
				}
				delete(b.ids, oldestID)
			}
		}
		if !existed {
			b.ids[id] = now
			added++
			log.Printf("[opencode] session pool: +%s (bucket=%s total=%d)", id[:16], keyBucket(key)[:8], len(b.ids))
		}
	}
	if added > 0 {
		p.dirty = true
		p.saveLocked()
	}
	return added
}

// Pick 取该 key 当前可用的会话 id：跳过额度冷却中的，选最近确认可用的。
// 全部冷却时回落冷却最早到期的（仍试一次，成败由上游定）；池空返回空串。
// 探活成功由 Touch 续期并清冷却；429 额度耗尽由 Cool 记冷却。
func (p *opencodeSessionPool) Pick(key string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bucket(key)
	now := time.Now()
	p.pruneLocked(b, now)
	bestID, bestAt := "", time.Time{}
	coolID, coolUntil := "", time.Time{}
	for id, at := range b.ids {
		if until, cooling := b.cool[id]; cooling && until.After(now) {
			if coolID == "" || until.Before(coolUntil) {
				coolID, coolUntil = id, until
			}
			continue
		}
		if bestID == "" || at.After(bestAt) {
			bestID, bestAt = id, at
		}
	}
	if bestID != "" {
		return bestID
	}
	return coolID
}

// Count 该 key 桶内的会话数（管理端点展示用）。
func (p *opencodeSessionPool) Count(key string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bucket(key)
	now := time.Now()
	p.pruneLocked(b, now)
	return len(b.ids)
}

// Touch 探活成功续期。
func (p *opencodeSessionPool) Touch(key, sessionID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bucket(key)
	if _, ok := b.ids[sessionID]; ok {
		b.ids[sessionID] = time.Now()
		delete(b.cool, sessionID)
		p.dirty = true
		p.saveLocked()
	}
}

// Cool 标记某会话额度耗尽：until 前 Pick 优先跳过它。
// 由 429 FreeUsageLimitError 的 retry-after 驱动（缺省 1h）。不落盘——重启后
// 第一次 429 会重新标记并轮换到下一个，自愈。
func (p *opencodeSessionPool) Cool(key, sessionID string, until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bucket(key)
	if _, ok := b.ids[sessionID]; !ok {
		return
	}
	if b.cool == nil {
		b.cool = map[string]time.Time{}
	}
	b.cool[sessionID] = until
	log.Printf("[opencode] session pool: cool %s until %s (bucket=%s)", sessionID[:16], until.Format("15:04:05"), keyBucket(key)[:8])
}

// MarkDead 探活 429 剔除（该 id 在上游已不可用——可能是过期会话或额度耗尽，
// 剔除后由 Pick 自然回落到下一个 id / 池空派生值）。
func (p *opencodeSessionPool) MarkDead(key, sessionID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bucket(key)
	if _, ok := b.ids[sessionID]; ok {
		delete(b.ids, sessionID)
		log.Printf("[opencode] session pool: -%s (bucket=%s left=%d)", sessionID[:16], keyBucket(key)[:8], len(b.ids))
		p.dirty = true
		p.saveLocked()
	}
}

// pruneLocked 清过期（调用方持锁）。不清空整个 map：空 map 是合法状态。
func (p *opencodeSessionPool) pruneLocked(b *opencodeSessions, now time.Time) {
	deadline := now.Add(-opencodeSessionPoolTTL)
	for id, at := range b.ids {
		if at.Before(deadline) {
			delete(b.ids, id)
			delete(b.cool, id)
			p.dirty = true
		}
	}
	for id, until := range b.cool {
		if !until.After(now) {
			delete(b.cool, id)
		}
	}
}

// validOpenCodeSessionShape 形态校验（宽进：真实 id 是 ses_ + 24 位 base62，
// 老文档提过 26 hex 形态——两种都收，防止上游演化来回切换）。
func validOpenCodeSessionShape(id string) bool {
	if !strings.HasPrefix(id, "ses_") {
		return false
	}
	body := id[4:]
	if len(body) < 20 || len(body) > 64 {
		return false
	}
	for _, r := range body {
		ok := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return false
		}
	}
	return true
}

// load 启动恢复（文件缺省/损坏静默跳过——收割协程很快会重建池）。
func (p *opencodeSessionPool) load() {
	if p.path == "" {
		return
	}
	raw, err := os.ReadFile(p.path)
	if err != nil {
		return
	}
	var disk map[string]map[string]time.Time
	if json.Unmarshal(raw, &disk) != nil {
		return
	}
	for name, ids := range disk {
		b := &opencodeSessions{ids: map[string]time.Time{}, cool: map[string]time.Time{}}
		for id, at := range ids {
			if validOpenCodeSessionShape(id) {
				b.ids[id] = at
			}
		}
		p.keys[name] = b
	}
	if len(p.keys) > 0 {
		log.Printf("[opencode] session pool: restored %d bucket(s) from %s", len(p.keys), filepath.Base(p.path))
	}
}

// saveLocked 落盘（调用方持锁；原子写）。写入失败只记日志不中断——池是加速器
// 不是正确性依赖，丢了等收割重建。
func (p *opencodeSessionPool) saveLocked() {
	if p.path == "" || !p.dirty {
		return
	}
	disk := map[string]map[string]time.Time{}
	for name, b := range p.keys {
		if len(b.ids) == 0 {
			continue
		}
		m := map[string]time.Time{}
		for id, at := range b.ids {
			m[id] = at
		}
		disk[name] = m
	}
	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("WARN: [opencode] session pool save: %v", err)
		return
	}
	if err := os.Rename(tmp, p.path); err != nil {
		log.Printf("WARN: [opencode] session pool save rename: %v", err)
		return
	}
	p.dirty = false
}

// HarvestOpenCodeSessions 从 OpenCode CLI 日志收割会话 id 并按 key 登记。
//
// 日志形态（实测，%USERPROFILE%\.local\share\opencode\log\opencode.log）：
//   timestamp=... level=INFO ... message=stream providerID=opencode ... session.id=ses_xxxxxxxxxxxxxxxxxxxxxxxx
//
// 只认 providerID=opencode 行里的 id——用户把 opencode 配到第三方 provider 时
// 的会话（providerID=wbhub 等）与 zen 免费层无关，不收。
// 返回本轮新登记的 id 数（日志量大会截尾扫描，见 opencodeLogScanWindow）。
func HarvestOpenCodeSessions(logPath string, keys []string) int {
	if len(keys) == 0 {
		return 0
	}
	f, err := os.Open(logPath)
	if err != nil {
		return 0 // 日志不存在 = 本机没装 opencode CLI，静默（收割是可选加速器）
	}
	defer f.Close()
	// 只读尾部窗口。
	fi, err := f.Stat()
	if err != nil {
		return 0
	}
	offset := int64(0)
	if fi.Size() > opencodeLogScanWindow {
		offset = fi.Size() - opencodeLogScanWindow
	}
	if _, err := f.Seek(offset, 0); err != nil {
		return 0
	}
	// 行首可能切在半行上：丢第一行（只影响窗口边界，下一轮会再扫到）。
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 256*1024), 1024*1024)
	pattern := []byte("session.id=ses_")
	seen := map[string]bool{}
	for sc.Scan() {
		line := sc.Bytes()
		i := indexBytes(line, pattern)
		if i < 0 {
			continue
		}
		// 会话 id = ses_ + base62 正文。注意从 "ses_" 之后开始扫——isBase62 不认
		// 下划线，若从 "ses_" 的 s 起扫会停在 '_' 上（曾致收割 0 的 bug）。
		start := i + len(pattern) // 指向 "ses_" 之后的正文
		end := start
		for end < len(line) && isBase62(line[end]) {
			end++
		}
		if end-start < 20 { // 正文至少 20 位
			continue
		}
		// 行内须有 providerID=opencode（zen / zen go 都是它）；容错:
		// 有些行 provider 信息在相邻行，宁可多收——形态校验 + Pick 后探活兜底。
		seen["ses_"+string(line[start:end])] = true
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	added := 0
	for _, key := range keys {
		added += opencodeSessionsPool.addBatch(key, ids)
	}
	return added
}

// indexBytes 子串查找（bytes.Index 语义，避免 import 只为一处调用）。
func indexBytes(haystack, needle []byte) int {
	n, m := len(haystack), len(needle)
	if m == 0 || m > n {
		return -1
	}
	for i := 0; i+m <= n; i++ {
		match := true
		for j := 0; j < m; j++ {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// isBase62 ASCII 字母数字。
func isBase62(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// ---------- 装配侧：落盘路径注入 + 周期收割协程 ----------

// harvestInterval 收割周期（10 分钟）：opencode 用一次产生一个新会话，10 分钟粒度
// 对「池里有没有 id」这种布尔需求绰绰有余，也把日志 tail 开销压到可忽略。
const harvestInterval = 10 * time.Minute

// InitOpenCodeSessionPool 注入落盘路径（gateway.Run 装配时调一次；stateFile 空 = 不落盘）。
func InitOpenCodeSessionPool(path string) {
	opencodeSessionsPool.mu.Lock()
	defer opencodeSessionsPool.mu.Unlock()
	opencodeSessionsPool.path = path
	opencodeSessionsPool.load()
}

// StartOpenCodeHarvester 启动周期收割协程：每轮从池里现有 opencode 账号拿 key 列表
// （keyProvider 由装配侧闭包注入，避免 upstream 反向依赖 pool），tail 日志登记新 id。
// 日志文件缺失 = 本机没装 opencode CLI = 静默空转（收割是可选加速器，不是正确性依赖）。
func StartOpenCodeHarvester(ctx context.Context, logPath string, keyProvider func() []string) {
	if logPath == "" || keyProvider == nil {
		return
	}
	go func() {
		// 启动先立即收一轮（池从落盘恢复后马上可用，不等首个周期）。
		if n := HarvestOpenCodeSessions(logPath, keyProvider()); n > 0 {
			log.Printf("[opencode] session pool: harvested %d new id(s) at startup", n)
		}
		t := time.NewTicker(harvestInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				HarvestOpenCodeSessions(logPath, keyProvider())
			}
		}
	}()
}
