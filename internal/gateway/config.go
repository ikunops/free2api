// config.go 加载 JSON 配置 + 环境变量覆盖。
package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"free2api/internal/config"
	"free2api/internal/prompt"
)

// Config 顶层配置。
type Config struct {
	Listen    string `json:"listen"`     // ":7863"
	APIKey    string `json:"api_key"`    // 空 = 不鉴权
	AuthDir   string `json:"auth_dir"`   // ./auths
	StateFile string `json:"state_file"` // ./data/state.json

	Server struct{} `json:"server"` // 已退役段：max_body_mb 移除后无字段；旧配置该段下任意键因 JSON 未知字段而自然忽略

	Cooldown struct {
		// hard_credit / err_threshold / err_cooldown 三个历史键已退役：
		// 硬冷却固定为次日 04:00（CooldownUntilTomorrow4AM），连续错误语义并入熔断器。
		// 旧 config 中的这些键因 JSON 未知字段而自然忽略，不报错。
		SoftRate string `json:"soft_rate"` // "600s"，软限流冷却基数
		// SoftRateMax 软冷却指数退避的封顶，默认 "2h"。
		// 空值回落默认，非法值报错（处理风格同 soft_rate）。
		SoftRateMax string `json:"soft_rate_max"` // "2h"
	} `json:"cooldown"`

	Schedule config.Schedule `json:"schedule"`

	// Admin 运维管理端点开关（issue #138/#118）。默认**关闭**：管理能力默认不暴露，
	// 避免「开了网关就等于开了账号管理面」。开启后
	// /admin/accounts/{uid}/{disable,enable,revive} 可用；鉴权与 /status 同源
	// （withAuth + 同一个 api_key，不另立管理密钥）。
	Admin struct {
		Enabled bool `json:"enabled"` // 默认 false
	} `json:"admin"`

	// Source 「获取源」相关路径覆盖（都可留空走默认；Windows 用户目录外挂盘时用得上）。
	Source struct {
		// WBLedgerPath WorkBuddy Switch 账本路径；空 = ~/.wb-switch/accounts.json。
		WBLedgerPath string `json:"wb_ledger_path"`
		// OwnershipFile F2A 与 wbsplus 共享的账号级单写者控制面；空 = 与账本同目录 ownership.json。
		OwnershipFile string `json:"ownership_file"`
		// WBLedgerStaleAfter 账本超过多久没更新就视为 wb-switch 已不再使用，网关自动
		// 接管 WorkBuddy 账号的刷新（不需要用户手动删 ~/.wb-switch 或改 refresh_disabled）。
		// 格式同 time.ParseDuration（默认 "168h" = 7 天；"0" 关闭陈旧接管）。
		WBLedgerStaleAfter string `json:"wb_ledger_stale_after"`
		// ZCodeDir zcode-switch 账号目录；空 = ~/.zcode-switch/accounts。
		ZCodeDir string `json:"zcode_dir"`
		// ZCodeAppDir ZCode 应用登录态目录；空 = ~/.zcode/v2。
		// 只在「号池文件 + 账本都没有读额度凭据」时被读，是第三层兜底。
		ZCodeAppDir string `json:"zcode_app_dir"`
		// OpenCodeAuthPath OpenCode CLI/TUI 的 auth.json；空 = ~/.local/share/opencode/auth.json。
		OpenCodeAuthPath string `json:"opencode_auth_path"`
		// OpenCodeKeysPath OpenCode Zen 多 key 文件（一行一把，# 注释）；
		// 空 = <auth_dir 的上级>/data/opencode-keys.txt（如 demo/data/opencode-keys.txt）。
		OpenCodeKeysPath string `json:"opencode_keys_path"`
		// WbDeskAuthDir WorkBuddy 桌面端登录态目录（CodeBuddyExtension/.../auth）；
		// 空 = 按平台取缺省（Windows 用 %LOCALAPPDATA%）。该目录里是 CN 与国际版
		// 客户端写下的 .info 快照，5.6.2 起字段级加密、由网关自行解密。
		WbDeskAuthDir string `json:"wb_desktop_auth_dir"`
	} `json:"source"`

	// Codex 一键接入：config.toml 路径覆盖；空 = $CODEX_HOME/config.toml 或 ~/.codex/config.toml。
	// 只有 /admin/codex* 用它（Codex 没有「自定义供应商」入口，只能代它改文件）。
	CodexConfigPath string `json:"codex_config_path"`

	// ZCode 一键接入：provider_config.json 路径覆盖；空 = $ZCODE_HOME/v2/provider_config.json
	// 或 ~/.zcode/v2/provider_config.json。只有 /admin/zcode* 用它。
	ZCodeConfigPath string `json:"zcode_config_path"`

	Global struct {
		// Enabled global realm 路由开关。缺省 true：Realm() 正常把 realm=global/
		// domain=workbuddy.ai 的账号判为 global 并路由 global base/路径。
		// 显式 "enabled": false 关闭（逃生门，纯 CN 锁定：即便 auth 写了 realm=global
		// 也不路由，auth.Realm() 双保险的第一道闸）。纯 CN 部署行为不变：CN 账号
		// 恒判 cn，global base 只在 realm=global 的账号上被使用。
		Enabled bool `json:"enabled"`
		// ChatBase / BillingBase 国际版上游 base 覆盖；空 = 回落内置默认
		// https://www.workbuddy.ai（D5，internal/upstream.defaultGlobalBase）。
		ChatBase    string `json:"chat_base"`
		BillingBase string `json:"billing_base"`
	} `json:"global"`

	Upstream struct {
		// TimeoutSeconds 短 RPC（refresh/checkin/balance/FetchModels）总时长上限，默认 120。
		TimeoutSeconds int `json:"timeout_seconds"`
		// HeaderTimeoutSeconds 聊天 SSE 首字节前（响应头）上限；<=0 回落 TimeoutSeconds。
		HeaderTimeoutSeconds int `json:"header_timeout_seconds"`
		// IdleTimeoutSeconds 聊天 SSE 流中空闲上限（活跃吐数据续命不掐）；<=0 回落默认 300。
		IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
		// UserAgent 出站 User-Agent 显式覆盖（非空时全路径生效，优先于默认三段式）。
		// 全部出站请求生效：chat/refresh/checkin/balance/report/travel/FetchModels。
		// issue #42 深挖：官网「使用端」列基于出站请求 UA 的服务端归因，官方 WorkBuddy
		// 桌面 UA 为 `WorkBuddy/<version>`。默认值已对齐官方（A 段变更），用户仍可配完全
		// 自定义值改写。
		UserAgent string `json:"user_agent"`
		// ClientVersion WorkBuddy 客户端版本段（出站 UA 的 `WorkBuddy/<ver>` 与白名单
		// 头组 X-IDE-Version 的取值）。空 = 内置默认（对齐官方 5.5.4 分发包）；
		// 显式配置（如升级后的桌面包版本）则随配置走。
		ClientVersion string `json:"client_version"`
		// CliVersion 出站 UA 中 `CLI/<ver>` 段的版本。空 = 内置默认（对齐官方内置 CLI
		// 2.137.1）；显式配置则随配置走。
		CliVersion string `json:"cli_version"`

		// DeviceToken 设备风控 Token（X-Device-Token 头）全局兜底。
		// 容器内无桌面端 Turing SDK，这是把外部生成的 token 注入的入口；空 = 不注入。
		// 每号覆盖优先级：auths 文件 device_token > 本全局值 > DeviceTokenFile（文件兜底）。
		DeviceToken string `json:"device_token"`
		// DeviceTokenFile 宿主落盘的 device token 文件路径（可选，空 = 不读文件）。
		// 读取频率限 5 分钟一次缓存，>4KB 或读失败则忽略（优雅降级不注入）。
		DeviceTokenFile string `json:"device_token_file"`
		// DeviceTokenCmd 动态取 device token 的命令（可选，stdout 输出 token，缓存 5 分钟）。
		// 本机有官方 WorkBuddyAI（Turing SDK）时配 helper 脚本即可自动续期，免手工落盘。
		DeviceTokenCmd string `json:"device_token_cmd"`
		// ClientName 用量归属头 X-Product/X-IDE-Name/X-IDE-Type 的取值。
		// 空（缺省）= "WorkBuddy"：伪造官方桌面端指纹（X-IDE-* 四头 + X-Agent-Purpose，
		// 上游用量归因不再出现 client/agentPurpose 为空的网关特征）。
		// 显式配 "SaaS" 还原旧行为（仅 X-Product="SaaS"，不设 X-IDE-*）。
		ClientName string `json:"client_name"`
		// PassthroughIP 是否透传客户端 IP（X-Forwarded-For/X-Real-IP 首段）给上游。
		// 缺省 false（反代安全边界：不把内网/代理 IP 暴露给上游）；true 才透传。
		PassthroughIP bool `json:"passthrough_ip"`
		// RealIPDial 出站 DNS 策略（issue: 开 VPN/TUN 时上游 TLS 握手 EOF）：
		//   - auto（缺省）只对 workbuddy.ai 家族用 DoH 真实 IP 直拨，其余上游走系统解析；
		//   - always 全部上游都 DoH 解析 + 真实 IP 直拨——TUN/fake-ip 环境下出站不再
		//     依赖 mihomo 的假地址重映射，适合「一开 VPN 就不稳」的现场；
		//   - off 关闭直拨，全部交回系统解析（DoH 本身被 VPN 拦时用）。
		// 非法值归一为 auto（不报错：这是排查用的逃生门，不该挡住启动）。
		RealIPDial string `json:"real_ip_dial"`
		// RefreshDisabled 关闭本实例的 token 主动刷新（默认 false）。
		// 与外部账号管理器（如 wb-switch）共用同一登录会话时必须置 true：
		// 两边各持一把一次性 refresh_token，都刷新会互相作废，反复几次后
		// 上游判定会话异常并整体吊销（实测 2026-12-09 三个号同秒 12153 revoked）。
		// 置 true 后本实例只通过 autosync 消费外部同步来的令牌，不主动 refresh。
		RefreshDisabled bool `json:"refresh_disabled"`
	} `json:"upstream"`

	Features struct {
		// SanitizeBlacklistFingerprints 出站请求体黑名单指纹脱敏（默认 true；false 完全还原）。
		SanitizeBlacklistFingerprints bool `json:"sanitize_blacklist_fingerprints"`
		// ModelCatalogRefresh 模型目录周期刷新间隔（如 "30m"）：启动预热一次后按此周期
		// 重打各来源目录，自动同步上游模型上下架。空 = 回落默认 30m；"0" = 关闭周期刷新
		// （仍保留启动预热）。
		ModelCatalogRefresh string `json:"model_catalog_refresh"`
	} `json:"features"`

	Prompt struct {
		// Mode passthrough（默认）= 透传客户端原始 system（降级重试仍会切到 Degraded）；
		// custom = 网关用自有系统提示词替换客户端 system/developer（显式配置仍可覆盖回替换）；
		// append = 两者并用：开头连续 system/developer 块后插网关 system，既有消息逐字不动（issue #129）。
		Mode string `json:"mode"` // "custom" / "append" / "passthrough"
		// File 提示词文件路径；空 = 内置默认 defaultprompt.md；
		// 路径非空但不可读 → 启动报错（fail fast，避免静默回落到内置默认）。
		File string `json:"file"`
	} `json:"prompt"`

	// PromptText 解析后的系统提示词文本（custom/append 模式使用）。
	PromptText string `json:"-"`

	Upstash struct {
		URL   string `json:"url"`   // 空 = 纯内存模式；支持完整 rediss:// URL 或 https://xxx.upstash.io host
		Token string `json:"token"` // url 非完整连接串时用于组装 rediss://default:<token>@<host>:6379
	} `json:"upstash"`

	Pool struct {
		MaxInFlight        int    `json:"max_in_flight"`        // 单账号最大在途请求数，0 = 不限
		MaxInFlightGlobal  int    `json:"max_in_flight_global"` // global 域单账号在途上限（WAF 403 风控分档），0 = 回落 max_in_flight
		BreakerThreshold   int    `json:"breaker_threshold"`    // 连续失败次数触发熔断，默认 3
		BreakerCooldown    string `json:"breaker_cooldown"`     // 基础熔断时长，默认 "30m"
		BreakerCooldownMax string `json:"breaker_cooldown_max"` // 指数退避封顶，默认 "6h"
		// 连败降权（issue #114「累计错误率高/连续失败 N 次的账号移出候选池一段时间」）：
		// ErrClient/传输层这类「不罚号」失败连续计数，达阈临时出池。与冷却/熔断
		// 并存取更长者不叠加。默认 5 次 / 10m。
		DegradeThreshold   int     `json:"degrade_threshold"`    // 连败次数触发降权，默认 5
		DegradeCooldown    string  `json:"degrade_cooldown"`     // 降权时长（固定，非指数退避），默认 "10m"
		DegradeCooldownMax string  `json:"degrade_cooldown_max"` // 降权时长的上限钳制，默认 "2h"（仅当 cooldown 超该值才钳制）
		IdleWeightPerHour  float64 `json:"idle_weight_per_hour"` // 闲置补偿：每小时未用 +0.5 权重
		IdleWeightMax      float64 `json:"idle_weight_max"`      // 闲置补偿封顶，默认 5.0
		// ExpiringSoon 临近过期窗口（如 "336h"=14天）：签到查余额时，到期时间在此窗口内
		// 的积分被标记为"临近过期"，选号时优先消耗（issue:积分过期）。空/0 = 禁用分桶。
		ExpiringSoon string `json:"expiring_soon"`
		// ExpiringUrgent 紧急过期窗口（如 "168h"=7天）：是 ExpiringSoon 的子集，两级判定
		// 的第一级——先烧紧急档，紧急档空了再烧临近档（见 pool.pick 的两级硬分层）。
		// 空值回落默认 168h；0/负 = 关闭紧急级（退回单级）；大于 soon 时钳到 soon。
		ExpiringUrgent string `json:"expiring_urgent"`
		// CostExploreInterval costTier 条件探索窗口（issue #136 方案 a′）：tier 0
		// 垄断层存在且 tier 1 有成员时，距上次探索 ≥ 窗口则本次 pick 生效层切
		// tier 1-only（探索=搭车改道，零新增上游请求；成功即毕业，失败走既有
		// 错误策略）。默认 "30m"（≤48 次/天/模型）；"0" 关停（完全回到现状行为）；
		// 空值回落默认。
		CostExploreInterval string `json:"cost_explore_interval"`
		// SlotWait 池里有健康号但被在途上限占满时的排队等待时长（默认 "30s"）。
		// "0" = 不排队、立即 503（旧行为）。单账号池 + 并发突发靠它把成片失败变成排队。
		SlotWait string `json:"slot_wait"`
	} `json:"pool"`

	SessionSticky struct {
		Enabled    bool   `json:"enabled"`     // 默认 true
		TTL        string `json:"ttl"`         // 会话绑定 TTL，默认 "30m"
		GCInterval string `json:"gc_interval"` // 会话 GC 周期，默认 "5m"
	} `json:"session_sticky"`

	// 解析后
	SoftRateDur         time.Duration `json:"-"`
	SoftRateMaxDur      time.Duration `json:"-"`
	BreakerCooldownDur  time.Duration `json:"-"`
	BreakerCooldownMaxD time.Duration `json:"-"`
	DegradeCooldownDur  time.Duration `json:"-"`
	DegradeCooldownMaxD time.Duration `json:"-"`
	SessionTTL          time.Duration `json:"-"`
	SessionGCInterval   time.Duration `json:"-"`
	ExpiringSoonDur     time.Duration `json:"-"`
	// ExpiringUrgentDur 解析后的紧急窗口（0 = 关闭紧急级；恒 <= ExpiringSoonDur）。
	ExpiringUrgentDur time.Duration `json:"-"`
	// CostExploreIntervalDur 解析后的 costTier 探索窗口（issue #136）；0 = 关停。
	CostExploreIntervalDur time.Duration `json:"-"`
	// SlotWaitDur 解析后的排队等待时长（pool.slot_wait，默认 30s；0 = 不排队）。
	SlotWaitDur time.Duration `json:"-"`
	// ModelCatalogRefreshDur 解析后的目录周期刷新间隔（features.model_catalog_refresh，
	// 默认 30m；0 = 关闭周期刷新）。
	ModelCatalogRefreshDur time.Duration `json:"-"`
	// WBLedgerStaleAfterDur source.wb_ledger_stale_after 解析结果（默认 168h；0=关闭）。
	WBLedgerStaleAfterDur time.Duration `json:"-"`
}

