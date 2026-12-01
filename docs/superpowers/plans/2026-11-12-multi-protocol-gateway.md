# 五协议双向网关 Implementation Plan

**Goal:** 按已批准规格交付五协议文本、客户端函数工具及普通/流式的 5×5 双向 Core 网关，并同步 v6 配置与现有 GUI。
**Architecture:** 选择性引入旧 tracked IR/codec，补足语义审计与有界标准帧边界；HTTP、凭据、选路、commit 和持久化继续归现有 owner。Chat→Chat 保留 raw 路径；其他路径在实际候选覆盖后精确转换，原生观测先于恢复与客户端编码。
**Tech Stack:** Go 1.25.0、现有 net/http/jsonstrict/SQLite；Vue 3.5.44、TypeScript 5.9.2、Vite/Vitest；Tauri 2、Rust edition 2021 / rust-version 1.91。根 Bun 1.3.14、GUI Bun 1.4.2；沿用锁文件，不加依赖。
**Spec:** [2026-11-12-multi-protocol-gateway-design.md](../specs/2026-11-12-multi-protocol-gateway-design.md)，19 节为唯一范围权威。

> 状态：2026-11-12 用户已批准书面规格及本 27 任务计划，并明确“开始实施”；按推荐的分任务代理方式执行已获授权。
> 修订：D1已由thinker裁定选A；下文T07/T09固化为已批准规格的实施细节，不改规格行为，不授权真实迁移。
> 用户已批准后续全部生产实现按任务交给 `implementer`；本次仅更新授权状态，不执行下面的 RED/GREEN、构建或产品测试，不声明任务完成。
> 不要求不存在的执行技能；按任务给 implementer 提供本文、规格和依赖任务 diff。planner 不实现产品。

## Global Constraints

- 唯一写入 checkout：`$HOME/.local/share/opencode/worktree/f75523/multi-protocol-gateway`；分支 `feat/multi-protocol-gateway`；基线 `487eafe2226db4779e19e70e81788077cad784cc`。
- 只读参考仓：`$HOME/Git/How/How/ModelRouter/model-router`，仅 `git show 52b8b4b3c2a40159547e4787de8442466c1c559b:<path>`（命令模板：`<path>` 为参考提交内的文件相对路径，执行前须替换）；不读取/复制工作区脏文件，不整分支合并。
- 当前主线没有 `internal/protocol`；Create 表示拟新增，不表示已实现。
- 只开放 `openai-chat`、`openai-responses`、`anthropic-messages`、`gemini`、`ollama`；不导入 CodeAssist/SystemOne 注册、wrapper、测试或服务身份。
- 支持无状态完整历史、文本、无签名客户端函数声明/调用/结果、普通 JSON 与原生流；Router 不执行工具。
- 不触碰 OAuth/账户扩展、均衡组、限流 WIP、冻结 TUI v2、GPUI、客户端配置管理、原生模型列表或自动发现。
- 同协议也审计；未知必要语义或非精确映射在该候选发送前拒绝，不用 consumed/take、loss 标签或 passthrough 冒充保留。
- Chat→Chat 保留 raw 数值、原 arguments 字符串、thinking/precision、reasoning_effort:null 和覆盖后有效值校验。
- `provider.protocol` 是唯一可写协议权威；入站 route ID、公共模型、wire model 不混用。
- router.json=6；server TOML=4；control API=3；SQLite 保持 010，不新增/改写 migration。
- v6 的 protocol 必填；v1–5 只在旧读取/迁移解释为 Chat，旧版本出现 protocol 必须拒绝。
- GET/PUT config 必有 `router_version:6`；缺版本或 provider.protocol 的旧 PUT 在任何写入前返回 409 `config_upgrade_required`，包括空 providers。
- RouterJSON 格式身份为 `router-json-v6`；其他格式身份不改，完整格式相等与 verified pairing 条件不放宽，pairing 仍为空。
- 保留四个 session 别名、既有 HMAC 域、TTL/续接、revision/epoch/generation、冻结候选和持久屏障；协议不是新 session 域。
- 每条 route 的 attempts 为 1–4，默认 2；只对完整、未提交且有限分类允许的真实 HTTP 拒绝 fallback。
- 能力状态集合为 400/401/402/403/404/408/422/429/500–599；普通 400/422 与 request/content/context veto 不 fallback。
- HTTP200/native failure、转换/脱敏失败、传输/读取失败、取消、commit 后失败均不换候选；恢复只重试元数据，绝不网络 replay。
- 冷却/recovery-busy 不计发送；N≥2 全跳过返回 503/Retry-After，N=1 仍向起点发一次；保留 C60/A300、4096-slot、单 recovery owner。
- 五入口 Bearer；仅 Messages 可替代为 x-api-key、Gemini 可替代为 x-goog-api-key；只能一种本地 data-token 承载，query key 一律拒绝。
- Host/Origin、loopback/TLS、显式 api/env/opencode 凭据、Rust control-token 隔离、outbound.Transport 与 client inventory 均不放宽。
- 不转发本地 token/session/Cookie/Origin/routing headers；去掉所有 X-ModelRouter-*；User-Agent 仅已有验证的入站值，否则空。
- Messages 固定 `anthropic-version: 2023-06-01`；Gemini wire model 仅允许裸单段或一个 models/ 前缀，按 unreserved 规则逐字节转义。
- 请求 body/header/depth 为 8 MiB / 32 KiB / 64；普通原生及输出响应均为 32 MiB。
- 单原生/输出 SSE 事件或 NDJSON 行为 1 MiB；必需业务累积共享 32 MiB；不得每字段复制整额预算。
- 恢复最多 128 通道、合计 256 KiB 尾部、512 KiB 输出块；重分帧输入/输出/临时表示合计 2 MiB。
- 完整 HTTP 拒绝观测最多 64 KiB；并发 32、排队 32、等待 60 秒；write/idle/total 为 30 秒 / 180 秒 / 60 分钟。
- control config PUT/GET/回执/完整快照分别为 256/512/64/512 KiB，Rust 不新造无用 DTO 或可变 URL 通道。
- usage missing/null/invalid 不阻断合法正文；真实 0 保留；cache-write 不计 cache-hit，Gemini 缺 thoughts 时总输出未知。
- response_model 只从已验证原生声明观察，256 字节及首值/首冲突/invalid 规则不改，不以配置型号补齐。
- 不新增敏感正文持久化或第二配置/模型/选路权威；只使用现有 requests/attempts nullable 事实。
- 不改 timeout、验收数据或冻结 TUI 来消除失败；任何必要实现缺口都阻止宣称功能完成。
- 每任务保留可审阅 diff，不 stage/commit/push/merge；提交需要另授权，本计划不代授。
- live、真实 state 迁移、普通 App 启动、安装/发行、原生人工验收另需对应授权；本计划不包含这些操作。

## Review Focus

1. **RF1 覆盖顺序/raw 退化：** 非法 JSON arguments 与被合法覆盖的客户端 limits 不应提前被 IR 拒绝；T12 `TestSelectedNativeChatRawCompatibility`、T23 `TestProtocolMatrixLegacyChat`。
2. **RF2 观测污染内容/事实：** invalid usage 不得导致正文失败，cache-write/缺 thoughts/本地型号不可伪装计数或声明；T01 `TestNativeUsageFacts`、T26 `TestProtocolCoreObservations`。
3. **RF3 跨帧隐私串槽：** 两工具或文本/reasoning/item 的半占位符不得拼接恢复，恢复扩张不得越界或补成功结尾；T15 `TestNativeRestoreIsolationAndBounds`、T23 `TestProtocolCorePrivacy`。
4. **RF4 模式丢失/失败误提交：** Gemini的path模式不能因body无stream丢失；created、HTTP200 native error、截断与取消不得成为业务成功或换候选理由；T12 `TestNativeTargetFrozenStreamMode`、T18 `TestProtocolSessionStreamFreeze`、T19 `TestProtocolAttemptStreamFreeze`、T23 `TestProtocolCoreGeminiModes`、T17 `TestNativeStreamCommitAndCancel`、T25 `TestProtocolCoreLifecycleFallback`。
5. **RF5 控制认证/旧 writer 绕门：** 正确control Bearer混入任一原生key头仍须在读body/写入前拒绝；空providers、报告冲突/中断、旧format/pairing不能丢协议或解锁；T11 `TestControlNativeCredentialRejection`、T07 `TestMigrationSelectionSnapshotFailClosed`、T08 `TestRouterV6UpgradeInterruptions`、T09 `TestRouterV6MigrateRecovery`、T21 `TestConfigV6WriterGate`、T10 `TestV6FormatIdentityChain`。

## 文件职责与已核对事实

| 区域 | Existing：保留/适配 owner | Create：本计划的窄职责 |
| --- | --- | --- |
| 协议 | 无；参考提交有 codec、IR、stream、usage，含本期禁止注册和未经审计 passthrough | `internal/protocol/` 五 codec、IR、严格解析、标准帧与有限 loss；不做 HTTP/重试 |
| 配置 | `internal/credentials/router.go`、`router_groups.go` 自定义 JSON；`router_policy.go` 当前版本 5；`router_convert.go` 当前将 v5 结果赋为 Current | `router_v6.go` 纯补协议；旧报告继续原 schema |
| 迁移selection | `internal/store/sqlite.go` 一致私有副本/DSN；`migrations.go` schema校验；`selection.go` 原生行校验 | `internal/store/migration_selection.go` 一次性快照读取；只读副本，不返回可写Store |
| 编译 | `internal/configured/routing_graph.go` 当前只收 openai-compatible 且要求同 API；`internal/app/router_view.go` 硬编码该值 | 无第二图；扩展原只读 API 投影 |
| 入口/请求 | `configured/path.go` 原始 RequestURI；`gateway/request.go` raw 验证；`gateway/validate.go` 保存原 body；`app/serve.go` 认证后读 body | `app/data_auth.go` 承载校验；`gateway/native_request.go`、`native_selected.go` 结构与候选有效值 |
| 选路/派发 | `session/router.go` Begin、`session/failover.go` BeginAttempt；`app/dispatch.go`、`failover_dispatch.go` 唯一调度与真实发送屏障 | 不引入新的 dispatcher/路由权威 |
| 出站/失败 | `upstream/assemble.go`、`prepare.go`、`failure.go`；`outbound/outbound.go` | `upstream/native.go` 目标 URL/头装配；`native_failure.go` 有限原生错误形状 |
| 隐私 | `privacy/json_walk.go`、`json_paths.go`、`engine.go`、`service.go`；`gateway/privacy_restore.go` Chat 特例；`app/dispatch_privacy.go` Prepared/journal 生命周期 | `privacy/native_paths.go` 原生语义槽；`gateway/native_restore.go` 标准事件恢复 |
| relay/事实 | `gateway/relay.go` CommitGate、计时、RawUsage；`usage/normalize.go` 当前只有 NormalizeChat；`responsemodel/observation.go` 当前只读顶层 model | `gateway/native_relay.go`、`native_stream.go`；`usage/native.go`；不改数据库结构 |
| 控制/GUI | `internal/control/auth.go` 的bearerToken供snapshot.go普通及privacy分支共同消费；`internal/control/configuration.go`、`internal/control/decode_metadata.go`；`internal/app/configuration_control.go`；`api/control.openapi.yaml`；GUI config-client / api decode / ProviderForm | control共享认证由T11改，不能只改app/data_auth；GUI schema 是 `apps/gui/src/control/api/schema.d.ts` |
| 目标失效/发现 | `app/health_observation.go`、`quota_auth_control.go`、`catalog_control.go` | 只同步已有 identity 与 Chat-only discovery 边界，不扩账户功能 |
| 格式/原生 | `credentials/format_identity.go`；app lifecycleFormatSet、coreruntime.runtimeFormats 已调用它；Rust control.rs 现为有界透传 | 现有 manifest/describe 链回归，不新建升级/配对系统 |
| 离线 Core | `tests/integration/configured_endpoints_test.go` 的 app.Run/startConfiguredCore、coreTransportMu；`scripts/verify/main.go` integration/race 已收整个包 | `tests/integration/protocol_*_test.go`，用真实 Core 与 httptest upstream，不用 codec 对自己做 oracle |

## 接口生产/消费约定

