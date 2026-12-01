# Target Groups and Conditional Routing Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 为现有路由增加可复用目标组，使用时间、星期和日期条件自动选择提供商，并以用户选定的摘要式编辑器管理规则。

**Architecture:** 条件声明、严格校验与时间求值放在独立的 `internal/targetgroup` 包；配置拥有者负责引用和版本，session 拥有者负责将规则期望提交为原有当前选择。后台协调与请求准入共用同一选择权威，续接绑定和缓存 TTL 沿用现有逻辑。GUI 通过现有控制连接和一次整份配置 PUT 编辑，使用 Go 预览接口解释规则，不在前端再实现路由求值器。

**Tech Stack:** Go 1.25、标准库 `time`/`time/tzdata`、现有 SQLite store、Vue 3/TypeScript、Tauri 2/Rust、Vitest。沿用现有锁文件，不新增运行时依赖。

**Spec:** `docs/superpowers/specs/2026-10-26-target-groups-rule-routing-design.md`。书面规格已获认可；用户明确选择“摘要式的”。实施者必须先读规格，再读本计划。

## Global Constraints

- 第一版只改变提供商选择，模型沿用路由的当前公共模型。
- 可复用目标组；嵌套 AND/OR；规则按顺序首条命中；必选默认目标；条件为时间、星期、日期例外。
- 自动选择后的会话处理“按照正常我们的软件中处理切换路由的方式处理”；不复制或改写 continuation、缓存 TTL 与在途冻结语义。
- 只有实际提供商变化才增加现有 generation。规则原因变化但提供商不变时，只更新观察信息。
- 最多 64 个组；每组最多 64 个成员、32 条规则、所有规则合计 128 个条件节点；树深度最多 8 层；每组所有日期叶节点合计最多 512 个日期值。
- 配置请求 256 KiB；快照 512 KiB。预览请求沿用 256 KiB，预览 JSON 响应沿用控制 JSON 的 512 KiB 有界读取和发送上限。
- 明确 IANA 时区；允许 `UTC`，拒绝空值、`Local` 和无效名称；时间区间开始包含、结束不包含；结束允许 `24:00`，开始不允许。
- 最多三次重新协调；失败协调退避至少 5 秒，后台至多 30 秒复查。下一次目标变化最多搜索未来 366 天、4096 个候选边界。
- 保持控制 API v3；私有 `router.json` 首次使用非空目标组时由 v1 升为 v2，之后不自动降级。TOML schema 4、DB 003 和冻结的 v2 TUI 均不升版、不重写。
- 摘要默认折叠，点“编辑条件”在本条规则内展开；只有“生效”提交配置。右侧预览在窄窗口移到下方。
- 日期例外由用户维护，未自动同步中国法定节假日。保留“尚未填写日期例外”的提示。
- 不增加上游探测、付费调用、请求重放、跨目标失败回退、节假日下载、比价、组嵌套或负载均衡。
- 不修改真实 OpenCode 配置、GUI 设置或用户运行状态；不安装应用、不运行默认设置的 App、不发布或合并。
- 计划基线为本地主仓库 `06e76f4`。现有三个 workflow 改动、权限文件删除及未跟踪 `.agents/` 不属于本任务；不暂存、不还原、不清理它们。

## Review Focus

1. **RF1，同目标退出自动模式：** 用户选回当前实际提供商，也必须清除组引用；generation 保持原值，托盘和 GUI 仍能确认模式改变。测试归 Task 4、6、8。
2. **RF2，路由删除后同名重建：** 旧定时器或慢预检不能将旧组结果提交给新路由；组 ID 相同也不能绕过修订与 selection cell 身份检查。测试归 Task 4、5。
3. **RF3，组成员移除后的续接：** 组移除成员但路由允许集合仍保留它时，旧 continuation 应按原 TTL 保留；显式移出允许集合后才沿原逻辑强制切换。测试归 Task 3、4。
4. **RF4，异步结果乱序：** 草稿 A 的预览或 PUT 回执晚于草稿 B、409 重载或连接换代到达时，不得覆盖新的预览、当前标记或操作结果。测试归 Task 7、8。
5. **RF5，摘要与复杂条件语义：** `(星期 AND (时段 OR 时段)) OR 指定日期`、空日期集合与跨午夜规则必须保留括号、完整含义及可访问文本；不能靠颜色或省略的文本判断。测试归 Task 1、7、8。

---

## 文件边界与执行顺序

下列文件为计划创建或修改的**仓库相对路径**，命令默认在仓库根目录执行。新文件名与接口在各任务中确定；已有源文件不做无关拆分。

| 任务 | 创建的主要单元 | 修改的既有拥有者 | 依赖 |
| --- | --- | --- | --- |
| 1 | `internal/targetgroup/{types,decode,compile,evaluate}.go` | 无 | 无 |
| 2 | `internal/targetgroup/{boundaries,next_change}.go` | Task 1 编译单元 | 1 |
| 3 | `internal/credentials/router_groups.go`、`internal/configured/target_groups.go` | router 文档、候选编译、graph/revision | 1 |
| 4 | `internal/session/target_groups.go`、`target_group_selection.go` | router、configuration、alignment | 2、3 |
| 5 | `internal/session/target_group_worker.go` | serve 生命周期 | 4 |
| 6 | Go 控制预览、GUI `target-group-client.ts` | DTO/OpenAPI、快照、Rust/TS 控制传输 | 4、5 |
| 7 | GUI `targetgroups/{draft,summary,preview-time}.ts`、`useTargetGroupDraft.ts` | config-client、routepure、useRouteDraft | 6 |
| 8 | GUI `TargetGroups.vue`、`TargetGroupEditor.vue`、`RuleConditionEditor.vue`、`RulePreview.vue`、`TargetGroupDetail.vue` | Providers、App、路由选择和托盘流程、样式 | 7 |
| 9 | 集成与容量回归 | README、API/GUI 说明、隔离预览 harness | 8 |

按 1 → 2 → 3 → 4 → 5 → 6 → 7 → 8 → 9 执行。每个任务完成自己的红/绿验证并提交，再进入下一项；不在接口尚未固定时并行修改同一个拥有者。

## Task 1: 条件声明、严格解析与当前时刻求值

