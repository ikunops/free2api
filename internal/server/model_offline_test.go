package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"free2api/internal/auth"
)

// TestChat11166MarksModelDeadWithoutPenalizingAccount 11166「模型已下线」（2026-12-06
// 生产实测：WorkBuddy 国际版对 gemini-4-argon 返回 400 + code 11166）。
//
// 期望：单账号池一次请求后即收敛为池级不可用（原因写明 offline），后续请求快速失败
// 不再打上游；账号本身零惩罚——不进连败计数、不冷却（下线的是模型，不是账号）。
// 修复前它被当成普通 4xx：不标死、每次整池轮转，并给每个健康账号喂连败计数。
func TestChat11166MarksModelDeadWithoutPenalizingAccount(t *testing.T) {
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })
	resetModelsCache()
	defer resetModelsCache()

	const body = `{"code":11166,"msg":"model [gemini-4-argon] is offline since 2026-12-03 (replacement: gemini-3.5-flash)","requestId":"637ad2fb903118253404c5b668555760"}`
	calls := 0
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls++
		return http.StatusBadRequest, body, false
	})
	a := &auth.Auth{UID: "g1", AccessToken: "at1", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: true, AuthDir: t.TempDir()})
	req := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"global:gemini-4-argon","messages":[{"role":"user","content":"hi"}]}`)))
		return rec
	}

	rec := req()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503, body=%s", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Errorf("upstream calls=%d want 1 for single-account pool", calls)
	}
	// 上游原文透传给客户端（用户能看到「已下线」和替代型号）。
	if b := rec.Body.String(); !strings.Contains(b, "11166") || !strings.Contains(b, "replacement: gemini-3.5-flash") {
		t.Errorf("响应应透传上游原文（含 11166 与替代型号），实际 %s", b)
	}
	if !strings.Contains(rec.Body.String(), `"gateway_hint"`) {
		t.Errorf("模型维度错误应带 gateway_hint，实际 %s", rec.Body.String())
	}

	// 池级死标记：原因写明「模型已下线」，与「后端无此模型」区分开，便于排查。
	if !h.modelDead.active("global", "workbuddy", "gemini-4-argon") {
		t.Fatal("11166 应立即标记池级不可用（模型在后端已下线，换号救不了）")
	}
	if e := h.modelDead.snapshot()["global/workbuddy/gemini-4-argon"]; e.Reason != "upstream: model offline (11166)" {
		t.Errorf("死标记原因=%q want %q", e.Reason, "upstream: model offline (11166)")
	}

	// 账号零惩罚 + (账号, 模型) 负缓存的 reason 以 11166 开头（台账可读、可被成功清除）。
	st, ok := p.Status("g1")
	if !ok || st.Disabled || st.Cooling || st.ConsecutiveFails != 0 {
		t.Errorf("11166 must not penalize the account itself: status=%+v", st)
	}
	var reason string
	for _, m := range st.RateLimitedModels {
		if m.Model == "gemini-4-argon" {
			reason = m.Reason
		}
	}
	if reason != "11166 model offline" {
		t.Errorf("(账号,模型) 负缓存 reason=%q want %q (rate_limited_models=%+v)", reason, "11166 model offline", st.RateLimitedModels)
	}

	// 第二次请求：快速失败，不再打上游。
	rec2 := req()
	if rec2.Code != http.StatusServiceUnavailable || calls != 1 {
		t.Fatalf("第二次请求应快速失败且不打上游：status=%d calls=%d body=%s", rec2.Code, calls, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), `"model_unavailable"`) {
		t.Errorf("第二次请求应是 model_unavailable，实际 %s", rec2.Body.String())
	}
}
