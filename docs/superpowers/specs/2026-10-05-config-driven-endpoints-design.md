# 配置驱动的独立 URL Endpoint 设计

- 版本：**R0.2 · 2026-10-05 · APPROVED_FOR_IMPLEMENTATION**。
- canonical base：`main@d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`；写本文前工作区干净，main ahead origin 1 commit。
- 授权：用户在R0.2书面规范及P2修订完成后批准设计，并于2026-10-06再次明确回复“批准”，批准R0.3实施计划，按推荐Subagent-driven执行A+B+C及T0准备；本任务仅执行T0。允许新linked worktree内实现、离线测试/构建及既有依赖只读复用；不授权新依赖安装/下载、commit/merge/push/发布、真实用户状态/凭据或live供应商探测。
- 本文是已获批准的自包含产品/架构规范，不是任务级实施计划；下文R0.2正文约束保持不变，新增字段、默认值、迁移及API合同仍不是已经实现的能力。第15节审阅前措辞保留历史记录，当前授权以文首和末尾批准记录为准。
- `2026-10-04-modular-provider-model-endpoint-design.md` 是获批历史 Slice 1 规范，保留原文、原批准记录与 evidence；本文不继承其后续管理切片的实施授权。

**当前执行状态（最终routine documentation）：T0–T18授权范围完成，最终SPEC/QUALITY修复复核PASS，独立post-fix38commands（36exit0、2expectedexit2），Go2072 pass-events/14SKIP、Bun269/0、rootTS0；待用户验收。** 当前`0.1.0-configured-dev-d16ff063b9af`包SHA`bda4c186a4c71b3a4884b1aea4b3a26ed6caf584b238768e488d10b914513f5e`，NOT_RUN/native=true仅Mac，feature dirtyHEADd5未合main。文首原T0限定、正文能力NOT_RUN及旧交接为历史/规范，不代表当前review/tester仍pending；不改R0.2设计。原9bf68/pre-fix33/失败与TDD characterization/transition记录保留，PSruntime/0500/其它OSnative/真实OpenCode/AI SDK/live限制不变。见[最终交接](../../evidence/config-driven-endpoints/final-handoff.md)及validation。

## 1. 用户目的与已确认方向

用户希望“直接通过配置文件配置任意模型以及任意提供商”，并为多个 subagent 分配不同模型。
最新选择是**不同 baseURL 固定路由**，覆盖此前“同 URL、多 model aliases”的讨论；两种选择器不同时实现。
成功结果：planner、coder、reviewer 分别连接同一 TCP 端口下的 `/plan/v1`、`/code/v1`、`/review/v1`。
客户端均发送 `model="router"`；Router 按 URL 确定 Endpoint，再按其 Offering 确定供应商与实际上游模型，不猜 agent 身份。
多个 agent 即使共用 Harness session ID，也有独立持久绑定，跨重启不串路。

| 已确认方向 | 本规范中的边界 |
|---|---|
| 协议范围 | 新增通用 OpenAI-compatible Chat Completions；保留现有 Go、OpenRouter 两个专属 profile；不做原生 Anthropic/Gemini/Responses |
| 客户端入口 | 一个 data listener，独立路径 baseURL；无独立 alias 实体、重复 alias map、自动新增端口或 agent-ID 路由 |
| model 字段 | 各 Endpoint 的 `/models` 仅列 `router`；请求必须精确匹配，绝不是第二个上游选择器 |
| 上游连接 | 远程 HTTPS；允许本机字面量 loopback HTTP；NoAuth 显式且仅限本地通用 profile |
| 凭据 | Provider 内嵌 env/显式 OpenCode API-key reference；不接受内联密钥、OAuth、managed secret backend |
| 当前事实 | 启动加载的 TOML V2 是唯一当前路由 authority，编译不可变图，重启生效；不自动 upsert 旧 registry |
| 已有会话 | 更改选择仅影响新绑定；原声明删除、停用或关键身份变化时安全拒绝，不迁移、不 fallback |

“任意”指不再用供应商品牌或模型名硬编码准入，并非任意未知协议、鉴权方式、扩展字段或无限对象数量。
厂商兼容入口只有在满足本文 wire subset 时可用；名称可配置不是 tools/reasoning/stream 保真或 live 验证承诺。
本期不增加管理 API/token、CLI/TUI 编辑、热加载、自动 discovery、health/price 路由、key pool、retry/fallback 或动态插件。

## 2. 基线、复用与方案取舍

只读代码锚点（均相对仓库；不是新功能测试证据）：

| 位置 | 当前耦合与设计影响 |
|---|---|
| `internal/config/config.go:20–33,111–149`，`validate.go:172–194` | V1 固定两个 target/model/profile；Target 没有 URL；需独立 V2 严格解码，不能只放宽字段 |
| `internal/upstream/prepare.go:64–145`，`profile.go:38–54` | 固定 URL、Bearer、Go header/OR body、reasoning 表；新增内置通用 profile，不用可执行配置 |
| `internal/gateway/validate.go:61–97,453–541`，`relay.go:333–389,585–726` | 固定本地 alias、文本/tool 输入、SSE DONE、reasoning/usage 处理；V2 需入口上下文，不盲扩协议 |
| `internal/session/service.go:232–252,330–385`，`identity.go:144–151` | V1 固定 schedule、选中凭据 resolve、fingerprint pinning、legacy HMAC；V2 新命名空间不改 V1 算法 |
| `internal/store/bindings.go:13–33`，`requests.go:365–439,450–515` | 当前只有 target/fingerprint；Start/Rebind 已原子写 binding＋inflight，复用事务而非另建协调框架 |
| `internal/store/migrations.go:228–289`，`schema_registry.go:35–99` | 精确 surface/ledger/DDL/FK guard；003 必须扩展 version-aware 校验，不修改 001/002 |
| `internal/app/serve.go:162–181,546–551`，`registry_snapshot.go:35–61` | bootstrap 写死 V1，模型清单固定，snapshot 只认 shadow；必须按 config mode 分支 |
| `internal/control/decode.go:504–588`，`apps/tui/src/api/decode.ts:434–491` | 旧 shadow caps/profile/default/global alias 约束不能直接接 V2 endpoints |
| `internal/app/integrate.go:89–109`，`doctor.go:114–143` | fragment 只有一个 Provider；doctor 当前会 resolve 两个 target，不能沿用为 V2 启动或普通离线检查 |

推荐最小链：`typed TOML V2 → immutable configured graph → Endpoint → Offering → Provider/Model → durable binding → selected credential → single Dispatcher`。
复用现有 domain ID/文本校验、事务、限流、relay、completion/recovery、脱敏 serializer 和客户端构建身份机制。
configured graph 不含持久 timestamps/verification 更新；复用语义，不伪造 registry records，不强塞旧 Endpoint.PublicModelAlias。
V2 使用独立的 configured Endpoint 类型（ID、path、selection）；旧 shadow Endpoint 和五张表仍按历史 closed contract 校验。
这不要求删除现有 Provider/Model/Offering 类型，不增加通用 Repository、strategy JSON、plugin host 或 Credential 配置清单。

替代方案“每次启动将文件同步进五表”需要覆盖/删除/provenance 冲突规则，制造文件与 DB 双 authority，不采用。
替代方案“先管理 API 再选路”先引入写认证和 secret 生命周期，不能更快实现用户的文件配置目标，不采用。
推荐方案的代价明确：切换需重启；旧绑定要继续使用，旧声明必须保留；当前图和历史 shadow 必须分开显示。

## 3. TOML V2 closed schema

### 3.1 解码、职责与公共边界

