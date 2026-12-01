# 五协议双向网关设计规格

- 日期：2026-11-12。
- 状态：2026-11-12 用户已批准本书面规格及现有 27 任务实施计划，并明确“开始实施”；按推荐的分任务代理方式执行已获授权。
- 本文是行为与边界规格，不是实施计划，不声明功能已经接入或验收通过。
- 实施基线：`origin/main` 的 `487eafe2226db4779e19e70e81788077cad784cc`。
- 专用分支：`feat/multi-protocol-gateway`。
- 转换器只读参考：旧 checkout `model-router` 的跟踪提交 `52b8b4b3c2a40159547e4787de8442466c1c559b`。
- 旧 checkout 的脏改动不是本规格来源，也不得随转换器导入。
- 下文现有文件链接均相对本 checkout；旧转换器路径以“参考提交”标识，不冒充主线已有文件。

## 1. 目标与批准范围

- 同一个 Router 接受不同客户端的原生协议，并能路由到不同协议的上游。
- 本期仅开放 OpenAI Chat、OpenAI Responses、Anthropic Messages、Gemini、Ollama 五种对话协议。
- 每种入站均可进入既有 v5 路由，每种上游均通过同一派发与提交边界。
- 复用参考提交的共享 IR、协议编码器和增量流转换能力，不引入新的网关框架或插件体系。
- 基础支持集为文本、客户端函数工具声明、工具调用与结果、普通响应和流式响应。
- Router 不执行函数，不增加客户端或服务端工具执行循环。
- 客户端每次提交完整历史；本期不建立服务端对话历史或响应对象存储。
- 保留现有 session header、候选冻结、受控 fallback、脱敏、用量和控制凭据隔离。
- 不包含 Code Assist、SystemOne、多模态、服务端内置工具、OAuth 登录/刷新或账号管理扩展。
- 不包含均衡组、限流 WIP、TUI/GPUI 升级、自动发现服务或新原生模型列表接口。
- 标准五协议必需的 GUI 配置、控制契约及兼容校验属于本期，不能以“只改 Core”排除。
- 不承诺厂商全部功能、任意模型、签名工具历史或任何非标准 CLI 全等价兼容。

## 2. 当前事实与责任边界

- 当前主线没有接入 `internal/protocol`；旧文档的 wiring plan 不是现状或已批准实施计划。
- [请求验证](../../../internal/gateway/request.go) 当前要求 Chat 的 body model/messages，并调用 Chat 装配逻辑。
- [配置编译](../../../internal/app/router_view.go) 当前把提供商 API 固定为 `openai-compatible`。
- [图验证](../../../internal/configured/routing_graph.go) 当前只接受该 API；[出站装配](../../../internal/upstream/assemble.go) 固定发送 `/chat/completions`。
- [relay](../../../internal/gateway/relay.go)、[恢复适配](../../../internal/gateway/privacy_restore.go) 当前解析 Chat choices/delta，不能直接用于其他原生帧。
- 参考提交的 `internal/protocol/{convert,stream,ir}.go` 已有转换入口、共享表示和 loss 标签，但不负责 HTTP、凭据或选路。

| Owner | 本期职责与不可越界事项 |
| --- | --- |
| `internal/app` | HTTP 入口、派发编排、配置升级/投影；不新增选路权威或账户生命周期 |
| `internal/configured`、`internal/credentials` | 严格 v6 文档、协议/目标编译、显式凭据解析、目标身份比较 |
| `internal/protocol`（拟选择性引入） | 五协议语义解码/编码、共享事件和有界 framing；不自行发请求或重试 |
| `internal/session`、`internal/health` | 原会话、续接、候选冻结、attempt 屏障和被动健康语义 |
| `internal/lifecycle`、`internal/coreruntime` | 同步既有格式身份、describe 与 manifest；不放宽兼容比较或新增升级能力 |
| `internal/gateway`、`internal/upstream` | 原生请求/帧审计、目标 URL/认证、relay、错误分类、commit/cancel |
| `internal/privacy` | 沿用识别、替换、请求局部恢复；按语义槽适配，不盲扫编码后的协议结构 |
| `internal/usage`、`internal/responsemodel`、`internal/store` | 原生观测归一、现有 nullable 事实与原子完成；不保存新敏感正文 |
| `internal/control`、`api` | v3 配置/快照/历史契约及严格兼容投影 |
| `internal/app/catalog_control.go`、`internal/modelcatalog` | 保留现有显式发现边界；未适配的新协议不误用 Chat 发现请求 |
| `apps/gui/src` | 既有提供商表单、配置编解码、协议展示；不持有已保存密钥 |
| `apps/gui/src-tauri` | 固定控制路由、凭据注入和有界传输；不制造无用配置 DTO |
| `tests`、`scripts`、相关 README/第三方声明 | 离线行为证据、现有验证入口及准确能力说明 |

## 3. 入站方法、路径与路由标识

| 协议 ID | 唯一生成入口 | 流模式 |
| --- | --- | --- |
| `openai-chat` | `POST /v1/chat/completions` | body `stream`，默认 false |
| `openai-responses` | `POST /v1/responses` | body `stream`，默认 false |
| `anthropic-messages` | `POST /v1/messages` | body `stream`，默认 false |
| `gemini` | `POST /v1beta/models/{route}:generateContent` | 非流 |
| `gemini` | `POST /v1beta/models/{route}:streamGenerateContent?alt=sse` | SSE |
| `ollama` | `POST /api/chat` | body `stream`，默认 true |

- 入口检查原始 origin-form RequestURI，不经路径清理、重定向或宽松别名匹配。
- 生成请求仍为 UTF-8 application/json，拒绝重复键、非法 Unicode、深度超限及非对象根；不增加流式上传提示词入口。
- 除 Gemini 流入口恰好一个 `alt=sse` 外，生成入口不接受 query；顺序无关不能变成允许额外键。
- 拒绝重复 query、query key、百分号编码的入口别名、空路径段、反斜线、点段和尾斜线。
- Gemini `{route}` 使用现有 link ID 规则 `[a-z][a-z0-9_-]{0,31}`，不是客户端可指定的真实上游型号。
- 其他四种协议的非空 body model 也解析为该 link ID，不新增“协议专属模型→路由”映射。
- 入站路由 ID 与路由当前公共模型、提供商 wire model 是三个概念；后两者仍由 Core 配置决定。
- Gemini body 不得再夹带另一个 model 或 stream 来覆盖路径选择。
- 未知路由保持 404；错误方法返回 405；已知入口的非法结构返回固定安全错误。
- 保留认证的 `GET /v1/models`，只列现有路由，沿用 Bearer 和现有响应形状。
- 保留 `GET /healthz` 的既有免认证及 Host/Origin 边界。
- 不增加 `/messages`、`/responses`、Gemini `/v1/models/...` 或 Ollama `/api/tags` 等别名/发现入口。

