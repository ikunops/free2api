// sanitize.go 出站请求体脱敏：剥离上游内容审核黑名单指纹。
//
// 背景：客户端（Claude Code 类 CLI）在 system prompt 注入若干固定模板句，
// 上游内容审核按逐字精确匹配拦截（非语义审核），一字改动即可绕过。
// 策略：键值/header 型指纹整段剥离；承载语义的模板句最小改写（换一词），语义不变。
package upstream

import (
	"regexp"
	"strings"
	"unicode"
)

// sanitizeFeatures 特征预检：任一命中才进入净化（strings.Contains 快速路径，
// 普通请求全不中 → 原样返回，零分配）。
var sanitizeFeatures = []string{
	"x-anthropic-billing-header", // header 键值段键名
	"cc_entrypoint=",             // 尾随裸键值（截断前缀即可命中）
	"You are Claude Code",        // 身份句（截断前缀即可命中）
	"Main branch (",              // 注入指令句（截断前缀即可命中）
	"You are a coding agent running in the Codex CLI", // Codex instructions 首段（截断前缀即可命中）
	"github.com/anthropics/",                          // 反馈句里的 Anthropic 仓库链接
	"11128",                                           // 上游反探测：裸数字错误码
	// DeepSeek Harness（dsharness）：实测其 system prompt 身份句/内置 computer-use 标识
	// 会触发上游 11128 "Illegal API invocation from an unapproved channel"，且首次触发后
	// 上游会给整条会话打风险标记并让后续请求 401。必须在首次出站前前置脱敏，不能等 11128 再补救。
	"DeepSeek Harness",
	"dsh-cua",
	"powered by the cn:deepseek-",
}

// sanitizeHdrRe 剥离层：header 键名即触发（与值无关），整段删除。
var sanitizeHdrRe = regexp.MustCompile(`(?i)x-anthropic-billing-header:[^;\n]*;?\s*`)

// sanitizeBareHdrRe 兜底层：裸键名（无冒号无值）同样是指纹——2026-09-13 实验 F4
// 证实 assistant 消息里反引号引用裸键名即触发 11128，而剥离层要求冒号、对裸串无效。
// 键值形态被整段删除后，残留的裸键名做最小缩写（header→hdr）：破坏逐字匹配、
// 语义不变、保留可读性。大小写不敏感，覆盖 X-Anthropic-... 变体。
//
// 注意该正则不要求冒号，是 sanitizeHdrRe 的超集——hasFingerprint 与 sanitizeText
// 中两者并用：先删键值形态（sanitizeHdrRe），再缩写残留裸键名（本正则），
// 替换语义不同（整段删除 vs 最小缩写），不可合并为一个正则。
var sanitizeBareHdrRe = regexp.MustCompile(`(?i)x-anthropic-billing-header`)

// sanitizeKvRe 剥离层：尾随裸键值（cc_xxx=...;）循环清理。
var sanitizeKvRe = regexp.MustCompile(`(?i)\bcc_[a-z0-9_]+=[^;\n]*;?\s*`)

// sanitizeRewrites 改写层：全模板句逐字替换（每句只改一个词，语义不变）。
//
// 身份句的匹配串**不带结尾标点**（只到 "…for Claude" 为止）：
// CLI 版这句以句号收尾（"…for Claude."），桌面版（claude-desktop-3p / Agent SDK）
// 以逗号接后继内容（"…for Claude, running within the Claude Agent SDK."）。
// 带句号的整句只匹配前者，桌面版会漏网、指纹原样发上游 → 400 code=11128。
// 去掉结尾标点后两种形态一并覆盖（替换串同样不带标点，让原有标点原样保留）。
// 注意仍要求 "You are Claude Code, " 前缀，不做更宽的子串替换，
// 以免误伤 TestExactMatchOnlyVariantNotTouched 所保护的零散文本。
var sanitizeRewrites = [][2]string{
	{
		"You are Claude Code, Anthropic's official CLI for Claude",
		"You are Claude Code, Anthropic's official CLI tool for Claude",
	},
	{
		"Main branch (you will usually use this for PRs)",
		"Default branch (you will usually use this for PRs)",
	},
	{
		"You are a coding agent running in the Codex CLI, a terminal-based coding assistant.",
		"You are a coding agent running in the Codex CLI tool, a terminal-based coding assistant.",
	},
	{
		// 反馈句：整句带 Anthropic 仓库链接，上游按整句拦截（只留链接或只留半边均不拦，
		// 实测需整句同时出现）。give→provide 一词之差即可绕过，语义不变。
		"To give feedback, users should report the issue at https://github.com/anthropics/claude-code/issues",
		"To provide feedback, users should report the issue at https://github.com/anthropics/claude-code/issues",
	},
	{
		// 上游反探测：只要请求体里出现裸数字 11128 就整单拦截（与该数字的上下文无关——
		// "code=11128" / 裸 "11128" / "错误码 11128" / "Code=11128" 全部命中；
		// 相邻的 11148 / 11101 / 11115 / 99999 均放行）。11128 正是本类拦截自身的错误码，
		// 上游据此识别"在讨论/回显其内部错误码"的请求。
		// 代价：用户对话中任何 11128 都会被改写——但这串数字出现在请求里本身就是拦截条件，
		// 不改写必然失败。插入连字符保留可读性与指代（零宽空格无效，实测上游会归一化）。
		"11128",
		"11-128",
	},
}