**Files:** Create `internal/targetgroup/types.go`, `decode.go`, `compile.go`, `evaluate.go`, `fixtures_test.go`, `decode_test.go`, `evaluate_test.go`。

**Interfaces:**

- `Group`：`ID string`、`Name string`（可选）、`Timezone string`、`Members []string`、`Rules []Rule`、`DefaultTarget string`，JSON 名严格对应规格 §3。
- `Rule`：`ID string`、`Name string`（可选）、`When Condition`、`Target string`。
- `Condition`：`All []Condition`、`Any []Condition`、`Weekday []int`、`Time *TimeCondition`、`Date *DateCondition`；使用 nil 区分未出现字段，严格解码保证恰好一种节点，拒绝 null、未知/大小写变体和重复 JSON 键。
- `TimeCondition{Start, End string}`；`DateCondition{Op string; Values []string}`。`values: []` 合法，字段缺失和 null 非法。
- `Compile(group Group) (*Compiled, error)` 返回拥有深拷贝和已加载时区的不可变对象；`(*Compiled).Decide(at time.Time) Decision`；`(*Compiled).Trace(at time.Time) []RuleTrace`。
- `Decision{Target string; MatchedRule *string; EvaluatedAt time.Time}`；默认命中时 `MatchedRule=nil`。`RuleTrace{RuleID string; Matched bool; Condition ConditionTrace}`；`ConditionTrace{Path, Kind string; Matched bool; Children []ConditionTrace}`，不重复整个原始条件值。声明、Decision 和 Trace 的 JSON tag 均为 snake_case；此处固定 Go 与后续预览 wire 的对应关系。
- `ValidationError{Path, Reason string}` 使用固定原因和 schema 路径，不回显不可信值。`peakGroup() Group` 测试辅助返回规格 §3.3 的组，成员为 `target-a`、`target-b`。

- [ ] **Step 1 — 写失败测试。** 添加 `TestConditionStrictUnion`、`TestGroupLimits`、`TestGroupFirstMatchAndDefault`、`TestGroupWallClockAndDates`、`TestGroupCopiesInput`。表格覆盖 64/65 成员、32/33 规则、128/129 节点、深度 8/9、512/513 日期；测试所有合法边界也被接受。文档层 64/65 组上限归 Task 3。RF5 的混合嵌套表达式分别断言父节点与子节点真假。

```go
func TestGroupPeakBoundaries(t *testing.T) {
    compiled, err := Compile(peakGroup())
    if err != nil { t.Fatal(err) }
    for _, tc := range []struct{ at, target string }{
        {"2026-10-26T08:59:59+08:00", "target-b"},
        {"2026-10-26T09:00:00+08:00", "target-a"},
        {"2026-10-26T12:00:00+08:00", "target-b"},
        {"2026-10-26T14:00:00+08:00", "target-a"},
        {"2026-10-26T18:00:00+08:00", "target-b"},
        {"2026-10-31T15:20:00+08:00", "target-b"},
    } {
        at, err := time.Parse(time.RFC3339, tc.at)
        if err != nil { t.Fatal(err) }
        if got := compiled.Decide(at); got.Target != tc.target { t.Fatalf("%s: %#v", tc.at, got) }
    }
}
```

- [ ] **Step 2 — 确认红。** Run `go test ./internal/targetgroup -run 'Test(Condition|Group)' -count=1`；预期新接口尚未定义导致编译失败，而非依赖安装失败。
- [ ] **Step 3 — 实现严格解析与 Compile。** 在上述文件中实现接口和精确上限；复用 `internal/jsonstrict`。成员/规则 ID 使用与 `credentials.ValidAccountID` 相同的正则语义，在独立包内定义以避免导入环；跨文档提供商引用留给 Task 3。根条件深度为 1，all/any 与叶节点都计入节点总量；日期总量按各叶节点条目累加。导入 `_ "time/tzdata"`，不依赖本机 zoneinfo 文件存在。
- [ ] **Step 4 — 实现 Decide 与 Trace。** 一次传入时间只转换一次组时区；ISO 星期、跨午夜、`24:00`、日期 in/not_in 按规格执行。求值无 I/O；Trace 展示所有规则及节点，不能因短路而省略需要解释的子条件。
- [ ] **Step 5 — 确认绿。** Run Step 2 同一命令，再运行 `go test ./internal/targetgroup -count=1`；全部 PASS，无真实时间 sleep、无全局 `time.Local` 修改。
- [ ] **Step 6 — Commit。** 只暂存本任务文件；提交 `feat: add strict target group rule evaluation`。

## Task 2: 时区边界与下一次实际目标变化

**Files:** Create `internal/targetgroup/boundaries.go`, `next_change.go`, `boundaries_test.go`, `next_change_test.go`；extend `fixtures_test.go`。

**Interfaces:** Consumes Task 1 的 `Compiled`/`Decision`。Produces `(*Compiled).NextBoundary(after time.Time) (time.Time, bool)` 供调度使用；`(*Compiled).NextChange(after time.Time) NextChange` 供解释使用。

`NextChange{State string; At *time.Time; Target *string; CheckedUntil *time.Time; Reason string}`：`known` 必有 At/Target；`none_until` 必有 CheckedUntil；`unavailable` 的 Reason 为固定 `search_limit` 或 `time_calculation_unavailable`。常量 `SearchDays=366`、`MaxCandidates=4096`，HTTP 不允许覆盖它们。

- [ ] **Step 1 — 写失败测试。** `TestNextChangeSkipsSameTarget`、`TestNextChangeDefaultAndDates`、`TestNextBoundaryDST`、`TestNextChangeLimits`。同一目标的两条相邻规则不能被误报为目标变化；无规则组返回有界 none_until。用包内可注入候选迭代器触发 4096/4097 上限，不创建十万条规则来绕开规格上限。

```go
func TestNextChangePeakEnd(t *testing.T) {
    compiled, err := Compile(peakGroup())
    if err != nil { t.Fatal(err) }
    at := time.Date(2026, 10, 26, 7, 20, 0, 0, time.UTC)
    next := compiled.NextChange(at)
    if next.State != "known" || next.At == nil || next.Target == nil { t.Fatalf("%#v", next) }
    if !next.At.Equal(time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)) || *next.Target != "target-b" { t.Fatalf("%#v", next) }
}
```

