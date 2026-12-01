# 上游失败分类、受控切换与分级冷却 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在不改变默认单次派发、冻结路由和持久化边界的前提下，实现已批准失败矩阵、分级被动冷却、真实请求单飞恢复及安全说明，并同步 capabilities v2 握手。

**Architecture:** 复用 `internal/upstream` 承载有限分类值和有界错误观察，`gateway` 提供已验证业务进度／终态证据，`health` 管理共享预算内的两级状态，`app` 只编排已授权的两次尝试。先准备新 GUI 与契约，再准备分类／relay 证据；双层健康、调度接线和 Core capabilities v2 在同一任务内启用，不产生运行新矩阵却宣告 v1 的可交付状态。无真实 vendor 全局规则的可靠依据，初始生产规则集为空，不触发 A300 或 credential R；测试局部规则验证这些机制而不冒充供应商兼容性。

**Tech Stack:** Go 1.25.0、现有 `net/http`／`encoding/json`／`jsonstrict`／SQLite harness；Vue 3.5.44、TypeScript 5.9.2、Vitest 5.0.5；现有 Tauri 2／Rust ≥1.91。根 Bun 声明 1.3.14，GUI Bun 声明 1.4.2；不新增依赖。

**Spec:** [2026-11-04-upstream-failure-policy-design.md](../specs/2026-11-04-upstream-failure-policy-design.md)（全文及 §11 已于 2026-11-04 获批准；实施计划已获用户批准（2026-11-05）；当前状态 **READY_FOR_PR_WITH_ACCEPTED_FAST_RISK**，source review 与 delivery prep 完成，PR/CI 待处理）。执行者必须同时读取、携带 spec 和本计划。

## Global Constraints

- 唯一工作树 `$HOME/.local/share/opencode/worktree/f75523/failure-policy-design`，规划基线 `729a4fec261e819ac748af80c066dd77aac8c456`、detached HEAD；不碰并行协议转换 checkout，不移植其 WIP。
- 默认单目标、单次；只有显式 enabled 策略允许最多 **2** 次、不同 provider、同冻结 public-model；配置候选最多 **3**，并入 admitted provider 后最多 **4**；skip 不消耗网络派发次数。
- frozen route、原请求意图、逐目标 Prepare／privacy、实际凭据、总 deadline、StartAttempt／FinishAttempt／FinalizeFailover、newest-head CAS 和 TTL 全部保留；TTL 从前一请求开始计，等于 TTL 仍续接，0 总跟随。
- 只有完整非 2xx HTTP 拒绝可取得 fallback 资格；commit 包括只写 headers、零字节 write 的提交尝试。cancel、transport、本地失败、200 envelope／SSE 失败、恢复流程均不新增派发。
- 错误语义最多 **65,536 字节**；第 **65,537** 字节仅探测超限；限内必须真实 EOF。读失败／截断／超限不按前缀处罚。成功 stream 不全量缓冲；非流复用现有完整验证缓存，不复制第二份完整 body。
- 分类、fallback 资格、健康反馈、安全 message 分离。可信请求／context／内容拒绝优先否决；未知状态按 spec §4 兜底。unknown 401/402/403/404 各自计类，不以 quota／credit／balance 字眼扩大 scope。
- T30=一次、candidate 30 秒；R=一次、默认 candidate，Retry-After 1–300 秒／默认30；C60=同 scope/class **[t−60秒,t]** 两次、candidate 60 秒；A300=已证实全局范围同窗两次、credential 300 秒。时间以接受终态的单调观察时钟为准。
- `now < until` 才 cooling；等于到期 unknown；保留恢复标记，同类恢复失败一次续罚；截止只延长；中性事件不计、不清罚；首语义只释放占位，最终有效业务成功才按覆盖类清状态。
- candidate HMAC(config,provider,model,key) 与 credential HMAC(config,provider,key) 复用原算法；每 scope/class 单独 terminal sequence fence，并保留 config、credential-read order、claim generation 和 owner fencing。
- candidate＋credential 共用 **4096** 槽；有限 class、每类最多两次近期时间、每 scope 至多一 owner。不可淘汰活跃 owner；安全保留失败时显式路径 503／既有 `internal_error`，默认路径只丢观测、不拒发。重启清空、不从 durable rows 重建或重放。
- 客户端仅本地固定模板＋许可值；无 raw body、prompt、key、headers、私有 URL、digest；UTF-8／控制符清理→最终 redaction→**2,048 字节** UTF-8 安全截断仍保留。不捕获正文／凭据进入错误对象、日志或元数据重试闭包。
- 无新增 control API／DB 字段、公开 class、健康枚举、skip reason、策略 schema 或用户 feature flag；cooling／unknown 投影复用，busy skip 使用 `cooling_skip` 且 `retry_at_ms=null`。
- capabilities 功能版本 v2≠control API v2：路径仍 `/api/v3/failover/capabilities`，3个字段，max_attempts=2，精确升序唯一集合 `{400,401,402,403,404,408,422,429} ∪ {500..599}`（108项），响应≤4KiB；Rust 路径／凭据边界不变。新 GUI 精确支持 v1/v2，旧 GUI 拒 v2；已有 enabled 策略升级后使用新矩阵，disabled／缺失不自动开启。
- 不接入 quota 轮询、主动 probe、pool 发现、永久封禁、指数退避、Magpie transport／first-token／replan、多账户／跨模型轮转；不改变用量、response-model、隐私及全局选择的所有权。
- 本轮只写两份规划文档（历史规划阶段；实施计划已于 2026-11-05 获用户批准并开始执行）。未来实施也不默认 commit／push／merge／安装／升级工具链／真实状态迁移／修改用户 OpenCode 配置／paid-live；若另获提交授权，两份文档必须成对纳入，不能只提交计划漏掉 spec。

## Review Focus

1. **RF1：伪造语义／身份**——重复键、非法 UTF-8、prompt 回显、同 key 或自取 vendor 名不能扩大处罚；未知 402 只 candidate C60。所属 Task 2 Steps 2–5、Task 4 Steps 7–9。
2. **RF2：长流占位与写出**——start/usage/keepalive、privacy 缓冲、失败 write/flush 不释放为成功；首语义释放后旧失败不能覆盖新成功。所属 Task 3 Steps 4–7、Task 4 Steps 7–9、13–15。
3. **RF3：双层容量与身份竞态**——4096 共享预算不能挤掉活跃 owner，旧 claim/credential read 不能复活；默认单次不能被观测预算挡住。所属 Task 4 Steps 7–9、13–15。
4. **RF4：读完、commit 和 barrier 间的竞态**——65,536字节真实 EOF 与截断必须区分；cancel/drain/config/barrier 失败不多发，skip 不盖掉真实上游失败。所属 Task 2 Steps 2–5、Task 4 Steps 10–15。
5. **RF5：混合版本与迟到 GUI 结果**——v1/v2 必须匹配各自精确集合；旧 GUI 安全拒 v2、未知能力不能启用、旧 identity 回包不能解锁新草稿。所属 Task 1 Steps 1–8、Task 4 Steps 1–3、Task 5 Step 1。

---

## 文件职责与依赖图

下列新增文件按职责而非按文件数拆任务；已有源不做无关重排。`Read` 是实现前需核对但不预设修改的边界。所有路径相对本工作树。

| 任务 | 可独立验收的交付物 | 主要所有权 | 依赖 |
| --- | --- | --- | --- |
| 1 | 新 GUI 支持两代能力，契约／Rust 测试准备完成，Core 仍准确宣告 v1 | GUI failover client/editor、v3 OpenAPI、native tests | 无 |
| 2 | 无正文泄漏、有限语义规则的有界观察库，生产 vendor 扩范围规则为空 | 新 `internal/upstream/failure.go`、`failure_test.go` | 无，可与1独立验证 |
| 3 | Relay 提供成功／失败证据与首语义通知，普通错误不反射正文 | gateway relay、privacy 已有语义出口 | 2 |
| 4 | **原子启用单元**：两级健康＋恢复单飞＋max2编排＋capabilities v2，当前行为说明同步 | health、app、session skip、control producer | 1、2、3 全部验收 |
| 5 | 真 Core 离线回归、全分支独立验收与升级证据说明 | integration、现有 verify 入口、文档 | 4 |