- 以下签名是局部可逆接线选择，不改变规格；按生产任务定义一次，消费者引用任务号。
- `configured.ProviderSpec.API` / `configured.Route.API` 继续是只读编译值：Chat→openai-compatible，其余四个→规范协议 ID；不添加可写 API。
- 旧 Chat 公开函数签名保留；零值 `ValidatedRequest.Protocol` / `RelayOptions.ClientProtocol` / `UpstreamProtocol` 仅作为内部旧 Chat 调用兼容，不用于接受缺字段 v6 配置。
- T01 的标准 Frame 只在当前读取/处理栈保留原生字节；不跨请求缓存、日志或持久化。
- T01 的 usage 归一与 T16 的型号观察先消费 Frame.Native，T15 再恢复 Event，T17 再编码；不能反过来。
- T12 产生候选 native body，T14 在目标协议语义槽脱敏，T12 的最终验证/装配由T19消费；不得在脱敏后重新拼回原始客户端文本。
- T18 把客户端协议随 RequestSelection 内存传给 T19；候选协议仍只取 lease.Route.API，不从客户端指定。
- **冻结模式唯一链：** T11的 `gateway.ValidatedRequest.Stream bool` → T18的 `freezeAttempts(...).original.Stream`（RequestSelection.failover私有请求副本）→ `AttemptLease.Stream bool` → T19调用T12的PrepareNativeRequest显式stream参数 → PreparedRequest.ExpectedStream/原生URL/Accept → RelayOptions.ExpectedStream。Body不承担Gemini模式传递；无需再给RequestSelection加重复Stream字段，不新增持久字段，候选切换不改mode。
- **控制认证唯一owner：** T11改 `internal/control/auth.go` 的包内bearerToken；snapshot.go普通与privacy两处现调用一起生效。`internal/app/serve.go` 同名函数属于app包，不与control共享；合法Messages/Gemini data-key替代仍归dataCredential，不能复用control的“禁止原生头”规则。
- 没有可证明同源且未变目标的签名历史按规格 fail-closed；当前 binding 不是历史 base/key/protocol 证明，不凭同协议放行，不新加持久字段。

## 有序任务

每任务：先写具名红测→执行列出的聚焦命令并记录实际 RED→最小实现→同命令 GREEN→查看该任务 diff。
Expected RED 指首次测试应暴露的缺口，不授权提交故意坏掉的代码；已有回归可能从开始就 GREEN，需如实记录，不能伪造 RED。
新测试名在本计划中指定，当前不存在；命令在相应任务加入测试后执行。默认 cwd 为仓库根。
按可独立测试/审阅的交付拆为27项：共享codec setup并入可用Chat交付，配置schema/转换/编译合为完整配置，报告并入启动事务，隐私scanner并入Prepared，control跨语言消费者合并，GUI编解码并入表单，harness并入真实矩阵。不按文件数量设硬上限；保留迁移读/迁移写、流处理/attempt生命周期等可独立否决的安全边界。

### T01：可用的 Chat codec 与五协议共享边界

**依赖：** 无。**Files：** Create `internal/protocol/protocol.go`、`internal/protocol/ir.go`、`internal/protocol/errors.go`；Test Create `internal/protocol/identity_test.go`。
**输入/输出：** 从参考提交选择上述 tracked 源码；输出 `type ID string`、五个 ID 常量、`Lookup(ID)(Descriptor,bool)`、`All()[]Descriptor`、`Parse(string)(ID,error)` 及既有 Request/Response/Part/Usage/Finish/Loss 类型。
- [ ] 红测 `TestProtocolIdentityClosedSet`：All 恰五项；别名、空串、大小写变体、CodeAssist/SystemOne 均不通过 Parse；错误不带输入。
- [ ] Run `go test ./internal/protocol -run '^TestProtocolIdentityClosedSet$' -count=1`；RED：包/符号缺失；GREEN：五规范值通过。
- [ ] 最小实现：删禁止注册及 RequestPath 分支；精确规范 ID 解析；保留 json.Number/RawMessage，不复制图片支持承诺。
- [ ] Diff 只含身份/IR/固定错误；不加网络依赖或对外入口。

**同一交付的 wire/标准帧接线：**

**Files：** Create `internal/protocol/wirejson.go`、`internal/protocol/convert.go`、`internal/protocol/stream.go`；Test Create `internal/protocol/frame_boundary_test.go`。
**输入/输出：** 复用参考的 codec 接口、DecodeRequest/EncodeRequest/RequestOptions、ResponseOptions、ErrorInfo/EncodeError、framer/argBuffer；将内部 event 提升为 `Event`（Kind/Text/Index/ItemIndex/ID/Name/Model/Usage/Finish 等原字段导出），frame 提升为 `Frame{Native json.RawMessage; Events []Event; Terminal bool}`。
**接口：** `NewDecoder(ID)(*Decoder,error)`；`(*Decoder).Feed([]byte)([]Frame,error)` / `Close()([]Frame,error)`；`NewEncoder(ID)(*Encoder,error)`；Encode(Event)([]byte,error) / End()([]byte,error) / Fail(ErrorInfo)[]byte；`DecodeResponse(ID,[]byte,ResponseOptions)(*Response,[]string,error)` / `EncodeResponse(ID,*Response,ResponseOptions)([]byte,[]string,error)`。
- 同文件定义 `EventKind` 及原evStart/evText/evThinking/evSignature/evOpaque/evToolStart/evToolArgs/evUsage/evFinish的导出常量；ItemIndex表示内容item/block身份，Index表示工具调用身份，不能共用一个索引替代两者。
- Decoder对每个已验证原生帧保留一次Native（用于T16观察），忽略SSE注释但不吞未知语义事件；同协议也解帧验证。Encoder输出是客户端原生字节，不携带配置或HTTP状态权威。
- [ ] 红测 `TestNativeFrameBounds`：逐字节 SSE/NDJSON、重复键/非法 Unicode/深度、截断、1 MiB 帧界限；所有 encoder 共享 32 MiB 累积而非逐工具全额预算。
- [ ] Run `go test ./internal/protocol -run '^TestNativeFrameBounds$' -count=1`；RED：接口缺失；GREEN：纯 framing 不依赖已注册 codec。
- [ ] 拆开旧 StreamConverter 的 decode/encode 以插入恢复；共享类型、wire primitives、usage与Chat注册在本任务一起接通，不制造只为中间编译而设的假codec/stub。其余协议由各自可测试交付注册；不建插件框架。
- [ ] 同协议不走参考 passthrough；保留 ConvertRequest/ConvertResponse 便利函数时也调用审计后的解/编码，不作为 Chat raw 入口。
- [ ] 共享wire/frame与Chat codec一起交付；其余codec具体审计由T02–05完成。

**同一交付的原生 usage 事实：**

**Files：** Create `internal/protocol/usage.go`、`internal/usage/native.go`；Modify `internal/protocol/ir.go`；Test Create `internal/protocol/native_usage_test.go`、`internal/usage/native_test.go`。
**输入/输出：** 输出 `protocol.UsageObservation{Usage protocol.Usage; Invalid bool}`、`ReadUsage(ID,json.RawMessage) UsageObservation`；`usage.Observation{Usage usage.Usage; State UsageState}`、`NormalizeNative(protocol.ID,json.RawMessage) Observation`、`MergeNative(Observation,Observation) Observation`。
- [ ] 红测 `TestNativeUsageFacts`：Chat/Responses null未知、0已知；Anthropic input=uncached+write+read，cached=read；缺组成未知；Ollama cache未知。
- [ ] 红测 `TestNativeUsageOverflowAndAccumulation`：负数/错类型/int64及加法溢出/cache>input invalid；Gemini 缺 thoughts 总输出未知但 input/cache 保留；累计更新不求和，later unknown 不清 earlier known，invalid 黏着且不保存伪有效计数。
- [ ] Run `go test ./internal/protocol ./internal/usage -run '^TestNativeUsage' -count=1`；RED：原语义/新 API 不足；GREEN：上述事实精确。
- [ ] 修正旧 counter(null)、unchecked addition、Gemini 默认零和 strict usage loss；内容 loss 仍拒绝，LossInvalidUsage 只供观测，不能使合法响应失败。
- [ ] codec 调本任务的唯一解析器，usage owner 作现有三列/state 投影；不增加数据库 cache-write/reasoning 列或重复 native parser。

**同一交付的 Chat 普通/流式 codec：**

**Files：** Create `internal/protocol/chat.go`、`internal/protocol/chat_stream.go`；Modify `internal/protocol/convert.go`；Test Create `internal/protocol/chat_audit_test.go`。
**输入/输出：** 本任务codecFor注册OpenAIChat，使用本任务Request/Response/usage，产出上述Chat Frame/Event/encoder；接口生产者只有一处。
- [ ] 红测 `TestChatCodecAuditedSemantics`：文本/完整工具关联、schema 原数字精度、n仅1；多模态/内置工具/递归未知语义/无法精确映射的控制拒绝；不执行 schema $ref。
- [ ] Run `go test ./internal/protocol -run '^TestChatCodec' -count=1`；RED：codec 未注册；GREEN：普通/流式合法终止，错误及截断失败。
- [ ] 按源字段及嵌套形状逐项保留/策略/拒绝，不能只查 consumed；跨协议 Args 对象要求只用于确需它的转换。
- [ ] 原生 Chat raw 由 T11–12 保留，不通过本 codec 收紧；Diff 不修改既有 gateway Chat 校验。
- [ ] 本任务交付聚焦命令：`go test ./internal/protocol ./internal/usage -run '^(TestProtocolIdentityClosedSet|TestNativeFrameBounds|TestNativeUsage.*|TestChatCodec.*)$' -count=1`；初始RED为包/接口或安全语义缺失，GREEN须包含真实Chat codec解/编码，不能仅基础类型编译通过。

### T02：无状态 Responses codec

**依赖：** T01（共享convert.go串行）。**Files：** Create `internal/protocol/responses.go`、`internal/protocol/responses_stream.go`；Modify `internal/protocol/convert.go`；Test Create `internal/protocol/responses_audit_test.go`。
**输入/输出：** 注册OpenAIResponses，消费T01接口；请求无论源协议均明确store:false；response/item ID仅线关联。
- [ ] 红测 `TestResponsesCodecStateless`：完整 input+instructions；store省略/false、background省略/false、include空数组、stream_options空对象通过；其他状态字段、托管 prompt、summary/verbosity 未保留语义拒绝。
- [ ] 红测 `TestResponsesCodecTypedTerminal`：event/type一致；未知语义事件/error/failed失败；incomplete保留已知原因；结束对象与已发 delta一致且不重复文本/参数，usage可继续累计更新。
- [ ] Run `go test ./internal/protocol -run '^TestResponsesCodec' -count=1`；RED：缺 codec/旧吞字段；GREEN：明确保留或拒绝。
- [ ] 审计结构生命周期白名单；不接旧响应存储/检索，不使用 encrypted_content 做跨协议桥接。
- [ ] Diff 只含本 codec 与注册；覆盖 typed SSE 分片、单终态对象 1 MiB/累积 32 MiB。

### T03：Messages codec/block 生命周期

**依赖：** T02。**Files：** Create `internal/protocol/anthropic.go`、`internal/protocol/anthropic_stream.go`；Modify `internal/protocol/convert.go`；Test Create `internal/protocol/messages_audit_test.go`。
**输入/输出：** 注册AnthropicMessages；T01事件ItemIndex/Index区分block与调用，T01读取start/delta原生累计usage。
- [ ] 红测 `TestMessagesCodecBlocksAndTools`：system、tool_use/tool_result关联，只有 tool_result 的 user 容器不成为新用户输入；max_tokens必须正整数；block start/delta/stop/message_stop 顺序合法。
- [ ] 红测 `TestMessagesCodecRejectsLoss`：服务端工具、图片、未知嵌套控制、签名/密封无同源证据、effort↔budget近似均拒绝；工具参数不跨 block 混合。
- [ ] Run `go test ./internal/protocol -run '^TestMessagesCodec' -count=1`；RED：缺注册/旧近似；GREEN：精确保留与安全失败。
- [ ] 不把 signed Origin=同协议当作账户/模型来源证明；不剥签名后伪造成功；不导入新 auth 行为。
- [ ] Diff 为 Messages 语义与注册，无账户代码。

### T04：Gemini codec/finish 与 clean EOF

**依赖：** T03。**Files：** Create `internal/protocol/gemini.go`、`internal/protocol/gemini_stream.go`；Modify `internal/protocol/convert.go`；Test Create `internal/protocol/gemini_audit_test.go`。
**输入/输出：** 仅注册Gemini，消费T01接口；RequestOptions.Model/Stream来自实际wire model与已验证模式，不是URL路由ID。
- [ ] 红测 `TestGeminiCodecToolsAndFinish`：systemInstruction/contents、无 ID 调用的稳定名称/顺序关联，歧义失败；candidateCount仅1；finish/block后只容许 usage 尾部，干净 EOF 才成功。
- [ ] 红测 `TestGeminiCodecRejectsForeignSemantics`：无跳签名 sentinel、无 CodeAssist wrapper；交错工具不能表达则失败；未知 safety/生成控制不得被 consumed 吞掉。
- [ ] Run `go test ./internal/protocol -run '^TestGeminiCodec' -count=1`；RED：缺 codec/过宽尾部；GREEN：分片与 terminal 正确。
- [ ] 删除参考文件中 CodeAssist 实现及分支；保留纯五协议所需 helpers；不添加 Google 客户端身份。
- [ ] Diff不涉及URL拼接（T12）或discovery。

