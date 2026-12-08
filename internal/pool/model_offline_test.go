package pool

import (
	"testing"
	"time"

	"free2api/internal/auth"
)

// TestBlockModelOfflineClear 11166「模型已下线」条目与 11102 / 11158 一样是模型维度负缓存：
// 该模型后来实测又通了（上游重新上架）时必须能被 BlockModelClear 清除，否则会白等到
// 退避 TTL（6h 起）才放行。
func TestBlockModelOfflineClear(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at1"})
	p.BlockModelBackoff("u1", "gemini-4-argon", "11166 model offline")
	if e := p.byUID["u1"]; e.healthyForModel(time.Now(), "gemini-4-argon") {
		t.Fatal("11166 后该账号该模型应被负缓存")
	}
	p.BlockModelClear("u1", "gemini-4-argon")
	if e := p.byUID["u1"]; !e.healthyForModel(time.Now(), "gemini-4-argon") {
		t.Fatal("BlockModelClear 应清除 11166 条目")
	}
}
