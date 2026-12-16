package upstream

import (
	"os"
	"testing"
)

// TestHarvestLiveLocalLog 用本机真实 opencode 日志跑一遍收割（环境测试，无日志则跳过）。
// 2026-12-16 曾因 isBase62 不认下划线（从 "ses_" 的 s 起扫停在 '_'）收割恒 0，此测试钉住。
func TestHarvestLiveLocalLog(t *testing.T) {
	logPath := os.Getenv("OPENCODE_LOG")
	if logPath == "" {
		logPath = `C:\Users\31807\.local\share\opencode\log\opencode.log`
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Skipf("no local opencode log: %v", err)
	}
	p := newOpenCodeSessionPool("")
	old := opencodeSessionsPool
	opencodeSessionsPool = p
	defer func() { opencodeSessionsPool = old }()

	key := "test-live-key"
	n := HarvestOpenCodeSessions(logPath, []string{key})
	t.Logf("harvested %d ids", n)
	if n == 0 {
		t.Fatal("harvest 0 ids from non-empty log")
	}
	if got := p.Pick(key); got == "" || !validOpenCodeSessionShape(got) {
		t.Fatalf("pick = %q, want 合法 ses_ id", got)
	} else {
		t.Logf("pick = %s", got)
	}
}