Task 4 不按层拆成可发布的半成品：占位需要真实 relay 进度，新的派发矩阵与能力宣告必须同源上线。其内部红绿循环可以分段执行和检查，但完成前不得把中间树当作已完成交付、发布或安装。不是增加运行时开关来绕过一致性。

## 执行前置与证据格式（计划批准后才执行）

- [ ] 重新读本树 `AGENTS.md`、`README.md`、`api/README.md`、`apps/gui/README.md` 和 spec；运行 `git status --short --branch`、`git rev-parse HEAD`，保留无关改动，不 reset/sync 其他 checkout。当前 spec/plan 都未跟踪；先确认两者存在。
- [ ] 用 `command -v go bun cargo rustc`、`go version`、`bun --version`、`cargo --version`、`rustc --version` 核对已安装工具；按 `go.mod`、两个 `package.json`、`apps/gui/src-tauri/Cargo.toml` 对照。规划时 Go 不在 PATH，只有既往 `go env` command-not-found；若执行时仍缺失，记录 `IMPLEMENTATION_BLOCKER: toolchain unavailable`，不安装、不借用兄弟树 binary、不称测试通过。
- [ ] 为每轮测试创建独占临时 HOME/config/state/TMPDIR 和 `SUPERVISOR_TEST_OWNERSHIP_DIR`，优先使用环境批准的 `/private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode`；确认 canonical 路径／socket 长度和 harness 路径要求。只使用 fake credentials、本地假 transport／httptest；不继承真实 provider 环境，不启动默认 GUI/Core。
- [ ] 使用现有缓存运行离线检查；Go 设置 `GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off` 并明确测试用缓存路径，Cargo 设置 `CARGO_NET_OFFLINE=true`。`bun x` 前确认相应目录的 `node_modules/.bin/vitest`／`node_modules/.bin/tsc` 已安装，缺失即BLOCKED而非让bun自动下载。缺模块／依赖不偷偷联网安装；若之后另获依赖准备授权，只按相应目录 `bun install --frozen-lockfile`，不升级 lockfile。
- [ ] 每次红绿记录命令、源码状态、测试名、断言失败原因／退出码。**编译失败、缺工具、缺模块不算 RED；历史 PASS 不算本轮 GREEN。**新 API 的单测可先写类型与最小可编译零行为桩，再证明断言失败；必须明确这是新组件行为 RED，不冒称原 bug 重现。已有路径优先通过现有真实 harness 重现。
- [ ] 推荐每 task fresh implementer；每 task 后独立 reviewer/tester，material finding 解决后再继续。普通修正仍发 fresh implementer，不因文件多改用 General。当前本轮不启动任何执行代理。

### Task 1: 准备 capabilities v1/v2 消费端与契约

**Files:**
- Modify: `apps/gui/src/control/failover-client.ts`（`decodeCapabilities`／`readCapabilities`）。
- Modify: `apps/gui/src/components/FailoverEditor.vue`（能力状态与确认说明）；`api/control.openapi.yaml`（`FailoverCapabilities` 约束／版本含义）。
- Test/Modify: `apps/gui/tests/failover.test.ts`、`apps/gui/tests/model-compatible-routing.test.ts`、`apps/gui/tests/tauri-fetch.test.ts`、`apps/gui/src-tauri/src/control/tests.rs`、`internal/control/failover_test.go`。
- Read: `apps/gui/src/transport/tauri-fetch.ts`、`apps/gui/src-tauri/src/control.rs`、`internal/control/control_test.go`、`internal/control/failover.go`；本任务不改 Core v1 产出。

**Interfaces:**
- Existing wire: `control.FailoverCapabilities{Version int, MaxAttempts int, RetryableStatuses []int}`，3个 JSON 字段保持；`Route::FailoverCapabilities {}`、固定 GET／4096 bound 不变。
- Change TS: `interface FailoverCapabilities { version: 1 | 2; max_attempts: 2; retryable_statuses: readonly number[] }`；`decodeCapabilities(v: unknown): FailoverCapabilities` 替代现有返回 `true`；`readCapabilities(o: FetchSnapshotOptions): Promise<FailoverCapabilities>`。
- Caller 同步：`FailoverEditor.vue` 的 watcher 保存解码对象而非仅 `supported=true`；上面两个 GUI 测试中的 v1 fixtures 保留，新增 v2 fixtures；无其他生产 caller（执行时再次 grep 确认）。现有 `save` emit、config PUT 与 revision/epoch/identity guards 不改。
- Produces: Task 4 启用所需的双版本消费者和已审契约，不是 Core v2 生效信号。OpenAPI 保留 object 的已有 properties/required：version改enum `[1,2]`，max_attempts const2，数组minItems4/maxItems108/uniqueItems；在 `allOf` 中用两条 `if version const → then retryable_statuses const完整数组` 绑定各版本，保持现有DTO字段检查正常，不引入新组件schema或放宽成任意108状态。不改 frozen v2 schema／TUI，也不运行 `-update-schema`。

- [x] **Step 1 — 行为测试。** 在 `failover.test.ts` 以现有 decoder/editor 写 `capabilities v2 enables only after acknowledgement`：输入硬编码108项 expected，预期可以勾选、未确认费用仍不能 save、确认后只 emit 一份原配置字段不丢失的草稿。此时不依赖新增返回类型即可写断言。

  核心断言（`v2Fixture` 的列表来自本计划精确集合，不从生产decoder取expected）：
  ```ts
  expect(() => decodeCapabilities(v2Fixture)).not.toThrow();
  expect(w.get('[data-enable]').attributes('disabled')).toBeUndefined();
  expect(w.emitted('save')).toBeUndefined(); // 确认费用之前
  ```
- [x] **Step 2 — RED。** GUI目录运行 `bun x vitest run tests/failover.test.ts --maxWorkers=1`；确认 v2 被现有 v1 decoder 拒绝／editor disabled 导致断言失败，而非类型错误。
- [x] **Step 3 — 实现消费者。** 严格校验 v1 `[429,502,503,504]`、v2 108项升序唯一数组；缺项、多项、重复、乱序、错误 max、未知 version 全拒。版本化文案：v1 保留四状态；v2 明示“仅完整、未提交且满足语义／安全门槛的拒绝可最多换一次；400/422 有条件；请求／内容拒绝不重发；可能额外费用”。不把列表写成无条件保证。
- [x] **Step 4 — RF5 反例。** 增加 `capability version and exact set must agree`、`late capability cannot unlock another identity`：分别错配版本／列表、108变107/109、添加409/499、交换两项、重复500、版本3、404、能力断连及旧请求晚回；只 v1/v2 正确握手能启用。保留 v1 editor/model-compatible-routing 用例。
- [x] **Step 5 — GREEN。** GUI目录运行 `bun run check`；要求 Vue 类型与 Vitest 退出0，不能只看单文件测试。
- [x] **Step 6 — 契约／native 边界测试。** 在 `internal/control/failover_test.go` 添加 `TestFailoverCapabilitySchemaVersions`，读取真实 OpenAPI 的版本与精确数组约束；native 扩展 `failover_native_response_bounds` 和固定 route 测试：合法 v2 body 原样透传且<4096，4097 字节 Content-Length／chunked 都拒；任意 URL、query、method 不被放行。GUI transport 测试仍只能产生 `{kind:'failover_capabilities'}`。
- [x] **Step 7 — RED→约束实现。** 先运行 `go test ./internal/control -run 'TestFailoverCapabilitySchemaVersions' -count=1` 确认旧schema仅v1导致断言失败；再更新 OpenAPI，三个字段不变，v1/v2 各自精确值与语义门槛进入 description/约束。Rust 不修改允许路径或上限；测试不足处只补测试。
- [x] **Step 8 — 验收。** 运行根 `go test ./internal/control -count=1`（含 DTO 与 frozen TUI 零差异），native目录 `cargo test failover -- --test-threads=1`，GUI再跑 `bun run check`。保留基线 decoder 的测试局部副本或固定 SHA 源夹具，断言旧 decoder 对 v2 throw，并注明这只是该旧源码拒绝证明、非已安装GUI运行验收。Core 此阶段仍输出精确 v1。

### Task 2: 有界错误观察与有限语义分类

