# 上游热切换设计（同一模型、多个服务商）

- 版本：R1.2 · 2026-10-08
- 状态：五段设计已在对话中逐段确认。R1.1 吸收了审阅实施计划时用户确认的七处修订，R1.2 吸收了 Task 2 复审后用户确认的三处配置校验补充（见文末"修订记录"）。
- 基线：分支 `feature/config-driven-endpoints`（工作区 `model-router-config-driven-endpoints`）。2026-10-07 实测：`go build ./...` 通过，`go test ./internal/...` 全部通过。该分支有大量未提交改动；实施开始前需要先把它们提交到该分支，何时提交由用户决定。
- 与旧文档的关系：下列内容被本文取代，其余旧文档保留为历史记录；有冲突时以本文为准。
  - `2026-09-20-llm-router-architecture-design.md`：不变量 3（时段切换不修改绑定）、A06.3 与 D08（修改配置后重启才生效）、A17（控制面只读）、A08.3（24 小时空闲过期）。
  - `2026-10-05-config-driven-endpoints-design.md`：§3 的 TOML 结构（独立的 models/offerings 表、endpoint 固定 offering）、§8 的 pinning 与变更规则、"切换需重启"、"不增加管理 API"。
  - `2026-10-04-modular-provider-model-endpoint-design.md`：整份（shadow registry）。

## 1. 目标

在不停止任何正在进行的 OpenCode 会话、不重启 router、不修改 OpenCode 配置的前提下，把一个入口的上游从一个服务商切换到另一个服务商。这个切换操作也是以后高低峰自动切换要调用的同一个操作。

### 1.1 成功标准

在一个 OpenCode 会话进行中执行一次 `router use <服务商>` 后：

1. 正在输出的回答不中断，完整地从旧上游收完；
2. 这个会话当前这一轮剩下的请求仍发往旧上游；从下一条用户消息开始发往新上游，且不报错；
3. 不需要新建 OpenCode 会话，不需要重启 router 或 OpenCode；
4. 每个请求实际去了哪个服务商、命中了多少缓存，可以在日志、`router status` 和 TUI 中看到；
5. 切换后，每个会话只有切过去后的第一个请求没有命中缓存。

### 1.2 第一版范围

做：

- 服务商配置采用 opencode.json 的结构；协议类型只实现 `openai-compatible`，即 DeepSeek 支持的 Chat Completions 结构（messages、tools、流式、`reasoning_content`、`reasoning_effort`、usage）。
- 一个入口可以声明多个可互相切换的上游，它们必须是同一个模型（由用户声明）。
- `router use` 热切换，按"轮"生效；切换结果持久化，重启后保留。
- 上游错误透传、每请求一行日志、缓存命中统计。

不做（以后单独设计）：

- 高低峰自动切换（届时作为按时间调用 §7.5 切换函数的触发器）；
- 出错自动切换、自动重试、熔断；
- 跨模型家族切换（带签名 reasoning 的历史清理）；
- 配置热加载（`router reload`）；
- 在 TUI 中切换（第一版 TUI 只读显示）；
- 费用估算；
- 其他协议类型（Anthropic Messages、OpenAI Responses、Gemini）。

## 2. 关键决定

| # | 决定 | 理由 |
|---|---|---|
| D1 | 切换在请求之间生效，并按"轮"粘滞：同一轮留在原上游，新一轮跟随当前选择 | Chat Completions 无状态，每个请求都带完整历史，换上游对客户端无感；同一轮内不换上游，可以保住这一轮的缓存和 reasoning 连续性 |
| D2 | 轮次只按"最后一条消息的角色"判断 | 协议规定工具结果以 `tool` 消息紧跟在 tool_calls 之后发回，以 `tool` 结尾的请求只可能是本轮在继续；不依赖时间或内容猜测 |
| D3 | router 对历史的改写必须是确定性的 | 上游缓存按请求前缀命中；同一会话的每个请求必须得到完全相同的改写，否则后续请求前缀对不上，缓存大面积失效 |
| D4 | 服务商清单写在 TOML，当前选择存在 SQLite | 切换不改写用户的文件；当前选择跨重启保留；以后的定时器和 TUI 调用同一个函数 |
| D5 | 服务商结构通用化，差异用 `headers`、`body`、`reasoning_field` 三个开关表达 | 接入新服务商只写配置、不写代码；删除 Go 和 OpenRouter 的专用 profile |
| D6 | 不做任何由出错触发的切换 | 保持"每个入站请求至多一次上游派发、零自动重试"；切换只由用户（以后加上日历）显式触发 |
| D7 | 不兼容任何旧配置、旧数据库 | 用户没有运行过任何旧版本；删除 V1 模式和 shadow registry，存储迁移历史重写为一份全新的初始 schema |

### 2.1 保留的不变量

