# Local LLM Router — V1 架构与产品交互规格

版本：R1.0 · 2026-09-20  
状态：已编写并自审，待用户批准；下文为待实现契约，不是当前运行能力  
范围权威：[MVP 范围基线](2026-09-20-llm-router-mvp-scope.md)  
执行路径：[实施计划](../plans/2026-09-20-llm-router-mvp-implementation-plan.md)

## A01. 设计摘要与约束

产品是单用户、本地运行的 LLM 流量路由器。Go Core 在两个上游中选择一个，独立 OpenTUI 客户端展示运行状态。第一版不是通用 gateway，不执行工具、不登录第三方账号、不管理 Coding CLI 配置，也不接管现有 OpenAI OAuth。

唯一自动策略为：**有效会话绑定优先；新会话高峰走 OpenRouter，低峰走 OpenCode Go**。一组固定的模型映射用于验证同一个逻辑模型的两条路线。没有自动重试、自动 fallback、额度预测和在线价格发现。

规范用语：**必须**为验收要求；**禁止**为不可接受行为；**建议**是实现偏好，替代方案需证明不改变契约。文内代码、配置和接口描述是实施规格；没有创建或测试产品实现。

### A01.1 五条核心不变量

1. TUI 退出不影响任何模型请求；Core 是绑定与用量的唯一数据来源。
2. 每个入站模型请求最多一次 Router 应用层上游派发；任何失败都不在 Router 内重放。
3. 一个有效会话绑定只有一个逻辑目标，时段切换不修改绑定；绑定并不固定上游价格。
4. OpenCode 凭据源严格只读，API key 不进入数据库、日志、TUI、控制事件或其他供应商请求。
5. 未知用量、未验证价格和未测试平台必须显式呈现，不推断为零、不标成已完成。

## A02. 技术栈决策与替代方案

| 层 | V1 选择 | 理由与边界 |
|---|---|---|
| Core | Go，标准库优先 | HTTP/SSE/取消和文件操作直接；网络代理无需为性能目的先引入 Rust |
| HTTP | `net/http`、`context` | 不引入 Gin/Fiber；控制接口只有两个读取端点 [SRC08] |
| CLI | 标准库 `flag` + 显式子命令分发 | 命令规模小，暂不引入 Cobra |
| 配置 | TOML，`pelletier/go-toml/v2` | 类型化解析；未知键拒绝；不存在 DSL |
| 存储 | `database/sql` + `modernc.org/sqlite` | 无需 CGO 的 SQLite 驱动；精确版本和 libc 依赖一起锁定 [SRC09] |
| SQL | 手写短 SQL + 内嵌版本迁移 | 三张小表，不引入 ORM、sqlc 或独立 migration 服务 |
| TUI | TypeScript + SolidJS + OpenTUI；Bun 构建 | 跟随 OpenCode 当前 TUI 技术路线；不复制其业务/UI 源码 [SRC05、SRC06] |
| 控制契约 | OpenAPI 3.1 + HTTP JSON + SSE | TypeScript 类型可生成；无大型 SDK 项目、无 gRPC |
| 日志 | `log/slog` | 字段白名单；默认输出 stderr，由用户决定保存 |
| 平台 | 小型路径/私有权限/文件锁实现 | 仅这些部分了解 OS；无 service-manager 框架 |

Go 的网络库和现代 SQLite 驱动为跨平台提供基础，但这不等于本应用已经通过三系统验证。OpenTUI 有原生渲染依赖，Bun 打包必须同时验证这些依赖的实际装载，而不只是验证 TypeScript 编译成功。[SRC05、SRC07、SRC09]

### A02.1 不选择的路线

全 Go + Bubble Tea 可以减少一套构建链，但不符合“同 OpenCode 的 TUI 技术路线”这一选择；不声称它跨平台能力更差。Rust + OpenTUI 也成立，但这版瓶颈主要在网络与协议正确性，双语言边界已经由 HTTP 隔离，增加 Rust 不直接解决当前问题。

Go 与 TypeScript 的代价是两套锁文件和产物验证。接受这个代价，但不再同时加入 Rust、Electron、Web UI、FFI bridge 或 Go 嵌入 JS 运行时。

### A02.2 版本锁定规则

M0 选定一套稳定版本，记录 Go 精确 patch、Bun 精确版本、OpenTUI/Solid 精确版本及 native 包版本；提交 `go.mod`、`go.sum`、`bun.lock`。构建不使用浮动 `latest`。初始调研表明 OpenTUI 开发文档涉及 Bun 1.4.1+ 与 Zig，但使用预编译 OpenTUI 包不等于用户必须安装 Zig。[SRC05]

规格不虚构“已经测试过的版本组合”。实现前的 M0 产物必须给出实际版本与运行证据；版本锁定是明确任务，不是允许执行者随意挑选依赖。

## A03. 进程和数据流

```text
OpenCode / 已验证版本
          │ data token + Chat Completions
          ▼
127.0.0.1:8787  ── Go Core ──► OpenCode Go
                       └─────► OpenRouter / 一个指定托管方
                    │
                    ├── SQLite：绑定、请求元数据
                    ├── 只读：两个明确选择的 API-key 来源
                    └── 127.0.0.1:8788：只读 control API
                                     ▲
                                     │ control token + snapshot/SSE
                                     │
                              router-tui
```

两个可执行产物为 `router` 与 `router-tui`；Windows 增加 `.exe`。Core 不启动 TUI，TUI 也不隐式启动/停止 Core。用户在不同终端运行二者，后台服务安装留到后续。

**TUI 不能读取 SQLite。** 它只允许读取 Router 的 endpoint 配置、本地 control token 和 API 返回的脱敏快照。把 TUI 接到 SQLite 会使它依赖 schema、绕过访问边界并与 Core 的在途内存状态分裂，因此即使 MVP 也不采用这条“捷径”。

数据端口和控制端口默认分别为可配置的 8787/8788，便于排查；V1 不引入随机端口发现协议或 runtime.json。实例文件锁保护数据目录，端口 bind 再防止不同目录的实例抢占相同监听端口。端口冲突直接报错，不自动换端口。

## A04. 建议仓库结构与依赖方向

以下是实施后应有的结构，不是本次已经创建的产品源码：

```text
llm-router/
  cmd/router/main.go
  internal/
    app/             # 组合依赖、生命周期、快照投影
    config/          # TOML 和语义校验
    gateway/         # 入站验证、派发、SSE、提交状态
    routing/         # UTC 周历与固定选择
    session/         # 身份哈希、绑定与并发初始化
    credentials/     # env / 只读 OpenCode API-key 解析
    upstream/        # 两个静态目标的 payload/header 适配
    usage/           # 字段归一与十进制估算
    store/           # SQLite、迁移、清理
    control/         # snapshot 和 SSE
    platform/        # 路径、私有文件/ACL、进程锁
  apps/tui/src/
    app.tsx
    api/             # HTTP/SSE 客户端与生成类型
    state/           # 只读快照与连接状态
    screens/         # Overview / Sessions / Settings
    components/      # 状态行、表格、空态
  api/control.openapi.yaml
  tests/fixtures/
  tests/integration/
  tests/platform/
  scripts/
  docs/superpowers/
```

`routing` 不依赖数据库、HTTP 或 OS。`credentials` 不依赖 TUI。`upstream` 不做全局选路或刷新 token。`control` 不返回内部 credential 类型。跨平台代码集中在 `platform`，不在各处散落 `runtime.GOOS`。

