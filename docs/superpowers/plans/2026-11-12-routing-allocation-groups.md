# 路由分配组 Implementation Plan

> **2026-11-14 执行期定点修订：原 spec/plan 均已批准，用户已确认 owner 交接并授权整合固定基线 c42cddd。**
> 本次仅依据 thinker `ses_e2b029393ffeBZO7obRjm2QEN3` 裁定对齐外部基线、接口和版本消费者矩阵；不改已批产品语义，不把历史待审口径作为新审批关。spec 保持原字节。
> 执行期接口补齐：依据 thinker `ses_e2a36624dffeYpBSFqH1et85Ho`，补既有 request 沿合法实际路径进入分配节点的懒初选合同；仅补已批双向混合组合的接口，不改 spec、DDL 或产品语义。
> 终态接口定点补齐：依据 thinker `ses_e292b8d64ffeF4IPs4HgiqlzXi` 冻结裁定，仅补 C3/C4/T16 的事务内完整目标 guard、持久拒绝结果及对应合成测试；不重规划、不改 Entry/T14/T15 合同或新增产品要求。
> 无发送 prefix-skip 接口定点补齐：依据 thinker `ses_e28c52a8dffevudf1Zdaxbwx2N` 冻结裁定，仅补 C4/T15/T17/C4a 的当前 legacy 叶跳过桥、owner 与覆盖；T17 原 fixwave4/5 已修，本项是冻结 API 缺口的技术补充，不放松容量或绑定稳定性。
> 等待唤醒 support API 定点澄清：依据 thinker `ses_e280c99adffetH9ZpQe2bor3Sa` 已接受裁定，仅明确 C4/T21 的 publication 通知、纯内存授权桥与 owner，落实既批 spec §7.3 的 publication wake/NoLockedIO；不新增产品要求或改任务 DAG。
> cold 首票前 owner 可见性定点补齐：依据 thinker `ses_e27921cf4ffeWBrhhQao2Hy7pM` 冻结裁定，仅补 C4a/C5/T26 及关联 T14/T23/T29/T32 的单 owner 元数据、只读等待 collection 与交接覆盖；沿既有 T26 fixwave 分轨独立审阅，不改 spec、36 编号、T22 前移或原 DAG，无新用户 choice。
> 调度定点修订：仅区分开发依赖与集成/最终验收依赖，后者完整保留原 DAG；以已冻结 C5 类型/fixtures 前置 T32/T33 开发，排他 owner、限额与单重验证槽见 §1–2，不改需求/设计/spec 或运行中的 Go/API assignment。
> 本文新增接口仍是目标合同，RED/FAIL/GREEN 是对应任务的预期，不是本次产品实测或移植验收；原任务已有证据不能自动证明新基线通过。

**For agentic workers:** 实现只交 `implementer`；无共享文件且开发依赖已满足的任务才可并行，集成/最终验收依赖另见 §2。`planner` 只修规格/计划，不写产品代码；`reviewer` 独立审阅完成的关注点。`thinker` 裁定超出冻结合同的架构、并发、完整性及兼容选择，不能让 implementer 猜。`general` 仅凭明确 `IMPLEMENTER_BLOCKED`、不可分跨系统调试或规定的复审升级使用，不用于常规实施、计划、首轮修复或提交。本配置不要求任何不存在的执行技能。

**Goal:** 在现有 v6 文档承载的一期路由中加入可复用、可嵌套的顺序/均衡分配节点，持久绑定直接成员；仅在实际分配路径内开放受同一 N 次预算约束的合格 HTTP 429 原地等待/重发，保持节点外行为。

**Architecture:** 纯策略树保留边界和内部后备；同一 capacity engine 负责只读观察、锁内选叶授一票及树等待；session 协调冻结授权、绑定 CAS 和续接；store 原子保存初选路径及成功终态换员；Core 通过闭合 wire 提供权威观察，Rust 只传输，GUI 不重算选择。

**Tech Stack:** Go 1.25.0、现有 SQLite/modernc、Vue 3.5.44、TypeScript 5.9.2、Vitest 5.0.5、GUI Bun 1.4.2、根 Bun 1.3.14、现有 Tauri/Rust 工具链；不新增依赖。

**Spec:** [已批准设计](../specs/2026-11-12-routing-allocation-groups-design.md)，364 行；SHA256 `8bac7533efa9e76301ed0e7687ab27200a78b6e753113b7d8799798fda4dd8bb`。规格页首是批准前历史，不修改、不重新请求规格批准。

### 来源与版本（执行期替代旧基线口径）

| 来源 | 固定身份／用途 |
|---|---|
| 唯一后续实现 checkout | 本地 `model-router-routing-allocation-v6` worktree；branch `feat/routing-allocation-groups-v6`，起始 HEAD `c42cddda22da0fb239b766bfa35e0539d4efc6f5`，tree `27347fa317532f87e9e728410dec885cafeec790`；不声明远端最新 |
| 已提交 limits 基线 | 上述 c42cddd 已含容量/快照、五协议及全局限额；limits owner `7a3399101df547d8cad753abb6f3545cb1482a38` 与其同树，交接已确认 |
| 原实现保留出处 | 本地 `model-router-routing-allocation-phase2` sibling worktree，`feat/routing-allocation-groups@ab7291ed2e79768ed33be8032a48568d617ff139`；59 项 WIP 冻结保留，只移植其中 57 项 source/test/fixture 差异，不把旧文件整体覆盖新基线 |
| 私有备份证据（非源码来源） | opencode 私有临时备份目录；原树与备份均不改、不发布 |
| 原批准计划／历史 golden | 原 plan SHA256 `4f0ffcda4c0411d32a3f16e8b9fb39ab0b044554b24b1cbc1ca50ea3310764f4`；原 spec §2 的 5d068a/90a5ed/487eafe 仅为当时观察，feature v3 四字段 golden 以 `5d068a24a21a573ad27c53fb714c9dc533079660:internal/control/failover.go` 为历史依据 |
| 当前命名空间 → 目标 | router document `6`／`router-json-v6` 不变；control `/api/v3` 不变；feature exact `4` → exact `5`；DB `010` → 新增 `011`；TOML、发行版本不由此推导 |

## Global Constraints

- 原计划编写阶段仅 authoring 的授权口径为历史；当前已准在上述唯一新 checkout 接续实现和可逆整合基线，不再等待 owner freeze 或重复批准产品。
- 本次 planner 仅写本文件；并行 implementer 负责 57 项三方移植，不碰两份 docs；双方保留他人变化，原 checkout/备份不写、不把 WIP 复制到其他 sibling。
- 目标源固定 c42cddd；T01–T03、T08–T13、T18、T22 的既有差异从冻结原树移植，不覆盖新基线的协议、限额、迁移及结算行为。
- capacity 文件均指新 checkout 已有的同一引擎；T04–T07 在其上扩展，不另造引擎或以 sibling 文件替换。
- Router document 继续 v6／`router-json-v6`，control 仍 `/api/v3`，SQLite 新增 011，feature capability 固定 v5；不回退 document v5，不预猜 v7。
- 保留 v5 读取→v6 补 `openai-chat` 的转换、五协议和 global/provider/model limits；spec 的 v5 示例是历史输入，不把 v6 协议字段丢掉后保存。
- 不改旧 SQL 001–010，不改冻结 `api/control.v2.openapi.yaml`、`apps/tui` 或其工件，不扩大已有请求/响应大小、健康边界、TTL、全局 limiter 或 N=1 特例。
- 不做权重、概率均分、账号共享限额、额度校准、登录/借凭据、模型上下文/输出上限或路由画布重构。
- 所有测试只用合成凭据、私有临时配置/状态、受控时钟和本地假上游；不用真实 HOME、密钥、用户数据库或默认 GUI/Core。
- 真实数据迁移、停止态备份回退、安装、发布及付费请求是另行授权的不可逆/外部行动，不在 GREEN 内。
- 每任务先加入具名行为测试并确认对应 RED，再做最小实现；编译缺符号可以是首次 RED，但不能替代行为断言实际失败的证据。
- 修改限于 Files 与 §1 当前排他 owner 的完整模块/直接测试/必要邻近 caller；跨 owner 接口由协调者单点冻结，不临时猜接口、迁移号、wire 或扩大范围。
- GREEN 只表示该关注点的测试证据，不授权提交；不默认 `git add`、commit、合并或发行。

## Review Focus

| 最易错输入/状态 | Owning task 与具名测试 | 必须看见的断言 |
|---|---|---|
| 同一旧组同时位于节点内外，含直接置顶与旧续接 | T15 `TestAllocationContinuationDayNight`；T17 `TestAllocationActualScopeLegacyControl` | scope 来自实际路径；外部不获得重发、绑定或新排序 |
| 无限额/较紧模型限制/嵌套局部回退与同时授票 | T04 `TestAllocationUnlimitedInflightSurvivesPublish`；T06 `TestAllocationAtomicTreeSelection`；T07 `TestAllocationWaitRebalancesOnGrant` | 真占用、局部数量回退、只授一票、唤醒仍按树选 |
| 同会话首次竞争、删 ID 重建、迟到成功与完成写失败 | T10 `TestAllocationInitialPathCAS`；T13 `TestAllocationEpochPublicationRecovery`；T16 `TestAllocationFinalizeBarrier` | 初选全路径原子；head/revision/epoch CAS；不复活、不补发 |
| 重复/过长提示、N=1/2/4、取消与 grant 同时到达 | T18 `TestAllocation429HintsStrict`；T20 `TestAllocation429SharedBudgets`；T21 `TestAllocationWaitExitRaces` | 单值≤128 字节；累计≤60s；每真实发送占 N；无 owner/票据泄漏 |
| exact4/5、未知能力/组、截断观察及迟到 UI 成功 | T23 `TestAllocationCapabilitiesClosed`；T28 `allocation capability matrix`；T30 `allocation save gate`；T32 `allocation confirmed observation` | 4 保既有操作但禁 allocation 编辑/保存；未知禁止整份 PUT；屏障完成才显示成功 |

## 0. 执行前置与完成定义

- spec §2.3 的外部基线/owner/版本门已由本次交接及裁定对齐；C2 新方法仍由 T04–T07 产出，不能跳过 producer。
- 执行者先只读核对选定 checkout 的 AGENTS、status、提交、规格 hash 与现有接口；保留现有规格及其他会话变化。
- 主会话先确认 57 项三方移植作为一个接续检查点完整落入新基线，实际接口无漂移后再移交依赖任务；本文件修订不宣称移植已完成。
- owner 已交接；T04–T07 和 session/app 共享文件仍按 §1 串行移交，不与移植者同时编辑相同文件。
- capability 采用 C5 exact4/5 消费者矩阵；当前已提交 limits 不是提纲，不新增伪 v3 运行时模式。
- 固定基线止 010，011 无占用冲突；若执行时出现超出本裁定的接口/版本漂移，交主会话/thinker 处理，不临时挑新号或改已应用 SQL。
- 这些是开工前置，不是要求重新批准已批产品规格，也不是把调查/长期测量变成落地前提。
- Done：T01–T35 的具名行为证据、独立关注点审阅与覆盖映射齐全，T36 如实列明完整回归结果或仍在运行/NOT_RUN。
- Done 不含原生物理交互、真实账号、release/安装/迁移验收；不能用单元或构建代替这些结论。
- 长验证 T36 是独立只读轨道；**交回主会话决定“先落地并行验证”或“全验证后落地”**，本文不代选，也不授权落地。

## 1. 文件所有权图（先于任务）

路径均相对上述新接续 checkout；`+` 为原任务 Create（已移植文件不重复创建），未加 `+` 为 Modify；测试精确路径在任务中。
同一行中的多任务按箭头移交文件所有权，不能同时编辑；文档/测试虽不计生产文件，也遵循同样规则。

| 文件 | 唯一当前 owner／串行移交 |
|---|---|
| `internal/routepolicy/types.go`, `internal/routepolicy/decode.go` | T01 |
| `internal/routepolicy/compile.go`, `internal/routepolicy/validate.go`, `internal/credentials/router.go` | T02；credentials/router.go T02 → T13 |
| `+internal/routepolicy/execution.go`, `internal/configured/route_policy.go` | T03 |
| `internal/capacity/engine.go`, `internal/capacity/rate.go` | T04（T05仅只读依赖） |
| `+internal/capacity/inspect.go`, `internal/health/tracker.go` | T05 |
| `+internal/capacity/select.go` | T06 |
| `internal/capacity/wait.go` | T07；`select.go` T06 → T07 |
| `+internal/store/migrations/011_allocation_groups.sql`, `internal/store/migrations.go`, `internal/store/schema_hot_switch.go` | T08 |
| `+internal/store/allocation_epochs.go` | T09 |
| `+internal/store/allocation_bindings.go`, `internal/store/turns.go` | T10 |
| `+internal/store/allocation_entry.go`, `+internal/store/allocation_entry_test.go` | T10执行期跟进；必要时串行复用/窄改allocation_bindings.go及allocation_observation.go私有helper，独立审阅后移交T14 |
| `internal/store/attempts.go`, `+internal/store/allocation_finalize.go` | T11 → T16终态guard跟进store轨；消费T22同事务观察写入helper，不交T26补写 |
| `+internal/store/allocation_retention.go`, `internal/store/retention.go`, `internal/store/requests.go`, `internal/store/selection.go` | T12；包括真实DeleteEndpointRoutingState事务 |
| `+internal/session/allocation_configuration.go`, `internal/session/configuration.go`, `internal/session/router.go` | T13；allocation_configuration.go T13 → T21（仅每次Store后的generation通知，含恢复）；router T13 → T14 |
| `+internal/session/allocation.go` | T14 → T15（含无发送prefix-skip接口跟进）→ T16 → T14 cold跟进；`internal/session/router.go` T14 → T15（跟进仅必要窄改）→ T21（仅通知与纯内存授权桥）→ T14 cold跟进（仅owner元数据）；邻近entry/continuation测试归T15跟进 |
| `internal/session/primary.go` | T15 |
| `internal/session/failover.go` | T16（含终态guard跟进session轨）→ T19；`+internal/session/allocation_retry.go` T19 |
| `+internal/app/allocation_dispatch.go`, `internal/app/dispatch.go`, `internal/app/failover_dispatch.go` | T17（prefix-skip跟进仅allocation_dispatch.go/failover_dispatch.go及邻近测试）；allocation_dispatch T17 → T21；failover_dispatch T17 → T20 → T21 |
| `+internal/app/allocation_retry.go` | T18 → T20 → T21 |
| `+internal/store/allocation_observation.go`, `internal/store/history.go`, `internal/store/snapshot.go` | T22在T10前完成；T10执行期跟进仅可串行窄改observation.go的Entry授权私有事务helper，不改公开RecordAllocation权限；其余任务只消费合同 |
| `+internal/control/allocation.go`, `internal/control/failover.go`, `api/control.openapi.yaml`, `api/README.md` | T23；cold跟进仅allocation.go/OpenAPI/README归T23 |
| `internal/control/routing_preview.go`, `internal/control/dto.go`, `internal/control/decode.go` | T24；dto/decode T24 → T23 cold跟进；configuration.go复用T01组解码，无预定改动 |
| `+internal/app/allocation_projection.go`, `internal/app/routing_preview_control.go`, `internal/app/routing_snapshot_validation.go` | T25；projection/validation T25 → T26（含cold跟进）；preview仅T25 |
| `internal/app/routing_snapshot.go`, `internal/app/history_control.go` | T26 |
| `internal/app/snapshot_budget.go` | T26 cold跟进，仅等待collection的既有512KiB预算 |
| `apps/gui/src-tauri/src/control.rs` | T27 |
| `apps/gui/src-tauri/src/control/tests.rs` | T27，cold跟进只改tests，不改raw transport |
| `+apps/gui/src/control/allocation.ts`, `apps/gui/src/control/config-client.ts`, `apps/gui/src/control/routing-decode.ts` | T28；routing-decode.ts T28 → T29 |
| `apps/gui/src/control/api/schema.d.ts`, `apps/gui/src/control/api/decode.ts` | T29；allocation.ts T28 → T29 cold跟进（共享collection类型） |
| `apps/gui/src/composables/useConfiguration.ts`, `apps/gui/src/composables/usePolicyDraft.ts`, `apps/gui/src/composables/useRouteDraft.ts` | T30 |
| `apps/gui/src/components/routing/GroupEditor.vue`, `apps/gui/src/components/routing/GroupsTab.vue`, `apps/gui/src/routepure.ts` | T31 |
| `+apps/gui/src/components/routing/AllocationTree.vue`, `apps/gui/src/components/routing/ActualOrder.vue`, `apps/gui/src/pages/LiveRouting.vue` | T32 |
| `apps/gui/src/components/RequestDecision.vue`, `apps/gui/src/pages/Requests.vue` | T33 |
| `+tests/integration/allocation_groups_test.go`, `+tests/compatibility/allocation_scope_test.go` | T34 |
| `+tests/integration/allocation_lifecycle_test.go` | T35 |
| 无产品文件；现有验证入口 | T36 |

### 当前排他交接表（覆盖上表的历史移交状态）

以下为当前并行批次的写权限；每个 worker 拥有完整垂直关注点及直接测试，不因模块内一行 helper 反复交接；不同时增开同模块 worker。唯一 checkout 保留现有全部 dirty/WIP，不复制到新 worktree，不自动 stage/commit。

| 当前 owner | 独占写文件/边界 | 只读/交接 |
|---|---|---|
| T26 Go/API `ses_e2789df58ffea0sTxlNCdiHEat` | 沿原 assignment 继续：`internal/session/{router,allocation}.go`；`internal/app/{allocation_projection,routing_snapshot,routing_snapshot_validation,snapshot,snapshot_budget,history_control}.go`；`internal/control/{allocation,dto,decode}.go`；`api/{control.openapi.yaml,README.md}`；这些模块的直接 Go tests | 不停工、不重派、不缩窄原 fixwave3 assignment；session owner/lifecycle、app 投影、control 边界仍分关注点审阅，不捆成一次大审阅；UI 不写这些文件 |
| T32 | `apps/gui/src/components/routing/{AllocationTree,ActualOrder}.vue`、`apps/gui/src/pages/LiveRouting.vue`；`apps/gui/tests/routing/allocation-preview.test.ts`、`apps/gui/tests/live-routing.test.ts` | C5 类型/decoder/fixtures 只读；必要邻近 caller 仅在无人持有且协调者登记排他转交后纳入，不扩 feature |
| T33 | `apps/gui/src/components/RequestDecision.vue`、`apps/gui/src/pages/Requests.vue`；`apps/gui/tests/allocation-history.test.ts`、`apps/gui/tests/routing/request-decision.test.ts` | 不写 T32 文件，不依赖其未交付组件来开工；C5 类型/decoder/fixtures 只读 |
| T34 test-only | `tests/integration/allocation_groups_test.go`、`tests/compatibility/allocation_scope_test.go` | 只消费冻结边界；生产缺陷回原 owner，不改产品 helper |
| T35 test-only | `tests/integration/allocation_lifecycle_test.go` | T34 fixture 边界稳定即可独立写本文件；不写 T34 文件，不为并行新建脚手架 |
| 协调者／review／verification | 协调者单点登记接口/owner 交接；review 与 verification 不写产品/测试文件，修复仍交原 owner | `apps/gui/src/control/{allocation.ts,routing-decode.ts,api/schema.d.ts,api/decode.ts}`、既有共享 fixtures 已冻结；无并发写 owner，必要变更由协调者定单一 owner 后串行交接 |

