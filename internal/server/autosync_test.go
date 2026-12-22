package server

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"free2api/internal/auth"
	"free2api/internal/upstream"
)

// autosyncTestUpstream 构造一个只对指定令牌返回 200 的 upstream（用于验证逻辑）。
func autosyncTestUpstream(t *testing.T, goodToken string) *upstream.Client {
	t.Helper()
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status := 401
			body := `{"error":"unauthorized"}`
			if r.Header.Get("Authorization") == "Bearer "+goodToken {
				status = 200
				body = `{"code":0,"data":{"accounts":[]}}`
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		ChatBaseCN:     "https://fake.example",
		BillingBaseCN:  "https://fake.example",
		ChatBaseGlobal: "https://fake.example",
	}
}

// TestAutosyncSkipsWhenLocalTokenOlder 本地令牌的过期时间不晚于池里的 → 不覆盖。
func TestAutosyncSkipsWhenLocalTokenOlder(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", AccessToken: "pool-token", Domain: "www.codebuddy.cn", ExpiresAt: 2000000000}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "new-token")})
	r := newAutosyncRunner(h, 0)

	r.syncOne("test", autosyncAccount{
		UID: "u1", AccessToken: "new-token", Domain: "www.codebuddy.cn",
		ExpiresAt: 1000000000, // 比池里的更早
		Producer:  "workbuddy",
	})
	if r.written != 0 || r.skipped != 1 {
		t.Fatalf("written=%d skipped=%d，本地令牌更早时应跳过", r.written, r.skipped)
	}
	if _, err := os.Stat(filepath.Join(dir, "workbuddy-u1.json")); err == nil {
		t.Fatal("不应写出凭证文件")
	}
}

