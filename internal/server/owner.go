package server

// 刷新所有权（refresh ownership）：决定「这个账号的 token 该由谁刷新」。
//
// 背景（2026-12-09 实测）：网关与 wb-switch 共用同一个登录会话，却各持一把
// **一次性** refresh_token。两边都刷新 → 互相作废 → 反复几次后上游判定会话异常
// 并整体吊销（12153 refresh token revoked，三个号在同一秒中招）。
//
// 止血手段是 upstream.refresh_disabled 全局开关，但那是「一刀切」：开了之后
// 无 wb-switch 的设备也没法自己刷新。本文件提供按账号粒度的判定：
//
//   owner = external  wb-switch 账本里有这个号 → 网关不刷新，只消费 autosync 同步来的令牌
//   owner = free      账本里没有（或无账本）→ 网关自行刷新（无 switch 的设备场景）
//
// 判定是**运行时动态**的（每次 refresh 前查一次，带 5s 缓存），不落盘到凭证文件——
// 这样：
//   - 把 auths/*.json 拷到无 switch 的机器，owner 自动变成 free，自己就能刷；
//   - wb-switch 删掉某个号后，owner 自动变回 free，网关接手；
//   - 不需要改凭证文件格式，不破坏「单文件整体迁移」语义。
//
// 「有没有 wb-switch 都正常」的四个边界（v2）：
//  1. 账本不存在（没装 / 已卸载）→ 视为 free（无 switch 模式），且不算读失败；
//  2. 账本存在但读不了（正在写 / 损坏）：有上一份成功快照就沿用快照（不能因为一次
//     读失败就把全部号判成 free，否则网关会跟 wb-switch 抢刷）；从未成功读过则保守
//     当 external（等账本可读后再刷）；
//  3. 账本长期没更新（超过 staleAfter，默认 168h）：说明 wb-switch 已经不在用了，
//     网关自动接管刷新（否则把 wb-switch 关了但没删 ~/.wb-switch，网关永远不刷新）；
//  4. 账本恢复可写/可读后，下一轮（≤5s）自动切回 external。
//
// 与 upstream.refresh_disabled 的关系：那个是全局硬开关（true = 谁都不刷）；
// 本机制在开关为 false 时才生效（逐号判定）。两者叠加语义：
//
//	refresh_disabled=true              → 全都不刷（当前生产配置）
//	refresh_disabled=false + 账本有该号 → 该号不刷（owner=external）
//	refresh_disabled=false + 账本无该号 → 网关刷（owner=free）

import (
	"log"
	"strings"
	"sync"
	"time"

	"free2api/internal/auth"
)

// refreshOwner 刷新所有权。
type refreshOwner string

const (
	// ownerFree 网关自行刷新（默认；无外部账号管理器的场景）。
	ownerFree refreshOwner = "free"
	// ownerExternal 外部管理器（wb-switch）负责刷新，网关只消费。
	ownerExternal refreshOwner = "external"
)

// ownerCacheTTL 账本快照缓存时长。refresh 前的判定是热路径（每个请求都可能查），
// 但账本变化不频繁（人工登录/切换才写），5s 足够新且几乎零开销。
const ownerCacheTTL = 5 * time.Second

// ledgerSource 读一次外部账本（wb-switch 的 accounts.json）。
//
//	accounts 账本里的账号（空切片 + modTime 零值 = 文件不存在）
//	modTime  账本文件修改时间；零值表示文件不存在（本机没在用 wb-switch）
//	err      文件存在但读/解析失败
type ledgerSource func() (accounts []autosyncAccount, modTime time.Time, err error)

// ownerResolver 按账号判定刷新所有权。
type ownerResolver struct {
	mu         sync.Mutex
	ledger     map[string]int64 // uid → 账本里该凭证的过期时刻（Unix 秒；0 = 账本没给）
	fetched    time.Time
	loadErr    error
	loaded     bool // 是否拿到过一份可用快照（含「账本不存在」= 空账本）
	unreadable bool // 账本存在但读不了且没有历史快照：保守按 external
	ledgerSrc  ledgerSource
	// staleAfter 账本多久没更新就视为 wb-switch 已不在用（网关接管刷新）。
	// <=0 关闭该判定（只要账本存在就永远 external）。
	staleAfter time.Duration
	mode       string // 最近一次判定模式（absent/active/stale/unreadable），仅用于切换时打日志
}

// newOwnerResolver 构造判定器。ledgerSrc 为 nil 时全部判定为 free。
func newOwnerResolver(ledgerSrc ledgerSource) *ownerResolver {
	return &ownerResolver{ledgerSrc: ledgerSrc}
}