### T05：Ollama codec/NDJSON

**依赖：** T04。**Files：** Create `internal/protocol/ollama.go`；Modify `internal/protocol/convert.go`；Test Create `internal/protocol/ollama_audit_test.go`、`internal/protocol/request_matrix_test.go`、`internal/protocol/response_test.go`。
**输入/输出：** 注册Ollama，消费T01接口；默认stream=true，done:true终止，eval/prompt_eval观测保持原生语义。
- [ ] 红测 `TestOllamaCodecNDJSON`：工具对象精确数字、关联、任意字节分片、done缺失/重复/后业务数据均失败；未知 options 不静默丢弃。
- [ ] Run `go test ./internal/protocol -count=1`；RED：缺最后 codec/同协议旁路；GREEN：五 codec 与有限拒绝全部通过。
- [ ] 选择性移植参考请求/响应测试，只保留五协议、调整旧有损预期；不把 converter 自洽测试当产品矩阵。
- [ ] Diff 只完成第五 codec 与共享注册；不开放 /api/tags 或无凭据模式。

### T06：可读写、可编译的 v6 配置契约

**依赖：** T01；可与T02–05无共享文件并行。**Files：** Modify `internal/credentials/router.go`、`internal/credentials/router_policy.go`、`internal/credentials/router_groups.go`；Test Create `internal/credentials/router_v6_test.go`。
**输入/输出：** RouterVersionCurrent=6；RouterProvider 新增 `Protocol protocol.ID`（json protocol）；ParseRouter/ParseRouterForLoad 与 MarshalJSON/UnmarshalJSON 保留现有签名。
- [ ] 红测 `TestRouterV6Shape`：v6每项protocol必填规范串；v1–5出现protocol拒绝，合法旧provider仅加载补Chat；空文档版本6；alias/null/未知字段拒绝。
- [ ] Run `go test ./internal/credentials -run '^TestRouterV6Shape$' -count=1`；RED：v6拒读/缺门；GREEN：严格读写与旧输入区分。
- [ ] EmptyRouter 新建只给 v6；旧格式回归夹具显式保留原版本，不靠 EmptyRouter 假造历史；同步自定义 provider 序列化，不把迁移补值写回旧版本。
- [ ] 预设仅Chat；非Chat preset:null、显式base、无thinking_style/quantizations；不修改账户 schema。
- [ ] 旧v5转换目的版本在本任务固定为5，不只改Current；严格shape/候选/编译为同一交付。

**同一配置交付的转换/保存候选：**

**Files：** Create `internal/credentials/router_v6.go`；Modify `internal/credentials/router_convert.go`、`internal/credentials/router_candidate.go`；Test Create `internal/credentials/router_v6_conversion_test.go`。
**输入/输出：** `ConvertRouterToV6(RouterDocument)(RouterDocument,error)` 只接合法v5/幂等v6；现有 `ConvertRouterToV5(doc,current,now)` 明确输出5；BuildRouterCandidate签名不变、只写6。
- [ ] 红测 `TestRouterV6PureConversion`：只改version/protocol；route顺序、attempts、TTL、model、auth、pin/schedule事实不变；原输入不被修改。
- [ ] 红测 `TestRouterV6CandidateKeepsAuth`：keep/退休ID/revision规则不松；协议改变不继承不合法Chat-only字段，明确拒绝而不是删掉。
- [ ] Run `go test ./internal/credentials -run '^TestRouterV6(PureConversion|Candidate)' -count=1`；RED：转换不存在/旧Current误跳；GREEN：v1–4→5→6与v5→6分层正确。
- [ ] v1–4继续原报告from_version=1–4；不创建from_version=5报告；Diff不做磁盘I/O升级。

**同一配置交付的编译投影/目标身份：**

**Files：** Modify `internal/configured/routing_graph.go`、`internal/configured/revision.go`、`internal/app/router_view.go`；Test Create `internal/configured/protocol_test.go`、`internal/app/protocol_view_test.go`。
**输入/输出：** 保留CompileGraph/compileRouterDocument/SameTarget签名；添加 `configured.ProtocolForAPI(string)(protocol.ID,bool)`、`APIForProtocol(protocol.ID)(string,bool)`，仅唯一双向只读映射。
- [ ] 红测 `TestProtocolGraphMixedCandidates`：同公共模型混合五API可编译，不再要求全同API；未知API拒绝；models.upstream缺省回退不变。
- [ ] 红测 `TestProtocolTargetFence`：只改protocol即SameTarget=false、private/public相关revision变化；显示名等无关变更不假定改变真实目标。
- [ ] Run `go test ./internal/configured ./internal/app -run '^TestProtocol(Graph|Target|View)' -count=1`；RED：硬编码Chat/混合API拒绝；GREEN：目标与投影一致。
- [ ] 原公共模型能力/route-policy仍为权威；不加协议路由图，base校验不放宽；Diff不改session锁顺序。
- [ ] 交付检查：`go test ./internal/credentials ./internal/configured ./internal/app -run '^(TestRouterV6.*|TestProtocol(Graph|Target|View).*)$' -count=1`；RED为旧版本/硬编码Chat，GREEN必须从严格v6文件经候选编译得到混合协议图，不能只交schema而留编译接线缺口。

### T07：迁移专用 selection 的私有一致快照读取

**依赖：** 无；thinker已裁定的store-owned只读数据边界，可与协议/配置任务并行。
**Files：** Create `internal/store/migration_selection.go`；Modify `internal/store/sqlite.go`（仅复用快照/同连接校验所需的窄内部接线）；Test Create `internal/store/migration_selection_test.go`，Reuse `internal/store/preflight_snapshot_test.go` 与各schema fixture。
**输入/输出：** 新增 `ReadEndpointSelectionsForMigration(ctx context.Context,path string,endpointIDs []string)(map[string]EndpointSelection,error)`；返回拥有值副本的请求endpoint集合，不导出通用Store/sql.DB，也不接收配置或决定provider有效性。
- 已核对owner：`acquireConsistentPreflightSnapshot`、`preflightSuffixes`、`readOnlyDSN` 在sqlite.go；`inspectSchema(ctx,schemaQueryer)`、`validateSchemaSurface(ctx,schemaQueryer,int64)` 在migrations.go；`scanHotRowFor` / `hotProjection("endpoint_selection")` 在schema_hot_switch.go，现LoadEndpointSelection也用这套严格行边界；复用对应历史版本校验，不复制parser。
- [ ] 红测 `TestMigrationSelectionSnapshotVersions`：001–010逐版、最新已提交selection仅在WAL、非首provider、缺endpoint行、真缺DB且无sidecar、真正空schema0；含原SQLite允许但非精确0600的历史文件权限；读取后DB及wal/shm/journal的存在集合、inode/mtime/权限/内容完全不变。
- [ ] 红测 `TestMigrationSelectionSnapshotFailClosed`：过新/损坏/缺表或ledger/非法行、缺DB但有sidecar、取消、连续不稳定快照、关闭或清理失败均返回error、不得返回可用map；不调用Open/applyPending/checkpoint/recovery，不以immutable跳过WAL。
- [ ] Run `go test ./internal/store -run '^TestMigrationSelectionSnapshot' -count=1`；RED：窄入口不存在或原preflight的缺库/取消/清理语义不足；GREEN：已验证同一私有副本的真实selection且源不变。
- [ ] 复用整组DB/-wal/-shm/-journal拷贝、稳定性检测及原16次有界重取；只在同一副本上开一个readOnlyDSN连接完成schema/ledger/数据校验与选择读取，所有handle关闭且workspace安全清理后才成功。
- [ ] 源路径/sidecar沿用现SQLite安全路径及state/平台私有边界，不chmod、touch或修复源；不能给历史DB套VerifyPrivateFile的精确0600要求。私有副本仍用NewPreflightWorkspace/copyFile原策略；快照观察纳入权限变化，缺主库时检查全部sidecar并确认稳定缺失，不能沿用preflight的os.Stat缺库直接成功。
- [ ] ctx传入拷贝/重取/SQL读取可取消边界，失败仍清理；非协作写入受既有快照检测能力限制，不宣称文件系统原子快照。真实迁移由CLI持有用户实例锁→state锁提供停Core前提。
- [ ] Diff仅此数据读取交付；SQLite schema/ledger与原数据库、accounts一字节不写，不新增migration。

### T08：启动 v1–5→v6 升级事务（含报告屏障）

**依赖：** T06。**Files：** Modify `internal/credentials/router_convert.go`；Test Create `internal/credentials/router_report_recovery_test.go`。
**输入/输出：** 保留WriteConversionReport/ReadConversionReport签名；新增 `EnsureConversionReport(dir string,r ConversionReport) error` 由本事务在router提交前调用，并供T09复用。
- [ ] 红测 `TestRouterReportRetryIdentity`：相同语义复用原converted_at和原字节并同步；差异/损坏/符号链接/不安全权限拒绝、不覆盖。
- [ ] Run `go test ./internal/credentials -run '^TestRouterReportRetryIdentity$' -count=1`；RED：缺幂等比较；GREEN：一致重试可恢复，冲突fail-closed。
- [ ] 复用现有private file/atomic write；只比较旧报告字段的语义，不扩schema、不创建v5协议报告。
- [ ] Diff仅报告写屏障与回归，不迁移真实文件。

**同一启动事务的备份/原子提交/ready接线：**

**Files：** Modify `internal/app/router_upgrade.go`、`internal/app/serve.go`；Test Create `internal/app/router_v6_upgrade_test.go`，Modify `internal/app/router_upgrade_startup_test.go`。
**输入/输出：** upgradeRouterDocument增加最后参数 `validate func(credentials.RouterDocument) error`；serve传现有compileRouterDocument验证回调；返回(bool,error)仍区分是否提交，沿用AccountWriteResult持久性错误事实。
- [ ] 红测 `TestRouterV6UpgradeInterruptions`：v1–4先5再6，v5只补协议；原始字节摘要备份命名/0600、安全父目录、一致备份复用并sync，不同内容/unsafe/symlink停止。
- [ ] 同测注入备份后/报告后/原子替换前/替换后sync失败：提交前原件不变，提交后明确已提交及持久性状态；重启不回备份、不重放；v6重启零重写/零新pin。
- [ ] Run `go test ./internal/app -run '^TestRouterV6Upgrade' -count=1`；RED：缺compile验证/报告顺序/新版本升级；GREEN：首view/ready前完成屏障。
- [ ] 更新upgrade现有所有测试调用以提供纯校验回调；无报告v5不造报告，有报告v5原字节不动；损坏v6不自动恢复接流量。
- [ ] Diff只升级事务与startup接线；不碰SQLite010、真实state或自动升级机制。
- [ ] 同任务最终聚焦：`go test ./internal/credentials ./internal/app -run '^(TestRouterReportRetryIdentity|TestRouterV6Upgrade.*)$' -count=1`；报告setup与真正启动事务须一起GREEN，不单独交一个未使用的写报告helper。

### T09：schema3 migrate 的 v6 提交/中断续跑与 init

