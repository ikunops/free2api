// Package upstream 封装对 CodeBuddy 上游（chat / billing / auth）的全部 HTTP 调用，
// 以及错误分类（驱动 pool 冷却状态机）。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"strings"
	"sync"
	"time"

	"free2api/internal/auth"
	"free2api/internal/logfmt"
)

// ErrKind 错误分类，pool 据此决定冷却时长。
type ErrKind int

const (
	ErrNone              ErrKind = iota // 成功
	ErrHardCredit                       // 余额不足（402 或 body 关键词）→ 长冷却
	ErrSoftRate                         // 429 软限流 → 短冷却
	ErrSessionDead                      // 401 + 12153 offline session 失效 → 禁用
	ErrNotFound                         // 404 上游偶发 → 短冷却，不累计错误计数（防雪崩）
	ErrServer                           // 5xx 上游故障
	ErrContentBlocked                   // 内容策略拦截（400 + 审核文案）→ 不罚账号，走降级重试
	ErrBadParams                        // 请求体解析失败（400 + Unmarshal chat params failed / 11101）→ 不罚账号，仍轮转
	ErrAccountFault                     // 账号级授权/配额故障（11140 request illegal / 14017 trial not activated）→ 冷却轮换，不无限重试
	ErrModelBlocked                     // 11102「该后端无此模型」→ (账号,模型) 负缓存避让，切模型/切账号
	ErrModelEntitlement                 // 11158「账号类型不支持该模型」→ (账号,模型) 负缓存避让；全部适用账号都拒绝时收敛为池级不可用
	ErrWafBlock                         // 403 + 非业务信封体（APISIX WAF 拦截页/空体）→ 账号软冷却 + 抖动退避（WAF 403 修复 P0-1）
	ErrPromptTooLong                    // 11115「prompt is too long」→ 请求级错误（上下文超限是请求的问题非账号的问题）：不罚号、不轮转，末端透传原文
	ErrImageInvalid                     // 图片请求格式/数据无效 → 请求级错误：不罚号、不轮转，末端透传原文
	ErrModelParamInvalid                // 11133 model_param_invalid「请求参数不符合当前模型要求」→ 与 ErrImageInvalid 同性质：同一份 body 换任何账号都是同样的 400。不罚号、**不轮转**、不冷却，末端 400 透传原文
	ErrClient                           // 其他 4xx / 业务错误
)

func (k ErrKind) String() string {
	switch k {
	case ErrHardCredit:
		return "hard_credit"
	case ErrSoftRate:
		return "soft_rate"
	case ErrSessionDead:
		return "session_dead"
	case ErrNotFound:
		return "not_found"
	case ErrServer:
		return "server"
	case ErrContentBlocked:
		return "content_blocked"
	case ErrBadParams:
		return "bad_params"
	case ErrAccountFault:
		return "account_fault"
	case ErrModelBlocked:
		return "model_blocked"
	case ErrModelEntitlement:
		return "model_entitlement"
	case ErrWafBlock:
		return "waf_block"
	case ErrPromptTooLong:
		return "prompt_too_long"
	case ErrImageInvalid:
		return "image_invalid"
	case ErrModelParamInvalid:
		return "model_param_invalid"
	case ErrClient:
		return "client"
	default:
		return "none"
	}
}

// matchMode 描述错误分类 marker 的匹配通道。6 组词表 + 文案分类共用同一匹配器，
// 消除「小写 Contains + 原文 Contains 双通道」在 Classification 各分支的手写循环重复。
type matchMode uint8

const (
	// matchFold 大小写不敏感：lower(body) 含 lower(pat) 或 body 原字串含 pat。
	// 双通道与历史手写循环逐字等价（小写比较 + 中文原文比较）。
	matchFold matchMode = iota
	// matchExact 大小写敏感的字面包含。
	matchExact
	// matchLower 在 lower(body) 上做包含匹配（pat 须已小写）。
	matchLower
)

// errorRule 一条错误分类规则：命中 patterns 中任一 marker 即归类为 kind。
type errorRule struct {
	kind     ErrKind
	mode     matchMode
	patterns []string
}

// matchPattern 报告 body 是否命中单个 marker pattern。
func matchPattern(p string, mode matchMode, body, lower string) bool {
	switch mode {
	case matchFold:
		return strings.Contains(lower, strings.ToLower(p)) || strings.Contains(body, p)
	case matchExact:
		return strings.Contains(body, p)
	case matchLower:
		return strings.Contains(lower, p)
	default:
		return false
	}
}

// hit 报告 rule 是否命中 body（任一 marker 命中即真）。
func (r errorRule) hit(body, lower string) bool {
	for _, p := range r.patterns {
		if matchPattern(p, r.mode, body, lower) {
			return true
		}
	}
	return false
}

// Error 带分类的上游错误。
type Error struct {
	Kind   ErrKind
	Status int
	Msg    string
	// RetryAfter 上游明示的等待时长（Retry-After 秒 / retry-after-ms /
	// x-ratelimit-reset 头解析，见 ParseRetryAfter）。零值 = 上游未明示，
	// 冷却时长回落调用方计算值。挂载点选在 Error 信封（任务书 P1-2「贴合的
	// 挂载点」）：Kind 决定「罚不罚」，RetryAfter 决定「罚多久」，同为上游
	// 响应的一等公民，与 Kind/Status/Msg 同居信封而非另开解析层。
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	return fmt.Sprintf("upstream %s (http %d): %s", e.Kind, e.Status, e.Msg)
}

// hardRule 余额不足关键词（大小写不敏感 + 中文原文双通道）。
var hardRule = errorRule{kind: ErrHardCredit, mode: matchFold, patterns: []string{
	"insufficient credit", "no credit", "credit exhausted", "credits exhausted", "out of credit",
	"quota exceeded", "quota exhaust", "payment required", "credit not enough",
	"not enough credit",
	"积分不足", "额度不足", "余额不足", "积分用完", "额度用尽", "没有积分",
}}

// softRateRule 限流/节流关键词（小写比较 + 中文原文比较双通道）。
// 上游在状态码非 429 时也会返回限流语义（如 200 + code 11140
// "The model provider is rate-limiting requests."、400 + "rate limit"），
// 此类响应若不识别，账号既不被冷却也不喂熔断，下次请求仍会被选中（issue #28）。
//
// 词表按子串匹配，宁缺毋滥：只收录明确指向「请求速率/模型用量被节流」的措辞。
// 连字符形式（rate-limiting / rate-limited）需单列——Contains 不跨 '-'。
// "too many" 会命中 "too many tokens" 这类客户端参数错误，代价是该号被软冷却
// 一个 SoftCooldown（默认 60s）后自愈，远小于漏判限流导致反复选中同一号的代价。
var softRateRule = errorRule{kind: ErrSoftRate, mode: matchFold, patterns: []string{
	"rate limit", // rate limit / rate limits / rate limiting
	"rate-limiting",
	"rate-limited",
	"too many requests",
	"too many",
	"usage limit", // usage limit reached / model usage limit exceeded（用量节流，非计费余额）
	"请求过于频繁", "限流",
}}

var sessionDeadRule = errorRule{kind: ErrSessionDead, mode: matchExact, patterns: []string{"Offline user session not found", "12153"}}

// contentBlockedRule 内容策略拦截关键词（大小写不敏感子串匹配）。
//
// 定位：上游按逐字精确指纹审核，system 来源的模板句（如 Claude Code/Codex
// 注入指令）触发 HTTP 400 + 以下文案。这是「误报」（合法流量被审核误杀），
// 非账号问题——该账号余额健康、未限流、session 未死，故 ErrContentBlocked
// 在 applyErrorPolicy 中不罚账号（无冷却/熔断/NoteError），改由网关降级重试。
var contentBlockedRule = errorRule{kind: ErrContentBlocked, mode: matchLower, patterns: []string{
	"blocked by security policy",
	"unapproved channel",
	"illegal api invocation",
	// WorkBuddy global 的风控拦截：code=11-128 + "request illegal" +
	// displayMsg "Request blocked. Please send it again". 这是请求级拦截，
	// 不是账号授权封禁；同一请求换号也会被同样拦截。
	"request blocked. please send it again",
	"请求被拦截，请重新发送",
}}

// badParamsRule 请求体解析失败关键词（issue #41 连带）：HTTP 400 + 上游
// "Unmarshal chat params failed..."（code 11101）。这是"发给上游的 body 有问题"，
// 与账号健康无关——不罚号，但仍轮转（commit B）。
var badParamsRule = errorRule{kind: ErrBadParams, mode: matchExact, patterns: []string{
	"Unmarshal chat params failed",
	`"code":11101`,
}}

// invalidImageRule 图片请求格式/数据无效（HTTP 400）的**文案**形态。这类错误由
// 请求内容决定，不是账号问题：换账号不会改变同一 body 的解析结果。上游常见形态包括
// `Parse message failed: invalid image_url content`、invalid_image_data、
// `replace the image`。
//
// 业务码 11135 不放在这里：code 判定必须容忍 JSON 空白（`"code": 11135`），
// 字面量 marker 只能覆盖紧凑形态，故统一走 codeMarker（见 Classify 的 400 分支）。
var invalidImageRule = errorRule{kind: ErrImageInvalid, mode: matchFold, patterns: []string{
	"invalid image_url content",
	"invalid_image_data",
	"replace the image",
}}

// alreadyCheckinRule "今天已签到"关键词（上游对重复签到返回 code!=0，
// 实测 code=10001/14001 "今天已签到"/"今日已签到"）。只对 *Error.Msg 做包含匹配，
// 网络层/解析层错误不在此识别（见 IsAlreadyCheckin）。
var alreadyCheckinRule = errorRule{mode: matchFold, patterns: []string{"已签到", "already"}}

// accountFaultRule 账号级授权/配额故障关键词（大小写不敏感子串匹配）。
//
// 定位：这类错误是**账号本身状态**决定的本机故障，不是请求格式、不是临时限流、
// 也不是内容误报——继续重试只会反复刷上游风控/配额检查，必须把该账号冷却轮换。
//   - "request illegal"（code 11140）→ 上游 auth/auth_forbidden，账号级授权风控
//     （实测 global 账号：同一规范化请求 A1 403/11140 vs A2 429/14017，差异全由账号
//     数据决定）。需重新 OAuth 登录才能恢复，短冷却只能阻止继续送死。
//   - code 14017（"trial not activated" / "The trial version is not yet activated"）→
//     上游 quota/quota_not_activated，register 未完成的试用未激活账号，同样账号级。
//
// 注意 11140 **不能**按 code 判定：该 code 也承载模型级限流文案（"The model provider
// is rate-limiting requests."），那种场景必须保持 ErrSoftRate（上方 softRateRule
// 先命中）。故此处只收 msg 关键词 "request illegal"（auth_forbidden 的真实文案），
// 120 与 private 均落同一分类。14017 文案唯一（无软限流歧义），可安全收录。
var accountFaultRule = errorRule{kind: ErrAccountFault, mode: matchFold, patterns: []string{
	// 11-128 的 "request illegal" 已在 accountFaultRule 之前由 isUpstreamRequestBlocked
	// 分流为 ErrContentBlocked；这里保留裸文案是为了兼容真正的 11140 auth_forbidden
	// 响应（部分网关形态不带 code / 带 403 纯文本）。
	"request illegal",
	"trial not activated",
	"trial version is not yet activated",
}}

// isUpstreamRequestBlocked 识别上游请求级风控拦截（11-128）。
//
// 关键：11-128 的 msg 也是 "request illegal"，历史上被字符串 "request illegal"
// 误判成 11140 账号授权封禁，导致同一份请求在多个 global 账号之间轮转时把整批号
// 连续硬禁用。11-128 的 displayMsg 明确要求"重新发送"，换账号不会改变结果，因此
// 归为内容/请求拦截（ErrContentBlocked）——不罚账号，按既有降级/透传路径处理。
func isUpstreamRequestBlocked(body, lower string) bool {
	return codeMarker(lower, "11-128") ||
		strings.Contains(lower, `"code":"11-128"`) ||
		strings.Contains(body, "请求被拦截") ||
		contentBlockedRule.hit(body, lower)
}

// IsAccountAuthForbidden 判断是否是真的 11140 账号授权封禁，供 handler 的
// applyErrorPolicy 二次防线使用（Classify 已经先分流 11-128；这里防防御路径误伤）。
func IsAccountAuthForbidden(body string) bool {
	lower := strings.ToLower(body)
	if isUpstreamRequestBlocked(body, lower) {
		return false
	}
	return strings.Contains(lower, "request illegal")
}