先仅识别根 `schema_version`，随后进入 V1 或 V2 对应的严格 decoder；不先用 V1 struct 解码 V2，不试探回退。
V1 保留原键、默认值、校验、模型、schedule、credential resolve、fingerprint 及 paid-request 语义。
V2 仅允许根键 `schema_version`、`server`、`session`、`providers`、`models`、`offerings`、`endpoints`。
必需 `schema_version=2`、server，以及四个非空对象 map；session 可省略。V1 的 model/routing/targets/prices 在 V2 均拒绝。
未知键、重复 table/key、错误类型、缺字段、超限、非法枚举或悬空引用均失败；不把空字符串当省略，不静默清洗/截断。
TOML 配置不做环境变量/文件内容插值，不支持 `{env:...}` / `{file:...}` 读取；reference 的字面字段由 resolver 另行处理。
所有错误只给 stable category 和已知 schema 字段位置，不回显原始值、未知键文本、URL、reference 或原始 TOML 错误片段。
V2配置错误闭合为config_invalid_syntax/config_unknown_key/config_invalid_schema/config_invalid_address/config_invalid_provider/config_invalid_model/config_invalid_offering/config_invalid_endpoint/config_capacity；文件读取失败为config_read_failed，CLI均exit2。
URL/credential-reference形状错误归Provider，缺Provider/Model或错误profile归Offering，缺Offering/重复公开路径归Endpoint；不靠错误文本分支。

| 类别 | 所有权与身份 |
|---|---|
| Provider | ID、display、adapter、API base URL、enabled、唯一内嵌 credential reference；无模型选择 |
| Model | canonical ID、display、context/output 限制、enabled；不代表跨 Provider capability 一致 |
| Offering | Provider/Model 引用、实际 upstream model ID、wire profile、声明的 tool/stream 能力及专属约束 |
| Endpoint | stable ID、公开单段 path prefix、选定 Offering、enabled；同一个路由项，不另建 Alias 实体 |

四类 ID 来自 table 名：`^[a-z0-9][a-z0-9._-]{0,63}$`，最多 64 ASCII bytes，分别在本类型 map 内唯一。
公开/模型文本为有效 UTF-8，拒绝 C0/DEL/C1 控制字符；display_name 与配置 upstream_model 必需，1–256 bytes，不自动 trim。
upstream_model（DTO 名为 upstream_model_id）不套 slug 规则，可含 slash、colon 等模型语法；display 文本不参与绑定身份。
配置文件 ≤1 MiB；包含停用项在内最多 **8 Providers / 16 Models / 32 Offerings / 16 Endpoints**。
每类至少 1 项；允许未被选中的合法 Offering，便于保留旧绑定；至少一个 Endpoint 启用。
所有数值为 TOML integer，不接受字符串/浮点冒充；所有 bool 为实际 boolean。

### 3.2 精确允许键、必需字段与默认值

下表之外没有配置键；各变体不适用的键即使为空也拒绝。

| Table | 必需字段 | 可选字段及默认 |
|---|---|---|
| `[server]` | `data_addr`、`control_addr` | 无；沿用 IPv4 `127.0.0.1`、两个不同端口 1024–65535；不增 listener |
| `[session]` | table 出现时无必需字段 | `idle_ttl="24h"`，只有该值有效；省略 table 同默认 |
| `[providers.ID]` | `display_name`、`adapter`、`base_url`、`credential_source` | `enabled=true`；credential 变体字段见下文 |
| `[models.ID]` | `display_name`、`context_limit`、`output_limit` | `enabled=true` |
| `[offerings.ID]` | `provider`、`model`、`upstream_model`、`wire_profile` | `enabled=true`、`supports_tools=false`、`supports_stream=false`；仅 OR profile 有下述专属字段 |
| `[endpoints.ID]` | `display_name`、`path_prefix`、`offering` | `enabled=true` |

V2 listener地址使用规范十进制端口、无前导零；V1仍按原校验器处理，不通过V2规则改历史文件。

adapter 闭合集合：`openai_compatible / opencode_zen / openrouter`。
wire_profile 闭合集合：`openai-chat-v1 / go-deepseek-v1 / openrouter-deepseek-v1`，分别只配上述对应 adapter。
Provider credential_source 闭合集合：`env / opencode / none`；none 是显式 NoAuth，不是缺省、缺 key 或 resolver fallback。

| credential_source | 同 Provider 的必需字段 | 互斥与字节边界 |
|---|---|---|
| `env` | `credential_env` | `^[A-Za-z_][A-Za-z0-9_]{0,127}$`；禁止另外两个 reference 字段 |
| `opencode` | `credential_file`、`credential_provider_id` | 文件路径 1–4096 UTF-8 bytes、绝对本地路径；selector 1–256 UTF-8 bytes、无控制字符；禁止 env 字段 |
| `none` | 无 reference 字段 | 三个 reference 字段全部禁止；仅 openai_compatible＋字面 loopback URL 合法 |

credential_file 仅词法验证：有效 UTF-8、无控制字符，沿用现有本地绝对路径、非 URL、非设备/目录/DOS namespace 规则；不 Stat/open 文件。
真正 resolve 时继续使用 private-file owner/permission/ACL/no-symlink 边界和现有 1 MiB auth-file cap；只选显式 `type=api` entry。
V2 resolve 得到的 Bearer key 必须是 1–8192 printable ASCII bytes、无空白/控制字符；失败报 credential_unavailable，值不回显。
不创建内嵌 reference 的独立配置 ID/list；当前 DTO 在 Provider 上展示 source/state；旧 DB Credential metadata 仍是独立历史对象。
`managed_local` 仍仅为旧 metadata 可识别种类，不成为 V2 配置或 resolver backend。

Model 的 limits 为 1–2147483647，output_limit ≤ context_limit。
它们供客户端 limits 声明及显式 max_tokens/max_completion_tokens 上限校验；本期不增加 tokenizer 或承诺准确预判 context tokens。
省略请求输出上限时不注入新默认上限；8 MiB body cap 保留，上游 context 超限按安全 upstream error 处理。
Offering 的 Provider/Model 必须存在；`(provider, upstream_model, wire_profile)` 不重复；ID 与 upstream_model 是不同概念。
所有 Endpoint 的 offering 引用必须存在；启用 Endpoint 的 Offering、Provider、Model 均须启用，否则启动失败。
未被当前 selection 使用的停用项仍须字段/引用合法；某旧绑定引用的项停用不修复绑定，按第 8 节拒绝。
supports_* 仅是操作者的显式能力声明，不是上游验证；默认 false 可避免把任意模型误报为支持 tools/stream。

### 3.3 两个专属 profile 的 V2 表示

- `opencode_zen + go-deepseek-v1`：base_url 必须精确为 `https://opencode.ai/zen/go/v1`，upstream_model 必须为 `deepseek-v4.1-flash`；env/opencode 必需，none 禁止。
- `openrouter + openrouter-deepseek-v1`：base_url 必须精确为 `https://openrouter.ai/api/v1`，upstream_model 必须为 `deepseek/deepseek-v4.1-flash`；env/opencode 必需。
- OR Offering 额外必需 `provider_slug`、`zdr=true`、`max_prompt_price_usd_per_million`、`max_completion_price_usd_per_million`；其它 profile 禁止这些键。
- provider_slug 1–128 printable ASCII bytes、无空白，沿用禁止 DeepSeek 官方 host slug 的约束；仅为 OR host constraint，不是 credential selector。
- 两个价格均为字符串，1–32 bytes，`^[0-9]+(\.[0-9]{1,9})?$`，非负；内部以精确十进制规范化，不经过 float。
- OR body 固定 only=[slug]、allow_fallbacks=false、require_parameters=true、data_collection=deny、zdr=true、paired max_price；客户端不可覆盖。
- Go 仅发送现有 x-opencode-session HMAC 和 truthful User-Agent；OR 保留 reasoning/details 映射。V1 永不自动改为 generic。
- generic 可表示兼容 broker 的其他模型，但**不继承**专属 OR host/ZDR/价格承诺，也不猜厂商字段；必须显式选择 generic adapter/profile。

### 3.4 完整合成配置例子

这是目标 V2 schema 的完整合法例子，非当前 binary 可用文件、非 live 供应商断言。域名/model/env name 均为合成值；没有密钥值。
review 使用本机兼容服务的合成模型名，实际运行需要用户自行配置该服务；配置检查不验证其安装或模型存在。
三个subagent示例均假设选定的实际上游服务/模型支持本规范的标准tools与stream，尤其reviewer须能通过客户端工具读取合成文件并完成审阅续轮。
例子中的supports_tools/supports_stream=true只是操作者的declared capabilities，不是observed/live verified；其它Offering省略字段时仍默认false，不改变第3.2/6节拒绝契约。

