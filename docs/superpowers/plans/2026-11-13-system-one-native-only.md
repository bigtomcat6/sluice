# System One Native-only Implementation Plan

**Goal:** 在现有 Core / GUI 添加显式 SystemOne→SystemOne 原生非流式支持，不添加 conversation 转换。
**Architecture:** 保留现有配置 authority、admission、attempt 和 relay lifecycle；新增独立严格 raw decision validator / 普通 relay，业务 payload 只做既有合法 overlay/model rewrite。首版不支持 masking，enabled 非既有豁免 target fail closed。
**Tech stack:** 现有 Go / strict JSON / SQLite，Vue / TypeScript，既有 Rust transport；不加依赖。
**Spec:** [native-only design](../specs/2026-11-13-system-one-native-only-design.md)。
**执行边界:** controller 按已授权流程分配 implementer；本文件不要求 commit，也不授权 Git/真实状态/付费操作。

## 全局约束与完成条件

- 当前基线是 `bcb5ca6` 合并源码，不重新实现或重新设计五协议。
- 每项先增加能检出行为差异的测试，再做最小实现并运行列出的 focused check；下面测试名是拟新增合同，不是声称已有 PASS。
- D1–D4 全部 settled，见 spec；Session header 可选、独立 identity、既有受控 N、privacy fail closed、v6 加新 format identity，不再请求批准或实现备选分支。
- 只写本文列出的 concern；保留原五协议矩阵格、所有 frozen TUI v2 字节和 unrelated/untracked 文件。
- 无 live、paid、真实用户目录、默认 GUI/Core、安装或发布；synthetic secrets 和 exclusive private test state。
- 完成以真实 Core/fake wire、正确失败/遥测及 GUI roundtrip 为准，不以 leaf codec 单测替代集成。

## Review focus

- 同 route / 同 session 的 decision 不污染原 conversation binding 或隐私 partition：T5。
- primary 正确但后续 plan 含另一 family 仍须在任何发送前拒绝，不能健康跳过后偷偷成功：T5/T12。
- 数字 0 是有效 decision output，超大 state 数字不能经过 float64：T1/T3/T8。
- policy enabled 的 raw decision 不能通过默认 walker 或 enum 扩展逃逸：T6/T8。
- HTTP 200 error、短写与取消不成为 fallback、BusinessSuccess 或 recovery：T8/T12。

## 顺序与文件 ownership

每项通常不超过三个 production 文件；所列测试及文档随 concern 一并 review。
T1 后 T2 / T6 / T7 可并行，三者无共享写文件。
T2 后 T3 与 T9 可并行，文件互斥。
T3 后 T4；T4 后 T5 与 T8 可并行，文件互斥；T8 还消费 T6/T7。
T9 后 T10，再 T11；GUI 轨与 T3–T8 无共享写文件，可并行。
T12 在相关接口齐备后收口；不与其他 writer 同时修改共享 fixture / README。

### T1 — 原生 wire profile 与 registry（settled，可开始）

**写:** `internal/protocol/protocol.go`、新增 `internal/protocol/system_one.go`、`internal/protocol/convert.go`；文档 `THIRD_PARTY_NOTICES.md`。
**API:** `SystemOne ID = "system-one"`；Descriptor 增加 `Family`（`conversation` / `decision`）。新增 `ValidateSystemOneRequest(body []byte) error`、`ValidateSystemOneResponse(body []byte) error`，使用当前 `checkDocument` / raw JSON primitives，不新增 IR 或 variant types。
- [ ] 新增 `internal/protocol/system_one_test.go`：`TestSystemOneNativeProfile` 覆盖 spec wire 表、三种 question/answer、空 state、choice 至少两个、score array、noul、未知请求字段/type 和所有 stream 字段拒绝、递归重复键/Unicode/depth/limits、非 null error 失败；response 无效 model/usage 不破坏 answers。
- [ ] 实现上述 API；不改变 `codecFor` 的五个注册项；`TestSystemOneNoConversationCodec` 断言所有 System One conversation request/response/stream API（包括同 ID）拒绝。`EncodeError` 为新 ID 显式编码 spec 的 Router-owned error。
- [ ] 同步 `internal/protocol/identity_test.go` 的严格闭集为六值，固定五个 conversation / 一个 decision；继续拒绝 alias 和其他未知值，不把旧 System One 拒绝断言留到收口时才修。
- [ ] `TestSystemOneRawNumberValidation` 固定大整数/exponent 原始 token 不变；手写 fixtures，准确记录 provenance，不移植参考 523 行框架。
**Check:** `go test ./internal/protocol -count=1`。