只在需要替换的地方定义小接口：Clock、CredentialResolver、RoundTripper、BindingStore。没有统一巨型 Platform interface，也没有通用插件加载器。

## A05. 目标、模型、绑定是三个不同概念

| 概念 | 示例 | 含义 |
|---|---|---|
| 本地逻辑模型 | `deepseek-auto` | OpenCode 看到的单一模型 |
| Router 目标 | `opencode-go` / `openrouter` | 拥有 endpoint、模型映射、凭据引用和 wire profile |
| OpenRouter 宿主约束 | 由用户选择的 provider slug | OpenRouter 内部允许使用的一个供应商或端点变体 |
| 会话绑定 | HMAC session key → target ID + fingerprint | 在空闲过期前复用的路线决定 |

OpenCode Go 的候选模型 ID 为 `deepseek-v4.1-flash`，来自本次读取的官方仓库文档；OpenRouter 的映射必须在 M0 用其当前模型目录确认。不能把 OpenCode 的 `opencode-go/` 前缀当作 Go API 的请求 model 值，也不能因为名字相似就假定不同版本权重等价。[SRC01、SRC02、SRC12]

绑定保证的是 Router 的逻辑目标与配置约束不变。OpenRouter 基础 provider slug 可能覆盖多个区域/端点；Go 也可能自行调度后端。因此不承诺绑定物理 GPU、worker、缓存分片或量化版本。需要更精确的 endpoint slug 时只能使用经目录验证的值。[SRC04]

## A06. 配置契约

### A06.1 最小可理解示例

下面是待实现配置格式示例。`deepinfra` 仅示范一个显式宿主选择，不是对其当前价格/可用性/隐私资格的保证；实际启用前须执行 M0 与 live doctor。上游 API key 只从环境取得，不出现在文件中。

```toml
schema_version = 1

[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"

[model]
alias = "deepseek-auto"
context_limit = 262144
output_limit = 32768

[routing]
calendar_timezone = "UTC"
peak_weekdays = ["mon", "tue", "wed", "thu", "fri"]
peak_windows = ["01:00-04:00", "06:00-10:00"]
peak_target = "openrouter"
off_peak_target = "opencode-go"
session_idle_ttl = "24h"

[targets.opencode-go]
model = "deepseek-v4.1-flash"
credential_source = "env"
credential_env = "OPENCODE_GO_API_KEY"
wire_profile = "go-deepseek-v1"

[targets.openrouter]
model = "deepseek/deepseek-v4.1-flash"
credential_source = "env"
credential_env = "OPENROUTER_API_KEY"
wire_profile = "openrouter-deepseek-v1"
provider_slug = "deepinfra"
zdr = true
max_prompt_price_usd_per_million = "0.25"
max_completion_price_usd_per_million = "0.75"
```

模型 limits 为本地配置的保守容量，不宣称等于上游最大值；M0 检查不能高于两个目标都验证可用的容量。V1 无 tokenizer，不能在 Router 内精确计算请求 token 是否超限；由 OpenCode 的模型元数据与上游共同处理，HTTP 8 MiB 上限始终生效。

环境变量引用和 OpenCode 文件引用互斥。文件来源示例：

```toml
[targets.opencode-go]
model = "deepseek-v4.1-flash"
credential_source = "opencode"
credential_file = "/Users/example/.local/share/opencode/auth.json"
credential_provider_id = "opencode-go"
wire_profile = "go-deepseek-v1"
```

该路径只是语法示例；Windows、WSL、自定义 XDG 路径必须由用户选择实际文件。不得假定 Windows 原生 OpenCode 的路径等于 WSL 路径。[SRC03]

### A06.2 校验

配置只允许两个固定 target ID。禁止重复模型别名、额外 target、空凭据引用、两种凭据源同时设置、非 UTC 日历、窗口相交或跨午夜、无效时分、非法星期、同名端口、非 loopback 地址、未知字段。

V1 upstream endpoint 在适配器内固定：Go 使用其官方 Go Chat Completions endpoint，OpenRouter 使用其官方 Chat Completions endpoint；不能从入站请求提供 `baseURL`。测试用 HTTP endpoint 只能从测试依赖注入，不开放为生产 SSRF 通道。

`provider_slug` 必须为单个非空值，不支持数组、自动选择或通配符；显式禁止使用 DeepSeek 官方宿主作为“非峰谷”分支。该禁止只是产品目标过滤，不代表其他宿主永久固定价格。

### A06.3 修改生效方式

V1 配置只在启动时读取。`config check` 只检查候选配置，不使其生效。修改后需要正常停止 Core 并重启；TUI 只显示已加载配置的 revision hash，不把磁盘未加载修改显示成生效。

目标 fingerprint 对 endpoint、模型、provider slug、wire profile、隐私约束和凭据引用身份做稳定序列化后哈希；不包含凭据值。时段、价格或 request cap 变化不改变 fingerprint；cap 始终使用本次已加载约束，不能因旧绑定绕过。旧绑定的 fingerprint 与当前目标不一致时返回 `binding_target_changed`；用户新建 OpenCode 会话，不自动迁移旧历史。

### A06.4 可选价格快照的具体字段

不配置任何 `[prices.*]` 时用量计数仍可工作，金额为 null。价格只用于展示估算，不参与选路。下面数值是数学/格式例子，不是供应商当前报价：

```toml
[prices.go_off_peak]
verified_on = "2026-09-20"
valid_days = 7
input_usd_per_million = "0.15"
cached_usd_per_million = "0.003"
output_usd_per_million = "0.60"

[prices.go_peak]
verified_on = "2026-09-20"
valid_days = 7
input_usd_per_million = "0.30"
cached_usd_per_million = "0.006"
output_usd_per_million = "1.20"

[prices.openrouter]
verified_on = "2026-09-20"
valid_days = 7
input_usd_per_million = "0.14"
cached_usd_per_million = "0.0042"
output_usd_per_million = "0.42"
```

三个 section 独立可选；出现一个 section 时其三个 rate 和 verified_on 必须齐全。valid_days 省略取 7，允许 1–31 整数。日期按 UTC 00:00 开始计算，有效区间为 `[verified_on, verified_on + valid_days)`；未来日期不能用于当前请求。非负十进制 rate 至多 9 位小数，禁止 NaN、Infinity、科学计数法、负号；转换溢出时估算 null 并记录 `cost_overflow`，不影响已有请求。

`price_revision` 为该 section 字段的规范序列化哈希。选中 Go 时按 dispatch_band 选择 go_peak/go_off_peak，选中 OpenRouter 只选择 openrouter。已存在的 price section 若语法非法则启动拒绝，语法正确但过期只禁止金额估算。不得把缺失 go_peak 偷换为 go_off_peak。

### A06.5 参数约束表

