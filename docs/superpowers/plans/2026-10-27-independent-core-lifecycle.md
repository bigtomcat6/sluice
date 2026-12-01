# GUI / Core 独立生命周期 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** GUI 可独立退出和覆盖更新，Core 持续服务；新版 GUI 支持立即更新或连续自然空闲 30 秒后更新 Core，顶部状态入口直接进入 Core 服务页。

**Architecture:** 内置 Go `router` 同时提供 `serve` 和独立 `supervise` 模式，长期运行文件放在 App 外不可变版本目录。Core 内部统一裁决业务准入、持久化与原子空闲停止；管理进程持久记录更新事务并负责启动检查、激活和受限恢复。GUI 只通过有界私有 IPC 管理生命周期，继续使用现有控制通道获取业务快照。

**Tech Stack:** Go 1.25 module、现有 SQLite / `internal/platform` / `internal/jsonstrict`；Tauri 2 + Rust / Unix socket；Vue 3 / TypeScript / Vitest；Python 标准库发行验证。遵守各目录当前 lockfile 与工具链声明，不新增后台框架、数据库或前端依赖。

**Spec:** [GUI / Core 独立生命周期与自然空闲更新](../specs/2026-10-26-independent-core-lifecycle-design.md)。执行者先读规格和本计划；UI 采用已确认的版本分区与顶部直达方案，不能把早期带顶部下拉菜单的草案当作最终设计。

**2026-10-27 有界修订，待审阅：** 在已批准的隔离工作区 `model-router-lifecycle` / `feat/independent-core-lifecycle`、HEAD `78ae5d4daeeb31316e23c48ea25070321ee6d12c` 上，针对预检 F1 补齐 §2.3 的显式手动 force 契约及其任务接线。保留用户已选择的 **subagent-driven execution**、全部 13 个任务与全局约束；本修订不表示任何产品实现或测试已完成。Task 1 冻结 fixtures 前须经人工批准本修订；高层规格不变。

## Global Constraints

- 首次交付限已有 DMG 目标 macOS 26+ ARM64。
- 预约等待期间，Core 正常接收请求，不发送 shutdown、不预先进入 draining、不拒绝请求来清空业务。
- 持续有请求时允许无限期等待；不设置等待超时后的强制重启。
- 连续自然空闲固定为 30 秒，使用 Core 单调时钟；读快照、health、日志和 SSE 不重置计时。
- 所有已准入请求/流均结束，排队和执行中的 completion 写入均为零，且没有状态修改或阻止安全更新的持久化故障，才允许自动停止。
- 每用户一个正式 Core、一个管理进程、最多一个更新事务；管理锁不能代替 Core 用户锁和状态锁。
- GUI 退出不停止 Core、不取消已提交预约。用户主动停止 Core 会取消等待预约，管理器不能将其复活。
- 私有目录 0700；状态/清单/日志/socket 0600；私有可执行文件 0700；运行中的版本及被事务引用的版本不覆写、不清理。
- 管理进程最多每秒尝试一次空闲停止；单次候选启动验证预算 30 秒；手动停止保留既有最多 30 秒排空及 40 秒客户端等待语义。
- 恢复旧版最多一次，只适用于双向数据兼容且候选尚未开放业务准入；已激活后不自动降级，不并起两个 Core，不以 SIGKILL 处理自动更新超时。
- 默认关闭自动预约。不下载更新，不注册新的 launchd 服务，不要求 root，不做数据 schema 迁移或自动历史版本清理。
- 顶部移除“连接与诊断”展开区，状态入口直达既有服务页 Core 区；保留左下服务入口和现有导航保护，不新增平行管理页面。
- 测试只用临时 HOME、独占 runtime/config/state、loopback 和 fake upstream，沿用 `ROUTER_TEST_INSTANCE=1` 及路径隔离约束；不操作真实 Core、真实令牌/账号或 OpenCode 配置。
- 不缓存/重放业务请求，不改变选路、每请求最多一次上游 dispatch、流式工具、取消与持久会话语义。

## Review Focus

1. 请求体尚在读取或响应尚未写完时，不能因路由层 inflight 为零误判空闲；Task 3 的慢 body / 慢 downstream 竞态测试负责。
2. 管理器丢失停止回复、进程 PID 被复用或另一个 Core 接管时，不能启动错误目标或复活用户停止的实例；Tasks 6、8 的收据与对账矩阵负责。
3. 同版本不同文件、签名后文件摘要变化、路径含中文/空格或符号链接被替换时，不能运行错误副本；Tasks 5、13 的来源/文件句柄/最终签名包测试负责。
4. 两个 GUI 或旧回复覆盖新操作时，取消预约、修改路径和手动停止不能互相越权；Tasks 7、9、10 的 revision/身份/操作 ID 竞争测试负责。
5. Core 断连、停止或版本不兼容时，顶部仍能进入诊断，旧快照不能冒充运行事实；Task 11 的导航、状态与诊断可达性测试负责。

---

## 0. 基线、范围与交付边界

2026-10-27 检查：文档工作区 `model-router` 为 `e7f0a44`，本地 main 与 origin/main 有分歧，且已有无关 workflow 修改、权限文件删除与未跟踪 `.agents/`；发布实现工作区为 `af18152c61c9bc5789208268e4d559c0226d853f`（分支 `fix/stream-tool-delta-compatibility`），另有未跟踪的流式工具计划。新出现的目标组工作区已有实现，不能覆盖或借机并入。

本计划引用的代码位置以 `af18152` 为只读实现基线；它不是实施时可以盲目重置到的分支。执行开始时先检查 attachments、worktree、Git 状态与实际 AGENTS：复用合适隔离工作区，或通过 using-git-worktrees 创建。确认所选基线包含已交付的 DMG 内置 Core、C8 管理和流式工具修复，并携带本规格/计划；记录确切 SHA。上游或目标组变更影响共享文件时，先适配已批准接口并保留对方内容，不 reset、不批量 cherry-pick、不覆盖未提交改动。

本轮编写计划不执行以下产品任务。实施交付包含产品代码、离线验证、隔离 native 验证和更新说明；签名最终包验证需要既有发行构建产物，缺少产物时如实标为未完成，不以 ad-hoc 包代替。不得自行发布 Release、更新 `/Applications` 或停止真实 Core。

## 1. 文件结构与依赖

下表中的新文件均为计划创建；现有文件只改其生命周期接缝。

| 边界 | 创建 / 修改文件 | 唯一责任 |
| --- | --- | --- |
| 共享协议 | 新 `internal/lifecycle/{types,codec,gate}.go`、同名测试；新 `testdata/core-lifecycle/{wire,manifests}/`；新 `internal/{config,credentials,store,session}/format_identity.go` | 严格 DTO/错误/能力和业务准入；各格式拥有者导出纯身份，不由 manager 猜测 |
| completion | 改 `internal/store/completion_queue.go`；新 `completion_activity_test.go` | 跟踪排队与执行中的写入，提供一致快照 |
| Core 接缝 | 改 `internal/app/{serve,configuration_control,routing_snapshot}.go`；新 `{serve_lifecycle,lifecycle_receipt}.go` 和测试 | 请求/修改 lease、自动维护退出、启动门与收据 |
| 控制 API | 改 `internal/control/{core,snapshot}.go`；新 `lifecycle.go`、`lifecycle_test.go` | 鉴权后精确路由到维护 API |
| 运行副本 | 新 `internal/coreruntime/{manifest,stage,macho_digest,provenance_darwin}.go` 和测试；新 `internal/platform/runtime_{paths,unix,windows}.go` | 来源、格式兼容、原子文件发布及固定运行路径 |
| 管理器 | 新 `internal/supervisor/{journal,state,server_unix,peer_darwin,peer_linux,process_unix,core_client,engine}.go`、`server_windows.go`、`process_windows.go` 和测试 | 持久事务、IPC、进程事实、切换/对账，绝不路由业务 |
| CLI | 新 `internal/app/supervise.go`、测试；改 `run.go`、`instance.go`、`serve.go` | bootstrap/run 内部模式及测试隔离 |
| Rust 客户端 | 新 `apps/gui/src-tauri/src/manager/{mod,client,bootstrap,tests}.rs`；改 `core.rs`、`services.rs`、`settings.rs`、`paths.rs`、`error.rs`、`main.rs`、`tray.rs` | 有界 IPC、现有命令适配、真实退出语义 |
| Tauri 命令 | 改 `apps/gui/src-tauri/build.rs`、`capabilities/main.json`；生成对应 permissions | 只开放 typed 管理操作，不开放任意命令执行 |
| Vue 状态 | 新 `apps/gui/src/transport/manager.ts`、`composables/useManagedCore.ts`；改 `useCore.ts` 与 fake-core | 严格状态解码、revision、预约交互，保留现有业务通道 |
| 跨版本连接 | 改 `apps/gui/src/control/api/{decode,client,events}.ts`、`control/state/connection.ts` 与对应 tests | REST/SSE 使用同一实例绑定的 GUI 协议兼容策略，允许已验证的旧 Core |
| Core 页面 | 新 `components/CoreService.vue`、`components/CoreDiagnostics.vue`；改 `pages/Services.vue`、`App.vue` 和现有样式拥有文件 | 一个管理页面、两个入口，旧顶部能力全部迁入 |
| 包与验收 | 新 `scripts/release/runtime_manifest.py`、`scripts/release/tests/{test_runtime_manifest,test_live_core_upgrade}.py`；改 build/sign/archive/smoke 与对应测试；新 `docs/evidence/independent-core-lifecycle/README.md` | 最终包身份、升级实测、证据与首次迁移说明 |

依赖顺序：Task 1 → Tasks 2–4 → Task 5 → Tasks 6–8 → Task 9 → Tasks 10–11 → Tasks 12–13。Tasks 2 与 5 可独立验证，但本计划不据此自行派发并行 agent。每个任务完成一个可评审提交，不开放依赖未完成的 UI 操作。

## 2. 必须固定的跨任务契约

### 2.1 类型、格式与摘要

