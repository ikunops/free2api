package server

import (
	"testing"

	"free2api/internal/auth"
	"free2api/internal/upstream"
)

// TestSyncWBSwitchReloginMarks wb-switch 账本 needs_relogin 要映射到号池 credential_invalid；
// 账本清标记/缺失时撤掉自己打的标记，但不误清 401 体检写的原因。
func TestSyncWBSwitchReloginMarks(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "t1"},
		&auth.Auth{UID: "u2", Domain: "www.codebuddy.cn", AccessToken: "t2"},
	)
	h := NewHandler(Config{Pool: p})

	h.syncWBSwitchReloginMarks([]autosyncAccount{
		{UID: "u1", NeedsRelogin: true},
		{UID: "u2"},
	}, true)
	if st, _ := p.Status("u1"); !st.CredentialInvalid {
		t.Fatal("u1 needs_relogin 应标 credential_invalid")
	}
	if st, _ := p.Status("u2"); st.CredentialInvalid {
		t.Fatal("u2 不应被标失效")
	}
	total, healthy, cooling, disabled, _ := p.CountsDetailed()
	if total != 2 || healthy != 1 || cooling != 0 || disabled != 1 {
		t.Fatalf("CountsDetailed = (%d,%d,%d,%d) want (2,1,0,1)", total, healthy, cooling, disabled)
	}
	if got := p.Pick(""); got == nil || got.UID != "u2" {
		t.Fatalf("应只剩 u2 可选，got %+v", got)
	}

	// u2 被 401 标失效（非 wb-switch 原因）：账本缺失清标记时不能误清它
	p.SetCredentialInvalid("u2", true, "上游 401：登录态已失效")
	h.syncWBSwitchReloginMarks(nil, false)
	if st, _ := p.Status("u1"); st.CredentialInvalid {
		t.Fatal("账本不活跃时应撤掉 wb-switch 打的标记")
	}
	if st, _ := p.Status("u2"); !st.CredentialInvalid {
		t.Fatal("不应误清非 wb-switch 来源的失效标记")
	}
	// 账本仍是 needs_relogin 但已无 access_token（只剩标记）也要生效
	if st, _ := p.Status("u1"); st.CredentialInvalid {
		t.Fatal("u1 应已清除")
	}
	h.syncWBSwitchReloginMarks([]autosyncAccount{{UID: "u1", NeedsRelogin: true}}, true)
	if st, _ := p.Status("u1"); !st.CredentialInvalid {
		t.Fatal("账本标 needs_relogin 时即使哨兵凭证为空也应标失效")
	}
}

// TestSyncWBSwitchReloginMarksAuthoritativeOverNewerPoolCredential 活跃 wb-switch 账本是
// WorkBuddy 凭据唯一权威：即使 auths 里残留一份 expiry 更晚/凭据不同的副本（F2A 重复登录
// 或桌面端快照），只要账本标记该 UID needs_relogin，也必须按账本标失效并阻止使用/抢刷，
// 必须在 WB-Switch-Plus 重新登录（或账本陈旧/消失后 F2A 才接管）。
func TestSyncWBSwitchReloginMarksAuthoritativeOverNewerPoolCredential(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "new-token-u1", ExpiresAt: 2000000600},
		&auth.Auth{UID: "u2", Domain: "www.codebuddy.cn", AccessToken: "old-token-u2", ExpiresAt: 2000000000},
	)
	h := NewHandler(Config{Pool: p})
	accs := []autosyncAccount{
		{UID: "u1", AccessToken: "old-token-u1", ExpiresAt: 2000000000, NeedsRelogin: true},
		{UID: "u2", AccessToken: "old-token-u2", ExpiresAt: 2000000000, NeedsRelogin: true},
	}
	p.SetCredentialInvalid("u1", true, wbReloginInvalidPrefix)
	h.syncWBSwitchReloginMarks(accs, true)
	if st, _ := p.Status("u1"); !st.CredentialInvalid {
		t.Fatalf("活跃账本标 needs_relogin 时，即使池内副本更新也必须标失效：%+v", st)
	}
	if st, _ := p.Status("u2"); !st.CredentialInvalid {
		t.Fatal("u2 应标失效")
	}
	// 账本缺失/陈旧 → 撤销 wb-switch 来源的失效标记，F2A 自己的副本可重新使用。
	h.syncWBSwitchReloginMarks(nil, false)
	if st, _ := p.Status("u1"); st.CredentialInvalid {
		t.Fatalf("账本不活跃后应撤掉标记：%+v", st)
	}
}

// TestPlain401MarksCredentialInvalid 裸 401（无 12153/业务码，落到 ErrClient）也要标
// credential_invalid：与体检 401 对齐，账号不再显示“可用”。
func TestPlain401MarksCredentialInvalid(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "t1", ExpiresAt: 2000000000})
	h := NewHandler(Config{Pool: p})
	// 先确保不会 ref link 之类影响：直接喂 applyErrorPolicy
	h.applyErrorPolicy("u1", upstream.ErrClient, "<html>401 Authorization Required</html>", "glm-5.3-flash",
		&upstream.Error{Kind: upstream.ErrClient, Status: 401, Msg: "401 Authorization Required"})
	st, _ := p.Status("u1")
	if !st.CredentialInvalid {
		t.Fatalf("裸 401 应标 credential_invalid，got %+v", st)
	}
	if st.Disabled {
		t.Fatalf("裸 401 不应直接 disable（用 credential_invalid 自动恢复），got %+v", st)
	}
	if got := p.Pick(""); got != nil {
		t.Fatalf("标失效后不应再被选中，got %+v", got)
	}
}