// ledgerExpiryOf 返回账本里该 uid 的凭证过期时刻；账本里没有该号返回 false。
func (o *ownerResolver) ledgerExpiryOf(uid string) (int64, bool) {
	if uid == "" {
		return 0, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.fetched.IsZero() || now.Sub(o.fetched) > ownerCacheTTL {
		o.refreshLocked(now)
	}
	if o.unreadable {
		return 0, false // 读不到账本时由 ownerOf 保守按 external，不走「新凭证接管」
	}
	exp, ok := o.ledger[uid]
	return exp, ok
}

// ledgerBlocksUID 报告该 UID 是否仍受活跃的 wb-switch 账本管辖。
// 账本读不了时也保守返回 true（不确定期间不允许 F2A 另建一份会话）。
func (o *ownerResolver) ledgerBlocksUID(uid string) bool {
	if uid == "" {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.fetched.IsZero() || now.Sub(o.fetched) > ownerCacheTTL {
		o.refreshLocked(now)
	}
	if o.unreadable {
		return true
	}
	_, ok := o.ledger[uid]
	return ok
}

// ownerOf 返回该账号的刷新所有权。
func (o *ownerResolver) ownerOf(uid string) refreshOwner {
	if uid == "" {
		return ownerFree
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.fetched.IsZero() || now.Sub(o.fetched) > ownerCacheTTL {
		o.refreshLocked(now)
	}
	if o.unreadable {
		return ownerExternal // 保守：读不到账本时先当外部管理器还在，等可读后恢复
	}
	if _, ok := o.ledger[uid]; ok {
		return ownerExternal
	}
	return ownerFree
}

// refreshLocked 重读账本（调用方持锁）。
func (o *ownerResolver) refreshLocked(now time.Time) {
	o.fetched = now
	if o.ledgerSrc == nil {
		o.ledger = map[string]int64{}
		o.loaded = true
		o.unreadable = false
		return
	}
	accs, mod, err := o.ledgerSrc()
	if err != nil {
		// 账本早就没更新过（wb-switch 已不用，残留的损坏文件）→ 直接按 stale 接管。
		if !mod.IsZero() && o.isStale(mod, now) {
			o.enterStale(mod, now)
			return
		}
		// 有上一份成功快照就沿用（不能因为一次读失败把全部号判成 free → 会跟
		// wb-switch 抢着刷新）。首次失败记一条日志，恢复后清掉，避免 5s 刷屏。
		if o.loaded && o.ledger != nil {
			if o.loadErr == nil {
				log.Printf("[owner] 读取 wb-switch 账本失败，暂用上次快照判定刷新所有权：%v", err)
			}
			o.loadErr = err
			return
		}
		// 从未成功读过：保守当 external，等账本可读后再判。
		o.loadErr = err
		o.unreadable = true
		o.setMode("unreadable", "[owner] wb-switch 账本存在但读不了（可能正在写入/损坏），保守起见暂不刷新：%v", err)
		return
	}
	if mod.IsZero() {
		// 账本不存在：本机没在用 wb-switch → 网关全权刷新（无 switch 模式）。
		o.loadErr = nil
		o.loaded = true
		o.unreadable = false
		o.ledger = map[string]int64{}
		o.setMode("absent", "[owner] 未发现 wb-switch 账本，WorkBuddy 账号由网关自行刷新（无 switch 模式）")
		return
	}
	if o.isStale(mod, now) {
		o.enterStale(mod, now)
		return
	}
	m := make(map[string]int64, len(accs))
	for _, a := range accs {
		if uid := strings.TrimSpace(a.UID); uid != "" {
			m[uid] = a.ExpiresAt
		}
	}
	o.ledger = m
	o.loaded = true
	o.unreadable = false
	if o.loadErr != nil {
		log.Printf("[owner] wb-switch 账本恢复可读")
		o.loadErr = nil
	}
	o.setMode("active", "[owner] 检测到 wb-switch 账本（%d 个账号）：这些号由 wb-switch 刷新，网关不抢刷", len(m))
}

// isStale 账本文件是否久未更新（超过 staleAfter）。
func (o *ownerResolver) isStale(mod, now time.Time) bool {
	return o.staleAfter > 0 && now.Sub(mod) > o.staleAfter
}

// enterStale 账本长期未更新：视为 wb-switch 已不再使用，网关接管刷新。
func (o *ownerResolver) enterStale(mod, now time.Time) {
	o.loadErr = nil
	o.loaded = true
	o.unreadable = false
	o.ledger = map[string]int64{}
	o.setMode("stale", "[owner] wb-switch 账本已 %s 未更新（阈值 %s），视为不再使用 switch：WorkBuddy 账号改由网关刷新",
		now.Sub(mod).Truncate(time.Hour), o.staleAfter)
}

// setMode 判定模式切换时打一条日志（状态不变时不重复打，避免 5s 刷屏）。
func (o *ownerResolver) setMode(mode, format string, args ...any) {
	if o.mode == mode {
		return
	}
	o.mode = mode
	log.Printf(format, args...)
}

// ownerCounts 管理页回显用：当前账本里的号数。
func (o *ownerResolver) ownerCounts() (external, total int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.fetched.IsZero() || now.Sub(o.fetched) > ownerCacheTTL {
		o.refreshLocked(now)
	}
	n := len(o.ledger)
	return n, n
}

// hasActiveLedger 是否处于「WB-Switch-Plus 账本活跃管辖」模式（含暂时读不了账本
// 的保守态）。活跃期间所有 WorkBuddy 登录都应走 WB-Switch-Plus，F2A 只读借用同步，
// 避免在 F2A 另建一份同 UID 会话导致双 refresh token 谱系互踢。
func (o *ownerResolver) hasActiveLedger() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.fetched.IsZero() || now.Sub(o.fetched) > ownerCacheTTL {
		o.refreshLocked(now)
	}
	return o.unreadable || len(o.ledger) > 0
}

// isWorkbuddyProducer 该 producer 是否 WorkBuddy 系（空 = 老凭证默认 workbuddy）。
// wb-switch 账本只登记 WorkBuddy 账号；zcode/qoder/opencode/kilo 不受账本管辖。
func isWorkbuddyProducer(p string) bool {
	p = strings.ToLower(strings.TrimSpace(p))
	return p == "" || p == "workbuddy"
}

// setExternalSourceUIDs 用某个外部来源本轮成功读到的 UID 集合替换旧集合。
// 调用方只在「本轮确实读成功」时调用；读失败不要调用，保留上一份（保守）。
// 传入空集合表示该来源当前没有登录态（例如登出/文件删除/账本陈旧），清空它，
// 这样 F2A 才能在外部确实消失后接管刷新。
func (h *Handler) setExternalSourceUIDs(kind string, uids []string) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		return
	}
	set := make(map[string]bool, len(uids))
	for _, uid := range uids {
		if uid = strings.TrimSpace(uid); uid != "" {
			set[uid] = true
		}
	}
	h.ownerSrcMu.Lock()
	if h.ownerSrcUIDs == nil {
		h.ownerSrcUIDs = map[string]map[string]bool{}
	}
	if h.ownerSrcReady == nil {
		h.ownerSrcReady = map[string]bool{}
	}
	h.ownerSrcReady[kind] = true
	if len(set) == 0 {
		delete(h.ownerSrcUIDs, kind)
	} else {
		h.ownerSrcUIDs[kind] = set
	}
	h.ownerSrcMu.Unlock()
}