`internal/lifecycle/types.go` 定义：`OperationID` 为 32 位小写十六进制随机值；`Identity{PID uint32, StartedAt int64}` 的 JSON 为 `pid/started_at`，started_at 沿用 UTC 毫秒。`Revision` 在线路和 journal 中为规范十进制 u64 **字符串**，拒绝前导零/越界，TS 比较不得转换成 Number。共享 wire fixtures 同时由 Go、Rust、TS 测试读取。

`Build{Version, Commit, CodeSHA256, BinarySHA256, BuildID string}`：正式 Commit 为完整 40 位小写 hex；`CodeSHA256` 对应既有 `release-build.json` 的 `unsigned_macho_sha256`；`BinarySHA256` 是复制时实际签名文件的完整 SHA-256，`BuildID=Commit+"-"+BinarySHA256`。两种摘要用途不同，不互相比较。自定义未签名构建使用 `custom-<raw-sha256>` 本地身份并标 `auto_eligible=false`，不混入正式候选。

区分 App 中的 `Contents/Resources/core-runtime-contract.json`（`AppRuntimeContract`）与私有版本目录的 runtime-manifest（`Manifest`）：App 资源只记录 version/commit/code digest、能力/格式及来源配对证明，不嵌入目标签名文件最终 raw digest/build-id；Stage 在验证最终 App 后计算 raw digest，再补齐私有 Manifest。避免将签名前 raw hash 当作签名后副本身份，也避免改动已签 App。Task 1 同时提供 `DecodeAppContract([]byte)(AppRuntimeContract,error)`。

`coreruntime.Manifest` 格式版本 1，包含 Build、`os=darwin`、`arch=arm64`、`min_system=26.0`、manager IPC major/minor、维护能力集合、`ControlContract` 和 `FormatSet`。`ControlContract` 固定初始 ID `snapshot-v3-configured-v1` / `configuration-v3-v1`；GUI 协议兼容与更新的数据回退资格分别判断，不能用版本号相等或仅 API major=3 代替它们。`FormatSet` 固定字段为 config_toml/router_json/credentials/session_binding 格式标识及 SQLite migration ledger digest；兼容配对还含受验证的来源 build-id 与测试 evidence 标识。由拥有者输出当前格式身份，不硬编码猜测“都是 schema 4”。缺少格式、迁移链不一致、未验证配对或需要迁移时，自动更新/恢复不可用。

类型拥有者固定在 lifecycle，coreruntime/supervisor/control 引用它，lifecycle 不反向 import 这些包：`PersistenceState{Pending int64,Degraded bool}`、`ActivityKind{Data,Mutation}`、`Startup{AwaitActivation OperationID,LaunchFingerprint string}`、`GateView{Phase,Ready,ActiveRequests,ActiveMutations,PendingCompletions,IdleMS,OperationID,ActivatedOperationID}`、`StopIfIdleRequest{OperationID,MinIdleSeconds,LaunchFingerprint}`、`StopResult{State,OperationID}`、`ExitReceipt`。`CoreLifecycle` 将 identity/build/formats/launch fingerprint 与 GateView 组合成 §2.2 的扁平 JSON；Gate.Snapshot 返回 GateView，不能伪造进程/构建身份。`Request/Reply/ManagerStatus/Journal/Event/Effect` 分别由 lifecycle wire DTO 与 supervisor 持久/状态机类型拥有，禁止混用在线 status 和私有 journal。

新增各拥有者 `FormatIdentity() string`，store 另导出 `MigrationLedgerSHA256() string`（按版本顺序将版本号与 frozen checksum 规范编码后 hash）。当前已核验基线分别为 TOML v4、router.json v1、accounts v1 与现有 configured-session binding 合约；固定的新兼容 ID 为 `toml-v4`、`router-json-v1`、`accounts-v1+router-auth-v1`、`configured-session-bindings-v1`。任务 1 的 fixtures 冻结这些值，持久格式/语义有改变必须更新身份并重新验证配对；相同身份本身不替代真实 A/B 测试。Core 启动时校验实际 ledger 后才报告这些能力。

### 2.2 Core HTTP 能力

所有新路径在既有控制 token、Host/Origin 边界内，精确匹配原始 URI；数据端口返回 404。GET 不接受 body/query；POST 为 JSON，最多 4 KiB，拒绝重复键、未知字段、无效 Unicode、尾随数据和未知查询。

| 请求 | JSON / 响应要点 |
| --- | --- |
| `GET /api/v3/core/lifecycle` | `protocol:1`、identity、build、formats、control_contract、`launch_fingerprint`、`phase`、`active_requests/active_mutations/pending_completions`、`idle_ms`、`operation_id/activated_operation_id`、能力集合 |
| `POST /api/v3/core/stop-if-idle` | 必须有身份 header；body `{operation_id,min_idle_seconds:30,launch_fingerprint}`；202 已提交，409 `core_not_idle` 不改变准入；不同身份/操作返回明确 409 |
| `POST /api/v3/core/activate` | 必须有身份 header；body `{operation_id}`；仅匹配启动时绑定 ID 的待激活进程可激活；同 ID 重复成功，不同 ID 冲突 |

`lifecycle.Phase` 为 running/draining/awaiting_activation。既有 snapshot 的 `core.state` 保持 running/draining 合约；待激活时投影 running 且 `status.ready=false`，具体原因来自 lifecycle，不扩散未知枚举给旧客户端。

候选启动为 `router --config <captured> --state-dir <captured> serve --await-activation <operation-id>`。普通 `serve` 不带该参数，行为不变。新 Core 的手动 shutdown 可接收可选 `X-ModelRouter-Operation-ID` 以记录手动操作归属；旧 Core 不支持时只允许已有可证明的在线手动操作，不凭未知结果自动续跑。

### 2.3 管理 IPC v1

私有 Unix socket；一连接一请求一响应，4 字节 big-endian 长度前缀，每帧最多 64 KiB，双方读写 deadline 3 秒。服务端校验 socket 目录、属主、权限及 peer UID；只在持管理锁且确认 socket 无活 owner 时移除自己目录里的陈旧 socket。Windows 提供明确 unsupported stub，保持原 Go CLI 可编译；不在本轮补 Windows supervisor。

请求为严格 tagged union：`{v:1,id,method,expected_revision?,expected_core?,payload}`。`hello/status` 只读；变更必须带期望 revision，作用于运行中 Core 时必须带期望身份。返回 `{v:1,id,result:<typed>|null,error:{code,current_status?:ManagerStatus}|null}`，result/error 恰有一个非 null；revision 冲突返回当前状态供重读，不自动重试变更。

仅为兑现上述原有冲突语义，error 增加可选的强类型 `current_status:ManagerStatus`：`code=revision_conflict` 时必须携带拒绝判定时同一仲裁视图的当前状态且 `result=null`，其他错误必须省略此字段；拒绝 null、畸形状态及任意扩展 payload。复用 status 的严格 DTO、脱敏和 64 KiB 上限，不改变成功响应，不以仅返回 code、要求另发 status 替代原保证。客户端按既有 revision/身份规则读取此状态，不以迟到状态覆盖较新状态、不自动重提变更。

方法：`prepare_candidate{source_app}`、`start{candidate_id}`、`stop{confirmed_inflight}`、`force_stop{stop_operation_id}`、`restart_now{candidate_id,confirmed_inflight}`、`schedule_idle_restart{candidate_id,replace_operation_id?}`、`cancel_idle_restart{operation_id}`、`set_auto_policy{enabled}`。状态含实际 Core 的 verified/unverified/absent、manager build、已批准的 launch_target、candidate、job、最近命令结果、自动策略与被跳过候选；不含 token 或任意 argv。

另含 `handoff_manager{candidate_id}`：只有没有未完成命令/更新事务时可接受；仍未退出的手动停止也占用生命周期预约，即使命令等待已 timeout。旧 manager 持久记下接管意图、停止接收命令、关闭自己的 socket、释放 manager.lock 后退出，不 signal Core；native 确认旧管理锁释放后再启动新版本，由其对账现有 Core。忙碌或身份/协议不明时拒绝接管，继续保持 Core 服务；不得以 kill 旧 manager 代替这个流程。

补充 `configure_target{config_path,state_dir,source,candidate_id}` 和 `run_tool{kind:init|migrate,candidate_id}`，用于把既有设置/迁移与跨 GUI 生命周期操作放进同一预约。custom 文件只由显式设置调用本地注册工具准备为 candidate，之后 IPC 只用 candidate_id，不在通用 action 中接受 executable path。`source_app` 也只作为经过同 Bundle ID/Team/内容验证的来源，不构成任意执行能力。只读 integrate_print 继续由 native 以 status 捕获的 launch_target/版本副本运行，保持既有 256 KiB 输出限制；结果展示前复核目标修订，不把大文本塞进 64 KiB IPC。

prepare/start/stop/restart/tool 等可能耗时的命令在持久接收意图后于 3 秒内返回 accepted，在后台串行执行；GUI 通过 status/事件读取结果，不占 socket 等完成。journal 保存 `CommandReceipt{ID,RequestDigest,AcceptedRevision,State,ResultCode}` 与至多最近 32 条命令结果；相同 ID/请求返回同一操作，不重复 effect，已不在近期表的旧请求也因 expected_revision 过期而拒绝执行。no-op 变更同样确认修订；状态查询不改变修订。直接接受 payload 与持久意图尚未完成时不能回复成功。

#### 显式手动强制结束（F1：Task 1 前固定）

新增的唯一 force 方法是 `force_stop`，不是任意 signal/PID 命令，也不是 `stop` 的自动升级选项。hello 能力集合须含 `force_stop` 才开放入口；旧 manager 缺此能力时禁用并报告 `unsupported`，native 不回退到本地 kill。lifecycle 拥有 `ForceStopPayload{StopOperationID OperationID}` 和 `CommandAccepted{OperationID OperationID,AcceptedRevision Revision}`（固定 discriminator `kind:"accepted"`）；请求 `id` 为本次 force 的新 OperationID，`stop_operation_id` 为此前手动 `stop` 或 `restart_now` 的请求 ID，二者不得相同。以下分别为单独请求帧和响应帧的 JSON：

