package server

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	"free2api/internal/source"
)

// ────────────── 恢复本机登录态（GET /admin/recover，POST /admin/recover）──────────────
//
// 场景：号池里的号「登录已失效」，但本机某个客户端（WorkBuddy 桌面端 / switch 账本 /
// ZCode 应用 / Qoder）里恰好还有一份能用的登录态。本端点扫这些来源，按 UID 对回
// 失效的号，用户点一下就把本机那份凭证覆盖进号池——不用重新扫码登录。
//
// GET  列出：{items: [{uid, kind, kind_label, nickname, in_pool, changed, usable, ...}], sources: [...]}
// POST 执行：body {kind, ids:[uid,...]} → 逐个用本机登录态覆盖，返回 {result:{imported,failed}}

type recoverItem struct {
	UID      string `json:"uid"`
	Kind     string `json:"kind"`
	KindName string `json:"kind_label"`
	Nickname string `json:"nickname,omitempty"`
	InPool   bool   `json:"in_pool"`
	Changed  bool   `json:"changed"` // 本机这份和池里那份不一样（才值得找回）
	Usable   bool   `json:"usable"`
	Expires  int64  `json:"expires_at,omitempty"`
	PoolNick string `json:"pool_nickname,omitempty"`
}

type recoverSource struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Count int    `json:"count"`
	Note  string `json:"note,omitempty"`
}

func recoverKindLabel(kind string) string {
	switch kind {
	case "workbuddy-desktop", "wb-desk":
		return "WorkBuddy 桌面端"
	case "wb-switch":
		return "switch 账本"
	case "zcode-app":
		return "ZCode 应用登录态"
	case "qoder-app":
		return "Qoder 应用登录态"
	case "opencode":
		return "OpenCode"
	case "kilo":
		return "Kilo Code"
	case "auths":
		return "本机凭证目录"
	}
	return kind
}

// adminRecover GET /admin/recover —— 扫本机各来源，和号池比对，列出可找回的号。
func (h *Handler) adminRecover(w http.ResponseWriter, r *http.Request) {
	items, sources := h.scanRecoverSources()
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "sources": sources})
}

// adminRecoverImport POST /admin/recover —— 用本机登录态覆盖指定账号的凭证。
func (h *Handler) adminRecoverImport(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind string   `json:"kind"`
		IDs  []string `json:"ids"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "请求体不是合法 JSON: "+err.Error())
			return
		}
	}
	if len(in.IDs) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "ids 不能为空")
		return
	}
	// 复用已实现、已测试的导入通道：构造一个同形的请求体转给 adminSourceImport。
	// 找回 = 用本机那份凭证覆盖池里同 uid 的文件，和「导入」是同一条写入路径。
	body, _ := json.Marshal(map[string]any{"kind": in.Kind, "ids": in.IDs, "method": "app"})
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(strings.NewReader(string(body)))
	r2.ContentLength = int64(len(body))
	h.adminSourceImport(w, r2)
}

// scanRecoverSources 扫所有「本机登录态」来源，和号池里的账号比对。
// 返回可直接给面板用的 items（只列池内已有的号：池里没有的走「获取源」导入，不走找回）。
func (h *Handler) scanRecoverSources() ([]recoverItem, []recoverSource) {
	kinds := []string{"workbuddy-desktop", "wb-switch", "zcode-app", "qoder-app", "opencode", "kilo"}
	// 池内账号索引（uid → nickname / 是否禁用）
	type poolInfo struct {
		nick   string
		exists bool
	}
	pool := map[string]poolInfo{}
	for _, st := range h.cfg.Pool.List() {
		pool[st.UID] = poolInfo{nick: st.Nickname, exists: true}
	}

	var items []recoverItem
	var sources []recoverSource
	for _, kind := range kinds {
		cands, note, err := h.candidatesForKind(kind)
		if err != nil {
			sources = append(sources, recoverSource{Kind: kind, Name: recoverKindLabel(kind), Count: 0, Note: err.Error()})
			continue
		}
		sources = append(sources, recoverSource{Kind: kind, Name: recoverKindLabel(kind), Count: len(cands), Note: note})
		for _, c := range cands {
			p, inPool := pool[c.ID]
			items = append(items, recoverItem{
				UID: c.ID, Kind: kind, KindName: recoverKindLabel(kind),
				Nickname: c.Label, InPool: inPool, PoolNick: p.nick,
				// Changed：本机这份可用、且池里有这个号 —— 才值得「找回」。
				// 池里没有的号属于「新增」，那是「获取源」的活。
				Changed: inPool && c.Usable && !c.Imported,
				Usable:  c.Usable, Expires: c.ExpiresAt,
			})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Changed != items[j].Changed {
			return items[i].Changed
		}
		return strings.Compare(items[i].UID, items[j].UID) < 0
	})
	if items == nil {
		items = []recoverItem{}
	}
	if sources == nil {
		sources = []recoverSource{}
	}
	return items, sources
}

// candidatesForKind 把 /admin/sources/{kind}/candidates 的那套扫描抽出来复用。
// 返回 (候选, 附带说明, 错误)。
func (h *Handler) candidatesForKind(kind string) ([]source.Candidate, string, error) {
	var (
		cands []source.Candidate
		err   error
		note  string
	)
	switch kind {
	case "workbuddy-desktop":
		cands, err = source.WbDeskCandidates(h.wbDeskAuthDir(), h.cfg.AuthDir)
		if err == nil && len(cands) == 0 {
			note = "登录态目录里没有可用账号：先在 WorkBuddy 桌面端登录一次"
		}
	case "wb-switch":
		cands, err = source.ListWBSwitchMarked(h.wbLedgerPath(), h.cfg.AuthDir)
	case "auths":
		cands, err = source.ListAuths(h.cfg.AuthDir)
	case "kilo":
		cands, err = source.KiloCandidates(h.cfg.AuthDir)
	case "opencode":
		cands, err = source.OpenCodeCandidates(h.openCodeAuthPath(), h.cfg.AuthDir)
	case "qoder-app":
		cands, err = source.QoderCandidates(source.QoderAppDir(), h.cfg.AuthDir)
	}
	return cands, note, err
}
