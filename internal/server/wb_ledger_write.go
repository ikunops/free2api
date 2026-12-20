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
//
// 健壮性约束：
//   - 进程内用互斥锁串行化写账本，临时文件带 pid，避免登录与 autosync 互相踩；
//   - 写前重读校验（乐观并发）：若 wb-switch 刚改过账本，重新读并重放修改，不覆盖别人的新内容；
//   - 登录回写带 Force + 写后校验重试；新 access_token 的 JWT sid 同步进 auth_raw.sessionState，
//     避免 wb-switch 拿着旧会话的 sessionState 操作新令牌。

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

// wbLedgerWriteMu 串行化本进程内对 wb-switch 账本的所有写入
// （浏览器登录回写与 autosync 对账可能并发）。
var wbLedgerWriteMu sync.Mutex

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
	// Force=true 用于「用户刚刚在浏览器里完成登录」：这份会话必然是新的，
	// 即使账本里旧令牌的 expiry 不正常地更晚也必须覆盖，不能因降级保护拒写。
	Force bool
}

// wbDefaultRefreshExtra 默认 refresh 有效期比 access 多 2 天减 1 秒（与 wb-switch 一致）。
const wbDefaultRefreshExtra int64 = 172799

// jwtSessionID 从 JWT access_token 的 payload 取会话 id（session_state / sid）。
// 免费层/WorkBuddy 的 JWT 里两者通常相同；取不到返回空串，不报错。
func jwtSessionID(token string) string {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		SessionState string `json:"session_state"`
		SID          string `json:"sid"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	if claims.SessionState != "" {
		return claims.SessionState
	}
	return claims.SID
}

// updateWBSwitchLedger 读取 wb-switch 账本，把匹配 UID 的条目更新为给定凭证，
// 原子写回。返回实际改动的条目数；账本不存在或没有匹配 UID 时返回 0 且不建文件。
// 兼容顶层数组（新版）与 {"0":{...}} 对象（旧版），并保留所有未知字段。
func updateWBSwitchLedger(path string, creds []wbLedgerCredential) (int, error) {
	if strings.TrimSpace(path) == "" || len(creds) == 0 {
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

	wbLedgerWriteMu.Lock()
	defer wbLedgerWriteMu.Unlock()

	var lastErr error
	for round := 0; round < 5; round++ {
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
		if len(bytes.TrimSpace(raw)) == 0 {
			return 0, nil
		}
		out, changed, err := applyWBUpdates(raw, byUID)
		if err != nil {
			return 0, err
		}
		if changed == 0 {
			return 0, nil
		}

		// 乐观并发校验：从读取到准备写回的窗口里，若 wb-switch 刚写过账本，
		// 丢弃本次结果并重新读取重放，避免用旧快照覆盖它刚更新的其它账号。
		cur, err := os.ReadFile(path)
		if err != nil {
			lastErr = err
			time.Sleep(60 * time.Millisecond)
			continue
		}
		if !bytes.Equal(cur, raw) {
			lastErr = fmt.Errorf("wb-switch 账本在写入期间发生变化")
			time.Sleep(60 * time.Millisecond)
			continue
		}

		mode := fi.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
		tmp := fmt.Sprintf("%s.free2api.%d.tmp", path, os.Getpid())
		if err := os.WriteFile(tmp, out, mode); err != nil {
			return 0, err
		}
		var rerr error
		for attempt := 0; attempt < 8; attempt++ {
			if rerr = os.Rename(tmp, path); rerr == nil {
				break
			}
			time.Sleep(80 * time.Millisecond)
		}
		if rerr != nil {
			_ = os.Remove(tmp)
			lastErr = rerr
			time.Sleep(80 * time.Millisecond)
			continue
		}
		return changed, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("写入 wb-switch 账本重试耗尽")
	}
	return 0, lastErr
}

// applyWBUpdates 在给定账本原始 JSON 上应用所有更新，返回新 JSON 与改动条目数。
func applyWBUpdates(raw []byte, byUID map[string]wbLedgerCredential) ([]byte, int, error) {
	trimmed := strings.TrimSpace(string(raw))
	changed := 0
	var out []byte
	var err error
	if strings.HasPrefix(trimmed, "[") {
		var arr []map[string]any
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, 0, fmt.Errorf("解析 wb-switch 账本（数组）失败：%w", err)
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
			return nil, 0, nil
		}
		out, err = json.MarshalIndent(arr, "", "  ")
	} else {
		var obj map[string]map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, 0, fmt.Errorf("解析 wb-switch 账本（对象）失败：%w", err)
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
			return nil, 0, nil
		}
		out, err = json.MarshalIndent(obj, "", "  ")
	}
	if err != nil {
		return nil, 0, err
	}
	out = append(out, '\n')
	return out, changed, nil
}

// applyWBLedgerCredential 把一条新凭证写入账本条目，保留未知字段。
// 返回是否发生了实际改动；非 Force 模式下，若条目里已有更晚过期的不同令牌，不降级覆盖。
func applyWBLedgerCredential(e map[string]any, c wbLedgerCredential) bool {
	if e == nil {
		return false
	}
	oldExp := epochSeconds(e["expiresAt"])
	oldTok, _ := e["access_token"].(string)
	if !c.Force && oldExp > c.ExpiresAt && strings.TrimSpace(oldTok) != strings.TrimSpace(c.AccessToken) {
		return false
	}
	oldNeeds, _ := e["needs_relogin"].(bool)
	oldReason, _ := e["needs_relogin_reason"].(string)
	oldRefTok, _ := e["refresh_token"].(string)
	oldRaw, _ := e["auth_raw"].(map[string]any)
	oldSess := ""
	if oldRaw != nil {
		oldSess, _ = oldRaw["sessionState"].(string)
	}
	newSess := jwtSessionID(c.AccessToken)
	changed := oldTok != c.AccessToken || oldExp != c.ExpiresAt || oldNeeds || oldReason != "" ||
		(c.RefreshToken != "" && oldRefTok != c.RefreshToken) ||
		(newSess != "" && oldSess != newSess)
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
	if newSess != "" {
		rawMap["sessionState"] = newSess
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

// ledgerEntryMatches 读回账本，确认指定 UID 是否已指向 token 且不再是 needs_relogin。
// found=false 表示账本里没有这个 UID（不属于 wb-switch 管理，回写应为空操作）。
func ledgerEntryMatches(path, uid, token string) (found, match bool, err error) {
	accs, _, err := readWBSwitchLedger(path)
	if err != nil {
		return false, false, err
	}
	wantSess := jwtSessionID(token)
	for _, a := range accs {
		if a.UID != uid {
			continue
		}
		if strings.TrimSpace(a.AccessToken) != strings.TrimSpace(token) || a.NeedsRelogin {
			return true, false, nil
		}
		if wantSess != "" && a.WBSessionState != "" && a.WBSessionState != wantSess {
			return true, false, nil
		}
		return true, true, nil
	}
	return false, false, nil
}

// syncLoginCredentialToWBLedger 在 F2A 完成浏览器登录后，把新凭证强制回写 wb-switch 账本，
// 并读回校验；失败会短暂重试。账本里没有该 UID（或本机没装 wb-switch）时是空操作，不新增条目。
func (h *Handler) syncLoginCredentialToWBLedger(uid, nickname string, c wbLedgerCredential) error {
	if h == nil {
		return nil
	}
	c.UID = uid
	c.Force = true
	path := h.wbLedgerPath()
	label := nickname
	if label == "" {
		label = uid
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		n, err := updateWBSwitchLedger(path, []wbLedgerCredential{c})
		if err != nil {
			lastErr = err
			time.Sleep(120 * time.Millisecond)
			continue
		}
		if n == 0 {
			// 可能是账本里没这个 UID，也可能本来就一致；读回确认。
			found, match, rerr := ledgerEntryMatches(path, uid, c.AccessToken)
			if rerr != nil {
				lastErr = rerr
				time.Sleep(120 * time.Millisecond)
				continue
			}
			if !found {
				return nil // 该号不归 wb-switch 账本管，空操作
			}
			if match {
				return nil
			}
			lastErr = fmt.Errorf("账本内容未更新到新凭证")
			time.Sleep(120 * time.Millisecond)
			continue
		}
		found, match, rerr := ledgerEntryMatches(path, uid, c.AccessToken)
		if rerr == nil && found && match {
			log.Printf("[login] 已把「%s」的新登录态回写并校验 wb-switch 账本，旧账本不会再拿旧 refresh token 抢刷", label)
			return nil
		}
		if rerr != nil {
			lastErr = rerr
		} else {
			lastErr = fmt.Errorf("回写后读回校验不一致")
		}
		time.Sleep(120 * time.Millisecond)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未知错误")
	}
	return lastErr
}

// syncNewerPoolCredsToWBLedger 把号池里比账本更新且已知可用的凭证回写账本。
// 覆盖的场景：F2A 登录（兜底）、桌面端/导入带来的新凭证、之前回写失败后的下一轮重试；
// 同令牌但 auth_raw.sessionState 还是旧会话的，也顺手修正（否则 wb-switch 可能拿旧会话 id 操作新令牌）。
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
		if curTok == "" {
			continue
		}
		st, ok := h.cfg.Pool.Status(uid)
		if !ok || st.CredentialInvalid || st.Disabled {
			continue // 失效凭证不回写，哪怕它的 expiry 更晚
		}
		exp := cur.ExpiresAtValue()
		if curTok == strings.TrimSpace(a.AccessToken) {
			// 同一把令牌：只有当账本 auth_raw.sessionState 明显落后于 JWT 的会话 id 时才修。
			wantSess := jwtSessionID(curTok)
			if wantSess == "" || a.WBSessionState == wantSess {
				continue
			}
			if a.ExpiresAt > exp {
				exp = a.ExpiresAt // 修复 sessionState 不缩短账本已有有效期
			}
			updates = append(updates, wbLedgerCredential{
				UID: uid, AccessToken: curTok, RefreshToken: cur.RefreshTokenValue(),
				Domain: cur.DomainValue(), ExpiresAt: exp,
			})
			continue
		}
		// 账本条目缺 expiry（0）时也视为可更新；账本有 expiry 则必须比它更新。
		if exp <= now+60 || (a.ExpiresAt > 0 && exp <= a.ExpiresAt) {
			continue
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
