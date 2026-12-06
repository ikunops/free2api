package server

import "testing"

// TestChannelHandlersShareModelDead 多出口：主口与各出口口必须共用同一份池级死模型表。
//
// 回归的是 2026-12-06 生产实测：每个出口口各自 NewHandler、各自 newModelDeadList——
// 主口标死的模型在专用口照列、照烧轮转（要等重启才认），几个口还轮流覆盖同一个
// modeldead.json。
func TestChannelHandlersShareModelDead(t *testing.T) {
	dir := t.TempDir()
	main := NewHandler(Config{Pool: testPoolWith(), AuthDir: dir})
	r := NewChannelRunner(Config{Pool: testPoolWith(), AuthDir: dir, Output: NewOutputStore("")})
	defer r.Close()
	r.ShareModelDead(main.SharedModelDead())
	r.Reconcile(OutputConfig{Channels: []OutputChannel{{
		ID: "wb", Listen: freeAddr(t), Producers: []string{"workbuddy"},
	}}})

	r.mu.Lock()
	inst := r.insts["wb"]
	r.mu.Unlock()
	if inst == nil {
		t.Fatalf("通道没起来：%+v", r.Status())
	}
	child, ok := inst.srv.Handler.(*Handler)
	if !ok {
		t.Fatalf("出口口的 handler 类型不对：%T", inst.srv.Handler)
	}
	if child.modelDead != main.modelDead {
		t.Fatal("出口口的 handler 应复用主口的池级死模型表（同一实例）")
	}
	// 双向：主口标死 → 专用口立刻看到；专用口上实测成功撤销 → 主口立刻看到。
	main.modelDead.mark("global", "workbuddy", "gemini-4-argon", "upstream: model offline (11166)")
	if !child.modelDead.active("global", "workbuddy", "gemini-4-argon") {
		t.Fatal("主口标死的模型，专用口应立刻视为不可用")
	}
	if !child.modelDead.revive("global", "workbuddy", "gemini-4-argon") {
		t.Fatal("专用口应能撤销主口写的标记")
	}
	if main.modelDead.active("global", "workbuddy", "gemini-4-argon") {
		t.Fatal("专用口撤销后，主口应立刻视为可用")
	}
}

// TestHandlersKeepOwnModelDeadByDefault 不经 Config.ModelDead 注入的 handler 仍各自
// 持有一份表（主口 / 测试形态的既有行为不变）。
func TestHandlersKeepOwnModelDeadByDefault(t *testing.T) {
	a := NewHandler(Config{Pool: testPoolWith(), AuthDir: t.TempDir()})
	b := NewHandler(Config{Pool: testPoolWith(), AuthDir: t.TempDir()})
	if a.modelDead == b.modelDead {
		t.Fatal("未注入时两个 handler 不应共用同一份表")
	}
}
