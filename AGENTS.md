# AGENTS.md — free2api

> 项目记忆（最小版）。先读本文件，再按任务加载必要 skill；不要为了“守规矩”预加载整套 skill 链。

## [项目家风 - 状态优先行动协议]

- 先只读侦察，再下结论、改代码、重启服务。
- 写/删/重启前先确认：影响范围、可逆性、当前是否正通过网关承流。
- 发现文档与代码冲突时，以代码、测试、实际运行结果为准，并把冲突留在对话里确认，不自行脑补。

## [已生效]

### 项目定位

- free2api 是单进程、可多 listener 的本地 AI 反代网关，把 WorkBuddy / ZCode / OpenCode / Kilo 等来源的账号与模型统一成 OpenAI Chat Completions 和 OpenAI Responses 两种出口。
- 非官方项目；README 明确限定为本人授权账号、本机或私有环境测试。
- 主要实现是 Go（`go 1.22.5`），无数据库；持久状态落在 JSON 文件。

### 入口与目录

- `cmd/server`：命令行网关入口，最终装配在 `internal/gateway`。
- `cmd/desktop`：Windows WebView2 桌面控制台；与 `cmd/server` 共用 `internal/gateway` 装配。
- `cmd/attach`：Codex 接入/还原；`cmd/login`、`cmd/signin`、`cmd/acct`、`cmd/credit` 等是账号辅助工具。
- `internal/source`：本机登录态取源；`internal/pool`：选号/冷却/熔断/粘性；`internal/upstream`：上游协议与出站；`internal/server`：本地 API、模型目录、发布清单、统计与多出口；`internal/webui`：内嵌管理页。
- `cmd/server` 与 `cmd/desktop` 都内嵌 `internal/webui/index.html`。改了管理页后，发布的两个二进制都要重新构建。

### 运行与构建

- 源码检查：`go build ./...`、`go vet ./...`、`go test ./...`。
- 命令行网关：`go run ./cmd/server -config config.json`。
- 构建服务端：`go build -trimpath -ldflags="-s -w" -o free2api-server.exe ./cmd/server`。
- 构建桌面端：`go build -trimpath -ldflags="-s -w -H=windowsgui" -o free2api.exe ./cmd/desktop`。
- 发布前至少跑受影响包的测试；涉及桌面生命周期、端口或 WebView2 时，必须跑 `go test ./cmd/desktop`。

### 运行目录与持久化

- `config.json` 是启动配置（含密钥，禁止提交）；`auths/` 是账号凭证（禁止提交）。
- `data/state.json` 是号池运行态；`data/output.json` 是运行期输出参数与多出口；`data/model.json` 是模型能力缓存；`data/zcode_entitled.json` 是 ZCode 权益快照。
- `data/stats.json` 是统计持久化；`data/server.*.log` 与 `data/desktop.log` 是运行日志。
- 迁移一个完整部署时，至少带走 `config.json`、`auths/`、`data/`；只带 exe 会丢账号和状态。
- 部署目录固定：升级只覆盖同一个部署目录里的 exe，不按版本另开目录。桌面程序在
  exe 同目录没有配置时会按「最近使用」接手本盘 / 用户目录里的已有部署
  （见 `cmd/desktop/deploydir_windows.go`），但运行态仍以 `config.json` /
  `auths/` / `data/` 所在目录为准；备份目录名（*bak*、*backup*、*old*、
  `dist-v*`、日期目录）不会被当成当前部署。

### 模型路由与对外命名

- 入站模型名协议：`[realm:][producer:]model`。`realm` 当前是 `cn` / `global`，缺省为 `cn`；`producer` 是 `workbuddy` / `zcode` / `qoder` / `opencode` / `kilo`。
- 网关对外模型 id = 来源/模型裸名 + 可配置的模型前缀 + 费率后缀。入站必须对称剥掉输出前缀与费率后缀后再匹配裸名。
- 同一裸模型名可能存在于多个来源；显式 `producer:` 前缀用于钉死来源，否则由目录归属推断。
- `/v1/chat/completions` 是 OpenAI 兼容出口；`/v1/responses` 是 Codex Responses 出口；两者共用同一套号池与上游语义。
- 多出口是同一进程内的多个 listener，共享号池、粘性会话、成本与冷却状态；不要改成每口一个进程，否则会重复选号。