// TestAutosyncOverwritesWhenNewerAndVerified 本地令牌更新且验证通过 → 覆盖写入。
func TestAutosyncOverwritesWhenNewerAndVerified(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", AccessToken: "old-token", Domain: "www.codebuddy.cn", ExpiresAt: 1000000000}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "good-token")})
	r := newAutosyncRunner(h, 0)

	r.syncOne("test", autosyncAccount{
		UID: "u1", Nickname: "测试号", AccessToken: "good-token",
		RefreshToken: "rt", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if r.written != 1 {
		t.Fatalf("written=%d，验证通过的新令牌应写入", r.written)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "workbuddy-u1.json"))
	if err != nil {
		t.Fatalf("凭证文件未写出: %v", err)
	}
	var flat struct {
		AccessToken string `json:"accessToken"`
		UID         string `json:"uid"`
		ExpiresAt   int64  `json:"expiresAt"`
	}
	if err := json.Unmarshal(raw, &flat); err != nil {
		t.Fatalf("凭证文件不是合法 JSON: %v", err)
	}
	if flat.AccessToken != "good-token" || flat.UID != "u1" || flat.ExpiresAt != 2000000000 {
		t.Fatalf("写入内容不对: %+v", flat)
	}
}

// TestAutosyncCopiesNewTokenWithoutProbing 新设计：同步阶段不做任何网络探测，
// 外部来源令牌更新就直接拷贝（令牌好坏由真实流量 401 路径判定），避免探测本身触发风控。
func TestAutosyncCopiesNewTokenWithoutProbing(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", AccessToken: "old-token", Domain: "www.codebuddy.cn", ExpiresAt: 1000000000}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, AuthDir: dir})
	r := newAutosyncRunner(h, 0)

	r.syncOne("test", autosyncAccount{
		UID: "u1", AccessToken: "new-token", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if r.written != 1 {
		t.Fatalf("written=%d，外部来源的新令牌应被动拷贝，不应探测拦截", r.written)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "workbuddy-u1.json"))
	if err != nil {
		t.Fatalf("新令牌应写出: %v", err)
	}
	if !strings.Contains(string(raw), "new-token") {
		t.Fatalf("写出内容不含新令牌: %s", raw)
	}
}

// TestAutosyncSkipsIdenticalToken 令牌完全相同 → 零动作（不写盘、不验证）。
func TestAutosyncSkipsIdenticalToken(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", AccessToken: "same", Domain: "www.codebuddy.cn", ExpiresAt: 1000000000}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, AuthDir: dir})
	r := newAutosyncRunner(h, 0)
	r.syncOne("test", autosyncAccount{UID: "u1", AccessToken: "same", ExpiresAt: 2000000000, Producer: "workbuddy"})
	if r.written != 0 || r.skipped != 0 {
		t.Fatalf("written=%d skipped=%d，相同令牌应零动作", r.written, r.skipped)
	}
}

// TestAutosyncPausesSourceAfterRepeatedFailures 连续失败达阈值 → 暂停该来源。
func TestAutosyncPausesSourceAfterRepeatedFailures(t *testing.T) {
	h := NewHandler(Config{Pool: testPoolWith(), AuthDir: t.TempDir()})
	r := newAutosyncRunner(h, 0)
	for i := 0; i < autosyncFailLimit; i++ {
		r.noteFail("bad-source", os.ErrPermission)
	}
	st := r.states["bad-source"]
	if st == nil || !st.paused {
		t.Fatalf("连续 %d 次失败后应暂停，实际 %+v", autosyncFailLimit, st)
	}
	// 恢复：成功一次应解除暂停
	r.noteOK("bad-source", 3)
	if st.paused || st.fails != 0 {
		t.Fatalf("成功后应解除暂停，实际 %+v", st)
	}
}

// TestReadWBSwitchLedger 账本直读：解析出明文令牌、realm 按 variant/domain 判定。
func TestReadWBSwitchLedger(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "accounts.json")
	raw := `{
	  "0": {"uid":"u-cn","nickname":"CN号","domain":"www.codebuddy.cn","variant":"cn",
	        "access_token":"tok-cn","refresh_token":"rt-cn","expiresAt":1798984803000},
	  "1": {"uid":"u-gl","nickname":"国际号","domain":"www.workbuddy.ai","variant":"ai",
	        "access_token":"tok-gl","refresh_token":"rt-gl","expiresAt":1821662423}
	}`
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	accs, mod, err := readWBSwitchLedger(p)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if mod.IsZero() {
		t.Fatal("账本存在时 modTime 不应为零值")
	}
	if len(accs) != 2 {
		t.Fatalf("账号数=%d want 2", len(accs))
	}
	byUID := map[string]autosyncAccount{}
	for _, a := range accs {
		byUID[a.UID] = a
	}
	if a := byUID["u-cn"]; a.Realm != "cn" || a.AccessToken != "tok-cn" || a.ExpiresAt != 1798984803 {
		t.Fatalf("CN 号解析不对: %+v（expiresAt 应把毫秒归一成秒）", a)
	}
	if a := byUID["u-gl"]; a.Realm != "global" || a.AccessToken != "tok-gl" || a.ExpiresAt != 1821662423 {
		t.Fatalf("国际号解析不对: %+v", a)
	}
}

// TestReadWBSwitchLedgerArrayShape 账本顶层是数组（新版 wb-switch）时也要能读。
// 回归的是实测踩到的坑：只认 {「0」:...} 对象形态，数组形态会静默读不到账号。
func TestReadWBSwitchLedgerArrayShape(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "accounts.json")
	raw := `[
	  {"uid":"u1","nickname":"A","domain":"www.codebuddy.cn","variant":"cn",
	   "access_token":"tok1","refresh_token":"rt1","expiresAt":1798984803000},
	  {"uid":"u2","nickname":"B","domain":"www.workbuddy.ai","variant":"ai",
	   "access_token":"tok2","refresh_token":"rt2","expiresAt":1821662423}
	]`
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	accs, _, err := readWBSwitchLedger(p)
	if err != nil {
		t.Fatalf("数组形态读取失败: %v", err)
	}
	if len(accs) != 2 {
		t.Fatalf("账号数=%d want 2", len(accs))
	}
}