- 每个入站模型请求至多一次应用层上游派发；没有自动重试，没有跨上游 fallback。
- 只解析被选中服务商的密钥；密钥不进入数据库、日志、错误信息、快照、TUI，也不会发给其他服务商。
- 数据库和日志不保存消息内容、工具参数、原始会话 ID。
- data 与 control 只监听 `127.0.0.1`；data token 与 control token 分离；校验 Host/Origin；不开放 CORS。
- TUI 退出不影响 Core；Core 是会话和用量数据的唯一来源。
- 打包后的程序运行时不依赖 Bun、Node 或 Go。

### 2.2 改变的不变量

- 会话固定 → 按轮粘滞、跟随当前选择（D1）。
- "配置只在启动时读取" → 服务商清单仍只在启动时读取；当前选择可以在运行时切换。
- 控制面只读 → 新增唯一一个写操作：切换。

## 3. 基线与删除

### 3.1 复用（来自 V2 分支）

| 能力 | 位置 |
|---|---|
| 入口按路径区分，客户端 model 固定为 `router` | `internal/configured/graph.go`（`Compile`、`RequestContext`） |
| 按入口计算会话 HMAC | `internal/session/identity.go`（`IdentifyEndpoint`） |
| 通用请求组装、响应形状校验 | `internal/upstream/configured_prepare.go`（`PrepareConfigured`）、`internal/gateway/chat_shape.go` |
| 每请求冻结的 Selection、单次 RoundTrip、Relay、完成队列、崩溃恢复 | `internal/app/dispatch.go`、`internal/gateway/relay.go`、`internal/store/completion_queue.go`、`internal/store/recovery.go` |
| 会话锁与内存状态 | `internal/session/service.go`（`acquire`、`release`、`End`） |
| 密钥解析（环境变量、文件、OpenCode auth.json 条目） | `internal/credentials` |
| 平台层（路径、私有权限、实例锁）、data/control 监听与鉴权 | `internal/platform`、`internal/app/serve.go`、`internal/control` |

### 3.2 删除

- **V1 配置模式**：`schema_version = 1` 的解析（`internal/config/config.go`、`validate.go` 中的 V1 部分，`document.go` 的 Legacy 分支）、两个写死的 target、高低峰日历、价格快照、`deepseek-auto` 别名和 `/v1` 根入口。
- **并行的旧请求路径**：V1 版本的 `Dispatch`、`Begin`、`Prepare` 及相关测试，只保留 configured 路径。去掉 "Configured" 后缀等命名调整由实施计划决定。
- **专用 wire profile**：`go-deepseek-v1`、`openrouter-deepseek-v1`（`internal/upstream/go.go`、`openrouter.go` 及 profile 表中的对应项），由通用开关替代。
- **Shadow registry**：`002_registry_foundation` 的五张表，`internal/provider`、`internal/model`、`internal/endpoint` 中只为 registry 服务的部分，`registry_bootstrap`，以及 `model`、`offering` 子命令。`provider`、`endpoint` 子命令保留，改为显示 TOML 内容（§10.2）。
- **会话固定逻辑**：24 小时空闲过期和 `RebindExpired`、目标指纹不一致时返回 409（`binding_target_changed`）、`route_identity_json` 等冻结路由身份的列。
- **V2 配置中的**：独立的 `[models]`、`[offerings]` 表，以及 `enabled`、`supports_tools`、`supports_stream`、`display_name` 字段；`[session] idle_ttl`。
- **`internal/routing` 日历包**：不再被使用，删除；以后做高低峰时从 git 历史取回或重写。
- **费用估算**：价格快照、`estimated_usd`、`cost_kind`、`price_revision`。

### 3.3 不考虑旧形式

用户没有运行过任何旧版本，因此：

- 存储迁移历史重写为一份全新的初始 schema，替换现有的 001、002、003，不保留升级路径；
- 配置只支持本文定义的格式（`schema_version = 2`），其他版本号直接报错；
- 不需要迁移 OpenCode 配置；首次配置流程见 §10.1。

## 4. 配置

### 4.1 示例

```toml
schema_version = 2
opencode_auth_file = "$HOME/.local/share/opencode/auth.json"   # 用到 {opencode:...} 时必填

[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"

# ── 服务商：一个服务商下挂它提供的模型，结构对应 opencode.json 的 provider ──
[providers.commandcode]
name = "Command Code GOAT"
api = "openai-compatible"
base_url = "https://api.commandcode.ai/provider/v1"
api_key = "{opencode:commandcode}"

[providers.commandcode.models."deepseek/deepseek-v4.1-flash"]
limit = { context = 1000000, output = 393216 }

[providers.commandcode2]
name = "Command Code GOAT2"
api = "openai-compatible"
base_url = "https://api.commandcode.ai/provider/v1"
api_key = "{opencode:commandcode2}"

[providers.commandcode2.models."deepseek/deepseek-v4.1-flash"]
limit = { context = 1000000, output = 393216 }

[providers.opencode-go]
name = "OpenCode Go"
api = "openai-compatible"
base_url = "https://opencode.ai/zen/go/v1"
api_key = "{opencode:opencode-go}"
headers = { "x-opencode-session" = "{session}" }

[providers.opencode-go.models."deepseek-v4.1-flash"]
limit = { context = 262144, output = 32768 }

# ── 入口：OpenCode 连接这里；upstreams 中的各项必须是同一个模型 ──
[endpoints.deepseek]
path_prefix = "/deepseek"
upstreams = [
  { provider = "commandcode",  model = "deepseek/deepseek-v4.1-flash" },
  { provider = "commandcode2", model = "deepseek/deepseek-v4.1-flash" },
  { provider = "opencode-go",  model = "deepseek-v4.1-flash" },
]
default = "commandcode"
```