**依赖：** T06配置、T07快照、T08报告/备份；D1已由thinker选A裁定，无新增范围或真实迁移授权。
**Files：** Modify `internal/app/migrate.go`、`internal/app/run.go`、`internal/credentials/router.go`；Test Create `internal/app/router_v6_writers_test.go`、`internal/app/router_v6_migrate_recovery_test.go`，Modify `internal/app/c5_migrate_test.go`（受writer seam签名影响的原回归）。
**输入/输出：** 保留CLI与migrationRoutersEqual完整语义比较；消费T07的map[string]store.EndpointSelection，按原providerSupportsRouterModel过滤后构造map[string]string current交T06 ConvertRouterToV5，再ConvertRouterToV6；过期provider可过滤，读取错误不能变空current。新增 `WriteMigrationConfigContext(ctx context.Context,path string,raw []byte)(AccountWriteResult,error)` 直接复用writeAccountsAtomic；旧WriteMigrationConfig wrapper保留给旧调用，CLI与其migrationConfigWrite seam改用 `func(context.Context,string,[]byte)(credentials.AccountWriteResult,error)`，不再丢Committed/Warnings。
- [ ] 红测 `TestRouterV6NewWriters`：init空v6；从schema3/accounts构造原语义v1候选C1（明确Version=1，不误用已改为6的EmptyRouter），以真实current经C1→5→6得C6，严格/可编译验证后才允许任何提交。current按原转换过滤失效provider，不制造pin，不改DB。
- [ ] 红测 `TestRouterV6MigrateAdmission`：只接受router不存在、严格合法v1完整语义等C1、严格合法v6完整语义等C6；其他版本/数值精度/数组顺序/凭据/正文差异全部拒绝。不能放宽migrationRoutersEqual，也不能先转换任意现场后以结果相似准入。
- [ ] 红测 `TestRouterV6MigrateRecovery`：用户实例锁→state锁贯穿读取/校验/备份/提交，锁失败不自动停Core；覆盖非首provider及WAL最新current，001–010源集合/元信息/数据不变；accounts不写。
- [ ] 实现固定顺序：全部校验→原TOML.schema3.bak与存在accounts.v1.bak创建/验证/sync→仅替换匹配v1时备份其实际原字节为router.json.v1-摘要.bak并sync→from_version=1匹配报告安全写/复用→原子提交C6并确认router/report持久性→最后schema4 TOML。不存在router不伪造router备份。
- [ ] 耐久确认复用原migrationBackup/syncMigrationBackup的文件与父目录同步owner，不另建持久性框架；report的EnsureConversionReport须把atomic writer的目录sync warning当未确认并返回安全错误，不能因rename已到达就返回持久成功。
- [ ] 对匹配v6现场只续跑：验证原TOML/accounts备份及已有相关router备份、匹配报告，不rewrite router或更新时间；报告缺失/损坏/冲突均停止。备份若含旧v1原件须严格等C1且摘要/内容匹配；无旧router的迁移不要求凭空存在v1备份。
- [ ] 注入每个备份/报告/rename/sync前后中断与冲突；router rename后目录sync warning/失败必须报告“已提交、持久性未确认”，保留schema3config，重试匹配v6重新sync router/report后继续；TOML自己的Committed/Warnings也必须准确报告，不能当未提交重写或声称持久成功。
- [ ] Run `go test ./internal/app -run '^TestRouterV6(NewWriters|MigrateAdmission|MigrateRecovery)$' -count=1`；RED：旧writer/无current/错误准入或丢提交事实；GREEN：全部合法中断点可续跑，冲突fail-closed、v6续跑零router重写。
- [ ] 报告复用保持原时间/原字节，数值用UseNumber/RawMessage；schema3+v6续跑缺报告须停，与已完成schema4+v6正常启动的报告可用性边界严格区分。
- [ ] Diff只已裁定迁移实现与init集成；不修改SQLite001–010、真实state或accounts，不新增通用migration框架。

### T10：格式身份的现有 describe/manifest 链

**依赖：** T06。**Files：** Modify `internal/credentials/format_identity.go`；Test Modify `internal/credentials/format_identity_test.go`，Create `internal/app/protocol_format_test.go`、`internal/coreruntime/protocol_format_test.go`，Modify `internal/lifecycle/format_contract_test.go`。
**输入/输出：** FormatIdentity()返回router-json-v6；已有lifecycleFormatSet/runtimeFormats直接消费，无新manifest类型。
- [ ] 红测 `TestV6FormatIdentityChain` / `TestV6FormatCompatibility`：build/supervise describe、FormatSet、Core/app runtime manifest读出一致6；旧RouterJSON集合不兼容；pairing空仍拒绝update。
- [ ] Run `go test ./internal/credentials ./internal/lifecycle ./internal/app ./internal/coreruntime -run 'Test(V6Format|FormatIdentity|FormatContract)' -count=1`；RED：旧identity；GREEN：整个既有链一致。
- [ ] 相关声明从构建describe派生，不批量替换刻意模拟旧版本的测试；T21核对Rust消费者，T27核对打包脚本，无新验收系统。
- [ ] Diff不修改其他format、不新增verified pairing；编译成功不等于升级已验证。

### T11：原生入站安全/结构与续接分类

**依赖：** T01–05；与T06在configured不同文件，可并行。**Files：** Modify `internal/configured/path.go`、`internal/configured/graph.go`、`internal/control/auth.go`；Create `internal/app/data_auth.go`；Test Create `internal/configured/protocol_path_test.go`、`internal/app/protocol_auth_test.go`、`internal/control/native_auth_test.go`。
**输入/输出：** RequestContext新增 `Protocol protocol.ID; Stream bool`，原EndpointID/Resource保留；DataResource签名不变；新增 `dataCredential(header http.Header,rc configured.RequestContext)(string,bool)` 由T18调用。
- [ ] 红测 `TestProtocolRawPaths`：精确六个生成路径、Gemini route regex/唯一alt=sse；拒绝percent别名、点/空段、反斜线、尾斜线、额外/重复query及query key；models原路径不变。
- [ ] 红测 `TestProtocolDataCredentialCarriers`：三头大小写无关全收集，重复/逗号/空/混合即拒；原生key只对应data入口，错误路径/models不得忽略原生头后降级Bearer；control真实拒绝由下面共享owner测试，不拿dataCredential单测代替。
- [ ] 保留 `control.bearerToken(h http.Header)(string,bool)` 签名；先遍历原始header map的全部键，用strings.EqualFold检测x-api-key或x-goog-api-key，任一存在即拒绝（包括空值/零长度slice、重复、不同大小写键及与正确Bearer并存），再执行原单Bearer格式/恒定时间比较边界；错误不带头值。无需新增导出auth框架，也不在snapshot两个分支复制检查。
- [ ] 红测 `TestControlNativeCredentialRejection`：普通GET snapshot、PUT config及privacy GET/PUT/POST路由均以正确control Bearer混入两原生头单独/同时/大小写变体/空/重复构造，断言401、计数body.Read=0、ConfigurationAPI.Put/PrivacyAPI调用=0、mutation admission回调=0；只带正确Bearer仍通过原边界。直接用http.Header map保留不同大小写与零值，不能让Header.Set先规范化吞掉用例。
- [ ] Run `go test ./internal/configured ./internal/app -run '^TestProtocol(RawPaths|DataCredential)' -count=1`；RED：新路径/承载缺失；GREEN：有限路径+唯一承载。
- [ ] 不用ServeMux或URL.Path清理；不读body、不比较provider/control key；恒定时间data-token比较由T18沿用。
- [ ] control/auth.go是现实际认证边界，普通与privacy分支在任何body读取或mutation前调用它；用真实Handler/WithPrivacy证明两个调用点均生效。dataCredential仍允许已批准的原生data-key替代，禁止把control helper引入data处理。

**同一入站交付的原生body与续接结构：**

**Files：** Create `internal/gateway/native_request.go`；Modify `internal/gateway/validate.go`、`internal/gateway/request.go`；Test Create `internal/gateway/native_request_test.go`。
**输入/输出：** ValidatedRequest新增Protocol，沿用已有 `Stream bool`；`ValidateNativeRequest(configured.RequestContext,[]byte)(ValidatedRequest,error)`；原ValidateRequest仍Chatraw。Stream在此一次确定：Gemini取已验证RequestContext.Stream，其他协议取原生body与协议默认（Ollama默认true，其余默认false）；Model存路由ID，Body存原始字节，TurnKind沿用字符串值。
- [ ] 红测 `TestNativeRequestShapeAndTurn`：五协议route/默认stream；Gemini禁止body model/stream；严格UTF8/Unicode/重复键/深度/对象root；Messages必需max_tokens结构；route无效固定错误。
- [ ] 红测 `TestNativeToolContinuation`：末尾纯工具结果即continuation；同容器新用户文本+结果即new_turn；孤儿/重复/冲突/歧义ID拒绝；不从response ID/user/metadata推session。
- [ ] Run `go test ./internal/gateway -run '^TestNative(Request|ToolContinuation)' -count=1`；RED：新接口缺失/分类错误；GREEN：只提取结构与路由事实。
- [ ] Chat不先完整DecodeRequest，保留空/坏JSON arguments string；可覆盖参数不在选目标前完整类型映射；新增禁止内容在有限原生审计处拒绝。
- [ ] Diff无凭据、选路或HTTP发送，不引入第二份对话存储。
- [ ] 本交付检查 `go test ./internal/configured ./internal/gateway ./internal/app ./internal/control -run '^Test(Protocol(RawPaths|DataCredential).*|Native(Request|ToolContinuation).*|ControlNativeCredentialRejection)$' -count=1`；Expected RED包括control正确Bearer混原生头被旧helper接受，GREEN须路径/承载/body及普通/隐私control共享边界一起通过；data HTTP接线仍由T18完成。

### T12：候选有效值→五协议最终上游请求

**依赖：** T06、T11。**Files：** Create `internal/gateway/native_selected.go`；Modify `internal/gateway/request.go`、`internal/upstream/assemble.go`；Test Create `internal/gateway/native_selected_test.go`。
**输入/输出：** 原ValidateSelectedRequest/ValidateSelectedRequestPolicy签名不变；返回目标native json.RawMessage但不把它当模式载体，消费T11的req.Stream；Gemini DecodeRequest的RequestOptions.Stream明确取req.Stream，解码所得Request.Stream及目标编码都保持该值。Chatraw用既有AssembleBody；其他路径按provider→model→endpoint覆盖有效参数后消费T01 DecodeRequest/EncodeRequest；原“stream由Router管理、配置覆盖不得改stream”边界保持。
- [ ] 红测 `TestSelectedNativeChatRawCompatibility`：arguments为空/非法/半JSON字符串原样；temperature已允许raw任意值、reasoning_effort:null、数值9007199254740993及十进制精度保留。
- [ ] 同测max_tokens:"client-invalid"覆盖65536：实际limit393216通过、32768拒绝；stream_options原非法但有效覆盖合法通过，反之拒绝；不能先套广告min limit。
- [ ] 红测 `TestSelectedNativeExactness`：有效值不可表示、未知嵌套/多模态/内置工具/签名无证明→unsupported_feature；跨入Messages缺上限用实际配置，仍缺/越界拒绝；不修复工具Args。
- [ ] Run `go test ./internal/gateway ./internal/upstream -run '^TestSelectedNative' -count=1`；RED：raw回归/跨协议缺失；GREEN：只校验本候选真正有效值。
- [ ] Policy检查仅endpoint可独立判断的约束，不借暂不可用账户限额拒绝续接；Chat-only thinking/precision不散到其他目标；Diff不改变session决策。

**同一候选装配交付的 URL/认证/最终验证：**

**Files：** Create `internal/upstream/native.go`；Modify `internal/upstream/assemble.go`、`internal/upstream/prepare.go`；Test Create `internal/upstream/native_target_test.go`。
**输入/输出：** 新增 `PrepareNativeRequest(route configured.Route,assembled json.RawMessage,stream bool,credential,sessionHMAC string)(PreparedRequest,error)`；stream是显式只读输入，原PreparedRequest字段保留。原 `PrepareRequest(route configured.Route,assembled json.RawMessage,credential,sessionHMAC string)(PreparedRequest,error)` 仅作Chat兼容wrapper：按旧bodyStream规则取mode再委托新函数，不支持用该wrapper准备Gemini或其他原生目标；现doctor.go旧Chat调用无须改。
- 新函数按route.API消费T06映射，以显式stream决定Gemini的generateContent或streamGenerateContent?alt=sse、Accept与ExpectedStream；不从Gemini body猜mode/填默认false，不往Gemini body塞stream。其他目标body中的原生stream必须与该bool相符（Ollama非流必须编码false），不允许body重解析覆盖冻结值；Chatraw原字节/原stream默认契约保留。
- `ValidateNativeBody(id protocol.ID,body json.RawMessage,stream bool) error` 在T19脱敏后仍消费同一冻结bool，只验证最终body结构/模式一致性，不返回或修改mode。PrepareNativeRequest、该验证函数及decoder参数均由T12定义一次，T18/T19只消费。
- [ ] 红测 `TestNativeTargetURLAndHeaders`：五base/追加路径/流方法/认证头准确；Messages版本固定；Gemini仅一个models/前缀、UTF8单段逐字节unreserved编码，冒号/?/#/%不能逃逸方法/路径。
- [ ] 红测 `TestNativeTargetNoLeakOrRedirect`：只该候选key、无本地三token/session/Cookie/Origin/routing/X-ModelRouter-*；Chat模板header仅Chat；不复制客户端版本/beta，不跟Location。
- [ ] 红测 `TestNativeTargetFrozenStreamMode`：同一无stream的Gemini body分别用false/true得到精确的两方法/唯一alt=sse、JSON/SSE Accept与ExpectedStream；wrapper仅保留Chat；body型协议mode不一致、Gemini夹带stream均拒绝，候选覆写不得改变bool。
- [ ] Run `go test ./internal/upstream -run '^TestNativeTarget' -count=1`；RED：硬编码Chat目标；GREEN：保存配置唯一origin，最终body/stream/mode/尺寸合法。
- [ ] 非Gemini型号只body；Ollama仍显式Bearer；Chat保留既有模板HMAC/precision逻辑；不新增HTTP client，outbound库存不变。
- [ ] Diff为目标装配，不做选路/重试/自动探测。
- [ ] 同任务交付检查 `go test ./internal/gateway ./internal/upstream -run '^Test(SelectedNative.*|NativeTarget.*)$' -count=1`；不能只转换body而漏URL/认证/最终验证；整体不负责transport调用。

