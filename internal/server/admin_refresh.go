package server

import (
	"errors"
	"net/http"
	"strings"

	"free2api/internal/upstream"
)

// adminAccountRefresh 手动把某个账号的访问凭证换新（POST /admin/accounts/{uid}/refresh）。
//
// 为什么需要它：正常请求路径只在「临近过期」时才自动 refresh（见 handler.go 的
// NeedsRefresh 分支）。但面板上常遇到两种需要立刻换新的情况：
//   - 号被上游判定失效、但 refresh_token 还有效（先换一次就知道是不是真死了）
//   - 怀疑凭证状态不一致，想强制对齐上游（不必等过期）
//
// 与自动路径同口径：成功后 BackfillRealm + SaveAtomic 落盘；失败按错误类型区分
// 「会话真死」与「临时失败」，只有前者才计连续 12153（一次失败不杀号）。
func (h *Handler) adminAccountRefresh(w http.ResponseWriter, r *http.Request) {
	uid, ok := adminUID(w, r)
	if !ok {
		return
	}
	acct := h.cfg.Pool.AuthByUID(uid)
	if acct == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "account not found: "+uid)
		return
	}
	// 长期密钥号（zcode/opencode/kilo 这类没有 refresh_token）换了也没意义，明确拒绝，
	// 免得面板上点了「刷新凭证」得到一句语焉不详的 no refreshToken。
	if strings.TrimSpace(acct.RefreshTokenValue()) == "" {
		writeOpenAIError(w, http.StatusConflict, "no_refresh_token",
			"该账号没有 refreshToken（长期密钥类型），无需刷新")
		return
	}
	// 该号归外部管理器（wb-switch）→ 网关不抢刷：refresh_token 一次性，谁先刷另一边就作废。
	if h.refreshOwnerOf(uid) == ownerExternal {
		writeOpenAIErrorHint(w, http.StatusConflict, "refresh_blocked",
			"该账号登录态由 wb-switch 维护（owner=external），网关不抢刷，避免 refresh token 互相作废",
			"等 wb-switch 刷新后由自动同步带入；要立即用本机最新登录态可点「从本机登录态更新」。停用 wb-switch 时账本消失/超时后会自动接管刷新。")
		return
	}
	if err := h.cfg.Upstream.RefreshToken(acct); err != nil {
		var ue *upstream.Error
		if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
			h.cfg.Pool.NoteSessionDead(uid)
			writeOpenAIError(w, http.StatusBadGateway, "session_dead",
				"上游判定该账号会话已失效，需要重新登录："+err.Error())
			return
		}
		h.cfg.Pool.NoteError(uid)
		writeOpenAIError(w, http.StatusBadGateway, "refresh_failed", "刷新凭证失败："+err.Error())
		return
	}
	acct.BackfillRealm()
	if err := acct.SaveAtomic(); err != nil {
		// 换了但没落盘：下次重启会回到旧 token，必须让调用方看到
		writeOpenAIError(w, http.StatusInternalServerError, "save_failed",
			"凭证已刷新但写回文件失败（重启后会回退）："+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": uid,
		"expires_at": acct.ExpiresAtValue(),
		"nickname":   acct.Nickname,
	})
}
