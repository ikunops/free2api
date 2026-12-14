package upstream

import (
	"net/http"
	"testing"

	"free2api/internal/auth"
)

// TestRefreshDisabledShortCircuits RefreshDisabled=true 时 RefreshToken 不发起任何
// 上游请求，直接返回 ErrRefreshDisabled。
//
// 回归 2026-12-09：网关与 wb-switch 共用登录会话、各持一把一次性 refresh_token，
// 两边都刷新会互相作废，反复几次后上游吊销整个会话（12153 revoked，三个号同秒中招）。
func TestRefreshDisabledShortCircuits(t *testing.T) {
	calls := 0
	c := &Client{
		HTTP: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})},
		RefreshDisabled: true,
	}
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999}
	err := c.RefreshToken(a)
	if err != ErrRefreshDisabled {
		t.Fatalf("err=%v want ErrRefreshDisabled", err)
	}
	if calls != 0 {
		t.Fatalf("上游请求数=%d want 0（禁用时不应发请求）", calls)
	}
}

// TestRefreshEnabledStillCalls 对照锚：RefreshDisabled=false 时行为不变。
func TestRefreshEnabledStillCalls(t *testing.T) {
	calls := 0
	c := &Client{
		HTTP: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       http.NoBody,
			}, nil
		})},
		RefreshDisabled: false,
		ChatBaseCN:      "https://fake.example",
	}
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999}
	_ = c.RefreshToken(a) // 会因响应体为空而失败，但请求应该发出去了
	if calls == 0 {
		t.Fatal("RefreshDisabled=false 时应发起上游请求")
	}
}