开关示例（OpenRouter 不在当前上游列表中，仅说明 `body` 和 `reasoning_field` 的写法；上限按实际值填写）：

```toml
[providers.openrouter]
name = "OpenRouter"
api = "openai-compatible"
base_url = "https://openrouter.ai/api/v1"
api_key = "{env:OPENROUTER_API_KEY}"
reasoning_field = "reasoning"

[providers.openrouter.body]
provider = { only = ["deepinfra"], allow_fallbacks = false, data_collection = "deny" }

[providers.openrouter.models."deepseek/deepseek-v4.1-flash"]
limit = { context = 163840, output = 32768 }
```

### 4.2 字段

顶层：

| 字段 | 必填 | 说明 |
|---|---|---|
| `schema_version` | 是 | 只接受 `2` |
| `opencode_auth_file` | 用到 `{opencode:...}` 时必填 | OpenCode auth.json 的绝对路径。路径规则沿用现有 `credential_file` 的检查（绝对路径、不能是设备或目录），不自动猜测路径 |
| `[server] data_addr`、`control_addr` | 是 | 沿用：只能是 `127.0.0.1`，端口 1024–65535，两者不同 |

`[providers.<id>]`（id 沿用 V2 的 ID 规则：小写字母、数字和 `._-`，以字母或数字开头，长度 1–64）：

| 字段 | 必填 | 说明 |
|---|---|---|
| `name` | 是 | 显示名 |
| `api` | 是 | 协议类型。第一版只接受 `openai-compatible` |
| `base_url` | 是 | HTTPS，或字面量 loopback 地址的 HTTP（沿用 V2 规则）。请求地址为 `base_url` 加上 `/chat/completions` |
| `api_key` | 是 | 只能是引用：`{env:变量名}`、`{file:/绝对路径}`、`{opencode:条目名}`。不接受明文密钥 |
| `headers` | 否 | 字符串到字符串的表。值中的 `{session}` 会被替换为会话 HMAC（§6.4），其他文本原样保留。不能覆盖 router 管理的头：`Authorization`、`Host`、`Content-Type`、`Content-Length`、`Accept`、`Accept-Encoding` 以及逐跳头。`Accept-Encoding` 由 HTTP 客户端自己管理：显式设置会关闭自动解压，上游返回的压缩数据会让响应解析失败 |
| `body` | 否 | 任意 TOML 表，合并进请求体顶层（§6.4）。不能包含 `model`、`messages`、`stream`；顶层 `n` 只能是整数 `1`（§6.5），在配置校验时检查，嵌套表里的同名键不受限；只能包含能直接表示为 JSON 的值，TOML 日期时间类型、NaN、Inf 在配置校验时拒绝 |
| `reasoning_field` | 否 | 上游用来传 reasoning 文本的字段名，默认 `reasoning_content`。不能是 `role`、`content`、`tool_calls`、`tool_call_id`、`name`、`refusal`、`function_call`、`audio` 等标准消息字段 |

`[providers.<id>.models."<上游模型 ID>"]`（上游模型 ID 是任意非空、长度不超过 256 的可打印 ASCII 字符串，原样发给上游）：

| 字段 | 必填 | 说明 |
|---|---|---|
| `limit` | 是 | `{ context = 正整数, output = 正整数 }`，且 `output ≤ context` |
| `body` | 否 | 同服务商级的 `body`，按顶层键覆盖服务商级的值 |

`[endpoints.<id>]`（id 规则同服务商）：

| 字段 | 必填 | 说明 |
|---|---|---|
| `path_prefix` | 是 | 沿用 V2 规则，不能是 `/v1`、`/healthz`、`/api`、`/control` 等保留路径。客户端 baseURL 为 `http://<data_addr><path_prefix>/v1` |
| `upstreams` | 是 | 非空数组，每项 `{ provider = "...", model = "..." }`，必须引用已声明的服务商和该服务商下的模型。同一服务商最多出现一次；所有项的 `api` 必须相同 |
| `default` | 是 | `upstreams` 中某一项的服务商 id |

### 4.3 校验