- T32 的 AllocationTree 是其单一 owner 组件；T33 首版直接消费既有 `AllocationObservation`/history 类型，无新增共享 UI 组件前置。确需复用时，协调者仅冻结最小现有 C5 类型 props，由 T32 产出、T33 只读消费；禁止双方互改，禁止借此重做设计或添功能。

## 2. 依赖图与并行车道

### 集成／最终验收 DAG（原关口不变）

下图箭头表示集成/验收证据必须合流，不一概表示 consumer 不可开始开发；§1 文件 owner 排他始终有效。

```text
T01 → T02 → T03 → T09
T04 → T05 → T06 → T07
T08 → T09 → T10
T08 → T22 → T10 → T11 → T12 → T13 → T14 → T15 → T16 → T19
T03 + T07 + T10 + T13 + T22 → T14
T07 + T15 + T16 + T22 → T17
T17 + T18 + T19 + T22 → T20
T07 + T20 + T22 → T21
T03 + T22 → T23 → T24
T03 + T05 + T06 + T23 + T24 → T25
T16 + T21 + T22 + T25 → T26
T24 → T27
T24 → T28 → T29 → T30 → T31
T25 + T26 + T29 + T31 → T32 → T33
T21 + T26 + T27 + T33 → T34 → T35 → T36
```

### 开发 DAG（冻结合同可先消费）

```text
T01 → T02 → T03 → T09
T04 → T05 → T06 → T07
T08 → T09 → T10
T08 → T22 → T10 → T11 → T12 → T13 → T14 → T15 → T16 → T19
T03 + T07 + T10 + T13 + T22 → T14
T07 + T15 + T16 + T22 → T17
T17 + T18 + T19 + T22 → T20
T07 + T20 + T22 → T21
T03 + T22 → T23 → T24
T03 + T05 + T06 + T23 + T24 → T25
T16 + T21 + T22 + T25 → T26
T24 → T27
T24 → T28 → T29 → T30 → T31
C5冻结 + T29 + T31 → T32
C5冻结 + T29 → T33
C5冻结 → T34
C5冻结 + T34夹具边界冻结 → T35
T35 → T36
```

`C5冻结`是已就绪合同/fixtures 的外部输入，不是新增任务；T34夹具边界冻结仅为既有测试边界可消费，不等于 T34 验收通过。T34/T35 只在有独立 test-only 工作时前置，不要求新公共 harness。

| 任务 | 开发可开始的输入 | 集成／最终验收仍等待 |
|---|---|---|
| T32 | 已冻结 C5、T29 类型/strict decoder/fixtures、已完成 T31；不等 Go producer 最终验收 | T25/T26/T29/T31 全到，与真实 producer 合流验收 |
| T33 | 同一 C5/T29 history fixtures；与 T32 无共享文件可并行，不等 T32 或 T26 最终验收 | T26/T29/T32 及原上游验收证据 |
| T34/T35 | 独立测试文件按上图先写；fixture 只证明 consumer 行为 | T34 仍等 T21/T26/T27/T33；T35 仍等 T34 与既有并发合同；T36 仍等 T35 的同源检查点 |

- 保留首轮任务编号方便审阅定位；T22的实际执行/正文位置前移到T10之前，不能按数字跳过producer。
- A车道T01–T03、B车道T04–T07、C车道T08、D车道T18可同时开始；T08后T22与T09无共享文件可并行，T09还等T03，两者完成才开T10。
- T13等T03/T09/T12；T14等T03/T07/T10/T13/T22；T17等T07/T15/T16/T22；T20明确等T19，图中合流须全部满足。
- T10执行期跟进仅消费原T08/T09/T22合同，先产出EnterAllocationPath再接续T14；不依赖T14/T15/T17，不形成反向依赖。T14先提供Entry准备/提交桥，T15随后提供冻结cursor，T17才在合法推进后接hook。
- prefix-skip沿既有T14→T15→T17交接：T15复用准备读逻辑产出接口，T17消费；planner仅写本plan，与implementer代码轨无共享文件可并行，不改变原DAG。
- 本次planner只写plan，与store跟进无共享文件可并行；T14的Entry接线等待store producer及独立审阅，不与其编辑store私有helper。
- T16终态guard跟进的session轨（failover.go及邻近session测试）与store轨（attempts.go/allocation_finalize.go及邻近store测试）按C3/C4冻结合同可并行，各自独立审阅后合流；二者不编辑plan/spec，不改变任务DAG。
- T21 support API由T21产出并消费，沿既有T13/T15→T21串行交接session文件；本次planner仅写plan，与implementer的session/app代码轨无共享文件可并行，原DAG不变。
- cold跟进沿原producer→consumer交接：T14 owner元数据、T23闭合wire分别在上述文件owner移交后产出，T26消费，T29解码后交T32；只是既有T26 fixwave内补合同，不扩DAG。session、control/API、app、GUI、Rust tests轨无共享文件可并行，依赖的接线仍等producer；同轨共享文件串行且生命周期关注点单独审阅。planner仅写本plan，与代码workers无共享文件。
- T23等T03/T22，可与T10–T21并行；T26只读事实，不能成为上游写入producer，否则会形成依赖环。
- T27 与 T28–T33 无共享文件，可在 T23/T24 后并行；Go 投影 T25/T26 可与二者并行。
- T30–T33按开发 DAG 推进；T25/T26→T32 与 T32→T33 保留为集成/验收依赖，不阻挡冻结合同下的独立开发；fixtures PASS 不能称 producer 或端到端 PASS。
- 每个并发/取消/生命周期任务独立审阅再移交：T06、T07、T09–T16、T19–T21、T35；不以一次总审阅掩盖竞态。

### 当前调度与验证预算

- 初始最多 2 个实施 agent：正在运行的 Go/API 占 1 槽，本 planner 结束后 T32 占另一槽；T33 排下一个空闲槽。确认会员额度稳定且有余量后才升到 Go/API+T32+T33 共 3，不假定已有余量。
- review/verification agent 同样计入总 agent 余量，不能把额外审阅者当免费并发；额度报错即降并发/排队，不换默认 implementer 模型/provider、不停其他会话、不付费升级、不改用户 OpenCode 配置。
- 完成回报即释放该任务槽；用完成通知交接，不轮询进度、不无限增 agent。合同稳定且关注点完成即可首审，无须等整条链；已关闭模块不重复全审，最终全任务独立 review 预算保留。
- 既有 P2 流程保持：一次 review→一次 fix→必要 rereview，再按既定条件 General 一次；不因提速删安全、边界或生命周期校验。
- worker 只跑本模块 target tests、相关 typecheck、触及文件 gofmt/diff；父会话独立跑一个 target check。任务内 GREEN 完整命令仍是集成/最终验收要求，不默认每次 worker/fixwave 都跑 full GUI/full app。
- GUI target：在 `apps/gui` 跑 `bun x vitest run --maxWorkers=1 <本 owner 测试文件>` 与 `bun x vue-tsc --noEmit`；Go target 沿各任务的 `go test ... -run ... -count=1`。native target 仅相关 test filter；每项报告实际命令/退出状态，不以 typecheck 替代行为测试。
- full GUI（check/build）、full app、native 全套及跨包 race 共用单一重验证槽，按有意义的 source checkpoint 批次串行跑；不与另一个大 race/full app 争 CPU，不每轮重复。固定检查点后 review 可在 agent 余量内并行，但不再开第二重验证。
- 预计 >15 分钟的验证单列长轨，由协调者向调用者问一次“source 落地/trial 与验证并行，还是验后落地”；未答不扩大此前单项并行授权，不阻塞独立开发，也不把 source 落地/trial 冒充最终验收。无 commit/push/merge/install/publish/数据库操作授权。
- 回报固定包含 owner/文件、Commands、PASS/FAIL/NOT_RUN、未满足开发/验收依赖及 known partial；合同夹具、raw transport 单测不代表端到端。已有 session 单包 race 275.519s PASS 仅是其日志证据，不是最终全仓 race PASS。

## 3. 精确目标接口合同

### C1. 策略树与实质规则身份（producer T01–T03）

- T01：`KindAllocation = "allocation"`；`Group.Mode string`，JSON `mode,omitempty`，只允许 allocation 必填的 `sequential|balanced`。
- T03：`ExecutionTree{Items []ExecutionNode; EvaluatedAt time.Time; HasAllocation bool; Errors []ScheduleError}`。
- HasAllocation来自路由静态可达结构，不能用它代替每次发送的actual scope；未命中的allocation分支不因此获得新发送语义。
- T03：`ExecutionNode{Key,Kind,GroupID,Mode string; Card Card; Source []Step; Conditions []ExecutionCondition; Children []ExecutionNode}`；Kind 为 `provider|failover|rules|allocation`。
- T03：`ExecutionCondition{RuleID,ScheduleID,State string; Trace *targetgroup.ConditionTrace}`；State=`matched|not_matched|unavailable`，保存至首个命中为止的条件结果，else保留来源。
- `Key` 是本次冻结树的来源位置键；绑定身份仍是 group ID，不能把位置键或成员序号写成稳定成员身份。
- rules 节点只保留本次命中 child，Source 保留 rule/else 来源；全量可达性仍由既有 Reachable 检查，不能只查命中分支。
- T03：`(*Compiled).Execution(items []Card, at time.Time) ExecutionTree`；纯计算，不看容量、凭据、会话或健康 owner。
- T03：`(*Graph).ExecutionTree(endpointID string, at time.Time) (routepolicy.ExecutionTree,error)`。
- T03：`RuleIdentity{EndpointID,GroupID,Fingerprint string}`；`(*Graph).AllocationRules() []routepolicy.RuleIdentity`。
- Fingerprint为规范化结构的SHA256（64字符十六进制），包含模式、成员身份/顺序、影响路径的嵌套结构/条件/模型可达性；不含名称、限额、TTL、无关路由及自然求值时间。
- `Graph.Plan`/`NextPlanChange` 的旧路由结果不变；有 allocation 的路由使用树观察，不能给每会话均衡伪造全局唯一 primary。

### C2. 同引擎观察、选择与等待（producer T04–T07）

- 沿用 `Holder{Session,Route string}`、`Want{Provider,Model string; Tokens int64}`、`TryAcquire(Holder,Want)(*Ticket,error)`。
- 沿用 `(*Engine).Publish(cfg Config)`、`DropHold(h Holder)`、`WaitSpec{Holder Holder; Wants []Want; Hot int}`、`(*Engine).Wait(ctx context.Context,spec WaitSpec,deadline time.Time)(int,*Ticket,error)`；旧 hot/顺序、单 timer、取消退款与发布唤醒语义不变。
- 沿用 `Ticket.Dispatched()`、`Ticket.Finish(Finish)`、`Finish{Tokens *int64; Hold *Hold}`、`Hold{StrongUntil,ExpiresAt time.Time}`、`Full{RetryAt *time.Time}`；未发送 `Finish(Finish{})` 退款，已发 nil Tokens 保估算，完整规范化 usage 按原 prompt+output 饱和求和结算，不重复计数或改原生协议用量来源。
- 已有 `(*Engine).Snapshot(maxHolds int) Snapshot` 是纯观察，保留其 configured scopes/holds/rates/waiting/RetryAt 既有合同；它没有 holder-relative Effective、独立 Pending 或无限额全流量账本，不能冒充 Inspect 或用先 Snapshot 后授票排名。
- 全局门仍是独立 `gateway.Limiter` 的 `Acquire(ctx context.Context,drain <-chan struct{},wait time.Duration)(time.Duration,error)`、`Release()`、`SetMax(max int)`；不并入 Engine，不改变全局名额生命周期。
- T04 将所有真实流量纳入同一账本，包括 unlimited/rate-only 旧路径；现基线无限额可能 nil ticket、仅 concurrency>0 计数的缺口须补齐，存续 scope 改/取消 limits 不清零 pending/inflight；无 allocation 的排序、hold、rates 及结算不变。
- T05：`ScopeLoad{Concurrency *int64; Inflight,Pending,Held,OwnReusable,ReclaimableWeak,Effective int64}`；nil 分母不是零或未知计数。
- T05：`EntryLoad{Want Want; Known bool; Provider,Model ScopeLoad; Full *Full}`；`Inspection{AsOf time.Time; Entries []EntryLoad}`。
- T05：`(*Engine).Inspect(h Holder, wants []Want) Inspection`；同锁同一时刻观察，只计算过期/可回收影响，不实际 purge、回收、refill、授票或改队列。
- T05：`(*health.Tracker).GateReadOnly(id health.Identity,order uint64) health.GateResult`；已有 `CoolingReadOnly(config,provider,model string)*time.Time` 不足以替代它；只读检查已知identity/order/fence、cooling及owner busy，不claim、分配scope、改LRU/时钟或凭据，最终仍须 `Reserve(id Identity,order uint64)(*Ticket,GateResult)`。
- `Effective = Inflight + Pending + Held - OwnReusable - ReclaimableWeak`；同票 pending→inflight 只迁移一次；只减依法可回收的弱保留。
- T06：`SelectNode{Key,Kind string; Want *Want; Children []SelectNode}`；Kind 为 `leaf|first|sequential|balanced|bound`，树不含回调。
- `first` 只暴露结构/健康允许的当前入口，容量满不提升内部 HTTP 后备；`bound` 恰一个 child；HTTP 后备由 session cursor 后续显式推进。
- T06：`SelectDecision{NodeKey,MemberKey,Comparison string}`；Comparison 为 `ratio|count|ordered|bound`，回退仅属于该节点。
- T06：`Selection{Want Want; Path []string; Decisions []SelectDecision; AsOf time.Time}`。
- T06：`(*Engine).SelectAcquire(h Holder, root SelectNode) (Selection,*Ticket,error)`；同锁自底向上算入口、评分、最终只授一票。
- T06：`(*Engine).InspectSelect(h Holder,root SelectNode)(Selection,Inspection,error)`；用同一纯selector只计算参考，不授票；T25预览复用它，不能复制一套排名算法。
- 全满返回现有 `*Full`，保留并发/速率原因；结构空集合是本地输入错误，不能当容量满；不得逐候选 TryAcquire 再退款排名。
- T07：`SelectWaitSpec{Holder Holder; Root SelectNode}`；`(*Engine).WaitSelect(ctx context.Context,spec SelectWaitSpec,deadline time.Time)(Selection,*Ticket,error)`。
- WaitSelect 复用原有队列优先/唤醒机制，但每次 grant 都运行同一树选择；不能调用旧 Wait 后接受其“首个可发”作为 balanced 结果。
- 已绑定本地等待的 root 为确定目标的 bound 单叶；热提供商不能把它扩展到成员外或内部后备。
- 复用 `ErrWaitExpired`、`ErrRepublished`；发布唤醒后由外层重查授权/健康，树的条件求值时刻不变；不得锁内回调 session/store。
- 取消与 grant 竞态最终只交付一票或归还一票；不持 capacity 锁做任何 I/O，不与 session/health/DB 锁嵌套。

### C3. Durable epoch、初选 CAS 与终态（producer T08–T16及前置T22）

