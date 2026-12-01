# Config-driven Independent Endpoints Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 用TOML V2为多个subagent配置同一TCP端口上的独立baseURL，完成标准工具轮次、共享Harness session ID隔离与跨重启pinning，同时保留V1路由与历史。

**Architecture:** 启动文件严格解码为不可变CompiledCurrentGraph，是唯一当前路由authority；URL选择Endpoint，body.model严格为router，Offering决定实际上游。一个纯routeidentity包拥有URL/reference规则与私有canonical身份，003只追加nullable持久身份，不同步旧五表。Core/CLI/TUI整体使用API2，当前configured与retained shadow分开。

**Tech Stack:** Go最低1.25.0；现有go-toml/v2 2.2.4、modernc SQLite 1.59.0、stdlib HTTP/JSON/HMAC；Bun精确1.3.14、TypeScript5.9.2、@types/bun1.3.14；现有OpenTUI0.5.11/Solid1.9.15。无新依赖、运行时插件或tokenizer。

**Spec:** `docs/superpowers/specs/2026-10-05-config-driven-endpoints-design.md`，R0.2，用户已批准；执行者必须读完整spec与本计划。

**Plan status:** R0.3 · **APPROVED_FOR_IMPLEMENTATION**；2026-10-06用户回复“批准”，controller确认按推荐Subagent-driven执行T0及A+B+C。本任务仅T0；其余RED/GREEN/功能验收仍为未来步骤、NOT_RUN。R0.3的T9真实dispatcher前置依赖、task-brief标题兼容及R0.2两项P2修复保持不变；批准不等于测试或独立review通过。无安装/下载、commit/merge/push/发布或live授权。

**Base:** main@`d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`，ahead origin1。写计划前唯一untracked为获批spec；不改旧Slice1文档、工作树或私有ledger，不推定任何旧执行/安装/提交权限。

**当前执行摘要（最终routine documentation）：AUTHORIZED_EXECUTED_REVIEWED，T0–T18授权范围完成。** 最终SPEC/QUALITY修复复核PASS；独立post-fix38commands（36exit0、2expectedexit2），Go2072 pass-events/14SKIP、Bun269/0、rootTS0。待用户验收；无commit/main合并/发布/live。文首T0及下文未运行/checkbox为批准时历史与任务条件，不盲勾conditional commit或用户验收；TDD characterization/post-code与初始失败保留。当前包为`logs/final-fix-native-6ttdi9i6/native-tested.tar.gz`，SHA`bda4c186a4c71b3a4884b1aea4b3a26ed6caf584b238768e488d10b914513f5e`，版本`0.1.0-configured-dev-d16ff063b9af`，NOT_RUN/native=true仅Mac。见[最终交接](../../evidence/config-driven-endpoints/final-handoff.md)。

## Global Constraints

- 只有独立URL入口：`/plan/v1`、`/code/v1`、`/review/v1`示例共用127.0.0.1:8787；不再实现同URL多model aliases、alias实体、额外listener或agent身份猜测。
- V2每入口GET models只列router；POST model必须精确router；根/v1在V2返回404，无默认fallback；V1原/v1、deepseek-auto、schedule、HMAC与TargetFingerprint保持。
- 配置根仅schema_version/server/session/providers/models/offerings/endpoints；schema_version=2；strict未知/重复键、presence/type/引用/variant校验，静态安全错误，不回显值。
- 1 MiB配置与auth-file；8 Providers/16 Models/32 Offerings/16 Endpoints，停用项也计数；ID64 ASCII slug、display/upstream256 UTF-8 bytes；至少一个启用Endpoint。
- enabled默认true；supports_tools/supports_stream默认false；获批三agent示例两能力全部显式true，不冒充observed/live verified。
- Model limits为1–2147483647且output≤context；显式max请求参数按**实际绑定**Model校验，互斥；无tokenizer或context-token精确估算。
- generic仅openai-chat-v1；Go/OR专属模型/URL及Go session header、OR only/ZDR/data_collection/max_price/fallback constraints不弱化；不native Anthropic/Gemini/Responses。
- 远程HTTPS＋env/opencode；none仅generic且字面127.0.0.1/[::1]（HTTPS也同限制）；HTTP仅这两个literal＋显式port；不接受localhost、其它127/8、zone、映射/歧义IP、userinfo/query/fragment/percent。
- V2直连Proxy=nil，TLS验证保留；一次RoundTrip、GetBody=nil，无redirect/client auth/proxy/cookie/session原文透传；本地NoAuth不免除Router data token。
- Parse/compile/config check/V2普通doctor/startup不resolve上游env、不Stat/open auth-file、不DNS/probe；允许读取Router自身tokens；V2doctor --live明确unsupported，V1显式livegate不执行。
- 单全局8请求、10000 bindings/内存keys、24h idle TTL、clock rollback不超期、inflight保护；无retry/fallback/重启重放、配置变化不强制expiry。
- V2HMAC tuple为("local-llm-router/v2/endpoint-session", EndpointStableID, rawSession)，各段8-byte big-endian byte长度；V2 LocalModel=router；raw session不持久。
- Endpoint选择改变只新绑定；旧Offering/Provider/Model声明仍启用且关键身份匹配才继续；删除/停用/变化409 binding_target_changed，0resolve/dispatch；无用DB旧引用绕过文件。
- 003只ALTER ADD nullable身份：bindings6列、requests5列；001/002字节/checksum/旧行/五表provenance不猜补或重写；没有current-registry表、身份history表、新index/trigger。
- fresh V2旧五表全空合法not_imported；V1才原子seed；非空旧shadow必须完成凭据＋closed graph/caps健康，启动前fail-closed；已完成零overwrite/re-import。
- API2仅/api/v2/snapshot、/api/v2/events，同release/build保证，unknown additive容忍而known字段严格；无API1双decoder/降级。
- 私有URL/reference/identity JSON/fingerprint与secret/body/tool/reasoning内容不进入DTO/CLI/TUI/log/error/evidence；只公开Endpoint本地baseURL，generation为正decimal int64 string。
- 快照512 KiB、TUI SSE frame1 MiB、100 sessions/50 requests flags保留、无silentdrop/truncate；current预算160KiB＋shadow20＋settings40＋sessions112＋requests160＋root8=500KiB，必须未来实测。
- 原body8MiB/header32KiB/depth64/SSEevent1MiB/nonstream32MiB、retention14天/50000 terminal/1000 batch保持；private binding JSON≤32768 bytes。
- 既有超时不改：dial/TLS各10s、response-header180s、idle180s、total60min、downstream write30s、shutdown grace30s；control4订阅/5s写/1Hz producer。API2、DB003、TOML2与package/native inventory schema是独立版本，不能把后者的既有schema=1盲升为2。
- 本轮仅两个docs允许写；后续product/test/docs任务均需计划批准及实施授权。commit/merge/push、安装/下载均另授权，不能把checkbox当许可。

## Review Focus

1. **编码/host伪装触发NoAuth或绕入口**：HTTP localhost/127.0.0.1.evil/%编码/zone与rawURI清洗不得获loopback许可、redirect或选择默认route；owner T1/T10，TestCanonicalLoopbackRejectsLookalikes/TestConfiguredRawURIIsNotCleaned。
2. **共享Harness ID的完整工具轮次串agent**：三个Endpoint均工具请求→tool_calls→tool result续轮，stream arguments分片及restart仍独立；owner T11，TestConfiguredThreeAgentsToolCyclesSharedSessionRestart。
3. **新默认覆盖旧绑定的能力/limits/credential**：A绑定在Endpoint换B后仍用A能力/limits/ref；A变更先409且不读key；owner T8，TestConfiguredReuseChecksBoundRouteBeforeCredential。
4. **磁盘candidate被误当已运行配置**：print/config check不切Core，修改文件后snapshot仍旧revision/selection直到restart；owner T3/T10/T12，TestConfiguredCandidatePrintDoesNotActivate/TestConfiguredLoadedGraphDoesNotWatchFile。
5. **公共观察泄露private hash、缺生产启动预算闸门或平台合同漂移**：V1 doctor只能公开PublicRevision；合法静态DTO须经构造器分块budgetguard，拒绝在两个listen前；API2/string generation与Unix/PowerShell exact report仍一致。owner T3/T9/T10/T12/T13/T14/T16，TestLegacyDoctorPublicRevisionOracle/TestSnapshotConstructorStaticBudgetGate/TestSnapshotStaticBudgetFailureBeforeListen/TestAPI2GenerationPrecision/TestSmokeControlSelftestWireContract。

---

## 1. 许可、隔离与阶段闸门

执行方式：用户2026-10-06批准按推荐**Subagent-driven**执行T0及A+B+C，每个T任务 fresh implementer，随后独立spec/quality review，跨任务结果由controller整合。本dispatch只执行T0，无递归subagents；其余任务由controller继续安排。无subagent工具且用户选inline时才用executing-plans。
已settled项（多文件、测试、普通integration、文档、review修复）一律implementer-first；不因长度/现有General会话升级。只有IMPLEMENTER_BLOCKED具体证据或不可安全拆分的复杂集成，才General并写Escalation reason；新bounded修复fresh implementer。
每任务先RED（新行为缺失，不能用网络/工具缺失假RED），再最小代码/GREEN与review；V1已有绿characterization如实记录，不伪造失败。
每任务最后：[ ]复核spec＋diff＋安全/资源oracle；[ ]登记新scope evidence；**仅另获commit许可**时检查status/diff/log并只stage该任务文件、正常hooks提交，推荐message在各任务尾；否则不stage/commit。
任务接口与文件有串行责任；可并行只限无共享文件且前置接口已稳定的独立测试分析，不并发写同一app/schema/DTO。

| Phase | Tasks与可运行结果 | 技术stop gate |
|---|---|---|
| T0 | 新隔离workspace、锁定工具链、旧baseline测量 | 工具/依赖或隔离许可不满足即停；当前未执行 |
| A | T1–T3：严格V2检查、immutable graph、print-only三Provider与offline doctor | Scoped Go＋原V1/CLI回归；V2 serve仍安全拒绝，本阶段不是用户目标完成 |
| B | T4–T11：003、pinning、单URL-selector、generic tools/stream、Core API2，fake上游实际路由 | 所有data/store/session/Core任务绿＋共享ID工具轮次/restart；CLI/TUI未接入项显式pending，不打release包/不声称full suite PASS |
| C | T12–T18：完整observations、Go/TS客户端、CLI/TUI、迁移drills、平台/native/package与最终证据 | 全required suite/typecheck/build/reviews与material findings闭合；未运行native平台单列NOT_RUN，用户验收 |

跨Phase以已批准实施计划范围为限；若实施仅授权某Phase，gate后停等新授权。计划/执行方式未批准时所有Phase都不可启动。
Phase B改变API2合同后，旧TUI/平台oracle尚待C更新；暂时不兼容是明确partial deliverable，不以排除老测试制造整体绿。

## 2. 一致接口与依赖图（实现命名约定）

`routeidentity → stdlib`；`configured → routeidentity + stdlib`；`config → configured`；`store → routeidentity`；`gateway/upstream → routeidentity + 现有config/jsonstrict`；`session → config/configured/store/gateway/upstream`；`app → 上述组合`；`control → 脱敏DTO，不store`。
不让routeidentity导入config/jsonstrict（当前jsonstrict依赖config，反向会成环）；flat identity的canonical回序列化即可拒duplicate/missing/null，不另写通用JSON scanner。
旧provider.Validate/SupportsProfile、model.ValidateOffering、endpoint.Validate继续仅验证legacy shadow；不扩大002 pairing。configured使用自己的typed connection/model/route records，复用domain ID语义，不伪造timestamp。

### 2.1 T1唯一私有身份类型与URL规则

下列代码是未来实现接口内容，不是在本轮执行；只列签名的段落为跨任务合同，不是可直接编译的完整Go文件。所有引用的新符号均在本节或其owning task定义；stdlib imports按代码所用添加。

```go
// internal/routeidentity/identity.go，字段顺序/JSON tags禁止变化。
type RouteIdentity struct {
    Version int `json:"version"`
    EndpointID string `json:"endpoint_id"`
    OfferingID string `json:"offering_id"`
    ProviderID string `json:"provider_id"`
    ModelID string `json:"model_id"`
    BaseURL string `json:"base_url"`
    Adapter string `json:"adapter"`
    WireProfile string `json:"wire_profile"`
    UpstreamModel string `json:"upstream_model"`
    CredentialSource string `json:"credential_source"`
    CredentialEnv string `json:"credential_env"`
    CredentialFile string `json:"credential_file"`
    CredentialProviderID string `json:"credential_provider_id"`
    ContextLimit int64 `json:"context_limit"`
    OutputLimit int64 `json:"output_limit"`
    SupportsTools bool `json:"supports_tools"`
    SupportsStream bool `json:"supports_stream"`
    ProviderSlug string `json:"provider_slug"`
    ZDR bool `json:"zdr"`
    MaxPromptPrice string `json:"max_prompt_price"`
    MaxCompletionPrice string `json:"max_completion_price"`
}
type Reference struct { Source, Env, File, ProviderID string }
type Error struct { Code string }
func (e *Error) Error() string { return e.Code }
const (
    ProfileOpenAI = "openai-chat-v1"; ProfileGo = "go-deepseek-v1"; ProfileOR = "openrouter-deepseek-v1"
    AdapterOpenAI = "openai_compatible"; AdapterGo = "opencode_zen"; AdapterOR = "openrouter"
    SourceNone = "none"
)
func CanonicalBaseURL(raw, adapter, source string) (string, error)
func ChatURL(canonicalBase string) string // validated base + "/chat/completions"
func CanonicalDecimal(raw string) (string, error)
func ValidateReference(ref Reference) error // lexical only, no env/Stat
func CredentialPathReason(path string, windows bool) string // 原V1词法规则完整复用，非V2新bounds
func Validate(r RouteIdentity) error
func CanonicalJSON(r RouteIdentity) ([]byte, error) // Validate + json.Marshal
func ParseCanonicalJSON(raw []byte) (RouteIdentity, error)
func Fingerprint(r RouteIdentity) (string, error) // canonical bytes SHA256 hex
```

所有leaf错误固定route_identity_invalid/route_url_invalid/route_reference_invalid；config在T2归类为获批config_*，store归store_schema_malformed/invalid_input，HTTP不公开leaf数据。
Validate只检查typed字段、不能回调CanonicalJSON形成递归；CanonicalJSON先Validate、json.Marshal后检查≤32768。ParseCanonicalJSON先≤32768、DisallowUnknownFields＋单值EOF，再CanonicalJSON并bytes.Equal；未知/重复/missing/null/错序/尾空白均不能等于canonical bytes。V1无此要求，不拿新schema验证legacy fingerprint字符串。
decimal用字符串去整数前导零/小数尾零，zero="0"；不big.Rat.RatString/float。Reference保留字面值，URL按spec规范化；chat URL不重复持久。

### 2.2 T2配置与不可变图

```go
// config/document.go；原Config/Parse/Validate/Revision/TargetFingerprint不改签名。
type Document struct {
    SchemaVersion int
    Server Server
    Legacy *Config // exactly one of Legacy/Current
    Current *configured.CompiledCurrentGraph
}
func ParseDocument(raw []byte) (Document, error)
func PublicRevision(doc Document) string // static redacted projection only
func PrivateRevision(doc Document) string // V1=Revision；V2私有normalized输入hash

// configured/graph.go，值records不是持久registry records。
type Provider struct { ID, DisplayName, Adapter, BaseURL string; Enabled bool; Credential routeidentity.Reference }
type Model struct { ID, DisplayName string; Enabled bool; ContextLimit, OutputLimit int64 }
type Offering struct {
    ID, ProviderID, ModelID, UpstreamModel, WireProfile string
    Enabled, SupportsTools, SupportsStream bool
    ProviderSlug, MaxPromptPrice, MaxCompletionPrice string
    ZDR bool
}
type Endpoint struct { ID, DisplayName, PathPrefix, OfferingID string; Enabled bool }
type Input struct {
    DataAddr, ControlAddr string
    Providers []Provider; Models []Model; Offerings []Offering; Endpoints []Endpoint
}
type CompiledCurrentGraph struct {
    providers map[string]Provider; models map[string]Model
    offerings map[string]Offering; endpoints map[string]Endpoint
    byPath map[string]string
    dataAddr, controlAddr, publicRevision, privateRevision string
}
type RequestContext struct { EndpointID, PathPrefix, Resource string } // Resource=models/chat
type Error struct { Code string }
func (e *Error) Error() string { return e.Code }
func Compile(input Input) (*CompiledCurrentGraph, error)
func (g *CompiledCurrentGraph) Providers() []Provider
func (g *CompiledCurrentGraph) Models() []Model
func (g *CompiledCurrentGraph) Offerings() []Offering
func (g *CompiledCurrentGraph) Endpoints() []Endpoint
func (g *CompiledCurrentGraph) ResolvePath(rawRequestURI string) (RequestContext, error)
func (g *CompiledCurrentGraph) DefaultRoute(endpointID string) (routeidentity.RouteIdentity, error)
func (g *CompiledCurrentGraph) DeclaredRoute(endpointID, offeringID string) (routeidentity.RouteIdentity, error)
func (g *CompiledCurrentGraph) PublicRevision() string
func (g *CompiledCurrentGraph) PrivateRevision() string
```

