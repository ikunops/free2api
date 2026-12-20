package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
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
	// client 会话级 HTTP 客户端（带 cookie jar）：与 cmd/login 一致，state/token/account
	// 三次调用必须共享同一套 cookie，否则上游可能认不出是同一个授权会话。
	client *http.Client
	// pollMu 串行化同一会话的并发轮询（定时轮询 + 用户点「手动检查」可能同时到达，
	// 并发消费同一个一次性 state 会导致后到的请求报错/拿不到账号）。
	pollMu sync.Mutex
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

// loginAPIError 上游 {code,msg,data} 信封里 code != 0 的业务错误（如 11217 login ing...）。
type loginAPIError struct {
	Code int
	Msg  string
}

func (e *loginAPIError) Error() string {
	return fmt.Sprintf("upstream code=%d msg=%s", e.Code, e.Msg)
}

// loginDoJSON 带上游要求的那套头（Origin/Referer/X-Requested-With/UA），
// 并按上游 {code,msg,data} 信封解包：code!=0 返回 *loginAPIError；code==0 返回 data。
// 兼容上游直接返回顶层 JSON（无 code 字段时原样返回）。
// 之前这里没解包：token 端点完成时返回 {code:0,data:{accessToken...}} 会被当成空 token，
// 导致前端永远停在「等待登录」，即使浏览器已经显示登录成功——与 cmd/login 的 doJSON 对齐。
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
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return raw, resp.StatusCode, nil // 非 JSON 信封：原样交给调用方判定
	}
	if env.Code != 0 {
		return env.Data, resp.StatusCode, &loginAPIError{Code: env.Code, Msg: env.Msg}
	}
	if len(env.Data) > 0 && strings.TrimSpace(string(env.Data)) != "null" {
		return env.Data, resp.StatusCode, nil
	}
	return raw, resp.StatusCode, nil
}

func newLoginHTTPClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Timeout: 20 * time.Second, Jar: jar}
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

	client := newLoginHTTPClient()
	raw, _, err := loginDoJSON(client, http.MethodPost, base+"/v2/plugin/auth/state?platform=CLI", origin, nil, bytes.NewReader([]byte("{}")))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "upstream_unavailable", "向授权服务要 state 失败："+err.Error())
		return
	}
	// loginDoJSON 已解包 {code,msg,data}，raw 直接是 data:{state, authUrl}。
	var st struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if json.Unmarshal(raw, &st) != nil || st.State == "" || st.AuthURL == "" {
		writeOpenAIError(w, http.StatusBadGateway, "upstream_bad_response",
			"授权服务返回缺 state/authUrl")
		return
	}

	sess := &loginSession{
		ID: newLoginID(), Realm: realm, State: st.State, AuthURL: st.AuthURL,
		Note: strings.TrimSpace(in.Note), Overwrite: in.Overwrite, Created: time.Now(),
		client: client,
	}
	loginSessions.put(sess)

	openErr := ""
	if in.Open {
		// 在系统默认浏览器（Edge/Chrome）打开授权页，复用用户已有登录态/密码管理器；
		// 不能用前端 window.open —— 桌面端 WebView2 里会开一个隔离的新窗口，
		// 登录成功后的会话与系统浏览器不共享，用户也分不清该回哪里。
		if err := openSystemBrowser(st.AuthURL); err != nil {
			openErr = "系统浏览器没打开：" + err.Error()
		}
	}
	resp := map[string]any{
		"id": sess.ID, "url": st.AuthURL, "realm": realm,
		"expires_in": int(loginSessionTTL.Seconds()),
	}
	if openErr != "" {
		resp["open_error"] = openErr
	}
	writeJSON(w, http.StatusOK, resp)
}

// adminLoginOpen POST /admin/login/open?id=… 用系统默认浏览器重新打开当前会话的授权页。
func (h *Handler) adminLoginOpen(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	sess := loginSessions.get(id)
	if sess == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "登录会话不存在或已过期")
		return
	}
	if err := openSystemBrowser(sess.AuthURL); err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "open_browser_failed", "系统浏览器没打开："+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": sess.AuthURL})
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
	sess.pollMu.Lock()
	defer sess.pollMu.Unlock()
	if sess.Done {
		writeJSON(w, http.StatusOK, map[string]any{"status": "done", "account": sess.Account})
		return
	}
	if sess.Err != "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
		return
	}

	base, origin := loginRealmBase(sess.Realm)
	client := sess.client
	if client == nil {
		client = newLoginHTTPClient()
		sess.client = client
	}
	tokRaw, status, err := loginDoJSON(client, http.MethodGet, base+"/v2/plugin/auth/token?state="+sess.State, origin, nil, nil)
	if err != nil {
		// 上游在「还没登录」时返回 HTTP 200 + code=11217（login ing...），这是 pending 不是错误；
		// 其它 4xx 业务码也按 pending 处理，等用户去浏览器完成授权。
		if status == 0 || status >= 500 {
			sess.Err = "上游 token 端点不可用：" + err.Error()
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "pending"})
		return
	}
	var tok struct {
		AccessToken      string `json:"accessToken"`
		RefreshToken     string `json:"refreshToken"`
		ExpiresIn        int64  `json:"expiresIn"`
		RefreshExpiresIn int64  `json:"refreshExpiresIn"`
		Domain           string `json:"domain"`
		TokenType        string `json:"tokenType"`
		Scope            string `json:"scope"`
	}
	if json.Unmarshal(tokRaw, &tok) != nil || tok.AccessToken == "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "pending"})
		return
	}

	// 拿 uid / nickname（loginDoJSON 已解包 data，acctRaw 直接是 {uid,enterpriseId,nickname...}）
	var acct struct {
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
	}
	acctRaw, _, errAcct := loginDoJSON(client, http.MethodGet, base+"/v2/plugin/login/account?state="+sess.State, origin,
		map[string]string{"Authorization": "Bearer " + tok.AccessToken}, nil)
	if errAcct == nil {
		_ = json.Unmarshal(acctRaw, &acct)
	}
	if acct.UID == "" {
		if errAcct != nil {
			sess.Err = "登录成功但读取账号信息失败：" + errAcct.Error()
		} else {
			sess.Err = "登录成功但拿不到账号 UID"
		}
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
	// 同步回 wb-switch 账本：同一账号两边各持一把 refresh_token 会互相吊销（12153）。
	// 回写失败不阻断登录（凭证文件已落盘），下一轮 autosync 还会再兜底回写。
	if err := h.syncLoginCredentialToWBLedger(acct.UID, acct.Nickname, wbLedgerCredential{
		AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, Domain: tok.Domain,
		ExpiresAt: expiresAt, ExpiresIn: tok.ExpiresIn, RefreshExpiresIn: tok.RefreshExpiresIn,
		TokenType: tok.TokenType, Scope: tok.Scope,
	}); err != nil {
		log.Printf("WARN: [login] 登录成功但回写 wb-switch 账本失败（autosync 会继续重试）：%v", err)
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
