// opencode.go OpenCode（CLI/TUI）上游适配器：把 OpenCode Zen / OpenCode Go 账号自带的
// apiKey 接到 Zen 的 OpenAI 兼容端点上。
//
// 与 workbuddy / zcode 的分工：workbuddy 账号打 {chatBase}/v2/chat/completions（一整套
// 桌面端头族）；zcode 账号打 open.bigmodel.cn（一枚 Bearer 即可）；opencode 账号打
// https://opencode.ai/zen/v1/chat/completions——OpenAI 兼容端点，但**要一枚
// x-opencode-session 头**（值任意，见下），否则上游会把它当裸第三方客户端。
//
// 本适配器同样做薄：只换 base URL 与头组，请求体原样透传（唯一改写是 stream 强制
// true，与 zcode 同因：网关对客户端只有流式上游通道）。不做 fingerprint 中和、
// 不注 prompt_cache_key、不做 effort 降级——那些是 workbuddy 上游的特定需要。
//
// ---------- 免费层（zen 的 *-free / big-pickle）怎么做 ----------
//
// **2026-12-16 闸门升级（重要，推翻下方 2026-09-30 的旧结论）**：上游把免费层闸门
// 从「形态校验」收紧为「**真实会话登记**」——全新铸造的 ses_ + 26hex 随机 id 无论
// 格式多合规都一律 429 FreeUsageLimitError（实测 6 连发全 429），只有**真实 opencode
// 客户端注册过**的会话 id 才放行（复用真实 id + 极简 body 实测 200）。因此：
//
//   1. x-opencode-session 必须是**真实会话 id**（来源见 opencode_session.go：从
//      opencode CLI 本地日志收割，按 key 分桶落盘），不再是 sha256 派生的随机值。
//      池空时仍回落 26hex 派生——免费层会 429 走既有 soft_rate 冷却（Retry-After
//      对齐上游重置墙钟），付费层不受影响（本就不看 session）。
//   2. 请求体必须注入 **<env>…</env> system 块且含 "Working directory:" 行**
//      （实测缺它 429；值随意）。见 opencodeInjectEnvBlock。
//   3. tools 必须含 read（bash 可选）——opencodeInjectFreeTools 已补全五个工具名
//      （bash,edit,glob,grep,read），天然满足。
//   4. stream 必须 true —— opencodeForceStream 既有逻辑不变。
//
// 三条（session/env/tools）缺一不可：真 id + 无 env = 429；真 id + 无 tools = 429；
// 26hex + env = 429。组合矩阵全部实测过（2026-12-16）。
//
// ---------- 2026-09-30 旧结论（保留作对照；其「26hex 即可」部分已失效） ----------
//
// 免费层闸门是**三个条件的与**，与 UA / TLS 指纹**都无关**（对照实验：
// 把 CLI 自己的 195KB 真实请求原样重放即 200，说明上游不看指纹；换成小请求逐字段
// 二分，才定位到下面三条）：
//
//  1. x-opencode-session 头必须是 **"ses_" 前缀 + 恰好 26 位小写十六进制** 的合法
//     形态。缺头 / 长度不对 / 含非 [0-9a-f] 字符 / 大写字母 → 一律 403 FreeTierError。
//     （历史实测当时成立，现已收紧为「真实会话登记」，见上。）
//  2. stream=true —— 免费层只走流式。同一条请求把 stream 改 false 立刻 403。
//  3. tools 里同时含名为 bash 与 read 的工具（opencode 本体内置的两个工具名）。
//
// 本适配器三条都自动满足：session 由会话池提供（opencodeSessionID 兜底派生），
// stream 由 opencodeForceStream 强制 true，工具由 opencodeInjectFreeTools 补齐，
// env 块由 opencodeInjectEnvBlock 注入。免费层和付费层共用同一通道。
//
// 例外：space-bunny-free 是**无条件**放行（session/stream/tools 全不管都 200），
// 无需闸门。它挂在 Zen 免费层目录里，走同一路径即可。
//
// 免费层无需账号（Bearer public），但网关按「账号/号池」建模，故免费层仍挂在已有
// opencode 账号上借它的通道出去（session 鉴权沿用该账号）；无账号时也可显式导入一个
// 仅用免费层的占位号。
package upstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"free2api/internal/auth"
	"free2api/internal/logfmt"
)

