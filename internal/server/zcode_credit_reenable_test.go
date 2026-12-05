
// zcode_credit_reenable_test.go 锚定：ZCode 套餐余额（token）> 0 时必须能解开
// CoolHard（余额不足）硬冷却。
//
// 回归背景：ZCode 的余额只能从 /admin/credits 那条链路（套餐 balances）读到，
// 而该链路此前只填展示行、从不写回号池。结果池里 credits 恒 0，
// Cooldown(CoolHard) 设到次日 04:00 后，ReenableIfCredits 永远等不到 remain>0，
// 账号即使有 3 亿 token 也被一直标「冷却中」。真实事故：旅行者9229 有 3e8 可用
// token，却显示「剩余 1.7 小时 · 余额不足，等待签到恢复」。
package server

import (
	"testing"
	"time"

	"free2api/internal/auth"
	"free2api/internal/pool"
)

func TestZCodePositiveBalanceClearsHardCooldown(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "zcode-test"})
	// 模拟上游回 1113 后的硬冷却（等签到恢复）。
	p.CooldownUntilTomorrow4AM("zcode-test", "余额不足，等待签到恢复")
	if st := statusOfUID(t, p, "zcode-test"); !st.Cooling {
		t.Fatalf("前置条件失败：应处于冷却中")
	}

	// 读到套餐余额 3e8 → 必须解冻。
	p.ReenableIfCredits("zcode-test", 300_000_000)

	st := statusOfUID(t, p, "zcode-test")
	if st.Cooling {
		t.Fatalf("余额>0 后仍冷却：cool_kind=%s", st.CoolKind)
	}
	if st.Credits != 300_000_000 {
		t.Fatalf("credits = %d，want 300000000", st.Credits)
	}
}

// statusOfUID 从池快照里取指定账号状态。
func statusOfUID(t *testing.T, p *pool.Pool, uid string) pool.Status {
	t.Helper()
	for _, s := range p.List() {
		if s.UID == uid {
			return s
		}
	}
	t.Fatalf("池里找不到 %s", uid)
	return pool.Status{}
}

// 防止 time 未使用（不同 Go 版本对未使用 import 报错）。
var _ = time.Second
// TestZCodeBalanceDoesNotClearBreaker 边界：余额>0 只能清「余额不足」硬冷却，
// 不能清熔断。熔断代表「连续 5xx/空流」这类上游故障信号，余额恢复不证明 chat
// 通道已恢复；清掉会让刚熔断的号立刻被重新选中、再次踩雷。
// 真实场景：旅行者9229 有 3e8 token，但 zcode start 端连续返回空流触发熔断，
// 余额写回后必须仍然保持熔断直到 breakerUntil 过期。
func TestZCodeBalanceDoesNotClearBreaker(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "zcode-b"})
	// 构造熔断：连续失败达到阈值。
	p.SetBreaker(1, time.Hour, time.Hour)
	p.NoteError("zcode-b")
	if st := statusOfUID(t, p, "zcode-b"); st.BreakerUntil.IsZero() {
		t.Fatalf("前置条件失败：应已熔断")
	}

	p.ReenableIfCredits("zcode-b", 300_000_000)

	st := statusOfUID(t, p, "zcode-b")
	if st.BreakerUntil.IsZero() {
		t.Fatalf("余额>0 不应清除熔断")
	}
	if st.Credits != 300_000_000 {
		t.Fatalf("credits 仍应写入: %d", st.Credits)
	}
}