```json
{"v":1,"id":"11111111111111111111111111111111","method":"force_stop","expected_revision":"9007199254740993","expected_core":{"pid":123,"started_at":1700000000000},"payload":{"stop_operation_id":"22222222222222222222222222222222"}}
{"v":1,"id":"11111111111111111111111111111111","result":{"kind":"accepted","operation_id":"11111111111111111111111111111111","accepted_revision":"9007199254740994"},"error":null}
```

`expected_revision`、完整 `expected_core` 与 `stop_operation_id` 均必填；拒绝 null、额外 `force/signal/pid/argv/path` payload 字段与用 update job ID 代替手动停止 ID。接受前先持久记录 force 意图；沿用 3 秒 ACK 和最近命令收据。ACK 只承认意图，成功发信号的终结命令结果为 `State=completed,ResultCode=core_force_sent`，不是“Core 已退出”；效果前复核失败或信号失败记录 `State=failed` 和对应错误。实际停止仍须观察同一 Child 退出及锁/端口释放，日志保留可能中断请求的提示，不产生 clean 维护收据。

ManagerStatus 增加 `manual_stop:ManualStopStatus|null`，lifecycle 拥有 `ManualStopStatus{operation_id:OperationID,core:Identity,stop_elapsed_ms:uint64|null,force:ForceAvailability}`。`ForceAvailability` 是严格 union：`{kind:"eligible"}` 或 `{kind:"blocked",code}`；blocked code 仅可为下表的 `core_not_owned/core_stop_unverified/core_force_early/core_force_already_requested/core_identity_unverified/core_identity_mismatch/transaction_busy/io`。eligible 表示当前全部资格成立，且（没有已接受 force，或上次已终结失败并持久证明未调用发信号路径）；仅有 failed/io 收据不够。wait/check 仍失败时保持 blocked，恢复资格也不执行旧请求。elapsed 仅由 manager 当前进程的单调时钟计算（未知为 null），状态查询不增加 revision；GUI 不凭自有倒计时或旧 CoreState 的 owned_pid 授权 force。无当前手动停止时 manual_stop=null；此状态不是新的更新 job 状态。

资格与期限固定如下：

1. 原手动停止已通过现有身份/请求中断确认，并在同一 manager 生命周期内向其已验证的 **同一 live Child** 成功发送温和停止信号；沿用 owned 路径 SIGTERM/独立进程组语义。成功发送时绑定原操作 ID、PID+started_at、Child 和首次停止的单调起点。只接受 `stop`（包括“停止并退出”）或显式 `restart_now` 的源实例停止段；不能从 draining 快照、journal PID、HTTP 超时或自动停止推导该归属。已处于自动维护或未知归属 draining 的实例不得被重新标为手动停止。控制 HTTP 在排空中断开不抹除仍可由该 Child 证明的绑定；新身份/异主证据则使其失效。
2. 从该起点经过 **至少 35 秒**，并且仍是这一次手动停止；重复 stop 同 ID 幂等，不重置时钟、不换归属，新 ID 的 stop/restart 在此预约内返回 `transaction_busy`（先通过 revision 校验）。35 秒只开放用户显式确认，不自动发送 force。保留原 30 秒排空和 40 秒客户端等待；40 秒超时只报告 timeout，不 force、不清除仍在停止的上下文。`restart_now` 源停止失败（含 wait/check 错误和超时）或接受 force 时必须先持久终止它的后续启动/恢复（`State=failed,ResultCode=core_restart_aborted`），不能在旧实例稍后退出时补跑；即使 force 随后证明未发送、允许重新显式确认，也不恢复该 restart。force 本身只结束进程，退出确认后重新启动需要新的显式命令。
3. 发信号前在同一 Child 锁下执行 `try_wait` 语义的非阻塞退出检查并再次核对绑定；所有 reap/替换与信号共用该锁。已退出/已 reap/检查失败不 signal；只能通过此处仍保有的 Child/进程组发 SIGKILL，禁止从 PID、实例文件或 journal 重建所有权，禁止裸 PID/负 PID 兜底。不由本 manager 持有 Child 的 Core，仅在原 HTTP 身份验证成立时仍可手动停止/重启，无 force 权限；身份未知时不控制。
4. 退出、身份替换或停止归属结束即使旧 ID 过期；40 秒客户端 timeout 本身不使仍有效的停止归属过期。manager 重启/交接丢失 Child 与单调起点后 fail closed：旧手动停止记录仅供诊断（elapsed=null、force blocked `core_not_owned`），不能因 PID/started_at 相同而恢复 force 或重放未确认的 force effect。有效 journal 中尚未完成 force 的收据对账为 `State=failed,ResultCode=core_force_outcome_unknown`，不宣称未发送或已退出；journal 无效时仍遵守原保留/暂停规则。
5. 接受后的 wait/check 失败仅在可证明**发信号路径从未被调用**时允许保留重试资格：先持久记录该 force 的失败和未发送证明，再在同一 manager 内重新验证原 Child、身份、当前手动停止及原单调起点。用户必须读取新 revision、重新完整确认同一目标，并使用新 force ID；不重发温和信号、不重置 35 秒、不自动重试。发信号路径一旦被调用（即使返回 io），或无法证明未调用、证明持久化失败，均封住本次停止的后续 force；已发送和未知结果绝不重试。Child 退出/reap/替换、停止归属失效或 manager 重启均不能凭未发送记录重新取得资格。

接受前失败使用 `{result:null,error:{code}}`，仅 revision_conflict 按上文带 typed current_status；接受后失败写 CommandReceipt，不发第二个 IPC 回复。ID/revision 在接收时校验；effect 前核对已持久接受的 force ID、仍持有的预约及身份/停止/Child/时间资格，不能将自己提交后已推进的 revision 与原 expected_revision 再比一次。任何拒绝都不发信号：

| code | 精确条件 |
| --- | --- |
| `invalid_request` / `request_id_conflict` | 严格解码/必填字段/ID 关系不合法；或已记录的同请求 ID 对应不同 RequestDigest |
| `revision_conflict` | 新请求的 expected_revision 已过期；error.current_status 返回当前状态供重读，不能重读后自动换 revision 重试 |
| `core_identity_unverified` / `core_identity_mismatch` | 无可证明的完整身份绑定；或 expected_core 与绑定/当前实例不同（含 PID 复用） |
| `transaction_busy` | 已提交的自动更新/恢复等不相容事务占用生命周期，不能改名为手动停止来绕过 |
| `core_stop_not_current` | 不是当前手动停止 ID/源实例停止段，或该归属已结束；自动 job ID 亦不授权 |
| `core_not_owned` | 当前 manager 没有该实例的同一 live Child（含重启、交接、外部来源与已 reap） |
| `core_stop_unverified` / `core_force_early` | 无本 manager 成功发出温和停止的单调起点；或 elapsed < 35000ms |
| `core_force_already_requested` | 此停止归属已有未终结、已发送或不能持久证明未发送的 force 请求；只有已终结的可证明 pre-signal 失败可按第 5 条重新确认 |
| `io` | 持久化、非阻塞 wait 或发信号失败；不转为另一种信号/启动路径 |

在严格解码后先处理已保留 ID 去重：相同 ID/digest 只返回原收据对应的 CommandAccepted（含原 accepted_revision，终结结果通过 status 读取），即使现在 revision/停止已变化或已证明未发送也不再执行；同 ID 不同 digest 拒绝。其余按上表顺序判定，首个失败决定 code。当前手动停止仅增加一个持久 `force_attempt:{receipt:CommandReceipt,not_sent:bool}|null` 标记，不随 32 条近期结果淘汰而丢失。接受时 not_sent=false，封住并发请求；只有执行路径已终结、证明未调用 signal 后，才把失败 receipt 与 not_sent=true 原子持久化并推进 revision。新确认仅在第 5 条全部成立时替换标记，旧 receipt 仍按既有近期表保留；已淘汰的旧请求按 stale revision/过期归属拒绝，绝不复活它。not_sent=false 包含 pending/sent/unknown，失败 code 不能将其清除；持久化失败保持封锁。此标记只分开请求去重与未执行资格，不建立通用重试框架，也不授予重启后的 manager 所有权。

与自动事务共用同一串行仲裁：手动 stop 先胜出时原子取消 `waiting_idle` 并绑定手动操作；自动 `stop_requested` 先提交时拒绝手动 stop/force，不偷走事务。有效手动停止期间禁止自动策略重新预约/启动，直到退出确认；仅允许匹配该停止的 force 子操作进入，不可把它排在长时间 drain 等待之后或当作第二个顶层事务。持久接受与 effect 间保留同一生命周期预约，效果前复核归属；自动引擎无 force 调用路径，`waiting_idle/stop_requested/starting/verifying/restoring`、候选停止、超时和恢复均不得产生 force。SIGKILL 不能授权候选启动或自动恢复。

### 2.4 锁顺序、请求边界与停止证据

`Gate.mu → CompletionQueue.activityMu` 是唯一新增的嵌套锁顺序，且只读取内存。Gate 锁下不持有 `MutationMu` / `DecisionRW`、不读磁盘、不等待队列、不调 snapshot producer。请求/修改进入 Gate 后立即释放其 mutex，返回一次性 lease；原业务锁、I/O、响应和 enqueue 全部完成后，再结束 lease。queue worker 不在 activityMu 内回调 Gate；原 mutation 锁顺序保持 `MutationMu → DecisionRW`。snapshot 的 ready/phase 读原子投影，不能引入 `DecisionRW → Gate.mu` 的反向等待。

业务 lease 在完成路由/鉴权等廉价拒绝后、**读取业务请求体之前**取得，覆盖 body 读取、限流、dispatch、响应写入和 completion enqueue；health/OPTIONS/只读控制不计入。所有状态变更控制回调在进入原 mutation 锁之前取 mutation lease，失败/取消也正确归还。排空只在已占 lease 为零后提交；新请求和切换用同一 Gate 原子仲裁。