- T08 的 011 创建：`allocation_publication` 单例 journal/counter、当前 `allocation_rule_epochs`、`allocation_bindings`、`allocation_continuations`、`request_allocations`。
- `allocation_publication`：单例key=1，`next_epoch`正整数，`active_disk_revision`可空64字符十六进制摘要，pending的base/candidate磁盘摘要与规则JSON必须整组存在或整组为空；计数溢出明确失败。
- `allocation_rule_epochs`：PK(endpoint_id,group_id)，fingerprint为64字符十六进制摘要、epoch正整数；仅当前集合，删除/重建靠单调counter区分，不靠永久墓碑。
- `allocation_bindings`：PK见下；member_kind仅provider/group，member_id合法slug，rule_epoch/revision正整数；不添加provider唯一约束。
- `allocation_continuations`：PK(session_hash,endpoint_id)，保存provider_id/model_id/head_request_id与严格path_json，读取必须与原续接状态匹配；不是第二份TTL算法。
- `request_allocations`：PK(request_id)，严格record_json随原request保留；path/record JSON均受既有64KiB详情界限及更紧的MaxDepth/MaxAttempts结构界限，whole-response预算仍另查。
- 所有HMAC/request/hash/slug沿用现有长度/类型校验；新表父关联由T12同事务清理，不通过改旧DDL增加约束或无界孤儿承诺。
- 绑定 PK `(session_hash,endpoint_id,group_id)`；member kind/id、正整数 rule_epoch/revision；不以最终 provider 替代 member。
- T09：`AllocationEpoch{EndpointID,GroupID,Fingerprint string; Epoch int64}`；`AllocationPublication{BaseDiskRevision,CandidateDiskRevision string; Rules []routepolicy.RuleIdentity}`。
- T09：`(*Store).StageAllocationRules(ctx context.Context,p AllocationPublication) error`；持久准备旧/新 revision 和规则集合，未决时禁止新 allocation CAS。
- T09：`(*Store).ResolveAllocationRules(ctx context.Context,diskRevision string,rules []routepolicy.RuleIdentity)([]AllocationEpoch,error)`；有journal时磁盘为旧则撤销准备，为新且规则一致则原子激活，为其他则拒绝，不猜。
- 无journal的首次启动/合法离线编辑以已严格编译的diskRevision+rules协调当前集合，保留未变规则epoch、为新/变更规则发新epoch；这不允许忽略未决journal或从provider绑定回填节点。
- diskRevision仅为实际私有router.json字节的SHA256，不是随机`View.Revision()`/control base_revision；后者不保存在router.json，重启后不能用它解决journal。
- T13在`internal/credentials/router.go`提供`ReadRouterSnapshot(path string)(RouterDocument,string,error)`：同一次既有私有有界读取同时ParseRouterForLoad并摘要原始字节；ReadRouter可复用它，不二次读取拼接版本。
- T13同时提供`RouterWriteDigest(doc RouterDocument)(string,error)`：与WriteRouterContext共用同一已校验json.Marshal编码字节路径算candidate摘要；提交后/启动时再ReadRouterSnapshot核对实盘，Rules来自这同一份文档的编译图。
- epoch 从持久单调序列分配，不复用；删除后可删当前规则行但不能回退序列；重建相同 ID/相同 hash 也获新 epoch，避免无限 tombstone。
- T22前置定义共享值类型：`AllocationMember{Kind,ID string}`；`AllocationStep{NodeKey,GroupID string; Member AllocationMember; RuleEpoch,BindingRevision int64}`。
- T22：`AllocationPath{Source []routepolicy.Step; Nodes []AllocationStep}`；实际Nodes最多MaxDepth，重复group绑定只存一次，Source仍保留实际来源；T10不重复定义这些类型。
- T10：`AllocationDecision{GroupID string; Member AllocationMember; RuleEpoch,ExpectedRevision int64}`；ExpectedRevision=0 仅表示该键不存在。
- T10：`AllocationState{HeadRequestID *string; Bindings []AllocationStep; Continuation *AllocationPath}`。
- T10：`(*Store).LoadAllocationState(ctx context.Context,hash,endpoint string)(AllocationState,error)`；不存在保持明确空，不从 provider/model 反推。
- T10：`AllocationTurnStart{Turn TurnStartInput; ExpectedHead *string; Decisions []AllocationDecision; Path AllocationPath; Observation *AllocationRecord}`。
- T10：`AllocationCommit{Path AllocationPath}`；`(*Store).StartAllocationTurn(ctx context.Context,in AllocationTurnStart)(AllocationCommit,error)`。
- 同事务检查 session head、每节点 revision、持久规则 epoch、publication 已决；写 Turn/初选全部节点及 path，任一冲突全部回滚，返回 `ErrAllocationConflict`。
- T10：`(*Store).RecordAllocationLocalEnd(ctx context.Context,in TurnStartInput,c Completion,observation *AllocationRecord) error`；首票前全满/取消同事务写零attempt终态与实测等待，不建节点绑定、不覆盖既有continuation/head；admitted provider不宣称真实派发。
- T10执行期跟进：`AllocationEntryStart{RequestID,SessionHash,EndpointID,ModelID string; ExpectedHead *string; Decisions []AllocationDecision; Path AllocationPath; Observation *AllocationRecord}`。
- T10执行期跟进：`AllocationEntryCommit{ActualPath AllocationPath; Observation AllocationRecord}`；`(*Store).EnterAllocationPath(ctx context.Context,in AllocationEntryStart)(AllocationEntryCommit,error)`，返回型不是初始Start使用的AllocationCommit。
- Entry的ExpectedHead/Observation必填；同事务验证既有inflight request及其session/endpoint/model身份、`currentHead == *ExpectedHead == RequestID`、publication已决，以及完整actual/proposal路径所有节点的epoch/revision；任一失败全回滚并返回冲突。
- Entry不插新request，不改开始/活动时间、成功provider binding或attempt count，已有A attempt原样保留；完全不触allocation_continuations，不改011 DDL。
- Decisions/Path须覆盖完整实际/提议路径；仅缺失或epoch确已失效的节点写初选，有效绑定只校验不改；合法HTTP后备的candidate member可与既有有效绑定不同，不因此拒绝outer proposal。
- ActualPath保留实际/提议成员并返回事务后的revision基线，仅供下一attempt证据，不代表binding成功；完整ActualPath经StartAttempt落盘后，只有T11 completed成功屏障才重绑outer proposal。
- Entry仅在全candidate path成员均已持久确认时更新Observation.Path；否则保本request旧confirmed path，旧无则nil；返回Observation必须与持久化一致，并保留所有既有actual attempt prefix/等待。
- Entry幂等先验证当前head/epoch/inflight；仅同Sequence、canonical内容一致且可证明完整后态时无写返回；低序、同序异值、stale/new head/terminal均冲突，partial proposal证据不足须冲突重读，不能凭旧confirmed Path冒充幂等。
- 普通RecordAllocation仍不能改confirmed Path；Entry可复用或窄增私有授权事务helper，但不能静默忽略Sequence仍报告绑定成功，观察冲突须与节点写一起回滚。真实uncommitted guard若仅runtime持有，由调用链保证，不伪造持久false证据。
- T11：`AllocationFinalization{Decisions []AllocationDecision; Path AllocationPath}`；`FailoverFinalization.Allocation *AllocationFinalization` 使用 `json:",omitempty"`。
- T16跟进store轨：`FailoverFinalization.AllocationTargetGuard func(activeDiskRevision string) bool` 使用 `json:"-"`，由C4 session轨逐次提供；Start/Finalize公开签名、AllocationFinalization及011 DDL均不变。
- T11：`AttemptStart.Allocation *AllocationRecord`、`FailoverFinalization.AllocationRecord *AllocationRecord`为可选快照，后者`json:",omitempty"`；分别在原StartAttempt及FinalizeFailover事务调用T22写入helper，不另开事务拼接终态。
- `FinalizeFailover(context.Context,FailoverFinalization)(BindingResult,error)` 签名不变；换员和 completed/no relay error 的终态同事务、同 head/revision/epoch 栅栏。
- T16跟进store轨在原BEGIN IMMEDIATE writer事务内，以持久allocation facts识别请求（含离开子树后的outer legacy成功），不凭Allocation=nil/最终attempt为legacy绕过journal或guard；纯legacy-only行为不变。
- 尚inflight的allocation请求先检查publication无pending且active有效，再调用guard(active_disk_revision)，通过后才检查head/epoch/revision CAS；guard缺失或false均不获绑定所有权，不把拒绝变成store错误。
- configStage/Resolve与Finalize共用原writer；发布顺序为pending→stage/save/resolve→runtime→ready。已完成publication使guard读取新目标，Resolve后runtime尚未更新仍pending而拒绝；guard通过后，后续publication的持久stage必须等终态commit，不能先越过同一writer。
- publication/guard拒绝仍同事务提交真实terminal/attempt/usage/hash，保provider绑定、节点、continuation及原confirmed Path；已有AllocationRecord写为State=invalidated、Reason=target_removed，返回Owner=false，不先作outer legacy成功清理。
- Allocation与AllocationRecord均为空时序列化字节与旧摘要完全一致；MoveBinding既有摘要例外不改；guard不序列化、不入digest，原frozen job/path/proof及摘要不因逐次重建guard或拒绝而改写。
- 已terminal分支先核对冻结摘要，只读返回持久结果、不重新应用guard/CAS；持久invalidated结果始终Owner=false，目标恢复后迟retry不能宣成功、补绑或改终态。
- continuation path 与节点绑定分开保存，关联实际 provider/model/head 的既有续接状态；不改变 TTL/活动时间算法，不把准入换目标冒充成功换员。
- T12 清理跟随父 session 现有 10,000 行边界和 1,000 批次；每父最多 MaxGroups 节点，continuation 每父一份，request 记录跟随原 retention。
- 纯观察、未胜出分支、失败事务不能创建绑定；存储满/写失败明确失败，不转成无绑定随机路由。

### C4. Session 与发送桥（producer T14–T21）

- T14：`AllocationAdmission` 为不透明冻结请求；`(*Router).PrepareAllocation(ctx context.Context,endpoint,hash string,request gateway.ValidatedRequest,receipt time.Time)(*AllocationAdmission,error)`。
- T14：`(*Router).PrepareAllocationEntry(ctx context.Context,sel *RequestSelection)(*AllocationAdmission,error)`；沿用原selection的冻结view/Facts/requestID/lifecycle/deadline、真实attempt预算和去重集，不重新采当前graph或提前绑定未执行分支。
- T14：`(*AllocationAdmission).CapacityTree(excluded []string) capacity.SelectNode`；excluded 为本次健康/凭据不可发的来源键，不能改时间或扩大授权。
- T14：`(*Router).CommitAllocation(ctx context.Context,a *AllocationAdmission,pick capacity.Selection,guards ...func(configured.Route,string,uint64)error)(*RequestSelection,string,error)`；凭据解析/选中health guard均在cap/session/DecisionRW锁及DB事务之外，完成重查才CAS；返回key不留存观察。
- Commit初始admission调用StartAllocationTurn；late admission调用EnterAllocationPath，接纳EntryCommit.ActualPath及持久一致Observation并返回原selection，不另建request/selection或重置生命周期；Start/Finalize原公开签名不变。
- T14：`(*Router).RefreshAllocation(ctx context.Context,a *AllocationAdmission) error`；只重读 CAS 胜出的绑定/head，在原冻结树、epoch、总时限内协调，冲突不消耗真实发送。
- T14：`(*Router).EndAllocationAdmission(ctx context.Context,a *AllocationAdmission,code string) error`；仅初始admission未交付RequestSelection时经RecordAllocationLocalEnd记录零发送终态；late退出只释放本次准备资源，失败由原request终态链处理，不能零发送LocalEnd；成功Commit后不得再结束同一准备态。
- T15：`(*RequestSelection).AllocationPath() *store.AllocationPath`；`(*RequestSelection).ActualScope() string` 为 `legacy|allocation`；不能按 provider 集合推导。
- T15：`(*RequestSelection).AllocationSourceKey() (string,error)`；仅返回当前legacy、无allocation祖先的provider叶occurrence来源键；无cursor时取原admission冻结first candidate的记录Source，缺失明确失败，不按provider反查。
- T15：既有`RoutingObservation`增加`Tree *routepolicy.ExecutionTree`；有树时不生成唯一balanced全局primary，旧路由原字段和行为不变。
- T15：`AllocationAdvance{Key,Cause string}`，Cause闭合为`http_rejection|health_skip|capacity_skip`；`(*RequestSelection).NextAllocation(step AllocationAdvance)(capacity.SelectNode,error)`仍仅接受前两者；内部后备优先，再按其余直接成员声明顺序返回外层，不重新按负载排名。capacity满/到期仍不是NextAllocation合法推进原因。
- T15：`(*Router).PrepareAllocationEntryAt(ctx context.Context,sel *RequestSelection,step AllocationAdvance)(*AllocationAdmission,capacity.SelectNode,error)`；只消费当前无allocation祖先的legacy叶真实无发送`health_skip|capacity_skip`，不接受HTTP原因或已在allocation内的调用；bound满仍只wait。
- EntryAt要求Key等当前source/leaf且该provider未started、无attempt；未知/非当前/重复key、terminal、新head、pending、epoch失效或真实发送预算耗尽均拒绝。锁外读取准备证据后短锁复核，校验/读取失败不改cursor或facts，不持锁I/O。
- 零attempt时按原frozen candidates的有序Source逐一验证，把cursor播在本次实际被skip叶；不能调用会把provider标attempted的旧seed。每个skip仅消费occurrence一次并复用nextLocked，不加入provider发送去重；连续legacy逐个运行原guard，rules保持冻结branch。
- EntryAt只返回下一入口及其祖先wrapper，不重选全路由；首遇allocation将完整members交selector，不先挑叶。合法零row入口仅此hook放行，不放宽allocation/nilPath的真实send授权，Store/Entry/Start公开签名及DDL不变。
- 成功consume后，select/commit失败不回退cursor、不重复advance；exhaust封口。CAS输家退票后RefreshAllocation并重建同一入口，不能重新消费skip或跳到其他入口。
- T16 将实际成功路径加入 Prepare/Retain/RetryFinalizeFailover；pending 屏障存在时不能按未提交绑定准入或乐观投影。
- T16 session轨每次Retry以当前Router及job原frozen、无密钥的完整target proof构建C3 guard；job不保存旧Router闭包，也不重建frozen path/终态payload或重新解析凭据。
- guard仅读immutable原子快照：`s1 := r.allocation.Load()`、`v := r.runtime.Load()`、`s2 := r.allocation.Load()`；要求s1==s2且同一ready状态、其diskRevision等于事务传入activeDiskRevision、当前graph的AllocationRules非空，再按冻结endpoint/provider/public model查当前目标。
- endpoint/provider/public model及proof/effective target一致后，完整`configured.SameTarget`比较ProviderID/API/BaseURL/UpstreamModel/Credential/CredentialDigest/Headers；缺proof、未知状态或任一不一致均false。全部allocation已移除亦拒绝，不能退入legacy-only绕过journal。
- guard不取任何锁、不读selections、不解析credential、不做I/O；diskRevision只核当前memory与DB一致，不与admission revision比较，rename/limits/TTL等非目标变化可通过。
- 成功读取持久终态（含invalidated拒绝）后接纳真实记录并清pending；仅真实store写/读错误继续元数据重试，不因guard拒绝或目标恢复重新挂屏障、补绑或发网络。
- T17：`allocationSendGrant`是不透明、单次移交的本次发送资源，包含capacity/health票、实际provider/model及health identity/credential order；不是新引擎。
- T17：`(*Dispatcher).beginAllocation(ctx context.Context,endpoint,hash string,request gateway.ValidatedRequest,receipt time.Time)(*session.RequestSelection,string,*allocationSendGrant,error)`；health owner与capacity必须一起交付，不能只返回cap票丢下owner。
- T17：`(*allocationSendGrant).take()(*capacity.Ticket,*health.Ticket)`转移并清空所有权；`(*allocationSendGrant).releaseUnsent()`对未移交资源各结算一次，capacity退速率预占，health复用既有abandonHealth（Local Finish＋Release）。
- T17将既有`runFailover(ctx context.Context,w http.ResponseWriter,sel *session.RequestSelection,initial ...*allocationSendGrant) error`接入首发；DispatchRequest收到grant立即defer releaseUnsent，legacy省略initial。首发核对route/identity/order后take到原send局部变量，不再Reserve；未take取消由grant退，take后由原send结算，外层defer为空操作。
- allocation逻辑请求总deadline在prepare/初次容量等待前建立并贯穿原send/relay循环，不在进入runFailover或CAS重选时重新起算；legacy路径原计时位置不改。
- 先冻结树及本地合法性；候选观察不抢 health owner；选中后释放 cap 锁，再取得选中 health owner/重查栅栏，最后 DB CAS；失败无发送并完整退票/owner。
- 选前健康只读筛除，选后仍用现有 Reserve；出现竞争重读绑定/重新选择，受原总时限/config guard 约束，不能重置预算或持锁 I/O。
- T17在CommitAllocation的无锁guard中用现有health.Reserve捕获owner；CAS输家/guard失败/返回前取消调用releaseUnsent，不经锁内callback；完整429后两票已结算，T20重试必须取得新grant，不能复用首发票。
- T17仅在合法冻结cursor推进后调用PrepareAllocationEntry/CommitAllocation；cap/rate/health资源仍由caller持有，CAS输家/退出归还once，移交send后由send owner负责，不为late entry重新冻结graph或预算。
- T17无发送prefix顺序固定为：真实legacy skip → AllocationSourceKey/PrepareAllocationEntryAt → 当前入口Select → 若进入allocation则同request CommitAllocation/EnterAllocationPath → authority path → BeginAttempt；中间legacy叶不调Entry，不把capacity_skip送入NextAllocation。
- T19：`AllocationRetryEvidence{Attempt int64; Outcome store.AttemptOutcome; Failure upstream.Failure; Complete,Uncommitted bool}`；不携原始错误正文/头。
- T19：`AllocationRetryPermit` 不透明、一次性；`(*Router).PrepareAllocationRetry(sel *RequestSelection,e AllocationRetryEvidence)(*AllocationRetryPermit,error)`；调用前该Outcome须已由FinishAttempt持久化，失败不发许可。
- T19：`(*Router).BeginAllocationRetry(ctx context.Context,sel *RequestSelection,p *AllocationRetryPermit,guards ...func(configured.Route,string,uint64)error)(*AttemptLease,string,error)`。
- 仅在已记录本次合格真实 429、actual scope=allocation、remaining N>0 时发 permit；普通 BeginAttempt 的 provider 去重保持，permit 不允许改 provider/path。
- T18：`retry429Hint(headers http.Header,received time.Time)(time.Duration,bool)`；`retry429Budget{used time.Duration}` 与 `remaining() time.Duration`、`charge(elapsed time.Duration)`。
- reset只接受单段非负十进制数＋`ms|s|m`，允许小数；不接收符号、指数、裸数、epoch、复合段或其他单位；时长溢出/不能安全表示则不可靠，不截断为立即重试。
- T20：`(*Dispatcher).waitAllocation429(ctx context.Context,sel *session.RequestSelection,delay time.Duration,budget *retry429Budget) error`；单调计时实际等待，容量等待另账。
- T21：`(*Dispatcher).waitAllocationCapacity(ctx context.Context,spec capacity.SelectWaitSpec,deadline time.Time)(capacity.Selection,*capacity.Ticket,error)`；首票前也可调用，外层持冻结admission/selection负责guard；取消/drain/发布退出并归还未用票。
- T21 support producer（`internal/session/router.go`）：`(*Router).AllocationPublicationChanged() <-chan struct{}`；consumer为T21 app等待桥。每次publication state Store后（含恢复）在wakeMu内close旧generation并replace；channel访问使用mutex，不称lock-free。
- T21 support producer（`internal/session/router.go`）：`(*Router).AllocationWaitAuthorityCurrent(a *AllocationAdmission,sel *RequestSelection) error`；consumer为T21首票前admission及已提交selection的等待桥。仅纯内存早拒绝，检查原request sequence/cell、同一Facts终态与finalize_pending屏障、冻结epochs/source及完整`configured.SameTarget`；不访问DB或解析凭据，不替代durable head/attempt CAS。
- consumer先订阅generation并释放wakeMu，再读publication state/运行guard；wake后先订阅新generation再重读。writer可Decision→wakeMu，consumer不得wakeMu→Decision嵌套，任何锁不跨wait。
- Pending只阻塞等待publication或原deadline，不当确定失效；跨generation仍为Pending须重新读取。ready且冻结授权合法时续用原deadline/readyAt/预算与候选；确定失效立即停止，闭合实际facts等待并退款未发送票。
- watcher由请求持有，随wait context退出；不加ticker或全局新总线。
- 容量等待沿前置的请求级容量截止，不因多次grant、CAS竞争或429再取票重开；容量等待与429累计60s分别记账。

### C4a. 请求事实的直接传递（T22先定义值/写入合同，T14–T21接线）

- T14在`internal/session/allocation.go`定义不透明`AllocationFacts`：仅请求身份、版本化AllocationRecord、短锁和当前等待单调起点；不含body/key，不另建store、事件总线、全局telemetry框架或无界队列。
- T14：`(*AllocationAdmission).Facts()*AllocationFacts`、`(*RequestSelection).AllocationFacts()*AllocationFacts`移交同一请求事实；初选CAS竞争沿用同一facts/预算，不为输家另发事件或创建绑定。
- T14：`(*AllocationFacts).Snapshot() store.AllocationRecord`深拷贝；`BeginWait(kind string,attempt int64,at time.Time) error`、`EndWait(kind string,attempt int64,at time.Time) error`为该类型方法，仅记本地状态/单调实耗，不做I/O。
- T14：`(*Router).FlushAllocationFacts(ctx context.Context,f *AllocationFacts) error`先复制并释放facts/session/decision锁，再调用T22的store.RecordAllocation；经`RuntimeObservation.Allocation *store.AllocationRecord`和`AllocationRequestID string`发布live事实，不建第二存储，旧request/head或已封终态事实不能被live Flush覆盖。
- 首票前尚无父request时Flush只发布受现有turnState refs约束的live快照；T14把Snapshot传入T10与父记录同事务落盘，StartAllocationTurn按同事务Commit.Path归一化确认Path；不先写不存在的父行。
- T14 cold producer：`RuntimeObservation`另增`AllocationModel string`、`AllocationReceivedAt time.Time`、`AllocationGeneration int64`、`AllocationPreAdmission bool`；与既有AllocationRequestID/SessionHMAC/EndpointID一并从冻结admission复制公共模型、receipt、`admission.current.Generation`及身份，不暴露整个admission，不采当前selection generation或provider/upstream model。
- cold live复用`(*Router).Observations() []RuntimeObservation`及既有≤10,000 turnState的single-owner边界，不建等待registry；Facts短锁clone后释放，再在`state.mu`复核requestID、pre-owner捕获的nextSeq基线，或已准入current sequence/done，以及pending屏障，才发布不可变观察；不得反序嵌套Facts/state锁或锁内I/O。
- Commit成功移交同RequestID的已准入owner并封闭旧pre-owner；End/取消也封闭旧pre-owner。已clone但迟到的Flush须重查封口/版本/owner，新head或pending后不得复活等待；不改原Session/Request强必填字段、TTL、活动时间或计数。
- late entry沿用同一Facts；只在EnterAllocationPath成功后接纳EntryCommit.Observation，ActualPath与confirmed Path分开，后续ForAttempt传完整ActualPath，不丢此前legacy attempts/等待。
- 无发送prefix-skip准备/consume无DB写，不建新head/request/binding，不改provider/活动时间/TTL，不重置发送N或总wait deadline；始终同一Facts，保prior legacy attempt prefix及等待，零attempt时Attempts为空、Path=nil；新入口原因initial而非http_failover，不伪造HTTP/dispatch证据。
- 配置失效原因由T14/T21从T13冻结的epoch/授权guard结果写入该请求facts；T13不反向消费AllocationFacts，不形成publication→事实producer→publication的依赖环。
- T16：`(*AllocationFacts).ForAttempt(number int64,scope string,path *store.AllocationPath) store.AllocationRecord`只生成不可变候选快照，交BeginAttempt→T11 StartAttempt事务；事务成功后才接受快照。真实派发/结果仍以原DispatchStarted/AttemptOutcome为准，不用候选项伪造发送。
- T17在普通send的BeginAttempt前携实际path；T19在BeginAllocationRetry复用ForAttempt，T20每次A→A都是新的编号/path项。逐attempt事实不从最终provider反推。
- T17的初次/绑定容量等待及T20的429等待，在真正进入/结束wait边界调用BeginWait/EndWait后Flush；EndWait恢复先前bound/unassigned/invalidated态。T21在所有取消/grant出口闭合同一区间；Waits仅累计已结束区间，未结算/恢复缺失明确未知，不填0。
- T16在Prepare/RetainFinalizePending中保旧确认Path并发布finalize_pending；冻结的终态快照仅放入PendingFinalization的AllocationRecord。T11在终态事务按实际head/revision/epoch CAS结果写确认Path；T16仅在成功返回后接受并发布，迟到Flush不能覆盖终态。
- 非关键中间Flush失败沿既有MarkTelemetryDegraded及显式不可用/陈旧语义，不伪造耗时、成功或重放；首选/attempt/终态事务中的观察写失败随原事务回滚/进入既有屏障。无额外后台补发，重试只复用冻结元数据。