// promptTooLongRule 11115「prompt is too long」判定（任务书 prompt-too-long §1）。
// 定位：上下文超限是**请求的问题不是账号的问题**——同一个 body 换任何账号发都会
// 超限，与 WAF fail-fast 同哲学（确定与账号无关的错误不罚号不轮转，白白浪费健康号
// 的请求配额）。marker 双通道：
//   - `"code":11115`：业务信封 code 字段（JSON 空格容差，与 11102/6004 的 code 判定
//     同形态；`"code":"11115"` 字符串形态也命中）；
//   - "prompt is too long"：msg 文案（大小写不敏感）。
//
// 只在 400/404/413 请求级状态码上判（429+11115 概率极低且属限流语义优先，
// 5xx 属服务端故障优先）——与 IsModelBlocked 的 400/404 口径同理。误判代价
// （好 body 被归 prompt_too_long）：不罚号 + 不轮转 + 透传原文，客户端看到
// 上游原文可自行排查，代价可控。
var promptTooLongRule = errorRule{kind: ErrPromptTooLong, mode: matchFold, patterns: []string{
	`"code":11115`,
	`"code":"11115"`,
	"prompt is too long",
}}

// isPromptTooLongStatus 11115 只在请求级 4xx 上判（见 promptTooLongRule 注释）。
func isPromptTooLongStatus(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusNotFound ||
		status == http.StatusRequestEntityTooLarge
}

// softRateResetLoc 上游 429 6004 文案中的重置时间固定按 UTC+8 解释（上游文案如此，
// 与容器时区无关）。
var softRateResetLoc = time.FixedZone("UTC+8", 8*60*60)

// SoftRateResetLoc 暴露重置时间的固定时区（供测试构造/断言同一时区口径）。
func SoftRateResetLoc() *time.Location { return softRateResetLoc }

// modelRateLimitCode 明确指向「模型级 429 限流」的业务 code。
// 上游用它表达"该模型的使用量超限"（code 6004，msg 带「将在 … 重置」），
// 而不是账号整体被限流——账号健康，只是这个模型此刻被限（issue #31）。
const modelRateLimitCode = "6004"

// softRateResetPattern 匹配「将在 … 重置」，捕获中间的时间串。
const softRateResetPatternCN = `将在 (.+?) 重置`
const softRateResetPatternEN = `(?i)reset at (\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})`

// 限流判定正则预编译为包级 var（发现 8）：IsModelRateLimit / ParseRateReset
// 在每次错误分类、每个限流 body 上调用，函数体内 MustCompile 是纯浪费；
// 错误风暴（429 轰炸）时尤甚。模式串均为纯常量，与 sanitize.go 的包级
// 预编译先例保持一致。regexp 并发安全（匹配只读），无需额外锁。
var (
	reModelRateLimit  = regexp.MustCompile(`"code"\s*:\s*"?` + modelRateLimitCode + `"?`)
	reSoftRateResetCN = regexp.MustCompile(softRateResetPatternCN)
	reSoftRateResetEN = regexp.MustCompile(softRateResetPatternEN)
)

// softRateTimeLayout 上游重置时间的格式（无时区后缀；时区固定 UTC+8）。
const softRateTimeLayout = "2006-01-02 15:04:05"

// IsModelRateLimit 报告 429 body 是否明确指向模型级限流（业务 code 6004）。
// 用于区分"账号级软限流"（按账号冷却）与"模型级用量限流"（切模型即可用）。
func IsModelRateLimit(body string) bool {
	// `"code":6004` / `"code": 6004` / `"code":"6004"` 均可命中（JSON 空格容差）。
	return reModelRateLimit.MatchString(body)
}

// modelBlockCode 明确指向「该后端无此模型」的业务 code（reference converter.MODEL_NOT_SERVABLE_CODES）。
const modelBlockCode = "11102"

// modelBlockCodeZcode 智谱（z.ai / bigmodel）侧同义错误码「1211 模型不存在，请检查
// 模型代码」——上游 400 透传体（实测 cn:deepseek-r1-0528 等已下架模型）。与 11102
// 同为权威性「模型不在后端」答复，进同一分类（池级负缓存依赖此判定）。
const modelBlockCodeZcode = "1211"

// modelBlockMsgMarker 11102 答复的确定性文案（官方 error message 固定短语）。
// 只收这个窄短语，不收 "model ... not found" 宽正则——后者会误伤其他业务的 not found 措辞
// （reference maiphucgiang 报告提的「11102 撞在 ID 上」坑的同类问题：宁缺毋滥）。
const modelBlockMsgMarker = "service info not found"

// modelMissingMsgMarker 「模型不存在」原文：1211 答复的固定措辞。中文不做 ToLower
// （CJK 不受大小写影响）；单独收录短语而非只收 code，覆盖上游换壳保留措辞的情形。
const modelMissingMsgMarker = "模型不存在"

// modelOfflineCode WorkBuddy「模型已下线」的业务 code（11166）。答复形如
// {"code":11166,"msg":"model [x] is offline since 2026-12-03 (replacement: y)"}：
// 模型在后端已下架，与账号无关、换号救不了，按「该后端无此模型」同链路处理
// （2026-12-06 生产实测；此前落通用 4xx，每次整池轮转且不收敛）。
const modelOfflineCode = "11166"

// ModelBlockReason 11102 负缓存条目在 pool.modelCooldowns 里的 reason 前缀。
// handler 写 BlockModelBackoff；pool.BlockModelClear 按 "11102" 前缀识别条目
// （与 6004 条目的 "6004 model rate limit" reason 互不干扰，两者共存于同一 map 键）。
const ModelBlockReason = "11102 model not available"

// ModelEntitlementReason 11158「账号类型不支持该模型」的 (账号,模型) 负缓存 reason。
// 与 11102 的区别：模型确实存在，只是当前账号类型（如 personal_free_user）无权使用；
// 因此不能单凭一次拒绝就判池级死模型——只有该来源全部适用账号都明确拒绝才收敛。
const ModelEntitlementReason = "11158 model not allowed for account type"

// ModelOfflineReason 11166「模型已下线」的 (账号,模型) 负缓存 reason。与 11102 同走
// ErrModelBlocked 链路（BlockModelBackoff / 池级死标记）；reason 单独成串是为了 /status
// 台账一眼能分清「后端没有」与「已下线」。pool.BlockModelClear 按 "11166" 前缀识别并清除。
const ModelOfflineReason = "11166 model offline"

// ErrRefreshDisabled RefreshDisabled 生效时的返回值：不是失败，是「本实例不刷新」。
// 调用方据此跳过刷新分支，不把它计入账号错误（不罚号、不冷却）。
var ErrRefreshDisabled = errors.New("token refresh disabled by config (external owner)")

// IsModelBlocked 报告 body 是否是「该后端无此模型」的确定性答复（11102，及智谱
// 同义的 1211「模型不存在」，以及 WorkBuddy 的 11166「模型已下线」）。
//
// 只比对 code/msg 等独立字段，绝不做整段文本子串匹配：错误体还带 requestId 等字段，
// 拿整段文本匹配会把 "11102" 撞在 ID 上、误避让一个本来能用的模型（reference
// converter._parse_not_servable 的坑，app/model_blocks.py:408-411 讨论）。
// 判定 = code 字段精确等于 "11102"/"1211"/"11166"，或 msg/message 字段命中窄短语
// "service info not found"/"模型不存在"（任一命中即真）。只看 400/404：429 带
// 11102 属限流语义（不在此判定范围）。
// 字段遍历覆盖顶层与 error 子对象两层（对齐 converter 的 nodes 收集口径）。
func IsModelBlocked(status int, body string) bool {
	if (status != http.StatusBadRequest && status != http.StatusNotFound) || body == "" {
		return false
	}
	// 轻量预检：body 既无 "11102"/"1211"/"11166" 又无 marker 时直接短路（大多数 4xx 零分配返回）。
	if !strings.Contains(body, modelBlockCode) && !strings.Contains(body, modelBlockCodeZcode) &&
		!strings.Contains(body, modelOfflineCode) &&
		!strings.Contains(strings.ToLower(body), modelBlockMsgMarker) && !strings.Contains(body, modelMissingMsgMarker) {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		return false
	}
	nodes := []map[string]any{root}
	if inner, ok := root["error"].(map[string]any); ok {
		nodes = append(nodes, inner)
	}
	code, msg := "", ""
	for _, node := range nodes {
		for _, key := range []string{"code", "errCode", "error_code"} {
			if v, ok := node[key]; ok && v != nil && code == "" {
				code = strings.TrimSpace(fmt.Sprint(v))
			}
		}
		for _, key := range []string{"msg", "message"} {
			if v, ok := node[key].(string); ok && v != "" && msg == "" {
				msg = strings.TrimSpace(v)
			}
		}
	}
	if code == modelBlockCode || code == modelBlockCodeZcode || code == modelOfflineCode {
		return true
	}
	if strings.Contains(msg, modelMissingMsgMarker) {
		return true
	}
	return strings.Contains(strings.ToLower(msg), modelBlockMsgMarker)
}

// IsModelEntitlement 报告 body 是否是「账号类型不支持该模型」的确定性答复（11158）。
// 只看 400，且只认结构化 code 字段，避免把 requestId/文案里的数字误当成业务码。
func IsModelEntitlement(status int, body string) bool {
	if status != http.StatusBadRequest || body == "" || !strings.Contains(body, "11158") {
		return false
	}
	return hasBusinessCode(body, "11158")
}

// IsModelOffline 报告 body 是否是「模型已下线」的确定性答复（11166）。只看 400/404，
// 且只认结构化 code 字段（与 IsModelEntitlement 同口径：requestId 等字段里的数字不当业务码）。
func IsModelOffline(status int, body string) bool {
	if (status != http.StatusBadRequest && status != http.StatusNotFound) || body == "" ||
		!strings.Contains(body, modelOfflineCode) {
		return false
	}
	return hasBusinessCode(body, modelOfflineCode)
}

