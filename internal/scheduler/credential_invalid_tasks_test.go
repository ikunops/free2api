package scheduler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"free2api/internal/auth"
	"free2api/internal/pool"
	"free2api/internal/upstream"
)

type countingRoundTripper struct {
	calls *atomic.Int32
}

func (c countingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"accessToken":"new-at","refreshToken":"new-rt","expiresIn":3600}}`)),
		Request:    r,
	}, nil
}

// 已判定凭证失效的账号（WB-Switch-Plus needs_relogin / 上游 401）在签到、
// WBA 签到、成长任务和旅行链路都应直接跳过，不能继续拿死 token 打上游。
func TestCredentialInvalidAccountsSkippedByTasks(t *testing.T) {
	stub := &checkinStub{checkinBody: `{"code":0,"msg":"ok","data":{}}`, resourceRemain: 500}
	s, p := newGlobalCheckinS(t, stub)

	// CN + global 各放一个失效账号；WBA global 原本允许 Disabled=true，
	// 但 credential_invalid 是单独维度，必须跳过。
	p.Add(&auth.Auth{UID: "c-dead", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "g-dead", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"})
	p.SetCredentialInvalid("c-dead", true, "needs_relogin")
	p.SetCredentialInvalid("g-dead", true, "needs_relogin")

	out, err := s.CheckinAll()
	if err != nil {
		t.Fatalf("CheckinAll err=%v", err)
	}
	if len(out) != 2 {
		t.Fatalf("CN checkin out=%+v want 2 skipped rows", out)
	}
	for _, row := range out {
		if row.Status != CheckinSkipped {
			t.Fatalf("CN checkin row=%+v want skipped", row)
		}
	}
	gout, err := s.GlobalCheckinAll()
	if err != nil {
		t.Fatalf("GlobalCheckinAll err=%v", err)
	}
	foundDead := false
	for _, row := range gout {
		if row.UID == "g-dead" {
			foundDead = true
			if row.Status != CheckinSkipped || row.Detail != "credential invalid" {
				t.Fatalf("WBA checkin row=%+v want skipped/credential invalid", row)
			}
		}
	}
	if !foundDead {
		t.Fatalf("WBA checkin out=%+v missing g-dead", gout)
	}
	if stub.checkinCalls.Load() != 0 {
		t.Fatalf("credential invalid accounts must not reach upstream, calls=%d", stub.checkinCalls.Load())
	}
}

func TestCredentialInvalidSkippedByGrowth(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "c-dead", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.SetCredentialInvalid("c-dead", true, "needs_relogin")
	s := New(Config{Pool: p, Upstream: &upstream.Client{}})

	scan := s.ScanGrowthTasks(context.Background())
	if len(scan.Accounts) != 0 {
		t.Fatalf("credential invalid account must not be scanned, got %+v", scan.Accounts)
	}
	_, err := s.RunGrowthAccountReport(context.Background(), "c-dead", "")
	if !IsGrowthAccountCredentialInvalid(err) {
		t.Fatalf("RunGrowthAccountReport err=%v want credential invalid", err)
	}
}

// 活跃账本借用账号（ShouldRefresh=false）即使 access token 已过期，任务补票也
// 不能调用 refresh 接口；刷新权只属于 WB-Switch-Plus（或 F2A 自有号）。
func TestEnsureTaskTokenHonorsShouldRefreshFalse(t *testing.T) {
	var refreshCalls atomic.Int32
	up := &upstream.Client{HTTP: &http.Client{Transport: countingRoundTripper{calls: &refreshCalls}}}

	p := pool.New("")
	a := &auth.Auth{UID: "borrowed", AccessToken: "expired-at", RefreshToken: "rt", ExpiresAt: 1}
	p.Add(a)
	s := New(Config{
		Pool:          p,
		Upstream:      up,
		ShouldRefresh: func(string) bool { return false },
	})
	st, _ := p.Status("borrowed")
	// 即使 token 过期，借用号也放行给上游调用（由 autosync 等 WBS 新令牌），
	// 绝不能在 F2A 侧触发 refresh。
	if !s.ensureTaskToken(st, a) {
		t.Fatal("borrowed account should not be blocked by F2A refresh logic")
	}
	if refreshCalls.Load() != 0 {
		t.Fatalf("borrowed account must never refresh inside free2api, calls=%d", refreshCalls.Load())
	}
	if a.AccessTokenValue() != "expired-at" {
		t.Fatalf("borrowed token mutated: %q", a.AccessTokenValue())
	}
}