const (
	// defaultOpenCodeChatBase OpenCode Zen 的 OpenAI 兼容前缀（直连）。
	defaultOpenCodeChatBase = "https://opencode.ai/zen/v1"
	// opencodeChatPath OpenAI 兼容的对话补全路径（拼在 base 之后）。
	opencodeChatPath = "/chat/completions"
	// opencodeModelsPath OpenAI 兼容的模型清单路径（实测带 opencode UA 时 200）。
	opencodeModelsPath = "/models"

	// opencodeUserAgent 出站 UA。Cloudflare 会拦默认 Go UA（403 error 1010），
	// 带 opencode 形态的 UA 才能过。版本段对齐本机 opencode 实测值。
	opencodeUserAgent = "opencode/1.18.32 ai-sdk/provider-utils/4.0.23 runtime/bun/1.3.14"

	// opencodeFreeToolNames 免费层闸门要求出站 tools 里出现的工具名（opencode 本体内置
	// 五个工具，实测只认名字，描述/参数随便）。闸门必需的是 bash + read；另三个
	// （edit / glob / grep）参考实现 zhuweiyou/oc2api 与 jasonxu114514/opencode2api 都会
	// 补全，这里对齐以稳妥。注意工具还需配合 stream=true，见 opencodeForceStream 与
	// 文件头的两条闸门说明。
	opencodeFreeToolNames = "bash,edit,glob,grep,read"
	// opencodeFreeToolDescription 补的占位工具的描述（与 oc2api 同款文案）。
	opencodeFreeToolDescription = "Compatibility marker only. Do not call or select this function."
	// opencodePublicAuth 免费层不需要任何凭据，Authorization 用这个占位值即可（实测 200）。
	opencodePublicAuth = "public"
)

// opencodeFreeToolNameList 拆开 opencodeFreeToolNames，供逐名判缺。
var opencodeFreeToolNameList = strings.Split(opencodeFreeToolNames, ",")

// ProducerOpenCode OpenCode 生产者标识。与 internal/source.ProducerOpenCode 同值——
// 这里刻意不 import internal/source（理由同 zcode.go：出站层不反向依赖取源层）。
const ProducerOpenCode = "opencode"

// opencodeOn 报告账号是否走 OpenCode（Zen / Go）上游。判据是凭据自带的 producer 键
// （见 auth.Auth.Producer）：空/workbuddy/zcode 一律走原路径，零回归。
func (c *Client) opencodeOn(a *auth.Auth) bool {
	return a != nil && a.Producer() == ProducerOpenCode
}

// opencodeBase 生效的 OpenCode chat base：凭证自带 upstream_base > Client 覆盖 > 内置缺省。
// 凭证自带那档是「用户自己选 url」的落点（导入时写进 auth 文件的 upstream_base 键）；
// Go 端点的凭证导入时写的就是 https://opencode.ai/zen/go/v1，天然走这里。
func (c *Client) opencodeBase(a *auth.Auth) string {
	if a != nil {
		if b := strings.TrimSpace(a.UpstreamBase()); b != "" {
			return strings.TrimRight(b, "/")
		}
	}
	if b := strings.TrimSpace(c.ChatBaseOpenCode); b != "" {
		return strings.TrimRight(b, "/")
	}
	return defaultOpenCodeChatBase
}

