
// qoder_credit_admin.go Qoder 每日 Credits 手动触发入口。
// 与成长任务面板同口径：handler 只负责 HTTP/JSON，实际领取由 gateway 注入的回调完成。
package server

import (
	"context"
	"net/http"
	"time"
)

func (h *Handler) adminQoderCreditRun(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	out, err := h.cfg.QoderCreditRun(ctx)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "qoder_credit_run_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}