### T2 — 精确入口及 compiled protocol mapping（依赖 T1）

**写:** `internal/configured/path.go`、`internal/configured/routing_graph.go`。
**接口:** `DataResource` 返回 `RequestContext{Protocol:SystemOne, Resource:"system-one", Stream:false}`；`ProtocolForAPI` / `APIForProtocol` 同名映射。
- [ ] 扩展 `internal/configured/{protocol_path,protocol}_test.go`：`TestSystemOneExactEntry` 只接受 `/v1/systemone`，拒绝 alias/query/编码/尾斜线；mapping roundtrip 保留原五个值。
- [ ] 添加两个最小分支；provider protocol 校验继续经 `protocol.Parse`，不靠 body/model 猜协议。
**Check:** `go test ./internal/configured ./internal/credentials -count=1`。

### T3 — 原始 target assembly / final validation（依赖 T2）

**写:** `internal/upstream/assemble.go`、`internal/upstream/native.go`。
**API:** 新增 `AssembleSystemOneBody(route configured.Route, raw json.RawMessage) (json.RawMessage, error)`；沿用 `PrepareNativeRequest` / `ValidateNativeBody` 签名。
- [ ] 在 `internal/upstream/system_one_test.go` 增加 `TestSystemOneTargetRawAssembly`：overlay 顺序后强制 saved wire model，state 中大整数/指数/字符串原 token 保留，不能覆盖路由或注入 stream/Chat 参数；不可表示的 configured thinking 拒绝。
- [ ] `TestSystemOneTargetHTTPBoundary` 断言 custom base 的既有路径只追加 `/systemone`，Bearer 仅来自 provider，Accept JSON；`stream=true` 或 body stream 任何存在均拒绝；重验组装后的 8 MiB/strict/profile。
- [ ] 不新增 HTTP client、vendor header 或 retry；以 `internal/upstream/native_failure_test.go` 的 `TestSystemOneHTTPStatusOnlyFailure` 固定 status-only 分类（400/422 不动、429/5xx 等保留原有限规则），正文 code/prose/HTTP200 无新权力，无需添加厂商词表。
**Check:** `go test ./internal/upstream -count=1`。

### T4 — Native admission facts / selected raw request（依赖 T3）

**写:** `internal/gateway/native_request.go`、`internal/gateway/native_selected.go`。
**接口:** 保留 `ValidateNativeRequest` / `ValidateSelectedRequest` / policy wrapper；System One 返回 route model、原始 Body、`Stream=false`、`TurnKind="new_turn"`（仅独立请求记账，不表示 conversation turn）。
- [ ] 在 `internal/gateway/system_one_request_test.go` 增加 `TestSystemOneNativeAdmission` / `TestSystemOneSelectedRawBody`：严格 profile、route ID、冻结 false、raw assembler、有效 overlay 后审计；未知 extensions/Chat fields 不能裸发。
- [ ] `TestSystemOneCrossFamilySelectedRejects` 覆盖五种 conversation 双向十组合、SystemOne→SystemOne 成功，不调用 Decode/Encode conversation IR；原 Chat raw 路径不改。
**Check:** `go test ./internal/gateway -run 'SystemOne|NativeRequest|NativeSelected' -count=1`。

### T5 — Decision session 隔离与 admission/attempt 边界（依赖 T4）