成功自动退出的收据固定为 `<state>/maintenance/<operation-id>.json`，包含 version、operation ID、源 identity/build、launch fingerprint、mode、clean outcome；store close/后台 join 完成后同步写入，再释放用户/状态锁。只有匹配收据和锁/端口释放同时成立，未知停止结果才可被确认。手动 stop/restart 的 receipt mode 不得授权自动更新；无收据或 unclean 不假冒 clean。

## Task 1: 固定协议、格式兼容与共享夹具

**Files:** Create `internal/lifecycle/{types,codec}.go`、`types_test.go`；Create `internal/coreruntime/manifest.go`、`manifest_test.go`；Create `internal/{config,credentials,store,session}/format_identity.go` 与对应测试；Create `testdata/core-lifecycle/{wire,manifests}/`。

**Interfaces:** Produces `lifecycle.ParseOperationID(string)(OperationID,error)`、`ParseRevision(string)(Revision,error)`、`DecodeRequest([]byte)(Request,error)`；`coreruntime.DecodeManifest([]byte)(Manifest,error)`、`Compatible(source,target Manifest,live lifecycle.FormatSet) error`；各格式拥有者的 §2.1 导出函数。所有类型/字段采用 §2，后续任务引用，不另造近似 DTO。

- [ ] **1. 写失败测试。** `TestLifecycleWireStrict` 覆盖重复/未知键、超 64 KiB、revision=`9007199254740993` 无损往返；`TestRuntimeCompatibilityRequiresVerifiedPair` 覆盖未知格式、迁移差异、仅相同版本/API 不通过。测试使用以下固定断言：
  ```go
  r, err := lifecycle.ParseRevision("9007199254740993")
  if err != nil || r.String() != "9007199254740993" { t.Fatal("revision lost") }
  if err := coreruntime.Compatible(source, unverifiedTarget, live); err == nil { t.Fatal("unverified pair accepted") }
  ```
  `TestLifecycleWireForceStop` 固定 §2.3 的 request/accepted/error/manual_stop fixtures：必填 revision/完整 identity/停止 ID，force ID 不同于停止 ID；缺字段、null、错误 ID/枚举、额外 force/signal/PID/path 均拒绝。覆盖 eligible、34999ms 的 blocked `core_force_early`、重启后 elapsed=null/`core_not_owned`、全部规定错误及 `core_force_sent/core_force_outcome_unknown/core_restart_aborted` 命令结果；fixture 同时供 Tasks 9–11 使用，时间/所有权的行为校验归 Task 7。
  补充失败 io 且检查仍失败的 blocked、已证明 pre-signal 未执行并重新验证后的新 revision/eligible、sent/unknown 仍 blocked 的序列 fixtures，不在 wire 暴露私有 not_sent 标记。`TestLifecycleWireRevisionConflictStatus` 固定 result=null、error.code=revision_conflict、typed current_status（大 revision 无损）；拒绝缺失/null/畸形 current_status、其他 code 携带该字段、非 null result 与 error 并存，普通成功/错误原形状仍通过。
- [ ] **2. 验证红灯。** 仓库根运行 `go test ./internal/lifecycle ./internal/coreruntime -run 'TestLifecycleWire|TestRuntimeCompatibility' -count=1`；应因新增 API 未定义失败，先排除环境错误。
- [ ] **3. 实现合约。** 使用现有 jsonstrict 严格读取和标准库 crypto/rand；输出稳定脱敏错误。将 v1 hello/status（含 force_stop 能力）、预约/取消、显式 force 的 DTO/状态/错误、冲突、legacy unsupported 及 manifest 好/坏样本写入共享 fixtures，定义默认禁用策略。
- [ ] **4. 验证绿灯。** 同一命令通过，格式/协议测试不能读用户目录。检查没有新 migration 或依赖。
- [ ] **5. 提交。** `git add` 本任务文件，提交 `feat: define independent Core lifecycle contracts`。

## Task 2: completion 写入活动的一致计数

**Files:** Modify `internal/store/completion_queue.go`；Create `internal/store/completion_activity_test.go`；Reuse `completion_queue_test.go` 中 `acquireWriteLock`、store fixtures。

**Interfaces:** Consumes Task 1 的持久化状态语义；Produces `CompletionActivity{Pending int64,Degraded bool}` 和 `(*CompletionQueue).Activity() CompletionActivity`。Pending 包含已入队及 worker 已取出但未返回的任务，绝不由 `len(ch)` 计算。

- [ ] **1. 写失败测试。** `TestCompletionActivityIncludesBlockedWorker` 用现有 SQLite 写锁阻塞 Complete，待 worker 已取出后断言；另测满队列、Complete 失败、shutdown 取消和重复 shutdown：
  ```go
  if len(q.ch) != 0 || q.Activity().Pending != 1 { t.Fatal("active write disappeared") }
  // 解除写锁并确认完成后：Pending == 0；失败后 Degraded == true 且不回退。
  ```
- [ ] **2. 验证红灯。** `go test ./internal/store -run 'TestCompletionActivity' -count=1`，应因 Activity 缺失失败。
- [ ] **3. 实现 `Activity()` 与计数。** 入队计数先于任务可见；入队失败回滚；成功、丢弃、取消的终结路径恰减一次。activityMu 不跨 Store.Complete，也不在锁下调用 onDegraded。失败先 latch degraded 再使 pending 为零。
- [ ] **4. 验证绿灯。** `go test -race ./internal/store -run 'TestCompletionActivity|Test.*Queue|Test.*Complete' -count=1`；pending 不为负，既有队列语义不变。
- [ ] **5. 提交。** 提交 `feat: track pending and executing completion writes`。

## Task 3: Core 自然空闲与原子准入闸门

**Files:** Create `internal/lifecycle/gate.go`、`gate_test.go`；Modify `internal/app/{serve,configuration_control,routing_snapshot}.go`；Create `internal/app/lifecycle_admission_test.go`。

**Interfaces:** Consumes Task 2 Activity 的 adapter；Produces `NewGate(now func()time.Time,persistence func()PersistenceState,start Startup) *Gate`、`(*Gate).Enter(kind ActivityKind)(*Lease,error)`、`(*Lease).End()`、`(*Gate).TryStopIfIdle(StopIfIdleRequest)(StopResult,error)`、`(*Gate).Snapshot() GateView`、`(*Gate).Ready() bool`、`(*Gate).Phase() Phase`、`(*Gate).Activate(OperationID) error`。Data/Mutation lease 与幂等 End 在同一包定义。

- [ ] **1. 写失败测试。** `TestIdleRequiresThirtyContinuousSeconds`、`TestIdleCountsSlowBodyAndDownstream`、`TestIdleIncludesMutationsAndPersistence`、`TestIdleAdmissionRace`：
  ```go
  lease, _ := g.Enter(lifecycle.Data)
  clock.Advance(31*time.Second)
  if _, err := g.TryStopIfIdle(req); err == nil { t.Fatal("active request stopped") }
  lease.End(); clock.Advance(29*time.Second)
  if _, err := g.TryStopIfIdle(req); err == nil { t.Fatal("idle too short") }
  // 再 1 秒成功；新请求先进入则失败，停止先提交则请求拒绝且 upstream=0。
  ```
  `clock` 为 `gate_test.go` 内单调假时钟，不改系统时间；慢 body 在读 body 前设置确定性屏障，不能只测路由 inflight。
- [ ] **2. 验证红灯。** `go test ./internal/lifecycle ./internal/app -run 'TestIdle' -count=1`。
- [ ] **3. 实现 Gate 并接入。** 按 §2.4 替代 dataHandler 自有 active/draining 计数，保留 handler.drain 的资源 join 能力；所有 PUT/selection/model 修改 callback 取得 Mutation lease。更新既有 ready/core 投影，不改 session.Router 决策或目标组接口。
- [ ] **4. 验证绿灯。** `go test -race ./internal/lifecycle ./internal/app -run 'TestIdle|TestDataHandler|TestServe.*Events|TestC8' -count=1`；验证只读 SSE/health 不重置、时钟校正不提前、完整响应结束才 End，无新增反向锁。
- [ ] **5. 提交。** 提交 `feat: coordinate natural idle and request admission`。

## Task 4: 维护 API、受控启动与退出收据

**Files:** Create `internal/control/{lifecycle,lifecycle_test}.go`、`internal/app/{serve_lifecycle,lifecycle_receipt}.go`、`lifecycle_control_test.go`、`lifecycle_receipt_test.go`；Modify `internal/control/{core,snapshot}.go`、`internal/app/{serve,run}.go`。

**Interfaces:** Consumes Gate/DTO；Produces `control.WithLifecycle(http.Handler,LifecycleAPI) http.Handler`，`LifecycleAPI` 含 `Get func()lifecycle.CoreLifecycle`、`StopIfIdle func(lifecycle.StopIfIdleRequest)(lifecycle.StopResult,error)`、`Activate func(lifecycle.OperationID)error`；app 的 `writeMaintenanceReceipt(state string,r lifecycle.ExitReceipt) error` 与 `serve --await-activation`。启动时组合实际 executable raw hash、嵌入的 Version/Commit、Task 1 格式身份与 GateView；没有可验证 runtime manifest 时不声称 release 配对已验证。供后续 manager 使用 §2.2 三个路径。

- [ ] **1. 写失败测试。** `TestLifecycleControlBoundary`、`TestCandidateRequiresActivation`、`TestIdleExitWritesReceiptBeforeUnlock`、`TestReceiptWriteFailureCannotAuthorizeRestart`：
  ```go
  // 同一夹具分别走 control/data 端口与 token、Host/Origin 组合。
  if idleResponse.StatusCode != 202 || postCommitDispatches != 0 { t.Fatal("idle stop boundary") }
  if activeBeforeActivation || activatedWithWrongID { t.Fatal("candidate served early") }
  if lockReleasedBeforeReceiptSync { t.Fatal("exit proof reordered") }
  ```
  同 ID 重发幂等、不同 ID 冲突、响应丢失、4 KiB 限制、query/encoded 路径拒绝都在本任务测试固定。