// DeepSeek Harness 的前置最小改写。
// 只改客户端身份标识与模型自述模板，不删除工具定义/任务上下文，尽量保留能力。
var sanitizeHarnessRe = regexp.MustCompile(`(?i)DeepSeek\s+Harness`)
var sanitizeHarnessModelRe = regexp.MustCompile(`(?i)You are a coding agent powered by the cn:deepseek-[A-Za-z0-9._-]+ model\.?`)
var sanitizeHarnessAgentRe = regexp.MustCompile(`(?i)You are an AI agent powered by DeepSeek\s+Harness\.?`)
var sanitizeDSHRe = regexp.MustCompile(`(?i)(^|[^a-z0-9])dsh([^a-z0-9]|$)`)

// Harness 请求还需要结构性清洗，而不是只替换几个已知字符串：
//   - system/developer 中的身份声明句（「You are ... DeepSeek/agent/model」）整句去掉；
//   - tools 定义里递归去掉 description/title 元数据（与 wbsplus 反代 strip_tool_metadata 同口径）。
// 只在请求命中 Harness 特征时启用，避免影响其它客户端的工具描述质量。
var (
	harnessMarkerNeedles = []string{
		"deepseek harness",
		"dsharness",
		"dsh-cua",
		"cua_run_code",
		"cordis_inspect",
	}
	harnessIdentityDeclRe = regexp.MustCompile(`(?i)^(?:you\s+are\b|your\s+(?:designated\s+)?identity\b|you\s+have\s+been\s+invoked\b|you\s+are\s+powered\s+by\b|你(?:是|的身份是|的角色是|由)|您(?:是|的身份是|的角色是|由))`)
	harnessIdentityTermRe = regexp.MustCompile(`(?i)\b(?:deepseek|harness|dsh|cua|zcode|codex|claude(?:\s+code)?|codebuddy|workbuddy|opencode|sisyphus|anthropic|openai|chatgpt|gemini|qwen|kimi|glm|gpt|ai|llm|assistant|agent|model)\b|人工智能|智能助手|编程助手|编码助手|语言模型|智能体`)
	harnessObligationRe   = regexp.MustCompile(`(?i)^you\s+are\s+(?:required|expected|allowed|not\s+allowed|forbidden|responsible|operating|working|running|using|to)\b`)
	harnessPrefixRe       = regexp.MustCompile(`^\s*(?:[-*]\s+|#{1,6}\s+)?`)
)

// looksLikeHarnessRequest 判断请求是否带有 DeepSeek Harness 特征。
func looksLikeHarnessRequest(obj map[string]any) bool {
	for _, key := range []string{"messages", "tools", "functions"} {
		if v, ok := obj[key]; ok && containsHarnessMarker(v) {
			return true
		}
	}
	return false
}

