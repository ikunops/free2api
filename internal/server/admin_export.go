package server

// 账号凭证导出 / 导入（设备迁移）。
//
// 场景：换机器、或多台机器共用一批号。把 auths/ 下的凭证打成一个 JSON 包，
// 在目标机器上导入即可——不需要重新登录（只要源设备停用，见下方「刷新所有权」）。
//
// 为什么可以这样迁移：auths/*.json 是**自包含**的（accessToken + refreshToken +
// domain + uid + producer），不依赖本机的加密密钥或注册表。这与 wb-switch 的
// 加密账本不同——后者换机器解不开。
//
// 迁移后的刷新行为由 server/owner.go 的刷新所有权决定：
//   - 目标机器**没有** wb-switch → owner=free → 网关自己刷新（可直接用）
//   - 目标机器**有** wb-switch   → owner=external → 网关不刷，靠同步
//
// 因此「复制到新机器」是否需要重新登录，取决于目标机器有没有外部账号管理器。
// 导出包里带 owner_hint 字段提示这一点。

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"free2api/internal/pool"
	"free2api/internal/source"
)

// exportBundle 导出包结构。
type exportBundle struct {
	// Version 格式版本（未来兼容）。
	Version int `json:"version"`
	// ExportedAt 导出时刻（RFC3339）。
	ExportedAt string `json:"exported_at"`
	// Accounts 账号列表（扁平形，与 auths/*.json 同构，可直接导入）。
	Accounts []exportAccount `json:"accounts"`
	// OwnerHint 迁移提示：目标机器有 wb-switch 时需重新登录，否则可直接用。
	OwnerHint string `json:"owner_hint"`
}

// exportAccount 单个导出账号。字段与 source.Flat 对齐（导入可直接吃）。
type exportAccount struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken,omitempty"`
	ExpiresAt    int64  `json:"expiresAt"`
	Domain       string `json:"domain,omitempty"`
	Realm        string `json:"realm,omitempty"`
	UID          string `json:"uid"`
	Nickname     string `json:"nickname,omitempty"`
	Producer     string `json:"producer,omitempty"`
	UpstreamBase string `json:"upstream_base,omitempty"`
	// 健康快照：导出时该号在池里的状态（仅供目标端参考，导入时忽略）。
	Healthy           bool `json:"healthy"`
	CredentialInvalid bool `json:"credential_invalid,omitempty"`
}