- [ ] **2. 验证红灯。** `go test ./internal/control ./internal/app -run 'TestLifecycleControl|TestCandidate|TestIdleExit|TestReceipt' -count=1`。
- [ ] **3. 实现专用维护路径。** body 严格解码后才调用 Gate；提交停止后再发布 draining/关闭停止通道，不在 Gate 锁下生成快照。自动路径不使用 30 秒取消请求的逻辑，按既有顺序 join 背景/handler/queue/store，再写收据、释放锁。手动路径保留原 grace；待激活候选禁止数据与可变控制，取消/停止它不能放行业务。
- [ ] **4. 验证绿灯。** 上述命令加 `-race`；再运行 `go test ./internal/app -run 'TestC8|Test.*Shutdown|TestServe' -count=1`。长流超过旧 30 秒不被自动预约取消；收据失败无 clean 证明。
- [ ] **5. 提交。** 提交 `feat: expose atomic idle stop and guarded Core activation`。

## Task 5: 私有运行目录、来源验证与 bootstrap

**Files:** Create `internal/coreruntime/{stage,macho_digest,provenance_darwin}.go`、对应测试及 `provenance_other.go` unsupported 分支；Create `internal/platform/runtime_{paths,unix,windows}.go`、`runtime_paths_test.go`；Create `internal/app/supervise.go`；Modify `internal/app/run.go`。

**Interfaces:** Produces `coreruntime.Stage(ctx context.Context,source AppSource,paths platform.RuntimePaths,trust TrustPolicy)(Candidate,error)`、`StageCustom(ctx context.Context,source string,paths platform.RuntimePaths)(Candidate,error)`、`VerifyCandidate(Candidate) error`；`platform.ResolveRuntimePaths(home,testRoot string)(RuntimePaths,error)`、`AcquireManagerLock(RuntimePaths)(func()error,error)`。内部 CLI 为 `router supervise bootstrap --source-app <canonical-app>`、`router supervise describe`、`router supervise register-custom --settings-file <native-captured-private-settings>`；分别输出有界 Candidate、当前 Build/FormatSet、custom Candidate JSON，均不启动 Core。

- [ ] **1. 写失败测试。** `TestStageImmutableSignedBytes`、`TestStageRejectsChangedSourceAndUnsafePaths`、`TestRuntimePathsArePrivateAndIsolated`：
  ```go
  if got.Build.BinarySHA256 != rawHash || got.Build.CodeSHA256 != codeHash { t.Fatal("digest identity mixed") }
  if strings.HasPrefix(got.Path, sourceApp) || replacedRunningVersion { t.Fatal("mutable runtime") }
  // 中文/空格成功；符号链接/权限不符/来源换文件/磁盘满不发布半成品。
  ```
- [ ] **2. 验证红灯。** `go test ./internal/coreruntime ./internal/platform ./internal/app -run 'TestStage|TestRuntimePaths|TestSuperviseBootstrap' -count=1`。
- [ ] **3. 实现可信 staging。** 对实际 App 校验 Bundle ID、Team 与既有发行签名/清单，严格读取 AppRuntimeContract，使用稳定文件句柄计算 code/raw 两类 hash，复制到独占目录后复核、fsync、rename 并同步父目录。用现有 `release-build.json` 的已签 App 资源证明 code 身份，raw hash 本地计算后写 runtime manifest，避免往签名后二进制中写自 hash。锁/临时文件拒绝 symlink；日志 5 MB × 3，错误不包含源文件内容。
  `coreruntime.CodeSHA256(io.ReaderAt)(string,error)` 在 macho_digest.go 对齐现有 Python `code_sha256`，共用有/无签名 Mach-O golden fixtures；不让签名 load-command 处理的差异绕过来源校验。
  bootstrap 解决“尚无管理器”的种子问题：临时运行内置可信 router 完成同一 Stage 后立即退出；Rust 只启动它输出并重新验证过的版本副本。已有 manager 的 prepare 调同一 Stage，不维护第二份复制算法。describe 不读取用户数据；register-custom 只读取 native 从显式设置捕获、验证属主/权限和修订的 settings 文件，取其中既有 router_path，安全复制后标记 auto_eligible=false；不接受任意 argv、不给 custom 升级为正式签名信任。设置修订与 manager expected revision 均匹配后才提交 configure_target，失败保留旧目标。测试 root 参数仅在测试模式且通过隔离检查时接受。
- [ ] **4. 验证绿灯。** 同一命令通过；跨编译使用以下独占输出，不修改现有 CLI 支持范围：
  ```bash
  task_windows_build_dir=$(mktemp -d)
  GOOS=windows GOARCH=amd64 go build -o "$task_windows_build_dir/router.exe" ./cmd/router
  ```
- [ ] **5. 提交。** 提交 `feat: stage immutable private Core runtime versions`。

## Task 6: 持久 journal 与可恢复状态机

**Files:** Create `internal/supervisor/{journal,state}.go`、`journal_test.go`、`state_test.go`、`testdata/`。

**Interfaces:** Consumes Candidate/Identity/Revision/ExitReceipt；Produces `JournalStore.Load()(Journal,error)`、`Save(expected Revision,next Journal) error`、`Reduce(Journal,Event)(Journal,[]Effect,error)`。状态用规格的 waiting_idle/stop_requested/starting/verifying/completed/failed/restoring/restored/cancelled，不另造会自动复活 Core 的状态。

- [ ] **1. 写失败测试。** `TestJournalAtomicFailure`、`TestReducerRejectsStaleCancelAndTargetReplacement`、`TestRecoveryRequiresExactExitReceipt`：
  ```go
  if next.Job.Target != old.Job.Target && !explicitReplacement { t.Fatal("candidate silently changed") }
  if startEffect && (!receiptMatches || !locksReleased || foreignOwner) { t.Fatal("unsafe recovery") }
  if startEffectAfterUserStop { t.Fatal("user-stopped Core resurrected") }
  ```
  磁盘满/rename/fsync 失败、未知 journal 版本/损坏、源手动退出、PID 复用、已激活回复丢失都写表驱动事件序列。
  `TestRecoveryNeverReplaysForce` 在 force 意图提交前/后、未发送证明提交前/后、signal 后结果写入前注入崩溃：不重放信号，不恢复 Child/单调起点，不续跑已中止的手动 restart；已持久的归属/force_attempt 只用于诊断和去重，即使 not_sent=true 也不能在重启后恢复资格。证明写失败不得开放新 force。
- [ ] **2. 验证红灯。** `go test ./internal/supervisor -run 'TestJournal|TestReducer|TestRecovery' -count=1`。
- [ ] **3. 实现 journal/reducer。** 变更先持久化再承认/执行 effect；记录精确 source/target/fingerprint、auto policy/skipped candidate 和上一版本。状态无效保留原文件并 fail closed，不创建新配置。实现“一次恢复”计数及激活边界，纯 reducer 不做 I/O。
  同一 journal 保存当前手动停止的原命令种类/ID、Core identity、§2.3 的 force_attempt 与 restart 后续动作已中止事实；force 接受和中止后续动作原子提交，记录未发送证明不得撤销该中止。live Child、温和信号成功证明与单调起点只在本 manager 内存中持有，绝不从 journal 恢复；40 秒 timeout 不删除仍活跃的手动停止归属。
- [ ] **4. 验证绿灯。** 同一命令加 `-race`。共享 crash 矩阵列出 journal 每次提交前/后和每个外部 effect 前/后，预期只能准确继续或暂停。
- [ ] **5. 提交。** 提交 `feat: persist Core update transactions and recovery intent`。

## Task 7: 独立管理进程与有界私有 IPC

**Files:** Create `internal/supervisor/{server_unix,peer_darwin,peer_linux,process_unix}.go`、`server_windows.go`、`process_windows.go`、`server_test.go`、`process_test.go`；Modify `internal/app/{supervise,run,instance}.go`。非目标 Unix 的 peer 分支明确 unsupported，不使用 Linux 专有 API 冒称全部 Unix 支持。

**Interfaces:** Consumes Task 6 store/reducer 与 §2.3 force 契约；Produces `supervisor.Run(ctx context.Context,opts Options) error`、`Server.Handle(ctx context.Context,req lifecycle.Request) lifecycle.Reply`、`ProcessHost.Start(ctx context.Context,spec LaunchSpec)(ChildIdentity,error)`、`Observe(ctx context.Context)(Observation,error)`、仅供已仲裁手动操作使用的 `ProcessHost.ForceStop(expected lifecycle.Identity,stopID lifecycle.OperationID)(notSent bool,err error)`。后者从自己保有的停止绑定取得 Child，不能接受裸 PID/任意 signal 参数或被自动引擎调用；notSent 仅在发信号路径未调用且已终结返回错误时为 true，调用 signal 后无论成功/错误或不明都为 false，不能由 err!=nil 推断。内部 CLI `router supervise run` 只从已验证版本目录启动。