## 4. 本地认证与网络安全

- 五个生成入口均支持 Bearer；选择此承载时必须恰好一条 `Authorization: Bearer <data-token>`。
- Messages 生成入口另可用一条 `x-api-key: <data-token>` 替代 Bearer。
- Gemini 生成入口另可用一条 `x-goog-api-key: <data-token>` 替代 Bearer。
- 三种凭据头按大小写无关方式完整收集；错误路径上的原生凭据头也不能被忽略后降级放行。
- 可先按安全路径语法识别协议，但认证成功前不读取业务 body；认证错误不回显令牌或原生头值。
- 凭据承载只能出现一种；重复、逗号合并、空值、格式错误或多种并存均拒绝，即使值相同。
- 原生凭据头不能用于其他协议或控制 API；不设认证优先级，也不在失败后尝试另一承载。
- 本地认证仅恒定时间比较 data-token；provider key、control-token 均不能替代它。
- query key 一律拒绝，不从 URL、正文、Cookie、厂商用户字段或原生 response ID 提取认证。
- Host 必须等于配置地址；Origin 只允许缺失或唯一同源值，不增加 CORS。
- 监听地址、HTTP loopback 限制及 TLS/保存目标校验沿用主线，不因新增协议放宽。
- 目标 origin/base 只来自保存配置，客户端的 base_url/api_key/provider/route 等路由覆盖仍拒绝。
- 不根据模型名、工具结果、响应内容、Location 或资源引用拼出新的 origin，也不自动跟随重定向。
- 新入口沿用请求 header/body/depth、准入队列、排空及超时界限。
- 日志只记录有限协议/结果类别，不记录原始 URI query、凭据头、正文或原始 session。
- 所有外部请求继续经过 [outbound.Transport](../../../internal/outbound/outbound.go)，并纳入现有 client inventory。
- 所有 `X-ModelRouter-*` 出站头剥除；User-Agent 只取现有验证过的入站客户端值，否则为空。
- 不新增 Router 产品身份、官方 CLI 身份、特殊 Google 客户端身份或规避鉴权的请求改写。
- control-token 仍仅由 Rust 原生边界读取与注入，不能进入 WebView、错误、快照或存储于浏览器。

## 5. 请求归一与完整语义审计

- 主路径为：原生安全/路由与续接结构验证 → 既有 v5 选路 → 实际候选配置覆盖/有效参数确定 → Chat raw 原生校验或必要 IR 精确转换/目标校验 → 脱敏 → 上游编码/最终验证 → 网络发送。
- 入站可先提取路由所需的归一信息，但选定目标前不以完整共享 IR 的参数解析结果否决原本合法的 Chat raw 请求；IR 不成为第二个选路权威。
- 入口协议仅决定语法与客户端响应格式，不决定提供商或覆盖路由当前模型。
- 每个语义字段必须明确归属：保留、由已声明的网关策略处理、已审计有限透传、或拒绝。
- 审计递归覆盖嵌套对象、工具 schema、请求控制字段和事件；不能只检查顶层剩余键。
- 字段被 converter 的 `take/consumed` 读取，不等于其语义已经保留。
- 默认不允许有损请求转换；丢弃、近似或未知必要语义在该目标发送前返回 `unsupported_feature`。
- 未知字段没有通用“忽略”分支；未经审计的扩展不能仅贴 loss 标签后继续发送。
- 同协议也经过本期状态/内容边界和原生验证，不直接调用 passthrough 绕过校验或脱敏。
- Chat→Chat 优先走既有 raw 校验/装配/脱敏兼容路径，不强迫正文先经过共享 IR；保留已允许的 raw 字段、数值精度及原参数字符串。
- Chat 原生 function.arguments 仍只要求 string，可为空或含不完整/非法 JSON；不能为进入 IR 强制解析成对象、补空对象或拒绝现有合法历史（[request_test.go](../../../internal/gateway/request_test.go)）。
- 该 Chat 原生兼容通道仍拒绝本期明确禁止的内容，以及受新增安全契约约束的字段。
- 跨协议不能借 Chat raw 扩展通道绕过语义审计；其他同协议仅开放已审计的有限原生字段。
- 数字保持整数或原始十进制精度，禁止通过 float64 改写配置覆盖、工具 schema 或参数。
- n/candidateCount 等多候选参数仅允许省略或单候选，不增加多响应选择策略。
- 支持文本系统指令、历史用户/助手文本、函数声明、函数调用和对应工具结果。
- 工具参数首先满足各自原生形状；额外对象解析/精确映射仅约束实际需要它的跨协议目标，不能将共享 IR 的对象表示约束套到 Chat→Chat。
- 实际转换所需语义不能表达时发送前拒绝，不修复或替换参数；这不授权因内部表示限制而收紧原生 Chat 字符串契约。
- 工具 ID 保持调用/结果关联；源无 ID 时仅按已有稳定规则生成并按名称/顺序匹配未回答调用。
- 无匹配结果、重复/冲突 ID 或无法唯一解释的关联明确失败，不丢弃工具结果。
- 强制工具选择、并行开关、结构化输出、sampling/stop 仅在目标能精确表达时转换，否则拒绝。
- Chat 原生输出上限及 stream_options 继续按既有“配置覆盖后的有效值”校验；不提前拒绝会被合法覆盖的原始值，也不先套 endpoint 广告最小上限。
- Chat→Chat 保留 temperature 任意已允许 raw 值及 reasoning_effort:null；输入 max_tokens 为非法字符串但被覆盖成有效整数时，按实际候选上限决定通过或拒绝。
- 其他转换路径先验证原协议必需结构，再按选中候选的配置优先级确定有效参数；仅对确需转换的有效值执行精确 IR 映射、目标能力和上限校验，不能把原始参数的可覆盖校验前移。
- Messages 原生入站仍须满足其 max_tokens 必需正整数结构；其他协议转入 Messages 而有效参数未带输出上限时，使用实际候选已配置的 output limit。
- 覆盖后的有效上限仍非法/越界或无法取得目标所需上限时拒绝，不猜默认值、不静默截小；上述规则不改变 Chat 原生既有覆盖顺序。
- 目标不能表达交错工具参数/内容块时明确失败，不串接、改换工具归属或无界缓存以假装支持并行。
- 工具声明的 schema 是数据，不执行 `$ref`、下载资源或扩展为服务端工具。
- loss 标签仅使用有限固定词汇，错误只带固定文本，不带输入字段值、工具参数或正文片段。
- 请求可预见的不兼容必须在发送前拒绝；仅能在回包发现的不兼容遵守第 10 节失败边界。
- P1 图片输入默认关闭，授权只看独立 `allow_opaque_media`；它与隐私 `enabled` 相互独立，不要求 `enabled=true`。请求体、`unmasked_providers` 或失败重试不能授权。
- 媒体槽不进行内容识别，普通文本仍扫描；授权后图片 URL（含签名 query）和内联字节逐字保留，不缩放、重编码或占位。媒体请求不保存可回看的完整正文或正文派生片段。
- 路由沿用现有 public model、冻结候选和 attempts；不探测或声明模型视觉能力，首候选无法表达媒体时本地失败，不为后续视觉候选自动救场，上游 content veto 不新增 fallback。
- P2 文档输入复用同一 `allow_opaque_media`，默认关闭；未许可合法文档同样在发送前拒绝。首版只保证顶层 user 的同协议原生保真：C 内联 PDF `file`；R 内联 PDF/官方非 PDF `input_file` 或普通 HTTPS `file_url`；A base64/URL PDF 与显式 `text/plain` document；G `inlineData` PDF。
- 文档保持字节、顺序和已准入 `filename`/`detail`/`title`/`context` 及显式 citations false；A 的 citations 只接受省略或 `{enabled:false}`，`true`/null/未知字段发送前拒绝，不静默关闭。跨协议只在全部语义可精确表达时成功，metadata 损失拒绝；不下载、抽文本或转换 Office，不开放 file ID/供应商 URI/`container_upload`/G `fileData`/Office。回包意外 citations 仍按现有严格响应边界拒绝，不新增引用响应系统。
- P3 音视频输入复用同一 `allow_opaque_media`，默认关闭；只保证顶层 user 的同协议原生保真：C `input_audio` 裸 base64 WAV/MP3 与 `format`；G `inlineData` 的 `audio/wav`/`audio/mp3`/`audio/mpeg`/`video/mp4` 及可选 `videoMetadata{startOffset,endOffset,fps}`。duration 字符串与 FPS 数值文本原样保留，类型/范围发送前校验。
- 音视频保持顺序、数量和已准入字节/format/metadata；不转录、抽帧、转码、下载或生成输出媒体。R/A/O 无本次原生音视频输入，所有跨协议音视频（含 C↔G）发送前拒绝；`fileData`/Files/GCS、URL 音视频、未知字段、非 user 媒体、坏 magic、不支持 MIME、null 继续拒绝。真实模型听觉/视频理解及外部 URL、Files API 未实测，HTTP 200 不证明模型听到或看到。
- 音视频请求仍受现有 8 MiB 编码后 JSON 限制（裸 base64 约 4/3 膨胀）和 journal 4 MiB 正文副本上限；媒体请求不保存可回看的完整外发正文或正文派生片段，越界在发送前拒绝。

