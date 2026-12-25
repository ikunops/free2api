// deleted_accounts.go 删除账号后的本地抑制名单（authDir/.deleted_accounts.json）。
//
// 为什么需要它：autosync 每轮会从 wb-switch 账本 / 桌面端登录态等外部来源把账号
// 重新写进 auths/。如果只删凭证文件，用户刚从 F2A 删掉的号会在下一轮自动同步时
// 复活（看起来像删除没生效）。删除时记下 UID，autosync 见到就跳过；用户之后显式
// 「重新登录」或从「获取源」重新导入时再清掉对应条目。
package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const deletedAccountsFile = ".deleted_accounts.json"

var deletedAccountsMu sync.Mutex

func deletedAccountsPath(authDir string) string {
	return filepath.Join(authDir, deletedAccountsFile)
}

// readDeletedAccountsLocked 读取名单。文件缺失/损坏一律当空名单：删除抑制只是
// 防自动回流的便利机制，读不出来不能把管理页或同步器拖垮。调用方必须持有 deletedAccountsMu。
func readDeletedAccountsLocked(authDir string) map[string]bool {
	out := map[string]bool{}
	if strings.TrimSpace(authDir) == "" {
		return out
	}
	raw, err := os.ReadFile(deletedAccountsPath(authDir))
	if err != nil {
		return out
	}
	var f struct {
		UIDs []string `json:"uids"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return out
	}
	for _, uid := range f.UIDs {
		if uid = strings.TrimSpace(uid); uid != "" {
			out[uid] = true
		}
	}
	return out
}

// writeDeletedAccountsLocked 原子落盘（tmp + rename，权限 0600）。调用方必须持有 deletedAccountsMu。
func writeDeletedAccountsLocked(authDir string, set map[string]bool) error {
	if strings.TrimSpace(authDir) == "" {
		return nil
	}
	uids := make([]string, 0, len(set))
	for uid := range set {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	buf, err := json.MarshalIndent(struct {
		Version int      `json:"version"`
		UIDs    []string `json:"uids"`
	}{Version: 1, UIDs: uids}, "", "  ")
	if err != nil {
		return err
	}
	buf = append(buf, '\n')
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		return err
	}
	path := deletedAccountsPath(authDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// isAccountDeleted 报告该 UID 是否在删除抑制名单里。
func isAccountDeleted(authDir, uid string) bool {
	if strings.TrimSpace(authDir) == "" || strings.TrimSpace(uid) == "" {
		return false
	}
	deletedAccountsMu.Lock()
	defer deletedAccountsMu.Unlock()
	return readDeletedAccountsLocked(authDir)[uid]
}

// markAccountDeleted 把 UID 记入删除抑制名单并落盘。
func markAccountDeleted(authDir, uid string) error {
	if strings.TrimSpace(authDir) == "" || strings.TrimSpace(uid) == "" {
		return nil
	}
	deletedAccountsMu.Lock()
	defer deletedAccountsMu.Unlock()
	set := readDeletedAccountsLocked(authDir)
	if set[uid] {
		return nil
	}
	set[uid] = true
	return writeDeletedAccountsLocked(authDir, set)
}

// clearDeletedAccounts 从删除抑制名单里移除若干 UID（显式重新登录 / 重新导入时调用）。
func clearDeletedAccounts(authDir string, uids []string) error {
	if strings.TrimSpace(authDir) == "" || len(uids) == 0 {
		return nil
	}
	deletedAccountsMu.Lock()
	defer deletedAccountsMu.Unlock()
	set := readDeletedAccountsLocked(authDir)
	changed := false
	for _, uid := range uids {
		uid = strings.TrimSpace(uid)
		if uid != "" && set[uid] {
			delete(set, uid)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return writeDeletedAccountsLocked(authDir, set)
}