**Files:**
- Create: `internal/upstream/failure.go`、`internal/upstream/failure_test.go`。
- Read: `internal/upstream/prepare.go`、`internal/upstream/assemble.go`、`internal/configured/routing_graph.go`、`internal/jsonstrict/check.go`、`internal/jsonstrict/unicode.go`。
- Read: `internal/app/failover_dispatch.go`（`boundedErrorUsage`）、`internal/gateway/relay.go`（`contextOverflow`／`declaredStreamFailure`）、`internal/gateway/c1_context_test.go`；替换 caller 在 Tasks 3/4，不提前启用派发矩阵。

**Interfaces（均为新增 internal Go 值，不是公开 DTO）:**
- `type FailureClass uint8`，有限常量：`FailureNone, FailureRequest, FailureContext, FailureContent, FailureUnknown401, FailureUnknown402, FailureUnknown403, FailureUnknown404, FailureTemporary, FailureRateLimit, FailureModel, FailureCapability, FailureCredential, FailureAccount, FailureQuota`。不得用上游字符串动态建类。
- `type FailureEvidence uint8`：`EvidenceNone, EvidenceHTTPStatus, EvidenceChatProtocol, EvidenceVendorRule`；`type FailureScope uint8`：`ScopeNone, ScopeCandidate, ScopeCredential`；`type Penalty uint8`：`PenaltyNone, PenaltyT30, PenaltyR, PenaltyC60, PenaltyA300`。
- `type ErrorEnvelopeKind uint8`：`EnvelopeHTTP, EnvelopeChat, EnvelopeSSE`；规则同时限定配置、格式和语境，不能把现有SSE规则无证据泛化到非流。
- `type ClassMask uint64`；`type RecoveryEvidence struct { Candidate ClassMask; Credential ClassMask }`。只容纳上述有限 class 的 bit，默认零值无恢复证据；两级 mask 分开推进 fence。
- `type Failure struct { Class FailureClass; Evidence FailureEvidence; Scope FailureScope; Penalty Penalty; CanFallback bool }`。`type FailureObservation struct { Failure Failure; RawUsage json.RawMessage; LegacyContextOverflow bool }`；最后一个布尔只保留原400/413/422客户端context映射，不是vendor证据或健康惩罚依据。不保存正文、vendor prose、URL、key 或任意 rule 文本。
- `type FailureClassifier struct`（字段不导出，仅已选中的静态有限规则）；`func NewFailureClassifier(p configured.ProviderSpec) FailureClassifier`：只从已冻结保存配置绑定规则，不保留整个 ProviderSpec 或 credential。
- `func ReadHTTPFailure(body io.Reader, status int, classifier FailureClassifier) (FailureObservation, error)`：唯一≤65537读取、确认真实EOF、严格解析与usage提取；读错误返回固定本地错误，不 wrap 原始错误；invalid JSON 等完整未知体返回状态兜底且 `error=nil`。
- Move private `func legacyContextOverflow(status int, code, text string) bool` into本文件：只消费同次解析得到的code及原映射所用的message（原非JSON分支只在内部临时取限内text），按现有gateway的400/413/422规则产出上述布尔，既有413映射保留；不使raw文案成为新增分类证据。和error/usage共用一次有界body观察，不再次解析整份JSON，不暴露text给caller；Task3删除原gateway `contextOverflow(data []byte) bool` 的重复所有权。
- `func (c FailureClassifier) ClassifyErrorEnvelope(kind ErrorEnvelopeKind, status int, data []byte) Failure`：仅已识别Chat/SSE error 的≤65536字节临时视图，actual HTTP200永远 `CanFallback=false`。ReadHTTPFailure内部使用EnvelopeHTTP；gateway分别传EnvelopeChat或EnvelopeSSE，不能把正常choices内容当error输入。
- `func (c FailureClassifier) SuccessEvidence(data []byte) RecoveryEvidence`：只由relay在已验证业务输出处调用；有限规则可检查≤64KiB当前body/event，返回scope/class覆盖mask，不保存bytes。超限不做vendor语义推断，但不否认relay本身已验证的普通candidate业务成功。
- 测试局部注入：`type failureRule struct { applies func(configured.ProviderSpec) bool; failure func(ErrorEnvelopeKind, int, map[string]json.RawMessage) (Failure, bool); recovery func(map[string]json.RawMessage) RecoveryEvidence }`；不导出 `func newFailureClassifier(p configured.ProviderSpec, rules []failureRule) FailureClassifier`。生产构造只传有证据的静态规则，**初始vendor集合为空**；`_test.go` 的规则和假vendor身份只存在测试编译中，不加运行时注册／配置入口。

- [x] **Step 1 — 锁定规则准入。** 在新测试文件记录现有协议证据来源：OpenAI-compatible配置约束、结构化 `context_length_exceeded`、SSE `error.code` 精确408/429/5xx。只复用这些已存在的有限协议语义；400/422的旧context文案映射留在gateway原有适用状态内，不泛化为vendor全局规则。任何真实vendor新规则必须同时有可核对来源、适用配置谓词、反例与恢复规则；本计划不搜索／启用此类规则。
- [x] **Step 2 — 写固定 oracle。** `TestFailureStatusMatrix` 明确写定每行 class/evidence/scope/penalty/fallback：unknown401/402/403/404各自C60/true；408及500/501/502/503/504/529/599为Temporary/T30/true；429为RateLimit/R/true；未知400/422及其他状态为None/None/false。另遍历500..599仅验证每项都等于硬编码 Temporary/candidate/T30/true，不调用生产predicate计算expected。
- [x] **Step 3 — 写 RF1／RF4 反例。** `TestFailureSemanticPriorityAndScope` 用test-local规则覆盖 request/context/content 在402/503否决；400/422的quota/model/capability/ratelimit；credential/account全局A300及credential R；HTTP200错误无fallback。`TestFailureUntrustedBodyAndVendorIsolation` 覆盖空、HTML、畸形／重复key／非法UTF-8／自由文本／prompt回显、泛化quota词、同名不同vendor／同key不同provider／URL子串伪装均不扩大scope。`TestReadHTTPFailureRealEOF` 覆盖65535/65536/65537、尾部io.ErrUnexpectedEOF、先返回n再报错、未知Content-Length、reader被取消；限内错误usage仍按原字段交给NormalizeChat。
- [x] **Step 4 — 可编译行为 RED。** 建立上述最小类型和无分类／无证据的可编译桩（不接生产caller），运行 `go test ./internal/upstream -run 'Test(Failure|ReadHTTPFailure)' -count=1`；要求观察到具体 class/fallback/读取边界断言失败。记录“新观察库RED”，不将 missing symbol 当原bug。
- [x] **Step 5 — 实现并 GREEN。** 在 `failure.go` 内用现有 jsonstrict＋UTF-8验证、一次限内解析完成usage和error对象观察。顶层／明确error字段以外不递归搜索模型输出或工具参数。`LimitReader`必须用65537而非65536；超限／read-error丢弃语义前缀。执行 `go test ./internal/upstream -count=1`，全部通过。
- [x] **Step 6 — 恢复规则测试。** `TestFailureRecoveryEvidenceCoverage` 固定mask断言：同candidate业务成功覆盖普通可用性／未知状态／model/capability；不默认清已识别quota；同credential真实认证成功仅在测试规则明示时清credential/account；quota只有测试规则的同范围被动证明可清，另一model/pool成功不能清。`TestProductionFailureRulesDoNotInferGlobalScope` 覆盖所有生产保存provider形状，通用invalid_api_key／insufficient_quota仍不能产生credential scope；运行同包测试通过。产物仅库，capabilities仍v1、现有派发不变。

**矩阵测试的固定期望表（Task 2分类、Task 4真实派发各自使用字面量oracle）：**

下表派发次数假定完整EOF、未commit、无取消／本地失败、有一个可用同模型备用；否则由硬门槛测试单独证明不派发。`N/秒` 是阈值／档位持续时间，不是第一次就冷却。所有无可信语义的行使用 `EvidenceHTTPStatus`，没有可分类原因的其他状态使用 `EvidenceNone`；可信协议／vendor fixture 分别使用 `EvidenceChatProtocol`／`EvidenceVendorRule`。