- [ ] **1. 写失败测试。** `TestManagerSingleOwnerAndPeerBoundary`、`TestDetachedCoreSurvivesParentExit`、`TestManagerSerializesTargetAndTools`、`TestManagerHandoffPreservesCoreAndRejectsBusy`：
  ```go
  if managersForRoot != 1 || coresForRoot > 1 { t.Fatal("duplicate owner") }
  if corePIDBefore != corePIDAfterParentExit || !streamStillOpen { t.Fatal("parent owns Core lifetime") }
  if unvalidatedArgvAccepted || foreignUIDAccepted { t.Fatal("IPC boundary") }
  ```
  帧超限、截断/超时、重复 mutation、错误 UID、已有活 socket、陈旧 socket 替换竞争、3 秒响应 deadline 均应有确定结果。
  `TestManagerForceStopRequiresCurrentOwnedManualStop` 断言：无温和停止起点拒绝；34999ms 返回 `core_force_early`；35000ms 仅 status 不产生 signal，显式匹配请求才产生一次 SIGKILL；外部/未知实例、错误/过期停止 ID、不同 started_at、manager 重启/交接丢失 Child 均不 signal。覆盖 HTTP 已断但原 Child 绑定仍可证明、40 秒 timeout 后仍可显式 force，以及 restart 后续启动/恢复计数为零。
  `TestManagerForceStopDedupAndRecheck` 覆盖同 ID/digest 重放（即使 revision 已推进）、同 ID 改 payload、pending/sent/unknown 时另一 force ID、淘汰近期 receipt 但保留 force_attempt、stale revision 和 effect 前 Child 自行退出/reap/出现异主/try_wait 失败；断言前置拒绝路径 signal=0、有效重复 signal 总数=1，且不可从旧 PID 重建句柄。持久接受失败不 ACK/不 signal；signal 调用失败记录 io 且 not_sent=false，不补发或续跑 restart。用可控时钟/屏障，不真的等待 35 秒。
  `TestManagerForceStopRetryOnlyAfterProvenNonExecution`：接受后注入 pre-signal try_wait/check 错误，signal 调用数=0、失败 receipt/not_sent=true 持久化、revision 推进；检查仍失败时 blocked，修复后同一 Child/停止重新验证才 eligible，不自动发送。同 ID/digest 只返回原收据，旧 revision 拒绝；新 ID+新 revision+完整确认的同一目标才可接受，之后 signal 总数=1。不重置温和停止起点；证明写失败、signal 已调用、结果未知、换 Child/停止/manager 均不可重试；新 stop/restart 仍 busy。另断言普通 stop wait/check 错误与已接受 force 的未发送失败均不续跑 pending restart，之后 force 成功/旧 Child 退出也不恢复启动。
  `TestManagerRevisionConflictReturnsCurrentStatus` 对 force 及既有变更验证拒绝时返回同一仲裁视图的 typed current_status、result=null、不执行 effect；无需另发 status 才能取得冲突状态。
- [ ] **2. 验证红灯。** `go test ./internal/supervisor ./internal/app -run 'TestManager|TestDetached|TestSupervise' -count=1`。
- [ ] **3. 实现 run/IPC/process。** 串行操作预约但等待空闲不占住“取消/状态”命令；阻塞 I/O 不持 journal mutex。stdio 为 null/文件、独立进程组，manager 退出/被杀不 signal Core。按 §2.3 实现 force_stop：仅当前手动停止的匹配子操作可穿过 drain 等待的 busy 门槛，持久接受后 ACK 不超过 3 秒；同一 Child 锁下非阻塞 try_wait/核对/信号，无并发 reaper 的 PID 复用窗口。保留原 35 秒限制、30 秒排空、40 秒客户端等待及中断日志；信号成功不冒充退出成功。管理器 Core/任务均无时可退出，无 crash 自动重启循环。
  测试模式按显式隔离 runtime root 发布 test=true 实例并持该 root 的测试单实例锁，不读取正式 instance.json；不同测试 root 可并存，同 root 不重复，保留既有普通测试 Core 语义。
- [ ] **4. 验证绿灯。** 同一命令加 `-race`；真实子进程测试关闭父 stdin/GUI launcher、正常退出与异常结束，验证持续请求且无管道依赖。fixture cleanup 只处理自己创建的子进程与根目录。
- [ ] **5. 提交。** 提交 `feat: run an independent private Core supervisor`。

## Task 8: 空闲更新执行器、激活与故障对账

**Files:** Create `internal/supervisor/{core_client,engine}.go`、`core_client_test.go`、`engine_test.go`、`crash_recovery_test.go`；Modify server 对应 action dispatch。

**Interfaces:** Consumes Tasks 4–7；Produces `CoreClient.Lifecycle/StopIfIdle/Activate/Shutdown` typed methods、`Engine.Step(ctx context.Context,now time.Time) error`、`Engine.Reconcile(ctx context.Context) error`。效果执行必须回写 Task 6 reducer；client 固定 loopback、no proxy/redirect、3 秒单次 deadline。

- [ ] **1. 写失败测试。** `TestEngineNaturalIdleNeverDrainsBusyCore`、`TestEngineActivationAndSingleRestore`、`TestEngineCrashMatrix`、`TestPolicySkipSurvivesGuiReopen`：
  ```go
  if busyCoreShutdownCalls != 0 || pollInterval < time.Second { t.Fatal("forced or excessive polling") }
  if candidateDispatchesBeforeActivate != 0 || restoreAttempts > 1 { t.Fatal("activation boundary") }
  if skippedCandidateWasRescheduled || cancelledJobWasStarted { t.Fatal("policy lost") }
  ```
  覆盖等待中候选损坏/消失、启动参数或格式变化、控制断连、旧版停住、新版验证超时、候选无法退出、旧版恢复失败、激活回复丢失与激活后崩溃。
  `TestEngineNeverForcesAutomaticTransactions` 对自然空闲更新/候选退出/恢复的每个阶段及超过 35/40 秒的等待断言 force signal=0。设置手动 stop 与自动提交的双向屏障：手动先赢则取消 waiting_idle、禁止策略重建预约；自动先提交则迟到请求返回 `revision_conflict`，即使显式重读后以新 revision 提交也返回 `transaction_busy`。用自动 job ID 伪造 force 不能获得手动停止归属；任何强制退出不授权自动启动/恢复。
- [ ] **2. 验证红灯。** `go test ./internal/supervisor -run 'TestEngine|TestPolicy' -count=1`。
- [ ] **3. 实现执行顺序。** 每秒最多一次原子尝试；409 回等待。停止前再次验证候选、兼容配对、source fingerprint；收据与锁/端口同时满足后才启动。候选 30 秒检查不发模型请求；验证后激活并对账，未激活失败且兼容才恢复一次。超时不强杀，unknown/foreign owner 暂停。manual stop/restart 与预约串行，手动优先取消等待预约；legacy 缺能力仅保留 C8 已有在线手动控制，不能用快照轮询假造 idle。
- [ ] **4. 验证绿灯。** `go test -race ./internal/supervisor -count=1`；crash matrix 全部有预期，收到相同请求 ID 不发第二个业务 effect；启用自动策略仅对本地已验证配对生效。
- [ ] **5. 提交。** 提交 `feat: execute and reconcile idle Core upgrades`。

## Task 9: Rust 管理适配与 GUI 退出解耦

**Files:** Create `apps/gui/src-tauri/src/manager/{mod,client,bootstrap,tests}.rs`；Modify `core.rs`、`core/tests.rs`、`services.rs`、`settings.rs`、`paths.rs`、`error.rs`、`main.rs`、`tray.rs`、`build.rs`、`capabilities/main.json` 和生成权限。

**Interfaces:** Consumes IPC v1 fixtures（含 force_stop/ManualStopStatus）；Produces `ManagerClient::call(&Request)->Result<Reply,Code>`、typed Tauri `manager_status` / `manager_action` 与 `manager-state` 事件。现有 core_start/core_stop/core_manage 和 CoreState 成为同一 manager 事实的适配层，迁移期不保留第二套 Owned 子进程启动器。Rust/TS 共用形状 `ForceStopTarget{expected_revision:Revision,expected_core:Identity,stop_operation_id:OperationID}` 保存确认时的绑定；core_stop 兼容入口增加 `force_target:Option<ForceStopTarget>`，force=true 时缺它返回 `invalid_request`，只翻译为同一 force_stop 请求，禁止自行查询“最新目标”补齐或本地发信号。

- [ ] **1. 写失败测试。** `manager_wire_revision_roundtrip`、`normal_quit_never_stops_managed_core`、`stop_and_quit_is_explicit`、`manager_target_reservation_is_cross_gui`、`legacy_core_never_enables_idle_upgrade`：
  ```rust
  assert_eq!(reply.revision.as_str(), "9007199254740993");
  assert_eq!(normal_quit_requests, Vec::<Request>::new());
  assert_eq!(spawn_count_for_occupied_or_uncertain_instance, 0);
  // 只有 stop-and-quit 发 stop；父进程退出不发 signal、不取消预约。
  ```
  `manager_force_stop_preserves_binding_and_errors` 读取 Task 1 fixtures，断言确认携带完整 revision/identity/stop ID，保持各错误 code；旧 bool-only force 调用拒绝，缺 capability/断连/重启不 fallback、不 spawn。`manager_late_force_never_retargets` 断言陈旧确认/回复不绑定新 Core 或新停止；原 Rust `force_only_after_35_seconds_and_only_on_explicit_call` 的进程门槛移由 Task 7 验证，这里只验证同一受保护 IPC，无 GUI Child 残留。
  增加 `manager_force_retry_requires_new_confirmation`：failed/io 或 eligible 状态不触发 native 重发；仅新显式调用透传新 ID/确认 revision 和同一目标，sent/unknown 不得降格为未发送。`manager_revision_conflict_preserves_current_status` 读取冲突 fixtures，保留 typed error.current_status 和 result=null，不压成 code-only 错误、不替代为额外 status 请求，拒绝不合法字段组合。
- [ ] **2. 验证红灯。** `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml manager -- --test-threads=1`，以及现有 core 生命周期测试的新增断言；失败须是缺能力而非工具链环境。
- [ ] **3. 实现 native 接缝。** bootstrap 调固定内置命令、重新校验输出版本副本、spawn supervise run；普通退出清理 GUI control/SSE 后立即退出，移除 Exit 中自动 stop 与等待 owned child 的门槛；明确停止并退出提交 manager 操作，等结果展示成功/失败。用 spawn_blocking 包装有界 Unix I/O，不持 SettingsStore mutex 跨 IPC。configure_target/run_tool 与 settings 旧 JSON 的默认/兼容读取保留；已有 manager 协商支持则复用，不支持保留 Core，只有无事务时才安全 handoff 管理锁。
  monitor 统一产生兼容 CoreState 与 ManagerStatus，断连只标未知；CoreOwnership 对后台运行实例也保护路径，不能因 owned_pid 消失开放修改。manager 的 launch_target 是跨 GUI 权威，原 GUI JSON 是兼容缓存；configure 确认后缓存写失败须报告并从权威重读，不能自动用旧缓存撤销已提交目标。custom 注册读取 native 临时私有设置快照（绑定原设置修订与 manager expected_revision），不先覆盖共享设置；描述/注册工具不会启动业务 Core。只读 integrate_print 从已捕获版本和路径执行，保留原输出界限及过期结果保护。停止日志/force 按 §2.3 迁到 manager；任意来源 Core 保留已验证的温和手动停止/重启，不因此获得 force 所有权。native 保持 code 脱敏透传，manager 拒绝仍保留在 typed Reply 内（含 revision_conflict 的 error.current_status），不压成传输层 Code；超时只查询原命令结果、不另发新 force。普通退出与停止并退出都不自动 force。
