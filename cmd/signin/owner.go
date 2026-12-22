package main

// 刷新所有权判定（与 internal/server/owner.go 同口径的轻量版）。
//
// cmd/signin 是独立的一次性签到工具：它对过期 token 会先 RefreshToken。但
// refresh_token 是一次性的——如果该号登录态正由 wb-switch 维护（账本里有它），
// signin 抢先刷新就会把 wb-switch 手里那把 refresh_token 作废。这里按同样的规则
// 读账本，判定哪些号归 wb-switch：
//   - 账本不存在（没装/已卸载 wb-switch）→ 不归它管，正常刷新
//   - 账本存在但读/解析失败 → 保守全当外部维护（不抢刷）
//   - 账本超过 staleAfter（7 天）没更新 → wb-switch 已不在用，正常刷新
//   - 正常 → 账本里的 uid 归 wb-switch
//
// 账本路径可用环境变量 WB2A_WB_LEDGER 覆盖（测试/非常规部署）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const wbLedgerStaleAfter = 7 * 24 * time.Hour

func wbLedgerPath() string {
	if p := strings.TrimSpace(os.Getenv("WB2A_WB_LEDGER")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	// 新版 wbs-plus 账本在 ~/.wb-switch-plus/accounts.json；旧 ~/.wb-switch 仅作兼容回退。
	plus := filepath.Join(home, ".wb-switch-plus", "accounts.json")
	if _, err := os.Stat(plus); err == nil {
		return plus
	}
	legacy := filepath.Join(home, ".wb-switch", "accounts.json")
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return plus
}

// wbSwitchOwnedUIDs 返回「归 wb-switch 刷新」的 uid 集合。
// unreadable=true 表示账本存在但读不了：调用方应保守跳过所有刷新。
func wbSwitchOwnedUIDs() (owned map[string]bool, unreadable bool) {
	p := wbLedgerPath()
	if p == "" {
		return map[string]bool{}, false
	}
	fi, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]bool{}, false
		}
		return nil, true
	}
	if time.Since(fi.ModTime()) > wbLedgerStaleAfter {
		return map[string]bool{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, true
	}
	type entry struct {
		UID string `json:"uid"`
	}
	owned = map[string]bool{}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "[") {
		var arr []entry
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, true
		}
		for _, e := range arr {
			if e.UID != "" {
				owned[e.UID] = true
			}
		}
		return owned, false
	}
	var m map[string]entry
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, true
	}
	for _, e := range m {
		if e.UID != "" {
			owned[e.UID] = true
		}
	}
	return owned, false
}