| 参数 | V1 约束 |
|---|---|
| schema_version / model.alias | 固定 1 / deepseek-auto |
| server 地址 | IPv4 127.0.0.1、端口 1024–65535，两端口不同 |
| model limits | 两个正整数，output_limit ≤ context_limit；以 M0 双端验证为实际可用上界 |
| calendar_timezone | 仅 UTC |
| peak_weekdays | 1–7 个不重复英文三字母星期 |
| peak_windows | 1–2 个 HH:MM-HH:MM，start < end，不能重叠/跨午夜 |
| peak_target / off_peak_target | V1 固定 openrouter / opencode-go |
| session_idle_ttl | V1 接受且仅接受 24h；不是通用 TTL 编辑器 |
| credential_source | env 或 opencode；只允许对应来源需要的字段 |
| credential_file | 显式绝对路径，普通本地文件，不接受 URL、目录或设备文件 |
| wire_profile | 两个已验证固定枚举，不动态加载模块 |
| provider_slug | 单值、最长 128 ASCII 字符、不含空白/控制字符；必须经目录核对，不因通过语法就称有效 |
| max_price | prompt/completion 两项必须都有，非负十进制字符串；发往 OpenRouter 时转换为 JSON 数值 |
| 日志/资源设置 | A14 固定上限，不开放一组可随意调大的“高级设置” |

## A07. 入站协议与验证次序

数据面只开放：

| 方法与路径 | 成功 | 说明 |
|---|---|---|
| `GET /healthz` | 200 / 不就绪 503 | 不鉴权，仅返回极小 alive/ready 状态，不带路径或账户 |
| `GET /v1/models` | 200 | 需要 data token；只返回本地别名 |
| `POST /v1/chat/completions` | 200 JSON/SSE | 需要 data token 与有效会话身份 |

模型请求依次通过：Host/Origin → token → 方法/content-type → body 大小/JSON → 模型/功能校验 → session → 绑定/目标 → 凭据 → 持久化请求开始 → 一次派发。

支持 `application/json`、`messages`、文本 `content`、assistant/tool 历史、`tools`、`tool_choice`、`stream` 和经 profile 确认的采样/长度字段。`n` 缺省或 1；不支持 `n > 1`、图片/音频内容、Responses、legacy `functions/function_call`。未知模型返回 404；不支持的请求功能返回 400；二者都不能访问上游。

顶层 `provider`、`models`、`route`、`plugins`、`transforms`、`base_url`、`api_key` 等绕过本地策略的字段拒绝。其余已确认兼容字段以 `json.RawMessage` 保留，避免把未知数值无意改成浮点。JSON 嵌套深度上限 64；重复顶层关键字段拒绝，避免不同解析器取值不一致。

### A07.1 消息结构与支持的最小交集

`messages` 必须是非空数组，role 仅支持 system/user/assistant/tool。文本 content 可为字符串，或仅含 `{type:"text", text:string}` 的数组；混入图片、音频、文件块则拒绝。assistant 为工具调用时允许 content=null 或缺省，但必须携带合法 tool_calls 或本 profile 所需的 reasoning 历史；其他角色不以空 content 伪造有效输入。

工具定义只支持 function 类型；工具名、arguments 字符串、tool_call_id 按已验证结构保存。Router 不执行函数，不在流式 arguments 尚未结束时解析其 JSON，不为缺失 ID 自行生成值。用户提供的 schema 作为受总大小/深度限制的数据转发，不从 schema 读取文件或执行代码。

除前述必需结构外，M0 锁定的 profile 字段允许表是最终权限来源。例如 max_tokens/max_completion_tokens 两字段同传时拒绝，不能按 SDK 偶然覆盖顺序决定。未知供应商特有参数默认 400 `unsupported_parameter`，而不是先转发失败再删掉重试。非流式/流式共用一份允许字段表。

请求不被写入临时文件；不把源码、prompt 或工具 schema 内容放入诊断报告。

## A08. 身份与绑定生命周期

### A08.1 session 提取

接受以下请求头，HTTP 名称不区分大小写：`x-router-session`、`x-opencode-session`、`x-session-affinity`、`x-session-id`。同一个头出现多值，或多个有效别名值不一致，返回 `session_header_conflict`；不是简单按优先级静默忽略冲突。

有效值长度 1–256 bytes，只允许 ASCII `0x21`–`0x7E` 且不含逗号的值；不接受空白、控制字符或以逗号拼接的多值。缺失返回 `session_required`。不从 prompt 哈希、连接地址、Authorization 或“当天日期”猜测会话，也不每次生成随机会话来伪装支持缓存。

当前 OpenCode 仓库代码对自定义 provider 发送两个 session header，但这是代码观察，不是保证每个已安装版本都相同。M0 必须验证用户版本与辅助请求；不能把 provider ID 改成假冒 OpenCode 内置 provider 来获得特殊待遇。[SRC03]

### A08.2 哈希与上游标识

持久化键：`HMAC-SHA256(installation_secret, length-prefixed("opencode", local_model, raw_session_id))`。使用长度前缀避免拼接歧义。数据库保存完整十六进制 HMAC，TUI 通常显示前 12 字符，检测短前缀冲突时延长。

原始会话 ID 只存在于该请求的内存处理范围。Go 上游统一接收稳定的 HMAC 值作为 `x-opencode-session`，而非原始 ID；HMAC secret 在同一安装中持久化，确保重启后稳定。它不携带 prompt，不用来跨用户/跨机器共享缓存。

若原本用户直连 Go，改用 Router 的会话标识可能导致一次冷缓存；文档必须说明不保证复用切换前缓存。OpenRouter 的会话约束仅用于经 profile 验证的请求头；不擅自增加其他供应商的缓存字段。

### A08.3 原子初始化与过期

同一完整 session key 的首次绑定使用进程内按键互斥与 SQLite 唯一约束。唯一键为 `(session_hash, local_model)`，绑定记录包含 generation。两个并发首请求不能分别命中两条路线。

绑定在请求派发前落盘；失败的首个请求不会触发换路。现有绑定不能因 credentials 暂时不可用、上游 429 或时间跨界自动重选。

默认 24h 无活动且在途数为零时过期。新请求对过期绑定创建下一 generation，重新按当前时段选择。接收和完成时都更新活动时间；长请求在途期间不会过期。完成路径在同一个 session mutex 下先更新内存 last_activity，再减少在途数；持久化完成记录按 generation 匹配并用 MAX 更新活动时间。旧 generation 的迟到 completion 不得修改新绑定。TTL 判定取当前 generation 的内存/持久化活动时间最大值，不能等异步队列才更新空闲时间。运行中超时/计时使用单调时钟；持久化时间使用 UTC。系统时钟回退时年龄显示不为负，并发保护不依赖墙钟。

Core 启动后发现上次进程遗留 `inflight` 请求，标记 `interrupted`、提交状态 `unknown`，不重放。恢复事务记录 `recovered_at_ms`，但实际完成时间/duration 保持未知；清理排序以 COALESCE(finished_at_ms, recovered_at_ms) 为准。相应绑定的活动时间保守推进到本次恢复时刻，避免一次崩溃立即触发换路；这意味着恢复后的绑定可能多保留 24h。系统不能判断上游是否已计费，费用保持未知。

## A09. 时段计算与计价时点

Calendar 是纯函数：给定 UTC 时刻 → `peak` 或 `off_peak`。高峰为周一至周五 `[01:00,04:00)` 与 `[06:00,10:00)`；其余低峰。上游官方仓库明确了这些时段，本次抓取的部分公开网页缓存却仍是较早模型版本，所以采用带日期的来源记录而非永久常量。[SRC01]

周历不使用悉尼本地时间。用户本地时区只影响 TUI 的辅助显示，不参与路由。V1 不实现法定节假日/调休覆盖，除非后续上游明确公布且通过范围变更批准。