| HTTP／证据 | FailureClass | Scope | Penalty（N/秒） | CanFallback | enabled/default网络次数 |
| --- | --- | --- | --- | --- | --- |
| 401未知 | FailureUnknown401 | ScopeCandidate | PenaltyC60（2/60） | true | 2/1 |
| 402未知 | FailureUnknown402 | ScopeCandidate | PenaltyC60（2/60） | true | 2/1 |
| 403未知 | FailureUnknown403 | ScopeCandidate | PenaltyC60（2/60） | true | 2/1 |
| 404未知 | FailureUnknown404 | ScopeCandidate | PenaltyC60（2/60） | true | 2/1 |
| 408真实上游状态 | FailureTemporary | ScopeCandidate | PenaltyT30（1/30） | true | 2/1 |
| 429默认，缺Retry-After | FailureRateLimit | ScopeCandidate | PenaltyR（1/30） | true | 2/1 |
| 500..599逐个，含501/529/599 | FailureTemporary | ScopeCandidate | PenaltyT30（1/30） | true | 2/1 |
| 400／422未知 | FailureNone | ScopeNone | PenaltyNone（0/0） | false | 1/1 |
| 400／422可信candidate quota fixture | FailureQuota | ScopeCandidate | PenaltyC60（2/60） | true | 2/1 |
| 429可信candidate quota fixture | FailureQuota | ScopeCandidate | PenaltyC60（2/60） | true | 2/1 |
| 400／422可信model fixture | FailureModel | ScopeCandidate | PenaltyC60（2/60） | true | 2/1 |
| 400／422可信capability fixture | FailureCapability | ScopeCandidate | PenaltyC60（2/60） | true | 2/1 |
| 402／400／422可信临时限流，缺header | FailureRateLimit | ScopeCandidate | PenaltyR（1/30） | true | 2/1 |
| 401可信全局credential fixture | FailureCredential | ScopeCredential | PenaltyA300（2/300） | true | 2/1 |
| 403可信全局停用fixture | FailureAccount | ScopeCredential | PenaltyA300（2/300） | true | 2/1 |
| 402／429可信全局quota fixture | FailureQuota | ScopeCredential | PenaltyA300（2/300） | true | 2/1 |
| 429可信全模型临时限流fixture，缺header | FailureRateLimit | ScopeCredential | PenaltyR（1/30） | true | 2/1 |
| 402／503可信普通请求错误fixture | FailureRequest | ScopeNone | PenaltyNone（0/0） | false | 1/1 |
| 402／503结构化context code | FailureContext | ScopeNone | PenaltyNone（0/0） | false | 1/1 |
| 403／503可信内容拒绝fixture | FailureContent | ScopeNone | PenaltyNone（0/0） | false | 1/1 |
| HTTP200已验证SSE error，error.code=503 | FailureTemporary | ScopeCandidate | PenaltyT30（1/30） | false | 1/1 |
| 409／499／其他未知、200未知协议失败 | FailureNone | ScopeNone | PenaltyNone（0/0） | false | 1/1 |

fixture语义行由upstream同包test-local classifier证明；Task4编排测试对这些行可通过既有 `seams.relay`／内部已分类值验证健康出口，**不能借此让真实生产provider启用fixture规则**。400/422语义fallback的端到端资格在Task4用直接调用 `canFallback` 加真实CommitGate验证，再与真实HTTP未知400/422单发测试配对；生产没有已准入vendor规则时不虚构真实vendor的两次派发证明。

### Task 3: Relay 提供可信进度／终态证据与固定安全说明

**Files:**
- Modify: `internal/gateway/relay.go`（RelayOptions/RelayResult、HTTP错误、envelope、markSemantic、complete）；必要时仅接线 `internal/gateway/privacy_restore.go` 的已有语义出口。
- Create: `internal/gateway/failure_observation_test.go`。
- Test/Modify: `internal/gateway/hot_response_test.go`、`internal/gateway/hot_fix_test.go`、`internal/gateway/c1_context_test.go`、`internal/gateway/relay_test.go`、`internal/gateway/response_model_test.go`、`internal/gateway/privacy_tool_semantic_test.go`、`internal/gateway/privacy_restore_stream_test.go`。
- Read: `internal/gateway/chat_shape.go`、`internal/gateway/commit.go`、`internal/gateway/limits.go`；不更改提交定义或现有大小／timeout常量。

**Interfaces:**
- Consumes Task 2全部分类接口；现有 `Relay(ctx context.Context, w http.ResponseWriter, resp *http.Response, options RelayOptions) (RelayResult, error)` 签名不变。
- Add `RelayOptions.FailureClassifier upstream.FailureClassifier`、`RelayOptions.OnFirstSemantic func()`（nil无操作、最多一次、同步短回调）；Add `RelayResult.Failure upstream.Failure`、`RelayResult.Recovery upstream.RecoveryEvidence`、`RelayResult.BusinessSuccess bool`。全部内存字段，不进入DTO／store；`RawUsage`、ResponseModel、FirstSemanticAt 等原接口保留。
- Add `func UpstreamErrorMessage(status int, failure upstream.Failure) string`（只固定文案与真实整数状态）；`func SafeErrorMessage(message string, redact func(string) string) string`（清理→redaction→2048-byte UTF-8边界）；普通relay和Task4 failover共同消费。
- Change private `func (r *relayRun) clientErrorMessage(message string) string`：只接受上述本地模板，不再接受raw body；原 `contextOverflow(data []byte) bool` 的所有权移至Task2，删除此处重复实现，消费Task2已定义的 `FailureObservation.LegacyContextOverflow`。外层402/5xx的可信结构化context只走Failure否决，不扩大旧文案规则；不再次读取或复制正文。
- `markSemantic()` 在已有时间戳位置通知callback；`complete()` 只在正常协议完成且已实际写出有效业务结果时置 BusinessSuccess 并发布暂存的 Recovery；保持客户端对空结果等既有兼容性，不把 TerminalCompleted 无条件当健康成功。
- 原 `RelayResult.UpstreamFailure()`／`declaredStreamFailure(data []byte) bool` 的续接故障判据保持；新的健康Failure/BusinessSuccess不能替代app `continuationFailed`，避免借健康修订改变TTL／续接失败语义。
- Callers：现有 app 两个 `d.relay` 调用在Task4传真实冻结classifier／ticket回调；本任务可用nil callback测试，零值classifier仅协议规则／状态兜底、无vendor扩范围。所有直接构造RelayOptions的旧测试保持可编译，预期原文透传的测试须改为固定安全模板。

- [x] **Step 1 — 原路径 RED。** 在 `failure_observation_test.go` 写 `TestRelayUnknown402UsesFixedMessage`，直接调用现有Relay，body含假key、prompt、私有URL及quota文案，断言消息含“HTTP 402，具体原因未确认”、不含任何正文哨兵。运行 `go test ./internal/gateway -run '^TestRelayUnknown402UsesFixedMessage$' -count=1`，确认现有 `clientErrorMessage` 反射正文导致行为失败。
- [x] **Step 2 — 固定模板。** 实现两个message函数；unknown401/402/403分别固定“上游返回 HTTP N，具体原因未确认”，404固定“上游所请求资源不可用，请检查模型或端点配置”；临时故障、限流、可信context/request/content/model/capability/credential/account/quota各有本地固定说明，不输出规则匹配原文。普通错误改用ReadHTTPFailure；完整usage保留，原始bytes不在RelayResult/Error中存放。provider前缀如保留，仅既有合法ID且最终整体≤2048字节。
- [x] **Step 3 — 映射 GREEN。** 更新旧 `TestHotErrorMessages`／`TestHotSanitizedErrorRedaction`／`TestHotProfileOnlyBoundedErrors` 等明确期待上游原文的断言，而不删除隐私覆盖。保留401/403原status/auth code、429 rate code、其他4xx rejected、5xx→502 unavailable、真实UpstreamStatus；保留413和400/422原context映射及其状态限制。分类否决fallback不等于擅改HTTP映射。运行 `go test ./internal/gateway -run 'Test(RelayUnknown402|Hot|C1Context)' -count=1` 通过。
- [x] **Step 4 — RF2 成功证据测试。** 添加 `TestRelayBusinessSuccessEvidence`：非流合法content/reasoning/tool、完整正常终态才成功；200 envelope、空/usage-only、形状／privacy／转换／取消／read/write失败均无Recovery。流 role/start、空delta、tool id/type、usage、keepalive、纯元数据DONE均无证据；合法内容／配置允许reasoning／验证工具name/arguments写出flush成功才触发callback。首语义callback时 BusinessSuccess仍false，计数不应由callback清除。

  成功流断言为 `callbacks == 1 && result.BusinessSuccess && result.Recovery.Candidate != 0`；纯metadata终止为 `callbacks == 0 && !result.BusinessSuccess && result.Recovery == (upstream.RecoveryEvidence{})`；首语义后显式错误为 `callbacks == 1 && !result.BusinessSuccess && !result.Failure.CanFallback`。这些断言不从 `TerminalState` 反算expected。