## 6. 支持集合与明确拒绝集合

| 内容/行为 | 本期契约 |
| --- | --- |
| 文本及客户端函数工具 | 五协议基础双向集合；Router 不执行工具 |
| 普通 JSON、原生流 | 支持，遵守原生 framing、终止和资源边界 |
| 图片（P1 试用） | 显式 `allow_opaque_media` 后，仅顶层 user 自携 JPEG/PNG/WebP 与 C/R/A 到 C/R/A 的普通 HTTPS URL；C/R/A/G 内联字节保真，detail 仅 C/R；O、file ID/URI、G fileData、响应/工具/非 user 媒体继续拒绝 |
| 文档（P2 试用） | 显式 `allow_opaque_media` 后，仅顶层 user 的 C 内联 PDF `file`；R 内联 PDF/官方非 PDF `input_file` 或普通 HTTPS `file_url`；A base64/URL PDF、显式 `text/plain` document、title/context 及 citations 省略/`{enabled:false}`；G `inlineData` PDF。字节、顺序与已准入元数据保真；citations true、file ID/URI、C file_url/Office、A container_upload、G Office/fileData、非 user 媒体拒绝。跨协议仅全语义可表达时成功，metadata 损失拒绝 |
| 音频、视频（P3 试用） | 显式 `allow_opaque_media` 后，仅顶层 user 的同协议原生输入：C `input_audio` 裸 base64 WAV/MP3 与 `format`；G `inlineData` 的 `audio/wav`/`audio/mp3`/`audio/mpeg`/`video/mp4` 及可选 `videoMetadata`。字节、顺序与已准入 format/metadata 保真；R/A/O、跨协议音视频、`fileData`/Files/GCS、URL 音视频、非 user/输出/流媒体及未知字段继续拒绝。不转录、抽帧、转码或下载；真实模型理解未实测 |
| 搜索、浏览器、代码执行等服务端工具 | 明确拒绝，包括声明、历史结果和回包 item |
| 明文 reasoning/thinking | 仅已审计且目标精确保留的路径；不承诺所有协议都有同义字段 |
| effort 与 token budget | 不自动近似；没有准确映射的转换拒绝 |
| 签名或加密 thinking/工具块 | 不跨协议迁移；同协议仅按已审计的同源兼容条件保留 |

- 同协议保留签名/密封块时不改写签名覆盖内容，也不声称解密或完成其中的敏感信息识别。
- 输入签名历史仅在既有会话绑定和未改变的目标能证明同源兼容时保留；无此证据则发送前拒绝，不能只凭协议同族推断。
- 如脱敏、模型/账户切换或结构转换会破坏签名覆盖内容，必须拒绝，不能剥离签名继续发送。
- 不用 Gemini 的跳过签名校验 sentinel 自动桥接外来工具历史，不能把降级伪装成无损。
- 强制需要签名历史的模型不属于跨协议工具兼容承诺；已知依赖在发送前拒绝。
- 上游意外返回不可迁移的签名内容时按响应转换失败处理，不清空后伪造普通文本成功。
- 参考提交已有 signed/opaque 表示和部分往返测试，不代表已解决跨账户或脱敏兼容。
- 已有 Chat thinking、reasoning 重命名、precision 和错误映射在合法 Chat 通道中保留。
- 不把 Chat 专用 thinking_style 或 OpenRouter precision 原样施加到其他协议。

## 7. 无状态 Responses

