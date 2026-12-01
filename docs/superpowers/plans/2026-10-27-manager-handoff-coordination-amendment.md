# Manager Handoff Coordination Amendment Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Status:** APPROVED — 用户于 2026-10-27 明确批准实施计划；书面 B₀ 契约同日获批，不再询问架构/force 批准。
**Execution:** 已获批准并进入执行；按任务顺序逐项实现、focused 验证并提交 task commit，不做未经批准的设计扩张。
**Goal:** 消除 custom 注册的两段空锁窗口，并让精确 manager handoff 在多 GUI、崩溃和迟到启动下可安全对账。
**Architecture:** manager worker 独占 staging；handoff 由旧方清理后释放锁，新方独立取锁、claim、建立 endpoint、complete。Go 拥有 journal/恢复选择，Rust 仅提交、验证、消费结果；无第二状态机。
**Tech Stack:** macOS 26+ ARM64，Go 1.25.0，Rust 1.91 最低版本/现 Cargo.lock，GUI Bun 1.4.2/现 bun.lock，既有 Unix/flock/私有文件工具。
**Spec:** [已批准窄契约](../specs/2026-10-27-manager-handoff-coordination-amendment.md) 全文已包含完整 B₀；没有必读的本地裁定或会话文件。
**Parent:** [原 13-task plan](2026-10-27-independent-core-lifecycle.md) / [父规格](../specs/2026-10-26-independent-core-lifecycle-design.md)；基线 HEAD `2d522a8e50e22547581df2ae3d978e9050bce474`。
**Portability:** 本计划及下方原 Task 9 remediation 表是可随仓库交付的完整执行门槛；私有 review/ruling 仅历史来源，不是规范输入。spec 本轮仅编辑来源说明，批准条款不变。

## Global Constraints
- 只在 `model-router-lifecycle` 工作；本增量插入原 Task 9，原 Tasks 1–8 已完成，不重派；不重写父计划/规格或 progress ledger。
- 顺序：新 Tasks 1–7 → 原 Task 9 fix-round-3 focused remediation → 新 Task 8/一次冻结聚合 → 原 Task 9 最终 gate → 原 Tasks 10–13。
- IPC v1/3 秒 ACK/64 KiB；32 recent receipts、256 KiB journal；30 秒 staging **取消**预算、worker 返回才释放；复用 10 秒 handoff 等待，无 TTL 授权。
- 禁止继承/传递 manager 锁 FD、第二协调锁、生产 helper、同 PID exec、协调引入的 Core signal/start、launchd、下载、root、新依赖及业务数据迁移。
- 保留原 Unknown/pending/recovery fence、idle/force/路径 guard；v1 pending handoff 不追认/清除/迁移；claimed 失锁仅专用失败，不重放。
- 测试只用独占 HOME/runtime/config/state、合成凭据/fake upstream；真实进程清理仅限测试自身，测试 cleanup 不能变成产品控制能力。
- CLI/Core/manifest/IPC 各版本域独立；不改冻结 TUI v2、旧 wire fixtures 或旧 status/receipt 字段。根 TUI 的 Bun 1.3.14 锁不随 GUI 1.4.2 升级。
- 命令默认 cwd=本 checkout；标注 GUI 的命令 cwd=`apps/gui`。执行前验证已安装锁定工具/依赖，缺项停止并记 NOT_RUN，不自动下载。
- 每任务 fresh implementer、focused RED/GREEN、独立 spec+quality review；material finding 修完重验后才下一任务。普通修复不因文件多升级 General。
- task commit 按已批准计划执行：先审 status/diff/log，只 stage 本任务 Files 的实际 diff，不夹带无关改动。全量重 suite 仅最终冻结聚合一次，变更后按影响重验。

## Review Focus
1. RF1：snapshot 在读取/ACK 间替换或删除，必须只用捕获字节且去重不重读；Task 3 `TestCustomRegistrationSnapshotSwapBeforeACK`。
2. RF2：claim/complete 的 fsync 失败或 fence 留存，不得开放 endpoint 变更或误清意图；Tasks 2/4 `TestCoordJournalFence`、`TestManagerHandoffV2CompleteFence`。
3. RF3：缓存旧 build、相同 build 的迟到绑定/收据淘汰，不得伪成功或退化普通 run；Tasks 5/7/8 的 selection、late-binding 具名用例。
4. RF4：manager/test lock 泄漏、辅助锁后释放、锁路径被替换，不得出现双 writer 或假启动成功；Task 4 `TestManagerLockNoInherit`、`TestManagerCleanupOrder`、`TestManagerLockPathSwap`。
5. RF5：新增 manager token 污染 Core 维护能力/正式身份，或 metadata 自报实现不存在的能力；Task 6 `TestRuntimeCapabilityRoles`、`TestCoreRejectsFalseRuntimeCapabilities`。

## File / interface ownership map
| owner | 增量文件职责 |
| --- | --- |
| Task 1 lifecycle + Rust mirror | 新严格请求/结果、binding、digest fixtures；不改变旧 DTO |
| Task 2 supervisor durable | v2 schema、迁移、协调 reducer/result 投影、有界保留；唯一 durable owner |
| Tasks 3–4 supervisor runtime/app | snapshot worker/query handler；Run 锁/claim/endpoint/cleanup gate；Task 4 独占 run 三绑定参数解析及 Options 接线 |
| Task 5 app/supervisor bootstrap | Go recovery selection + bootstrap CLI；跨任务 CLI DTO owner=supervisor，不是 lifecycle IPC |
| Task 6 lifecycle/app/coreruntime | 分域能力声明、manifest/Core 身份精确比较；正式资源生成接回原 Task 13 |
| Task 7 native | 消费 Task 1/5 DTO；统一恢复入口、注册/配置绑定，不读 journal |
| Task 8 tests/evidence | 独立进程矩阵、一次冻结聚合、原 Task 9 gate；无新生产协议 |

### Dependency / checkpoint rules
- Tasks 1→2 固定跨任务 wire/durable 类型；后续任务不得自行改名或再造近似 DTO。
- Task 3 只依赖 wire/store；Task 4 同时交付实际锁、startup gate、run 绑定参数/真实子进程证明，不依赖 Task 5；Task 5 只接 Go selection/bootstrap CLI。
- Task 6 在 handler 已实现后收口真实能力声明；Task 7 消费这些接口，不以缓存或本地 journal 逻辑替代。
- Task 8 前先完成原 Task 9 剩余 focused fixes；该任务只聚合真实进程证据，不再塞入未审定架构。
- 每次 focused 命令需报告实际运行的具名用例；零测试匹配不是 GREEN，工具缺失不是行为 RED。
- 所有历史 PASS 仅属历史源码；每任务 receipt 记录本次 source identity、命令、退出值、review 结论与未跑项。

