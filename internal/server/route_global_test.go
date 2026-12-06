package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"free2api/internal/auth"
	"free2api/internal/session"
	"free2api/internal/upstream"
)

// seedOpenCodeCatalog 铺 opencode 目录缓存（seedCatalogs 只管 workbuddy CN 与 zcode 两家），
// 结束后还原——包级缓存是共享的，不能留给下一个测试。
func seedOpenCodeCatalog(t *testing.T, oc []upstream.ModelInfo) {
	t.Helper()
	opencodeCatalogCache.Lock()
	old, oldFetch, oldFail := opencodeCatalogCache.infos, opencodeCatalogCache.fetched, opencodeCatalogCache.lastFail
	opencodeCatalogCache.infos, opencodeCatalogCache.fetched, opencodeCatalogCache.lastFail = oc, time.Now(), time.Time{}
	opencodeCatalogCache.Unlock()
	t.Cleanup(func() {
		opencodeCatalogCache.Lock()
		opencodeCatalogCache.infos, opencodeCatalogCache.fetched, opencodeCatalogCache.lastFail = old, oldFetch, oldFail
		opencodeCatalogCache.Unlock()
	})
}

// TestGlobalRouteNeverInfersOtherProducer global 域（国际版 wba）的请求不做跨家归属推断。
//
// 回归的是 2026-12-06 生产实测：modelOwnerEx 查的是各家的 CN 目录、不带 realm。国际版
// 独有的型号（gpt-6.2-sol / gemini-4-* / kimi-k3 …）在 CN workbuddy 目录里没有，却恰好
// 在 opencode 目录里，于是 global:gpt-6.2-sol 被判成 opencode——opencode 在 global 域没有
// 号，选号恒为空：不打上游直接 503「账号暂时不可用」，死标记也落到 global/opencode/
// 上，永远收敛不了。CN 侧的跨家推断（裸名 / cn: 前缀）必须原样保留。
func TestGlobalRouteNeverInfersOtherProducer(t *testing.T) {
	resetModelsCache()
	seedCatalogs(t,
		[]upstream.ModelInfo{{ID: "auto"}, {ID: "deepseek-v4.1-flash"}},
		[]upstream.ModelInfo{{ID: "glm-4.6"}})
	seedOpenCodeCatalog(t, []upstream.ModelInfo{
		{ID: "gpt-6.2-sol"}, {ID: "deepseek-v4.1-flash"}, {ID: "glm-5.2"},
	})
	// resolveRoute 剥费率后缀时要读 global 目录快照，需要一个非空的 Upstream 客户端
	// （零值的快照为空 → 走「两边都不在目录就剥」的既有回落，不影响归属判定）。
	h := NewHandler(Config{Pool: testPoolWith(), Upstream: &upstream.Client{}})

	cases := []struct {
		in, wantRealm, wantProducer, wantBare string
	}{
		// 只在 opencode 目录里的型号：CN 裸名照旧归 opencode（CN 的跨家推断不变）。
		{"gpt-6.2-sol", "cn", upstream.ProducerOpenCode, "gpt-6.2-sol"},
		{"cn:gpt-6.2-sol", "cn", upstream.ProducerOpenCode, "gpt-6.2-sol"},
		// 同一个型号写成 global: → 恒归 workbuddy（空串 = workbuddy），不再被判成 opencode。
		{"global:gpt-6.2-sol", "global", "", "gpt-6.2-sol"},
		// 带费率后缀回传：先剥后缀再路由，结论相同。
		{"global:gpt-6.2-sol-x1.09", "global", "", "gpt-6.2-sol"},
		// 两家 CN 目录都有（CN 口径下是真歧义）：global 域同样不做单来源消解。
		{"global:deepseek-v4.1-flash", "global", "", "deepseek-v4.1-flash"},
		// 显式 producer 前缀照旧尊重。
		{"global:workbuddy:gpt-6.2-sol", "global", "workbuddy", "gpt-6.2-sol"},
	}
	for _, c := range cases {
		realm, producer, bare := h.resolveRoute(c.in)
		if realm != c.wantRealm || producer != c.wantProducer || bare != c.wantBare {
			t.Errorf("resolveRoute(%q) = (%q, %q, %q) want (%q, %q, %q)",
				c.in, realm, producer, bare, c.wantRealm, c.wantProducer, c.wantBare)
		}
	}

	// 单来源出口（只服务 opencode 的口）：global 模型不属于 opencode，不该被「歧义按
	// 唯一来源落地」救回 opencode——出口范围检查应当如实拦下，而不是放行后空转 503。
	ocPort := NewHandler(Config{Pool: testPoolWith(), Upstream: &upstream.Client{},
		ProducerAllow: []string{upstream.ProducerOpenCode}})
	_, p, _ := ocPort.resolveRoute("global:deepseek-v4.1-flash")
	if p == upstream.ProducerOpenCode {
		t.Fatalf("opencode 专用口不该把 global 模型判成 opencode（该来源在 global 域没有号）")
	}
	if ocPort.producerAllowed(p) {
		t.Fatalf("opencode 专用口不该放行 global 模型，实际 producer=%q", p)
	}
}

// TestChatStickyMismatchedRealmIsDroppedNow 会话粘性号与本次请求的 realm 不符时，当次
// 请求就弃用它、按请求自己的域重新选号——而不是「只解绑、本次照用」。
//
// 回归的是 2026-12-06 生产实测：global:gpt-6.2-astra 被错判成 opencode 后，粘性分支里
// 绑定的 workbuddy 号与 producer 不符，却只解绑未置空，这一轮仍拿它去打了上游。
func TestChatStickyMismatchedRealmIsDroppedNow(t *testing.T) {
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })

	st := newBindStore()
	sess := session.New(session.Config{
		TTL:       time.Minute,
		Store:     st,
		Available: func() []string { return []string{"cn1", "g1"} },
	})
	p := testPoolWith(
		&auth.Auth{UID: "cn1", AccessToken: "at_cn", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "g1", AccessToken: "at_gl", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999},
	)
	var seen []string
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		seen = append(seen, authz)
		return 200, sseOK, true
	})
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess, SoftCooldown: time.Minute})

	// 会话先前绑在 CN 号上；同一会话这次请求的是国际版型号。
	sess.Bind("conv-1", "cn1")
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(
		`{"model":"global:glm-5.2","messages":[],"metadata":{"conversation_id":"conv-1"}}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(seen) != 1 || seen[0] != "Bearer at_gl" {
		t.Fatalf("global 请求应由 global 域的号发出（Bearer at_gl），实际上游鉴权头 %v", seen)
	}
	// 绑定跟着收敛到本次真正成功的号。
	if uid, ok := st.lastUID("conv-1"); !ok || uid != "g1" {
		t.Fatalf("sticky binding should follow final success to g1, got %q ok=%v (binds=%v)", uid, ok, st.binds)
	}
}
