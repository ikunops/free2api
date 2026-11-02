package pool

// creditbatch_test.go 锚定批次账本的四个关键行为：
//  1. 同 grantId 重复登记不得翻倍（上游重试/重放在所难免）；
//  2. 消耗必须落在**最早到期**的批次上（否则先到期的积分白作废）；
//  3. expiring/urgent 由批次重算，且始终满足 credits >= expiring >= urgent；
//  4. 上游权威总额变小时要按 FIFO 追平批次，避免虚报「有快过期积分」。

import (
	"testing"
	"time"

	"free2api/internal/auth"
)

func newBatchPool(t *testing.T, soon, urgent time.Duration) *Pool {
	t.Helper()
	p := New("")
	p.Add(&auth.Auth{UID: "q1"})
	p.SetCreditBatchWindows(soon, urgent)
	return p
}

func TestCreditBatchFIFO(t *testing.T) {
	p := newBatchPool(t, 30*24*time.Hour, 7*24*time.Hour)
	now := time.Now()
	// 三批：A 10 天后到期、B 3 天后到期、C 20 天后到期（登记顺序故意乱序）。
	p.AddCreditBatch("q1", "A", 100, now.Add(10*24*time.Hour))
	p.AddCreditBatch("q1", "B", 100, now.Add(3*24*time.Hour))
	p.AddCreditBatch("q1", "C", 100, now.Add(20*24*time.Hour))
	p.SyncCredits("q1", 300)

	// 消耗 120：应先烧 B（100，最近到期），再烧 A 的 20。
	p.ConsumeCreditsFIFO("q1", 120)
	got := map[string]int64{}
	for _, b := range p.CreditBatches("q1") {
		got[b.GrantID] = b.Amount
	}
	if got["B"] != 0 {
		t.Errorf("B 应被优先烧完，实际剩 %d", got["B"])
	}
	if got["A"] != 80 {
		t.Errorf("A 应剩 80，实际 %d", got["A"])
	}
	if got["C"] != 100 {
		t.Errorf("C 不应被动到，实际 %d", got["C"])
	}
}

func TestCreditBatchDedupByGrantID(t *testing.T) {
	p := newBatchPool(t, 30*24*time.Hour, 7*24*time.Hour)
	exp := time.Now().Add(30 * 24 * time.Hour)
	p.AddCreditBatch("q1", "same", 100, exp)
	p.AddCreditBatch("q1", "same", 100, exp) // 重放
	total := int64(0)
	for _, b := range p.CreditBatches("q1") {
		total += b.Amount
	}
	if total != 100 {
		t.Fatalf("同 grantId 重复登记后合计 = %d，want 100", total)
	}
}

func TestCreditBatchRecalcExpiring(t *testing.T) {
	p := newBatchPool(t, 30*24*time.Hour, 7*24*time.Hour)
	now := time.Now()
	p.AddCreditBatch("q1", "urgent", 100, now.Add(3*24*time.Hour))  // 紧急档
	p.AddCreditBatch("q1", "soon", 100, now.Add(20*24*time.Hour))   // 临近档
	p.AddCreditBatch("q1", "stable", 100, now.Add(90*24*time.Hour)) // 长期
	p.SyncCredits("q1", 300)

	p.mu.RLock()
	e := p.byUID["q1"]
	credits, expiring, urgent := e.credits, e.creditsExpiring, e.creditsUrgent
	p.mu.RUnlock()

	if credits != 300 {
		t.Fatalf("credits = %d，want 300", credits)
	}
	if expiring != 200 {
		t.Errorf("expiring = %d，want 200（紧急+临近）", expiring)
	}
	if urgent != 100 {
		t.Errorf("urgent = %d，want 100", urgent)
	}
	if !(credits >= expiring && expiring >= urgent) {
		t.Fatalf("不变式被破坏: credits=%d expiring=%d urgent=%d", credits, expiring, urgent)
	}
}