**写:** `internal/session/identity.go`、`internal/session/router.go`、`internal/app/dispatch.go`；这一项单独 review lifecycle，不与 relay cancellation 改动混做。
**API:** 新增 `IdentifyDecisionEndpoint(h http.Header, endpointID string, installationSecret []byte) (string,error)`；独立 domain `local-llm-router/v1/decision-endpoint-session`，length-prefix route ID + source（`request`/`header`）+ value。完全无 header 时随机 nonce；有 header 时按现 alias 校验使用关联值；只调用一次，冻结 hash 贯穿 admission 重入/所有 attempts；原 `IdentifyEndpoint` 完全不变。
- [ ] `internal/session/system_one_test.go` 的 `TestSystemOneDecisionIdentityIsolation` 固定 headerless 两请求不同、合法 header 稳定关联、source/domain 隔离、重复同 alias 同值也拒、跨 alias 同值接受异值拒、空/逗号/非法拒绝而非随机降级；state/client marker 不参与 identity，旧 binding/TTL 不选目标。
- [ ] `TestSystemOneHeaderlessCapacity` 固定每请求占共享 10000 binding / 14d 配额、满时安全拒绝、不驱逐 chat；保持原容量/finalization/cleanup，不新增独立无限 registry。
- [ ] `TestSystemOneAdmissionRejectsMixedFrozenPlan` 在 `StartTurn` 前检查实际冻结起点 + dedup plan 经 frozen public model 过滤后的全部候选，包括第 N 项之后、pin/groups；不扫描全 provider，不兼容就整体 400 unsupported、零 sends，无新 skip/fallback。
- [ ] `internal/app/system_one_dispatch_test.go` 的 `TestSystemOneAttemptPolicy` 固定 N=1–4 distinct real sends、cooling skips/N=1 no-gate/all-cooling 原规则；只有完整 status-only eligible HTTP rejection 后移；400/422、200 error、cancel/transport/read/commit 不后移。保留 pending-finalization/configuration revocation 屏障及一次性计数释放，不改 `session/failover.go` / health policy。
**Check:** `go test ./internal/session ./internal/app -run 'SystemOne' -count=1`；focused race 放入后面的独立验证轨。

### T6 — Raw decision 的 privacy fail-closed（依赖 T1）

**写:** `internal/privacy/engine.go`；沿用 `Engine.MaskProtocolJSON` / `Service.PrepareProtocol` 接口，不实现 masking profile。
- [ ] `internal/privacy/system_one_test.go` 的 `TestSystemOnePrivacyFailClosed`：unavailable policy 仍拒绝；enabled 非 exemption 在新协议上固定 privacy_blocked，不分配可 dispatch body；disabled 路径仍严格 JSON/bounded。
- [ ] 在已完成 policy/body 检查、disabled 返回之后、获取 mapping lease/默认 walker 之前加 guard；不把 `system-one` 加入 generic scanning 的 fallback。
- [ ] `TestSystemOnePrivacyExistingExemption` 经真实 `Service.PrepareProtocol` 覆盖 unavailable/off/enabled、原显式合格本地 exemption、错 provider/地址；blocked 不跳到豁免 provider，后 target block 不抹此前 send；Prepared 全部 Close、无 capture/mapping/body 泄露，journal 不假称 mask/restore。
**Check:** `go test ./internal/privacy -run 'SystemOne' -count=1`。

### T7 — Usage / returned-model observation（依赖 T1，可与 T2/T6 并行）

**写:** `internal/protocol/usage.go`、`internal/responsemodel/observation.go`；不改 store schema。
- [ ] 扩展现有 `internal/protocol/native_usage_test.go`、`internal/usage/native_test.go`、`internal/responsemodel/native_test.go`：`TestSystemOneUsageObservation` / `TestSystemOneReturnedModel` 覆盖 P/O、cache unknown、zero、missing/null/invalid/overflow、model missing/invalid/different，error envelope 不观察 model。
- [ ] `ReadUsage` 只读顶层 usage 的 snake_case 两值，不采用 sibling counters 或 confidence；`ObserveNative` 只读 validated 原始顶层 model。保留现有 normalize / JS-safe projection，不新增 usage DTO。
**Check:** `go test ./internal/protocol ./internal/usage ./internal/responsemodel -count=1`。