## Task 1: 固定新协调 wire、digest 与 Rust 镜像
**Files:**
- Create Go：`internal/lifecycle/{coordination,coordination_codec,coordination_test}.go`。
- Create Rust：`apps/gui/src-tauri/src/manager/{coordination,coordination_tests}.rs`。
- Create fixtures：`testdata/core-lifecycle/wire/coordination/{requests,results,invalid,digests}.json`。
- Modify：`internal/lifecycle/{types,codec}.go`、`apps/gui/src-tauri/src/manager/mod.rs`；复用原 Go `types_test.go` / Rust `manager/tests.rs` 的旧 fixture loader，不改旧 JSON。

**Interfaces:** lifecycle 拥有 `RegisterCustomPayload`、`HandoffManagerV2Payload`、`OperationResultPayload`、`CoordinationResult`、`OperationResult`、`RegisteredCandidateResult`，字段逐项等于 spec §§4–5。
`CoordinationBinding` 为严格 union，具体 `CustomOperationBinding` / `HandoffOperationBinding` 分别使用 kind=custom/handoff；Rust 同名 struct/enum 镜像，`completed_revision` 保持可空 Revision。
Rust `FormatSet` 在 coordination.rs 镜像现有 Go lifecycle.FormatSet 的五个字段，不另造不完整 formats map；Go 不新建第二个 FormatSet。
Produces `CanonicalRequestDigest(req Request) (string,error)`、`(CoordinationResult).Validate() error` 与严格 JSON marshal/unmarshal；沿原 Go typed DTO 字段顺序，不改既有请求摘要算法。
Rust produces `Request::register_custom(id:OperationId,rev:Revision,payload:RegisterCustomPayload)->Result<Self,Code>`、`Request::handoff_manager_v2(id:OperationId,rev:Revision,payload:HandoffManagerV2Payload)->Result<Self,Code>`、`Request::operation_result(id:OperationId,operation_id:OperationId)->Self`、`Request::coordination_digest(&self)->Result<String,Code>`。

- [ ] **1. 写失败测试。** `TestCoordWire{Strict,ResultInvariant,Digest,Legacy}` 与 Rust `manager_coord_wire_*` 共读新四组 fixtures；验证同 ID/不同 digest、2^53+1 revision、query 不带 expected、nullable 必填、claimed 仅新结果可用、未知 capability token 旧 hello 可读。
  ```rust
  assert_eq!(result.record.as_ref().unwrap().completed_revision.as_ref().unwrap().as_str(), "9007199254740995");
  assert!(decode_reply(&old_receipt_with_completed_revision).is_err());
  ```
- [ ] **2. RED。** `go test ./internal/lifecycle -run TestCoordWire -count=1`；`cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml manager_coord_wire -- --test-threads=1`；预期缺新类型/严格形状失败，非工具链失败。
- [ ] **3. 实现。** 新方法/新 result kind 显式分支；新增三 capability 常量；保持旧 hello/status/accepted/error/receipt 编码与字段集。query 只读不得走变更 expected_revision/去重路径；32-hex ID、64-hex 摘要与 request/snapshot_ref 相等必须验证。
- [ ] **4. GREEN。** 重跑两条 RED 命令；再 `go test ./internal/lifecycle -run TestLifecycleWire -count=1`，新旧 fixtures 全通过，无放宽 unknown/duplicate/null 规则。
- [ ] **5. Review。** 新 DTO 每字段/非法组合、Go/Rust digest 字节一致；证明未把 CoordinationResult 加进旧 ManagerStatus。
- [ ] **6. 计划中 task commit。** 仅上述 Files 的实际改动：`git commit -m "feat: define manager coordination wire contracts"`。

## Task 2: journal v2、一次性 claim 与原子结果
**Files:**
- Create：`internal/supervisor/{coordination_state,coordination_state_test,coordination_journal_test}.go`。
- Modify：`internal/supervisor/{journal,state}.go` 及对应 `journal_test.go/state_test.go` 的兼容场景。

