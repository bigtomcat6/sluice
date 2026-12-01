# OpenCode 配置档与出站去标识设计

日期：2026-11-07。状态：方向已获用户认可（2026-11-07 回“可以，写规格”），本规格待用户审阅。

基线：`origin/main` c9a0d053（#69）。第 2 节（出站去标识）可以直接在这个基线上做；第 3 节起依赖 `feat/routing-policy` 的 router.json 第 5 版，要等路由策略第一期合并进 main 之后才开始。规格写在工作树 `model-router-config-profiles` 的分支 `feat/config-profiles` 上。本规格不授权提交、推送、合并、安装或发布。

## 0. 目标与边界

### 0.1 要解决的问题

1. **按配置文件分开路由。** 用户用 MuxHaven 管理 OpenCode，MuxHaven 能给每个终端指定一份 OpenCode 配置文件（jsonc）。用户想让每份配置文件各有一套路由流水线：例如重要项目用的配置走正常的提供商，开源项目用的配置走便宜但有隐私风险的提供商。两份配置里可以有同名路由（都叫 `implementer`），彼此互不影响。
2. **标出有隐私风险的提供商。** 只做标记和展示，不限制任何路由。
3. **上游看不出 router。** 现在 router 发给提供商的请求自报身份（User-Agent 是 `local-llm-router/0.1` 等）。用户要求所有对外请求都不带任何“来自 ModelRouter”的信息；推理请求带上真实发起方 OpenCode 的 User-Agent。

### 0.2 成功标准

- 同一个目录里放两份 jsonc，各绑定一个配置档，两边都有 `implementer` 路由。MuxHaven 分别用这两份文件启动 OpenCode，请求按各自配置档的名单走，置顶、会话、记录互不串。
- 配置档的标题可以自定义，重启、升级、jsonc 改名或移动之后都不丢；删掉的配置档在历史记录里仍显示原标题。
- 任何对外请求的请求头里都没有 `ModelRouter`、`local-llm-router`、`Go-http-client` 和 `X-ModelRouter-*`，有自动测试守住。

### 0.3 已确认的取舍（用户 2026-11-07）

- ModelRouter 只管配置文件；哪个项目用哪份文件由 MuxHaven 决定。
- 每份配置文件对应一个配置档，有自己的路由流水线；不同配置档可以有同名路由。
- 识别配置档用的请求头只在 router 里使用，绝不发给上游。
- 隐私只做标记展示，不做任何限制：不锁默认配置档、不做保存检查、不拦置顶，也不规定每个配置档能用哪些提供商。
- 配置档标题可以自定义，默认取 jsonc 的文件名（去掉扩展名）；重名时自动加后缀，第一个保持原名，之后依次是 `-1`、`-2`……；自定义标题要长久保存。
- User-Agent 只写客户端（OpenCode）给的；客户端没给就不写，绝不出现 `Go-http-client`。
- 不需要抓 OpenCode 直连提供商时的请求头来对比（用户：opencode go 本来就允许第三方使用）。
- 所有对外请求（含额度和用量查询）都去掉一切来自我们自己的信息。

### 0.4 不做

- 隐私限制（见 0.3）。
- 实时路由页按配置档分组显示：本期只给卡片加配置档标签，分组以后再做（数据从第一天起就能分开，§5.2）。
- 项目和配置文件的对应关系（MuxHaven 负责），以及读取 MuxHaven 里给配置起的名字（存在 MuxHaven 自己的设置里，不在 jsonc 里）。
- TLS、HTTP/2 层面的客户端特征：只对齐请求头，连接特征仍然是 Go 的。
- 提供商多通道（另一份需求，见本节末）。
- 冻结的 TUI v2 不动。

### 0.5 相关工作

- **路由策略第一期**（`feat/routing-policy`，规格 `docs/superpowers/specs/2026-11-05-routing-policy-redesign-design.md`）：本规格第 3 节起的“路由”“名单”“置顶”“协调器”“预览”都指那份规格里的定义。本规格只增加配置档这一层，不改它的展开、尝试和冷却规则。
- **提供商多通道**：还没定稿。以后通道沿用所属提供商的隐私标记和自定义 User-Agent。
- **OpenCode 凭据借用**：会给第 5 版加 `opencode_credential` 认证方式，和本规格加的字段互不冲突。

## 1. 基线事实（c9a0d053）