- [ ] **Step 2 — 确认红。** Run `go test ./internal/targetgroup -run 'TestNext' -count=1`；预期 NextBoundary/NextChange 缺失。
- [ ] **Step 3 — 实现候选边界迭代器。** 枚举本地日期/星期切换、时段端点以及 `time.Time.ZoneBounds` 得到的时区偏移切换。用相邻 offset 区间将本地端点反算为 UTC，再回转校验：回转不相同的不存在时刻丢弃，重复时刻的两个 UTC 实例均保留。按 UTC 排序、去重、惰性推进；不能使用固定 24 小时推本地午夜，也不能逐秒扫描一年。
- [ ] **Step 4 — 实现 NextChange。** 从当前实际目标开始，只在候选时刻的 `Decide` 结果改变目标时返回 known；规则 ID 改变而目标相同则继续搜索。达到时间或候选上限分别返回 none_until 或 unavailable；日期表示溢出返回 unavailable，不崩溃、不编造零时间。NextBoundary 不依赖完整 NextChange 搜索成功，预测失败不能停止协调。
- [ ] **Step 5 — 确认绿。** Run Step 2，再运行 `go test ./internal/targetgroup -count=1`。DST 明确用 `Australia/Sydney`：`2026-04-04T16:00:00Z` 回拨后再次命中 02:00–02:30；`2026-10-03T16:00:00Z` 跳过 02:00，01:30–02:30 的窗口在跳变处结束。另测跨午夜星期以“当前本地日期”为准。
- [ ] **Step 6 — Commit。** 提交 `feat: calculate target group time transitions`。

## Task 3: 私有配置 v2、引用校验与不可变 Graph

**Files:** Create `internal/credentials/router_groups.go`, `router_groups_test.go`, `internal/configured/target_groups.go`, `target_groups_test.go`；modify `internal/credentials/router.go`, `router_candidate.go`, `router_candidate_test.go`, `thinking_test.go`、`internal/session/configuration.go` 的候选调用、`internal/app/router_view.go`、`internal/configured/routing_graph.go`, `revision.go`；extend `internal/app/config_document_test.go`。

**Interfaces:**

- `RouterDocument.TargetGroups *[]targetgroup.Group`，`json:"target_groups,omitempty"`；nil 表示 v1 没有字段，指向空 slice 表示 v2 显式空数组。`RouterLink.TargetGroup *string` 为可选非空组 ID。
- `BuildRouterCandidate(current RouterDocument, models []RouterModel, providers []RouterProvider, links []RouterLink, groups *[]targetgroup.Group) (RouterDocument, error)`：内部调用 groups=nil 保留当前组，非 nil 表示替换；所有调用点显式传参。外部旧 PUT 的拒绝由 Task 4 执行，不能把 nil 直接解释为清空。
- `GraphInput.TargetGroups []targetgroup.Group`；`EndpointSpec.TargetGroup string`；`(*Graph).TargetGroup(id string) (*targetgroup.Compiled, bool)` 与 `(*Graph).TargetGroups() []targetgroup.Group`。后者返回深拷贝，前者只暴露无可变字段的编译对象。

- [ ] **Step 1 — 写失败测试。** `TestRouterGroupsVersions` 断言 v1 原文档可读、首次非空保存变 v2、v2 空数组可往返、v2 缺字段/null 拒绝、删空不降版本。`TestRouterGroupLimits` 断言文档 64 组接受、65 组拒绝。`TestRouterGroupReferences` 断言组成员存在、默认/规则目标属于组、所有引用路由包含全部成员且成员支持当前模型；删除/取消模型导致引用失效时拒绝。`TestRouterGroupCandidatePreservesPrivateFields` 断言 keep、retired、body 和原有 quantizations 保留。

```go
// TestRouterGroupsVersions 中：empty 是显式空数组；v2 是含组的有效文档。
empty := []targetgroup.Group{}
next, err := BuildRouterCandidate(v2, v2.Models, v2.Providers, v2.Links, &empty)
if err != nil { t.Fatal(err) }
if next.Version != 2 || next.TargetGroups == nil || len(*next.TargetGroups) != 0 { t.Fatalf("%#v", next) }
```

- [ ] **Step 2 — 确认红。** Run `go test ./internal/credentials ./internal/configured ./internal/app -run 'Test(RouterGroup|TargetGroup)' -count=1`；预期字段和编译接口缺失。
- [ ] **Step 3 — 实现持久化与跨引用校验。** 保持原子私有 writer；v1 磁盘输出不带组字段；v2 必带数组。对 v1 禁止携带组字段或路由组引用。更新现有严格 shape 校验，使递归 Condition 与自定义解码都被检查；错误路径适配为 `target_groups[i]...`。当前 session 和旧测试调用在本任务先显式传 nil 保持编译，Task 4 再传入外部组字段。不把凭据带入规则包。
- [ ] **Step 4 — 编译进 Graph。** `compileRouterDocument` 将组和路由引用带入 GraphInput；编译组时深拷贝并验证当前模型兼容性。组顺序、规则顺序、时区和路由引用进入相关修订投影；相同声明不因 map 遍历顺序改变。RF3 断言“仅移除组成员”不会自动移除路由 providers，旧 RouteModel 仍可解析。
- [ ] **Step 5 — 确认绿。** 重跑 Step 2，再 `go test ./internal/credentials ./internal/configured -count=1`；通过既有配置回归，v1 文件不发生无请求的升级。
- [ ] **Step 6 — Commit。** 提交 `feat: persist and compile target group configuration`。

## Task 4: 自动选择权威、请求准入与手动退出

**Files:** Create `internal/session/target_groups.go`, `target_group_selection.go`, `target_groups_test.go`, `target_group_admission_test.go`；modify `internal/session/router.go`, `configuration.go`, `alignment.go`；extend `continuation_test.go`, `configuration_ttl_completion_test.go`, `configuration_concurrency_test.go`。

**Interfaces:**