### T13：有限原生失败分类

**依赖：** T06、T01–05。**Files：** Create `internal/upstream/native_failure.go`；Modify `internal/upstream/failure.go`；Test Create `internal/upstream/native_failure_test.go`。
**输入/输出：** 保留NewFailureClassifier/ReadHTTPFailure/ClassifyErrorEnvelope签名，classifier从ProviderSpec.API获取协议；新增有限原生ErrorEnvelopeKind值，不保存诊断正文。
- [ ] 红测 `TestNativeFailureFiniteEvidence`：协议已知认证/限额/能力类别与request/content/context veto；普通400/422/未知厂商字段不凭文本猜fallback；HTTP200 error保留实际200。
- [ ] 红测 `TestNativeFailureCompleteBodyBarrier`：64 KiB内完整拒绝才分类，超限/截断不能用前缀授权fallback；诊断/凭据不进入安全ErrorInfo。
- [ ] Run `go test ./internal/upstream -run '^TestNativeFailure' -count=1`；RED：仅Chat形状；GREEN：有限证据与既有CanFallback矩阵不变。
- [ ] 不加vendor注册框架；Chat旧context/thinking错误映射回归保留；Diff不动health计数。

### T14：原生语义槽的冻结隐私 Prepared

**依赖：** T01–05。**Files：** Create `internal/privacy/native_paths.go`；Modify `internal/privacy/json_walk.go`、`internal/privacy/json_paths.go`；Test Create `internal/privacy/native_paths_test.go`。
**输入/输出：** 新增内部 `collectProtocolTexts(protocol.ID,[]byte)([]string,error)` / `transformProtocolTexts(protocol.ID,[]byte,[]string)([]byte,error)`；原Chat collect/transform入口保留并复用。
- [ ] 红测 `TestNativePrivacyPaths`：Responses input/instructions、Messages system/blocks、Gemini systemInstruction/contents、Ollama messages/tools文本扫描；协议ID/函数名/计数不改。
- [ ] 同测工具业务键signature/model不被误跳；schema键/enum/const/default按原角色规则；Chat坏arguments内层回滚后整串扫描，不拒绝也不漏原字节。
- [ ] Run `go test ./internal/privacy -run '^TestNativePrivacyPaths$' -count=1`；RED：现Chat路径漏槽；GREEN：每协议原生槽与原Chat一致精确。
- [ ] 以明确协议路径角色匹配，不做不可信字段回调/通用JSON重写框架；原生签名块不能绕过已批准fail-closed条件。
- [ ] Diff不改模型/匹配策略、token store或新持久化内容。

**同一隐私输入交付的 Service/Engine 接线：**

**Files：** Modify `internal/privacy/engine.go`、`internal/privacy/service.go`；Test Create `internal/privacy/native_prepare_test.go`。
**输入/输出：** `(*Engine).MaskProtocolJSON(ctx context.Context,p Policy,scope Scope,id protocol.ID,body json.RawMessage,priority Priority)(*Prepared,error)`；`(*Service).PrepareProtocol(ctx context.Context,p Policy,meta RequestMeta,id protocol.ID,body json.RawMessage)(*Prepared,error)`；旧MaskJSON/Prepare委托Chat。
- [ ] 红测 `TestNativePrivacyPreparedPolicy`：同冻结policy/请求scope、provider本地例外、fail-closed、最终有界body；close幂等、恢复映射只属于本Prepared；关闭或取消不返回假成功。
- [ ] Run `go test ./internal/privacy -run '^TestNativePrivacyPreparedPolicy$' -count=1`；RED：无协议入口/原生漏扫；GREEN：原Service资源/错误/模型wait口径保留。
- [ ] 内部仅给原engine的collect/transform选择本任务profile，不复制Service生命周期或Prepared；签名覆盖内容若需更改必须拒绝。
- [ ] Diff不新增全局缓存/新隐私journal，实际attempt释放由T19接线。
- [ ] Run `go test ./internal/privacy -run '^TestNativePrivacy' -count=1`；路径profile与真实Service.PrepareProtocol同一diff验收，不交一个未被engine调用的scanner。

### T15：标准事件的恢复与通道隔离

**依赖：** T01、T14。**Files：** Create `internal/gateway/native_restore.go`；Test Create `internal/gateway/native_restore_test.go`。
**输入/输出：** 内部 `newNativeRestore(*privacy.Restorer)*nativeRestore`；`push(protocol.Event)([]protocol.Event,error)` / `finish()([]protocol.Event,error)`；沿用privacy.ChannelKey，将ItemIndex/工具Index映射到独立通道，不新建store。
- [ ] 红测 `TestNativeRestoreIsolationAndBounds`：占位符跨网络块/帧/参数delta恢复；工具A/B、itemA/B、text/reasoning不拼尾；嵌套JSON引号正确；Chat参数仍允许非JSON字符串。
- [ ] 同测128/129通道、256KiB尾部、512KiB输出块、2MiB活动表示及恢复扩张；异常不flush成功尾，不靠拆坏工具对象规避单帧限额。
- [ ] Run `go test ./internal/gateway -run '^TestNativeRestoreIsolationAndBounds$' -count=1`；RED：无事件恢复层；GREEN：隔离且fail-closed。
- [ ] 工具对象仅在目标确需时有界累积；只有写成功后的restored计数确认交付；保留旧privacy_restore.go原Chat通路。
- [ ] Diff为恢复适配，不持有网络读取或后台goroutine。

### T16：普通响应 relay 与原生观察

**依赖：** T01–05、T12–13、T15。**Files：** Create `internal/gateway/native_relay.go`；Modify `internal/gateway/relay.go`、`internal/responsemodel/observation.go`；Test Create `internal/gateway/native_relay_test.go`、`internal/responsemodel/native_test.go`。
**输入/输出：** RelayOptions增加 `ClientProtocol, UpstreamProtocol protocol.ID`；RelayResult增加 `Usage *usage.Observation`，RawUsage仅保留旧Chat兼容；Observation新增 `ObserveNative(protocol.ID,json.RawMessage)`，ObserveJSON仍Chat委托。
- [ ] 红测 `TestNativeRelayJSON`：shape验证→原生usage/model→标准Response→恢复→客户端EncodeResponse→CommitGate；Content-Type/mode错、error/failed或响应不可表达不得编码成功。
- [ ] 红测 `TestNativeResponseModelObservation`：Responses嵌套response.model、Messages message.model、Gemini modelVersion、Chat/Ollama model；后续声明/冲突/错型/256界限；错误envelope不作声明。
- [ ] Run `go test ./internal/gateway ./internal/responsemodel -run '^TestNative(RelayJSON|ResponseModel)' -count=1`；RED：无原生relay/观察；GREEN：unknown/invalid usage正文仍成功，型号不拿配置补齐。
- [ ] 复用relayRun计时/commit/安全头/错误状态；Chat→Chat保留旧raw转换恢复与错误行为，同时输出原生事实；32MiB原生/恢复后均检查。
- [ ] Diff不改attempt编排或持久字段；普通响应完整且可写后才commit。

### T17：流式 relay、commit 与取消（单独生命周期关注）

**依赖：** T16。**Files：** Create `internal/gateway/native_stream.go`；Modify `internal/gateway/native_relay.go`；Test Create `internal/gateway/native_stream_test.go`。
**输入/输出：** Relay原签名不变；复用T01 Decoder/Encoder/MergeNative、T15恢复及T16 ObserveNative/RelayResult，返回现有TerminalState/BusinessSuccess。
- [ ] 红测 `TestNativeStreamCommitAndCancel`：逐字节四SSE/NDJSON；首可写验证客户端帧经CommitGate，created/role/comment不产生TTFT或业务成功；取消阻断读/恢复/write/transport。
- [ ] 红测 `TestNativeStreamTerminals`：DONE/message_stop/Responses合法终态/Ollama done/Gemini finish+cleanEOF；空流/截断/错误后数据/重复终止/非法UTF8/未知typed事件失败，绝不补success terminal。
- [ ] Run `go test ./internal/gateway -run '^TestNativeStream' -count=1`；RED：只Chat SSE；GREEN：commit前固定原生错误、commit后仅原生error或abort，实际UpstreamStatus不变。
- [ ] close每body恰一次、沿用idle/write/total/deadline，不建立独立流任务；所有恢复后frame≤1MiB、合计业务累积≤32MiB。
- [ ] Diff只流处理；不把一次局部检查升级为额外最终审阅轮。

### T18：session/HTTP 原生协议准入接线

**依赖：** T06、T08、T11–13。**Files：** Modify `internal/session/router.go`、`internal/session/failover.go`；Test Create `internal/session/protocol_test.go`。
**输入/输出：** RequestSelection新增 `ClientProtocol protocol.ID`，Begin从ValidatedRequest.Protocol复制；沿用其私有failover.original保存T11的ValidatedRequest副本（含Stream），不新增RequestSelection.Stream。AttemptLease新增 `Stream bool`，BeginAttempt每次从冻结original.Stream赋值；首候选即使复用sel.Body，也不能从body恢复mode。Begin/BeginAttempt/AttemptAllowed/AttemptTargetAllowed签名保留，Body仍目标native。
- [ ] 红测 `TestProtocolSessionFreezeAndContinuation`：同session换协议仍同HMAC/route；tool-only continuation绑定、混合文本新轮、TTL/失败后跟随/置顶排程只影响允许轮次；每候选从original重装配。
- [ ] 红测 `TestProtocolSessionLocalFailure`：后候选不可转换在StartAttempt/transport前终止，无新增实际发送、无冷却跳过，不抹早前attempt用量；协议/base/key/model变更被SameTarget围栏拒绝。
- [ ] 红测 `TestProtocolSessionStreamFreeze`：Gemini普通/流两种准入（body均无stream），Begin后改变调用者原request变量或配置/候选协议不得影响original.Stream；首lease与HTTP拒绝后的不同协议lease始终相同bool，不能由目标默认或后候选body改变。内存选择/lease测试fixture明确提供真实Stream值，不新增持久字段。
- [ ] Run `go test ./internal/session -run '^TestProtocolSession' -count=1`；RED：协议信息丢失/新边界不覆盖；GREEN：候选与发送预算仍原权威。
- [ ] 无新增session持久字段；无可靠签名来源证明则拒绝，不拿本轮配置反推历史来源；Diff不调整锁序或网络生命周期。

**同一准入交付的 HTTP/安全错误接线：**

**Files：** Modify `internal/app/serve.go`、`internal/app/dispatch.go`、`internal/app/data_auth.go`；Test Create `internal/app/protocol_edge_test.go`。
**输入/输出：** serveConfigured使用T11安全路径识别+dataCredential；DispatchRequest签名保留，调用T11的ValidateNativeRequest并把原Stream传给session.Begin，不能在dispatch再猜默认；旧validate seam签名不变且仅旧Chat使用。新增内部 `writeProtocolDataError(w http.ResponseWriter,id protocol.ID,status int,code,message string)` 消费T01 EncodeError；control共享拒绝已由T11 auth.go负责，本任务不重复修改它或误用到data路径。
- [ ] 红测 `TestProtocolHTTPAdmission`：正确方法/404未知route/405/Content-Type、Messages版本及beta拒绝；认证失败读body次数=0；models仍Bearer/形状原样，health仍原免认证边界。
- [ ] 同测Host/Origin严格；错入口原生key不能降级、无secret echo；新入口沿用header/body/queue/drain界限与原process-root取消连接，不新增CORS。
- [ ] Run `go test ./internal/app -run '^TestProtocolHTTPAdmission$' -count=1`；RED：只Chat入口/认证；GREEN：安全原生错误线格式，不伪造HTTP200。
- [ ] 移除仅Chat的singlePrivacyChoice前置误判，替换为T11/T12的已验证单候选约束；d.fail按当前客户端协议编码，不能读body猜auth。
- [ ] 与T08串行编辑serve、与T19串行编辑dispatch；Diff不改真实发送屏障。
- [ ] 同交付依赖有限原生failure与已完成serve升级接线；Run `go test ./internal/session ./internal/app -run '^TestProtocol(Session.*|HTTPAdmission)$' -count=1`；GREEN为session正确保留客户端协议且真实edge认证后读body/返回对应错误，不只交一个未消费字段。