Compile复制四类records至private maps，map key=ID；methods返回值或新slice；Reference仅string，无secret或mutable pointers。typed maps具体字段名providers/models/offerings/endpoints/byPath/dataAddr/controlAddr，非抽象Repository。
ResolvePath返回固定configured.Error{Code:invalid_path/endpoint_not_found/endpoint_unavailable}；DeclaredRoute无对象/停用链返回route_unavailable（session统一409），不返回DB旧payload。
PublicRevision静态列白名单与spec§11一致，排除credential状态/时间/URL/ref/private hash；PrivateRevision私有。先定义此处实现，不等control DTO生成才补ConfigCheck revision。

### 2.3 T5–T10数据链签名

```go
// store: Binding追加V2 *routeidentity.RouteIdentity；RequestRecord追加V2 *RouteIDs。
type RouteIDs struct { EndpointID, OfferingID, ProviderID, ModelID string }
// StartInput追加CostKind *string；V2由identity profile确定，V1保持nil-start行为。
// LoadBinding(ctx,hash,model)、Start(ctx,StartInput)、RebindExpired(ctx,StartInput)签名保持。
// SnapshotSession追加V2 *RouteIDs，private JSON只在LoadBinding/逐行guard读取。

// gateway: 原ValidateChatRequest供V1，另加两步；使用现有ValidatedRequest。
func ValidateConfiguredChatRequest(raw []byte) (ValidatedRequest, error)
func ValidateSelectedConfiguredRequest(req ValidatedRequest, identity routeidentity.RouteIdentity) error

// upstream: 原Prepare供V1。
func PrepareConfigured(identity routeidentity.RouteIdentity, body json.RawMessage,
    credential, sessionHMAC string) (PreparedRequest, error)

// session: Deps追加Current *configured.CompiledCurrentGraph；NewService在Current非nil时不建calendar。
func IdentifyEndpoint(headers http.Header, endpointID string, installationSecret []byte) (string, error)
func (s *Service) BeginConfigured(ctx context.Context, endpointID, sessionHMAC string,
    request gateway.ValidatedRequest, receipt time.Time) (*Selection, error)
// Selection追加V2 *routeidentity.RouteIdentity；其它V1字段不删；V2DispatchBand=routing.Band("manual")。
type ConfiguredCredentialObservation struct { ProviderID string; State CredentialState; CheckedAt time.Time }
func (s *Service) ConfiguredCredentialObservations() []ConfiguredCredentialObservation

// app: 原NewDispatcher/NewSnapshotProducer包装V1，保持已有seams/test入口。
// NewDocumentDispatcher真实production模式构造由T9先产出；DispatchConfigured/HTTP接入由T10产出。
func loadDocument(path string) (config.Document, error)
func NewDocumentDispatcher(doc config.Document, st *store.Store, q *store.CompletionQueue, secret []byte) (*Dispatcher, error)
func (d *Dispatcher) DispatchConfigured(ctx context.Context, w http.ResponseWriter,
    rc configured.RequestContext, header http.Header, body json.RawMessage) error
func ensureDocumentRegistry(ctx context.Context, st *store.Store, doc config.Document, nowMS int64) error
func NewDocumentSnapshotProducer(doc config.Document, path string, st *store.Store,
    d *Dispatcher, q *store.CompletionQueue) (*SnapshotProducer, error)
func printStatus(out io.Writer, snapshot control.Snapshot)
```

SQL Version 1/2 fixture path不能引用新列；Store追加schemaVersion int64，由Open赋值，已有手工Store fixtures显式设对应version，不用猜列数。V3完整读取bundle对比，包括legacy输入遇V2 row冲突；V1/V2同时共用原Start事务/TTL/cap。
全Core只构造一个Service（mode二选一），不是每Endpoint一个10000-key map。V2 credential observations另按Provider ID的最多8项map，none不record伪checked time；旧TargetID观察语义不改。
T9的snapshot预算fixture依赖链固定为T8 NewService(Deps.Current) → T9 app/dispatch.go NewDocumentDispatcher → T9 newBudgetProducerArgs → NewDocumentSnapshotProducer；不能引用T10未实现方法或用test-only stub替代production dispatcher。

### 2.4 T9/T12–T14观察与客户端类型

Go保留旧ProviderSummary/ModelSummary/OfferingSummary/EndpointSummary用于RegistrySnapshot，新增ConfiguredProviderSummary/ConfiguredModelSummary/ConfiguredOfferingSummary/ConfiguredEndpointSummary；不可用相同router填旧PublicModelAlias。
Snapshot新增RoutingMode string、Configured ConfiguredSnapshot、LegacySettings *LegacySettings；Status移calendar字段至LegacySchedule *LegacyScheduleStatus。
Settings仅ConfigPath/DataAddr/ControlAddr/SessionIdleTTLSeconds；LegacySettings含LocalModel/CalendarTimezone/PeakWeekdays/PeakWindows/Targets；RegistrySnapshot追加Source；ConfiguredSnapshot字段完全照spec§11.2。
Session.Generation、RecentRequest.BindingGeneration为string；两者追加LocalModel string、RouteIdentity *RouteIdentitySummary（仅四IDs）；Generation在store保持int64。
UsageToday追加OpenAICompatible UsageGroup；SnapshotData同名聚合字段。ConfiguredCredentialObservation只更新当前DTO，不能更新retained shadow。
`control.DecodeSnapshot(raw,expected)`签名保持但只API2；`marshalSnapshot`仍唯一REST/SSE serializer。TS直接用生成同名DTO，不手写另一套type；cloneSnapshot所有nested pointers/objects/arrays深拷贝并freeze。
T3 runDoctor取得loadDocument后的doc，V1仍调用原`diagnose(ctx,*doc.Legacy,path,state,live)`，但在任何Marshal/print之前覆盖`report.ConfigRevision=config.PublicRevision(doc)`；diagnose私有hash可内部留存，不向CLI传播，resolver/probe次数、flags与exit行为不改。
T9拥有生产`validateStaticSnapshotBudget(s control.Snapshot) error`（internal/app/snapshot_budget.go）；control/snapshot.go新增`ErrSnapshotStaticBudget=errors.New("control_snapshot_static_budget")`固定sentinel。NewDocumentSnapshotProducer返回前必调用它；原NewSnapshotProducer的V1 wrapper也经过该调用，不用config cap或运行期serializer代替。
T9定义test-only seam所在private constructor `newDocumentSnapshotProducer(doc config.Document,path string,st *store.Store,d *Dispatcher,q *store.CompletionQueue,checkStaticBudget func(control.Snapshot) error)(*SnapshotProducer,error)`；生产exported constructor传真实guard，private nil参数也回到真实guard，不提供config/全局禁用开关。

## 3. 文件责任与串行归属

| 责任 | 新增/修改路径 | Owner顺序 |
|---|---|---|
| 私有身份/URL/ref纯规则 | 新internal/routeidentity/{identity.go,url.go,reference.go,identity_test.go,url_test.go} | T1 |
| 文件schema/compile | 新internal/config/{document.go,v2.go,document_test.go,v2_test.go}；新internal/configured/{graph.go,path.go,revision.go,graph_test.go,path_test.go}；新configs/example-v2.toml | T2，path请求oracle T10 |
| offline CLI | internal/app/run.go、doctor.go、integrate.go及*_test.go；新internal/app/config_document_test.go、integrate_v2_test.go；V1doctor公开revision oracle放config_document_test.go | T3；status T9；inspection T13 |
| nullable身份迁移 | 新internal/store/migrations/003_configured_binding_identity.sql、schema_configured.go、configured_schema_test.go；migrations.go/sqlite.go与原schema tests/fixtures | T4 |
| 同事务DAO/读取 | bindings.go、requests.go、snapshot.go、recovery/retention tests；新configured_bindings_test.go/configured_snapshot_test.go | T5，drills T15 |
| V2入站/准备/relay | 新gateway/configured_validate.go及_test；upstream/configured_prepare.go及_test；gateway/relay.go/新chat_shape.go；usage/normalize.go | T6/T7，V1 helpers不改合同 |
| key/pinning | session/identity.go、service.go、observations.go；新configured_service.go及_test、configured_identity_test.go | T8 |
| API2 Core合同与dispatcher模式构造 | api/control.openapi.yaml；control/{dto.go,snapshot.go,decode.go,control_test.go,decode_test.go}；generated apps/tui/src/api/schema.d.ts；app/snapshot.go/registry_snapshot.go/control_client.go/status tests；app/dispatch.go/dispatch_test.go真实NewDocumentDispatcher；新app/snapshot_budget.go/snapshot_budget_test.go，guard error映射在app/serve.go | T9先产dispatcher＋生产预算guard，T10prelisten，T12容量proof，Go decoder/source T13 |
| serve/data/transport接入 | app/serve.go、dispatch.go（消费T9构造器/实现DispatchConfigured）、transport.go、registry_bootstrap.go及tests；新configured_serve_test.go；tests/integration/configured_endpoints_test.go | T10/T11，不重做T9构造API |
| TUI | api/client.ts/events.ts/decode.ts、state/store.ts/connection.ts/test-fixtures.ts、screens/overview/providers/models/sessions/settings、components/status-line、app.tsx及apps/tui/tests | T13协议/T14投影，不新增编辑页 |
| 平台契约 | scripts/smoke/package-smoke.sh/.ps1、tests/platform/{package_test.go,smoke_commands_test.go,smoke_unix_test.go,registry_identity_test.go}；新configured_package_test.go | T16/T17；cursor/Job代码仅oracle真需变更才改 |
| 打包身份/源码evidence | 复用scripts/build/main.go、build-tui-options.ts、build-tui.ts、scripts/package/main.go/pkgbuild，非必需不重构；README/docs/quickstart、新docs/evidence/config-driven-endpoints | T17/T18 |

共享app/run按T3→T9→T13串行；app/dispatch.go按T7 cost分类→T9真实模式构造→T10公开DispatchConfigured接入；store snapshot按T5→T9/T12；DTO/schema按T9→T12→T13→T14；integration旧API期望在T9/10移植，TUI restart在T14完成，native oracle在T16完成。
所有现有test更新只改变必要的新合同期待；不删安全/故障用例、不放宽typecheck或把失败改skip。写新file前执行者先确认父目录，再用apply_patch。

## 4. Tasks：所有checkbox当前未执行

### Task 0（T0）：执行许可、隔离workspace、工具与真实baseline

**Files:** 本任务只新scope私有ledger/evidence，不改product。执行时加载using-git-worktrees；当前不创建workspace。
**Interfaces:** 产出WORK_ROOT、EVIDENCE_ROOT、GO_BIN、BUN_BIN、OLD_ROUTER五个绝对路径。WORK_ROOT/EVIDENCE_ROOT/OLD_ROUTER在新scope；GO_BIN/BUN_BIN可为用户提供的既有只读合格路径，不复用其旧ledger/执行工作树；SRC_HEAD为实际40-hex HEAD。

- [ ] 用户批准本计划并选择本期执行方式/实施范围；依赖安装/下载不足时单独请求，不复用Slice1许可。
- [ ] 建新隔离branch/workspace，基于精确HEAD；将获批spec＋计划的当前bytes纳入新workspace（只复制两docs，不搬旧private ledger）。采用唯一config-driven-endpoints ledger，旧feature/registry-readonly-slice-1只读、不作为执行目录。
- [ ] 工具事实区分：Controller在main普通`go version`观测auto selection为go1.25.0；`GOTOOLCHAIN=local go version`仍为go1.24.5；PATH的Bun=1.2.20。tsc=5.9.2与@types/bun=1.3.14已匹配；不能笼统说Go1.25缺失或现在必须安装。
- [ ] T0使用两个已知**只读候选**：GO_BIN=`$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.25.0.darwin-arm64/bin/go`；BUN_BIN=`$HOME/Git/How/How/ModelRouter/model-router-registry-readonly/.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/tools/bun-install/node_modules/.bin/bun`。执行授权后先检查exact文件存在/可执行，分别运行`GOTOOLCHAIN=local "$GO_BIN" version`与`"$BUN_BIN" --version`，预期go1.25.0 darwin/arm64与1.3.14；记录真实回执，不把Controller事实当本stage新验证。
- [ ] 只在新WORK_ROOT执行，process-local PATH把上述binary所在目录前置、ROUTER_BUN设绝对BUN_BIN、GOTOOLCHAIN=local/GOPROXY=off；无shellrc/global config改动。Bun候选路径不赋予旧ledger/workspace写权限，不以旧目录作为workdir，不搬旧证据或依赖安装授权。候选不可用或缺锁定依赖才NOT_RUN暂停等用户提供/另授权新scope安装；不auto下载。
- [ ] 执行baseline（本轮NOT_RUN）：`go run ./scripts/verify fast`、`integration`、`race`、`platform`，`./node_modules/.bin/tsc --noEmit --project tsconfig.json`、`go vet ./...`。记录existing失败/NOT_RUN，不以工具缺失算feature RED。
- [ ] 在新private bin目录构建**旧**d5fe3fe Core为OLD_ROUTER（`go build -o "$OLD_ROUTER" ./cmd/router`）；仅在构建授权之后，保存源码SHA与binary SHA。后续旧binary拒003drill不能临时从新源假装旧版。
- [ ] Review baseline/isolation/evidence权限；无commit动作。当前所有product验证与旧binary构建未运行。

### Task 1（T1）：唯一URL/reference/typed identity纯包

**Files:** 新internal/routeidentity/identity.go、url.go、reference.go及对应tests。依赖stdlib，不读config/store/upstream。
**Interfaces:** 产出§2.1全部函数与常量；Compile/store/prepare统一用这些规则。

- [ ] RED tests：TestCanonicalLoopbackRejectsLookalikes、TestRouteIdentityCanonicalBytes、TestReferenceVariantsAreClosed。首个测试主体可直接使用：

```go
func TestCanonicalLoopbackRejectsLookalikes(t *testing.T) {
    for _, u := range []string{"http://localhost:11434/v1", "http://127.0.0.1.evil:11434/v1",
        "http://127.0.0.2:11434/v1", "http://2130706433:11434/v1", "http://[::1%25lo0]:11434/v1",
        "http://127.0.0.1:11434/v1?", "https://name.example.invalid/v1"} {
        if _, err := CanonicalBaseURL(u, AdapterOpenAI, SourceNone); err == nil { t.Fatalf("accepted forbidden URL") }
    }
    got, err := CanonicalBaseURL("http://127.0.0.1:11434/v1/", AdapterOpenAI, SourceNone)
    if err != nil || got != "http://127.0.0.1:11434/v1" { t.Fatal("literal loopback canonicalization") }
}
```

- [ ] Run `go test ./internal/routeidentity -count=1`，预期新函数/包缺失或不合契约FAIL；记录真正原因。
- [ ] 最小实现：url.Parse后拒User/RawQuery/ForceQuery/Fragment/raw?#/%/反斜线；netip.ParseAddr＋IPv4/IPv6canonical回比较（mapped/zone拒）、DNS label正则/长度、port规范十进制；local仅127.0.0.1/::1；HTTP须generic+local+显式port，none须generic+local。path段字符/`.`/`..`/重复slash按spec检查，非任意URL.ResolveReference。
- [ ] 必须先对host形状分支：含冒号/brackets、全数字或数字点的候选必须作为literal解析，ParseAddr失败直接拒，不能落回DNS label许可；测试https://2130706433及https://127.000.0.1也在env模式拒，不是只测none拒远程。
- [ ] ValidateReference按V2 env/opencode/none变体presence互斥、128/4096/256边界与原设备词法规则。CredentialPathReason只搬原V1 path/device词法逻辑，config原同名private函数保wrapper，V1不调用V2的长度/env-name/control限制；所有原Windows/Unix路径测试应原样通过。Validate identity只typed字段，JSON长度由CanonicalJSON处理，无platform I/O。

