package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"free2api/internal/auth"
	"free2api/internal/upstream"
)

// probeUpstream 构造：对 good-token 返回 200，其余返回 401。
func probeUpstream() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status := 401
			body := `{"error":"unauthorized"}`
			if r.Header.Get("Authorization") == "Bearer good-token" {
				status = 200
				body = `{"code":0,"data":{"accounts":[]}}`
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		ChatBaseCN: "https://fake.example", BillingBaseCN: "https://fake.example",
		ChatBaseGlobal: "https://fake.example", BillingBaseGlobal: "https://fake.example",
	}
}

// TestProbeMarksInvalidCredential 体检 401 → credential_invalid=true。
func TestProbeMarksInvalidCredential(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "dead-token", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: probeUpstream(), AuthDir: t.TempDir(), AdminEnabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/probe", strings.NewReader(`{}`)))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	st, _ := p.Status("bad")
	if !st.CredentialInvalid {
		t.Fatal("401 应标记 credential_invalid")
	}
	if st.CredentialReason == "" {
		t.Error("应记录失效原因")
	}
}

// TestProbeClearsInvalidOnValid 体检 200 → 清除 credential_invalid。
func TestProbeClearsInvalidOnValid(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "ok", AccessToken: "good-token", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
	)
	p.SetCredentialInvalid("ok", true, "旧的失效原因")
	h := NewHandler(Config{Pool: p, Upstream: probeUpstream(), AuthDir: t.TempDir(), AdminEnabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/probe", strings.NewReader(`{}`)))
	if rec.Code != 200 {
		t.Fatalf("status=%d", rec.Code)
	}
	st, _ := p.Status("ok")
	if st.CredentialInvalid {
		t.Fatal("200 应清除 credential_invalid")
	}
}

// TestProbeResponseShape 响应含 results 与 summary。
func TestProbeResponseShape(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "ok", AccessToken: "good-token", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: probeUpstream(), AuthDir: t.TempDir(), AdminEnabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/probe", strings.NewReader(`{}`)))
	body := rec.Body.String()
	for _, want := range []string{`"results"`, `"summary"`, `"valid"`, `"total"`} {
		if !strings.Contains(body, want) {
			t.Errorf("响应缺 %s: %s", want, body)
		}
	}
}