```toml
schema_version = 2

[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"

[session]
idle_ttl = "24h"

[providers.cloud-chat]
display_name = "Example Chat Cloud"
adapter = "openai_compatible"
base_url = "https://chat.example.invalid/v1"
credential_source = "env"
credential_env = "EXAMPLE_CHAT_API_KEY"

[providers.cloud-code]
display_name = "Example Code Cloud"
adapter = "openai_compatible"
base_url = "https://code.example.invalid/api/v1"
credential_source = "env"
credential_env = "EXAMPLE_CODE_API_KEY"

[providers.local-review]
display_name = "Local Compatible Review"
adapter = "openai_compatible"
base_url = "http://127.0.0.1:11434/v1"
credential_source = "none"

[models.chat]
display_name = "Example Chat"
context_limit = 65536
output_limit = 8192

[models.code]
display_name = "Example Code"
context_limit = 131072
output_limit = 16384

[models.review]
display_name = "Example Local Review"
context_limit = 32768
output_limit = 4096

[offerings.cloud-chat]
provider = "cloud-chat"
model = "chat"
upstream_model = "example/chat-x"
wire_profile = "openai-chat-v1"
supports_tools = true
supports_stream = true

[offerings.cloud-code]
provider = "cloud-code"
model = "code"
upstream_model = "example/code-y"
wire_profile = "openai-chat-v1"
supports_tools = true
supports_stream = true

[offerings.local-review]
provider = "local-review"
model = "review"
upstream_model = "example-review:local"
wire_profile = "openai-chat-v1"
supports_tools = true
supports_stream = true

[endpoints.plan]
display_name = "Planner route"
path_prefix = "/plan"
offering = "cloud-chat"

[endpoints.code]
display_name = "Coder route"
path_prefix = "/code"
offering = "cloud-code"

[endpoints.review]
display_name = "Reviewer route"
path_prefix = "/review"
offering = "local-review"
```

## 4. URL 与鉴权信任边界

base_url 为 1–2048 ASCII bytes 的绝对 URL，scheme 只接受小写 https/http；无 userinfo/query（含空 `?`）/fragment（含空 `#`）、控制字符、反斜线或 percent escape。
host 为规范 ASCII DNS 名或标准 IP literal；DNS labels 仅字母数字/连字符，长度 1–63、首尾非连字符、总长 ≤253；转小写，无尾随点。
IPv4 必须标准四段十进制、各段无前导零；IPv6 采用 bracket＋规范压缩形式，禁止 zone、IPv4-mapped 地址及歧义数字 host；显式 port 为十进制 1–65535，无前导零。
API path 为空或由非空 `[A-Za-z0-9._~-]+` 段组成；拒绝 dot/dot-dot 段、重复 slash；最多一个尾 slash 可去除，显式 HTTPS :443 可去除。
不能把需要 query 鉴权、特殊编码路径或非 Bearer 的服务假称本期兼容；不增加 escape hatch。
chat URL 由规范 base 的 API path **追加** `/chat/completions`，不把请求 body、query、Host 或 absolute URL 用于构建上游。

本期“字面 loopback”**精确定义为 127.0.0.1 或 [::1]**，不是整个 127/8，不含 localhost/DNS 别名。
HTTP 仅允许 generic adapter、上述两种 literal host、显式合法 port；HTTPS 的 none 也只允许上述 literal host＋generic。
远程 HTTPS 必须 env/opencode；HTTP localhost、127.0.0.1.evil、0.0.0.0、整数 IP、其它 127 地址、zone 或远程 host 均拒绝。
本地 HTTP 可显式使用 env/opencode；none 时不调用 resolver、不发送 Authorization/Proxy-Authorization/Cookie/客户端 session header。
Router 的 data/control token 与 session HMAC key 隔离照旧，NoAuth 不免除本地 data token。

配置文件属于可信操作者边界；HTTPS 可连接其显式配置的内部服务，不承诺通过 DNS/IP 分类实现通用 SSRF 防火墙。
启动不解析 DNS；只有获准的实际请求才 DNS/dial。TLS 保持证书/hostname 验证，不提供 insecure_skip_verify 或任意 CA/header 选项。
V2 transport 直连，Proxy=nil，不继承 HTTP_PROXY/HTTPS_PROXY 作为另一套可注入目的地/鉴权策略；V1 transport 行为不改。
生产 dispatch 仍直接使用一个 RoundTrip、GetBody=nil；不使用会跟随 redirect 的 client，不转发 Location 或重发凭据。
上游 header 全部重新构造，只含 profile 所需字段；客户端 Authorization/Proxy-Authorization、Cookie、Host、agent/session 原文和未知 header 不透传。

## 5. HTTP 入口、路径与请求 model

Endpoint.path_prefix 必需，正则 `^/[a-z][a-z0-9_-]{0,31}$`，2–33 ASCII bytes，全配置（包括停用项）唯一。
保留段 `v1 / healthz / api / control` 不可用；稳定 ID 与 path 是一个路由项的两个属性，不产生独立 routing map 配置。
V2 只接受 `GET {prefix}/v1/models`、`POST {prefix}/v1/chat/completions`，均要求 data token；`GET /healthz` 保持 Host/Origin 检查的无鉴权 alive/ready。
`/plan/v1` 是 SDK baseURL，不是需要 redirect 到 slash 的页面；不提供该 base 本身的 handler。
V2 的根 `/v1/models`、`/v1/chat/completions` 返回 404，无默认 Endpoint/fallthrough；V1 mode 保留原固定 `/v1` 行为。
control 是另一个既有 listener，不通过 data prefix 访问；任意 Endpoint 不新增 listener。

V2 顺序：Host/Origin → 精确 health exception 或 data-token 校验 → raw path/route/method → body/media/size/limiter → model/通用shape/session → binding/selected profile校验 → credential → atomic Start → dispatch。
health exception 仅原始 RequestURI 精确为 /healthz；GET 才响应，错误 method 为405；带 query/编码的相似路径不享受无鉴权例外。
检查原始 origin-form RequestURI：禁止 query、percent encoding、反斜线、dot/dot-dot、重复 slash、非 ASCII、尾 slash 与 absolute-form；不只检查已经解码/清洗的 URL.Path。
不以 Go ServeMux 的自动 clean/slash redirect 实现入口；无鉴权 redirect、路径纠正或 301/302/307/308。
认证错误 401，Host/Origin 错误 403，畸形路径 400，未知或停用 Endpoint 404，已知资源错误 method 405＋Allow；错误不反射路径/值。
对应static category为unauthorized/forbidden/invalid_path/endpoint_not_found/endpoint_unavailable/method_not_allowed；使用现有bounded local error形状，credential_unavailable为503，绑定变化为409。
models 返回固定 `{"object":"list","data":[{"id":"router","object":"model","owned_by":"local"}]}`，不列其它路由或 upstream catalog。
POST 必须有字符串 model，精确为 `router`；缺失/错误类型 400，其它值 404 unknown_model；不接受任意非空值然后静默忽略。
路径先确定 Endpoint ID，body.model 仅校验协议占位值；实际上游 model 一定改为被绑定 Offering.upstream_model。
入口错配、无效 model、参数、session 或凭据不会导致默认路由、跨 Endpoint fallback 或上游 dispatch。

## 6. 内置 wire subset 与请求/响应保真边界

新增 profile 为内置 `openai-chat-v1`；配置不提供任意 JSON merge、headers、auth header name、转换脚本或 protocol plugin。
V2 顶层允许：model、messages、stream、stream_options、max_tokens、max_completion_tokens、temperature、n、tools、tool_choice；reasoning_effort 仅两个专属 profile 可用。
messages 必需非空 array；stream 默认 false；n 省略或精确 1；两个 max 参数互斥，为正 integer 且 ≤2147483647 和**实际绑定 Model**的 output_limit。
temperature 若提供为有限 JSON number，0–2；stream_options 只允许 include_usage boolean，且只在 stream=true 时使用。
stream=true 要求 Offering.supports_stream；tools/tool_choice、消息tool_calls或role=tool均要求supports_tools，未声明能力在resolve/dispatch前拒绝。
provider/models/route/base_url/api_key/plugins/transforms、Responses input/store/previous_response_id、未知顶层参数一律拒绝，不 strip 后重试。
generic 不接受 reasoning_effort、reasoning_content、reasoning_details 或厂商 message 扩展，不把原生 reasoning/signature 映射到 content。