// hasBusinessCode reports whether a JSON error envelope contains an exact
// business code in a field named "code". Upstream envelopes vary between
// top-level and nested error/data objects, so walk the decoded structure.
func hasBusinessCode(body, want string) bool {
	var root any
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		return false
	}
	var walk func(any) bool
	walk = func(value any) bool {
		switch node := value.(type) {
		case map[string]any:
			if code, ok := node["code"]; ok && strings.TrimSpace(fmt.Sprint(code)) == want {
				return true
			}
			for _, child := range node {
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range node {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	return walk(root)
}

// hasBusinessEnvelope 报告错误 body 是否携带上游业务信封形态（JSON 且含
// `"code":` 或 `"msg":` 字段）。WAF 403 判定（IsWafBlocked）用「无业务信封」
// 区分 APISIX WAF 拦截页（HTML/空体/纯文本）与上游业务层 403（带 code/msg
// 信封，正常走既有分类）。JSON 解析不做：信封存在性只需字段名命中——
// 畸形 JSON 但含 `"msg":` 字样仍按业务响应保守处理（宁漏判 WAF 也不误罚
// 业务 403，后者有各自的权威分类）。
func hasBusinessEnvelope(body string) bool {
	return strings.Contains(body, `"code":`) || strings.Contains(body, `"msg":`)
}

// IsWafBlocked 报告 403 响应是否为 WAF 拦截形态（任务书 P0-1 判定口径）：
// HTTP 403 且 body 无业务信封（无 `"code":`/`"msg":` JSON 字段——HTML 拦截页、
// 空体、纯文本均命中）。带业务信封的 403（11140 request illegal / 11128 等）
// 仍走既有分类链，不受影响。403 含 accountFault 文案的维持现状
// （ErrAccountFault → Disable），由 Classify 的规则序保证（本函数仅作形态
// 判定，不重复关键词逻辑）。
func IsWafBlocked(status int, body string) bool {
	return status == http.StatusForbidden && !hasBusinessEnvelope(body)
}

// retryAfterHeaderCandidates 冷却时长优先解析的响应头候选序列（P1-2，对齐
// intl CLI parseRetryAfterMs / parseRateLimitResetMs 的头族）：
// retry-after（秒，RFC 7231）/ retry-after-ms（毫秒）/ x-ratelimit-reset
// （epoch 秒或毫秒，取 now+ 剩余量）。大小写不敏感（http.Header.Get 已归一）。
var retryAfterHeaderCandidates = []string{"Retry-After", "Retry-After-Ms", "X-Ratelimit-Reset"}

// retryAfterSanity 解析结果的上限（超过视为上游异常值丢弃，回落本地计算），
// 与 pool 的 softRateMax 默认 2h 同量级（上游不该明示比冷却封顶更长的等待）。
const retryAfterSanity = 2 * time.Hour

// ParseRetryAfter 从限流/拦截响应头解析上游明示的等待时长（P1-2）：
// 依次尝试 Retry-After（整数秒）→ retry-after-ms（整数毫秒）→
// x-ratelimit-reset（纯数字按 epoch 秒/毫秒推断，HTTP-Date 形态不支持——
// 上游族实践发的是数字）。任一头缺失/非法/非正/超上限则尝试下一头；
// 全部不可用返回 false（调用方回落既有计算值，绝不臆造等待时长）。
// 语义对齐 intl CLI（parseRetryAfterMs / parseRateLimitResetMs，报告 §2.1），
// 上游族会发这些头是其存在依据。
func ParseRetryAfter(h http.Header) (time.Duration, bool) {
	for _, name := range retryAfterHeaderCandidates {
		v := strings.TrimSpace(h.Get(name))
		if v == "" {
			continue
		}
		if !isAllDigits(v) {
			continue // 非纯数字（如 HTTP-Date）不解析，宁缺毋滥
		}
		n, ok := parseRetryNumber(v, name)
		if !ok {
			continue
		}
		if n <= 0 || n > retryAfterSanity {
			continue // 非正/异常大：丢弃（回落本地计算）
		}
		return n, true
	}
	return 0, false
}

// isAllDigits 报告 s 是否为纯数字（前置快筛，免 strconv 之后再判语义）。
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// parseRetryNumber 按头名口径把纯数字串折算成时长。x-ratelimit-reset 是
// epoch 时刻而非时长：秒口径（10 位）与毫秒口径（13 位）都按「now+ 该时刻
// 的剩余量」折算，已在过去则不可用。位数不足（8 位以下）无法判定 epoch
// 语义的丢弃（宁缺毋滥：x-ratelimmit-reset 族实践发 epoch，短串多半是
// 序号之类的误用头）。
func parseRetryNumber(v, headerName string) (time.Duration, bool) {
	// 上限 16 位防 int64 溢出（超过 epoch 毫秒的现实量级必非法）。
	if len(v) > 16 {
		return 0, false
	}
	var n int64
	for _, r := range v {
		n = n*10 + int64(r-'0')
	}
	switch headerName {
	case "Retry-After":
		return time.Duration(n) * time.Second, true
	case "Retry-After-Ms":
		return time.Duration(n) * time.Millisecond, true
	default: // X-Ratelimit-Reset：epoch → 剩余量
		sec := n
		if len(v) >= 12 { // 毫秒口径（13 位）；11 位边界按秒（误判代价是多算 1000 倍）
			sec = n / 1000
		}
		remain := time.Until(time.Unix(sec, 0))
		return remain, true
	}
}

// ParseRateReset 从任何限流响应 body 里统一解析「将在 … 重置」时间（上游 UTC+8 文案）。
// 成功返回解析出的**墙钟时刻**（按 UTC+8 解释），失败返回零值 + false。
//
// 是否走模型级豁免、时日对齐到 until 还是 modelCooldowns，由冷却决策侧（pool）按
// IsModelRateLimit 判定，本函数只负责「把上游明说的恢复时刻抽出来」。没有时间文案
// 的限流也照常由调用方退回有界退避（绝不臆造时间）。
func ParseRateReset(body string) (time.Time, bool) {
	m := reSoftRateResetCN.FindStringSubmatch(body)
	if len(m) < 2 {
		m = reSoftRateResetEN.FindStringSubmatch(body)
	}
	if len(m) < 2 {
		return time.Time{}, false
	}
	ts := strings.TrimSpace(m[1])
	ts = strings.TrimSuffix(ts, " UTC+8") // 去掉后缀，固定按 softRateResetLoc 解释
	t, err := time.ParseInLocation(softRateTimeLayout, ts, softRateResetLoc)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// Classify 按 HTTP 状态码 + body 判定错误类别。
//
// 判定顺序自「严」到「宽」，每层的先后都有语义依据：
//  0. 11102（IsModelBlocked）——「该后端无此模型」确定性答复，语义最具体，最先判
//     （详见 IsModelBlocked 注释；只认 400/404，429+11102 属限流语义走第 3 层）。
//  1. 402 —— 真正的计费余额耗尽状态码，最严、最不可自愈，最先判。
//  2. sessionDeadRule —— 需要人工重登的终态。若 401 body 同时含 "12153" 与
//     "rate limit"（如网关错误页混排），归 session_dead：短冷却救不活失效 session，
//     误判为限流会让该死号留在池中反复被选中；且此层 marker 是精确词（12153 等），
//     比限流层的大范围子串更具体，具体优先于宽泛。
//  3. accountFaultRule —— 账号级授权/配额故障（11140 request illegal auth 风控、
//     14017 trial not activated register 未完成）。与 429 一起纳入轮换冷却，且必须
//     先于 status==429 判定：14017 常带 429 状态码，若落到 status==429 会误归
//     soft_rate（"限流"语义不符：限流可指数退避等自愈，账号级故障等不来）。
//     11140 的 model 级限流变体（rate-limiting 文案）因 marker 不含该文案而天然
//     不在此层命中，后续走 softRateRule 层，不受影响。
//  4. 429 + code 14018 —— 明确的账号积分耗尽，归 ErrHardCredit（issue #175）。
//     只认结构化业务码，不靠可能跨计费/限流两界的文案猜测。
//  5. status==429 —— 限流状态码兜底（本层先于 hardRule，fork-scan-absorb T-3）：
//     429 body 高频携带 "quota exceeded"/"额度不足" 等跨计费/限流两界的措辞，
//     若 hardRule 先判会把限流误归 ErrHardCredit 硬冷却到次日 04:00，白扔号约
//     12h。状态码是比关键词更权威的信号：上游既然给了 429，就按限流语义处理
//     （宁可短冷却自愈，不可长冷却弃号）；真正的余额耗尽由 402（第 1 层）或
//     14018（第 4 层）捕获，
//     非 429 状态码的 quota 措辞仍走下方 hardRule（第 5 层）。
//  6. hardRule —— 非 429 响应携带计费关键词（200 业务信封 / 403 信封等）。
//     "quota exceeded" 语义跨计费/限流两界，历史归 hard_credit；429 场景已由
//     第 5 层前置接管（issue #28 记录的非 429 反向误判风险保持原样，待上游
//     原始响应确认后再定）。
//  7. softRateRule —— 非 429 状态码携带限流文案（issue #28 修复点）。
//     位于此处可覆盖 200/400/403/5xx 各状态码；429 且 body 含文案时已被第 5 层
//     短路，结果同为 soft_rate。
//  8. 11115 —— 「prompt is too long」请求级语义：判在 404/5xx 与通用 4xx 兜底
//     之前（404 上打 11115 若落 ErrNotFound 会误冷却账号——上下文超限与账号无关）。
//  9. 404 / 5xx —— 与限流无关的常规分类。
//  10. IsWafBlocked —— 403 且无业务信封（HTML 拦截页/空体/纯文本）：APISIX WAF
//     拦截形态（WAF 403 修复 P0-1）。判在通用 4xx 兜底**之前**：此前该形态落
//     ErrClient → applyErrorPolicy 只换号不罚 → 连环 403（报告 §4.1 的根因）。
//     带业务信封的 403 已被上方各层捕获（11140 request illegal →
//     ErrAccountFault 禁用语义不变），走不到本层。
//  11. 内容策略/参数错误/其他 4xx —— 通用兜底。
func Classify(status int, body string) ErrKind {
	// 11102「该后端无此模型」须最先判：它是「模型在后端不存在」的确定性答复，语义比
	// 计费/限流都更具体——若不先判，msg 里的 "service info not found" 虽不含余额词、
	// 但可能被更宽的 4xx 兜底归为 ErrClient（只换号不避让），该坏号会留在池内反复被选中。
	// 先于 hardRule：11102 答复的 msg 是模型不存在，不含 credit/quota/积分 等计费词，
	// 正常不会撞 hardRule，但前置判定让语义零歧义（防上游未来在 msg 里混入余额词）。
	// 只认 400/404（见 IsModelBlocked），429+11102 落下方 status==429 层走限流语义。
	if IsModelBlocked(status, body) {
		return ErrModelBlocked
	}
	// 11158 是模型存在、但当前账号类型无权使用：与 11102 一样是模型维度的确定性答复，
	// 但必须在账号故障/通用 4xx 之前分流，否则会轮转整池并最终误报 no_healthy_account。
	if IsModelEntitlement(status, body) {
		return ErrModelEntitlement
	}
	if status == http.StatusPaymentRequired {
		return ErrHardCredit
	}
	lower := strings.ToLower(body)
	// 11-128 请求级风控必须最先分流：它的 msg 同样是 "request illegal"，若先走
	// accountFaultRule 会把健康账号硬禁用，并在同一请求上连续误伤整批 global 号。
	if isUpstreamRequestBlocked(body, lower) {
		return ErrContentBlocked
	}
	// sessionDead / accountFault 先于 status==429（原顺序已如此，此处只是跟随
	// 429 前移保持相对次序）：账号级终态等不来自愈，限流状态码不得掩盖它们
	// （429+14017 必须 accountFault，401+12153 混排 "rate limit" 必须 sessionDead）。
	if sessionDeadRule.hit(body, lower) {
		return ErrSessionDead
	}
	if IsAccountAuthForbidden(body) {
		return ErrAccountFault
	}
	if accountFaultRule.hit(body, lower) {
		return ErrAccountFault
	}
	// 14018 是明确的账号积分耗尽业务码。它必须先于通用 429 兜底，否则会被误判为
	// 可自愈的软限流并在全池冷却时反复兜底选中（issue #175）。仅按结构化 code
	// 判定；无该 code 的 "credits exhausted" 文案仍保持普通 429 的软限流语义。
	if status == http.StatusTooManyRequests && hasBusinessCode(body, "14018") {
		return ErrHardCredit
	}
	// status==429 先于 hardRule（fork-scan-absorb T-3）：限流响应 body
	// 高频携带 "quota exceeded"/"额度不足" 等跨两界措辞，hardRule 先判会误归
	// ErrHardCredit 硬冷却到次日 04:00。402 真余额在上层已判；非 429 的 quota
	// 措辞仍走下方 hardRule，历史语义不变。
	if status == http.StatusTooManyRequests {
		return ErrSoftRate
	}
	if hardRule.hit(body, lower) {
		return ErrHardCredit
	}
	if softRateRule.hit(body, lower) {
		return ErrSoftRate
	}
	// 11115「prompt is too long」（任务书 prompt-too-long §1）：判在 404/5xx/
	// WAF/内容策略/参数错误/通用 4xx 之前——请求级语义最具体（上下文超限），须
	// 先于宽泛的状态码兜底（404 兜底会误归 ErrNotFound 只冷却不透传；ErrClient
	// 只换号，浪费健康号配额）。只认请求级 4xx 状态码（见 promptTooLongRule），
	// 429/5xx 在上方已被各自状态码层短路（限流/服务端故障语义优先）。
	if isPromptTooLongStatus(status) && promptTooLongRule.hit(body, lower) {
		return ErrPromptTooLong
	}
	if status == http.StatusNotFound {
		return ErrNotFound
	}
	if status >= 500 {
		return ErrServer
	}
	// WAF 403（无业务信封的拦截形态）：判在内容策略/参数错误/通用 4xx 之前——
	// 这些层只认带文案的 body，WAF 空体/HTML 永远不会命中它们的 marker，
	// 但落 ErrClient 兜底的代价是「只换号不罚」（报告根因），必须在兜底前分流。
	// 带信封的 403 在上方各层已有权威分类，不受影响。
	if IsWafBlocked(status, body) {
		return ErrWafBlock
	}
	// 图片格式/数据错误是确定性的请求级错误：同 body 换账号结果不变，直接
	// fail-fast，避免把健康账号轮转一遍后仍把最终 503 返回给客户端。
	// 业务码 11135 经 codeMarker 而非字面量 marker：上游 JSON 含空白
	// （`"code": 11135`）时字面量 marker 会漏判，导致退化成 ErrClient 并继续轮转。
	// 口径与 hint.go 的 isInvalidImageData（同样用 codeMarker）一致。
	if status == http.StatusBadRequest && (invalidImageRule.hit(body, lower) || codeMarker(lower, "11135")) {
		return ErrImageInvalid
	}
	// 11133 model_param_invalid：请求参数被模型供应商拒绝。与上面 11135 同性质——
	// 同一个 body 换多少个账号都会被同样地拒（模型侧的能力边界，与账号无关）。
	// 早先这里漏了判定，落进通用 ErrClient：网关会老老实实轮转 MaxRotate 个号，
	// 每个号都拿到一模一样的 11133，最后兜底成 **503 no_healthy_account**——
	// 上游明摆着说的是「你的参数不对」，客户端收到的却是「没有可用账号」，
	// 既误导（用户以为是号的问题）又把一次请求放大成 N 次无效上游调用。
	// 现在归独立的请求级错误：不轮转、末端 400 透传上游原文。
	if status == http.StatusBadRequest && isModelParamInvalid(body) {
		return ErrModelParamInvalid
	}
	// 内容策略拦截（HTTP 400 + 审核文案）：判在通用 ErrClient 之前。
	// 这是误报信号，不罚账号，由网关降级重试处理（见 handler.applyErrorPolicy）。
	// 请求体解析失败（HTTP 400 + Unmarshal chat params failed / code 11101）：
	// 这是"发给上游的 body 有问题"。网关侧截断已由 413 消灭（issue #41 commit A），
	// 剩余来源是客户端 JSON 本身畸形——换了账号照样 400，不该罚号（白白冷却好号）。
	// 归 ErrBadParams：不冷却/不熔断/不计错，但**仍然轮转**（不同账号可能有不同的
	// 模型权限，值得再试一次）。
	if status >= 400 {
		if contentBlockedRule.hit(body, lower) {
			return ErrContentBlocked
		}
		if badParamsRule.hit(body, lower) {
			return ErrBadParams
		}
		return ErrClient
	}
	// HTTP 200 但业务 code 非 0 且含余额关键词的情况已被上面 hardRule 捕获。
	return ErrNone
}

// apiEnvelope 上游统一信封。
type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// Client 上游 HTTP 客户端。Base 字段可覆盖便于测试。
type Client struct {
	HTTP *http.Client

	// ChatHTTP 聊天 SSE 专用 client：无总时长上限（Timeout=0），首字节由
	// Transport.ResponseHeaderTimeout 约束，流中空闲由 IdleTimeout 约束。
	// 与 HTTP 共享同一个 *http.Transport 实例，连接池不重复。
	ChatHTTP *http.Client

	// HeaderTimeout 聊天 SSE 首字节前（响应头）超时；<=0 表示未设置（回落 HTTP.Timeout）。
	HeaderTimeout time.Duration
	// IdleTimeout 聊天 SSE 流中空闲超时；<=0 表示禁用空闲监控。
	IdleTimeout time.Duration

	// effortsMu/efforts 缓存各模型 supportedEfforts（FetchModels 刷新），供请求体 effort 降级。
	// 键按 realm 分层（map[realm]map[model][]efforts）：CN 探测结果不得被 global 同模型名
	// 请求复用（同名不同档位会错误降级，C-2）。global 侧暂无 efforts 探测 → 桶缺失即透传。
	effortsMu sync.RWMutex
	efforts   map[string]map[string][]string

	// defaultEfforts 缓存各模型 reasoning.defaultEffort（FetchModels 刷新），供
	// thinking.go 补档：缺显式 effort 时优先用模型声明默认档，空串回退硬编码 high。
	// 与 efforts 同 realm 分层桶（同 C-2 隔离原则），共用 effortsMu。
	defaultEfforts map[string]map[string]string

	// globalModels 缓存 global 模型名目录纯动态探测结果（1h TTL + 5min 负缓存），
	// 见 global_models.go。按实例持有，测试新建 Client 即隔离。
	globalModels fetchGlobalModelsCache

	// SanitizeFingerprints 出站请求体黑名单指纹脱敏开关（默认 true；false 完全还原）。
	SanitizeFingerprints bool

	// UserAgent 出站 User-Agent 显式覆盖（非空时全路径生效，优先于默认 WorkBuddy
	// 三段式与 billingUA 单段式）。空 = 默认官方形态：chat/refresh/FetchModels 走
	// `WorkBuddy/<ver> WorkBuddy/<ver> CLI/<cliVer>`；billing/checkin 走 `WorkBuddy/<ver>`
	// （仅当 client_name 非空，见 billingUA）。
	// issue #42 深挖：官网「使用端」列基于出站请求的 UA/X-Product 服务端归因，
	// 官方 WorkBuddy 桌面 UA 见 defaultWorkBuddyUAFor。默认值已对齐官方（A 段变更），
	// 用户仍可显式配置完全自定义的 UA。
	UserAgent string

	// DeviceToken 设备风控 Token（X-Device-Token 头）兜底来源：config upstream.device_token。
	// 仅当 auth.Auth.DeviceToken 为空时才取此值；两者皆空则不注入该头。
	// 容器内无桌面端 Turing SDK，这是把外部（宿主/桌面端）生成的 token 注入的入口。
	// 另见 DeviceTokenFile 缓存读取：宿主可把 token 落 /app/data/device_token 共用。
	DeviceToken string

	// DeviceTokenFile 宿主落盘的 device token 文件路径（可选，空 = 不读文件）。
	// 读取频率限 5 分钟一次缓存（见 device_token.go），>4KB 或读失败则忽略。
	// 解析优先级：auth.Auth.DeviceToken > DeviceToken（config）> DeviceTokenFile（文件）> DeviceTokenCmd（命令）。
	DeviceTokenFile string

	// DeviceTokenCmd 动态取 device token 的命令（可选，stdout 输出 token，缓存 5 分钟）。
	// 用于宿主上有官方 WorkBuddyAI Turing SDK 的场景：F2A 按需调用 helper 现取，
	// 免手动续期落盘文件（见 device_token.go）。
	DeviceTokenCmd string

	// ClientName 用量归属头取值（X-Product / X-IDE-Name / X-IDE-Type / X-IDE-Version）。
	// 空（默认）= "WorkBuddy"：伪造官方桌面端指纹（X-IDE-* 四头 + X-Agent-Purpose，
	// 见 injectAttribution / attributionClientName）。显式配 "SaaS" 还原旧行为
	// （仅 X-Product="SaaS"，不设 X-IDE-*）；配其他值则四头跟随该值。
	ClientName string

	// ClientVersion WorkBuddy 客户端版本段（出站 UA 的 `WorkBuddy/<ver>` + B 段的
	// X-IDE-Version）。空 = 内置默认 defaultClientVersion（对齐官方 5.5.4 分发包）。
	// config upstream.client_version 覆盖。
	ClientVersion string

	// CliVersion 出站 UA 中 `CLI/<ver>` 段版本。空 = 内置默认 defaultCliVersion
	// （对齐官方内置 CLI 2.137.1）。config upstream.cli_version 覆盖。
	CliVersion string

	// PassthroughIP 是否透传客户端 IP 给上游（X-Forwarded-For/X-Real-IP 首段）。
	// 缺省 false（反代安全边界）；handler 在 chat 路径按请求把 clientIP 参数传入 ChatStream，
	// 由 ChatHeaders 注入（不再挂共享字段，杜绝并发串扰）。
	PassthroughIP bool

	ChatBaseCN    string
	BillingBaseCN string

	// ChatBaseGlobal / BillingBaseGlobal 国际版（global realm）上游 base。
	// 空 = 缺省默认 https://www.workbuddy.ai（D5）。
	ChatBaseGlobal    string
	BillingBaseGlobal string

	// ChatBaseZCode zcode（智谱 BigModel）生产者的上游 base 覆盖。
	// 空 = 内置缺省 https://open.bigmodel.cn/api/paas/v4（见 zcode.go）。
	// 凭证自带的 upstream_base 优先级更高（账号级 > 实例级 > 内置缺省）。
	ChatBaseZCode string

	// ChatBaseKilo Kilo Code（api.kilo.ai）生产者的上游 base 覆盖。
	// 空 = 内置缺省 https://api.kilo.ai/api/openrouter（见 kilo.go）。
	// 凭证自带的 upstream_base 优先级更高（账号级 > 实例级 > 内置缺省）。
	ChatBaseKilo string

	// ChatBaseOpenCode OpenCode（Zen / Go）生产者的上游 base 覆盖。
	// 空 = 内置缺省 https://opencode.ai/zen/v1（见 opencode.go）。
	// 凭证自带的 upstream_base 优先级更高（账号级 > 实例级 > 内置缺省）。
	ChatBaseOpenCode string

	// ChatBaseQoder Qoder（CN）生产者的上游 base 覆盖。
	// 空 = 内置缺省 https://gateway.qoder.com.cn（见 qoder.go）。
	// 凭证自带的 upstream_base 优先级更高（账号级 > 实例级 > 内置缺省）。
	ChatBaseQoder string
	// QoderOpenAPIBase Qoder 账户 API base 覆盖（活动/领取）。
	// 空 = 内置缺省 https://openapi.qoder.com.cn（见 qoder_credit.go）。
	QoderOpenAPIBase string

	// GlobalEnabled 是否启用 global realm 路由（config global.enabled，缺省 true）。
	// false 即显式逃生门：即使用户 auth 写了 realm=global 也**不**路由到 global base——
	// chatBase/billingBase 返回 CN base，路径也走 CN（双保险，与 auth.Realm() 的开关闸呼应）。
	// GatewayBase 本地网关回环地址（仅专家任务真实会话使用）。
	// 空 = 不启用回环，保持直连上游。由 gateway.Start 按实际 listen 注入。
	GatewayBase string
	// GatewayAPIKey 本地网关 API Key（与 config.api_key 相同）；空 = 无鉴权。
	GatewayAPIKey string

	GlobalEnabled bool

	// RefreshDisabled 全局关闭 token 主动刷新（config upstream.refresh_disabled）。
	// 为 true 时 RefreshToken() 直接返回 ErrRefreshDisabled，不发起任何上游请求。
	//
	// 为什么需要：网关与 wb-switch（或其它外部账号管理器）可能共用同一登录会话，
	// 但各持一把**一次性** refresh_token。两边都刷新会互相作废，反复几次后上游
	// 判定会话异常并整体吊销（实测 2026-12-09：三个号在同一秒被 12153 revoked）。
	// 关掉网关侧刷新后，由外部管理器独占刷新，网关只通过 autosync 消费新令牌。
	RefreshDisabled bool
}

// New 生产默认值。Transport 由 newTransport() 集中构造（连接层加固：禁 h2 /
// TLS 握手超时 / 短 keepalive 探测，参数见 transport.go）。
func New() *Client {
	tr := newTransport()
	return &Client{
		HTTP:                 &http.Client{Timeout: 120 * time.Second, Transport: tr},
		ChatHTTP:             &http.Client{Timeout: 0, Transport: tr}, // 无总时长；首字节由 ResponseHeaderTimeout 管
		SanitizeFingerprints: true,
		ChatBaseCN:           "https://copilot.tencent.com",
		BillingBaseCN:        "https://www.codebuddy.cn",
	}
}

// chatHTTP 返回聊天专用 client；未设置（如测试只注入 HTTP）时回落 HTTP。
func (c *Client) chatHTTP() *http.Client {
	if c.ChatHTTP != nil {
		return c.ChatHTTP
	}
	return c.HTTP
}

// defaultGlobalBase 缺省 global base（D5：config 未覆盖时默认 workbuddy.ai）。
const defaultGlobalBase = "https://www.workbuddy.ai"

// globalChatBase 生效的 global chat base：Client.ChatBaseGlobal 非空取之，否则默认。
func (c *Client) globalChatBase() string {
	if c.ChatBaseGlobal != "" {
		return c.ChatBaseGlobal
	}
	return defaultGlobalBase
}

// globalBillingBase 生效的 global billing base：Client.BillingBaseGlobal 非空取之，否则默认。
func (c *Client) globalBillingBase() string {
	if c.BillingBaseGlobal != "" {
		return c.BillingBaseGlobal
	}
	return defaultGlobalBase
}

// globalOn 报告账号是否路由到 global 上游：GlobalEnabled 开且账号 Realm()==global。
// 双保险：config 开关是第一道闸（上游侧），auth.Realm() 的开关闸是第二道（账号侧）。
func (c *Client) globalOn(a *auth.Auth) bool {
	return c.GlobalEnabled && a != nil && a.Realm() == "global"
}

func (c *Client) chatBase(a *auth.Auth) string {
	if c.globalOn(a) {
		return c.globalChatBase()
	}
	return c.ChatBaseCN
}

// prepareBody 组装出站请求体（脱敏开关由 Client.SanitizeFingerprints 控制）。
// 显式传 realm 使 effort 降级按域取桶：CN 探测信息不得作用到 global 请求（C-2）。
// conversationID 为网关解析出的会话标识（用于 prompt_cache_key 注入的会话段；
// body 里自带 conversation_id 时以 body 为准）。uid8 来自账号 UID，是跨账号硬隔离段。
func (c *Client) prepareBody(body []byte, realm, uid, conversationID string) []byte {
	efforts, defs := c.effortsSnapshot(realm), c.defaultEffortsSnapshot(realm)
	if realmKey(realm) == "global" {
		// global 域降级源 = 远端探测桶（权威）∪ 产品静态兜底表（全局 21 名内档位如
		// deepseek-v4.1-flash ['high']）。当前探测桶为空时也按静态表降级，不全程透传
		// （issue #84：往 WorkBuddy 上游发 low/max 非法，须降级到 high）。
		efforts, defs = globalEffortMap(efforts, defs)
	}
	body = PrepareBodyOptWithEffortsAndDefault(body, c.SanitizeFingerprints, efforts, defs)
	// prompt_cache_key 注入（P0 费用优化，费用降 ~17×）：按账号隔离的稳定缓存键，
	// 让同一客户端对同一账号的连续请求命中上游前缀缓存。
	body = InjectPromptCacheKey(body, uid, conversationID)
	return body
}

// effortsSnapshot 返回指定 realm 的 effort 能力缓存副本；该域无探测 → nil（透传不降级）。
func (c *Client) effortsSnapshot(realm string) map[string][]string {
	c.effortsMu.RLock()
	defer c.effortsMu.RUnlock()
	bucket, ok := c.efforts[realmKey(realm)]
	if !ok || len(bucket) == 0 {
		return nil
	}
	cp := make(map[string][]string, len(bucket))
	for k, v := range bucket {
		cp[k] = v
	}
	return cp
}

// defaultEffortsSnapshot 返回指定 realm 的模型 defaultEffort 缓存副本；
// 该域无探测或无声明默认档 → nil（thinking.go 回退硬编码 high）。
func (c *Client) defaultEffortsSnapshot(realm string) map[string]string {
	c.effortsMu.RLock()
	defer c.effortsMu.RUnlock()
	bucket, ok := c.defaultEfforts[realmKey(realm)]
	if !ok || len(bucket) == 0 {
		return nil
	}
	cp := make(map[string]string, len(bucket))
	for k, v := range bucket {
		cp[k] = v
	}
	return cp
}

// realmKey 归一化 efforts 缓存键：cn/global。空 realm 视为 cn（老调用/无前缀模型名）。
func realmKey(realm string) string {
	if realm == "" {
		return "cn"
	}
	return realm
}

// storeEfforts 按 realm 写入 effort 能力缓存桶（efforts + defaultEfforts），并发安全。
// 供 CN FetchModels 与 global 探测共用：拉取到的模型档位落桶后，出站请求体 normalizeReasoningEffort
// 才能按域降级。efforts 与 defs 均空时删除该 realm 桶（等价「该域无可降级档位」）。
// 调用方负责在「无新数据」时跳过写（CN 侧空桶不清既有桶，见 FetchModels 尾部）。
func (c *Client) storeEfforts(realm string, efforts map[string][]string, defs map[string]string) {
	c.effortsMu.Lock()
	defer c.effortsMu.Unlock()
	if c.efforts == nil {
		c.efforts = make(map[string]map[string][]string)
	}
	if c.defaultEfforts == nil {
		c.defaultEfforts = make(map[string]map[string]string)
	}
	k := realmKey(realm)
	if len(efforts) == 0 && len(defs) == 0 {
		delete(c.efforts, k)
		delete(c.defaultEfforts, k)
		return
	}
	c.efforts[k] = efforts
	c.defaultEfforts[k] = defs
}

// GlobalEffortSnapshot 导出 global 域 effort 能力缓存（探测下发 ∪ 静态兜底合并后的桶），
// 供 /v1/models 输出 reasoning_supported_efforts / reasoning_default_effort。
// 返回副本；桶未填充（无 global 账号或从未探测）→ nil（调用方回落静态兜底表）。
func (c *Client) GlobalEffortSnapshot() (efforts map[string][]string, defaults map[string]string) {
	return c.effortsSnapshot("global"), c.defaultEffortsSnapshot("global")
}

func (c *Client) billingBase(a *auth.Auth) string {
	if c.globalOn(a) {
		return c.globalBillingBase()
	}
	return c.BillingBaseCN
}

// billing 域端点路径（billingBase + path）。balance/checkin 与 report（report.go）同域，
// 统一走 billingJSON 发请求。
const (
	billingMeterPath   = "/billing/meter/get-user-resource"    // global 首选（R9：国际版无 /v2 前缀）
	dailyCheckinPath   = "/billing/meter/daily-checkin"        // global fallback（旧路径，官方 5.12.5 实际走 /v2）
	billingMeterPathV2 = "/v2/billing/meter/get-user-resource" // CN 现状 / global fallback
	dailyCheckinPathV2 = "/v2/billing/meter/daily-checkin"     // global 首选（官方桌面端实际路径）
)

// billingMeterPaths 按 realm 返回 billing/meter 域路径候选序列：
// global → [无 /v2, 有 /v2]（404 时 fallback）；cn → [有 /v2]（现状逐字，零回归）。
// 仅作用于 get-user-resource / daily-checkin（/billing/meter/* 族）；report /v2/report 不参与，
// 其他 billing 端点（growth 等）路径不含 /billing/meter 前缀，走原常量不受影响。
func (c *Client) billingMeterPaths(a *auth.Auth) []string {
	if c.globalOn(a) {
		return []string{billingMeterPath, billingMeterPathV2}
	}
	return []string{billingMeterPathV2}
}

// checkinMeterPaths 同上，针对 daily-checkin。
// 官方 WorkBuddyAI 5.12.5 桌面端实际签到路径是 /v2/billing/meter/daily-checkin；
// 旧的 /billing/meter/daily-checkin 仅作 404 fallback（12-24/25 实测它直接回 11140）。
func (c *Client) checkinMeterPaths(a *auth.Auth) []string {
	if c.globalOn(a) {
		return []string{dailyCheckinPathV2, dailyCheckinPath}
	}
	return []string{dailyCheckinPathV2}
}

// doJSON 发请求并解信封；HTTP 非 2xx 或业务 code != 0 时返回带 body 片段的 *Error。
// body 读失败（连接中断/空闲掐流/截断）返回普通错误（非 *Error）——半截 body 不进
// Classify，不参与账号惩罚（传输层故障不该喂熔断误罚号）。
func (c *Client) doJSON(req *http.Request) (json.RawMessage, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(raw))
		return nil, &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse failed: %w (body: %s)", err, truncate(string(raw), 120))
	}
	if env.Code != 0 {
		kind := Classify(resp.StatusCode, env.Msg)
		if kind == ErrNone {
			kind = ErrClient
		}
		return nil, &Error{Kind: kind, Status: resp.StatusCode, Msg: fmt.Sprintf("code=%d msg=%s", env.Code, truncate(env.Msg, 160))}
	}
	return env.Data, nil
}

// refreshIOTimeout 单次 refresh 网络调用的总时长上限。
// 远小于 HTTP.Client.Timeout(120s)：refresh 持锁窗口内做网络 I/O，超时越短，
// 单账号 hang 对该账号相关操作的阻塞越短（issue:持锁 120s I/O → 池级停滞）。
const refreshIOTimeout = 30 * time.Second

// refreshTokenExpiresInMax refresh 响应 expiresIn 的量级上限（10 年，纯防御值：
// 实测 R-D 响应恒 5184000=60d）。超限视为上游脏数据，不写 ExpiresAt（保留旧值），
// 防止 NeedsRefresh 永假导致 token 永不刷新反而真过期失效。
const refreshTokenExpiresInMax = 10 * 365 * 24 * time.Hour

// RefreshToken 刷新 access token；成功时更新 a 的字段（缺省值保留旧值），
// 调用方负责 SaveAtomic。
//
// 并发安全模型（两段式，缩小持锁窗口）：
//   - 锁内仅做「读 refreshToken 快照」与「校验未变后写回新 token」两小段内存操作；
//   - 网络 I/O（doJSON）在**锁外**执行，带 30s ctx 超时——避免上游 hang 时长时间
//     独占 a.mu，阻塞同账号的 SaveAtomic / 其他刷新（issue:持锁 120s I/O）。
//   - 写回前重新校验快照一致性：若锁外期间另一 goroutine 已完成刷新（refreshToken
//     已变），本次结果直接采用（新 token 已生效），不再重复写回。
func (c *Client) RefreshToken(a *auth.Auth) error {
	// 全局关闭刷新（config upstream.refresh_disabled）：直接返回，不发起上游请求。
	// 调用方（keepalive/checkin/请求前检查）把该错误当作「本次不刷新」处理即可——
	// 令牌仍有效时照常使用，过期后由 autosync 从外部来源同步新令牌。
	if c.RefreshDisabled {
		return ErrRefreshDisabled
	}
	// Qoder 的 token 刷新端点与 workbuddy 完全不同（openapi + refresh_token body），
	// 且 refresh token 是一次性的：成功必须 SaveAtomic 落盘（由调用方做）。
	if a != nil && a.Producer() == ProducerQoder {
		return c.qoderRefreshToken(a)
	}
	// 第 1 段（锁内）：读快照。
	a.Lock()
	rtSnapshot := a.RefreshToken
	atBefore := a.AccessToken
	a.Unlock()
	if strings.TrimSpace(rtSnapshot) == "" {
		return fmt.Errorf("no refreshToken")
	}

	url := c.chatBase(a) + "/v2/plugin/auth/token/refresh"
	ctx, cancel := context.WithTimeout(context.Background(), refreshIOTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	// RefreshHeaders 读取 a 的字段（domain/uid 等）注入请求头——需在锁内取快照值，
	// 用一个显式逐字段拷贝的临时 auth 构造头（不拷贝 sync.Mutex，避免 vet copies-lock）。
	a.Lock()
	hdrSnapshot := auth.Auth{
		AccessToken:  a.AccessToken,
		RefreshToken: rtSnapshot,
		ExpiresAt:    a.ExpiresAt,
		Domain:       a.Domain,
		UID:          a.UID,
		EnterpriseID: a.EnterpriseID,
		Nickname:     a.Nickname,
		DeviceToken:  a.DeviceToken,
	}
	a.Unlock()
	c.RefreshHeaders(req, &hdrSnapshot)

	// 网络 I/O（锁外，30s 上限）。
	data, err := c.doJSON(req)
	if err != nil {
		return err
	}
	var tok struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if err := json.Unmarshal(data, &tok); err != nil || tok.AccessToken == "" {
		return fmt.Errorf("refresh_failed: no accessToken in response — re-login required")
	}

	// 第 2 段（锁内）：校验快照一致后写回。
	a.Lock()
	defer a.Unlock()
	// 写回守卫是 AND 语义：锁外期间另一刷新已完成 → 两 token 必同时变化（实测 R-D：
	// refresh 响应 accessToken/refreshToken 总是一起 rotate，写回也同时写两个），AND
	// 即「并发刷新已完成」判据；AND 与 OR 在真实形态下等价。唯 OR 会额外放弃的
	// 「只有单 token 变化」（如手工只改 auth 文件一个字段）不构成放弃条件——本次
	// 结果覆盖手工编辑。
	if a.AccessToken != atBefore && a.RefreshToken != rtSnapshot {
		// 锁外期间另一 goroutine 已完成刷新：新 token 已生效，本次结果不必再写
		// （实测 R-E：服务端无 rotation 撤销，并发双刷新拿到的两个新 token 都有效，
		// 后写覆盖先写二者等价可用；提前返回避免无意义覆盖与 ExpiresAt 抖动）。
		return nil
	}
	a.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		a.RefreshToken = tok.RefreshToken
	}
	if tok.Domain != "" {
		a.Domain = tok.Domain
	}
	// preserveExpiry：响应缺 expiresIn 时保留旧过期时间，避免刷新风暴。
	// 实测 R-D 响应恒带 expiresIn=5184000（60d）——缺省分支仅为防御，保留旧值
	// 避免过期判定漂移。同理，超过 10 年的 expiresIn 按脏值处理保留旧值：
	// 实测 JWT exp-iat 与 expiresIn 严格自洽（R-F），超量级值只会是上游脏数据，
	// 照写会把 ExpiresAt 推到荒谬未来 → NeedsRefresh 永假 → token 永不刷新
	// 反而真过期失效。
	if tok.ExpiresIn > 0 && time.Duration(tok.ExpiresIn)*time.Second < refreshTokenExpiresInMax {
		a.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	return nil
}

// 路径常量：CN 与 global 共用的 chat 出站路径（/v2 单路径）。
const chatCompletionsPath = "/v2/chat/completions"

// ChatStream 发 chat 请求并返回原始 SSE body 流（调用方负责 Close）。
// DeptestOnly: 全库仅 upstream 包测试引用；生产全走 ChatStreamContext
// （handler 传 r.Context()）。迁 export_test.go 不可行——测试需要真实
// HTTP 回放走完整 chatPaths/monitorBody 链路，与生产共用同一实现。
// 等价于 ChatStreamContext(context.Background(), ...)：不带调用方取消语义。
// 新调用方应优先用 ChatStreamContext 传入请求 ctx（客户端断连即中断在途调用、释放租约）。
//
// global chat 自 #119 实测后固定走 /v2（/console 挂腾讯云 WAF body 内容规则，
// 反引号 printf/whoami 等命令执行特征确定性 403；/v2 同 base 不挂该规则，实测等价端点）。
// 已知取舍：若上游未来关闭 /v2，global chat 将整体不可用——届时应重新启用 /console
// 路径（含 WAF 特征中和，见 issue #119 / pr162-review.md）。本注释即"坏了再说"的锚点。
// cn：/v2/chat/completions 现状不变。
func (c *Client) ChatStream(a *auth.Auth, body []byte, clientIP string, meta ChatMeta) (rc io.ReadCloser, status int, respBody []byte, err error) {
	return c.ChatStreamContext(context.Background(), a, body, clientIP, meta)
}

// ChatStreamContext 同 ChatStream，但从 ctx 派生请求 context：调用方（handler）传入
// r.Context() 后，客户端断连/请求取消会立即中断在途上游调用、释放连接与账号在途名额，
// 不再空转到 IdleTimeout。ctx 为 nil 时回落 Background。
//
// 错误路径（≥400 且非 fallback 状态码）除 (status, respBody) 外还返回**已分类的**
// *Error（Kind 信封 + Retry-After 头解析，WAF 403 修复 P0-1/P1-2）：客户端错误
// 分类在此一次完成，handler 不再对 body 二次 Classify（消除「上游分类一次、
// 网关再分类一次」的双路径漂移面），Retry-After 也随信封流动。respBody 仍原样
// 返回（错误透传语义 5755fe3：message 透传上游原文）。判定为 ErrNone 的响应
// （理论上不存在，防御）err 为 nil，handler 按 respBody 自行兜底。
func (c *Client) ChatStreamContext(ctx context.Context, a *auth.Auth, body []byte, clientIP string, meta ChatMeta) (rc io.ReadCloser, status int, respBody []byte, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// ensureConsoleSystem 在 prepareBody 后统一套用全局脚本：首条消息非 system 时前置
	// 兜底 system（防 console 域上游 code 11-128；#119 后 global 出站固定 /v2，
	// 该兜底保留——上游对 /v2 是否需要 system 无实测反证，删了无回滚路径）。
	// zcode（智谱）生产者走独立通道：base/路径/头组/分类全换，请求体几乎原样透传
	// （唯一改写是 stream 强制 true，见 zcodeForceStream：网关统一走上游流式通道）。
	// 提前分流避免下面的 workbuddy 专有加工（指纹中和、prompt_cache_key 注入、
	// effort 降级）污染智谱请求——那些变换是 workbuddy 上游的特定需要。
	if c.zcodeOn(a) {
		if c.zcodeStartOn(a, body) {
			// Start Plan 的 401/1113/3012 是账号维度证据；返回给 handler 让它按
			// 现有策略冷却/禁用该号并轮转。空流已在 zcodeStartChatStreamContext
			// 内预读并转成 502，这里不再做无效的「静态通道回落」。
			return c.zcodeStartChatStreamContext(ctx, a, body, meta)
		}
		return c.zcodeChatStreamContext(ctx, a, body, meta)
	}
	// opencode（Zen / Go）生产者同走独立通道：base/路径/头组/分类全换，请求体几乎
	// 原样透传（唯一改写是 stream 强制 true，见 opencodeForceStream）。免费层由
	// 「stream=true + 补 bash/read 占位工具」两条闸门放行（见 opencodeInjectFreeTools
	// 与 opencode.go 文件头 2026-09-30 更正）。
	if c.opencodeOn(a) {
		return c.opencodeChatStreamContext(ctx, a, body, meta)
	}
	// kilo 生产者同走独立通道：base/路径/头组/分类全换，请求体几乎原样透传
	// （唯一改写是 stream 强制 true，见 kiloForceStream）。Kilo 是匿名免费通道，
	// 无需补工具、无需 session 头（见 kilo.go 文件头实测）。
	if c.kiloOn(a) {
		return c.kiloChatStreamContext(ctx, a, body, meta)
	}
	// qoder（Qoder CN）生产者同走独立通道：COSY 签名头 + 自定义 body 编码 +
	// SSE envelope 解包，与上面几家完全不同（见 qoder.go 文件头实测）。
	if c.qoderOn(a) {
		return c.qoderChatStreamContext(ctx, a, body, meta)
	}
	prepared := c.prepareBody(body, a.Realm(), a.UID, meta.ConversationID)
	if c.globalOn(a) {
		prepared = ensureConsoleSystem(prepared)
	}
	// reqCtx 的 cancel 在每个出口显式调用（Do 失败 / ≥400 / 成功分支移交 monitorBody），
	// 循环本身各分支必 return——无循环尾兜底代码（此前外层 var cancel 从未赋值 + 尾部
	// 不可达 cancel() 是潜伏 nil-panic，已删；chatPaths 恒非空由构造保证）。
	for _, path := range c.chatPaths(a) {
		url := c.chatBase(a) + path
		// 从调用方 ctx 派生：保留取消传播（父 ctx 取消 → 本 ctx 取消），
		// 同时 monitorBody.Close 仍能独立 cancel 本分支（空闲掐流）。
		reqCtx, cancel := context.WithCancel(ctx)
		// 传输层抖动原地重试（策略见 transport.go 的 transportRetries 注释）：
		// 连接建立/写请求阶段的失败与账号无关，换号治不了，只会把号池打穿。
		// remote 记录本次实际连到的地址，只用于错误日志定位（fake-ip 还是公网 IP）。
		var resp *http.Response
		var err error
		var remote string
		for attempt := 0; ; attempt++ {
			req, rerr := http.NewRequest(http.MethodPost, url, bytes.NewReader(prepared))
			if rerr != nil {
				cancel()
				return nil, 0, nil, rerr
			}
			c.ChatHeaders(req, a, clientIP, meta)
			remote = ""
			trace := &httptrace.ClientTrace{
				ConnectDone: func(_, addr string, cerr error) {
					if cerr == nil {
						remote = addr
					}
				},
				GotConn: func(info httptrace.GotConnInfo) {
					if info.Conn != nil {
						remote = info.Conn.RemoteAddr().String()
					}
				},
			}
			req = req.WithContext(httptrace.WithClientTrace(reqCtx, trace))
			resp, err = c.chatHTTP().Do(req)
			if err == nil {
				break
			}
			// 传输层失败 → 清空共享连接池的空闲连接（连接层加固第 5 件）：
			// 失败连接可能仍留在空闲池里，下一个请求会继续捡到它（kongjianguan
			// 实测：仅靠 IdleConnTimeout 等过期不够，主动清池才断根）。
			roundTripCloseIdle(c.chatHTTP().Transport)
			if attempt >= transportRetries || reqCtx.Err() != nil {
				cancel()
				log.Printf("ERR: [upstream] chat_stream acct=%s: transport error（已重试 %d 次，末次目标=%s）: %v",
					logfmt.Label(a.UID, a.Nickname), attempt, dialTargetLabel(remote), err)
				return nil, 0, nil, err
			}
			delay := transportRetryDelay(attempt)
			log.Printf("WARN: [upstream] chat_stream acct=%s: 传输层抖动（目标=%s）: %v；%v 后原地重试 %d/%d",
				logfmt.Label(a.UID, a.Nickname), dialTargetLabel(remote), err, delay, attempt+1, transportRetries)
			if !sleepCtx(reqCtx, delay) {
				cancel()
				log.Printf("ERR: [upstream] chat_stream acct=%s: 传输层重试被取消（客户端断开）: %v",
					logfmt.Label(a.UID, a.Nickname), err)
				return nil, 0, nil, err
			}
		}
		if resp.StatusCode >= 400 {
			raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			cancel()
			// body 读失败（掐流/截断）→ 传输层错误：半截 raw 不交回调用方进 Classify，
			// 否则 handler 侧 applyErrorPolicy 会按误判分类罚号。
			if rerr != nil {
				log.Printf("ERR: [upstream] chat_stream acct=%s: read body: %v", logfmt.Label(a.UID, a.Nickname), rerr)
				return nil, 0, nil, fmt.Errorf("read body: %w", rerr)
			}
			kind := Classify(resp.StatusCode, string(raw))
			log.Printf("WARN: [upstream] chat_stream acct=%s: upstream %d %s body=%s",
				logfmt.Label(a.UID, a.Nickname), resp.StatusCode, kind, truncate(string(raw), 200))
			// ≥400 直接返回（#119 后 global 单路径 /v2，chat 层无 fallback 链；billing 层的
			// 404 fallback 独立存在，语义不受影响）。
			// 分类一次、随 Kind 信封返回（含 Retry-After 头解析，P1-2）：
			// ErrNone 是防御分支（≥400 不应产生 None），返回原文让 handler 兜底。
			if kind == ErrNone {
				return nil, resp.StatusCode, raw, nil
			}
			ue := &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
			if d, ok := ParseRetryAfter(resp.Header); ok {
				ue.RetryAfter = d
			}
			return nil, resp.StatusCode, raw, ue
		}
		// 成功分支：cancel 所有权交给 monitorBody（其 Close 会 cancel）；
		// IdleTimeout<=0 时 monitorBody 原样返回底流、无人调 cancel——可接受：
		// 取消传播由 http.Transport 在 body Close / 父 ctx 取消时处理，连接正常清理。
		return monitorBody(resp.Body, c.IdleTimeout, cancel), resp.StatusCode, nil, nil
	}
	panic("unreachable: chatPaths is never empty") // for range 空集时编译器仍要求兜底 return；chatPaths 恒非空（构造保证），永不触达
}

// chatPaths 返回按 realm 的 chat 路径候选序列：
// global → [/v2]（#119 固定单路径，见 ChatStreamContext 头注释）；cn → [/v2]（单元素，现状）。
func (c *Client) chatPaths(a *auth.Auth) []string {
	return []string{chatCompletionsPath}
}

// ModelInfo 动态模型信息（含 maxInputTokens/maxOutputTokens + 上游模型对象全字段）。
// CN /console 与 global /v2 的模型对象同构（2026-09-15 global 真实账号 /v2 探测
// 实证，字段集与任务书 hy3 样本一致），故共用此结构；上游省略的字段保持零值，
// /v1/models 侧按「空值省略」透出（不编造）。
type ModelInfo struct {
	ID             string
	Name           string
	ContextWindow  int64    // = maxInputTokens
	MaxTokens      int64    // = maxOutputTokens
	Efforts        []string // reasoning.supportedEfforts（空=未知/固定档）
	DefaultEffort  string   // reasoning.defaultEffort（空=未声明，thinking.go 回退硬编码）
	SupportsImages bool     // 顶层 supportsImages（多模态能力，透出到 /v1/models）

	// 以下为模型目录全字段补齐（任务书 models-full-fields）：
	Description       string   // descriptionZh 中文描述
	Credits           string   // credits 积分倍率原文（如 "x0.05"），仅展示不参与选号
	Tags              []string // tags 模型标签（含 badge:限时免费 等）
	Vendor            string   // vendor 厂商标识
	IsDefault         bool     // isDefault 是否默认模型
	SupportsReasoning bool     // supportsReasoning 是否支持推理
	SupportsToolCall  bool     // supportsToolCall 是否支持工具调用
	OnlyReasoning     bool     // onlyReasoning 是否纯推理模型
	MaxAllowedSize    int64    // maxAllowedSize 最大允许上下文（与 maxInputTokens 口径并列，上游各自下发）
	ReasoningEffort   string   // reasoning.effort 推理模式（与 supportedEfforts 数组不同源）
	ReasoningSummary  string   // reasoning.summary 推理摘要模式（如 "auto"）

	// Free 该模型在这条上游通道上是否**不消耗积分**。判定口径按生产者分支，见
	// upstream.CreditRateIsZero 与各 Fetch*Models 的写入点：
	//   - workbuddy / global / zcode：按 credits 倍率原文（"x0.00" → 免费）
	//   - opencode：Zen 免费层命名规律（见 isOpenCodeFreeTierModel）
	//   - kilo：目录本身就只留免费层，恒 true
	// 用途是选号分层（免费模型不必按余额加权，见 pool.pickWith 的 freeModel 分支），
	// 与"展示用 credits 原文"解耦——credits 只负责显示，Free 只负责策略。
	Free bool

	// DevBase 这条模型实际出站的上游 base URL。models.dev 的能力/limit 必须按
	// 该 base 的 host + 具体模型名精确匹配，不能只按裸 model id 跨渠道合并——
	// 同名模型在免费层、付费层、聚合网关上的上下文上限可以完全不同。空 = 该
	// 来源没有可对齐的 models.dev 记录（例如 workbuddy）。
	DevBase string
}

// dynModelEntry 上游模型目录（CN /console 与 global /v2 同构）的单条模型解析形态，
// FetchModels 与 global_models.go 的探测共用。iconUrl/descriptionEn/生成参数等
// 按「不透出」原则不解析（任务书 §不透出字段）。
type dynModelEntry struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"descriptionZh"`
	Credits         string   `json:"credits"`
	Tags            []string `json:"tags"`
	Vendor          string   `json:"vendor"`
	IsDefault       bool     `json:"isDefault"`
	MaxInputTokens  int64    `json:"maxInputTokens"`
	MaxOutputTokens int64    `json:"maxOutputTokens"`
	MaxAllowedSize  int64    `json:"maxAllowedSize"`
	Disabled        bool     `json:"disabled"`
	SupportsImages  bool     `json:"supportsImages"`
	SupportsReason  bool     `json:"supportsReasoning"`
	SupportsTool    bool     `json:"supportsToolCall"`
	OnlyReasoning   bool     `json:"onlyReasoning"`
	Reasoning       struct {
		Effort           string   `json:"effort"`
		Summary          string   `json:"summary"`
		DefaultEffort    string   `json:"defaultEffort"`
		SupportedEfforts []string `json:"supportedEfforts"`
	} `json:"reasoning"`
}

// modelInfo 按解析条目构造 ModelInfo（dynEntry→ModelInfo 映射的单一事实来源，
// CN FetchModels 与 global 探测共用，杜绝两域映射漂移）。
func (m dynModelEntry) modelInfo() ModelInfo {
	return ModelInfo{
		// 具体渠道由调用方（FetchModels / globalModelsOnce）填：同一模型在 CN、
		// global、第三方镜像上的上下文/能力可能不同，不能只靠裸 model id 判断。
		ID:                m.ID,
		Name:              m.Name,
		ContextWindow:     m.MaxInputTokens,
		MaxTokens:         m.MaxOutputTokens,
		Efforts:           m.Reasoning.SupportedEfforts,
		DefaultEffort:     m.Reasoning.DefaultEffort,
		SupportsImages:    m.SupportsImages,
		Description:       m.Description,
		Credits:           m.Credits,
		Tags:              m.Tags,
		Vendor:            m.Vendor,
		IsDefault:         m.IsDefault,
		SupportsReasoning: m.SupportsReason,
		SupportsToolCall:  m.SupportsTool,
		OnlyReasoning:     m.OnlyReasoning,
		MaxAllowedSize:    m.MaxAllowedSize,
		ReasoningEffort:   m.Reasoning.Effort,
		ReasoningSummary:  m.Reasoning.Summary,
		Free:              CreditRateIsZero(m.Credits),
	}
}

// 模型目录端点路径常量（按 realm 切）：
// CN 现状 /console/enterprises/personal/models 逐字保留（零回归）；
// global 走 /v2/enterprises/personal/models（PR #20 实测 /console 500、/v2 200 含
// credits 倍率的完整模型表）。modelsPath 按 globalOn 分发。
// v3ConfigPath 是 CN/global 双域通用的 /v3/config 模型目录端点（v3 系客户端权威
// 目录；UA 门禁：仅三段式 CLI UA 可过，CommonHeaders 即满足，见
// .claude/reports/global-models-missing.md）：v3 为主、企业端点补缺（任务书
// v3-config-merge）。
const (
	cnModelsPath     = "/console/enterprises/personal/models"
	globalModelsPath = "/v2/enterprises/personal/models"
	v3ConfigPath     = "/v3/config"
)

// modelsPath 按 realm 返回动态模型目录端点路径（不含 base）。
// CN → /console/enterprises/personal/models（现状，零回归）；
// global → /v2/enterprises/personal/models（国际版实测可用路径，见 global_models.go
// probe 家族）：governed by globalOn（config global.enabled + 账号 realm 双闸）。
func (c *Client) modelsPath(a *auth.Auth) string {
	if c.globalOn(a) {
		return globalModelsPath
	}
	return cnModelsPath
}

// nonChatModel 判定是否非对话模型（应从模型列表过滤掉）。
// 来源：harness buddy.ts:547-555。三类规则：
//   - id 前缀 nes-/completion-/codewise-：嵌入/补全/代码专用模型，选了报 code=11102。
//   - maxOutputTokens ≤ 256：tiny 输出非对话模型。
//   - tags 含 text-to-image：图片生成模型，非本网关用途。
func nonChatModel(id string, maxOutputTokens int64, tags []string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, p := range [...]string{"nes-", "completion-", "codewise-"} {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	if maxOutputTokens > 0 && maxOutputTokens <= 256 {
		return true
	}
	for _, t := range tags {
		if t == "text-to-image" {
			return true
		}
	}
	return false
}

// FetchModels 调上游动态模型接口（CN 侧；global 账号按 modelsPath 走 /v2，v3 补充
// 见 global_models.go FetchGlobalModels 家族，本方法职责不变）。
// 字段名与上游实际返回对齐：maxInputTokens（非 contextWindow）、maxOutputTokens（非 maxTokens）。
//
// v3-config-merge：动态目录 = /v3/config（主）+ 企业端点（/console 或 global /v2，
// 补缺）的并集，两路**并发**探测（任务书 v3-config-merge 需求 3/4）。两域口径各自
// 保留：CN 按 agents[cli].models 过滤（零回归）；合并去重 key = 模型 id，v3 条目优先
// （credits 等字段以 v3 为准），企业端点只补 v3 缺失的模型。/v3 失败（400/网络错/解析
// 失败）不拖累企业端点结果——降级为仅企业端点，warn 日志；反之亦然（两路独立容错）。
func (c *Client) FetchModels(a *auth.Auth) ([]ModelInfo, error) {
	type probeResult struct {
		infos []ModelInfo
		err   error
	}
	enterpriseCh := make(chan probeResult, 1)
	v3Ch := make(chan probeResult, 1)
	go func() {
		infos, err := c.fetchEnterpriseModels(a)
		enterpriseCh <- probeResult{infos, err}
	}()
	go func() {
		infos, err := c.fetchV3Models(a)
		v3Ch <- probeResult{infos, err}
	}()
	enterprise := <-enterpriseCh
	v3 := <-v3Ch
	if enterprise.err != nil && v3.err != nil {
		return nil, enterprise.err // 两路全失败：返回企业端点错误（既有调用方语义零漂移）
	}
	if v3.err != nil {
		// /v3 失败降级：不拖累企业端点结果（任务书实现要点：降级仅企业端点 + warn）。
		log.Printf("WARN: [upstream] fetch models: v3/config probe failed (degraded to enterprise endpoint): %v", v3.err)
	}
	if enterprise.err != nil {
		log.Printf("WARN: [upstream] fetch models: enterprise endpoint failed (v3/config only): %v", enterprise.err)
	}
	out := mergeModelInfos(v3.infos, enterprise.infos)
	if len(out) == 0 {
		return nil, fmt.Errorf("models api returned empty list")
	}
	// 给 CN/global 目录条目补“实际出站渠道”。模型对象里的 maxInputTokens 等
	// 仍最权威；这里只是让 models.dev / model.json 的查找按渠道隔离，避免同名
	// 模型在 CN、global、镜像之间互相串值（尤其是免费层/付费层不同）。
	devBase := c.chatBase(a)
	for i := range out {
		if out[i].DevBase == "" {
			out[i].DevBase = devBase
		}
	}
	// 刷新 effort 能力缓存（供请求体降级；无 supportedEfforts 的模型不入 efforts 桶）。
	// 空桶时跳过写：避免「某探测无档位数据」清掉既有桶（例：cn 桶已有档位，再次探测返回全无等级 → 不应清空）。
	cache := make(map[string][]string, len(out))
	defCache := make(map[string]string, len(out))
	for _, mi := range out {
		if len(mi.Efforts) > 0 {
			cache[mi.ID] = mi.Efforts
		}
		if mi.DefaultEffort != "" {
			defCache[mi.ID] = mi.DefaultEffort
		}
	}
	if len(cache) == 0 && len(defCache) == 0 {
		return out, nil
	}
	// 按探测账号的 realm 写入对应桶：CN 探测只进 cn 桶，global 同模型名不被污染（C-2）。
	c.storeEfforts(a.Realm(), cache, defCache)
	return out, nil
}

// mergeModelInfos 合并两路模型目录：primary 为主（同 id 以 primary 条目为准——
// credits 等字段以主端点为权威），secondary 只补 primary 缺失的 id。
// 去重 key = 模型 id；输出顺序 = primary 原序在前、secondary 补充项（secondary 原序）
// 在后——稳定输出，不依赖 map 迭代序（任务书实现要点：排序保持稳定）。
func mergeModelInfos(primary, secondary []ModelInfo) []ModelInfo {
	if len(secondary) == 0 {
		return primary
	}
	seen := make(map[string]bool, len(primary)+len(secondary))
	out := make([]ModelInfo, 0, len(primary)+len(secondary))
	for _, mi := range primary {
		if mi.ID == "" || seen[mi.ID] {
			continue
		}
		seen[mi.ID] = true
		out = append(out, mi)
	}
	for _, mi := range secondary {
		if mi.ID == "" || seen[mi.ID] {
			continue
		}
		seen[mi.ID] = true
		out = append(out, mi)
	}
	return out
}

// fetchEnterpriseModels 单路探测企业模型端点（CN → /console/enterprises/personal/models；
// global → /v2/enterprises/personal/models，按 modelsPath 分发）。解析口径：对象形态
// agents[cli].models 过滤 + nonChatModel 剔除 + disabled 剔除（既有 FetchModels 逐字保留，
// v3-config-merge 重构抽出的单路函数）。
func (c *Client) fetchEnterpriseModels(a *auth.Auth) ([]ModelInfo, error) {
	url := c.chatBase(a) + c.modelsPath(a)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	c.CommonHeaders(req, a) // 复用共享请求头（Origin/Referer/UA/Accept/Content-Type）
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		// 读失败 → 传输层错误（handler 侧该路径不 NoteError，见发现 6 的正确行为）。
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("models api status %d: %s", resp.StatusCode, truncate(string(raw), 120))
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			Models []dynModelEntry `json:"models"`
			Agents []struct {
				Name   string   `json:"name"`
				Models []string `json:"models"`
			} `json:"agents"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("models parse: %w", err)
	}
	if env.Code != 0 {
		return nil, fmt.Errorf("models api code=%d", env.Code)
	}
	var cliIDs []string
	for _, ag := range env.Data.Agents {
		if ag.Name == "cli" {
			cliIDs = ag.Models
			break
		}
	}
	if len(cliIDs) == 0 {
		return nil, fmt.Errorf("no cli agent models found")
	}
	// dynMap 收集模型字段；nonChatModel 过滤在写入 dynMap 前执行，
	// 确保非对话条目（nes-/completion-/codewise- 前缀、maxOutputTokens≤256、
	// tags 含 text-to-image）根本不进返回列表（来源：harness buddy.ts:547-555）。
	dynMap := make(map[string]dynModelEntry, len(env.Data.Models))
	for _, m := range env.Data.Models {
		if nonChatModel(m.ID, m.MaxOutputTokens, m.Tags) {
			continue
		}
		dynMap[m.ID] = m
	}
	out := make([]ModelInfo, 0, len(cliIDs))
	for _, id := range cliIDs {
		m, ok := dynMap[id]
		if !ok || m.Disabled {
			continue
		}
		out = append(out, m.modelInfo())
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("models api returned empty list")
	}
	return out, nil
}

// fetchV3Models 单路探测 /v3/config（CN/global 双域通用，按 chatBase 切 base）。
// 解析口径与 parseGlobalModelNames 对象形态一致（data.models[].id 优先、disabled 剔除、
// 全字段落 ModelInfo）；v3 独有的 contextWindow/agent modelTags 额外字段自然忽略。
// CN 侧不按 agents[cli] 过滤（与 global 探测口径一致：v3 面取全量 models）——
// 实测 CN v3 全量 44~45 个（mergeModelInfos 按 id 去重后），其中 cli 面只有 16 个，
// 是 v3 全量的**子集**（「只在 cli 面、不在 v3」的 id 实测 0 个）。合并对外发布的
// 就是这个全量口径：默认全放，管理页可勾选收窄（output.json 的 models 白名单）。
func (c *Client) fetchV3Models(a *auth.Auth) ([]ModelInfo, error) {
	url := c.chatBase(a) + v3ConfigPath
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// CommonHeaders 三段式 CLI UA 实测可通过 /v3/config 的 UA 门禁
	// （Bearer + web UA → 400 code 12403，见 global-models-missing.md）。
	c.CommonHeaders(req, a)
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("v3 config status %d: %s", resp.StatusCode, truncate(string(raw), 120))
	}
	names, infos, _, _, err := parseGlobalModelNames(raw, c.chatBase(a))
	if err != nil {
		return nil, fmt.Errorf("v3 config parse: %w", err)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("v3 config empty list")
	}
	// v3 面全量 models 不经 agents[cli] 过滤，nes-/completion-/codewise- 嵨补全/图片
	// 生成等非对话条目（企业端点的 nonChatModel 口径）同样要挡在目录外——
	// 这里按同一 nonChatModel 规则过滤（selected ID 会选模型报 code=11102）。
	out := make([]ModelInfo, 0, len(infos))
	for _, mi := range infos {
		if nonChatModel(mi.ID, mi.MaxTokens, mi.Tags) {
			continue
		}
		out = append(out, mi)
	}
	return out, nil
}