**Interfaces:** Consumes Task 1 DTO，沿用 `Reduce(Journal,Event)(Journal,[]Effect,error)`、`JournalStore.Load/Save`；produces `CanMigrateV2(j Journal) bool`、`(*JournalStore).MigrateV2(expected lifecycle.Revision)(Journal,error)`、`CoordinationResultFor(j Journal,id lifecycle.OperationID)(lifecycle.OperationResult,error)`。
`ExecutionIntent.Coordination *CoordinationIntent` 仅新种类可用：`Binding lifecycle.CoordinationBinding`、`ExpectedRevision/AcceptedRevision lifecycle.Revision`、`Phase string`、`ClaimID *lifecycle.OperationID`、`ClaimRevision *lifecycle.Revision`；两 claim 字段仅 claimed 非空。
`Journal.CoordinationResults map[lifecycle.OperationID]lifecycle.CoordinationResult` 只保留终态，活动结果由 Execution 投影；v1 写入不输出这两个 v2 扩展字段。
新增四个 Event：`AcceptCoordinationEvent{ExpectedRevision,Receipt,Method,Binding}`；`ClaimHandoffEvent{ExpectedRevision,OperationID,RequestDigest,Binding,ClaimID}`；`FinishCoordinationEvent{ExpectedRevision,OperationID,RequestDigest,Binding,ClaimID,State,ResultCode,Candidate}`；`AbandonCoordinationEvent{ExpectedRevision,OperationID,RequestDigest,Binding}`。
上述 revision/ID/receipt/binding/candidate 分别用 lifecycle.Revision/OperationID/CommandReceipt/CoordinationBinding/*RegisteredCandidateResult；ClaimID 在 Finish 为 *OperationID，其他为 OperationID，Method/State/ResultCode/RequestDigest 为 string。
Produces `supervisor.HandoffBinding{OperationID,RequestDigest,AcceptedRevision,SuccessorBuild,ManifestSHA256}`（类型依次 OperationID/string/Revision/Build/string；JSON 等于 spec §10）；供 Tasks 4–5/7，不与 IPC HandoffOperationBinding 混用。

- [ ] **1. 写失败测试。** `TestCoordJournal{V2,Migration,Fence,Capacity}`、`TestCoordReducer{AtomicResult,ClaimOnce,Abandon,Retention}`：v1 pending/Unknown 不迁移，空闲 R→R+1；accepted fresh-lock 不能 abandon；新实例加载 claimed 只 failed，live claimant 可 completed；同 ID 不重做；第 33 条原子淘汰对应结果；旧 reader 拒 v2。
  ```go
  if result.CompletedRevision == nil || *result.CompletedRevision != next.Revision || next.Execution != nil { t.Fatal("split completion") }
  ```
- [ ] **2. RED。** `go test ./internal/supervisor -run 'TestCoord(Journal|Reducer)' -count=1`；预期缺 v2/事件或原子不变量失败。
- [ ] **3. 实现。** 支持严格 v1/v2 decode；普通 Save 不许版本跳变，仅 MigrateV2 专用 CAS 迁移且不清记录制造 quiescence。四事件不得产生 Core Effect；claimed→completed 要匹配 live caller claim，abandon 仅注册 accepted/新 handoff claimed；旧 AbortExecution/force/idle 不改。
  终态一次写 result+receipt+completed_revision+清预约+淘汰；保留 32 receipts/256 KiB，fence/.recovery 不修复。result query 从一个 journal snapshot 返回，不重新读全局 candidate。
- [ ] **4. GREEN。** `go test ./internal/supervisor -run 'TestCoord(Journal|Reducer)|TestJournal|TestReducer|TestRecoveryNeverReplaysForce' -count=1`；再只对新 reducer/journal 用例加 `-race`。
- [ ] **5. Review。** v1 保持原格式写入、v2 拒降级；未迁移不宣告能力；序列化、clone/Validate、lookupRetained、overflow、活动 ID pinning 和所有 receipt 淘汰入口一起检查。
- [ ] **6. 计划中 task commit。** `git commit -m "feat: persist bounded manager coordination state"`。

## Task 3: manager-owned custom 注册与结果查询
**Files:**
- Create：`internal/supervisor/{custom_registration,custom_registration_test,operation_result_test}.go`。
- Modify：`internal/supervisor/server.go`、`internal/app/{supervise,supervise_darwin_test}.go`。
- Reuse：`internal/coreruntime/stage.go` 的唯一发布实现，禁止另写 copy/publish 算法。

**Interfaces:** Consumes Tasks 1–2 与 `coreruntime.StageCustom(ctx context.Context,source string,paths platform.RuntimePaths)(coreruntime.Candidate,error)`。
Produces `captureCustomSnapshot(paths platform.RuntimePaths,id lifecycle.OperationID,p lifecycle.RegisterCustomPayload)(string,func(),error)`、`(*Server).handleRegisterCustom(req lifecycle.Request) lifecycle.Reply`、`(*Server).runRegisterCustom(id lifecycle.OperationID,digest,snapshotPath string,cleanup func())`、`(*Server).handleOperationResult(req lifecycle.Request) lifecycle.Reply`。
`(*Server).advertisedCapabilities() []string` 拦截 v1 的三项新 token；handler 同时检查该集合中的方法能力及 result 能力。新增测试注入仅显式 Options/包内依赖，不提供生产环境变量旁路。

- [ ] **1. 写失败测试。** `TestCustomRegistration{SnapshotSwapBeforeACK,DeleteAfterACK,DedupWithoutSnapshot,ConcurrentSameID,ConcurrentGUI,CancelWaitsForWorker,PublishCrash,NoTargetChange}`、`TestOperationResult{OneView,Retained,Missing}`、`TestSuperviseRegisterCustomUnsupported`。
  ```go
  if acknowledged && capturedBytes != originalBytes { t.Fatal("ACK depends on mutable GUI input") }
  if writerBlocked && journal.Execution == nil { t.Fatal("cancel released active writer") }
  ```
- [ ] **2. RED。** `go test ./internal/supervisor -run 'Test(CustomRegistration|OperationResult)' -count=1`；`go test ./internal/app -run TestSuperviseRegisterCustom -count=1`。
- [ ] **3. 实现。** 固定 custom-snapshots/<ID>.json，私有目录/FD/no-follow/64 KiB 校验；ACK 前保存已捕获字节到 manager 独占私有副本。捕获后在 writeMu 内重检 dedup/原 revision/预约，再 accepted；捕获失败也须处理期间刚被另一 handler 接受的同 ID。仅新接受启动 worker，30 秒仅取消，返回/重验后单次终结。
  不改 launch target/共享设置/全局 Candidate；不执行 custom binary。旧 register-custom CLI 返回 ExitUnavailable、空 stdout 和固定 unsupported 诊断，不泄露路径；无 manager 也不 fallback。
  新 query 不写 revision/receipt；接受前输入/能力/revision 错误按 spec §4，接受后所有错误保留原 ID，结果缺失不是可重试证明。
- [ ] **4. GREEN。** 重跑两条 RED 命令；`go test -race ./internal/supervisor -run 'Test(CustomRegistration|OperationResult)' -count=1`；校验记录与 result 单次提交，源文件不执行、target 不变。
- [ ] **5. Review。** RF1；Go/CLI 仅 worker 能调用生产 StageCustom；私有快照清理仅清自己文件，取消后的 writer 无遗留写入，3 秒传输超时不推断未接受。
- [ ] **6. 计划中 task commit。** `git commit -m "feat: register custom runtimes inside the manager"`。

## Task 4: 独立管理锁、claim/endpoint gate 与退场顺序
**Files:**
- Create：`internal/supervisor/{handoff,handoff_unix,handoff_windows,handoff_test,startup_guard,startup_guard_test}.go`、`internal/platform/manager_lock_test.go`（锁进程测试限定 darwin）。
- Create：`internal/app/supervise_handoff_darwin_test.go`（真实 CLI 子进程）；Modify：`internal/app/supervise_test.go`（严格参数矩阵）。
- Modify：`internal/supervisor/{server,server_unix,server_windows,server_test}.go`、`internal/platform/runtime_{unix,windows}.go`、`internal/app/supervise.go` 的 run parser/Options 接线。
- handoff.go 拥有平台无关 admission/type；spawn 实现在 handoff_unix.go，handoff_windows.go 保持 unsupported，不把 Unix 字段放进通用编译文件。

**Interfaces:** Consumes Task 2 HandoffBinding/四事件；保持 `supervisor.Run(ctx context.Context,opts Options) error` 与 `platform.AcquireManagerLock(paths RuntimePaths)(func()error,error)`。
Produces `platform.AcquireManagerLockUntil(ctx context.Context,paths RuntimePaths,wait time.Duration)(func()error,error)`（Windows 明确 unsupported）、`VerifyManagerCandidate(paths platform.RuntimePaths,path string)(coreruntime.Candidate,coreruntime.Manifest,string,error)`，末值为实际 manifest SHA256。
Options 增加 `ManagerPath string`、`ManifestSHA256 string`、`HandoffBinding *HandoffBinding`；本任务接齐全部字段。
`cliEnv.runSuperviseRun(args []string) int` 解析全有/全无的 `--handoff-operation-id`、`--handoff-request-digest`、`--handoff-accepted-revision`，严格验证 ID/hash/Revision；拒绝部分、显式空值、重复、未知或尾随参数，零效果退出。
run 由 VerifyManagerCandidate 验证实际自身副本，补入其完整 build/manifest SHA256 构成 Options.HandoffBinding；不允许 CLI 自报 build/hash，也不跳过持锁后的最终重验。
Produces `(*Server).handleHandoffV2(req lifecycle.Request) lifecycle.Reply`，从已验证副本冻结完整 binding，接入 Handle；旧方法在 v2 明确 unsupported。
`NewServer(opts Options)(*Server,error)` 改为被动构造；`(*Server).prepareStartup(binding *HandoffBinding)(startupDecision,error)`、`(*Server).completeHandoff(claimID lifecycle.OperationID) error`、`(*Server).startBackground()` 仅由实际持锁 Run 依序调用。
startupDecision 私有字段 `Mode string`（ordinary/claimed/exit）、`ClaimID *lifecycle.OperationID`；`(*Server).spawnSuccessor(binding HandoffBinding)(spawnOutcome,error)` 返回 not_created/started/unknown，不把 error 自动等同未创建。

- [ ] **1. 写失败测试。** `TestManagerHandoffV2{Sequence,AcceptedHelp,ClaimedAbandon,CompleteFence,SpawnFailure,NoForceTransfer}`、`TestManagerStartupGuard` 全矩阵、RF4 三用例；验证直到 complete 才接单/后台写、旧 handoff 方法在 v2 unsupported、v1 pending 原样拒绝、迟到绑定无效果退出。
  `TestSuperviseRunHandoffFlags` 验证三参数矩阵；`TestSuperviseRunBoundChild` 启动本轮构建并放入私有 versions 的真实 CLI（不是假 SpawnHook），实际经过 parser→Options→Run→取锁→guard，匹配 accepted 才 claim/endpoint/complete，错绑定/迟到/存在 handoff 却无绑定均无服务、无 journal 推进、无 Core 效果。
  真实 child 沿 actual_core_test.go 的构建/私有副本夹具方式，独占 HOME/runtime/config/state；fixture TrustPolicy 只用于测试准备，不加生产环境信任开关、不依赖 Task 5 parser 或 Task 6 正式声明/签名 gate。
  ```go
  if writesBeforeLock != 0 || requestsBeforeComplete != 0 || coreEffects != 0 { t.Fatal("startup gate bypass") }
  ```
- [ ] **2. RED。** `go test ./internal/supervisor -run 'TestManager(HandoffV2|StartupGuard|CleanupOrder)' -count=1`；`go test ./internal/platform -run 'TestManagerLock(NoInherit|PathSwap)' -count=1`。
  `go test ./internal/app -run 'TestSuperviseRun(HandoffFlags|BoundChild)' -count=1`；真实 child 的固定 argv 必须与 spawnSuccessor 产物一致，旧 parser 拒旗标/缺 gate 是行为 RED。
- [ ] **3. 实现。** Run 独立取锁、先于通用恢复检查 v1 pending/fence/绑定；静止且构建声明支持时迁移，否则 v1 活任务保持原模式。accepted 精确认领；加载 claimed 专用失败后退出；末态/淘汰迟到绑定不能普通启动。
  handleHandoffV2 的 accepted 持久提交与封闭变更/后台写准入必须在同一仲裁边界；VerifyManagerCandidate 拒绝 custom 作为 manager，不能仅凭 activate/major=1 接受新接管。
  停准入→join handlers/workers/后台→清自己的 socket→可持锁 spawn 精确 successor→释放辅助 test lock→最后 manager.lock；FD 一律 CLOEXEC，无 ExtraFiles/SCM_RIGHTS。只有 live claim 可在有效私有 endpoint 后 complete；新方重建不了 Core Child/force。
- [ ] **4. GREEN。** 重跑 RED 三条，必须含真实 BoundChild 成功与拒绝证据，不能仅 injected-spawner 测试通过；追加 `go test ./internal/supervisor -run 'TestManagerHandoff|TestStartupHandoff|TestManagerHandoffV2|TestManagerStartupGuard|TestManagerCleanupOrder' -count=1`；旧测试按 v1/v2 语义分类，不删除旧 Core 连续服务断言。
- [ ] **5. Review。** RF2/RF4；NewServer 无偷跑 recovery/reconciler，complete 写失败不开放服务；spawn 已启动后旧方无 journal 尾写；锁只最后释放，Windows 不伪装支持。
- [ ] **6. 计划中 task commit。** `git commit -m "fix: guard manager handoff with durable claims"`。

## Task 5: Go recovery selection 与 bootstrap CLI
**Files:**
- Create：`internal/supervisor/{recovery_selection,recovery_selection_test}.go`、`internal/app/supervise_recovery_selection_test.go`。
- Modify：`internal/app/supervise.go`；Create CLI fixture：`testdata/core-lifecycle/wire/coordination/recovery-selection.json`。

**Interfaces:** Consumes Task 2 HandoffBinding、Task 4 VerifyManagerCandidate/Options；produces `ManagerRecoverySelection{SchemaVersion int,Kind string,Candidate coreruntime.Candidate,Handoff *HandoffBinding}`，JSON 严格等于 spec §10。
Produces `SelectManagerRecovery(ctx context.Context,paths platform.RuntimePaths,sourceApp,cachedCandidateID string,trust coreruntime.TrustPolicy)(ManagerRecoverySelection,error)`；它自己取同一管理锁，只选择/官方 Stage，不迁移或推进 journal。
`cliEnv.runSuperviseBootstrap(args []string) int` 支持显式 --resolve-manager/--cached-candidate-id；消费 Task 4 已完成的 run 绑定入口，不在此任务补 parser/Options/startup guard。

- [ ] **1. 写失败测试。** `TestManagerRecoverySelection{CachedWrongBuild,ColdPending,Claimed,InvalidJournal,LegacyPending,ReadOnly}`、`TestSuperviseRecoverySelection{BootstrapFlags,Shape,FinalGuard,LateBinding}`；A/B 同 SemVer 不同 raw hash、选择后记录终结/淘汰也不能绕 Task 4 guard。
  ```go
  if choice.Candidate.Build != pending.SuccessorBuild || journalAfter.Revision != journalBefore.Revision { t.Fatal("selection rebased intent") }
  ```
- [ ] **2. RED。** `go test ./internal/supervisor -run TestManagerRecoverySelection -count=1`；`go test ./internal/app -run TestSuperviseRecoverySelection -count=1`。
- [ ] **3. 实现。** pending accepted/claimed 永远选完整原 successor，损坏则 unavailable；ordinary 只选兼容已验证副本。selection 输出限 64 KiB；旧 bootstrap 成功 Candidate 形状不变，但不得用旧模式绕 pending 选择；旧 describe 字段形状不变。
  预检与 run 间可竞态，最终持锁 guard 重验全部记录；不匹配不监听/写 journal/触 Core。每触发至多一次 spawn，10 秒锁等待不是 accepted 有效期。
- [ ] **4. GREEN。** 重跑 RED 两条；`go test ./internal/app -run 'TestSupervise(Bootstrap|RecoverySelection)' -count=1`；记录 selection→既有 run 的竞态拒绝与正常精确认领两条路径，run 独立 gate 证据来自 Task 4。
- [ ] **5. Review。** RF3；所有生产启动包括直接 CLI run 都受最终 guard，native 无需也不得解释 journal；选择错误不能回退缓存旧 manager。
- [ ] **6. 计划中 task commit。** `git commit -m "fix: resolve pending manager successors in Go bootstrap"`。

## Task 6: 能力分域、运行身份与发行声明接缝
**Files:**
- Create：`internal/lifecycle/{capabilities,capabilities_test}.go`、`internal/app/runtime_capabilities_test.go`、`internal/supervisor/manager_capabilities_test.go`。
- Modify：`internal/app/{supervise,serve_lifecycle,staged_identity_test,supervise_darwin_test}.go`、`internal/coreruntime/{manifest_test,stage_test}.go`、`internal/supervisor/{server,actual_core_test}.go` 的能力投影/构建夹具。
- Create：`testdata/core-lifecycle/manifests/coordination/{app-contract,runtime-manifest}.json`；旧 source/target/app-contract fixtures 保持原字节。

**Interfaces:** lifecycle produces `CoreMaintenanceCapabilities() []string`（idle_stop/activate）、`ManagerBuildCapabilities() []string`（force_stop + 三 B₀ token）、`RuntimeCapabilities() []string`（两域去重稳定组合，包声明用途）。
保留 `Manifest.Capabilities`、`AppRuntimeContract.Capabilities`、`superviseDescription.Capabilities` 现有 JSON `capabilities` 字段/schema=1；`CoreLifecycle.Capabilities` **仅维护域**。coreActualIdentity 增加私有 `managerCapabilities []string`，不向控制 HTTP 加字段。
`manifestMatchesActual(manifest coreruntime.Manifest,actual coreActualIdentity) bool` 精确比较两域实际实现声明的完整组合，不能粗暴忽略新/未知 token；manager hello 在验证 manifest 后经 Task 3 advertisedCapabilities 过滤 journal 模式，不因 major=1 推断新能力。
advertisedCapabilities 对新 token 取“实际实现∩manifest 声明∩journal 模式”，不会把任意声明当实现；旧 force 权限规则不变，存在 force_stop token 也不等于持有 Child。

- [ ] **1. 写失败测试。** `TestRuntimeCapabilityRoles`、`TestCoreRejectsFalseRuntimeCapabilities`、`TestSuperviseDescribeCoordination`、`TestManagerCapabilitiesBeforeMigration`；新 manifest 仍给 Core 正式身份且 HTTP 只两维护 token，缺/伪声明不升级来源，v1 不宣告 B₀。
  ```go
  if !reflect.DeepEqual(core.Capabilities, []string{"idle_stop", "activate"}) { t.Fatal("manager capability leaked into Core") }
  ```
- [ ] **2. RED。** `go test ./internal/lifecycle ./internal/app ./internal/supervisor -run 'Test(RuntimeCapabilityRoles|CoreRejectsFalseRuntimeCapabilities|SuperviseDescribeCoordination|ManagerCapabilitiesBeforeMigration)' -count=1`。
- [ ] **3. 实现。** describe 从 RuntimeCapabilities 声明构建支持，字段不新增；Stage 原样复制已签 App 声明，custom 仍只有 custom/auto_eligible=false。Core 输出维护域，正式身份校验完整实现集合；不靠过滤未知声明放松 provenance。
  当前 `scripts/release/build_macos.py:256–313` 仅产 release-build.json，**没有** runtime-contract generator。正式 `scripts/release/runtime_manifest.py::write_runtime_contract(app:Path,identity:ReleaseIdentity)->dict` 仍由原 Task 13 创建/接线；不在本任务冒称已生成正式资源。
  原 Task 13 必须将 describe 的 build.version/commit/code_sha256、os/arch/min_system、manager_ipc、capabilities、control_contract、formats 映到 AppRuntimeContract；pairing 只取验证 evidence（否则两空字符串），不是添加虚构 verified 布尔。签外壳前写入，Stage 再产生 raw digest/运行 manifest。
- [ ] **4. GREEN。** 重跑 RED；`go test ./internal/app -run 'TestCore.*Staged|TestCoreRejectsFalseRuntimeCapabilities|TestSuperviseDescribe' -count=1`；`go test ./internal/coreruntime -run 'Test.*Manifest|TestStage' -count=1`。
- [ ] **5. Review。** RF5；检查 Go producer→AppRuntimeContract→Stage→Manifest→hello/Core 两条投影，旧 strict codec 只允许已证明的 token 扩展；正式生成/签名验证仍留原 Task 13 NOT_RUN gate。
- [ ] **6. 计划中 task commit。** `git commit -m "fix: separate manager and Core capability projections"`。

## Task 7: native 统一恢复、去除 CLI 注册链与固定完成基线
**Files:**
- Create：`apps/gui/src-tauri/src/manager/{recovery,coordination_runtime_tests}.rs`。
- Modify：`manager/{mod,bootstrap,tests}.rs`、`core.rs`、`core/{tools,tests}.rs`、`services.rs`（这些路径相对 `apps/gui/src-tauri/src/`）。
- 不新增 Tauri 任意路径/argv/FD 能力；build.rs/main.json 的命令与权限清单无需增加新 renderer 入口。

**Interfaces:** Consumes Task 1 IPC DTO/digest、Task 5 CLI DTO（Rust `ManagerRecoverySelection` / `HandoffBinding` 在 recovery.rs 严格镜像，Go supervisor 是 owner）。
recovery.rs 仅 DTO/严格 decoder/原 ID 错误封装，无恢复裁决；访问 Runtime 私有字段的 impl 留在 bootstrap.rs。Candidate 补齐必填 `formats:FormatSet`，严格接受既有 Go Candidate 字段；ManifestView 同时验证 formats/capabilities，不只 build/raw hash。
Produces `Runtime::resolve_manager(&self)->Result<ManagerRecoverySelection,ManagerError>`、`spawn_selection(&self,selection:&ManagerRecoverySelection)->Result<(),ManagerError>`、`ensure_started(&self)->Result<HelloResult,ManagerError>`；cached/cold 一律经 resolve；成功 hello 可复用。
recovery.rs：`decode_manager_recovery(raw:&[u8])->Result<ManagerRecoverySelection,ManagerError>` 先严格检查 envelope/绑定，再解析 candidate；一旦得到合法 HandoffBinding，后续 decode/私有副本验证失败也必须带其 operation_id；无法取得合法绑定前才可 ID-less。
bootstrap.rs：`validate_selection(&self,selection:&ManagerRecoverySelection)->Result<(),ManagerError>`、`wait_hello(&self,timeout:Duration,operation_id:Option<&OperationId>)->Result<HelloResult,ManagerError>`、`verify_handoff_result(&self,binding:&HandoffBinding,hello:&HelloResult,result:&OperationResult)->Result<(),ManagerError>`，选择后的等待/超时/身份/能力/result 校验全部传原绑定 ID。
ensure_started 断连后 resolve→validate→最多一次 spawn_selection→wait_hello；带 handoff 必须再 operation_result/verify_handoff_result 确认原 completed 绑定才返回成功，普通选择不凭空查询 handoff；失败不再发起一次恢复。
共用 crate 内 `recovery::bind_operation_error(error:ManagerError,id:&OperationId)->ManagerError`：顶层 request_id 设为原操作 ID，保留 current_status/frozen_reply；query envelope ID 留在 frozen_reply，不得覆盖原操作 ID。现 with_request_id 只填 None，不足以处理 query 拒绝。
`Runtime::operation_result(&self,id:&OperationId)->Result<OperationResult,ManagerError>`；`register_custom(&self,router_path:&str,settings_revision:Revision,expected:&Revision)->Result<RegisteredCandidate,ManagerError>` 改为必填原 revision。
`RegisteredCandidate{candidate:Candidate,operation_id:OperationId,completed_revision:Revision,settings_revision:Revision}` 不含拼接 status；`status_at_revision(&self,expected:&Revision)->Result<ManagerStatus,ManagerError>` 只接受恰等 revision，否则冲突，绝不替换 expected。
保留 `handoff_and_restart(&self,candidate_id:&str,expected:Option<&Revision>)->Result<(CommandAccepted,ManagerStatus),ManagerError>` 外部签名，但只提交新方法，成功由原 ID result + hello 完整绑定确认；不再 wait-free-lock 后自选 build。
`SpawnHook=Arc<dyn Fn(&ManagerRecoverySelection)->Result<(),ManagerError>+Send+Sync>`；`spawn_manager_process(paths:&ManagerPaths,home:&Path,selection:&ManagerRecoverySelection)->Result<(),ManagerError>` 消费完整选择，旧裸 Candidate/Path spawn 旁路移除，with_spawner 同步改签名并断言绑定 argv。
低层 hello/文件/I/O 可仍返回 Code，但在首次获知绑定的上述 owner 边界立即附原 ID；禁止 ManagerError→Code→ManagerError。CoreManager::startup/recover_authority/start/非 force action、core/tools.rs 与 services.rs 的调用链直接传播 ManagerError，不能靠最外层事后猜 ID。
`Runtime::require_coordination_capabilities(&self,method:&str,operation_id:Option<&OperationId>)->Result<HelloResult,ManagerError>` 在每次新 register/handoff/query **发帧前**读取并检查当前 hello；register 要 custom+result，handoff 要 handoff+result，query 要 result；handoff caller 另在发帧前验证 successor 支持 journal v2/两 token。
缺 token 返回 Unsupported，保留活 manager/Core；不得靠探测新方法或 Task 6 的服务端宣告当客户端证明。只复用本次已验证 hello，重连失效后重新检查；已有绑定的 capability 错误同样保留原 ID。

**生产 startup 测试接缝（本任务唯一选定方案）：** 将 CoreManager::startup 的非 test-instance 分支抽为私有 `startup_recovering(&self)->Result<(),ManagerError>`；保留原 test-instance 的只 hello 安全分支。
新增私有 `observe_status(&self)->Result<ManagerStatus,ManagerError>` 提取现 status 的直接 IPC/校验/记忆部分；status 仍先 recover_authority，startup_recovering 只 ensure_started 一次再 observe_status，不二次触发 recovery。
`#[cfg(test)] pub(crate) fn startup_recovering_for_test(&self)->Result<(),ManagerError>` 仅委托同一生产函数；测试显式注入隔离 Runtime/paths/tools，不能用 hello-only 分支、复制 startup 算法或新增环境信任开关代替。原 startup 仍负责记忆失败，typed error 原样返回。

- [ ] **1. 写失败测试。** `manager_coord_runtime_{cached,cold,monitor,action}_uses_go_selection`、`manager_coord_runtime_{snapshot,no_cli_chain,completion_revision,wrong_result,expired_result,late_reply,no_rebase}`；保留 ordinary quit/force 不恢复副作用断言。
  `manager_coord_runtime_helping_gui_accepted_id_{resolve,spawn,hello,result}`：GUI B 未提交请求，Go 选择含 GUI A 原 accepted ID；注入 candidate 验证、spawn、hello 超时/错 build/缺 token、result 缺失/错绑定/query 拒绝，所有错误 request_id 均为 A，最多一次 spawn、不重放、不换缓存目标；通过 CoreManager 恢复 caller 验证无 Code flattening。
  `manager_coord_runtime_capability_{live_old,v1,missing_token}`：三种 live hello 对 register/handoff/query 逐项缺所需 token（含仅缺 result），missing_token 另含 successor manifest 缺 handoff/result；全断言 Unsupported、零新方法帧、零旧 CLI/handoff fallback、零 manager replacement、零 Core start/signal；query 已有原 ID 不被查询 ID 取代。
  `core/tests.rs::manager_coord_runtime_startup_uses_go_selection` 明确测试 CoreManager::startup 的共享生产 startup_recovering：隔离 HOME/runtime/config/state，A 缓存/B accepted、无缓存两行，选择精确 B/原绑定、每触发至多一次 spawn、hello+result 后才观察；失败保留原 ID、零 Core 效果。
  ```rust
  assert_eq!(configure.expected_revision, Some(registered.completed_revision.clone()));
  assert!(!spawned_commands.iter().any(|args| args.iter().any(|a| a == "register-custom")));
  ```
- [ ] **2. RED。** `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml manager_coord_runtime -- --test-threads=1`；预期旧缓存/CLI 链或原 status 拼接行为失败。
- [ ] **3. 实现。** 私有 snapshot 固定命名、原 ID/digest 校验；poll 新 query，不从全局 candidate/receipt 推导成功。start/configure/migrate/services 所有注册 caller 传此前捕获的 revision，使用完成 revision；需要 Core 事实时仅 status_at_revision，不能造“旧字段+新 revision”。
  沿用 spawn_blocking 有界 I/O，不持 SettingsStore 数据 mutex 跨 IPC；操作 reserve 与 manager 的跨 GUI 预约仍保留，不能为避免阻塞而取消仲裁。每个 dispatch 包括轮询 query 都先经能力 gate；所有恢复/结果错误在绑定仍在作用域时附 ID。
  删除 stage_custom/begin_handoff/complete_handoff 的注册绕路；保留官方 bootstrap 源验证。resolver 校验私有副本及 manifest hash，只传绑定，不读 journal；迟到/缺结果保留 ID 且不可重放，force 路径不调用恢复。
- [ ] **4. GREEN。** 重跑 RED；`cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml manager -- --test-threads=1`；明确该 focused filter 不替代最终全 cargo suite。
- [ ] **5. Review。** RF3；扫描四个注册调用者和 cached/cold/monitor/startup/non-force entry，复核 ManagerError 全链、helping GUI 原 ID、发帧前能力检查及生产 startup 接缝；不能以冷 Runtime 测试充当 CoreManager::startup 证据。此任务不宣称修复原 R2-2/5/6/7，交回下方原 Task 9 remediation gate。
- [ ] **6. 计划中 task commit。** `git commit -m "fix: bind native staging and recovery to manager results"`。

## Resume 原 Task 9 fix-round-3 gate（不是新架构任务）
下表是 [原计划 Task 9](2026-10-27-independent-core-lifecycle.md#task-9-rust-管理适配与-gui-退出解耦) 剩余 focused remediation 的完整 canonical gate（owner/test/通过条件），以下均仍 blocking；各派 fresh implementer/focused reviewer，共享文件串行，修完再冻结。
R2/R3 仅历史 finding 标签；本表已承载全部剩余要求，无需取得被忽略的本地 review 报告，不新增另一份 authority/ledger，也不凭本文编辑关闭任何 finding。
表内 Rust 简写相对 `apps/gui/src-tauri/src/`、Go 简写相对 `internal/`；Settings.vue 为 `apps/gui/src/pages/Settings.vue`。
| finding / owner | 必须行为测试与 focused 验证 |
| --- | --- |
| R2-2：`settings.rs`、`Settings.vue`；测试 `settings.rs` 现 test 模块、`apps/gui/tests/pages.test.ts` | `task9r3_settings_view_one_observation`、`settings save replaces the whole edit basis`：字段+revision 同一捕获，保存后全量替换/保留旧基线，不能只换 revision；cargo filter `task9r3_settings`；GUI `bun x vitest run tests/pages.test.ts --maxWorkers=1` |
| R2-5/6：`core.rs`、`services.rs`、既有 `core/tests.rs`、`manager/tests.rs` | `task9r3_quit_external_captured_paths`、`task9r3_quit_restart_receipt_is_not_stop`：fresh external 先传真实验证路径，再观察真实 C8 stop receipt；只有同 ID stop 证明可复用，无法判别则 busy，不盲加旧 DTO 字段；cargo filter `task9r3_quit` |
| R2-7：`manager/bootstrap.rs`、`services.rs` 及其现测试 | `task9r3_accepted_id_{identity,cleanup,state_error}`：所有接受后错误保留 ID，优先 terminal status，避免多余失败 state 查询；cargo filter `task9r3_accepted_id` |
| Go R3：`supervisor/{server,core_client}.go`、`server_test.go/core_client_test.go`，复用 `platform.TCPAddrListening` | `TestTask9R3ProbeErrorFailClosed`：EPERM/EACCES/任意非 nil error 均拒绝；使用未占用非特权端口。`TestTask9R3SnapshotBound`：有效 >64 KiB 至 512 KiB 可验证，超 512 KiB 拒绝，lifecycle 仍 64 KiB；`go test ./internal/supervisor -run TestTask9R3 -count=1` |

Rust focused 三条命令分别使用 `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml task9r3_settings -- --test-threads=1`、同前缀命令的 `task9r3_quit` filter、`task9r3_accepted_id` filter；逐项 RED→GREEN/review，不借 B₀ 关闭 findings。
Go 原 R2-4 capability 依赖的 addressed 仅历史局部结论，不是当前通过证据；snapshot bound 仍由上表 Go R3 阻塞，完整 capability 接缝须通过 Task 6/冻结 gate，不能推导整个 Task 9 通过。

## Task 8: 独立真实进程矩阵与一次冻结聚合
**Files:**
- Create Go：`internal/supervisor/coordination_process_darwin_test.go`、`internal/app/coordination_process_darwin_test.go`。
- Create Rust/evidence：`apps/gui/src-tauri/src/manager/coordination_process_tests.rs`、`docs/evidence/independent-core-lifecycle/handoff-coordination.md`。
- Modify：Rust `manager/mod.rs` 的 cfg(test) 注册、`core/tests.rs` 的 startup 子进程入口；生产命令/权限不变。

**Interfaces:** Consumes Tasks 1–7 的真实 CLI/Run/Runtime；Go test-only `runCoordinationProcessCase(t *testing.T,scenario string)`、Rust test-only `run_coordination_process_case(scenario:&str)`；无生产 CLI/环境信任旁路。
Rust `core/tests.rs::manager_coord_process_startup_helper` 为 test harness 子进程入口，调用 Task 7 startup_recovering_for_test；父矩阵传独占路径与合成 fixture，子进程不从真实 HOME 发现 authority。
一个矩阵入口复用一次构建的 A/B；每 subcase 独占 state，child helper 只在 *_test.go/#[cfg(test)]，运行真实拥有者代码和独立 Runtime 进程，不把线程/两个对象叫两 GUI。
旧程序拒 v2 用固定基线 `2d522a8` 的 CLI：只在独占测试临时区解包该 commit 的 git archive、复用已安装依赖构建一次并记录 hash，不 checkout/reset 当前工作树、不借 sibling 二进制；旧构建不可得则该项 NOT_RUN，不能以新 reader 代替。

- [ ] **1. 写行为验收。** `TestCoordRealProcessMatrix`、`TestCoordCLIProcessMatrix`、`manager_coord_process_matrix`：cached/cold(无内存缓存)/monitor/**startup**/action、snapshot→ACK、publish→receipt、accepted→spawn→claim→socket→complete 每屏障 crash/pause；双方同时消失、旧 CLI 已持锁/尚未取锁、旧程序读 v2 拒写、普通 crash、迟到/淘汰/错 build、force 不继承。
  Rust 矩阵具名 case `startup_production_selection`：两个独立 GUI-helper 进程，分别 A 缓存与 cold，在隔离路径通过 Task 7 test-only 委托运行 CoreManager::startup 的同一生产 recovery body，实际调用 Go selection/真实 bound run，不用假选择或假 spawn。
  该 case 记录原 accepted ID、完整 B build/manifest、每触发最多一次 spawn、唯一 claim、hello+原 ID result 完成、零协调 Core 效果；claimed/迟到拒绝行仍无 fallback。`ROUTER_TEST_INSTANCE=1` 的 hello-only 路径不算 startup 覆盖，fixture 信任仅显式测试依赖，无环境信任绕过、无真实 HOME/Core。
  ```go
  if corePIDBefore != corePIDAfter || interruptedStream || coordinationCoreStarts != 0 || coordinationCoreSignals != 0 { t.Fatal("Core independence lost") }
  ```
