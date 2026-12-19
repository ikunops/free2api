package scheduler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"free2api/internal/auth"
	"free2api/internal/pool"
	"free2api/internal/upstream"
)

// TestNonWorkBuddyAccountsSkipWelfareTasks 非 WorkBuddy 来源（zcode/opencode/kilo/qoder）
// 不参加签到 / 猫猫旅行 / 活跃上报：即使有 accessToken/refreshToken 也要跳过，不能
// 拿它们去打 daily-checkin、buddy-info、/v2/report（以前只判 token 非空，qoder-01
// 被拿去签到吃 401 计 fail，8 个 zcode 号被拿去上报刷 401 日志）。
func TestNonWorkBuddyAccountsSkipWelfareTasks(t *testing.T) {
	fastTravel(t)
	fastActivity(t)

	var checkinCalls, reportCalls, buddyCalls, anyCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anyCalls.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			checkinCalls.Add(1)
			http.Error(w, "non-workbuddy must not check in", 500)
		case r.URL.Path == "/v2/report":
			reportCalls.Add(1)
			w.Write([]byte(`{"code":0,"msg":"OK"}`))
		case strings.Contains(r.URL.Path, "/buddy/"):
			buddyCalls.Add(1)
			http.Error(w, "non-workbuddy must not travel", 404)
		default:
			w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`))
		}
	}))
	defer srv.Close()

	p := pool.New("")
	z := &auth.Auth{UID: "zcode-1", AccessToken: "key", RefreshToken: "", ExpiresAt: 9999999999}
	z.SetProducer(upstream.ProducerZCode)
	o := &auth.Auth{UID: "oc-1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
	o.SetProducer(upstream.ProducerOpenCode)
	p.Add(z)
	p.Add(o)
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up, ActivityReportCount: 1})

	out, err := s.CheckinAll()
	if err != nil {
		t.Fatalf("CheckinAll err=%v", err)
	}
	for _, oc := range out {
		if oc.Status != CheckinSkipped {
			t.Errorf("%s status=%q want skipped（非 WorkBuddy 无签到体系）", oc.UID, oc.Status)
		}
	}
	s.RunTravelNow()
	s.RunActivityNow()

	if n := checkinCalls.Load(); n != 0 {
		t.Errorf("daily-checkin calls=%d want 0（非 WorkBuddy 不应签到）", n)
	}
	if n := buddyCalls.Load(); n != 0 {
		t.Errorf("buddy calls=%d want 0（非 WorkBuddy 不应旅行）", n)
	}
	if n := reportCalls.Load(); n != 0 {
		t.Errorf("report calls=%d want 0（非 WorkBuddy 不应活跃上报）", n)
	}
	if n := anyCalls.Load(); n != 0 {
		t.Errorf("上游总调用=%d want 0（producer 门控必须在任何上游调用前生效）", n)
	}
}

// TestGlobalResourceFailureStaysSkipped global 号读余额失败时仍记为 skipped（detail
// 带失败原因），不能既计 skipped 又计 fail——否则汇总 total != ok+already+fail+skipped。
func TestGlobalResourceFailureStaysSkipped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "g1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		Domain: "www.workbuddy.ai"})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
		BillingBaseGlobal: srv.URL, GlobalEnabled: true}
	s := New(Config{Pool: p, Upstream: up})

	out, err := s.CheckinAll()
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(out) != 1 {
		t.Fatalf("out=%+v want 1", out)
	}
	if out[0].Status != CheckinSkipped {
		t.Errorf("status=%q want skipped（余额失败不改签到状态，原为双计）", out[0].Status)
	}
	if !strings.Contains(out[0].Detail, "resource") {
		t.Errorf("detail=%q 应保留余额读取失败原因", out[0].Detail)
	}
}