// TestAutosyncCopiesTokenWithoutCallingUpstream 新设计：不探测 billing/chat，
// 来源令牌一变就直接覆盖；上游调用计数必须为 0。
func TestAutosyncCopiesTokenWithoutCallingUpstream(t *testing.T) {
	dir := t.TempDir()
	old := &auth.Auth{UID: "u1", AccessToken: "good-token", Domain: "www.workbuddy.ai", ExpiresAt: 1000000000}
	p := testPoolWith(old)
	// billing 对所有令牌 200；聊天只对 good-token 放行，其余回 11140。
	var calls int
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if strings.Contains(r.URL.Path, "chat") {
				if r.Header.Get("Authorization") == "Bearer good-token" {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
						Body: io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))}, nil
				}
				return &http.Response{StatusCode: 403, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"code":11140,"msg":"request illegal"}`))}, nil
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"accounts":[]}}`))}, nil
		})},
		ChatBaseCN: "https://fake.example", BillingBaseCN: "https://fake.example",
		ChatBaseGlobal: "https://fake.example", BillingBaseGlobal: "https://fake.example",
	}
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: up})
	r := newAutosyncRunner(h, 0)

	r.syncOne("test", autosyncAccount{
		UID: "u1", AccessToken: "billing-only-token", Domain: "www.workbuddy.ai",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if r.written != 1 {
		t.Fatalf("written=%d，外部来源更新应直接拷贝", r.written)
	}
	if calls != 0 {
		t.Fatalf("同步阶段不应发起任何上游探测，实际调用 %d 次", calls)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "workbuddy-u1.json"))
	if err != nil || !strings.Contains(string(raw), "billing-only-token") {
		t.Fatalf("应写入来源新令牌: err=%v raw=%s", err, raw)
	}
}

// TestAutosyncSkipsAccountRecentlyServingSuccessfully 池里账号最近真实成功过 →
// 不覆盖它的凭证。回归 2026-12-07：027wuhan_do 的 desktop 令牌能过 billing 和
// activity，但打 chat 被 11140 拒；而池里 wb-switch 那把一直在正常服务。
// 只靠"验证令牌可用"分不出这两把，必须看"池里这把是否刚服务成功过"。
func TestAutosyncSkipsAccountRecentlyServingSuccessfully(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", AccessToken: "working-token", Domain: "www.workbuddy.ai", ExpiresAt: 1000000000}
	p := testPoolWith(a)
	// 标记该账号刚成功过（池状态里的 LastSuccessTime）。
	p.NoteSuccess("u1")
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "new-token")})
	r := newAutosyncRunner(h, 0)

	r.syncOne("test", autosyncAccount{
		UID: "u1", AccessToken: "new-token", Domain: "www.workbuddy.ai",
		ExpiresAt: 2000000000, Producer: "workbuddy", // 更新且能过验证
	})
	if r.written != 0 {
		t.Fatalf("written=%d，池里账号刚成功过时不应覆盖", r.written)
	}
	if _, err := os.Stat(filepath.Join(dir, "workbuddy-u1.json")); err == nil {
		t.Fatal("不应写出凭证文件")
	}
}

