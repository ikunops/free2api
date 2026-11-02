package pool

// creditbatch.go 「按批到期」的积分账本。
//
// 为什么需要它：上游只给合并后的总额，不给分项到期时间。
//   - WorkBuddy 的 user-resource 每个套餐自带 CycleEndTime，所以能在
//     SetCreditsDetailed 里直接算出 expiring/urgent（原有路径，未改动）。
//   - Qoder 的 /api/v2/quota/usage 只返回 userQuota.remaining + addOnQuota.remaining
//     与**一个**全局 expiresAt（实测为 9999 年 = 不过期）。每天领的 100 Credits
//     各自 30 天有效，上游把三批合并成一个 300，拿不到「哪一批什么时候过期」。
//     于是 expiring 恒为 0，快过期优先对 Qoder 完全失效——先到期的积分反而没人用。
//
// 本文件用本地记账补上这个缺口：每次领取落一条批次（grantId + amount + expiresAt，
// 三个字段都来自领取响应，不是我编的），消耗时按**最早到期先烧**扣减，
// creditsExpiring / creditsUrgent 由批次实时重算。
//
// 不变式（与 SetCreditsDetailed 一致，任何一处破坏都要修）：
//
//	credits >= creditsExpiring >= creditsUrgent >= 0
//
// 与 WorkBuddy 路径的关系：批次为空时本文件所有逻辑恒不生效（expiring/urgent
// 仍由上游分桶决定），因此对现有账号零行为变化。只有 Qoder 这类「上游不给分项
// 到期」的来源会写入批次。

import (
	"sort"
	"time"
)