### 网关生命周期

- 桌面程序启动时接管网关；停止网关是全局语义，会停托管实例、清理同目录残留进程并暂停看门狗。
- 端口控制权不是“谁先 bind 谁算”，还有命名互斥体租约；停止时先完成清理，再释放租约。
- WebView2 只访问本机控制服务。必须保持强制直连参数，避免系统代理/VPN 把 `127.0.0.1` 截走。
- 桌面端关闭窗口等于退出并清理网关；不要留下“窗口没了但旧进程仍占端口”的尾巴。

### 高风险改动

- 修改模型前缀、费率后缀、发布清单、realm/producer 选择逻辑时，必须同时检查对外拼名与入站剥名，并补回归测试。
- 修改号池并发、冷却、熔断、粘性或过期积分窗口时，必须检查单账号并发上限与多出口共享状态。
- 修改 `internal/webui/index.html` 时，同时检查嵌入式页面测试与两个二进制的重建。
- **管理页改动必须跑运行时验收**（见下条，`go build` 不校验内嵌 JS/HTML）。
- 修改 WebView2、悬浮窗、端口启停、看门狗时，按桌面生命周期回归；不能只看网页版。
- 需要重启当前正在承流的网关时，先准备好独立的重启动作，再停旧进程；不要在同一连接里“先关再拉”。

### 管理页（embed HTML）改动必须跑运行时验收

`go build` 只校验 Go，**完全不校验内嵌的 JS/HTML**。改完页面后「编译通过」不代表页面能用。

强制流程（缺一步不算完成）：

1. `go build -buildvcs=false ./...`、`go vet ./...`、`go test ./internal/webui/ ./internal/server/`
2. **启动隔离实例**（独立 `auths`/`data` 目录 + 非生产端口），不要动正在承流的实例
3. **无头浏览器打开页面并断言**，至少覆盖：
   - 控制台无 `Runtime.exceptionThrown`
   - 目标元素真的渲染出来（`querySelector` 命中数 > 0）
   - **交互要点一遍**：点击按钮 → 断言状态变化（菜单展开、弹窗 `open=true`、列表变化、请求发出）
   - 容器无溢出：`scrollWidth <= clientWidth`
4. 汇报时附「检查项 / 通过 / 失败」的数字，不接受「看着对」

工具（三道。改管理页要全跑；手头没有原型时至少跑另两道，并在汇报里写明 geo-diff 没跑）：

| 脚本 | 查什么 | 何时暴露问题 |
|---|---|---|
| `scripts/css-audit.mjs` | CSS 完整性：① 重复选择器冲突值 ② 关键类无样式 ③ @media 外壳丢失 | 改完立刻 |
| `scripts/geo-diff.mjs` | 原型 vs 生产**逐项几何比对**（左/宽/高 + computed style） | 改完立刻 |
| `scripts/ui-check.mjs` | 运行时断言：交互、弹窗、路由、控制台、聚焦态、图标完整性、表单边框（以输出的 通过数/总数 为准） | 启动实例后 |

用法（原型 HTML 是设计稿，不在仓库里：`--proto` 填它在本机的路径）：

```bash
node scripts/css-audit.mjs                                              # 只查生产页自身（①②），不需要原型
node scripts/css-audit.mjs internal/webui/index.html "--proto=<原型.html 的路径>"   # 带上 ③ @media 外壳比对
node scripts/geo-diff.mjs "--proto=file:///<原型.html 的路径>" "--prod=http://127.0.0.1:<端口>/" --stage=login2 "--theme=dark"
node scripts/ui-check.mjs http://127.0.0.1:<端口>/ --shot=out.png
```

没有原型时 `css-audit`（不带 `--proto`）和 `ui-check` 照跑；`geo-diff` 跑不了——它就是拿原型当基准的。
三个脚本的开关都写成 `--名字=值`，`geo-diff` 的 `--theme` 深浅各跑一遍。

已知坑（均为「以为改完实际没生效」）：