// Default 默认配置。
func Default() *Config {
	c := &Config{
		Listen:    ":7863",
		APIKey:    "",
		AuthDir:   "./auths",
		StateFile: "./data/state.json",
	}
	c.Cooldown.SoftRate = "600s"
	c.Cooldown.SoftRateMax = "2h"
	// 排程段默认值由 internal/config 集中维护（cmd/server 与 cmd/activity 共用，
	// 消除 issue #49 的默认值漂移）。
	c.Schedule = config.DefaultSchedule()
	c.Upstream.TimeoutSeconds = 120
	// HeaderTimeoutSeconds/IdleTimeoutSeconds 默认 0（未设置态），回落见 normalize()。
	c.Upstream.HeaderTimeoutSeconds = 0
	c.Upstream.IdleTimeoutSeconds = 0
	// Global.Enabled 缺省 true（纯 CN 行为不变：CN 账号恒判 cn，global base 不被使用）；
	// ChatBase/BillingBase 缺省空（回落内置默认）。
	c.Global.Enabled = true
	// 出站指纹默认伪造官方 WorkBuddy 桌面端：UA 三段式 + X-IDE-* 头组
	// （upstream.Client 的 attributionClientName 空值也回落 WorkBuddy，双保险）；
	// 显式 client_name="SaaS" 还原旧行为。
	c.Upstream.ClientName = "WorkBuddy"
	// 出站 DNS 缺省 auto：只对 workbuddy.ai 家族做 DoH 真实 IP 直拨。
	c.Upstream.RealIPDial = "auto"
	c.Features.SanitizeBlacklistFingerprints = true
	// 目录周期刷新默认 30m：启动预热一次后每 30 分钟重打各来源目录，同步上游上下架。
	c.Features.ModelCatalogRefresh = "30m"
	c.Prompt.Mode = "passthrough" // 缺省 passthrough：默认透传客户端原始 system；显式配置 custom 仍可覆盖回替换
	c.Pool.MaxInFlight = 3
	// MaxInFlightGlobal 缺省 2：global 域 WAF 风控更紧，压低单号并发（WAF 403
	// 修复 P1-1）；0/负数 normalize 回落。显式 0 需配 -1 之外的方式关闭分档
	// ——这里约定 0 = 未设置回落默认 2（与 max_in_flight 的 0=不限语义不同，
	// 分档键的 0 没有合理语义，回退分档默认最稳）。
	c.Pool.MaxInFlightGlobal = 2
	c.Pool.BreakerThreshold = 3
	c.Pool.BreakerCooldown = "30m"
	c.Pool.BreakerCooldownMax = "6h"
	c.Pool.DegradeThreshold = 5
	c.Pool.DegradeCooldown = "10m"
	c.Pool.DegradeCooldownMax = "2h"
	c.Pool.IdleWeightPerHour = 0.5
	c.Pool.IdleWeightMax = 5.0
	c.Pool.ExpiringSoon = "336h"   // 临近窗口默认 14 天：官方活动奖励积分多在两周内过期。
	c.Pool.ExpiringUrgent = "168h" // 紧急窗口默认 7 天：14 天档里再分出一档先烧的。
	// 7 天（168h）实测偏窄——CN 版奖励包常在 10-20 天后到期，落在窗口外就
	// 不参与优先消耗，临期临头才想起来，已经来不及规划用量。14 天能提前一轮排期。
	// costTier 探索默认 30m（issue #136：垄断破除 + 搭车改道零新增请求）；"0" 关停。
	c.Pool.CostExploreInterval = "30m"
	// 在途占满时的排队等待默认 30s：单账号池高并发下的背压（0 可显式关闭）。
	c.Pool.SlotWait = "30s"
	c.SessionSticky.Enabled = true
	c.SessionSticky.TTL = "30m"
	c.SessionSticky.GCInterval = "5m"
	// wb-switch 账本陈旧阈值默认 7 天：wb-switch 的 lazy_refresh（24h）会日更账本；
	// 7 天没动说明已停用。refresh_token 有效期约 30 天，7 天后接管仍来得及刷。
	c.Source.WBLedgerStaleAfter = "168h"
	return c
}