- [ ] **2. RED / 缺口确认。** `go test ./internal/supervisor ./internal/app -run 'TestCoord(Real|CLI)ProcessMatrix' -count=1`；`cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml manager_coord_process_matrix -- --test-threads=1`。若前序实现已使行为直接绿，保留对应前序 RED 和真实进程路径证据，不人为破坏产品制造红灯（沿父 Task 12 规则）。
  Rust 矩阵 receipt 必须逐 case 列出 `startup_production_selection` 的进程/入口与断言结果；filter 匹配但漏跑该 case 仍 NOT_RUN，不得以 cached/cold 汇总掩盖。
- [ ] **3. 接入验收。** 复用 actual_core_test.go 的构建/私有版本夹具与 fake upstream；屏障注入属测试代码，逐项观察 journal、lock、endpoint、Core identity/流。注册死 writer/已认领死 owner 可专用结束；未认领 accepted 继续帮助精确 successor，活暂停仍 busy；测试回收不能信号未知 PID。
  冷启动首次正式 App 的签名验证、真实 GUI 退出/覆盖和最终签名副本另归原 Tasks 12–13，缺正式资产保持 NOT_RUN；fixture 能力/信任不能冒充正式签名验收。
- [ ] **4. GREEN / 一次冻结。** remediation 已审清后固定 HEAD+diff/source manifest、工具版本和命令清单；先重跑上述矩阵，再执行下方冻结 gate，各完整入口一次，不在每个任务重复重 suite。
- [ ] **5. Review。** fresh reviewer 检查全增量+原 Task 9 未结 findings 的连接路径；material finding 交 fresh implementer 修复，按影响重验并记录新 source identity，不能复用旧 freeze 的 PASS。
- [ ] **6. 计划中 task commit。** 只提交测试/evidence 的真实记录：`git commit -m "test: verify manager coordination across process failures"`；NOT_RUN 不改写成通过。