每次请求记录两个不同值：`binding_created_band` 与 `dispatch_band`。费用估算使用本次派发准备时刻的有效配置价格，而不是绑定创建时刻。为不引入一次额外数据库写，`dispatch_at` 定义为 credential 解析完成后、紧邻 Start 事务之前取得的 UTC instant；此时冻结 dispatch_band 与 price snapshot。它是本地派发接纳时间，不声称等于网卡发送时间或上游计费时刻。若排队/事务跨边界，最终账单仍可能不同。上游最终可能采用不同结算时点，UI 因此仍标为估算。`next_boundary_at` 来自同一个周历函数，避免显示逻辑与路由逻辑各写一套。

## A10. 静态凭据处理

只支持 `env` 和 `opencode`。这不是统一账号平台。

环境来源每个新请求读取所指定的进程环境变量；运行进程不会自动获得用户在另一个 shell 修改后的环境，需重启。OpenCode 来源每个新请求重新只读打开配置文件，最大 1 MiB，只解析指定条目的 `type` 与 `key`；只接受 `type=api`。不解析、导出或展示其他 OAuth 的 access/refresh 字段。[SRC02]

文件引用是用户显式配置的本地来源；程序不遍历 home、Codex、Claude Code、浏览器或系统 credential store。读操作不等于不接触其他 JSON bytes：整个小文件可能被读入内存，但应用只处理被授权条目，其他条目不进入业务对象、日志或返回值。

文件删除、被替换为 OAuth、JSON 损坏或条目缺失时，后续请求失败，不无限缓存此前 key。读到修改中不完整文件时至多再读一次本地文件；这不是上游请求重试。文件权限/属主/ACL 异常给出诊断并默认拒绝，不能通过自动 chmod 改用户文件权限。

`CredentialResolver` 返回仅在 Core 内使用的短生命周期字符串给对应适配器；不提供列出所有原始 secret 的接口。Go GC 环境下不声称能证明内存里零残留；通过不持久化、不记录、不长期缓存和缩短引用生命周期减少暴露。

## A11. 两个上游适配器

### A11.1 OpenCode Go

Endpoint 固定为 `https://opencode.ai/zen/go/v1/chat/completions`。用 Go API key 替换 Authorization，注入稳定 `x-opencode-session` 与真实产品 User-Agent，例如 `local-llm-router/0.1`。不得伪装成未经验证的官方客户端，也不能把普通非 coding 流量、账号轮换或额度绕过包装进本工具。[SRC01]

Go 对隐私和 ZDR 的安排由上游定义，可能随月份/模型改变。Router 的本地“不存内容”不等于所有上游永远不存内容，不将外部声明当作自己可保证的属性。

### A11.2 OpenRouter

Endpoint 固定为 `https://openrouter.ai/api/v1/chat/completions`。只用 OpenRouter key，不能把 Go key 或下游 data token 发过去。请求里的 provider 配置完全由 Router 生成：

```json
{
  "provider": {
    "only": ["deepinfra"],
    "allow_fallbacks": false,
    "require_parameters": true,
    "data_collection": "deny",
    "zdr": true,
    "max_price": {"prompt": 0.25, "completion": 0.75}
  }
}
```

示例数值是用户可配置的价格上限，不是市场报价。`only` 单元素和关闭 fallback 可以把路由限制到所选宿主；基础 slug 的范围必须按 OpenRouter 文档理解。上游若无满足隐私/价格/参数要求的 endpoint，返回失败，不自动降低要求。[SRC04]

价格上限不是总费用预算，也不是缓存价格、充值手续费、汇率或税费的完整上界。V1 没有每日支出硬限额；不因此展示“Budget protected”。

### A11.3 Header 隔离

采用可审计的 header allowlist。去除下游 Authorization、Cookie、Proxy-Authorization、Host、Connection、Connection 指定的 hop-by-hop 字段、Content-Length 和未经批准的内部 header；重新设置 Host、Content-Type 与对应上游 auth。不转发用户传入的幂等 header 作为 POST 自动重试依据。

TLS 校验必须开启；HTTP 3xx 不跟随。收到重定向作为错误返回，不能把密钥带到 Location 指向的新主机。每个 target 只拥有自己的凭据和传输配置。

## A12. Wire Profile 与“透明”的准确含义

**OpenAI-compatible 不等于协议完全相同。** 尤其 reasoning 的字段、tool-call 分片、usage 位置和错误事件可能不同。V1 使用两个明确、经 M0 fixture 验证的 wire profile，不声称任意 SDK 与任意模型都能零转换。[SRC10、SRC11]

### A12.1 本地 wire 契约

普通内容使用 `content`，思考文本使用 `reasoning_content`，工具调用使用标准 `tool_calls` 与原始 ID。V1 不提供自由的 reasoning effort 设置面板；采用 M0 固定并验证过的 coding profile，不能为了通过测试偷偷关闭思考或删掉工具历史。

Go profile 在字段一致时直接保留。OpenRouter profile 若返回 `reasoning` 字符串，可将其映射到本地 `reasoning_content`；不得拼进 `content`。原始 `reasoning_details` 和其他已知必要字段保留，历史请求采用该 profile 验证过的回传方式。[SRC10]

若上游要求签名/加密的 reasoning 历史，而选定 OpenCode 版本无法无损往返这些字段，该 profile 不合格，M0 阻塞。不能自行伪造 `reasoning_details`、假设丢弃无害或扩展成未批准的通用协议转换器。

### A12.2 转发保证

没有需要改写的事件走字节保持路径；仅 profile 声明的字段需要转换时按 SSE event 重编码。因而产品承诺**语义保持和有界延迟**，不笼统承诺全链路字节完全相同。

任何映射都必须有输入/输出 fixture、流式和非流式测试、两轮 tool-result 往返证明。fixture 使用合成内容，当前用户的代码和凭据不得被采集。M0 决定实际可用的字段组合，不是运行时猜测上游类型。

## A13. 请求状态机、错误和零重试

```text
received → validated → bound → inflight → streaming → completed
                  └─ rejected            ├─ failed
                                         ├─ cancelled
                                         └─ interrupted（下次启动时恢复标记）
```

每次入站产生新的 `request_id`。OpenCode 同一 user message 可能引发多次模型调用，因此不能用 `x-opencode-request` 当作唯一账单请求键或自动幂等键。

`downstream_committed` 在尝试写出最终 HTTP status/header 之前置位；第一次 body 写入、SSE 注释、reasoning delta 或 tool delta 都不晚于这个边界。它不是“首个可见正文 token”才成立。非流式也使用相同语义。

V1 每个请求只调用一次应用层上游 `RoundTrip`。不使用自动 retry SDK；POST 不带可重放 GetBody/幂等配置；不做跨 target 重试。底层在未发送应用请求前的 TCP 建连内部处理不作为一个新模型请求，但测试必须证明不会发出第二份已接纳的 HTTP body。[SRC08]