```go
func Fingerprint(r RouteIdentity) (string, error) {
    b, err := CanonicalJSON(r); if err != nil { return "", err }
    sum := sha256.Sum256(b)
    return hex.EncodeToString(sum[:]), nil
}
// ParseCanonicalJSON: bounded decoder→DisallowUnknownFields→EOF→CanonicalJSON→bytes.Equal。
// canonical JSON回比较测试同时覆盖重复键、漏空字段、显式null、乱序、尾空白；不依赖jsonstrict/config。
```

- [ ] GREEN：same go test；补URLs2048/2049、port前导零、https local none、remote env、opencode device/path边界，identity display/path不在struct而model/ref/caps/policy变更改hash，secret值无入口。`go test ./internal/config ./internal/provider ./internal/model ./internal/endpoint -count=1`保旧domain。
- [ ] Independent review：NoAuth必须双条件；不会接受DNS解析成loopback；所有Errors仅Code。commit仅另授权，message `feat: add configured route identity validation`。

### Task 2（T2）：strict Document、TOML presence、immutable CompiledCurrentGraph

**Files:** §3配置/图newfiles；新configs/example-v2.toml逐字使用获批spec§3.4（含三Offering tools/stream=true）；原config.go/validate.go仅共享词法抽取，不改变V1算法。
**Interfaces:** ParseDocument、Compile、ResolvePath、DefaultRoute/DeclaredRoute与两revision。

- [ ] RED：TestDocumentV2ClosedSchema/TestConfiguredGraphCopiesInputs/TestPublicRevisionExcludesPrivateRouteFields。最小schema分流如下，测试raw从`../../configs/example-v2.toml`用os.ReadFile读取（非env），校验三Endpoint/default profile及review能力true；再strings.Replace一次删除必需source、增加inline api_key等失败。
- [ ] Run `go test ./internal/config ./internal/configured -count=1`，预期ParseDocument/Compile缺失；不借V1Parse拒新键当完成。
- [ ] 使用raw FileV2与ProviderFile/ModelFile/OfferingFile/EndpointFile的**pointer required/optional fields**，presence不能用零值推断。V2仅获批键；enabled默认true、supports默认false，session omitted=24h。初次schema probe只识别schema_version，第二次对应strict decoder。

```go
// config/v2.go的完整raw field集合；pointer区别省略/空值/false，随后转configured.Input。
type FileV2 struct {
    SchemaVersion *int `toml:"schema_version"`; Server Server `toml:"server"`
    Session *SessionFile `toml:"session"`
    Providers map[string]ProviderFile `toml:"providers"`; Models map[string]ModelFile `toml:"models"`
    Offerings map[string]OfferingFile `toml:"offerings"`; Endpoints map[string]EndpointFile `toml:"endpoints"`
}
type SessionFile struct { IdleTTL *string `toml:"idle_ttl"` }
type ProviderFile struct {
    DisplayName *string `toml:"display_name"`; Adapter *string `toml:"adapter"`; BaseURL *string `toml:"base_url"`
    CredentialSource *string `toml:"credential_source"`; CredentialEnv *string `toml:"credential_env"`
    CredentialFile *string `toml:"credential_file"`; CredentialProviderID *string `toml:"credential_provider_id"`
    Enabled *bool `toml:"enabled"`
}
type ModelFile struct {
    DisplayName *string `toml:"display_name"`; ContextLimit *int64 `toml:"context_limit"`
    OutputLimit *int64 `toml:"output_limit"`; Enabled *bool `toml:"enabled"`
}
type OfferingFile struct {
    Provider *string `toml:"provider"`; Model *string `toml:"model"`; UpstreamModel *string `toml:"upstream_model"`
    WireProfile *string `toml:"wire_profile"`; Enabled *bool `toml:"enabled"`
    SupportsTools *bool `toml:"supports_tools"`; SupportsStream *bool `toml:"supports_stream"`
    ProviderSlug *string `toml:"provider_slug"`; ZDR *bool `toml:"zdr"`
    MaxPromptPrice *string `toml:"max_prompt_price_usd_per_million"`
    MaxCompletionPrice *string `toml:"max_completion_price_usd_per_million"`
}
type EndpointFile struct {
    DisplayName *string `toml:"display_name"`; PathPrefix *string `toml:"path_prefix"`
    Offering *string `toml:"offering"`; Enabled *bool `toml:"enabled"`
}
```

```go
func ParseDocument(raw []byte) (Document, error) {
    if len(raw) > 1<<20 { return Document{}, &Error{Code: "config_capacity"} }
    var probe struct { SchemaVersion *int `toml:"schema_version"` }
    if err := toml.Unmarshal(raw, &probe); err != nil { return Document{}, &Error{Code: CodeInvalidSyntax} }
    if probe.SchemaVersion == nil { return Document{}, &Error{Code: CodeInvalidSchema} }
    if *probe.SchemaVersion == 1 {
        legacy, err := Parse(raw); if err != nil { return Document{}, err }
        return Document{SchemaVersion: 1, Server: legacy.Server, Legacy: &legacy}, nil
    }
    if *probe.SchemaVersion != 2 { return Document{}, &Error{Code: CodeInvalidSchema} }
    // decodeV2(raw)拥有严格decoder/安全分类；T2在v2.go定义该函数，返回FileV2。
    source, err := decodeV2(raw); if err != nil { return Document{}, err }
    return compileV2(source) // T2定义：presence→normalized Input→Compile→Document
}
```

- [ ] Compile具体private maps，copy输入、sort返回slices；校验8/16/32/16、所有链/唯一triples/path保留段/至少启用一入口。DeclaredRoute只能从匹配当前声明构造§2.1身份，停用/缺失返回route_unavailable，无旧DB访问；DefaultRoute仅读取Endpoint选择。
- [ ] 定义decodeV2(raw []byte)(FileV2,error)、compileV2(source FileV2)(Document,error)在此任务；raw structs各字段exact toml tag与spec表一致，不导出泛型extensions。FileV2.Server沿用Server；schema字段必需；所有互斥unused字段即使空也拒，inline secret未知键仅回Code。
- [ ] PublicRevision由静态redacted sorted typed projection算SHA：含public display/IDs/adapter/enabled/source kind/model limits/caps/path/selection/listeners，无URL/ref/secret/private hash/observations；PrivateRevision单独hashnormalized文件，V1沿用原Revision私有记录用途。
- [ ] GREEN same command；全部缺字段/错类型/unknown/duplicate/cap+1/Unicode控制/limits/OR pairing、false默认、停用默认链、old Offering保留、Graph返回slice修改不能影响内部；V1 original config suite和TargetFingerprint golden必须原样。
- [ ] Review配置例子完整语法/字段＋NoAuth闭合，无importcycle。commit仅另授权 `feat: parse immutable TOML v2 endpoint graphs`。

### Task 3（T3）：Phase A offline config check、doctor与print-only fragments

**Files:** app/run.go、doctor.go、integrate.go与新config_document_test.go/integrate_v2_test.go；TestLegacyDoctorPublicRevisionOracle放config_document_test.go；沿用openCodeFragmentJSON V1 wrapper。
**Interfaces:** loadDocument(path)、新增openCodeDocumentFragmentJSON(doc config.Document,dataTokenPath string)([]byte,error)；现有cli Run和V1 diagnose/probe签名不变，runDoctor负责以doc覆盖输出revision。

- [ ] RED TestConfiguredCandidatePrintDoesNotActivate/TestConfiguredDoctorDoesNotResolve/TestConfiguredPrintThreeProvidersWithRouter：用t.TempDir写合成完整例子、Run --config/--state-dir；未设置EXAMPLE_* key且token文件不存在时config check/print仍成功；不创建state/DB/auth-file。
- [ ] 先新增真正privacy RED TestLegacyDoctorPublicRevisionOracle：使用合法V1示例，仅将两个env reference改为受控synthetic names；普通doctor --json不live，用合成env值避免真实credential读取。当前doctor.go:106完整private config.Revision会出现在82–88的JSON，测试必须首先因这个oracle失败，不以V2不支持或tool缺失代替。

```go
// internal/app/config_document_test.go；T2 PublicRevision已定义；不打印cfg/ref/hash值。
func TestLegacyDoctorPublicRevisionOracle(t *testing.T) {
    raw, err := os.ReadFile("../../configs/example.toml"); if err != nil { t.Fatal("fixture read") }
    raw = []byte(strings.NewReplacer("OPENCODE_GO_API_KEY","DOCTOR_PRIVATE_REF_GO", "OPENROUTER_API_KEY","DOCTOR_PRIVATE_REF_OR").Replace(string(raw)))
    t.Setenv("DOCTOR_PRIVATE_REF_GO","synthetic-go-key")
    t.Setenv("DOCTOR_PRIVATE_REF_OR","synthetic-or-key")
    doc, err := config.ParseDocument(raw); if err != nil || doc.Legacy == nil { t.Fatal("legal legacy fixture") }
    private := config.Revision(*doc.Legacy)
    wantPublic := config.PublicRevision(doc)
    if private == wantPublic { t.Fatal("fixture does not distinguish public and private revisions") }
    root := t.TempDir(); configPath := filepath.Join(root,"config.toml"); statePath := filepath.Join(root,"state")
    if err := os.WriteFile(configPath,raw,0600); err != nil { t.Fatal("fixture write") }
    var out, stderr bytes.Buffer
    code := Run(context.Background(),[]string{"--config",configPath,"--state-dir",statePath,"doctor","--json"},&out,&stderr)
    var report doctorReport
    if code != ExitSuccess || json.Unmarshal(out.Bytes(),&report) != nil { t.Fatal("legacy doctor report") }
    if report.ConfigRevision != wantPublic || bytes.Contains(out.Bytes(),[]byte(private)) || bytes.Contains(stderr.Bytes(),[]byte(private)) {
        t.Fatal("legacy doctor leaked private revision or omitted public revision")
    }
    if report.Live || len(report.Targets)!=2 { t.Fatal("legacy diagnose behavior changed") }
}
```

- [ ] Run `go test ./internal/app -run 'TestLegacyDoctorPublicRevisionOracle|TestConfigured(CandidatePrint|Doctor|Print)' -count=1`；privacy用例当前V1可运行、只读synthetic env、无live/DNS，不新增诊断reader权限或对外probe。
- [ ] loadDocument复用readBoundedFile1MiB→ParseDocument；config check用PublicRevision。runDoctor V2只shape/source not_checked/none not_required，不resolve/Stat，--live V2unsupported；V1仍`report:=e.diagnose(e.ctx,*doc.Legacy,configPath,stateDir,*live)`，随后**在json.MarshalIndent/printDoctorReport前**`report.ConfigRevision=config.PublicRevision(doc)`。不改变V1resolve/probe、旧flags/exit2/3/4和liveFailure逻辑；config.Revision/TargetFingerprint私有用途不改。

```go
// openCodeDocumentFragmentJSON内V2分支的核心构造；disabled Endpoint跳过。
providers := map[string]openCodeProvider{}
for _, ep := range doc.Current.Endpoints() {
    if !ep.Enabled { continue }
    identity, err := doc.Current.DefaultRoute(ep.ID); if err != nil { return nil, err }
    providers["local-router-"+ep.ID] = openCodeProvider{
        NPM: "@ai-sdk/openai-compatible", Name: ep.DisplayName,
        Options: openCodeOptions{BaseURL: "http://"+doc.Server.DataAddr+ep.PathPrefix+"/v1", APIKey: "{file:"+dataTokenPath+"}"},
        Models: map[string]openCodeModel{"router": {Name: ep.DisplayName,
            Limit: openCodeLimit{Context: identity.ContextLimit, Output: identity.OutputLimit}}},
    }
}
```

- [ ] stdout JSON仅上述fragment，candidate/公开revision提示发stderr保证stdout可解析；不添加未知tool metadata，不写OpenCode文件，不读tokenbytes。init原V1模板不变；Phase A runServe解析V2后明确ExitUnavailable“configured routing not yet available”，不能误启动V1/访问旧shadow来兜底。
- [ ] GREEN owning tests＋`go test ./internal/config ./internal/configured ./internal/app -count=1`，原CLI/V1integrate/doctor回归；fake source错误/inline sentinel不能进stderr，no secret/DNS/paid hooks。
- [ ] Review Gate A：只有offline配置与打印可用，不声明用户subagent目标完成。commit仅另授权 `feat: expose offline configured endpoint setup`。

## Gate A（所有项未来执行）

- [ ] T1–T3 GREEN/review闭合，记录command/SHA/runtime；V2Serve暂拒已明确；cap测试与V1characterization保留。
- [ ] 执行范围若仅Phase A，到此停；若全计划实施已获授权才继续B。不可把打印成功当tools/stream/network验证。

### Task 4（T4）：003追加nullable身份、exact schema与非变异preflight

**Files:** store/migrations/003_configured_binding_identity.sql、schema_configured.go、configured_schema_test.go；migrations.go/sqlite.go；旧registry_test.go/store_test.go中version/fixture预期。
**Interfaces:** Store.schemaVersion int64；configuredColumns() map[string][]columnSpec；validateConfiguredSchema(ctx context.Context,q schemaQueryer) error；validateConfiguredRows(ctx context.Context,q schemaQueryer) error。version1/2 guard不引用新列，version3才检查新bundle。

- [ ] RED TestConfiguredSchema003Fresh/TestConfiguredUpgrade001And002PreserveHistory/TestConfiguredMigration003Rollback/TestConfiguredMalformedPreflightPreservesBytes。先Open temp DB断言ledger max=3且八table/四index仍完全相同；当前max2应FAIL。
- [ ] Run `go test ./internal/store -run '^TestConfigured(Schema|Upgrade|Migration|Malformed)' -count=1`；record schema=2 failure，不能先改旧checksum。
- [ ] 实际migration的全部追加列如下；last column的group CHECK在其余列已存在后才加入，explicit IS NOT NULL避免SQLite CHECK(NULL)误放行partial：

```sql
ALTER TABLE session_bindings ADD COLUMN v2_identity_version INTEGER CHECK(v2_identity_version IS NULL OR (typeof(v2_identity_version)='integer' AND v2_identity_version=1));
ALTER TABLE session_bindings ADD COLUMN endpoint_id TEXT CHECK(endpoint_id IS NULL OR (typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND substr(endpoint_id,1,1) GLOB '[a-z0-9]'));
ALTER TABLE session_bindings ADD COLUMN offering_id TEXT CHECK(offering_id IS NULL OR (typeof(offering_id)='text' AND length(CAST(offering_id AS BLOB)) BETWEEN 1 AND 64 AND offering_id NOT GLOB '*[^a-z0-9._-]*' AND substr(offering_id,1,1) GLOB '[a-z0-9]'));
ALTER TABLE session_bindings ADD COLUMN provider_id TEXT CHECK(provider_id IS NULL OR (typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND substr(provider_id,1,1) GLOB '[a-z0-9]'));
ALTER TABLE session_bindings ADD COLUMN model_id TEXT CHECK(model_id IS NULL OR (typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64 AND model_id NOT GLOB '*[^a-z0-9._-]*' AND substr(model_id,1,1) GLOB '[a-z0-9]'));
ALTER TABLE session_bindings ADD COLUMN route_identity_json TEXT CHECK(
 (v2_identity_version IS NULL AND endpoint_id IS NULL AND offering_id IS NULL AND provider_id IS NULL AND model_id IS NULL AND route_identity_json IS NULL) OR
 (v2_identity_version IS NOT NULL AND v2_identity_version=1 AND endpoint_id IS NOT NULL AND offering_id IS NOT NULL AND provider_id IS NOT NULL AND model_id IS NOT NULL AND route_identity_json IS NOT NULL AND typeof(route_identity_json)='text' AND length(CAST(route_identity_json AS BLOB)) BETWEEN 1 AND 32768));
ALTER TABLE request_records ADD COLUMN v2_identity_version INTEGER CHECK(v2_identity_version IS NULL OR (typeof(v2_identity_version)='integer' AND v2_identity_version=1));
ALTER TABLE request_records ADD COLUMN endpoint_id TEXT CHECK(endpoint_id IS NULL OR (typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND substr(endpoint_id,1,1) GLOB '[a-z0-9]'));
ALTER TABLE request_records ADD COLUMN offering_id TEXT CHECK(offering_id IS NULL OR (typeof(offering_id)='text' AND length(CAST(offering_id AS BLOB)) BETWEEN 1 AND 64 AND offering_id NOT GLOB '*[^a-z0-9._-]*' AND substr(offering_id,1,1) GLOB '[a-z0-9]'));
ALTER TABLE request_records ADD COLUMN provider_id TEXT CHECK(provider_id IS NULL OR (typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND substr(provider_id,1,1) GLOB '[a-z0-9]'));
ALTER TABLE request_records ADD COLUMN model_id TEXT CHECK(
 (model_id IS NULL OR (typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64 AND model_id NOT GLOB '*[^a-z0-9._-]*' AND substr(model_id,1,1) GLOB '[a-z0-9]')) AND
 ((v2_identity_version IS NULL AND endpoint_id IS NULL AND offering_id IS NULL AND provider_id IS NULL AND model_id IS NULL) OR
  (v2_identity_version IS NOT NULL AND v2_identity_version=1 AND endpoint_id IS NOT NULL AND offering_id IS NOT NULL AND provider_id IS NOT NULL AND model_id IS NOT NULL)));
```