### T19：attempt 派发/Prepared/usage 完成接线

**依赖：** T12、T14、T17–18。**Files：** Modify `internal/app/failover_dispatch.go`、`internal/app/dispatch_privacy.go`、`internal/app/dispatch.go`；Test Create `internal/app/protocol_dispatch_test.go`；Test Modify `internal/app/dispatch_privacy_test.go`、`internal/app/failover_dispatch_test.go`、`internal/app/recovery_dispatch_test.go`（现prepare seam调用者）。
**输入/输出：** `(*Dispatcher).preparePrivacy(ctx context.Context,sel *session.RequestSelection,url string,id protocol.ID,body json.RawMessage)(json.RawMessage,*privacy.Restorer,error)` 调用T14；relay options取sel.ClientProtocol及lease.Route的T06映射；attemptOutcome/completionForRequest优先T16 Usage，旧Chat测试seam无Usage时才NormalizeChat(RawUsage)。
- 将现 `seams.prepare` 与 `Dispatcher.prepare` 统一改为 `func(configured.Route,json.RawMessage,bool,string,string)(upstream.PreparedRequest,error)`，默认绑定T12 PrepareNativeRequest；runFailover调用为 `d.prepare(lease.Route,lease.Body,lease.Stream,key,sel.SessionHMAC)`。更新上述三个旧测试文件的prepare函数/转发实参，不能增加一个绕开生产bool的新旧seam选择器，也不能在Gemini仍调用旧Chat wrapper。
- T19把同一lease.Stream传给ValidateNativeBody；prepared.ExpectedStream必须与lease.Stream相同才允许transport，RelayOptions.ExpectedStream沿用经核对的prepared值。隐私处理、候选重试、URL/Accept/body最终校验均不能重新决定mode；body改动不覆盖冻结bool。
- [ ] 红测 `TestProtocolAttemptOwnership`：候选各自key/body/Prepared/restorer；旧响应及durable完成屏障后才释放映射，下候选不复用；journal仍一逻辑请求，最后准备目标/实际派发事实不变。
- [ ] 红测 `TestProtocolAttemptFacts`：StartAttempt在transport前、DispatchStarted只在实际调用，Usage/UpstreamStatus/ResponseModel与本attempt匹配；后候选本地失败保留更早事实。
- [ ] 红测 `TestProtocolAttemptStreamFreeze`：prepare seam分别收到Gemini普通/流正确bool，真实native prepare产生对应URL/ExpectedStream，privacy后及换协议候选仍不变；relay收到同一ExpectedStream；seam若返回不一致ExpectedStream则发送前安全失败、零transport、零额外fallback。
- [ ] Run `go test ./internal/app -run '^TestProtocolAttempt' -count=1`；RED：Chat-only privacy/usage/relay参数；GREEN：1–4预算和原commit/cancel/no-replay屏障不变。
- [ ] 生成候选body→以lease.Stream调用PrepareNativeRequest→协议槽PrepareProtocol→以同bool调用ValidateNativeBody并核对ExpectedStream→现有transport；新增函数不更改已冻结的protocol/model/凭据/mode；最终失败安全envelope与abort沿用T18。
- [ ] Diff仅接线，不能重写runFailover或移动已有durable/health锁屏障来简化实现。

### T20：协议改变的已有失效协调与发现边界

**依赖：** T06、T19。**Files：** Modify `internal/app/health_observation.go`、`internal/app/quota_auth_control.go`、`internal/app/catalog_control.go`；Test Create `internal/app/protocol_identity_test.go`。
**输入/输出：** providerHealthConfig/providerFingerprint/inferenceIdentityChanged纳入只读API对应protocol；catalogForControl原接口保留，非Chat返回现有安全unsupported类别且不resolve/probe。
- [ ] 红测 `TestProtocolIdentityInvalidation`：只改protocol也撤销冻结target/旧health身份/已有binding可用性，失效在配置commit前；失败不能保留可误归属binding；迟到响应不能复活旧cache。
- [ ] 红测 `TestProtocolDiscoveryChatOnly`：Chat显式发现保持；其他四协议cache/refresh明确unsupported、零网络调用，不新增本地/厂商模型列表。
- [ ] Run `go test ./internal/app -run '^TestProtocol(IdentityInvalidation|DiscoveryChatOnly)$' -count=1`；RED：身份遗漏/误Chat发现；GREEN：既有协调不遗漏protocol。
- [ ] 仅同步既有identity比较，不扩quota/OAuth账户schema；不把本任务当账号新能力；Diff保持原mutation门/修订检查。

### T21：control v3 版本门、快照与原生消费者契约

**依赖：** T06、T10、T20。**Files：** Modify `internal/control/configuration.go`、`internal/app/configuration_control.go`、`api/control.openapi.yaml`；Test Create `internal/control/protocol_config_test.go`、`internal/app/protocol_config_test.go`。
**输入/输出：** ConfigUpdate/ConfigDocument新增 `RouterVersion int`（router_version，必须6）；ConfigProvider新增Protocol；沿用ConfigUpdate.Providers的RouterProvider、ConfigResult和revision；不改api_version。
- [ ] 红测 `TestConfigV6WriterGate`：空providers缺router_version仍409；任一provider缺protocol亦409；错类型/非法值/未知字段严格校验；任何失败配置/凭据/binding磁盘字节均不变。
- [ ] 红测 `TestConfigV6RevisionPublication`：GET脱敏doc与published revision原子配对；旧revision/keep/退休ID/迟到发布规则保留；v6仍读旧conversion投影，损坏报告不伪造。
- [ ] Run `go test ./internal/control ./internal/app -run '^TestConfigV6' -count=1`；RED：缺门/DTO；GREEN：OpenAPI、Go shape/runtime GET/PUT一致。
- [ ] 原validateRawV5Shape旧路由门保留，可更名为含v6 envelope门；缺字段在调用ConfigurationAPI.Put及quota wrapper前结束；不得仅在BuildRouterCandidate才挡。
- [ ] 本任务一起完成快照Go/TS与Rust运行消费者，后续T22完成GUI配置编辑后才算整体功能完整。

**同一线契约的 Go/TS 快照与 Rust 消费接线：**
**Files：** Modify `internal/control/decode_metadata.go`、`apps/gui/src/control/api/decode.ts`、`apps/gui/src/control/api/schema.d.ts`；Test Create `internal/control/protocol_snapshot_test.go`、`apps/gui/tests/protocol-snapshot.test.ts`；Test/必要局部Modify `apps/gui/src-tauri/src/control.rs`、`apps/gui/src-tauri/src/manager/bootstrap.rs`、`apps/gui/src-tauri/src/services.rs`。
**输入/输出：** 消费v6编译唯一映射和格式身份；Go ProviderDTO.API仍string，TS provider.api收窄为五个只读值；Route配置GET/PUT仍有界body透传和原生token注入，Rust不新增配置DTO。
- [ ] 红测 `TestProtocolSnapshotAPIs` / `protocol snapshot api mapping`：每协议映射正确、未知/空api拒绝、不回退Chat；512KiB整体快照边界保留；无可写api/新增快照秘密字段，不更新冻结v2契约。
- [ ] 红测 `protocol_config_transport_bounds`：v6 body逐字节透传，固定GET/PUT路径、PUT256KiB/GET512KiB/receipt64KiB；WebView不能指定URL/token，新字段不扩大allowlist。
- [ ] 红测 `protocol_format_pairing_stays_closed`：同build v6读出、旧身份不兼容、空pairing不解锁升级，分离Core/GUI版本不一致明确报告。
- [ ] Run `go test ./internal/control ./internal/app -run '^Test(ConfigV6.*|ProtocolSnapshotAPIs)$' -count=1`；cwd apps/gui运行 `bun x vitest run tests/protocol-snapshot.test.ts --maxWorkers=1`；cwd apps/gui/src-tauri运行 `cargo test protocol_`。RED为版本门/枚举/旧format假定缺口，GREEN须三个真实runtime消费者一致；已有透传从初始GREEN则如实记录。
- [ ] Rust仅在失败证明确需兼容修改时改逻辑，不制造serializer；配置GUI草稿/表单的消费由下一交付完整完成，本任务不启动App或触及用户设置。

### T22：可编辑提交的 GUI 协议配置与表单

**依赖：** T21。**Files：** Modify `apps/gui/src/control/config-client.ts`、`apps/gui/src/components/ConfigEditor.vue`；Test Modify `apps/gui/tests/control/config-client.test.ts`、`apps/gui/tests/config-fixture.ts`，Create `apps/gui/tests/protocol-config.test.ts`。
**输入/输出：** 输出 `type Protocol = "openai-chat" | "openai-responses" | "anthropic-messages" | "gemini" | "ollama"`；ConfigProvider.protocol必填，ConfigDocument/ConfigPut.router_version:6；保留decodeConfig/buildConfigPut/ConfigUpgradeRequiredError签名。
- [ ] 红测 `protocol config version gate`：旧Core缺门/未知protocol禁止编辑提交；空providers也不能误认兼容；buildConfigPut总带6/协议，keep union不带saved key。
- [ ] 红测 `protocol draft exactness`：新provider默认Chat，preset仅Chat；非Chat残留thinking_style/quantizations由configIssues阻止；不清草稿来制造合法。
- [ ] cwd `apps/gui`，Run `bun x vitest run tests/protocol-config.test.ts tests/control/config-client.test.ts --maxWorkers=1`；RED：runtime decoder缺字段；GREEN：严格往返。
- [ ] 仅更新受契约影响的fixture构造值，不放宽decoder、类型断言或旧Core gate；Diff不改通信凭据/epoch控制流。

**同一GUI交付的 ProviderForm 草稿交互：**

**Files：** Modify `apps/gui/src/components/ProviderForm.vue`、`apps/gui/src/components/ProviderDetails.vue`；Test Create `apps/gui/tests/provider-protocol.test.ts`，Modify `apps/gui/tests/c3-forms.test.ts`。
**输入/输出：** 消费本任务Protocol/ConfigProvider；仍通过ConfigEditor/useConfiguration现有draft→一次PUT→revision/state确认，不新建管理页。
- [ ] 红测 `provider protocol preserves draft`：切协议保留base/models/upstream/password瞬时草稿、重新验证不自动save；有preset时不能悄然切非Chat/继承模板header，须显式自定义；原preset watcher不得间接清草稿。
- [ ] 红测 `provider protocol path preview`：五base示例与目标路径一致，已保存模型upstream可编辑；不做原生发现；detail显示协议，不把只读api变编辑开关。
- [ ] cwd apps/gui，Run `bun x vitest run tests/provider-protocol.test.ts tests/c3-forms.test.ts --maxWorkers=1`；RED：无协议/隐式重置；GREEN：原键盘焦点、错误提示与草稿流程保留。
- [ ] 复用CSS变量与控件；组件测窄窗/明暗/reduced-motion结构，不声称原生物理交互验收；saved key不入WebView。
- [ ] Diff无视觉重构、无客户端配置文件写入。
- [ ] 同任务交付命令（cwd apps/gui）：`bun x vitest run tests/protocol-config.test.ts tests/control/config-client.test.ts tests/provider-protocol.test.ts tests/c3-forms.test.ts --maxWorkers=1`；GREEN必须覆盖解码→草稿→提交序列化，不只改类型/fixture而留下表单缺口。

### T23：真实 Core 的 5×5 支持/拒绝/隐私交付矩阵