- 仅支持本次完整 input 历史与显式 instructions 的同步生成，不读取上游存储的旧响应。Chat Completions 转精确官方 Responses 是本地保管的唯一例外：Router 先持久化工具调用前的加密思考，再向客户端发出替换 ID。同会话、同签发目标可恢复到完整历史；无法验证保管记录则不发送。
- 入站 `store` 可省略或为 false；归一后的策略以及发向 Responses 上游的请求明确为 `store:false`。
- `store:true`、非布尔 store、`previous_response_id`、`conversation`、`item_reference` 和托管 prompt 引用拒绝。
- `background` 省略或 false 可接受；true 或非法类型拒绝，不创建后台任务。
- 不增加响应 GET/DELETE、取消后台响应、会话对象或其他响应检索端点。
- Responses include 仅允许省略或空数组，stream_options 仅允许省略或空对象；本期不消费其他成员后假装满足额外输出要求。
- reasoning.summary、verbosity 等不在已精确保留路径内的请求控制明确拒绝，不因 decoder 只读取 effort 就丢掉剩余语义。
- 不因参考转换器消费了 store/include/stream_options 就默默忽略其要求。
- `encrypted_content` 不交给 Chat 客户端。上述例外在有效思考设置不是显式 `none` 时，只在 Router 到官方 Responses 的请求加上 `include:["reasoning.encrypted_content"]`，不放宽客户端 include 校验。Responses 客户端到 Responses 上游的同协议路径原样往返 reasoning 的 id、顺序和 encrypted_content，不缓存、不剥离、不解密。
- 本地或重新生成的 response/item ID 仅用于客户端线格式关联，不提供后续检索或服务端续接权威。
- Typed SSE 由 data.type 识别；存在 event 名时必须与 type 一致，未知语义事件不能作为无操作跳过。
- 响应严格边界：响应外壳和已知事件的顶层忽略不承载内容的未知成员（官方将新增响应/事件字段视为兼容改动）；`status`、`error`、`output`、`usage` 仍严格校验。未知 output item、content part、事件类型、非空引用和 item/part 的未知字段仍拒绝。请求侧未知字段不放宽；回传输出项中只接受下列已审计的官方记账值。
- content part 和文本事件接受空或 null 的 `logprobs`；function_call 接受 `async:false`、`caller` 为 null 或 `{"type":"direct"}`，这些记账成员只校验不保留。非空 logprobs、`async:true`、其他 caller 仍拒绝。
- assistant message 的 `phase` 在响应、流式和请求回传三个方向原样保留，显式 null 与缺省不合并；只有 assistant message 接受 phase。空 `summary` 编码为 `[]`。
- 上游在 `input_transformations` 报告丢弃了回传思考时照常交付内容，只把有限 reason（未知值记为 `unknown`）作为诊断记录，不记录 id 或其他成员，也不回传给客户端。
- 明确的结构/生命周期事件可作为有限已审计事件处理，但不得隐藏失败、工具或内容语义。
- response.failed/error 为失败；response.incomplete 仅按已知原因表达真实未完成结果，不改写为正常 stop。
- 结束对象的内容、函数参数须与已发增量一致，不重复输出已经发过的文本/参数；usage 按累计更新规则衔接，而非要求与早期值相等。

## 8. Session、续接与 v5 选路

- 继续使用 [identity.go](../../../internal/session/identity.go) 的四个别名：X-Router-Session、X-OpenCode-Session、X-Session-Affinity、X-Session-ID。
- 至少提供一个；每个别名只允许一个值；多个不同别名的值必须完全相同。
- 每个值为 1–256 字节的无空白可打印 ASCII，不允许逗号；原始值不得保存或输出。
- 沿用安装密钥 HMAC 的 domain、路由 ID 和原始 session 的长度前缀组合，不把协议加入新身份域。
- 原生 response ID、conversation、metadata.user、工具 ID、模型声明都不是 session 猜测来源。
- 同一 session/路由换入站协议仍使用既有会话身份，但历史必须满足此次真实目标的能力与签名边界。
- 最后有效用户/系统输入属于新轮；仅助手延续或工具结果属于 continuation，沿用已有 Chat 分类语义。
- 原生 user 容器内只有工具结果时仍是 continuation，不能仅依据 IR 的 RoleUser 判新轮。
- 同一容器同时存在新用户文本和工具结果时，保留关联并按存在新用户输入判新轮；结构不明确则拒绝。
- 准入仍冻结公共模型、起点、去重候选顺序、attempts、实际目标和配置 revision。
- 活续接优先绑定提供商；TTL、失败后跟随、置顶和排程仅影响既有规则允许的后续轮次。
- 每个实际候选都从同一份原始已验证请求重新装配，不复用前一目标的 wire body、凭据或恢复映射。
- 候选的协议、模型、凭据身份和 base 都纳入现有 SameTarget/配置围栏，发送前变化不得混用。
- 到达的候选若本地转换、能力或脱敏失败，终止本请求，不跳下一候选，也不制造 HTTP 拒绝证据。
- 本地失败不增加真实发送次数；已经确认的更早发送事实和用量不能被抹去。
- route-policy 配置兼容仍按公共模型；不新增协议路由图、模型列表权威或能力发现请求。

## 9. 脱敏与恢复

- 隐私策略在请求开始冻结，保持现有开关、本地目标例外和 fail-closed 语义。
- 每次候选覆盖完成后，对标准化系统/消息文本、工具内容及现有规则要求扫描的定义文本执行脱敏。
- 工具 schema 的键、enum/const/default 等结构/字面量边界沿用现有路径角色规则，不任意改语义。
- 工具参数按 JSON 字符串值处理，区分协议控制键与业务中同名键，不把参数里的 signature/model 一概跳过。
- Chat 原生参数沿用 [json_walk.go](../../../internal/privacy/json_walk.go) 的规则：内层 JSON 可解析则按原规则扫描，否则回滚内层尝试并整段扫描原字符串；不因其为空、非法或未完整而拒绝。
- 不直接把 [Chat JSON 路径](../../../internal/privacy/json_paths.go) 套到 Responses input、Gemini contents 或 Ollama 原生对象。
- 脱敏后的上游编码不能重新拼回未扫描的客户端原始文本；最终 body 还需原生语义及尺寸验证。
- 回复路径为：原生结构验证 → 原始型号/用量观测 → 标准事件 → 占位符恢复 → 客户端编码 → commit/write。
- 恢复作用于文本、可表达的明文 reasoning 和工具参数；不改写协议 ID、函数名、终止状态或计数。
- 参数以客户端所需 JSON 字符串/对象重新编码，保持引号转义与内层 JSON 语义。
- Chat→Chat 的参数恢复仍按既有字符串规则，不额外要求恢复后的原生参数成为完整 JSON 对象；目标确需对象时才执行相应转换校验。
- 按内容通道及工具调用分别保留恢复尾部，占位符跨网络块、SSE/NDJSON 帧和参数 delta 仍能识别。
- 不把两个工具调用、两个内容 item 或文本与 reasoning 的尾部串接匹配。
- 仅在协议确需完整工具对象或最终对象时做有界累积，不缓存整个无限流。
- 调用结束时处理合法剩余尾部；断流/转换失败不得通过 flush 尾部制造成功结尾。
- 同协议有限透传也经过相同脱敏/恢复和错误边界，不能成为隐私旁路。
- 恢复后的字节重新检查原生单帧及整体上界；无法保持结构或界限时明确失败。
- 每个候选自己的 Prepared/映射在其响应与完成屏障结束后释放；下一候选不得复用旧映射。
- journal 仍是一条逻辑请求的现有隐私记录，最后准备目标与真实派发事实依主线语义呈现。
- 不新增提示词、原始响应、工具正文或签名的持久化位置；已批准的私有隐私记录不扩范围。

