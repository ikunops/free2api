package scheduler

import (
	"errors"
	"strings"
	"testing"
	"time"

	"free2api/internal/auth"
	"free2api/internal/pool"
	"free2api/internal/upstream"
)

// newGlobalCheckinS 构造带 global 路由的 fake upstream + 空池调度器。
func newGlobalCheckinS(t *testing.T, stub *checkinStub) (*Scheduler, *pool.Pool) {
	t.Helper()
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })
	srv := stub.server()
	t.Cleanup(srv.Close)
	p := pool.New("")
	up := &upstream.Client{
		HTTP:              srv.Client(),
		ChatBaseCN:        srv.URL,
		BillingBaseCN:     srv.URL,
		BillingBaseGlobal: srv.URL,
		GlobalEnabled:     true,
	}
	return New(Config{Pool: p, Upstream: up}), p
}

// TestGlobalCheckinAllIncludesDisabledGlobal global 任务覆盖 IsGlobal 且 Disabled=true 的账号，
// 不碰 CN 账号；签到后余额写回号池。
func TestGlobalCheckinAllIncludesDisabledGlobal(t *testing.T) {
	stub := &checkinStub{checkinBody: `{"code":0,"msg":"ok","data":{}}`, resourceRemain: 500}
	s, p := newGlobalCheckinS(t, stub)
	p.Add(&auth.Auth{UID: "g1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		Domain: "www.workbuddy.ai"})
	p.Add(&auth.Auth{UID: "c1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Disable("g1", "test")

	out, err := s.GlobalCheckinAll()
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	status := map[string]CheckinStatus{}
	detail := map[string]string{}
	for _, o := range out {
		status[o.UID] = o.Status
		detail[o.UID] = o.Detail
	}
	if status["g1"] != CheckinOK {
		t.Errorf("global=%q want ok; out=%+v", status["g1"], out)
	}
	if status["c1"] != CheckinSkipped || detail["c1"] != "cn" {
		t.Errorf("cn=%q/%q want skipped/cn", status["c1"], detail["c1"])
	}
	if stub.checkinCalls.Load() != 1 {
		t.Errorf("checkin calls=%d want 1（仅 global 账号）", stub.checkinCalls.Load())
	}
	if st, _ := p.Status("g1"); st.Credits != 500 {
		t.Errorf("global credits=%d want 500", st.Credits)
	}
}

// TestGlobalCheckinSkips11140Disabled 已被上游 11140 风控封禁的 global 号不再发起签到，
// 避免无意义请求反复触发风控；普通 disabled（如余额耗尽）仍允许签到尝试恢复。
func TestGlobalCheckinSkips11140Disabled(t *testing.T) {
	stub := &checkinStub{checkinBody: `{"code":0,"msg":"ok","data":{}}`, resourceRemain: 0}
	s, p := newGlobalCheckinS(t, stub)
	p.Add(&auth.Auth{UID: "banned", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		Domain: "www.workbuddy.ai"})
	p.Disable("banned", "account banned by upstream (11140 request illegal), re-login required")

	out, err := s.GlobalCheckinAll()
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(out) != 1 || out[0].Status != CheckinSkipped {
		t.Fatalf("out=%+v want skipped", out)
	}
	if !strings.Contains(out[0].Detail, "11140") {
		t.Errorf("detail=%q want contain 11140", out[0].Detail)
	}
	if stub.checkinCalls.Load() != 0 {
		t.Errorf("checkin calls=%d want 0", stub.checkinCalls.Load())
	}
}

// TestGlobalCheckinAllChecksBorrowedGlobal 借用自 wbsplus 的 WBA/global 号必须由 F2A 签，
// 因为 wbsplus 国际版不支持签到；CN 借用号仍由 CN 任务跳过，避免重复打上游。
func TestGlobalCheckinAllChecksBorrowedGlobal(t *testing.T) {
	stub := &checkinStub{checkinBody: `{"code":0,"msg":"ok","data":{}}`, resourceRemain: 88}
	s, p := newGlobalCheckinS(t, stub)
	ba := &auth.Auth{UID: "bg1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		Domain: "www.workbuddy.ai"}
	ba.SetCredentialOwner("wb-switch")
	p.Add(ba)
	bc := &auth.Auth{UID: "bc1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
	bc.SetCredentialOwner("wb-switch")
	p.Add(bc)

	out, err := s.GlobalCheckinAll()
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	status := map[string]CheckinStatus{}
	detail := map[string]string{}
	for _, o := range out {
		status[o.UID] = o.Status
		detail[o.UID] = o.Detail
	}
	if status["bg1"] != CheckinOK {
		t.Errorf("borrowed global=%q/%q want ok; out=%+v", status["bg1"], detail["bg1"], out)
	}
	if status["bc1"] != CheckinSkipped || detail["bc1"] != "cn" {
		t.Errorf("borrowed cn=%q/%q want skipped/cn", status["bc1"], detail["bc1"])
	}
	if stub.checkinCalls.Load() != 1 {
		t.Errorf("checkin calls=%d want 1（仅借用 global）", stub.checkinCalls.Load())
	}
	if st, _ := p.Status("bg1"); st.Credits != 88 {
		t.Errorf("borrowed global credits=%d want 88", st.Credits)
	}

	// CN CheckinAll 仍不得碰借用号（含 global 借用号）。
	before := stub.checkinCalls.Load()
	out, err = s.CheckinAll()
	if err != nil {
		t.Fatalf("cn err=%v", err)
	}
	if stub.checkinCalls.Load() != before {
		t.Errorf("CN CheckinAll called upstream for borrowed accounts: %d -> %d", before, stub.checkinCalls.Load())
	}
	for _, o := range out {
		if o.Status != CheckinSkipped {
			t.Errorf("CN CheckinAll borrowed %s=%q want skipped", o.UID, o.Status)
		}
	}
}

// TestCheckinOneDispatchesGlobal global 号手动签到走 global 模式；借用 global 也放行。
func TestCheckinOneDispatchesGlobal(t *testing.T) {
	stub := &checkinStub{checkinBody: `{"code":0,"msg":"ok","data":{}}`, resourceRemain: 66}
	s, p := newGlobalCheckinS(t, stub)
	ga := &auth.Auth{UID: "g1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		Domain: "www.workbuddy.ai"}
	ga.SetCredentialOwner("wb-switch")
	p.Add(ga)

	out, err := s.CheckinOne("g1")
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if out.Status != CheckinOK {
		t.Errorf("status=%q/%q want ok", out.Status, out.Detail)
	}
	if stub.checkinCalls.Load() != 1 {
		t.Errorf("checkin calls=%d want 1", stub.checkinCalls.Load())
	}
	if st, _ := p.Status("g1"); st.Credits != 66 {
		t.Errorf("credits=%d want 66", st.Credits)
	}
}

// TestGlobalCheckinAllAlreadyIsIdempotent “今天已签到”记 already、detail 留空。
func TestGlobalCheckinAllAlreadyIsIdempotent(t *testing.T) {
	stub := &checkinStub{checkinBody: `{"code":14001,"msg":"今天已签到"}`, resourceRemain: 300}
	s, p := newGlobalCheckinS(t, stub)
	p.Add(&auth.Auth{UID: "g1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		Domain: "www.workbuddy.ai"})

	out, err := s.GlobalCheckinAll()
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(out) != 1 || out[0].Status != CheckinAlready {
		t.Fatalf("out=%+v want already", out)
	}
	if out[0].Detail != "" {
		t.Errorf("已签到不应回填 detail，got=%q", out[0].Detail)
	}
	if stub.checkinCalls.Load() != 1 {
		t.Errorf("checkin calls=%d want 1", stub.checkinCalls.Load())
	}
}

// TestCheckinAllStillSkipsGlobal 原 CN CheckinAll 仍跳过 global 签到（但读余额），零回归。
func TestCheckinAllStillSkipsGlobal(t *testing.T) {
	stub := &checkinStub{checkinBody: `{"code":0,"msg":"ok","data":{}}`, resourceRemain: 500}
	s, p := newGlobalCheckinS(t, stub)
	p.Add(&auth.Auth{UID: "g1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		Domain: "www.workbuddy.ai"})

	out, err := s.CheckinAll()
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(out) != 1 || out[0].Status != CheckinSkipped {
		t.Fatalf("out=%+v want skipped", out)
	}
	if stub.checkinCalls.Load() != 0 {
		t.Errorf("checkin calls=%d want 0（CN 任务不得打 global）", stub.checkinCalls.Load())
	}
}

// TestGlobalCheckinAllBusy 与 CN 签到共用 checkinMu：撞车返回 ErrBusy。
func TestGlobalCheckinAllBusy(t *testing.T) {
	stub := &checkinStub{checkinBody: `{"code":0,"msg":"ok","data":{}}`, resourceRemain: 100}
	s, _ := newGlobalCheckinS(t, stub)
	s.checkinMu.Lock()
	defer s.checkinMu.Unlock()

	_, err := s.GlobalCheckinAll()
	if !errors.Is(err, ErrBusy) {
		t.Errorf("err=%v want ErrBusy", err)
	}
}

func TestNextFireMinute(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 12, 20, 0, 10, 0, 0, loc)
	next := nextFireMinute(now, []int{0}, 30)
	if want := time.Date(2026, 12, 20, 0, 30, 0, 0, loc); !next.Equal(want) {
		t.Errorf("next=%v want %v", next, want)
	}
	// 已过 00:30 → 次日 00:30。
	now = time.Date(2026, 12, 20, 0, 30, 0, 0, loc)
	next = nextFireMinute(now, []int{0}, 30)
	if want := time.Date(2026, 12, 21, 0, 30, 0, 0, loc); !next.Equal(want) {
		t.Errorf("exact match next=%v want %v", next, want)
	}
	// minute=0 与 nextFire 同口径。
	now = time.Date(2026, 12, 20, 10, 0, 0, 0, loc)
	if got, want := nextFireMinute(now, []int{9, 21}, 0), nextFire(now, []int{9, 21}); !got.Equal(want) {
		t.Errorf("minute=0 got=%v want %v", got, want)
	}
}

func TestNextWakeGlobalCheckinAtHalfHour(t *testing.T) {
	s := New(Config{
		CheckinDisabled:     true,
		TravelDisabled:      true,
		ActivityDisabled:    true,
		KeepaliveDisabled:   true,
		SchoolDisabled:      true,
		CatDisabled:         true,
		GlobalCheckinHours:  []int{0},
		GlobalCheckinMinute: 30,
	})
	at, kinds := s.nextWake(time.Date(2026, 12, 20, 0, 10, 0, 0, time.Local))
	if want := time.Date(2026, 12, 20, 0, 30, 0, 0, time.Local); !at.Equal(want) {
		t.Errorf("next=%v want %v", at, want)
	}
	if len(kinds) != 1 || kinds[0] != taskGlobalCheckin {
		t.Errorf("kinds=%v want [global_checkin]", kinds)
	}
}

func TestNextWakeGlobalCheckinDisabled(t *testing.T) {
	s := New(Config{
		CheckinDisabled:       true,
		TravelDisabled:        true,
		ActivityDisabled:      true,
		KeepaliveDisabled:     true,
		SchoolDisabled:        true,
		CatDisabled:           true,
		GlobalCheckinDisabled: true,
		GlobalCheckinHours:    []int{0},
		GlobalCheckinMinute:   30,
	})
	at, kinds := s.nextWake(time.Date(2026, 12, 20, 0, 10, 0, 0, time.Local))
	if !at.IsZero() || len(kinds) != 0 {
		t.Errorf("at=%v kinds=%v want zero/nil", at, kinds)
	}
}

func TestNewNormalizesGlobalCheckin(t *testing.T) {
	s := New(Config{GlobalCheckinMinute: 99})
	if s.cfg.GlobalCheckinMinute != 30 {
		t.Errorf("minute=%d want 30", s.cfg.GlobalCheckinMinute)
	}
	if len(s.cfg.GlobalCheckinHours) != 1 || s.cfg.GlobalCheckinHours[0] != 0 {
		t.Errorf("hours=%v want [0]", s.cfg.GlobalCheckinHours)
	}
	s = New(Config{GlobalCheckinMinute: 0})
	if s.cfg.GlobalCheckinMinute != 0 {
		t.Errorf("explicit minute=0 changed to %d", s.cfg.GlobalCheckinMinute)
	}
}