- [ ] append migration3；deep-copy version2 column slices再append六/五columns（all nullable、pk0）；version3 indexes exact clone四个，不加index/table/trigger。V≥2必调用原validateRegistrySchema；V3额外validateConfiguredSchema/Rows。
- [ ] schema_configured.go拥有**author-authored final CREATE TABLE DDL expectations**（原001 definition＋上述ALTER的实际最终列/CHECK位置），与sqlite_master.sql精确比较；golden来自embedded authored SQL推导，不能从被校验DB“学习”合法定义，也不能只看有列就信CHECK。
- [ ] typed storage boundary检查新增version为integer/null、ID为text/null、JSON为text/null；每binding逐行ParseCanonicalJSON及fingerprint/IDs/target_id/LocalModel=router/bandmanual一致。旧bundle全null不验证为V2、不hash重写；request全null/全有效、target_id=offering_id/modelbounded/known V2cost kind由T5 Start写边界守。
- [ ] guard在事务commit前成立，Open在read-only preflight copy、migration pool与writable surface均验证；不一次load10000×32KiB JSON。Store.schemaVersion在Open赋latest；手工001/002 fixtures显式set版本，使fixture Start/Load读旧列可继续。
- [ ] GREEN same test＋`go test ./internal/store -count=1`与CGO_ENABLED=0版本；inject after_sql/after_ledger/before_commit既有hook，rollback旧表/ledger/checksum/原行；篡改CHECK/FK/index/partialbundle/hash、too-new/坏WAL拒且源DB/sidecars bytes不变。
- [ ] 更新“Open latest=2”预期为3，同时增加**显式version2 fixture characterization**，不能删002 oracle。Review存量字段和值/旧五表schema完全不改。commit仅另授权 `feat: add nullable configured binding schema`。

### Task 5（T5）：同一Start/Rebind事务冻结身份与请求IDs，metadata读取/分类

**Files:** store/bindings.go、requests.go、snapshot.go；新configured_bindings_test.go/configured_snapshot_test.go；旧recovery/retention/completion/fixture tests必要适配。
**Interfaces:** §2.3 Binding.V2、RequestRecord.V2、RouteIDs、StartInput.CostKind；SnapshotData.OpenAICompatible；公共方法签名保持。