| 情况 | 本地对客户端的行为 | 记录 |
|---|---|---|
| 本地 auth 失败 | 401，不联系上游 | 安全计数，不存 body |
| session/协议不支持 | 400，不联系上游 | 安全错误类别 |
| 无匹配模型 | 404，不联系上游 | `unknown_model` |
| 目标 credential 不可用 | 503 | `credential_unavailable` |
| 上游鉴权失败 | 502，安全错误消息 | `upstream_auth_failed`，不暴露 key |
| 上游 429 | 429，可保留合法 Retry-After | `upstream_rate_limited`，不自动派发 |
| DNS/TLS/连接失败 | 502 | `upstream_connect_failed` |
| 首字节/流空闲超时 | 提交前 504；提交后断流 | `upstream_timeout` |
| 上游 5xx | 502 或明确映射后的 503 | `upstream_unavailable` |
| SSE 已开始后出错 | 保留已收到事件并终止，不伪造正常结束 | `stream_failed` |
| 客户端取消 | 取消上游 context 并关闭 body | `cancelled` |

错误响应使用稳定 code、脱敏 message 与 request_id，不直接反射上游可能包含 prompt 的错误全文。SSE 正常 `[DONE]` 只在收到有效正常终止时透传；不能用它掩盖中断。上游可能有自身执行或计费重试，所以本地最多一次派发不等于端到端 exactly-once 计费/工具执行。

## A14. SSE、取消、超时与资源限制

使用有界事件解析器而不是默认 64 KiB 限制的逐行 Scanner。必须处理 LF/CRLF、多行 data、注释、任意 TCP 分片、UTF-8 多字节拆分、多个事件同 chunk、`[DONE]`、usage-only event 和上游 error event。[SRC11]

profile 不需要变换时可以边复制边提取元数据；需要变换时最多缓存一个事件。工具 arguments 的分片只转发，不尝试在每一片 JSON.parse，也不在 Router 执行工具。客户端断开时 `Request.Context()` 传播到上游；先关闭上游 body，再释放并发槽位。[SRC08]

| 限制 | V1 默认值 | 超出/触发行为 |
|---|---:|---|
| 并发模型请求 | 8 | 429 `router_busy`，不在内存无限排队 |
| 请求体 | 8 MiB | 413；入站验证失败不收费 |
| 请求头 | 32 KiB | 拒绝 |
| JSON 嵌套 | 64 层 | 400 |
| 单 SSE event | 1 MiB | 终止该流，记录明确错误，无重放 |
| 非流式响应缓冲 | 32 MiB | 提交前报上游响应超限 |
| 传输复制 buffer | 64 KiB/流 | 不随总输出线性增长 |
| 入站读 header | 10s | 关闭 |
| 入站 body 读取 | 30s | 408 |
| 上游 dial / TLS | 10s / 10s | 502 |
| 上游 response header / 首个字节 | 180s / 180s | 504 或断流 |
| 已开始流无任何字节 | 180s | 取消并记录 timeout |
| 单次总时长 | 60min | 取消；不自动延长为后台任务 |
| 每次下游写阻塞 | 30s | 取消，避免慢客户端无限占用 |
| control SSE 订阅者 | 4 | 新订阅 429 |

不能给长 SSE 设置一个很短的全局 `WriteTimeout`；使用每次写 deadline 与 request context。keep-alive 字节可以重置 idle 计时，但不改变总时长上限。不承诺超大上游理论 context 或输出上限在 V1 全部可用；以上资源边界是产品限制。

## A15. SQLite 与故障恢复

### A15.1 三张表

`schema_migrations(version, applied_at_ms, checksum)`；`session_bindings`；`request_records`。V1 不新增 provider-health、quota、price-catalog 或 OAuth 表。

| session_bindings 字段 | 类型/意义 |
|---|---|
| session_hash + local_model | 组合主键 |
| generation | 绑定代次；空闲过期重新绑定时加一 |
| target_id / target_fingerprint | 实际逻辑目标与配置身份 |
| created_band | 建立绑定时的时段 |
| created_at_ms / last_activity_at_ms | UTC 毫秒 |

| request_records 字段 | 类型/意义 |
|---|---|
| request_id | 唯一本地 ID |
| session_hash / binding_generation | 追溯实际绑定 |
| local_model / target_id / upstream_model | 请求时的映射快照 |
| target_fingerprint / config_revision | 避免配置更新后歪曲历史 |
| decision_reason / dispatch_band | 原因及本次时段 |
| started_at_ms / dispatch_at_ms / first_byte_at_ms / finished_at_ms / recovered_at_ms | UTC 时间；恢复时间不冒充真实完成时间；可空字段不伪填 |
| duration_ms / ttft_ms | 单调时钟测量；TTFT 只在可识别文本/reasoning 时计算 |
| status / upstream_status / error_code | 脱敏结果 |
| downstream_commit_state | no / yes / unknown |
| prompt_tokens / cached_tokens / output_tokens | 可空整数 |
| usage_state | complete / partial / missing / invalid |
| estimated_usd_nano / price_revision / cost_kind | 可空纳美元；估算来源 |

不存消息正文、工具名/参数、用户目录、原始 session/header、完整上游响应或凭据。

### A15.2 事务与写入顺序

启用 WAL、`foreign_keys=ON`、有限 busy timeout；打开数据库时校验版本。WAL 允许读写并行但并非多个 writer 无限制并行；SQLite 文件和 sidecar 只能由 Core 管理。[SRC09、SRC13]

派发前事务完成绑定 get-or-create、活动时间更新和 inflight 请求记录。事务失败时不联系上游。完成元数据经有界 1024 项队列交给单 writer；队列满或完成记录落盘失败时置锁存的 `telemetry_degraded=true`。现有流继续结束，不重放；遗留 inflight 不冒充成功。此后新模型请求返回 503 `telemetry_unavailable`，直到用户重启 Core 并成功恢复数据库。控制面仍可读取故障状态。采取暂停接纳而非无限继续，是为了防止未落盘完成记录无限累积和费用被长期漏算；不增加自动自愈管理器。

不要每个 token 写 DB。每次请求一次开始、一次完成即可；快照读取用短事务，不持有锁跨网络转发。

### A15.3 保留与维护

默认只保留最近 14 天且最多 50,000 条终态请求（completed/failed/cancelled/interrupted），清理以 1,000 行小批执行；不会删除当前在途请求。过期绑定可清理，但不因为历史请求清理立即重路由活动绑定。绑定表以 10,000 个记录为保护上限，先清过期记录；仍超限拒绝新会话，不逐出有效绑定。

SQLite/WAL 空间不等于行数，不能把这些设置宣称硬盘大小硬上限。不在请求路径做完整 VACUUM；磁盘满和损坏要明确报错。V1 不提供在线备份接口；手工备份前正常停止 Core，完成 checkpoint 后复制，不只复制运行中的 `.db` 而遗漏 WAL。[SRC13]

### A15.4 升级

启动先取得实例锁，再检查 schema。向前迁移按事务和 checksum 执行；失败保留旧文件并拒绝启动，不删除重建。旧版本遇到更新 schema 明确拒绝打开。不提供自动 downgrade；恢复用升级前停机备份。

## A16. 用量与费用估算

统一定义 `P = prompt_tokens（含已缓存部分）`，`C = cached_tokens`，`O = output_tokens`。满足 `0 ≤ C ≤ P`。输出 token 已包含的 reasoning 用量不再重复相加。两个 adapter 必须用 fixtures 证明本次字段语义；不能直接把任意同名字段相加。[SRC10、SRC11]

有完整可用单价与计数时：

```text
estimate_USD = ((P - C) × uncached_input_rate
              + C × cached_input_rate
              + O × output_rate) / 1,000,000
```

单价用十进制字符串，计算用 `math/big.Rat` 或等价精确算术；最后只舍入一次到纳美元整数，展示时才按小数格式化。JSON 对金额返回十进制字符串，避免 TypeScript 浮点精度误导。