### C5. 闭合 wire、大小与消费者矩阵（producer T22–T33）

- T22：`AllocationWait{Attempt int64; Kind string; ElapsedMS int64}`，Kind 仅 `capacity|upstream_429`；相同 attempt/kind 累加，最多 2×MaxAttempts，不保存原始响应头。
- 首票前等待归入将要发送的attempt编号1；若零发送终态，则仍只是一条等待，不创建虚假attempt/dispatch证据。
- T22：`AllocationAttempt{Number int64; Scope string; Path *AllocationPath}`；Scope=`legacy|allocation`，legacy路径nil；每已持久化attempt一项，最多MaxAttempts；是否真实发送独立看原DispatchStarted，未知不填true/false。
- T22：`AllocationRecord{Version int; Sequence int64; Scope,State,Reason string; Path *AllocationPath; Attempts []AllocationAttempt; Waits []AllocationWait}`，Version=1，Sequence为请求内正整数；顶层Scope不扩散为各attempt的执行scope。
- State=`unassigned|bound|waiting_capacity|waiting_429|finalize_pending|invalidated`；Path仅为已确认的节点路径，没有有效绑定则nil，逐次实际scope/path在Attempts中独立保留。
- Reason 为固定枚举 `initial|http_failover|target_removed|model_incompatible|member_removed|rules_changed|record_reclaimed`，无上游正文/私密值；等待状态不宣称换员成功。
- T22：`(*Store).RecordAllocation(ctx context.Context,requestID string,r AllocationRecord) error`；`(*Store).LoadAllocationRecord(ctx context.Context,requestID string)(*AllocationRecord,error)`；旧行 nil。
- T22：`writeAllocationRecordTx(ctx context.Context,tx *sql.Tx,requestID string,r AllocationRecord,terminal bool) error`是同store的有界校验/写入helper；RecordAllocation仅更新仍inflight且Sequence较新的记录，低序/已终态过期写无操作，同序同值幂等、不同值报冲突，不允许中间Flush写新成功Path或复活终态。
- T10/T11消费helper：父请求/初选、零发送终态、StartAttempt、FinalizeFailover均在各自既有事务落盘；terminal=true仅允许本地终态/Finalize路径使用，旧无字段摘要字节不变。T10 Entry另用C3窄授权私有事务helper按完整后态确认Path，不放宽普通RecordAllocation。
- T23：`AllocationCapabilities{Modes []string; Scope string; Retry429 string}`；wire exact 为 `{"modes":["sequential","balanced"],"scope":"actual_path","retry_429":"shared_attempts"}`。
- exact4 保留原四字段 `version/max_attempts/default_attempts/retryable_statuses` 加必填 `limits`；max_attempts=4、default_attempts=2，statuses 为 `[400,401,402,403,404,408,422,429,500…599]` 的精确升序唯一列表。
- limits exact 为 `{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128}`，无未知/可选替代字段。
- exact5 仅在 exact4 原形上令 version=5 并增加必填 allocation；limits 不可选、不可省略或伪造，allocation 形状见上；所有层未知字段/版本/枚举均拒绝。
- feature v3 仅保留来源表历史 SHA 的四字段真实 golden，不加入运行时 Capabilities union、不提供伪 v3 响应或兼容模式。
- T23：`AllocationTreeWire{Items []AllocationNodeWire; EvaluatedAt string; HasAllocation bool; Errors []routepolicy.ScheduleError}`；`AllocationNodeWire{Key,Kind,GroupID,Mode string; Card routepolicy.Card; Source []routepolicy.Step; Conditions []routepolicy.ExecutionCondition; Children []AllocationNodeWire}`。
- 树wire字段snake_case；provider不带group_id/mode，非provider有group_id，只有allocation有mode；card/source/conditions/children为显式字段，合法空数组不写null；ConditionTrace复用现有闭合schema。
- T23：`AllocationDecisionWire{NodeKey,MemberKey,Comparison string}`；`AllocationPreview{State,AsOf string; Tree *AllocationTreeWire; Loads []AllocationLoad; Decisions []AllocationDecisionWire; Pin *RoutingPin}`，State=`complete|truncated|unavailable`，unavailable时tree=null且不造参考胜者。
- T23：`AllocationLoad{NodeKey string; Known bool; Provider,Model AllocationScopeLoad}`；`AllocationScopeLoad{Concurrency,Effective *string}`；非安全数值/缺观察为 null，Known=false 不填零。
- T23：`AllocationMemberWire{Kind,ID string}`；`AllocationStepWire{NodeKey,GroupID string; Member AllocationMemberWire; RuleEpoch,BindingRevision string}`；`AllocationPathWire{Source []routepolicy.Step; Nodes []AllocationStepWire}`。
- T23：`AllocationAttemptWire{Number int64; Scope string; Path *AllocationPathWire}`；`AllocationWaitWire{Attempt int64; Kind string; ElapsedMS *string}`。
- T23：`AllocationObservation{State,Scope,Reason string; Path *AllocationPathWire; Attempts []AllocationAttemptWire; Waits []AllocationWaitWire; Revision,Generation string}`；epoch/revision用严格正十进制字符串，耗时非负十进制字符串或明确null，内部int64不变。
- T23 cold wire：`AllocationWaiting{Items []WaitingAllocation; Truncated bool}`；`WaitingAllocation{RequestID,SessionHash,Endpoint,Model,ReceivedAt string; Allocation AllocationObservation}`；wire仅必填`items/truncated`及item必填`request_id/session_hash/endpoint/model/received_at/allocation`，两层闭合、非null；`Snapshot.AllocationWaiting *AllocationWaiting`用`json:"allocation_waiting,omitempty"`，TS为`allocation_waiting?: { items: WaitingAllocation[]; truncated: boolean }`，present不可null。
- items≤50，按真实received_at降序、同刻request_id升序；身份/公共model/receipt来自C4a冻结元数据，received_at为RFC3339Nano。allocation限定scope=allocation、state=waiting_capacity、path=null、attempts=[]，waits只含真实已结束区间，不给正在等待区间填0；revision来自Facts.Sequence，generation来自AllocationGeneration，均沿用正十进制字符串。
- T26仅投影有效pre-owner且正处capacity wait、Path=nil/Attempts零项的观察；同RequestID与DB记录去重，commit后移交原durable session/request投影，不同时列等待，不伪造父行/attempt/provider binding。collection无provider/upstream_model/TTL/activity/usage，等待不混入既有counts。
- exact5且配置含allocation时可用观察必提供collection，无等待为`items:[],truncated:false`；exact4或pure legacy省略。不可用时省略而非冒充空；51个有效等待仅列排序前50且truncated=true，仍遵守完整snapshot≤512KiB，不改API3/capability version或冻结TUI。
- T24：`RoutePreview.Allocation *AllocationPreview`、`GroupPreview.Allocation *AllocationPreview`、`SelectionSummary.Allocation *AllocationPreview`、`RoutingSession.Allocation *AllocationObservation`、`RoutingRequest.Allocation *AllocationObservation`，均 `omitempty`；request detail 复用 RoutingRequest。
- allocation路由的SelectionSummary省略旧`routing`、使用`allocation`树和显式Pin；原`current`仍是旧选择/置顶元数据，不标成均衡会话结果；旧路由SelectionRouting原形保留。
- 树节点wire对应C1；Step沿用旧schema；时间RFC3339Nano，零时间不冒充有效观察；内部store/capacity结构不直接跨wire导致int/string或字段大小写漂移。
- JSON 中省略/空值/未知字段规则在 OpenAPI、Go DTO、Rust 传输边界和 GUI strict decoder 同步；结构判定不能靠 UI 重算。
- 配置/preview 请求≤256 KiB，preview/历史详情≤64 KiB，完整 snapshot≤512 KiB；树边界不扩大容量，既有有界投影不足时明确 truncated/unavailable 或原超界错误。
- T28：`decodeAllocationCapabilities(v:unknown): AllocationCapabilities`、`supportsAllocation(v:Capabilities):boolean`；TS Capabilities 为 exact4/5 union，共享必填 limits，只有 exact5 有 allocation；supportsAllocation 只认可完整验证的 exact5。
- T28在`control/allocation.ts`定义/导出C5全部共享TS wire类型；T29在`routing-decode.ts`实现`decodeAllocationPreview(v:unknown):AllocationPreview`、`decodeAllocationObservation(v:unknown):AllocationObservation`，供api/schema与decoder复用，避免循环import。
- T29 cold consumer：在`control/allocation.ts`补`WaitingAllocation/AllocationWaiting`共享类型，`api/schema.d.ts`接Snapshot可选collection，`api/decode.ts`以`decodeAllocationWaiting(v:unknown):AllocationWaiting` strict解码并复用既有observation decoder；拒null、缺必填、未知/重复字段、超50、非法身份/时间/排序及不符上述waiting/path/attempt约束。T32仅只读显示“本地容量等待 / 尚未分配”及截断/不可用语义，修正空态，不引入provider binding、TTL或历史详情行为。
- T30：保留`newGroup(kind:"failover"|"rules"):void`；新增`newGroup(kind:"allocation",mode:"sequential"|"balanced"):void`重载，由创建控件显式给模式，不把缺mode文档补默认。
- 新 GUI + exact4：保留既有观察、编辑/保存、选择/pin 和 limits 操作；禁 allocation 编辑/保存；document 含 allocation 时不得通过其他入口整份 PUT。
- 新 GUI + exact5：cap/document/观察闭合解码通过后允许 allocation 编辑/保存；未知 version/fields/kind/enum 或任一 decoder 失败均禁整份 PUT，不过滤后再保存。
- 旧 GUI（c42cddd）只认 exact4，拒 exact5 是安全关闭，不伪装4；Go/OpenAPI 声明5，Rust固定传输保留字段不降形，GUI按4/5矩阵解码。
- router6／`router-json-v6` 继续使用；旧 strict reader 拒 allocation/mode 是安全关闭，同 format ID 不承诺旧 Core 可读新 kind。包兼容/预检须保留真实 reader/writer 配对矩阵；不以删组宣称可降升级后的 DB。
- 传输沿用现有 allowlist，认证 token/保存密钥/原始会话标识不进 WebView；不加任意 URL、路径或方法入口。

## 4. 实施任务（每项独立 RED → 最小实现 → GREEN）

### T01 — 严格组联合类型

- Files Create: —；Modify: `internal/routepolicy/types.go`, `internal/routepolicy/decode.go`；Test Create: `internal/routepolicy/allocation_decode_test.go`。
- Consumes: 既有 `DecodeGroups(json.RawMessage,string)([]Group,error)`、Card；Produces: C1 `KindAllocation`、`Group.Mode`，签名保持。
- RED `TestAllocationDecodeClosedUnion`：sequential/balanced 往返保留 mode；旧 kinds 不出现 mode。
- RED 表：缺 mode、null、未知 mode、重复键、allocation+rules/else、failover/rules+mode、混合 provider/group 卡片全部报具体字段路径。
- 预期 FAIL：当前未知 allocation；只放宽 kind 会误收不合法字段。
- 最小实现：扩展 union 的 allowed/required 字段，不给默认模式，不宽松解码。
- GREEN（根）：`go test ./internal/routepolicy -run '^TestAllocationDecodeClosedUnion$' -count=1`。
- 标准：所有合法/拒绝表项符合断言，旧 kind 编码字节不变；无全局格式化。

### T02 — 嵌套、可达性和账号限制

- Files Create: —；Modify: `internal/routepolicy/compile.go`, `internal/routepolicy/validate.go`, `internal/credentials/router.go`；Test Create: `internal/routepolicy/allocation_validate_test.go`, `internal/credentials/router_allocation_test.go`。
- Consumes: T01 Group；Produces: 既有 `Compile`、`ValidateRoute`、`Reachable` 对 allocation 的完整遍历，签名不变。
- RED `TestAllocationStructureBounds`：成员 1/16 合法，0/17 拒绝；路由16/17、组64/65、时段64/65、深度4/5、循环、列表内重复卡片逐项验证。
- RED `TestAllocationReachableProtection`：双向嵌套、规则未命中分支也做模型/引用检查；32/33 rules 与必需 else 保持原界限。
- RED `TestAllocationRejectsNestedSubscription`：ChatGPT 订阅经任意组路径仍拒绝，既有 API Key 提供商合法。
- 预期 FAIL：现有 walkers 只认 failover/rules，可能漏查或把未知类型跳过。
- 最小实现：复用同一 reach/depth/cycle 与保存校验，不改账号登录、条件树限制或组级 attempts。
- GREEN（根）：`go test ./internal/routepolicy ./internal/credentials -count=1`。
- 标准：可达检查覆盖所有分支；同 provider 跨层引用不产生新容量身份。

### T03 — 保边界执行树与规则身份

- Files Create: `internal/routepolicy/execution.go`；Modify: `internal/configured/route_policy.go`；Test Create: `internal/routepolicy/allocation_execution_test.go`, `internal/configured/allocation_tree_test.go`。
- Consumes: T02 编译策略；Produces: C1 ExecutionTree/Node/RuleIdentity 及三个精确方法。
- RED `TestAllocationExecutionKeepsDirectMembers`：balanced[failover(A,B),C] 的直接成员数=2，B 是内部后备，不是第三评分入口。
- RED `TestAllocationFrozenRuleBranch`：冻结白天 A 后推进时钟到夜间，当前树仍 A，另一次 Execution 才 B；条件结果/trace可见，不可求值沿用 else/error。
- RED `TestAllocationRuleIdentityIgnoresCosmetics`：改名/限额/TTL 不改 fingerprint；mode/order/条件/嵌套选择实质变化会改。
- RED `TestLegacyPlanUnchangedWithoutAllocation`：旧 Plan/NextPlanChange 的 provider/source/时刻与基线完全相同。
- 预期 FAIL：仅有平面 Expand，边界与规则身份缺失。
- 最小实现：新增纯树，不替换旧 Expand；保来源 key 与重复组共享绑定身份，预览不做选择副作用。
- GREEN（根）：`go test ./internal/routepolicy ./internal/configured -count=1`。
- 标准：树保当前入口/后备、时间与来源；无 store/capacity/凭据 I/O。

### T04 — 全流量真实容量占用

- Files Create: —；Modify: `internal/capacity/engine.go`, `internal/capacity/rate.go`；Test Create: `internal/capacity/allocation_accounting_test.go`。
- Consumes: c42cddd 现有 TryAcquire/Wait/Ticket/Publish/DropHold、Snapshot 及原 usage 结算；Produces: C2 全目标 pending/inflight 计数与原票据签名，global gateway.Limiter 独立不改。
- RED `TestAllocationUnlimitedInflightSurvivesPublish`：无限额旧请求入场→pending=1，Dispatched→inflight=1/pending=0；同目标改限额/取消限额仍=1；Finish 后=0。
- RED `TestAllocationSharedScopeCounting`：不同路由/分支同 provider/model 共用 scope；不同 public model 共享 provider 但模型计数隔离。
- RED `TestAllocationAccountingDoesNotChangeLegacyHolds`：原自有/强弱保留、rate reserve/refund/settle 与 Snapshot 既有合同不变，Finish 两次不减为负数；rate-only 真实计数但分母仍 nil。
- 预期 FAIL：固定基线无限额可能 nil ticket，仅 concurrency>0 计数且没有独立 pending；不能把既有 Snapshot 存在当作全流量观察已完成。
- 最小实现：同引擎跟踪所有实际 ticket；只在无在途/保留且已不再引用时回收 scope；不另造 limiter。
- GREEN（根）：`go test ./internal/capacity -count=1`。
- 标准：旧流量也可真实观察；限额配置热更新不丢在途，不改变旧准入/hold 语义。

### T05 — 容量纯观察与健康只读筛除

- Files Create: `internal/capacity/inspect.go`；Modify: `internal/health/tracker.go`；Test Create: `internal/capacity/allocation_inspect_test.go`, `internal/health/allocation_gate_test.go`。
- Consumes: T04账本、现有health identity/fence/owner；Produces: C2 ScopeLoad/EntryLoad/Inspection、Inspect及GateReadOnly精确签名。
- RED `TestAllocationInspectIsPure`：连续两次 Inspect 后 holds、owners、rate ledger、队列、LRU/计数原样，只有返回观察时点可变化。
- RED `TestAllocationEffectiveOccupancy`：自有保留可复用、强保留不可抢、弱保留仅减依法将回收的份额，实际 hold 未被回收。
- RED `TestAllocationInspectOneInstant`：所有 Entries 同一 AsOf；unlimited 真占用非恒零；ratio 分母只来自 concurrency，rate-only 为 nil。
- RED `TestAllocationHealthGateReadOnly`：cooling/busy/过期identity返回对应gate，前后scope数/owner/LRU/ledger不变；不调用State的有副作用观察，也不替代最终Reserve。
- 预期 FAIL：当前没有 Inspect，TryAcquire 不能冒充观察。
- 最小实现：各owner锁内独立纯试算，不嵌套capacity/health锁，不推进账本；健康只读法补足现有CoolingReadOnly不含owner忙的缺口。
- GREEN（根）：`go test ./internal/capacity ./internal/health -count=1`。
- 标准：观察无票据/回收/速率变化；保留已有 Snapshot，不能用它替代 holder-relative Inspect。

### T06 — 原子树选择授票（单独并发审阅）