- [ ] RED TestConfiguredStartIdentityAtomic/TestConfiguredPartialBundleRejected/TestConfiguredLateCompletionPreservesNewGeneration/TestConfiguredCostGroupCannotBorrowLegacyTargetName。
- [ ] Run `go test ./internal/store -run '^TestConfigured(Start|Partial|Late|Cost)' -count=1`；目前Binding无V2/Start无新增列应FAIL。
- [ ] V3 SQL显式列名附六/五参数，nil V1全部写NULL；nonnull V2由CanonicalJSON及Version/IDs生成，existing row完整scan，再比较generation/target/fingerprint/**bundle**。V1输入碰V2 row也冲突，不能依旧字段匹配蒙混。

```go
// requests.go validateStart之后追加的身份一致性逻辑；不读取当前配置或secret。
if in.Binding.V2 != nil {
    identity := *in.Binding.V2
    fp, err := routeidentity.Fingerprint(identity)
    if err != nil || in.Binding.LocalModel != "router" || in.Binding.TargetID != identity.OfferingID ||
        in.Binding.TargetFingerprint != fp || in.UpstreamModel != identity.UpstreamModel ||
        in.Binding.CreatedBand != "manual" || in.DispatchBand != "manual" {
        return storeErr(CodeInvalidInput, "configured binding identity invalid")
    }
}
```

```sql
INSERT INTO session_bindings (session_hash,local_model,generation,target_id,target_fingerprint,created_band,created_at_ms,last_activity_at_ms,v2_identity_version,endpoint_id,offering_id,provider_id,model_id,route_identity_json)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(session_hash,local_model) DO NOTHING;
INSERT INTO request_records (request_id,session_hash,binding_generation,local_model,target_id,upstream_model,target_fingerprint,config_revision,decision_reason,dispatch_band,started_at_ms,dispatch_at_ms,status,downstream_commit_state,cost_kind,v2_identity_version,endpoint_id,offering_id,provider_id,model_id)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,'inflight','no',?,?,?,?,?,?);
```

两次INSERT属于已有同一个tx；nilbundle六/五NULL参数，legacy cost_kind NULL；无独立identity事务/先commit绑定再插request。

- [ ] 在store定义private `configuredBindingValues(identity *routeidentity.RouteIdentity)([]any,error)` 与`configuredRequestValues(identity *routeidentity.RouteIdentity)([]any,error)`，前者nil返回六nil、后者五nil，nonnull返回固定列顺序；仅具体SQL辅助，不通用UoW。
- [ ] RebindExpired在原generation+1/24h/无inflight检查之后，一条UPDATE同时替换target/hash/metadata/bundle，再同txinsert request；duplicate request/hook/cancel/commit失败全rollback。旧Complete/recovery/activity queries的tuple未变。
- [ ] LoadBinding按schemaVersion投影；V3完整typedscan/canonicalguard，V1/V2fixture旧projection；ReadSnapshot使用IDs/version projection（不private JSON）；旧V1历史V2=nil保留。
- [ ] SnapshotSession本身若Binding.V2已用于完整privateidentity，则ReadSnapshot的Binding不载该JSON，额外SnapshotSession.V2给四IDs；producer只能读该summary，不从nil的private字段推断成legacy。
- [ ] V2 Start.CostKind必须与profile唯一映射一致，初始估价/usage仍NULL；readUsageDay仅在v2_identity_version IS NULL时使用旧target fallback；generic Offering ID叫openrouter/opencode-go也统计OpenAICompatible，不归legacy。Complete允许新增kind，其余状态/金额规则不变。
- [ ] GREEN owning tests＋store完整suite，V1 historical structs值不变（V2=nil），10000 cap跨Endpoint计数、expired cleanup保护任意generation inflight，32KiB typedJSON/source类型篡改拒绝、no FK到shadow。
- [ ] Review SQL columns顺序/nullable/storage types、同tx rollback、metadata无ref/secret回传。commit仅另授权 `feat: persist configured route identities atomically`。

### Task 6（T6）：两步V2入站验证与selected route准备

**Files:** gateway/configured_validate.go/configured_validate_test.go；upstream/configured_prepare.go/configured_prepare_test.go；旧validate/prepare helpers可复用但V1返回值/fixtures不变。
**Interfaces:** ValidateConfiguredChatRequest、ValidateSelectedConfiguredRequest、PrepareConfigured；upstream常量新增OpenAIChatV1=Profile("openai-chat-v1")。

- [ ] RED TestConfiguredRouterModelIsNotSelector/TestConfiguredSelectedCapabilities/TestConfiguredPrepareNoAuthAndRewrite/TestConfiguredLegacyProfilesKeepConstraints。
- [ ] Run `go test ./internal/gateway ./internal/upstream -run '^TestConfigured' -count=1`，当前generic/none/router不存在应FAIL。
- [ ] 第一阶段共享jsonstrict扫描body8MiB/depth64/duplicate，model必须router；只允许profile-neutral superset（reasoning fields暂留专属检查），messages/tool sequencing/type/nullability按spec§6，不读取graph/ref。
- [ ] 第二阶段按identity.Supports*、**原绑定limits/profile**检查：generic拒reasoning_effort与message reasoning字段；tool请求/choice/历史toolcalls/roletool均须SupportsTools；stream/stream_options、n=1、tokens互斥≤OutputLimit、temperature0..2、names/IDs/未知嵌套键等完整验证，所有失败在resolve/Start前。

```go
func TestConfiguredPrepareNoAuthAndRewrite(t *testing.T) {
    identity := routeidentity.RouteIdentity{Version:1, EndpointID:"review", OfferingID:"local-review",
        ProviderID:"local-review", ModelID:"review", BaseURL:"http://127.0.0.1:11434/v1",
        Adapter:routeidentity.AdapterOpenAI, WireProfile:routeidentity.ProfileOpenAI,
        UpstreamModel:"example-review:local", CredentialSource:"none", ContextLimit:32768,
        OutputLimit:4096, SupportsTools:true, SupportsStream:true}
    body := json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"synthetic"}]}`)
    out, err := PrepareConfigured(identity, body, "", "synthetic-hmac")
    if err != nil || out.URL != "http://127.0.0.1:11434/v1/chat/completions" || out.Header.Get("Authorization") != "" {
        t.Fatal("NoAuth preparation contract")
    }
    var top map[string]json.RawMessage
    if json.Unmarshal(out.Body,&top) != nil || string(top["model"]) != `"example-review:local"` { t.Fatal("upstream model rewrite") }
}
```

- [ ] PrepareConfigured先Validate(identity)＋strictbody检查，URL仅ChatURL(identity.BaseURL)，header新建Content-Type/Accept/User-Agent；none无Authorization且credential必须空（拒传入不适用key）；env/opencode严格key ASCII8192，Bearer。
- [ ] Go/OR PreparedConfigured使用原mapping/header/providerBlock（价格已经canonical），专属URL/model检查照旧；generic不发Go session，不注入OR provider块，不拷贝任何下游headers。原Prepare/prepareAt不新增None绕过。
- [ ] GREEN owning＋`go test ./internal/gateway ./internal/upstream -count=1`，RawMessage arguments/数字/schema保真；unsupported/multimodal/unknown/orphan/details collision/body_mode错误零resolve；原V1fixtures byte oracle保留。
- [ ] Review“当前默认B不会提前拦旧A的profile/limits”，工具不是Router执行。commit仅另授权 `feat: validate and prepare configured chat requests`。

### Task 7（T7）：generic Chat shape、SSE工具分片与unknown usage

**Files:** gateway/chat_shape.go/chat_shape_test.go、relay.go/relay_test.go；upstream/profile.go；usage/normalize.go/normalize_test.go；app/dispatch.go costKind/completion分类小修改。
**Interfaces:** gateway内部validateChatResponse(data []byte,stream bool) error，仅generic调用；现有Relay/RelayOptions/RelayResult不增加路由/存储依赖；Reasoning(OpenAIChatV1)返回无重写mapping，TTFT只读content。

- [ ] RED TestConfiguredGenericToolFragmentsRoundTrip/TestConfiguredUsageUnknownIsNotZero/TestConfiguredGenericInvalidRepresentation/TestConfiguredGenericDoesNotMapReasoning。
- [ ] Run `go test ./internal/gateway ./internal/usage -run '^TestConfigured' -count=1`；unknown profile/shape未guard应FAIL。
- [ ] Response validation只generic：nonstream单object/one choice index0/assistant/string finish_reason/content string或null/toolcalls完整；SSE允许空data keepalive、usage-only choices=[]、index0 delta nullable finish_reason/partial toolfields或DONE；opaque成功额外字段保留，不把arguments分片解析成JSON/转换浮点。

```go
// 未来TestConfiguredGenericToolFragmentsRoundTrip的实际synthetic wire。
const wire = "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"read-1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\"}}]}}]}\n\n" +
 "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"synthetic.txt\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
 "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n" + "data: [DONE]\n\n"
// 将strings.NewReader(wire)放200/text-event-stream *http.Response，httptest recorder调用Relay。
// 断言拼接arguments精确为{"path":"synthetic.txt"}、ID/name/DONE不丢、CachedTokens=nil与UsagePartial。
```

- [ ] 标准无transform事件写原framebytes；generic extra reasoning仅opaque，不在content插入/不算reasoning TTFT/不承诺history replay；两旧profile transformation/details/collision逻辑原样。
- [ ] Normalize接受新增profile且只三计数字段，unknown nil、invalid int/negative/cached>prompt不伪零；genericcost_kind明确openai_compatible。error frame/non2xx/contenttype mismatch/截断/oversize/取消沿旧static错误与commit/noDONE/recovery路径。
- [ ] GREEN `go test ./internal/gateway ./internal/upstream ./internal/usage ./internal/app -count=1`；切碎多byte读取/CRLF/usage-only/only-tool TTFT unknown，32MiB/1MiB与timeout既有oracle保持。
- [ ] Review无reasoning泛化/敏感bodymetadata、不通过重编码改变arguments片段；commit仅另授权 `feat: relay generic chat completions safely`。

### Task 8（T8）：Endpoint HMAC、复用原keyed锁的V2 session pinning

**Files:** session/identity.go、service.go、configured_service.go、observations.go、configured_identity_test.go/configured_service_test.go；旧binding.go转换函数V1不改。
**Interfaces:** IdentifyEndpoint、BeginConfigured、Deps.Current、Selection.V2、ConfiguredCredentialObservations。共享原Service.acquire/release/End/states，只有mode-specific选路分支。

- [ ] RED TestConfiguredNamespaceSeparatesSharedHarnessID/TestConfiguredReuseChecksBoundRouteBeforeCredential/TestConfiguredExpiryRequiresNoInflight/TestConfiguredNamespaceSurvivesRestart。
- [ ] Run `go test ./internal/session -run '^TestConfigured' -count=1`；预期新namespace/Begin方法缺失或复用默认target错。

```go
func TestConfiguredNamespaceSeparatesSharedHarnessID(t *testing.T) {
    headers := http.Header{"X-Router-Session": {"shared-harness-session"}}
    key := []byte("0123456789abcdef0123456789abcdef")
    seen := map[string]bool{}
    for _, endpointID := range []string{"plan","code","review"} {
        h, err := IdentifyEndpoint(headers,endpointID,key)
        if err != nil || seen[h] || len(h)!=64 { t.Fatal("Endpoint namespaces collided") }
        seen[h]=true
    }
    old, err := Identify(headers, config.LocalModelAlias,key)
    if err != nil || old != sessionHMAC(key,config.LocalModelAlias,"shared-harness-session") || seen[old] {
        t.Fatal("legacy identity changed or namespace reused")
    }
}
```

- [ ] IdentifyEndpoint复用extractSessionID/现有writeLengthPrefixed，固定label＋endpointID＋rawID；不包含path/bodymodel/agent。NewService Current非nil时只保存immutable graph/revision，不ScheduleFromRouting空Config；legacy构造完整旧路径。
- [ ] BeginConfigured在同key锁下load Binding，合并活动/expiry规则；新/安全过期用DefaultRoute，复用用existing.V2.OfferingID经DeclaredRoute并比canonical fingerprint/字段；当前声明缺失/停用/变化先CodeBindingTargetChanged，不resolve/Start、不借DB identity发送。
- [ ] 调ValidateSelectedConfiguredRequest(request,actualIdentity)，再仅env/opencode转credentials.Ref{Kind:source,Env:env,Path:file,ProviderID:selector} resolve；none跳过。keyASCII/长度检查不在SQL内；记录Provider本地观察不传raw error/ref。
- [ ] 用已有randomRequestID或测试NewRequestID seam，manual band、Rates零结构/PriceRevision=nil，StartInput.CostKind按profile确定；Store.Start/RebindExpired原子后inflight++，Selection.V2取值副本；End同原namespace锁。generation MaxInt64不自增溢出，安全conflict零dispatch。
- [ ] TestConfiguredReuseChecksBoundRouteBeforeCredential具体oracle：A工具true/output4096已绑定；重载Endpoint选B工具false/output1，旧请求tools＋max_tokens2仍按A成功；新session拒；改A ref/URL/model/limits/caps后旧session409且resolve spy=0；A only display/path改仍原hash；同ref secret值变每请求读新值不承诺冻结secret。
- [ ] GREEN session完整suite、store/session race：两个相同endpoint并发首次绑定只有一generation，三endpoint共享ID不串；24h精确边界/clockrollback/inflight跨TTL、不删除活跃key；重建Service＋同Store/reopen仍原身份；合计10000不乘16。
- [ ] Review locking无SQL/credential网络嵌套、none不checked、旧HMAC/TargetFingerprint golden不变；commit仅另授权 `feat: pin configured sessions by endpoint identity`。

### Task 9（T9）：真实dispatcher构造、Core API2完整DTO、schema与最小Go客户端过渡

**Files:** api/control.openapi.yaml、control/dto.go/snapshot.go/decode.go/control_test.go/decode_test.go、generated schema.d.ts；app/dispatch.go/dispatch_test.go（真实NewDocumentDispatcher）、app/snapshot.go/registry_snapshot.go/control_client.go/run.go；新app/snapshot_budget.go/snapshot_budget_test.go；旧Go app/integration API1 fixtures必要迁移。
**Interfaces:** 消费T8 session.NewService/Deps.Current与既有Dispatcher字段、productionRoundTripper/seams；先产出真实NewDocumentDispatcher(doc config.Document,st *store.Store,q *store.CompletionQueue,secret []byte)(*Dispatcher,error)，由同任务private newDocumentDispatcher(doc config.Document,st *store.Store,q *store.CompletionQueue,secret []byte,s seams)(*Dispatcher,error)实现，生产以seams{}调用而非test-only stub，再供snapshot预算fixture使用。§2.4 DTO、control.ErrSnapshotStaticBudget、printStatus、DecodeSnapshot签名不变；HTTP/DispatchConfigured仍T10。

- [ ] RED先加TestDocumentDispatcherConstructsBothModesWithoutUpstreamIO：两合法docs、tempStore/Queue、synthetic HMAC，调用真实exported NewDocumentDispatcher断言非nil/service非nil；再同production private helper传已有seams.resolveCredential/roundTrip spy，构造时两个计数0、validate不调用。V1复用原newDispatcher路径，V2用T8 Current graph而不构造空calendar；预算fixture始终使用exported生产入口，不注入stub。当前dispatch.go只有NewDispatcher，新API缺失是本任务先解决的真实RED。
- [ ] Run `go test ./internal/app -run 'TestDocumentDispatcherConstructsBothModesWithoutUpstreamIO' -count=1`；随后先实现下述production构造，再写/运行预算fixture测试，不能等T10补定义或注入stub让T9假GREEN。

```go
// app/dispatch.go，T9交付真实production函数，不是_test.go占位符；沿用T8 Service与既有bound transport。
func NewDocumentDispatcher(doc config.Document,st *store.Store,q *store.CompletionQueue,secret []byte) (*Dispatcher,error) {
    return newDocumentDispatcher(doc,st,q,secret,seams{})
}
func newDocumentDispatcher(doc config.Document,st *store.Store,q *store.CompletionQueue,secret []byte,s seams) (*Dispatcher,error) {
    if doc.SchemaVersion == 1 && doc.Legacy != nil && doc.Current == nil {
        return newDispatcher(*doc.Legacy,st,q,secret,s)
    }
    if doc.SchemaVersion != 2 || doc.Current == nil || doc.Legacy != nil || q == nil {
        return nil,errors.New("app: invalid configured dispatcher dependencies")
    }
    now := s.now; if now == nil { now = time.Now }
    service, err := session.NewService(session.Deps{Current:doc.Current,Store:st,Now:now,
        ResolveCredential:s.resolveCredential,NewRequestID:s.newRequestID})
    if err != nil { return nil,err }
    roundTrip := s.roundTrip
    if roundTrip == nil {
        roundTrip = productionRoundTripper(http.DefaultTransport)
        if bounded, ok := roundTrip.(*http.Transport); ok {
            direct := bounded.Clone(); direct.Proxy = nil; roundTrip = direct
        }
    } // injected fake保留，不访问DNS/HTTP；生产缺省有界且直连
    relay := s.relay; if relay == nil { relay = gateway.Relay }
    validate := s.validate; if validate == nil { validate = gateway.ValidateConfiguredChatRequest }
    return &Dispatcher{queue:q,secret:append([]byte(nil),secret...),service:service,
        roundTrip:roundTrip,relay:relay,validate:validate,now:now},nil
}
```

- [ ] 上述V2构造已用真实有界且Proxy=nil的transport，T10只消费/验证该选择，不得临时采用V1代理行为等待后续修补；构造函数不调用Begin/credential resolve/dispatch。原NewDispatcher/newDispatcher及其V1seams行为保留，公开HTTP尚未启用。
- [ ] 再加RED TestAPI2EnvelopeRequiresModeAndSources/TestAPI2GenerationPrecision/TestConfiguredSnapshotSeparatesRetainedShadow/TestAPI2GoClientDoesNotDowngrade，以及TestSnapshotConstructorStaticBudgetGate/TestStaticSnapshotBudgetClasses。现APIVersion1与/api/v1应FAIL；预算用例必须因constructor缺guard/忽略budget failure而FAIL，不以config cap拒绝代替。
- [ ] Run `go test ./internal/control ./internal/app -run 'Test(DocumentDispatcherConstructsBothModesWithoutUpstreamIO|API2|ConfiguredSnapshot|SnapshotConstructorStaticBudgetGate|StaticSnapshotBudgetClasses)' -count=1`，记录major/path/source或production ctor guard缺失的真实失败。
- [ ] authored OpenAPI文件仍采用JSON（合法YAML），API2 paths与root.required全部照spec§11；新增Configured*四Summary、ConfiguredSnapshot、LegacySettings、LegacyScheduleStatus、RouteIdentitySummary。保留旧五类Summary为registry，metadata“相同router”只出configured每Endpoint。

```go
// dto.go新增/改变的关键公共形状（其余字段按§2.4与spec现有DTO保留）。
type RouteIdentitySummary struct {
    EndpointID string `json:"endpoint_id"`; OfferingID string `json:"offering_id"`
    ProviderID string `json:"provider_id"`; ModelID string `json:"model_id"`
}
type LegacyScheduleStatus struct {
    PricingBand string `json:"pricing_band"`; NextBoundaryAt string `json:"next_boundary_at"`
    NewSessionTarget string `json:"new_session_target"`
}
type Status struct {
    Ready bool `json:"ready"`; TelemetryDegraded bool `json:"telemetry_degraded"`
    InflightRequests int64 `json:"inflight_requests"`; LegacySchedule *LegacyScheduleStatus `json:"legacy_schedule"`
}
const APIVersion = 2
const snapshotPath = "/api/v2/snapshot"
const eventsPath = "/api/v2/events"
```

- [ ] Producer只用loaded Document：V1 legacy_settings/schedule非nil＋configured inactive空；V2 legacy两对象nil＋configured ready sorted全图；registry独立读取状态：V2全空not_imported/not_applicable/null，旧completed ready/not_applicable/null，V1matches/drifted/non-null时间，failure unavailable/unknown/null/空数组。
- [ ] **生产构造器闸门**：在initial registry/configured/settings/build/status白名单投影形成后、NewDocumentSnapshotProducer成功return之前，调用validateStaticSnapshotBudget(staticSnapshot)。staticSnapshot用T9同一DTO映射（V1/V2/fresh/retained mode分支），config.PublicRevision(doc)，空sessions/requests；绝不marshal Document/Graph/store记录或夹private URL/ref/hash。
- [ ] guard在app/snapshot_budget.go以json.Marshal测configured≤160KiB、registry≤20KiB、typed common对象{settings,legacy_settings,core_build,status}≤40KiB；其余root白名单scalar/counts/usage/truncated/结构≤8KiB。root计数通过Snapshot值副本清空上述分块与sessions/requests再marshal，保留字段结构的额外空占位开销保守计入8KiB，不漏全局字段名/分隔符。
- [ ] budgeting只操作副本：对可变的credential状态/checked time、status inflight/legacy boundary、generated time/sequence/counters，使用spec合法最大长度/值或显式等价byte reserve，不只测启动时null/0而低估运行空间。none仍not_required/null；retained shadow的合法最坏字段由T12max fixture证明，不resolve任何reference。
- [ ] 动态sessions112KiB＋requests160KiB始终保留（不是实际空列表大小），root还需保留最大safe counters/三usage组的空间；160+20+40+112+160+8=500KiB，总512KiB再留12KiB。任一static分块超其固定budget、总分配异常或marshal failure均返回control.ErrSnapshotStaticBudget，不能偷借其它块空间、提高budget、缩100/50或删Endpoint；合法边界如无法证明则report spec blocker。

```go
// control/snapshot.go；生产错误仅固定code，不包含snapshot/private输入。
var ErrSnapshotStaticBudget = errors.New("control_snapshot_static_budget")

// app/snapshot.go：exported入口参数签名不变，生产没有禁用guard选项。
func NewDocumentSnapshotProducer(doc config.Document,path string,st *store.Store,d *Dispatcher,q *store.CompletionQueue) (*SnapshotProducer,error) {
    return newDocumentSnapshotProducer(doc,path,st,d,q,validateStaticSnapshotBudget)
}
// private newDocumentSnapshotProducer中，已知white-listed staticSnapshot构造完毕后：
if checkStaticBudget == nil { checkStaticBudget = validateStaticSnapshotBudget }
if err := checkStaticBudget(staticSnapshot); err != nil { return nil, err }
// 只有通过后才能return成功producer；guard不是后台generate/serializer的替代品。
```

- [ ] 具体guard断言形式如下，函数内四个组由前述typed DTO值组装，预算常量是固定值而非runtime配置。session/request保留与root最大形状由T12proof复核，runtime完整JSON512KiB检查仍一直保留：

```go
// app/snapshot_budget.go；复制输入并保留worst scalar/observation的预算，绝不修改已加载图/待发布snapshot。
func validateStaticSnapshotBudget(s control.Snapshot) error {
    s.Configured.Providers = append([]control.ConfiguredProviderSummary(nil),s.Configured.Providers...)
    const stamp = "9999-12-31T23:59:59.999999999Z"
    timeSlack := 35-len(stamp) // spec最长35byte；用合法RFC3339样例并额外reserve，不发布假时间
    currentTimeSlack := 0
    for i := range s.Configured.Providers {
        p := &s.Configured.Providers[i]
        if p.CredentialSource != "none" {
            p.CredentialState = "locally_available"
            checked := stamp; p.CredentialCheckedAt = &checked
            currentTimeSlack += timeSlack
        }
    }
    commonTimeSlack := 0
    if s.Status.LegacySchedule != nil {
        schedule := *s.Status.LegacySchedule
        schedule.PricingBand = "off_peak"; schedule.NextBoundaryAt = stamp
        schedule.NewSessionTarget = "opencode-go" // 两个固定target中更长的合法值
        s.Status.LegacySchedule = &schedule; commonTimeSlack += timeSlack
    }
    if s.LegacySettings != nil {
        legacy := *s.LegacySettings
        legacy.Targets = append([]control.Target(nil),legacy.Targets...)
        for i := range legacy.Targets {
            legacy.Targets[i].CredentialState = "locally_available"
            checked := stamp; legacy.Targets[i].CredentialCheckedAt = &checked
            commonTimeSlack += timeSlack
        }
        s.LegacySettings = &legacy
    }
    shadowTimeSlack := 0
    if s.RoutingMode == "legacy_v1" && s.Registry.State == "ready" {
        s.Registry.ConfigurationMatch = "matches_import"
        checked := stamp; s.Registry.ConfigurationCheckedAt = &checked
        shadowTimeSlack = timeSlack
    }
    s.GeneratedAt = stamp; s.Sequence = "9223372036854775807"
    s.DataState = "unavailable"
    const safeMax = int64(9007199254740991)
    s.Status.Ready = false; s.Status.TelemetryDegraded = false; s.Status.InflightRequests = safeMax
    count1,count2 := safeMax,safeMax
    s.Counts = control.Counts{SessionsTotal:&count1,RequestsRetainedTotal:&count2}
    s.Truncated = control.Truncated{Sessions:false,Requests:false} // false比true长，预算只用副本
    group := control.UsageGroup{KnownEstimateUSD:"9223372036.854775807",KnownCount:safeMax,UnknownCount:safeMax}
    s.UsageTodayUTC = &control.UsageToday{Day:"9999-12-31",Coverage:"retained_records",
        GoQuotaEquivalent:group,OpenRouterInference:group,OpenAICompatible:group}
    // 三金额spec允许≤32byte，实际int64-nano最长20byte；余差也保守reserve至32。
    rootSlack := timeSlack + 3*(32-len(group.KnownEstimateUSD))
    common := struct {
        Settings control.Settings `json:"settings"`
        LegacySettings *control.LegacySettings `json:"legacy_settings"`
        CoreBuild control.CoreBuild `json:"core_build"`
        Status control.Status `json:"status"`
    }{s.Settings,s.LegacySettings,s.CoreBuild,s.Status}
    root := s
    root.Configured = control.ConfiguredSnapshot{}
    root.Registry = control.RegistrySnapshot{}
    root.Settings = control.Settings{}
    root.LegacySettings = nil
    root.CoreBuild = control.CoreBuild{}
    root.Status = control.Status{}
    root.Sessions = nil; root.RecentRequests = nil
    groups := []struct { value any; limit, slack int }{
        {s.Configured,160*1024,currentTimeSlack}, {s.Registry,20*1024,shadowTimeSlack},
        {common,40*1024,commonTimeSlack}, {root,8*1024,rootSlack},
    }
    for _, group := range groups {
        bytes, err := json.Marshal(group.value)
        if err != nil || len(bytes)+group.slack > group.limit { return control.ErrSnapshotStaticBudget }
    }
    const allocated = (160+20+40+112+160+8)*1024
    if allocated != 500*1024 || allocated+12*1024 != control.MaxSnapshotBytes { return control.ErrSnapshotStaticBudget }
    return nil
}
// root的空结构overhead保守重复计数，只供budget计数，不能发给客户端；不补private字段。
```

- [ ] snapshot_budget_test.go内的完整test-only helper如下，无请求/resolve/probe；所用真实production NewDocumentDispatcher已由本T9前置步骤交付，T3/T8其它依赖也已存在，不引用T10未实现方法。

```go
func newBudgetProducerArgs(t testing.TB,doc config.Document) (*store.Store,*Dispatcher,*store.CompletionQueue) {
    t.Helper()
    st, err := store.Open(filepath.Join(t.TempDir(),"router.db")); if err != nil { t.Fatal("temp store") }
    if doc.Legacy != nil {
        if err := ensureRegistryBootstrap(context.Background(),st,*doc.Legacy,time.Now().UnixMilli()); err != nil {
            _ = st.Close(); t.Fatal("legacy fixture bootstrap")
        }
    }
    q := store.NewCompletionQueue(st)
    t.Cleanup(func(){ _ = q.Shutdown(context.Background()); _ = st.Close() })
    d, err := NewDocumentDispatcher(doc,st,q,[]byte("0123456789abcdef0123456789abcdef"))
    if err != nil { t.Fatal("fixture dispatcher") }
    return st,d,q
}
```
- [ ] TestSnapshotConstructorStaticBudgetGate遍历**合法**两个example docs，private ctor传如下人工negative seam；其作用是模拟错误DTO输出builder，不是宣称合法caps能溢出。helperguard真实计数必须失败，ctor必须返回nil＋sentinel、调用一次；同时同一docs的exported ctor/真实guard正常成功，且其控制输出绝不含注入副本：

```go
func TestSnapshotConstructorStaticBudgetGate(t *testing.T) {
    for _, configPath := range []string{"../../configs/example.toml","../../configs/example-v2.toml"} {
        t.Run(filepath.Base(configPath),func(t *testing.T){
            raw, err := os.ReadFile(configPath); if err != nil { t.Fatal("fixture read") }
            doc, err := config.ParseDocument(raw); if err != nil { t.Fatal("valid fixture") }
            st,d,q := newBudgetProducerArgs(t,doc)
            checks := 0
            negativeBudget := func(s control.Snapshot) error {
                checks++
                // 人工坏output，不改config/Graph/caps；生产build metadata本来有效。
                s.CoreBuild.Version = strings.Repeat("<",40*1024)
                return validateStaticSnapshotBudget(s)
            }
            producer, err := newDocumentSnapshotProducer(doc,configPath,st,d,q,negativeBudget)
            if producer != nil || !errors.Is(err,control.ErrSnapshotStaticBudget) || checks != 1 {
                t.Fatal("constructor ignored static snapshot budget failure")
            }
            valid, err := NewDocumentSnapshotProducer(doc,configPath,st,d,q)
            if err != nil || valid == nil { t.Fatal("valid static budget rejected") }
            valid.Stop() // 未Start；现有Stop-before-Start为terminal，不启动后台任务
        })
    }
}
```

- [ ] TestStaticSnapshotBudgetClasses另对four groups直接人工注入分别超160/20/40/8KiB的值（configured display、retained display、core_version、root config_revision；均明确invalid-output负输入，静态字段不会被上述预算normalization覆盖），逐一sentinel；合法max静态DTO、fresh V2 empty shadow、V1 retained、nil check落真实guard分别有正例。不得靠N+1 config对象或大于256的真实配置先被parser拒绝来冒充此guard覆盖。
- [ ] project Session/Request local_model与V2 IDs，V1 route_identity=nil；strconv.FormatInt(gen,10)不JS rounding；不把private JSON/ref/hash投影。新aggregate OpenAICompatible；public revision用config.PublicRevision与static图，不取SQL旧config_revision。
- [ ] cloneSnapshot Go复制Configured arrays/nullable CheckedAt、LegacySettings slice、Status.LegacySchedule、Session/Request.RouteIdentity与usage等所有mutable对象。保持1Hz/epoch/sequence/serializer/SSE deadline/4subscriber/无half-frame；坏durable读完整unavailable，不触新admission latch。
- [ ] 更新dtoSchemas map精确类型与schema generators；实施期运行 `go test ./internal/control -update-schema` 再 `go test ./internal/control -count=1` 确认zero diff；此命令现在不执行。TS consumer移植在T13/14，期间不声称root tsc/full TUI集成通过。
- [ ] fetchSnapshot只GET /api/v2，404/405映射safe compatibility category，不尝试API1；printStatus用legacy_schedule分支或逐Configured.Endpoint显示selection，不读已删Status.PricingBand。JSON仍完整snapshot，CLI registry complete source移植T13。
- [ ] GREEN owning Go suites，包括真实两mode dispatcher构造＋newBudgetProducerArgs与production snapshot staticguard，可在完成T9而未开始T10时独立通过；原app/integration合法fixtures改新control path/required DTO/generation字符串（不是删断言）；V1数据selection/price/pinning oracle原样。API2 decoder先Go基本完整，详细known/additive/cap一致性T13。
- [ ] Review root/schema/go/TS类型一一映射及release identity复用；不重做原build-info plumbing，不新增API1旁路。commit仅另授权 `feat: publish source-aware control API v2`。

### Task 10（T10）：serve/bootstrap、raw URL入口与V2直连single dispatch

**Files:** app/serve.go、dispatch.go（DispatchConfigured公开路径接入，不再首创NewDocumentDispatcher）、transport.go（消费T9transport构造并验证Proxy=nil）、registry_bootstrap.go；新configured_serve_test.go；configured/path.go测试；原serve/transport/registry regression tests。
**Interfaces:** 先消费T9已存在的真实NewDocumentDispatcher/NewDocumentSnapshotProducer；本任务产出DispatchConfigured/ensureDocumentRegistry与serve HTTP接入。serveRuntime持Document＋CurrentGraph；原V1 constructor/seams保持wrapper，不重做T9模式构造。

- [ ] RED TestConfiguredRawURIIsNotCleaned/TestConfiguredStartupNeverResolvesOrListensOnInvalidInput/TestConfiguredNoAuthStillRequiresDataToken/TestConfiguredRedirectDoesNotForwardCredential/TestConfiguredLoadedGraphDoesNotWatchFile。
- [ ] Run `go test ./internal/app ./internal/configured -run '^TestConfigured' -count=1`；Phase A serve明确拒V2应FAIL有效入口用例，而unsafeURL不得让测试外网访问。
- [ ] startup用loadDocument；V1 ensureRegistryBootstrap原seed流程，V2只ReadRegistry：all-empty合法，无写入；非空必须marker/旧graph/caps有效；nilbootstrap＋任一row拒partial。不resolve/Stat upstream source/DNS，invalidFile/graph/DB在data/control listen seam计数0。
- [ ] 新增TestSnapshotStaticBudgetFailureBeforeListen（V1与V2各一次）：在producer factory测试seam里调用T9 private ctor＋人工negativeBudget，沿真实constructor返回control.ErrSnapshotStaticBudget；serve返回ExitUnavailable、producer未启动、data/control listen spy均0。factory不得直接伪return error而绕过构造器；V1沿既有newProducer seam，V2补私有serveRuntime.newDocumentProducer字段`func(config.Document,string,*store.Store,*Dispatcher,*store.CompletionQueue)(snapshotProducer,error)`，production nil仍调用exported NewDocumentSnapshotProducer的真实guard。test listen只计数并返回静态unexpected-listen错误，不开端口；测试错误必须为budget而非其它非法配置。
- [ ] serve的producer构造错误分支只在errors.Is(err,control.ErrSnapshotStaticBudget)时打印固定control_snapshot_static_budget code；其余错误保持原safe unavailable message，不打印snapshot/err输入。之后才进入两listen，故生产与seam oracle共用真实prelisten边界。
- [ ] Data handler拿原RequestURI经graph.ResolvePath，auth-before-routing（精确/healthz例外）不ServeMux clean redirect；host/origin/token/scheme guards保留。GET models仅当前endpoint一个router，wrong methods405，rootV2v1/unknown404、encoded/query/absolute/尾slash400，error静态不反射。

```go
// serveHTTP V2支路关键：前面必须已完成Host/Origin与data-token（health例外）。
rc, err := doc.Current.ResolvePath(r.RequestURI)
if err != nil { writeConfiguredRouteError(w,err); return }
if rc.Resource == "models" {
    if r.Method != http.MethodGet { writeDataMethodNotAllowed(w,http.MethodGet); return }
    w.Header().Set("Content-Type","application/json")
    _, _ = io.WriteString(w, `{"object":"list","data":[{"id":"router","object":"model","owned_by":"local"}]}`)
    return
}
// chat要求POST，复用media/body8MiB/全局limiter/drain/process context，传rc而不是bodymodel选route。
```

- [ ] 本任务定义writeConfiguredRouteError(w http.ResponseWriter,err error)：errors.As到configured.Error后，invalid_path→400、endpoint_not_found/endpoint_unavailable→404，未知error→500 internal_error；调用现有writeDataError固定message，不引用err.Error()中的输入。
- [ ] DispatchConfigured共用queue latch/receipt/HMAC/BeginConfigured/已有dispatch后Start路径；post-Start按Selection.V2分支PrepareConfigured，else原Prepare；End/completion一次，error映射bindingchanged409/credential503，Store冲突安全失败无loop/换selection。
- [ ] 复用boundedRoundTripper对*http.Transport clone后设Proxy=nil仅V2；对fake RoundTripper原样返回（不能忽略测试seam）；无http.Client redirect、req.GetBody=nil、one RoundTrip，Content-Type/response shape旧relay完成。
- [ ] Test redirect两spy端点：首返回307＋Location第二，首=1第二=0，Authorization不出第二、不复制Location；none resolve count0/auth header无，但客户端错data token401、control token也401且上游0。文件磁盘改B后Core仍A/原revision，重启才改变。
- [ ] GREEN allinternal Go＋目标configured HTTP tests；invalidstartup两个listener皆0，retained shadow health故障不upsert/重建、不自动runtime停Core，V1完整双profile固定wire回归。
- [ ] Review rawURI与method/auth顺序、Graph.Current没有16个Service/ports、已移除Phase A serve临时拒绝。commit仅另授权 `feat: route configured endpoints by strict URL paths`。

### Task 11（T11）：三subagent真实协议工具轮次、共享session并发/restart

**Files:** 新tests/integration/configured_endpoints_test.go；新tests/fixtures/wire/openai-compatible/{tool-request.json,tool-response.json,tool-response.sse,tool-followup.json,final-response.json}；现router_test.go的serialized fake hooks可复用，不parallel全局DefaultTransport。
**Interfaces:** fullCore app.Run＋生成fragment输出；本任务同file定义test-only configuredCoreFixture{ConfigPath,StateDir,DataAddr,ControlAddr string}、newConfiguredCoreFixture(t testing.TB,toml string) *configuredCoreFixture（只分配一次temp config/state）、startConfiguredCore(t testing.TB,f *configuredCoreFixture)(baseURL string,stop func())、configuredToolTurn(t testing.TB,baseURL,session string,stream bool)、scriptedConfiguredTransport.RoundTrip(req *http.Request)(*http.Response,error)。均非product APIs。

- [ ] RED TestConfiguredThreeAgentsToolCyclesSharedSessionRestart/TestConfiguredSelectedFailureNoFallback/TestConfiguredThreeAgentsCancelAndRebind；若此前unit已令basic route green，本任务RED应新增tool續轮/fragment/共享ID故障oracle，而非伪造老行为失败。
- [ ] Run `go test ./tests/integration -run '^TestConfigured' -count=1`；loopback/newfake hosts只允许config声明两个example.invalid host＋精确local fake/address，unknown失败，不DNS或网络试探云端。
- [ ] newConfiguredCoreFixture只做一次t.TempDir/private init、动态127.0.0.1空闲ports、完整example替换listeners与loopback fake port；startConfiguredCore每次复用f.ConfigPath/f.StateDir，app.Run foreground goroutine＋stop cancel/有界join。restart必须先stop/join旧Core，再同一个f启动，不能重新分配state伪称持久。生成token只在test内存读、不argv/log；全局transportmutex与恢复沿原t16模式。
- [ ] scripted transport记录host/path/实际model/hasAuth/hmac状态，不持久body；cloudA/B与local均scripts两个回复，first tool_calls、followup final；实际授权read tests用合成key，不真实EXAMPLE env。解析print JSON的provider baseURL与router key选每subagent，不手写错路由绕过fragment。

```json
{"model":"router","tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}],"messages":[{"role":"user","content":"Review the synthetic file."}]}
```

```json
{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"read-1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"synthetic.txt\"}"}}]},"finish_reason":"tool_calls"}]}
```

- [ ] configuredToolTurn收集上述tool ID/name/arguments，客户端只返回固定合成file bytes，不读取用户workspace。下一请求messages包含原user＋完整assistant tool_calls＋`{role:"tool",tool_call_id:"read-1",content:"synthetic file contents"}`；same session、same baseURL、same router，脚本断言续轮仍原model/provider。
- [ ] 三agent并发同rawSession，连tool-call ID也同read-1；分别完成nonstream/stream arguments fragments/DONE/usage-only。每个HTTP1dispatch、每个cycle两次，不将客户端续轮误算Routerretry；local无Auth/noResolve但仍要求data token。
- [ ] 同config/state stop/join/restart再续tool history：三durable namespaces不同/原Offering不变；Endpoint selected换B保留A旧继续、新sessionB；删除/改A old409且零credential/network；原body/tool result不留DB/WAL/log、未知usage不填0。
- [ ] GREEN targetintegration＋Go race owningpackages；这些是**synthetic Harness协议验收**，不是已运行真实OpenCode版本兼容。若以后使用真实Harness，必须版本锁定、单独授权并记录，不把fakecaller测试冒称live。
- [ ] ReviewFocus RF2闭合，失败/取消/inflight跨TTL、8全局并发与三endpoint互隔离；commit仅另授权 `test: cover configured subagent tool round trips`。

## Gate B（技术可运行data路径，不是完整release）

- [ ] T4–T11 unit/race/目标integration皆绿，无material review findings；旧V1数据流回归实测、freshV2无shadowseed、sharedID完整toolcycle/restart已证明。
- [ ] 全suite里API2前端/旧native selftest的pending条目准确列出交给C，不改skip/不假称`verify integration/platform`全绿；PhaseB不能打最终release或结束实施。
- [ ] 若只获B实施许可则停；用户目标完整完成必须C客户端/观察/容量/平台组合gate。

### Task 12（T12）：完整快照、source redaction、容量与immutable producer证明

**Files:** app/snapshot.go/registry_snapshot.go及snapshot_test.go/configured_snapshot_test.go（新app文件）；control/control_test.go容量测试；store/configured_snapshot_test.go补aggregate metadata。
**Interfaces:** 不再新增公共类型；沿T9 Snapshot/Configured*Summary/RouteIdentitySummary与生产validateStaticSnapshotBudget/private ctor；internal/control/control_test.go内定义maxConfiguredSnapshot(t testing.TB) Snapshot，使用同包staticSnapshot；app测试从真实producer构造，不跨包调用私有test helper。

- [ ] RED TestConfiguredSnapshotWorstCaseFits512KiB/TestConfiguredSnapshotDoesNotLeakPrivateIdentity/TestConfiguredSnapshotUnavailableKeepsSourceMeaning/TestConfiguredLoadedRevisionIgnoresObservations，并在app/snapshot_budget_test.go复核TestSnapshotConstructorStaticBudgetGate、在configured_serve_test.go复核TestSnapshotStaticBudgetFailureBeforeListen；旧512KiB运行serializer test不证明生产ctor静态guard。
- [ ] Run `go test ./internal/app ./internal/control -run '^TestConfiguredSnapshot' -count=1`；扩展最大对象/NULL/state语义若当前不符应FAIL，不把旧测试通过当新预算证明。
- [ ] maxConfiguredSnapshot从T9 staticSnapshot合法API2基础构造：mode configured_v2、legacy nil、V2current8/16/32/16，retained shadow原完整2/2/1/2/1也填满，100sessions/50requests全部包含可为nonnull字段和长IDs/string generation。
- [ ] 具体图fixture：IDs分别用`strings.Repeat("p",60)+fmt.Sprintf("%04d",i)`及m/o/e前缀变体保证64-byte与类型区分；display用256个`<`及另两轮`>`/`&`、U+2028/U+2029、Unicode；16 Model limits全2147483647；32 Offering provider=i%8/model=i%16，upstream为唯一两数字前缀＋254个`<`，确保合法triples不同；每provider count4、每model count2。
- [ ] 16path为`"/"+strings.Repeat("p",29)+fmt.Sprintf("%03d",i)`（33 bytes），public_base_url按127.0.0.1:65535派生，selected Offering真实引用、request_model全router；Provider state测试opencode/locally_available＋合法checked time，none另测not_required/null，不伪live verification。
- [ ] metadata fixture使用合法64-hex hash/32-hex requestID、gen=9223372036854775807 string、error64ASCII、upstream256最坏转义、dates≤35、nullable最大safe integers，config_path4096最坏`<`；private identity完全不出DTO。

```go
// T12控制包容量测试的断言；fixture函数在本任务该_test.go内完整定义。
blob, err := marshalSnapshot(maxConfiguredSnapshot(t))
if err != nil || len(blob) > MaxSnapshotBytes { t.Fatal("legal complete API2 snapshot exceeds 512 KiB") }
// 另对configured/registry/settings+legacy+build+status/sessions/requests/root分块
// json.Marshal计数分别<=160/20/40/112/160/8 KiB；rows精确8/16/32/16+100/50不丢。
```

- [ ] redaction用合成URL/env/authpath/selector/fingerprint/routeJSON/key/body/arguments/reasoning sentinel，扫描whole REST/SSE/CLI buffers与DB/WAL（secret/body不在；非secret refs只在private身份/legacy metadata）；JSON canonical private hash不作为public config_revision。
- [ ] clone/freeze tests改returned configured slice、legacy_settings、Session.RouteIdentity、usage等不影响下一Latest；credential read后仅current checkedAt/state变，publicrevision不变；磁盘candidate不改loaded facts；Runtime shadowfail只unavailable，不sync、停Core或新admission latch。
- [ ] GREEN owning suites＋full maxCounts序列化/decoder，并`go test ./internal/app -run 'Test(SnapshotConstructorStaticBudgetGate|StaticSnapshotBudgetClasses|SnapshotStaticBudgetFailureBeforeListen)' -count=1`复核生产调用与listen0；T12合法最大图/oldshadow/static common/root经exported ctor真实guard必须成功。人工负DTO只证明guard拒绝/传播，不当作合法config最大值或已live观察。
- [ ] 区分三种oracle：parser cap拒绝input、构造器static分块budget在listen前拒绝output、运行期完整JSON512KiB拒绝动态超限，三者互不替代。完整动态100/50/根字段最坏≤512KiB不截断；若无法证明或guard误拒合法输入，report spec blocker，不能增budget/缩rows掩盖。
- [ ] Review RF4/references与public_base_url例外、not_imported vs unavailable不混；commit仅另授权 `test: prove configured snapshot bounds and redaction`。

### Task 13（T13）：Go/TS API2 decoder、bounded clients、只读CLI来源

**Files:** control/decode.go/decode_test.go；app/control_client.go/registry_cli.go/registry_cli_test.go/run.go；TUI api/{client.ts,events.ts,decode.ts}、新增apps/tui/tests/api2.test.ts、state/connection.test.ts必要API fixture；state/connection.ts兼容错误分支（完整state cloning T14）。
**Interfaces:** DecodeSnapshot同签名；TS decodeSnapshot(raw:unknown,expectedBuild?:CoreBuild):Snapshot保持名字，只有API2；新增client.readSnapshotJSON(response:HttpResponse):Promise<unknown> bounded字节读取；CLI registryCLIQuery追加Source string。

- [ ] RED TestAPI2GenerationPrecision（Go）与TS `API2 generation preserves int64 decimal`、TestConfiguredCLISelectsSourceByMode、TestAPI2ControlClient404DoesNotFallback；both known type错误/unknown additive/旧Core缺required/major1拒绝。
- [ ] Run `go test ./internal/control ./internal/app -run 'Test(API2|ConfiguredCLI)' -count=1` 与锁定Bun `bun test --preload @opentui/solid/preload apps/tui/tests/api2.test.ts`；api2.test.ts在本任务RED先创建，不调用不存在的tests/api目录。现有connection.test.ts的mixed integration在T14全套复核。
- [ ] Go required/key lists/normalizeKnownNumbers同步T9 DTO，generation只规范正decimal string≤MaxInt64，不接受number/leadingzero/负数/指数字符串；counter保JS safe int/null、不截断；nullable route_identity必须全四有效slug或null，V1历史nil不猜。
- [ ] configured role/source/state按mode，unique stableIDs/path而非request_model；每Endpoint request_model router可重复、public_base_url严格由Settings.DataAddr/path派生；所有FK链、pairing/counts/启用链与none状态一致。registry旧caps/default/global-alias语义维持，state/context组合按spec§10 exact。
- [ ] TS fetch/events路径只/api/v2；404/405→CompatibilityError安全提示停止盲retry，401/403保持AuthError；不尝试API1。REST body通过reader累计≤512KiB/fatalUTF8/JSON.parse，body null/oversize静态DecodeError，更新fake HttpResponse给真实bounded stream而非json()捷径；SSE frame1MiB、解析snapshot仍受512KiB数据cap。

```ts
// api/decode.ts的generation helper；本任务定义并统一两generation字段使用。
function reqGeneration(o: Record<string, unknown>, key: string): string {
  const v = reqString(o, key) // 现有primitive helper，无Number coercion
  if (!/^[1-9][0-9]*$/.test(v) || v.length > 19 || BigInt(v) > 9223372036854775807n) fail("invalid_number")
  return v
}
// client/readSnapshotJSON读取response.body.getReader()，计bytes后TextDecoder("utf-8",{fatal:true})，
// 任何size/parse/UTF8错误先cancel reader，再仅返回safe code；不反射JSON/token。
```

- [ ] CLI --source只configured/legacy-shadow，parse前验证noun/verb/ID/filter/多余参数，无连接输入错exit2；V2默认configured/V1默认legacy-shadow；Endpoint list/show anyID、Offering show，ANDfilters且empty结果保source/revision/context。inactive configured明确提示，retained not_imported不伪ready；unavailable/compat exit3。
- [ ] CLI human/JSON直接从脱敏summary白名单打印，不marshalGraph/domain/store；未知ID、badsource、missingfields no rawpayload/ref；status V2逐Endpoint而无fake globaltarget，V1 legacy_schedule正常。
- [ ] GREEN Go owning suites＋新api2.test.ts pure client/decoder全部case、`go test ./internal/control -update-schema`后zero diff；TS新rawfixtures version2，其它state/render/connection混合用例在T14完整移植，不假称root tsc/全部TUI通过。
- [ ] Review RF5 knownenum/count/UTF8与unknown additive边界、客户端NoAuth仍用control token；commit仅另授权 `feat: consume configured API v2 in read-only clients`。

### Task 14（T14）：TUI深拷贝/冻结、16Endpoint滚动、selftest与重启兼容

**Files:** state/store.ts、test-fixtures.ts、connection tests；screens/overview.tsx/providers.tsx/models.tsx/sessions.tsx/settings.tsx、components/status-line.tsx、app.tsx及apps/tui/tests；tests/integration/tui_restart_isolation_test.go移API2。
**Interfaces:** cloneSnapshot/applySnapshot/isNewerSnapshot与既有projectOverview/projectProviders/projectModels/screens签名保留；ControlSelftestReport保持四键/类型，只api_version值2。

- [ ] RED TS `configured sources are deeply isolated`、`16 Endpoint overview scrolls without losing warnings`、`retained shadow is never current`；TestAPI2TUIRestartIsolation（Go）与现TUIcontrol/selftest正确API2验收。
- [ ] Run `bun test --preload @opentui/solid/preload apps/tui` 与 `go test ./tests/integration -run 'Test.*TUI.*Restart' -count=1`；记录实际新source/required snapshot字段失败。
- [ ] cloneStatus复制nullableLegacySchedule；cloneSettings commons独立，cloneLegacySettings targets/weekdays/windows；configured所有four arrays/nullablecredentialTime、registry新Source、Session/Request.RouteIdentity、UsageToday.Generic聚合各层clone＋freeze，不只spreadouter引用。

```ts
// store.ts实际深拷贝关键；类型来自generated schema。
const route = (v: Session["route_identity"]): Session["route_identity"] => v === null ? null : { ...v }
const sessions = value.sessions.map(s => ({ ...s, route_identity: route(s.route_identity) }))
const requests = value.recent_requests.map(r => ({ ...r, usage: { ...r.usage }, route_identity: route(r.route_identity) }))
// 对上述route object与configured/legacy nested arrays逐层Object.freeze；无generic clone framework。
```

- [ ] Overview V2显示configured/loaded file/revision与16paths/current default Offering，不打印UTCband/单target；已绑定分布从RouteIdentity.EndpointID，V1 historical行标legacy/unknown；usage第三组N/A unknown语义。Provider/Model页面当前配置与明确retained历史区分，zero/not_imported/unavailable不相互替代。
- [ ] 复用windowLines/clip/sanitize/现offset导航；80×24、60×16/wideUnicode滚动全16＋50requests可见，warnings不消失；不加写动作/独立Endpoint编辑页。Settings显示commons＋nullablelegacy具体值，不造空legacy值。
- [ ] app.tsx syntheticSource改**合法API2 fixture**，不继续api1/environment/monday/selftest非hexrevision/TTL3600等旧占位值；build-info/defines源码由既有build-tui-options传递不重做。selftest四键 exact connected/phase/api_version=2/data_state，不加入secret/source字段。
- [ ] GREEN 全Bun测试＋root `./node_modules/.bin/tsc --noEmit --project tsconfig.json`（不排除scripts/旧typeerrors）；GoTUI重启集成：退出TUI不停止Core，Core重启旧frames stale/epoch reset，incompatible无盲重试。
- [ ] Review RF5 bigInt排序和generationstring显示、renderer权限无增加；commit仅另授权 `feat: show configured endpoint routes in the TUI`。

### Task 15（T15）：真实fresh/001/002/003、旧binary拒绝与mode/drift故障drills

**Files:** store/configured_schema_test.go/configured_bindings_test.go补drills；tests/integration/configured_migration_test.go（新）；复用T0 OLD_ROUTER与原registry fixtures。
**Interfaces:** product无新接口；internal/store/configured_schema_test.go内新增configuredLegacy002Fixture(t *testing.T,path string) *Store，在同包可用migrationDSN/applyMigration/registrySeedFixture/fixtureStart建002；integration不调用unexported migrationFS/helper。

- [ ] RED TestConfiguredUpgrade002MarkerUnchanged/TestConfiguredOldBinaryRejects003WithoutMutation/TestConfiguredModeSwitchDoesNotRebindLegacy/TestConfiguredPartialIdentityPreflightRefuses；如果迁移已green新增marker/mode/旧binary oracle作为独立故障覆盖，不制造RED。
- [ ] Run `go test ./internal/store ./tests/integration -run '^TestConfigured(Upgrade|OldBinary|ModeSwitch|PartialIdentity)' -count=1`；missing OLD_ROUTER执行fixture需T0记录新scope路径，缺失为NOT_RUN阻gate而非skip假绿。
- [ ] 001 fixture沿registryV1Fixture（schemaVersion=1）＋历史值快照；002 fixture直接应用authored两migration并原seedBootstrap、完成凭据；Open新binary3比较所有旧列和值/001002 checksums/marker/ref/timestamps，新增列NULL。比较在RecoverInterrupted前，不能把合法recovery活动更新误判migration改历史。

```go
// internal/store/configured_schema_test.go，同包helper；旧fixtureStart的V1身份不回填。
func configuredLegacy002Fixture(t *testing.T,path string) *Store {
    t.Helper()
    db, err := sql.Open("sqlite",migrationDSN(path)); if err != nil { t.Fatal(err) }
    db.SetMaxOpenConns(1)
    s := &Store{db:db,schemaVersion:2}
    t.Cleanup(func(){ _ = s.Close() })
    ctx := context.Background()
    for _, m := range []migration{mustMigration(1,"migrations/001_initial.sql"),mustMigration(2,"migrations/002_registry_foundation.sql")} {
        if err := s.applyMigration(ctx,m); err != nil { t.Fatal(err) }
    }
    if _, err := s.BootstrapRegistry(ctx,registrySeedFixture()); err != nil { t.Fatal(err) }
    raw, err := os.ReadFile("../../configs/example.toml"); if err != nil { t.Fatal(err) }
    legacy, err := config.Parse(raw); if err != nil { t.Fatal(err) }
    mac := hmac.New(sha256.New,[]byte("0123456789abcdef0123456789abcdef"))
    for _, part := range []string{"opencode",config.LocalModelAlias,"synthetic-migration-session"} {
        var length [8]byte
        binary.BigEndian.PutUint64(length[:],uint64(len(part)))
        _, _ = mac.Write(length[:]); _, _ = mac.Write([]byte(part))
    }
    in := fixtureStart(fmt.Sprintf("%032x",1),hex.EncodeToString(mac.Sum(nil)),fixtureTargetGo)
    in.Binding.TargetFingerprint = config.TargetFingerprint(legacy.Targets[fixtureTargetGo])
    in.ConfigRevision = config.Revision(legacy); in.DecisionReason = "new_session"
    if err := s.Start(ctx,in); err != nil { t.Fatal(err) }
    return s
}
```
- [ ] fresh V2 Open五表空＋启动not_imported；同state重新打开仍零seed/零V2registry写；切V1首次seed一次；先已有002marker再V2→V1只读保留drift/原seed。V1oldkey与V2相同rawID不能共享/猜身份，切回V2满足sameidentity才继续。
- [ ] 构造真实003DB＋sidecars一致snapshot，完全关闭后用**旧d5fe3fe binary**临时config/state尝试serve，要求store_schema_too_new、零listen、前后DB/sidecar SHA一致；不能删ledger/table降级。旧binary自身ConfigV1合法，不能因configerror伪装schema拒绝。
- [ ] 003中段SQL/ledger/surface/commit注入与partial bundle/textversion/JSONwronghash/列缺/extra trigger/index/check/fk篡改：transactionrollback/null历史、源非变异preflight、错误仅safe code。保留FK on、rollback journal→WAL时机，不用新seeding修partial。
- [ ] GREEN CGO0 store＋integration/race；保留timeout/readfail/unavailable与下一startupfail明确生命周期；旧live/HardAudit不参与。backup restore只在t.TempDir synthetic副本，证明downgrade失去备份后记录，文档不承诺恢复新数据。
- [ ] Review历史不可变与recovery区别、JSON逐行检查bound、不用当前graph验证持久旧声明存在（缺声明应请求409而非启动迁移猜补）；commit仅另授权 `test: prove configured identity migration and recovery boundaries`。

### Task 16（T16）：Unix/PowerShell native smoke合同与cursor/tuple保护

**Files:** scripts/smoke/package-smoke.sh、package-smoke.ps1；tests/platform/package_test.go/smoke_commands_test.go/smoke_unix_test.go/registry_identity_test.go；如schema/generation断言存在于console observer tests，仅同步真正API相关oracle。
**Interfaces:** smoke CLI参数、四键ControlSelftestReport、cursor-baseline (Size,Visible) tuple与Job/cleanup proof保持；只改API期望和必要V2资源验收，不加入secret或宽松report字段。

- [ ] RED TestSmokeControlSelftestWireContract/TestSmokeControlSelftestWireValidatorHostileCases的新有效API2 case（API1应拒）；TestPackageSmokeReopensFromSameState/TestUnixSmokeIsolationAndRuntimeRejection与PowerShell实际函数extractor保留。
- [ ] Run `go test ./tests/platform -run 'Test(SmokeControl|PackageSmoke|UnixSmoke|PowerShell|WindowsSmoke)' -count=1`；本机无法运行native Windows/pwsh例子明确NOT_RUN，不伪mac替代Windows。
- [ ] shell embeddedPython检查api_version精确int2（bool/2.0/"2"不接受）、PowerShell JsonElement Number rawtext精确'2'；keys仍恰四个、duplicate/extra/wrongconnected/phase/datastate/tokenleak仍拒。report tests改合法2而非法1，CRLF extraction fixture保持。

```python
# scripts/smoke/package-smoke.sh 实际validator的改动点。
api_version = report["api_version"]
if type(api_version) is not int or api_version != 2:
    fail("api_version was not the approved integer")
```

```powershell
# scripts/smoke/package-smoke.ps1 对应exact JSON lexical predicate。
if ($elements['api_version'].ValueKind -ne [System.Text.Json.JsonValueKind]::Number -or `
    $elements['api_version'].GetRawText() -cne '2') {
  throw 'control self-test api_version was not the approved integer'
}
```

- [ ] status --json API2 required source/mode验证；现native smoke的schema_version=1与GET /v1/models=deepseek-auto继续作为V1 package回归，不误全换router。V2endpoint/package验收由T17额外host test，不能删legacy smoke。
- [ ] TUI synthetic/control child使用API2；检查native report tuple/schema version/build/native_library/rendered，以及cursor size/visible restoration、main buffer、mode、延迟观察、owned process clean exit/Job空。没有API变化依据不修改console实现、timer或弱化cleanup断言。
- [ ] GREEN platform宿主可运行部分＋Bunselftest/full Go schema；Linux/Windows native报告分别仍待各native host，actual source-script tests不是native package PASS。
- [ ] Review RF5两个脚本同行期望、四键/secret redaction、独立新临时目录、绝对包路径/extracted cwd/no development runtimes；commit仅另授权 `test: align native smoke with control API v2`。

### Task 17（T17）：完整验证、native package字节与可追溯构建

**Files:** 新tests/platform/configured_package_test.go；scripts/build/package/pkgbuild复用，非必须不修改；新scope临时staging/archives/证据。不能覆盖repo dist或旧archive/ledger。
**Interfaces:** product无新接口；new opt-in TestConfiguredActualPackageEndpoints通过ROUTER_TEST_ARCHIVE只用匹配host包；缺包/错OS是NOT_RUN，required native gate不能据此结束。

- [ ] RED new actual-package V2 oracle：extractarchive→packaged init→写synthetic V2三generic loopback Providers→三个prefix models router＋完整tools/续轮/restart；source build单元绿不足以证明packagedbytes。测试driver是开发期Go，**child**在extracted cwd/allowlisted PATH无Bun/Node/Go；Windows使用已验证owned console/Job方式，不用PID猜测cleanup。
- [ ] Run完整required命令（所有未来）并逐项记录：

```text
go run ./scripts/verify fast
go run ./scripts/verify integration
go run ./scripts/verify race
go run ./scripts/verify platform
go test ./... -count=1
CGO_ENABLED=0 go test ./internal/store -count=1
go vet ./...
go build -o "$EVIDENCE_ROOT/bin/router-new" ./cmd/router
./node_modules/.bin/tsc --noEmit --project tsconfig.json
go test ./internal/control -count=1
```

- [ ] 首次失败分baseline与feature，实施者按bounded修复fresh任务review；不删case/放宽schema/caps/排除typecheck。Go产物仅到已核验新private bin，不能覆写repo已有binary或旧artifact。
- [ ] 构建前manifest来源：SRC_HEAD=实际HEAD；记录git status与全部intended tracked diff/新增source bytes的SHA inventory。若未授权commit，version必须带source digest后缀标dev-candidate，manifest.commit仍真实HEAD，不假填cleanfeatureSHA；不要把baselineSHA单独当新源码证明。router包含Core/CLI，和router-tui这两个packaged executable共用同version/commit/defines。
- [ ] SOURCE_SHA定义：对WORK_ROOT下intended源码/tests/docs及锁文件的完整文件集合（含所有untracked新文件）逐文件计算SHA-256与byte size，以相对路径UTF-8字典排序，标准JSON编码`[{path,sha256,size}]`再SHA-256；inventory在EVIDENCE_ROOT保存，不纳入自身。集合不得包括node_modules/cache/artifacts/secret state，未预期用户文件先报告不擅读；基线tracked diff与该inventory都保留。不依赖git diff能覆盖untracked内容的假设。
- [ ] 定义此任务变量：BUILD_VERSION=`0.1.0-configured-dev-`＋SOURCE_SHA前12hex；BUILD_DATE为实际UTC RFC3339；TESTED_OS只在native执行后记录exact OS；STAGE、PROVISIONAL与FINAL分别是新EVIDENCE_ROOT/stage、candidate.tar.gz与native-tested.tar.gz（Windows为.zip），TARGET依据native host仅darwin/arm64、linux/amd64、windows/amd64三合法tuple（mac只证明darwin/arm64）。先核验parent且output不存在；builder会RemoveAll(stage)，禁止指旧目录。
- [ ] 使用真实已有命令与flags，执行者将已记录绝对路径填变量，workdir=新WORK_ROOT：

```text
go run ./scripts/build --target "$TARGET" --version "$BUILD_VERSION" --commit "$SRC_HEAD" --build-date "$BUILD_DATE" --output "$STAGE" --bun "$BUN_BIN" --repo "$WORK_ROOT"
go run ./scripts/package/main.go --stage "$STAGE" --out "$PROVISIONAL" --maturity NOT_RUN
go run ./scripts/package/main.go --verify "$PROVISIONAL"
/bin/bash "$WORK_ROOT/scripts/smoke/package-smoke.sh" "$PROVISIONAL" "$BUILD_VERSION"
# Windows native使用下列对应命令，而不是执行上面的bash行：
pwsh -NoProfile -File "$WORK_ROOT/scripts/smoke/package-smoke.ps1" -Archive "$PROVISIONAL" -Version "$BUILD_VERSION"
```

- [ ] 先从PROVISIONAL跑完整native smoke（原V1＋API2）以及新增V2 prefix/tool/restart process smoke；测试driver可读取并验证NOT_RUN provisional archive，不要求预先tested_native，避免验收循环。只有二者实际成功才允许下面最终包标记。
- [ ] 只在上述native实际成功且exact OS/version已记录后，标准packager写**另一FINAL路径**：`go run ./scripts/package/main.go --stage "$STAGE" --out "$FINAL" --maturity PASS --tested-native --tested-os "$TESTED_OS"`，不手改archive/manifest/SHA；verify FINAL，再从FINAL bytes重跑同native smoke与V2 process oracle。Linux/windows只有对应nativehost可打包，不能cross-build假nativePASS。
- [ ] `ROUTER_TEST_ARCHIVE="$FINAL" go test ./tests/platform -run 'Test(ActualPackageSmoke|ConfiguredActualPackageEndpoints)$' -count=1`；原TestActualPackageSmoke验证manifest/native flag/完整checksums但本身不替代process smoke，须保留绝对script实际执行回执。V2 test三个本机fake服务本期NoAuth只literal，no paidnetwork。
- [ ] 最终包中Core/CLI/TUI构建身份match、schemaAPI2、旧V1root与V2prefix、generation string/type、role/context、toolcycle、退出/重启与runtime_required=false由**实际最终bytes**证明。未运行平台逐项NOT_RUN，maturity不可自抬、构建成功不等于smoke。
- [ ] Review工具路径/依赖无新下载、native库/license/checksum/stage复制准确，新私有root不污染旧Ledger，commit仅另授权 `test: verify configured endpoint native artifacts`。

### Task 18（T18）：用户文档、evidence与最终独立review/验收stop

**T18执行完成summary：** 最终文档/私有回执已交付，最终SPEC/QUALITY修复复核与独立post-fix38commands已通过；仅用户验收及是否另授权commitmerge/publish/live待用户决定。保留下方原checkbox/Expected与conditional commit条件，不以盲勾声称全部首次TDD或提交已执行。新doc-only manifest/diff/seal见本scope scratch/final-acceptance-report.md；controller随后freshverify最终tree，源码/测试/锁/示例/依赖/归档不改。

**Files:** README.md、docs/quickstart.md、docs/release-notes.md；configs/example-v2.toml（T2已有完整示例）；新docs/evidence/config-driven-endpoints/{validation.md,compatibility.md}，保留旧证据全文。
**Interfaces:** 文档反映最终实际实现与未运行项，不增加product API/计划新scope。

- [ ] RED文档验收oracle：新用户仅凭quickstart应能init→手工完整V2→config check→print多Provider→选择agent baseURL/modelrouter/session header→三工具轮次；旧doc当前只deepseek-auto/API1不能表达，作为文档差距而非假runtime FAIL。
- [ ] 最小内容：copy获批例子（review tools/stream true，仅declared）；HTTPS/literalNoAuth无localhost/inlinekey；print-only不改userfiles/读token；restart与旧Offering保留/409限制；API2整套升级/003旧binary拒绝/备份恢复损失、source labels/caps/未知usage、本期不live/native其它协议。
- [ ] evidence记录每task/phase SHA＋dirty/source inventory、工具真实版本、全部命令/退出码、RED/GREEN/review修复回执、DBdrills/最终archive SHA/未运行OS/Harness。合成数值/path/IDs，无真实env/token/auth/Providerpayload；不引用旧Slice1 PASS替代新feature证据。
- [ ] Self-review本计划coverage表与spec§1–16逐项；fresh independent reviewer做完整spec/correctness/security/capacity/compat质量审阅，material P0/P1/P2交fresh bounded implementer修复＋retest＋复审，不用同一General会话包办所有后续。
- [ ] GREEN finalrequired验证在最后代码改动之后重跑，不用修复前结果；docs示例/schema/flags与真实binary一致，新post-fix suites有证据。运行缺失/原生平台NOT_RUN和真实Harness未测如实列，不宣称未证明能力。
- [ ] 用户验收后停等integration/commit/push/PR授权；不自动merge、release或恢复Hard-Audit。commit仅另授权 `docs: explain configured endpoint routing and validation`。

## Gate C / 完成判据

**执行完成summary（不改原条件checkbox）：** A+B+C required行为与最终独立SPEC/QUALITY修复复核、post-fix tester已通过；T18最终文档/私有回执完成，controller随后freshverify最终tree。用户验收仍待用户决定；commit/merge/publish/live从未自动执行、需另授权。原9bf68/pre-fix33/12SKIP与失败记录保留历史，当前14SKIP及PS/其它OSnative/真实Harness/live NOT_RUN不改作PASS。以下条件条款/conditional commit步骤不是执行许可，保持原勾选状态。

- [ ] A+B+C所有required行为实测；特别三subagent（含reviewer）完整tools/stream续轮、sharedHarnessID/restart/原Offeringpinning，不是只文本分流。
- [ ] 所有required Go/Bun/rootTS/integration/race/schema/redaction/容量/迁移drills通过；native host finalartifact已smoke，不能把optional platform skip当required PASS。
- [ ] independent spec/quality reviews material findings解决且post-fix重跑；全history/001002/旧shadow不被current file覆盖。
- [ ] 用户审阅验收报告；其它OS/真实Harness/付费pilot的NOT_RUN继续保留；实施完成也不包含未授权commit/merge/push/发布。

## 5. 全覆盖与type/self-review矩阵

| 获批spec范围 | 实现owner与不可替代oracle |
|---|---|
| §1/2 用户目的、URL单选择器、无额外抽象 | T2 graph＋T3fragment＋T10exact prefix＋T11三工具轮次；无Alias entity/16ports |
| §3 strict schema/变体/default/bounds/完整例子 | T1/T2 config errors及8/16/32/16、presence、review caps true；V1 golden不变 |
| §3.3 legacy Go/OR安全profile | T1Validate＋T6prepare＋T7relay＋T10/11双profile V1回归，fixed URL/model/privacy不变 |
| §4 URL/NoAuth/凭据/TLS/Proxy | T1 closed literal/ref、T6header、T10redirect spies/proxy nil/data token、T11None零resolve |
| §5 HTTP rawpath/auth/routermodels/method/root404 | T2Path resolver＋T10RawURI/clientmodel/bodylen/unknown path零dispatch |
| §6 generic subset/tools/history/stream/usage | T6two-step＋T7shape/RawMessage/unknown＋T11tool result续轮含stream，native protocols不扩 |
| §7 startup/offline/candidate/restart | T3offline no secret/stat/network/livev2unsupported＋T8 Service→T9真实dispatcher先构造/生产staticbudget gate＋T10budget失败两listener=0＋T12revision固定 |
| §8 namespace/HMAC/pinning/change/TTL/globalcaps | T8Golden/sharedID/boundA原limits-ref/409、T5原tx、T11restart/race/NoFallback |
| §9 003 nullable/history/surface/tx/recovery | T4完整ALTER/CHECK/typed/preflight、T5sameTX projection、T15真实001/002/oldbinary/rollback/mode |
| §10 freshV2空 vs oldshadow integrity/drift/runtime | T10mode bootstrap＋T12source状态＋T15五表零overwrite/partial/refusal |
| §11 API2 Go/TS/CLI/TUI/来源/generation精度 | T3 TestLegacyDoctorPublicRevisionOracle输出只PublicRevision＋T9authorDTO＋T13decoders/paths/source＋T14clone/render/16滚动＋T16exactreport |
| §12 512KiB完整预算/无删减/资源限 | T9真实validateStaticSnapshotBudget固定160/20/40/112/160/8分配500KiB＋T10prelisten失败＋T12合法max proof/人工负DTO拒绝＋runtime512KiB；parser cap不代替guard |
| §13 print/caller不同Providers/真实工具用途 | T3threefragments no keyread/write、T11由fragment驱动的synthetic toolcycle；非真实Harness版本宣称 |
| §14 phases/验证/平台证据/NOT_RUN | T0工具baseline闸门、A/B/C gate、T16/17native双脚本/最终bytes、T18完整report |
| §15/16 references/书面批准边界 | 本计划状态/执行方式/依赖许可；T0/T18禁止继承旧授权；不动获批R0.2正文 |

| 接口一致性 | 定义owner → 消费owner | 自审要求 |
|---|---|---|
| RouteIdentity 21字段/typedJSON/hash | T1 → T2/T4/T5/T6/T8 | 固定tags/order、empty变体、no ref/URL/hash到DTO、decimal同canonical |
| Document/CompiledCurrentGraph/RequestContext | T2 → T3/T8/T9/T10/T12 | 不可变private maps、ID而非bodymodel、原default vs boundOffering分开 |
| Binding.V2/RequestRecord.V2/RouteIDs/CostKind | T5 → T8/T9/T12/T15 | 旧nil、新complete、同tx/同generation、noFKshadow、Generic分类不借旧TargetID |
| ValidateConfigured/ValidateSelected/PrepareConfigured | T6 → T8/T10 | selected验证在resolve/Start前，V1入口签名保留，none只explicitlocal |
| IdentifyEndpoint/BeginConfigured/Selection.V2/End | T8 → T10/T11/T12 | exactly同endpointnamespace、一个Service/10000 cap、noSQL内keyIO |
| API2 Snapshot/ConfiguredSummaries/RouteIdentitySummary | T9 → T12/T13/T14/T16 | generator唯一type来源、generation string、oldshadow types独立、source/null组合完整 |
| Native four-key report/build identity/cursor tuple | T14 → T16/T17 | API2两script一致、真native/owned cleanup/最终byteSHA，无新增认证字段 |
| V1doctor公共revision | T2 PublicRevision → T3runDoctor | 仅报告输出覆盖，diagnose/probe/flags/exit保留；test private/public不相等且stdout/stderr无privatehash |
| staticSnapshot budget constructor gate | T9validateStaticSnapshotBudget/private ctor → T10serve → T12proof | producer成功return前必检查；sentinel固定code、listen0、negative seam仅坏output副本；500KiB+12KiB不变 |
| NewDocumentDispatcher真实模式构造 | T8Service → T9app/dispatch.go → T9budget fixture/T10HTTP | T9实现并测试production构造，不等T10、不stub；V1原路径/V2 immutable graph＋直连，0upstream IO |

计划R0.2文本自审：修独立review P2-1（V1doctor完整private config hash输出）与P2-2（只有fixture/runtime size检查、缺生产startup static budgetguard）；T3 public/private oracle、T9ctor guard、T10listen0、T12合法max/人工负DTO互补。其它接口/19tasks/phases/获批spec约束不重设计；修订不代表review复审通过或测试已跑。
计划R0.3文本自审：scoped P2前向引用修复——NewDocumentDispatcher与app/dispatch.go构造责任提前T9，T8真实Service可用，budget fixture先具备production依赖再验guard；HTTP/DispatchConfigured仍T10。R0.2 doctor/privacy/staticbudget修复保持，spec获批正文不变。
SDD兼容修正：只读核对`$HOME/.agents/skills/subagent-driven-development/scripts/task-brief:30–36`，标题识别为`^#+[ \t]+Task[ \t]+[0-9]+`且任务号后为非数字或行尾；全部19标题统一`### Task N（TN）：...`（N=0..18），T0等交叉引用保留。括号是非数字，0不会误匹配10；此为计划格式修正、非spec方案改变。未执行task-brief/未生成ignored briefs或SDD artifacts，未改用户skill脚本。
若实现发现approvedspec确有不可实现/冲突：提交bounded blocker＋代码/失败证据，停相应gate请用户修订spec；不能quiet改APImajor、None来源、绑定变更或caps。普通实现细节照本命名约定由implementer完成。
工具事实R0.2：main普通Go auto selection已有1.25.0，local fallback1.24.5，PATH Bun1.2.20；T0记录已有Go1.25.0 cache与Bun1.3.14 exact只读候选路径，执行期核验filename/版本并在新WORK_ROOT设process PATH。不是笼统缺工具，也不是借旧ledger执行许可；本stage未重跑版本/安装/test，候选失败才请求用户提供或另授权新scope安装。

## 6. 执行交接（现在停止）

本计划保存后只请求用户审阅并选择本期执行方式，推荐Subagent-driven（安全/持久化/多语言合同依赖多，fresh task review能及时发现边界遗漏）。
备选Native仅在用户明确选择、无subagent工具时由controller按executing-plans执行并安排最终独立review；当前没有选择。
**当前批准记录（2026-10-06）：用户回复“批准”，controller确认R0.3按推荐Subagent-driven执行T0及全部A+B+C。以上原交接措辞保留历史上下文，当前授权以本条与文首为准。本dispatch仅T0，baseline结果见新scope evidence；T1–T18功能验证仍NOT_RUN，不授权安装/下载、commit/merge/push/发布、真实状态/凭据或live活动。获批spec正文约束与skill脚本不改。**

**T18执行状态追加（2026-10-06）：T0–T17独立任务SPEC/QUALITY审阅均由controller记录通过；T17最新fresh测试/实际darwin-arm64包为本scope `logs/task17-4txgutw_/native-tested.tar.gz`，SHA256 `9bf68b5c3f33cb3a9248f7b62cd458fa08201d7315bd3758bc34952099f4ba9c`。T18仅文档/evidence/完整dirty-tree reviewpacket交付，不改源码/测试、不重建、不自行调用子代理。最终whole-source独立review及tester、用户验收和controller最终gate仍PENDING；不能将owning phase/task PASS标为最终gate关闭。旧交接/未运行措辞保留历史，本条不改任务规范/获批设计。当前无commit，保留所有scratch/log/archive/worktree，无安装、stage/commit/push/merge/main写入授权。位置见 `docs/evidence/config-driven-endpoints/final-handoff.md` 与本scope `task-18-report.md`。**

**最终执行状态追加（2026-10-06）：前条为pre-fix历史，不再current。T0–T18授权交付完成，最终三P2＋help修复SPEC PASS/QUALITY PASS与独立post-fix38commands通过；actual different合法Core pairing已独立重跑，same成功、wrong静默exit1/snapshot1/events0/upstream0。当前bda4…包及版本以当前摘要/validation为准，dirtyHEADd5 feature未合main。PSfailureRuntime/原0500/其它OSnative/真实OpenCode/AI SDK/live限制保留；只更新执行摘要与文档，不改规范、源码、测试、示例、锁或包。仅剩用户验收/是否另授权commitmerge或publish/live；保留所有工作树/scratch/cache/read-only依赖symlink。**