## 10. 流、错误、提交与资源上界

- Chat、Responses、Messages、Gemini 流使用各自 SSE 事件；Ollama 使用原生 NDJSON，不能统一当作 Chat data。
- 请求流模式传给目标原生接口；不自动降级非流，不后台轮询，也不把完整 JSON 伪装成实时流。
- 上游不支持请求流模式或成功响应 Content-Type/mode 不匹配时，在 commit 前返回安全协议错误。
- Chat 以合法 `[DONE]`、Messages 以 message_stop、Responses 以合法终态、Ollama 以 done:true 判断原生终止。
- Gemini 需要合法 finish/block 语义和干净 EOF；finish 后仅允许合法用量等尾部，不允许新业务内容。
- 网络 EOF 本身不等于所有协议成功；错误事件、终止后业务数据、截断帧和非法 UTF-8/JSON 都失败。
- SSE 注释和已审计生命周期事件不是业务内容，不能产生语义 TTFT 或业务成功证据。
- 第一份验证且可写的客户端帧才允许经既有 CommitGate 提交；不因收到原生 created/role 就绕过恢复准备。
- commit 前失败用客户端协议的固定安全错误 envelope，沿用现有 HTTP 状态/错误码映射。
- 不能把原生失败编码成 HTTP 200 的成功对象；下游映射状态与真实上游状态分别记录，不能互相覆盖。
- 已提交后不得换 HTTP 状态或再发第二份响应；按可表达的原生错误结束或中断，不补成功终止。
- HTTP 200 中 error、failed 状态和流错误仍记原始 UpstreamStatus=200，不根据正文虚构上游 HTTP 状态。
- 非 2xx 错误体完整有界读取并分类后丢弃，不能把提供商诊断、认证头或工具内容原样返回。
- 仅有限原生错误形状参与分类；未知字段不授权厂商规则或重试，不用宽泛文本猜测能力。
- 保留 Chat 现有固定错误/脱敏映射；新协议只改变安全错误线格式，不创造可执行错误内容。
- 请求取消、总超时、写失败、排空、配置切换和 stalled watch 仍受原生命周期权威控制。
- 取消须传递到读取/转换/恢复/写入与 transport；每个响应体、lease 和临时缓冲仅释放一次。
- shutdown/drain 不再接新业务，既有请求按原排空界限完成或取消，不引入新后台流任务。

| 资源 | 保留的上界/规则 |
| --- | --- |
| 请求 body/header/JSON depth | 8 MiB / 32 KiB / 64 层；原生与覆盖后表示均检查 |
| 普通响应 | 原生及恢复/转换后的单响应最多 32 MiB |
| 单 SSE 事件或 NDJSON 行 | 原生及输出均最多 1 MiB；不允许拆坏原生语义绕限 |
| 必须累积的工具/Responses 最终对象 | 共享业务累积状态合计最多 32 MiB；最终帧仍须满足 1 MiB |
| 增量恢复 | 最多 128 通道、合计 256 KiB 尾部、512 KiB 恢复输出块 |
| 单次恢复重分帧活动负载 | 沿用输入、输出及临时表示合计 2 MiB，不另建无限队列 |
| HTTP 拒绝观测 | 完整错误体最多 64 KiB，不能用截断前缀授权 fallback |
| 并发及等待 | 32 运行、32 排队、最多等待 60 秒；不新增每协议限流器 |
| 写/idle/总时间 | 30 秒 / 180 秒 / 60 分钟，保持请求局部 deadline |

- 上述累积与恢复预算按用途分别记账，不允许为每个字段各复制一份全额缓冲。
- Responses 终态对象超单帧上限时明确失败，不省略已承诺内容或伪造 completed 来通过限制。
- 依据为 [config/config.go](../../../internal/config/config.go)、[gateway/limits.go](../../../internal/gateway/limits.go) 与 [privacy/limits.go](../../../internal/privacy/limits.go)。

## 11. 上游 base、模型路径与认证

| protocol | API base 示例 | 追加路径 | 上游认证 |
| --- | --- | --- | --- |
| `openai-chat` | `https://api.openai.com/v1` | `/chat/completions` | Bearer |
| `openai-responses` | `https://api.openai.com/v1` | `/responses` | Bearer |
| `anthropic-messages` | `https://api.anthropic.com` | `/v1/messages` | x-api-key |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta` | `/models/{wire}:generateContent` 或流方法加 `?alt=sse` | x-goog-api-key |
| `ollama` | `http://127.0.0.1:11434` | `/api/chat` | 沿用显式凭据的 Bearer |

- base 是保存的 API 前缀，不含生成方法、模型资源、query、fragment 或 userinfo。
- 沿用 [URL 验证](../../../internal/configured/url.go) 的 HTTPS、loopback HTTP、字符及路径段约束。
- 对合法 base 只规范化已有允许的尾斜线等形式，再按上表追加路径；不猜测剥离或重复消除 v1。
- 非 Gemini 的 wire model 仅在协议规定的 body 字段编码，不进入路径或 query。
- Gemini 接受裸 wire model 或一个 `models/` 前缀；去此前缀后必须为非空单段，拒绝额外 `/`、反斜线和点段。
- Gemini wire model 按单段 UTF-8 百分号编码，仅保留 unreserved 字符，不能注入冒号方法、query 或路径层级。
- 上游模型不得由入站 route 字符串直接代入，仍取实际候选的 models[].upstream 或既有公共模型回退。
- 每次发送只用该候选解析出的凭据；沿用 api/env/opencode 及其既有私有引用，不增加 OAuth 或无凭据 union。
- Ollama 本期也遵守既有显式凭据契约；不扫描本机服务、CLI 登录态或自动发起探测。
- Messages 上游固定使用 `anthropic-version: 2023-06-01`；入站缺省允许，显式其他/重复版本拒绝。
- 未审计的 beta/版本能力头拒绝其语义请求，不将其原样传播到不同协议。
- 出站重建 Content-Type、Accept、认证和固定协议头；不能复制整份入站 header。
- 原生认证/版本头的语义以本节固定规则为准，客户端扩展头或转换器的默认描述不能覆盖它。
- 本地 Authorization/x-api-key/x-goog-api-key、原始 session、Cookie、Origin 及客户端 routing headers 不转发。
- 既有模板自定义头仅在对应 Chat 目标中保留，并仍接受 outbound 去标识及既有 session HMAC 模板约束。
- 下游只保留现有安全响应头范围；Content-Type 由实际客户端编码器决定，Retry-After 沿用校验后的事实。

