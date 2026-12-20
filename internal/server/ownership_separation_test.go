package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"free2api/internal/auth"
	"free2api/internal/source"
)

func TestRefreshOwnerRespectsCredentialOwner(t *testing.T) {
	dir := t.TempDir()
	ledger := func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "u1", AccessToken: "wbs-tok", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}}, time.Now(), nil
	}

	own := &auth.Auth{UID: "u1", AccessToken: "f2a-tok", Domain: "www.codebuddy.cn", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	own.SetCredentialOwner("f2a")
	hOwn := NewHandler(Config{Pool: testPoolWith(own), WBLedgerPath: filepath.Join(dir, "none.json")})
	hOwn.owner = newOwnerResolver(ledger)
	if got := hOwn.refreshOwnerOf("u1"); got != ownerFree {
		t.Fatalf("f2a 自有号即使 UID 也在 wb-switch 账本里也应 owner=free，得 %q", got)
	}

	borrowed := &auth.Auth{UID: "u2", AccessToken: "wbs-tok", Domain: "www.codebuddy.cn", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	borrowed.SetCredentialOwner("wb-switch")
	hBorrow := NewHandler(Config{Pool: testPoolWith(borrowed), WBLedgerPath: filepath.Join(dir, "none.json")})
	hBorrow.owner = newOwnerResolver(ledger)
	if got := hBorrow.refreshOwnerOf("u2"); got != ownerExternal {
		t.Fatalf("wb-switch 借用号应 owner=external（永不由 F2A 刷新），得 %q", got)
	}
}

func TestAutosyncWBSwitchNeverOverridesF2AOwnedSameUID(t *testing.T) {
	dir := t.TempDir()
	own := &auth.Auth{UID: "u1", AccessToken: "f2a-tok", Domain: "www.codebuddy.cn", ExpiresAt: 1000000000}
	own.SetCredentialOwner("f2a")
	p := testPoolWith(own)
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "wbs-new")})
	r := newAutosyncRunner(h, 0)
	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "wbs-new", RefreshToken: "wbs-rt", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if r.written != 0 && r.skipped != 1 {
		t.Fatalf("written=%d skipped=%d，wb-switch 不得覆盖 F2A 自有同 UID 凭证", r.written, r.skipped)
	}
	if got := p.AuthByUID("u1").AccessTokenValue(); got != "f2a-tok" {
		t.Fatalf("池内 F2A 自有凭证被覆盖了：%q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "workbuddy-u1.json")); err == nil {
		t.Fatal("不应为 wb-switch 副本写文件")
	}
}

func TestAutosyncMarksBorrowedCredentialOwner(t *testing.T) {
	dir := t.TempDir()
	legacy := &auth.Auth{UID: "u1", AccessToken: "wbs-tok", Domain: "www.codebuddy.cn", ExpiresAt: 2000000000}
	p := testPoolWith(legacy)
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "wbs-tok")})
	r := newAutosyncRunner(h, 0)
	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "wbs-tok", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	path := filepath.Join(dir, "workbuddy-u1.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("未写出借用凭证文件: %v", err)
	}
	var flat source.Flat
	if err := json.Unmarshal(raw, &flat); err != nil {
		t.Fatal(err)
	}
	if flat.CredentialOwner != "wb-switch" {
		t.Fatalf("credential_owner=%q want wb-switch", flat.CredentialOwner)
	}
	parsed, err := auth.Parse(raw)
	if err != nil || parsed.CredentialOwner() != "wb-switch" {
		t.Fatalf("Parse credential_owner=%q err=%v", parsed.CredentialOwner(), err)
	}
}

func TestLoginFlatCarriesF2AOwner(t *testing.T) {
	raw, _ := json.Marshal(source.Flat{UID: "u1", AccessToken: "tok", CredentialOwner: "f2a", Producer: "workbuddy"})
	a, err := auth.Parse(raw)
	if err != nil || a.CredentialOwner() != "f2a" {
		t.Fatalf("credential_owner=%q err=%v", a.CredentialOwner(), err)
	}
}