// Load 从文件读，再用 WB2A_* env 覆盖。
func Load(path string) (*Config, error) {
	c := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		if err := json.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}
	applyEnv(c)
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

func applyEnv(c *Config) {
	if v := os.Getenv("WB2A_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("WB2A_API_KEY"); v != "" {
		c.APIKey = v
	}
	if v := os.Getenv("WB2A_AUTH_DIR"); v != "" {
		c.AuthDir = v
	}
	if v := os.Getenv("WB2A_STATE_FILE"); v != "" {
		c.StateFile = v
	}
	if v := os.Getenv("WB2A_SOFT_RATE"); v != "" {
		c.Cooldown.SoftRate = v
	}
	if v := os.Getenv("WB2A_SOFT_RATE_MAX"); v != "" {
		c.Cooldown.SoftRateMax = v
	}
	if v := os.Getenv("WB2A_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Upstream.TimeoutSeconds = n
		}
	}
	if v := os.Getenv("WB2A_HEADER_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Upstream.HeaderTimeoutSeconds = n
		}
	}
	if v := os.Getenv("WB2A_IDLE_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Upstream.IdleTimeoutSeconds = n
		}
	}
	if v := os.Getenv("WB2A_USER_AGENT"); v != "" {
		c.Upstream.UserAgent = v
	}
	if v := os.Getenv("WB2A_REAL_IP_DIAL"); v != "" {
		c.Upstream.RealIPDial = v
	}
	if v := os.Getenv("WB2A_DEVICE_TOKEN"); v != "" {
		c.Upstream.DeviceToken = v
	}
	if v := os.Getenv("WB2A_DEVICE_TOKEN_FILE"); v != "" {
		c.Upstream.DeviceTokenFile = v
	}
	if v := os.Getenv("WB2A_CLIENT_NAME"); v != "" {
		c.Upstream.ClientName = v
	}
	if v := os.Getenv("WB2A_CLIENT_VERSION"); v != "" {
		c.Upstream.ClientVersion = v
	}
	if v := os.Getenv("WB2A_CLI_VERSION"); v != "" {
		c.Upstream.CliVersion = v
	}
	if v := os.Getenv("WB2A_PASSTHROUGH_IP"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Upstream.PassthroughIP = b
		}
	}
	if v := os.Getenv("WB2A_SANITIZE_FINGERPRINTS"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Features.SanitizeBlacklistFingerprints = b
		}
	}
	if v := os.Getenv("WB2A_PROMPT_MODE"); v != "" {
		c.Prompt.Mode = v
	}
	if v := os.Getenv("WB2A_PROMPT_FILE"); v != "" {
		c.Prompt.File = v
	}
	if v := os.Getenv("WB2A_EXPIRING_SOON"); v != "" {
		c.Pool.ExpiringSoon = v
	}
	if v := os.Getenv("WB2A_EXPIRING_URGENT"); v != "" {
		c.Pool.ExpiringUrgent = v
	}
	if v := os.Getenv("WB2A_ADMIN_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Admin.Enabled = b
		}
	}
}