// TestAutosyncSkipsProbingRiskFlaggedAccount 已被上游 11140 风控标记的账号，autosync
// 连探测都不做。回归 2026-12-08：某账号被标记后，每轮探测都再吃一次 11140，等于每
// 30 秒往风控计数器上浇油，账号反复从 disabled 变回 disabled。
func TestAutosyncSkipsProbingRiskFlaggedAccount(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", AccessToken: "flagged-token", Domain: "www.workbuddy.ai", ExpiresAt: 1000000000}
	p := testPoolWith(a)
	p.Disable("u1", "account banned by upstream (11140 request illegal), re-login required")

	// 上游：任何请求都回 11140（若被调用就说明探测发生了）。
	probes := 0
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			probes++
			return &http.Response{StatusCode: 403, Header: http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"code":11140,"msg":"request illegal"}`))}, nil
		})},
		ChatBaseCN: "https://fake.example", BillingBaseCN: "https://fake.example",
		ChatBaseGlobal: "https://fake.example", BillingBaseGlobal: "https://fake.example",
	}
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: up})
	r := newAutosyncRunner(h, 0)

	r.syncOne("test", autosyncAccount{
		UID: "u1", AccessToken: "new-token", Domain: "www.workbuddy.ai",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if probes != 0 {
		t.Fatalf("对被 11140 标记的账号不应发起任何探测，实际 %d 次", probes)
	}
	if r.written != 0 {
		t.Fatalf("written=%d，不应覆盖", r.written)
	}
}

// TestReadWBSwitchLedgerMissingIsNotError 账本不存在（没装/已卸载 wb-switch）→
// 空结果 + 零 modTime + 无错误，autosync 来源不应因此报 WARN 或被暂停。
func TestReadWBSwitchLedgerMissingIsNotError(t *testing.T) {
	accs, mod, err := readWBSwitchLedger(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("账本不存在不应报错: %v", err)
	}
	if len(accs) != 0 || !mod.IsZero() {
		t.Fatalf("accs=%v mod=%v want 空 + 零值", accs, mod)
	}
}

// TestReadWBSwitchLedgerNeedsRelogin 账本的 needs_relogin 标记要读出来。
func TestReadWBSwitchLedgerNeedsRelogin(t *testing.T) {
	p := filepath.Join(t.TempDir(), "accounts.json")
	raw := `[{"uid":"u1","nickname":"A","variant":"cn","access_token":"tok1","refresh_token":"rt1","expiresAt":1800000000,"needs_relogin":true},
	        {"uid":"u2","nickname":"B","variant":"cn","access_token":"tok2","refresh_token":"rt2","expiresAt":1800000000}]`
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	accs, _, err := readWBSwitchLedger(p)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	byUID := map[string]autosyncAccount{}
	for _, a := range accs {
		byUID[a.UID] = a
	}
	if !byUID["u1"].NeedsRelogin {
		t.Errorf("u1 应标记 NeedsRelogin")
	}
	if byUID["u2"].NeedsRelogin {
		t.Errorf("u2 不应标记 NeedsRelogin")
	}
}

// TestAutosyncNeedsReloginMarksInvalidWithoutProbing：来源权威地标了 needs_relogin 时，
// F2A 不探测、不拷贝、不刷新，只把号池标成失效等待外部重新登录；外部换了新令牌且清除
// needs_relogin 后，自动拷贝并恢复。
func TestAutosyncNeedsReloginMarksInvalidWithoutProbing(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", AccessToken: "pool-token", Domain: "www.codebuddy.cn", ExpiresAt: 1000000000}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, AuthDir: dir})
	r := newAutosyncRunner(h, 0)

	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "dead-token", RefreshToken: "rt", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy", NeedsRelogin: true,
	})
	if r.written != 0 || r.skipped != 1 {
		t.Fatalf("needs_relogin：written=%d skipped=%d", r.written, r.skipped)
	}
	if st, _ := p.Status("u1"); !st.CredentialInvalid || !strings.HasPrefix(st.CredentialReason, "wb-switch 标记登录已失效") {
		t.Fatalf("应标记 needs_relogin 失效：%+v", st)
	}
	// 同一把令牌再次同步：仍不写盘、不探测。
	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "dead-token", RefreshToken: "rt", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy", NeedsRelogin: true,
	})
	if r.written != 0 || r.skipped != 2 {
		t.Fatalf("重复同步：written=%d skipped=%d", r.written, r.skipped)
	}

	// 重新登录后来源换了新令牌且不再标 needs_relogin：被动拷贝并解除失效。
	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "good-token", RefreshToken: "rt2", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if r.written != 1 {
		t.Fatalf("新令牌应被借用写入，written=%d", r.written)
	}
	if st, _ := p.Status("u1"); st.CredentialInvalid {
		t.Fatalf("新令牌写入后应撤掉 needs_relogin 失效标记：%+v", st)
	}
}

// TestAutosyncWBSwitchOverridesRecentlyServing wb-switch 是 owner=external 账号的权威
// 凭证库：池里账号刚成功过也要跟上账本的新令牌（仍然要过 verify）。此前 24h 守卫把
// wb-switch 的更新也挡了，池里旧令牌一直换不上。
func TestAutosyncWBSwitchOverridesRecentlyServing(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", AccessToken: "old-token", Domain: "www.codebuddy.cn", ExpiresAt: 1000000000}
	p := testPoolWith(a)
	p.NoteSuccess("u1") // 池里刚成功过 → 对 wb-switch 来源也应照常覆盖
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "new-token")})
	r := newAutosyncRunner(h, 0)
	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "new-token", RefreshToken: "rt", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if r.written != 1 {
		t.Fatalf("written=%d，wb-switch 来源不应被 24h 成功守卫挡住", r.written)
	}
}