// billingMeterJSON 按 realm 候选路径发 billing/meter 域请求，ErrNotFound 时换下一候选路径
// （global：/billing/meter/* → /v2/billing/meter/*；cn：单路径 /v2/billing/meter/* 现状）。
func (c *Client) billingMeterJSON(a *auth.Auth, paths []string, method string, body any) (json.RawMessage, error) {
	return c.billingMeterJSONWithHeaders(a, paths, method, body, c.BillingHeaders)
}

func (c *Client) billingMeterJSONWithHeaders(a *auth.Auth, paths []string, method string, body any, headers func(*http.Request, *auth.Auth)) (json.RawMessage, error) {
	var lastErr error
	for i, p := range paths {
		data, err := c.billingJSONWithHeaders(a, method, p, body, headers)
		if err != nil {
			lastErr = err
			var ue *Error
			if i < len(paths)-1 && errors.As(err, &ue) && ue.Kind == ErrNotFound {
				continue // /billing/meter/* 404 → 换 /v2/billing/meter/*
			}
			return nil, err
		}
		return data, nil
	}
	return nil, lastErr
}

// UserResource 查询账号当前可花费积分余额（所有套餐 CycleCapacity 聚合，负值钳 0）。
func (c *Client) UserResource(a *auth.Auth) (remain int64, err error) {
	remain, _, err = c.UserResourceDetailed(a, 0, 0)
	return remain, err
}

