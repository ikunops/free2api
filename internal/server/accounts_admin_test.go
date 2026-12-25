package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"free2api/internal/pool"
	"free2api/internal/source"
)

func writeCredFlat(t *testing.T, dir, name, uid string) string {
	t.Helper()
	raw, err := json.Marshal(source.Flat{
		UID: uid, AccessToken: "tok-" + uid, RefreshToken: "rt-" + uid,
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
		Domain:    "www.codebuddy.cn", Realm: "cn", Producer: source.ProducerWorkbuddy,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newAccountsTestHandler(t *testing.T, dir string) (*Handler, *pool.Pool) {
	t.Helper()
	p := pool.New(filepath.Join(dir, "state.json"))
	p.RescanAuthDir(dir)
	h := NewHandler(Config{Pool: p, AuthDir: dir, AdminEnabled: true})
	return h, p
}

func doAccountJSON(t *testing.T, h *Handler, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode response: %v body=%s", err, rec.Body)
		}
	}
	return rec, out
}

func TestAdminAccountNoteRoute(t *testing.T) {
	dir := t.TempDir()
	writeCredFlat(t, dir, source.AuthFileName("u1"), "u1")
	h, p := newAccountsTestHandler(t, dir)

	rec, out := doAccountJSON(t, h, "POST", "/admin/accounts/u1/note", `{"note":"  主号  "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("note code=%d body=%s", rec.Code, rec.Body)
	}
	if out["note"] != "主号" {
		t.Fatalf("response note=%v want 主号", out["note"])
	}
	if st, _ := p.Status("u1"); st.Note != "主号" {
		t.Fatalf("pool note=%q want 主号", st.Note)
	}

	// 空体 = 清除备注
	rec, out = doAccountJSON(t, h, "POST", "/admin/accounts/u1/note", "")
	if rec.Code != http.StatusOK || out["note"] != "" {
		t.Fatalf("clear note code=%d out=%v", rec.Code, out)
	}
	// 非法 JSON 不静默清备注
	rec, _ = doAccountJSON(t, h, "POST", "/admin/accounts/u1/note", `{"note":`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid json code=%d want 400", rec.Code)
	}
	// 不在池里的账号 404（路由已注册，应返回 JSON 信封）
	rec, _ = doAccountJSON(t, h, "POST", "/admin/accounts/missing/note", `{"note":"x"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing account code=%d want 404", rec.Code)
	}
}

func TestAdminAccountDeleteRemovesFilesPoolAndOrigin(t *testing.T) {
	dir := t.TempDir()
	f1 := writeCredFlat(t, dir, source.AuthFileName("u1"), "u1")
	f2 := writeCredFlat(t, dir, "workbuddy-old-u1.json", "u1")
	writeCredFlat(t, dir, source.AuthFileName("u2"), "u2")
	reg := source.LoadRegistry(dir)
	if err := reg.Mark(map[string]source.Origin{
		"u1": {Method: source.MethodFile, Producer: source.ProducerWorkbuddy},
		"u2": {Method: source.MethodFile, Producer: source.ProducerWorkbuddy},
	}); err != nil {
		t.Fatal(err)
	}
	h, p := newAccountsTestHandler(t, dir)

	rec, out := doAccountJSON(t, h, "DELETE", "/admin/accounts/u1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete code=%d body=%s", rec.Code, rec.Body)
	}
	if out["removed"] != true || out["still_in_pool"] != false {
		t.Fatalf("delete response=%v want removed=true still_in_pool=false", out)
	}
	for _, f := range []string{f1, f2} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("凭证文件未删除: %s (err=%v)", f, err)
		}
	}
	if _, ok := p.Status("u1"); ok {
		t.Error("删除后 u1 仍在号池里")
	}
	if _, ok := p.Status("u2"); !ok {
		t.Error("同一 auths 目录里的 u2 不应被误删")
	}
	got := source.LoadRegistry(dir)
	if _, ok := got.Get("u1"); ok {
		t.Error("来源台账仍残留已删除账号 u1")
	}
	if _, ok := got.Get("u2"); !ok {
		t.Error("来源台账不应误删 u2")
	}
	if !isAccountDeleted(dir, "u1") {
		t.Error("删除后应写入自动回流抑制名单")
	}

	// 删除不可逆：autosync 下一轮看到抑制名单必须跳过，不能把号自动导回来。
	r := newAutosyncRunner(h, 0)
	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "new-tok", Domain: "www.codebuddy.cn",
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix(), Producer: source.ProducerWorkbuddy,
	})
	if _, err := os.Stat(f1); !os.IsNotExist(err) {
		t.Fatalf("autosync 不应复活已删除账号，但文件又出现了: %s", f1)
	}
	if _, ok := p.Status("u1"); ok {
		t.Fatal("autosync 不应把已删除账号写回号池")
	}
}

func TestAdminAccountDeleteErrors(t *testing.T) {
	dir := t.TempDir()
	writeCredFlat(t, dir, source.AuthFileName("u1"), "u1")
	h, _ := newAccountsTestHandler(t, dir)

	rec, _ := doAccountJSON(t, h, "DELETE", "/admin/accounts/missing", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing delete code=%d want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "not_found") {
		t.Fatalf("missing delete body=%s want JSON not_found", rec.Body)
	}
}

func TestClearDeletedAccounts(t *testing.T) {
	dir := t.TempDir()
	if err := markAccountDeleted(dir, "u1"); err != nil {
		t.Fatal(err)
	}
	if !isAccountDeleted(dir, "u1") {
		t.Fatal("mark 后应命中抑制名单")
	}
	if err := clearDeletedAccounts(dir, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	if isAccountDeleted(dir, "u1") {
		t.Fatal("clear 后不应再命中抑制名单")
	}
}