## Frozen validation / 原 Task 9 completion gate
执行前确认 GUI Bun=1.4.2、根工具保持原锁；Go/Cargo 不下载依赖。以下均为计划命令，本轮 NOT_RUN。
| gate | 同一冻结源码上运行一次 |
| --- | --- |
| Go 全回归/离线 | 根目录 `go run ./scripts/verify fast`、`go run ./scripts/verify integration`、`go run ./scripts/verify platform`；fast 的 ROUTER_BUN 指向已安装根锁工具，不升级根锁 |
| Go race | `go run ./scripts/verify race`（现入口内部 `-p=1 ./internal/...` 和完整 integration）；不叠跑多份全 supervisor/actual-core suite |
| Native 全量 | `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml -- --test-threads=1`；`cargo clippy --locked --manifest-path apps/gui/src-tauri/Cargo.toml -- -D warnings`；`cargo fmt --manifest-path apps/gui/src-tauri/Cargo.toml --check` |
| GUI | cwd=apps/gui，Bun 1.4.2：`bun run check`、`bun run build`；包含原 Task 9 settings/quit 接缝回归，不替代 native 测试 |
| 兼容/文档 | `python3 -m unittest discover -s scripts/release/tests -p 'test_*.py'`；`git diff --check`；原 Windows unsupported 编译回归沿父 Task 5 的独占临时输出，不更改平台支持承诺 |

Task 9 gate 必须同时具备：本增量各任务 review、真实进程矩阵证据、R2-2/5/6/7 与 Go R3 闭环、冻结聚合结果、整段 scoped review 无 material finding。
原 Tasks 10–13 仅在该 gate 后 resume；原 Task 13 的 `runtime_manifest.py`/`test_runtime_manifest.py` 生成与签名/配对 gate 仍独立，不因本计划预先打勾。真实签名副本/GUI 退出验收未执行时维持 NOT_RUN，不能发布或宣称全产品完成。
计划已确认；沿已批准计划逐任务执行，不再请求选择执行方式。