- `session.ConfigUpdate.TargetGroups *[]targetgroup.Group` 保留是否提供字段。新增错误代码 `CodeConfigUpgradeRequired="config_upgrade_required"`、`CodeGroupDecisionChanged="target_group_decision_changed"`（仅内部重算）、`CodeGroupUnstable="target_group_unstable"`。
- `TargetGroupObservation{GroupID, ConfigRevision, Model, DesiredTarget, State, ErrorCode string; EvaluatedAt time.Time; MatchedRule *string; NextChange targetgroup.NextChange}`；State 为 ready/pending/error。
- `(*Router).EnsureTargetGroup(ctx context.Context, endpointID string) error`；`(*Router).TargetGroupObservationLocked(endpointID string) (TargetGroupObservation, bool)` 供持有 DecisionRW 读锁的快照投影使用，返回深拷贝。
- 原有 `commitSelection` 保留无 guard 包装，抽出 `commitSelectionGuarded(ctx context.Context, cell *selectionCell, endpointID, providerID, preflightRevision string, guard func(*configured.View, time.Time) error) (SwitchResult, error)`。
- `SwitchResult` 增加 `TargetGroupExited bool` 和 `ConfigRevision string`；`Changed` 仍只表示实际提供商改变。控制层在 Task 6 投影模式变化信息。
- 测试辅助 `newTargetGroupFixture(t *testing.T) *targetGroupFixture`，集中在 `target_groups_test.go`：提供临时 router 文件/store、Router、可推进假时钟、预检阻塞通道、选择保存故障开关。复用现有 fake 语义，不启动 goroutine 定时循环。

- [ ] **Step 1 — 写失败测试。** 覆盖以下命名场景与断言：

| Test | 精确断言 |
| --- | --- |
| `TestTargetGroupAdmissionReconcilesBeforeBegin` | 故意不运行定时器；09:00 后新用户轮走 target-a，在途请求保持 target-b |
| `TestTargetGroupSameTargetManualExit`（RF1） | Switch 到当前提供商后 `TargetGroupExited==true`、ConfigRevision 改变、generation 相等、磁盘路由无组引用 |
| `TestTargetGroupPreflightRevalidated`（RF2） | 阻塞预检，改变规则/模型/边界，或删除后同名重建路由；释放后旧结果不能提交到新 cell |
| `TestTargetGroupContinuationUsesExistingTTL`（RF3） | 旧成员仍在允许列表：等于 TTL 留旧，超过 TTL 跟随新；TTL=0、失败、凭据失效继续通过现有分支 |
| `TestTargetGroupFailureKeepsAuthority` | 本地预检/SQLite 失败不增加 generation，不改原选择，不改用默认目标；无权威选择则拒绝准入 |
| `TestTargetGroupGenerationOverflow` | 当前 generation 为 MaxInt64 时切换失败、不回绕，不丢失最后确认的权威选择 |
| `TestTargetGroupConfigCompatibility` | v2 旧式 PUT 得 CodeConfigUpgradeRequired 且文件/选择不变；v1 旧式 PUT 保持成功 |

- [ ] **Step 2 — 确认红。** Run `go test ./internal/session -run 'TestTargetGroup' -count=1`；预期新权威接口缺失。
- [ ] **Step 3 — 实现协调提交。** 预检在全局锁外，沿用每路由 cell gate；提交走原有 MutationMu → DecisionRW → store 顺序。guard 在权威区间重验 cell 身份、配置修订、路由组、模型和一个捕获的提交时间的 Decide 结果。观察状态锁只在权威锁之后获取，持有观察锁时不得反向取权威锁；同目标只更新原因，不写 selection。NextChange 的有界长搜索放在权威锁外，按不可变组/修订和当前边界窗口复用；配置改变、边界到达或墙钟跳变使缓存失效，不能让每条请求在全局锁内扫描 4096 个边界。
- [ ] **Step 4 — 接入 Begin 与失败退避。** Begin 原有决策区间前协调，读锁内核对该时刻的期望与协调记录，变化则释放锁重新协调；最多三次后返回 CodeGroupUnstable，不发上游。失败记录按 cell/修订/模型/组/期望目标隔离，5 秒内并发请求复用本地失败观察；有可用旧选择时继续原 Begin，无选择时返回现有 unavailable。不改 TurnKind、LastActivityAtMS 或 TTL 的计算来源。
- [ ] **Step 5 — 接入配置和手动操作。** v2 PUT 在 build 前拒绝缺少 groups；接受的候选按一个捕获时刻计算所有自动路由期望，冲突 selections 返回字段错误。手动 Switch 走原子配置变更移除该路由组引用，选择相同提供商也执行模式变更；内部协调不调用这个手动入口。配置写入前失败不退出；rename 后对齐失败沿用现有警告与不可用选择语义。SwitchModel 对不兼容成员整体拒绝。
- [ ] **Step 6 — 确认绿。** Run Step 2，随后 `go test ./internal/session -count=1` 和 `go test -race ./internal/session -run 'Test(TargetGroup|HotSwitch|SwitchRevalidates|C2CacheTTL)' -count=1`。必须同时保留既有手动矩阵断言，不能只新增一组“看起来类似”的假状态测试。
- [ ] **Step 7 — Commit。** 提交 `feat: reconcile target group choices through session authority`。

## Task 5: Core 后台协调和停机生命周期

**Files:** Create `internal/session/target_group_worker.go`, `target_group_worker_test.go`；modify `internal/app/serve.go`, `dispatch.go`；extend `internal/app/configured_serve_test.go`。

**Interfaces:** Consumes Task 2 NextBoundary、Task 4 EnsureTargetGroup。Produces `(*Router).RunTargetGroups(ctx context.Context)`（阻塞循环，仅一个调用者拥有）和 `(*Router).WakeTargetGroups()`（容量 1 的合并通知，不阻塞配置提交）。使用已有 RouterDeps.Now/AfterFunc 接缝，不另造真实 sleep 的测试时钟。