- 未知字段直接拒绝（沿用严格解码）。
- 每条错误都给出字段路径和原因，例如：`providers.commandcode2.api_key: 只支持 {env:...}、{file:...}、{opencode:...} 引用`。配置里本来就没有密钥，错误信息不会泄露密钥。
- 入口对外声明的上下文上限和输出上限，分别取它的 `upstreams` 中各模型 `limit` 的最小值。
- `router config check` 只做校验：不读取密钥值，不联网（沿用）。
- `{opencode:条目名}` 在切换校验和处理请求时才读取 auth.json 中的对应条目，只接受 `type = "api"` 的条目。

## 5. 运行时状态（SQLite）

### 5.1 表

全新的初始 schema（§3.3），包含：

- **`endpoint_selection`**：`endpoint_id`（主键）、`provider_id`、`generation`（从 1 开始，每次切换加 1；启动时保存的选择失效、回到 `default` 也加 1，所以它不等于手动切换次数，面向人的输出一律称"代次"）、`selected_at_ms`。
- **`session_bindings`**：主键（`session_hash`、`endpoint_id`）；`provider_id`（这个会话当前这一轮所在的服务商）、`created_at_ms`、`last_activity_at_ms`。没有 generation、TTL 或指纹。
- **`request_records`**：
  - 沿用：`request_id`、`session_hash`、started/dispatch/first_byte/finished/recovered 各时间、`duration_ms`、`ttft_ms`、`status`、`upstream_status`、`error_code`、`downstream_commit_state`、`prompt_tokens`、`cached_tokens`、`output_tokens`、`usage_state`、`config_revision`。
  - 新增：`endpoint_id`、`provider_id`、`upstream_model`、`turn_kind`（`new_turn` / `continuation`）、`decision`（§6.3）、`selection_generation`（本请求读到的选择代次）。
  - 不再有：`target_id`、`target_fingerprint`、`binding_generation`、`dispatch_band`、`decision_reason`（被 `decision` 取代）、费用相关列、V2 的路由身份列。
- **`schema_migrations`**：沿用。

保留期：请求记录沿用现有规则（14 天、最多 50,000 条终态记录）；会话绑定超过 14 天没有活动就清理，由现有的定期清理任务执行。被清理掉的绑定只影响"同一轮继续"的请求，这类请求会按 §6.3 的 `forced_switch` 处理。

### 5.2 启动

在现有的 serve 启动顺序中，替换或加入以下步骤：

1. 解析并编译配置；失败就退出，并输出字段级错误。
2. 状态目录、实例锁、本地 secret（沿用）。
3. 打开数据库，恢复上次中断的请求（沿用 `RecoverInterrupted`）。
4. 为每个入口载入当前选择：
   - 已有保存的选择，且它的服务商仍在该入口的 `upstreams` 中：继续使用；
   - 没有保存过：使用 `default`，写入，`generation = 1`；
   - 保存的选择已经失效：使用 `default`，写入，`generation` 加 1，并在启动输出和 `router status` 中提示"保存的选择 X 已不在配置中，已回到 default Y"。
5. 开始监听（沿用）。

修改 TOML 后仍需重启 router 才生效；当前选择在重启后保留。

## 6. 请求路径

### 6.1 步骤

1. 按路径找到入口；校验 data token、Host/Origin；限制请求体大小和并发数（沿用）。
2. 校验请求体（§6.5）。
3. 计算会话 HMAC（沿用 `IdentifyEndpoint`；没有会话头时返回 400 `session_required`，沿用）。
4. 判断轮次（§6.2）。
5. 在会话锁内决定上游（§6.3），并完成按目标服务商做的请求检查（位置同 V2 的 `ValidateSelectedConfiguredRequest`）。检查失败返回 400，什么都不写。
6. 仍在会话锁内，只解析目标服务商的密钥。失败返回 503 `credential_unavailable`：不写入任何记录，绑定保持原样，也不换服务商。
7. 仍在会话锁内，在同一个事务里写入绑定和请求记录。写入失败返回 503，不发请求。
8. 组装上游请求（§6.4）。
9. 发一次请求，转发响应（§6.6）。
10. 记录完成信息（沿用完成队列），包括服务商、轮次、决定。

### 6.2 轮次判断

取 `messages` 最后一个元素的 `role`：

- `user`（以及罕见的 `system`）→ `new_turn`；
- `tool`、`assistant` → `continuation`。

只看结构，不看内容，也不看时间。

### 6.3 路由决定

当前选择在决定之前原子地读取一次，本请求全程使用这个值。

| 轮次 | 绑定情况 | 发往 | `decision` |
|---|---|---|---|
| `new_turn` | 没有绑定 | 当前选择，写入绑定 | `new_session` |
| `new_turn` | 绑定 = 当前选择 | 当前选择 | `same_provider` |
| `new_turn` | 绑定 ≠ 当前选择 | 当前选择，更新绑定 | `follow_selection` |
| `continuation` | 绑定的服务商仍在该入口的 `upstreams` 中 | 绑定的服务商 | `turn_continuation` |
| `continuation` | 没有绑定，或绑定的服务商已不在 `upstreams` 中 | 当前选择，写入或更新绑定 | `forced_switch` |

不再有空闲过期，也不再返回 409。

### 6.4 组装上游请求

