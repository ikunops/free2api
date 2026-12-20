package server

// wb-switch 账本回写。
//
// 为什么必须回写：free2api 与 wb-switch 共用同一个 WorkBuddy 账号时，两边各自
// 持有同一账号不同时期的会话。refresh_token 是一次性的：wb-switch 拿着账本里的
// 旧 refresh_token 去刷新，上游会把整个账号会话族吊销（12153 refresh token
// revoked），连带把 free2api 刚登录的新会话一起打成 401。
//
// 只挡住旧账本的 needs_relogin 标记不够——那只是 UI 状态，wb-switch 仍会拿旧
// 令牌去刷新。真正的止血是：任何一方拿到**更新**的登录态，就把它回写到账本，
// 让账本与号池指向同一份会话；之后由 wb-switch（owner=external）统一刷新，
// 或网关（owner=free，账本里没有该号）自己刷新，两边不再各刷各的。

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

// wbLedgerCredential 要回写到 wb-switch 账本的一条新登录态。
type wbLedgerCredential struct {
	UID              string
	AccessToken      string
	RefreshToken     string
	Domain           string
	ExpiresAt        int64 // Unix 秒
	RefreshExpiresAt int64 // Unix 秒；0 表示按 expiresIn 差/旧账本偏移推算
	ExpiresIn        int64 // 秒；来自登录响应，0 表示未知
	RefreshExpiresIn int64 // 秒；来自登录响应，0 表示未知
	TokenType        string
	Scope            string
}

// wbDefaultRefreshExtra 默认 refresh 有效期比 access 多 2 天减 1 秒（与 wb-switch 一致）。
const wbDefaultRefreshExtra int64 = 172799