- **对外请求自报身份的地方：**

  | 请求 | 发出位置 | 现在的 User-Agent |
  |---|---|---|
  | 推理（含故障转移、`router doctor` 实测） | `internal/app/dispatch.go`、`failover_dispatch.go`、`doctor.go`，请求头由 `internal/upstream/assemble.go:254` 拼 | `local-llm-router/0.1`（`internal/upstream/profile.go:4`） |
  | OpenDesign 管理接口 | `internal/opendesign/client.go:344` | `ModelRouter` 加版本号 |
  | 订阅额度查询 | `internal/quota/service.go:290` | `ModelRouter/SubscriptionQuota` |
  | 模型发现（`/models`） | `internal/modelcatalog/service.go` | 没设，Go 自动补 `Go-http-client/1.1` |
  | 脱敏本地模型下载 | `internal/privacy/pii/fetch.go` | 同上 |

  - 推理请求的请求头是从空白开始拼的：只有 `Content-Type`、`Accept`、`Authorization`、`User-Agent`，加上预设模板里的请求头（`route.Headers`，来自 `internal/catalog`，用户不能自己配）。客户端发来的请求头一个都不转发。`assemble.go:256` 已经跳过模板里的 `X-ModelRouter-Client`。
  - 请求体里只有一处自报身份：OpenDesign 登录（`POST /api/v1/cli/device-authorizations`）的请求体写着 `host: "ModelRouter"`（`internal/opendesign/client_auth.go:50`，常量 `clientHost`）。这个字段是“机器或客户端标识”，magpie 填的是本机主机名（`docs/opendesign-quota-research.md:47`）。其他请求体（推理、额度、模型发现、模型下载）里都没有 router 自己加的标识字段。
  - GUI 原生端（Rust，reqwest）只连本机 Core。`internal/app/control_client.go`、`run.go`、`stop.go`、`internal/supervisor/*` 也只连本机。
  - `internal/app/transport.go` 已有 `productionRoundTripper` / `configuredRoundTripper`，是推理和模型发现共用的传输层；额度查询、OpenDesign、模型下载各自建客户端。
- **数据入口。** Core 只认 `/v1/models` 和 `/v1/chat/completions`（`internal/configured/path.go`）。`internal/app/serve.go:1139` 解析观察用的 `X-ModelRouter-Client`（只接受 `opencode`）。`/v1/models` 列出所有路由（`serve.go:1168`）。聊天请求按请求体里的 `model` 找路由。
- **路由 ID 和数据库。** 路由 ID 的规则是 `^[a-z][a-z0-9_-]{0,31}$`（`internal/credentials/router.go` 的 `ValidLinkID`，Go 里 7 个文件用到它）。数据库里所有 `endpoint_id` 列的 CHECK 是“1–64 字节、`[a-z0-9]` 开头、只含 `a-z0-9._-`”（迁移 001、002、003、009；007 的用量日历只限长度 1–64）。所以带点的 `oss.implementer` 不用改表就能存。
- **OpenCode 提供商块。** `internal/app/integrate.go:140` 生成 OpenCode 片段：提供商键固定为 `local-router`，名称 `ModelRouter`，`baseURL` 指向数据端口，`apiKey` 引用数据 token 文件，请求头 `X-ModelRouter-Client: opencode`，模型列表是全部路由。v1 写在 `provider`、v2 写在 `providers` 下。
- **GUI 的目标文件。** 现在一次只管一个 OpenCode 配置文件。选中的路径只存在内存里（`apps/gui/src-tauri/src/opencode.rs` 的 `PlanState.selected`），每次启动都要用户明确选一次才允许读（`read_allowed`）。
- **OpenCode 的读取顺序**（本机 v2.2.5 实测）：全局 `opencode.json(c)` → `OPENCODE_CONFIG` 指定的文件 → 项目里的 `opencode.json` → 项目里的 `.opencode/opencode.json`，后读的按字段覆盖先读的；没覆盖的 agent 沿用全局设置。v2 的 agent 写在 `agents.<id>.model`。
- **MuxHaven** 给每个终端设置 `OPENCODE_CONFIG` 指向选中的 jsonc（MuxHaven 仓库 `HostedTerminal.swift`、`HarnessAdapter.swift`）。

## 2. 出站去标识（切片 S1，不改配置格式）

### 2.1 规则

所有发往外部的 HTTP 请求：

1. 去掉名字以 `X-ModelRouter-` 开头的所有请求头（不分大小写）。
2. User-Agent 只有两种来源：
   - 推理请求：客户端发给 router 的 User-Agent（§2.3）。
   - 提供商的自定义 User-Agent（S2 加入，§5.6）。

   两者都没有时，不发 User-Agent。必须明确置空，不能让 Go 补上 `Go-http-client/1.1`。
3. 不再有任何写死的 ModelRouter 标识：删除 `upstream.UserAgent` 常量、OpenDesign 客户端的 `clientHost` User-Agent 和额度查询的 `ModelRouter/SubscriptionQuota`。
4. OpenDesign 登录请求体里的 `host` 改成本机主机名（`os.Hostname()`，和 magpie 一样）：去掉首尾空白后为 1–64 字节、全部是可见 ASCII 才用；否则填 `localhost`。（用户 2026-11-07 确认，§13 第 12 条。）