V2 message 只允许 role/content/name/tool_calls/tool_call_id；专属 profile 的 assistant 可额外含本地 reasoning_content/reasoning_details，沿用完整签名与 collision 规则。
专属reasoning_effort若提供为1–64 printable ASCII string、无空白；reasoning_content为string/null，reasoning_details为opaque array/null，OR有reasoning text时须非空details；不验证签名真伪或跨厂商来源。
role 仅 system/user/assistant/tool；content 仅 string 或 `{type="text",text=string}` 数组，不支持 image/audio/video、developer、legacy function_call。
assistant 可在 tool_calls 时使用 null/省略 content；其余 content/role 约束沿用文本/tool 历史合同；工具结果须完整匹配 outstanding IDs。
name/function name 为 `[A-Za-z0-9_-]{1,64}`；tool-call ID 为 1–256 printable ASCII bytes、无空白；orphan/duplicate/unresolved history 拒绝。
tool 只允许 type=function、function={name,description?,parameters?,strict?}；description 为 string、parameters 为 JSON object、strict 为 bool。
工具 schema 内容保持 opaque JSON 数据（受总 body/depth/duplicate 限制），不是可执行 policy；不安装 JSON Schema 引擎。
tool_call 只允许 id/type/function={name,arguments}，arguments 为 string；tool_choice 仅 auto/none/required 或具名 function 形状。
V2 嵌套已知非-schema对象的未知键也拒绝；RawMessage 保持数字、arguments 和 schema，不经 float 或重写用户内容。
所有 profile-aware 参数/能力/历史检查在选定 binding 后、credential resolve/Start 前完成，按实际绑定 Offering 而非新默认 selection 校验；V1 原验收顺序与行为不借此重写。
没有自动reasoning-history迁移；操作者手工向另一Endpoint提交历史的厂商语义不由字段相似性保证，不能声称只检查details存在便已验证签名/来源。

generic 成功 nonstream 必须是单个有效 JSON object，choices 为一个 index=0 的 choice，含 assistant message 和字符串 finish_reason；标准 content 为 string/null，tool_calls 若存在须有完整 id/type/function{name,arguments}。
generic stream 的 JSON data 为 object，choices 是空数组（仅 usage-only）或单个 index=0 的 delta choice；role-only/content/tool-call fragments/finish_reason 均按标准类型校验，不把分片当完整 arguments JSON。
无 data 的 SSE keepalive/comment 可原样转发；非空 data 必须是上述 JSON 或 [DONE]。正常完成必须实际收到 [DONE]，不把非Chat/nonnormal EOF视为成功。
使用现有 bounded SSE scanner、错误 frame/Content-Type 检查、取消/commit/completion 语义；EOF 不等于完成，不合成 DONE。
generic 标准 content/tool_calls 的 ID、arguments 分片及成功响应额外字段保持 opaque，不执行厂商映射；额外 reasoning 输出不构成支持其 replay 的承诺。
成功响应的实际 model 字段可原样保留；它不是客户端可用路由列表，也不会影响 binding。两专属 profile 保留已验证 mapping。
上游非 2xx/error frame/invalid representation 只给 static local error；不透传 raw error body、鉴权/代理/Location headers。
成功内容只经受限 relay 暂存；messages、response content、tool names/arguments、reasoning、secret bytes 不进入SQLite/WAL、日志、错误、快照或evidence；private identity只存非secret引用。
usage 只解释 prompt_tokens、completion_tokens、prompt_tokens_details.cached_tokens，计数为非负 int64，cached ≤ prompt；缺失/null 为 unknown，不填零。
支持 usage-only SSE；缺失为 missing，部分为 partial，错误形状为 invalid；total_tokens/额外字段不参与推导。2026-10-27 修正首 token 计时：首次成功交付的非空正文、配置的 reasoning 字段、工具函数名或参数片段都可触发；工具 id/type、null、空字符串、心跳、role-only 和 usage-only 不触发。工具参数仍不作为正文展示或持久化。
V2 不新增价格 snapshots；估价与 price_revision 为 null。cost_kind 由 profile 明确分类为 openai_compatible / go_quota_equivalent / openrouter_inference，不把 generic 误归 Go。
缺能力或上游拒绝不会自动删除参数、改 profile、换模型或再次请求。

## 7. 不可变运行图与启动边界

按 mode 解码/校验完整文件 → compile 并冻结 graph → private state/instance lock/Router 自有 tokens → store migration/完整性 → mode-specific shadow 处理 → recovery → dispatcher/snapshot → 两 listener。
config check、compile、bootstrap 分类及普通 V2 doctor 均不读取 env value、不 Stat/open auth file、不 resolve secret、不做 DNS/model discovery/health probe。
Router 自有 data/control/HMAC secrets 仍按既有启动步骤读取，不属于上游 secret。
V2 doctor 默认只报告 schema/reference 已配置与未检查；V1 doctor 的既有显式本地观察行为不扩散为启动行为。
V2 doctor --live 本期拒绝为不支持，不能把多 Offering 自动变成付费遍历；V1 已有显式 live gate 保留，本文不运行它。
文件缺失、未知 schema、坏引用/路径/profile/URL/cap，以及 store/migration/legacy shadow integrity 错误均在 listener 前失败、逆序释放资源。
无有效 config 时不使用 DB 的影子记录兜底；V2 不调用只能接 V1 的 legacyRegistrySeed 构造器。
磁盘文件改动不改变 process graph；运行中只观察本次加载图，不 watcher、不后台 sync、不把新磁盘内容显示为已生效。

## 8. Endpoint 命名空间、pinning 与变更规则

V2 session HMAC 对 length-prefixed tuple `("local-llm-router/v2/endpoint-session", endpoint_stable_id, raw_session_id)` 使用原安装 HMAC key。
每段长度为现有算法使用的 8-byte big-endian byte count；输出 lowercase SHA-256 hex。固定 domain 分离与 length prefix 防串键/拼接歧义。
既有四种 session header、1–256 printable ASCII、冲突拒绝规则保留；raw session 不持久、不发送 generic 上游。
V2 store 的 LocalModel 固定 `router`；V1 仍用原 `("opencode", localModel, rawSessionID)` 算法及原 LocalModel/TargetFingerprint。
不同 Endpoint＋同 raw session 不共享 binding；同 Endpoint＋同 raw session 的不同 agent 共享绑定，这是显式入口语义，不自动识别 agent。
path/listener 地址不是 namespace：相同 stable ID 改 path 后新路径可找到原绑定，旧路径 404；换 ID 表示新入口，不能冒充原绑定。

新绑定先读取当前 Endpoint.offering；已有有效绑定先使用自己冻结的 Offering ID，**不重新读取默认 selection 选路**。
canonical route identity 包含 Endpoint/Offering/Provider/Model IDs、canonical base URL、adapter/profile、实际 upstream model、credential source/reference、Model limits、supports_*、OR policy；chat URL 从 base 确定性派生，不重复持久同一路径。
固定字段顺序、互斥字段显式空值、规范 decimal/URL 后 SHA-256；identity/fingerprint 为 private，只进入内部 binding/records，不能输出到 DTO/CLI/error/log。
reference identity使用配置的字面env名/auth路径/selector，不通过Stat、symlink解析或secret内容做等价判断；纯安全词法path检查不改写该引用身份。
排除 display、enabled 的数值、path、默认 selection、listener、timestamps、secret value；enabled 另行检查，停用不因为 hash 不变而放行。
每次请求要求当前加载图仍有同 ID 的原 Offering/Provider/Model 且启用，并与冻结 identity/fingerprint 完全一致。
任何缺失、关键变更或 identity bundle 不一致均拒绝；不把持久引用当成绕过当前配置的旧 URL/key 保留通道。