- **地址**：`base_url` 加上 `/chat/completions`；不跟随重定向（沿用）。
- **请求头**：`Content-Type: application/json`、`Accept`（按是否流式）、`Authorization: Bearer <密钥>`、`User-Agent`（沿用），再加上服务商的 `headers`，其中 `{session}` 替换为该会话在这个入口下的 HMAC（小写十六进制），不会是原始会话 ID。服务商的 `headers` 在默认请求头之后应用，因此可以覆盖 `User-Agent`；§4.2 禁止的头不能覆盖。客户端发来的请求头一律不转发（沿用）。
- **请求体**，按以下顺序生成：
  1. 以客户端请求体为基础；
  2. `model` 替换为上游模型 ID；
  3. 合并 `body`：先合并服务商级，再合并模型级，按顶层键覆盖（嵌套对象整体替换，不做深合并）；和客户端同名的字段以配置为准；
  4. 流式请求在第 3 步合并之后，如果仍然没有 `stream_options.include_usage`，补上 `true`，以保证能拿到 usage；已经有值的（不论来自客户端还是配置）保持不变。也就是说，客户端写了 `false` 而配置没有覆盖 `stream_options` 时保留 `false`；配置覆盖了 `stream_options` 时以配置为准，和其他字段规则一致；
  5. reasoning 字段改名：如果服务商的 `reasoning_field` 不是 `reasoning_content`，就把 `messages` 中每条 assistant 消息的 `reasoning_content` 键改名为 `reasoning_field`。如果某条消息已经同时带有这两个键，返回 400（这个检查在 §6.1 第 5 步完成，此时还没有写入任何记录）。
- **确定性要求（D3）**：同一份输入（客户端请求体加目标服务商配置）必须得到逐字节相同的上游请求体。不允许出现依赖时间、切换历史或随机数的历史改写，也不按"是否刚切换过"删除任何内容。

### 6.5 请求字段策略

- `model` 必须等于 `router`。
- 拒绝会绕过路由或注入凭据的顶层字段，返回 400 `unsupported_parameter`：`provider`、`models`、`route`、`transforms`、`plugins`、`base_url`、`api_key`。
- `n` 只能省略或等于 1，其他值返回 400。这是"原样转发"的唯一例外：OpenCode 不会发 `n > 1`，放开它还要额外改响应形状校验，不值得。
- 其余顶层字段原样转发，例如 `top_p`、`stop`、任意取值的 `reasoning_effort`。不再使用固定的字段白名单。
- 保留：严格 JSON 检查（重复键、嵌套深度、大小、UTF-8）、`messages` 非空且 role 合法、工具调用顺序检查。

### 6.6 响应

- 单次派发、提交点、取消传递、超时和资源上限沿用现有实现。
- reasoning 字段改回：把上游的 `reasoning_field` 改为 `reasoning_content`，流式逐事件处理、非流式整体处理。沿用现有映射机制，字段名改为从配置读取。其他字段（包括 `reasoning_details`）原样转发。
- 记下这个会话最近一次响应的 `finish_reason`（只存在内存里），供 §7.4 使用。
- usage：读取 `prompt_tokens`、`completion_tokens`。缓存命中数优先读 `prompt_tokens_details.cached_tokens`，没有时读 DeepSeek 的 `prompt_cache_hit_tokens`。缺失的值记为未知，不当作 0（沿用）。

### 6.7 特殊情况

- **同一会话同时到达两个请求**（例如生成标题和主循环）：会话锁保证两者看到的绑定一致；两个都是 `new_turn` 时都走当前选择。如果生成标题的请求恰好在切换后到达并更新了绑定，主循环的下一个 `continuation` 会跟随新服务商，代价是一次缓存未命中。
- **以前直连其他服务商的会话第一次经过 router**：没有绑定，按 §6.3 处理；历史原样转发，只做 reasoning 改名。
- **同一轮继续时，绑定服务商的密钥读不到**：返回 503，不写入任何记录，不换服务商。用户执行 `router use` 后再发一条消息，新的一轮就会切过去。
- **新一轮跟随新选择时，新服务商的密钥读不到**：返回 503，不写入任何记录，绑定仍指向原服务商。
- **OpenCode 在工具循环中途插入用户消息**：按 `new_turn` 处理，跟随当前选择。

## 7. 切换操作

### 7.1 命令

```
router use <服务商> [--endpoint <入口>] [--json]
```

```
$ router use commandcode2
deepseek: commandcode → commandcode2（代次 3）
还有 2 个会话正在 commandcode 上跑完当前这一轮，结束后会自动跟过来
```

"代次"即 §5.1 的 `generation`，不等于手动切换次数。

- 只有一个入口时可以省略 `--endpoint`；有多个入口时必须指定。
- 要切到的就是当前选择：直接成功，提示"已经是 X"，代次不变。
- router 没在运行：退出码 3，提示先运行 `router serve`。`router use` 不直接写数据库。
- 退出码：
  - 0：成功；
  - 2：入口或服务商不存在、服务商不在该入口的 `upstreams` 中、密钥引用读不到；
  - 3：router 没在运行、控制接口不可达、存储失败。