本机控制接口和 supervisor 的请求不算对外请求，不在本节范围。

### 2.2 统一出口

- 新增一个出口包装（例如 `internal/outbound`），提供一个包装 `http.RoundTripper` 的构造函数：
  - 按 Go 的约定不改原请求：先 `Clone`，再改请求头。
  - 删除 `X-ModelRouter-*`。
  - 请求头里没有 `User-Agent` 键时，设成空值（`Header["User-Agent"] = []string{""}`），Go 就不会再补默认值。
  - 包装在传输层，所以重定向后的请求也会经过它。HTTP/1.1 和 HTTP/2 都认这个空值，不会补默认值。
  - 重复包装无害：传进来的已经是包装过的，原样返回。
- 所有对外客户端都必须用它，而且在各自的包里、紧挨着建客户端的地方套上，这样测试注入的假传输层也要先经过包装：推理派发（`dispatch.go` 建 `Dispatcher` 处）、`doctor`、额度查询、OpenDesign、模型发现（`modelcatalog.NewService` 内部）、脱敏模型下载。
- `configuredRoundTripper` 本身不改，仍返回 `*http.Transport`：模型发现靠这个类型给连接关掉复用（`boundedCatalogTransport`），在它外面先套包装会让这一步失效。
- `assemble.go` 拼模板请求头时，跳过范围从 `X-ModelRouter-Client` 扩大到所有 `X-ModelRouter-*`，也跳过 `User-Agent`（预设模板不允许设 User-Agent）。

### 2.3 推理请求的 User-Agent

- 读取客户端发给 router 的 `User-Agent`（`serve.go:1280` 把入站请求头原样交给 `DispatchRequest`）：
  - 恰好一个值、1–256 字节、全部是可见 ASCII（0x20–0x7E）时才算有效；
  - 无效或没有，都当作“没有”，不拒绝请求。
- 有效值放进这个请求的 context（在 `Dispatcher.DispatchRequest` 开头，从 `serve.go` 传进来的入站请求头里取），出口包装发请求时从 context 读出来设为 User-Agent；同一请求的故障转移各次尝试的 context 都从它派生，所以用同一个值。不改 `PrepareRequest` 的签名（路由策略分支也在改它附近的代码，这样不冲突）。
- 优先级：上游请求头里已经有 `User-Agent`（S2 的提供商自定义值）> context 里的客户端值 > 置空。
- 这个值不写进数据库、日志或控制接口。
- `router doctor` 的实测请求没有客户端，所以不带 User-Agent（S2 之后用提供商的自定义值）。

### 2.4 其他对外请求

额度查询、OpenDesign 管理接口、模型发现、脱敏模型下载都不是 OpenCode 发起的：S1 一律不带 User-Agent；S2 之后，能对应到某个提供商的请求用它的自定义值（§5.6）。

**已知风险：** 个别接口（例如挂了 Cloudflare 的）可能拒绝不带 User-Agent 的请求。S1 的离线测试发现不了这种情况，要等用户在真实 App 里看额度查询是否正常（§10.5）。真遇到了，用 S2 的自定义 User-Agent 解决；S1 不为此加特例。

### 2.5 测试

- 出口包装的单测：不改原请求；删掉各种大小写的 `X-ModelRouter-*`；没有 User-Agent 时实际发出的请求里也没有（用 `httptest` 服务器读原始请求头）；有值时原样发出。
- 每一类对外请求都用本地假上游走一遍：推理（单次和故障转移）、`doctor`、额度查询、OpenDesign、模型发现、模型下载（含一次重定向）。断言假上游收到的请求头里，不分大小写都不含 `modelrouter`、`local-llm-router`、`go-http-client`，也没有 `x-modelrouter-` 开头的头。
- 推理请求：客户端带有效 User-Agent 时，上游收到同一个值；带了不可见字符、超长、多个值或没带时，上游收不到 User-Agent，请求照常成功。
- **守卫测试：** 扫描 `internal/` 和 `cmd/` 的非测试 Go 源码，凡是构造 `http.Client`、`http.Transport`，使用 `http.DefaultTransport`/`http.DefaultClient`/`http.Get` 等的地方，都要登记在一张审过的清单里：每个文件写明出现几次、是对外（文件里必须调用出口包装）还是只连本机。出现次数变了、多了没登记的文件，测试都会失败，逼着新增的客户端过一遍审查。
- OpenDesign 登录请求体：`host` 是本机主机名，不含 `ModelRouter`。
- 改动前会失败：上面的假上游断言在 c9a0d053 上必然失败（User-Agent 是 `local-llm-router/0.1` 等），实施时要先确认它红。

## 3. 概念：配置档

