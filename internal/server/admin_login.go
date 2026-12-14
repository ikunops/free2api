package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"free2api/internal/auth"
	"free2api/internal/source"
)

// ───────────────────────── 浏览器登录流程（添加账号 / 重新登录）─────────────────────────
//
// 与 cmd/login 同源（同一套上游端点与请求头），但改成「服务端持有会话 + 前端轮询」：
//
//	POST /admin/login/start  → 建会话，向上游要 state + authUrl，返回 {id,url,realm,expires_in}
//	GET  /admin/login/poll?id=… → 查会话；未完成 pending，完成则写凭证文件并返回 account
//	POST /admin/login/cancel?id=… → 放弃（关弹窗时调）
//
// 为什么不让前端直接轮询上游：上游 token 端点要 Origin/Referer/UA 头，且 state 是服务端
// 与上游之间的一次性凭据。放浏览器里做等于把上游协议暴露给页面，也会被 CORS 拦。

const (
	loginUpstreamBaseCN      = "https://copilot.tencent.com"
	loginUpstreamBaseGlobal  = "https://www.workbuddy.ai"
	loginClientUA            = "CLI/2.63.2 CodeBuddy/2.63.2"
	loginOriginRefererCN     = "https://www.codebuddy.cn"
	loginOriginRefererGlobal = "https://www.workbuddy.ai"
	loginSessionTTL          = 10 * time.Minute
)

type loginSession struct {
	ID        string
	Realm     string
	State     string
	AuthURL   string
	Note      string
	Overwrite bool
	Created   time.Time
	Done      bool
	Err       string
	Account   map[string]any
}

type loginStore struct {
	mu   sync.Mutex
	m    map[string]*loginSession
	auth string // auth 目录：完成后写凭证文件
}

var loginSessions = &loginStore{m: make(map[string]*loginSession)}

func (s *loginStore) put(sess *loginSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 顺手清理过期会话，避免长期挂着
	now := time.Now()
	for id, x := range s.m {
		if now.Sub(x.Created) > loginSessionTTL {
			delete(s.m, id)
		}
	}
	s.m[sess.ID] = sess
}

func (s *loginStore) get(id string) *loginSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[id]
}

func (s *loginStore) del(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
}

func newLoginID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func loginRealmBase(realm string) (base, origin string) {
	if realm == "global" {
		return loginUpstreamBaseGlobal, loginOriginRefererGlobal
	}
	return loginUpstreamBaseCN, loginOriginRefererCN
}

// loginDoJSON 带上游要求的那套头（Origin/Referer/X-Requested-With/UA）。
func loginDoJSON(client *http.Client, method, url, origin string, extra map[string]string, body io.Reader) ([]byte, int, error) {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/")
	req.Header.Set("User-Agent", loginClientUA)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return raw, resp.StatusCode, fmt.Errorf("upstream %d: %s", resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 200)])))
	}
	return raw, resp.StatusCode, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// adminLoginStart POST /admin/login/start
func (h *Handler) adminLoginStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Realm     string `json:"realm"`
		Note      string `json:"note"`
		Overwrite bool   `json:"overwrite"`
		Open      bool   `json:"open"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	realm := strings.TrimSpace(in.Realm)
	if realm == "" {
		realm = "cn"
	}
	if realm != "cn" && realm != "global" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "realm 只能是 cn 或 global")
		return
	}
	base, origin := loginRealmBase(realm)

	client := &http.Client{Timeout: 20 * time.Second}
	raw, _, err := loginDoJSON(client, http.MethodPost, base+"/v2/plugin/auth/state?platform=CLI", origin, nil, bytes.NewReader([]byte("{}")))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "upstream_unavailable", "向授权服务要 state 失败："+err.Error())
		return
	}
	// 上游是包裹结构：{code, msg, requestId, data:{state, authUrl}}。
	// 直接按顶层解析会拿不到值（实测踩过：报「缺 state/authUrl」而其实有）。
	var wrap struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			State   string `json:"state"`
			AuthURL string `json:"authUrl"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &wrap) != nil || wrap.Data.State == "" || wrap.Data.AuthURL == "" {
		writeOpenAIError(w, http.StatusBadGateway, "upstream_bad_response",
			"授权服务返回缺 state/authUrl（code="+fmt.Sprintf("%d", wrap.Code)+" msg="+wrap.Msg+"）")
		return
	}
	st := wrap.Data

	sess := &loginSession{
		ID: newLoginID(), Realm: realm, State: st.State, AuthURL: st.AuthURL,
		Note: strings.TrimSpace(in.Note), Overwrite: in.Overwrite, Created: time.Now(),
	}
	loginSessions.put(sess)

	writeJSON(w, http.StatusOK, map[string]any{
		"id": sess.ID, "url": sess.AuthURL, "realm": realm,
		"expires_in": int(loginSessionTTL.Seconds()),
	})
}