- Files Create: `internal/capacity/select.go`；Modify: —；Test Create: `internal/capacity/allocation_select_test.go`。
- Consumes: T05 纯试算；Produces: C2 SelectNode/Decision/Selection、SelectAcquire/InspectSelect精确签名。
- RED `TestAllocationBalancedScores`：A1/2 B3/10→B；加 C2/无限→A；A provider3/10/model1/2 对 B40%→B；单层上限、rate-only、无上限、同分顺序均列表断言。
- RED `TestAllocationLocalCountFallback`：只有包含无限额入口的当前节点 Comparison=count；父/兄弟仍按其自己的入口集合决定。
- RED `TestAllocationAtomicTreeSelection`：两个路由同时争同 provider limit1，最多一个 ticket；未胜出嵌套无票/绑定，候选试算不改保留。
- RED `TestAllocationInspectSelectMatchesGrant`：同一账本状态参考结果与实际grant相同，纯参考不改任何账本/owner，下一请求仍须重新选择。
- RED `TestAllocationCurrentEntryNotBackupPool`：内部 A 满不能把 B 提前升为该分支评分入口；sequential 前项可发即选，任一 rate/concurrency 满才考虑后成员。
- 预期 FAIL：平面 TryAcquire/先快照后占位会超配或错误比较后备。
- 最小实现：同锁递归求当前入口，balanced 只比较可发集合，比例用精确比较避免溢出，同分声明序；一次授最终叶票。
- GREEN（根）：`go test ./internal/capacity -run '^TestAllocation(Balanced|LocalCount|AtomicTree|CurrentEntry|InspectSelect)' -count=1`。
- 标准：N 个候选最多一票，provider/model 全局共享，无 session/store callback 或候选试占退款。

### T07 — 树等待与 grant/取消（单独生命周期审阅）

- Files Create: —；Modify: `internal/capacity/wait.go`, `internal/capacity/select.go`；Test Create: `internal/capacity/allocation_wait_test.go`。
- Consumes: T06 selection、c42cddd 原 WaitSpec/Wait 队列/timer；Produces: C2 SelectWaitSpec、WaitSelect，旧 Wait 分支不改成 balanced。
- RED `TestAllocationWaitRebalancesOnGrant`：先全满排队；唤醒时多个可发且比例不同，按最新树评分选 B，不因 A 在数组前而选 A。
- RED `TestAllocationBoundWaitOnlyTarget`：bound A 满、B 空闲仍不授 B；热提供商/旧 Wait 超时跳过逻辑不能改变 root。
- RED `TestAllocationWaitGrantCancellation`：取消/到期/Publish 与 grant 同时到达，返回一票或退回，pending/owner/速率预占最终归零，队列/timer 不泄漏。
- 预期 FAIL：旧 Wait 只给首个可发或 hot，不能满足 balanced 的唤醒选择。
- 最小实现：队列保存冻结纯树，复用调度与唤醒，每次 grant 用 T06 锁内 selector；旧 Wait 分支不改顺序。
- GREEN（根）：`go test ./internal/capacity -count=1`。
- 标准：旧 Wait 回归不变，WaitSelect 截止不延长，不持锁回调/等待 I/O。

### T08 — 011 schema 与中断安全

- Files Create: `internal/store/migrations/011_allocation_groups.sql`；Modify: `internal/store/migrations.go`, `internal/store/schema_hot_switch.go`；Test Create: `internal/store/allocation_migration_test.go`。
- Consumes: 当前001–010、C3/C5字段；Produces: 五表 DDL、011 ledger/checksum/严格 schema 与有界投影。
- RED `TestAllocationMigration011Interrupted`：每 stage 故障均回滚或可重启完成；旧 request/provider/model/attempt/usage 字节与计数保留。
- RED `TestAllocationSchemaRefusesForeignShape`：改 CHECK/PK/列/null/type/超长 path/负 revision 拒绝；不修改旧 ledger、外来 schema 或已应用 SQL。
- RED `TestAllocationUpgradeDoesNotBackfillBindings`：旧 provider/model 绑定仍在，新节点/path 表无伪造记录；旧二进制不能被标成兼容新 DB。
- 预期 FAIL：schema 止010，无新表/版本校验。
- 最小实现：追加有 stage 的011；新记录受组/深度/N及已有字节界限约束，request/session 附属记录有明确父清理关系。
- GREEN（根）：`go test ./internal/store -run '^TestAllocation(Migration|Schema|Upgrade)' -count=1`。
- 标准：合成 stopped-state 旧备份+旧格式可恢复；不能用“删 allocation 配置”宣称降级成功；不操作真实库。

### T09 — 持久规则 epoch journal（单独完整性审阅）

- Files Create: `internal/store/allocation_epochs.go`；Modify: —；Test Create: `internal/store/allocation_epochs_test.go`。
- Consumes: T08表、T03 RuleIdentity；Produces: C3 AllocationEpoch/Publication、Stage/Resolve 两方法及未决 CAS 栅栏。
- RED `TestAllocationEpochNeverResurrects`：删除提交后重建相同 ID/hash，epoch 严格增大；重启仍增大，旧 binding epoch 不再有效。
- RED `TestAllocationEpochJournalResolution`：stage后disk=base→旧规则，disk=candidate且rules匹配→新规则，disk=other/规则不符→错误且不接受CAS；无journal启动协调严格编译的当前文档，不猜未决结果。
- RED `TestAllocationEpochCosmeticsStable`：rename/limits/TTL/无关发布 epoch 不变；实质变化只影响相关 endpoint/group。
- 预期 FAIL：内存 hash 无跨重启 incarnation，文件与 DB 中断可能使旧回调复活。
- 最小实现：单例有界 prepared journal，单调分配 epoch，不复用已发号；仅保存当前规则及未决候选，不无限积累删除墓碑。
- GREEN（根）：`go test ./internal/store -run '^TestAllocationEpoch' -count=1`。
- 标准：未决/未知文件状态 fail closed，不篡改 router 文件、不凭 hash 接受重建。

### T22 — 前置：有界事实值、同事务写入与读取

- Files Create: `internal/store/allocation_observation.go`；Modify: `internal/store/history.go`, `internal/store/snapshot.go`；Test Create: `internal/store/allocation_observation_test.go`。
- Consumes: T08 schema、既有routepolicy.Step/StartTurn/事务边界；不消费尚未实现的T10方法；Produces: C3共享Member/Step/Path、C5 Wait/Attempt/Record、RecordAllocation/LoadAllocationRecord及writeAllocationRecordTx精确合同。
- RED `TestAllocationHistoryKeepsRepeatedAttempts`：store层两个独立attempt编号可分别携scope/path，capacity/429等待不合并，unknown usage/DispatchStarted不变0/false；此处是存储单测，真实生产链证明归T20/T26。
- RED `TestAllocationObservationBounds`：path深度/N/每attempt两类汇总界限，超长/未知kind/state/reason/非法Sequence拒绝；旧行nil，不回填scope；Snapshot字段不含key/body。
- RED `TestAllocationObservationNotOptimistic`：普通RecordAllocation不能改confirmed Path，finalize_pending保旧确认Path；初选/Entry仅按C3持久后态确认，成功换员仍只能由终态事务产生。
- RED `TestAllocationObservationRejectsLateFlush`：同请求低Sequence拒绝回退、同序同值幂等；已终态后迟到waiting/pending Flush不得覆盖确认记录，读操作无写入。
- 预期 FAIL：当前没有有界事实值/写入接口，不能靠旧attempt/outcome还原等待类别/耗时/path或屏障。
- 最小实现：同一store内提供有界值类型、事务helper与读取，复用(request_id,attempt_no)，不加provider唯一约束/总线；T10/T11随后消费helper，T14–T21直接生产事实，T26只读。
- GREEN（根）：`go test ./internal/store -run '^TestAllocation(History|Observation)' -count=1`。
- 标准：先于T10/T11/T14产出接口；不要求本单测生成完整dispatcher事实，禁止用手工RecordAllocation夹具代替T20/T26端到端接线证明。

### T10 — 初选全路径 CAS（单独并发审阅）

- Files Create: `internal/store/allocation_bindings.go`；Modify: `internal/store/turns.go`；Test Create: `internal/store/allocation_bindings_test.go`。
- Consumes: T08/T09、前置T22的Member/Step/Path/AllocationRecord及writeAllocationRecordTx、既有StartTurn/Completion；Produces: C3 Decision/State/TurnStart/Commit、Load/StartAllocationTurn/RecordAllocationLocalEnd、ErrAllocationConflict。
- RED `TestAllocationInitialPathCAS`：同时首次写同键不同成员，仅一个事务胜出；另一个 request/节点/path 全无半写；重读返回同一获胜 member。
- RED `TestAllocationInitialNestedAtomicity`：外层/选中内层/初选观察同事务；任一epoch/revision/head冲突或观察写故障整批回滚；未胜出分支无行。
- RED `TestAllocationBindingIdentityIsolation`：member kind/id非叶provider/序号；同组同路由复用一行，跨路由/会话隔离；已有旧provider绑定不生成节点绑定。
- RED `TestAllocationLocalEndHasNoBinding`：首票前全满/取消终态连同真实累计capacity wait落盘，零attempt/无dispatch证据；既有head/continuation/节点绑定不改。
- 预期 FAIL：StartTurn 只有 provider/model/upsert，没有路径和多条件 CAS。
- 最小实现：复用同一Turn事务主体并消费T22同事务helper；T14传入事实快照，无观察时保留旧StartTurn行为，新入口写durable初选后才准发送。
- GREEN（根）：`go test ./internal/store -run '^TestAllocation(Initial|BindingIdentity|LocalEnd)' -count=1`。
- 标准：CAS 失败无网络/持久半成品，存储错误明确返回，不隐式降级随机选择。

**T10执行期跟进 — 既有request的actual-path懒初选（独立完整性审阅，不新增编号）**

- Files Create: `internal/store/allocation_entry.go`；Test Create: `internal/store/allocation_entry_test.go`；必要Modify: `internal/store/allocation_bindings.go`, `internal/store/allocation_observation.go`，仅私有复用/窄授权，不改011或Start/Finalize公开签名。
- Consumes: 原T08/T09/T22的表、epoch/观察合同及T10已有CAS值类型；Produces: C3 AllocationEntryStart/AllocationEntryCommit及EnterAllocationPath精确签名；不得依赖T14 runtime类型。
- RED `TestAllocationEntryExistingRequestAtomic`：head/Observation缺失、身份/inflight/head/publication/任一节点epoch或revision不符均无部分写；成功仅写缺失/确失效节点，不改request时间、provider binding、attempt数或任何allocation_continuations；既有A attempt保留。
- RED `TestAllocationEntryOuterProposal`：G=[A,H[B,C]]且G绑定A，A合法429后进入新H；Entry原子初选H→B、G仍A，ActualPath保G→H/H→B及事务后revision，Observation.Path保旧confirmed path或nil，返回观察等于实盘；后续完整ActualPath记attempt，只有T11成功屏障才G→H。
- RED `TestAllocationEntryIdempotentEvidence`：同Sequence/canonical/完整后态才无写幂等；低序/同序异值/partial proposal证据不足/新head/终态冲突；确认观察保原actual attempts/等待，观察失败则节点写回滚，不能静默忽略Sequence后报告成功。
- GREEN预期（根）：`go test ./internal/store -run '^TestAllocationEntry' -count=1`；本次planner不运行，完成独立审阅后才移交T14。

### T11 — 成功终态与节点换员同事务

- Files Create: `internal/store/allocation_finalize.go`；Modify: `internal/store/attempts.go`；Test Create: `internal/store/allocation_finalize_test.go`。
- Consumes: T10、T22记录/事务helper、既有StartAttempt/FinalizeFailover；Produces: C3 AllocationFinalization、两个可选观察payload字段及attempt/终态同事务写入。
- RED `TestAllocationFinalizeAtomicCAS`：completed/no relay error时绑定/终态/确认观察同事务；观察写故障不留半个成功；组内A→B但同直接成员时外层revision不变，CAS失权记录实际attempt但不发布提议绑定。
- RED `TestAllocationAttemptPathAtomic`：StartAttempt及逐attempt scope/path一起提交，任一写失败都不创建发送许可；候选path不代替DispatchStarted证据。
- RED `TestAllocationFinalizeRejectsStale`：新 head、binding revision 或 epoch 任一变化均不被迟到旧完成覆盖；失败/取消/本地满/仅200不得换员。
- RED `TestAllocationFinalizationDigestCompatible`：旧无新字段 payload 的 marshal 字节/hash 与固定旧 golden 完全相同；相同新摘要幂等，不同摘要拒绝。
- 预期 FAIL：现有终态只处理 provider/model，没有节点 revision/epoch CAS。
- 最小实现：消费T22 helper，确认Path按事务CAS结果生成；冻结AllocationRecord参与新请求摘要且omitempty保护旧字节，保留MoveBinding旧例外；不得终态后再另调RecordAllocation补成功。
- GREEN（根）：`go test ./internal/store -run '^TestAllocation(Finaliz|AttemptPathAtomic)' -count=1`。
- 标准：注入任何写故障无部分换员；重试只写元数据，旧摘要逐字节兼容。

### T12 — 绑定有界生命周期清理

- Files Create: `internal/store/allocation_retention.go`；Modify: `internal/store/retention.go`, `internal/store/requests.go`, `internal/store/selection.go`；Test Create: `internal/store/allocation_retention_test.go`。
- Consumes: T10/T11/T22表、既有父session/request清理及真实`DeleteEndpointRoutingState(ctx context.Context,endpointID string) error`；Produces: 同事务清理，既有删除方法签名不变。
- RED `TestAllocationRetentionFollowsParent`：实际调用DeleteEndpointRoutingState，endpoint_selection/session_bindings/节点/continuation一起删，request_records/request_allocations/attempt历史保留；注入新表删除失败则全部回滚，再成功重试无孤儿。另经真实父session/request retention入口核对10,000边界/1,000批次及随request清观察。
- RED `TestAllocationRetentionIsNotTTL`：TTL到期不删节点；真正清理后下一请求明确无有效分配，不伪称cache_expired；已知清理事件可记录record_reclaimed，缺历史不能补造原因。
- RED `TestAllocationStoreFullFailsClosed`：无法回收/存储写失败，拒绝新分配，不留下无绑定发送许可。
- 预期 FAIL：当前清理只管旧表，新表会孤儿或无限增长。
- 最小实现：在selection.go真实BeginTx中删该endpoint节点/continuation，不调用另开事务的helper、不删请求历史；其余清理延伸原事务/批次，最多MaxGroups节点/父。
- GREEN（根）：`go test ./internal/store -run '^TestAllocation(Retention|StoreFull)' -count=1`。
- 标准：老记录保留策略/期限不变，无孤儿，容量失败可观察。

### T13 — 配置发布/启动恢复 epoch（单独生命周期审阅）

- Files Create: `internal/session/allocation_configuration.go`；Modify: `internal/session/configuration.go`, `internal/session/router.go`, `internal/credentials/router.go`；Test Create: `internal/session/allocation_configuration_test.go`, `internal/credentials/router_allocation_revision_test.go`。
- Consumes: T03规则、T09 Stage/Resolve、T12清理及现有ReadPrivateFile/WriteRouterContext编码路径；Produces: C3 ReadRouterSnapshot/RouterWriteDigest及publication phase/内存epoch视图，不新增wire。
- RED `TestAllocationEpochPublicationRecovery`：stage→写文件→resolve→publish各边界崩溃/失败；重启用实际字节摘要恢复，只接受旧/新匹配文档；相同磁盘却生成新randomViewRevision仍恢复相同epoch，未知磁盘摘要不准新allocation。
- RED `TestAllocationDiskRevisionMatchesWriter`：ReadRouterSnapshot的document和摘要来自同次有界读取；RouterWriteDigest与WriteRouterContext实际落盘字节SHA256一致，私有读取/解析失败不返回成功摘要，绝不把View.Revision写入/猜成磁盘值。
- RED `TestAllocationInvalidationIsSelective`：mode/order/member/条件/嵌套/目标/模型失效有明确原因；改名/限额/TTL/无关发布保留绑定。
- RED `TestAllocationConfigFenceNoLockedIO`：allocation capture/发送栅栏在 publication pending 时拒绝/唤醒；无 capacity/session/DecisionRW 锁跨 DB、凭据或文件 I/O。
- 预期 FAIL：当前只有文件保存后 publish，没有持久 epoch/journal 和崩溃协调。
- 最小实现：沿用mutation串行协调，短锁pending后无决策锁做ReadRouterSnapshot→candidate编码摘要→stage/save→同源实盘read/resolve；启动Rules编译自该Snapshot文档，先核对启动Runtime图一致再激活，不能混入另一次读取。短锁发布，磁盘摘要/随机View revision分开传，失败按实盘解除或保持不可用。
- GREEN（根）：`go test ./internal/session ./internal/credentials -run '^TestAllocation(EpochPublication|DiskRevision|Invalidation|ConfigFence)' -count=1`。
- 标准：不修改旧路径已发响应；发送前 guard 拒绝失效；不能在恢复中补网络或复活删除 ID。

### T14 — Session 初选协调与竞争重读

- Files Create: `internal/session/allocation.go`；Modify: `internal/session/router.go`；Test Create: `internal/session/allocation_admission_test.go`。
- Consumes: T03树、T07树选择、T10 CAS/LocalEnd及执行期跟进EntryStart/EntryCommit/EnterAllocationPath、T13epoch、前置T22值/RecordAllocation；Produces: C4初始/Entry admission方法及C4a AllocationFacts、访问/等待/Snapshot/Flush方法和RuntimeObservation的Allocation/AllocationRequestID字段。
- RED `TestAllocationAdmissionFreezesAuthorization`：路由/公共模型/时刻/树在等待中不变；更新配置/凭据/generation 后 guard 拒绝新发送而非换新条件树。
- RED `TestAllocationAdmissionCASConflictRetries`：选中票后 CAS 输，交还给调用者清理并重读胜出绑定；重选不增发送数、不重置预算或总时限。
- RED `TestAllocationAdmissionNoLockedIO`：credential/store boundary 被阻塞时，decision/session 锁可被其他观察/取消取得，无跨锁等待。
- RED `TestAllocationAdmissionEndsWithoutTicket`：全满退出可在无selection/首票时记录本地终态并释放refs；重复结束/成功Commit后结束不能重复写或End别人的请求。
- RED `TestAllocationAdmissionFactsTransfer`：Prepare→初等→输CAS重读→Commit/LocalEnd始终同一facts；初选/零发送快照实际传入T10事务，尚无父行时live等待可读但不生成假父行；Snapshot不泄露key/body。
- cold跟进Files仍仅allocation.go/router.go及本任务测试；Produces: C4a四个RuntimeObservation字段与pre-owner封口合同。RED `TestAllocationAdmissionColdOwnerLifecycle`：冻结identity/model/receipt/generation正确复制，Facts clone阻塞后分别commit、cancel/end、newhead、pending再放行旧Flush均不复活pre-owner；同ID成功交接无双owner，nextSeq/done与既有10,000边界有效，短锁无I/O/反序嵌套；独立生命周期审阅后移交T26。
- RED `TestAllocationAdmissionLateEntry`：既有legacy request进入allocation复用原selection/Facts/冻结view及requestID，Commit只调Enter并返回原selection，接纳EntryCommit而非AllocationCommit；此前attempt/等待、deadline、真实发送预算和去重集不变，失败走原终态，不调用零发送LocalEnd或读取新graph。
- 预期 FAIL：直接使用旧 Begin 会在分配完成前写 provider 绑定并依赖平面 primary。
- 最小实现：两阶段桥区分初始Start与既有request Entry，late只消费T10跟进合同；无锁guard/Store前取快照释放短锁，Entry结果分别接纳ActualPath和confirmed Observation；Flush只写中间事实，混合route逐次判scope，不提前消费T15尚未移交的cursor方法。
- GREEN（根）：`go test ./internal/session -run '^TestAllocationAdmission' -count=1`。
- 标准：同会话只发布一个一致初选；票据清理责任明确，session 不持 capacity 锁调用 DB。

