package pool

import (
	"testing"
	"time"

	"free2api/internal/auth"
)

// F2A 自有账号必须优先于 wb-switch 只读借来的账号；自有全部不可用时才回退借用号。
func TestPickPrefersOwnedOverBorrowed(t *testing.T) {
	own := &auth.Auth{UID: "own", AccessToken: "at-own", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	own.SetCredentialOwner("f2a")
	borrowed := &auth.Auth{UID: "wbs", AccessToken: "at-wbs", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	borrowed.SetCredentialOwner("wb-switch")
	p := New(t.TempDir())
	p.Add(own)
	p.Add(borrowed)
	for i := 0; i < 20; i++ {
		got := p.Pick("")
		if got == nil || got.UID != "own" {
			t.Fatalf("第 %d 次 pick=%v，应恒先选 F2A 自有号", i, got)
		}
	}
	p.Disable("own", "test")
	got := p.Pick("")
	if got == nil || got.UID != "wbs" {
		t.Fatalf("自有号不可用时应回退借用号，得 %v", got)
	}
}