- **配置档**对应一份 OpenCode 配置文件，包含：
  - 一组路由（路由流水线页上的那些行）；
  - 一个标题；
  - 一个内部 ID。
- **默认配置档**就是现在 router.json 顶层的 `links`，对应全局 OpenCode 配置（或用户为它绑定的文件）。它的 ID 固定为保留字 `default`，不能删除。
- **全局共享**：模型（含全局思考强度）、提供商、时段、组。**每个配置档各自一套**：路由（模型、名单、最多尝试次数、路由单独的思考强度）。
- 同一个组可以被不同配置档的路由引用；模型兼容检查照旧按每条路由分别做。
- **路由键**：默认配置档的路由键就是路由 ID（`implementer`），其他配置档是 `<配置档 ID>.<路由 ID>`（`oss.implementer`）。路由 ID 不含点，所以两种写法不会混淆。置顶、当前选择、会话绑定、请求记录、用量全部按路由键区分。

## 4. router.json 第 5 版的增补

这些字段加在第 5 版里，不另升第 6 版，做法和 `opencode_credential` 一样。

### 4.1 格式

```json
{
  "version": 5,
  "models": [],
  "providers": [
    { "id": "opendesign", "name": "OpenDesign", "...": "（第 5 版原有字段）",
      "privacy_risk": true,
      "user_agent": "opencode/2.2.5" }
  ],
  "schedules": [], "groups": [],
  "links": [ { "id": "implementer", "...": "（默认配置档的路由，形状不变）" } ],
  "default_profile": { "name": "opencode" },
  "profiles": [
    { "id": "oss", "name": "oss",
      "links": [ { "id": "implementer", "model": "deepseek-v4.1-flash", "models": ["deepseek-v4.1-flash"],
                   "attempts": 2, "route": [ { "provider": "opendesign" } ] } ] }
  ],
  "retired": { "providers": [], "profiles": [ { "id": "old-oss", "name": "旧开源配置" } ] }
}
```

### 4.2 字段

- `providers[].privacy_risk`：可选布尔值，默认 `false`。只用于显示（§5.5）。
- `providers[].user_agent`：可选字符串，1–256 字节可见 ASCII。
- `default_profile.name`：默认配置档的标题。可选；没有时按 `"opencode"` 处理，配置 GET 返回补好的值，下一次被接受的保存会把它写进文件。
- `profiles[]`：其他配置档，按界面上的标签顺序排列。每项是 `{id, name, links}`；`links` 的元素和顶层 `links` 完全同形，同样受路由策略的全部校验。
- `retired.profiles[]`：删掉的配置档 `{id, name}`，只用来让历史记录显示原标题。

配置档和 jsonc 文件的绑定不放在 router.json 里，放在 GUI 的私有设置里（§7.1）。Core 不读写 OpenCode 配置文件。

### 4.3 校验

- **配置档 ID**：`^[a-z][a-z0-9_-]{0,30}$`（最长 31 个字符，这样 `ID.路由ID` 最长 64 字节，正好符合数据库约束）。`default` 是保留字。在当前配置档和 `retired.profiles` 里都不能重复，也就是删掉的 ID 永远不再使用。
- **标题**：去掉首尾空白后 1–64 个字符，沿用现有显示名的字符规则。当前配置档（含默认配置档）之间不能重名：比较时去掉首尾空白，英文字母不分大小写。Core 遇到重名直接拒绝；自动加后缀由 GUI 负责（§4.4）。
- **路由 ID**：在同一个配置档内唯一；不同配置档之间可以同名。
- **数量上限**：最多 16 个非默认配置档；每个配置档的路由数沿用现有上限；`retired.profiles` 最多 256 项，超出时 GUI 删除时提示，Core 拒绝。
- 路由策略的引用、循环、模型兼容等检查，对每个配置档的每条路由照常进行。

### 4.4 标题和 ID 的生成（GUI 负责）

- **默认标题**：绑定文件的文件名去掉最后一个扩展名（`oss.jsonc` → `oss`，`开源 省钱.jsonc` → `开源 省钱`）。
- **重名后缀**：设基础名为 `B`。`B` 没被占用就用 `B`，否则依次试 `B-1`、`B-2`……，取第一个没被占用的。只和当前配置档比较，不和已删除的比。用户手动改名撞名时同样处理：GUI 在输入框里直接显示加好后缀的名字，用户看到后才保存，不悄悄改。
- **内部 ID**：创建时生成一次，以后永不改变，和标题无关：
  1. 文件名去掉扩展名后转成小写，如果符合 ID 规则、不是 `default`、也没被占用（含已删除的），就用它；
  2. 符合规则但被占用，就依次试 `<名>-1`、`<名>-2`……（必要时截短基础部分，保证不超过 31 个字符）；
  3. 不符合规则（例如含中文或空格），就用 `profile-N`，N 取最小的没被占用的正整数。