- [x] **Step 5 — RED→证据接线。** 新增字段/空callback接线使测试编译，再运行 `go test ./internal/gateway -run 'TestRelayBusinessSuccessEvidence' -count=1` 验证callback次数／BusinessSuccess断言失败；之后在现有 `markSemantic`、privacy `emitPrivacyFrame` 和 `complete` 路径最小接线。callback只捕获ticket，不捕获key/body。正常stream终止仍是既有协议终止，不能伪造DONE。
- [x] **Step 6 — 错误／资源反例。** `TestRelayEnvelopeBoundAndPostSemanticFailure`：200顶层error保持原协议失败且不证明健康；只有满足对应EnvelopeChat规则的可信语义才有健康class，未知保持中性。既有可信SSE error.code=408/429/5xx在首语义前后有对应失败class但无fallback；其依据不能自动套到非流同名字段。单error数据65536可分类、65537保留原协议失败且未知不惩罚；普通输出／工具参数里的error字样不是错误。复用阻塞reader、失败writer/flush、privacy分片harness，证明首帧即时转发、keepalive到总deadline才清理、不新增probe timer；不靠睡60分钟，使用既有 `relayWith` 的测试timeout注入。检查response-model仍从正常帧观察、error不冒充型号，usage/finishReason/隐私计数不重复。
- [x] **Step 7 — 验收。** 运行 `go test ./internal/gateway -count=1`、`go test -race ./internal/gateway -count=1`。逐读成功非流路径确认只复用 `data`，逐读stream确认只处理当前事件；测试 `SafeErrorMessage` 的控制符重组key、中文截断、redactor失败输入边界，不把“不反射raw”当删除纵深防御的理由。本阶段仅产证据，health和新fallback尚未接线，Core仍v1。

### Task 4: 原子启用 v2 双层健康、单飞恢复与受控派发

**Files:**
- Modify: `internal/health/tracker.go`。
- Create: `internal/health/policy.go`（有限类计数／期限／恢复证据计算）、`internal/health/policy_test.go`、`internal/health/recovery_test.go`。
- Modify: `internal/app/health_observation.go`、`internal/app/failover_dispatch.go`、`internal/app/dispatch.go`、`internal/session/failover.go`、`internal/control/failover.go`。
- Test/Modify: `internal/health/tracker_test.go`、`internal/app/failover_dispatch_test.go`、`internal/app/failover_review_regression_test.go`、`internal/session/failover_test.go`、`internal/control/failover_test.go`。
- Create: `internal/app/failure_policy_test.go`、`internal/app/recovery_dispatch_test.go`。
- Modify behavior docs at this activation gate: `AGENTS.md` 的旧四状态限制、`README.md` 的 Passive health and controlled failover、`api/README.md` 的 privacy/failover条款、`apps/gui/README.md` 的能力兼容说明；不覆盖历史证据。
- Read/regression: `internal/app/privacy_failover_integration_test.go`、`internal/app/privacy_failover_timing_test.go`、`internal/store/attempts.go`、`internal/configured/failover.go`、`internal/credentials/router_failover.go`；无DB／router schema迁移。

**Interfaces（Task 4 同一次验收内同步 producer/caller）:**
- Keep `Tracker.Identity(config, provider, model, key string) Identity`、`ReplaceProviders(map[string]string)`、`NextIdentityObservation() uint64`、`ObserveIdentityAt(id Identity, order uint64) *IdentityClaim`、`BeginObserved(claim *IdentityClaim) *Ticket`、`ForgetProviderAt(provider string, order uint64)`、`State(id Identity) Observation`、`ByProvider(config, provider string) []Observation`。普通 `BeginObserved` 仍表示已派发观察，不新增健康gate；容量不足返回nil且caller继续单发。
- Change `health.Result` to `{ Status int; ErrorCode, RetryAfter string; TTFTMS *int64; Failure upstream.Failure; Recovery upstream.RecoveryEvidence; BusinessSuccess, Cancelled, Local bool }`；`(*Ticket).Finish(r Result)` 签名保留，删除旧Success字段和按status调用Retryable的惩罚推导。Status只作事实，不代替Failure证据；中性终态无罚无清。同步全部构造点：`health_observation.go`、`health/tracker_test.go`、`app/failover_dispatch_test.go`、`app/failover_review_regression_test.go`；原测试显式提供对应Failure或BusinessSuccess＋Recovery，不保留status-only的隐式处罚后门。
- Add `type GateState uint8` 常量 `GateAllowed, GateCooling, GateBusy, GateStale, GateCapacity`；`type GateResult struct { State GateState; RetryAt *time.Time }`。
- Add `func (t *Tracker) Reserve(id Identity, order uint64) (*Ticket, GateResult)`：同一mutex内身份观察／两级gate／必要owner分配；未派发不增加requests。任一级有他人owner则busy（即使另一级cooling）且nil RetryAt，否则cooling返回两级各类最大有效until；stale／capacity不可当unknown放行。
- Add `func (ticket *Ticket) MarkDispatched() bool`：一次标记实际发送、计candidate统计；复核claim/config/credential generation，失效false。`func (ticket *Ticket) Progress()`：最多释放自己owner、不推进terminal序号。`func (ticket *Ticket) Release()`：幂等释放自己的占位；不计终态／不释放别人owner。Finish总会执行自身清理，即使反馈因fence被丢弃。
- Keep `Cooldown(status int, raw string, now time.Time) time.Duration` 的有界R解析；PenaltyR调用 `Cooldown(429, raw, now)`，不要求实际status=429；T30/C60/A300分别固定30/60/300秒。`health.Retryable(status int)` 在本任务删除：目前生产consumer仅 `canFallback` 和 `Ticket.Finish`，两者都迁移；tests也不再以它算expected。
- Change app `canFallback(failure upstream.Failure, gate *gateway.CommitGate, ctxErr error) bool`：只判分类资格＋commit＋context；完整读取、attempt<2、drain、authority、durable屏障仍由runFailover独立判定，不隐藏在健康predicate内。
- Change `candidateGuard(sel *session.RequestSelection, ticket **health.Ticket) func(configured.Route, string, uint64) error`，获得Reserve ticket交还外层；`coolingCandidate` 改 `{until *time.Time}`，nil为busy。GateCapacity映射503/`internal_error`固定“健康恢复资源暂不可用”；GateStale映射config_changed，不归类上游错误。
- Change `func (r *Router) RecordCoolingSkip(ctx context.Context, sel *RequestSelection, provider string, retryAt *time.Time) error`，nil直接传现有 `func (s *Store) RecordFailoverSkip(ctx context.Context, id, provider string, retryAtMS *int64) error`；不将零time写成负毫秒。唯一生产caller在runFailover，同步session测试。
- Keep 两个 `finishHealth(ticket *health.Ticket, result gateway.RelayResult, retryAfter string)`（包函数与Dispatcher方法）签名；映射Task3 Failure/Recovery/BusinessSuccess，transport/read/local/cancel/write失败中性，不把仅Status200当成功。
- Keep `retryHTTPResult(status int, start, finish time.Time, rawUsage []byte) gateway.RelayResult`，由caller追加观察库的Failure并保留真实status；当 `FailureObservation.LegacyContextOverflow` 为true时按Task3原context映射设置已有code/status。删除 `boundedErrorUsage`，唯一caller改ReadHTTPFailure。
- Add app `func relayErrorMessage(result gateway.RelayResult) string`：用于 `finishRequest`／`finishFailover` 中client body与返回Error；HTTP拒绝code才使用 `UpstreamErrorMessage(result.UpstreamStatus, result.Failure)`，read/transport等本地code继续固定safeMessage。新增容量路径使用既有 `internal_error`＋503组合选固定“健康恢复资源暂不可用”（其他internal_error保留原模板），不增加公开code/class/字段，不让前次UpstreamStatus覆盖这个本地说明。
- Keep `BeginAttempt(ctx context.Context, sel *RequestSelection, provider string, guards ...func(configured.Route, string, uint64) error) (*AttemptLease, string, error)`；guard取得ticket后外层立即安排Release，包括BeginAttempt后续持久化失败。所有准备／提前返回和attempt结束显式释放，defer仅兜底，不把owner留到整个逻辑请求结束。
- Core producer: `serveFailover(w http.ResponseWriter, r *http.Request)` 现有DTO产 `Version:2, MaxAttempts:2` 和精确108项；无新endpoint/字段。依赖Task1已验收GUI，不新增feature flag。