// CreditBuckets 按到期紧迫度拆分的积分余额（供 pool 优先消耗快过期积分）。
// 背景（issue:积分过期）：套餐/奖励积分按 CycleEndTime 分批过期，总量口径的
// remain 会让"明天就作废"的积分与"30 天后才过期"的积分被无差别选号，
// 导致快过期积分没优先用掉、白白作废。拆桶后选号可优先消耗 Expiring。
type CreditBuckets struct {
	// Urgent 在 urgent 窗口内（<= now+urgent）即将过期的可用积分，是 Expiring 的子集。
	// 两级判定第一级：优先烧 Urgent，Urgent 空了再烧 Expiring 的其余部分。
	Urgent int64
	// Expiring 在 soon 窗口内（<= now+soon）即将过期的可用积分（含 Urgent）。
	Expiring int64
	// Stable 其余有效积分（到期时间更远或无到期时间）。
	Stable int64
}

// Total 返回两桶合计可用积分（= UserResource 的 remain 口径）。
func (b CreditBuckets) Total() int64 { return b.Expiring + b.Stable }

// packageEndLayout 上游 CycleEndTime / 请求体过滤串的时间格式（墙钟）。
const packageEndLayout = "2006-01-02 15:04:05"

// UserResourceDetailed 同 UserResource，但按到期时间把余额拆成 CreditBuckets。
// soon>0 时把到期时间 <= now+soon 的套餐余额计入 Expiring；其中 <= now+urgent 的
// 子集再计入 Urgent（两级判定：先烧紧急、再烧临近）。soon<=0 时全部归 Stable。
// 到期时间判据是 CycleEndTime（R-A/R-B 实测：CN/global 两域字段全集均无 PackageEndTime，
// 旧判据恒 miss 致 Expiring 恒 0；CycleEndTime 是上游真实下发的到期时刻——
// global Bonus Pack 14 天赠送积分的到期时间即此字段）。解析失败/缺失的套餐保守
// 归入 Stable（不误标为快过期而插队）。
// 单套餐取数统一调 packageRemainUsed（与 ResourceSummary/cmd/credit 同一事实来源，
// 含 remain 钳 [0,size] 与 used 修正；A/B 口径在 remain 维度实测一致，此改动消除
// 双份逻辑漂移——旧中间 switch 只钳负值，上游脏数据 CycleRemain>Size 时会高估）。
func (c *Client) UserResourceDetailed(a *auth.Auth, soon, urgent time.Duration) (remain int64, buckets CreditBuckets, err error) {
	now := time.Now()
	resp, err := c.getUserResourceBody(a)
	if err != nil {
		return 0, CreditBuckets{}, err
	}
	for _, acct := range resp.Response.Data.Accounts {
		r, _, _ := packageRemainUsed(respAccount{
			CapacityRemain:      acct.CapacityRemain,
			CapacityUsed:        acct.CapacityUsed,
			CapacitySize:        acct.CapacitySize,
			CycleCapacityRemain: acct.CycleCapacityRemain,
			CycleCapacityUsed:   acct.CycleCapacityUsed,
			CycleCapacitySize:   acct.CycleCapacitySize,
		})
		if r < 0 {
			r = 0
		}
		remain += r
		// 分桶：仅 soon>0 且能解析出有效到期时间、且确实在窗口内 → Expiring。
		if soon > 0 && r > 0 && acct.CycleEndTime != "" {
			// 上游时间为 UTC+8 墙钟（与 softRateResetLoc 同口径，官网展示时区）。
			if end, perr := time.ParseInLocation(packageEndLayout, acct.CycleEndTime, softRateResetLoc); perr == nil {
				if !end.After(now.Add(soon)) {
					buckets.Expiring += r
					if urgent > 0 && !end.After(now.Add(urgent)) {
						buckets.Urgent += r
					}
					continue
				}
			}
		}
		buckets.Stable += r
	}
	return remain, buckets, nil
}