- 跨行 `String.replace` 在 **CRLF** 文件上静默失败 → 用**单行片段**替换，或先读原文再拼。
- 往 6000 行 HTML 里用字符串锚点插代码，可能插进函数体内 → 先解析顶层函数边界再插。
- 移植函数的依赖闭包要**迭代到收敛**（实测 `acctView` → `recoverOf` → `KEY_CLIENTS` → `dlgTriggers` 连环缺）。
- 多行变量声明只抓到第一行 → 语法炸。
- 正则替换后必须**断言命中了目标**（`if (!s.includes(target)) fail`），否则会误以为改过。
- **类名撞车**：上游遗留的 `ol.steps`（帮助页，特异性 0,1,1）会压过移植的 `.steps`（0,1,0）。
  实测导致 `padding-left:20px` / `line-height:2` / `margin-bottom:0` 全错 → 步骤条被推到右边、字距过大。
  修法：把不需要的那一套改成别的名字（`hsteps`），**不要去堆 `!important`**。
- **组件类前缀丢失**：本页按钮样式拆成 `.btn`（inline-flex + gap，管排版）和 `.pri`（只管颜色）。
  只写 `class="pri"` 或干脆不写 class，会退回裸 `button{padding:7px 13px;font-weight:400;line-height:normal}`，
  表现为「图标和文字挤在一起」「按钮比字宽/窄」。移植时原型写 `class="btn pri"`，本地必须一对整搬。
  `geo-diff.mjs` 的「按钮排版细项」会直接抓 padding/weight/letter-spacing/line-height 是否全同。
- **容器类名不匹配**：函数 `stepsHtml()` 输出 `<li>`，装进 `<ol class="lgsteps">` 则竖向规则全部失效
  （`lgsteps` 是横向 flex）→ 步骤条横着挤。改结构时先确认**容器 class 和 CSS 选择器是同一套**。
- **ICON 表缺 key → `d="undefined"`**：`svg(k)` 里 `ICON[k]` 查不到时输出 `<path d="undefined">`，
  SVG 盒子照占 16px + gap，但什么都没画 → 「按钮宽度和文字长度对不上」。
  合并上游时 ICON 表容易整块丢 key（实测丢 `external`）。
  防守：`ui-check.mjs` 的「图标路径无 undefined」全页扫 `svg path`；
  改图标时先跑 `node -e` 对比 `ICON` keys 与 `svg("...")` 调用是否对得上。
- **聚焦双框（`:focus` + `:focus-visible` 叠加）**：本页 `input:focus` 画 box-shadow 光圈，
  又有一条 `input:focus-visible` 再画 outline。鼠标点击聚焦时**两条规则同时命中**，
  光圈外面再套一圈描边 → 用户说「点击还是两个框」。
  原型只有全局 `:focus-visible` 一条；输入框聚焦的正确视觉 = 边框变色 + 光圈，**不画 outline**。
  验证方法：用 CDP `Input.dispatchMouseEvent` 真点（不是 `.focus()`），再读 computed style 的
  outline/boxShadow。「有效框层数」应为边框+光圈（一体），不能出现 outline 实线。
- **验证脚本对「点击态」无效**：所有几何比对脚本量的是默认态；用户报的往往是**交互后**的样式
  （聚焦、hover、展开）。`ui-check` 现在含聚焦态边框检查；新增交互样式时同步加对应断言。



## [待确认]

- [桌面发布]：Windows 桌面端发布必须使用 `-H=windowsgui`；manifest、图标和运行时 FreeConsole 都不能把 PE 子系统从 Console 改成 GUI。（证据：已核查部署 exe 的 PE Subsystem=2；`cmd/desktop/desktop_test.go` 的 TestWindowsDesktopBuildUsesGUISubsystem 防止 README/workflow 回退；使用条件：仅用于 cmd/desktop 的 Windows 发布构建，cmd/server 仍保留控制台子系统。）

## [安全红线 - 不可触碰区域]

- 不提交 `config.json`、`auths/`、`data/`、API key、cookie、token、日志原文或用户账号信息。
- 不批量删除 `auths/`、`data/`、`config.json`；清理必须先列出目标并确认不破坏运行态。
- 不自动执行不可逆的上游账号操作、积分领取、删除账号或高风险批量请求。
- 不在没有回滚方案时重写持久状态文件或迁移账号目录。

## Bootstrap 状态

- `[已生效] bootstrap: done @ 2026-10-18`
- 依据：README、`go.mod`、`cmd/`、`internal/`、测试文件与当前运行配置；未核实的经验不写成事实。