- [x] **Step 1 — 原路径矩阵与cap RED。** 新 `TestFailurePolicyHTTPMatrix` 用现有 `failoverDispatcher`/`failoverDispatch`，hardcode各行 enabled/default dispatch=2/1（未知400/422=1/1）；覆盖unknown401/402/403/404/408/429及500/501/529/599、完整坏JSON状态兜底、可信context在402/503为1/1。替换旧 `TestFailoverHTTPWhitelistAndSecondFailureNoThird` 的循环oracle。`TestFailoverCapabilityV2MatchesRuntime` 对真实handler断言108项及size，不由生产predicate生成expected。
- [x] **Step 2 — 证明基线失败。** 运行 `go test ./internal/app -run '^TestFailurePolicyHTTPMatrix$' -count=1` 和 `go test ./internal/control -run '^TestFailoverCapabilityV2MatchesRuntime$' -count=1`；预期402等只发1次、cap=1的行为断言失败。这是本功能原路径RED；保存证据，后续直到本任务整体完成才接受为GREEN。
- [x] **Step 3 — 建立原子修改范围。** 同一任务接入Task2/3值并更新cap producer为v2；不能先结束一个“矩阵已启用、cap未变”的任务。更新 `AGENTS.md`／README／API／GUI的当前行为说明：旧GUI拒v2、新GUI认v1/v2、已有enabled升级行为、缺失/disabled仍单次、不保证细粒度UI。本步未完成整体测试前不宣称v2实现完成。
- [x] **Step 4 — 时间／计数测试。** `TestHealthFailurePolicyTimeBoundaries` 在可控时钟下硬编码：第一次unknown402=unknown；第二次在59.999s/60s=until(t+60s)，60s+1ns只留新一次；401+402不凑阈值；两个不同ticket同刻能凑；重复Finish只一次；开始时间不影响窗口。`TestHealthPenaltyRenewalAndNeutral` 验证T30/R一次、C60/A300二次、until等号unknown、有标记同类一次续罚、不同class不借标记、短罚不覆盖长罚、各scope/class取max；cancel/local/transport/参数/content/context不清罚，不按errors总数凑阈值。
- [x] **Step 5 — RED→计数实现。** 先更新Result及测试构造让测试可编译，运行 `go test ./internal/health -run 'TestHealth(FailurePolicyTimeBoundaries|PenaltyRenewalAndNeutral)' -count=1` 观察旧tracker阈值／续罚／短覆盖断言失败，再实现 `policy.go` 与Finish。每class最多两个近期终态时刻、一个until、恢复标记、最近接受terminal seq；t使用接受Finish时的单调不回退时钟（注入时钟倒退钳到上次观察）；15分钟统计不清恢复标记、不凭时间标healthy。

  同步 `TestHealthBucketsBoundedAndClockStep` 的旧倒退预期：改为观察时间不回退、处罚不被提前到期，统计窗口与罚状态分别断言；不能保留旧“回拨就unknown”行为来绕过单调时钟要求。测试固定 `until == acceptedAt.Add(60*time.Second)`／`now == until ⇒ state == "unknown"`，不调用生产期限函数算expected。
- [x] **Step 6 — Retry-After固定oracle。** 扩展 `TestHealthRetryAfterClampAndInvalidDate`：缺失、多值在app抽取后空串、trim后129字节、非法、负数、整数溢出→30；trim后128字节的前导零整数1→1，首尾空白不计入128界限；0/过去date→1；1→1、300/301→300；未来不足1秒→1、1.001秒→2；非R不使用header。运行 `go test ./internal/health -count=1`，保留时间/统计字段的显式unknown语义。
- [x] **Step 7 — RF1/RF2/RF3身份与scope测试。** `TestHealthScopeClassFences`：同key不同provider、同provider不同model C60、不同actual key隔离；用直接有限测试Failure／Recovery值验证A300和credential R共享多个model但不生成额外模型统计行。Factory式test-local Standard模型quota两次失败不gate另一Core模型，Core成功不清Standard quota；只用既有candidate身份，不建第三层pool。候选成功不清credential quota、不推进其seq；不相关class不推进fence；较旧失败不能盖较新覆盖成功、旧成功不能清新失败、同ticketProgress不推进terminal序号。沿用tracker_test与app review regression覆盖旧credential read晚到、ProviderSpec变更、删除／撤销／轮换；删除再以完全相同ProviderSpec/key重加也必须拒绝删除前的claim/read order，旧claim/entry被淘汰后不可复活。
- [x] **Step 8 — RF3预算／占位行为 RED。** 新 `TestHealthSharedBudgetAndRecoveryOwners` 用小Capacity可控填满，再4096实值验证candidate＋credential总槽≤4096；每scope原子Reserve，跨model竞争credential owner只一个allowed，fresh unknown无标记不限单飞；未派发不计requests。满容量优先淘汰无owner最旧项，所有可用槽被owner持有时返回GateCapacity；旧Release不能释放新owner，Progress/Finish重复安全。新接口用可编译最小实现跑 `go test ./internal/health -run 'TestHealth(ScopeClassFences|SharedBudgetAndRecoveryOwners)' -count=1`，确认真实断言RED。
- [x] **Step 9 — 实现双层tracker。** 保持一把health mutex原子检查两级，保留HMAC域/输入次序；配置/凭据辅助索引按当前provider清理。candidate槽持统计，credential槽只持类别/owner/fence；计数、owner在共享槽内，不另建历史map。`BeginObserved`/Reserve共用身份有效性逻辑但只有显式Reserve gate；删除身份使旧generation失效，普通成功只清有资格覆盖的类。健康GET无I/O、不新建条目；有效处罚投影cooling，过期待证/busy投影unknown，retry_at只能有可证明时间。运行 `go test -race ./internal/health -count=1` 通过。

  本步必须同时固定三条实现细节：覆盖成功即使该class尚无失败也记录该class的terminal fence，防止旧failure首次写入；每个当前provider保留有界最新credential观察order/digest，不能因LRU清空而接纳晚到旧key；成功清计数/标记时不得删除其他ticket的owner。仍有未覆盖恢复标记时投影unknown而非healthy。相应用例写在Step7/8测试，不新增独立无界索引。