// adminLoginPoll GET /admin/login/poll?id=…
// pending：还没在浏览器里完成；done：已写入凭证并返回账号；error：上游失败。
func (h *Handler) adminLoginPoll(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	sess := loginSessions.get(id)
	if sess == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "登录会话不存在或已过期")
		return
	}
	if sess.Done {
		writeJSON(w, http.StatusOK, map[string]any{"status": "done", "account": sess.Account})
		return
	}
	if sess.Err != "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
		return
	}

	base, origin := loginRealmBase(sess.Realm)
	client := &http.Client{Timeout: 15 * time.Second}
	tokRaw, status, err := loginDoJSON(client, http.MethodGet, base+"/v2/plugin/auth/token?state="+sess.State, origin, nil, nil)
	if err != nil {
		// 上游在「还没登录」时返回非 2xx（code != 0），这不是错误，只是 pending。
		if status == 0 || status >= 500 {
			sess.Err = "上游 token 端点不可用：" + err.Error()
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "pending"})
		return
	}
	var tok struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if json.Unmarshal(tokRaw, &tok) != nil || tok.AccessToken == "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "pending"})
		return
	}

	// 拿 uid / nickname
	var acct struct {
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
	}
	if acctRaw, _, errAcct := loginDoJSON(client, http.MethodGet, base+"/v2/plugin/login/account?state="+sess.State, origin,
		map[string]string{"Authorization": "Bearer " + tok.AccessToken}, nil); errAcct == nil {
		_ = json.Unmarshal(acctRaw, &acct)
	}
	if acct.UID == "" {
		sess.Err = "登录成功但拿不到账号 UID"
		writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
		return
	}

	// 写凭证文件（与导入同构：扁平形，LoadDir 能直接读）
	expiresAt := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	realm := auth.ResolveRealm(sess.Realm, tok.Domain)
	file := struct {
		source.Flat
		Note string `json:"note,omitempty"`
	}{
		Flat: source.Flat{
			AccessToken:  tok.AccessToken,
			RefreshToken: tok.RefreshToken,
			ExpiresAt:    expiresAt,
			Domain:       tok.Domain,
			Realm:        realm,
			UID:          acct.UID,
			EnterpriseID: acct.EnterpriseID,
			Nickname:     acct.Nickname,
			Producer:     "workbuddy",
		},
		Note: sess.Note,
	}
	dir := h.cfg.AuthDir
	if dir == "" {
		sess.Err = "服务端没配置 auth_dir"
		writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		sess.Err = "创建 auth 目录失败：" + err.Error()
		writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
		return
	}
	path := filepath.Join(dir, source.AuthFileName(acct.UID))
	raw, _ := json.MarshalIndent(file, "", "  ")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		sess.Err = "写凭证文件失败：" + err.Error()
		writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
		return
	}
	// 让号池立刻认到这个号（热加载，与 /admin/sources/import 同口径）
	h.cfg.Pool.RescanAuthDir(dir)
	sess.Done = true
	sess.Account = map[string]any{"uid": acct.UID, "nickname": acct.Nickname, "realm": realm}
	writeJSON(w, http.StatusOK, map[string]any{"status": "done", "account": sess.Account})
}

// adminLoginCancel POST /admin/login/cancel?id=…
func (h *Handler) adminLoginCancel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		id = strings.TrimSpace(r.URL.Query().Get("id"))
	}
	loginSessions.del(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