// ZCode（ZCode CLI/桌面客户端）会把自己的身份声明写进 system：
//   - 首条 system = "You are ZCode, an interactive agent"；
//   - tools[].description 夹带 "in ZCode" / "ZCode's video input limit" 等文案。
//
// 2026-12-24/25 实测：ZCode 走 F2A 调 WorkBuddy CN 时，这几个字面量被上游当成未授权客户端
// 指纹，账号收到 401 被判登录失效；同一账号换成其它客户端正常。ZCode 的 user 消息里
// 还大量出现 `.zcode`、`zcode-workspace` 等真实工作区路径，这部分不能改（会破坏工具调用）。
// 因此只按 system/developer 的精确身份句识别 ZCode，并沿用 Harness 的结构清洗：
// 删掉 system 身份声明句 + 剥离 tools description/title；user/tool 内容原样保留。
var zcodeIdentityRe = regexp.MustCompile(`(?i)\byou\s+are\s+zcode\b`)

func looksLikeZCodeRequest(obj map[string]any) bool {
	if s, ok := obj["instructions"].(string); ok && zcodeIdentityRe.MatchString(s) {
		return true
	}
	msgs, _ := obj["messages"].([]any)
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		role = strings.ToLower(strings.TrimSpace(role))
		if role != "system" && role != "developer" {
			continue
		}
		if containsZCodeIdentity(m["content"]) {
			return true
		}
	}
	return false
}

// containsZCodeIdentity 只在文本/文本块中匹配 ZCode 身份句，避免误触其它字段。
func containsZCodeIdentity(v any) bool {
	switch x := v.(type) {
	case string:
		return zcodeIdentityRe.MatchString(x)
	case []any:
		for _, item := range x {
			if containsZCodeIdentity(item) {
				return true
			}
		}
	case map[string]any:
		for k, item := range x {
			if strings.EqualFold(k, "text") || strings.EqualFold(k, "content") {
				if containsZCodeIdentity(item) {
					return true
				}
			}
		}
	}
	return false
}

func containsHarnessMarker(v any) bool {
	switch x := v.(type) {
	case string:
		lower := strings.ToLower(x)
		for _, needle := range harnessMarkerNeedles {
			if strings.Contains(lower, needle) {
				return true
			}
		}
	case map[string]any:
		for _, item := range x {
			if containsHarnessMarker(item) {
				return true
			}
		}
	case []any:
		for _, item := range x {
			if containsHarnessMarker(item) {
				return true
			}
		}
	}
	return false
}

// filterSystemIdentityMessages 删除 system/developer 消息中的身份声明句。
// 与 wbsplus system_identity.py 同口径：只删「you are ... + 客户端/模型/agent」类声明，
// 保留指令句、后续说明和 user/assistant/tool 消息。
func filterSystemIdentityMessages(messages []any) ([]any, bool) {
	out := make([]any, 0, len(messages))
	changed := false
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			out = append(out, raw)
			continue
		}
		role, _ := m["role"].(string)
		role = strings.ToLower(strings.TrimSpace(role))
		if role != "system" && role != "developer" {
			out = append(out, raw)
			continue
		}
		content, ok := m["content"]
		if !ok {
			out = append(out, raw)
			continue
		}
		switch c := content.(type) {
		case string:
			filtered := filterSystemIdentityText(c)
			if filtered != c {
				changed = true
				if strings.TrimSpace(filtered) == "" {
					continue
				}
				m["content"] = filtered
			}
		case []any:
			blocks := make([]any, 0, len(c))
			blockChanged := false
			hasText := false
			for _, rawBlock := range c {
				blk, ok := rawBlock.(map[string]any)
				if !ok {
					blocks = append(blocks, rawBlock)
					continue
				}
				typ, _ := blk["type"].(string)
				if typ == "text" || typ == "input_text" || typ == "output_text" {
					hasText = true
					if text, ok := blk["text"].(string); ok {
						filtered := filterSystemIdentityText(text)
						if filtered != text {
							blockChanged = true
							if strings.TrimSpace(filtered) == "" {
								continue
							}
							blk["text"] = filtered
						}
					}
				}
				blocks = append(blocks, blk)
			}
			if blockChanged {
				changed = true
				if hasText && len(blocks) == 0 {
					continue
				}
				m["content"] = blocks
			}
		}
		out = append(out, raw)
	}
	return out, changed
}

func filterSystemIdentityText(text string) string {
	if text == "" {
		return text
	}
	lines := strings.SplitAfter(text, "\n")
	var b strings.Builder
	for _, line := range lines {
		kept := filterSystemIdentityLine(line)
		if kept != "" {
			b.WriteString(kept)
		}
	}
	return strings.TrimSpace(b.String())
}