- [x] **Step 10 — 调度接线。** 在candidateGuard取得Reserve并返回ticket；BeginAttempt失败也Release；准备／隐私／barrier／authority复核后，RoundTrip紧前调用MarkDispatched，失效就本地结束。所有真实attempt最终Finish并立即Release，另defer兜底。把冻结provider对应classifier传两处RelayOptions，显式路径OnFirstSemantic=ticket.Progress；默认路径无占位，仅被动Finish。HTTPerror先完整ReadHTTPFailure，再计算fallback；每次再次检查gate/context/drain/authority和durable屏障，不仅在读body前缓存资格。
- [x] **Step 11 — 错误优先级接线。** 两条路径都用Task3固定message，保留本地safeMessage，容量失败固定资源说明仍code internal_error。全部cold/busy且零网络→503/failover_all_cooling；纯cold按各candidate有效max期限中的min，ceil并clamp1..300；任一busy候选的建议值1秒；persist busy skip的retry_at_ms=null。有实际HTTP失败后后续skip只保留最后真实status/class/message；第二次实际失败为终态；cancel/drain/config/durable失败使用本地安全出口，不伪装为上游错误。
- [x] **Step 12 — 主线GREEN。** `TestFailurePolicy402RecoveryFlow` 断言unknown402第一次可备用但不cool，第二次同类才C60、冷却首候选跳过、到期真实请求恢复、不改变全局选择/组规则；disabled即使健康cold也只发原目标一次。运行 `go test ./internal/app ./internal/health ./internal/session ./internal/control -count=1`，确认Step1矩阵/cap均通过且生产Retryable消费者为零。
- [x] **Step 13 — RF2/RF4并发／硬边界测试。** 在recovery_dispatch_test复用真实Relay、channel-controlled reader/transport与多session请求：首语义前同scope最多一probe；仅keepalive不能放行；首语义flush后第二真实请求可参与恢复，旧失败晚到不能覆新成功。取消、总deadline、read/write/flush失败、Prepare/privacy失败、StartAttempt与FinishAttempt的SQLite触发器故障、FinalizeFailover失败、drain/config在读取后到达，都清自己owner且不多发。用CommitGate.TryCommit和零字节writer/仅header路径证明已commit不重发；HTTP200 envelope/stream错误只记可信class，不增加attempt、不补正文/DONE。
- [x] **Step 14 — RF3/RF4终态／资源测试。** `TestRecoveryCapacityFailsClosedOnlyForExplicitPolicy`：填满活跃owner时enabled零派发503/internal_error及固定message，disabled仍RoundTrip一次且观测unknown。`TestFailurePolicyLastRealFailureWinsSkips`、`TestRecoveryBusySkipAndRetryAfter` 固定断言status/code/skip nullable/0..2次数；追加65535/65536/65537及tail error到现有 `TestFailoverRequiresCompleteBoundedErrorResponse`，读失败不增加新惩罚。确认每次实际provider凭据／上游model／原请求privacy处理正确，frozen集合外即便支持模型也不派发。
- [x] **Step 15 — 原子验收。** 在 `internal/session/failover_test.go` 的现有可控 `h.now` harness 补 `TestFailurePolicyContinuationTTLBoundary`：默认300秒、恰好TTL续接、TTL+1ms跟随、TTL=0跟随、换模型过滤和旧head CAS保持；不在真Core墙钟测试里伪造精确等号。运行 `go test -race ./internal/health ./internal/gateway ./internal/session ./internal/app ./internal/control -count=1 -timeout=30m` 与GUI `bun run check`。复验现有session pending metadata-only retry、privacy failover timing/usage/response-model、旧key晚回测试。所有Step1–14断言通过、能力/行为/文档一致才可接受Task4；否则保持in-progress，不把部分PASS当v2可交付。

### Task 5: 真 Core 离线验收、升级说明与成对交付

**Files:**
- Modify/Test: `tests/integration/failover_test.go`。
- Create: `tests/integration/failure_policy_test.go`。
- Read/regression: `tests/compatibility`、`internal/control/control_test.go`、`scripts/verify/main.go`；不重写现有验证入口或冻结TUI来“过测”。
- Modify: `README.md`、`api/README.md`、`apps/gui/README.md`、`docs/release-notes.md`（未发布行为与兼容限制）。
- Create: `docs/evidence/2026-11-04-upstream-failure-policy.md`（仅本次执行实际证据）。
- Carry together: 本计划及其已批准spec；执行中只按实际进度更新checkbox/审批状态，不擅改批准语义。

**Interfaces:**
- Consume existing `newConfiguredCoreFixture(t testing.TB, toml string) *configuredCoreFixture`、`startConfiguredCore(t testing.TB, f *configuredCoreFixture) (string, func())`（两者在 `tests/integration/configured_endpoints_test.go`）、`failoverPut(t *testing.T, f *configuredCoreFixture, doc credentials.RouterDocument)`（现有failover_test）、`c2HTTP(f *configuredCoreFixture, method, path string, body []byte) (int, []byte, error)`（`tests/integration/c2_api_test.go`）与现有spy/history控制harness；不能另建模拟Core替代。
- Produce 无新运行时接口；验收现有 `/api/v3/failover/capabilities`／health/history/config 和 `/v1/chat/completions`，同一测试Core的cap与行为成对记录。所有store rows仍只有现有字段，restart只恢复元数据、不重放网络。

- [x] **Step 1 — 真handler行为回归。** 新 `TestFailurePolicyCapabilitiesAnd402EndToEnd` 用现有隔离Core fixture，先读取真实cap精确108项，再显式配置enabled，402→备用成功、第二次同类才cool（计时单元在Task4），disabled/缺失各只一次；核对selected/admitted/effective/history attempt数、upstream_status=402、用量unknown不变零、错误正文哨兵不在client/log/DTO/DB。保留旧GUI拒v2的源码级证明与newGUI v1/v2测试结果，不称native兼容验收。
- [x] **Step 2 — 持久化与重启回归。** 扩展现有 `TestFailoverEndToEndTTLHistoryUsageAndRestart`／TargetGroup版本和 `TestFailoverEndToEndRestartInterruptedNoReplay`；新测试覆盖不在冻结集合的provider不加入、同public-model、不同provider/max2、续接绑定、旧请求完成不能改newest head、重启health/owners清空且网络计数不增加。TTL精确等号／超过边界以Task4的session可控时钟测试为证，不等待真实300秒或修改fixture的35秒总寿命来凑证明。首attempt失败后skip仍以实际失败终态；pending finalization仅metadata重试，不捕获key/body。
- [x] **Step 3 — RED/缺口处理与局部GREEN。** 新端到端测试先跑 `go test ./tests/integration -run 'Test(FailurePolicy|Failover)' -count=1`。若它揭示Task4遗漏，记录具体行为RED，发fresh implementer修正所属代码并重跑对应Task4检查；若一开始通过，标明新增回归首次GREEN，不伪造RED。随后运行 `go test ./tests/integration ./tests/compatibility -count=1` 通过。
- [x] **Step 4 — 独立完整验证（EXECUTION_CLOSED_BY_USER_APPROVED_EXCEPTION / UNRESOLVED_FAST_RISK；非全PASS）。** tester根目录依次运行 `go run ./scripts/verify fast`、`go run ./scripts/verify integration`、`go run ./scripts/verify race`；当前race入口自身含snapshot独立检查、`-p=1 -timeout=30m` internal和integration，不用旧日志判断其覆盖。GUI目录 `bun run check`、`bun run build`；native目录 `cargo test -- --test-threads=1`、`cargo clippy -- -D warnings`、`cargo fmt --check`。仅有本任务Rust测试改动仍需验证native编译；记录既有fmt/ignored/warning为明确限制，不改无关文件洗白。根 `bun x tsc --noEmit` 核验冻结TUI/脚本类型；若修改平台私有文件逻辑才额外 `go run ./scripts/verify platform`，本计划不需打包/native启动。
  - 历史结果（2026-11-05，未提交 `729a4fe` 源码，saved runner；保留，非当前落地结果；完整记录见 `docs/evidence/2026-11-04-upstream-failure-policy.md` §4）：`integration` PASS（exit 0）；**`fast` FAIL（exit 1，首跑与诊断重跑均保留）**、**`race` FAIL（exit 1）**，失败在零改动的 `internal/supervisor` 时序/生命周期测试（`TestManualRestartCheckErrorAbortsContinuation`、`TestActualCoreParentLossStreamAndRootOwnership`、`TestManualRestartFreezesProofAtEveryEffectBoundary`、`TestIncrement3Fix1ActivationOwnersShareRemainingPrivateBudget` 等），无 `DATA RACE` 报告但入口为红，因此**不得记为通过**。因入口在首个失败步骤中止，`bun-tui` 与 `go-race-integration` 两步为 NOT_RUN，后来按原命令单独补跑：Bun TUI 284 pass / 0 fail、`go test -race ./tests/integration` PASS（238.514 s）——仅为分步补充证据，不改变两个入口的 FAIL。GUI `bun run check`（1655 tests）/ `bun run build` / 根 `bun x tsc --noEmit` PASS（保留既有 >500 kB chunk 警告）；native 396 passed / 1 ignored、`cargo clippy -- -D warnings` PASS、被改 Rust 文件 rustfmt 干净，whole-crate `cargo fmt --check` 仍只在两个未触碰的 `lifecycle_probe` 文件失败。
  - 历史归因边界（`729a4fe`）：零改动的 supervisor harness、focused 测试 PASS、full entry 在重载主机 FAIL；怀疑主机负载/进程表争用，但**没有安静主机 full PASS 对照**，因此既未归因于本功能、也未被证明为非功能回归。旧阻塞判断保留。
  - 当前落地复验（2026-11-05，提交 `74c804f9569b03d788c7a5f4fd42aab4917ea8d0`，base `7e22411d99e473649f8ad6a29b08ec23f7eac0a6`；逐命令 exit/耗时/负载见证据 §4.3）：`fast` 在同一提交**混合**——先 exit 0（含 supervisor 376.086s、bun-tui 284/0），后 exit 1（仅 `internal/supervisor` `TestActualCoreParentLossStreamAndRootOwnership/parent_abnormal`，`executable_match=false`）；不挑绿、不丢弃红。`integration` exit 0；`race` exit 0（全部 internal 含 supervisor、race integration，零 `DATA RACE`，替换当前 race 状态；历史 729 race FAIL 保留）；`bun-tui` 284/0、非 supervisor 27 包 `ok`；纯 main 与分支单独 supervisor 均 exit 0（load 24.67/51.41），因此是**未决**而非已证共享基线；GUI `check` 1655 tests、`build`、root `tsc` 均 exit 0（保留 chunk 警告）；native 396 passed / 1 ignored、clippy exit 0、whole-crate `fmt` 仅在两个未触碰的 `lifecycle_probe` 基线文件 exit 1；真实 vendor/原生 App/安装均 NOT_RUN。两次低负载 fast 重试窗口（1774s、1800s）均超时，未启动 Go 测试，授权额外尝试未消费；用户取消继续等待。
  - 关闭依据（2026-11-06）：用户明示接受上述未决 `fast` 风险，批准以该状态准备 PR；这是对历史 Step 4.6 停止条件的**落地例外**，不是 full `fast` PASS、不是共享 supervisor 基线证明、不豁免 GitHub CI、不授权 merge/发布/安装。当前 PR 尚未创建，CI 未运行；Step 4 checkbox 仅表示执行按该例外关闭。除四份获准文档外，其余 43 个携带文件与 22 项哈希未因文档收尾改变。**不为未触碰的 supervisor 测试改产品代码。**