- [ ] **Step 1 — 写失败测试。** `TestTargetGroupWorkerBoundaryAndClockJump`：新边界立即协调、最迟 30 秒重新看墙钟、休眠恢复只处理当前时刻。`TestTargetGroupWorkerRetryDelay`：同一失败至少间隔 5 秒、后台不超过 30 秒复查，新修订/新期望立即可试。`TestTargetGroupWorkerOldWakeCannotRecreateRoute`（RF2）：删除/重建、取消后迟到 timer callback 无写入。`TestTargetGroupWorkerStopJoinsBeforeStoreClose`：协调器已停止后才允许 store.Close，未启动/空组不泄漏计时器。
- [ ] **Step 2 — 确认红。** Run `go test ./internal/session ./internal/app -run 'TestTargetGroupWorker' -count=1`。
- [ ] **Step 3 — 实现循环与唤醒。** 同时考虑最近候选边界、失败重试和 30 秒墙钟上限；计算 NextChange 失败不阻止该循环。配置发布只发合并通知，不能在持有 MutationMu/DecisionRW 写锁时同步调用 EnsureTargetGroup。启动先协调当前时间，不回放历史选择；无 GUI/无请求时照常执行。
- [ ] **Step 4 — 接入 serve 拥有关系。** 在 `serveRuntime.run` 的 bgCtx 上启动并保留 done；进入 drain 后 cancelBackground，停机 join 与既有 producer/retention 一样在关闭 store 前完成，失败启动路径也必须 cancel/join。协调器不拥有 HTTP server，不扩大现有 drain 宽限。选择发布由已有 1 Hz 快照 producer 进入 SSE，不新建连接或轮询 API。
- [ ] **Step 5 — 确认绿。** 重跑 Step 2，再 `go test -race ./internal/session ./internal/app -run 'Test(TargetGroupWorker|ConfiguredServe)' -count=1`；假时钟检查 done 和保存计数，不能以固定等待 30 秒判定通过。
- [ ] **Step 6 — Commit。** 提交 `feat: run target group scheduling within Core lifecycle`。

## Task 6: 控制契约、状态快照和只读预览传输

**Files:** Create `internal/control/target_group_preview.go`, `target_group_preview_test.go`, `internal/app/target_group_control.go`, `target_group_control_test.go`, `apps/gui/src/control/target-group-client.ts`, `apps/gui/tests/control/target-groups.test.ts`；modify `api/control.openapi.yaml`, `internal/control/{configuration,selection,dto,decode,decode_configured,snapshot}.go`, `internal/app/{configuration_control,routing_snapshot,routing_snapshot_validation,snapshot,snapshot_budget,use,dispatch}.go`, `apps/gui/src/control/{config-client.ts,api/schema.d.ts,api/decode.ts,api/client.ts}`, `apps/gui/src/transport/tauri-fetch.ts`, `apps/gui/src-tauri/src/control.rs`；extend `internal/control/{control,selection,configuration}_test.go`、`internal/app/use_test.go`、`apps/gui/tests/tauri-fetch.test.ts`、`apps/gui/src-tauri/src/control/tests.rs`。

**Interfaces:**

- Config GET 始终返回 `target_groups: Group[]`；Config PUT 接受可选字段指针以区分旧请求和空数组。TS `ConfigDocument.target_groups: TargetGroup[]`，额外本地 `targetGroupsSupported: boolean` 标识 GET 是否有字段；该能力位不写回 PUT。旧 Core 能继续显示既有页面，组入口禁用。
- `SelectionSummary.target_group?` 投影 Task 4 观察，JSON 字段为 `id`、`evaluated_at`、`desired_target`、`matched_rule`、`state`、可选 `error_code`、`next_change`。路由仍引用组时此对象必须存在：只投影匹配当前 view/cell 的记录，否则投影含组 ID 的 pending，不能让观察缺失伪装成手动模式。`matched_rule` 可为 null；pending 允许无 evaluated_at/desired_target/next_change，ready/error 必须拥有对应观察，Go/TS 解码器一致校验。
- 显式退出组的 selection 回执增加可选 `target_group_exited: true` 与 `config_revision: <64-hex>`，未退出时省略。保持原有 changed/generation 含义，CLI 遇到该标志输出“已退出目标组，使用 <目标>”；同目标也不显示“未改变”掩盖模式变化。
- 在 `target-group-client.ts` 导出 `Condition` 严格联合、`TargetGroup`、`TargetGroupPreviewResult` 类型，字段与 Go 的 snake_case wire 对应；配置客户端只作类型导入，避免运行时循环依赖。在 `api/client.ts` 从既有 postSelection 提取 `decodeSelectionReceipt(raw: unknown, endpoint: string, accountId: string): SelectionReceipt`；SelectionReceipt 保留 endpoint/current/generation，并增加可选 target_group_exited/config_revision，不要求返回原先未返回的 changed 字段。
- `TargetGroupPreviewRequest{Group targetgroup.Group; At string}`；At 是严格校验并用 `time.Parse(time.RFC3339Nano, ...)` 解析的字符串，避免通用 reflect shape 将 time.Time 当作 JSON 对象。`TargetGroupPreviewResult{Decision targetgroup.Decision; Rules []targetgroup.RuleTrace; NextChange targetgroup.NextChange; ConfigRevision string}`。wire 字段 snake_case，时间输出 RFC3339Nano。新增 `ConfigurationAPI.PreviewTargetGroup func(context.Context, TargetGroupPreviewRequest) (TargetGroupPreviewResult,error)`。
- `POST /api/v3/target-groups/preview` 采用现有 host/token/media/严格 JSON/大小保护；at 必须是带 offset 或 Z 的 RFC3339。Rust Route 新增 `TargetGroupPreview { body: String }`，请求 256 KiB、响应 512 KiB；TS `previewTargetGroup(options: FetchSnapshotOptions, group: TargetGroup, at: string): Promise<TargetGroupPreviewResult>` 只通过 `tauri-control://core`。

- [ ] **Step 1 — 写失败测试。** `TestTargetGroupControlConfigRoundTrip`、`TestTargetGroupPreviewReadOnly`、`TestTargetGroupPreviewAuthAndBounds`、`TestTargetGroupSnapshotStates`；前者覆盖 v2 旧 PUT 的 409 与普通 revision 409 不混淆。预览前后比较文件字节、SQL 选择/请求数、凭据 resolver 次数、fake transport 次数全部不变。token、host、重复字段、非法时区/at、过大 body 均在调用规则前拒绝。