// userResourceResp get-user-resource 响应结构（UserResourceDetailed 与 ResourceSummary
// 共享；含分桶所需 CycleEndTime 与聚合所需 TotalDosage，缺省字段按零值处理）。
type userResourceResp struct {
	Response struct {
		Data struct {
			TotalDosage int64 `json:"TotalDosage"`
			Accounts    []struct {
				PackageName         string `json:"PackageName"`
				CycleEndTime        string `json:"CycleEndTime"` // "2006-01-02 15:04:05"，缺省/空 = 无到期
				CapacitySize        int64  `json:"CapacitySize"`
				CapacityRemain      int64  `json:"CapacityRemain"`
				CapacityUsed        int64  `json:"CapacityUsed"`
				CycleCapacitySize   int64  `json:"CycleCapacitySize"`
				CycleCapacityRemain int64  `json:"CycleCapacityRemain"`
				CycleCapacityUsed   int64  `json:"CycleCapacityUsed"`
			} `json:"Accounts"`
		} `json:"Data"`
	} `json:"Response"`
}

// getUserResourceBody 发 get-user-resource 请求并解析响应（两消费方共享：请求体构造
// 与解析逻辑原本 100% 重复）。realm 感知继承 billingMeterPaths：global 账号打
// workbuddy.ai /billing/meter/*（404 fallback /v2），CN 账号维持
// /v2/billing/meter/get-user-resource（现状逐字，零回归）。
func (c *Client) getUserResourceBody(a *auth.Auth) (*userResourceResp, error) {
	now := time.Now()
	body := map[string]any{
		"PageNumber":               1,
		"PageSize":                 100,
		"ProductCode":              "p_tcaca",
		"Status":                   []int{0, 3},
		"PackageEndTimeRangeBegin": now.Format(packageEndLayout),
		"PackageEndTimeRangeEnd":   now.Add(365 * 101 * 24 * time.Hour).Format(packageEndLayout),
	}
	data, err := c.billingMeterJSON(a, c.billingMeterPaths(a), http.MethodPost, body)
	if err != nil {
		return nil, err
	}
	var resp userResourceResp
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("resource parse: %w", err)
	}
	return &resp, nil
}