- [x] **Step 5 — 更新真实证据。** 记录源码身份、命令、退出码、具名用例、失败/skip/NOT_RUN及修复后复验；测试失败不得靠重跑挑绿覆盖历史。文档明示“source-only、unreleased、未安装、未实测vendor”；生产无可靠vendor全局规则，A300/credential R仅框架fixture证明。升级说明写清已有enabled应用v2、新旧GUI不透明兼容、无需新策略schema、disabled不自动开；不能引用历史安装/原生/付费PASS冒充本轮。
- [ ] **Step 6 — 最终review与交付（code review完成；delivery prep完成；PR/CI待处理，未合并）。** independent reviewer检查spec逐节覆盖、Go–OpenAPI–Rust–GUI一致、无publicclass/raw body/新DB字段、无重放、新旧接口caller全部迁移、共享预算与fence；material findings由fresh implementer修复后tester复验。运行 `git diff --check` 并核对新增文件和本计划/spec链接；两文档成对携带。只在用户额外授权后才可安排可选commit（常规标题如 `feat(router): classify upstream failures and gate recovery`）；本计划不含默认提交/推送/安装动作。
  - 实际结果：首轮whole-change review提出三项Important（owner持有凭据轮换复活旧健康、首429 `Retry-After` 泄入后续终态/local exit、真Core max2测试缺第三个授权候选），同一consolidated fix wave修复后scoped re-review判为三项ADDRESSED、Task 5 spec compliance PASS、Task 5 quality PASS、whole-change code readiness PASS。`git diff --check` 为空。
  - 该checkbox保持未勾：**code review完成不等于交付完成**。独立 code review/修复复审 PASS；四份文档已按用户批准的落地例外更新到 `READY_FOR_PR_WITH_ACCEPTED_FAST_RISK`，但独立文档review、docs commit、push、PR 创建和 GitHub CI 在本文件写入时仍待处理，因此只声明 source review 与 delivery prep 完成，**PR pending**；不得声明 CI 或 merge 完成，也未发布/安装。旧 `729a4fe` 的 `VALIDATION_BLOCKED` 历史保留，当前未决 `fast` 风险见 Step 4 与证据 §4.3/§8。修复/复审证据见 `.superpowers/sdd/2026-11-04-upstream-failure-policy/final-fix-report.md`、`final-review-report.md`。

## 覆盖与自检索引

| Spec段落／验收组 | 任务与具体证据 |
| --- | --- |
| §1–2 取舍、现状、循环oracle | 全局约束、Task2规则准入、Task4 Steps1–2固定expected；不把历史证据当当前PASS |
| §3–4 分类顺序、完整矩阵、vendor/scope门槛 | Task2 Steps1–6；Task4 Steps1、4、7、12；400/422可信语义框架fixture与生产空全局规则明确分开 |
| §5 冻结/两次/读取/commit/barriers | Task2 EOF测试；Task3事件/缓存验证；Task4 Steps10、13–15；Task5 Steps1–3 |
| §6 时间窗、续罚、Retry-After、中性 | Task4 Steps4–6，接受时刻、闭区间、同刻ticket、不同类、重复Finish均有固定断言 |
| §7 两级身份/恢复覆盖 | Task2 Step6、Task4 Steps7–9；quota不被另一模型或普通成功万能清零 |
| §8 业务成功/首语义/真实请求恢复 | Task3 Steps4–7、Task4 Steps8–10、13；无语义keepalive受现有总deadline约束 |
| §9 顺序/config/credential/容量/重启 | Task4 Steps7–9、14–15、Task5 Step2；stale反馈仍清自身owner，4096共享 |
| §10 最后真实错误/allcold/安全message/公开边界 | Task3 Steps1–3、Task4 Steps11、14、Task5 Step1；映射、usage、response-model、privacy保留 |
| §11 capabilities/旧GUI/4KiB | Task1全体、Task4原子门槛、Task5 Steps1、5；108精确集合不是无条件重试 |
| §12 不迁移Magpie/来源边界 | 全局非目标、Task2准入、Task5文档；不复制参考源码或改既有隐私来源SHA |
| §13 全部验收与NOT_RUN边界 | 五项Review Focus已有所属测试；Tasks2–5所有验证步骤；执行前置工具链和隔离门槛 |

自检口径：每个新接口在本计划只有一套签名；Tasks3/4显式列出其生产consumer，其他变化通过原有接口实现。代码块不写产品函数体；矩阵、时刻、scope、成功/失败信号和命令决定验收，不以“补测试”占位。Task4较大是能力与运行策略一致性的必要原子验收单元，不授权越过其检查分批发布。

## 审批与执行交接

- 规划阶段记录：**设计及§11已批准（2026-11-04）；实施计划已获用户批准（2026-11-05）；IMPLEMENTING**。规划阶段只进行了源码/契约阅读和两份规划文档的链接、路径、范围、空白及diff检查；当时生产测试／构建／race／native／vendor验收均 **NOT_RUN**。Task 1 的实施与验证证据见 `.superpowers/sdd/2026-11-04-upstream-failure-policy/task-1-report.md`；独立 review/tester 仍待执行。
- 无待补的真实vendor全局规则决策：初始为空是本计划明确落地选择，不为展示A300虚构证据。规划时未定位 Go 工具链；执行前置已由 controller 核对 Go/Bun/Cargo，详见 `.superpowers/sdd/2026-11-04-upstream-failure-policy/progress.md`。
- 本计划已获用户批准（2026-11-05），采用 **fresh implementer逐task＋独立reviewer/tester**，因为scope/class顺序、owner生命周期与capabilities启用必须跨边界一致；最后再做全分支review。独立验收前不声称任务已完成或验证通过。
- 执行状态（2026-11-06，仅进度元数据）：Tasks 1–5 的源码与测试已完成，最终whole-change code review PASS（三项Important已修复并复审）。历史 `729a4fe` 的 `VALIDATION_BLOCKED` 保留；当前落地提交 `74c804f9569b03d788c7a5f4fd42aab4917ea8d0` 上 `race`/`integration` 与 GUI/native 通过，但 `fast` 为 exit 0 → exit 1 的混合结果，两次低负载重试窗口均超时未执行。用户于2026-11-06明示接受该未决风险以准备PR；Step 4 按该落地例外关闭（非全PASS），Step 6 的 code review/delivery prep 完成但 PR/CI/合并待处理，因此当前状态为 `READY_FOR_PR_WITH_ACCEPTED_FAST_RISK`，未发布/未安装。真实命令、退出码、保留日志与剩余阻塞见 `docs/evidence/2026-11-04-upstream-failure-policy.md`。上文的审批语义与技术要求不变。