**依赖：** T17、T19、T21。**Files：** Create `tests/integration/protocol_harness_test.go`、`tests/integration/protocol_matrix_test.go`、`tests/integration/protocol_chat_legacy_test.go`（均测试，无新生产框架）。
**输入/输出：** 测试复用app.Run/startConfiguredCore及coreTransportMu隔离；新增 `newProtocolCore(t testing.TB,in,out protocol.ID)*protocolCoreFixture`，fixture只组合临时v6配置、data/control client与owned httptest upstream。
- fixture输出 `ConfigPath, StateDir, DataAddr, ControlAddr string; Client *http.Client; Upstream *protocolFake`；`Stop()` / `Restart(t testing.TB)`仅管理本fixture的Core。沿用真实HTTP路径，不提供绕过生产验证的Dispatch shortcut。
- `(*protocolFake).SetReply(func(http.ResponseWriter,*http.Request))` 安装受mutex保护的响应脚本；`Sends() []protocolSend`返回拥有副本的 `protocolSend{URL string; Header http.Header; Body []byte}`；T24–26只调用此接口，不修改共享harness文件。
- [ ] 红测 `TestProtocolCoreMatrix` 按下方25格/四场景；server原生fixture独立手写断言，不用生产converter生成预期；每请求验证实际path/headers/body/tool关联、客户端原生envelope/终止及attempt行。
- [ ] 红测 `TestProtocolCoreGeminiModes`（本任务protocol_matrix_test.go）：五入站→Gemini上游分别非流/流，Gemini两种路径入站→五上游亦覆盖；其中Gemini目标fake upstream核对保存wire model、精确generateContent/streamGenerateContent?alt=sse、body无stream、正确Accept及JSON/SSE回包；其他目标核对各自原生stream字段与模式，客户端模式和终止保持。再用错误Content-Type/mode回包证明按冻结ExpectedStream在commit前失败、无额外attempt，不能仅断言converter.Stream。复用同harness/原生fixture，不另建验收链。
- [ ] 红测 `TestProtocolMatrixLegacyChat` 重跑RF1的65536/393216/32768、raw精度/temperature/null/stream_options、空/坏arguments隐私；原Chat compatibility corpus继续通过。
- [ ] Run `go test ./tests/integration -run '^(TestProtocolCoreMatrix|TestProtocolMatrixLegacyChat)$' -count=1`；RED：尚未接线行为缺口；GREEN：25格全基础成功并有真实send证据。
- [ ] 真实配置PUT/revision选择目标；每格工具在测试客户端执行第二次完整历史提交，Router零执行；Gemini无ID按稳定规则断言唯一配对。
- [ ] 新harness不读真实HOME/key，不放宽现有spy，HTTP只允许owned loopback。已由integration/race整包覆盖，无需改verify脚本。

**同一矩阵交付的拒绝与跨帧隐私：**

**Files：** Create `tests/integration/protocol_reject_test.go`、`tests/integration/protocol_privacy_test.go`；Test Reuse本任务统一harness，不另建一套假Core。
**输入/输出：** 消费本任务fixture；原生请求/回包独立字节样本；privacy用现有合成规则/隔离repo，不加载真实helper。
- [ ] 红测 `TestProtocolCoreRejections` 覆盖下方拒绝表；发送前unsupported断言send增量0；仅回包可知不兼容断言1次失败、零额外attempt、不伪造成功。
- [ ] 红测 `TestProtocolCorePrivacy`：25格文本与工具内秘密上游不可见、下游恢复；分片占位符、两工具/item/text/reasoning隔离、JSON转义、恢复扩张、所有相关资源边界±1。
- [ ] Run `go test ./tests/integration -run '^TestProtocolCore(Rejections|Privacy)$' -count=1`；RED：矩阵未覆盖/漏扫或有损接线；GREEN：真实Core fail-closed且不跨槽泄露。
- [ ] 对响应未知/签名不可迁移、typed event冲突、终态不一致，不因已收到合法早期文本而补成功结尾；所有失败保持原native status事实。
- [ ] Diff只离线测试；若暴露生产缺口交回其owner任务implementer，不在测试里复制修复后的converter。
- [ ] 同任务交付命令：`go test ./tests/integration -run '^(TestProtocolCore(Matrix|GeminiModes|Rejections|Privacy)|TestProtocolMatrixLegacyChat)$' -count=1`；GREEN须25格四成功场景、Gemini模式真实接线及对应拒绝/隐私均执行，harness setup本身不另派任务或要求重复审阅。

### T24：真实 Core 安全与泄露覆盖

**依赖：** T20–21、T23。**Files：** Create `tests/integration/protocol_security_test.go`；Test Modify `internal/app/outbound_identity_test.go`（仅必要库存断言）。
**输入/输出：** 消费T23；原始HTTP可表达重复/不同大小写header，使用仅计数读body及owned redirect trap。
- [ ] 红测 `TestProtocolCoreSecurity`：五Bearer+Messages/Gemini合法替代，三种本地承载全组合/重复/逗号/空/错误入口/control/querykey拒绝；provider/control token不能替代data-token。
- [ ] 本测试同时覆盖正确control Bearer加x-api-key/x-goog-api-key到普通config及privacy入口仍拒绝，真实HTTP断言401及配置/隐私状态不变；零body.Read/业务回调/mutation admission由T11真实Handler的计数红测证明，不新增生产探针或把HTTP连接清理读算成业务body读取。合法native data-key生成请求继续通过，证明control规则未误用到data。
- [ ] 同测Host/Origin/path/header/body/depth、routing/base/api_key覆盖、Gemini模型注入、Location/$ref/resource SSRF零第二origin；所有候选outbound无入站凭据/session/Cookie/Origin/routing/X-ModelRouter-*或产品UA。
- [ ] Run `go test ./tests/integration ./internal/app -run '^(TestProtocolCoreSecurity|TestOutboundClientInventory)$' -count=1`；RED：未覆盖承载/泄露漏洞；GREEN：库存与真实transport头均满足。
- [ ] 检查客户端错误、日志、snapshot、config GET、history不含合成secret/body/原session；保留允许的私有隐私记录范围；无真实网络。
- [ ] Diff只安全回归；不为测试新增生产client或可变native URL通道。

### T25：真实 Core commit/cancel/fallback/no-replay

**依赖：** T23；本任务不修改T23–24文件。**Files：** Create `tests/integration/protocol_lifecycle_test.go`、`tests/integration/protocol_fallback_test.go`；Test Reuse `tests/integration/failover_test.go` 的重启/历史查询方法。
**输入/输出：** 消费T23 fixture与既有store完成/attempt投影；使用channel握手与计数ReadCloser，不用sleep假定竞态顺序。
- [ ] 红测 `TestProtocolCoreLifecycleFallback`：首帧前/后取消、写失败、总超时/idle/drain、配置协议切换、迟到结果；body/lease/Prepared恰释放一次，commit后不改状态/不补成功终止。
- [ ] 同测attempts1–4唯一provider，完整有限拒绝才fallback；普通400/422/veto、64KiB超限/截断/transport/HTTP200 native error/转换失败绝不换；全冷却N1与N≥2差异及recovery owner只由真实业务成功解除。
- [ ] Run `go test ./tests/integration -run '^TestProtocolCoreLifecycleFallback$' -count=1`；再Run `go test -race ./tests/integration -run '^TestProtocolCoreLifecycleFallback$' -count=1`；RED：接线生命周期缺口；GREEN：无race且预算/终态正确。
- [ ] 重启恢复只补metadata，fake upstream计数不增加；冻结candidate顺序/公共模型与protocol/base/key围栏不被pin/schedule发布重写。
- [ ] Diff只生命周期回归；最终完整race仍由T27汇总，执行先后按后文一次性物流选择，不重复造验收系统。

### T26：真实 Core 遥测与迁移闭环

**依赖：** T07–10、T21、T23。**Files：** Create `tests/integration/protocol_observation_test.go`、`tests/integration/protocol_migration_test.go`。
**输入/输出：** 消费T23真实配置/transport；读取现有history/detail/usage/config/describe，不新增DB字段或事实旁路。
- [ ] 红测 `TestProtocolCoreObservations`：五原生cache read/write、null/zero/missing/invalid/overflow、累计流与多attempt汇总、JS unsafe→null/numeric_unavailable；正文仍交付、原始model迟报/冲突/缺失不补配置名。
- [ ] 同测上游首字节与成功write/flush语义TTFT区分，created/role/comment/usage无TTFT；隐私准备剔除及请求finished-start原口径；配置wire model逐attempt精确比较。
- [ ] 红测 `TestProtocolCoreMigration`：v1–4/v5→6备份及报告、已v6重启幂等、损坏不回退、旧writer空provider409；schema3+v1/C1和schema3+v6/C6中断续跑、WAL非首selection、源库/accounts不变、v6零router重写；完整停止备份回滚说明由T27更新。
- [ ] `TestProtocolOldCoreRejectsV6`：从允许的基线tracked树导出到独占临时目录、构建旧cmd/router，仅对合成schema4/v6文件运行离线config check（全局路径flags在命令前）；断言拒读且原文件字节不变，不serve、不执行迁移，不用新版parser拒绝冒称旧二进制证据。
- [ ] Run `go test ./tests/integration -run '^TestProtocol(Core(Observations|Migration)|OldCoreRejectsV6)$' -count=1`；RED：事实/闭环缺口；GREEN：现有nullable列/state与控制投影正确；旧二进制拒读可能初始即GREEN，照实记录。
- [ ] 精确快照/提交故障边界由T07–09单测负责；此处验证真实启动/重启可见结果，不新增故障注入框架。旧基线构建属于待选择的慢验证清单，缺git对象/工具链明确NOT_RUN而非skip成功。

### T27：准确文档、既有验证与一次最终审阅

**依赖：** T01–26。**Files：** Modify `README.md`、`api/README.md`、`apps/gui/README.md`；Modify `THIRD_PARTY_NOTICES.md` 仅选择性源码来源确需声明（非生产文件）。
**输入/输出：** 消费所有聚焦命令实际结果；文档写五入口/支持与拒绝、v6/版本门、Chat-only发现、停止后完整config/state+匹配旧二进制回滚及NOT_RUN边界。
- [ ] 不加新能力或长观察门；说明普通App/真实provider/官方CLI/原生OS/发行能力未验收，不把新功能说成已发布。
- [ ] 聚焦全部GREEN后按下文controller的一次性物流选择安排完整验证；逐命令记录cwd、revision/dirty身份、exit、PASS/FAIL/NOT_RUN及限制，不用历史日志补PASS。未选物流前不默认并行，也不把整条慢轨先设为落地前置。
- [ ] 本任务无新行为红测：文档静态检查应GREEN；发现仍有实现缺口必须回owner，不能标记将来补却宣布done。
- [ ] 最后调用一次独立reviewer覆盖完整diff与规格；material findings给implementer一次集中修复。
- [ ] 仅该修复触及数据写/并发/安全时做一次定向re-review；若NOT_ADDRESSED/REGRESSED，带具体证据/原因升级general一次，仍有实质问题停止报告，不循环修复。
- [ ] 局部RED/GREEN与implementer自查不是额外最终审阅轮；以上预算不扩规格“最多两轮修复”。general不因文件多、计划任务多而启用。
- [ ] 产品完成条件是已批准全部范围可验收、必要离线检查与material问题关闭；合入/提交/安装不是本计划隐含动作。

## 可执行支持集与拒绝矩阵

T23 `TestProtocolCoreMatrix/<in>/<out>/<case>` 使用下列规范 ID；每格 S 都执行相同四个case，不允许skip某个协议pair。

| in ＼ out | openai-chat | openai-responses | anthropic-messages | gemini | ollama |
| --- | --- | --- | --- | --- | --- |
| openai-chat | S | S | S | S | S |
| openai-responses | S | S | S | S | S |
| anthropic-messages | S | S | S | S | S |
| gemini | S | S | S | S | S |
| ollama | S | S | S | S | S |

- `text_json`：system+user文本，配置public→wire替换、实际path/认证及客户端原生正文/model声明，不借响应重编码反推usage。
- `tools_json`：声明两函数、助手调用及一一对应结果完整历史，第二请求返回最终文本；无ID源使用稳定名称/顺序，零Router执行。
- `text_stream`：真实flush和逐字节/跨UTF8/跨分隔符网络片段，原生framing/终止，流模式不降级；Gemini待finish+cleanEOF。
- `tools_stream`：已支持顺序的两个工具调用/参数分片、完成与下一完整历史；不能表达的交错单列拒绝，不把基础S改为任意并行承诺。
- 单格示例命令：`go test ./tests/integration -run '^TestProtocolCoreMatrix/openai-chat/anthropic-messages/tools_stream$' -count=1`。
- 全矩阵命令为T23；所有新Core测试在 `go run ./scripts/verify integration`，并在现有race整包中运行，不改入口过滤。