func TestCreditBatchSyncWhenUpstreamShrinks(t *testing.T) {
	p := newBatchPool(t, 30*24*time.Hour, 7*24*time.Hour)
	now := time.Now()
	p.AddCreditBatch("q1", "old", 100, now.Add(5*24*time.Hour))
	p.AddCreditBatch("q1", "new", 100, now.Add(25*24*time.Hour))
	p.SyncCredits("q1", 200)

	// 上游只剩 50：说明已被消耗 150，应把最早的 old 烧完、再从 new 扣 50。
	p.SyncCredits("q1", 50)
	var total int64
	for _, b := range p.CreditBatches("q1") {
		total += b.Amount
	}
	if total != 50 {
		t.Fatalf("批次合计 = %d，want 50（与上游对齐）", total)
	}
	p.mu.RLock()
	credits, expiring, urgent := p.byUID["q1"].credits, p.byUID["q1"].creditsExpiring, p.byUID["q1"].creditsUrgent
	p.mu.RUnlock()
	if credits != 50 || expiring > credits || urgent > expiring {
		t.Fatalf("对账后状态异常: credits=%d expiring=%d urgent=%d", credits, expiring, urgent)
	}
}

func TestCreditBatchNoBatchesKeepsLegacyBehavior(t *testing.T) {
	// 没有批次时（WorkBuddy/global），SetCreditsDetailed 的分桶必须原样保留，
	// 批次逻辑不得插手——这是「对现有来源零行为变化」的锚点。
	p := New("")
	p.Add(&auth.Auth{UID: "wb"})
	p.SetCreditBatchWindows(30*24*time.Hour, 7*24*time.Hour)
	p.SetCreditsDetailed("wb", 500, 200, 100)
	p.SyncCredits("wb", 500)

	p.mu.RLock()
	e := p.byUID["wb"]
	defer p.mu.RUnlock()
	if e.creditsExpiring != 200 || e.creditsUrgent != 100 {
		t.Fatalf("无批次时不得改写上游分桶：expiring=%d urgent=%d", e.creditsExpiring, e.creditsUrgent)
	}
}

// TestCreditBatchExpiringBoundary 边界：30 天后到期不该进 14 天临近档；随着时间推进
// 进入 14 天 / 7 天窗口时必须逐级进入 expiring / urgent。这是「不误标、也不漏标」的锚点。
func TestCreditBatchExpiringBoundary(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "q1"})
	p.SetCreditBatchWindows(14*24*time.Hour, 7*24*time.Hour)

	// 用可控时刻断言，避免依赖真实时钟精度。
	now := time.Now()
	exp := now.Add(30 * 24 * time.Hour)
	p.AddCreditBatch("q1", "g1", 100, exp)
	p.SyncCredits("q1", 100)

	p.mu.RLock()
	expiring, urgent := p.byUID["q1"].creditsExpiring, p.byUID["q1"].creditsUrgent
	p.mu.RUnlock()
	if expiring != 0 || urgent != 0 {
		t.Fatalf("30 天后到期不应进 14 天档: expiring=%d urgent=%d", expiring, urgent)
	}

	// 直接把批次到期时间改到 10 天后（模拟时间推进），重算后应进临近档但不进紧急档。
	p.mu.Lock()
	p.byUID["q1"].creditBatches[0].ExpiresAt = now.Add(10 * 24 * time.Hour)
	p.recalcExpiringLocked(p.byUID["q1"], now)
	expiring = p.byUID["q1"].creditsExpiring
	urgent = p.byUID["q1"].creditsUrgent
	p.mu.Unlock()
	if expiring != 100 || urgent != 0 {
		t.Fatalf("10 天后到期应进临近档: expiring=%d urgent=%d", expiring, urgent)
	}

	// 3 天后到期 → 紧急档。
	p.mu.Lock()
	p.byUID["q1"].creditBatches[0].ExpiresAt = now.Add(3 * 24 * time.Hour)
	p.recalcExpiringLocked(p.byUID["q1"], now)
	expiring = p.byUID["q1"].creditsExpiring
	urgent = p.byUID["q1"].creditsUrgent
	p.mu.Unlock()
	if expiring != 100 || urgent != 100 {
		t.Fatalf("3 天后到期应进紧急档: expiring=%d urgent=%d", expiring, urgent)
	}
}