### T15 — 续接、置顶与成员内部的新用户轮

- Files Create: —；Modify: `internal/session/allocation.go`, `internal/session/router.go`, `internal/session/primary.go`；Test Create: `internal/session/allocation_continuation_test.go`。
- Consumes: T14事实访问与C4a、Entry准备读逻辑、旧TurnKind/TTL/pin规则；Produces: C4路径/scope/NextAllocation、AllocationSourceKey/PrepareAllocationEntryAt、AllocationAdvance/树观察桥，cursor将每次实际path交给后续ForAttempt，不能改已确认Path。
- RED `TestAllocationContinuationDayNight`：均衡[规则(dayA/nightB),C] 绑定规则成员；新夜轮→B，不重选C；有效 continuation→A，过期→B但外层member不变。
- RED `TestAllocationContinuationTTLAndClock`：TTL零/边界/活动时间及墙钟回拨沿用旧结果；在途跨夜目标不变；一次取消不清绑定。
- RED `TestAllocationPinAndLegacyProvenance`：外部直接pin/旧provider续接 ActualScope=legacy、不反推分配；pin不改节点绑定，恢复路径复用原节点。
- RED `TestAllocationFallbackOrder`：初选分支内部后备优先，再剩余直接成员声明序，外层依次返回；HTTP失败不重排负载；真实health_skip可推进并记录原因，capacity满/到期不可推进；普通provider去重。
- 预期 FAIL：平面计划无法保外层成员/真实scope；把每轮当新分配会错选C。
- 最小实现：独立continuation path与member binding；cursor只接受合法HTTP拒绝或有真实健康原因的跳过，容量满/到期不能推进；primary不把per-session balanced发布成全局primary。
- GREEN（根）：`go test ./internal/session -run '^TestAllocation(Continuation|PinAnd|FallbackOrder)' -count=1`。
- 标准：旧 TTL/续接对照一致，scope 来自实际路径，局部满额不能调用 cursor 开后备。

**T15执行期跟进 — 无发送legacy prefix-skip桥（独立并发审阅，不新增编号）**

- Files Modify: `internal/session/allocation.go`，必要时`internal/session/router.go`；Test Modify: `internal/session/allocation_entry_test.go`, `internal/session/allocation_continuation_test.go`；仅复用T14准备读逻辑，不改Store/Entry/Start签名、DDL或T16合同。
- RED `TestAllocationPrefixSkipSourceOccurrence`：零attempt按原first candidate记录Source定位；重复provider不同occurrence不反查，缺Source/未知或非当前key拒绝；连续legacy逐次原guard，rules冻结，下一树仅当前入口及wrapper，首allocation保完整members。
- RED `TestAllocationPrefixSkipGuards`：health/capacity真实无发送才接受；HTTP、allocation祖先、started/已有attempt、重复、terminal/newhead/pending/失效epoch/耗尽N拒绝；阻塞准备读时短锁可取得，读取或复核失败cursor/facts不变，零row例外不开放nilPath发送。
- RED `TestAllocationPrefixSkipConsumeOnce`：skip不占provider发送去重；成功consume后即使select/commit失败也不回退或重复消费，exhaust封口；同一Facts保legacy attempt prefix/等待，零attempt仍空Attempts/Path=nil、原因initial，无新request/head/binding/活动时间/TTL或预算重置。
- 最小实现：产出C4两个冻结签名，锁外准备读后短锁复核，零row播实际skip叶而非旧attempted seed，再复用nextLocked；既有NextAllocation容量禁令不变。
- GREEN预期（根）：`go test ./internal/session -run '^TestAllocationPrefixSkip' -count=1`；独立审阅后沿原DAG移交T17，本次planner不运行。

### T16 — Session 终态屏障与元数据重试

- Files Create: —；Modify: `internal/session/allocation.go`, `internal/session/failover.go`；Test Create: `internal/session/allocation_finalization_test.go`。
- 跟进Files／独立关注点：session轨仅Modify `internal/session/failover.go`及邻近`internal/session/allocation_finalization_test.go`；store轨仅Modify `internal/store/attempts.go`, `internal/store/allocation_finalize.go`及邻近`internal/store/allocation_finalize_test.go`，不改Entry/DDL或T14/T15文件。
- Consumes: T11 attempt/终态事务、T13 immutable publication/runtime顺序、T14 AllocationFacts、T15实际path、T22 RecordAllocation/LoadAllocationRecord、原PendingFinalization；Produces: C4a ForAttempt及BeginAttempt携快照、Prepare/Retain/Retry/FinalizeCommittedOnce携冻结终态快照，以及C3/C4事务内AllocationTargetGuard producer/consumer。
- RED `TestAllocationFinalizeBarrier`：真实relay completed后DB失败，live facts为finalize_pending、Path仍旧确认值，后续请求被屏障挡住；重试事务提交后读取已确认记录才发布新Path，不能在投影层造事件。
- RED `TestAllocationFinalizeLateAndRestart`：迟到旧 head/revision/epoch 不覆盖新状态；重启 pending 恢复只写元数据，fake upstream 调用数不增加。
- RED `TestAllocationRelayNotSuccess`：HTTP200封套/流内错误、部分输出后错误、取消/drain/失败不创建成功换员。
- RED `TestAllocationFinalizePublicationFirst`（session/store合成边界）：先完成目标变更发布，再放行旧终态writer，真实terminal/usage/hash提交但绑定/continuation/confirmed Path不变、记录invalidated/target_removed且Owner=false；Resolve完成而runtime仍pending同样拒绝，含outer legacy成功及全部allocation移除。
- RED `TestAllocationFinalizeFirstPublicationWaits`（session/store合成边界）：guard已在终态writer内通过时阻塞commit，后续publication的stage/resolve不能先提交；放行后终态先commit，再发布，无网络补发。
- RED `TestAllocationFinalizeUnrelatedPublication`（session）：当前diskRevision随rename/limits/TTL/无关发布改变，但memory/事务active一致且完整目标未变仍可成功；不要求等于admission revision。
- RED `TestAllocationFinalizeTargetIdentity`（session）：逐字段改变ProviderID/API/BaseURL/UpstreamModel/Credential/CredentialDigest/Headers或endpoint/public model均拒绝，缺proof/未知/双读state不一致亦拒绝；重启Retry用新Router而非旧闭包。
- RED `TestAllocationFinalizeInvalidatedRetry`（store/session）：以持久facts识别allocation，即使传入Allocation/guard为空也不走legacy绕过；同摘要首次拒绝后恢复目标，迟retry仍只读invalidated、Owner=false、不补绑，成功读取终态清pending；guard有无及逐次重建不改冻结摘要，只有真实store错误保留重试。
- RED `TestAllocationFinalizeNoLockedIO`（session）：阻塞store写/读时DecisionRW/session/facts锁仍可取得，guard仅双读allocation与runtime不可触selections/credential resolver/I/O；冻结job/path/proof不变，fake upstream调用数不增。
- 预期 FAIL：当前 PendingFinalization 未携节点决定，易先更新内存后写DB。
- 最小实现：allocation分支在短锁捕获/检查后释放authority/session/facts锁，再做StartAttempt/Finalize与观察I/O；ForAttempt事务成功才接纳。Prepare冻结最终Record仅供job，Retain只发布metadata-only pending，成功后接纳Store结果；终态封闭拒绝迟到Flush，旧请求不覆盖新head。
- 跟进最小实现：session轨按C4每次构建纯内存guard，store轨按C3在同一writer消费并持久拒绝结果；两轨无共享文件可并行、分别审阅后合流，不以事务前/后检查替代事务内栅栏。
- GREEN（根）：`go test ./internal/session ./internal/store -run '^TestAllocation(Finaliz|RelayNotSuccess)' -count=1`；仅为实现期预期，本次plan修订不运行产品测试。
- 标准：异步流式完成不阻塞输出、不乐观换员；任何 retry 不发网络。

### T17 — Dispatcher 树入口、容量与健康原子衔接

- Files Create: `internal/app/allocation_dispatch.go`；Modify: `internal/app/dispatch.go`, `internal/app/failover_dispatch.go`；Test Create: `internal/app/allocation_dispatch_test.go`。
- Consumes: T07/T15/T16、T14 Entry准备/提交桥、T15 AllocationSourceKey/PrepareAllocationEntryAt冻结接口、T22/C4a事实合同、现有health只读/Reserve/Ticket；Produces: C4 allocationSendGrant/take/releaseUnsent、beginAllocation及runFailover首发移交和合法cursor推进后的late-entry hook。
- RED `TestAllocationActualScopeLegacyControl`：直接旧route及同旧group内/外引用对照旧选择/429/续接/去重；混合route合法推进后才lazy进入allocation，同一request保此前attempt并更新actual scope/path；cap/rate/health输家退一次，移交后send负责，节点外发送不受capability升级影响。
- RED `TestAllocationNewVersusBoundCapacity`：新顺序A可发优先A、A任一并发/RPS/RPM/TPS/TPM满才考虑B；绑定A满只等A，超时不B/内部后备。
- RED `TestAllocationCapacityCASCleanup`：cap授票后释放锁再DB CAS；输CAS/health owner竞争/guard失败时 cap、rate预占、health owner全退，无发送、不消耗N。
- RED `TestAllocationInitialGrantOwnsHealth`：预CAS Reserve成功的health ticket随cap一起返回，首发take后不再次Reserve；CAS输家/返回前取消/身份变更各退一次，take后早退由原send链退，实际RoundTrip只MarkDispatched/结算同一票。
- RED `TestAllocationInitialWaitSharesDeadline`：首轮全满直到总deadline终止，不能在稍后进入send循环时获得新总时限；容量全满零发送终态仍有可查请求且无节点初选。
- RED `TestAllocationHealthAndFailurePrecedence`：健康全跳/容量全满原因区分；N=1旧例外不绕容量；已有503/429不被后续本地满覆盖，503仍可合法fallback。
- 预期 FAIL：旧 Begin/flat failover 无节点绑定，hot等待到期可能迁移。
- 最小实现：复用原candidateGuard/abandonHealth/finishHealth的所有权语义，初选guard必须在锁外；首发成对grant直接交原send局部变量。容量等待先直接消费T07 WaitSelect并调用C4a BeginWait/EndWait/Flush；T21稍后统一退出helper，不反向依赖尚未实现的方法。
- GREEN（根）：`go test ./internal/app -run '^TestAllocation(ActualScope|NewVersus|CapacityCAS|HealthAnd|InitialWait|InitialGrant)' -count=1`。
- 标准：旧无allocation仍走旧Plan/dispatcher，所有 HTTP 客户端仍经 outbound.Transport。

**T17执行期跟进 — 无发送prefix的当前入口接线（独立生命周期审阅，不新增编号）**

- Files Modify: `internal/app/allocation_dispatch.go`, `internal/app/failover_dispatch.go`；Test Modify: `internal/app/allocation_dispatch_test.go`；仅消费T15冻结接口，不编辑session或plan/spec，可与planner文档轨并行，接线仍等待T15 producer移交。
- RED `TestAllocationPrefixSkipDispatch`：真实Dispatcher的legacy health/capacity skip（含零attempt与已有legacy prefix）经EntryAt仅Select下一入口；连续legacy逐个原guard不Entry，首allocation完整members按原模式选择，原request Commit/Enter确认authority path后才BeginAttempt；无伪HTTP、假attempt或provider发送去重污染。
- RED `TestAllocationPrefixSkipCASRefresh`：consume后select/commit失败不回退/重复advance，exhaust不重开；CAS输家退cap/rate/health一次，Refresh只重建同入口，保同Facts/真实prefix/N/总wait deadline，不全路由重选；既有NewVersusBoundCapacity继续约束bound满只wait。
- 最小实现：在真实legacy无发送skip出口按C4顺序接hook，既有allocation内健康推进及NextAllocation容量禁令保持；本项仅补冻结API缺口，不重做已修fixwave4/5或放松绑定稳定性。
- GREEN预期（根）：`go test ./internal/app -run '^TestAllocation(PrefixSkip|NewVersusBoundCapacity)' -count=1`；本次planner不运行产品测试。

### T18 — 严格 429 提示与单调预算纯逻辑

- Files Create: `internal/app/allocation_retry.go`；Modify: —；Test Create: `internal/app/allocation_retry_hint_test.go`。
- Consumes: 标准 http/time，既有 Retry-After 合法形式；Produces: C4 retry429Hint、retry429Budget/remaining/charge。
- RED `TestAllocation429HintsStrict`：单Retry-After整数秒/HTTP-date，reset `250ms/1s/1m/1.5s`合法；两可靠取晚；单类重复/非法/129bytes不可靠，另一合法类仍可用；不足计时精度向上取整而非提前唤醒。
- RED 表：reset裸数字/epoch/负数/NaN/未知单位/组合歧义、溢出、空、逗号拼多值、两头都无可靠值均不猜；128bytes界限按原值计算。
- RED `TestAllocation429MonotonicBudget`：多次charge累计60s，墙钟前跳/回拨不能恢复余量；HTTP-date只按接收时墙钟解释。
- 预期 FAIL：当前仅转发合法 Retry-After，无可靠性与本期共享等待预算。
- 最小实现：显式相对格式识别与溢出检查，不从错误正文或默认health冷却构造可靠提示；不修改旧提示映射。
- GREEN（根）：`go test ./internal/app -run '^TestAllocation429(Hints|Monotonic)' -count=1`。
- 标准：任何格式拒绝不泄露原头值，解析不睡眠、不发请求。

### T19 — 限定同提供商重发许可

- Files Create: `internal/session/allocation_retry.go`；Modify: `internal/session/failover.go`；Test Create: `internal/session/allocation_retry_test.go`。
- Consumes: T16冻结path/ForAttempt、T22记录合同、已持久化attempt outcome/完整有限分类；Produces: C4 Evidence/Permit及两方法，BeginAllocationRetry同样经T11事务写每次重发scope/path。
- RED `TestAllocationRetryPermitCannotEscape`：非allocation、非完整未提交429、非fallback分类、错误attempt、耗尽N、重复使用permit、换provider/path全部拒绝。
- RED `TestAllocationRetryDurableAttempt`：合格A重发写新attempt_no；记录失败不RoundTrip，普通BeginAttempt仍拒绝同provider重复；N=1不发permit。
- RED `TestAllocationRetryNeverBypassesHealth`：每次重发调用guard，不允许沿用N=1首次例外/旧health owner/旧cap票据。
- 预期 FAIL：当前 started[provider] 完全禁止重复，粗暴移除会扩大所有后备重放。
- 最小实现：一次性、绑定当前合格真实失败的permit，仅绕过此一次去重，不绕过持久化/授权/health/capacity/privacy/预算。
- GREEN（根）：`go test ./internal/session -run '^TestAllocationRetry' -count=1`。
- 标准：新例外不能从普通候选循环构造，attempt序号与真实发送记录独立。

### T20 — 合格 429 原地等待与重发状态机

- Files Create: —；Modify: `internal/app/allocation_retry.go`, `internal/app/failover_dispatch.go`；Test Create: `internal/app/allocation_retry_dispatch_test.go`。
- Consumes: T18提示/预算、T19permit、T17成对grant/事实访问、T22及C4a BeginWait/EndWait/Flush；Produces: C4 waitAllocation429、共享budget、真实429等待事实和逐重发接线。
- RED `TestAllocation429SharedBudgets`：N1 A429→结束且不等/B；N2 A429→A后不得B；N4重复/混合嵌套总发送≤4，累计429实等≤60s，attempt数=每次真实发送。
- RED `TestAllocation429ReliableHintAndHealth`：双提示取晚且不早于健康允许；无可靠提示/所需等超余量直接合法fallback；零提示仍Reserve，恢复忙不强发/忙等。
- RED `TestAllocation429ReleaseReacquire`：429正常健康惩罚；等前Finish/release cap与health/owner，等后新票/唯一owner；容量排队另账且bound不迁移。
- RED `TestAllocation429NoReplayTerminals`：request/content/context veto、体未读完、transport/read、200封套/流错、已提交、取消一律不因此重放。
- RED `TestAllocation429ProducesObservedFacts`：真实Dispatcher＋本地fake A429→受控等待→A成功，不手调RecordAllocation；等待中读到waiting_429/旧确认Path，结束后读到实际429耗时、两个独立scope/path项及原发送证据。
- 预期 FAIL：旧循环只向下一去重provider推进，没有同目标重发和累计等候。
- 最小实现：分类/commit gate后调用真实wait边界的C4a方法并Flush；EndWait用defer覆盖退出且不包括cap/DB耗时，每次重发重新成对取票并经ForAttempt；不递归Begin/重置deadline，不在T26补写。
- GREEN（根）：`go test ./internal/app -run '^TestAllocation429(Shared|Reliable|Release|NoReplay|ProducesObservedFacts)' -count=1`。
- 标准：60s用完只禁止新增等待，不凭空耗尽N；最终沿用最后真实失败/健康/本地终态优先级，发送次数不是账单保证。

### T21 — 等待退出与资源所有权（单独取消审阅）

- Files Create: —；Modify: `internal/app/allocation_dispatch.go`, `internal/app/allocation_retry.go`, `internal/app/failover_dispatch.go`；Test Create: `internal/app/allocation_wait_lifecycle_test.go`。
- support Files Modify: `internal/session/router.go`, `internal/session/allocation_configuration.go`，仅C4通知与纯内存授权桥；不改T13发布协议或增加DB/凭据读取。
- Consumes: T07 WaitSelect、T13 publication state、T14/T15冻结admission/selection、T17成对grant、T20 wait429、T22/C4a事实与前置drain/context wake；Produces: C4两个Router support API及waitAllocationCapacity，由本任务app等待桥消费，wait事实闭合和两种等待统一退出清理。
- RED `TestAllocationWaitExitRaces`：真实Dispatcher的cancel/deadline/drain/config与timer/grant/owner竞争；额外RoundTrip=0，两票/owner/预占归零；BeginWait/EndWait只成一对、实际elapsed归正确类别，未结算恢复保持未知不填0。
- RED `TestAllocationWaitFrozenTree`：等候跨时段不换条件/授权；当前health/capacity允许重查，publish只唤醒并重新guard，不引入新候选；Pending跨代重读并等publication/原deadline，合法ready保原readyAt/预算，确定失效立即闭合实际等待、退未发票且不发送。
- RED `TestAllocationWaitNoLockedIO`：阻塞等待期间能完成关闭/发布/其他会话；无DecisionRW/session/DB transaction跨等候；通知含恢复Store，consumer订阅后释放wakeMu才读state/guard、wake后先重订阅，无wakeMu→Decision嵌套，watcher随请求wait context退出。
- 预期 FAIL：仅添加sleep会不响应drain/配置，grant后取消可能漏票；旧hot到期跳过不能套bound目标。
- 最小实现：在本任务持有的三个app文件接入最终wait helper，替换T17直接WaitSelect；session两个support文件仅补C4 generation通知与memory guard，app按先订阅后重查顺序消费，不加ticker/全局新总线；锁外Flush，先闭合真实等待区间再冻结终态事实；grant单一owner覆盖panic/早退，不复用旧票/不重置预算。
- GREEN（根）：`go test ./internal/app -run '^TestAllocationWait' -count=1`。
- 标准：并发审阅分别检查未授票/已授未发/已真实发三状态，已发只按原响应生命周期结算。