```ts
it('keeps mode-only receipts distinct from provider generation changes', () => {
  const raw = { endpoint: 'build', previous: 'target-a', current: 'target-a', changed: false,
    generation: '7', selected_at: '2026-10-26T01:00:00Z', finishing_sessions: {},
    target_group_exited: true, config_revision: 'a'.repeat(64) };
  expect(decodeSelectionReceipt(raw, 'build', 'target-a')).toMatchObject({ generation: '7', target_group_exited: true, config_revision: 'a'.repeat(64) });
});
```

- [ ] **Step 2 — 确认红。** Run `go test ./internal/control ./internal/app -run 'TestTargetGroup' -count=1`；在 `apps/gui` 运行 `bunx vitest run tests/control/target-groups.test.ts tests/tauri-fetch.test.ts --maxWorkers=1`；确认新 endpoint/字段未实现导致失败。
- [ ] **Step 3 — 实现 Go 投影与 handler。** GET 脱敏投影只添加组声明；预览读取一个当前 view 校验成员，纯编译/Trace/Decide/NextChange，不解析凭据，不写任何状态。配置升级错误映射 409 `config_upgrade_required`；三次准入不稳定映射数据侧 503。group metadata 必须参与快照深拷贝、候选容量校验和 unavailable 分支；不能把对齐失败记录投影为 ready。
- [ ] **Step 4 — 实现契约与双端传输。** OpenAPI、Go DTO 漂移验证、GUI schema/decode、Rust Route 和 TS routeFor 同步更新。GUI 解码所有联合与数量上限；旧 GET 缺 groups 是能力缺失，present null 是坏响应。更新 CLI 及控制结果校验接受同目标退出回执，保持旧响应可读。禁止改写冻结 v2 的 OpenAPI 或 TUI schema。
- [ ] **Step 5 — 确认绿。** 重跑 Step 2；`go test ./internal/control -count=1` 包含 DTO/OpenAPI 与冻结 v2 零差异检查；在 `apps/gui/src-tauri` 运行 `cargo test control::tests`。确认 Rust 不接受任意 URL、WebView 不接收控制令牌、预览取消仍经现有 cancel 通道。
- [ ] **Step 6 — Commit。** 提交 `feat: expose target group state and authenticated preview`。

## Task 7: GUI 草稿、规则摘要和预览异步状态

**Files:** Create `apps/gui/src/targetgroups/draft.ts`, `summary.ts`, `preview-time.ts`, `apps/gui/src/composables/useTargetGroupDraft.ts`, `apps/gui/tests/targetgroups/{draft,summary,preview-time}.test.ts`, `apps/gui/tests/target-group-flow.test.ts`；modify `apps/gui/src/control/config-client.ts`, `routepure.ts`, `composables/useRouteDraft.ts`；extend `tests/control/{config-client,c7-config}.test.ts`, `tests/routepure.test.ts`。

**Interfaces:**

- `TargetChoice = {kind:'provider';id:string} | {kind:'group';id:string}`；禁止将组 ID 与提供商 ID 合并为无类型字符串。
- `Intent` 保留旧 provider 字段以读取旧暂存，增加 `targetGroup?: string | null`；undefined 保持组引用，string 选组，null 明确退出。`selectGroup(doc: ConfigDocument, routeID: string, groupID: string): ConfigDocument` 深拷贝、补齐该路由成员；`replaceGroup(doc: ConfigDocument, group: TargetGroup): ConfigDocument` 补齐所有引用路由，不静默移除旧 members。
- `summarizeCondition(condition: Condition): string` 返回完整、带必要括号的中文摘要；只格式化，不求真假。`groupReferences(doc: ConfigDocument, groupID: string): string[]`；引用影响与删除校验复用同一 pure helper。
- `resolvePreviewTime(localDate: string, localTime: string, zone: string): {kind:'valid';instants:string[]} | {kind:'gap'} | {kind:'invalid'}`：有效时返回 round-trip 验证过的 RFC3339 实例；重复本地时间返回按 UTC 排序的两个实例，UI 默认第一个并允许选择；不存在时间返回 gap，未填完/非法输入返回 invalid，不能让 Date 自动改到别的时间。基于 Intl 时区 offset 候选和回转校验，不引入第二份规则求值逻辑。
- `useTargetGroupDraft(state: ShallowRef<ConnectionState>, config: ReturnType<typeof useConfiguration>, fetch: FetchLike, results: ResultSink): TargetGroupDraftFlow`。其 `session` 是保存 base document/revision 与 identity 的 ShallowRef，`draft` 为 `Ref<TargetGroup|null>`，`busy` 为 `Ref<boolean>`，`preview` 为 idle/loading/ready/error 联合状态的 ShallowRef，`impact` 为受影响路由及成员增量的 ComputedRef；方法为 `open(id?:string): void`、`discard(): void`、`apply(): Promise<void>`、`setPreviewAt(at:string): void`、`remove(replacements:Record<string,TargetChoice>): Promise<void>`。在该文件导出 TargetGroupDraftFlow 和上述 session/preview/impact 类型；使用现有 buildConfigPut/putConfig/config.reload，不再创建 controller/SSE。
- `buildConfigPut` 对支持组的 Core 始终保留完整组声明、`target_group` 与 auth keep。对旧 Core 且没有组能力，省略不受支持字段以保留原有编辑功能；不能通过它提交新组。

- [ ] **Step 1 — 写失败测试。** `draft.test.ts` 断言共享成员补齐、旧成员不被自动删除、模型兼容、带相同 ID 的 provider/group 不混淆，以及旧暂存安全清理。`summary.test.ts` 固定 RF5 的输出：

```ts
expect(summarizeCondition({ all: [
  { weekday: [1, 2, 3, 4, 5] },
  { any: [{ time: { start: '09:00', end: '12:00' } }, { time: { start: '14:00', end: '18:00' } }] }
]})).toBe('周一至周五 且（09:00–12:00 或 14:00–18:00）');
expect(summarizeCondition({ date: { op: 'not_in', values: [] } })).toBe('不在排除日期中（尚未填写）');
```

`preview-time.test.ts` 断言 Sydney 2026-04-05 02:15 得到 `2026-04-04T15:15:00Z` 与 `2026-04-04T16:15:00Z` 两个实例；2026-10-04 02:15 为 gap；Shanghai 普通时间只有一个实例。