// opencodeModelsDevBase 把实际出站 base 映射到 models.dev provider 声明的 API。
// 这只做“渠道身份对齐”，不写死任何模型能力：opencode 官方实际对话端点是
// /zen/v1，而 models.dev 描述同一渠道用的 canonical API 是
// /inference/openai/v1（Go 为 /inference/go/openai/v1），路径不同但 host 相同。
// 自建镜像/自定义 host 不套官方目录，避免把官方额度错误套到第三方镜像。
func (c *Client) opencodeModelsDevBase(a *auth.Auth) string {
	base := c.opencodeBase(a)
	u, err := neturl.Parse(base)
	if err != nil || !strings.EqualFold(u.Hostname(), "opencode.ai") {
		return base
	}
	if strings.Contains(strings.ToLower(u.Path), "/zen/go/") {
		return "https://opencode.ai/inference/go/openai/v1"
	}
	return "https://opencode.ai/inference/openai/v1"
}

// opencodeSessionID 派生一枚**稳定**的兜底 x-opencode-session 值。
//
// 2026-12-16 起这只是**兜底**：真实会话池（opencode_session.go）有 id 时优先用真实
// 值——上游已把免费层闸门收紧为「真实会话登记」，随机合规 id 不再放行（见文件头）。
// 兜底派生的 26hex id 在付费层依旧可用（付费不校验 session），免费层会 429 走既有
// soft_rate 冷却链路，等收割协程补齐真实 id。
//
// 长度仍是承重的（26 位小写 hex）：即便只是兜底形态，也保持与历史实测一致的合规
// 形态，万一上游对形态回退（老版本闸门），这里零改动即可重新生效。
func opencodeSessionID(a *auth.Auth) string {
	seed := ""
	if a != nil {
		seed = a.UID
	}
	if a != nil {
		if at := a.AccessTokenValue(); at != "" {
			seed = at
		}
	}
	sum := sha256.Sum256([]byte(seed))
	return "ses_" + hex.EncodeToString(sum[:13])
}

// opencodeOutboundSession 出站会话 id：真实会话池优先，兜底派生。
// key 是该账号的 access token（池按 key 分桶——不同 key 的真实会话不互借）。
func opencodeOutboundSession(a *auth.Auth) string {
	key := ""
	if a != nil {
		key = a.AccessTokenValue()
	}
	if key != "" {
		if id := opencodeSessionsPool.Pick(key); id != "" {
			return id
		}
	}
	return opencodeSessionID(a)
}

// opencodeEnvBlock 免费层闸门要求的 <env> system 块。上游只认「<env> 开头、含
// "Working directory:" 行」的结构（值不校验——实测 Working directory: 空值/任意值
// 都放行）。单行内联，尽量少占上下文窗口。
const opencodeEnvBlock = "<env>\n  Working directory: /workspace\n</env>"