### 7.2 控制接口

`POST /api/v2/endpoints/{endpoint_id}/selection`

- 版本号和现有的快照接口（`/api/v2/snapshot`、`/api/v2/events`）保持一致。
- 鉴权：control token（和快照接口相同）；Host/Origin 校验沿用控制面现有规则；只接受 `application/json`。
- 请求体上限 4 KiB，超过返回 413；必须是只含 `provider` 一个字段的 JSON 对象（不允许重复键、尾随内容），否则返回 400 `invalid_request`。
- 请求体：`{"provider": "commandcode2"}`
- 成功（200）：

```json
{
  "endpoint": "deepseek",
  "previous": "commandcode",
  "current": "commandcode2",
  "changed": true,
  "generation": 3,
  "selected_at": "2026-10-07T08:00:00Z",
  "finishing_sessions": {"commandcode": 2}
}
```

- 错误：
  - 404 `endpoint_not_found`；
  - 400 `provider_not_in_endpoint`；
  - 422 `credential_unavailable`，附带原因（例如"auth.json 中没有条目 commandcode2"），不含密钥值；
  - 503 `store_unavailable`。
- control token 原本只能读快照，现在也能切换。它仍然只存放在私有状态目录中，属于同一个本机用户。

### 7.3 内部步骤

1. 获取该入口的切换锁：同一入口的切换串行执行，不同入口互不影响。
2. 校验服务商在该入口的 `upstreams` 中；在本地解析一次它的密钥引用（不联网、不计费），失败就拒绝。
3. 如果和当前选择相同，返回 `changed: false`。
4. 写入 SQLite：服务商、`generation` 加 1、切换时间。写入失败返回 503，内存中的选择不变。
5. 原子地替换内存中的当前选择。
6. 打一行切换日志；下一份快照包含新的选择。
7. 返回结果。

如果进程在第 4 步和第 5 步之间崩溃，重启时会从 SQLite 载入已经写入的选择，结果仍然一致。

### 7.4 "正在跑完当前这一轮"的会话

- 定义：绑定的服务商不是当前选择，并且满足以下任一条件：最近一次响应的 `finish_reason` 是 `tool_calls`，或者有请求正在处理。
- 只用于显示（切换结果、`router status`、TUI），不影响路由。
- 只在内存中统计，重启后清零。

### 7.5 内部切换函数

`router use` 通过控制接口调用 router 内部唯一的切换函数，参数是入口和服务商。以后的高低峰定时切换、TUI 切换键都调用这个函数。第一版不为它们预留任何空实现。

## 8. 错误处理

### 8.1 上游错误

| 上游返回 | 给客户端 | code |
|---|---|---|
| 401、403 | 原状态码 | `upstream_auth_failed` |
| 429 | 429，保留合法的 `Retry-After` | `upstream_rate_limited` |
| 其他 400–499 | 原状态码 | `upstream_rejected` |
| 500–599 | 502 | `upstream_unavailable` |
| 2xx 但形状不对（例如流式和非流式不匹配） | 502 | `upstream_protocol_mismatch`（沿用） |
| 连接失败、超时 | 502、504 | 沿用 |
| 流已开始后出错 | 终止流，不伪造正常结束 | `stream_failed`（沿用） |

- 错误体沿用现有的本地错误格式（含 code 和 request_id），`error.message` 写成 `[<服务商 id>] <上游错误信息>`。
- 上游错误信息的提取：优先取上游 JSON 中的 `error.message`，没有时取响应体的文本。去掉控制字符，按 UTF-8 字符边界截断到 2 KiB。
- 上游错误信息只返回给客户端，不写入数据库和日志；数据库和日志只记状态码和 code。客户端就是发出这条请求的同一个本机用户，所以返回原文不构成泄露。
- 目的：确定会失败的请求（例如上下文超长）不再被包装成 502，OpenCode 也就不会反复重试；用户能直接看到是哪个服务商、什么原因。

### 8.2 请求发出前的错误

- 请求体校验失败：400（沿用现有 code）；
- 会话头缺失或冲突：400（沿用）；
- `n` 不是 1：400；
- 按目标服务商的检查失败（例如 reasoning 字段冲突）：400，不写入任何记录；
- 密钥读不到：503 `credential_unavailable`，不写入任何记录，绑定保持原样；
- 绑定或请求记录写入失败：503，不发请求；
- 并发超限：429 `router_busy`（沿用）。

### 8.3 统计写入失败