- 改标题只改 `name`，不影响 ID、jsonc 里的请求头和任何历史数据。

### 4.5 删除配置档

- 删除时，把 `{id, name}` 移入 `retired.profiles`，同一次保存里去掉它的全部路由。
- 它的路由的当前选择、置顶和会话绑定，按现有“删除路由”的方式清理；请求记录和用量保留。
- 历史和用量页按 `retired.profiles` 显示原标题，并标“（已删除）”。
- 默认配置档不能删除。

### 4.6 兼容

- 第 1–4 版转第 5 版时不产生配置档，`default_profile` 可以不写。
- **控制接口的配置 PUT 必须带 `profiles` 键**（可以是空数组）；没带时返回 409 `config_upgrade_required`，防止不认识配置档的旧 GUI 一保存就把配置档全删掉。
- 早于本功能的第 5 版二进制读到带这些字段的文件会拒绝启动（严格解码）。退回旧版时，要手动去掉这些字段，或者恢复转换前的备份。这一点写进发布说明。

## 5. 运行时

### 5.1 识别配置档

- OpenCode 配置文件里，非默认配置档的提供商块带请求头 `X-ModelRouter-Profile: <配置档 ID>`（§7.2）。
- 在数据入口（和 `parseClientHeader` 同一处）解析：
  - 没有这个头：默认配置档。
  - 恰好一个值，且是当前存在的非默认配置档 ID：这个配置档。
  - 其他情况（多个值、格式不对、`default`、不存在或已删除的 ID）：返回 400，错误码 `profile_not_found`，固定提示文字，不改走默认配置档。
- 这个请求头只在入口使用，不传进派发和上游（第 2 节的出口包装另外兜底删除）。

### 5.2 路由键

- `configured` 层编译视图时，把每个配置档的路由展开成带路由键的端点：默认配置档的端点 ID 等于路由 ID，其他配置档是 `<配置档 ID>.<路由 ID>`。端点同时记下 `Profile` 和 `Route` 两个字段，供显示和 `/v1/models` 使用。
- 下游代码（会话、协调器、置顶、存储、快照、用量）只看端点 ID，所以基本不用改。用 `ValidLinkID` 校验端点 ID 的地方，改成新的 `ValidRouteKey`：接受 `路由ID` 或 `配置档ID.路由ID` 两种形式。路由 ID 本身的规则不变。涉及：`internal/configured/routing_graph.go`、`internal/app/dispatch.go`、`internal/app/migrate.go`、`internal/control/configuration.go`、`internal/control/decode_metadata.go`、`internal/credentials/router.go`、`internal/session/configuration.go`。实施时逐个判断它校验的是“路由 ID”还是“路由键”。
- 聊天请求：路由键 = 识别出的配置档 + 请求体里的 `model`。在这个配置档里找不到时，用现有的“没有这个路由”错误。

### 5.3 `/v1/models`

按 §5.1 识别配置档，只列出这个配置档的路由，`id` 用路由 ID（不带前缀），因为 OpenCode 发请求时用的就是它。

### 5.4 协调器、置顶、会话、记录

- 协调器覆盖所有配置档的所有路由；时段、置顶到期等规则逐个路由键计算，和路由策略第一期相同。
- 置顶、恢复名单顺序按路由键操作，两个配置档的同名路由互不影响。
- 会话绑定本来就以（会话、端点）为键，自然按配置档分开。
- 请求记录、决策记录、用量日历都存路由键，从第一天起就能区分配置档。

### 5.5 隐私标记

`privacy_risk` 不参与任何运行时逻辑：展开、尝试、置顶、冷却、校验都和没有这个字段时完全一样。测试要证明这一点（§10.2）。

### 5.6 自定义 User-Agent

- 提供商设了 `user_agent` 时，发往这个提供商的所有请求都用它：推理（优先于客户端的 User-Agent）、额度查询、OpenDesign 管理接口、这个提供商的模型发现（包括还没保存的草稿提供商，用草稿里的值）。
- 对应不到提供商的请求（脱敏模型下载）始终不带 User-Agent。
- 这个值不写进日志、记录或错误信息。

## 6. 控制接口（仍是 v3）