| 重启后的变更 | 有效旧绑定 | 新绑定 |
|---|---|---|
| Endpoint.offering 换为 B，原 A 完整启用且不变 | 继续 A | 使用 B |
| A 删除、Provider/Model 停用、URL/model/profile/reference/limits/capability/OR policy 改变 | 409 binding_target_changed，0 dispatch | 使用当前合法 selection |
| Endpoint path 改、stable ID 保留 | 更新客户端 baseURL 后可继续；旧路径 404 | 新路径创建 |
| Endpoint 不存在或停用 | 入口层 404，不寻找其它 Endpoint | 同样拒绝 |
| 仅 display 或文件顺序/注释变 | 继续，不伪造切换 | 当前 selection |
| secret 值在同一 reference 下轮换 | 每请求 resolve 当前值；不靠 fingerprint 检测 key 内容变化 | 同一 reference 规则 |

env 读取的是 process 环境；opencode 显式文件可动态替换。没有 key cache、hash secret、rotation 防止承诺或 source fallback。
这是“冻结 reference identity”，不是冻结 secret bytes；只有匹配当前声明的**选中** reference 可 resolve，none 不调用 resolver。
24h idle expiry、clock rollback 不过期、内存/durable activity MAX、零 in-flight 才 rebind 等规则保留。
已安全到期的 key 可开始新生命周期并选择当前 Offering；不把配置变更当成强制到期或自动迁移。
keyed lock/in-flight protection 使用 Endpoint namespace；全局并发仍 8，binding/内存协调 cap 合计 10000，不按 Endpoint 乘倍。
SQL 外 resolve，成功后在同一 Start/Rebind 事务写 binding 身份与 inflight record，commit 后才 Prepare/单 RoundTrip；immutable graph 无运行中 CAS switch。
冲突、取消、凭据/事务失败都不重新选择；凭据失败 0 dispatch，正常路径最多 1，recovery 不重放。
single-dispatch是Router应用层保证，不代表客户端不会自行重试或generic broker内部永不重试/选host；专属OR仍显式禁其fallback。

## 9. 003 持久身份与迁移兼容

建议新增 `003_configured_binding_identity.sql`，不建立 current-registry 表，不修改 001/002 文件字节/checksum。
仅为现有 session_bindings/request_records 追加可空字段；旧字段含义在 V1 保留，V2 的 target_id 为 Offering ID，created_band/dispatch_band 为 `manual`。

| 新列 | session_bindings | request_records |
|---|---|---|
| `v2_identity_version INTEGER` | null=legacy；V2=1 | 同 binding 创建该请求时的 version |
| `endpoint_id / offering_id / provider_id / model_id TEXT` | 四个 stable slug IDs | 同请求冻结的四个 IDs，可观察/过滤历史 |
| `route_identity_json TEXT` | 私有 closed typed identity，≤32768 UTF-8 bytes | 不新增此列；既有 target_fingerprint/upstream_model 足以配合上述 IDs 记录请求身份 |

V1 bundle 全 null；V2 binding 六列全非 null、version=1，四 ID 合法且 identity 内对应关系/fingerprint 与列相符；部分 bundle 均拒绝。
JSON 不是任意 map：以下键按所列顺序全部存在，采用标准 typed struct JSON、无尾随空白；未知/重复键拒绝，hash即其完整bytes的SHA-256：
`version, endpoint_id, offering_id, provider_id, model_id, base_url, adapter, wire_profile, upstream_model, credential_source, credential_env, credential_file, credential_provider_id, context_limit, output_limit, supports_tools, supports_stream, provider_slug, zdr, max_prompt_price, max_completion_price`。
version 为integer 1；两个limits为integer；supports_*与zdr为bool；其它为string。互斥reference未使用项为""；非OR的slug/prices为""、zdr=false；OR价格转为去整数前导零/小数尾零的精确decimal（零为"0"），不编码RatString或float。
reference bounds、URL/model bounds 和固定 enum 共同限制其序列化；32 KiB cap 另行强制，不能接受超限后截断。
request 的五列同为 null 或有效 V2 bundle；同 Start 必须等于绑定当时 ID/version，target_id=offering_id，target_fingerprint 匹配该代身份。
不对四个 IDs 增加指向旧 shadow 五表的 FK：V2 current graph 不在 DB，删除配置声明是请求拒绝，不是恢复 seed 或虚构 DB records 的理由。
003 用事务内 DDL＋ledger＋完整 surface/bundle 校验，旧行新增列自然为 null，不 UPDATE/backfill 旧 target/HMAC/model/usage/history/provenance。
新增列有实际SQL类型、version/字节上限/整组null或非null CHECK，schema guard验证其定义；typed JSON/hash对应关系由store写边界及启动逐行校验。无新trigger/index、无全表重建或通用JSON数据库框架。
schema guard 覆盖 001/002/003 columns/indexes/ledger；version≥2 仍验证原五表 DDL/CHECK/FK/autoindexes，不因达到 003 跳过它们。
多/少 table/column/index、extra view/trigger、checksum mismatch、too-new、非法 identity bundle/fingerprint 均 fail-closed。
迁移失败回滚到迁移前版本；多次 migration 不是同一整体事务；保留 read-only preflight、FK-on connections、private temp 与 WAL 边界。

Start 首次创建、reuse 检查、RebindExpired 替换时，identity bundle 与请求行同事务；同代不允许更换身份，新代必须证明 24h/无 in-flight。
V2 新请求在 Start 写已知 profile cost_kind，金额/usage 仍 null；避免因 Offering ID 恰为 openrouter/opencode-go 被 legacy aggregate 的 target fallback 误归类。
Complete、recovery、retention 仍使用原 session_hash/local_model/generation 协调；旧 completion 不覆盖新代，recovery 不补模型/usage/金额、不网络重放。
绑定 cleanup 与新身份列同生命周期；仍 14-day/50000 terminal requests、1000 batch，不增加无限 identity history 表。
snapshot projection 只读取 IDs/version，不批量公开/缓存 private identity JSON；启动 bundle 检查按行处理，不能一次读入 10000×32 KiB blob。

新 binary 在 fresh/V1/V2 DB 均可前向到 003；当前旧 binary latest=002，打开 003 报 store_schema_too_new，不能直接降级。
新 binary 的 V1 config mode 可继续原 V1 binding keys；V2↔V1 mode 切换不复用、重写或推断另一模式的 bindings。
切回相同 V2 ID/config 可遇到原未过期 V2 绑定，继续按匹配规则；不把 mode 切换当 reset。
升级前需完全停机的一致备份；旧 binary 恢复只靠明确授权恢复原 DB/sidecars/state，舍弃备份后记录；没有 down migration 或自动恢复旧密钥。

## 10. 旧 shadow、fresh V2 与完整性

V1 mode 继续原原子 legacy bootstrap：空五表导入精确 2/2/1/2/1；已完成 marker 后零 writes，drift 不覆盖、不刷新来源/timestamps。
V2 mode 永不导入 current graph；fresh DB 的五张 legacy 表全部空且无 marker 是**合法未导入**，不是 partial，也不伪造 default/legacy credentials。
任一旧表非空即必须有有效历史完成凭据、原 profile/domain/caps/reference graph；非空无 marker、坏 marker、坏图或超历史 caps 在监听前拒绝。
V2 启动仍读取/校验 retained shadow（或确证全空）；不能以“它不选路”为由忽略 DB 损坏。旧 bootstrap_version/source fingerprint 永不改写。
V2→V1 后若五表仍全空，才按当前有效 V1 配置首次原子导入；已有完成凭据仍不 re-import。
本期不允许 5 表写管理，也不扩大其历史 caps；扩大的是新 configured graph/DTO，不是 seed lifetime 或 legacy schema pairing。

读取合同：V1 有效比较为 matches_import/drifted；V2 没有对应 legacy source projection，为 not_applicable，checked time null；fresh V2 为 not_imported。
registry.ready在V1必须有实际比较时间与matches_import/drifted，在V2必须not_applicable/null；not_imported只用于V2全空、not_applicable/null；unavailable为unknown/null＋空数组。三种空/未知状态不能互相合成。
retained Credential始终保留旧unknown/not_checked及null checked_time，不借V2的Provider请求观察更新历史shadow。
运行期 retained shadow 读取失败为 unavailable/unknown，不借缓存冒充 ready，不自动修复、同步、停 Core 或切路由；下一次启动仍完整验证。
snapshot durable 读取失败保留既有完整 unavailable/stale 边界；configured 静态图可单独显示为加载事实，但不能因此冒称 durable session/telemetry 可用。