缓存数缺失不能当 0。计数为 partial/missing/invalid 或单价不存在/过期时，估算为 null，显示 `N/A` 与原因。没有本地 tokenizer，所以不编造“精确估计的 tokens”。仅统计这个 Router 看见的请求，不包含用户直接使用 OpenCode 的其他请求。

价格是可选的人工快照，有 `verified_on`、`valid_days` 和 revision；默认有效期 7 天。使用请求派发时的价格副本计算，历史金额不会因后续修改单价重算。没有价格时路线仍可运行，但不能显示节省金额；OpenRouter 的请求级 max_price 仍独立生效。

TUI 必须分别展示：`Go 用量估算（USD equivalent）`、`OpenRouter 推理费用估算（USD）`，并各自列出未知请求数。两者不能合并成“今日总花费”。汇总扫描所有保留的请求，而非只算界面显示的 50 条；固定标识 `coverage=retained_records`。如果当天记录已被 50,000 条上限清理，当前金额不是完整当天消费；界面始终写明“本地保留记录汇总”，不新增完整账单/聚合表来绕过范围限制。充值手续费、税费、汇率、优惠和 Go 自动余额续用不在估算中。

## A17. 最小控制面契约

控制 API 需要 control token，不接受 data token。只读，无凭据修改、无 session unpin、无 service stop。

| 方法与路径 | 内容 |
|---|---|
| `GET /api/v1/snapshot` | 当前脱敏快照 |
| `GET /api/v1/events` | SSE，发送最新完整快照；非持久化事件日志 |

### A17.1 完整空态示例

空请求集不等于空配置。以下示例未发生任何模型请求，但所有稳定字段仍存在；值为合成示例，不能被当成 live 检测结果。

```json
{
  "api_version": 1,
  "server_epoch": "11111111-1111-4111-8111-111111111111",
  "sequence": "42",
  "generated_at": "2026-09-20T12:00:00Z",
  "config_revision": "example-config-revision",
  "data_state": "ready",
  "status": {
    "ready": true,
    "telemetry_degraded": false,
    "pricing_band": "off_peak",
    "next_boundary_at": "2026-09-21T01:00:00Z",
    "new_session_target": "opencode-go",
    "inflight_requests": 0
  },
  "settings": {
    "config_path": "/example/config.toml",
    "data_addr": "127.0.0.1:8787",
    "control_addr": "127.0.0.1:8788",
    "local_model": "deepseek-auto",
    "calendar_timezone": "UTC",
    "peak_weekdays": ["mon", "tue", "wed", "thu", "fri"],
    "peak_windows": ["01:00-04:00", "06:00-10:00"],
    "session_idle_ttl_seconds": 86400,
    "targets": [
      {
        "target_id": "opencode-go",
        "model_id": "deepseek-v4.1-flash",
        "provider_slug": null,
        "credential_source": "env",
        "credential_state": "not_checked",
        "credential_checked_at": null,
        "price_state": "missing"
      },
      {
        "target_id": "openrouter",
        "model_id": "deepseek/deepseek-v4.1-flash",
        "provider_slug": "deepinfra",
        "credential_source": "env",
        "credential_state": "not_checked",
        "credential_checked_at": null,
        "price_state": "missing"
      }
    ]
  },
  "sessions": [],
  "recent_requests": [],
  "counts": {"sessions_total": 0, "requests_retained_total": 0},
  "usage_today_utc": {
    "day": "2026-09-20",
    "coverage": "retained_records",
    "go_quota_equivalent": {"known_estimate_usd": "0", "known_count": 0, "unknown_count": 0},
    "openrouter_inference": {"known_estimate_usd": "0", "known_count": 0, "unknown_count": 0}
  },
  "truncated": {"sessions": false, "requests": false}
}
```

### A17.2 DTO 的确定字段

所有 timestamps 为 UTC RFC3339；token/count/duration 在 JS 安全整数范围内，否则相应值标未知，不截断；sequence 和金额使用字符串。任何路径/名称/错误文本先做终端控制字符清洗。JSON 未知附加字段可由客户端忽略，但已声明必需字段不能消失。

| 对象 | 必需字段和语义 |
|---|---|
| envelope | A17.1 的所有顶层字段；api_version 为 1，epoch 为每次启动 UUID，sequence 为非负十进制字符串 |
| status | ready、telemetry_degraded、pricing_band、next_boundary_at、new_session_target、inflight_requests；ready 指本地可接纳，不代表已验证所有上游 |
| settings | 完整配置投影，targets 恰好两项；不返回 API key、凭据文件路径、env 变量值或 OAuth 类型内容 |
| target | target_id/model_id/provider_slug/credential_source/credential_state/credential_checked_at/price_state；Go 的 provider_slug=null |
| credential_state | not_checked / locally_available / unavailable；反映本进程最近一次读取结果，并带时间，不能显示“官方已登录” |
| price_state | 对当前 dispatch_band 为 missing / valid / stale / not_yet_valid；语法非法的 section 不能进入运行态 |
| session 项 | session_hash（完整 HMAC）、generation、target_id、created_band、created_at、last_activity_at、idle_seconds、inflight_requests、last_request_band、last_result；后两项没有记录时为 null；UI 自行显示短哈希 |
| recent_request 项 | request_id、session_hash、binding_generation、target_id、upstream_model、decision_reason、dispatch_band、started_at、dispatch_at、finished_at、first_byte_at、duration_ms、ttft_ms、status、error_code、commit_state、usage、estimated_usd、cost_kind、price_revision |
| recent_request.usage | prompt_tokens/cached_tokens/output_tokens 为 nullable integer；state 为 complete/partial/missing/invalid |
| counts | sessions_total、requests_retained_total；仅整个保留数据库范围，不称终生请求数 |
| usage_today_utc | day、coverage；两个固定分组，每组 known_estimate_usd/known_count/unknown_count；known_estimate_usd 只累计可估金额，不把 unknown 部分当零 |
| truncated | sessions 表示 total 超过已加载数；requests 表示保留请求超过 recent_requests 长度，不表示官方账单数据完整性 |

`last_result` 是稳定 status/error code，不返回上游错误全文。`cost_kind` 固定 go_quota_equivalent 或 openrouter_inference；estimated_usd 为可空十进制字符串。只收到一个请求且其 usage 缺失时，分组必须显示 unknown_count=1，不能渲染“总费用 $0”。空请求集 known_count=unknown_count=0 才属于真空态。

单次读取数据库最多 500ms；超时/失败时 `data_state=unavailable`，sessions/recent_requests 空数组、counts 的两个值为 null、usage_today_utc 为 null；status 与完整 settings 仍返回，并标 ready=false/telemetry_degraded=true。不得用空数组加全零统计冒充查询成功。已显示的旧快照可以由 TUI 保留，但明确标出数据不可用。

### A17.3 有界发布与重连

数据集上限为 100 个最近绑定、50 次最近请求；排序分别按 last_activity_at、started_at 降序，再以唯一键确定并列顺序。响应整体最多 512 KiB，配置路径最多 4096 字符，其他展示字符串最多 256；超出时拒绝配置或返回安全错误，不能截断 session 主键再当唯一身份。