// ResourceSummary 查询账号积分套餐的完整聚合口径（remain=剩余可花积分、used=已用、
// size=总量、packs=套餐数），供运维工具（cmd/credit）按 realm 展示真实余额。
// 与 UserResource 的差异：UserResource 只取 remain；本方法额外聚合 used/size/packs，
// 且 TotalDosage 作 size 下限（与 cmd/credit 历史口径一致，见其 packageRemainUsed）。
//
// realm 感知继承 getUserResourceBody（billingMeterPaths）。
func (c *Client) ResourceSummary(a *auth.Auth) (remain, used, size int64, packs int, err error) {
	resp, err := c.getUserResourceBody(a)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	for _, acct := range resp.Response.Data.Accounts {
		r, u, s := packageRemainUsed(respAccount{
			CapacityRemain:      acct.CapacityRemain,
			CapacityUsed:        acct.CapacityUsed,
			CapacitySize:        acct.CapacitySize,
			CycleCapacityRemain: acct.CycleCapacityRemain,
			CycleCapacityUsed:   acct.CycleCapacityUsed,
			CycleCapacitySize:   acct.CycleCapacitySize,
		})
		remain += r
		used += u
		size += s
	}
	packs = len(resp.Response.Data.Accounts)
	// TotalDosage 作 size 下限（历史口径：已消耗的不该比总剂量小）。
	if size > 0 {
		if derived := size - remain; derived > used {
			used = derived
		}
	}
	if dosage := resp.Response.Data.TotalDosage; dosage > size {
		size = dosage
		if derived := size - remain; derived > used {
			used = derived
		}
	}
	return remain, used, size, packs, nil
}