## 11. Control、CLI/TUI 与来源隔离

### 11.1 同发行版 API 2 合同

采用 **APIVersion=2**、只提供 `/api/v2/snapshot`、`/api/v2/events`，同时适用于新 binary 的 V1/V2 config mode。
不提供 API1 双 producer/decoder；旧 Core 的 API1 数据不能被新客户端合成为空 configured/shadow。
CLI/TUI/Core 仍只保证同 version/commit 发行版；major/build mismatch 或缺 required envelope 明确 incompatible，dev/none/unknown 仅未核验开发身份。
API2 地址 404/405 提示地址或同发行版合同不匹配，不循环尝试 API1；网络不可达仍是 unavailable，不伪报兼容。
producer 仅序列化白名单 DTO；decoder 忽略 unknown additive 字段，但严格检查 known required/type/enum/nullability/count/graph。
OpenAPI、Go DTO/dtoSchemas、生成 TS、Go CLI decoder、TS decoder/state clone/freeze 同步；旧 global-alias validator 不用于 configured endpoints。

| required section/字段 | 形状、语义及闭合枚举 |
|---|---|
| root | api_version=2、core_build、server_epoch(UUID)、sequence(非负 decimal int64 string)、generated_at、config_revision(64-hex)、data_state=ready/unavailable、routing_mode=legacy_v1/configured_v2 |
| status | ready、telemetry_degraded、inflight_requests；legacy_schedule 在 V1 为原 pricing_band/next_boundary_at/new_session_target 对象，在 V2 为 null，不虚构单一 target/band |
| settings | config_path≤4096 bytes、data_addr/control_addr、session_idle_ttl_seconds=86400；无上游 URL/reference |
| legacy_settings | V1 的 local_model、calendar_timezone、peak_weekdays、peak_windows、targets及原target price/credential observations；公共config_path/listeners/TTL只在settings，不重复；V2为null |
| configured | role=configured、source=loaded_toml_v2、state=ready/inactive、完整 providers/models/offerings/endpoints 数组；V1 inactive＋空数组 |
| registry | role=shadow、source=retained_legacy_registry、state=ready/not_imported/unavailable；configuration_match=matches_import/drifted/not_applicable/unknown、nullable configuration_checked_at；原五类脱敏数组 |
| sessions / recent_requests | 保留原非内容字段；新增 local_model 与 nullable route_identity={endpoint_id,offering_id,provider_id,model_id}；历史 V1 的 route_identity 为 null，不能从当前图猜补 |
| counts / truncated | 保留全 retained totals、100/50 可见列表 flags；数字不可表示为 JS safe integer 时 nullable unknown，不制造已知零 |
| usage_today_utc | 原两类 retained-records aggregates＋openai_compatible 一类；只统计已知估值，未知计数单列；缺 durable read 为 null |

API2 Session.generation、RecentRequest.binding_generation 改为正 decimal int64 string，保留全精度；旧历史也按真实值编码，不改变 DB generation。
其它 counter/duration 沿用 nullable JS-safe integer；timestamp 使用 UTC RFC3339，unknown 为 null。
session_hash为64-hex、request_id为现有32-hex、private hashes不公开；V1 local_model/target_id/upstream_model取原固定合法身份，V2为router/Offering slug/≤256-byte upstream ID。
status闭合集合inflight/completed/failed/cancelled/interrupted，band为peak/off_peak/manual；decision_reason为new_session/binding_reuse/expired_rebind，error_code为原1–64 lowercase [a-z0-9_]。
Session.last_result只为上述status或error_code，timestamp≤35 ASCII bytes，money沿用nullable int64-nano decimal（≤32 ASCII bytes），price_revision为nullable64-hex；不接受任意正文伪装这些metadata字段。
V2 config_revision 为**脱敏当前 graph projection**的 canonical SHA-256，排除上游 URL/ref/private identity；V1 为脱敏加载 settings projection 的 revision。
内部完整 config revision 仍可用于私有 request records；公开 revision 不作为 binding fingerprint，隐藏字段改变时公开 revision 可不变。
revision 固定本次启动加载值；projection只取静态配置字段，不包含credential观察/checked_at/state、counts或其它运行期值；display/selection等公开语义改动会变，注释/顺序不变。epoch/sequence表示进程与快照，不是file watcher。
不新增持久 route_generation/CAS 计数，不借旧 default generation=1 表示 V2；当前选择是 loaded Endpoint.offering，已绑定选择来自 durable IDs。

### 11.2 configured 白名单

| Summary | 公开字段（全部 required；无任意 extension map） |
|---|---|
| Provider | id、display_name、adapter、enabled、credential_source、credential_state、nullable credential_checked_at、offering_count |
| Model | id、display_name、enabled、context_limit、output_limit、offering_count |
| Offering | id、provider_id、model_id、upstream_model_id、wire_profile、enabled、supports_tools、supports_stream、verification=unverified |
| Endpoint | id、display_name、path_prefix、public_base_url、request_model=router、selected_offering_id、enabled |

public_base_url 只由 data listener＋path_prefix＋/v1 构造，≤80 ASCII bytes；不是 Provider.base_url，不包含 key 或 reference。
none 的 credential_state=not_required、checked_at=null；env/opencode 启动为 not_checked/null，请求后的本地观察才 locally_available/unavailable＋时间，不代表上游鉴权成功。
四类数组按 stable ID 排序、完整展示，offering_count≤32；configured 没有凭据实体数组和全球唯一 model alias 要求。
保留旧 registry 的原字段与 2/2/1/2/1 caps，not_imported/unavailable 时数组空但状态不同；V1 inactive configured 不伪造当前 Provider。
Provider.base_url、EnvName、AuthFile/AuthProviderID、private hashes/identity JSON、secret、原始 SQL/HTTP errors 不进入整个 control/CLI/TUI；Endpoint.public_base_url是显式公开例外，不含上游连接信息。
现有 config_path 是 Router 配置路径，不能拿它泄漏 credential_file；所有公开字符串拒绝控制字符、不静默裁切。

### 11.3 CLI 与最小 TUI

V2 的 provider/model/offering list/show 消费 configured；Endpoint 支持 list 与 show <ID>，不再只接受 default；--json 保留 routing_mode/source/revision。
保留既有 inspection verbs/filter 语义，新增 offering show <ID>；--source只允许configured/legacy-shadow。未给source时，V2默认configured，V1默认原legacy-shadow inspection。
configured在V1为inactive，显式请求该来源提示当前模式未启用；V1实际加载配置由status/legacy_settings展示，不以shadow冒称current。legacy-shadow总只读、fresh时提示未导入。
所有 inspection 只读运行 Core 的缓存，不 offline 打开/migrate DB；input 错误 exit 2，unavailable/incompatible exit 3，不回显 raw payload。
TUI Overview 列出当前各 Endpoint/path/selection，支持最多16行滚动；Providers/Models 显示配置来源；旧 shadow 放明确历史区域，不混作当前选择。
Sessions/Requests 显示 route_identity 的 Endpoint；V1 历史标 legacy/unknown，不从当前 ID 匹配猜 provenance。
保持小终端、wide chars/sanitize、滚动、stale/disconnect、构建兼容提示与退出不停止 Core；不加编辑、switch、secret entry、写快捷键或通用表格框架。

## 12. 容量预算与不可忽略的资源边界

| 资源 | 本期硬上限 |
|---|---|
| 配置文件 / OpenCode auth file | 各 1 MiB；超限拒绝而非读截断后接受 |
| configured 对象 / retained shadow | 8/16/32/16；旧五类另为2/2/1/2/1，不合并扩大 |
| 并发 / bindings / 内存 key states | 8 / 合计10000 / 合计10000，含所有 Endpoint 与 legacy |
| 请求 body/header/depth | 8 MiB / 32 KiB / 64；没有可配置 limits table |
| 上游 SSE event / nonstream response | 1 MiB / 32 MiB；沿用既有 dial/TLS/header/total/idle/write 超时，不扩到无限 |
| control 整体 JSON / TUI SSE frame | 512 KiB / 1 MiB（后者含 framing，不等于快照预算） |
| 可见 session/request / retained terminal | 100/50（flags保留） / 50000、14天、1000 batch |
| private binding identity / 公开文本 | 32 KiB / 通常256 bytes；config_path另4096，IDs64，path33，public_base_url80 |