每秒最多生成/发布一次最新快照，空闲时也发送心跳快照，不按 token 发事件，不重叠执行快照查询。REST 返回最近生成快照，首次就绪前 503；不因反复刷新放大 DB 查询。SSE 使用 `event: snapshot`，每条都可独立替换状态，序号每生成一份快照递增。最多 4 订阅者，每个只保留最新一份；写阻塞超过 5s 断开，不阻塞数据面。

不提供 Last-Event-ID 持久回放。客户端首次连接先取 REST，再开 SSE；SSE 建连立即发送最近完整快照，避免两次连接之间丢状态。相同 epoch 只接受更大 sequence；不同时重置。每次连接还有本地 generation，旧连接的迟到响应/event 直接丢弃，不能把旧 epoch 当新 Core 接受。未知 event 忽略；api_version 不兼容显示 Incompatible。

## A18. TUI 完整交互约束

### A18.1 布局和内容

采用顶部状态区、中间当前视图区、底部快捷键区。界面没有 chat input，没有供应商市场，也没有“自动优化”按钮。字体和配色依赖终端，使用少量语义颜色并始终辅以文字状态。

Overview 首屏必须回答：服务是否正在接收请求？现在是什么时段？新会话去哪？已经固定的会话去哪？有没有未知用量或失败？费用分列。最近请求显示短 session、目标、开始时段、首字节/总时长和状态；没有内容预览。

Sessions 使用固定列优先级：session、target、idle、inflight、last result。窄窗口隐藏次要列，不截断目标/状态的区别。详情展示 binding generation、建立时段与当前时段；不提供修改按钮。

Settings 只读。显示“Configured source: OpenCode API key / Environment”，不显示 key 前缀、suffix 或 token expiry，不把“读到了 key”当作“上游鉴权已验证”。状态只区分 not_checked、locally_available（带最近读取时间）、unavailable。`doctor --live` 的结果单独显示在该命令输出中，不通过一个不存在的写控制接口塞回 TUI，不增加永久 live-verified 状态表。

### A18.2 连接状态

启动为 Connecting；取到有效快照后 Connected；超过 5s 没有新快照或连接断开，显示 Disconnected/Reconnecting，保留最后快照并标注时间。重连退避 1s、2s、4s、上限 10s，加入小幅抖动；这个重试只用于只读 control 连接，不是模型请求重试。

错误 token 为 Authentication required；不反复高频重连。API major 不匹配为 Incompatible。Core 不运行时显示具体启动命令，不悄悄创建后台进程。

### A18.3 键盘、尺寸和隐私

键盘映射以 Scope S07 为准。焦点明确；搜索输入不能触发全局退出。80×24 可使用；更小显示 Resize needed。ANSI 控制码、终端 escape 和不可打印字符必须被清洗后再显示，避免 provider 错误文本造成终端注入。

日志只用内置短错误信息，不把原始控制面 JSON 或请求内容 dump 到 terminal。TUI 错误退出时恢复终端模式；双击 Ctrl+C 可以紧急退出 TUI，但不杀 Core。

## A19. 平台、文件权限和生命周期

默认 Router 自有路径：

