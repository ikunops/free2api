// opencode.go OpenCode（CLI/TUI）账号的「取源」侧：读 ~/.local/share/opencode/auth.json，
// 把账号自带的 OpenCode Zen / OpenCode Go 上游凭据抽出来，归一化成网关认得的扁平形 auth。
//
// 为什么单写一条链路：OpenCode 的 auth.json 形态极简——
//
//	{"<providerID>": {"type":"api", "key":"sk-..."}}
//
// 顶层键就是 provider 名，值是 {type,key}。它既不是 workbuddy 的嵌套 OAuth 形，也不是
// zcode 的 credentials 字典形，通用解析器一个字段都认不出来（键名不带 token/credential）。
//
// 两条硬线（与 zcode 侧同口径，用户明确要求过「要账号自带的能力，不是 agent 上的模型」）：
//
//  1. 只取 OpenCode 自家上游。判据是 providerID 属于 {opencode, opencode-go}——
//     这两个是 OpenCode 官方托管（zen / zen go）。用户自己在 OpenCode 里配的第三方
//     provider（openrouter / deepseek / zhipuai-coding-plan / tencent-tokenhub …）
//     一律排除：那些是「agent 上的模型」，收进来会变成拿别家 key 打 OpenCode。
//
//  2. 免费层（zen 的 *-free / big-pickle 等）同样直连 zen 端点即可：2026-09-30 实测
//     免费层闸门是「stream=true」与「tools 含 bash/read」两条的与，都在请求体里，
//     与 UA / TLS 指纹无关（详见 internal/upstream/opencode.go 文件头更正）。故 zen
//     账号的 upstream_base 写成 **直连 zen 端点**，付费层与免费层一并反代（出站自动
//     stream 强制 true 并补 bash/read 占位工具）。
//     opencode-go（免费额度）直连 zen/go 端点即可。
package source

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// OpenCode 自家上游的 providerID 与缺省 base。其余 providerID 一律视为第三方，不取。
const (
	// OpenCodeZenProvider OpenCode Zen（含免费层）。
	OpenCodeZenProvider = "opencode"
	// OpenCodeGoProvider OpenCode Go（付费额度）。
	OpenCodeGoProvider = "opencode-go"

	// OpenCodeZenBase 直连 Zen 端点（付费层与免费层都可反代；免费层出站由
	// stream=true + bash/read 两条闸门放行）。
	OpenCodeZenBase = "https://opencode.ai/zen/v1"
	// OpenCodeGoBase 直连 Go 端点（需 x-opencode-session 头，适配器会补）。
	OpenCodeGoBase = "https://opencode.ai/zen/go/v1"
	// OpenCodeServeBase 本机 opencode serve 的缺省地址。**本网关不使用**：serve 会走
	// 宿主机命令执行（RCE），本适配器刻意不做，直连 zen 端点即可（免费层亦然）。
	OpenCodeServeBase = "http://127.0.0.1:4096"
)

// DefaultOpenCodeAuthPath OpenCode CLI/TUI 的凭证文件路径。
func DefaultOpenCodeAuthPath() string {
	return filepath.Join(HomeDir(), ".local", "share", "opencode", "auth.json")
}

// DefaultOpenCodeKeysPath OpenCode Zen 多 key 列表（一行一把，支持 # 注释）的缺省路径。
// 网关实际使用 config source.opencode_keys_path 或 <data>/opencode-keys.txt；
// 这个默认值给独立调用/无 data 目录时兜底。
func DefaultOpenCodeKeysPath() string {
	return filepath.Join(HomeDir(), ".local", "share", "opencode", "zen-keys.txt")
}

// OpenCodeAccount 一个从 auth.json 里抽出来的 OpenCode 账号。
type OpenCodeAccount struct {
	Provider string // providerID：opencode / opencode-go
	Key      string // 明文 api key（不序列化，只在进程内流转）
	Base     string // 建议上游 base（zen 直连；go 直连）
	// Free 该 provider 是否含免费层（zen 有、go 没有），前端据此标「免费额度」。
	Free bool
}

// openCodeAuthFile auth.json 的解析形态：providerID → {type,key}。
type openCodeAuthFile map[string]struct {
	Type string `json:"type"`
	Key  string `json:"key"`
}