预算使用 Go JSON 最坏 HTML/Unicode 转义：每个合法 UTF-8 byte 保守最多6个 JSON bytes；ASCII slug/path不乘 display 转义倍数。
按第11节白名单保守分配：current图≤160 KiB（Provider16＋Model32＋Offering80＋Endpoint32，含数组/section结构）；旧shadow≤20 KiB；settings/legacy/build/status≤40 KiB；100sessions≤112 KiB；50requests≤160 KiB；usage/counts/root其它JSON结构≤8 KiB。
合计≤500 KiB，预留12 KiB；每row包含字段名/分隔符/最大IDs/所有nullable取非null、max int64 strings及最坏合法文本。session每row预算1146 bytes、request每row3276 bytes；图中display/upstream ID按1536-byte最坏转义计。
该预算是**设计上界分配，非已运行测量 PASS**；实现必须生成每类最大合法对象、`<>&`、U+2028/2029/Unicode、最长路径与完整100/50列表实测并证明每块/全量上界。
旧合法V1固定target/model/HMAC/requestID与已closed metadata语义纳入，不回填或重写历史；旧shadow的256-byte display/family/version/alias边界也纳入，不用V2 limits偷缩它们。private URL/ref/identity不序列化是预算的一部分。
实施验收必须用边界fixture证明上述分块；生产启动校验静态DTO预算，运行serializer仍硬拒超512 KiB，SSE不发半帧；不能删Endpoint、截字符串、削100/50或把容量错误伪报partial来过验收。
规模超cap在配置检查/监听前拒绝；未来扩大需独立容量设计，不预建分页、无限caps或绕过安全检查。

## 13. OpenCode 集成输出与可运行结果

用户需要客户端能为 subagent 选择不同 provider/baseURL；不能假设一个 provider.options.baseURL 可被每个 agent 自动覆盖。
客户端还须提供既有有效session header；print fragment不会凭空生成动态Harness session ID，不从agent名、prompt或IP推断；这项兼容性纳入离线Harness验收。
`router integrate opencode --print` 在 V2 生成每个启用 Endpoint 一个 custom Provider：ID=`local-router-<endpoint-id>`，同一 Provider 下仅 model ID=`router`。
router init保留既有V1模板和不覆盖已有文件语义；用户手工替换为完整V2文件，不自动迁移用户配置、不新增模式选择UI。
每项使用已有 `@ai-sdk/openai-compatible`、本地 public_base_url、`{file:/absolute/state/data-token}`，不读取 token 内容、不写 OpenCode 文件。
该print命令离线读取磁盘candidate配置，标明尚未激活及其公开revision；不会把正在运行Core的旧加载图切换为candidate，用户应重启后使用匹配fragment。
model limits 来自该 Endpoint **当前默认 Offering**的 Model，仅为客户端声明；旧 binding 实际仍按原 Model 验证，客户端过严设置可能需要用户更新 fragment。
只读核对现有internal/app/integrate.go:35–43,100–104：openCodeModel仅输出name/limit，没有tool capability metadata；本规范不向fragment强插未经客户端schema确认的能力字段，也不把Router声明伪标为客户端已观察能力。
fragment/harness的工具兼容性须由下面完整synthetic工具轮次证明，不能因能打印provider/model或收到文本响应就宣称subagent工具工作流已支持；该验收目前NOT_RUN。
Provider fragments 按 ID 排序；显示 agent 选择示例，不创建/覆盖 agent prompt、权限或现有默认模型。
对第3节例子，输出关系为：

```text
local-router-plan/router   → http://127.0.0.1:8787/plan/v1   → example/chat-x
local-router-code/router   → http://127.0.0.1:8787/code/v1   → example/code-y
local-router-review/router → http://127.0.0.1:8787/review/v1 → example-review:local
```