- [ ] **4. 验证绿灯。** `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml -- --test-threads=1`；新增发布权限不含 debug probe，不把原有 debug 权限文件改动夹带提交。Rust/Go fixture 编码一致，socket 连接失败不自动启动第二个 Core。
- [ ] **5. 提交。** 提交 `feat: detach GUI lifecycle from managed Core`。

## Task 10: Vue 严格状态客户端与预约控制

**Files:** Create `apps/gui/src/transport/manager.ts`、`apps/gui/src/composables/useManagedCore.ts`、`apps/gui/tests/{managed-core,manager-wire}.test.ts`；Modify `apps/gui/src/composables/{useCore,useConnection}.ts`、`apps/gui/src/transport/safe-code.ts`、`apps/gui/src/control/api/{decode,client,events}.ts`、`apps/gui/src/control/state/connection.ts`、`apps/gui/tests/control/{v3,api,connection}.test.ts`、`apps/gui/tests/fake-core.ts` 及已有 core/settings 适配测试。

**Interfaces:** Consumes manager_status/manager_action/manager-state；Produces `decodeManagerStatus(value:unknown):ManagerStatus`、`useManagedCore(deps:ManagedCoreDeps):ManagedCoreController`。`ManagedCoreDeps` 含 typed invoke、`listen(receive:(status:ManagerStatus)=>void):Promise<()=>void>`、`reconnect():void`；Controller 提供响应式 status/busy/message 及 `prepare():Promise<void>`、`schedule(candidateId:string):Promise<void>`、`cancel(operationId:string):Promise<void>`、`setAuto(enabled:boolean):Promise<void>`、`stop(confirmedInflight:number|null):Promise<void>`、`restart(confirmedInflight:number|null):Promise<void>`、`updateNow(candidateId:string,confirmedInflight:number|null):Promise<void>`。动作携带内部捕获的 revision/identity/candidate，新 operation ID 用 Web Crypto 16 随机字节 hex。

Controller 另提供 `forceStop(target:ForceStopTarget):Promise<void>`，类型引用 Task 9 的确认绑定，使用新请求 ID，不刷新/替换 target 后重发。仅 manager 的 fresh manual_stop.force=eligible 且用户明确确认可调用；当前手动停止的等待不等于禁止其匹配 force 子操作，其他 busy 变更仍拒绝。提交即消耗本次确认，收到 accepted 只跟踪原 receipt、不把它当已停止；已接受的尝试仅在已证明未发送、重新验证后的 eligible 才可重新开放完整确认，捕获新 revision/新 force ID，不能复用旧确认或仅凭 failed/io 解禁。manager 断连、迟到状态或实例/停止归属改变即禁用旧确认。safe-code 纳入 §2.3 错误/结果，不把明确的 `core_not_owned/core_force_early` 等折叠成未知错误。

另产生 `CoreCompatibilityPolicy` tagged union（same_build / verified_contract）与 `checkCoreCompatibility(actual:CoreBuild,identity:CoreIdentity,policy:CoreCompatibilityPolicy):"match"|"compatible"|"unverified"`。verified_contract 只来自新鲜 native/manager 对同一实例和 build 的验证；绑定 PID/started_at/version/commit、受支持 ControlContract。保留原 `checkCoreBuild` 供严格同构建调用者，不把实际 Core 的 build 自己填成 expectedBuild 绕过检查。ConnectionDeps 增加兼容策略 getter，REST 和 SSE 解码都使用它。

- [ ] **1. 写失败测试。** `rejects unknown manager payloads`、`keeps large revisions and discards late replies`、`cancel never retargets another job`、`unmount does not cancel supervisor work`，以及 v3/connection 测试 `connects new GUI to verified compatible older Core over REST and SSE` / `rejects guessed v3 or changed instance contracts`：
  ```ts
  expect(decodeManagerStatus(largeRevisionFixture).revision).toBe("9007199254740993");
  expect(controller.status.value.job?.id).toBe(newerJob.id);
  expect(calls.some(c => c.method === "cancel_idle_restart")).toBe(false); // unmount 场景
  expect(checkCoreCompatibility(oldBuild, verifiedIdentity, compatiblePolicy)).toBe("compatible");
  ```
  增加 `force keeps the confirmed revision identity and stop id`、`force is never timer driven or automatically retried against fresh state`：共享 fixtures 严格解码；Core HTTP 断开但 manager 提供有效绑定可保留诊断操作，manager 断开则不可授权；重开 GUI、重复点击、late reply、换实例/停止、40 秒 timeout 均不自动发送或换目标。`force retry consumes a fresh explicit confirmation` 覆盖 failed/io→重新验证 eligible 不增加调用数，仅新完整确认增加一次新 ID/新 revision、同一 identity/stop ID 的请求；pending/sent/unknown、旧确认及旧 eligible 回复都不能解禁。`revision conflict carries typed current status without replay` 使用 Task 1 正反 fixtures，保留大 revision、丢弃迟到状态、不自动重提变更、不把 error 状态当成功 result。
- [ ] **2. 验证红灯。** 在 `apps/gui` 运行 `bunx vitest run tests/managed-core.test.ts tests/manager-wire.test.ts --maxWorkers=1`。
- [ ] **3. 实现 composable/适配。** 先订阅后取 sticky 状态，按精确 revision/身份去旧结果；一次 manager 事实流，不为 WebView 增加空闲计时器。现有 useCore 的手动确认、路径锁定和通知通道接到同一状态；缺 capability/不可验证/legacy 时禁用更新并解释。取消一次与关闭自动策略的不同效果由 server 决定，浏览器不私存第二份自动策略。
  更新 fetchSnapshot、streamSnapshots 和 connection controller 的兼容策略通路，继续严格验证完整快照/事件形状、epoch/sequence 和支持的能力。实例/构建变化使旧策略失效并触发新 generation，不能沿用旧许可。旧 Core 无法证明协议兼容时保留 Core 页诊断与已验证手动管理，不开放业务配置页面的未知契约。
- [ ] **4. 验证绿灯。** 同一命令通过，再 `bun run check`；继续使用既有配置/路由 SSE，不新增第二条业务 SSE，不改 TUI/Core 控制协议假设。
- [ ] **5. 提交。** 提交 `feat: expose managed Core update state to the GUI`。

## Task 11: Core 服务界面与顶部直接入口

**Files:** Create `apps/gui/src/components/{CoreService,CoreDiagnostics}.vue`、`apps/gui/tests/{core-service-ui,core-header-navigation}.test.ts`；Modify `apps/gui/src/pages/Services.vue`、`apps/gui/src/App.vue`、`apps/gui/src/{workspace,workspace-theme}.css`、`apps/gui/tests/{c8-services,pages}.test.ts` 和 `apps/gui/src/dev/{g1-probe,g2-probe,c3-probe,c4-probe}.js` 中依赖旧顶部定位的接缝，不改其它探针场景。

**Interfaces:** Consumes Task 10 controller 与既有 services/connection 投影；Produces `CoreService` 的运行/更新/退出区域，`CoreDiagnostics` 的连接/版本/快照/迁移/force/日志操作区，以及两个都指向 `page='服务'` 的入口。诊断动作继续调用既有受保护 callback；force callback 只调用 `controller.forceStop(confirmedTarget)`，不保留 bool-only/native kill 旁路，不建立第二个管理页面。

- [ ] **1. 写失败测试。** `header navigates directly without disclosure`、`offline header still opens diagnostics`、`navigation preserves pending upgrade`、`shows running and available Core separately`、`keeps all previous diagnostic actions`：
  ```ts
  expect(wrapper.find("header details.connection-details").exists()).toBe(false);
  await wrapper.get("[data-core-entry]").trigger("click");
  expect(wrapper.find("[data-core-service]").exists()).toBe(true);
  expect(manager.calls.filter(c => c.method === "cancel_idle_restart")).toHaveLength(0);
  ```
  断连/停止/incompatible、键盘 Enter、modal/路由编辑/设置保存的导航保护、晚到 snapshot、重复进入、左下原入口都要覆盖。
  `force requires manager eligibility and explicit confirmation` 覆盖 34999ms 禁用、35000ms eligible 仍须确认并捕获 ForceStopTarget、确认取消无请求、过期确认不重定向、ACK 不显示已退出；manager 重启/外部 Core/自动更新恢复均显示具体不可用原因。只读查看诊断不触发 force，断开 Core HTTP 不遮住仍被 manager 证明有效的手动 force；manager 未知时不凭本地计时解禁。
  `force pre-signal failure permits only a newly confirmed attempt` 使用 Task 1 序列：检查失败显示原因且禁用，重新验证 eligible 后可重新打开完整中断确认，取消/状态更新/重复点击不发请求；确认才发送新 ID/新 revision、同一目标。sent/unknown 保持禁用，io 本身不显示“未发送”。若源操作为 restart，确认中说明“强制结束请求一经接受，本次重启即取消；之后须另行启动”；未发送失败和后续重试均保持 restart aborted，不暗示恢复自动启动。