| 平台 | 配置 | 状态/本地 token |
|---|---|---|
| macOS | `~/Library/Application Support/LocalLLMRouter/config.toml` | 同目录的 `state/` |
| Linux | `$XDG_CONFIG_HOME/local-llm-router/config.toml`，缺省 `~/.config/…` | `$XDG_STATE_HOME/local-llm-router/`，缺省 `~/.local/state/…` |
| Windows | `%APPDATA%\LocalLLMRouter\config.toml` | `%LOCALAPPDATA%\LocalLLMRouter\state\` |

上表是本项目设计约定，不假定 OpenCode 使用相同路径。所有路径使用 OS API / filepath，不用 shell 拼接。支持 `--config` 与 `--state-dir` 显式覆盖，路径含空格、中文要通过测试。

state 中有数据库、锁文件、独立 `data-token`、`control-token` 和 `session-hmac-key`。三类随机值分别生成，不复用。全新 state 才允许生成三者；已有数据库而任一 secret 缺失时，init/serve 必须报 `state_secret_missing`，不得自动生成新 HMAC key 使全部会话身份悄悄变化。损坏状态的恢复由用户明确处理，不以内置修复动作重置账号或历史。Unix 私有目录 0700、secret 文件 0600；Windows 使用只授权当前用户及必要系统主体的 DACL，不能用 chmod 0600 声称已安全。

文件锁在进程结束后由 OS 释放。残留 lock 文件本身不代表活进程，不通过仅比较 PID 删除锁或杀进程。Windows/Unix 锁实现分别测试。

正常停止：不接收新请求 → 最多等待 30s 既有请求 → 超时取消上游 → 尽力 flush 元数据 → 关闭 DB/监听与锁。Windows 不依赖 SIGHUP；配置重载未实现。没有自动更新、无 root 要求、无系统级服务注册。

## A20. 安全模型

威胁模型涵盖本机其他低权限用户、恶意网页向 localhost 发请求、误配 endpoint、日志泄漏和恶意返回文本。不宣称能防御已完全控制同一 OS 用户或管理员权限的恶意进程。

data/control 均只 bind IPv4 `127.0.0.1`，不允许 `0.0.0.0`。Host 只接受实际监听 loopback host:port；默认拒绝带 Origin 的浏览器请求；不开放 CORS。data/control 使用不同 32-byte 随机 bearer token、恒定时间比较；token 不放 URL query 或日志。healthz 也校验 Host/Origin。

因为 TUI 是可信本地进程，它可以读取自己的 control token；这不等于授予它读取上游 credential 的能力。控制面不返回 secret 值、完整 auth 路径内容、原始 header/body 或 OAuth 元数据。

禁止 HTTP CONNECT、任意目标转发、跨用户 credential sharing、自动轮换账号规避限制。OAuth、账户权限与服务使用条件的研究不属于 V1 实现。远程使用/SSH 隧道也不作为这一版产品功能或默认配置。

## A21. CLI 契约

| 命令 | 行为 | 是否联系付费上游 |
|---|---|---|
| `router init` | 创建自己的配置模板与私有 token；已有文件不覆盖 | 否 |
| `router config check` | schema/语义校验；输出明确错误 | 否 |
| `router doctor` | 版本、路径、权限、凭据来源、本地接口诊断 | 否 |
| `router doctor --live` | 用户明确触发的两目标小额探测；标出潜在消费 | 是 |
| `router serve` | 前台 Core | 按用户模型请求 |
| `router status --json` | 读取 snapshot | 否 |
| `router integrate opencode --print` | 输出配置片段；不修改 OpenCode 文件 | 否 |
| `router version` | 打印 Core 版本与 build metadata | 否 |

`doctor --live` 只发送内置非敏感测试内容；不从用户仓库抽取文件。CI 永不自动启用它。探测失败不更换供应商或把用户现有 auth 删掉重建。

init 不能自动认领用户已有凭据；生成模板使用环境变量引用以及空的 `provider_slug`，因此用户选择托管方之前 `config check` 会给出可操作的配置错误。A06 的完整示例与 init 的待配置模板是不同产物，测试不得混淆。缺配置/凭据时退出非零，错误包含下一步说明但不要求提交 secret。OpenCode 配置输出中本地 API key 以文件引用表达，不能把真实 token 印在示例/日志中。[SRC14]

## A22. 验证与发布

单元测试使用 fake clock；HTTP 集成使用 `httptest` + 合成 SSE；身份与存储用临时目录；平台测试在原生 macOS/Linux/Windows runner；TUI 使用 renderer/PTY 和真实终端抽检。不要求安装 Rust，也不把 bash 作为 Windows 跑测试的必要前置。

每次小改动只跑对应包与快速集成；全套、race、fuzz、平台打包和 live probe 分开。不得用一个每次跑很久的 run_all 脚本作为唯一验证入口。付费 smoke 需要显式操作，不能成为 PR/普通 test 的隐式 side effect。

发布包包含 Core、TUI、必要 native 资源、许可证和构建信息。用户无 Bun/Node 时能启动；不为了“单文件”宣传而漏打原生库。[SRC05、SRC07]

macOS arm64 为首个目标；Linux/Windows amd64 先预览，未实测的 OS/CPU/终端组合不宣传正式支持。签名/公证/包管理器上架不作为 MVP 必须，但未签名产物的系统提示需明确记录。没有任何本次文档生成行为可被记为这些测试已通过。

## A23. 决策记录：本次与早期讨论的差异

| 决策 | 采用 | 不采用/原因 |
|---|---|---|
| D01 产品范围 | 两目标时段路由 | 通用 CLI 管理；偏离最初需求 |
| D02 认证 | env + 显式只读 OpenCode API key | OAuth/refresh owner；复杂且外部契约不足 |
| D03 TUI | 独立只读 HTTP 客户端 | TUI 直接 SQLite；破坏边界 |
| D04 控制面 | 两个只读 endpoint | 大型 REST 管理 API、事件回放和 SDK 平台 |
| D05 可靠性 | 零自动重试、错误可解释 | 半成品跨供应商 fallback |
| D06 会话 | 24h idle binding | 每请求按时间跳转；破坏上下文/缓存 |
| D07 价格 | 可选人工快照、费用分列 | 剩余额度、最便宜宿主、保证节省 |
| D08 配置 | 修改后重启 | 热重载/设置编辑器及并发配置事务 |
| D09 平台 | 核心跨 OS；三平台原生测试前置 | V1 三套后台服务安装器 |
| D10 存储 | 两业务表、一个迁移表 | 大型 telemetry/health/catalog 数据模型 |

## A24. M0 外部验证登记与失败处理

| 项目 | 必须取得的证据 | 失败处理 |
|---|---|---|
| OpenCode session | 用户安装版本的 main/辅助模型请求合成抓取 | 选择实际支持版本；不猜 session |
| 模型映射 | 两端 `/models` 或官方目录结果与 ID | 不发布无效映射 |
| reasoning/tool 往返 | 同一工具循环两回合，SSE 与非流式 fixture | 修订 profile；不能静默关闭功能 |
| OpenRouter 宿主 | 允许 slug、支持参数、隐私与价格 cap 的响应 | 用户选择另一个经验证宿主；无自动 fallback |
| Go 当前费率/时段 | 官方页面/仓库与用户 console 的核对日期 | 缺数据时只做路由，不给精确金额 |
| Bun/OpenTUI 分发 | 三 OS 原生构建/装载和隔离 PATH 启动 | 对应平台留为未验证，不承诺支持 |
| 最低 OS | 已锁定依赖最低要求 + 实机/VM验证 | 发布说明按实测收窄 |

M0 是兼容性探针，不是已经完成的验证报告。既有聊天中对当前价格、某个平台“完全没问题”、所有 API-key provider 都可用、OAuth 可短期借用的泛化描述均不作为实施证据。

## A25. 外部依据与核查记录

以下均在 2026-09-20 查询。网页和 dev 分支会变化，执行者应保留自己验证时的精确版本。代码 blob hash 不是仓库 commit hash。

| 来源 | 标题/用途 | 可复核地址及状态 |
|---|---|---|
| SRC01 | OpenCode 官方 Go 文档源：API-key 流程、coding-client 要求、峰谷时段与阶段性额度 | `https://github.com/anomalyco/opencode/blob/dev/packages/web/src/content/docs/go.mdx`；本次读取 blob `f8d36bb7a4e5ceb6861a7fdd6ff5020cb4c6b0ca`。该源列出 01–04/06–10 UTC weekday 时段；不将活动额度写入路由逻辑 |
| SRC02 | OpenCode Auth 类型与文件处理 | `https://github.com/anomalyco/opencode/blob/dev/packages/opencode/src/auth/index.ts`；blob `a133e88498d5b2c3b274f3e7eb7a1d63f59a7851`；API/OAuth 区分是兼容读取依据，不是公开 credential-broker 契约 |
| SRC03 | OpenCode 请求头生成 | `https://github.com/anomalyco/opencode/blob/dev/packages/opencode/src/session/llm/request.ts`；blob `e000d6ca49b5f9792cc6ddc30ef25e523a33e9c4`；自定义 provider 有 session affinity header，仍需用户版本探针 |
| SRC04 | OpenRouter Provider Routing | `https://openrouter.ai/docs/guides/routing/provider-selection`；核查 only、allow_fallbacks、require_parameters、zdr、max_price 与 base slug 匹配；不能据此保证固定物理后端 |
| SRC05 | OpenTUI 官方仓库 | `https://github.com/anomalyco/opentui`；TypeScript renderer、Solid 集成、Bun/native 构建要求；库在发展中 |
| SRC06 | OpenCode TUI package | `https://github.com/anomalyco/opencode/blob/dev/packages/tui/package.json`；当前会话前段曾读取 TypeScript/Solid/OpenTUI 依赖；M0 再锁实际使用的版本 |
| SRC07 | Bun executable 分发与安装要求 | `https://bun.sh/docs/bundler/executables`；`https://bun.sh/docs/installation`；支持跨平台产物不等于所有原生依赖已经验证 |
| SRC08 | Go net/http 文档 | `https://pkg.go.dev/net/http`；context、transport、响应写入与 stream 处理的基础 |
| SRC09 | modernc.org/sqlite | `https://pkg.go.dev/modernc.org/sqlite`；CGo-free、平台列表、libc 版本配套说明 |
| SRC10 | OpenRouter reasoning tokens | `https://openrouter.ai/docs/guides/best-practices/reasoning-tokens`；reasoning_details 有流式/非流式位置与历史回传要求 |
| SRC11 | OpenRouter streaming | `https://openrouter.ai/docs/api/reference/streaming`；SSE、注释与错误处理 |
| SRC12 | OpenRouter 模型目录 | `https://openrouter.ai/deepseek`；`https://openrouter.ai/deepseek/deepseek-v4.1-flash-20260910/`；仅支持候选模型存在的判断，未取得用户所选宿主完整 live 证据 |
| SRC13 | SQLite WAL | `https://www.sqlite.org/wal.html`；并发与备份 sidecar 注意事项 |
| SRC14 | OpenCode providers/config | `https://opencode.ai/docs/providers/`；自定义兼容 provider、baseURL 与 credential 引用；具体示例由 M0 的已测 profile 输出 |

本次观察到 OpenCode 发布网页缓存和官方仓库 Go 文档内容不同；DeepSeek pricing 页面部分请求超时，另一路径回到较早版本内容。因此不把旧网页中的价格、法定假日规则或模型名称当作当前生产默认事实。日历初始值以 SRC01 的已读取文本为依据，实际接入仍需 M0 核对。此不确定性不影响 Go + OpenTUI 的模块边界，但影响上线的参数与金额显示。