| 拒绝类与源范围 | 构造/目标覆盖 | Core可观察断言 / owner |
| --- | --- | --- |
| Responses状态（该源×五目标） | store:true/非bool、previous_response_id/conversation/item_reference/托管prompt、background:true/错型、include非空、stream_options非空、summary/verbosity未保留 | 请求unsupported、send增量0；T02/T23 |
| 禁止内容（五源×五目标） | 图片/音频/视频/文件、服务端工具声明/历史/返回item、未知顶层及嵌套必要语义 | 请求0send；返回后暴露则失败且零额外attempt；T01–05/T23 |
| 工具精确性（每个不支持该字段的pair） | forced choice/parallel/schema strict/结构化输出/sampling/stop不可精确表达、重复/冲突ID、孤儿结果/歧义匹配 | 请求0send，错误无值泄露；对象Args无法表示拒绝；Chatraw单列成功；T12/T23 |
| reasoning/签名（五源×五目标） | effort↔budget近似、跨协议签名/密封、同协议无目标证明、脱敏/模型/账户改变破签名 | 发送前拒绝；上游意外不可迁移签名则响应失败；不sentinel/剥签名；T03–04/T12/T23 |
| 原生流失败（五上游×五客户端） | 空流/错误后数据/重复terminal/截断/非法UTF8/JSON/Content-Type模式错，Responses event/type冲突或未知事件/最终对象不一致 | 实际HTTP200仍200事实、无成功terminal、无fallback；T17/T23/T25 |
| 原生错误（五上游×五客户端） | 非2xx有限已知/未知错误、HTTP200 error/failed、不可表达incomplete | 安全原生error而非成功object；precommit映射状态与实际上游分开；T13/T16–17/T25 |
| 超界与恢复（所有协议帧/槽） | 各资源上界−1/等于/+1、扩张后单帧超限、32MiB共享累积、128通道耗尽/两工具半token | 明确失败、无隐私旁路/额外send、不补成功；T14–17/T23–25 |
| 认证/SSRF（所有入口及控制/错误路径） | 三承载所有组合、querykey、Host/Origin/path、model/base/Location/$ref注入、凭据/log/error泄露 | auth前不读body、零未配置origin、仅本候选key、inventory完整；T11–12/T18/T24 |

T23测试按实际codec的精确支持能力选择负例，不捏造“所有pair拒绝forced choice”等新限制；每个不能表达的pair至少一个具名子case，能精确保留的pair必须断言保留而非一概拒绝。

## 依赖、并行与审阅边界

- **协议：** T01→T02→T03→T04→T05共用convert.go，串行；共享setup与Chat一次交付，其他codec可被独立审阅否决，故不合成单个巨型转换任务。
- **无共享文件早期并行：** T07快照读取可与T01–06并行；T01后T06配置可与T02–05并行。T06→T08启动事务；T06/T07/T08完成后T09 CLI事务。
- **格式/入站：** T06后T10只改format_identity及独立测试，可与T08或T11并行；五codec后T11可与T06并行（configured/path.go、graph.go与routing_graph.go、revision.go不同），不并发编辑gateway/request.go的T12。新增control/auth.go及native_auth_test.go仅T11写；T18/T21/T24消费已完成的control边界，不重复并写helper，app/data_auth.go只沿T11→T18串行编辑。
- **目标/隐私：** T06+T11→T12；T06+五codec→T13；五codec→T14→T15。T12、T13、T14无共享文件，可分别给implementer并行；T15等待T14完成。
- **relay：** T12/T13/T15→T16→T17，普通响应与流生命周期分开审阅，共用native_relay.go串行。T18依赖T08/T11–13，可与T16/T17并行，session/app文件与relay文件不共享。
- **app共享链：** T08先完成serve.go，再T18→T19→T20→T21；T09修改run.go/migrate.go/router.go，应在T06后且与任何这些文件的writer编辑串行。T12生产native prepare签名→T18生产lease.Stream→T19更新dispatch.prepare及其三个旧测试seam，dispatch/failover/privacy/mutation接线不并写；T24只在T19后核对outbound，不改这些seam测试。
- **GUI/离线Core并行：** T21→T22 GUI；T21+T19→T23真实Core矩阵。T22与T23无共享文件可并行；T21内部OpenAPI/Go/TS快照/Rust为一个契约交付，不再为文件数单独派单。
- **矩阵后并行：** T23固定harness并完成支持/拒绝/隐私；T24、T25、T26各用独立测试文件，可交implementer并行，不改T23 harness，只用owned临时state；运行共享全局transport的包内测试仍遵守coreTransportMu。
- 每项按同一可测试行为连同setup、配置、测试和接线交付，不设生产文件数硬门。迁移只读快照/CLI写事务、输入Prepared/输出恢复、流relay/attempt调度各有独立风险和验收，因此保留分界；任务通过局部测试后保留diff，不要求逐项另起高成本review链。
- 未覆盖的架构/安全/迁移/数据完整性/并发选择交controller→thinker，附选项/推荐，不能由implementer暗加范围或数据库列。
- 实施若被卡住，implementer返回 `IMPLEMENTER_BLOCKED` 和最小复现/相关边界；只有该证据或不可分跨系统debug理由才升级general，不用于常规任务/文档/独立测试。

## 待执行验证与一次物流选择（本轮全部 NOT_RUN）

产品实施已获授权；本次仅更新文档授权状态，不运行产品检查，也不预选慢验证的执行次序。聚焦检查先行，不新增长观察/测量/校准；下面是完整性所需待验证项，不是本计划默认设置的落地前置长门禁。

实施阶段、准备落地前，controller用现有 `question` 工具只询问一次：**“选择‘落地标trial且验证并行’，还是‘验证完再落地’？”** 不在本规划轮询问，不因D1重问。
- 选前者：实现diff可作为trial落地，完整验证同时进行；明确待验证/失败项，未齐不得称产品验收完成。
- 选后者：同一清单先完成再落地，不额外增加重复验收或缩短原timeout。
- 两者都不授权commit/merge/live/install、真实state迁移或普通App运行；落地仅指另已授权的源码交付，不能据trial执行安装或真实迁移。

耗时为排程粗估、不保证；不为获得估计额外测量。本轮未运行。依据：`scripts/verify/main.go`的全包覆盖/独立race步骤与30m包预算、GUI README的历史全Go重跑311s及现有GUI/Rust套件规模；冷缓存/新增矩阵可能明显更慢，历史结果不代表当前PASS。

| cwd | 待验证命令 | 粗估墙钟 / 依据 | 需要的结果与覆盖 |
| --- | --- | --- | --- |
| root | `go build ./...`；`go vet ./...` | 各0.5–5分钟；Go构建缓存，冷缓存可更长 | PASS；主线Go构建/静态检查 |
| root | `go run ./scripts/verify fast` | 3–15分钟；全internal及纯TUI | PASS；不修改冻结协议 |
| root | `go run ./scripts/verify integration` | 5–25分钟；Core/compatibility及T23–26，含旧基线构建 | PASS；全offline，旧基线单测约额外1–10分钟 |
| root | `go run ./scripts/verify race` | 15–60分钟或更长；3步骤及30m internal包预算 | PASS；不删步骤/改timeout/数据 |
| root | `go run ./scripts/verify platform` | 1–10分钟；平台/私有文件套件 | PASS；可选native TUI缺失单列NOT_RUN |
| root | `bun x tsc --noEmit` | 10–90秒；根TS类型规模 | PASS；无root bun check |
| apps/gui | `bun run check`；`bun run build` | check 2–15分钟，build 0.5–5分钟；Vue类型/现Vitest套件 | PASS；运行decoder/表单回归 |
| apps/gui/src-tauri | `cargo test`；`cargo clippy -- -D warnings`；`cargo fmt --check` | 热缓存test 1–15分钟、clippy 1–10分钟、fmt<1分钟；冷构建可20–60分钟以上 | PASS；不启动App |
| root | `python3 -B -m unittest discover -s scripts/release/tests -p 'test_runtime_manifest.py'` | <1分钟；已有纯fixture测试 | PASS；发现数0视为FAIL，不执行live/打包 |
| root | `git diff --check`，新文档另作no-index whitespace检查 | <1分钟；文档/patch静态读取 | PASS；新文件与路径/链接也检查 |

- 若选择并行验证，Go与GUI/Rust无输出文件共享可分轨；Go integration/race重负载不同时跑，包内全局transport仍由原锁隔离，不能用竞争造成的失败缩timeout。
- 同轨Rust test/clippy/fmt顺序运行，GUI check/build顺序运行；无论物流选择均保留每命令实际cwd/身份/退出码与PASS/FAIL/NOT_RUN，缺工具链不自动安装，不伪绿。
- 真实provider、厂商认证、官方CLI、真实用户迁移、原生物理键盘/窗口/菜单、release运行、签名/公证、安装/发行均NOT_RUN，另授权后另验收。

## 已裁定 D1 与授权状态

- thinker已选A，属于落实已批准规格的实施细节；T07负责store私有一致副本只读selection，T09负责精确C1/C6准入及持久性/中断顺序，T26负责真实Core闭环。
- 已核对现源码：sqlite.go的preflight复制DB及sidecar，而Open仍会pending migration/WAL；不能直接mode=ro打开原库，也不能把Open当只读入口。router.go的WriteMigrationConfig当前丢AccountWriteResult，T09明确补结果可见接口。
- 决策不改变spec行为条款，不授权真实迁移/安装/运行/提交；不再保留D1未决标签或要求用户为已裁定范围重新拍板。

## Done criteria 与本轮静态自审

- T01–26覆盖全部规格行为，T27汇总真实结果；不能以codec编译、局部mock、历史日志或fake upstream推断厂商完整兼容。
- 25格四场景全执行，负例明确区分发送前0send与回包失败0额外attempt；现有Chatraw/冻结/续接/privacy/error回归不收紧。
- 所有配置writer、control/GUI/Rust runtime消费者、format身份/空pairing、旧迁移报告/中断恢复一致；SQLite无新增migration。
- 五条ReviewFocus在各自owner具名测试和真实Core测试均有归属；无新配置权威/网络client/敏感持久化。
- 本轮只检查文档；以下覆盖表是计划映射，不是产品PASS声明。

| Spec节 | 实施/证据任务 |
| --- | --- |
| 1 目标/范围 | T01–05、T23、T27；Global Constraints排除项 |
| 2 owner/当前事实 | 文件地图、T06–09/T11–12/T16/T19 |
| 3 入站/route | T11的ValidatedRequest.Stream、T18的冻结original/lease、T23–24 |
| 4 认证/网络 | T11 control/auth.go普通/privacy共享边界与dataCredential隔离；T12/T18/T21/T24 |
| 5 归一/审计/raw覆盖 | T01–05/T11–12/T23 |
| 6 支持/拒绝/签名 | T01–05/T12/T18/T23 |
| 7 无状态Responses | T02/T23 |
| 8 session/冻结 | T11–12/T18–19/T25 |
| 9 隐私 | T14–15/T19/T23/T25 |
| 10 流/错误/资源/生命周期 | T01/T13/T15–19/T23/T25；T12→T18→T19的显式冻结mode/ExpectedStream链 |
| 11 base/model/auth | T12原生prepare显式stream选Gemini方法、T18–19传递；T23–24真实Core |
| 12 v6/格式身份 | T06/T09–10/T20–21/T26 |
| 13 迁移/报告/中断 | T06–09/T26–27；D1已裁定及T07/T09具名测试 |
| 14 control/GUI/Rust/发现 | T20–22/T26–27 |
| 15 fallback/健康/no-replay | T13/T18–20/T25 |
| 16 usage/model/事实 | T01/T16–17/T19/T26 |
| 17 5×5及全部回归 | T23–26、成功/拒绝矩阵 |
| 18 验证/审阅/授权 | T27、待执行验证清单/一次物流选择，本计划已批准且实施已获授权；commit/push/merge、真实迁移、live/install 仍未授权 |
| 19 自审/待审 | 本表、接口约定、已裁定D1及授权状态 |

类型/依赖自审：协议ID/Frame/Event/Decoder/Encoder与原生usage解析只在T01定义；只读API映射在T06；迁移selection读取在T07生产、T09消费；报告EnsureConversionReport在T08生产、T09消费；WriteMigrationConfigContext在T09生产并经CLI seam返回AccountWriteResult；T11确定ValidatedRequest.Stream，T18在私有original冻结并产生AttemptLease.Stream，T19以lease.Stream消费T12 PrepareNativeRequest并保持ExpectedStream到relay，不给Gemini body加mode。T11 control.bearerToken仍仅供control普通/privacy分支，dataCredential不复用它。候选body/目标验证在T12，Prepared由原privacy owner经T14持有，RelayResult事实在T16扩展，DTO/GUI在T21/22添加必填权威字段。

比例自审：27个可测试交付，约600行，无产品代码抄本、额外验收文档或重复框架；相关setup/配置/测试/接线已合并，无文件数硬上限。保留的独立任务以协议语义、迁移读写、生命周期/取消/安全边界而非文件数为依据。

剩余consequential决策：当前无。D1已裁定并落实为计划；签名无法证明同源时仍按批准条款拒绝。规格与本27任务计划已获用户批准，推荐的分任务代理执行方式及开始实施已获授权，不为执行物流停在D1；慢验证先后仍只在实施阶段由controller用question询问一次，本次文档状态更新不询问、不执行；commit/push/merge、真实数据迁移、live/install仍未授权。