## 12. v6 配置与版本兼容

- 私有 router.json 版本升为 6；server TOML schema 4、control API v3、当前 SQLite 010 是独立命名空间。
- [credentials.FormatIdentity](../../../internal/credentials/format_identity.go) 当前为 router-json-v1；v6 写入契约改用 router-json-v6，不能因仍能读取旧文件而沿用旧兼容身份。
- Core 的 build/supervise describe、运行时 FormatSet 和 core/app runtime manifest 必须由同一构建报告一致的 RouterJSON 身份；没有格式变更的 TOML、账户、session 及数据库 ledger 身份不随意改号。
- 同步依据 [lifecycleFormatSet](../../../internal/app/serve_lifecycle.go) 与 [runtimeFormats](../../../internal/coreruntime/stage.go)；既有打包声明/原生消费者不得把 v6 构建硬编码为旧格式，不引入新 manifest 或验收系统。
- [coreruntime.Compatible](../../../internal/coreruntime/manifest.go) 的完整格式集合相等及 verified pairing 条件保持不变；旧身份与 v6 不作无迁移兼容，pairing 继续为空，不解锁自动更新。
- providers[].protocol 为 v6 必填字符串，规范值仅为第 3 节五个 ID，不持久化别名或空值。
- providers[].protocol 是唯一可写协议权威，不在公共模型、路由、auth 或 body 中再设第二个协议开关。
- models[].model 仍引用已保存公共模型；models[].upstream 仍为可选 wire model，空缺沿用当前回退。
- v1–v5 未声明协议的合法提供商仅在旧文档读取/迁移阶段解释为 openai-chat。
- 不允许在自称 v1–v5 的文件里塞新 protocol 字段以绕过 v6 版本门。
- 新建、初始化和后续保存只写 v6，每个提供商显式写 protocol；空提供商文档也有 version=6。
- 预设目录本期保持 Chat；preset 非空时 protocol 必须为 openai-chat，base 继续由预设决定。
- 非 Chat 使用 preset:null 和显式 base，不改造账户系统或建立新预设来源。
- 非 Chat 配置不能携带 Chat 专属 thinking_style/OpenRouter quantizations；明确拒绝而不是忽略。
- 已有公共模型 limits、thinking 与 route body 继续存在，按实际候选验证精确可表达性，不自动更改其语义。
- 不新增 profile、每提供商限额 schema 或模型发现能力；将来扩展不得重新解释当前 protocol。
- 协议改变属于目标身份改变，原有 config fencing、缓存/凭据身份和已存在的失效协调不得漏掉它。
- 旧 Core 由于新版本/严格字段拒读 v6，不能默认当 Chat 继续运行或写回丢协议。
- 回滚必须停止 Core，恢复匹配旧二进制的完整 config/state 备份；不能仅删 protocol 或改 version 数字。

## 13. 升级、中断恢复与转换报告

- 启动升级发生于首个新视图发布/数据面 ready 之前，不在每次推理请求内迁移。
- v1–v4 先按既有路由转换语义得到 v5，再执行纯协议补齐的 v5→v6；可在内存连续完成。
- 不只修改 RouterVersionCurrent，使名为 ConvertRouterToV5 的旧转换器错误跳到 v6。
- v5→v6 仅补显式 Chat 协议及版本，不重排路由、不改 attempts、模型、TTL、凭据、置顶或排程。
- 写入前验证原件、生成候选及其可编译性，并保存原始字节的私有内容摘要备份。
- 备份名沿用 `router.json.v<原版本>-<摘要>.bak`；权限、父目录、安全文件检查和同步沿用现有 owner。
- 同名备份存在时仅允许逐字节一致后复用并同步；不同内容、符号链接或不安全权限均停止，不覆盖。
- 原件只经既有原子替换提交；提交前失败保持原件，提交后失败明确报告已提交/持久性状态并保留备份。
- 备份只用于恢复，不是第二份运行配置；启动不因新文档校验失败而自动退回备份继续接流量。
- 已经是合法 v6 时重启不再次转换、不更换备份、不重写路由或制造 pin。
- v1–v4 产生的 `router-v5-conversion.json` 仍使用原 from_version=1–4 和原有报告字段。
- 该报告只解释旧路由转换，不伪称协议适配结果或当前运行验收；不把 from_version=5 塞入旧报告 schema。
- 既有 v5 报告在 v5→v6 升级时保持原字节；无报告的 v5→v6 不创建新的报告或新 GUI 提示系统。
- v1–v4 的新报告应在提交 v6 前安全原子写入，避免提交后崩溃丢失路由转换解释。
- 重试可复用语义内容完全匹配的既有报告并保留其时间；不匹配/损坏报告不覆盖，停止并报告冲突。
- 提交前中断可由原件与一致备份重新生成；提交后重启读取已验证 v6，不从旧备份重放转换或网络请求。
- 已是 v6 时 GUI 继续读取旧 conversion 投影；报告缺失/损坏不伪造内容，沿用现有可用性边界，与迁移前报告冲突的阻断不同。
- 升级不能更改已应用数据库迁移；本期无新增 SQLite migration。
- 若后续发现必须增加持久字段，应单列决策返回用户，不能在实施中暗加数据库升级。

## 14. 控制契约与 GUI