custom-provider JSON fragment形状如下（合成token路径，model name与limits按各Endpoint生成）：

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "local-router-code": {"npm": "@ai-sdk/openai-compatible", "name": "Coder route", "options": {"baseURL": "http://127.0.0.1:8787/code/v1", "apiKey": "{file:/example/router-state/data-token}"}, "models": {"router": {"name": "Coder route", "limit": {"context": 131072, "output": 16384}}}},
    "local-router-plan": {"npm": "@ai-sdk/openai-compatible", "name": "Planner route", "options": {"baseURL": "http://127.0.0.1:8787/plan/v1", "apiKey": "{file:/example/router-state/data-token}"}, "models": {"router": {"name": "Planner route", "limit": {"context": 65536, "output": 8192}}}},
    "local-router-review": {"npm": "@ai-sdk/openai-compatible", "name": "Reviewer route", "options": {"baseURL": "http://127.0.0.1:8787/review/v1", "apiKey": "{file:/example/router-state/data-token}"}, "models": {"router": {"name": "Reviewer route", "limit": {"context": 32768, "output": 4096}}}}
  }
}
```

用户手工合并 fragment 后的 agent model 选择示例（非自动写入，三个名称为合成 agent）：

```json
{
  "agent": {
    "example-planner": {"description": "Example planning subagent", "mode": "subagent", "model": "local-router-plan/router"},
    "example-coder": {"description": "Example coding subagent", "mode": "subagent", "model": "local-router-code/router"},
    "example-reviewer": {"description": "Example review subagent", "mode": "subagent", "model": "local-router-review/router"}
  }
}
```

三个 HTTP 请求 body.model 都是 router，provider 前缀只用于客户端选 baseURL；不得生成第二层 Router alias list。
离线完整验收用两个synthetic HTTPS transport fixtures＋一个loopback fake，相同Harness session ID并发请求三个入口；三个subagent均须发tools请求、接收tool_calls、由客户端执行合成read_file工具，再携带匹配tool result续轮至最终响应，特别覆盖reviewer，而非只断言文本分流。
另覆盖stream工具ID/name/arguments分片及tool result续轮；校验每个HTTP请求至多一次dispatch、每个Endpoint沿自己原Offering续轮、三个namespace不同，并在restart后重复共享session ID续轮证明durable pinning。工具由客户端执行，不给Router新增文件读写或工具执行权限；以上全部为待运行验收。
打印/配置检查都不探测端点；真实云端或本地模型联通、付费 pilot 是之后另获授权的活动，不由配置存在证明。

## 14. 验收 oracle、阶段边界与未运行项

所有下列产品验收均 **NOT_RUN**。历史 Slice1 evidence 不代替本功能测试；记录新 exact SHA、工具版本、命令/退出码、结果及未运行平台。

| 验收主题 | 必须证明的结果 |
|---|---|
| config/schema | 完整示例通过；V1原文件通过；未知/混用schema、缺字段/错类型/越界/duplicate IDs或路径/悬空链失败；env/authStat/resolve/DNS seam若调用即失败 |
| URL/auth | HTTPS与两个literal loopback正确；localhost/伪域名/zone/整数IP/非loopbackHTTP/userinfo/query/fragment/编码路径拒绝；none仅generic本地、无Authorization；legacy none拒绝 |
| path/model/token | raw percent/traversal/重复slash/query/尾slash/absolute-form无redirect；未知/停用/global V2入口拒绝；models逐入口仅router；错误model/错误用途token零dispatch |
| credential/headers | 只resolve选中env/opencode、none零resolve；引用缺失/权限/非api/注入key安全失败；不读其它Provider、无sourcefallback、无客户端/ProxyAuthorization/session原文透传 |
| wire subset | 文本/合法toolhistory/arguments fragments/usage-only/DONE/缺usage；能力未声明/多模态/厂商参数拒绝；ORreasoning/details collision与Goheaders原样；取消/truncation/non2xx安全处理 |
| subagent工具完整轮次（NOT_RUN） | plan/code/review三Endpoint、尤其reviewer：按生成fragment选各baseURL，tools请求→tool_calls响应→客户端合成read_file结果→含匹配tool_call_id的tool result续轮→最终响应；nonstream与stream工具分片均保真。共用Harness session ID并发及restart续轮仍独立namespace/原Offering，每HTTP请求最多1dispatch；不得以仅文本分流代替工具成功标准，declared caps不升级为live verification |
| pinning | 同HarnessID三Endpoint并发互隔离，单Endpoint同ID固定；restart持久、跨默认选择只新绑定；原声明keep继续、删/停用/关键变更409；改path同ID/改ID语义明确 |
| lifetime/transactions | 24h边界、时钟回退、inflight/late completion保护；Start/identity/request与Rebind故障整笔回滚；失败cred0dispatch、正常至多1、另一Provider0、无retryfallback/replay |
| fresh/upgrade/mode | freshV2空shadow合法；001/002升级003旧行新增列null、原值/checksum/provenance不变；reopen不重复写；V2→V1首次seed及已有marker不覆盖；mode keys不迁移 |
| schema/rollback | 003中段/ledger/surface/commit故障回滚；exact新增surface、CHECK/bundle/FK/extraobjects/too-new拒绝；旧binary开003安全拒，备份恢复需显式流程 |
| shadow/state | 非空无marker/坏graph/cap失败prelisten；V2not_applicable与freshnot_imported不假ready；运行readfailunavailable/stale无重导、切路或新停Core策略 |
| observation/contract | API2同release/major/required/enum严格；unknown additive容忍；currentvsretained source区分；V2无虚假单target、同名router不触旧uniqueguard；typedclone/freeze无共享 |
| capacity/redaction | 最大8/16/32/16＋shadow＋100/50＋最坏转义≤512KiB；超限拒不丢Endpoint/半SSE；合成key/ref/URL/hash/JSONsentinel不在整个DTO/CLI/TUI/log/error/evidence |
| integration/UI | print-only多个Provider/各router/token-file reference，无文件写入/token读取；agent选不同baseURL实际离线分流；80×24/60×16滚动来源/Endpoint列表/stale/quit正确 |
| V1/usage regression | 新binaryV1所有原选择/price/tool/reasoning/stream/recovery保持；generic不误归Go，V1历史null身份无猜补，usageunknown不填0，所有retained rows aggregate非仅可见50 |

阶段 A 可运行结果：离线 V2 config check/完整图校验/print fragment，明确尚不能宣称可通用 dispatch。
阶段 B 可运行结果：独立 URL Endpoint、003身份、fake上游实际请求、隔离/restart/变更拒绝、V1回归。
阶段 C 可运行结果：API2/CLI/TUI/容量/来源及迁移恢复组合验收、用户场景端到端离线演示。
这些是交付边界，不是授权逐阶段连续实施；书面 spec 批准后才写独立 implementation plan，再审计划和执行方式。

仓库现有验证入口（未来实施期使用，本次一个也未执行）：

```text
go run ./scripts/verify fast
go run ./scripts/verify integration
go run ./scripts/verify race
go run ./scripts/verify platform
go test ./internal/store ./internal/app ./internal/control -count=1
CGO_ENABLED=0 go test ./internal/store -count=1
go test ./internal/control -update-schema
./node_modules/.bin/tsc --noEmit --project tsconfig.json
```

go.mod 要求 Go 1.25.0；packageManager/verify 锁定 Bun 1.3.14，TypeScript 5.9.2；未检查本机实际 runtime，不借私有旧工具链冒称可运行。
fast含internal Go＋锁定Bun TUI测试；race要求native toolchain；platform的native TUI缺失明确NOT_RUN，不能从Go通过推导打包通过。
`-update-schema` 会写生成文件，只在获批实施期使用；root tsc覆盖scripts/TUI/tests，非已有scoped typecheck，不排除旧错误制造PASS。
fresh/reopen/rollback需真实store fixtures；没有名为reopen的专用现成命令。native packages、vet/build、Linux/Windows证据按实际另记。
不运行live入口、不安装工具、不恢复Hard-Audit或调用旧私有ledger作为本产品验证。

## 15. 参考与本次自审记录

- 当前官方 OpenCode Providers/Agents 文档（2026-10-05只读）：`https://opencode.ai/docs/providers/`、`https://opencode.ai/docs/agents/`；确认custom provider的baseURL/模型配置及agent的provider/model选择，不构成具体Harness版本的兼容测试。
- OpenAI官方Chat API reference本次访问返回404/403，未取得成功内容，不能声称已据最新官方页面验证全部API；本期合同明确限于本文subset及仓库已有offline wire语义，非完整OpenAI API实现。
- 不对真实供应商做DNS、models/auth/health/live探测；官方文档读取不属于Provider paid/API验证。
- 自审：最新different-baseURL选择已覆盖旧multi-alias方向；schema示例字段/枚举/引用闭合；NoAuth不进入legacy；current graph不写shadow；freshV2全空与非空partial分开；绑定变更拒绝不承诺永远可用。
- 自审：003旧行null/V1算法不变、API2明确breaking边界、cap预算与实测证据区分；无未批准的实施授权、占位任务或“已支持”声明。
- R0.2修订/自审：修复独立review P2，local-review示例显式tools/stream=true；默认false及能力拒绝边界不变，不扩native协议；fragment未增加未知cap字段，三subagent完整工具轮次/共享session隔离列为NOT_RUN。此修订不表示独立review复审通过或书面spec已批准。
- 审阅重点：精确loopback范围、能力默认false、路径字符集、API2整体升级、003私有身份字段及变更拒绝行为是本文提出的具体默认，**仍需用户批准本书面spec**。

当前状态：R0.2书面规范与R0.3实施计划均获用户批准，执行方式为推荐Subagent-driven，范围为T0及A+B+C；本任务只执行T0准备与旧baseline，不代表新功能已经实现或验收通过。安装/下载、commit/merge/push/发布仍未授权。

## 16. 书面批准与授权边界记录

- 2026-10-05：用户明确回复“批准”，批准R0.2书面设计（含local-review工具能力P2修订）；状态为APPROVED_FOR_PLANNING。
- 本次仅授权更新本文批准记录与编写`docs/superpowers/plans/2026-10-05-config-driven-endpoints-plan.md`，不修改R0.2正文约束。
- 设计批准不等于计划批准/实施授权；本期执行方式尚未选择，推荐方案不能记作用户已选择。
- 旧Slice1的实施、依赖安装、工作树、提交或集成许可不适用于本feature；新执行/安装/commit/merge等需对应独立授权。
- 2026-10-06：用户再次回复“批准”，controller确认按推荐Subagent-driven执行全部A+B+C阶段及T0；上述2026-10-05批准记录保留为历史，当前授权以本条及文首为准。仅在新config-driven-endpoints worktree执行；不改变R0.2正文约束，不继承旧ledger/scratch所有权，不授权安装/下载、提交/合并/推送/发布或live活动。
- 2026-10-06执行状态追加（T18文档/evidence交付）：controller记录T0–T17独立任务SPEC/QUALITY审阅均通过，T17最新fresh验证与Mac实际包见`docs/evidence/config-driven-endpoints/validation.md`。源码仍为基于d5fe3fe的uncommitted dirty candidate；本条只更新执行事实，不改上文R0.2规范/历史NOT_RUN措辞。T18不调用子代理、不改运行源码/测试、不重建；最终whole-source独立review/tester由controller另派，当前PENDING，用户最终验收及integration/commit/push/release仍未授权。保留全部scratch/log/archive。
- 2026-10-06最终执行摘要追加：前条保留pre-fix历史；controller现记录三P2/help最终修复SPEC/QUALITY复核与独立post-fix38commands已通过，T0–T18完成。实际合法different-Core＋当前packagedTUI配对独立重跑证明same成功/wrong静默exit1、snapshot1/events0/upstream0；UTF8全V2入站/RawSSE全frame guards、PSownership失败目录保留/help已修复，PSfailureRuntime未运行。当前包绝对路径与bda4…SHA见validation；本文仅执行状态更新，不扩厂商完整API能力、不改规范。仅待用户验收及是否另授权commitmerge/publish/live，以上从未自动执行；保留worktree/scratch/cache/只读依赖symlink。