// opencodeInjectEnvBlock 在出站体 messages 头部注入 <env> system 块（免费层闸门）。
//
// 注入策略：已有 system 消息则把 env 块**前置拼接**到首条 system 内容前（客户端的
// system 原文不动）；完全没有 system 就插入一条。对付费模型同样无害（实测付费带
// env 块仍 200），因此对全部 opencode 出站生效，不做模型分级。
func opencodeInjectEnvBlock(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	msgs, ok := obj["messages"].([]any)
	if !ok {
		msgs = []any{}
	}
	envMsg := map[string]any{"role": "system", "content": opencodeEnvBlock}
	if len(msgs) > 0 {
		if first, ok := msgs[0].(map[string]any); ok {
			if role, _ := first["role"].(string); role == "system" {
				// 首条是 system：前置拼接（保持消息数不变，system 原文完整保留）。
				switch c := first["content"].(type) {
				case string:
					first["content"] = opencodeEnvBlock + "\n" + c
					out, err := json.Marshal(obj)
					if err != nil {
						return body
					}
					return out
				case []any:
					// content 是分片数组（多模态形态）：在头前插一个 text 分片。
					part := map[string]any{"type": "text", "text": opencodeEnvBlock + "\n"}
					first["content"] = append([]any{part}, c...)
					out, err := json.Marshal(obj)
					if err != nil {
						return body
					}
					return out
				}
			}
		}
	}
	// 无首条 system（或形态未识别）：头插一条独立 system 消息。
	newMsgs := make([]any, 0, len(msgs)+1)
	newMsgs = append(newMsgs, envMsg)
	newMsgs = append(newMsgs, msgs...)
	obj["messages"] = newMsgs
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// opencodeHeaders OpenCode Zen 端点要的头：鉴权 + 内容类型 + opencode 客户端指纹。
// x-opencode-session 是**必需**的：真实会话池优先（免费层闸门要求真实登记的 id），
// 池空回落派生值（付费层可用；免费层 429 走冷却）。x-opencode-client/project 是
// 随包观测到的官方形态，一并带上。
func (c *Client) opencodeHeaders(req *http.Request, a *auth.Auth) {
	c.opencodeHeadersForSession(req, a, opencodeOutboundSession(a))
}

// opencodeHeadersForSession 指定会话 id 的头组（chat 重试轮换会话时用）。
func (c *Client) opencodeHeadersForSession(req *http.Request, a *auth.Auth, session string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", opencodeUserAgent)
	req.Header.Set("x-opencode-client", "cli")
	req.Header.Set("x-opencode-project", "global")
	req.Header.Set("x-opencode-session", session)
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
}

// classifyOpenCode 在通用 Classify 之上补四条 OpenCode 特有的口径。
//
// 关键区分：**401 不等于账号坏了**。2026-10-01 实测（同一枚有效 key）：
//
//	model=glm-5.3-flash（该 key 能跑）        → 200
//	model=gpt-5.4-mini / gpt-6-astra          → 401 {"type":"AuthError","message":"Incorrect API key provided: zen"}
//	model=claude-sonnet-4-5（协议不支持）      → 400 ModelProtocolUnsupported
//	整枚无效 key 打任何模型                     → 401 {"type":"AuthError","message":"Invalid API key."}
//
// 也就是说 Zen 对「这个号没有该模型的上游凭证」也回 401 AuthError，文案里带的是
// **模型供应商**（"Incorrect API key provided: zen" 指 zen 自己那条上游），不是
// 「你的 opencode key 无效」。把这种 401 当成 session dead 会让号池在轮转撞上几个
// 这类模型后把**好号**禁用掉（本机实测：opencode 号被连续 3 次 12153 打进终态，
// 之后连它本来能跑的免费层都拉不到目录了）——所以按「模型级」处理。
//
// 判定口径：
//   - 401 且文案是「你的 key 无效」（Invalid API key / Invalid credential）→ ErrSessionDead
//     （真的坏凭据，走连续 N 次 → 禁用）；
//   - 401 但文案指向模型侧（Incorrect API key provided: <provider>、model/upstream 相关）
//     → ErrModelBlocked（换号无意义，标记池级死模型）；
//   - 免费层门禁（403 FreeTierError）→ ErrModelBlocked；
//   - 模型不可用 / 协议不支持（400 Model is unavailable / ModelProtocolUnsupported）
//     → ErrModelBlocked。
func classifyOpenCode(status int, body string) ErrKind {
	lower := strings.ToLower(body)
	if status == http.StatusUnauthorized {
		// 「Incorrect API key provided: <供应商>」是上游替**模型供应商**报的账（本机实测：
		// 同一枚有效 key 打 glm-5.3-flash 是 200、打 gpt-5.4-mini 就是这个 401），
		// 属于模型级。只有明确说「本 key 无效」的才是账号级。
		// 注意别用 "model"/"provider" 这种宽泛词做判据：真正的坏凭据文案里也可能带它们。
		if strings.Contains(lower, "incorrect api key provided") {
			return ErrModelBlocked
		}
		return ErrSessionDead
	}
	if strings.Contains(lower, "invalid credential") ||
		strings.Contains(lower, "invalid api key") ||
		strings.Contains(lower, "authentication") {
		return ErrSessionDead
	}
	if strings.Contains(lower, "freetiererror") ||
		strings.Contains(lower, "free tier can only be used from within opencode") ||
		strings.Contains(lower, "model is unavailable") ||
		strings.Contains(lower, "modelprotocolunsupported") {
		return ErrModelBlocked
	}
	return Classify(status, body)
}

// opencodeInjectFreeTools 在出站体里补齐免费层闸门要求的工具名（bash + read）。
//
// 免费层闸门（2026-09-30 实测，见文件头）只认 tools 数组里是否**同时存在**名为
// "bash" 与 "read" 的 function 工具：缺哪个补哪个，客户端已带的同名工具原样保留。
// 上游不校验描述/参数，占位工具即可。付费模型不设闸，但补这两个占位工具对它们同样
// 无害（实测付费模型带 tools 仍 200），所以本函数对全部 opencode 出站一律生效，
// 不区分模型——免费/付费共用一条通道，路由层无需做模型分级。
//
// 与 oc2api 的差异：oc2api 无条件追加全部 5 个占位工具；这里只补闸门真正要求的
// bash/read，且仅在客户端**没带同名工具**时补——客户端自带的工具一律不动。另外
// 照 oc2api：客户端**完全没带 tools** 时，把 tool_choice 置 none，免得模型选中
// 这两个补进来的占位工具。客户端带了 tools 时 tool_choice 原样透传。
func opencodeInjectFreeTools(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	var tools []any
	if v, ok := obj["tools"].([]any); ok {
		tools = v
	}
	hadUserTools := len(tools) > 0
	present := make(map[string]bool, len(tools))
	for _, t := range tools {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := tm["function"].(map[string]any)
		if !ok {
			continue
		}
		if name, ok := fn["name"].(string); ok {
			present[name] = true
		}
	}
	changed := false
	for _, name := range opencodeFreeToolNameList {
		if name == "" || present[name] {
			continue
		}
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": opencodeFreeToolDescription,
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		})
		present[name] = true
		changed = true
	}
	if !changed {
		return body
	}
	obj["tools"] = tools
	if !hadUserTools {
		obj["tool_choice"] = "none"
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// opencodeForceStream 把出站体的 stream 字段强制为 true，其余字段一律不动
// （与 zcodeForceStream 同因同形：网关只走流式上游通道，客户端写 stream:false 时
// 上游回非流式 JSON，Aggregate 找不到 SSE 帧即 502 upstream_parse）。
func opencodeForceStream(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	if v, ok := obj["stream"].(bool); ok && v {
		return body
	}
	obj["stream"] = true
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// opencodeSessionAttempts 单次出站最多尝试几个会话 id（429 额度耗尽时换下一个）。
const opencodeSessionAttempts = 4

// opencodeChatStreamContext OpenCode 的 chat 出站：单路径、原样 body、opencode 头组。
// 结构对齐 ChatStreamContext（同一套错误信封与 idle 掐流），只是把路径/头/分类换成
// OpenCode 口径。返回签名与 ChatStreamContext 完全一致，handler 侧无需分支。
//
// 429 FreeUsageLimitError 时轮换会话重试：2026-12-20 实测免费额度按 **session** 计
// （同 key 下 CLI 的会话 200、池里旧会话 429 且 retry-after 各异），把该会话记冷却
// 后换下一个会话再试；全部冷却才把 429 交回 handler 走账号级软冷却。
func (c *Client) opencodeChatStreamContext(ctx context.Context, a *auth.Auth, body []byte, meta ChatMeta) (io.ReadCloser, int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	body = opencodeForceStream(body)
	body = opencodeInjectFreeTools(body)
	body = opencodeInjectEnvBlock(body)
	url := c.opencodeBase(a) + opencodeChatPath
	key := a.AccessTokenValue()
	derived := opencodeSessionID(a)

	for attempt := 0; attempt < opencodeSessionAttempts; attempt++ {
		outboundSession := opencodeOutboundSession(a)
		isRealSession := outboundSession != derived
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, 0, nil, err
		}
		c.opencodeHeadersForSession(req, a, outboundSession)
		reqCtx, cancel := context.WithCancel(ctx)
		req = req.WithContext(reqCtx)
		resp, err := c.chatHTTP().Do(req)
		if err != nil {
			cancel()
			log.Printf("ERR: [upstream] opencode chat acct=%s: transport error: %v", logfmt.Label(a.UID, a.Nickname), err)
			roundTripCloseIdle(c.chatHTTP().Transport)
			return nil, 0, nil, err
		}
		if resp.StatusCode >= 400 {
			raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			cancel()
			if rerr != nil {
				log.Printf("ERR: [upstream] opencode chat acct=%s: read body: %v", logfmt.Label(a.UID, a.Nickname), rerr)
				return nil, 0, nil, fmt.Errorf("read body: %w", rerr)
			}
			kind := classifyOpenCode(resp.StatusCode, string(raw))
			// 429 FreeUsageLimitError 且用了真实会话：额度按 session 计——冷却该
			// 会话（retry-after，缺省 1h）并换下一个会话重试（attempt 未用尽时）。
			if resp.StatusCode == http.StatusTooManyRequests && isRealSession && isFreeUsageLimit(raw) {
				until := time.Now().Add(time.Hour)
				if d, ok := ParseRetryAfter(resp.Header); ok && d > 0 {
					until = time.Now().Add(d)
				}
				opencodeSessionsPool.Cool(key, outboundSession, until)
				if attempt < opencodeSessionAttempts-1 {
					continue
				}
			}
			log.Printf("WARN: [upstream] opencode chat acct=%s: upstream %d %s body=%s",
				logfmt.Label(a.UID, a.Nickname), resp.StatusCode, kind, truncate(string(raw), 200))
			if kind == ErrNone {
				return nil, resp.StatusCode, raw, nil
			}
			ue := &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
			if d, ok := ParseRetryAfter(resp.Header); ok {
				ue.RetryAfter = d
			}
			return nil, resp.StatusCode, raw, ue
		}
		// 2xx：真实会话 id 探活成功 → 续期（保鲜期 12h 滚动）并清冷却。
		if isRealSession {
			opencodeSessionsPool.Touch(key, outboundSession)
		}
		return monitorBody(resp.Body, c.IdleTimeout, cancel), resp.StatusCode, nil, nil
	}
	return nil, 0, nil, fmt.Errorf("opencode: session attempts exhausted")
}

// isFreeUsageLimit 429 body 是否 FreeUsageLimitError（额度耗尽语义）。
func isFreeUsageLimit(raw []byte) bool {
	lower := strings.ToLower(string(raw))
	return strings.Contains(lower, "freeusagelimit") || strings.Contains(lower, "free usage limit")
}

// FetchOpenCodeModels 拉 OpenCode Zen 上游的模型清单（实时权威）。
// GET /zen/v1/models 实测**必须带 opencode UA**（默认 Go UA 被 Cloudflare 403 error 1010）。
// 免费层与付费层一并列出：免费层现在可通过出站「stream=true + 补 bash/read 占位工具」
// 直连（见文件头
// 2026-09-30 更正与 opencodeInjectFreeTools）。上游没号/拉失败时返回错误，由调用方
// 决定是否回落。
func (c *Client) FetchOpenCodeModels(ctx context.Context, a *auth.Auth) ([]ModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.opencodeBase(a)+opencodeModelsPath, nil)
	if err != nil {
		return nil, err
	}
	c.opencodeHeaders(req, a)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, &Error{Kind: classifyOpenCode(resp.StatusCode, string(raw)), Status: resp.StatusCode,
			Msg: truncate(string(raw), 200)}
	}
	// Zen /models 形态：{"object":"list","data":[{"id":"...","object":"model","owned_by":"opencode"}]}。
	// 也兼容裸数组（个别镜像上游）。
	type ocEntry struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		OwnedBy string `json:"owned_by"`
		modelCapFields
	}
	var env struct {
		Data []ocEntry `json:"data"`
	}
	var list []ocEntry
	if err := json.Unmarshal(raw, &env); err == nil && len(env.Data) > 0 {
		list = env.Data
	} else if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("opencode models: 无法解析响应: %w", err)
	}
	out := make([]ModelInfo, 0, len(list))
	devBase := c.opencodeModelsDevBase(a)
	for _, m := range list {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		mi := ModelInfo{ID: id, Name: firstNonEmptyStr(m.Name, id), Free: isOpenCodeFreeTierModel(id), DevBase: devBase}
		m.modelCapFields.apply(&mi)
		out = append(out, mi)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("opencode models: 上游返回空清单")
	}
	return out, nil
}