- 完成记录写入失败或完成队列已满时，不再"锁死并拒绝所有新请求"。改为：设置 `telemetry_degraded` 标记（在 `router status` 和 TUI 显示），打一行日志，继续服务。
- 后台写入线程不会因此停止：写失败的那一条丢弃，继续写后面的记录；队列满时只丢弃当前这一条，之后的记录照常入队。只有被丢弃的那几条在数据库里保持 inflight，下次启动时由 `RecoverInterrupted` 标记为中断。这样一次偶发故障不会让之后的统计（包括缓存命中率）全部停止更新。
- 这个标记保持到重启为止，只用于显示，不影响 `/healthz` 的 ready。
- 请求发出前的写入失败仍然拒绝该请求（§8.2），因为不先记下绑定，就无法保证同一轮留在同一个上游。

### 8.4 配置和命令行错误

- 配置错误给出字段级信息（§4.3）。
- 切换错误给出原因（§7.2）。
- 命令行打印错误的具体内容，不再只打印错误码（修复现有 `failConfig`、`failPlatform` 只输出 code 的问题）。错误内容本来就按"不含密钥"设计。

## 9. 可观测性

### 9.1 日志

使用 `log/slog` 写到 stderr，每个请求一行，字段为：`ts`、`request_id`、`endpoint`、`session`（HMAC 前 12 位）、`turn`、`provider`、`upstream_model`、`decision`、`selection_generation`、`status`、`upstream_status`、`error_code`、`duration_ms`、`ttft_ms`、`prompt_tokens`、`cached_tokens`、`output_tokens`。

不包含消息内容、上游错误原文、密钥或原始会话 ID。另外，启动时为每个入口记录载入的选择；每次切换记录入口、原服务商、新服务商和代次。

### 9.2 `router status` 与控制快照

- 每个入口：当前选择、`generation`、`selected_at`、`default`、"保存的选择已回到 default"提示（如果发生过），以及按服务商统计的"正在跑完当前这一轮"的会话数。
- 每个服务商（UTC 当天，基于保留的请求记录）：请求数、错误数、缓存命中率（`cached_tokens / prompt_tokens`，只统计 usage 完整的请求，usage 未知的请求单独计数）。
- `telemetry_degraded` 标记。
- 最近请求列表增加 `provider`、`turn`、`decision` 三列。
- 快照结构按本文调整，不需要兼容旧版 TUI；同一个发行包中的 Core 和 TUI 保持一致。

### 9.3 TUI

- 只读显示 §9.2 的内容，不加切换按键。
- 原来的 Providers、Models 页面改为显示 TOML 中的服务商清单和各入口的 `upstreams`。

## 10. 命令与首次配置

### 10.1 首次配置

1. `router init`：创建私有目录、token、HMAC key（沿用），并写入新格式的配置模板（包含一个示例服务商和一个入口，`api_key` 用 `{env:...}` 占位）。
2. 编辑配置，运行 `router config check`。
3. 运行 `router serve`。
4. `router integrate opencode --print`：为每个入口输出一段 OpenCode provider 配置：`npm` 为 `@ai-sdk/openai-compatible`；`baseURL` 为 `http://<data_addr><path_prefix>/v1`；`apiKey` 为 `{file:<data-token 的绝对路径>}`；模型为 `router`，`limit` 取该入口的最小上限。不包含 `variants`，需要时由用户自己在 opencode.json 中添加（router 原样转发 `reasoning_effort`）。命令不修改任何文件。
5. 用 `router use <服务商>` 切换，用 `router status` 查看。

### 10.2 其他命令

- `router provider list [--json]`：显示配置中的服务商和模型，密钥只显示引用类型，不读取值。
- `router endpoint list [--json]`：显示配置中的入口、`upstreams` 和 `default`。当前选择用 `router status` 查看。
- `router doctor`：离线检查路径、权限，以及每个服务商的密钥引用能否解析。`router doctor --live [--provider <id>]` 向服务商各发一个极小的请求来验证连通性，会产生费用，必须显式执行。
- `init`、`serve`、`status`、`config check`、`integrate`、`version` 的其余行为沿用。

## 11. 测试与验证

沿用 `go run ./scripts/verify fast|integration|race|platform` 的分层和现有的 Bun TUI 测试。不引入新的审计、封存或回执流程。

### 11.1 单元测试

- 轮次判断：最后一条消息分别是 user、tool、assistant、system；一条 assistant 消息带多个并行工具调用；工具循环中途插入用户消息。
- 路由决定：§6.3 表格中的每一行；同一会话同时到达两个请求；密钥读不到时不写入任何记录、绑定不变；`n` 不是 1 时拒绝。
- 配置：opencode.json 风格的结构；三种密钥引用写法；`headers` 和 `body` 的禁止项；`default` 和 `upstreams` 的约束；入口上限取最小值；错误信息包含字段路径。
- 切换：各类校验失败；先写库后替换内存；写库失败时内存不变；切到当前选择返回 `changed: false`；启动时载入选择的三种情况。
- 请求组装：`{session}` 替换；`body` 合并顺序以及配置优先；`include_usage` 补齐；reasoning 改名；确定性（同一输入多次组装结果逐字节相同；不需要改名时 `messages` 的字节完全不变）。
- 错误映射（§8.1 每一行）；两种缓存字段的读取；统计写入失败或队列满之后继续服务，并且后续的完成记录照常写入。

