package server

import (
	"errors"
	"testing"
	"time"

	"free2api/internal/auth"
)

// TestOwnerOf 账本里有该号 → external；没有 → free。
func TestOwnerOf(t *testing.T) {
	ledger := []autosyncAccount{{UID: "in-ledger"}, {UID: "other"}}
	o := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return ledger, time.Now(), nil
	})
	if got := o.ownerOf("in-ledger"); got != ownerExternal {
		t.Errorf("账本内的号 owner=%q want external", got)
	}
	if got := o.ownerOf("not-in-ledger"); got != ownerFree {
		t.Errorf("账本外的号 owner=%q want free", got)
	}
	if got := o.ownerOf(""); got != ownerFree {
		t.Errorf("空 uid owner=%q want free", got)
	}
}

// TestOwnerLedgerMissingIsFree 账本文件不存在（没装/已卸载 wb-switch）→ free，
// 且不算读失败（「有没有 switch 都正常」的基础态）。
func TestOwnerLedgerMissingIsFree(t *testing.T) {
	o := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return nil, time.Time{}, nil
	})
	if got := o.ownerOf("any"); got != ownerFree {
		t.Errorf("账本不存在时 owner=%q want free", got)
	}
}

// TestOwnerLedgerErrorKeepsLastSnapshot 读失败但之前成功读过 → 沿用上次快照，
// 不能把账本里的号判成 free（否则网关抢刷）。
func TestOwnerLedgerErrorKeepsLastSnapshot(t *testing.T) {
	fail := false
	o := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		if fail {
			return nil, time.Now(), errors.New("partial write")
		}
		return []autosyncAccount{{UID: "in-ledger"}}, time.Now(), nil
	})
	if got := o.ownerOf("in-ledger"); got != ownerExternal {
		t.Fatalf("首次读取 owner=%q want external", got)
	}
	fail = true
	o.fetched = time.Time{} // 强制重读
	if got := o.ownerOf("in-ledger"); got != ownerExternal {
		t.Errorf("读失败后 owner=%q want external（沿用上次快照）", got)
	}
}

// TestOwnerLedgerUnreadableWithoutSnapshotIsExternal 从未成功读过且账本存在但读不了
// → 保守按 external（不抢刷），等可读后自动恢复。
func TestOwnerLedgerUnreadableWithoutSnapshotIsExternal(t *testing.T) {
	o := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return nil, time.Now(), errors.New("corrupt")
	})
	if got := o.ownerOf("any"); got != ownerExternal {
		t.Errorf("账本存在但读不了时 owner=%q want external（保守不刷）", got)
	}
}

// TestOwnerLedgerStaleTakesOver 账本久未更新（wb-switch 已不用）→ 网关接管。
func TestOwnerLedgerStaleTakesOver(t *testing.T) {
	old := time.Now().Add(-10 * 24 * time.Hour)
	o := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "in-ledger"}}, old, nil
	})
	o.staleAfter = 7 * 24 * time.Hour
	if got := o.ownerOf("in-ledger"); got != ownerFree {
		t.Errorf("账本陈旧时 owner=%q want free（网关接管）", got)
	}
	// staleAfter<=0 = 关闭陈旧接管：账本存在就仍按 external。
	o2 := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "in-ledger"}}, old, nil
	})
	if got := o2.ownerOf("in-ledger"); got != ownerExternal {
		t.Errorf("关闭陈旧接管时 owner=%q want external", got)
	}
}

// TestOwnerNilLedgerFn 未注入 ledgerFn（测试形态）→ 全部 free。
func TestOwnerNilLedgerFn(t *testing.T) {
	o := newOwnerResolver(nil)
	if got := o.ownerOf("any"); got != ownerFree {
		t.Errorf("无 ledgerFn 时 owner=%q want free", got)
	}
}

// TestOwnerNewerPoolCredentialDoesNotTakeOverActiveLedger 活跃 wb-switch 账本存在时，
// 即使池内凭证 expiry 更晚（F2A 重复登录或桌面端拿到新副本），也必须保持 external：
// 同一 UID 两份 refresh token 各自刷新仍会互踢，账本活跃期只能有一个刷新者。
// 账本不存在/陈旧（ownerOf=free）时才会走 F2A 自刷。
func TestOwnerNewerPoolCredentialDoesNotTakeOverActiveLedger(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "new", ExpiresAt: 2000000600},
		&auth.Auth{UID: "u2", Domain: "www.codebuddy.cn", AccessToken: "old", ExpiresAt: 2000000000},
	)
	h := NewHandler(Config{Pool: p})
	h.owner = newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{
			{UID: "u1", ExpiresAt: 2000000000},
			{UID: "u2", ExpiresAt: 2000000000},
		}, time.Now(), nil
	})
	if got := h.refreshOwnerOf("u1"); got != ownerExternal {
		t.Errorf("活跃账本内即使池内凭证更新的 u1 也必须 owner=external，得 %q", got)
	}
	if got := h.refreshOwnerOf("u2"); got != ownerExternal {
		t.Errorf("账本内 u2 owner=%q want external", got)
	}
}

// TestOwnerHasActiveLedger 活跃账本/读不到账本时阻止 F2A WorkBuddy 登录；
// 账本缺失或陈旧时恢复 F2A 自主登录。
func TestOwnerHasActiveLedger(t *testing.T) {
	now := time.Now()
	active := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "u1"}}, now, nil
	})
	if !active.hasActiveLedger() {
		t.Fatal("有账号的活跃账本应判 active")
	}
	unreadable := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return nil, now, errors.New("corrupt")
	})
	if !unreadable.hasActiveLedger() {
		t.Fatal("账本存在但读不了时应保守判 active")
	}
	absent := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return nil, time.Time{}, nil
	})
	if absent.hasActiveLedger() {
		t.Fatal("账本不存在时应判非 active")
	}
	stale := newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "u1"}}, now.Add(-10 * 24 * time.Hour), nil
	})
	stale.staleAfter = 7 * 24 * time.Hour
	if stale.hasActiveLedger() {
		t.Fatal("账本陈旧接管后应判非 active")
	}
}

// TestShouldRefreshTokenNoResolver 无控制面/无归属记录：无法证明自己是唯一 Writer，一律保守只读。
func TestShouldRefreshTokenNoResolver(t *testing.T) {
	h := &Handler{}
	if h.ShouldRefreshToken("any") {
		t.Error("无 ownership 控制面时应保守拒绝刷新")
	}
}

// TestShouldRefreshTokenWithOwner 账本内与账本外（无控制面记录）都不允许本实例刷新。
func TestShouldRefreshTokenWithOwner(t *testing.T) {
	h := &Handler{owner: newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "ext"}}, time.Now(), nil
	})}
	if h.ShouldRefreshToken("ext") {
		t.Error("账本内的号不应允许本实例刷新")
	}
	if h.ShouldRefreshToken("free-one") {
		t.Error("没有 ownership 归属记录的号（旧凭证/拷贝凭证）应按 reader 只读")
	}
}