- [ ] **2. 验证红灯。** `bunx vitest run tests/core-service-ui.test.ts tests/core-header-navigation.test.ts --maxWorkers=1`（cwd `apps/gui`）。
- [ ] **3. 实现已批准 UI。** 保留 Services 的五个顶层服务区，将首个 Core article 委托 CoreService：运行版本/提交、随 App 提供版本、更新状态与最近结果分开；“重启当前版本…”与“立即更新…”含义明确。预约后仍显示旧版运行中，更新区显示“等待自然空闲”及取消；倒计时只投影 server idle_ms。有请求时不显示正在停止。自动预约默认关；停止、立即重启/更新保留确认和可能中断文案。
  删除顶部 details 与重复控制，Core 状态做原生 button；点击共享 `openCoreServices()` 导航并在 nextTick 后定位 Core heading，不重挂已存在的 controller。把原顶部所有诊断操作迁入 CoreDiagnostics，错误 banner 改“前往 Core 查看详情”。普通退出与“停止 Core 并退出…”入口放 Core 区，原生菜单语义与 Task 9 一致。诊断不可达不能由“无连接所以禁用按钮”造成。
  App 原 buildLabel 改用同一兼容策略，已验证的不同版 Core 显示版本差异与可用更新，不再由 computed 中的严格版本异常使界面失败。
- [ ] **4. 验证绿灯。** 上述测试及 `bun run check`、`bun run build`。用浏览器验证 320/640/1000px、浅/深色、键盘路径与 modal；真实页面截图记录，不能把 inline 草案截图当产品验证。只修本任务变化引起的布局，不重做其它服务区。
- [ ] **5. 提交。** 提交 `feat: centralize Core management behind direct status navigation`。

## Task 12: 独立进程、替换 App 与崩溃的隔离 native 验证

**Files:** Create `tests/integration/core_lifecycle_test.go`、`scripts/release/tests/test_live_core_upgrade.py`、`internal/coreruntime/provenance_fixture.go`（仅 lifecyclefixture build tag）、GUI debug 专用 `apps/gui/src-tauri/src/lifecycle_probe.rs`、`apps/gui/src/dev/lifecycle-probe.js`、`docs/evidence/independent-core-lifecycle/README.md`；Modify probe 注册但不开放 release 权限。

**Interfaces:** Consumes 前述真实二进制、IPC 和 Core API；Produces 独占 fixture evidence，记录 GUI/manager/Core PID、构建、目录、请求 ID、每个上游 dispatch 次数、步骤结果和未跑项，无令牌/请求内容。

- [ ] **1. 写验收断言。** 测试 `TestIndependentCoreLifecycle` 与 Python `LiveCoreUpgradeTests` 固定两次构建 A/B、一个延迟 fake upstream 和中文/空格 App 路径：
  ```python
  self.assertEqual(core_pid_before_gui_exit, core_pid_during_bundle_replace)
  self.assertEqual(upstream_dispatch_count, 1)
  self.assertFalse(old_stream_interrupted)
  self.assertEqual(core_build_after_activation, target_build)
  self.assertTrue(all_events_under_owned_fixture_root)
  ```
- [ ] **2. 先跑新验收确认覆盖缺口。** `go test ./tests/integration -run TestIndependentCoreLifecycle -count=1`；`python3 -m unittest scripts.release.tests.test_live_core_upgrade -v`。若前述任务已实现导致直接通过，仍检查断言确实走真实进程，不为制造红灯修改产品。
- [ ] **3. 完成验收夹具接线。** 用隔离 HOME/runtime/config/state 和 test instance registry 启动实际 GUI、supervisor、Core；正常退出和异常结束 GUI；替换试验 App；新版 GUI 连旧 Core；预约后退出 GUI；长流超过 30 秒与持续间歇请求；自然空闲后激活 B。注入 manager crash/reply loss、候选失败与一次恢复、用户主动 stop、foreign identity 和两个 GUI 竞争，逐项映射 Task 6 矩阵。夹具超时只清理明确归自己拥有的子进程，产品自动路径不得借用测试清理 SIGKILL。
  本任务在临时 App 中使用真实编译的 A/B 和明确的 fixture AppRuntimeContract，先验证 A/B 数据配对，再启用该夹具的更新测试；不依赖 Task 13 尚未接入的正式包元数据。Go 二进制用 `-tags lifecyclefixture`，配合 Rust debug probe、`ROUTER_TEST_INSTANCE=1` 与经过校验的 trial root 才允许 fixture 信任；所有状态带 test=true。普通发行构建不包含此 verifier/探针，supervise describe 标明构建模式，Task 13 必须拒绝 fixture 信任产物，不能仅靠任意环境变量打开正式包的信任例外。
- [ ] **4. 验证结果。** 上述两条命令通过；受支持 macOS 的实际 build/arch、原流完成、预约结果持久、单实例锁、无真实 provider 请求逐项记入 evidence。跑过终端 launcher 不等于 GUI native 退出验证，缺项保持 NOT_RUN。
- [ ] **5. 提交。** 提交 `test: verify independent Core lifecycle across App replacement`。

## Task 13: 发行身份、兼容配对与完整交付验证

**Files:** Create `scripts/release/runtime_manifest.py`、`scripts/release/tests/test_runtime_manifest.py`；Modify `scripts/release/{build_macos,archive,signing,smoke}.py` 及 `scripts/release/tests/{test_archive,test_signing,test_smoke,test_upgrade}.py`；Modify `README.md`、`apps/gui/README.md`、上述 evidence；如存在独立升级文档，更新其拥有文件，不改变发布权限/策略。

**Interfaces:** Consumes manifest/Stage、native evidence；Produces `write_runtime_contract(app:Path,identity)->dict`、`inspect_runtime_contract(app:Path)->dict`、`smoke_live_core_upgrade(old_app:Path,candidate_app:Path,work:Path)->dict`。正式发行清单包含维护/manager 能力、格式集合和已验证来源配对；App 内仍是同次构建 GUI/Core。

- [ ] **1. 写失败测试。** `RuntimeManifestTests`、`test_signed_copy_preserves_identity`、`test_unverified_pair_keeps_old_core`、`test_first_migration_requires_normal_stop`：
  ```python
  self.assertNotEqual(code_digest, signed_file_digest)  # 签名 fixture
  self.assertEqual(staged_file_digest, signed_file_digest)
  self.assertFalse(unverified_pair_auto_eligible)
  self.assertFalse(legacy_core_idle_upgrade_enabled)
  ```
  同一 SemVer 的不同字节、最终包签名/Team/架构不符、版本文件丢失、缺配对 evidence 均不得放行。
- [ ] **2. 验证红灯。** `python3 -m unittest scripts.release.tests.test_runtime_manifest scripts.release.tests.test_live_core_upgrade -v`，应暴露未接入的打包/升级 contract。
- [ ] **3. 接入发行与说明。** build 阶段从 supervise describe 生成 §2.1 的 AppRuntimeContract，在签 App 外壳前完成格式/能力资源；正式签名后不再改 App。Stage 的 raw digest 来自最终签名文件，既有代码摘要校验保持；签名包检查拒绝 fixture build/tag/verifier。增加“Core 仍运行时覆盖 App”的新 smoke；保留旧包/首次迁移正常停止测试，不能直接删除 `upgrade_core_running` 的旧前提而跳过新路径。双向配对验证需用真实 A/B 构建在同一隔离 config/credentials/SQLite/session 状态下证明无迁移、可恢复，并写入 evidence；没有可验证旧构建时发布产物禁用自动配对，不伪造支持。
  文档写明一次正常迁移、之后仅退出 GUI 即可覆盖、Core 与 GUI 可不同版、持续忙碌会一直等待、切换短暂不可用、管理器崩溃后预约暂停至恢复、激活后不自动降级。记录临时运行目录、上/待更新版本保留策略和可选登录行为。
- [ ] **4. 完整验证。** 依次运行 `go test ./...`；`go test -race ./internal/lifecycle ./internal/store ./internal/app ./internal/supervisor`；GUI 的 `bun run check` 与 `bun run build`；`cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml -- --test-threads=1`；`python3 -m unittest discover -s scripts/release/tests -p 'test_*.py'`。新变更或失败修复才重跑相关项，不循环扩展无关检查。
  对最终签名/公证包单独验证复制后 Core 与 supervise 可执行、签名仍有效，以及真实覆盖和切换流程；只记录安全的包身份、OS build、结果。缺签名包/支持 OS 时列明未完成项，不发布、不安装真实环境。最后核对 `git diff --check`、无 secret/夹具状态/构建缓存进入 diff，审查整分支。
- [ ] **5. 提交。** 提交 `feat: validate packaged independent Core upgrades and migration`；交付汇报按实现/自动测试/native/最终签名包四类列证据和限制，不把其中一类代替另一类。

## 3. 规格覆盖与停止条件

| 规格要求 | 计划拥有者 |
| --- | --- |
| 独立生命周期、版本文件、来源/兼容 | Tasks 1、5、7、9、12–13 |
| 30 秒自然空闲、写入完成、请求/修改竞态 | Tasks 2–4、8 |
| 有界鉴权 API/IPC、单实例、未知结果 | Tasks 1、4、6–9 |
| 预约持久、策略取消、激活与一次恢复 | Tasks 6、8、10、12 |
| Core 服务 UI、顶部直接导航、诊断保留 | Tasks 9–11 |
| 旧 Core/自定义来源/首次迁移/最终包 | Tasks 5、8–9、12–13 |
| 现有路由、流式工具、取消/会话、真实隔离 | Tasks 3–4、9–13 的回归与证据 |

执行中遇到无法证明的来源/格式配对、收据状态矛盾、异主接管、Core 卡住或未知旧 GUI 行为时，保留仍在运行的服务和文件，暂停对应更新并给出明确诊断；不得改为快照轮询停机、强杀、自动迁移或双 Core 兜底。该限制属于产品行为，不把普通实现难题当作需要用户重新授权的理由。

## 4. 计划自查与执行交接

自查已逐项覆盖规格 §§1–11；五项 Review Focus 都有具名测试任务；新 DTO、函数、wire revision、候选/操作身份、停止收据与激活边界前后一致。所有任务都有可检查的红灯/实现/绿灯/提交步骤，测试不能被本次文档检查冒称已经运行。

用户已选择隔离工作区中的 **subagent-driven execution**，保持逐任务实现与独立审查，不重新选择执行方式。此次仅补齐预检 F1 的计划接口，待人工审阅批准后才能开始 Task 1；本次只交付计划修订，不执行产品任务。