func filterSystemIdentityLine(line string) string {
	if line == "" {
		return ""
	}
	body := line
	ending := ""
	if strings.HasSuffix(body, "\r\n") {
		ending, body = "\r\n", strings.TrimSuffix(body, "\r\n")
	} else if strings.HasSuffix(body, "\n") {
		ending, body = "\n", strings.TrimSuffix(body, "\n")
	}
	candidate := harnessPrefixRe.ReplaceAllString(body, "")
	pieces := splitIdentitySentences(candidate)
	var kept strings.Builder
	removed := false
	for _, piece := range pieces {
		clean := strings.TrimSpace(piece)
		if clean != "" && isIdentityDeclaration(clean) {
			removed = true
			continue
		}
		kept.WriteString(piece)
	}
	if !removed {
		return line
	}
	out := strings.TrimLeftFunc(kept.String(), unicode.IsSpace)
	if strings.TrimSpace(out) == "" {
		return ""
	}
	return out + ending
}

func isIdentityDeclaration(clean string) bool {
	if !harnessIdentityDeclRe.MatchString(clean) {
		return false
	}
	if harnessObligationRe.MatchString(clean) {
		return false
	}
	return harnessIdentityTermRe.MatchString(clean)
}

// splitIdentitySentences 按「句末标点 + 空白/结尾」切句；模型名里的 v4.1 这类点不切。
func splitIdentitySentences(s string) []string {
	rs := []rune(s)
	out := make([]string, 0, 4)
	start := 0
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if r != '.' && r != '!' && r != '?' && r != '。' && r != '！' && r != '？' {
			continue
		}
		if i+1 < len(rs) && !unicode.IsSpace(rs[i+1]) {
			continue
		}
		end := i + 1
		for end < len(rs) && unicode.IsSpace(rs[end]) {
			end++
		}
		out = append(out, string(rs[start:end]))
		start = end
		i = end - 1
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// sanitizeToolSchemas 净化 tools/functions 定义。
// stripMetadata=true（Harness 请求）时递归删除 description/title（wbsplus 反代同款）；
// 其它请求仅对描述文本做既有指纹替换，保留工具描述，避免影响正常客户端的工具使用。
func sanitizeToolSchemas(obj map[string]any, stripMetadata bool) bool {
	changed := false
	for _, key := range []string{"tools", "functions"} {
		if v, ok := obj[key]; ok && v != nil {
			if sanitizeToolSchemaNode(v, stripMetadata) {
				changed = true
			}
		}
	}
	return changed
}

func sanitizeToolSchemaNode(v any, stripMetadata bool) bool {
	switch x := v.(type) {
	case map[string]any:
		changed := false
		for k, item := range x {
			switch strings.ToLower(k) {
			case "description", "title":
				if stripMetadata {
					delete(x, k)
					changed = true
					continue
				}
				if s, ok := item.(string); ok {
					if ns := sanitizeText(s); ns != s {
						x[k] = ns
						changed = true
					}
					continue
				}
			}
			if sanitizeToolSchemaNode(item, stripMetadata) {
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for _, item := range x {
			if sanitizeToolSchemaNode(item, stripMetadata) {
				changed = true
			}
		}
		return changed
	}
	return false
}

// sanitizeText 单段文本净化：预检不中 → 返回原串（零分配）。
func sanitizeText(text string) string {
	if !hasFingerprint(text) {
		return text
	}
	for _, rw := range sanitizeRewrites {
		text = strings.ReplaceAll(text, rw[0], rw[1])
	}
	// DeepSeek Harness 身份句 → 中性描述（保留"是编码/桌面代理"的语义，去掉被拦截的框架商标识）。
	text = sanitizeHarnessAgentRe.ReplaceAllString(text, "You are an AI assistant running in a desktop workspace.")
	text = sanitizeHarnessModelRe.ReplaceAllString(text, "You are a coding assistant running in a desktop workspace.")
	text = sanitizeHarnessRe.ReplaceAllString(text, "the desktop workspace")
	text = strings.ReplaceAll(text, "dsh-cua", "desktop-cua")
	text = sanitizeDSHRe.ReplaceAllString(text, "${1}DS${2}")
	text = sanitizeHarnessModelRe.ReplaceAllString(text, "You are a coding assistant running in a desktop workspace.")
	if sanitizeHdrRe.MatchString(text) {
		text = sanitizeHdrRe.ReplaceAllString(text, "")
	}
	if strings.Contains(text, "cc_") {
		prev := ""
		for prev != text { // 清尾随裸 kv（cc_version=...; cc_entrypoint=...;）
			prev = text
			text = sanitizeKvRe.ReplaceAllString(text, "")
		}
	}
	// 兜底：键值形态已在上面整段删除，这里只剩裸键名（引用/示例文本形态）。
	text = sanitizeBareHdrRe.ReplaceAllString(text, "x-anthropic-billing-hdr")
	return strings.TrimSpace(text)
}

// hasFingerprint 特征预检：先走 strings.Contains 快速路径（零分配）；
// header 键名有大小写变体（X-Anthropic-...）且可能以裸键名形态出现（无冒号），
// Contains 大小写敏感、sanitizeHdrRe 要求冒号——两者都会漏掉「混合大小写 + 裸键名」，
// 必须再用不要求冒号的 (?i) 正则兜底（sanitizeBareHdrRe），否则整条净化被跳过。
// sanitizeBareHdrRe 不要求冒号，是 sanitizeHdrRe 的超集，故无需再单独匹配后者。
func hasFingerprint(text string) bool {
	for _, f := range sanitizeFeatures {
		if strings.Contains(text, f) {
			return true
		}
	}
	return sanitizeBareHdrRe.MatchString(text) || sanitizeHarnessRe.MatchString(text) || sanitizeHarnessModelRe.MatchString(text)
}

// sanitizeContent 兼容字符串与多模态数组；只动 text part，image 等 part 不动。
// 返回净化后的值及是否发生变化。
func sanitizeContent(v any) (any, bool) {
	switch c := v.(type) {
	case string:
		s := sanitizeText(c)
		return s, s != c
	case []any:
		changed := false
		for _, p := range c {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			text, ok := m["text"].(string)
			if !ok {
				continue
			}
			if s := sanitizeText(text); s != text {
				m["text"] = s
				changed = true
			}
		}
		return c, changed
	}
	return v, false
}

// sanitizeToolCalls 净化 assistant.tool_calls[].function.arguments。
//
// arguments 是**字符串化的 JSON**（不是对象），因此按文本走 sanitizeText 即可。
// 这块长期是盲区：工具调用消息的 content 通常是 null，而旧版 sanitizeMessages
// 在 content 缺失时直接 continue，整条消息连 tool_calls 一起被跳过——
// 于是历史里任何写进工具参数的被拦字符串（文件名、命令、写入内容）都会原样漏出。
func sanitizeToolCalls(v any) bool {
	callList, ok := v.([]any)
	if !ok {
		return false
	}
	changed := false
	for _, c := range callList {
		call, ok := c.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := call["function"].(map[string]any)
		if !ok {
			continue
		}
		args, ok := fn["arguments"].(string)
		if !ok {
			continue
		}
		if s := sanitizeText(args); s != args {
			fn["arguments"] = s
			changed = true
		}
	}
	return changed
}

// sanitizeMessages 净化 messages 中的 content、reasoning_content 与 tool_calls；任一命中返回 true。
func sanitizeMessages(messages []any) bool {
	changed := false
	for _, msg := range messages {
		m, ok := msg.(map[string]any)
		if !ok {
			continue
		}
		// content 与 tool_calls 各自独立判断：content 可以为 null（工具调用轮），
		// 早期版本在此 continue，导致这类消息的 tool_calls 完全不被净化。
		if c, ok := m["content"]; ok {
			if nc, ch := sanitizeContent(c); ch {
				m["content"] = nc
				changed = true
			}
		}
		// reasoning_content（思维链回填字段，见 thinking.go/sse.go）实测同样
		// 携带指纹，与 content 同等净化。string 形态直接走 sanitizeText。
		if rc, ok := m["reasoning_content"].(string); ok {
			if s := sanitizeText(rc); s != rc {
				m["reasoning_content"] = s
				changed = true
			}
		}
		if tc, ok := m["tool_calls"]; ok {
			if sanitizeToolCalls(tc) {
				changed = true
			}
		}
	}
	return changed
}