// UserResourceFull 一次 get-user-resource 请求给出余额全貌：remain/used/size/packs
// 与「快过期子集」expiring（soon 窗口内到期的可花部分）及其子集 urgent（urgent 窗口内）。
//
// 为什么需要它：ResourceSummary 与 UserResourceDetailed 各自会打同一个接口（两套解析
// 口径历史不同）。运维面板既想要总量又想标出快过期部分，走两次等于把上游调用量翻倍。
// 本方法把两套聚合口径合并进一次请求，数值与两个旧方法逐字一致（remain 的负值钳零
// 沿用 UserResourceDetailed 口径）。soon<=0 = 不算快过期桶（expiring 恒 0）。
func (c *Client) UserResourceFull(a *auth.Auth, soon, urgent time.Duration) (remain, used, size int64, packs int, expiring, urgentOut int64, err error) {
	resp, err := c.getUserResourceBody(a)
	if err != nil {
		return 0, 0, 0, 0, 0, 0, err
	}
	now := time.Now()
	for _, acct := range resp.Response.Data.Accounts {
		r, u, sz := packageRemainUsed(respAccount{
			CapacityRemain:      acct.CapacityRemain,
			CapacityUsed:        acct.CapacityUsed,
			CapacitySize:        acct.CapacitySize,
			CycleCapacityRemain: acct.CycleCapacityRemain,
			CycleCapacityUsed:   acct.CycleCapacityUsed,
			CycleCapacitySize:   acct.CycleCapacitySize,
		})
		if r < 0 {
			r = 0
		}
		remain += r
		used += u
		size += sz
		// 分桶：仅 soon>0、余额仍可花、且能解析出窗口内的到期时间 → 计入快过期。
		if soon > 0 && r > 0 && acct.CycleEndTime != "" {
			// 上游时间为 UTC+8 墙钟（同 softRateResetLoc，官网展示时区）。
			if end, perr := time.ParseInLocation(packageEndLayout, acct.CycleEndTime, softRateResetLoc); perr == nil {
				if !end.After(now.Add(soon)) {
					expiring += r
					if urgent > 0 && !end.After(now.Add(urgent)) {
						urgentOut += r
					}
				}
			}
		}
	}
	packs = len(resp.Response.Data.Accounts)
	// TotalDosage / 已消耗作下限（与 ResourceSummary 同口径）。
	if size > 0 {
		if derived := size - remain; derived > used {
			used = derived
		}
	}
	if dosage := resp.Response.Data.TotalDosage; dosage > size {
		size = dosage
		if derived := size - remain; derived > used {
			used = derived
		}
	}
	return remain, used, size, packs, expiring, urgentOut, nil
}

// respAccount 供 packageRemainUsed 解析的套餐字段（与 cmd/credit resourcePackage 同构）。
type respAccount struct {
	CapacityRemain      int64
	CapacityUsed        int64
	CapacitySize        int64
	CycleCapacityRemain int64
	CycleCapacityUsed   int64
	CycleCapacitySize   int64
}

// packageRemainUsed 聚合单套餐的 remain/used/size（历史口径见 cmd/credit/billing.go，
// 迁移至此作为单一事实来源）。Cycle 期套餐优先：用 CycleCapacity 三字段，
// used 取 CycleUsed 与 size-remain 的较大者；否则回退 Capacity 三字段。
func packageRemainUsed(a respAccount) (remain, used, size int64) {
	if a.CycleCapacitySize > 0 {
		remain = a.CycleCapacityRemain
		size = a.CycleCapacitySize
		if remain < 0 {
			remain = 0
		}
		if remain > size {
			remain = size
		}
		used = size - remain
		if a.CycleCapacityUsed > used {
			used = a.CycleCapacityUsed
			if size >= used {
				remain = size - used
			}
		}
		return remain, used, size
	}
	remain = a.CapacityRemain
	used = a.CapacityUsed
	size = a.CapacitySize
	if used == 0 && size > remain {
		used = size - remain
	}
	return remain, used, size
}

// DailyCheckin 执行每日签到。已签到（业务 code 非 0）也返回错误，调用方按 msg 区分。
func (c *Client) DailyCheckin(a *auth.Auth) error {
	_, err := c.billingMeterJSONWithHeaders(a, c.checkinMeterPaths(a), http.MethodPost, map[string]any{}, c.CheckinHeaders)
	return err
}

// IsAlreadyCheckin 报告 err 是否表示"今天已签到"（上游幂等拒绝重复签到）。
// 只认带分类的 *Error（业务 code 或 HTTP 错误）：网络层/解析层错误不得当作幂等成功，
// 否则停机补签遇到抖动会误记为 already，账号当天实际未签到却被判定正常。
func IsAlreadyCheckin(err error) bool {
	var ue *Error
	if !errors.As(err, &ue) {
		return false
	}
	return alreadyCheckinRule.hit(ue.Msg, strings.ToLower(ue.Msg))
}

func truncate(s string, n int) string {
	return logfmt.Truncate(s, n)
}
