package server

// 目录快照路径的回归：/admin/output?catalog=0 必须零上游调用。
//
// 现场（2026-11-06）：面板首屏在 viewOutput() 里同步等 /admin/output，而那个端点
// 会串行打 6 家上游目录，冷缓存实测 9.14s；用户感知就是「输出 API 页打不开」。
// 修法见 catalog_snapshot.go：首屏改走只读快照 + 后台预热。
//
// 这里钉住两件事，任何一条被改回去都会让首屏重新卡死：
//  1. 快照路径不打上游（请求计数不涨），但仍完整回显已缓存目录；
//  2. 默认路径（不带 catalog=0）行为不变——保存清单等场景仍要此刻的真实目录。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"free2api/internal/auth"
	"free2api/internal/pool"
	"free2api/internal/upstream"
)

// countingUpstream 造一个「任何请求都返回同一份模型表」的上游 fake，并记录请求次数。
func countingUpstream(t *testing.T) (*upstream.Client, func() int) {
	t.Helper()
	var mu sync.Mutex
	cnt := 0
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			// 只数目录端点的调用。models.dev 的上下文补齐走另一条异步链路（打到
			// models.dev 自己），它本来就不该算进「首屏同步等待」里。
			if strings.HasSuffix(r.URL.Host, "fake.example") {
				mu.Lock()
				cnt++
				mu.Unlock()
			}
			body := `{"code":0,"data":{"models":[{"id":"snap-model-a","name":"A"}]}}`
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		ChatBaseCN: "https://fake.example",
	}
	return up, func() int {
		mu.Lock()
		defer mu.Unlock()
		return cnt
	}
}

// newSnapshotHandler 造一个带 CN 号 + fake 上游的 Handler。
// seedCache=true 时预先铺好 CN 动态目录缓存（模拟「跑了一会儿的面板」）。
func newSnapshotHandler(t *testing.T, seedCache bool) (*Handler, func() int) {
	t.Helper()
	up, probes := countingUpstream(t)
	p := pool.New("")
	p.SetRandomSource(func(int64) int64 { return 0 })
	p.Add(&auth.Auth{UID: "cn1", AccessToken: "at_cn", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999})
	p.SetCredits("cn1", 1000)
	h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: false, AdminEnabled: true})
	// 用「改了再还原」而不是 resetModelsCache：这个包级缓存是跨测试共享的，
	// 清空之后后面的聊天测试会因为目录空而多打一次 models 探测，把「上游只调
	// 一次」的断言顶成两次。还原成进测试前的样子才是真正的隔离。
	prev := snapshotWorkbuddyCache()
	t.Cleanup(func() { restoreWorkbuddyCache(prev) })
	// 一律从「空目录」起步，两种用例才有确定性：seedCache 决定的是"这一趟该不该
	// 有缓存"，而不是"继承上一个测试剩下什么"。
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = nil
	dynamicModelsCache.fetched = time.Time{}
	dynamicModelsCache.lastFail = time.Time{}
	if seedCache {
		dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "snap-model-a", Name: "A"}}
		dynamicModelsCache.fetched = time.Now()
	}
	dynamicModelsCache.Unlock()
	return h, probes
}

// workbuddyCacheState CN 目录缓存的一份拷贝，供测试结束时原样放回。
type workbuddyCacheState struct {
	ids     []upstream.ModelInfo
	fetched time.Time
	lastFail time.Time
}

func snapshotWorkbuddyCache() workbuddyCacheState {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	return workbuddyCacheState{
		ids:      dynamicModelsCache.ids,
		fetched:  dynamicModelsCache.fetched,
		lastFail: dynamicModelsCache.lastFail,
	}
}

func restoreWorkbuddyCache(s workbuddyCacheState) {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = s.ids
	dynamicModelsCache.fetched = s.fetched
	dynamicModelsCache.lastFail = s.lastFail
	dynamicModelsCache.Unlock()
}

// TestAdminOutputSnapshotDoesNotProbe 快照路径零上游调用，且仍回显已缓存目录。
func TestAdminOutputSnapshotDoesNotProbe(t *testing.T) {
	h, probes := newSnapshotHandler(t, true)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/admin/output?catalog=0", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /admin/output?catalog=0 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := probes(); n != 0 {
		t.Fatalf("快照路径不该打上游，实际请求 %d 次——首屏 9 秒就是这么来的", n)
	}
	if !strings.Contains(rec.Body.String(), "snap-model-a") {
		t.Fatal("缓存里已有目录时，快照路径必须照样回显，不能为了快而空一片")
	}
}

// TestAdminOutputDefaultStillProbes 默认路径行为不变：仍要真实目录。
func TestAdminOutputDefaultStillProbes(t *testing.T) {
	h, probes := newSnapshotHandler(t, false)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/admin/output", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /admin/output code=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := probes(); n == 0 {
		t.Fatal("默认路径必须仍然探测上游：保存清单等场景要的是此刻真实目录")
	}
}