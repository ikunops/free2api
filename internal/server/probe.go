package server

// 账号体检（probe）：以**上游实测**判定凭证是否可用，而不是看 expiresAt。
//
// 背景：JWT 里的 exp 只是令牌自述的有效期，上游随时可提前吊销会话。2026-12-09 实测
// 三个号在同一秒被 12153 revoked，但 expiresAt 仍显示 26 天后——管理页据此显示
// 「可用」+「剩 26 天」，实际请求全是 401。用户无法从面板看出真实状态。
//
// 本文件提供 POST /admin/probe：
//   - 对每个账号打一次**最便宜的上游接口**（billing，只读余额，无副作用）
//   - 结果写进 Pool 的新字段 credentialInvalid（与 disabled 分离：
//     disabled 是「网关主动停用」，credential_invalid 是「上游不认这把凭证」）
//   - 管理页据此显示「凭证失效」而不是「可用 / 剩 N 天」
//
// 判定口径：
//   200            → 凭证有效
//   401 / 403      → 凭证失效（credentialInvalid=true）
//   其它（5xx/超时/网络）→ 不确定，保持原状态（不误判）
//
// 与 autosync 的关系：autosync 每次同步前也会验证（用 UserResource + chat 探测），
// 但它只验「新令牌」，不体检「现有令牌」。两者互补。

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"free2api/internal/auth"
	"free2api/internal/upstream"
)

// probeConcurrency 体检并发度。账号数通常几十个，8 路并发既快又不会打爆上游。
const probeConcurrency = 8

// probeResult 单账号体检结果。
type probeResult struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	// Status 上游 HTTP 状态码（0 = 网络错误/超时）。
	Status int `json:"status"`
	// Verdict valid / invalid / unknown
	Verdict string `json:"verdict"`
	// Detail 失败原因摘要（上游原文或网络错误）。
	Detail string `json:"detail,omitempty"`
}

// adminProbe POST /admin/probe —— 体检全部账号（或指定 uid 列表）。
//
// 请求体可选：{"uids": ["..."]}；空 = 全部。
// 返回每个账号的 verdict，并同步更新池里的 credentialInvalid 状态。
func (h *Handler) adminProbe(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UIDs []string `json:"uids"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
	}
	only := map[string]bool{}
	for _, u := range in.UIDs {
		if s := strings.TrimSpace(u); s != "" {
			only[s] = true
		}
	}

	type job struct{ uid string }
	var jobs []job
	for _, st := range h.cfg.Pool.List() {
		if len(only) > 0 && !only[st.UID] {
			continue
		}
		jobs = append(jobs, job{uid: st.UID})
	}

	results := make([]probeResult, len(jobs))
	sem := make(chan struct{}, probeConcurrency)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(idx int, uid string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = h.probeOne(uid)
		}(i, j.uid)
	}
	wg.Wait()

	// 汇总
	valid, invalid, unknown, skipped := 0, 0, 0, 0
	for _, r := range results {
		switch r.Verdict {
		case "valid":
			valid++
		case "invalid":
			invalid++
		case "skipped":
			skipped++
		default:
			unknown++
		}
	}
	log.Printf("[probe] 体检完成：有效 %d / 失效 %d / 未知 %d / 跳过 %d（共 %d）", valid, invalid, unknown, skipped, len(results))
	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"summary": map[string]int{"valid": valid, "invalid": invalid, "unknown": unknown, "skipped": skipped, "total": len(results)},
	})
}

// probeOne 体检单个账号：打一次 billing（只读、无副作用）。
func (h *Handler) probeOne(uid string) probeResult {
	res := probeResult{UID: uid, Verdict: "unknown"}
	acct := h.cfg.Pool.AuthByUID(uid)
	if acct == nil {
		res.Detail = "账号不在池里"
		return res
	}
	res.Nickname = acct.Nickname
	if h.cfg.Upstream == nil {
		res.Detail = "无上游客户端（测试形态）"
		return res
	}
	// 只对 workbuddy 系做 billing 体检：其他 producer（zcode/opencode/kilo/qoder）
	// 的上游与认证方式完全不同，用 workbuddy 的 billing 接口测必然 401（假阴性）。
	// 它们的可用性由各自的真实请求路径判定，不归本接口管。
	if prod := acct.Producer(); prod != "" && prod != "workbuddy" {
		res.Verdict = "skipped"
		res.Detail = "producer=" + prod + "：不走 workbuddy billing 体检"
		return res
	}

	// 用临时 Auth 打，避免影响池里正在用的对象。
	tmp := &auth.Auth{
		UID: uid, AccessToken: acct.AccessTokenValue(),
		Domain: acct.Domain, ExpiresAt: acct.ExpiresAtValue(),
	}
	done := make(chan struct{})
	var remain int64
	var err error
	go func() {
		defer close(done)
		remain, err = h.cfg.Upstream.UserResource(tmp)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		res.Detail = "超时（20s）"
		return res
	}
	_ = remain

	if err == nil {
		res.Verdict = "valid"
		h.cfg.Pool.SetCredentialInvalid(uid, false, "")
		return res
	}

	// 判断是「凭证失效」还是「不确定」。
	var ue *upstream.Error
	if ok := asUpstreamError(err, &ue); ok {
		res.Status = ue.Status
		switch {
		case ue.Status == http.StatusUnauthorized || ue.Status == http.StatusForbidden:
			res.Verdict = "invalid"
			res.Detail = truncateDetail(ue.Msg, 160)
			h.cfg.Pool.SetCredentialInvalid(uid, true, res.Detail)
			return res
		case ue.Status >= 500:
			// 上游故障：不确定，不动状态
			res.Detail = "上游 " + strconv.Itoa(ue.Status) + "（不确定）"
			return res
		}
	}
	// 网络错误 / 其它：不确定，不动状态
	res.Detail = truncateDetail(err.Error(), 160)
	return res
}

// asUpstreamError 类型断言辅助（避免 import cycle 的写法统一）。
func asUpstreamError(err error, target **upstream.Error) bool {
	if ue, ok := err.(*upstream.Error); ok {
		*target = ue
		return true
	}
	return false
}

// truncateDetail 截断错误摘要（避免响应体过长）。
func truncateDetail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