### T23 — OpenAPI、capability 与闭合分配 DTO

- Files Create: `internal/control/allocation.go`；Modify: `internal/control/failover.go`, `api/control.openapi.yaml`, `api/README.md`；Test Create: `internal/control/allocation_contract_test.go`；Test Modify: `internal/control/control_test.go`, `internal/control/failover_test.go`。
- Consumes: T03/C1、T22/C3/C5值合同和已提交 exact4 limits；Produces: C5全部Go公开分配DTO及 exact5 声明、OpenAPI/消费者矩阵文档；生产文件3个，README仅合同说明，不等待 T04–T07 方法实现。
- RED `TestAllocationCapabilitiesClosed`：c42cddd exact4 golden 保留必填 limits 全部精确值；exact5 同形加两modes/actual_path/shared_attempts；缺limits/allocation、多未知字段/伪limits拒绝；v3仅校对来源表历史golden，不启运行时模式。
- RED `TestAllocationOpenAPIMatchesDTO`：新group union、树/来源/path/load/wait/state/decimal字段与schema一致，禁止未知enum/未定义nullable。
- cold跟进Files Modify: `internal/control/dto.go`, `internal/control/allocation.go`, `internal/control/decode.go`, `api/control.openapi.yaml`, `api/README.md`；先独立审阅Go三文件闭合边界，再对照OpenAPI/README合同。Produces: C5 AllocationWaiting/WaitingAllocation及Snapshot字段；RED `TestAllocationWaitingContractClosed`（同allocation_contract_test.go）：present非null、所有required/unknown/duplicate/identity/time/order/state/path/attempt约束、50/51边界及exact4/purelegacy省略均与schema一致，旧Session/Request字段与旧行字节不改；沿原control GREEN命令覆盖，不升API/cap版本。
- RED `TestAllocationVersionNamespaces`：router6/router-json-v6、control v3不变，DB追加011；v5→v6协议转换、五protocol及global/provider/model limits不丢；旧strict Core拒allocation，同format ID不冒称旧Core兼容。
- 预期 FAIL：固定基线cap仅exact4含limits、schema无allocation，不是仅v3四字段。
- 最小实现：显式exact5响应，继承实际exact4的完整必填limits；历史v3只留有SHA的golden；记录C5真实消费者及包兼容/预检矩阵，不新增运行时兼容模式。
- GREEN（根）：`go test ./internal/control -run '^TestAllocation(Capabilities|OpenAPI|Version)' -count=1`。
- 标准：所有新增wire有封闭schema和具名producer，不改v2/TUI；exact5不省略limits，旧GUI拒5为安全关闭，删组不是DB降级。

### T24 — 配置/预览/快照边界接入

- Files Create: —；Modify: `internal/control/routing_preview.go`, `internal/control/dto.go`, `internal/control/decode.go`；Test Create: `internal/control/allocation_boundary_test.go`。
- Consumes: T23 DTO、T01 strict groups；Produces: C5五个可选Allocation字段及现有handlers校验，旧路径签名不变。
- RED `TestAllocationConfigurationPresence`：GET/PUT往返mode/members并保留router6 protocol和global/provider/model limits；groups/schedules省略保留、显式空替换；base_revision冲突409不覆盖。
- RED `TestAllocationControlBounds`：config/preview request256KiB、preview/detail64KiB、snapshot512KiB边界及+1；malformed/重复键/未知kind不进入save。
- RED `TestAllocationControlPrivacyBoundary`：既有认证/Host/Origin/allowlist仍生效，未授权无状态变化，返回无token/key/raw session。
- 预期 FAIL：现有DTO无法携树/分配观察，旧preview请求常量与规格总预算需一起核对而非仅改GUI。
- 最小实现：复用configuration.go既有组解码与presence语义；同步snapshot严格decoder对SelectionSummary新分支的验证，共享总边界且保留更小字段级保护，不加任意传输入口。
- GREEN（根）：`go test ./internal/control -count=1`。
- 标准：OpenAPI/Go一致、超界明确失败；保留基线已实现的limits配置wire及provider/public model身份，不因allocation保存丢失协议或限额。

### T25 — 只读树预览与负载投影

- Files Create: `internal/app/allocation_projection.go`；Modify: `internal/app/routing_preview_control.go`, `internal/app/routing_snapshot_validation.go`；Test Create: `internal/app/allocation_preview_test.go`。
- Consumes: T03执行树、T05Inspect、T06InspectSelect、T23/T24DTO；Produces: C5树/path/decision的wire转换与AllocationPreview/Load投影，旧handler签名不变。
- RED `TestAllocationPreviewPureAndBounded`：预览前后binding/cap/health/credential-read/fakeupstream计数不变；树保边界/条件/入口/后备，不显示保证平面发送顺序；旧order/next_order在有树时为空而非伪保证顺序。
- RED `TestAllocationPreviewUnknownAndLocalFallback`：不可观测负载Known=false/null；实时负载标AsOf；只在回退节点给count解释，不给兄弟/父套全局fallback。
- RED `TestAllocationPreviewProjectionLimit`：可达树超过64KiB时沿C5明确truncated/unavailable或超界错误，不扩大界限、不分配巨型临时树。
- 预期 FAIL：当前preview只输出平面order，snapshot校验强制Graph.Plan等于旧平面。
- 最小实现：旧投影不变，新路由复用InspectSelect纯selector给带时点参考；无session绑定上下文时不假称知道该会话入口，有界树保来源，预览无credential读取/选票。
- GREEN（根）：`go test ./internal/app -run '^TestAllocationPreview' -count=1`。
- 标准：reference不是下一请求承诺；使用T05/T06纯selector，不把已有capacity.Snapshot当作InspectSelect。

### T26 — 运行观察、历史与确认态

- Files Create: —；Modify: `internal/app/allocation_projection.go`, `internal/app/routing_snapshot.go`, `internal/app/history_control.go`；Test Create: `internal/app/allocation_observation_test.go`。
- Consumes: T14/T16已生产的live事实与屏障、T21已闭合等待、T22 durable读取、T25投影；Produces: C5只读AllocationObservation及历史/快照适配，不产生/补写事实。
- RED `TestAllocationRuntimeObservationStates`：实际调用Dispatcher，用fake容量满→放行、A429→wait→A成功并注入终态写失败；从control/history读到真实两类等待、逐attempt path和pending→确认，不能手调RecordAllocation伪造这些状态。SelectionSummary有树无伪primary，旧routing不变。
- RED `TestAllocationHistoryAndSnapshotBounds`：4attempts含同provider与最大path/skip，详情≤64KiB、snapshot≤512KiB；旧行字段省略，unknown/partial/numeric_unavailable不补0。
- RED `TestAllocationObservationStaleGuards`：旧revision/epoch/generation的迟到projection不覆盖新绑定/失效；重启读到相同durable member。
- 预期 FAIL：旧映射只有provider与平面plan，可能把HTTP200或新内存path当成功。
- 最小实现：只读RuntimeObservation不可变事实＋LoadAllocationRecord/既有attempt outcome，按request/head/Sequence与revision/epoch/generation取权威状态并裁剪；不从最终provider还原等待/path，不调用RecordAllocation，不提前发布换员。
- GREEN（根）：`go test ./internal/app -run '^TestAllocation(RuntimeObservation|HistoryAnd|ObservationStale)' -count=1`。
- 标准：history每次attempt有发送事实/结果/N消耗，容量与429不混类；纯投影不产生控制副作用。

**T26执行期跟进 — cold首票前等待可见性（既有fixwave，不新增编号）**

- Consumes: T14 cold owner/四字段、T23 C5闭合collection、T22原durable读取；Produces: Snapshot.allocation_waiting，只读投影，不改T22或让T26写事实。以下两关注点分别审阅，先投影后校验/预算；不扩原DAG。
- 投影Files Modify: `internal/app/allocation_projection.go`, `internal/app/routing_snapshot.go`；Test Modify: `internal/app/allocation_observation_test.go`。仅有效pre-owner正等capacity且nil Path/零Attempts可进collection；按C5排序/50裁剪及同RequestID DB去重，generation取admission元数据，不从当前selection拼接；不可用省略，commit/end封口由T14 producer保证，不由投影造事件。
- RED `TestAllocationColdWaitingVisibleWithoutRows`：真实Dispatcher＋全满本地容量，cold无DB session/request/attempt/binding仍从snapshot见冻结身份/公共模型/receipt与waiting_capacity、Path=null/Attempts=[]、真实已结束waits；counts不增，无provider/upstream model/TTL/activity/usage假字段。
- RED `TestAllocationColdWaitingHandoffNoGhost`：同ID commit后等待消失并只见durable投影；cancel/end、迟到Flush、新head/pending后无ghost或旧generation覆盖，fake upstream无额外发送。真实生产链，不手调RecordAllocation伪造等待。
- 校验/预算Files Modify: `internal/app/routing_snapshot_validation.go`, `internal/app/snapshot_budget.go`；Test Modify: 同allocation_observation_test.go，沿上关注点串行移交。RED `TestAllocationColdWaitingBoundsAndPresence`：51有效owner取排序前50且truncated=true，同刻按request_id升；exact5配置含allocation且零等待给[]，exact4/purelegacy省略，不可用省略；新collection和原静态/动态数据合计仍≤512KiB（含边界/+1），不扩大预算或旧行shape。
- GREEN预期（根）：`go test ./internal/session -run '^TestAllocationAdmission' -count=1`；`go test ./internal/control -run '^TestAllocation(Waiting|Capabilities|OpenAPI)' -count=1`；`go test ./internal/app -run '^TestAllocation(ColdWaiting|RuntimeObservation|HistoryAnd|ObservationStale)' -count=1`。仅实现期目标，本次planner不运行产品测试。

### T27 — Rust 固定传输与大小对照

- Files Create: —；Modify: `apps/gui/src-tauri/src/control.rs`；Test Modify: `apps/gui/src-tauri/src/control/tests.rs`。
- Consumes: T23/T24 wire矩阵；Produces: 现有Route枚举与序列化/界限的allocation兼容，不新增任意URL API。
- RED `allocation_control_contract_bounds`：cap exact4/5含原limits及5的allocation、router6 config/preview/history经现有认证fixed route，字段不被降形；未知IPC字段/伪URL/path/method拒绝。
- RED `allocation_native_body_limits`：256KiB config/preview请求与64KiB preview/detail、512KiB snapshot边界及+1，对照Go；未知响应不经Rust改写成旧group。
- cold跟进仅Modify `apps/gui/src-tauri/src/control/tests.rs`：`allocation_waiting_raw_transport_bounds`覆盖collection原样保真、可选省略和512KiB/+1；不加Rust DTO、字段过滤或生产transport改动，继续原fixed route与凭据隔离，可与Go/GUI轨并行。
- RED `allocation_native_secrets_stay_private`：WebView结果/错误无control token/保存key/raw session，假transport只收到native注入认证。
- 预期 FAIL：若边界不匹配会截断合法树或允许超界；不以“Rust透传”跳过审查。
- 最小实现：仅必要界限/明确类型对齐，复用allowlist及native凭据注入；测试不启动App/Core。
- GREEN（`apps/gui/src-tauri`）：`cargo test`；`cargo clippy -- -D warnings`；`cargo fmt --check`。
- 标准：所有相关native tests通过；无额外命令/URL能力；不是物理交互或安装验收。

### T28 — GUI 严格配置/能力联合解码

- Files Create: `apps/gui/src/control/allocation.ts`；Modify: `apps/gui/src/control/config-client.ts`, `apps/gui/src/control/routing-decode.ts`；Test Create: `apps/gui/tests/control/allocation-config.test.ts`；Test Modify: `apps/gui/tests/capability-fixture.ts`。
- Consumes: T23/C5 exact4/5 union矩阵；Produces: C5全部共享TS wire类型、decodeAllocationCapabilities/supportsAllocation、Capabilities exact4/5 union、PolicyGroup allocation分支。
- RED `allocation capability matrix`：exact4/5均要求原limits精确值，4无allocation且supportsAllocation=false，5必有两modes/scope/共享N且为true；v3/未知版/缺limits/5缺allocation/未知字段/伪limits拒绝。
- RED `allocation config round trip`：mode/members往返不丢；未知kind/mode/null拒绝，所有references/depth/model遍历都覆盖allocation不拍平。
- 预期 FAIL：固定基线decoder version!==4失败、PolicyGroup只有两kind，若过滤未知group会有损保存。
- 最小实现：封闭exact4/5联合与共享类型，不按版本大小推兼容；cap fixture显式区分4/5，原4保留limits和旧场景，v3只留来源明确的历史golden。
- GREEN（`apps/gui`）：`bun run check`。
- 标准：exact4既有解码/操作保持，exact5继承limits；错误不产生默认mode、limits或空group替代。

### T29 — GUI 树/观察/历史 schema 解码

- Files Create: —；Modify: `apps/gui/src/control/routing-decode.ts`, `apps/gui/src/control/api/schema.d.ts`, `apps/gui/src/control/api/decode.ts`；Test Create: `apps/gui/tests/control/allocation-observation.test.ts`。
- Consumes: T28共享TS类型、T23/T24wire；Produces: C5 decodeAllocationPreview/Observation及现有preview/history/snapshot decoder接入，包括SelectionSummary的树分支。
- RED `allocation observation strict decode`：state/reason/scope/path/member/decimal/time闭合；深度/N/wait种类及数组界限；未知字段/负数/超安全整数拒绝或明确未知。
- RED `allocation observation old and unknown`：旧行无字段合法；Known=false/null仍未知，0保留0；同provider多attempt顺序不合并。
- RED `allocation tree bounded decode`：truncated/unavailable不伪造完整树，不使用前端选择函数推Core结果。
- cold跟进先Modify `apps/gui/src/control/allocation.ts`补C5共享类型，后Modify `apps/gui/src/control/api/schema.d.ts`, `apps/gui/src/control/api/decode.ts`接collection及C5冻结decoder签名；不改routing-decode.ts现有producer。Test Modify: 本任务allocation-observation.test.ts，`allocation waiting strict decode`逐项拒null/缺必填/未知或重复字段/超50/非法身份或时间或排序/非waiting_capacity/非null path/非空attempts，省略仍未知、[]才已知无等待；沿原GUI GREEN，T32消费已解码值。
- 预期 FAIL：strict旧snapshot/history不认识allocation，粗放cast会绕资源/enum保护。
- 最小实现：复用现有严格narrowing/读大小机制，单一共享类型源，不用any或unchecked断言。
- GREEN（`apps/gui`）：`bun run check`。
- 标准：Go/OpenAPI golden fixtures可逐字段解码；unknown/partial用量不变零。

### T30 — 所有整份配置保存的兼容 gate

- Files Create: —；Modify: `apps/gui/src/composables/useConfiguration.ts`, `apps/gui/src/composables/usePolicyDraft.ts`, `apps/gui/src/composables/useRouteDraft.ts`；Test Create: `apps/gui/tests/allocation-save-gate.test.ts`。
- Consumes: T28 supportsAllocation、T29已验证document/observations、现有revision操作状态；Produces: 所有whole-document PUT前共同gate及C5 newGroup显式mode重载，不新增传输API。
- RED `allocation save gate`：未知version/fields/kind、缺limits/5缺allocation或decoder失败，编辑器/路由/提供商所有整份保存入口PUT次数=0；exact4下allocation编辑/保存禁用，含allocation文档也不得经其他入口PUT，不过滤未知组。
- RED `allocation draft confirmed only`：exact5能力下合法router6配置生效仍整份PUT+base_revision；409保留draft并reload/rebase；超时/迟到旧epoch/revision响应不显示成功。
- RED `allocation v4 compatibility`：exact4保留既有观察、非allocation编辑/保存、limits、选择/pin操作，完整保留protocol/限额字段；这些不构成allocation支持，v3不新增运行时模式。
- 预期 FAIL：仅禁用新组按钮仍可经其他配置入口把未知内容覆盖。
- 最小实现：沿现有保存协调检查已验证cap/document，提供兼容提示，保持草稿和迟到保护，不加独立保存通道。
- GREEN（`apps/gui`）：`bun run check`。
- 标准：exact4既有操作不因缺allocation被全禁；缺allocation能力时不编辑/保存allocation，未知结构必无整份PUT；draft不是生效配置。

### T31 — 分配组创建与编辑

- Files Create: —；Modify: `apps/gui/src/components/routing/GroupEditor.vue`, `apps/gui/src/components/routing/GroupsTab.vue`, `apps/gui/src/routepure.ts`；Test Create: `apps/gui/tests/routing/allocation-editor.test.ts`。
- Consumes: T28 union、T30savegate；Produces: 现有组入口allocation编辑/名称/摘要，沿原props/events，不增加组级attempts。
- RED `allocation editor modes and nesting`：新增“分配组”，创建时显式选择“顺序分配/均衡分配”再调用newGroup重载；可嵌套provider/failover/rules/allocation并可反向引用，旧故障转移名称不改。
- RED `allocation editor validation`：16成员、4层、循环/模型/引用删除错误与Core一致；未生效draft不改变运行观察；生效一次wholePUT。
- RED `allocation editor accessible`：原生键盘控件、focus返回、窄窗、light/dark及reduced-motion样式约束沿用，不引入新动画。
- 预期 FAIL：现有组件把非failover都当rules，可能丢members或显示错误编辑器。
- 最小实现：显式三kind分支、复用有序卡片编辑与CSS变量；不做视觉重构或路由总开关。
- GREEN（`apps/gui`）：`bun run check`。
- 标准：模式无默认猜测、旧组不自动转换，新组仅经能力gate可编辑。

### T32 — 树预览与运行确认观察

- Files Create: `apps/gui/src/components/routing/AllocationTree.vue`；Modify: `apps/gui/src/components/routing/ActualOrder.vue`, `apps/gui/src/pages/LiveRouting.vue`；Test Create: `apps/gui/tests/routing/allocation-preview.test.ts`。
- Consumes: T25/T26 Core投影、T29 decoder、T31入口；Produces: 有界只读树组件，props为已解码AllocationPreview/Observation，不重算负载选择。
- 开发 brief：按 §1 独占三 Vue 文件及直接测试，用冻结 C5/T29 fixtures 先完成以下既有行为；不等 T26 producer 最终验收、不改 types/decoder/Go/API。先做 target tests+typecheck、独立首审；T25/T26 到齐再按原依赖合流，fixture GREEN 不冒称端到端。
- RED `allocation tree not flat order`：显示分配边界、直接成员、条件、当前入口和后备；balanced不是保证依次发送名单，旧路径仍原平面显示。
- RED `allocation confirmed observation`：分别显示member/provider/两类等待/失效原因；finalize_pending仍待确认，只有matching revision/epoch/generation的Core确认才换成功member。
- RED `allocation unknown and count fallback`：未知负载显示未知/不可用及AsOf；count节点显示“存在未设并发上限的入口，本节点本次按占用数量比较”，不传播父/兄弟。
- cold跟进仅Modify `apps/gui/src/pages/LiveRouting.vue`及本任务allocation-preview.test.ts；`allocation cold waiting visible and empty state`以零DB行但非空collection显示“本地容量等待 / 尚未分配”，不再报“还没有会话/请求”；commit后单次移交、取消无ghost，截断/省略不当完整空列表。只读新collection，不把item塞成Session/Request，不新增provider binding、TTL、usage或历史详情行为；沿原T32 GREEN，可与Rust tests无共享文件并行。
- 预期 FAIL：现有ActualOrder只表达平面，LiveRouting可能把全局primary当每会话选择。
- 最小实现：复用现有信息区和操作状态，树为观察而非可交互全画布；截断明确提示，不添加凭据读取/上游请求。
- GREEN（`apps/gui`）：`bun run check`。
- 标准：真实scope可见，reference不承诺下一请求；旧迟到结果不可复活失效绑定。

