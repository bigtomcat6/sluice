# Manager handoff coordination — B₀ 窄契约修订

**APPROVED — 用户于 2026-10-27 明确批准书面契约；未实现、未验证。**
基线：`model-router-lifecycle`，HEAD `2d522a8e50e22547581df2ae3d978e9050bce474`，2026-10-27。
父规格：[独立 Core 生命周期](2026-10-26-independent-core-lifecycle-design.md) §3.2、§4、§6.3、§7。
父计划：[原 13-task plan](../plans/2026-10-27-independent-core-lifecycle.md) §2.3、Tasks 5–7、9；不重写其余任务。
本文件已完整收录获批 B₀ 契约；实施上下文见可随仓库交付的 [父计划 Task 9](../plans/2026-10-27-independent-core-lifecycle.md#task-9-rust-管理适配与-gui-退出解耦)。本地 task-9-handoff-ruling/brief 仅为非必读历史来源，不另具规范效力；本轮仅编辑来源说明，批准条款/语义不变。
本修订仅补 **R2-3**；不宣称解决其他 Go probe、snapshot binding、settings、stop-and-quit 或 force findings。
历史 handoff proposal 已被裁定替代，不是本契约的可选方案；本文件也不授权实现、提交或改动原规格/计划。

## 1. 唯一方向与不变量
- **B₀**：custom staging 在持锁 manager 的进程内完成；真正 handoff 释放旧锁后，由精确 successor 用独立 FD 实际取锁，以持久一次性认领仲裁。
- 原困难是锁释放后仍依赖 GUI 私有的未完成 staging；移除这段工作后，accepted handoff 本身就是其他 GUI 可帮助兑现的精确 successor 授权。
- 禁止共享/继承/传递 manager 锁 FD、第二把协调锁、协调 helper、同 PID exec；不增加 daemon、launchd、下载、root、依赖或业务数据迁移。
- 任一 journal/版本发布写入只能由实际持 manager.lock 的授权 owner 执行；预检、空 socket、相同 build、revision 增长都不是完成证据。
- 注册与 handoff 不组合成跨 GUI 私有工作事务：先有注册终态，才能另行接受 handoff；两个旧 staging 空锁窗口因此消失。
- accepted-but-unclaimed handoff 不因旧 manager 死亡或正常释放锁而失效；claimed 后新实例重新取锁才有中断证明。
- 始终保留原 ID、请求摘要、expected revision、settings/successor 绑定；不重放、不自动换 revision、不改旧 launch target，不产生 Core signal/spawn。

## 2. 唯一 owner 与现有锚点
| 边界 | owner / 责任 |
| --- | --- |
| IPC 类型与严格编码 | `internal/lifecycle/{types,codec}.go`；Go/Rust 共用具名 wire fixtures；native `manager/mod.rs` 镜像，不另定语义 |
| 接受、claim、完成、恢复 | `internal/supervisor/{server,state,journal}.go`；单 journal、既有变更仲裁，不能新增并行预约状态机 |
| manager 生存期、endpoint、锁顺序 | `internal/supervisor/server_unix.go` 与 `internal/platform/runtime_unix.go` |
| custom 文件发布 | manager worker 调唯一 `coreruntime.StageCustom`；来源/私有副本验证仍由 `internal/coreruntime` 拥有 |
| 恢复选择 / 固定启动入口 | Go `internal/app/supervise.go` 调 supervisor 的选择规则；Rust 只校验/消费选择并启动固定入口 |
| native 设置快照、结果使用 | `manager/bootstrap.rs` 及 `core.rs`、`core/tools.rs`、`services.rs` 的注册调用者；不得各自解析 journal 或续跑旧 CLI 链 |

基线证据：`bootstrap.rs:213–253,419–475,585–625` 的缓存恢复/外部注册存在两个空锁窗口。
`stage.go:261–335,922–1036` 仅复制/验证/原子发布 custom 文件，无执行 custom binary 或 staging child。
`server.go:213–233` 在 endpoint 建立前凭 build 完成 handoff 的分支必须被本契约替代；`server_unix.go:59–80` 的后台启动顺序也须受 gate 约束。
`state.go:1090–1125` 的通用 AbortExecution 留下 Unknown，不能用于下述可证明中断的两类操作。

## 3. 协议与能力门控
沿用 IPC envelope v1、4 字节大端长度、**64 KiB** 帧、**3 秒**单次 IPC/ACK 预算、同 UID 私有 socket；严格拒绝重复键、未知字段、无效 Unicode、尾随数据及未明确允许的 null。
新增能力 token：`manager_owned_custom_v1`、`manager_handoff_claim_v1`、`manager_operation_result_v1`。
注册要求前者与结果查询能力；handoff 要求旧方及 successor 均支持接管与结果查询，支持 journal v2，并满足原 manager IPC/来源兼容检查。
hello 仅宣告当前 manager 实现、已验证运行 manifest 和当前 journal 模式共同支持的能力；v1 尚未迁移时不宣告这三项。describe/manifest 表示构建支持，不等于当前 runtime 已启用。
缺能力保留活 manager/Core，返回既有 `unsupported`；不 kill、不回退旧 handoff、不尝试未知方法探测支持。
**v2 manager 禁用旧 `handoff_manager`**：仍可识别其旧请求形状，但返回 `unsupported`，不写 receipt、不释放锁。新流程只使用下述不同方法。
旧 `CommandAccepted`、`CommandReceipt`、`ManagerStatus`、hello 字段集保持不变；不盲加完成 revision、结果或 claimed 枚举。

## 4. 窄请求形状
`OperationID` 沿用 32 位小写 hex；`Revision` 沿用规范 u64 十进制字符串；`SHA256` 为 64 位小写 hex；`Build`/`FormatSet` 沿用既有严格 DTO。
| method | payload（列出全部字段） | envelope / 返回 |
| --- | --- | --- |
| `register_custom` | `{snapshot_ref:OperationID,snapshot_sha256:SHA256,settings_revision:Revision}` | 必填原 `expected_revision`；禁止 `expected_core`；返回原 `CommandAccepted` |
| `handoff_manager_v2` | `{candidate_id:string,successor_build:Build}` | 同上；candidate ID 与完整已验证 build 必须匹配 |
| `operation_result` | `{operation_id:OperationID}` | 只读，禁止 `expected_revision/expected_core`；返回 §5 的新 result kind |

上述三个请求均为 `{v:1,id,method,expected_revision?,payload}`；查询 envelope.id 是本次查询 ID，payload.operation_id 才是被查询的原操作 ID。其他原方法的 expected_core 规则不变。
snapshot_ref 必须等于注册请求 ID，只解析为 `<runtime>/custom-snapshots/<snapshot_ref>.json`，不接受任意文件路径、shell、argv、FD 或 signal。
snapshot 内容沿既有 `{schema_version:1,revision:Revision,router_path:absolute-path}`；最多 64 KiB，revision 必须等于请求 settings_revision；其含义是 native 捕获的设置绑定，不是 manager revision。
`router_path` 只授予受限复制能力，不能执行；不得由 renderer 直接指定 snapshot 文件引用或通用执行命令。
两个新变更请求先严格解码/能力检查，再处理保留 ID 去重：同 ID/digest 返回原 ACK，不能重新读取已删除的输入或重做 effect；同 ID 不同 digest 返回 `request_id_conflict`。
新 ID 按原 expected revision 仲裁，冲突仍返回同一拒绝视图的 typed current_status；所有活动/Unknown 预约、手动停止、非终态 job 继续阻止不相容变更。
接受前：形状/输入摘要或设置绑定不符、不安全 snapshot、无效 successor 返回 `invalid_request`；真实 I/O 失败返回 `io`；能力缺失返回 `unsupported`；预约冲突返回 `transaction_busy`。仅 manager expected_revision 冲突使用带 current_status 的 `revision_conflict`。
请求摘要沿现有“严格 DTO 编码后 SHA-256”规则；新跨语言 fixtures 固定编码/摘要。ACK 丢失或超时只查询原 ID，不能换 ID 或 rebase 后重发。

## 5. 能力门控的操作结果查询
唯一新成功形状：`{kind:"operation_result",operation_id:OperationID,record:CoordinationResult|null}`，放在原 reply.result 内；reply.id 仍对应查询请求。
record 非 null 时全部字段如下；这是独立 DTO，不嵌入/扩展旧 status/receipt。
| CoordinationResult 字段 | 类型与约束 |
| --- | --- |
| `method` | `register_custom` 或 `handoff_manager_v2` |
| `request_digest`、`expected_revision`、`accepted_revision` | 原请求 SHA256、原期望修订、原接受提交修订；终态也不改 |
| `state` | 注册：accepted/completed/failed；handoff：accepted/claimed/completed/failed |
| `completed_revision` | 非终态为 null；completed **及 failed** 为原终态原子提交的 Revision，不是查询时 journal revision |
| `result_code` | 非终态为空串；终态为有界固定脱敏 token |
| `binding` | 下述严格 tagged union，与 method 一致 |
| `candidate` | 仅注册 completed 时为 `RegisteredCandidateResult`；其余必须 null |

注册 binding：`{kind:"custom",snapshot_ref,snapshot_sha256,settings_revision}`，字段类型同请求。
handoff binding：`{kind:"handoff",candidate_id,successor_build,manifest_sha256:SHA256}`；manifest 摘要由旧 manager 接受时从已验证副本捕获，不信任调用者补值。
`RegisteredCandidateResult={candidate_id,build:Build,formats:FormatSet,auto_eligible:false}`；路径由固定 versions 布局推导并重验，不返回可执行 argv 或 source 文件内容。
结果必须属于查询的原 ID，绑定与本次提交一致；成功不能取全局 status.candidate、同 build 的别次注册或后来完成的操作替代。
server 从同一个一致 journal 视图投影同 ID 的活动 Execution 或保留终态结果；查询不写 receipt、不推进 revision，不能把不同读取时刻的 candidate、receipt、revision 拼接成结果。
record=null 表示该新种类结果不可得（可能未接受、已淘汰或不是本查询支持的种类），**不证明从未执行**；native 报原 ID outcome unavailable，不能据此重做。
注册成功 code 固定 `custom_registered`；恢复中断为 `custom_registration_abandoned`。handoff 成功沿用 `manager_handoff_completed`，中断为 `manager_handoff_abandoned`，确定 spawn 失败为 `manager_handoff_spawn_failed`。
存活 owner 的 staging 失败沿用 StageError token；worker 确因取消终结为 `custom_registration_cancelled`；claim 后 endpoint 失败为 `manager_handoff_endpoint_failed`。这些是结果 token，不扩展旧 reply.error 枚举。

## 6. manager-owned 注册事务
1. native 从原设置编辑基线生成私有 snapshot 与原 ID，保留内容摘要/settings revision；不先写共享设置，不复制 router，不为注册交接 manager。
2. manager 验证 runtime/输入目录 0700、文件 0600/当前 UID，nofollow 有界读取并严格解析、核对摘要/修订；将同一已捕获字节保存为 manager 独占持有的私有快照，不能在 worker 中重开 GUI 原文件。
3. **接受 ACK 前完成捕获**；在同一仲裁边界再次核对原 expected revision/预约，将 accepted receipt、输入绑定、注册 Execution 意图一次持久提交，然后才启动自身 worker/返回 ACK。
4. worker 持续受 manager 生命周期锁与预约保护，调用唯一 StageCustom；复制/hash/来源变化检查、私有模式、原子发布及落盘要求不减弱。不执行 custom binary，不产生 staging child。
5. 成功后重新验证已发布 candidate；将本操作结果、完整输入绑定、completed_revision、终态 receipt、清除该 Execution 一次原子提交；**不照搬 prepare 的两次提交**。
6. 不替换共享设置、launch target 或既有全局 Candidate 投影；结果只归本操作。custom 保持 non-official/auto_eligible=false，不可成为 manager successor。
7. native 从 §5 取得结果并重验私有副本；后续 configure 只使用本操作 completed_revision 与原设置基线，且再次满足原 Core/路径保护。竞争即冲突，不能取新 status.revision 继续原编辑。
8. GUI 消失不取消已接受工作；manager 捕获后 GUI 输入可删除。临时快照仅清理本次自己拥有的文件；残留输入/版本目录不构成成功授权。

**30 秒 staging 是取消预算，不是释放预约期限**：取消后必须等 worker 真正返回；不可留下仍复制/hash/fsync 的 goroutine 后先报终态。I/O 卡住保持 busy，不以 TTL 或等待超时抢锁。
取消预算与发布成功竞争时，以 worker 返回并重新验证的事实裁决：已确认成功可提交 completed；确因取消结束且不再写才提交 cancelled 失败。计时器本身不能提交终态。
当前更新后二进制的旧 `supervise register-custom --settings-file ...` 路径返回 unsupported，不能继续直接 StageCustom；没有 manager 时也不得 fallback。无 manager 的启动先走 §10，再按实际观察提交新请求，不替换已提交请求的 revision。

## 7. journal v2 与原子性
保留原 journal 字段与单 Execution 仲裁；v2 将注册/新 handoff 加为 Execution 的严格新分支，不创建第二 journal/预约锁。
两类 Execution 均保存原 ID/method/digest、expected/accepted revision、§5 binding；注册 phase=accepted；handoff phase=accepted 或 claimed。
handoff claimed 另存 `{claim_id:OperationID,claim_revision:Revision}`：claim_id 是该持锁进程新生成的实例标记，不是 PID、secret 或可恢复的进程控制能力。
只有在本进程内从 accepted 成功提交 claim、并始终未释放管理锁的 owner，才可完成该 claim；从磁盘读回相同 claim_id 不会恢复资格。
新增私有 `coordination_results`，内容为原 ID 对应的 §5 记录；终态后与 recent_commands 同步保留/淘汰，不能无限增长。
仍至多 **32 条 recent receipts**；活动操作由唯一 Execution 保留，不能丢失其去重/绑定；终态结果仅为 retained receipts 的子集，不新增无限历史或另一个长期 tombstone 表。
接受、认领、终态分别各推进一次 revision；completed_revision 精确等于终态提交的新 revision。handoff claimed 的旧 receipt 投影仍为 accepted，绝不输出旧 codec 不认识的 claimed 状态。
成功/失败结果、终态 receipt、completed_revision、解除本操作预约、所需有界淘汰在同一次 CAS/持久提交中完成；结果记录与 receipt 不一致视为无效 journal。
维持现有 256 KiB journal 上限和同步发布规则；不能靠截断 ID/绑定、丢活动记录或输出超 64 KiB 帧解决容量问题。
写入不确定、损坏或 `manager-state.json.pending/.recovery` fence 原样保留并 fail closed；不得先开放变更、伪造终态、重建 journal 或清 fence。

## 8. v1 迁移与拒绝降级
仅实际持 manager.lock、封闭新变更准入、排空已接纳 handlers/workers、隔离所有后台 journal 写入后，才可检查并执行迁移。
quiescent 必须同时满足：无 Execution（包括 Unknown）、无活动 manual stop/force、无非终态 job、无未对账 accepted 命令；不得通过清记录制造空闲。
有效 v1 的只读解析与原任务恢复可继续；未满足静止条件时仍为 v1 模式，不宣告/接受新能力。旧工作按原规则完成后，只能重新检查完整静止门槛再迁移。
**v1 未完成 handoff 是明确例外：unsupported，绝不自动完成、清除或迁移**；启动 guard 必须先于现 NewServer 的 matching-build 分支和通用恢复。
迁移是版本 1→2 的一次专用原子提交，revision 从 R 到 R+1；保留 target、candidate、历史 ID/收据、设置绑定、auto policy、既有终态及 force 诊断，不归零、不改写意图。
真正缺失 journal 可在同一持锁边界按既有新建 revision 规则建立 v2；损坏/不支持/有 fence 不属于“缺失”。迁移未完整持久化前不得宣告新能力。
v2 不自动降为 v1；旧程序按其版本检查拒绝读取/写入 v2，不删除、不重建。回退 App 不等于已授权 journal downgrade。

## 9. 真正 handoff：接受、认领、就绪
| durable phase | 精确定义 / 允许转移 |
| --- | --- |
| accepted | 原 revision 仲裁并持久冻结完整 successor/manifest 与原 ID；尚无 claimant。可由任何合规 GUI 帮助启动同一 successor，不以 fresh lock 判 abandoned |
| claimed | 精确 successor 已实际取独立独占锁、核对现记录并持久写入本实例 claim；持锁期间只有该 owner 可完成/失败 |
| completed | 同一 live claimant 的有效私有 endpoint 已建立并验证，原操作完成提交已持久化；不是“spawn 成功” |
| failed | 确定未创建可存活 successor 的 spawn 失败；或当前 claimant 的确定失败；或新实例实取锁证明旧 claim 已失去写权限后的专用 abandoned |

旧方按以下顺序工作，不能在 cleanup 的尾部再写 journal：
1. 在原变更仲裁中校验 expected revision、无不相容工作及 successor 私有副本完整身份/能力；持久 accepted 与冻结 binding，立即封闭变更准入。ACK 是原 CommandAccepted，不是完成。
2. 排空已接纳 handlers/workers，停止会写 journal 的后台工作；在持锁状态关闭/清理**自己的** socket，不能留下跨锁生命周期的 cleanup。
3. 旧方可仍持锁启动精确副本的固定 supervise run 入口并携带 §10 绑定；stdin 断开、独立日志/进程组。子方自己打开 FD 等锁，不能继承 manager/test/Core 锁。
4. spawn 成功后旧方不再写 journal/接单；完成所有资源清理，释放辅助 test-manager 锁，**最后**释放 manager.lock 并退出。普通/异常退场均不 signal Core。
5. 仅明确 spawn 失败且无可存活子进程时，旧方可仍持锁原子记录同 ID failed；不要求重新打开已关闭 Server/socket，随后退出，由普通恢复建立管理。结果不明保持 accepted，不猜失败。

successor 的唯一成功顺序是：**独立 FD 实际取锁 → 复核绑定/自身与 journal → 持久 claim → 建立并验证私有监听端点 → 持久 complete → 开放普通请求及后台变更**。
接管成功路径在 claim 前只允许该原子认领提交，不得执行通用恢复/其他 journal 写入、建立服务或产生业务效果；已加载 claimed 的专用失败收尾仅按 §10。claim/endpoint/complete 任一步失败不得开放普通变更；存在活 socket/不安全 endpoint 时不删除异主 endpoint。
新进程加载到 claimed 时不能接续旧 claimant 的完成路径；专用 failed 收尾只操作同 ID/种类/绑定，清除预约但保留结果。其他 start/restart/tool/Core/force Unknown 原样处理。

## 10. Go 恢复选择与最终 run guard
所有 cached/cold bootstrap、monitor、startup、非 force action 共用 Go 选择；现有成功 hello 可复用，但断连后的 cached candidate 不能绕过选择直接 spawn。
固定入口扩展为 `supervise bootstrap --resolve-manager --source-app <canonical-app> [--cached-candidate-id <id>]`；不是新 helper 程序。只有此显式模式返回新严格 CLI DTO，旧 Candidate 输出不暗改形状。
返回 `ManagerRecoverySelection={schema_version:1,kind:"manager_recovery_selection",candidate:Candidate,handoff:HandoffBinding|null}`，仍最多 64 KiB；candidate 是既有 coreruntime.Candidate。
`HandoffBinding={operation_id,request_digest,accepted_revision,successor_build,manifest_sha256}`；ID/revision/hash/Build 类型同上，绑定仅为复核输入，不是取锁权限。
Go selection 实际取现有 manager.lock 后读取支持的 journal/fence、验证候选；锁忙则返回 busy/unavailable。它只做选择/原有官方 App bootstrap staging，**不迁移、不认领、不完成或清除 journal 操作**。
| 读到的 durable 状态 | Go 的唯一选择 |
| --- | --- |
| v2 handoff accepted / claimed | 忽略 cached/App 的其他 build，重验原 binding 指定的精确 successor，返回带绑定选择；缺文件/损坏/不支持则 unavailable，保留原记录，不换目标 |
| v2 注册未完成 / 无 handoff | 选择支持 v2、来源完整的已验证普通 manager：先验证缓存 ID，不能用则按原规则 stage 当前已验证 App；注册中断由最终持锁 run 收尾 |
| 活动 v1（非 handoff） | 仅支持其原恢复规则的 manager；无新能力，不为新功能清任务/强迁移 |
| v1 未完 handoff / 损坏、未知版本、fence | unsupported/unavailable，不提供自动启动选择，不清文件；Core 的独立只读发现不因此被伪造为 stopped |

普通启动仍用固定 `supervise run`；带 handoff 的启动额外要求全有或全无的 `--handoff-operation-id`、`--handoff-request-digest`、`--handoff-accepted-revision`，无任意 executable/argv/PID/FD 参数。
run 自己打开并取得 manager.lock；锁等待仅复用 `manager/bootstrap.rs:24–26` 的现有 handoff 等待预算（10 秒），普通 manager 启动/IPC 等待仍沿原 3 秒预算。等待超时退出，不改 journal、不抢锁；accepted 授权没有 TTL。
**selection 是提示，最终 guard 在实际取锁后、NewServer 通用恢复/后台线程/监听之前执行**；重验运行私有副本与完整当前 journal：
| 最终状态 / 启动绑定 | run 的允许行为 |
| --- | --- |
| accepted，原 ID/digest/accepted revision 与自身完整 successor/manifest 全匹配 | 原子认领后按 §9 完成；不把原 expected revision 换成新用户请求 |
| claimed，同一绑定且自身仍为精确 successor，新实例刚独立取得锁 | 专用 abandoned 提交、解除该预约，然后退出；不重建 endpoint 冒充旧 claim，不重放。后续普通恢复可建立管理 |
| completed/failed/无记录（包括淘汰），带迟到绑定启动 | 无效果退出，不改终态、不退化为普通 run；不能重新认领 |
| 存在 handoff，但无绑定或任一字段/build 不匹配 | 无服务、无 journal 推进、无 Core 效果，退出并要求重新取得 Go 选择 |
| 无 handoff，普通无绑定启动 | 按原规则恢复；仅对新注册用实际持锁证明原同进程 writer 已不存在，原子 failed/abandoned；其余 Unknown/fence 不扩大处理 |

每次既有恢复触发最多一次启动尝试，不新增无限重启循环；多 GUI 可重复帮助 accepted，但只有实取锁的精确 successor 能认领。不得因失败改起缓存旧 manager。

## 11. native、存活与安全边界
Rust 不读 journal phase、claim 或 fence 作第二套裁决；只消费 Go selection、重验固定布局/完整副本及绑定的 manifest 摘要，传绑定，随后核验 IPC。原固定命令来源验证不得降低。
handoff 成功须同时有当前 hello 的完整 successor build/所需能力，以及 §5 原 ID 的 completed/绑定结果；socket 可连、同 build、较大 revision 或旧 receipt 单独均不足。
GUI 退出、等待超时、PID 不存在/复用都不证明放弃；活但暂停、I/O 卡住或仍持锁均 busy/unavailable。已接受后的所有错误保留原 ID，禁止静默切目标或新操作。
管理锁始终 close-on-exec，不能泄漏给 Core、工具、successor 或其他子进程；test root 辅助锁必须先于 manager.lock 释放，不能产生“已取得管理权但仍卡旧测试锁”的假失败。
旧 manager 退出后 Core 由系统重新收养；successor 仅验证在线身份，不恢复 ProcessHost.child、温和停止成功证明、单调起点或 force 权限。不新增跨 exec 回收机制。
信任边界仍是当前用户私有 runtime、peer UID 和既有正式来源验证；不声称抵抗已经完全控制同 UID 的恶意程序。custom 不获得正式信任或 manager 资格。

## 12. 故障、迟到与保留表
| 边界 / 事件 | 必须结果 |
| --- | --- |
| snapshot 删除/替换、错误摘要/修订，尚未接受 | 拒绝；无操作 effect，不先改共享设置。保留 ID 去重命中时不得重新读输入 |
| accepted/ACK 丢失、GUI 死亡 | manager 继续；只查原 ID，未知不是未接受；不取消已捕获 worker |
| 注册预算到期但 worker 仍存活/阻塞 | 取消请求已发出，预约/管理锁仍保留；worker 返回前不能终态或释放 |
| 注册发布前后崩溃，未提交完整成功结果 | 新 manager 实取锁后标同 ID abandoned；残留目录不算成功、不选中、不自动重放 |
| 注册已原子 completed 后崩溃 | 返回原结果/完成 revision；文件再验证失败报告不可用，不改历史结果、不 configure |
| handoff accepted，旧方正常 release/崩溃，尚未 claim | 继续帮助精确 successor；不能因 fresh lock、GUI 消失或缓存 build 相同判失败/完成 |
| 旧方持锁暂停 / successor 等锁暂停或超时退出 | 无 claim、无业务效果；accepted 保持；不删除锁、不猜死亡 |
| claim 写入失败/ publication 不确定 | 不建立普通服务；fence/原记录保留，禁止猜测已认领或继续完成 |
| claimed owner 仍活且持锁、endpoint/complete 前暂停 | 其他进程不可恢复；超时不撤销其预约、不并起另一个服务者 |
| claimed 后进程崩溃或失去锁 | 下一精确绑定实例实取锁后专用 abandoned 并退出；随后可普通恢复，不重放交接 |
| 当前 claimant endpoint 确定失败 | 持锁记录同 ID failed，安全清理自己的 endpoint 后退出；终态持久失败则仍保留/fail closed |
| socket 已建立但 complete 未持久化 | 不开放普通请求/后台变更；socket 存在不是成功，崩溃按 claimed 处理 |
| complete 已持久化但 GUI 未见回复 | 原结果不变；查询 + 当前 hello 验证，不重放；即使随后 manager 崩溃也不能改已完成历史 |
| 迟到绑定启动 / 同 ID 查询时结果已淘汰 | 启动无效果退出；查询 record=null，不推断失败/成功。原变更重发仍带旧 expected revision，应冲突，不能更新 revision 复活它 |
| 错 successor、candidate 损坏/缺失 | 不服务/不认领/不推进、不启动 Core；保留原绑定，显示 unavailable，不自动挑另一个版本 |
| v1 pending handoff / 其他 Unknown / 损坏或 fence | 保留既有暂停/拒绝语义；本修订不提供通用清理或数据修复 |

## 13. 严格旧客户端兼容结论
代码核对：Go `lifecycle/codec.go:499–519` + `types.go:797–810`、Rust `manager/mod.rs:283–306` 的 capability 值只校验合法 token，不枚举固定集合，故新 token 可沿原 hello 字段承载。
但 Go `codec.go:489–561,776–826` 与 Rust `mod.rs:1298–1362`/deny_unknown_fields 对 result kind、status/receipt 字段严格；不能宣称任意 additive 字段均兼容。
| 组合 | 契约 |
| --- | --- |
| 新客户端 → 活旧 manager / 未迁移 v1 | 读原 hello/status；无新能力就拒新功能，保留 Core，不试旧危险链 |
| 旧严格客户端 → v2 manager | 原 hello/status/accepted/receipt 字段与枚举仍可解码；claimed 只投影 accepted；旧 handoff 明确 unsupported，不承诺旧 custom 注册功能仍可用 |
| 旧程序 → v2 journal | 基线 `journal.go:297–312` 拒绝版本不匹配；必须验证拒写、不重建，不能只依赖 GUI 能力检查 |
| 新客户端 → v2 manager | 先能力检查才发新方法；新 result kind 仅响应 operation_result，不发送给旧请求 |

## 14. 必须通过的验收门槛 — 全部 NOT_RUN
1. Go/Rust 严格 fixtures：请求/结果/非法组合、claimed 的旧投影、大 revision、完成 revision、同 ID 去重、32 条淘汰、未知新能力但旧 DTO 可读。
2. macOS 26+ ARM64 **独立进程**：多 GUI cached/cold/monitor/startup/action，注册与 handoff 各确定性屏障，唯一 writer、无旧 manager 抢占/假成功。
3. snapshot 捕获/发布/终态提交前后、handoff accepted/spawn/claim/socket/complete 前后崩溃；区分未认领、已认领、死 writer、活但暂停，验证无新增永久 Unknown。
4. 暂停 staging worker、predecessor、等锁 successor、claimed successor；所有超时不抢锁，不提前释放 writer 预约，不重放、不 rebase。
5. 实际锁 FD 不泄漏；辅助测试锁先释放；旧 manager 退出后 Core 持续流服务并由系统收养，force/Child 资格不恢复；零协调引入的 Core signal/spawn。
6. v1 空闲/活跃/未完 handoff、v2 拒绝降级、迁移中断/fence、错误 successor、迟到/淘汰；真实签名私有副本启动验证，不能由 mock/源码阅读替代。

## 15. 批准状态与实施门槛
本书面契约已于 2026-10-27 获用户明确批准；B₀ 与书面契约门已清，不重新请求方向或 force 批准。可据此起草增量实施计划，计划确认前不实现产品。
目前只有代码/契约核对与文档自审；NOT_RUN 不是豁免。原规格、原计划、controller ledger 及其他 Task 9 findings 状态均不因本契约获批而改变。
