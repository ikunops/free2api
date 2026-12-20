package server

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"free2api/internal/auth"
)

func fakeJWTWithSID(sid string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sid":"` + sid + `","session_state":"` + sid + `"}`))
	return "eyJhbGciOiJub25lIn0." + payload + ".sig"
}

func TestUpdateWBSwitchLedgerArrayClearsReloginAndPreservesFields(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "accounts.json")
	seed := `[
  {
    "uid": "u1",
    "nickname": "账号一",
    "domain": "www.codebuddy.cn",
    "access_token": "old-at",
    "refresh_token": "old-rt",
    "expiresAt": 2000000000000,
    "refreshExpiresAt": 2000172799000,
    "needs_relogin": true,
    "needs_relogin_reason": "12153 revoked",
    "token_type": "Bearer",
    "custom_keep": "yes",
    "auth_raw": {"accessToken": "old-at", "refreshToken": "old-rt", "expiresIn": 2419200, "refreshExpiresIn": 2591999, "sessionState": "keep-me", "tokenType": "Bearer"}
  },
  {"uid": "u2", "access_token": "other-at", "refresh_token": "other-rt", "expiresAt": 2000000000000, "needs_relogin": true}
]`
	if err := os.WriteFile(p, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := updateWBSwitchLedger(p, []wbLedgerCredential{{
		UID: "u1", AccessToken: "new-at", RefreshToken: "new-rt", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000600, ExpiresIn: 2419200, RefreshExpiresIn: 2591999,
		TokenType: "Bearer", Scope: "acr offline_access",
	}})
	if err != nil || n != 1 {
		t.Fatalf("update = (%d,%v), want (1,nil)", n, err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("updated ledger not array json: %v", err)
	}
	e := arr[0]
	if e["access_token"] != "new-at" || e["refresh_token"] != "new-rt" {
		t.Fatalf("token not updated: %+v", e)
	}
	if e["needs_relogin"] != false || e["needs_relogin_reason"] != "" {
		t.Fatalf("relogin flag not cleared: %+v", e)
	}
	if got := int64(e["expiresAt"].(float64)); got != 2000000600000 {
		t.Fatalf("expiresAt = %d", got)
	}
	if got := int64(e["refreshExpiresAt"].(float64)); got != 2000000600000+(2591999-2419200)*1000 {
		t.Fatalf("refreshExpiresAt = %d", got)
	}
	if e["custom_keep"] != "yes" || e["nickname"] != "账号一" {
		t.Fatalf("unknown fields lost: %+v", e)
	}
	ar, _ := e["auth_raw"].(map[string]any)
	if ar == nil || ar["accessToken"] != "new-at" || ar["refreshToken"] != "new-rt" ||
		ar["sessionState"] != "keep-me" || ar["scope"] != "acr offline_access" {
		t.Fatalf("auth_raw not updated/preserved: %+v", ar)
	}
	if e2 := arr[1]; e2["access_token"] != "other-at" || e2["needs_relogin"] != true {
		t.Fatalf("untouched entry changed: %+v", e2)
	}
}

func TestUpdateWBSwitchLedgerObjectShapeAndNoDowngrade(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "accounts.json")
	seed := `{"0":{"uid":"u1","access_token":"old","refresh_token":"oldrt","expiresAt":2000000000000,"needs_relogin":true},
"1":{"uid":"u2","access_token":"newer","refresh_token":"rt2","expiresAt":3000000000000,"needs_relogin":false}}`
	if err := os.WriteFile(p, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := updateWBSwitchLedger(p, []wbLedgerCredential{
		{UID: "u1", AccessToken: "new-u1", RefreshToken: "new-rt1", ExpiresAt: 2000000600},
		// 尝试用更旧凭证覆盖更晚的账本条目：必须拒绝降级
		{UID: "u2", AccessToken: "older-u2", RefreshToken: "old-rt2", ExpiresAt: 2999999000},
	})
	if err != nil || n != 1 {
		t.Fatalf("update = (%d,%v), want (1,nil)", n, err)
	}
	raw, _ := os.ReadFile(p)
	var obj map[string]map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("updated ledger not object json: %v", err)
	}
	if obj["0"]["access_token"] != "new-u1" || obj["0"]["needs_relogin"] != false {
		t.Fatalf("u1 not updated: %+v", obj["0"])
	}
	if obj["1"]["access_token"] != "newer" {
		t.Fatalf("u2 was downgraded: %+v", obj["1"])
	}
}

