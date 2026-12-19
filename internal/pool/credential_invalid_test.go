package pool

import (
	"testing"

	"free2api/internal/auth"
)

// TestCredentialInvalidExcludedAndRecoversOnNewToken 上游判失效（credential_invalid）
// 的号必须退出选号且计入不可用；同一旧令牌同步不恢复，换新令牌自动恢复可选。
func TestCredentialInvalidExcludedAndRecoversOnNewToken(t *testing.T) {
	withNoPickGap(t)
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })

	p := New("")
	p.Add(&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "tok-old"})
	p.SetCredentialInvalid("u1", true, "上游 401：登录态已失效")

	if got := p.Pick(""); got != nil {
		t.Fatalf("credential_invalid 的号不应被选中，got %+v", got)
	}
	if uids := p.AvailableUIDs(); len(uids) != 0 {
		t.Fatalf("AvailableUIDs 不应包含失效号，got %v", uids)
	}
	if p.ServableNow() {
		t.Fatal("只有失效号时 ServableNow 应为 false")
	}
	total, healthy, cooling, disabled, _ := p.CountsDetailed()
	if total != 1 || healthy != 0 || cooling != 0 || disabled != 1 {
		t.Fatalf("CountsDetailed = (%d,%d,%d,%d) want (1,0,0,1)", total, healthy, cooling, disabled)
	}

	// 同一旧令牌再同步一次：不恢复（凭证没换，失效判定仍有效）
	p.Add(&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "tok-old"})
	if st, _ := p.Status("u1"); !st.CredentialInvalid {
		t.Fatal("同一令牌 upsert 不应清除 credential_invalid")
	}

	// 重登后换了新令牌：自动恢复可选
	p.Add(&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "tok-new"})
	st, _ := p.Status("u1")
	if st.CredentialInvalid || st.CredentialReason != "" {
		t.Fatalf("新令牌到达后应清除 credential_invalid，got %+v", st)
	}
	if got := p.Pick(""); got == nil || got.UID != "u1" {
		t.Fatalf("新令牌后应恢复选中，got %+v", got)
	}
}

// TestNoteSuccessClearsCredentialInvalid 一次真实成功即可证明凭证有效，清掉失效标记。
func TestNoteSuccessClearsCredentialInvalid(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "tok"})
	p.SetCredentialInvalid("u1", true, "上游 401")
	p.NoteSuccess("u1")
	if st, _ := p.Status("u1"); st.CredentialInvalid {
		t.Fatalf("NoteSuccess 应清除 credential_invalid，got %+v", st)
	}
}