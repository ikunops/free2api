package server

// admin_checkin.go 管理页「立即签到」（POST /admin/accounts/{uid}/checkin）。
//
// 背景：内嵌控制台的账号菜单里一直有「立即签到」这一项（webui/index.html 的
// poolMenuItems / checkinAccount），但后端从未注册过这个路由——点了就是 404
// （死按钮）。这里接通：gateway 注入 scheduler.CheckinOne 回调，server 只负责
// HTTP/JSON，不反向依赖 scheduler 包（与 growth_admin.go 同一套注入风格）。
// 签到与全量签到共用同一套门控（producer / global / 刷新所有权），不会绕过保护。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

func (h *Handler) adminAccountCheckin(w http.ResponseWriter, r *http.Request) {
	uid, ok := adminUID(w, r)
	if !ok {
		return
	}
	if h.cfg.CheckinOne == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "checkin_unavailable",
			"当前实例未注入签到调度器，无法手动签到")
		return
	}
	if h.cfg.Pool != nil && h.cfg.Pool.AuthByUID(uid) == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "account not found: "+uid)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	out, err := h.cfg.CheckinOne(ctx, uid)
	if err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			status = http.StatusGatewayTimeout
		case strings.Contains(err.Error(), "already running"):
			status = http.StatusConflict
		case strings.Contains(err.Error(), "not found"):
			status = http.StatusNotFound
		}
		writeOpenAIError(w, status, "checkin_failed", err.Error())
		return
	}
	// scheduler.CheckinOutcome 的 JSON（uid/nickname/status/credits/detail）直接当回执，
	// 再补控制台 toast 用的 ok / note 两个字段。
	raw, _ := json.Marshal(out)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m == nil {
		m = map[string]any{}
	}
	st, _ := m["status"].(string)
	detail, _ := m["detail"].(string)
	m["ok"] = st == "ok" || st == "already"
	switch st {
	case "ok":
		m["note"] = "已签到"
	case "already":
		m["note"] = "今天已签到过了"
	case "skipped":
		if detail != "" {
			m["note"] = "未签到：" + detail
		} else {
			m["note"] = "未签到（已跳过）"
		}
	default:
		if detail != "" {
			m["note"] = "签到失败：" + detail
		} else {
			m["note"] = "签到失败"
		}
	}
	writeJSON(w, http.StatusOK, m)
}
