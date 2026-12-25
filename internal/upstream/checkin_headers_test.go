package upstream

import (
	"strings"
	"testing"

	"free2api/internal/auth"
)

// TestGlobalCheckinHeadersMatchOfficial global（workbuddy.ai）签到头对齐官方
// WorkBuddyAI 5.12.5 桌面端：base + Electron UA + X-Device-Token；
// 不携带 X-CodeBuddy-Request / X-Machine-ID / X-Session-ID / Accept-Language。
func TestGlobalCheckinHeadersMatchOfficial(t *testing.T) {
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })

	c := &Client{GlobalEnabled: true, ClientVersion: "5.12.5"}
	a := &auth.Auth{AccessToken: "at", UID: "u1", Domain: "www.workbuddy.ai", DeviceToken: "v3:device-token"}

	req := mustRequest(t)
	c.CheckinHeaders(req, a)

	if got := req.Header.Get("Authorization"); got != "Bearer at" {
		t.Errorf("Authorization = %q, want Bearer at", got)
	}
	if got := req.Header.Get("X-User-Id"); got != "u1" {
		t.Errorf("X-User-Id = %q, want u1", got)
	}
	if got := req.Header.Get("X-Domain"); got != "www.workbuddy.ai" {
		t.Errorf("X-Domain = %q, want www.workbuddy.ai", got)
	}
	if got := req.Header.Get("X-Device-Token"); got != "v3:device-token" {
		t.Errorf("X-Device-Token = %q, want v3:device-token", got)
	}
	ua := req.Header.Get("User-Agent")
	if !strings.Contains(ua, "workbuddy-ai/5.12.5") || !strings.Contains(ua, "Electron/") {
		t.Errorf("User-Agent = %q, want Electron UA with workbuddy-ai/5.12.5", ua)
	}
	for _, forbidden := range []string{"X-CodeBuddy-Request", "X-Machine-ID", "X-Session-ID", "Accept-Language"} {
		if got := req.Header.Get(forbidden); got != "" {
			t.Errorf("%s = %q, want empty for global checkin", forbidden, got)
		}
	}
}

// TestCNCheckinHeadersUnchanged CN 签到继续复用 BillingHeaders（含风控头）。
func TestCNCheckinHeadersUnchanged(t *testing.T) {
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })

	c := &Client{GlobalEnabled: true}
	a := &auth.Auth{AccessToken: "at", UID: "c1"}

	req := mustRequest(t)
	c.CheckinHeaders(req, a)

	if got := req.Header.Get("X-CodeBuddy-Request"); got != "1" {
		t.Errorf("CN checkin X-CodeBuddy-Request = %q, want 1", got)
	}
	if got := req.Header.Get("X-Machine-ID"); got == "" {
		t.Error("CN checkin X-Machine-ID should be set")
	}
}