- GET/PUT `/api/v3/config` 增加必填 `router_version:6`，与每个 provider 的必填 protocol 一起构成新配置形状。
- 现有配置 DTO/验证 owner 为 [control/configuration.go](../../../internal/control/configuration.go)，投影 owner 为 [app/configuration_control.go](../../../internal/app/configuration_control.go)。
- 顶层版本门用于 providers 为空时仍能拒绝旧客户端写入，不替代 control api_version 或 base_revision。
- 缺 router_version/protocol 的旧 PUT 返回 409 config_upgrade_required，任何配置/凭据/绑定写入之前结束。
- 非法协议值、类型和未知字段走严格配置校验；新 GUI 遇到旧 Core 缺版本门时禁止编辑/提交。
- GET 仍原子配对 published revision 与脱敏文档；PUT 的 revision、keep auth、退休 ID 和发布屏障不放松。
- OpenAPI、Go DTO/shape validator、GUI schema/decoder/提交序列化和相关快照解码必须同时一致。
- GUI 的 [config-client.ts](../../../apps/gui/src/control/config-client.ts) 当前严格拒绝未知配置键，[快照 decoder](../../../apps/gui/src/control/api/decode.ts) 当前只接受 Chat api，均不能只改类型声明而漏掉运行解码。
- 快照沿用只读 api：openai-chat→openai-compatible，其余四种 protocol→同名 api 值，构成一一映射。
- 快照 api 仅是配置编译结果，不新增可写 api 或允许与 protocol 冲突的第二份值。
- Go/TS 快照消费者扩展 api 枚举；未知协议明确不兼容，不用 openai-compatible 默认掩盖它。
- Rust 配置当前是有界 body 透传，保留固定 GET/PUT 路径与凭据注入，不为字段变更新造无用途 DTO。
- 原生边界依据 [control.rs](../../../apps/gui/src-tauri/src/control.rs) 的固定路由与字节上限，只同步确有需要的校验/兼容规则。
- 保留配置 PUT 256 KiB、GET 512 KiB、回执 64 KiB 及完整快照 512 KiB 边界，不因协议增加扩大。
- ProviderForm 在已有表单增加协议选择、base 示例、目标路径预览和已保存模型的 upstream 编辑。
- [ProviderForm.vue](../../../apps/gui/src/components/ProviderForm.vue) 当前的 preset watcher 会重置地址/型号；新增协议操作不得复用这种隐式重置行为。
- Chat/Responses 示例保留 /v1 base，Messages 用 origin，Gemini 用 /v1beta base，Ollama 用本机 origin。
- 预设显示其 Chat 协议；切为其他协议须使用自定义，不静默继承预设 header/body 或改为另一服务。
- 协议切换保留 base/model 草稿并重新验证，不自动擦除、修正或保存；不兼容字段阻止生效并说明原因。
- 凭据编辑沿用现有 api/env/opencode 流程，已保存 key 不返回 WebView，新输入仍仅瞬时存在。
- 控件沿用现有键盘、焦点、暗/亮色、窄窗和错误提示，不引入新管理页或视觉升级。
- TUI v2 及其生成契约保持冻结；现有 OpenCode Chat 接入片段不因新增入口自动换协议或改用户文件。
- Core/GUI 分离运行时版本不匹配要明确报告；本期不解锁未经验证的自动升级或构建配对。
- [既有提供商发现](../../../internal/app/catalog_control.go) 只对其已审计的 Chat 目标保留；其他协议明确 unsupported 且不发发现请求，不借此添加原生列表 API。

## 15. Fallback、健康与不可重放

- 真实发送预算仍为 1–4 个不同提供商，默认 2；候选次序和公共模型过滤在准入冻结。
- 每次真实发送前保留 StartAttempt 等持久屏障，只有实际调用 transport 才记录确认派发。
- 只有完整读取的未提交 HTTP 拒绝，且有限分类 CanFallback 为真，才能在预算内走下一候选。
- 能力状态集合仍为 400/401/402/403/404/408/422/429/500–599，不等于这些状态无条件重试。
- 普通 400/422、请求/内容/上下文 veto 不 fallback；原生错误类型只提供有界有限证据，不新增 vendor 注册系统。
- HTTP 200 error/failed、取消、网络/读取失败、截断、协议模式错误、脱敏/转换失败和已提交响应均不换候选。
- 冷却/recovery-busy 按既有逻辑跳过且不计发送；全冷却与 N=1 绕健康门的既有差异保留。
- 本地协议不兼容不作为新冷却跳过理由，也不损害提供商/凭据健康。
- 原生业务成功必须由验证过的协议结束及实际交付业务内容证明，不能仅凭 HTTP 200 或 created 事件恢复健康。
- 保留 bounded C60/A300、4096-slot 和 recovery owner 的主线约束，不在转换器内加入恢复定时器。
- recovery、崩溃恢复、终态写入重试只重试元数据，不重放上游请求或工具执行。

## 16. 用量、型号与持久化事实

- 原生 usage 在响应转换/恢复之前按真实上游协议读取，不从客户端重编码后的响应反推计费事实。
- Chat/Responses 分别读取原生 input/output/cache；Ollama eval/prompt_eval 不提供的 cache 仍未知。
- Anthropic uncached input、cache-write、cache-read 分开理解；总输入仅在组成项足够已知时相加。
- cache-write 属于输入但不是 cache-hit，不能为了现有 cached_tokens 列把两者合并。
- Gemini 总输出在 candidates 与 thoughts 均已知时求和；缺失 thoughts 时保守保持总输出未知，不把缺失补零，也不抹掉独立已知 input/cache。
- 缺失/null 为未知，真实 0 为已知零；负数、类型错误、int64 溢出、相加溢出或 cache>input 为 invalid。
- 保留 missing/partial/complete/invalid；invalid 观测不保存伪造有效计数，也不因其他无效值掩盖错误。
- usage 缺失/无效不单独使内容失败，不能对所有响应 loss 一概开启 Strict 而把 usage_invalid 当协议内容错误。
- 归一 owner 依据 [usage/normalize.go](../../../internal/usage/normalize.go) 的已知/无效区分；参考转换器的加法、null 和 strict loss 行为需与本节核对，不能整包假定满足。
- 流式计数按原生累计语义更新，不能逐帧重复求和；later unknown 不清掉 earlier known，invalid 观测保持显式状态。
- 现有 requests/attempts 的 prompt/cached/output 与 usage state 足以承载本期事实，不新增计费列或原始 usage 正文存储。
- IR 的 cache-write/reasoning 细分可用于正确归一与客户端编码；没有现有独立持久列就不声称可历史查询细分。
- 逻辑请求数、实际 attempts、最终响应和累计 attempt usage 保留既有区别；任一必要计数未知则累计仍未知。
- JS 安全整数之外投影 null/numeric_unavailable，不能四舍五入、归零或平均每行比率。
- 首字节时间是实际上游 body 字节；语义 TTFT 仅在非空文本、reasoning 或工具语义成功写出/flush 后记录。
- 角色、ID、注释、usage 和开始事件不产生语义 TTFT；转换/恢复未交付内容不产生虚假时间点。
- 保留隐私准备耗时剔除、网络/重试耗时及逻辑请求 finished-start 的各自口径，不重标已有时间字段。
- response_model 从 shape-validated 原生 model/modelVersion 或嵌套消息/响应声明观察，早于转换和本地 ID 生成。
- 观测范围、256 字节界限及冲突保留沿用 [responsemodel/observation.go](../../../internal/responsemodel/observation.go)，每个合法原生帧都能补充观测，不能只取首次创建事件。
- 缺失型号不以配置/请求型号补齐，错误 envelope 不是型号声明；保留现有首值、首个冲突、invalid/missing 规则。
- 型号与每次实际发送的 wire model 精确比较，只作观察，不验证权重，不影响路由、重试或计费。
- 客户端编码必需的关联 ID 可以按目标格式生成，但不进入 session 或原始型号观测权威。
- 转换响应携带合法的原生型号；原生未声明时，可选型号字段省略、协议必需字符串字段为空，不用配置型号制造上游声明；Chat 原生兼容路径不额外改写。
- 除现有私有配置、隐私记录和历史非内容事实外，不持久化新 prompt、tool schema/参数、签名、response ID 或凭据。