// CreditBatch 一批按自身时间过期的积分。
type CreditBatch struct {
	GrantID   string    `json:"grant_id"`
	Amount    int64     `json:"amount"` // 本批**剩余**可花额度
	ClaimedAt time.Time `json:"claimed_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// creditBatchWindow 重算 expiring/urgent 的两级窗口。零值 = 未注入 → 不重算
// （保持与引入批次前完全一致的行为，避免默认值与 config 漂移）。
type creditBatchWindow struct {
	soon   time.Duration
	urgent time.Duration
}

// addCreditBatchLocked 登记一批刚领到的积分。grantId 已存在则忽略（上游对同一
// campaign 的 grantId 稳定，重复登记会把额度凭空翻倍）。
func (p *Pool) addCreditBatchLocked(e *entry, grantID string, amount int64, expiresAt time.Time) {
	if e == nil || grantID == "" || amount <= 0 {
		return
	}
	for _, b := range e.creditBatches {
		if b.GrantID == grantID {
			return
		}
	}
	e.creditBatches = append(e.creditBatches, CreditBatch{
		GrantID:   grantID,
		Amount:    amount,
		ClaimedAt: time.Now(),
		ExpiresAt: expiresAt,
	})
	p.pruneExpiredBatchesLocked(e, time.Now())
	p.recalcExpiringLocked(e, time.Now())
}

// pruneExpiredBatchesLocked 丢掉已过期批次。
//
// 过期批次的额度**不动 credits**：credits 是上游合并口径，上游会自行作废过期额度，
// 下一次 refreshBalance 会把 credits 校正到真实值。这里只清批次，避免用一批
// 已经作废的额度去标"快过期"。
func (p *Pool) pruneExpiredBatchesLocked(e *entry, now time.Time) {
	if e == nil || len(e.creditBatches) == 0 {
		return
	}
	kept := e.creditBatches[:0]
	for _, b := range e.creditBatches {
		if b.Amount > 0 && (b.ExpiresAt.IsZero() || b.ExpiresAt.After(now)) {
			kept = append(kept, b)
		}
	}
	e.creditBatches = kept
}

// consumeBatchesFIFO 按最早到期先烧，从批次里扣掉 want，返回实际扣减量。
//
// 为什么 FIFO：先到期的先用才能避免作废；同到期时间时按登记先后（稳定序）。
// 扣减只作用在批次上，credits 由调用方同步扣（两者口径必须一致，见 SyncCredits）。
func (p *Pool) consumeBatchesFIFO(e *entry, want int64) int64 {
	if e == nil || want <= 0 || len(e.creditBatches) == 0 {
		return 0
	}
	batches := make([]CreditBatch, len(e.creditBatches))
	copy(batches, e.creditBatches)
	sort.SliceStable(batches, func(i, j int) bool {
		if !batches[i].ExpiresAt.Equal(batches[j].ExpiresAt) {
			return batches[i].ExpiresAt.Before(batches[j].ExpiresAt)
		}
		return batches[i].ClaimedAt.Before(batches[j].ClaimedAt)
	})
	spent := int64(0)
	for _, b := range batches {
		if spent >= want {
			break
		}
		take := want - spent
		if take > b.Amount {
			take = b.Amount
		}
		p.reduceBatchLocked(e, b.GrantID, take)
		spent += take
	}
	return spent
}

// reduceBatchLocked 把某批次剩余量减少 take（下钳 0；扣干的批次由 prune 清掉）。
func (p *Pool) reduceBatchLocked(e *entry, grantID string, take int64) {
	for i := range e.creditBatches {
		if e.creditBatches[i].GrantID != grantID {
			continue
		}
		e.creditBatches[i].Amount -= take
		if e.creditBatches[i].Amount < 0 {
			e.creditBatches[i].Amount = 0
		}
		return
	}
}

// batchTotal 未过期批次的剩余额度合计。
func (p *Pool) batchTotal(e *entry, now time.Time) int64 {
	if e == nil {
		return 0
	}
	var t int64
	for _, b := range e.creditBatches {
		if b.Amount > 0 && (b.ExpiresAt.IsZero() || b.ExpiresAt.After(now)) {
			t += b.Amount
		}
	}
	return t
}

// recalcExpiringLocked 由批次重算 creditsExpiring / creditsUrgent。
//
// 窗口未注入（soon<=0）时不改写——保持「批次只做 FIFO 记账、不改权重」的保守语义，
// 避免用一个没配置的默认窗口去给账号贴"快过期"标签。
// 批次为空时同样不改写：expiring/urgent 继续由上游分桶（SetCreditsDetailed）决定，
// WorkBuddy / global 账号的行为与引入批次前逐字一致。
func (p *Pool) recalcExpiringLocked(e *entry, now time.Time) {
	if e == nil || len(e.creditBatches) == 0 {
		return
	}
	w := p.creditWindows
	if w.soon <= 0 {
		return
	}
	var expiring, urgent int64
	soonCut := now.Add(w.soon)
	urgentCut := now.Add(w.urgent)
	for _, b := range e.creditBatches {
		if b.Amount <= 0 || b.ExpiresAt.IsZero() {
			continue // 无到期时间的批次不进快过期档
		}
		if !b.ExpiresAt.After(soonCut) {
			expiring += b.Amount
			if w.urgent > 0 && !b.ExpiresAt.After(urgentCut) {
				urgent += b.Amount
			}
		}
	}
	// 不变式：expiring 不得超过 credits（与 SetCreditsDetailed 的写入钳制同口径）。
	if expiring > e.credits {
		expiring = e.credits
	}
	if urgent > expiring {
		urgent = expiring
	}
	e.creditsExpiring = expiring
	e.creditsUrgent = urgent
}

// SetCreditBatchWindows 注入两级过期窗口（gateway 从 config 的 expiring_soon /
// expiring_urgent 传入）。与 scheduler 用的是同一对配置，保证批次重算与上游分桶
// 判定「快过期」的边界一致——两处不一致会让同一批积分被两种口径轮流标注。
func (p *Pool) SetCreditBatchWindows(soon, urgent time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creditWindows = creditBatchWindow{soon: soon, urgent: urgent}
	now := time.Now()
	for _, e := range p.byUID {
		p.recalcExpiringLocked(e, now)
	}
}

// AddCreditBatch 登记一批领取到的积分（领取成功后由 scheduler 调用）。
func (p *Pool) AddCreditBatch(uid, grantID string, amount int64, expiresAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	p.addCreditBatchLocked(e, grantID, amount, expiresAt)
	p.dirty.Store(true)
}

// SyncCredits 用上游权威总额校正账本，并重算 expiring/urgent。
//
// 两条对账规则（都只在有批次时生效）：
//  1. 上游比批次合计**少**：差值视为已被消耗，按 FIFO 从最早到期批次扣减——上游
//     不会因为我们的扣减而变，但我们的批次必须跟上真实消耗，否则会一直虚报"有快过期积分"。
//     仍扣不到目标时（长期额度也被花了），把剩余缺口从最大批次削平，保持合计 ≤ 上游。
//  2. 上游比批次合计**多**：多出的部分是订阅等长期额度，不进批次，因此不会被
//     标成快过期（正确：它不过期）。
//
// credits 一律取上游值（authoritative）。
func (p *Pool) SyncCredits(uid string, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	if credits < 0 {
		credits = 0
	}
	now := time.Now()
	p.pruneExpiredBatchesLocked(e, now)
	if len(e.creditBatches) > 0 {
		total := p.batchTotal(e, now)
		if gap := total - credits; gap > 0 {
			// 上游已消耗：FIFO 扣批次，扣不动的缺口从最大批次削。
			spent := p.consumeBatchesFIFO(e, gap)
			if left := gap - spent; left > 0 {
				p.trimLargestBatchesLocked(e, left)
			}
		}
	}
	e.credits = credits
	p.recalcExpiringLocked(e, now)
	p.dirty.Store(true)
}

// trimLargestBatchesLocked 把批次合计再削掉 want（FIFO 已用尽仍超上游时的兜底）。
// 从最大批次开始削，保证留存的批次尽量多、到期时间信息尽量不失真。
func (p *Pool) trimLargestBatchesLocked(e *entry, want int64) {
	for want > 0 && len(e.creditBatches) > 0 {
		bi := 0
		for i := range e.creditBatches {
			if e.creditBatches[i].Amount > e.creditBatches[bi].Amount {
				bi = i
			}
		}
		b := &e.creditBatches[bi]
		take := want
		if take > b.Amount {
			take = b.Amount
		}
		b.Amount -= take
		want -= take
		if b.Amount <= 0 {
			e.creditBatches = append(e.creditBatches[:bi], e.creditBatches[bi+1:]...)
		}
	}
}

// ConsumeCreditsFIFO 扣掉一次实时消耗（credit>0 的请求成功后调用）。
//
// 与旧的「credits/expiring/urgent 同级扣减」的区别：旧做法把消耗按现有档位比例
// 摊掉，无法区分"烧的是哪一批"；批次账本下消耗明确落在最早到期的批次上，
// 这正是"快过期先用"要的结果。credits 由调用方同步扣。
func (p *Pool) ConsumeCreditsFIFO(uid string, amount int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || amount <= 0 {
		return
	}
	now := time.Now()
	p.pruneExpiredBatchesLocked(e, now)
	if len(e.creditBatches) == 0 {
		return
	}
	p.consumeBatchesFIFO(e, amount)
	p.recalcExpiringLocked(e, now)
	p.dirty.Store(true)
}

// CreditBatches 只读快照（/status 与余额面板展示用，按到期时间升序）。
func (p *Pool) CreditBatches(uid string) []CreditBatch {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok || len(e.creditBatches) == 0 {
		return nil
	}
	out := make([]CreditBatch, len(e.creditBatches))
	copy(out, e.creditBatches)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	return out
}
// batchesForPersist 落盘快照：只写还有剩余额度且未过期的批次（与 modelCosts /
// modelCooldowns 的「过期不写」同口径），避免 state.json 残留死条目。
func (p *Pool) batchesForPersist(e *entry, now time.Time) []CreditBatch {
	if e == nil {
		return nil
	}
	var out []CreditBatch
	for _, b := range e.creditBatches {
		if b.Amount > 0 && !b.ExpiresAt.IsZero() && b.ExpiresAt.After(now) {
			out = append(out, b)
		}
	}
	return out
}

// batchesFromPersist 恢复侧清洗：剔除非法条目（非正额度、零或已过期到期时间、
// 缺 grantId），grantId 去重。脏数据不得让某批积分永久占据快过期档。
func batchesFromPersist(raw []CreditBatch, now time.Time) []CreditBatch {
	var out []CreditBatch
	seen := map[string]bool{}
	for _, b := range raw {
		if len(b.GrantID) == 0 || b.Amount <= 0 {
			continue
		}
		if b.ExpiresAt.IsZero() || !b.ExpiresAt.After(now) {
			continue
		}
		if seen[b.GrantID] {
			continue
		}
		seen[b.GrantID] = true
		out = append(out, b)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}