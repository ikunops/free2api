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

// TestProbeSkipsNonWorkbuddy 非 workbuddy 系的账号不做 billing 体检（会假阴性）。
// 回归：首版对所有 producer 都用 workbuddy 的 billing 接口，把 15 个号误判成失效。
func TestProbeSkipsNonWorkbuddy(t *testing.T) {
	p := testPoolWith(
		func() *auth.Auth {
			a := &auth.Auth{UID: "zc-1", AccessToken: "zcode-key", ExpiresAt: 9999999999}
			a.SetProducer("zcode")
			return a
		}(),
	)
	h := NewHandler(Config{Pool: p, Upstream: probeUpstream(), AuthDir: t.TempDir(), AdminEnabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/probe", strings.NewReader(`{}`)))
	if rec.Code != 200 {
		t.Fatalf("status=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"skipped"`) {
		t.Errorf("响应应含 skipped 计数: %s", body)
	}
	// zcode 号不应被标成 credential_invalid
	st, _ := p.Status("zc-1")
	if st.CredentialInvalid {
		t.Error("非 workbuddy 账号不应被 billing 体检标记失效")
	}
}