// adminExport GET /admin/export —— 导出全部账号凭证为 JSON。
//
// 查询参数：
//
//	?only_healthy=1  只导出当前可用的（跳过 credential_invalid 的）
//
// 安全：响应含明文令牌。本端点走 withLocalOrAuth（本机直连免 key），
// 与 /admin/recover 同口径——管理面不对外。
func (h *Handler) adminExport(w http.ResponseWriter, r *http.Request) {
	onlyHealthy := r.URL.Query().Get("only_healthy") == "1"

	dir := h.cfg.AuthDir
	if dir == "" {
		dir = "./auths"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "read_auths_failed", "读取 auths 目录失败："+err.Error())
		return
	}

	// 池状态快照（healthy / credential_invalid），按 uid 索引。
	type poolSnap struct {
		healthy bool
		invalid bool
	}
	snaps := map[string]poolSnap{}
	for _, st := range h.cfg.Pool.List() {
		snaps[st.UID] = poolSnap{
			healthy: !st.Disabled && !st.Cooling && !st.CredentialInvalid,
			invalid: st.CredentialInvalid,
		}
	}

	out := exportBundle{
		Version:    1,
		ExportedAt: nowRFC3339(),
		Accounts:   make([]exportAccount, 0, len(entries)),
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		// 跳过备份与临时文件。
		if strings.Contains(ent.Name(), ".bak") || strings.HasSuffix(ent.Name(), ".new") {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(dir, ent.Name()))
		if rerr != nil {
			continue
		}
		// 用 source 包的解析（兼容嵌套形/扁平形），再序列化成统一的扁平形。
		flat, perr := source.ParseFlatForExport(raw)
		if perr != nil || flat.UID == "" || flat.AccessToken == "" {
			continue
		}
		snap := snaps[flat.UID]
		if onlyHealthy && (!snap.healthy || snap.invalid) {
			continue
		}
		out.Accounts = append(out.Accounts, exportAccount{
			AccessToken: flat.AccessToken, RefreshToken: flat.RefreshToken,
			ExpiresAt: flat.ExpiresAt, Domain: flat.Domain, Realm: flat.Realm,
			UID: flat.UID, Nickname: flat.Nickname, Producer: flat.Producer,
			UpstreamBase: flat.UpstreamBase,
			Healthy:      snap.healthy, CredentialInvalid: snap.invalid,
		})
	}

	// 迁移提示：按本机是否有 wb-switch 账本给出。
	if _, statErr := os.Stat(h.wbLedgerPath()); statErr == nil {
		out.OwnerHint = "目标机器若也有 wb-switch 账本，导入后需重新登录（两边会抢同一会话的 refresh_token）；" +
			"若没有，导入后网关会自行刷新，无需重新登录。"
	} else {
		out.OwnerHint = "本机没有 wb-switch 账本：导入后目标网关会自行刷新凭证，无需重新登录。" +
			"注意源机器必须停用，否则两边抢同一会话的 refresh_token 会互相吊销。"
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="free2api-accounts.json"`)
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

// adminImport POST /admin/import —— 导入账号凭证包。
//
// 请求体：导出包 JSON（也接受裸数组 / 单个对象，走 source.ImportJSONAs）。
// 查询参数：
//
//	?overwrite=1  覆盖已存在的 uid（默认跳过）
//
// 返回 source.ImportResult（imported / skipped / errors）。
func (h *Handler) adminImport(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "读取请求体失败："+err.Error())
		return
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "请求体为空")
		return
	}

	dir := h.cfg.AuthDir
	if dir == "" {
		dir = "./auths"
	}

	// 导出包形态：{"accounts":[...]}。剥出来走通用导入。
	payload := raw
	var bundle exportBundle
	if json.Unmarshal(raw, &bundle) == nil && len(bundle.Accounts) > 0 {
		if b, merr := json.Marshal(bundle.Accounts); merr == nil {
			payload = b
		}
	}

	opt := source.ImportOptions{
		Method:   source.MethodFile,
		Producer: "", // 由条目自带的 producer 决定（不覆盖）
		Detail:   "admin import",
		// 从别处拷贝/导入的账号默认只读 reader：不因本机没有 wbsplus 而自动成为 Writer；
		// 要刷新必须在本机显式登录并接管，得到全新 AT/RT 会话。
		Owner: "reader",
	}
	res, err := source.ImportJSONAs(dir, payload, nil, opt)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "import_failed", "导入失败："+err.Error())
		return
	}
	// 显式导入凭证包：立刻对齐账号池，并撤销这些 UID 的删除抑制（用户明确要重新导入）。
	if len(res.Imported) > 0 && h.cfg.Pool != nil {
		h.cfg.Pool.RescanAuthDir(dir)
		_ = clearDeletedAccounts(dir, res.Imported)
	}

	// 导入的号可能带 credentialInvalid 标记（导出时是失效的），
	// 这里不清——等下一次 probe 或真实请求再判定。
	writeJSON(w, http.StatusOK, map[string]any{
		"result": res,
		"pool":   map[string]int{"total": totalCount(h.cfg.Pool)},
	})
}

// nowRFC3339 当前时刻的 RFC3339 字符串（导出包用）。
func nowRFC3339() string { return time.Now().Format(time.RFC3339) }

// totalCount 账号总数（导出响应回显用）。
func totalCount(p *pool.Pool) int {
	t, _, _, _, _ := p.CountsDetailed()
	return t
}