### T8 — 专用非流式 raw relay（依赖 T4/T6/T7）

**写:** `internal/gateway/relay.go`、新增 `internal/gateway/system_one_relay.go`；复用既有 run/watchers/commit gate，不新增 goroutine owner。
**接口:** 新增私有 `func (r *relayRun) systemOneNonStream() (RelayResult,error)`；bind 阶段防御性拒绝跨 family 和 expected stream，execute 在原 media-type 屏障之后分派。
- [ ] `internal/gateway/system_one_relay_test.go` 的 `TestSystemOneNativeRelay` 固定 raw answers/附加成员/数字不变、零值是 semantic/business output、原始 model/usage 在 write 前观察，BusinessSuccess/recovery 仅完整 write 成功后成立，不伪造 finish reason。
- [ ] `TestSystemOneRelayFailureBoundaries` 覆盖 200 error、plain text/SSE、错 Content-Type、重复键、非法 Unicode、超限/truncated/read failure、cancel/timeout、partial downstream write、关闭 body 和 gate/persistence 失败；均无第二发送、无成功/恢复事实。
- [ ] 只允许 nil restorer 的 disabled/既有 exemption 正常路径；非 nil restorer 防御性 fail privacy，不能回退 conversation restore 或直接忽略，不新增 decision restore。
**Check:** `go test ./internal/gateway -run 'SystemOne' -count=1`。

### T9 — Control enum 与格式兼容（依赖 T2）

**写:** `internal/control/configuration.go`、`api/control.openapi.yaml`、`internal/credentials/format_identity.go`；fixture `testdata/core-lifecycle/manifests/formats.json` 同步 `router-json-v6+system-one-v1`。
- [ ] 扩展 `internal/control/{protocol_config,protocol_snapshot}_test.go` 与 `internal/app/protocol_config_test.go`：`TestSystemOneConfigContract` 固定 GET/PUT provider.protocol、snapshot api、preset/Chat-only 拒绝、keep/revision 原子性、旧 writer/invalid enum 无写；saved keys 不回显。无新 discovery 请求。
- [ ] 同步现有 `internal/{credentials,lifecycle,coreruntime,app}` format-chain 测试；`TestSystemOneFormatCompatibility` 固定旧/新 identity 不误判 SameFormat、空 pairing 拒绝自动切换、旧五协议 v6 no rewrite。JSON v6 数字、session-binding identity、其他格式/control/DB 及原升级写入逻辑不变，不改 coordinator/空配对；不承诺新 enum 配置直接降级旧 Core。
**Check:** `go test ./internal/control ./internal/credentials ./internal/lifecycle ./internal/coreruntime -count=1`；`go test ./internal/app -run 'SystemOne|FormatIdentity' -count=1`。

### T10 — GUI 六值 decoding / config roundtrip（依赖 T9）

**写:** `apps/gui/src/control/api/schema.d.ts`、`apps/gui/src/control/api/decode.ts`、`apps/gui/src/control/config-client.ts`。
- [ ] 扩展 `apps/gui/tests/{protocol-config,protocol-snapshot}.test.ts`：接受 canonical System One、拒绝 alias/unknown、api 只读、router_version:6 不证明旧 Core 支持新 enum，400/409 不 optimistic save，不泄露 saved key。
- [ ] `PROTOCOL_META` 添加原生非流式 decision 标记和 base/path 示例；不设实际模型默认值、不新增 capability API 或第二可写 api 字段。
- [ ] 扩展 `apps/gui/src-tauri/src/control/tests.rs` 的 config GET/PUT 测试证明新 literal 字节保真、固定路径和 body bounds 不变；Rust production DTO/allowlist 无需改动。
**Check（apps/gui）:** `bun run check`；**Check（apps/gui/src-tauri）:** `cargo test control`。

### T11 — GUI 原生配置说明（依赖 T10，可与 Core 收口并行）