// updateWBSwitchLedger 读取 wb-switch 账本，把匹配 UID 的条目更新为给定凭证，
// 原子写回。返回实际改动的条目数；账本不存在或没有匹配 UID 时返回 0 且不建文件。
// 兼容顶层数组（新版）与 {"0":{...}} 对象（旧版），并保留所有未知字段。
func updateWBSwitchLedger(path string, creds []wbLedgerCredential) (int, error) {
	if strings.TrimSpace(path) == "" || len(creds) == 0 {
		return 0, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0, nil
	}
	byUID := make(map[string]wbLedgerCredential, len(creds))
	for _, c := range creds {
		uid := strings.TrimSpace(c.UID)
		if uid == "" || strings.TrimSpace(c.AccessToken) == "" {
			continue
		}
		byUID[uid] = c
	}
	if len(byUID) == 0 {
		return 0, nil
	}

	var out []byte
	changed := 0
	if strings.HasPrefix(trimmed, "[") {
		var arr []map[string]any
		if err := json.Unmarshal(raw, &arr); err != nil {
			return 0, fmt.Errorf("解析 wb-switch 账本（数组）失败：%w", err)
		}
		for _, e := range arr {
			uid, _ := e["uid"].(string)
			c, ok := byUID[strings.TrimSpace(uid)]
			if !ok {
				continue
			}
			if applyWBLedgerCredential(e, c) {
				changed++
			}
		}
		if changed == 0 {
			return 0, nil
		}
		out, err = json.MarshalIndent(arr, "", "  ")
		if err != nil {
			return 0, err
		}
	} else {
		var obj map[string]map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			return 0, fmt.Errorf("解析 wb-switch 账本（对象）失败：%w", err)
		}
		for _, e := range obj {
			uid, _ := e["uid"].(string)
			c, ok := byUID[strings.TrimSpace(uid)]
			if !ok {
				continue
			}
			if applyWBLedgerCredential(e, c) {
				changed++
			}
		}
		if changed == 0 {
			return 0, nil
		}
		out, err = json.MarshalIndent(obj, "", "  ")
		if err != nil {
			return 0, err
		}
	}
	out = append(out, '\n')

	mode := fi.Mode().Perm()
	if mode == 0 {
		mode = 0o600
	}
	tmp := path + ".free2api.tmp"
	if err := os.WriteFile(tmp, out, mode); err != nil {
		return 0, err
	}
	var rerr error
	for attempt := 0; attempt < 4; attempt++ {
		if rerr = os.Rename(tmp, path); rerr == nil {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if rerr != nil {
		_ = os.Remove(tmp)
		return 0, rerr
	}
	return changed, nil
}

// applyWBLedgerCredential 把一条新凭证写入账本条目，保留未知字段。
// 返回是否发生了实际改动；若条目里已有更晚过期的不同令牌，不降级覆盖。
func applyWBLedgerCredential(e map[string]any, c wbLedgerCredential) bool {
	if e == nil {
		return false
	}
	oldExp := epochSeconds(e["expiresAt"])
	oldTok, _ := e["access_token"].(string)
	if oldExp > c.ExpiresAt && strings.TrimSpace(oldTok) != strings.TrimSpace(c.AccessToken) {
		return false
	}
	oldNeeds, _ := e["needs_relogin"].(bool)
	oldReason, _ := e["needs_relogin_reason"].(string)
	oldRefTok, _ := e["refresh_token"].(string)
	changed := oldTok != c.AccessToken || oldExp != c.ExpiresAt || oldNeeds || oldReason != "" ||
		(c.RefreshToken != "" && oldRefTok != c.RefreshToken)
	if !changed {
		return false
	}

	refreshExp := c.RefreshExpiresAt
	if refreshExp <= c.ExpiresAt {
		if c.RefreshExpiresIn > c.ExpiresIn && c.ExpiresIn > 0 {
			refreshExp = c.ExpiresAt + (c.RefreshExpiresIn - c.ExpiresIn)
		} else {
			oldRef := epochSeconds(e["refreshExpiresAt"])
			if oldExp > 0 && oldRef > oldExp && oldRef-oldExp <= 7*86400 {
				refreshExp = c.ExpiresAt + (oldRef - oldExp)
			} else {
				refreshExp = c.ExpiresAt + wbDefaultRefreshExtra
			}
		}
	}

	e["access_token"] = c.AccessToken
	if c.RefreshToken != "" {
		e["refresh_token"] = c.RefreshToken
	}
	if c.Domain != "" {
		e["domain"] = c.Domain
	}
	e["expiresAt"] = c.ExpiresAt * 1000
	e["refreshExpiresAt"] = refreshExp * 1000
	e["needs_relogin"] = false
	e["needs_relogin_reason"] = ""
	if c.TokenType != "" {
		if _, ok := e["token_type"]; ok {
			e["token_type"] = c.TokenType
		}
	}

	rawMap, ok := e["auth_raw"].(map[string]any)
	if !ok || rawMap == nil {
		rawMap = map[string]any{}
		e["auth_raw"] = rawMap
	}
	rawMap["accessToken"] = c.AccessToken
	if c.RefreshToken != "" {
		rawMap["refreshToken"] = c.RefreshToken
	}
	if c.Domain != "" {
		rawMap["domain"] = c.Domain
	}
	expIn := c.ExpiresIn
	if expIn <= 0 {
		if v, ok := rawMap["expiresIn"].(float64); ok && v > 0 {
			expIn = int64(v)
		} else {
			expIn = c.ExpiresAt - time.Now().Unix()
			if expIn < 0 {
				expIn = 0
			}
		}
	}
	rawMap["expiresIn"] = expIn
	refIn := c.RefreshExpiresIn
	if refIn <= expIn {
		if v, ok := rawMap["refreshExpiresIn"].(float64); ok && int64(v) > expIn {
			refIn = int64(v)
		} else {
			refIn = expIn + (refreshExp - c.ExpiresAt)
			if refIn <= expIn {
				refIn = expIn + wbDefaultRefreshExtra
			}
		}
	}
	rawMap["refreshExpiresIn"] = refIn
	if c.Scope != "" {
		rawMap["scope"] = c.Scope
	}
	if c.TokenType != "" {
		rawMap["tokenType"] = c.TokenType
	}
	return true
}

// syncLoginCredentialToWBLedger 在 F2A 完成浏览器登录后，把新凭证回写 wb-switch 账本。
// 账本里没有该 UID（或本机没装 wb-switch）时是空操作，不新增条目。
func (h *Handler) syncLoginCredentialToWBLedger(uid, nickname string, c wbLedgerCredential) error {
	if h == nil {
		return nil
	}
	c.UID = uid
	path := h.wbLedgerPath()
	n, err := updateWBSwitchLedger(path, []wbLedgerCredential{c})
	if err != nil {
		return err
	}
	if n > 0 {
		label := nickname
		if label == "" {
			label = uid
		}
		log.Printf("[login] 已把「%s」的新登录态回写到 wb-switch 账本，旧账本不会再拿旧 refresh token 抢刷", label)
	}
	return nil
}

// syncNewerPoolCredsToWBLedger 把号池里比账本更新且已知可用的凭证回写账本。
// 覆盖的场景：F2A 登录（兜底）、桌面端/导入带来的新凭证、之前回写失败后的下一轮重试。
// 失效/禁用的号绝不回写，避免把已吊销的令牌写进账本并清掉 needs_relogin。
func (h *Handler) syncNewerPoolCredsToWBLedger(path string, accs []autosyncAccount) (int, error) {
	if h == nil || h.cfg.Pool == nil || len(accs) == 0 {
		return 0, nil
	}
	now := time.Now().Unix()
	updates := make([]wbLedgerCredential, 0, 2)
	for _, a := range accs {
		uid := strings.TrimSpace(a.UID)
		if uid == "" {
			continue
		}
		cur := h.cfg.Pool.AuthByUID(uid)
		if cur == nil || !isWorkbuddyProducer(cur.Producer()) {
			continue
		}
		curTok := strings.TrimSpace(cur.AccessTokenValue())
		if curTok == "" || curTok == strings.TrimSpace(a.AccessToken) {
			continue
		}
		exp := cur.ExpiresAtValue()
		if !credentialSupersedesLedger(exp, a.ExpiresAt) || exp <= now+60 {
			continue
		}
		st, ok := h.cfg.Pool.Status(uid)
		if !ok || st.CredentialInvalid || st.Disabled {
			continue // 失效凭证不回写，哪怕它的 expiry 更晚
		}
		updates = append(updates, wbLedgerCredential{
			UID: uid, AccessToken: curTok, RefreshToken: cur.RefreshTokenValue(),
			Domain: cur.DomainValue(), ExpiresAt: exp,
		})
	}
	if len(updates) == 0 {
		return 0, nil
	}
	n, err := updateWBSwitchLedger(path, updates)
	if err != nil {
		return n, err
	}
	if n > 0 {
		log.Printf("[autosync] 已把号池里更新的登录态回写到 wb-switch 账本（%d 个），避免两边各刷各的导致 12153", n)
	}
	return n, nil
}