- [ ] **Step 2 — 确认红。** 在 `apps/gui` Run `bunx vitest run tests/targetgroups tests/target-group-flow.test.ts tests/routepure.test.ts --maxWorkers=1`。
- [ ] **Step 3 — 实现 pure 草稿与摘要。** 满足以上接口；新增组使用合法稳定 ID、空规则和默认目标，未选择成员/默认目标时阻止生效。修改/删除提供商或模型时检查组引用，不能沿旧级联路径悄悄移除组引用。summary 保留任意深度合法树，空日期集合按明确含义显示。
- [ ] **Step 4 — 实现异步预览与提交。** 预览节流 200 ms，变更时取消旧请求；同时用单调 ticket、identity、base revision 和草稿指纹屏蔽迟到响应（RF4）。预览不更改配置/当前选择。保存仍一次 PUT；回执后等待同一 server_epoch、较新 sequence、匹配 revision 的快照再更新实际标记；失败对齐显示配置已保存/选择未完成。409 升级错误与 revision 冲突显示不同文案，后者丢弃草稿重载，无自动重试。
- [ ] **Step 5 — 实现路由投影兼容。** `project/review/pruneIntent/cleanLocal` 识别组意图、能力和成员兼容；选组不把预览提供商塞进显式 selections。手动选 provider 清除组引用；组模式回执确认以 revision 和观察为准，不等待一个可能随时段再次改变的固定 provider。所有 stashes 继续只存有界意图，不保存完整配置/凭据。
- [ ] **Step 6 — 确认绿。** 重跑 Step 2，再运行 `bunx vitest run tests/control/config-client.test.ts tests/control/c7-config.test.ts tests/c7-routes.test.ts --maxWorkers=1`。用延迟 fake responses 验证 A→B→A、断开重连、409 后旧预览到达、卸载取消，不用真实网络。
- [ ] **Step 7 — Commit。** 提交 `feat(gui): add target group drafts and faithful rule summaries`。

## Task 8: 摘要式编辑器、流水线入口和托盘模式确认

**Files:** Create `apps/gui/src/components/targetgroups/TargetGroupEditor.vue`, `RuleConditionEditor.vue`, `RulePreview.vue`, `apps/gui/src/components/TargetGroupDetail.vue`, `apps/gui/src/pages/TargetGroups.vue`, `apps/gui/src/targetgroups/target-groups.css`, `apps/gui/tests/target-groups-ui.test.ts`；modify `apps/gui/src/App.vue`, `pages/Providers.vue`, `pages/Routes.vue`, `components/{RouteRow,RoutePill}.vue`, `composables/useSelection.ts`, `control/state/selection-flow.ts`, `route-pipeline.css`；extend `tests/{workspace,c7-routes,route-spotlight,tray}.test.ts` 和 `tests/control/selection-flow.test.ts`。

**Interfaces:** `TargetGroups.vue` 嵌入 AI 服务页“目标组”标签；传入 config document、group flow、disabled，不新增全局导航目的地。`TargetGroupEditor` 接收完整组草稿，emit `update:group`，使用 recursive `RuleConditionEditor` 编辑所有五种节点；`RulePreview` 只消费 Task 7 的 preview 状态。`TargetGroupDetail` 消费快照观察与原 current，不自行计算规则。路由选择器用 Task 7 TargetChoice，并 emit 管理指定 group 的导航意图。

`PendingSelection` 增加 `groupID?: string`（打开确认时捕获）、`targetGroupExited?: boolean` 与 `receiptConfigRevision?: string`（回执确认后写入）；保留原 receiptGeneration。它们只服务一次显式操作，不写 GUI 存储或 router.json。

- [ ] **Step 1 — 写失败组件测试。** `target-groups-ui.test.ts` 覆盖默认摘要折叠、就地展开/收起、任意嵌套括号、添加/排序/删除规则、成员/时区/默认目标、日期例外提示、当前/期望分离、预览错误、共享组受影响路由、引用组删除前指定替代。对收起、改变预览时间、点击候选项断言 `PUT count===0`；只点生效后 `PUT count===1`。

```ts
// 既有 selection-flow harness 的 RF1 断言：receipt 只改变模式，不提高 generation。
expect(nextSnapshot.selections[0].generation).toBe(previousSnapshot.selections[0].generation);
expect(nextSnapshot.selections[0].target_group).toBeUndefined();
expect(inspectSelection(pendingModeExit, nextState)).toBe('completed');
```

另测较旧 sequence、其他 revision 或仍有 target_group 时不能 completed。增加 `waits for receipt when mode-exit snapshot arrives first`：submitting 时 SSE 先显示无组且实际目标相同，应继续等待回执，不能因为 base revision 已改变而丢掉自己的操作，也不能在回执到达前报告成功。

- [ ] **Step 2 — 确认红。** 在 `apps/gui` Run `bunx vitest run tests/target-groups-ui.test.ts tests/control/selection-flow.test.ts tests/tray.test.ts --maxWorkers=1`。
- [ ] **Step 3 — 实现摘要式页面。** 默认摘要和命中目标始终可读；条件树就在当前规则展开，排序/删除/目标选择无需展开。嵌套编辑、空组合校验和节点上限来自 Task 7；不把草图有限的星期+两个时段表单当成通用 AST 编辑器。默认目标常驻；预览宽屏在右、窄屏在下，显示草稿/已保存来源，DST 重复时间提供 offset 选择，gap 显示字段错误。
- [ ] **Step 4 — 接入现有流水线。** 保持主胶囊坐标、尺寸、spotlight、搜索、暂存和一次 Apply 交互；组用叠层图标与名称，详情显示实际/期望/原因/下一次变化。选择器按当前模型筛选组，选择具体目标可退出组。AI 服务组列表提供真实新建/编辑/删除入口；不加入草图轮播、虚拟数据、假连接或假成功动作。
- [ ] **Step 5 — 接入 App 操作互斥和托盘。** 组编辑/提交纳入现有 actionBlocked/lifecycleLocked，防止同时编辑提供商或路由；沿用统一操作消息。模式退出时，托盘允许选择“当前 provider”作为退出动作，并在原确认中写明退出组。selection-flow 在 submitting 的模式退出中允许等待先到的候选 SSE，回执到达后才按 receipt revision、较新 sequence、current 和 generation 下限确认；其他 revision 不确认，沿用既有超时/不重试规则。原普通切换仍保留代次增长检查。导航离开未保存组时保留该会话内草稿、取消预览，返回恢复；重连/外部修订变更使其失效，不能继续提交旧 base。
- [ ] **Step 6 — 确认绿。** 重跑 Step 2，再 Run `bun run check`、`bun run build`。组件覆盖键盘展开/收起、可访问标签和禁用原因；浏览器 harness 检查 1024/736/375/320px、深色、Reduce Motion 和长中文名称无横向溢出，已选主胶囊不因打开列表位移。
- [ ] **Step 7 — Commit。** 提交 `feat(gui): manage target groups with summary rule editing`。

