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

// ownerResolver 按账号判定刷新所有权。
type ownerResolver struct {
	mu       sync.Mutex
	ledger   map[string]bool // uid → 是否在 wb-switch 账本里
	fetched  time.Time
	loadErr  error
	ledgerFn func() ([]autosyncAccount, error) // 测试可注入
}

// newOwnerResolver 构造判定器。ledgerFn 为 nil 时用生产实现（读 wb-switch 账本）。
func newOwnerResolver(ledgerFn func() ([]autosyncAccount, error)) *ownerResolver {
	return &ownerResolver{ledgerFn: ledgerFn}
}

// ownerOf 返回该账号的刷新所有权。
// 账本读取失败时按 free 处理（宁可网关自己刷，也不要因为读不到账本而完全不刷新）。
func (o *ownerResolver) ownerOf(uid string) refreshOwner {
	if uid == "" {
		return ownerFree
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.ledger == nil || now.Sub(o.fetched) > ownerCacheTTL {
		o.refreshLocked(now)
	}
	if o.ledger[uid] {
		return ownerExternal
	}
	return ownerFree
}

// refreshLocked 重读账本（调用方持锁）。
func (o *ownerResolver) refreshLocked(now time.Time) {
	o.fetched = now
	if o.ledgerFn == nil {
		o.ledger = map[string]bool{}
		return
	}
	accs, err := o.ledgerFn()
	if err != nil {
		// 账本读不到（文件不存在 / 格式变化）：按「没有外部管理器」处理。
		// 首次失败记一条日志便于排查，之后静默（避免每 5s 刷屏）。
		if o.loadErr == nil {
			log.Printf("[owner] 读取外部账本失败，按 free 处理（网关自行刷新）：%v", err)
		}
		o.loadErr = err
		o.ledger = map[string]bool{}
		return
	}
	if o.loadErr != nil {
		log.Printf("[owner] 外部账本已恢复可读")
		o.loadErr = nil
	}
	m := make(map[string]bool, len(accs))
	for _, a := range accs {
		if uid := strings.TrimSpace(a.UID); uid != "" {
			m[uid] = true
		}
	}
	o.ledger = m
}

// ownerCounts 管理页回显用：当前账本里的号数。
func (o *ownerResolver) ownerCounts() (external, total int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.ledger == nil || now.Sub(o.fetched) > ownerCacheTTL {
		o.refreshLocked(now)
	}
	return len(o.ledger), len(o.ledger)
}

// ShouldRefreshToken 供 gateway 注入给 scheduler：该账号是否允许本实例刷新。
// 与 handler 内部的判断同口径（refresh_disabled 由 upstream 层拦，这里只管 owner）。
func (h *Handler) ShouldRefreshToken(uid string) bool {
	if h.owner == nil {
		return true
	}
	return h.owner.ownerOf(uid) == ownerFree
}