// externalSourceClaims 该外部来源当前是否仍持有这个 UID。
// 来源尚未成功读过（或最近读失败，保留上一份集合）→ 保守返回 true（不放手）；
// 来源已成功读过且集合里没有它 → false（外部登出/文件删除/账本陈旧，可交还 F2A）。
func (h *Handler) externalSourceClaims(kind, uid string) bool {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		return false
	}
	h.ownerSrcMu.RLock()
	defer h.ownerSrcMu.RUnlock()
	if !h.ownerSrcReady[kind] {
		return true
	}
	set := h.ownerSrcUIDs[kind]
	return set != nil && set[uid]
}

// uidOwnedByExternalSource 该 UID 是否仍出现在任一个活的外部登录态来源中。
func (h *Handler) uidOwnedByExternalSource(uid string) bool {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return false
	}
	h.ownerSrcMu.RLock()
	defer h.ownerSrcMu.RUnlock()
	for _, set := range h.ownerSrcUIDs {
		if set[uid] {
			return true
		}
	}
	return false
}

// externalSourceKinds 返回当前仍持有该 UID 的外部来源名（状态/审计用）。
func (h *Handler) externalSourceKinds(uid string) []string {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return nil
	}
	h.ownerSrcMu.RLock()
	defer h.ownerSrcMu.RUnlock()
	var out []string
	for kind, set := range h.ownerSrcUIDs {
		if set[uid] {
			out = append(out, kind)
		}
	}
	return out
}