## Task 9: 端到端故障回归、文档与交付证据

**Files:** Create `tests/integration/target_groups_test.go`, `internal/app/target_group_capacity_test.go`；extend `internal/app/configured_serve_test.go`, `apps/gui/tests/workspace-preview.ts` 和相应测试 fixtures；modify `README.md`, `api/README.md`, `apps/gui/README.md`；create `docs/evidence/target-groups/2026-10-26-validation.md`。

**Interfaces:** 消费前八任务的真实 API、会话与 Vue 组件。测试只用独立临时 state/config、假凭据、本地 fake upstream；测试 helper 启动/停止实际 Core，但不读取或改写用户状态。验证记录按“命令、来源 commit、结果、限制”填写，不预填 PASS。

- [ ] **Step 1 — 添加端到端验收用例。** 用同一个稳定 `model=build` 先在假时钟低峰请求 target-b，跨边界新用户轮到 target-a，旧在途及 continuation 按现有 TTL 跑完；再通过 CLI/API 手动选择当前实际 target-a 退出组，后续边界不再改变 build，review 继续自动切换。stop/restart 后按当下时间选择，不回放历史。加入凭据/SQL 故障、共享组编辑、同名路由重建、旧 PUT 和无 GUI 空闲协调；断言上游请求次数无重试/回退。
- [ ] **Step 2 — 容量与观测一致性。** 构造仍满足 256 KiB 配置上限的最大组/路由样本，确认启动及候选发布检查计入新增 512 KiB 快照负担。超限拒绝发生在发布前；历史观测降级仍按既有 data_state 语义，不能虚构 ready 组观察。确认旧 current、不同代次、错误组修订不被拼为一次快照。
- [ ] **Step 3 — 更新使用说明。** 记录 schema v2 与旧 Core 拒绝降级、API v3 配套 GUI、摘要式编辑/模式退出、日期例外手工维护和失败保留已确认目标；示例使用假提供商 ID，不含真实 key。说明价格提示与自定义组规则分别显示，实际请求统计仍按 provider/model。
- [ ] **Step 4 — 跑最终离线矩阵。** 只在本地隔离环境运行下表；这些是实施时要求，本次编写计划未执行：

| cwd | Command | 通过标准 |
| --- | --- | --- |
| repo | `go run ./scripts/verify fast` | 退出 0，所列必需 Go/Bun 检查全部通过 |
| repo | `go run ./scripts/verify integration` | 退出 0，含新增组场景，无 provider 网络 |
| repo | `go run ./scripts/verify race` | 退出 0，无 race；锁/worker 修改必须跑 |
| repo | `go test -tags routertest ./internal/session ./internal/app -count=1` | 退出 0，保留发布测试接缝覆盖 |
| repo | `bunx tsc --noEmit -p tsconfig.json` | 冻结 TUI 类型不受影响 |
| `apps/gui` | `bun run check` | vue-tsc 与 GUI 全部测试通过 |
| `apps/gui` | `bun run build` | 退出 0，正式包不含演示 fixture |
| `apps/gui/src-tauri` | `cargo test` | Rust 离线测试通过 |
| `apps/gui/src-tauri` | `cargo clippy -- -D warnings` | 无 warning |
| `apps/gui/src-tauri` | `cargo fmt --check` | 无格式差异 |
| repo | `git diff --check` | 无空白错误 |

- [ ] **Step 5 — 检查真实 Vue 渲染边界。** 扩展已有 workspace-preview harness，仅导入测试 fixtures，不挂载用户设置。查看摘要编辑、组/单目标选择、共享引用影响与失败状态；明确记录浏览器模拟证据不等同原生已安装验收。若执行者选择原生运行，必须先按 GUI README 创建隔离设置/HOME 并指向假 Core；本任务不授权安装、真实迁移或付费验收。
- [ ] **Step 6 — 自审与 Commit。** 将每项规格 §10 映射到测试/截图记录；检查没有新自动请求、双份规则求值或误改原 TTL。仅提交任务文件，提交 `test: verify target group routing and summary UI end to end`。在报告中列出未运行的原生/真实供应商验收，不把它们写为 PASS。

## 计划自审与执行交接

| 规格范围 | 对应任务 |
| --- | --- |
| §1–2 目标、范围和模块边界 | Task 1、3–8 |
| §3 配置/成员/模型/复用 | Task 3、4、7、8 |
| §4 条件、上限、时区/DST | Task 1、2、7 |
| §5 原有会话语义、并发、失败 | Task 4、5、9 |
| §6 摘要式 UI、手动退出与删除 | Task 4、7、8 |
| §7 状态、预览、下一次变化 | Task 2、6–8 |
| §8 DeepSeek 日期例外与价格边界 | Task 1、7–9 |
| §9 v1/v2、API v3 与冻结 TUI | Task 3、4、6、9 |
| §10 验收 | 各任务红/绿步骤、Task 9 全链路 |

本计划的接口、类型名、数量上限、RF1–RF5 归属已逐项自审；所有 checkbox 保持未执行，编写计划本身不作为功能测试证据。

实施前由用户审阅本文件并选择执行方式。本计划建议 **Subagent-driven**：九个任务横跨配置、并发权威、生命周期和三端契约，逐任务独立审查更容易在错误进入后续 UI 前发现问题。若用户选择 Native，则由当前 agent 顺序实施，结束后做一次完整分支独立审查；不得因为写好了计划就提前编写产品代码。