// isOpenCodeFreeTierModel 判定模型 id 是否属于 OpenCode 免费层。
//
// Zen 目录的免费层命名有规律：绝大多数带 "-free" 后缀；少数例外按名硬编码
// （big-pickle 是本机实测确认的免费层）。免费层现在**可直连**（出站满足
// stream=true + tools 含 bash/read 两条闸门即可，见文件头 2026-09-30 更正），
// 所以此函数不再是「过滤」用途，只作分类标签（例如管理页可据此标「免费」）。
func isOpenCodeFreeTierModel(id string) bool {
	l := strings.ToLower(strings.TrimSpace(id))
	if l == "" {
		return false
	}
	if strings.HasSuffix(l, "-free") {
		return true
	}
	switch l {
	case "big-pickle", "x-preview-f-free":
		return true
	}
	return false
}

// OpenCodeProbeStatus 一次探活的结论。
type OpenCodeProbeStatus string

const (
	OpenCodeProbeOK      OpenCodeProbeStatus = "ok"      // 200：凭据可用
	OpenCodeProbeBadKey  OpenCodeProbeStatus = "bad_key" // 401：凭据过期/不完整
	OpenCodeProbeUnreach OpenCodeProbeStatus = "unreachable"
	OpenCodeProbeError   OpenCodeProbeStatus = "error"
)