// refreshOwnerOf 返回账号的刷新所有权。账号级单写者铁律（新架构）：
//  1. 共享控制面 ownership.json 是唯一权威：只有 owner=f2a、writer_instance=本机实例、
//     session_state=active 且 auth 文件里的 writer_instance 与 epoch 对得上，才归 F2A 刷新。
//  2. 旧版无归属记录的 auth（无 credential_owner / 无 writer_instance）一律视为拷贝来的
//     只读 reader：绝不因为「本机没装 wbsplus / 账本不存在 / 账本陈旧」而变成 Writer。
//  3. owner=wbsplus / f2a_pending / reader，或 writer_instance 是别的机器 → 全部只读。
//  4. 非 WorkBuddy 的静态 key（zcode/opencode/kilo）没有刷新概念，维持原判定；
//     Qoder 等带 RT 的其它生产者按本地自有/借用标记判断。
func (h *Handler) refreshOwnerOf(uid string) refreshOwner {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return ownerExternal
	}
	var a *auth.Auth
	if h.cfg.Pool != nil {
		a = h.cfg.Pool.AuthByUID(uid)
	}
	if a != nil && !isWorkbuddyProducer(a.Producer()) {
		if a.CredentialOwner() == "" || a.CredentialOwner() == "f2a" {
			return ownerFree
		}
		return ownerExternal
	}
	if h.ownership == nil {
		return ownerExternal // 无控制面 → 无法证明自己是唯一 Writer，保守只读
	}
	rec, ok := h.ownership.Get(uid)
	if !ok || rec == nil {
		return ownerExternal
	}
	if rec.Owner != roleF2A || rec.WriterInstance != h.ownership.InstanceID() ||
		rec.SessionState != stateActive || rec.NeedsRelogin {
		return ownerExternal
	}
	// auth 文件本身也必须带本机登录/接管时写入的归属标记；从别处拷来的文件即使
	// 控制面恰好缺失/被重置也不会被当成 Writer。
	if a == nil || a.CredentialOwner() != "f2a" || a.WriterInstance() != h.ownership.InstanceID() {
		return ownerExternal
	}
	if a.OwnershipEpoch() > 0 && a.OwnershipEpoch() != rec.Epoch {
		return ownerExternal
	}
	return ownerFree
}

// ownershipLabel 返回管理页展示用的归属角色。
func (h *Handler) ownershipLabel(uid string, a *auth.Auth) (role, instance string, epoch int64) {
	if a != nil && !isWorkbuddyProducer(a.Producer()) {
		return "local", "", 0
	}
	if h.ownership != nil {
		if rec, ok := h.ownership.Get(uid); ok && rec != nil {
			role = rec.Owner
			if role == roleF2A && rec.WriterInstance != h.ownership.InstanceID() {
				role = "reader"
			}
			return role, rec.WriterInstance, rec.Epoch
		}
	}
	if a != nil {
		co := strings.TrimSpace(a.CredentialOwner())
		if co != "" && co != "f2a" {
			return co, "", 0
		}
		if co == "f2a" && h.ownership != nil && a.WriterInstance() == h.ownership.InstanceID() {
			return "f2a_unregistered", a.WriterInstance(), a.OwnershipEpoch()
		}
	}
	return "reader", "", 0
}

// CommitTokenRefresh 供 scheduler 注入：刷新成功后更新共享控制面令牌并校验归属。
func (h *Handler) CommitTokenRefresh(uid, usedRT, newAT, newRT string, exp int64) bool {
	if h.ownership == nil {
		return false
	}
	return h.ownership.CommitRefresh(uid, usedRT, newAT, newRT, exp)
}

// ShouldRefreshToken 供 gateway 注入给 scheduler：该账号是否允许本实例刷新。
// 与 handler 内部的判断同口径（refresh_disabled 由 upstream 层拦，这里只管 owner）。
func (h *Handler) ShouldRefreshToken(uid string) bool {
	return h.refreshOwnerOf(uid) == ownerFree
}

// wbLedgerStale 账本文件是否久未更新（超过 cfg.WBLedgerStaleAfter）。
// 零值 modTime（账本不存在）或阈值 <=0（关闭陈旧接管）都返回 false。
func (h *Handler) wbLedgerStale(mod time.Time) bool {
	if mod.IsZero() || h.cfg.WBLedgerStaleAfter <= 0 {
		return false
	}
	return time.Since(mod) > h.cfg.WBLedgerStaleAfter
}