// ListOpenCodeAccounts 读 OpenCode auth.json，返回自家上游账号（按 provider 排序）。
// 文件不存在 / 解析失败一律返回错误——OpenCode 是否装了、登没登录，调用方要能区分。
func ListOpenCodeAccounts(path string) ([]OpenCodeAccount, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultOpenCodeAuthPath()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f openCodeAuthFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	out := make([]OpenCodeAccount, 0, len(f))
	for id, ent := range f {
		if !isOpenCodeOwnProvider(id) {
			continue
		}
		key := strings.TrimSpace(ent.Key)
		if key == "" || strings.HasPrefix(key, "enc:v1:") {
			continue
		}
		acc := OpenCodeAccount{Provider: id, Key: key}
		switch id {
		case OpenCodeGoProvider:
			acc.Base = OpenCodeGoBase
		default:
			// zen：直连 zen 端点，付费层与免费层都反代（免费层出站补 stream + bash/read）。
			acc.Base = OpenCodeZenBase
			acc.Free = true
		}
		out = append(out, acc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out, nil
}

// isOpenCodeOwnProvider 报告 providerID 是否为 OpenCode 官方托管（zen / zen go）。
func isOpenCodeOwnProvider(id string) bool {
	switch id {
	case OpenCodeZenProvider, OpenCodeGoProvider:
		return true
	}
	return false
}

// OpenCodeUID OpenCode 账号在号池里的 uid 形态（"opencode-"+providerID）。
// 仅保留给旧的 opencode-go（固定 provider 单 key）与历史迁移使用；
// Zen 多 key 用 OpenCodeKeyUID（按 key 哈希，生而独立，互相不覆盖）。
func OpenCodeUID(provider string) string { return "opencode-" + sanitizeUID(provider) }

// OpenCodeKeyUID 每把 Zen key 的稳定 uid（opencode-zen-<sha256 前 10 位>）。
// 同一把 key 永远落到同一 uid（幂等）；不同 key 各自独立成号，429 冷却互不牵连。
func OpenCodeKeyUID(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return "opencode-zen-" + hex.EncodeToString(sum[:])[:10]
}

func openCodeKeyLabel(key string) string {
	uid := OpenCodeKeyUID(key)
	return "OpenCode Zen · " + uid[len(uid)-4:]
}

// ParseOpenCodeKeys 解析多 key 文本：一行一把；支持 # / // 注释、空行与 JSON 字符串数组。
// 返回去重后的 key 列表（保持出现顺序）。
func ParseOpenCodeKeys(text string) []string {
	text = strings.TrimSpace(strings.TrimPrefix(text, "\ufeff"))
	if text == "" {
		return nil
	}
	var tokens []string
	if strings.HasPrefix(text, "[") {
		var arr []any
		if json.Unmarshal([]byte(text), &arr) == nil {
			for _, v := range arr {
				switch x := v.(type) {
				case string:
					tokens = append(tokens, x)
				case map[string]any:
					for _, k := range []string{"key", "api_key", "apiKey"} {
						if s, ok := x[k].(string); ok {
							tokens = append(tokens, s)
							break
						}
					}
				}
			}
		}
	}
	if len(tokens) == 0 {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
				continue
			}
			if i := strings.IndexAny(line, " \t"); i > 0 {
				line = line[:i]
			}
			line = strings.Trim(line, " \t\r\n,\"'")
			if line != "" {
				tokens = append(tokens, line)
			}
		}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		k := strings.TrimSpace(t)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// existingOpenCodeZenUIDByToken 扫 auths/ 里已入库的 Zen 账号，返回 key → uid。
// 用途：1) 多 key 导入按 token 去重（同一把 key 不重复建号，兼容历史 opencode-opencode）；
// 2) 自动同步发现 auth.json 换了 key 时，老 key 继续留在池里，新 key 追加成新号。
func existingOpenCodeZenUIDByToken(authDir string) map[string]string {
	out := map[string]string{}
	ents, err := os.ReadDir(authDir)
	if err != nil {
		return out
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(authDir, e.Name()))
		if err != nil {
			continue
		}
		var f Flat
		if json.Unmarshal(raw, &f) != nil || strings.TrimSpace(f.AccessToken) == "" {
			continue
		}
		base := strings.TrimSpace(f.UpstreamBase)
		if base == "" {
			base = strings.TrimSpace(f.Domain)
		}
		if strings.Contains(base, "/zen/go") || !strings.Contains(base, "/zen") {
			continue
		}
		if _, ok := out[f.AccessToken]; !ok {
			out[f.AccessToken] = f.UID
		}
	}
	return out
}

// OpenCodeKeyAccount 一把 Zen key 归一化后的账号（给 autosync 用）。
type OpenCodeKeyAccount struct {
	UID      string
	Key      string
	Nickname string
}

// ListOpenCodeKeyAccounts 汇总两类来源的 Zen key：
//   - OpenCode CLI/TUI 的 auth.json（当前 opencode provider，用户刚在 CLI 里登录的新 key）
//   - 多 key 文件（一行一把，# 注释；config source.opencode_keys_path 或 data/opencode-keys.txt）
//
// 两个文件都不存在时返回空（不是错误，autosync 不刷 WARN）；按 key 去重，已入库的 key
// 沿用历史 uid（避免把老的 opencode-opencode 变成重复号）。
func ListOpenCodeKeyAccounts(authPath, keysPath, authDir string) ([]OpenCodeKeyAccount, error) {
	var keys []string
	var firstErr error
	if strings.TrimSpace(authPath) != "" {
		accs, err := ListOpenCodeAccounts(authPath)
		if err == nil {
			for _, a := range accs {
				if a.Provider == OpenCodeZenProvider {
					keys = append(keys, a.Key)
				}
			}
		} else if !os.IsNotExist(err) {
			firstErr = err
		}
	}
	if strings.TrimSpace(keysPath) != "" {
		raw, err := os.ReadFile(keysPath)
		if err == nil {
			keys = append(keys, ParseOpenCodeKeys(string(raw))...)
		} else if !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	if len(keys) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, nil
	}
	existing := existingOpenCodeZenUIDByToken(authDir)
	seen := map[string]bool{}
	out := make([]OpenCodeKeyAccount, 0, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		uid := existing[k]
		if uid == "" {
			uid = OpenCodeKeyUID(k)
		}
		out = append(out, OpenCodeKeyAccount{UID: uid, Key: k, Nickname: openCodeKeyLabel(k)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out, nil
}

// ImportOpenCodeKeysAs 把多把 Zen key 分别导入号池（每把 key 一个独立账号）。
// 按 auths/ 里已有 token 去重：已入库的 key 跳过，不会因为重复导入建出同 key 双号。
func ImportOpenCodeKeysAs(authDir string, keys []string, opt ImportOptions) (ImportResult, error) {
	opt = opt.normalized()
	opt.Producer = ProducerOpenCode
	if opt.Method == "" {
		opt.Method = MethodFile
	}
	if opt.Detail == "" {
		opt.Detail = "opencode keys"
	}
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		return ImportResult{}, err
	}
	res := ImportResult{Kind: "opencode-keys", AuthDir: authDir}
	existing := existingOpenCodeZenUIDByToken(authDir)
	labels := map[string]string{}
	seen := map[string]bool{}
	for _, rawKey := range keys {
		key := strings.TrimSpace(rawKey)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if uid, ok := existing[key]; ok {
			res.Skipped = append(res.Skipped, uid)
			continue
		}
		uid := OpenCodeKeyUID(key)
		dest := filepath.Join(authDir, AuthFileName(uid))
		label := openCodeKeyLabel(key)
		base := opt.UpstreamBase
		if base == "" {
			base = OpenCodeZenBase
		}
		f := Flat{
			// accessToken 承载上游 Bearer：OpenCode 的 api key 直接当 Bearer 用。
			AccessToken:     key,
			Realm:           "cn",
			Domain:          base,
			UID:             uid,
			Nickname:        label,
			Producer:        ProducerOpenCode,
			UpstreamBase:    base,
			CredentialOwner: opt.Owner,
		}
		if raw, rerr := os.ReadFile(dest); rerr == nil {
			var prev Flat
			if json.Unmarshal(raw, &prev) == nil && prev.AccessToken == f.AccessToken && prev.UpstreamBase == f.UpstreamBase {
				existing[key] = uid
				res.Skipped = append(res.Skipped, uid)
				continue
			}
		}
		if werr := writeFlatAtomic(dest, f); werr != nil {
			res.Errors = append(res.Errors, uid+": "+werr.Error())
			continue
		}
		existing[key] = uid
		res.Imported = append(res.Imported, uid)
		labels[uid] = label
	}
	sort.Strings(res.Imported)
	sort.Strings(res.Skipped)
	if len(res.Imported) > 0 {
		mark := make(map[string]Origin, len(res.Imported))
		for _, uid := range res.Imported {
			mark[uid] = Origin{Method: opt.Method, Producer: ProducerOpenCode, Label: labels[uid], Detail: opt.Detail}
		}
		_ = LoadRegistry(authDir).Mark(mark)
	}
	return res, nil
}

// ImportOpenCodeAs 把 OpenCode 账号导入号池。ids 命中 providerID；空 = 全量。
// Zen（opencode）走多 key 独立成号；Go（opencode-go）仍沿用固定 uid 单条。
func ImportOpenCodeAs(path, authDir string, ids []string, opt ImportOptions) (ImportResult, error) {
	accounts, err := ListOpenCodeAccounts(path)
	if err != nil {
		return ImportResult{}, err
	}
	opt = opt.normalized()
	opt.Producer = ProducerOpenCode
	if opt.Detail == "" {
		opt.Detail = path
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		return ImportResult{}, err
	}
	res := ImportResult{Kind: "opencode", AuthDir: authDir}
	labels := map[string]string{}
	var zenKeys []string
	for _, acc := range accounts {
		if len(want) > 0 && !want[acc.Provider] {
			continue
		}
		if acc.Provider == OpenCodeZenProvider {
			zenKeys = append(zenKeys, acc.Key)
			continue
		}
		uid := OpenCodeUID(acc.Provider)
		dest := filepath.Join(authDir, AuthFileName(uid))
		base := opt.UpstreamBase
		if base == "" {
			base = acc.Base
		}
		f := Flat{
			// accessToken 承载上游 Bearer：OpenCode 的 api key 直接当 Bearer 用。
			AccessToken: acc.Key,
			// realm 显式写 cn：OpenCode 无双域概念；写死避免 realm backfill 把文件
			// 重写成嵌套形（keepalive/refresh 对 OpenCode 账号无意义）。
			Realm:           "cn",
			Domain:          base,
			UID:             uid,
			Nickname:        openCodeLabel(acc.Provider),
			Producer:        ProducerOpenCode,
			UpstreamBase:    base,
			CredentialOwner: opt.Owner,
		}
		if raw, rerr := os.ReadFile(dest); rerr == nil {
			var prev Flat
			if json.Unmarshal(raw, &prev) == nil && prev.AccessToken == f.AccessToken && prev.UpstreamBase == f.UpstreamBase {
				res.Skipped = append(res.Skipped, uid)
				continue
			}
		}
		if werr := writeFlatAtomic(dest, f); werr != nil {
			res.Errors = append(res.Errors, uid+": "+werr.Error())
			continue
		}
		res.Imported = append(res.Imported, uid)
		labels[uid] = openCodeLabel(acc.Provider)
	}
	if len(zenKeys) > 0 {
		sub, serr := ImportOpenCodeKeysAs(authDir, zenKeys, opt)
		if serr != nil {
			return res, serr
		}
		res.Imported = append(res.Imported, sub.Imported...)
		res.Skipped = append(res.Skipped, sub.Skipped...)
		res.Errors = append(res.Errors, sub.Errors...)
	}
	sort.Strings(res.Imported)
	sort.Strings(res.Skipped)
	if len(res.Imported) > 0 && len(labels) > 0 {
		mark := make(map[string]Origin, len(labels))
		for uid, label := range labels {
			mark[uid] = Origin{Method: opt.Method, Producer: ProducerOpenCode, Label: label, Detail: opt.Detail}
		}
		_ = LoadRegistry(authDir).Mark(mark)
	}
	return res, nil
}

// openCodeLabel 账号显示名。
func openCodeLabel(provider string) string {
	switch provider {
	case OpenCodeZenProvider:
		return "OpenCode Zen"
	case OpenCodeGoProvider:
		return "OpenCode Go"
	}
	return provider
}

// OpenCodeCandidates 管理页用：把可取用账号摊成 Candidate 列表（带凭据指纹与建议上游）。
func OpenCodeCandidates(path, authDir string) ([]Candidate, error) {
	accounts, err := ListOpenCodeAccounts(path)
	if err != nil {
		return nil, err
	}
	existing := importedIndex(authDir)
	existingByToken := existingOpenCodeZenUIDByToken(authDir)
	out := make([]Candidate, 0, len(accounts))
	for _, acc := range accounts {
		uid := OpenCodeUID(acc.Provider)
		detail := "provider=" + acc.Provider + " · key=" + keyHint(acc.Key)
		if acc.Free {
			detail += " · 含免费层模型（出站 stream=true + 补 bash/read 占位工具即可直连反代）"
		}
		c := Candidate{
			ID:         acc.Provider,
			Label:      openCodeLabel(acc.Provider),
			Realm:      "opencode",
			HasRefresh: true,
			Producer:   ProducerOpenCode,
			Usable:     true,
			Detail:     detail,
			Upstream:   acc.Base,
			APIKeyHint: keyHint(acc.Key),
		}
		importedUID := uid
		if acc.Provider == OpenCodeZenProvider {
			// Zen 每把 key 独立 uid：按 token 判定是否已入库（兼容历史 opencode-opencode）。
			if got, ok := existingByToken[acc.Key]; ok {
				importedUID = got
			} else {
				importedUID = ""
			}
		}
		if importedUID != "" {
			if fn, ok := existing[importedUID]; ok {
				c.Imported = true
				c.ImportedAs = fn
			} else if st, err := os.Stat(filepath.Join(authDir, AuthFileName(importedUID))); err == nil && !st.IsDir() {
				c.Imported = true
				c.ImportedAs = AuthFileName(importedUID)
			}
		}
		out = append(out, c)
	}
	return out, nil
}