**写:** `apps/gui/src/components/ProviderForm.vue`、`apps/gui/src/components/ProviderDetails.vue`。
- [ ] 扩展 `apps/gui/tests/provider-protocol.test.ts`，新协议显示 native decision/non-stream/no-conversion 说明，不能套 preset 或自动清掉 base/model/key 草稿，保存仍等 matching revision/snapshot。
- [ ] 缓存 TTL 字段保留配置但文案明确 System One 不提供 conversation continuation；说明 header 可选及 headerless 共享 10000 binding/14d 试行资源限制。明确「尚不支持 masking，enabled 非既有豁免将阻断」，不自动关策略；catalog 不支持，不添加探测。
**Check（apps/gui）:** `bun run check && bun run build`；不启动默认 GUI，不冒充物理/原生验收。

### T12 — 真实 Core 合同收口与使用文档（依赖 T5/T8/T9/T11）

**新增测试:** `tests/integration/system_one_native_test.go`；复用 `protocol_harness_test.go` 的真实 Core/private HOME/fake HTTP，补充新 endpoint/request fixture，不为新协议套 conversation fixture。
**调整测试:** `tests/integration/protocol_{harness,matrix,reject,observation,privacy,security}_test.go`；conversation-only 的 `protocol.All()` 循环按 Family 过滤，身份/配置等通用边界保留六协议覆盖，不能为通过检查简单删掉原断言。
**文档写:** `README.md`、`api/README.md`、`apps/gui/README.md`；历史 spec/plan 不动。
- [ ] `TestSystemOneCoreNativeRoundTrip`：三种 questions→answers，custom base/model rewrite、Bearer/本地 token 隔离、strict raw number、普通 JSON、history/attempt/usage/model 事实，不借 production encoder 构造预期。
- [ ] `TestSystemOneCoreCrossFamilyZeroSend`：五种 conversation 双向十对、stream 字段，以及同 model 混排 plan/group/pin，均明确 400 unsupported 且所有 fake targets sends=0；不存在的 stream 入口为 404，错误方法为 405，亦零发送；其他错误保持 owning boundary 的精确类别。
- [ ] `TestSystemOneCoreSafety`：headerless/合法 header 关联与冲突、容量拒绝、错误/取消/上下界/privacy unavailable与enabled/exemption及后 target block、metadata barrier、停机清理和无重放；journal summary/log/DB telemetry/global control 不出现 synthetic state/answers/session/key，无可读 journal body/capture；受控 N 合同单独断言。
- [ ] `TestSystemOneCoreObservation`：zero answers 有成功事实，200 error / partial write 无成功或 fallback；unknown/invalid usage 不伪造零，返回型号不改写。
- [ ] 更新三份 README，明确 native-only、header 可选及配额、受控 N、尚不支持 masking、本地入口、配置示例/降级边界及 NOT_RUN live/trial 状态。
**短目标 checks:** `go test ./tests/integration -run '^TestSystemOneCore' -count=1`；`go test ./tests/integration -run '^TestProtocolCoreMatrix$' -count=1`（原 100 场景）；记录实际退出结果，不引用旧 PASS。

## 独立验证轨（不是实现/落地的长等待前置）

- 本 item 用户已选择 **land + verify parallel**：几分钟定向闭环/安全检查通过即交付 trial source；完整约一小时验证独立继续，不设长验证前置、不再询问，不授权 commit/push/install/live。
- focused race：`go test -race ./internal/session ./internal/app ./internal/gateway ./internal/privacy -run 'SystemOne' -count=1`。
- 完整 Core：依次/按资源安全运行 `go run ./scripts/verify fast`、`integration`、`platform`、`race`；全 race 历史约一小时，只是耗时参考，不是本次结果。
- GUI 轨与 Core 无共享写文件，可并行跑 `bun run check` / `bun run build`；Rust 本次仅测试改动跑 `cargo test`，没有 Rust production 改动不凭空添加 lint/packaging 工作。
- 无需校准、测速、真实 API fixture 或 live trial 才能落地 native 基础；出现失败据实报告，不伪称完整验收。
- 本 planner 只检查文档路径/范围，不执行上述产品验证；产品检查均 NOT_RUN。
