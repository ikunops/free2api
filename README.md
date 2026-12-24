<p align="center">
  <img src="assets/icon.png" alt="Free2API" width="120">
</p>

<h1 align="center">Free2API</h1>

<p align="center">
  <b>把 CodeBuddy 账号变成 OpenAI 兼容 API 的多账号网关</b><br>
  OAuth 登录 · 账号池轮转 · 熔断与冷却 · 会话粘性 · 积分补充
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.22.5-00ADD8?logo=go&logoColor=white&style=flat-square">
  <img alt="API" src="https://img.shields.io/badge/API-OpenAI_Compatible-412991?style=flat-square">
  <img alt="Deploy" src="https://img.shields.io/badge/Deploy-Docker_Compose-2496ED?logo=docker&logoColor=white&style=flat-square">
  <img alt="Transport" src="https://img.shields.io/badge/Transport-SSE%20%2F%20Streaming-0DBD8B?style=flat-square">
  <a href="https://github.com/ikunops/free2api/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/ikunops/free2api?style=flat-square"></a>
</p>

---

## 下载（不想自己编译的看这里）

到 [Releases](https://github.com/ikunops/free2api/releases/latest) 下载现成二进制，**单文件、免安装**：

| 我要干什么 | 下载哪个 | 说明 |
| --- | --- | --- |
| **Windows 桌面控制台**（推荐） | `free2api-desktop-windows-amd64.exe` | 双击就出窗口，窗口里点「启动网关」，不用开浏览器 |
| Windows 网关（无界面） | `free2api-windows-amd64.exe` | 命令行 / 计划任务后台跑，管理页用浏览器开 |
| Windows ARM64 | `*-windows-arm64.exe` | 同上，换成 ARM 机器 |
| Linux / macOS | `free2api-linux-*.tar.gz` / `free2api-darwin-*.tar.gz` | 服务器 / NAS / Mac，命令行运行 |

> Windows 版直接下 `.exe`，不用解压。桌面控制台依赖系统自带的 WebView2；
> 其他平台用 `free2api` 那个二进制。两个都是同一份源码编出来的，行为一致。

**跑起来只要三步**：

1. 把下载的 exe 放到一个文件夹；
2. 把 `config.example.json` 复制成 `config.json`，至少设一个 `api_key`（空 = 不鉴权）；
3. 双击 `free2api-desktop.exe`（或运行 `free2api.exe -config config.json`）。

账号从哪来不用操心：程序会自己扫本机客户端 / switch 账本里的登录态，详见[取源](#取源账号从哪来)。

## 运行环境

| 项 | 要求 |
| --- | --- |
| 操作系统 | **Windows 10 / 11**（桌面控制台）；Linux / macOS 用命令行版 |
| 架构 | Windows 发 `amd64`（x64，Win11 绝大多数机器）与 `arm64` 两种 |
| 桌面控制台依赖 | Microsoft Edge **WebView2 Runtime**（Win11 系统自带；Win10 旧版可能需要单独装） |
| 网关主体 | 单文件、免安装，无运行时依赖 |

> 桌面程序只是一层壳，真正跑的是同目录的 `free2api.exe`。
> 不想依赖 WebView2 时，直接用命令行版 + 浏览器打开 `/management.html` 即可，功能完全一样。

## 项目简介

Free2API 是一个自托管的 **OpenAI 兼容上游网关**，将 ```CodeBuddy``` 账号包装为统一的 `/v1/chat/completions` 服务。

> **本仓库相对上游 WorkBuddy2API 的主要改动**
> - **单二进制一体化**：把「取源 + 号池 + 协议翻译 + 管理控制台」收进一个进程，
>   控制台用 `go:embed` 编进二进制，不再需要另跑面板。
> - 新增 `POST /v1/responses`（OpenAI Responses 出口），与 `/v1/chat/completions` 共用同一号池 /
>   粘性会话 / 冷却 / 成本台账；Codex CLI / Codex 桌面可直接用 `wire_api="responses"` 接入。
> - 新增 zcode（智谱 BigModel / Z.ai）号源，与 workbuddy 号并列进同一号池。
> - 内置 WorkBuddy 桌面端登录态读取：WorkBuddy 5.6.2 起把登录态做了字段级加密，本网关直接解 `$wbEncrypted` 信封，把本机客户端登录过的号一次读出来（含 accessToken / refreshToken / 到期时间 / 域），不再需要先装 wb-switch 之类的第三方账本工具。解密钥默认**现场问客户端要**（版本换了自动跟随），另有两档兜底，见《取源》。
> - 多出口：同一进程内按来源开多个端口，每个口一套协议 / 前缀 / 费率 / 模型白名单。
> - 控制台「输出 API」页可视化配置协议 / 端口 / 模型前缀 / 费率后缀 / **推理档位策略** / 发布清单。
>   推理档位策略二选一：**按上游真实档位**（各模型用上游声明的档位，缺声明落到静态表，默认）
>   或 **统一七档**（所有模型一律暴露 `minimal/low/medium/high/xhigh/max/ultra`）。两种模式下
>   出站请求都仍按上游真实能力把档位收敛到最近的合法档，不会 400。
> - 桌面端新增**悬浮窗**（设置页一键开关）：原生 Win32 + GDI 自绘的小窗，常驻桌面
>   角落显示实时请求 / Token 速度 / 区间用量。数据走网关已有的 SSE 推送线，不额外轮询。
>   默认关闭（常驻小窗会挡视线），显示项、区间、配色、置顶与鼠标穿透都可逐项配置，
>   落盘在 `data/floatwin.json`。

### 本项目做什么

- 通过 **OAuth 设备授权**（`login.sh`）获取账号凭证，在网关侧做 token 自动刷新、账号池调度与流量治理；
- 面向 **个人多账号** 场景：多账号共享、单号故障自动换号、冷却 / 熔断防止雪崩、会话粘性保证多轮上下文不跳号；
- 对客户端只暴露 OpenAI 兼容接口，现有 SDK / 前端 / 工具 **零改造接入**。

### 本项目不做什么

- **只做上游网关，不做下游协议转换** — 本项目仅负责对接上游 ```CodeBuddy``` 并暴露 OpenAI Chat 协议；Anthropic Messages、Gemini 等其他协议的适配应由下游网关负责；

### 管理面板

**本项目自带控制台，不需要另装面板**：管理页用 `go:embed` 编进二进制，
浏览器开 `http://127.0.0.1:<端口>/management.html` 即可（桌面控制台则在窗口里直接显示）。
页面里能做取源、看号池余额 / 积分 / 到期、配输出协议 / 端口 / 模型前缀 / 费率后缀 / 推理档位策略、一键接入 Codex。

也欢迎社区面板（独立维护，与网关解耦）：

- [free2api-gui](https://github.com/287775856/free2api-gui) — 账号池状态可视化面板
- [workbuddy-manager](https://github.com/ithtelab/workbuddy-manager) — 账号管理工具

> ⚠️ 合规须知：本项目是**非官方**网关，使用 ```CodeBuddy``` 账号作为上游，**仅限本人授权账号、本机 / 私有环境测试**。详细边界见[安全与合规](#安全与合规)。

📖 完整文档见 [GitHub Wiki](https://github.com/ikunops/free2api/wiki)。

## 核心能力

### 取源（账号从哪来）

网关自己就能把本机已有的登录态读出来，**不要求先装 wb-switch**。三种取源方式：

| 方式 | 说明 | 适用 |
| --- | --- | --- |
| **应用内登录态** | 直接读工具自己落盘的凭证（本机客户端登录过的号全在） | WorkBuddy 桌面端、OpenCode、Kilo、ZCode |
| **switch 账本** | 读 wb-switch / zcode-switch 聚合好的账本文件 | 装了账本工具、想整批导入 |
| **导入文件** | 粘贴 / 上传别处导出的 JSON | 从另一台机器搬号 |

三者最终都汇进同一份号池（`auths/` 目录），来源归类记在来源台账里，整体拷贝即迁移。

#### WorkBuddy 桌面端登录态（含字段级解密）

WorkBuddy **5.6.2 起**把登录态文件里的敏感字段做了字段级加密，凭证长这样：

```json
"accessToken": {"$wbEncrypted": 1, "envelope": "<base64>"}
```

通用解析器只能把它数成「加密字段、读不了」，于是「应用内登录态」这一路在 5.6.2 之后等于失效，
只能靠 wb-switch 之类的第三方工具代取。**本网关把解密实现出来了**（`internal/source/workbuddy_desktop.go`），
所以它自己能读：扫 `%LOCALAPPDATA%\CodeBuddyExtension\Data\Public\auth\` 下的
`workbuddy-desktop*.info` 快照，按 uid 去重取最新，还原 accessToken / refreshToken / 到期时间 / 域。

> 目录里是**每次登录 / 刷新写一份**的快照，所以「本机登录过的所有账号」都在，
> 不只是当前登录的那一个。

**解密用的静态钥从哪来（三档，按序尝试）**

1. **现场问客户端要（默认、最稳）** — 以 `ELECTRON_RUN_AS_NODE=1` 起客户端 exe，
   调它自己的原生绑定 `process._linkedBinding("electron_browser_workbuddy_storage").loggerGet()`。
   这是**客户端自己用的 API**，版本换了、钥换了自己跟着换，无需网关跟着改。
   客户端没装 / 起不来 / 版本改了 API 名 → 自动落到下一档。
2. **环境变量 `WORKBUDDY_AT_REST_SECRET`** — 显式指定静态钥，排障 / 非常规部署用。
3. **内置常量兜底** — 该钥是**编译期常量**，实测 CN 版与国际版两次独立安装取出的值逐字节相同
   （keyId `9127dea1b44020a7`），故同一版本的所有机器通用。

三档全失败时如实报错（哪个 keyId 对不上 / 客户端没装），**绝不猜**。

> ⚠️ **维护提示**：第 1 档不依赖任何硬编码，正常情况下永远可用；第 3 档（内置常量）是给
> 「客户端未安装 / 无法启动」场景兜底的。若上游大版本更换静态钥，第 1 档会**自动跟随**，
> 而第 3 档会失效——此时网关会在取源结论里报 keyId 不匹配，按提示用环境变量指定新钥即可，
> 无需改代码。

### 账号池治理

- **OAuth 设备授权登录** — `login.sh` 一条命令完成：取授权 URL → 浏览器登录 → token 轮询 → 凭证落盘 → 重启加载，全程无 PKCE（state 由服务端签发），重复执行即可连续添加多账号
- **按模型类型分流的加权选号** — 先按模型自身是否零积分分流（口径见《选号语义》）：
  - **免费模型**：只按 `闲置补偿` 加权（`weightOfFree`），**完全不读 credits / 快过期**——免费调用不扣积分，按余额加权只会把流量堆到高余额号上白耗它的上游限额；
  - **收费模型**：先按**快过期积分硬分层**（层内只要有一个号带快过期积分，就只在带快过期的号里挑，避免被 credits 总量项压过去作废），再在层内按 `credits 比例 ×10 + 快过期积分占比 ×expiringWeight(30) + 闲置补偿` 三项加权，按权重降序取 **Top-5 候选短名单**，最后在短名单内加权抽签（等权重候选先随机打乱防惊群、LRU 兜底覆盖全部候选），兼顾积分多、快过期积分先用掉（两级窗口 `pool.expiring_urgent` 默认 7 天 / `pool.expiring_soon` 默认 14 天，紧急档优先于临近档）、闲置久的账号；失败账号由熔断 / 冷却 / 连败降权状态机处置（不进权重公式）
- **防惊群** — 跳过 100ms 内刚被选中的账号，多账号同时待命时不打爆同一台
- **在途租约** — 单账号最大在途请求数（`pool.max_in_flight`）限制并发占用，占满的号不参与选号，避免单号过载
- **在途占满排队** — 池里有健康号但全被在途上限占满时，选号不立即失败，而是最多等 `pool.slot_wait`（默认 `"30s"`，`"0"` 关闭）等一个名额释放再放行。单账号池（如只有一个 opencode / kilo 号）在高并发突发下把「成片 503」变成「排队」，同时对上游维持 `max_in_flight` 的并发压制
- **账本择优** — 每次成功请求按 `usage.credit` 折算每千 token 单价记入 `(账号, 模型)` 账本，免费 / 便宜的账号优先；观测按 EMA 平滑、6 小时未更新即失效（陈旧价格不复活），成本随上游活动实时变化；账本随池状态落盘 `state.json`，重启不丢学费；`/status` 透出 `model_costs` 台账（模型 / 单价 / 末次观测 / 样本数）
- **成本分层条件探索** — costTier 硬过滤（免费 > 未知 > 收费）会把全池锁死在唯一的实测免费号上：其余账号永远轮不到、也就永远学不到「它其实也免费」（垄断 + 学习冻结，issue #136）。破解方式是**搭车改道**：tier 0 垄断层存在且 tier 1 有成员时，距上次探索 ≥ `pool.cost_explore_interval`（默认 30m，`"0"` 关停）就把本次选号改道给一个未知号——承接的是完整真实用户请求，**零新增上游请求**（IP 维度零增量，WAF 友好）。成功即毕业（首观测入账，免费回 tier 0 / 收费出局 tier 2，学费只付一次）；失败走既有冷却 / 熔断策略，无探测风暴。探索频率硬性限幅 ≤ 48 次 / 天 / 模型（24h ÷ 30m），与池规模和 QPS 无关；tier 1 枯竭后自动停探。探索节奏按 `(域, 模型)` 独立；`/status` 透出 `cost_explore` 台账（累计事件数 + 各 (域, 模型) 最近探索时刻），与 `model_costs` 行对照即可读出「探索 → 毕业」全链路

### 流量治理

- **分级熔断与冷却** — 429 软冷却（600s 起指数退避、封顶 `soft_rate_max`）、404 固定浅冷却、402 / 余额耗尽硬冷却至次日 04:00、连续失败熔断（`breaker_threshold` 触发后指数退避封顶 6h）
- **模型级限流独立冷却** — 6004（该模型使用量超限）只冷却触发调用的模型，切其他模型立即可用；`/status` 透出 `rate_limited_models` 台账
- **账号临时停用 / 恢复** — 运维可把某个号临时摘出选号池、观察后再放回，不必删凭证（issue #138/#118）。语义是「对话流量摘除」而非「账号冻结」：停用期间签到、token 保活、排程任务照常执行，账号仍在池里、状态照常透出。与系统自动禁用是**两个独立状态位**（`manual_disabled` / `disabled`），各自清除、都清空才回到选号池——避免运维意图被签到解冻等自动复活路径意外解除；停用状态随池状态落盘，重启保留。入口：`/admin/accounts/{uid}/{disable,enable,revive}` 端点 + `cmd/acct` CLI（默认关闭，`admin.enabled` 显式开启）
- **状态持久化** — 池状态（积分 / 冷却 / 熔断 / 计数）本地原子落盘 `state.json`，可选镜像至 Upstash Redis，重启后择优恢复

### 请求链路

- **流式 + 非流式** — 出站强制 `stream:true`；SSE 帧按 OpenAI 规范白名单重建；非流式由本地聚合为单响应
- **DeepSeek 思维链注入** — 出站请求体注入 `thinking.type=enabled` + 默认档位，`reasoning_content` 多轮回填，`reasoning_effort` 按模型档位自动降级
- **推理档位策略**（`output.json` 的 `effort_mode`，控制台「加工设置」可选） — `upstream`（默认）：各模型按上游真实档位；`fixed`：对外统一暴露七档。**只影响对外目录**（客户端能选哪些档），出站降级管线始终按上游真实 `supportedEfforts` 收敛，切到 `fixed` 也不会把不支持档位裸传上游
- **系统提示词三模式**（`prompt.mode`，缺省 `passthrough`） —
  - `passthrough`（缺省）：透传客户端原始 system，遇内容拦截自动降级中性提示词重试
  - `custom`：网关用自有提示词**替换**客户端 system/developer（从源头消除模板句误报；不参与降级）
  - `append`：**两者并用**——开头连续 system/developer 块之后插入网关自有提示词，客户端项目规范/工具约定与网关人格共存（issue #129）；降级期与拦截首遇重试时退化为 `custom` 语义（换中性提示词，原文 system 移除）
  - `prompt.file`（custom/append 生效）指向自定义提示词文件，空 = 内置默认
- **会话头族注入** — 出站携带官方客户端会话头族（`X-Conversation-Request-ID` 聚合主键 · `X-Conversation-ID` 透传 · B3 链路），轮转 / 重试 / 路径回退复用同键，后台按对话轮聚合不再碎片化（issue #35）
- **指纹脱敏** — 出站请求体黑名单指纹字段清洗（可开关），与提示词体系两层叠加

### 选号语义

选号 = 会话粘性（命中即定；**未命中由 pool.pick 分配**，见下）→ 免费/收费分流（按模型自身是否零积分）
→ 成本分层（硬过滤，仅收费侧）→ 快过期积分硬分层（仅收费侧）→ 加权随机（软均衡）。各层语义：

- **成本分层** — 账本把每个 `(账号, 模型)` 归入三档：**tier 0**（实测免费，单价 ≤ 0）、**tier 1**（无观测）、**tier 2**（实测收费）。同一次选号在**存活的最便宜档内**选：有 tier 0 就只在 tier 0 里挑，全池无免费观测才落到 tier 1，再不行才是 tier 2——即「贵号永远只作兜底」。tier 1 的号**不会被跳过**：新账号 / 新模型没跑过就没有观测，直接淘汰会把新号饿死。观测随 `usage.credit` 实时更新且 6 小时过期，所以限免窗口（如夜间免费）一结束，账号回到 tier 1 / tier 2，选号自动跟随——无需重启，日志会打 `free tier ended` 提示价格切换
- **免费模型** — 目录里该模型 `credits=x0.00`（或 opencode 免费层 / kilo 全量免费）时，本次选号走
  `freeModel` 分支：**跳过成本分层**（`costTier`），权重换成 `weightOfFree`（只有闲置补偿）。
  判定只读目录的 1h 只读快照（`handler.modelFree`），**不触发上游探测**；目录冷 / 模型不在目录 / 自定义模型一律
  **按收费处理**（保守回退，宁可走旧规则也不把收费模型误判成免费烧穿余额）。
- **快过期积分硬分层** — 收费模型分支里，只要本层存在 `creditsExpiring > 0` 的号，就**只在这些号里选**。
  旧实现把快过期只做软加成（×8），实测 A(100 积分全部快过期) 权重 8.35 仍输给 B(2889 积分、无快过期) 的 11.00，
  快过期积分永远消耗不掉、静默作废；升级为硬过滤后 A 必选，层内再靠 ×30 拉开号与号的差距（不会一个号通吃）。
- **会话粘性** — 同一对话固定走同一账号。**粘性只负责「记住并复用」绑定，选号只有 `pool.pick` 一条**：
  新建会话（未命中）时由 handler 调 `session.Lookup` 拿绑定，拿不到就交 `pool.pick` 按上述规则选，
  选中后由流末 `Bind` 落绑。此前 `ResolveForModel` 由 session 包**自行**按「空闲号哈希」分配，
  绕过了成本分层 / 快过期硬分层 / 免费模型不按余额加权（2026-09-30 修复：实测同一批请求
  收费模型 100% 落在带快过期积分的号上，且粘性命中不再需要预先分配）。
  命中后依然按下面的键复用绑定（多轮上下文不跳号、上游 prompt cache 不碎）。粘性键按此优先级取：**conversation 维度四键**（`metadata.conversation_id` / `metadata.conversationId` / `conversation_id` / `conversationId` 任一）→ **`prompt_cache_key`**（pi-ai 系客户端把会话 ID 放在这个 OpenAI 前缀缓存字段里）→ **首条 user 消息文本的 sha256 兜底**（OpenAI 兼容协议无会话 ID 字段，dsh / Codex 等客户端四键全缺，此前粘性恒不命中、逐请求换号；现由首条 user 消息派生会话级稳定键——会话内历史追加不影响该键，开新会话自然换键）。`user_id` **不是**粘性键——它会把一个用户的所有并行对话钉到同一个号上（粒度远粗于上游对话级缓存边界），发 `user_id` 的客户端回落加权轮换（**该回落同样适用于首条 user 消息兜底**：请求体带 `metadata.user_id` 或顶层 `user_id` 时不派生兜底键）。绑定 30 分钟滚动续期，空闲即过期释放
- **负载分布** — 粘性与分层都未限定时按模型类型分流（免费模型只用闲置补偿，收费模型用三因子）；
  收费模型这一支：**硬分层**优先把流量给「有快过期积分」的号（只要存在就只在其中选，`creditsExpiring > 0` 为准），
  层内再按 `credits ×10 + 快过期占比 ×30 + 闲置补偿` 加权，让积分多的多扛、快过期占比高的更先烧、闲置久的补位；防惊群跳过 100ms 内刚选中的号。权重是**概率倾斜**而非硬排序（Top-5 短名单 + 名单内抽签），不会让单一账号垄断流量

### 可观测性与运行态

控制台侧栏「运行」组里有两页专门看网关在干什么：

- **请求统计**（`GET /v1/stats`，`POST /v1/stats/reset`）：本进程启动以来按模型累计的
  请求数 / 成功率 / TTFB / 端到端延迟 / token / 缓存命中率，以及流式占比。数据源是唯一
  埋点 `chatStat.done()`，重启清零。「重置统计」只清这份观测，不影响路由。
  支持 `?range=today|7d|30d|all` 切换区间（另见下）。
- **运行态**：把 `/status` 里此前没露出的字段（粘性会话数、实时请求、并发占满、会话存储、
  熔断 / 连败计数合计、成本探索事件）+ 模型死信台账 + 定时任务开关汇到一页。

统计的实时推送（`GET /v1/stats/stream`）：`/v1/stats` 的 SSE 版本，载荷完全一致，
只是由网关在**每次请求落地时主动推一帧**，而不是让页面去轮询。

| 方法 | 路径 | 作用 |
| --- | --- | --- |
| `GET` | `/v1/stats/stream` | SSE 推送。`?range=` 同 `/v1/stats`；连上即收到一帧全量快照，之后每次观测落地推一帧新快照，20s 一个注释帧保活 |

为什么不干脆只轮询：统计是「请求完成那一刻就已经算好了」的即时数据，轮询天生带一个
「最多迟一个间隔」的延迟，且每次都把整份快照重新 JSON 序列化一遍（模型多时不便宜）。
改成推送后延迟降到≈0，且**没有新观测时一个字节都不发**。突发请求会被合并（信号量容量 1，
只推最新快照），不会把帧数放大成请求数。

页面优先走推送，连不上（老网关 / 反代掐长连 / 网关重启中）自动退回 2 秒轮询，
两条路共用同一段渲染逻辑，行为一致。页头的标记会如实显示当前是「实时推送」还是「轮询刷新」。

### 统计里的三类量（为什么有的数字不动）

面板上的数字分三类，**故意**用不同的视觉语言区分，因为它们的更新规律根本不同：

| 类别 | 例子 | 数据来源 | 表现 |
| --- | --- | --- | --- |
| **累计** | 今天 Tokens、请求总数、扣费 credit | 区间累计 | 跳变 + 右上角 `+N` 增量角标，2.4s 淡出 |
| **速率** | 实时请求、正在跑的模型、实时速度、近 60s 请求 | `live`（最近 60 秒滚动窗口） | 带呼吸活性点，有请求在跑时整条亮起 |
| **均值** | 成功率、缓存命中率、平均延迟、生成速度 | 区间平均 | 标题带「均值」小标，**不做任何动画** |

均值卡为什么不跳：区间均值天生迟钝（7 天成功率不会因为多了一次请求就变一位），
这是它该有的样子不是卡死。给它加动画反而在暗示「这里在实时」，那是假的。

累计量为什么用跳变而不是连续滚动：token 是**阶段性上报**的——只在一个请求
**结束时**记一笔（`chatStat.done()` 是唯一埋点，流式路径从末帧 usage 取值，
中间帧不计）。所以实测一次 51 秒的请求期间 `total_tokens` 只跳了 4 次。
大基数上做连续滚动动画等于用插值伪造数据，这里不做；改成跳变 + 增量角标，
既诚实又比「从 6500 万爬到 6570 万」更容易被余光捕捉。

`live`（短窗口）与 `range` 无关：切区间不会改变它，因为它是「现在多快」而不是
「这个区间多快」。窗口内存有界（最多 128 个观测点，超出丢最旧）。

⚠️ `EventSource` 不能自定义请求头，所以这条路由额外接受 `?api_key=` / `?key=`（页面
在配了密钥时自动带上）。这是**唯一**放行查询串鉴权的路由，其余端点带上
`?api_key=` 仍然 401。

定时任务接口：

| 方法 | 路径 | 作用 |
| --- | --- | --- |
| `GET` | `/admin/schedule` | 定时任务（签到 / WBA 每日签到 / 猫猫旅行 / 活跃上报 / Token 保活 / 开学季 / 夜猫子 / 成长任务）的当前开关、触发时间、说明；`config.json` 没有 `schedule` 段时回显内置默认 |
| `POST` | `/admin/schedule` | 改某个任务的开关：`{"key":"checkin","enabled":false}`，只动 `schedule.<key>_enabled` 一个键，其余键原样回写 |

改开关**写入 `config.json`、重启生效**——排程在启动时快照，进程内没有热重载通道，页面
如实说明，不假装热更新。小时表（几点跑）请直接改 `config.json` 的 `schedule` 段。

模型死信台账（`GET /admin/modeldead`、`DELETE /admin/modeldead`）也在这页：上游权威答复
「无此模型」的负缓存，TTL 到期自动复测，误杀可一键清空。

### 定时积分任务

- **签到**（09 / 21 点）— CN 账号每日签到 + 余额查询，余额恢复自动解冻冷却账号
- **WBA 每日签到**（默认 00:30，`schedule.global_checkin_hours` / `global_checkin_minute` / `global_checkin_enabled`）— 仅 `realm=global`（WorkBuddy AI）账号，含已停用账号；进程启动后异步补签一次，上游“今天已签到”幂等兜底；签到后同样查余额并解冻
- **活跃地图**（10 点）— 对话事件连发上报点亮活跃地图与连登天数、解锁领养前置，补签卡保连登、连登档位兑换 + 抽奖、礼包/补偿领取，回读 streak 自检
- **猫猫旅行**（09 / 21 点）— 独立排程：领养 / 派出 / 领奖闭环推进
- **token 保活**（22 点）— 全账号刷新 token，session 失效连续 3 次才禁用
- **开学季任务**（12 点）— 任务点亮 + claim + 自动抽空抽奖余额，活动下线时自动跳过
- **夜猫子任务**（01 点）— 夜猫窗口（23:00–08:00 CST）内补一次 black_cat 任务

各类任务独立排程、独立开关（`schedule.*_enabled`），互不影响；WBA 签到与 CN 签到是两条独立任务。

### 双域适配

- 同时适配**国内版（CN，`copilot.tencent.com` / `www.codebuddy.cn`）与国际版（Global，`www.workbuddy.ai`）**账号
- 共享同一账号池，由账号 `realm` 或请求模型名前缀（`cn:` / `global:`）决定路由；`global.enabled` 可一键锁死纯 CN 部署
- 国际版支持注册激活、地区完善、一次性 trial 加油包领取（`./trial.sh`）

### 辅助工具

- 积分日报：`./credit.sh`（美化 / `-json`，realm 感知双域）
- 手动签到：`./signin.sh`（批量、幂等不重复计）
- 账号停用 / 恢复：`./acct.sh list | disable <uid> [原因] | enable <uid> | revive <uid>`（需 `admin.enabled`，走网关管理端点）
- 领养联动 / 任务查询：`scripts/task_runner.py`（成长任务一体机，默认 dry-run）
- 个性化提示词：`prompt.file` 指向自定义提示词文件即整体替换内置默认（`custom`/`append` 模式生效）

### Codex 一键接入

Codex CLI / Codex 桌面端**没有「自定义供应商」入口**——它只认 `~/.codex/config.toml` 里的
`[model_providers.*]` 段和顶层 `model` / `model_provider`。其它客户端（ZCode / OpenCode /
Qoder / Cherry Studio）都能在 UI 里手填 Base URL，唯独 Codex 必须改文件，所以网关代它改。

控制台「输出 API」页底部有 **Codex 一键接入** 卡片，流程是：

1. **读现状** — 显示配置文件路径、当前默认模型 / 供应商 / 指向、密钥环境变量是否已设置；
2. **预览改动** — 并排给出「改前 / 改后」全文，确认无误再落盘；
3. **确认写入** — 先备份到 `config.toml.bak-<时间戳>`，再原子替换。

写入是**外科编辑**，不做全量 TOML 解析回写：

- 只改顶层 `model` / `model_provider` 两行；
- 只替换 / 追加 `[model_providers.free2api]` 一段；
- 用户自己的注释、其它 provider、缩进、空行一律原样保留；
- 内容已是目标状态时不重复写、不重复备份。

接口（本机免 key，非本机校验 `api_key`）：

| 方法 | 路径 | 作用 |
| --- | --- | --- |
| `GET` | `/admin/codex` | 读现状 + 建议值（路径 / 当前值 / 建议 Base URL / 可发布模型） |
| `POST` | `/admin/codex/preview` | 计算并返回改前改后全文，**不落盘** |
| `POST` | `/admin/codex/apply` | 落盘（改前先备份） |
| `POST` | `/admin/codex/detach` | **反向操作**：还原官方默认（删顶层 `model_provider`，网关模型名一并删；我们的 provider 段保留）。`{"apply":true}` 落盘，缺省只回预览 |

「还原官方默认」与 `cmd/attach detach` 同语义：顶层 `model_provider` 必删；顶层 `model`
是网关名（带 realm 冒号前缀）时一并删、回落 Codex 默认模型，是官方名（不含冒号）时保留。
控制台「输出 API → Codex 一键接入」卡片里有对应按钮。

`POST` 请求体：`{"base_url":"http://127.0.0.1:7863/v1","model":"cn:auto"}`；两项都可省略，
省略时 `base_url` 从当前监听地址派生、`model` 取发布清单第一个。

配置文件路径解析顺序：`codex_config_path`（config.json）> `$CODEX_HOME/config.toml` >
`~/.codex/config.toml`。换网关后 Codex 的选择器可能还显示旧模型（`models_cache.json`
是它自己拉的目录缓存），按卡片提示删掉重拉即可。

## 架构总览

```mermaid
flowchart LR
    Client["客户端 / SDK\nOpenAI 兼容请求"] --> H

    subgraph GWI["Free2API 网关 :7863"]
        H["HTTP Handler\n鉴权 · 提示词改写 · 轮转"] --> P
        H --> S
        P["账号池\n三因子加权 · 熔断 · 冷却 · 租约"] --> U
        S["会话粘性路由"] -.绑定镜像.-> REDIS
        T["定时调度\n签到 09/21 · 旅行 09/21 · 活跃地图 10 · 保活 22\n开学季 12 · 夜猫子 01"] --> P
        U["上游 Client\nChatHTTP 流式 · 短 RPC"]
    end

    P -. "读凭证 (0600)" .-> AUTH[("auths/*.json")]
    P -. "状态镜像" .-> REDIS[("Upstash Redis\n可选")]
    U -->|"chat/completions (SSE)"| CB["CodeBuddy\ncopilot.tencent.com"]
    U -->|"billing / auth / growth"| CB
```

上游请求在出站前经历统一的改写管线（`internal/upstream/payload.go`）：强制 `stream:true`、`developer` 角色归一、tool_choice 归一、`image_url` 字符串兼容为 OpenAI 对象形态、DeepSeek 思维链注入、`reasoning_effort` 档位降级、`reasoning_content` 回填、指纹脱敏。

## 快速开始

### 环境要求

- **Docker + Docker Compose**（推荐部署方式，镜像内已含 `app` 低权限用户与全部工具脚本）
- 一个或多个已注册的 CodeBuddy 账号，用于 OAuth 登录
- 宿主机 Go ≥ 1.22（仅源码构建时需要）

### Docker Compose 一键部署

```bash
git clone https://github.com/ikunops/free2api.git
cd free2api
cp config.example.json config.json
```

编辑 `config.json`，**至少设置 `api_key`**（`留空 = 不鉴权`，公网部署务必设置）。示例中的 `test_key` 等均为占位符，`config.example.json` 不含任何真实密钥。

```bash
# 登录添加账号（重复执行可加多号；注意：执行过下方说明中的 chown 后，
# host 侧 login.sh 会被可写性预检拦截——此时请在容器内登录，见下方说明）
./login.sh

# 启动服务
docker compose up -d --build

# 健康检查（无可用账号时 503）；service 字段用于确认打到的是本网关
curl -s http://localhost:7863/healthz
# {"healthy":2,"total":3,"service":"free2api"}
```

`login.sh` 内置授权 URL 获取 + 浏览器登录 + token 轮询 + 首次签到 + `auths/workbuddy-<uid>.json` 落盘 + 容器重启，全程无 PKCE（state 由服务端签发）。账号池在容器启动时用 `auths/` 目录自动对齐，新增凭证文件即自动发现。

> **非 root 宿主用户注意**：`./login.sh` 以**当前宿主用户**落盘凭证（权限 0600），而容器内网关以 `app(uid 10001)` 读 + 回写（refresh / realm 补标识走 tmp+rename，需要目录写权限）。二者 uid 不同（例如 Linux 非 root 账号通常是 uid 1000）时容器读不到凭证文件，`/status` 账号数为 0——与 `./data` 卷的属主问题同源。登录后、启动前把目录属主交给 10001（root 或部署用户执行）：
>
> ```bash
> chown -R 10001:10001 ./auths
> ```
>
> 之后新增账号**必须**进**容器内**登录（`app` 自身落盘，属主即 10001，无需反复 chown；chown 后 host 侧 `./login.sh` 无写权限，脚本会在启动浏览器授权前直接退出并提示，不会白走一遍 OAuth。容器内无 docker CLI，完成后回宿主机重启）：
>
> ```bash
> docker compose exec -it free2api bash -c './login.sh' && docker compose restart free2api
> ```

### 源码构建

```bash
go build ./...
go vet ./...
go test ./...      # 完整测试套件
go run ./cmd/server -config config.json
```

构建二进制：

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o free2api ./cmd/server
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o signin_bin ./cmd/signin
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o login ./cmd/login
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o credit ./cmd/credit
# Windows 桌面控制台（WebView2；其他平台跳过）
GOOS=windows CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o free2api-desktop.exe ./cmd/desktop
```

#### Windows 原生运行（无需 Docker）

Windows 10/11 自带的 PowerShell 与 `curl.exe` 即可管理后台进程。先准备配置并构建：

```powershell
Copy-Item config.example.json config.json
# 编辑 config.json；建议把 listen 设为 127.0.0.1:7863，且务必设置 api_key

go build -trimpath -ldflags="-s -w" -o free2api.exe ./cmd/server
go build -trimpath -ldflags="-s -w" -o login.exe ./cmd/login
go build -trimpath -ldflags="-s -w" -o signin_bin.exe ./cmd/signin
go build -trimpath -ldflags="-s -w" -o credit.exe ./cmd/credit
go build -trimpath -ldflags="-s -w" -o free2api-desktop.exe ./cmd/desktop
```

使用仓库自带脚本在后台启停并查看状态：

```powershell
.\start-free2api.cmd
.\status-free2api.cmd
.\stop-free2api.cmd
```

PID 写入 `free2api.pid`，标准输出与错误日志分别写入 `data/server.out.log`、
`data/server.err.log`。停止脚本会先验证 PID 对应的可执行文件确为当前目录下的
`free2api.exe`，不会因陈旧 PID 误杀其他进程。

#### 开机自启 / 看门狗（Windows）

`scripts\keepalive.vbs` + 计划任务 `\free2api-keepalive` 负责让网关常驻：登录时启动，
之后每分钟检查一次，发现端口没人应答就把网关拉起来。

**动作必须是 `wscript.exe`，不要改成 `cmd.exe` 或直接指向 `free2api.exe`。**
`cmd.exe` 和 `free2api.exe` 都是控制台子系统程序，任务计划每次触发时 Windows 都会为它
分配一个控制台；Windows 11 默认用 Windows Terminal 当控制台宿主，于是那个控制台就是一个
真实窗口——表现为**每分钟闪一次终端**。`wscript.exe` 是 GUI 子系统宿主，根本不分配控制台，
再由脚本用 `WshShell.Run(..., SW_HIDE, ...)` 隐藏地启动网关，才真正一个窗口都没有。

安装（在**管理员** PowerShell / CMD 里运行）：

```bat
rem 只需启用已注册的任务（无需管理员）
scripts\install-keepalive.cmd minimal
rem 刷新启动器并重新注册任务（需要管理员）
scripts\install-keepalive.cmd standard
rem 上面 + 安装保护启动器文件的 pre-commit 钩子
scripts\install-keepalive.cmd full
```

运行期开关（都不用动计划任务）：

```bat
rem 暂停守护（网关保持现状，不再自动拉起）
type nul > data\keepalive.pause
rem 恢复
del data\keepalive.pause
rem 彻底停用 / 删除
schtasks /change /tn "\free2api-keepalive" /disable
schtasks /delete /tn "\free2api-keepalive" /f
```

端口从 `config.json` 的 `listen` 字段读取（默认 7864），判断"是否已在运行"用
`http://127.0.0.1:<port>/status` 探活：**不用 WMI**。在受限或非管理员主机上
`SELECT ... FROM Win32_Process` 会返回 `0x80041003 拒绝访问`，把这种查询失败错当成
"已在运行"会让看门狗变成永不启动网关的哑巴，直到下次重启才被发现。端口探活没有这个
失败模式：有应答就是在跑，连不上才启动。

事件日志写在 `data\keepalive.log`（超过 256 KiB 自动轮转）：

```
2026-09-30 15:53:19  ALREADY gateway answering on 127.0.0.1:7864; nothing to do
2026-09-30 15:52:54  START port 7877 silent; launching D:\...\free2api.exe
2026-09-30 15:52:54  STOP gateway exited; child exit code = -1
```

任务 XML 的 `<Principal>` 里，`InteractiveToken` **必须配 `<UserId>`，不能配 `<GroupId>`**：
Task Scheduler 会直接拒收 GroupId 那种写法（报 `the task XML contains an unexpected node`），
注册失败后宿主往往退回 `cmd.exe` 动作——那就又变回每分钟闪终端了。注册脚本用
`__USERID__` 占位，安装时自动填当前用户 SID。`scripts\check-launcher-files.py` 会守住这一点。

`keepalive.vbs` **必须保持纯 ASCII + CRLF**：`wscript.exe` 按系统 ANSI 代码页读取 `.vbs`，
非 ASCII 字符在别的语言环境下会被读坏，脚本坏了看门狗就静默失效。`scripts\check-launcher-files.py`
负责检查这一点，`scripts\install-keepalive.cmd full` 会把它装成 pre-commit 钩子。


#### 桌面控制台（Windows，单文件 exe）

不想开浏览器、也不想碰命令行时，用桌面程序：一个 exe，窗口里直接管网关。

```powershell
go build -trimpath -ldflags="-s -w -H=windowsgui" -o free2api-desktop.exe ./cmd/desktop
```

`-H=windowsgui` 让它是 GUI 子系统程序：双击不弹控制台黑窗，出错改为弹对话框
（日志仍然写在 `data\desktop.log`）。图标与 DPI 清单来自 `cmd\desktop\rsrc_windows_*.syso`
（由 `app.ico` + `app.manifest` 生成，随源码入库，`go build` 自动链接）。改了图标或清单后重新生成：

```powershell
go install github.com/akavel/rsrc@latest
rsrc -arch amd64 -ico cmd\desktop\app.ico -manifest cmd\desktop\app.manifest -o cmd\desktop\rsrc_windows_amd64.syso
rsrc -arch arm64 -ico cmd\desktop\app.ico -manifest cmd\desktop\app.manifest -o cmd\desktop\rsrc_windows_arm64.syso
```

> 注意：`-H=windowsgui` 只在 Windows 目标上有意义，所以它不写进 CI/Docker 的构建命令；
> 容器里编的是 `./cmd/server`，与桌面程序互不影响。

把 `free2api-desktop.exe` 和 `config.json`、`auths\`、`data\` 放同一个目录，双击即可。
程序的工作目录会切到 `config.json` 所在目录，所以相对路径的 `auth_dir` / `state_file`
照常成立——整个文件夹拷到另一台机器就能跑。

> **升级只换 exe，不要新建版本目录。** 解压新 exe 到任意位置后直接双击即可：
> 如果 exe 同目录没有配置，程序会在本盘 / 用户目录里找最近使用过的那份部署
> （`config.json` + `auths/` + `data/`），并接手原来的账号、状态和端口。
> 所以固定用同一个 `dist`（或部署）目录、只覆盖其中的 exe，是最省事的做法；
> 不要按版本另开 `dist-v1.1.3` 之类的目录，也不要把备份目录当成新部署启动。

窗口里的**概览页顶部有「网关开关」**，三种状态分别说话：

- **运行中**：网关由本窗口托管，监听 `config.json` 里的端口。关窗口不会停掉它，
  想停就点「停止网关」。
- **运行中（外部进程）**：端口上已经有一个网关在跑（计划任务 / 命令行 / 另一个 exe）。
  这个窗口只当控制台用；点「停止网关」会让**那个进程**优雅停机（走
  `POST /admin/shutdown`，落盘 / Flush / 关监听与 Ctrl+C 完全同路；端点不可达时
  退回进程级 CTRL_BREAK / TerminateProcess，并且只肯停映像名含 `free2api` 的进程）。
- **已停止**：点「启动网关」在当前进程里把它拉起来，不需要另开 exe。

窗口用的是系统自带的 **Microsoft Edge WebView2**（Windows 10/11 默认预装）。
没有运行时会弹窗提示，也可以退回无头模式：

```powershell
.\free2api-desktop.exe -headless -ctrl 7900
# 然后浏览器打开 http://127.0.0.1:7900/management.html
```

控制台服务只监听回环地址，端口默认随机（`-ctrl` 可指定）。它把管理页直接发给浏览器、
其余请求反向代理到网关端口，所以**网关停着的时候页面照样能打开**——不然用户就没地方
点「启动」了。页面里会注入真实网关地址，显示的 Base URL 始终是网关端口，不是控制端口。

> 桌面程序是 Windows 专属（依赖 WebView2）。其他平台用 `./cmd/server` 即可，
> 两边共用同一份装配代码（`internal/gateway`），行为不会漂移。

添加账号可使用配套管理面板，或在 Git Bash 中运行现有 `login.sh`（它还负责 CN
首次签到以及 Global 注册地区/trial 流程；不建议只手工调用 `login.exe` 后跳过这些步骤）。

### 验证

```bash
# 模型列表
curl -s http://localhost:7863/v1/models -H "Authorization: Bearer your-api-key"

# 账号状态（汇总 + 每账号详情，含 disabled / manual_disabled 双位）
curl -s http://localhost:7863/status -H "Authorization: Bearer your-api-key"

# 临时停用一个账号（需 config 里 admin.enabled = true）
curl -s -X POST http://localhost:7863/admin/accounts/<uid>/disable \
  -H "Authorization: Bearer your-api-key" -H "Content-Type: application/json" \
  -d '{"reason":"观察几天"}'
# 或用 CLI（自动从 config.json 读网关地址与 key）
./acct.sh list && ./acct.sh disable <uid> 观察几天 && ./acct.sh enable <uid>

# 流式聊天
curl -sN http://localhost:7863/v1/chat/completions \
  -H "Authorization: Bearer your-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}'

# 非流式聊天（本地聚合）
curl -s http://localhost:7863/v1/chat/completions \
  -H "Authorization: Bearer your-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}'
```

## 安全与合规

### 发布来源与合规边界

- **CI 自动打包**：GitHub Actions（`.github/workflows/build.yml`）每日定时 + push tag 触发多架构（amd64/arm64）构建，发布至 `ghcr.io`，同时输出 amd64 离线 `tar.gz` artifact 供 NAS / 离线环境使用；也可本地 `docker compose build` 自构建
- 登录 / 签到 / 积分工具：`./login.sh` / `./signin.sh` / `./credit.sh`
- **无产物校验和**：`go.sum` 仅约束 Go 模块依赖；Docker 镜像由本地 `docker compose build` 生成，未引用第三方镜像
- 上游 CodeBuddy 属第三方商业产品，本项目是其**非官方 OpenAI 兼容网关**；使用其账号做 API 网关涉及目标平台服务条款与账号风险，作者不对账号封禁、条款违约或使用结果负责

### 授权使用边界

- 仅限**本人授权账号**、本机 / 私有环境测试
- 不得共享、转售、违规分发，或用于违反目标平台条款的用途
- 遵守 CodeBuddy 平台服务条款与所在地法律
- 妥善保管 `auths/`（明文凭证）与网关端口
- 以上限制针对上游账号与服务的使用，不构成对 [AGPL-3.0-only](LICENSE) 或商业授权所授予**软件权利**的额外限制

## 免责声明

本项目（包括但不限于代码、脚本、文档、配置示例及仓库内任何资源，下称「本项目内容」）按 [LICENSE](LICENSE) 中的**双许可**（AGPL-3.0-only 或商业授权）提供，请在遵守相应许可的前提下使用。使用本项目表示您已阅读并接受本声明全部条款；如不同意，请立即停止使用并删除全部相关内容。

**1. 许可与用途。** 本项目采用双许可：开源使用按 **AGPL-3.0-only**（见 [LICENSE](LICENSE)）；商业用途若不能或不愿遵守 AGPL-3.0 的源代码开放义务，需取得单独的商业授权（见 [LICENSE-COMMERCIAL](LICENSE-COMMERCIAL)，联系 `308492886@qq.com`）。无论采用哪种许可，均须遵守所属国家 / 地区 / 组织的法律法规及上游平台条款。本项目不构成对任何软件、服务、平台的使用建议或授权。

**2. 账号与数据责任。** 本项目可能涉及个人账号凭证的获取、存储与使用。您应仅使用本人持有且已获授权的账号，自行确认相关平台的服务条款与允许范围，并自行承担使用、存储凭证（如 `auths/` 中的文件）及调用上游服务所产生的全部责任与风险。本项目不参与、不介入您与任何平台之间的契约关系。

**3. 内容与第三方界限。** 本项目内容中引用的第三方产品、服务、LOGO、图片、文案等，其权利均归各自权利人所有；本项目不保证此类内容的准确性、完整性、合法性，亦不代表支持或推荐任何第三方。如实存在侵权情形，请通过 Issues 告知，经核实后本项目会尽快处理。

**4. 无担保与风险自担。** 本项目内容按「现状」提供，不附带任何明示或默示的担保（包括但不限于适销性、特定用途适用性、准确性、不侵权等）。使用本项目（包括直接或间接）所产生的任何风险与后果（包括但不限于账号异常、数据丢失、服务中断、纠纷或损失），均由使用者自行承担，与本项目及其全部贡献者无关。

**5. 责任限定。** 在任何情况下，本项目及其作者、贡献者均不对任何直接、间接、偶然、特殊或后果性损害承担责任，无论该等损害是否基于合同、侵权或其他法律理论，即使已被告知发生该等损害的可能性。

**6. 修改与分发。** 基于本项目源代码的修改、衍生与分发，按 **AGPL-3.0-only** 执行；其中通过计算机网络向用户提供修改版服务时，须按 AGPL 第 13 条提供对应源代码。取得商业授权的，按双方另行签署的商业授权协议执行。本项目 fork 自 [Sliverkiss/workbuddy2api](https://github.com/Sliverkiss/workbuddy2api)（MIT），上游原始部分的 MIT 版权与许可声明继续适用，再分发时须保留，详见 [NOTICE](NOTICE)。本项目内图片、文案等资源不随代码许可自动授权；未经授权，不得将本项目内容用于转载、发布或再分发（AGPL 授予的代码权利不受此限）。

**7. 条款变更。** 本项目保留随时修改、补充本声明的权利。修改后的声明自发布之日起生效，继续使用本项目即视为接受修订后的声明。本声明不构成对 AGPL-3.0-only 或商业授权协议所授予权利的额外限制；如有冲突，以相应许可证或协议为准。

## ☕ 请我喝杯咖啡

如果这个项目对你有帮助，欢迎请作者喝杯咖啡～

<p align="center">
  <img src="assets/donate-wechat.png" alt="微信赞赏码" width="300">
</p>

## License

本项目采用**双许可**：

- **开源 / 社区版：[GNU Affero General Public License v3.0 only](LICENSE)**（AGPL-3.0-only）。
  你可以使用、复制、修改、合并、分发本项目，但须遵守 AGPL-3.0 的全部条款；修改版通过网络向用户提供服务时，须按第 13 条提供对应源代码。
- **商业授权：[LICENSE-COMMERCIAL](LICENSE-COMMERCIAL)**。
  如不能或不愿遵守 AGPL-3.0（例如闭源分发、商业产品内嵌、免源码义务的网络服务），请联系 `308492886@qq.com` 取得单独的商业授权。商业授权仅以双方签署的书面协议为准；在签署前，软件仍只按 AGPL-3.0-only 授权。

补充说明：

- 本项目 fork 自 [Sliverkiss/workbuddy2api](https://github.com/Sliverkiss/workbuddy2api)（MIT）。
  上游原始部分的 MIT 版权与许可全文保留在 [NOTICE](NOTICE)；再分发（源码或二进制形式）时须一并保留，并注明原始出处 `https://github.com/Sliverkiss/workbuddy2api`
- 本项目不授予任何上游（CodeBuddy）接口或服务的权利；使用者仍需自行遵守上游服务条款
- 本项目适用上方**免责声明**；免责声明不构成对 AGPL-3.0-only 或商业授权协议所授予权利的额外限制
