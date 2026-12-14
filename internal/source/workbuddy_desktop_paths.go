package source

// WorkBuddy 登录态的**多路径自动发现**。
//
// 背景：不同形态的 WorkBuddy 客户端把登录态写到不同位置，写死一个路径必然漏：
//
//	CN 版桌面端      %LOCALAPPDATA%\CodeBuddyExtension\Data\Public\auth
//	国际版桌面端     同上，但文件名前缀是 workbuddy-desktop-ai.*
//	IDE 扩展        同上（共用 CodeBuddyExtension 目录）
//	其它安装形态     用户目录下的 .workbuddy / .workbuddy-ai（Electron userData）
//
// 本文件提供一个「候选目录列表 + 合并读取」的入口，让 autosync 不必猜路径。
// 判定原则：**目录存在且含有效快照才算命中**，不存在的目录静默跳过（不报错）。

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// wbDeskCandidateDirs 返回所有可能的 WorkBuddy 登录态目录（去重、按优先级排序）。
//
// 顺序即优先级：先官方 CodeBuddyExtension 位置，再各安装形态的 userData。
// 同一 uid 在多个目录出现时，ListWorkBuddyDesktopAll 取**文件修改时间最新**的那份。
func wbDeskCandidateDirs() []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}

	home := HomeDir()

	// 1) 官方扩展目录（%LOCALAPPDATA% / macOS Application Support / Linux .local/share）。
	add(WbDeskAuthDir(""))

	// 2) 各形态客户端的 userData 下的 auth 子目录。
	//    Electron 应用通常把登录态放 <userData>/auth 或 <userData>/Data/Public/auth。
	for _, base := range wbUserDataBases(home) {
		add(filepath.Join(base, "auth"))
		add(filepath.Join(base, "Data", "Public", "auth"))
	}

	return out
}

// wbUserDataBases 各形态客户端的 userData 根目录候选。
func wbUserDataBases(home string) []string {
	var bases []string
	switch runtime.GOOS {
	case "windows":
		if la := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); la != "" {
			bases = append(bases,
				filepath.Join(la, "WorkBuddy"),
				filepath.Join(la, "WorkBuddyAI"),
				filepath.Join(la, "WorkBuddy AI"),
			)
		}
		if ra := strings.TrimSpace(os.Getenv("APPDATA")); ra != "" {
			bases = append(bases,
				filepath.Join(ra, "WorkBuddy"),
				filepath.Join(ra, "WorkBuddyAI"),
				filepath.Join(ra, "WorkBuddy AI"),
			)
		}
		// 用户目录下的点前缀形态（实测本机存在 .workbuddy / .workbuddy-ai）。
		bases = append(bases,
			filepath.Join(home, ".workbuddy"),
			filepath.Join(home, ".workbuddy-ai"),
		)
	case "darwin":
		bases = append(bases,
			filepath.Join(home, "Library", "Application Support", "WorkBuddy"),
			filepath.Join(home, "Library", "Application Support", "WorkBuddyAI"),
			filepath.Join(home, "Library", "Application Support", "WorkBuddy AI"),
			filepath.Join(home, ".workbuddy"),
			filepath.Join(home, ".workbuddy-ai"),
		)
	default:
		bases = append(bases,
			filepath.Join(home, ".config", "WorkBuddy"),
			filepath.Join(home, ".config", "WorkBuddyAI"),
			filepath.Join(home, ".workbuddy"),
			filepath.Join(home, ".workbuddy-ai"),
		)
	}
	return bases
}

// ListWorkBuddyDesktopAll 扫所有候选目录并合并结果。
//
// 与 ListWorkBuddyDesktop 的差异：
//   - 不传 dir（自动发现）；传了 dir 则只扫该目录（保持旧语义，测试/配置覆盖用）；
//   - 合并多个目录的结果，同一 uid 取修改时间最新的快照（由 ListWorkBuddyDesktop
//     内部按 mtime 排序实现，这里按目录顺序累加后再次择优）；
//   - 目录不存在/不可读 → 跳过，不视为错误（多形态安装的常态）。
//
// 返回的 WorkBuddyDesktopResult.Dirs 记录实际扫描到的目录（排障用）。
func ListWorkBuddyDesktopAll(override string) (WorkBuddyDesktopResult, error) {
	dirs := wbDeskCandidateDirs()
	if s := strings.TrimSpace(override); s != "" {
		dirs = []string{filepath.Clean(s)}
	}

	type candidate struct {
		acc     WorkBuddyDesktopAccount
		modTime int64
	}
	best := map[string]candidate{}
	merged := WorkBuddyDesktopResult{Skipped: map[string]string{}}
	var scanned []string
	var keyIDs []string
	keySeen := map[string]bool{}

	for _, dir := range dirs {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue // 不存在：多形态安装的常态，静默跳过
		}
		res, err := ListWorkBuddyDesktop(dir)
		if err != nil {
			// 单个目录读失败不拖垮整体（权限/占用等）。
			merged.Skipped[dir] = err.Error()
			continue
		}
		if len(res.Accounts) == 0 && len(res.Skipped) == 0 {
			continue // 空目录：不算命中
		}
		scanned = append(scanned, dir)
		for k, v := range res.Skipped {
			merged.Skipped[k] = v
		}
		for _, k := range res.KeyIDs {
			if !keySeen[k] {
				keySeen[k] = true
				keyIDs = append(keyIDs, k)
			}
		}
		for _, a := range res.Accounts {
			mt := a.FileModTime.Unix()
			if cur, ok := best[a.UID]; !ok || mt > cur.modTime {
				best[a.UID] = candidate{acc: a, modTime: mt}
			}
		}
	}

	merged.Dirs = scanned
	merged.KeyIDs = keyIDs
	merged.Accounts = make([]WorkBuddyDesktopAccount, 0, len(best))
	for _, c := range best {
		merged.Accounts = append(merged.Accounts, c.acc)
	}
	return merged, nil
}