- **配置 GET/PUT**：增加 `default_profile`、`profiles`、`retired.profiles`、`providers[].privacy_risk`、`providers[].user_agent`。PUT 不带 `profiles` 时返回 409（§4.6）。
- **凡是路径或请求体里带路由 ID 的接口，都改为接受路由键**：置顶的 POST/DELETE `/api/v3/endpoints/{key}/selection`、`POST /api/v3/routing/preview` 的 route 主体，以及路由策略第一期新增的其他按路由的接口。
- **快照**：每条路由增加 `profile`（默认配置档为 `default`）和 `route`（不带前缀）；顶层增加 `profiles: [{id, name}]`，含默认配置档，按标签顺序。
- **历史、用量、会话等按路由返回数据的接口**：在原有路由键旁增加 `profile` 和 `route`。标题由 GUI 从配置里取（已删除的从 `retired.profiles` 取），接口不重复返回标题。
- **OpenCode 片段**：生成 OpenCode 提供商块的地方（`openCodeRoutingFragmentJSON` 及调用它的接口或命令）增加配置档参数，输出见 §7.2。
- 按 `api/README.md` 的规则同步修改 OpenAPI、Go DTO 和校验、Rust 允许列表（路径里的路由键规则）、GUI 解码器和使用方测试。新 GUI 遇到不支持配置档的旧 Core 时，要提示升级，不能把配置档当成空列表保存。

## 7. OpenCode 配置文件（GUI 原生端）

### 7.1 绑定的保存与读权限

- 绑定保存在 GUI 私有设置里（`apps/gui/src-tauri/src/settings.rs` 的持久化设置），按配置档 ID 记：`{路径, OpenCode 版本 v1/v2}`。一个配置档最多绑定一份文件。
- **权限变化**：现在每次启动都要用户明确选一次文件才允许读。改为：用户用文件选择器绑定过的那份文件，以后启动可以直接读；写入仍然每次都要预览、确认，并先备份。其他路径照旧需要明确选择。
- 绑定的文件不存在、不可读或不是普通文件时，不读不写，界面显示“文件不见了”，提供“重新选择”。
- 默认配置档没有绑定时，照现在的方式显示全局路径 `~/.config/opencode/opencode.json`；第一次明确选择后变成绑定。

### 7.2 写入内容

- **非默认配置档**：只改两部分，其余内容一律不动，写入前先备份（沿用现有编辑器的预览、备份、撤销流程）：
  - 提供商块：v1 写在 `provider`，v2 写在 `providers`，键为 `local-router-<配置档 ID>`：
    - `name`：配置档标题；
    - `baseURL`、`apiKey`：和默认配置档相同；
    - `headers`：`X-ModelRouter-Client: opencode` 和 `X-ModelRouter-Profile: <配置档 ID>`；
    - `models`：这个配置档的路由（ID 不带前缀，上下文和输出上限照现有写法）。
  - 模型字段：`model`、`small_model` 和各 agent 的 `model`，由用户在现有的模型与路由编辑界面里指定，值写成 `local-router-<配置档 ID>/<路由 ID>`。没指定的 agent 不写，沿用全局配置。
- **默认配置档**：保持现在的写法（键 `local-router`，不带配置档请求头）。
- 用独立的提供商键，是为了避免和全局配置里的 `local-router` 按字段合并：合并后会混入另一个配置档的模型列表，请求头也会叠在一起。
- 改了标题之后，jsonc 里的 `name` 要到下一次写入才会更新。GUI 提示“OpenCode 里显示的还是旧名字”，并给出写入按钮。

### 7.3 找回与复制检测

给配置档选择文件时，先读文件里 `local-router-*` 提供商块的 `X-ModelRouter-Profile`：

| 文件里的配置档 ID | 处理 |
|---|---|
| 没有 | 直接绑定，下次写入时加上 |
| 就是当前配置档 | 直接绑定（文件被移动或改名后找回） |
| 另一个配置档，而且那个配置档绑定的文件还在 | 说明这是复制出来的文件。提示：“新建一个配置档给它（新 ID，可以复制那边的路由）”或“取消”。不允许两个配置档共用一个 ID |
| 另一个配置档，但那个配置档绑定的文件不见了 | 提示“把它绑定回 <那个配置档>” |
| 已删除或不存在的 ID | 提示“由当前配置档接管”，下次写入时改写请求头 |

**文件名提醒：** 选中的文件名是 `opencode.json` 或 `opencode.jsonc`，而且不是全局配置目录里的那份时，显示提醒：放在 OpenCode 会运行的项目目录里，它会被当成项目配置自动加载，盖过 MuxHaven 指定的文件；建议放在专门的目录，例如 `~/.config/opencode/profiles/`。

同一个目录里放多份 jsonc 没有限制：绑定按完整路径区分，同目录的文件名本来就不同，默认标题不会撞名。

## 8. GUI

### 8.1 路由流水线页

- 页面顶部加配置档标签栏：第一项是默认配置档，然后按 `profiles` 顺序排列，最后是“+ 新建”。标签显示标题；记住上次所在的标签（本机记住，读写失败时回到默认配置档）。
- 每个标签下面就是现在的流水线页（路由行、搜索、浮窗）。暂存的改动可以跨标签累积，一次“生效”全部提交；有暂存改动的标签显示小圆点。
- 标签的菜单：重命名、重新选择文件、写入 OpenCode 配置、删除（默认配置档没有删除项）。
- 标签旁显示绑定的文件路径和状态：已同步、需要写入（路由列表或标题变了）、文件不见了。