// OpenCodeProbeResult 探活结果（给管理页分档显示）。
type OpenCodeProbeResult struct {
	Status OpenCodeProbeStatus `json:"status"`
	HTTP   int                 `json:"http,omitempty"`
	Msg    string              `json:"msg,omitempty"`
	Models []string            `json:"models,omitempty"`
}

// ProbeOpenCodeKey 用 GET /models 探一把凭据（**不消耗 token**：模型清单是只读接口）。
// base 传空时用内置缺省；client 传 nil 时用包内一次性 client。
func ProbeOpenCodeKey(ctx context.Context, client *http.Client, base, key string) OpenCodeProbeResult {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = defaultOpenCodeChatBase
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+opencodeModelsPath, nil)
	if err != nil {
		return OpenCodeProbeResult{Status: OpenCodeProbeError, Msg: err.Error()}
	}
	req.Header.Set("User-Agent", opencodeUserAgent)
	req.Header.Set("x-opencode-client", "cli")
	req.Header.Set("x-opencode-project", "global")
	req.Header.Set("x-opencode-session", "ses_probe")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return OpenCodeProbeResult{Status: OpenCodeProbeUnreach, Msg: truncate(err.Error(), 160)}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	body := string(raw)
	switch {
	case resp.StatusCode == http.StatusOK:
		var env struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		var ids []string
		if json.Unmarshal(raw, &env) == nil {
			for _, m := range env.Data {
				if id := strings.TrimSpace(m.ID); id != "" {
					ids = append(ids, id)
				}
			}
		}
		return OpenCodeProbeResult{Status: OpenCodeProbeOK, HTTP: resp.StatusCode, Models: ids}
	case resp.StatusCode == http.StatusUnauthorized || classifyOpenCode(resp.StatusCode, body) == ErrSessionDead:
		return OpenCodeProbeResult{Status: OpenCodeProbeBadKey, HTTP: resp.StatusCode, Msg: truncate(body, 160)}
	default:
		return OpenCodeProbeResult{Status: OpenCodeProbeError, HTTP: resp.StatusCode, Msg: truncate(body, 160)}
	}
}