### T33 — 历史 attempt 与等待展示

- Files Create: —；Modify: `apps/gui/src/components/RequestDecision.vue`, `apps/gui/src/pages/Requests.vue`；Test Create: `apps/gui/tests/allocation-history.test.ts`。
- Consumes: T26历史/确认观察、T29 schema；Produces: 原历史详情中分配path、真实attempt及等待类别显示，不新增历史来源。
- 开发 brief：按 §1 独占两 Vue 文件及直接测试，消费冻结 C5/T29 history fixtures；开发不等 T32/T26 最终验收，可与 T32 无共享文件并行，不改其组件或共享类型。先 target tests+typecheck、独立首审，原 T26/T29/T32 合流后再验收。
- RED `allocation history repeated provider`：A429→A两行attempt，各自序号/派发证据/结果；N消耗=2，不按provider合并；capacity/429等待不同标签。
- RED `allocation history unknown is not zero`：未知/部分用量、dispatch unknown、清理后的记录保持原明确未知，不保证厂商不计费。
- RED `allocation history pending success`：等待/HTTP200/pending写入不显示成功换员；旧记录无allocation仍原展示，所有文本无key/rawsession。
- 预期 FAIL：旧详情只认识provider failover，新增重发可能被折叠或伪装一条发送。
- 最小实现：扩展现有详情块与原attempt循环，复用语义标签，不改usage计量/计费口径。
- GREEN（`apps/gui`）：`bun run check`；`bun run build`。
- 标准：类型/组件测试/前端构建通过；不把构建当原生验收，不打开默认App。

### T34 — 离线端到端语义与旧路径对照

- Files Create: `tests/integration/allocation_groups_test.go`, `tests/compatibility/allocation_scope_test.go`；Modify: —；Test: 同两文件。
- Consumes: T21/T26/T27/T33已完成合同；Produces: 生产parser/dispatcher/relay/store/control链的合成验收，不新增产品helpers。
- RED `TestAllocationOfflineDecisionMatrix`：规格§9全部11行逐行断言目标序列、attempt数、等待分类、最终失败/成功、节点member与真实provider。
- RED `TestAllocationOfflineLegacyScopeControl`：直接旧route及同oldgroup在外/内引用，对照选择/429/续接/普通去重；仅内部合格429允许A→A。
- RED `TestAllocationOfflineDayNightRestart`：dayA/nightB/C、有效/过期continuation、TTL零/边界/在途跨时段、重启丢hold但保节点member。
- RED `TestAllocationOfflineWireMatrix`：router6 config及v5转换、preview/history/snapshot/feature exact4/5/unknown与size/privacy golden；v3仅来源明确的历史golden。对照旧strict reader拒新kind、旧GUI拒5及DB011包兼容/预检矩阵，使用生产native/GUI对应fixture，不模拟客户端择路或宣称删组可降DB。
- 预期 FAIL：各层单测通过仍可能桥接错scope/path/终态，或新能力扩大旧行为。
- 最小动作：只补端到端fixture与断言；发现缺陷返回owning implementer任务修复，不在测试中复制selector/classifier算法。
- GREEN（根）：`go run ./scripts/verify integration`。
- 标准：integration+compatibility完整通过，所有网络是本地fake；不接触真实HOME或live provider。

### T35 — 首次竞争、取消与完成恢复端到端

- Files Create: `tests/integration/allocation_lifecycle_test.go`；Modify: —；Test: 同文件。
- Consumes: T34 fixture边界、T06/T07/T10/T13/T16/T21并发合同；Produces: 可控barrier/clock的离线竞态验收。
- RED `TestAllocationOfflineSharedCapacity`：多路由/分支共享limit1，fakeupstream maxInflight≤1；无限额旧请求可被新选择真实观察，publish改limit不清零。
- RED `TestAllocationOfflineFirstCASAndEpoch`：同会话首次多请求只一一致member；输CAS退票重读，删ID重建/新head/epoch阻止迟到旧回调。
- RED `TestAllocationOfflineWaitExitRace`：全满唤醒仍balanced、bound不迁移；取消/drain/deadline/config与grant同时发生不漏票/owner/速率预占、不超N。
- RED `TestAllocationOfflineFinalizeRecovery`：relay正常完成+终态写故障保持屏障；重启/重试只元数据，完成确认前后与GUI wire状态一致；网络计数恒定。
- 预期 FAIL：单包测试不足以暴露cap→DB/异步finalizer的跨边界竞态。
- 最小动作：只用测试barrier确定时序，不以sleep/放宽deadline掩盖失败；实现修复回owning task并单独复审。
- GREEN（根）：`go test ./tests/integration -run '^TestAllocationOffline(SharedCapacity|FirstCASAndEpoch|WaitExitRace|FinalizeRecovery)$' -count=1`。
- 标准：所有竞态分支有发送数/DB状态/资源归零断言；无忙等，无重放。

### T36 — 完整回归独立长验证轨道

- Files Create: —；Modify: —；Test: 现有 `scripts/verify/main.go` 指定入口及上述全部新增测试，不改入口/门限/冻结TUI。
- Consumes: T35完成的同一源快照；Produces: 命令/来源/退出码/FAIL或NOT_RUN的报告，交付在会话中，不额外新增证据文档。
- RED目标：前述具名测试在对应实现前已失败；本任务不重复制造产品回退，不用历史日志证明当前GREEN。
- GREEN（根，逐项）：`go run ./scripts/verify fast`；`go run ./scripts/verify integration`；`go run ./scripts/verify platform`；`bun x tsc --noEmit`。
- GREEN（根，单独长轨）：`go run ./scripts/verify race`；必须保留现有三步骤及internal的`-race -p=1 -timeout=30m`与专门snapshot容量test/后续skip安排。
- GREEN（`apps/gui`）：`bun run check`；`bun run build`。
- GREEN（`apps/gui/src-tauri`）：`cargo test`；`cargo clippy -- -D warnings`；`cargo fmt --check`。
- 不存在根 `bun run check`；fast不等于GUI suite，platform不等于native安装；缺toolchain/失败/可选NOT_RUN逐项报告，不自动安装依赖或改超时。
- 并行：无产品文件写入；按 §2 单重验证槽串行调度 race/GUI/Rust 全套，避免 CPU/输出目录争用；固定来源后可在 agent 余量内与独立 review 并行，不削减本节入口或门限。
- 标准：如实给出完成项及仍在运行的长轨；不把“已启动”说成PASS；先落地并行验证还是验后落地由主会话决定。
- 停止：不启动真实应用/服务、不live、不真实迁移/降级、不安装发布、不stage/commit/push；这些均非本任务自动后续。

## 5. Spec coverage（完整需求到 owning task）

| 已批规格位置 | 行为/边界 | Owning task 与关键证据 |
|---|---|---|
| §1 L9–20 | 可复用/双向嵌套/直接成员；非目标、API Key/订阅限制、旧行为 | T01–T03/T17/T31；`TestAllocationRejectsNestedSubscription`、`TestAllocationActualScopeLegacyControl`；Global Constraints |
| §2.1–2.2 | 历史来源保留，执行期以c42cddd真实接口为准；Snapshot已存在但非Inspect | 来源表/§0/C2；T04/T05/T17；同引擎无替代账本 |
| §2.3 L47–52 | 同引擎一致观察、唯一授票、等待/版本/迁移目标门 | §0、C2/C3/C5；交接已确认，完整移植检查点后按T04–T10/T23 producer推进 |
| §3.1 L60–66 | allocation/mode闭合联合、重复键/null/字段 | T01 `TestAllocationDecodeClosedUnion`、T28 round trip |
| §3.1 L67–71 | 16/64/4/32边界、循环/重复、全可达模型、引用删除、N1–4默认2 | T02 `TestAllocationStructureBounds`/ReachableProtection；T31编辑验证 |
| §3.2 L75–82 | 实际scope、双向混合进入/离开、pin/续接来源、预算不重置 | T10执行期跟进→T14 Entry桥→T15 cursor/EntryAt→T17 hook；EntryExistingRequestAtomic/AdmissionLateEntry/ActualScopeLegacyControl及PrefixSkipSourceOccurrence/Dispatch；T20/T34保原对照 |
| §3.3 | 合成例子三类组合及节点外work-legacy，历史v5输入沿基线转换为v6 | T03/T23/T24/T34；OfflineLegacyScopeControl/VersionNamespaces；fake配置保protocol/limits且无真实key |
| §4 L137–145 | 会话HMAC、直接成员非叶、冻结树/时刻、不预占所有候选 | T03/T10/T14；InitialPathCAS/AdmissionFreezesAuthorization |
| §4 L146–153 | 命中条件、内部后备、当前入口、未胜出无副作用、复用、去重、初选后声明序 | T03/T06/T15/T19；CurrentEntryNotBackupPool/FallbackOrder/PrefixSkipSourceOccurrence/PrefixSkipConsumeOnce；无发送skip仅消费来源occurrence |
| §4 L155–160 | dayA/nightB/C、continuation、TTL、在途跨边界 | T15/T34；ContinuationDayNight/TTLAndClock/OfflineDayNightRestart |
| §5.1 L166–172 | 安全先于send、全部速率、容量非健康、全满等/最终重查、失败优先级、N1不扩大 | T06/T07/T15/T17/T21；NewVersusBoundCapacity/HealthAndFailurePrecedence/PrefixSkipGuards/PrefixSkipDispatch/PrefixSkipCASRefresh；legacy无发送hook不放宽allocation容量推进 |
| §5.2 | 顺序优先、并发/速率满溢出、健康跳过、503合法后备 | T06/T17/T34；BalancedScores表的顺序对照、OfflineDecisionMatrix |
| §5.3 L184–188 | 当前入口/可发集合、U公式、自有/弱/强保留、观察纯度、pending不双计 | T04–T06；AccountingDoesNotChangeLegacyHolds/InspectIsPure/EffectiveOccupancy |
| §5.3 L189–195 | 较紧比例、无限额局部数量、rate-only、真计数、同分、共享范围 | T04/T06；UnlimitedInflightSurvivesPublish/BalancedScores/LocalCountFallback/AtomicTreeSelection |
| §5.3 数值表 | 三个数值例子与单层上限 | T06 `TestAllocationBalancedScores` |
| §6.1 L207–212 | 稳定key/member、隔离、初始及既有request全actual路径原子初选，失败无部分绑定 | T08/T10/T14/T34；InitialNestedAtomicity/EntryExistingRequestAtomic/EntryIdempotentEvidence/AdmissionLateEntry；重启仍保绑定不保hold |
| §6.1 L213–218 | 新轮/TTL/取消不重分配、bound只等目标、hot不外移、真实健康变化按健康原因 | T07/T15/T17/T21；BoundWaitOnlyTarget/NewVersusBoundCapacity/WaitFrozenTree |
| §6.2 L221–227 | Entry不重绑有效outer proposal，actual attempt与confirmed path分离；仅completed屏障成功换员 | T10 EntryOuterProposal→T11/T16/T35；FinalizeAtomicCAS/FinalizeBarrier/RelayNotSuccess/OfflineFinalizeRecovery |
| §6.3 L231–236 | 实质修改/模型验证、cosmetic不失效、选择性影响、持久epoch防ID复活 | T03/T09/T13；RuleIdentityIgnoresCosmetics/EpochNeverResurrects/InvalidationIsSelective |
| §6.3 L237–239 | 发送前guard、不打断所有已发、真实删除/父生命周期、记录清理原因、存储满失败 | T12–T14/T21；RetentionFollowsParent调用DeleteEndpointRoutingState并验回滚/保历史；StoreFullFailsClosed |
| §7.1 L245–250 | 仅actual allocation、完整未提交合格429、所有不重放终态、同provider例外/独立attempt | T19/T20；RetryPermitCannotEscape/RetryDurableAttempt/429NoReplayTerminals |
| §7.1 L251–252 | N2 A→A不能B；N1不等不B | T20 `TestAllocation429SharedBudgets`、T34矩阵 |
| §7.2 L256–258 | 请求共享60s单调计时、容量分账、总时限/cancel/drain | T18/T20/T21；429MonotonicBudget/429SharedBudgets/WaitExitRaces |
| §7.2 L259–263 | 单值≤128bytes、Retry-After/date、strict relative reset、取晚/health、不伪可靠提示 | T18/T20；429HintsStrict/429ReliableHintAndHealth |
| §7.2 L264–268 | 超余量不空等、零等仍guard、重复不重置、60s耗尽不凭空耗N、真实失败优先级 | T20；429SharedBudgets/ReliableHintAndHealth/NoReplayTerminals |
| §7.3 L272–279 | 健康惩罚、票据/owner释放重取、global不改、busy不抢、bound满等、退出和无锁等待 | T19–T21；RetryNeverBypassesHealth/429ReleaseReacquire/WaitExitRaces/WaitNoLockedIO |
| §8.1 L285–287 | whole PUT/base_revision、组UI两模式、双向嵌套及Core一致验证 | T24/T28/T30/T31；ConfigurationPresence/allocation editor modes and nesting |
| §8.1 L288–290 | 树预览、纯只读、AsOf/未知负载 | T25/T29/T32；PreviewPureAndBounded/PreviewUnknownAndLocalFallback |
| §8.1 L291–295 | member/provider/两等待、局部count、确认屏障/迟到、逐attempt与未知 | C4a/T22→T10/T11/T14–T21直接产/传事实→T26只读→T32/T33；429ProducesObservedFacts/RuntimeObservationStates均真实Dispatcher证明；cold补齐沿T14 owner→T23 wire→T26投影→T29 strictdecode→T32，只见真实等待，ColdWaitingVisibleWithoutRows/HandoffNoGhost/BoundsAndPresence及GUI cold空态覆盖 |
| §8.1 L296–298 | 256/64/512KiB、Rust隐私allowlist、四端共同shape | T23–T29；ControlBounds/PreviewProjectionLimit/native_body_limits/observation strict decode |
| §8.2 版本表 | 执行期router6/router-json-v6、API3、feature5继承exact4 limits、DB011；各命名空间分离 | 来源表/§0/C5、T08/T23/T28；VersionNamespaces/capability matrix；spec原版本观察不改 |
| §8.2 L311–314 | 旧strict Core拒新kind、旧GUI拒5；新GUI exact4保旧操作禁allocation，5闭合通过才支持；未知禁整份PUT | T23/T27/T28/T30/T34；CapabilitiesClosed/save gate/OfflineWireMatrix；包兼容/预检不把同format ID当兼容证明 |
| §8.2 L315–317 | 中断安全、旧绑定不回填、磁盘与随机View版本分离、备份降级、冻结v2/TUI | T08/T13/T36；Migration011Interrupted/DiskRevisionMatchesWriter/EpochPublicationRecovery；Global Constraints |
| §9 全11行 | 所有成功/本地/上游/重放/屏障/失效矩阵 | T34 `TestAllocationOfflineDecisionMatrix`；分项T17/T20/T16/T13 |
| §10 L339–345 | 配置边界、旧组对照、顺序/比例/保留、共享limit1、首次CAS与更新负载 | T01–T10/T17/T34/T35；OfflineSharedCapacity/OfflineFirstCASAndEpoch |
| §10 L346–349 | day/night、bound/hot、成员内外成功、重启/改名/规则失效 | T15–T17/T34/T35；OfflineDayNightRestart/OfflineFinalizeRecovery |
| §10 L350–354 | N1/2/4、全部提示、共享等待、取消/grant、冻结条件、完成失败/迟到恢复不发网 | T18–T21/T35；429SharedBudgets/OfflineWaitExitRace/OfflineFinalizeRecovery |
| §10 L355–356 | 控制/原生/GUI闭合和大小、无有损保存/密钥、未知usage与费用边界 | T23–T34；OfflineWireMatrix/allocation save gate/history unknown is not zero |
| §11 | 原spec/plan已批、执行及交接已授权；不以临时引擎/零值/无限重试替代 | 页首/§0/Global Constraints/T36；本次planner仅定点修计划，不代实现/验收 |

## 6. 静态自审与交付状态

- 作者只做静态检查：逐节spec coverage、生产文件所有权/依赖、所有新增类型与方法producer、任务RED断言/FAIL原因/GREEN标准、五条Review Focus落点。
- 原接线修订保留：T22前置值/事务合同，T14–T21直传事实、T26只读；执行期另按最新裁定补C3/C4及T10→T14→T17 actual-path Entry接口，任务仍36，不加入历史review发现作为新需求。
- 上轮仅补thinker冻结的C3/C4/T16终态guard、两轨文件归属及具名合成覆盖；Start/Finalize签名、AllocationFinalization、Entry/T14/T15、DDL、36编号、T22前移及原DAG保持，spec原字节不变，无新增choice。
- 后续本次仅按`ses_e28c52a8dffevudf1Zdaxbwx2N`补C4/T15/T17/C4a无发送prefix-skip接口、owner与覆盖；复用既有producer/consumer链，36编号/T22/原DAG、Store/Entry/Start签名及spec原字节不变，无新choice或待批产品决定。
- cold本次仅按`ses_e27921cf4ffeWBrhhQao2Hy7pM`补C4a/C5/T26 fixwave及T14/T23/T29/T32 owner/API、Rust保真tests；核对签名/producer-consumer、owner串行及无共享文件并行、36编号/T22/DAG links、占位符/行尾空白、spec SHA与staged空；不改spec、产品文件或旧行强必填合同，无新choice。
- 静态自审另核对DAG无环、producer先于consumer、共享文件串行，T19→T20/T26→T32为显式边；真实Dispatcher证明不以手工RecordAllocation夹具代替。
- 调度本次仅修 §1 当前 owner 表、§2 双 DAG/并发与验证预算、T32/T33 brief 及 T36 重验证排程；36 编号、spec SHA、原集成/验收 DAG 与 C1–C5 合同不变。双 DAG 分别检查无环，T26→T32 仍是验收边；冻结 fixtures 只解除开发等待，不代表真实 producer 通过。
- 文件存在性检查针对现有Modify/Test Modify；Create可尚未实现或正由移植者带入；capacity既有接口以固定c42cddd为准，新Inspect/selector/WaitSelect不冒称已完成。
- 校核命令只来自所选checkout的AGENTS、manifest和verify脚本；不存在根bun check；race三步骤和门限不缩短；不强制不存在的执行技能。
- 最终只读核对spec hash不变、本次仅写plan；并行57项移植可产生tracked/untracked差异，不以clean status为交接/移植成功证明，不stage他人变化。未跟踪plan用`git diff --no-index /dev/null <plan>`查看，退出1表示正常新增差异。
- 本次planner产品测试/构建/整合均 **NOT_RUN**；整合/接续实现已授权但由implementer执行；安装、live、真实迁移、stage/commit/merge/push不由本次修订授权，不能把静态检查冒称产品PASS。
- 无需重复确认owner交接或已批语义；若出现超出本裁定的consequential兼容/完整性选择，交thinker；T36先落地并行验证或验后落地仍交主会话决定。
- **STOP（仅本次planner）：修订及静态自审后交回主会话，按既有批准接续实施，不新增计划审批关、不自行实现。**