func TestSyncNewerPoolCredsToWBLedgerSkipsInvalid(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "accounts.json")
	seed := `[
 {"uid":"u1","access_token":"old-u1","refresh_token":"old-rt1","expiresAt":2000000000000,"needs_relogin":true},
 {"uid":"u2","access_token":"old-u2","refresh_token":"old-rt2","expiresAt":2000000000000,"needs_relogin":true},
 {"uid":"u3","access_token":"same-u3","refresh_token":"rt3","expiresAt":2000000600000,"needs_relogin":false}
]`
	if err := os.WriteFile(p, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	pool := testPoolWith(
		&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "new-u1", RefreshToken: "new-rt1", ExpiresAt: 2000000600},
		&auth.Auth{UID: "u2", Domain: "www.codebuddy.cn", AccessToken: "dead-u2", RefreshToken: "dead-rt2", ExpiresAt: 2000000600},
		&auth.Auth{UID: "u3", Domain: "www.codebuddy.cn", AccessToken: "same-u3", RefreshToken: "rt3", ExpiresAt: 2000000600},
	)
	pool.SetCredentialInvalid("u2", true, "上游 401")
	h := NewHandler(Config{Pool: pool})
	accs := []autosyncAccount{
		{UID: "u1", AccessToken: "old-u1", ExpiresAt: 2000000000, NeedsRelogin: true},
		{UID: "u2", AccessToken: "old-u2", ExpiresAt: 2000000000, NeedsRelogin: true},
		{UID: "u3", AccessToken: "same-u3", ExpiresAt: 2000000600},
	}
	n, err := h.syncNewerPoolCredsToWBLedger(p, accs)
	if err != nil || n != 1 {
		t.Fatalf("sync = (%d,%v), want (1,nil)", n, err)
	}
	raw, _ := os.ReadFile(p)
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatal(err)
	}
	if arr[0]["access_token"] != "new-u1" || arr[0]["needs_relogin"] != false {
		t.Fatalf("u1 newer valid pool credential should be written back: %+v", arr[0])
	}
	if arr[1]["access_token"] != "old-u2" || arr[1]["needs_relogin"] != true {
		t.Fatalf("invalid pool credential must not be written back: %+v", arr[1])
	}
	if arr[2]["access_token"] != "same-u3" || arr[2]["needs_relogin"] != false {
		t.Fatalf("u3 should stay untouched: %+v", arr[2])
	}
	// 第二轮已一致，不应重复写
	if n2, err := h.syncNewerPoolCredsToWBLedger(p, accs); err != nil || n2 != 0 {
		t.Fatalf("second sync = (%d,%v), want (0,nil)", n2, err)
	}
}

func TestWBSessionStateRepairAndLoginForceOverwrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "accounts.json")
	tok := fakeJWTWithSID("new-sid-1")
	seed := `[{"uid":"u1","access_token":"` + tok + `","refresh_token":"rt1","expiresAt":2000000600000,"needs_relogin":false,"auth_raw":{"accessToken":"` + tok + `","refreshToken":"rt1","sessionState":"old-sid-1"}}]`
	if err := os.WriteFile(p, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	pool := testPoolWith(&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: tok, RefreshToken: "rt1", ExpiresAt: 2000000600})
	h := NewHandler(Config{Pool: pool, WBLedgerPath: p})
	// 同令牌、同过期时间，仅 auth_raw.sessionState 还是旧会话 → autosync 必须修复
	accs := []autosyncAccount{{UID: "u1", AccessToken: tok, ExpiresAt: 2000000600, WBSessionState: "old-sid-1"}}
	n, err := h.syncNewerPoolCredsToWBLedger(p, accs)
	if err != nil || n != 1 {
		t.Fatalf("sessionState repair = (%d,%v), want (1,nil)", n, err)
	}
	gotNew, _, err := readWBSwitchLedger(p)
	if err != nil || len(gotNew) != 1 || gotNew[0].WBSessionState != "new-sid-1" {
		t.Fatalf("sessionState not repaired: %+v err=%v", gotNew, err)
	}

	// 登录回写必须强制覆盖：即使旧账本条目的 expiry 异常地更晚，也不能拒绝新登录会话
	newTok := fakeJWTWithSID("fresh-sid-2")
	if err := os.WriteFile(p, []byte(`[{"uid":"u1","access_token":"`+tok+`","refresh_token":"rt1","expiresAt":2100000000000,"needs_relogin":true,"needs_relogin_reason":"old","auth_raw":{"sessionState":"old-sid-1"}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.syncLoginCredentialToWBLedger("u1", "u-one", wbLedgerCredential{
		AccessToken: newTok, RefreshToken: "rt2", Domain: "www.codebuddy.cn", ExpiresAt: 2000000600,
	}); err != nil {
		t.Fatalf("login force writeback failed: %v", err)
	}
	got, _, err := readWBSwitchLedger(p)
	if err != nil || len(got) != 1 {
		t.Fatalf("read ledger after force write: %+v err=%v", got, err)
	}
	if got[0].AccessToken != newTok || got[0].NeedsRelogin || got[0].WBSessionState != "fresh-sid-2" {
		t.Fatalf("force writeback not applied: %+v", got[0])
	}
}