### 8.2 新建配置档

1. 用现有的文件选择器选一份已有的 jsonc，或新建一个位置；
2. 按 §4.4 生成标题和 ID，标题可以当场改；
3. 选择“空的”，或“复制路由自 <某个配置档>”（深拷贝那个配置档的全部路由）；
4. 保存配置（PUT），成功后询问是否立即写入 OpenCode 配置（§7.2）。

### 8.3 提供商页

- 提供商编辑里增加：
  - “隐私风险”开关，说明文字写明“只做标记，不影响路由”；
  - “自定义 User-Agent（选填）”，说明文字写明“填了以后，发往这个提供商的所有请求都用它；不填时推理请求用 OpenCode 自己的 User-Agent，其他请求不带”。
- 标了隐私风险的提供商，在以下地方显示同一个小标记：提供商列表、名单编辑里的卡片和“不参与”列表、组编辑器、实时路由卡片。

### 8.4 实时路由、用量、历史

- 存在非默认配置档时，实时路由卡片、会话列表的“路由”一列、会话详情里，路由名后面都加上配置档标题，例如“implementer · oss”。只有默认配置档时，显示和现在一样。
- 用量和历史页同样显示“路由 · 配置档标题”；已删除的配置档显示原标题并加“（已删除）”。
- 按配置档分组显示不在本期。

### 8.5 菜单栏（`tray.rs`）

存在非默认配置档时，第一层按配置档列出（标题），每个配置档下面才是路由子菜单；只有默认配置档时，结构不变。置顶和恢复名单顺序按路由键调用接口。

## 9. 数据库

不需要新迁移：所有 `endpoint_id` 列的约束已经允许路由键（§1）。实施时要用测试证明：带点、正好 64 字节的路由键，在会写入路由键的每张表（选择、置顶、会话、记录、决策、尝试、用量日历）里都能写入和读出。

## 10. 测试与验收

### 10.1 S1（出站去标识）

见 §2.5。另外 `go run ./scripts/verify fast` 和 `race` 要通过。

### 10.2 Core（S2）

- 解码和校验：配置档 ID 规则、保留字 `default`、ID 不复用（含已删除的）、标题重名（空白和大小写）、同一配置档内路由重名被拒、不同配置档同名允许、路由键最长 64 字节、各项数量上限、`privacy_risk` 和 `user_agent` 的格式。
- 没有 `default_profile` 的文档：GET 返回 `"opencode"`，下一次保存写入。
- PUT 不带 `profiles` 返回 409。
- 请求头：没带 → 默认；有效 ID → 对应配置档；多个值、格式不对、`default`、不存在、已删除 → 400 `profile_not_found`。
- 两个配置档都有 `implementer`、名单不同：请求分别落到各自名单的第一个提供商；置顶一边不影响另一边；会话绑定和记录的路由键分开。
- `/v1/models` 按配置档只列它的路由。
- 删除配置档：进入 `retired.profiles`，路由的当前选择和置顶被清理，请求记录还在。
- 协调器覆盖非默认配置档：时段边界到点后，非默认配置档的首选也按时切换，置顶也按时到期。
- `privacy_risk` 不影响行为：同一份配置分别设 `true` 和 `false`，预览、计划顺序、尝试结果完全相同。
- 自定义 User-Agent：推理、额度查询、模型发现都用它；推理时优先于客户端的 User-Agent；模型下载不受影响。
- §9 的数据库写入和读出测试。

### 10.3 控制接口（S3）

接口测试、OpenAPI 对照、Rust 允许列表接受两种路由键并拒绝格式错误的、GUI 解码器测试。

### 10.4 GUI（S4，`vue-tsc --noEmit && vitest run --maxWorkers=1`，Rust `cargo test`）

- 标签栏：顺序、切换、记住上次的标签、暂存跨标签累积并一次生效。
- 标题：默认取文件名；重名后缀 `-1`、`-2`；手动改名撞名时输入框直接显示加后缀的名字。
- ID：英文文件名直接用；含中文或空格时用 `profile-N`；删除后再新建同名，不复用旧 ID。
- 绑定：重启后不用再选就能读；写入仍要预览确认；文件不见了时的显示和重新选择。
- §7.3 表里的每一种情况。
- 文件名提醒。
- 写入 jsonc（v1 和 v2 各一份）：提供商键、名称、两个请求头、模型列表、模型字段；其他内容一个字节不动；先备份。
- 实时、用量、历史的“路由 · 配置档”显示，已删除配置档的“（已删除）”。
- 菜单栏分组（Rust 测试）。
- 提供商页的隐私开关、自定义 User-Agent 输入和各处的标记。

