package server

import (
	"net/http"
	"strings"
)

// adminOwnershipRelease POST /admin/accounts/{uid}/ownership/release
// 同机显式让权：F2A 把最新 token 与 owner=wbsplus 写入共享控制面，自己的 auth
// 文件退回只读借用标记。跨机/无共享文件时这里会失败并提示去 wbsplus 重新登录。
func (h *Handler) adminOwnershipRelease(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeOpenAIError(w, http.StatusBadRequest, "uid_required", "缺少 uid")
		return
	}
	if h.ownership == nil {
		writeOpenAIError(w, http.StatusConflict, "ownership_unavailable", "未启用账号级单写者控制面")
		return
	}
	if err := h.ownership.ReleaseToWBSPlus(uid); err != nil {
		writeOpenAIError(w, http.StatusConflict, "release_blocked", err.Error())
		return
	}
	// 控制面已切到 wbsplus；本地凭证立即去掉 Writer 标记，避免残留刷新资格。
	if a := h.cfg.Pool.AuthByUID(uid); a != nil {
		a.SetCredentialOwner("wb-switch")
		a.SetOwnership("", 0)
		_ = a.SaveAtomic()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": uid, "owner": roleWBSPlus,
		"note": "已交还 WB-Switch-Plus；同机 wbsplus 下次刷新会从共享控制面读取最新令牌",
	})
}