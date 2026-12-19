package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"free2api/internal/auth"
)

// TestAdminAccountCheckinRoute 管理页「立即签到」不再 404：注入回调后路由可用，
// 回执带控制台 toast 用的 ok / note 字段，credits 透传。
func TestAdminAccountCheckinRoute(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999})
	var gotUID string
	h := NewHandler(Config{
		Pool: p, AdminEnabled: true,
		CheckinOne: func(ctx context.Context, uid string) (any, error) {
			gotUID = uid
			credits := int64(606)
			return struct {
				UID     string `json:"uid"`
				Status  string `json:"status"`
				Credits *int64 `json:"credits,omitempty"`
			}{UID: uid, Status: "ok", Credits: &credits}, nil
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/accounts/u1/checkin", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s want 200", w.Code, w.Body.String())
	}
	if gotUID != "u1" {
		t.Fatalf("callback uid=%q want u1", gotUID)
	}
	var m map[string]any
	if err := json.NewDecoder(w.Body).Decode(&m); err != nil {
		t.Fatalf("回执不是 JSON: %v", err)
	}
	if m["ok"] != true || m["note"] != "已签到" {
		t.Fatalf("回执缺 ok/note: %+v", m)
	}
	if m["credits"] != float64(606) {
		t.Fatalf("credits=%v want 606", m["credits"])
	}
}

// TestAdminAccountCheckinUnavailable 未注入回调（嵌入式形态）时路由注册了也明确报不可用。
func TestAdminAccountCheckinUnavailable(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", Domain: "www.codebuddy.cn"})
	h := NewHandler(Config{Pool: p, AdminEnabled: true})
	req := httptest.NewRequest(http.MethodPost, "/admin/accounts/u1/checkin", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound && w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s want 404（未注册）或 503", w.Code, w.Body.String())
	}
}

// TestAdminAccountRefreshBlockedForExternalOwner owner=external 的号手动刷新被拒（409），
// 且不会调用上游刷新——避免和 wb-switch 抢一次性 refresh_token。
func TestAdminAccountRefreshBlockedForExternalOwner(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "ext1", AccessToken: "at", RefreshToken: "rt", Domain: "www.codebuddy.cn", ExpiresAt: 1})
	up := autosyncTestUpstream(t, "never")
	h := NewHandler(Config{Pool: p, AdminEnabled: true, Upstream: up, WBLedgerPath: t.TempDir() + "/none.json"})
	// 直接构造一个 external owner 判定。
	h.owner = newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "ext1"}}, time.Now(), nil
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/accounts/ext1/refresh", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s want 409", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "refresh_blocked") {
		t.Fatalf("body=%s 应含 refresh_blocked", w.Body.String())
	}
}
