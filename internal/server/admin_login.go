package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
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
	// 显式接管（owner=f2a_pending → 新会话 → owner=f2a）。TakeoverUID 为空表示普通登录。
	TakeoverUID   string
	TakeoverEpoch int64
	PrevRecord    *ownershipRecord
	TokenIssued   bool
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
		Takeover  bool   `json:"takeover"`
		UID       string `json:"uid"`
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
	// 普通登录：活跃 wb-switch 账本期间拒绝，避免形成第二份 refresh token。
	// 显式接管（takeover=true + uid）：先在共享控制面写 owner=f2a_pending / epoch++，
	// 让 wbsplus 立即停刷；再走浏览器登录获取全新会话，成功后 owner=f2a。
	takeoverUID := strings.TrimSpace(in.UID)
	if in.Takeover && takeoverUID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "uid_required", "显式接管必须指定要接管的账号 uid")
		return
	}
	if !in.Takeover && h.owner != nil && h.owner.hasActiveLedger() {
		writeOpenAIErrorHint(w, http.StatusConflict, "wb_ledger_active",
			"检测到活跃的 WB-Switch-Plus 账本，普通登录已拒绝以避免产生双 Writer",
			"如确认要改由 free2api 刷新，请对该账号发起「在 F2A 登录并接管」(takeover=true)，旧 Writer 会立即停刷。")
		return
	}
	var takeEpoch int64
	var prevRec *ownershipRecord
	if in.Takeover && takeoverUID != "" && h.ownership != nil {
		var terr error
		takeEpoch, prevRec, terr = h.ownership.BeginTakeover(takeoverUID)
		if terr != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "takeover_failed", "写入接管状态失败："+terr.Error())
			return
		}
	}
	base, origin := loginRealmBase(realm)

	client := newLoginHTTPClient()
	raw, _, err := loginDoJSON(client, http.MethodPost, base+"/v2/plugin/auth/state?platform=CLI", origin, nil, bytes.NewReader([]byte("{}")))
	if err != nil {
		if in.Takeover && takeoverUID != "" && h.ownership != nil {
			_ = h.ownership.CancelTakeover(takeoverUID, takeEpoch, prevRec)
		}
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
		client: client, TakeoverUID: takeoverUID, TakeoverEpoch: takeEpoch, PrevRecord: prevRec,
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
	// 从这一刻起上游已经签发了新会话，取消接管不再回退旧 Writer（旧会话可能已失效）。
	sess.TokenIssued = true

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
	// 账号级单写者归属：接管必须登对账号；普通登录遇到已有 Writer/活跃账本时拒绝。
	epoch := int64(0)
	if sess.TakeoverUID != "" {
		if acct.UID != sess.TakeoverUID {
			sess.Err = "登录的账号与要接管的 UID 不一致：浏览器登录的是 " + acct.UID
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
			return
		}
		epoch = sess.TakeoverEpoch
	} else {
		if h.owner != nil && h.owner.ledgerBlocksUID(acct.UID) {
			sess.Err = "该账号由 WB-Switch-Plus 活跃账本管理；请使用「在 F2A 登录并接管」(takeover=true, uid=该账号) 获取全新会话"
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
			return
		}
		if h.ownership != nil {
			var cerr error
			epoch, cerr = h.ownership.ClaimFreshLogin(acct.UID, tok.AccessToken, tok.RefreshToken,
				time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second).Unix())
			if cerr != nil {
				sess.Err = "该账号已有其他 Writer，不能普通登录；请显式接管：" + cerr.Error()
				writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
				return
			}
		}
	}
	expiresAt := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	if sess.TakeoverUID != "" && h.ownership != nil {
		if err := h.ownership.CompleteTakeover(acct.UID, epoch, tok.AccessToken, tok.RefreshToken, expiresAt); err != nil {
			sess.Err = "完成接管失败：" + err.Error()
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "error": sess.Err})
			return
		}
	}

	// 写凭证文件（与导入同构：扁平形，LoadDir 能直接读）
	realm := auth.ResolveRealm(sess.Realm, tok.Domain)
	instID := ""
	if h.ownership != nil {
		instID = h.ownership.InstanceID()
	}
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
			// 本机登录/显式接管写入本机实例 ID 与 epoch；拷到其它机器 instance 不匹配即只读。
			CredentialOwner: "f2a",
			WriterInstance:  instID,
			OwnershipEpoch:  epoch,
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
	// 备注同步进号池状态（凭证文件里的 note 在后续 token 刷新时会被覆盖掉，
	// 真正的持久化事实源是 state.json）；显式重新登录同时撤销删除抑制。
	if strings.TrimSpace(sess.Note) != "" {
		h.cfg.Pool.SetNote(acct.UID, sess.Note)
	}
	_ = clearDeletedAccounts(dir, []string{acct.UID})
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
	// 仅在浏览器提交登录前允许安全取消：恢复接管前归属；已签发新 token 后只能继续完成。
	sess := loginSessions.get(id)
	if sess != nil && sess.TakeoverUID != "" && h.ownership != nil {
		if sess.TokenIssued {
			writeOpenAIError(w, http.StatusConflict, "takeover_in_progress",
				"浏览器已经提交登录并签发新会话，不能回退旧 Writer；请继续轮询完成接管")
			return
		}
		_ = h.ownership.CancelTakeover(sess.TakeoverUID, sess.TakeoverEpoch, sess.PrevRecord)
	}
	loginSessions.del(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