// listenIsLoopbackOnly 判断监听地址是否只绑回环（127.0.0.1 / localhost / ::1）。
//
// 决策：admin.enabled=true 且 api_key 为空时，原版一律拒绝启动（未鉴权的
// disable/revive 是 mutation，风险高于 /status 读泄漏）。本 fork 放开一个口子：
// **只听回环**时允许无 key——管理页默认就在本机开，"先配 key 再登录"纯属自找麻烦。
// 一旦监听地址不是纯回环（":7863" 这种全网卡形态），fail-fast 原样保留。
func listenIsLoopbackOnly(addr string) bool {
	host := strings.TrimSpace(addr)
	if host == "" {
		return false
	}
	// ":7863" / "0.0.0.0:7863" 这类无主机或通配形态 = 非纯回环。
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	switch strings.ToLower(host) {
	case "127.0.0.1", "localhost", "::1", "0:0:0:0:0:0:0:1":
		return true
	}
	return false
}

func (c *Config) normalize() error {
	var err error
	if c.SoftRateDur, err = time.ParseDuration(c.Cooldown.SoftRate); err != nil {
		return fmt.Errorf("cooldown.soft_rate: %w", err)
	}
	// 空值回落默认 2h（Default() 已置值；此兜底覆盖显式 "" 与 Default() 被绕过的场景）。
	if c.Cooldown.SoftRateMax == "" {
		c.Cooldown.SoftRateMax = "2h"
	}
	if c.SoftRateMaxDur, err = time.ParseDuration(c.Cooldown.SoftRateMax); err != nil {
		return fmt.Errorf("cooldown.soft_rate_max: %w", err)
	}
	if c.BreakerCooldownDur, err = time.ParseDuration(c.Pool.BreakerCooldown); err != nil {
		return fmt.Errorf("pool.breaker_cooldown: %w", err)
	}
	if c.BreakerCooldownMaxD, err = time.ParseDuration(c.Pool.BreakerCooldownMax); err != nil {
		return fmt.Errorf("pool.breaker_cooldown_max: %w", err)
	}
	if c.DegradeCooldownDur, err = time.ParseDuration(c.Pool.DegradeCooldown); err != nil {
		return fmt.Errorf("pool.degrade_cooldown: %w", err)
	}
	if c.DegradeCooldownMaxD, err = time.ParseDuration(c.Pool.DegradeCooldownMax); err != nil {
		return fmt.Errorf("pool.degrade_cooldown_max: %w", err)
	}
	if c.SessionTTL, err = time.ParseDuration(c.SessionSticky.TTL); err != nil {
		return fmt.Errorf("session_sticky.ttl: %w", err)
	}
	if c.SessionGCInterval, err = time.ParseDuration(c.SessionSticky.GCInterval); err != nil {
		return fmt.Errorf("session_sticky.gc_interval: %w", err)
	}
	if c.Pool.BreakerThreshold <= 0 {
		c.Pool.BreakerThreshold = 3
	}
	// 连败降权参数缺省归一（非法/未设置回落默认，与 breaker_threshold 同风格）。
	if c.Pool.DegradeThreshold <= 0 {
		c.Pool.DegradeThreshold = 5
	}
	if c.Pool.DegradeCooldown == "" {
		c.Pool.DegradeCooldown = "10m"
	}
	if c.Pool.DegradeCooldownMax == "" {
		c.Pool.DegradeCooldownMax = "2h"
	}
	// global 在途分档：0/负数视为未设置回落默认 2（WAF 403 修复 P1-1）。
	if c.Pool.MaxInFlightGlobal <= 0 {
		c.Pool.MaxInFlightGlobal = 2
	}
	if c.Pool.IdleWeightPerHour <= 0 {
		c.Pool.IdleWeightPerHour = 0.5
	}
	if c.Pool.IdleWeightMax <= 0 {
		c.Pool.IdleWeightMax = 5.0
	}
	// 快过期窗口：空值回落默认 336h（Default 已置；此兜底覆盖显式 ""）；显式 "0"/负值 = 禁用分桶。
	if c.Pool.ExpiringSoon == "" {
		c.Pool.ExpiringSoon = "336h"
	}
	if c.ExpiringSoonDur, err = time.ParseDuration(c.Pool.ExpiringSoon); err != nil {
		return fmt.Errorf("pool.expiring_soon: %w", err)
	}
	if c.ExpiringSoonDur < 0 {
		c.ExpiringSoonDur = 0 // 负值视为禁用，避免 upstream 判定窗口反转
	}
	// 紧急窗口（两级判定的第一级）：空值回落默认 168h；0/负 = 关闭紧急级；
	// 大于 soon 时钳到 soon（urgent 必须是 soon 的子集），soon 关闭时一并关闭。
	if c.Pool.ExpiringUrgent == "" {
		c.Pool.ExpiringUrgent = "168h"
	}
	if c.ExpiringUrgentDur, err = time.ParseDuration(c.Pool.ExpiringUrgent); err != nil {
		return fmt.Errorf("pool.expiring_urgent: %w", err)
	}
	if c.ExpiringUrgentDur < 0 {
		c.ExpiringUrgentDur = 0
	}
	if c.ExpiringUrgentDur > c.ExpiringSoonDur {
		c.ExpiringUrgentDur = c.ExpiringSoonDur
	}
	// costTier 探索窗口（issue #136）：空值回落默认 30m（Default 已置；此兜底覆盖
	// 显式 ""）；"0" 是合法值（关停，完全回到现状行为），不回落；负值钳 0 同关停
	// （"−5m" 无合理语义）。
	if c.Pool.CostExploreInterval == "" {
		c.Pool.CostExploreInterval = "30m"
	}
	if c.CostExploreIntervalDur, err = time.ParseDuration(c.Pool.CostExploreInterval); err != nil {
		return fmt.Errorf("pool.cost_explore_interval: %w", err)
	}
	if c.CostExploreIntervalDur < 0 {
		c.CostExploreIntervalDur = 0
	}
	// 在途占满排队等待（pool.slot_wait）：空值回落默认 30s；"0" 是合法值
	// （显式关闭排队，立即 503 旧行为）；负值钳 0 同关闭。
	if c.Pool.SlotWait == "" {
		c.Pool.SlotWait = "30s"
	}
	if c.SlotWaitDur, err = time.ParseDuration(c.Pool.SlotWait); err != nil {
		return fmt.Errorf("pool.slot_wait: %w", err)
	}
	if c.SlotWaitDur < 0 {
		c.SlotWaitDur = 0
	}
	// 模型目录周期刷新（features.model_catalog_refresh）：空值回落默认 30m；"0" 是
	// 合法值（关闭周期刷新，仅保留启动预热）；负值钳 0。
	if c.Features.ModelCatalogRefresh == "" {
		c.Features.ModelCatalogRefresh = "30m"
	}
	if c.ModelCatalogRefreshDur, err = time.ParseDuration(c.Features.ModelCatalogRefresh); err != nil {
		return fmt.Errorf("features.model_catalog_refresh: %w", err)
	}
	if c.ModelCatalogRefreshDur < 0 {
		c.ModelCatalogRefreshDur = 0
	}
	// wb-switch 账本陈旧阈值（source.wb_ledger_stale_after）：空值回落默认 168h；
	// "0" 是合法值（关闭陈旧接管：账本存在就永远 external）；负值钳 0 同关闭。
	if c.Source.WBLedgerStaleAfter == "" {
		c.Source.WBLedgerStaleAfter = "168h"
	}
	if c.WBLedgerStaleAfterDur, err = time.ParseDuration(c.Source.WBLedgerStaleAfter); err != nil {
		return fmt.Errorf("source.wb_ledger_stale_after: %w", err)
	}
	if c.WBLedgerStaleAfterDur < 0 {
		c.WBLedgerStaleAfterDur = 0
	}
	if c.Upstream.TimeoutSeconds <= 0 {
		c.Upstream.TimeoutSeconds = 120
	}
	// header 缺省回落 timeout（保"首字节前换号"既有语义）；idle 缺省走内置大值。
	// 任务书约定：0 一律视为"未设置"走默认，真正的"禁用"留待后续（避免歧义）。
	if c.Upstream.HeaderTimeoutSeconds <= 0 {
		c.Upstream.HeaderTimeoutSeconds = c.Upstream.TimeoutSeconds
	}
	if c.Upstream.IdleTimeoutSeconds <= 0 {
		c.Upstream.IdleTimeoutSeconds = 300
	}
	// 出站 DNS 策略归一：空/非法一律 auto（逃生门不该挡住启动；applyEnv 之后
	// 归一，env 与 config 两条入口最终语义一致）。
	switch strings.ToLower(strings.TrimSpace(c.Upstream.RealIPDial)) {
	case "always":
		c.Upstream.RealIPDial = "always"
	case "off":
		c.Upstream.RealIPDial = "off"
	default:
		c.Upstream.RealIPDial = "auto"
	}
	if !strings.HasPrefix(c.Listen, ":") && !strings.Contains(c.Listen, ":") {
		c.Listen = ":" + c.Listen
	}
	// fail-fast（设计 supplement §4.1）：admin.enabled=true 且 api_key 为空 = 未鉴权的
	// mutation 端点（disable/revive 是可用性操作，风险高于 /status 读泄漏），拒绝启动。
	// 校验放 applyEnv 之后：env 覆盖（WB2A_ADMIN_ENABLED / WB2A_API_KEY）与 config
	// 两条入口最终状态一致拦截。
	if c.Admin.Enabled && strings.TrimSpace(c.APIKey) == "" && !listenIsLoopbackOnly(c.Listen) {
		return fmt.Errorf("admin.enabled=true 但 api_key 为空：请设置 api_key 或将 admin.enabled 置 false")
	}
	// 排程段归一（空数组回落默认、ActivityReportCount 归一、小时范围校验）
	// 由 internal/config 统一实现，cmd/server 与 cmd/activity 共用同一份语义。
	if err := c.Schedule.Normalize(); err != nil {
		return err
	}
	return c.normalizePrompt()
}

// normalizePrompt 校验 prompt.mode 并按 file 加载提示词文本（custom/append 模式）。
//
// mode 非法（非 custom/append/passthrough）启动报错，避免静默回落到某一分支；
// custom/append 模式下 file 非空但不可读 → 报错（fail fast），file 空 → 用内置默认
// （两模式共用同一加载路径，PromptText 均非空）。
// passthrough 模式不加载文本（透传客户端原始 system，文本在降级时用 prompt.Degraded）。
func (c *Config) normalizePrompt() error {
	switch m := strings.ToLower(strings.TrimSpace(c.Prompt.Mode)); m {
	case "", "passthrough":
		c.Prompt.Mode = "passthrough" // 缺省 passthrough：默认透传客户端原始 system
	case "custom":
		c.Prompt.Mode = "custom"
	case "append":
		c.Prompt.Mode = "append"
	default:
		return fmt.Errorf("prompt.mode: %q 不是合法值（custom / append / passthrough）", c.Prompt.Mode)
	}
	if c.Prompt.Mode == "custom" || c.Prompt.Mode == "append" {
		text, err := prompt.Load(c.Prompt.Mode, c.Prompt.File)
		if err != nil {
			return err
		}
		c.PromptText = text
	}
	return nil
}