## 17. 验收契约

- 验收基线使用当前 main，只选择性纳入参考提交中五协议必需的 IR/编码器与相关测试，不合并旧分支其他改动。
- 下表每格 S 表示基础文本＋无签名客户端函数工具＋普通/流式的协议支持集合，不表示任意特性等价。

| 入站＼上游 | Chat | Responses | Messages | Gemini | Ollama |
| --- | --- | --- | --- | --- | --- |
| Chat | S | S | S | S | S |
| Responses | S | S | S | S | S |
| Messages | S | S | S | S | S |
| Gemini | S | S | S | S | S |
| Ollama | S | S | S | S | S |

- 每格用真实 Core、真实解析/transport/配置流及本机 fake upstream，检查实际目标、请求语义与客户端原生回包。
- 成功集合覆盖系统/用户文本、函数声明、调用/结果关联、普通响应、任意网络分片及原生流终止。
- 拒绝矩阵覆盖 stateful Responses、store/background、未审计 include/typed event、多模态、服务端工具、未知/丢失字段。
- 拒绝矩阵同时覆盖工具选择/parallel/schema 不可表达、reasoning 近似、签名/加密迁移及非法工具 ID/结果。
- 拒绝请求断言零新增网络发送；响应中才暴露的不兼容断言失败且零额外 attempts，不把两类失败混淆。
- 流覆盖 Responses typed SSE、Messages block 生命周期、Gemini finish+EOF、Ollama NDJSON、空流/错误后数据/重复终止。
- 脱敏覆盖文本及工具参数的跨 chunk/跨帧占位符、并行调用隔离、JSON 转义、恢复扩张和所有资源上界。
- 生命周期覆盖取消、commit 前/后错误、无成功终止、drain、配置切换、迟到结果与响应体恰好关闭一次。
- fallback 覆盖真实 HTTP 拒绝、完整性屏障、1–4 次预算、冷却和 HTTP200/native error/断流绝不重试。
- 用量覆盖原生 cache read/write、unknown/null/zero/invalid/溢出、流累计、attempt 汇总、TTFT 和原始型号冲突。
- 配置覆盖 v1–v4/v5→v6、报告兼容、备份冲突、提交前后中断重启、旧 Core 拒读和完整回滚说明。
- 兼容覆盖空 providers 的旧 PUT 拒写、revision 冲突、旧 GUI/Core、协议草稿切换和 Chat 预设保留。
- 既有格式关口同时核对 v6 身份在 describe/FormatSet/manifest 一致、旧格式不被当作无迁移兼容、pairing 仍为空；不据此宣称升级配对或新增自动更新验收。
- 安全覆盖三种本地认证承载、重复/冲突、query key、Host/Origin/path/SSRF、凭据隔离和出站去标识。
- 旧 Chat 已支持字段、raw 数值、thinking/precision、错误、脱敏、冻结及续接测试保留；本轮明确的原生兼容行为不得收紧并冒称已批准的安全差异。
- Chat→Chat 回归须保留空/非法 JSON 的 arguments 字符串及其整段隐私扫描，不得以 IR 对象解析失败拒绝；跨协议目标确需对象且无法表达时则发送前拒绝、零新增网络调用。
- 回归覆盖 max_tokens:"client-invalid" 经候选覆盖为 65536：实际 output limit=393216 时通过、32768 时拒绝；并保留任意已允许 temperature raw 值、reasoning_effort:null 及覆盖后的 stream_options 校验。
- fake upstream 与源代码审查不证明厂商认证、官方 CLI 接入、真实模型质量或原生设备验收。

## 18. 验证、审阅与授权关口

- 后续实施需运行适用的聚焦 Go 包检查及主线 Go build/vet，不以历史记录代替结果。
- 运行 `go run ./scripts/verify fast`、`integration`、`race`、`platform` 四个既有入口，不缩减 timeout 或验收数据。
- 根目录运行 `bun x tsc --noEmit`；冻结 TUI 的类型回归不构成允许修改其协议。
- GUI 运行 `bun run check` 和 `bun run build`；native 运行适用的 cargo test/clippy/fmt 检查。
- 检查范围、离线隔离与工具链要求遵守 [AGENTS.md](../../../AGENTS.md)、[api/README.md](../../../api/README.md) 和 [GUI README](../../../apps/gui/README.md)。
- 完成后进行独立审阅，最多两轮修复；仍有实质问题时停止报告，不降标准或自动换方案继续实施。
- 真实 provider 请求、真实用户状态迁移、普通 App 启动、安装/发行和 native/manual 验收各需相应授权。
- 2026-11-12 书面规格及现有 27 任务实施计划均已获用户批准；本次授权状态更新未运行上述测试、构建、应用或真实网络检查，不声明产品验收通过。
- 用户已明确“开始实施”，并批准推荐的分任务代理执行方式；产品实施已获授权。
- 提交、推送、合并、依赖安装仍未授权；真实数据迁移、live、安装/发行及上述需单独授权的操作不因本次实施授权而获准。

## 19. 自审结论与待审事项

- 本文按已批准三段聊天设计细化协议、语义、安全、配置迁移与验收边界，没有增加新账户或管理子系统。
- `router_version:6` 是为严格拒绝旧整份配置写入而明确的线契约，包括空提供商边界，须随本文一起审阅。
- 本期采用现有 SQLite 事实，不存在已确定必须新增数据库列的决策。
- 当前没有超出已批准范围而必须先拍板的新增产品能力；实现若发现必选扩范围决策应返回用户。
- 自审已核对 Responses 不吞字段、遥测未知不阻断内容、签名与工具关联、v5 报告不变形及 Chat 兼容通道，不以共享 IR 已有实现代替这些接线契约。
- 文档静态自检仅证明路径/文本与规格一致性，不证明实现、构建、厂商协议或运行验收通过。
- 最终状态：2026-11-12 书面 spec 与现有 27 任务实施计划均已获用户批准，按推荐的分任务代理方式开始实施已获授权；不声明任何任务完成。
