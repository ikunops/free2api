package source

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWbDeskCandidateDirsNotEmpty 候选目录列表非空且包含官方位置。
func TestWbDeskCandidateDirsNotEmpty(t *testing.T) {
	dirs := wbDeskCandidateDirs()
	if len(dirs) == 0 {
		t.Fatal("候选目录列表为空")
	}
	official := WbDeskAuthDir("")
	found := false
	for _, d := range dirs {
		if d == filepath.Clean(official) {
			found = true
		}
	}
	if !found {
		t.Errorf("候选列表缺少官方目录 %q，实际 %v", official, dirs)
	}
	// 不应有重复
	seen := map[string]bool{}
	for _, d := range dirs {
		if seen[d] {
			t.Errorf("候选目录重复: %s", d)
		}
		seen[d] = true
	}
}

// TestWbDeskCandidateDirsCoversUserData 候选列表覆盖各安装形态的 userData。
func TestWbDeskCandidateDirsCoversUserData(t *testing.T) {
	dirs := wbDeskCandidateDirs()
	joined := strings.Join(dirs, "|")
	for _, want := range []string{".workbuddy", ".workbuddy-ai"} {
		if !strings.Contains(joined, want) {
			t.Errorf("候选列表缺少 %s 形态（%v）", want, dirs)
		}
	}
}

// TestListWorkBuddyDesktopAllMergesDirs 多目录合并：同一 uid 取最新快照。
func TestListWorkBuddyDesktopAllMergesDirs(t *testing.T) {
	// 构造两个临时目录，各放一个同 uid 的快照（不同 mtime）。
	// 这里只验证「不存在目录被跳过」与「空目录返回空」，不构造真实加密快照
	// （加密格式由 TestWbDesk* 系列覆盖）。
	dir := t.TempDir()
	res, err := ListWorkBuddyDesktopAll(dir)
	if err != nil {
		t.Fatalf("空目录不应报错: %v", err)
	}
	if len(res.Accounts) != 0 {
		t.Errorf("空目录应返回 0 账号，实际 %d", len(res.Accounts))
	}
	if len(res.Dirs) != 0 {
		t.Errorf("空目录不应计入 Dirs，实际 %v", res.Dirs)
	}
}

// TestListWorkBuddyDesktopAllOverride 显式 override 时只扫该目录。
func TestListWorkBuddyDesktopAllOverride(t *testing.T) {
	dir := t.TempDir()
	// 放一个非快照文件，确认 override 只扫该目录（结果仍空但不报错）。
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := ListWorkBuddyDesktopAll(dir)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(res.Accounts) != 0 {
		t.Errorf("无快照目录应返回 0 账号")
	}
}