### 10.5 真实验收（S5，用户执行或授权后执行）

1. 在 `~/.config/opencode/profiles/` 放两份 jsonc，各绑定一个配置档，都有 `implementer` 路由，名单不同。
2. MuxHaven 分别用两份文件启动 OpenCode，各发一轮对话；实时路由页显示两张 `implementer` 卡片、标题不同，各自走自己的名单。
3. 在 router-lab 里用本地假上游，看推理请求的 User-Agent 和 OpenCode 发给 router 的一致，请求头里没有任何 ModelRouter 痕迹。
4. 真实 App 里额度查询正常显示（OpenDesign、CommandCode），用来确认不带 User-Agent 不会被拒（§2.4）。
5. 给一个配置档改标题，重启 App，再把它的 jsonc 移到别处并重新选择，标题和路由都还在。

## 11. 切片与交付

| 切片 | 基线 | 内容 | 完成标准 |
|---|---|---|---|
| S1 出站去标识 | 现在的 main | 第 2 节 | §10.1 全过；单独一个 PR（含本规格），压缩合并 |
| S2 Core 配置档 | 路由策略第一期合并后的 main | §4、§5、§9，含 `privacy_risk`、`user_agent` | §10.2 全过 |
| S3 控制接口 | 同上 | 第 6 节 | §10.3 全过 |
| S4 GUI | 同上 | 第 7、8 节 | §10.4 全过，`bun run build` 通过 |
| S5 验收 | — | §10.5 | 用户确认 |

- S1 不依赖路由策略，可以马上开始，在本分支 `feat/config-profiles` 上做。
- S2–S4 在路由策略第一期合并后，从新的 main 开一个分支来做，合成一个 PR，压缩合并。
- 每个切片结束时，Go 全量测试和 GUI 检查都要通过；已知的基线失败（`supervisor`、`lifecycle_probe`）单独列出，不算本次引入。

## 12. AGENTS.md 修改

在 “Architecture and contracts” 里加两条：

- 对外请求一律经过出口包装：不发 `X-ModelRouter-*`；User-Agent 只能来自客户端（仅推理请求）或提供商的自定义值，否则不发；不允许写死任何 ModelRouter 标识。新增的对外客户端要通过守卫测试。
- 路由键：默认配置档是路由 ID，其他配置档是 `<配置档 ID>.<路由 ID>`；配置档靠 `X-ModelRouter-Profile` 识别，这个请求头只在入口使用。

## 13. 规格里新定下的细节（审阅时请留意）

下面这些是写规格时我根据代码定的，前面讨论时没有明说：

1. **绑定会长期保存，并且允许直接读。** 现在每次启动都要重新选文件才能读；改成绑定过的文件可以直接读，写入仍然每次确认（§7.1）。
2. **默认配置档的 ID 固定为 `default`，标题默认 `"opencode"`**（全局配置文件名是 `opencode.json`），可以改名，不能删除（§3、§4.2）。
3. **请求头写错了就报错，不改走默认配置档**（§5.1）。好处是拼错能马上发现；代价是写错时这个配置文件发不出请求。
4. **配置保存必须带 `profiles`**，防止旧 GUI 把配置档悄悄删掉（§4.6）。
5. **标题比较时英文字母不分大小写**（`OSS` 和 `oss` 算重名），重名由 Core 拒绝、由 GUI 自动加后缀（§4.3、§4.4）。
6. **配置档 ID 最长 31 个字符，最多 16 个配置档，已删除记录最多 256 条**（§4.3）。
7. **一个配置档只绑定一份文件**；复制出来的文件要另建配置档，不允许两个文件共用一个 ID（§7.1、§7.3）。
8. **删除配置档时，清理当前选择和置顶，保留历史**，和删除路由一致（§4.5）。
9. **非默认配置档在 OpenCode 里用独立的提供商键 `local-router-<ID>`**，OpenCode 的模型列表里会同时看到默认的 `local-router` 和它（§7.2）。
10. **客户端的 User-Agent 格式不对时当作没有**，不拒绝请求（§2.3）。
11. **S1 先上线后，额度查询等请求暂时不带 User-Agent**；如果有接口因此拒绝，要等 S2 的自定义 User-Agent 才能解决（§2.4）。
12. **OpenDesign 登录请求体的 `host` 改填本机主机名**（规格初稿漏了这个字段，2026-11-07 补上）。主机名和 magpie 的做法一致，看起来就是一次普通的命令行登录；代价是 OpenDesign 能看到这台 Mac 的名字（比如 `xxx-MacBook-Pro`）。另一个选择是固定填 `opencode`。**用户 2026-11-07 选定本机主机名。**