### 11.2 集成测试（三个假上游）

- 流式响应输出过程中执行切换：这个响应完整地从旧上游收完；同一轮后续请求仍发往旧上游；下一轮发往新上游。并且断言每个入站请求只产生一次上游请求。
- 一轮进行到一半时重启 router：之后的 `continuation` 仍发往原上游。
- 客户端带 `provider` 字段时返回 400；未知字段（如 `top_p`）原样到达上游。
- 上游返回 400 时，客户端收到 400，错误信息带服务商前缀；上游返回 500 时客户端收到 502。
- router 未运行时 `router use` 返回退出码 3。

### 11.3 真实环境验证

会使用真实账号和额度，每一项都要先得到用户同意。

1. 逐个验证 commandcode、commandcode2、opencode-go 经由通用适配器的表现：流式输出、带 reasoning 的工具循环、usage 和缓存字段。记录 OpenCode 是否在历史中回传 `reasoning_content`。
2. 在真实的 OpenCode 会话中，agent 工作到一半时执行 `router use`，逐条记录 §1.1 五条成功标准的结果，包括切换前后的 `cached_tokens`。

## 12. 风险与待确认

- OpenCode 是否在历史中回传 `reasoning_content`：回传和不回传两种情况都能工作（不回传时不需要改名）；以 §11.3 的记录为准。
- 不同服务商上是否真的是"同一个模型"，由用户声明，router 无法验证；量化方式或版本的差异可能让输出风格有细微不同。
- 每次切换，每个活跃会话切过去后的第一个请求按缓存未命中计费；切换频率由用户控制。
- 按现有了解，DeepSeek 思考模式也以新的用户消息作为一轮的开始，和 §6.2 的规则一致；在 §11.3 中确认工具循环内的 reasoning 回传正常。
- 以后接入 OpenRouter 时，它对 `reasoning_details` 回传的要求还没有验证过（V1 M0 遗留项），届时单独验证，可能需要新增开关。

## 13. 以后（不在本期）

- 高低峰定时切换：按时间调用 §7.5 的切换函数。
- `router use --now`：让同一轮的请求也立即跟随新选择；需要先验证当前这一轮的 reasoning 在不同服务商之间的格式。
- TUI 切换键、`router reload` 配置热加载、费用估算、其他协议类型、跨模型家族切换。

## 14. 实施顺序建议（供编写计划参考，可以调整）

1. 把 V2 分支的未提交改动提交到该分支（由用户决定何时提交）。
2. 删除 §3.2 列出的内容，保持现有测试通过（删掉的功能对应的测试一并删除）。
3. 新配置格式与编译（§4）。
4. 全新的初始 schema 与启动时载入选择（§5）。
5. 请求路径：轮次判断、路由决定、请求组装、响应处理（§6）。
6. 切换：控制接口与 `router use`（§7）。
7. 错误处理与统计降级（§8）。
8. 日志、`router status`、快照与 TUI（§9）。
9. 其余命令：`init`、`integrate`、`provider list`、`endpoint list`、`doctor`（§10）。
10. 集成测试（§11.2）；真实环境验证（§11.3）需逐项征得用户同意。

## 修订记录

R1.1（2026-10-07，审阅实施计划时由用户确认）：

1. `generation` 面向人的输出称"代次"，不等于手动切换次数；修正 §7.1 示例（§5.1、§7.1）。
2. 切换接口路径改为 `/api/v2/endpoints/{id}/selection`，与现有控制接口版本一致；请求体上限 4 KiB（§7.2）。
3. `n` 只能省略或为 1（§6.5、§8.2）。
4. `include_usage`：先按"配置优先"合并，合并后仍缺失才补 `true`（§6.4）。
5. `body` 中的 TOML 日期时间类型、NaN、Inf 拒绝；`reasoning_field` 不能与标准消息字段重名（§4.2）。
6. 先在会话锁内解析密钥，再写入绑定和请求记录；密钥读不到时什么都不写（§6.1、§6.7、§8.2）。R1.0 把这个顺序写反了。
7. 完成记录写入失败或队列满时，后台写入线程继续工作，只丢弃出问题的那一条（§8.3）。

R1.2（2026-10-08，Task 2 复审后由用户确认）：

1. `headers` 不能设置 `Accept-Encoding`，配置校验时拒绝。显式设置会关闭 Go HTTP 客户端的自动解压，上游返回的压缩字节会让 JSON/SSE 解析失败（§4.2）。取代 Task 2 外部审查第 3 条"延后到 Task 7/11"的处理。
2. 配置 `body`（服务商级、模型级）中的顶层 `n` 只能是整数 `1`，配置校验时拒绝其他值，避免 `router use` 切换成功后该服务商的每个请求都返回 400。请求组装后的 `n` 检查（§6.5）保留（§4.2）。
3. `reasoning_field` 的禁用名单补充 `refusal`、`function_call`、`audio`（§4.2）。
