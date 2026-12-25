// accounts.go 账号管理端点：备注与删除。
//
//	POST   /admin/accounts/{uid}/note   {note: "主号"}   写/清备注（空串 = 清除）
//	DELETE /admin/accounts/{uid}                         从号池删除账号
//
// 备注存在号池状态里（见 pool.SetNote）；删除的事实来源是凭证文件——文件删了，号池对齐
// （RescanAuthDir → SyncToDir）时自然把它摘掉，state.json 下次落盘也就不再有它。
// 同时把 uid 记入删除抑制名单，避免 autosync 在下一轮从外部来源把刚删的号自动导回。
package server

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"free2api/internal/source"
)

// adminAccountNote 写/清账号备注。uid 不在池里 → 404。
func (h *Handler) adminAccountNote(w http.ResponseWriter, r *http.Request) {
	uid, ok := adminUID(w, r)
	if !ok {
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "请求体不是合法 JSON: "+err.Error())
				return
			}
		}
	}
	if h.cfg.Pool == nil || !h.cfg.Pool.SetNote(uid, body.Note) {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "account not found: "+uid)
		return
	}
	st, _ := h.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"uid": uid, "note": st.Note})
}

// adminAccountDelete 从号池删除账号：记删除抑制名单 → 删凭证文件 → 清来源台账条目 → 号池对齐。
// 不可逆：凭证文件里是 refresh token，删了只能重新登录或从别处重新导入。
// 文件已经不在（只剩 state.json 残留 / 账本孤儿）时照常走完对齐，保证池里不再有它。
func (h *Handler) adminAccountDelete(w http.ResponseWriter, r *http.Request) {
	uid, ok := adminUID(w, r)
	if !ok {
		return
	}
	if h.cfg.Pool == nil {
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", "pool not initialized")
		return
	}
	if _, exists := h.cfg.Pool.Status(uid); !exists {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "account not found: "+uid)
		return
	}
	dir := strings.TrimSpace(h.cfg.AuthDir)
	if dir == "" {
		writeOpenAIError(w, http.StatusInternalServerError, "delete_failed", "服务端没配置 auth_dir，无法定位凭证文件")
		return
	}

	// 凭证文件按「文件里记的 uid」反查，而不是拿 URL 里的 uid 拼文件名：历史文件名
	// （login.sh 写的 workbuddy-<uid>.json、手工改过名的）不一定等于 AuthFileName(uid)。
	// 同一 uid 可能残留多份凭证文件，全部删掉，避免池对齐后又从另一份读回来。
	targets := make([]string, 0, 1)
	seen := map[string]bool{}
	if cands, err := source.ListAuths(dir); err == nil {
		for _, c := range cands {
			if c.ID != uid || c.ImportedAs == "" {
				continue
			}
			path := filepath.Join(dir, filepath.Base(c.ImportedAs))
			if !seen[path] {
				seen[path] = true
				targets = append(targets, path)
			}
		}
	}
	if len(targets) == 0 {
		targets = append(targets, filepath.Join(dir, source.AuthFileName(uid)))
	}

	// 先记抑制名单再删文件：防止 autosync 在删除与重扫之间把账号重新写回来。
	if err := markAccountDeleted(dir, uid); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "delete_failed",
			"记录删除抑制名单失败："+err.Error())
		return
	}

	removed := false
	for _, path := range targets {
		if err := os.Remove(path); err == nil {
			removed = true
		} else if !os.IsNotExist(err) {
			_ = clearDeletedAccounts(dir, []string{uid})
			writeOpenAIError(w, http.StatusInternalServerError, "delete_failed",
				"凭证文件删不掉："+err.Error())
			return
		}
	}

	// 清来源台账里的孤儿，避免删除后「来源分布」仍残留该账号。
	reg := source.LoadRegistry(dir)
	all := reg.All()
	keep := make([]string, 0, len(all))
	for id := range all {
		if id != uid {
			keep = append(keep, id)
		}
	}
	_ = reg.Prune(keep)

	h.cfg.Pool.RescanAuthDir(dir)
	if h.wbOKToken != nil {
		h.wbOKMu.Lock()
		delete(h.wbOKToken, uid)
		h.wbOKMu.Unlock()
	}
	_, still := h.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{
		"uid":     uid,
		"removed": removed,
		// still=true 说明文件已不在但池里还留着（凭证目录监听没对齐 / 还有别处副本）：前端据此提示刷新。
		"still_in_pool": still,
	})
}
