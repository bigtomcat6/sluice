# 路由策略重做（第一期）实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 把“目标组成员”和“故障转移候选”合成每条路由一条名单。名单顺序就是尝试顺序。时间规则做成可复用的时段，手动切换改成置顶，每条路由可尝试 1–4 次。

**Architecture:**
- 名单、组、时段的解析、校验、展开和下次变化，集中放在新的纯逻辑包 `internal/routepolicy`。条件求值复用 `internal/targetgroup`。
- `credentials` 负责 router.json 第 5 版和旧版转换。`configured` 把名单编进不可变的图。
- `session` 的协调器为所有路由维持首选，并管理置顶；请求按冻结的候选最多发 N 次。
- 控制接口仍是 v3。GUI 在路由流水线页上加浮窗，提供商页加“组”和“时段”两个标签页。

**Tech Stack:**
- Go 1.25 和标准库 `time`，加上现有的 modernc sqlite v1.59。
- Vue 3.5 / TypeScript 5.9 / Vitest，以及 Tauri 2 / Rust。
- 不新增任何依赖。

**Spec:** `docs/superpowers/specs/2026-11-05-routing-policy-redesign-design.md`（用户 2026-11-05 已认可，合并 11-05、11-06 的已批准补充）。实施者先读规格，再读本计划。本计划里的“§n”都指规格的章节；“失败策略”指 `docs/superpowers/specs/2026-11-04-upstream-failure-policy-design.md`。

## Global Constraints

- **工作位置：** 工作树 `model-router-routing-policy`，分支 `feat/routing-policy`，基线 `origin/main` c096499319b234b126b964cac83e11bb0cceb47b（#67）。Task 1–8 已变基到该基线；Task 9 按本次对齐后的规格重做，变基前保存的未提交改动只作参考，不原样套用。
- **提交与发布：** 每个任务结束时在本分支提交一次，提交信息里不写署名行。整个第一期最后提一个 PR，用压缩合并（squash）。没有用户的明确同意，不推送、不合并、不安装、不发布。
- **数值上限：**
  - 路由名单 0–16 项。
  - 故障转移组 1–16 个成员。
  - 规则组最多 32 个“如果”分支，“否则”必填。
  - 组最多 64 个，时段最多 64 个。
  - 嵌套最多 4 层：路由名单算第 0 层，名单直接引用的组算第 1 层。
  - 单个时段沿用现有条件上限：128 个节点、8 层、512 个日期值。
- **尝试与冷却：**
  - `attempts` 取 1–4，新建路由默认 2。每个请求最多记录 16 次跳过。
  - 仅完整、未提交的 HTTP 拒绝经失败策略 §4 的有限矩阵分类为可换候选，且通过 §5 全部门槛，才换下一个；普通 400/422 及请求、内容、上下文否决不换。
  - 保留失败策略的 64 KiB 错误体上限、真实 EOF 要求、恢复占位与 ticket 顺序栅栏，不另写一套。
  - 冷却沿用 T30/R/C60/A300：T30 为 30 秒，R 按 Retry-After 限定 1–300 秒、默认 30 秒；C60/A300 首次触发需同 scope/class 在最近 60 秒内两次有效失败，分别冷却 60/300 秒，计数和恢复规则以失败策略 §6 为准。
  - candidate/credential 两级 scope 共用 4096 个槽位，冷却和恢复状态只在内存里，重启清空；冷却或恢复占位忙均记 `cooling_skip`，不计尝试次数。
  - 零派发且全部被跳过（包括 16 次跳过上限）时：N = 1 向起点发一次，不过健康闸门、不取恢复占位，只做被动记账，只写一条普通尝试、不写跳过记录；N ≥ 2 返回 503 `failover_all_cooling`，Retry-After 按失败策略 §10.1。
  - 候选为起点加计划顺序，去重后按冻结公共模型过滤；取代旧的显式候选 3 个／并入后 4 个上限，但不超出冻结集合。
- **协调器：** 提交失败后退避至少 5 秒，墙钟每 30 秒复查一次。下次变化最多向后查 366 天、4096 个候选边界（`targetgroup.SearchDays`、`targetgroup.MaxCandidates`）。
- **大小上限：**
  - 配置请求 256 KiB，快照 512 KiB。
  - 预览：请求 256 KiB，响应 64 KiB。
  - 历史详情 64 KiB。
  - provider-recency：最多 4096 项，响应 256 KiB。
  - capabilities 响应 4 KiB。
- **版本号：** router.json 升到第 5 版。控制接口保持 v3，数据库迁移到 009，capabilities 的 `version` 升为 3，恰好四个字段：`version: 3`、`max_attempts: 4`、`default_attempts: 2`、`retryable_statuses`（与失败策略 v2 相同的 108 项）。冻结的 TUI v2 和 `control.v2.openapi.yaml` 不动。不修改已经应用过的迁移 001–008。
- **安全：**
  - 测试只用离线夹具和合成凭据，不把任何密钥读进输出。
  - 不改用户真实的 router.json、数据库、OpenCode 配置或正在运行的 Core。
  - OpenCode 测试只用 `OPENCODE_CONFIG` 指向 `router-lab/opencode-config/` 下的文件，不改任何 `opencode.json`。
  - 要用 commandcode 时，到时候先问用户。
- **本计划自己定的两条（规格没写到这么细）：**
  - 配置 PUT 的请求字段 `selections` 在第 5 版里属于旧形状，返回 409 `config_upgrade_required`。手动选择一律走置顶接口。PUT 回执里的 `selections` 保留，报告发布后每条路由的首选。
  - 现有的选择接口只接受 `{provider}`。为了实现 §7.3“用新的 `config_revision` 置顶”，置顶请求增加可选字段 `config_revision`；不一致时返回 409 `config_revision_conflict`（Task 11）。
- **测试红灯的范围：**
  - 每个任务结束时，`go build ./...`、`go vet ./...` 和本任务涉及的包的测试必须通过。
  - 全量检查只在切片末尾要求全绿：
    - Task 5 末（P1）：`go run ./scripts/verify fast` 和 `integration`。
    - Task 9 末（P2）：同上，再加 `race`。
    - Task 12 末（P3）：同上，再加 `cargo test`。
    - Task 17 末（P4）：GUI 的 `bun run check`。
  - Task 7–9 之间，按旧语义写的目标组和故障转移集成测试允许暂时失败。Task 9 负责把它们改写成第 5 版语义。
  - 已知的基线失败（`supervisor`、`lifecycle_probe`）单独列出，不能算作本次改动引入的问题。

## Review Focus

1. **置顶与配置发布竞争：** 浮窗 PUT 成功后，另一个客户端又发布了一版配置；这时置顶请求带的 `config_revision` 已经过期。期望：置顶被拒绝，返回 409 `config_revision_conflict`；置顶不会套用到新配置上；界面显示“配置已生效，置顶没有生效”。测试归 Task 11（接口）和 Task 14（界面）。
2. **睡眠跨过到期时间：** Mac 睡眠期间越过了置顶的到期时间。期望：醒来后 30 秒内的那次复查取消置顶、重算首选，不补发睡眠期间错过的变化。测试归 Task 8。
3. **升级后残留的旧草稿：** GUI 本机暂存的路由草稿还是旧形状（带 `failover`、`target_group`、`selections`）。期望：GUI 丢弃这份草稿并提示一次，不能拿它去 PUT，否则会一直收到 409。测试归 Task 13。
4. **置顶的提供商被删除时有请求在途：** 期望：在途请求按冻结的候选完成；同一次发布里置顶被清除；快照里看不到这个置顶。测试归 Task 8。
5. **转换时当前选择本身已经失效：** 数据库里的当前提供商已被删除，或不支持路由的当前模型。期望：把它当作“没有当前选择”，转换结果仍能通过第 5 版校验，开了故障转移的路由只保留候选。测试归 Task 5。

---

## 文件边界与执行顺序

| 任务 | 切片 | 创建 | 主要修改 | 依赖 |
|---|---|---|---|---|
| 1 | P1 | `internal/routepolicy/{types,decode}.go` | `internal/targetgroup/decode.go` | — |
| 2 | P1 | `internal/routepolicy/{compile,validate}.go` | — | 1 |
| 3 | P1 | `internal/routepolicy/{expand,next_change}.go` | — | 2 |
| 4 | P1 | `internal/credentials/router_policy.go` | `internal/credentials/router.go` | 2 |
| 5 | P1 | `internal/credentials/router_convert.go`、`internal/app/router_upgrade.go` | — | 3、4 |
| 6 | P2 | `internal/store/migrations/009_route_policy.sql`、`internal/store/route_pins.go` | `internal/store/{migrations,attempts}.go` | — |
| 7 | P2 | `internal/configured/route_policy.go` | credentials 候选、configured 图、session/control 配置、`app/{router_view,serve}.go` | 5 |
| 8 | P2 | `internal/session/{primary,primary_worker,pins}.go` | `session/router.go`，删除 `session/target_group_*.go` | 6、7 |
| 9 | P2 | — | `session/{failover,router,decision_trace}.go`、`app/{dispatch,failover_dispatch}.go`、AGENTS.md | 8 |
| 10 | P3 | `internal/control/{routing_preview,routing}.go`、`internal/app/routing_preview_control.go` | control 快照、failover、history；删除 target-group 预览 | 9 |
| 11 | P3 | `internal/control/provider_recency.go`、`internal/store/provider_recency.go` | `control/selection.go`、`app/use.go` | 8 |
| 12 | P3 | — | `apps/gui/src-tauri/src/{control,tray}.rs`、`api/README.md`、`api/control.openapi.yaml` | 10、11 |
| 13 | P4 | `apps/gui/src/control/{routing-client,condition}.ts` | `config-client.ts`、`api/schema.d.ts`、`useRouteDraft.ts` | 12 |
| 14 | P4 | `src/components/routing/RouteDialog.vue`、`src/routing/{flip,apply}.ts` | `RouteRow.vue`、`RoutePill.vue`、`Routes.vue` | 13 |
| 15 | P4 | `src/components/routing/{ModelArea,ThinkingSlider}.vue`、`src/routing/{vendors,thinking}.ts` | `routepure.ts` | 14 |
| 16 | P4 | `src/components/routing/{TargetArea,ActualOrder}.vue`、`src/routing/list-edit.ts` | — | 14 |
| 17 | P4 | `src/components/routing/{GroupsTab,SchedulesTab,GroupEditor,ScheduleEditor}.vue` | `Providers.vue`、`App.vue`、`RequestDecision.vue`；删除 `TargetGroups.vue` 等 | 15、16 |
| 18 | P5 | — | `tests/integration`、文档、验收记录 | 17 |

**执行顺序：** 按 1 → 18 依次执行。Task 10、11 互不依赖，可以对调。Task 15、16 互不依赖，可以对调。除这两对外，不并行修改同一个文件的拥有者。

**命令约定：**

- Go 命令在仓库根目录执行。
- GUI 命令在 `apps/gui` 执行：`bun run check`，等价于 `vue-tsc --noEmit && vitest run --maxWorkers=1`。
- Rust 命令在 `apps/gui/src-tauri` 执行：`cargo test`。

---

## P1 Core 配置（不改变正在运行的 Core 行为）

### Task 1: 名单积木的类型与严格解码

**Files:**
- Create: `internal/routepolicy/types.go`、`internal/routepolicy/decode.go`、`internal/routepolicy/decode_test.go`
- Modify: `internal/targetgroup/decode.go`（新增导出函数）

**Interfaces:**
- Produces（`internal/targetgroup`）：
  - `func DecodeCondition(raw json.RawMessage, path string) (Condition, error)`：包一层现有的 `decodeCondition`，语义完全相同。
- Produces（`internal/routepolicy`）：
  - 卡片：`type Card struct { Provider string \`json:"provider,omitempty"\`; Group string \`json:"group,omitempty"\` }`。
  - 时段：`type Schedule struct { ID string \`json:"id"\`; Name string \`json:"name"\`; Timezone string \`json:"timezone"\`; When targetgroup.Condition \`json:"when"\` }`。
  - 规则：`type Rule struct { ID string \`json:"id"\`; If string \`json:"if"\`; Then Card \`json:"then"\` }`。
  - 组：`type Group struct { ID, Name, Kind string; Members []Card; Rules []Rule; Else *Card }`。JSON 键为 `id`、`name`、`kind`、`members`、`rules`、`else`，后三个带 `omitempty`。
  - 常量：`KindFailover = "failover"`、`KindRules = "rules"`。
  - 常量：`MaxRouteItems = 16`、`MaxMembers = 16`、`MaxRules = 32`、`MaxGroups = 64`、`MaxSchedules = 64`、`MaxDepth = 4`、`MinAttempts = 1`、`MaxAttempts = 4`、`DefaultAttempts = 2`。（跳过上限 16 由 Task 6 的 `store.MaxFailoverSkips` 定义，这里不重复。）
  - 错误类型：`type ValidationError struct { Path, Reason string }`，实现 `error`。Reason 用固定短语，不回显不可信的值。
  - `func DecodeSchedules(raw json.RawMessage, path string) ([]Schedule, error)`
  - `func DecodeGroups(raw json.RawMessage, path string) ([]Group, error)`
  - `func DecodeCards(raw json.RawMessage, path string) ([]Card, error)`
  - 解码规则：拒绝未知字段、`null` 和重复键；卡片必须恰好有一个键；`kind: failover` 只允许 `members`，`kind: rules` 只允许 `rules` 和 `else`。

- [ ] **Step 1: 写失败测试** `decode_test.go`：

```go
func TestDecodeCardStrictUnion(t *testing.T) {
    for raw, wantPath := range map[string]string{
        `[{"provider":"a","group":"g"}]`: "route[0]",
        `[{}]`:                           "route[0]",
        `[{"provider":"a","x":1}]`:       "route[0].x",
        `[null]`:                         "route[0]",
    } {
        _, err := DecodeCards(json.RawMessage(raw), "route")
        var ve *ValidationError
        if !errors.As(err, &ve) || ve.Path != wantPath { t.Fatalf("%s: %v", raw, err) }
    }
}
```

  另外三项测试：
  - `TestDecodeGroupKinds`：failover 组带 `else` 被拒；rules 组缺 `else` 被拒；未知 `kind` 被拒。
  - `TestDecodeScheduleCondition`：`when` 的错误路径形如 `schedules[0].when.all[1].time`，与 targetgroup 相同。
  - `TestDecodeRoundTrip`：用规格 §3.1 的 JSON 解码后再编码，结果字节稳定。
- [ ] **Step 2:** 运行 `go test ./internal/routepolicy -count=1`，确认因为函数未定义而编译失败。
- [ ] **Step 3: 实现。** 按上面的签名写 `types.go`、`decode.go`。严格对象解析照搬 targetgroup 的 `strictObject` 做法，不要导出它。在 `targetgroup/decode.go` 加 `DecodeCondition`。
- [ ] **Step 4:** 运行 `go test ./internal/routepolicy ./internal/targetgroup -count=1`，确认 PASS。
- [ ] **Step 5: 提交**（把规格和本计划一起带上）：

```bash
git add internal/routepolicy internal/targetgroup/decode.go docs/superpowers/specs/2026-11-05-routing-policy-redesign-design.md docs/superpowers/plans/2026-11-05-routing-policy-redesign.md
git commit -m "feat(routepolicy): add strict route policy types and decoding"
```

### Task 2: 编译与校验

**Files:**
- Create: `internal/routepolicy/compile.go`、`internal/routepolicy/validate.go`、`internal/routepolicy/compile_test.go`、`internal/routepolicy/fixtures_test.go`

**Interfaces:**
- Consumes：Task 1 的全部类型。
- Produces：
  - `type ProviderModels map[string]map[string]bool`：提供商 ID 映射到它支持的公共模型 ID 集合。
  - `type Policy struct { Schedules []Schedule; Groups []Group }`
  - `type Mode int`，取值 `ModeSave`（时段编译失败即报错）或 `ModeLoad`（时段编译失败时记为“损坏”，不报错）。
  - `func Compile(p Policy, providers ProviderModels, mode Mode) (*Compiled, error)`：深拷贝输入，`*Compiled` 不可变。
  - `func (c *Compiled) ValidateRoute(path string, items []Card, attempts int, model string) error`
  - `func (c *Compiled) Reachable(items []Card) (providers, schedules []string)`：包含所有分支和“否则”，去重，按首次出现排序。
  - `func (c *Compiled) BrokenSchedules() []string`
  - `func (c *Compiled) Policy() Policy`：返回深拷贝。
  - 测试辅助 `implementerPolicy() (Policy, ProviderModels)`：返回规格 §3.1 的时段和组。所有提供商都支持 `deepseek-v4.1-flash`，`glm-only` 只支持 `glm-5`。
- 每个时段的编译方式：构造一个只有一条规则的 `targetgroup.Group` 再调用 `targetgroup.Compile`。这样上限和语义都与目标组完全一致。

```go
targetgroup.Group{ID: s.ID, Name: s.Name, Timezone: s.Timezone,
    Members: []string{"active", "inactive"},
    Rules: []targetgroup.Rule{{ID: "active", When: s.When, Target: "active"}},
    DefaultTarget: "inactive"}
```

- **错误路径格式：** `schedules[i]`、`groups[i].members[j]`、`groups[i].rules[j].if`、`groups[i].else`，以及 `ValidateRoute` 收到的 `path` 加 `[k]`。
- **错误原因（固定短语）：** `unknown provider`、`unknown group`、`unknown schedule`、`cycle`、`too deep`、`duplicate card`、`too many items`、`attempts out of range`、`provider does not support the route model`。

- [ ] **Step 1: 写失败测试**：
  - `TestCompileLimits`：65 个组、65 个时段、17 个成员、33 条规则都被拒，每项断言对应的 Path。
  - `TestCompileRejectsCycle`：组 a 的成员是组 b，组 b 的成员是组 a。断言 Reason 为 `cycle`。
  - `TestCompileDepth`：路由 → g1 → g2 → g3 → g4 通过；再加一层 g5，断言 `too deep`。
  - `TestCompileDuplicateCard`：同一组的成员重复、同一规则组的分支卡片和 `else` 相同、同一名单重复，三种都被拒。名单 `[group-1, commandcode]` 和 group-1 的 `else = commandcode` 跨层重复，允许。
  - `TestCompileUnknownRefs`：未知的提供商、组、时段都被拒。
  - `TestValidateRouteModelCompatAllBranches`：group-1 的 `else` 换成 `glm-only`，路由模型为 `deepseek-v4.1-flash`，断言 `{Path: "links[0].route[0]", Reason: "provider does not support the route model"}`。
  - `TestValidateRouteAttempts`：0 和 5 都报 `attempts out of range`；空名单加 `attempts=2` 合法。
  - `TestCompileLoadModeToleratesBrokenSchedule`：时区为 `Mars/Phobos`。`ModeSave` 报错，路径为 `schedules[0].timezone`；`ModeLoad` 不报错，`BrokenSchedules()` 返回 `["dp-peak"]`。
  - `TestReachableIncludesAllBranches`
- [ ] **Step 2:** 运行 `go test ./internal/routepolicy -run 'Compile|ValidateRoute|Reachable' -count=1`，确认 FAIL。
- [ ] **Step 3: 实现。** 用 `compile.go` 实现 `Compile`：引用表、环检测（深度优先，带访问栈）、深度和上限。用 `validate.go` 实现 `ValidateRoute`：名单上限、`attempts` 范围、引用存在、对 `Reachable` 的结果逐一检查是否支持该模型。
- [ ] **Step 4:** 运行同一条命令，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(routepolicy): compile and validate schedules, groups and routes"`。

### Task 3: 展开、来源路径与下次变化

**Files:**
- Create: `internal/routepolicy/expand.go`、`internal/routepolicy/next_change.go`、`internal/routepolicy/expand_test.go`、`internal/routepolicy/next_change_test.go`

**Interfaces:**
- Consumes：Task 2 的 `*Compiled` 和 `implementerPolicy()`。
- Produces：
  - `type Step struct { Kind string \`json:"kind"\`; ID string \`json:"id,omitempty"\`; Index int \`json:"index"\` }`。`Kind` 的取值和含义：
    - `route`：`Index` 是名单位置。
    - `group`：`ID` 是组 ID。
    - `member`：`Index` 是成员位置。
    - `rule`：`ID` 是规则 ID，`Index` 是分支序号。
    - `else`：`Index` 为 0。
  - `type PlanItem struct { Provider string \`json:"provider"\`; Source []Step \`json:"source"\` }`
  - `type ScheduleError struct { Schedule, Group, Reason string }`。JSON 键为 `schedule`、`group`、`reason`；Reason 固定为 `schedule_unavailable`。
  - `type Plan struct { Items []PlanItem; Errors []ScheduleError }`
  - `func (p Plan) Providers() []string`
  - `func (it PlanItem) DecidingRule() (group string, rule *string, ok bool)`：取来源路径里最靠后（离提供商最近）的规则组；走“否则”时 `rule == nil`。
  - `func (c *Compiled) Expand(items []Card, at time.Time) Plan`
  - `func (c *Compiled) ExpandGroup(id string, at time.Time) (Plan, error)`
  - `func (c *Compiled) ScheduleActive(id string, at time.Time) (bool, error)`
  - `func (c *Compiled) ScheduleTrace(id string, at time.Time) (targetgroup.ConditionTrace, error)`：取 `Trace(at)[0].Condition`。
  - `func (c *Compiled) ScheduleNextChange(id string, after time.Time) targetgroup.NextChange`：`Target` 为 `active` 或 `inactive`。
  - `type PlanChange struct { Change targetgroup.NextChange; Next Plan }`
  - `func (c *Compiled) NextPlanChange(items []Card, after time.Time) *PlanChange`：名单能到达的时段一个都没有（即顺序固定）时返回 `nil`。
- **展开规则（§2.2）：**
  - 提供商按首次出现去重。
  - 同一次展开里，已经展开过的组再遇到时直接跳过。
  - 损坏的时段一律按“不在时段内”处理，并记一条 `ScheduleError`。
- **`NextPlanChange` 的算法**（签名不能决定它，这里写明）：

```text
scheds := Reachable(items).schedules 去掉损坏的；为空 → return nil
cur := Expand(items, after).Providers(); until := after + SearchDays 天; t := after
循环：next := 所有 scheds 的 NextBoundary(t) 中最早者；任何一个 !ok → Unavailable(time_calculation_unavailable)
      next > until → NoneUntil(CheckedUntil=until)
      计数 > MaxCandidates → Unavailable(search_limit)
      p := Expand(items, next)；若 p.Providers() != cur → Known(At=next)，Next=p；否则 t = next
```

- [ ] **Step 1: 写失败测试**：

```go
func TestExpandImplementerPeakAndOffPeak(t *testing.T) {
    p, pm := implementerPolicy()
    c := mustCompile(t, p, pm) // 测试辅助：Compile(p, pm, ModeSave)，出错即 t.Fatal
    route := []Card{{Group: "group-1"}, {Provider: "commandcode"}, {Provider: "opencode-go"}, {Provider: "opendesign"}}
    peak := c.Expand(route, mustTime(t, "2026-11-05T10:00:00+08:00")).Providers()
    off := c.Expand(route, mustTime(t, "2026-11-05T20:00:00+08:00")).Providers()
    if !slices.Equal(peak, []string{"opendesign2", "commandcode", "opencode-go", "opendesign"}) { t.Fatal(peak) }
    if !slices.Equal(off, []string{"commandcode", "opencode-go", "opendesign"}) { t.Fatal(off) }
}
```

  其余测试：
  - `TestExpandSourcePaths`：opendesign2 的来源是 `[{route,"",0},{group,"group-1",0},{rule,"r1",0}]`。
  - `TestExpandGroupOnce`：同一个组被引用两次，只展开一次。
  - `TestExpandBrokenScheduleFallsToElse`
  - `TestDecidingRule`：嵌套两个规则组时取内层；走“否则”时 rule 为 nil。
  - `TestNextPlanChangeKnown`：从 `2026-11-05T08:00:00+08:00` 起，At 为 09:00+08:00，Next 以 opendesign2 开头；从 10:00 起，At 为 12:00。
  - `TestNextPlanChangeSkipsNoOpBoundary`：两个分支都指向同一个提供商时，跳过时段边界。
  - `TestNextPlanChangeFixedIsNil`
  - `TestNextPlanChangeDST`：时段为 America/New_York 每天 09:00–17:00；从 `2026-03-08T18:00:00-04:00` 起，At 为 `2026-03-09T09:00:00-04:00`。
  - `TestScheduleTraceAndActive`
- [ ] **Step 2:** 运行 `go test ./internal/routepolicy -count=1`，确认 FAIL。
- [ ] **Step 3: 实现** `expand.go`、`next_change.go`。
- [ ] **Step 4:** 运行 `go test ./internal/routepolicy ./internal/targetgroup -count=1`，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(routepolicy): expand routes with sources and predict plan changes"`。

### Task 4: router.json 第 5 版的读取与校验

**Files:**
- Create: `internal/credentials/router_policy.go`、`internal/credentials/router_policy_test.go`
- Modify: `internal/credentials/router.go`（字段、版本上限、按版本分支解析）

**Interfaces:**
- Consumes：`routepolicy.DecodeSchedules`、`DecodeGroups`、`DecodeCards`、`Compile(..., ModeLoad)`、`ValidateRoute`。
- Produces：
  - `RouterDocument` 新增 `Schedules []routepolicy.Schedule \`json:"schedules,omitempty"\`` 和 `Groups []routepolicy.Group \`json:"groups,omitempty"\``。
  - `RouterLink` 新增 `Route []routepolicy.Card \`json:"route,omitempty"\`` 和 `Attempts int \`json:"attempts,omitempty"\``。
  - 旧字段 `Failover`、`TargetGroup`、`Providers`、`TargetGroups` 暂时保留，只用于读取第 1–4 版。
  - `const RouterVersionCurrent = 5`
  - `func RouterProviderModels(doc RouterDocument) routepolicy.ProviderModels`
  - `func CompileRouterPolicy(doc RouterDocument, mode routepolicy.Mode) (*routepolicy.Compiled, error)`
- **解析规则：**
  - 版本范围 1–5，第 6 版报 `unsupported version`。
  - 第 5 版：
    - `schedules`、`groups` 缺省时视为空；每条 link 的 `route` 缺省时视为空，`attempts` 必须存在。
    - 出现 `target_groups`、`links[].failover`、`links[].target_group`、`links[].providers` 任何一个，报 `(path, "not allowed in version 5")`。
    - 用 `ModeLoad` 编译；读取时（Core 启动、文件被外部改动）对每条 link 只做结构检查；引用的提供商不存在或不支持当前模型不报错，由规格 §5.1 的本地检查跳过。
  - 第 1–4 版：
    - 出现 `schedules`、`groups`、`links[].route`、`links[].attempts` 任何一个，报 `(path, "requires version 5")`。
    - 其余解析不变。
- 本任务**不改** `BuildRouterCandidate` 和写入路径，正在运行的 Core 行为不变。

- [ ] **Step 1: 写失败测试**：
  - `TestParseRouterV5RoundTrip`：§3.1 的文档能读入，再写回，结果相等。
  - `TestParseRouterV5RejectsLegacyFields`：四个旧字段各一例。
  - `TestParseRouterLegacyRejectsV5Fields`
  - `TestParseRouterRejectsV6`
  - `TestParseRouterV5RouteErrorsUseLinkPath`：断言 `links[0].route[1]`。
  - `TestParseRouterV5ToleratesBrokenScheduleOnLoad`
- [ ] **Step 2:** 运行 `go test ./internal/credentials -count=1`，确认 FAIL。
- [ ] **Step 3: 实现。** 在 `router_policy.go` 写 `parseRouterPolicy(raw []byte, envelope map[string]json.RawMessage, version int, doc *RouterDocument) error`，在 `ParseRouter` 里按版本调用它。
- [ ] **Step 4:** 运行 `go test ./internal/credentials ./internal/app ./internal/session -count=1`，确认 PASS；读取旧版本的测试不受影响。
- [ ] **Step 5:** 提交：`git commit -m "feat(credentials): read and validate router document version 5"`。

### Task 5: 旧配置转换、转换说明与升级函数（暂不接入启动）

**Files:**
- Create: `internal/credentials/router_convert.go`、`internal/credentials/router_convert_test.go`、`internal/app/router_upgrade.go`、`internal/app/router_upgrade_test.go`

**Interfaces:**
- Consumes：Task 3、Task 4；现有的 `targetgroup.Compile`、`migrationBackup`、`WriteRouter`、`store.LoadEndpointSelection`。
- Produces（`credentials`）：
  - `const ConversionReportName = "router-v5-conversion.json"`
  - `type ConversionReport struct`：
    - `FromVersion int \`json:"from_version"\``
    - `ConvertedAt time.Time \`json:"converted_at"\``
    - `DroppedMembers map[string][]string \`json:"dropped_members"\``：组 ID → 被丢弃的提供商。
    - `UnusedFailover map[string][]string \`json:"unused_failover"\``：路由 ID → 没并入名单的候选。
    - `MergedSchedules map[string][]ScheduleOrigin \`json:"merged_schedules"\``
    - `Routes map[string]ConvertedRoute \`json:"routes"\``
  - `type ScheduleOrigin struct { Group string \`json:"group"\`; Rule string \`json:"rule"\` }`
  - `type ConvertedRoute struct { Route []routepolicy.Card \`json:"route"\`; Attempts int \`json:"attempts"\` }`
  - `func ConvertRouterToV5(doc RouterDocument, current map[string]string, now time.Time) (RouterDocument, ConversionReport, error)`：`current` 是路由 ID 到已验证有效的当前提供商的映射。
  - `func WriteConversionReport(dir string, r ConversionReport) error`：私有权限，原子写入。
  - `func ReadConversionReport(dir string) (ConversionReport, []byte, bool, error)`：第二个返回值是原始字节，GUI 用它算摘要；第三个返回值表示文件是否存在。
- Produces（`app`）：
  - `func upgradeRouterDocument(ctx context.Context, routerPath string, selection func(context.Context, string) (store.EndpointSelection, error), now time.Time, syncBackup func(string) error) (bool, error)`
  - 处理顺序：读入 → 已是第 5 版就返回 false → 计算 `current` → 写备份 → 转换 → 用 `ParseRouter` 校验序列化结果 → `WriteRouter` → `WriteConversionReport`。
  - `current` 的取法：数据库里有选择记录，且该提供商仍在 `doc.Providers` 中、支持 `link.Model`，才算有效；否则当作没有当前选择。
  - 备份路径：`fmt.Sprintf("%s.v%d-%s.bak", routerPath, doc.Version, hex.EncodeToString(sum[:])[:12])`，其中 `sum` 是原始文件内容的 sha256。
- **转换规则（§4.2）：**
  - 时段 ID 取 `<组ID>-<规则ID>`，超长时截断，并在合法字符集内加数字后缀保证唯一。
  - 合并相同的时段：把 `{timezone, when}` 用 `json.Marshal` 规范化后比较字节。
  - 时段重名时，从第二个起依次加 “ 2”“ 3”。
  - 名单：挂了目标组的路由放规则组；否则放 `current`，没有就留空。开了故障转移时在后面接候选（去重），`attempts = 2`；没开时 `attempts = 1`，候选记进 `UnusedFailover`。

- [ ] **Step 1: 写失败测试**（credentials）：
  - `TestConvertTargetGroupToSchedulesAndRules`
  - `TestConvertMergesIdenticalSchedules`
  - `TestConvertRouteListAndAttempts`：implementer 得到 `[group-1, commandcode, opencode-go, opendesign]` 和 2；关掉故障转移得到 `[current]` 和 1，并记录 `UnusedFailover`。
  - `TestConvertInvalidCurrentIsIgnored`（Review Focus 5）
  - `TestConvertKeepsUnreferencedGroup`
  - `TestConvertResultParsesAsV5`：v1、v2、v3、v4 各一份夹具。
  - 补充 `TestConvertPreservesProviderAuthV1ToV4`：v1–v4 各份合法夹具转换前后逐项显式比较 `providers[].auth`，断言原样保留；不新增认证类型或放宽校验。当前 `internal/credentials/router_convert_test.go:26–35` 只构造合成 auth，`:237–291` 的四版本测试只检查转换、编码和 `ParseRouter`，尚无 auth 相等断言；本项待补，不能视为已有覆盖。
  - **等价测试：**

```go
func TestConvertEquivalence(t *testing.T) {
    for _, at := range []string{"2026-11-05T08:59:59+08:00", "2026-11-05T09:00:00+08:00",
        "2026-11-05T11:59:59+08:00", "2026-11-05T12:00:00+08:00", "2026-11-07T10:00:00+08:00",
        "2026-03-08T01:59:59-05:00", "2026-03-08T03:00:00-04:00"} {
        instant := mustTime(t, at)
        // legacyCandidates：targetgroup.Compile(group).Decide(instant).Target（没挂组时用 current），
        //   接上已开启的 failover 候选，去重后取前 2 个；没开 failover 时只取 1 个。
        // convertedCandidates：ConvertRouterToV5 后，Expand(link.Route, instant).Providers() 取前 link.Attempts 个。
        for _, fx := range equivalenceFixtures() { // 一份 Asia/Shanghai 高峰组，一份 America/New_York 组
            old, next := legacyCandidates(t, fx, instant), convertedCandidates(t, fx, instant)
            if !slices.Equal(old, next) { t.Fatalf("%s %s: old=%v new=%v", fx.name, at, old, next) }
        }
    }
}
```

  测试（app）：
  - `TestUpgradeRouterWritesBackupThenV5`
  - `TestUpgradeRouterNoopOnV5`
  - `TestUpgradeRouterBackupNameHasDigest`：先后两份不同的 v4 内容产生两个备份，第二次不失败。
  - `TestUpgradeRouterWriteFailureKeepsOriginal`：注入 `WriteRouter` 失败后，原文件字节不变，备份存在。
- [ ] **Step 2:** 运行 `go test ./internal/credentials ./internal/app -run 'Convert|UpgradeRouter' -count=1`，确认 FAIL。
- [ ] **Step 3: 实现** `router_convert.go` 和 `router_upgrade.go`。本任务**不接入** `serve.go`。
- [ ] **Step 4:** 运行 `go test ./internal/credentials ./internal/app -count=1`，确认 PASS。
- [ ] **Step 5: P1 关口。** 运行 `go run ./scripts/verify fast` 和 `go run ./scripts/verify integration`，确认全绿，基线失败除外。
- [ ] **Step 6:** 提交：`git commit -m "feat(credentials): convert v1-v4 router documents to version 5"`。

---

## P2 Core 运行时

### Task 6: 数据库迁移 009、置顶存储与尝试上限

**Files:**
- Create: `internal/store/migrations/009_route_policy.sql`、`internal/store/route_pins.go`、`internal/store/route_pins_test.go`、`internal/store/route_policy_migration_test.go`
- Modify: `internal/store/migrations.go`（登记 009；结构校验识别新表和新约束）、`internal/store/attempts.go`

**Interfaces:**
- Produces：
  - `type RoutePin struct { EndpointID, ProviderID string; PinnedAtMS int64; ExpiresAtMS *int64 }`
  - `func (s *Store) PutRoutePin(ctx context.Context, p RoutePin) error`：按 `endpoint_id` 覆盖写入。
  - `func (s *Store) DeleteRoutePin(ctx context.Context, endpointID string) error`：行不存在也算成功。
  - `func (s *Store) LoadRoutePins(ctx context.Context) ([]RoutePin, error)`
  - `func (s *Store) DeleteExpiredRoutePins(ctx context.Context, nowMS int64) (int, error)`
  - `const MaxAttempts = 4`、`const MaxFailoverSkips = 16`：`attempts.go` 用它们替换写死的 2 和 4。跳过记录的字节上限从 2048 改为 4096，`LIMIT 3` 改为 `LIMIT 5`。
- **009 的内容（§6.1、§6.2），用 `-- stage:` 分段：**
  - `pins_table`：建 `route_pins`。约束复制 `endpoint_selection` 的写法，另加 `CHECK(expires_at_ms IS NULL OR expires_at_ms > pinned_at_ms)`。
  - `records_attempt_count`：换列四步，最后加回 `attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(typeof(attempt_count)='integer' AND attempt_count BETWEEN 0 AND 4)`。
  - `records_failover_skips`：换列四步。新约束为 `length(CAST(failover_skips AS BLOB))<=4096` 且 `json_array_length(failover_skips)<=16`，其余 JSON 检查照抄 005。
  - `attempts_rebuild`：建 `request_attempts_v9`，定义取当前的 `request_attempts`（含 006、008 加的列），只把 `attempt_no IN (1,2)` 改成 `attempt_no BETWEEN 1 AND 4`。然后复制、删除旧表、改名。
  - `attempts_indexes`：重建 005 的两个索引，名字不变。
  - **禁止**删除或改名 `request_records`。

- [ ] **Step 1: 写失败测试**：
  - `TestMigration009FreshAndUpgrade`：分别从空库和带数据的 008 库迁移；`request_decisions`、`request_attempts`、用量日历子表的行数不变；`sqlite_schema` 里三张子表的外键文本仍是 `REFERENCES request_records`；`PRAGMA foreign_key_check` 为空。
  - `TestMigration009StageFaultsRollBack`：对每个 stage 注入故障，库仍是 008，数据不变。用现有的 `applyMigrationWithHook`。
  - `TestMigration009NewerSchemaRejected`：沿用现有 `CodeSchemaTooNew` 的测试写法。
  - `TestRoutePinsLifecycle`
  - `TestAttemptsAcceptFourAndSixteenSkips`：第 3、4 次尝试写入成功；第 5 次被拒；17 次跳过被拒。
  - `TestRetentionCascadeStillWorks`：删除父记录后，子表的行跟着删除。
- [ ] **Step 2:** 运行 `go test ./internal/store -count=1`，确认 FAIL。
- [ ] **Step 3: 实现** SQL、`route_pins.go` 和 `attempts.go` 的常量替换，并在 `migrations.go` 登记 `mustMigration(9, "migrations/009_route_policy.sql")`。
- [ ] **Step 4:** 运行 `go test ./internal/store -count=1`，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(store): add route pins and allow four attempts (migration 009)"`。

### Task 7: 保存路径、配置接口和运行图切到第 5 版，并在启动时升级

**Files:**
- Create: `internal/configured/route_policy.go`、`internal/configured/route_policy_test.go`
- Modify:
  - `internal/credentials/router_candidate.go`
  - `internal/configured/routing_graph.go`、`internal/configured/revision.go`
  - `internal/session/configuration.go`
  - `internal/control/configuration.go`（DTO、409 判定）
  - `internal/app/configuration_control.go`、`internal/app/router_view.go`、`internal/app/serve.go`
  - `api/control.openapi.yaml`（只改配置相关的 schema）

**Interfaces:**
- Consumes：Task 4、Task 5。
- Produces：
  - `func BuildRouterCandidate(current RouterDocument, models []RouterModel, providers []RouterProvider, links []RouterLink, schedules *[]routepolicy.Schedule, groups *[]routepolicy.Group) (RouterDocument, error)`
    - 总是产出第 5 版。
    - 指针为 nil 表示沿用当前值。
    - `Route == nil` 且路由已存在时，沿用原名单；新建路由的 `Route` 不能为 nil。
    - `Attempts == 0` 时沿用原值，新建路由取 2。
    - 清空旧字段，用 `ModeSave` 校验。
  - `configured.EndpointSpec` 新增 `Route []routepolicy.Card` 和 `Attempts int`。`GraphInput` 新增 `Policy routepolicy.Policy`。
  - `func (g *Graph) RoutePolicy() *routepolicy.Compiled`
  - `func (g *Graph) Plan(endpointID string, at time.Time) (routepolicy.Plan, error)`
  - `func (g *Graph) NextPlanChange(endpointID string, after time.Time) (*routepolicy.PlanChange, error)`
  - 图用 `ModeLoad` 编译。修订摘要（`revision.go`）要覆盖 `Route`、`Attempts` 和整个 `Policy`。
  - `session.ConfigUpdate`：`TargetGroups` 换成 `Schedules *[]routepolicy.Schedule` 和 `Groups *[]routepolicy.Group`，删除 `Selections`。
  - `control.ConfigUpdate` 和 `ConfigDocument` 改用新字段：`schedules`、`groups`、`links[].route`、`links[].attempts`，以及只出现在 GET 里的 `conversion`（类型是 `*credentials.ConversionReport`，带 `omitempty`）。
  - PUT 原始 JSON 里出现以下任何一个键，返回 409 `config_upgrade_required`：`target_groups`、`selections`、`links[].failover`、`links[].target_group`、`links[].providers`。
  - `serve.go`：把 `routerView(cfg, r.stateDir, templates)` 挪到 `st.RecoverInterrupted(ctx)` 之后，并在它前面调用 `upgradeRouterDocument(ctx, routerPath, st.LoadEndpointSelection, r.now(), nil)`。升级失败时，以 `ExitUnavailable` 和 `"router configuration could not be upgraded"` 退出。
- `EndpointSpec.Failover`、`EndpointSpec.TargetGroup` 和 `GraphInput.TargetGroups` 本任务**暂时保留**：第 5 版文档不会填它们，旧的选择和故障转移代码因此不再触发。Task 8 和 Task 9 删除它们。

- [ ] **Step 1: 写失败测试**：
  - `TestBuildRouterCandidateV5KeepsRouteAndAttempts`
  - `TestBuildRouterCandidateNewRouteDefaultsToTwoAttempts`
  - `TestBuildRouterCandidateRejectsRemovingReferenced`：提供商、组、时段各一例，断言错误路径。
  - `TestGraphPlanImplementer`
  - `TestRevisionCoversRoutePolicy`
  - `TestConfigPutLegacyKeysReturnUpgradeRequired`：五个旧键各一例。
  - `TestConfigGetIncludesConversionWhenReportExists`
  - `TestServeUpgradesV4BeforeViewCompile`：state 里放 v4 文档和一条选择记录；启动后磁盘上是第 5 版，并且存在备份和转换说明。
- [ ] **Step 2:** 运行 `go test ./internal/credentials ./internal/configured ./internal/control ./internal/app -count=1`，确认 FAIL。
- [ ] **Step 3: 实现。** 编译不过的地方，在本任务里改到能编译为止。按目标组或故障转移语义写的测试，标 `t.Skip("rewritten in Task 9: routing policy v5")`，并在 Task 9 改写或删除。
- [ ] **Step 4:** 运行 `go build ./... && go vet ./...`，以及 Step 2 那条命令，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat: save and serve router documents as version 5"`。

### Task 8: 所有路由的首选协调器与置顶

**Files:**
- Create: `internal/session/primary.go`、`internal/session/primary_worker.go`、`internal/session/pins.go`，以及对应的 `_test.go`
- Delete: `internal/session/target_group_selection.go`、`target_group_worker.go`、`target_groups.go` 及其测试；有价值的用例搬进新测试。
- Modify: `internal/session/router.go`（删除 `Switch`，`SwitchResult` 去掉 `TargetGroupExited` 并新增 `Pin *Pin`）、`internal/session/configuration.go`（发布后唤醒协调器并清理置顶）、`internal/app/{dispatch,serve,use}.go`（改名后的调用）、`internal/app/routing_snapshot.go`（删掉 `TargetGroup` 投影）、`internal/configured/routing_graph.go`（删除 `EndpointSpec.TargetGroup` 和 `GraphInput.TargetGroups`，以及 `configured/target_groups.go`）。

**Interfaces:**
- Consumes：Task 6 的置顶存储，Task 7 的 `Graph.Plan` 和 `Graph.NextPlanChange`。
- Produces：
  - `type Pin struct { Provider string; PinnedAt time.Time; ExpiresAt *time.Time }`
  - `type UnavailableProvider struct { Provider, Reason string }`，Reason 取现有凭据检查的固定类别。
  - `type RoutingObservation struct`：
    - `Plan routepolicy.Plan`
    - `Attempts int`
    - `Pin *Pin`
    - `Primary string`
    - `PrimaryBy string`：`pin` 或 `plan`。
    - `Unavailable []UnavailableProvider`
    - `NextChange *routepolicy.PlanChange`
    - `EvaluatedAt time.Time`
    - `CommitError string`
  - `func (r *Router) EnsurePrimary(ctx context.Context, endpointID string) error`
  - `func (r *Router) RoutingObservationLocked(endpointID string) (RoutingObservation, bool)`
  - `func (r *Router) WakePrimaries()`、`func (r *Router) RunPrimaries(ctx context.Context)`：替代 `WakeTargetGroups` 和 `RunTargetGroups`。`app/dispatch.go` 里对应的 `Dispatcher` 方法同步改名。
  - `func (r *Router) Pin(ctx context.Context, endpointID, providerID, revision string) (SwitchResult, error)`：`revision` 非空且与当前视图版本不同时，返回 `CodeConfigConflict`（Task 11 接到 409 上）。
  - `func (r *Router) Unpin(ctx context.Context, endpointID string) (SwitchResult, error)`
  - `func (r *Router) RestorePins(ctx context.Context, now time.Time) error`：`serve.go` 在启动 `RunPrimaries` 之前调用。先 `DeleteExpiredRoutePins`，再按当前配置校验其余的置顶，不合格的删除。
- **规则（§5.1、§5.2）：**
  - 首选取法：
    - 有置顶、且置顶的提供商通过本地检查时，首选就是它。
    - 否则取计划顺序里第一个通过本地检查的提供商。
    - 都不通过时，保留最后确认的选择，并设置 `CommitError = "no_available_provider"`。
  - 本地检查复用现有的 `switchResolved` 里的预检路径：凭据检查在锁外做，提交前进锁再验一次。
  - 只有实际提供商变化时才写 `endpoint_selection` 并增加 generation。
  - 置顶的到期时间：置顶时取 `NextPlanChange(route, now)`，结果为 `Known` 时用 `At`。每次配置发布后重算，并写回 `route_pins`。
  - 配置发布时，置顶的提供商被删除或不支持当前模型，在同一次发布里删除这个置顶。
  - 触发重新计算的时机：启动、配置发布、置顶或取消置顶、所有路由中最近的 `NextChange.At` 和置顶到期时间，以及每 30 秒一次的墙钟复查。
  - 失败后按（路由、配置版本、期望提供商）退避至少 5 秒。旧的定时器或旧的预检结果不能覆盖较新的结果，沿用现有 selection cell 的身份检查。

- [ ] **Step 1: 写失败测试**：
  - `TestPrimaryFollowsPlanForEveryRoute`：没有组的路由也由协调器设置首选。
  - `TestPrimaryFallsBackWhenCredentialUnavailable`：用假凭据解析器让第一项失败，首选换成第二项，`Unavailable` 里有第一项。
  - `TestPinPersistsAcrossRestart`
  - `TestPinExpiresOnlyWhenOrderChanges`：只跨过边界、顺序没变时，置顶保留；顺序变了才取消。
  - `TestPinWithoutSchedulesNeverExpires`
  - `TestPinOutsideListGoesFirst`
  - `TestPinClearedWhenProviderRemovedOrModelUnsupported`（Review Focus 4）：在途请求的冻结路由不变。
  - `TestPinKeptWhenCredentialUnavailable`
  - `TestPinExpiryAfterClockJump`（Review Focus 2）：假时钟直接跳过到期时间，下一次 30 秒复查就取消置顶。
  - `TestPrimaryBackoffAndStalePreflight`：沿用目标组那套并发测试的写法。
  - `TestUnpinIdempotent`
- [ ] **Step 2:** 运行 `go test ./internal/session -count=1`，确认 FAIL。
- [ ] **Step 3: 实现。** 协调器的骨架从 `target_group_selection.go` 和 `target_group_worker.go` 搬过来再泛化，不要重新写锁的顺序。改完后删除旧文件。
- [ ] **Step 4:** 运行 `go build ./... && go vet ./... && go test ./internal/session ./internal/app ./internal/configured -count=1`，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(session): coordinate primaries for all routes and add pins"`。

### Task 9: 冻结候选与最多 N 次尝试

**Files:**
- Modify:
  - `internal/session/failover.go`、`internal/session/router.go`（`Begin`）、`internal/session/decision_trace.go`
  - `internal/app/dispatch.go`、`internal/app/failover_dispatch.go`
  - `internal/configured/routing_graph.go`（删除 `EndpointSpec.Failover` 和 `configured/failover.go`）
  - `internal/credentials/router_failover.go`（只保留读取旧版本要用的部分）
  - `AGENTS.md`
  - `tests/integration` 里用到目标组和故障转移的用例
- 删除所有 `t.Skip("rewritten in Task 9 ...")`：逐个改写成第 5 版语义；被替代的旧用例可以删除，但必须保留两边仍有效的断言，不能丢掉失败策略新增的覆盖。
- **变基后的夹具改写清单：**
  - `internal/app/failover_review_regression_test.go` 的 `TestFailoverRequiresCompleteBoundedErrorResponse` 保留全部读取边界，尤其 `limit_minus_one_eof`（65,535 字节、完整 EOF → 2 次派发）；不完整错误体仍断言健康为 `unknown` 且 `RetryAt == nil`。
  - 冷却夹具沿用 `internal/app/failure_policy_test.go` 的 `testRateLimitResult`，不要退回只设置 `health.Result.Status` 的旧写法。
  - `internal/session/failover_test.go` 的 `TestFailurePolicyContinuationTTLBoundary` 测试体已保留，变基时新增了 Task 9 skip；重写夹具后去掉 skip，保留恰好 300 秒续接 b、超过 1ms 为 `cache_expired` 并走 a、零 TTL 走 a，以及模型变化后冻结旧模型的候选为 `[a]`。
  - 旧 `TestFailoverHTTPWhitelistAndSecondFailureNoThird` 已由失败策略删除，由 `TestFailurePolicyHTTPMatrix` 取代；不恢复旧白名单 oracle。
  - `internal/app/failure_policy_test.go` 的 `TestFailurePolicyHTTPMatrix`、`TestFailurePolicyRetryAfterFollowsFinalTerminal` 在变基后运行失败：共用 `failoverDispatcher` 仍写旧 `Failover`，而 `BuildRouterCandidate` 已清除该字段。Task 9 改成第 5 版 route/attempts 夹具，保留矩阵和最终终态 Retry-After 断言；不是上游基线失败，也不靠新增 skip 遮蔽。
  - 夹具改写也保留 `TestHealthConfigSyncBeforeOrderCapture` 原有的配置同步先于观察序号捕获断言，不把它列作上述失败。
  - 失败策略原默认路径的 `attempt_count=0`、无尝试记录断言改为第 5 版 N = 1 的 `attempt_count=1`、一条尝试记录；只发一次、不换提供商、用安全模板的断言不变。

**Interfaces:**
- Consumes：Task 8 的 `RoutingObservation`、`Graph.Plan`。
- Produces：
  - `func freezeAttempts(request gateway.ValidatedRequest, initial configured.Route, plan []string, attempts int, graph *configured.Graph) *failoverRequest`：替代 `freezeFailover`。
    - 候选为 `[initial.ProviderID] + plan`，去重；取代旧显式候选最多 3 个／并入后最多 4 个的上限，仍不得超出冻结集合。
    - 用 `graph.RouteModel(initial.EndpointID, id, initial.ModelID)` 过滤掉不支持冻结模型的提供商。
    - `failoverRequest` 新增 `limit int`，等于 `attempts`。
  - `BeginAttempt` 的条件从 `p.next >= 2` 改为 `p.next >= p.limit`。
  - 调度循环的真实派发上限同样取冻结的 `p.limit`；换不换下一个消费失败策略的 `Failure.CanFallback` 分类结果和全部安全门槛，不用状态码白名单。
  - `RecordCoolingSkip` 达到 `store.MaxFailoverSkips` 后返回 `ErrSkipLimit`（新的导出错误）。调度方按 §5.3 的 N = 1／N ≥ 2 分支处理零派发且全部被跳过的情况；已有真实 HTTP 失败时，skip 不覆盖最后真实终态。
  - N = 1 全部被跳过时（包括 16 次上限），向起点发一次：绕过健康闸门，不取恢复占位，结果只做被动记账；不写那些跳过记录，只写一条普通尝试。可先在内存里收集跳过记录，确定实际目标后再写入。
  - 保留失败策略的恢复占位生命周期、按 ticket 的顺序栅栏、配置／凭据观察顺序、64 KiB 错误体及真实 EOF 边界，不另写一套；N = 1 的单次例外不绕过其他安全和持久化屏障。
  - 所有被接受的请求都走尝试路径：`FailoverEnabled()` 对每个请求都为真。删除 `dispatch.go` 里 `dispatchRequestSelection` 那条分支，以及因此不再被调用的代码；先用 `grep -rn dispatchRequestSelection internal` 确认没有其他调用方。
  - `captureDecision` 的映射（§5.5）：
    - 首选来自置顶，或来自名单、故障转移组里的普通一项：`source = "manual"`。
    - 来自规则组的分支：`source = "target_group"`，写 `group_id` 和 `rule_id`（`DecidingRule()`），`trace_json` 是 `ScheduleTrace` 按现有 trace_version 1 的格式序列化的结果。
- **AGENTS.md：** 把从 “Preserve the admitted request's frozen route” 到 “separate from routing.” 那一条整条替换为规格 §9 给出的英文文本，一字不改。

- [ ] **Step 1: 写失败测试**：
  - `TestAttemptsLimitOneToFour`：N 分别取 1 到 4，所有候选都返回 503，实际发出的次数都等于 N。
  - `TestCoolingSkippedWithoutCountingEvenWhenNIsOne`
  - `TestSkipLimitReturnsAllCooling503`：限定 N ≥ 2，17 个冷却中的候选，到 16 次跳过上限后不再检查剩余候选，零派发，返回 503 `failover_all_cooling`；Retry-After 只按已记录的 16 次跳过、按失败策略 §10.1 计算，纯冷却取最早有效恢复时间、向上取整并钳到 1–300 秒。
  - 改写 `TestSkipLimitDeadlineUsesRemainingCandidate`：已记录的 16 次跳过均为 300 秒冷却、剩余候选为 7 秒冷却时，Retry-After 为 300 秒；到上限后不再读取剩余候选的凭据或检查其健康状态，剩余候选的截止时间不参与计算。
  - `TestSkipLimitRecordedBusySuggestsOneSecond`：已记录的 16 次跳过中有一个恢复占位忙，Retry-After 为 1 秒。
  - 将 `TestRound2SkipCapProbePreservesCancellationPriority` 改写为 `TestSkipLimitPreservesCancellationPriority`：在第 16 次跳过读取凭据时取消请求，返回 `CodeCancelled`；因取消导致的写入失败不报 `store_unavailable`，也不把遥测标为降级。
  - `TestNIsOneAllCoolingSendsStartPointOnce`：N = 1，覆盖全部冷却、全部被跳过含恢复占位忙及 16 次上限；达到上限后不再检查剩余候选，真实发出 1 次给起点，不过健康闸门、不取恢复占位、只做被动记账，没有跳过记录，`attempt_count=1` 且只有一条普通尝试；客户端拿到上游真实状态和固定安全模板，HTTP 映射不变。
  - `TestAttemptsFollowFailureMatrix`：N = 3，a 返回 402、b 返回 500、c 成功，共发出 3 次；再测 a 返回 402、b 返回普通 400，只发出 2 次，在 b 停下并返回 b 的错误。
  - `TestRecoveryBusyIsSkippedWithoutCounting`：两个并发请求，第二个跳过恢复占位被第一个持有的提供商，记 `cooling_skip`，不计次数，不抢占或释放第一个的占位。
  - `TestContinuationStartsAtBoundProvider`
  - `TestCandidatesFrozenAcrossPinAndScheduleChange`
  - `TestFinalizeFailoverRebindsSession`：沿用现有用例，换成第 5 版配置。
  - `TestNoSwitchOnCancelTransportOrCommitted`：保留取消、传输／读取错误、本地安全出口、任意 commit 和 HTTP 200 envelope／stream 失败均不再派发的断言。
  - `TestRecoveryNeverReplays`
  - `TestDecisionSourceMapping`：置顶、普通名单项、规则分支、“否则”四种情况。
  - 集成测试：`tests/integration` 新增 `TestRoutingPolicyV5EndToEnd`。从 v4 夹具启动，确认转换完成；先在高峰时段请求，再把假时钟拨到高峰外请求，再置顶、取消置顶，最后把尝试次数改成 3，确认冷却跳过的表现。
- [ ] **Step 2:** 运行 `go test ./internal/session ./internal/app -count=1`，确认 FAIL。
- [ ] **Step 3: 实现**，并按上面的要求修改 AGENTS.md。
- [ ] **Step 4: P2 关口。** 运行 `go run ./scripts/verify fast`、`integration`、`race`，确认全绿，基线失败除外。
- [ ] **Step 5:** 提交：`git commit -m "feat: dispatch up to N attempts from the frozen route plan"`。

---

## P3 控制接口

### Task 10: 预览接口、快照里的路由对象、capabilities 与历史上限

**Files:**
- Create: `internal/control/routing_preview.go`、`internal/control/routing.go`、`internal/app/routing_preview_control.go`，以及对应测试
- Delete: `internal/control/target_group_preview.go`、`internal/app/target_group_control.go` 及其测试
- Modify: `internal/control/{snapshot,failover,history,configuration}.go`、`internal/app/routing_snapshot.go`、`api/control.openapi.yaml`

**Interfaces:**
- Produces（control）：
  - 请求：`type RoutingPreviewRequest struct`
    - `At string \`json:"at"\``
    - `Draft RoutingDraft \`json:"draft"\``
    - `Subject PreviewSubject \`json:"subject"\``
  - `type RoutingDraft struct`：
    - `Schedules *[]routepolicy.Schedule \`json:"schedules,omitempty"\``
    - `Groups *[]routepolicy.Group \`json:"groups,omitempty"\``
    - `Links []credentials.RouterLink \`json:"links,omitempty"\``
  - `type PreviewSubject struct`，三个字段恰好出现一个：
    - `Route *string \`json:"route,omitempty"\``
    - `Pin *string \`json:"pin,omitempty"\``：只能和 `route` 一起出现。
    - `Group *string \`json:"group,omitempty"\``
    - `Schedule *string \`json:"schedule,omitempty"\``
  - 响应：`type RoutingPreviewResult struct`，与 subject 对应：
    - `Route *RoutePreview \`json:"route,omitempty"\``
    - `Group *GroupPreview \`json:"group,omitempty"\``
    - `Schedule *SchedulePreview \`json:"schedule,omitempty"\``
  - `RoutePreview` 的字段：
    - `order`：`[]routepolicy.PlanItem`
    - `cut`：int
    - `incompatible`：`[]string`，名单任一分支能到达、但不支持路由当前模型的提供商（用 `Reachable` 算）。GUI 据此标红并禁用“生效”。
    - `reasons`：`[]PreviewReason{code, path}`。code 取 `schedule_unavailable`、`else_branch`。
    - `next_change`：`*NextChangeWire`。顺序固定时为 `null`。
    - `next_order`
    - `pin_expires_at`：`*string`
    - `cooling_now`：`[]CoolingWire{provider, retry_at}`
  - `type NextChangeWire struct { State string \`json:"state"\`; At *string \`json:"at,omitempty"\`; CheckedUntil *string \`json:"checked_until,omitempty"\`; Reason string \`json:"reason,omitempty"\` }`
  - 快照的 `SelectionSummary` 新增 `Routing *SelectionRouting \`json:"routing,omitempty"\``，删除 `TargetGroup`。`SelectionRouting` 的字段：
    - `plan`
    - `attempts`
    - `pin`：`{provider, pinned_at, expires_at}` 或 `null`
    - `primary`：`{provider, by}`
    - `unavailable`
    - `next_change`：顺序固定时为 `null`
    - `schedule_errors`
  - `ConfigurationAPI.PreviewTargetGroup` 换成 `PreviewRouting func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error)`。路由为 `POST /api/v3/routing/preview`，`/api/v3/target-groups/preview` 删除。
  - capabilities 的值改为 `FailoverCapabilities{Version: 3, MaxAttempts: 4, DefaultAttempts: 2, RetryableStatuses: <失败策略 v2 的 108 个状态码>}`：400、401、402、403、404、408、422、429，以及 500–599，升序且唯一。
  - capabilities 响应恰好四个 JSON 字段 `version`、`max_attempts`、`default_attempts`、`retryable_statuses`，仍不超过 4 KiB。
  - OpenAPI 的 `FailoverCapabilities.version` 加上 3；v3 的 `max_attempts` 固定为 4，`default_attempts` 只在 v3 出现且必填，固定为 2；v1/v2 的原契约不变。
  - 历史详情：最多 4 次尝试、16 次跳过，响应仍不超过 64 KiB。
- `app.routingPreviewForControl(runtime *session.Runtime)` 的实现方式：
  - 用当前视图里的已保存配置补齐草稿。
  - 用 `routepolicy.Compile(..., ModeSave)` 编译。结构错误（引用、环、上限、重复卡片）返回现有的 422 配置校验错误。模型不兼容不报错，只写进 `incompatible`。
  - 按 subject 计算结果。
  - `cooling_now` 读内存里的健康状态。
  - 不读凭据，不写任何状态，不访问上游。

- [ ] **Step 1: 写失败测试**：
  - `TestRoutingPreviewRoute`：implementer 在 10:00 和 20:00 的 `order`，以及 09:00 时的 `next_change.at`。
  - `TestRoutingPreviewRouteWithPinShowsExpiry`
  - `TestRoutingPreviewGroupAndSchedule`
  - `TestRoutingPreviewFixedRouteHasNullNextChange`
  - `TestRoutingPreviewNoSideEffects`：注入会 panic 的凭据解析器和写入器，确认都没被调用。
  - `TestRoutingPreviewBounds`：257 KiB 的请求被拒。
  - `TestSnapshotRoutingObject`、`TestSnapshotOmitsTargetGroup`
  - `TestCapabilitiesV3`（替换计划中的 `TestCapabilitiesV2`）：精确四字段、version 3、max_attempts 4、default_attempts 2、与失败策略 v2 相同的 108 状态集合、响应 ≤ 4 KiB；OpenAPI 对照覆盖 v3 的 default_attempts 必填且只在 v3 出现。
  - `TestHistoryDetailFourAttemptsSixteenSkips`
  - OpenAPI 与 DTO 的对照：`go test ./internal/control -count=1`。
- [ ] **Step 2:** 运行 `go test ./internal/control ./internal/app -count=1`，确认 FAIL。
- [ ] **Step 3: 实现**，并同步更新 `api/control.openapi.yaml`。
- [ ] **Step 4:** 运行同一条命令，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(control): routing preview, snapshot routing and capabilities v3"`。

### Task 11: 置顶的 POST 和 DELETE，以及最近使用接口

**Files:**
- Create: `internal/control/provider_recency.go`、`internal/store/provider_recency.go`，以及对应测试
- Modify: `internal/control/selection.go`、`internal/app/use.go`（`router use` 改调 `Pin`）、selection handler 的装配处、`api/control.openapi.yaml`

**Interfaces:**
- Produces（control）：
  - `SelectionResult` 删除 `TargetGroupExited`，新增 `Pin *SelectionPin \`json:"pin"\``。置顶时有值，取消后为 `null`。
  - `type SelectionPin struct { Provider string \`json:"provider"\`; PinnedAt string \`json:"pinned_at"\`; ExpiresAt *string \`json:"expires_at"\` }`
  - `type SelectionPinner interface { Pin(ctx context.Context, endpoint, provider, revision string) (SelectionResult, error); Unpin(ctx context.Context, endpoint string) (SelectionResult, error) }`：替代 `SelectionSwitch`。`session.Router.Pin` 同样增加 `revision string` 参数，在提交锁内与视图版本比较。
  - `/api/v3/endpoints/{id}/selection`：
    - POST 调 `Pin`。请求体从“只能有 `provider`”放宽为 `{provider, config_revision?}`。`config_revision` 和当前配置版本不一致时，返回 409 `config_revision_conflict`（复用 `session.CodeConfigConflict`），并且不写置顶。`SelectionPinner.Pin` 因此多一个参数 `revision string`，空字符串表示不检查。
    - 选择接口的允许状态码新增 409。
    - DELETE 调 `Unpin`，要求请求体为空。
  - `type ProviderRecency struct { OldestRecordAt *string \`json:"oldest_record_at"\`; Items []ProviderRecencyItem \`json:"items"\`; Truncated bool \`json:"truncated"\` }`
  - `type ProviderRecencyItem struct { Model string \`json:"model"\`; Provider string \`json:"provider"\`; LastUsedAt string \`json:"last_used_at"\` }`
  - `GET /api/v3/usage/provider-recency`：要求请求体和查询参数都为空，最多 4096 项，响应最大 256 KiB。
- Produces（store）：
  - `type ProviderRecencyRow struct { Model, Provider string; LastUsedMS int64 }`
  - `func (s *Store) ProviderRecency(ctx context.Context, limit int) (rows []ProviderRecencyRow, oldestMS *int64, truncated bool, err error)`
  - 口径（§7.5）：取 `status = 'completed'` 的尝试记录的 `MAX(started_at_ms)`，并上没有尝试记录、已完成的旧行，按 `(model_id, provider_id)` 分组。
  - app 层按当前配置过滤：模型或提供商已不存在的组合不返回。

- [ ] **Step 1: 写失败测试**：
  - `TestSelectionPostPinsAndReturnsExpiry`
  - `TestSelectionDeleteUnpinsIdempotent`
  - `TestSelectionPinRejectsStaleRevision`（Review Focus 1）：PUT 之后用旧的 revision 置顶，返回现有的冲突错误码，`route_pins` 里没有新行。
  - `TestSelectionPinOutsideListRequiresModel`
  - `TestProviderRecencyCountsCompletedAttemptsAndLegacyRows`
  - `TestProviderRecencyFiltersRemovedAndTruncates`
  - `TestProviderRecencyEmptyHasNullOldest`
- [ ] **Step 2:** 运行 `go test ./internal/control ./internal/store ./internal/app -count=1`，确认 FAIL。
- [ ] **Step 3: 实现。**
- [ ] **Step 4:** 运行同一条命令，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(control): pin and unpin selections, add provider recency"`。

### Task 12: Rust 传输层、菜单栏与接口说明

**Files:**
- Modify: `apps/gui/src-tauri/src/control.rs`、`apps/gui/src-tauri/src/control/tests.rs`、`apps/gui/src-tauri/src/tray.rs`、`api/README.md`

**Interfaces:**
- `control.rs` 的 `Route` 枚举：
  - 删除 `TargetGroupPreview`。
  - 新增 `RoutingPreview { body }`：`POST /api/v3/routing/preview`，请求 ≤ 256 KiB，响应 ≤ 64 KiB。
  - 新增 `Unpin { endpoint }`：`DELETE /api/v3/endpoints/{endpoint}/selection`，空请求体，响应 ≤ 64 KiB。
  - 新增 `ProviderRecency {}`：`GET /api/v3/usage/provider-recency`，响应 ≤ 256 KiB。
- `tray.rs`：
  - `Action` 新增 `Unpin { endpoint: String }`。`Select` 的语义改为置顶，名字不变。
  - 子菜单先按快照 `routing.plan` 的顺序列出提供商，再列出其他支持当前模型的提供商；首选打勾，置顶的加标记。
  - 有置顶时，追加“恢复名单顺序”。
- `api/README.md`：把 “Target groups (v3 additive)” 和 “Controlled failover (v3 additive)” 两节合并改写为 “Routing policy (v3 additive)”。内容包括：
  - 配置的新形状，以及会返回 409 的五个旧键。
  - preview、置顶、provider-recency 三个接口及其上限。
  - capabilities 第 3 版，四字段及 108 状态集合以 §7.6 为准。
  - 迁移 009 和回滚需要停机状态下的整体备份。

- [ ] **Step 1: 写失败测试**：
  - `tests.rs`：`routing_preview_bounds`、`unpin_uses_delete_with_empty_body`、`provider_recency_get_only`、`target_group_preview_removed`。
  - `tray.rs`：`plan_order_then_others`、`pinned_route_offers_restore`、`restore_action_unpins`。
- [ ] **Step 2:** 在 `apps/gui/src-tauri` 运行 `cargo test`，确认 FAIL。
- [ ] **Step 3: 实现**，并更新 README。
- [ ] **Step 4: P3 关口。** 依次确认：
  - `cargo test` PASS。
  - `go test ./internal/control -count=1` PASS（OpenAPI 对照）。
  - `go run ./scripts/verify fast` 和 `integration` 全绿。
- [ ] **Step 5:** 提交：`git commit -m "feat(gui-native): routing preview, unpin and recency transport; tray pins"`。

---

## P4 GUI

GUI 的通用要求：

- 不引入拖动库。
- 支持浅色和深色主题、窄窗口，以及 `prefers-reduced-motion`：开启时去掉平移和宽度过渡，改为直接切换。
- 所有界面文字使用规格 §8 给出的原文。

### Task 13: GUI 数据层

**Files:**
- Create: `apps/gui/src/control/routing-client.ts`、`apps/gui/src/control/routing-decode.ts`、`apps/gui/src/control/condition.ts`、`apps/gui/src/control/routing-client.test.ts`
- Modify: `apps/gui/src/control/config-client.ts`、`apps/gui/src/control/api/schema.d.ts`、`apps/gui/src/control/api/decode.ts`、`apps/gui/src/composables/useRouteDraft.ts`
- Delete: `apps/gui/src/control/failover-client.ts`、`apps/gui/src/control/target-group-client.ts`。调用方改用新的客户端。

**Interfaces:**
- `condition.ts`：`Condition` 类型从 `target-group-client.ts` 原样搬过来。
- `config-client.ts`：
  - `export type Card = { provider: string } | { group: string }`
  - `export interface Schedule { id: string; name: string; timezone: string; when: Condition }`
  - `export type PolicyGroup = { id: string; name: string; kind: "failover"; members: Card[] } | { id: string; name: string; kind: "rules"; rules: { id: string; if: string; then: Card }[]; else: Card }`
  - `ConfigLink`：删除 `failover`、`target_group`、`providers`，新增 `route: Card[]` 和 `attempts: number`。
  - `ConfigDocument`：删除 `target_groups`，新增 `schedules`、`groups` 和 `conversion?: ConversionReport`。
  - `ConfigPut`：删除 `selections`。
  - `decodeConfig` 遇到任何旧键都抛出 `ConfigUpgradeRequiredError`。
- `routing-client.ts`：
  - `previewRouting(options, req: RoutingPreviewRequest): Promise<RoutingPreviewResult>`
  - `pinProvider(options, endpoint: string, provider: string, configRevision: string): Promise<PinReceipt>`
  - `unpinProvider(options, endpoint: string): Promise<PinReceipt>`
  - `getProviderRecency(options): Promise<ProviderRecency>`
  - 每个接口都配一个严格的解码器，未知字段和越界值一律拒绝，写法沿用 `usage-decode.ts`。
- `routing-decode.ts`：capabilities 只接受 §7.6 的精确 v3 四字段（`max_attempts: 4`、`default_attempts: 2`，状态集合为升序唯一的 400、401、402、403、404、408、422、429 及 500–599，共 108 项）；其他版本、未知／缺失字段、错误值或集合不一致时一律拒绝。
- `schema.d.ts`：
  - 快照类型新增 `routing`，删除 `target_group`。
  - capabilities 改为 `version: 3`、`max_attempts: 4`，并新增必填的 `default_attempts: 2`。
- `useRouteDraft.ts`：
  - `RouteDraft` 新增 `route: Card[]`、`attempts: number`、`pin: string | null | undefined`（`undefined` 表示不改）、`thinkingScope: "local" | "global"`。
  - 本机暂存的草稿只要含有旧形状的键，就整份丢弃，并在 `notice` 里提示一次（Review Focus 3）。

- [ ] **Step 1: 写失败测试**：
  - `config-client.test.ts`：v5 文档的往返；旧键触发升级错误；`buildConfigPut` 不包含 `selections`。
  - `routing-client.test.ts`：四个接口的解码，以及越界值被拒；capabilities 精确 v3 通过，v1/v2、未知版本、非四字段、错误 max/default 值及非精确 108 状态集合均被拒。
  - `useRouteDraft.test.ts`：`discards legacy stashed draft once`。
- [ ] **Step 2:** 运行 `bun run check`，确认 FAIL。
- [ ] **Step 3: 实现。**
- [ ] **Step 4:** 运行 `bun run check`，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(gui): v5 config types and routing client"`。

### Task 14: 浮窗外壳

**Files:**
- Create: `apps/gui/src/components/routing/RouteDialog.vue`、`apps/gui/src/routing/flip.ts`、`apps/gui/src/routing/apply.ts`，以及测试 `RouteDialog.test.ts`、`apply.test.ts`
- Modify: `apps/gui/src/components/RouteRow.vue`、`apps/gui/src/components/RoutePill.vue`、`apps/gui/src/pages/Routes.vue`
- Delete: `apps/gui/src/components/FailoverEditor.vue`，以及路由页里“受控故障转移”一节和它的弹窗

**Interfaces:**
- `RouteDialog.vue`：
  - props：`{ routeId: string; area: "model" | "target"; origin: DOMRect }`
  - emits：`close(kind: "apply" | "discard" | "stash")`
  - 两个区域的插槽由 Task 15、Task 16 填入。本任务先放占位组件，测试只断言外壳的行为。
- `flip.ts`：`export function flip(el: HTMLElement, from: DOMRect, reduced: boolean): Animation | null`。
  - 用 Web Animations API 实现。
  - 缩放修正：`k = rect.width / el.offsetWidth`。
  - `reduced` 为真时返回 `null`。
- `apply.ts`：`export async function applyRouteDraft(deps, draft): Promise<{ config: "applied" | "unchanged"; pin: "applied" | "unchanged" | { failed: string } }>`。
  - 先 PUT。PUT 成功后，如果 `draft.pin !== undefined`，用 PUT 回执里的 revision 调置顶或取消置顶。
- **布局（§8.2）：**
  - 点亮的区域 `flex: 1 1 0`，收起的区域 `flex: 0 0 76px`，过渡 `.36s`。
  - 内容区用 `container-type: inline-size`，宽度 `calc(100cqw - 90px)`，裁切溢出。
  - 底栏显示变化摘要，按钮为“丢弃”“暂存”“生效”；没有变化时只有“关闭”。
  - Esc 或点遮罩等于“暂存”。
  - 有不兼容的模型时，“生效”禁用，并显示阻止原因。
- 浮窗打开时隐藏行里那一段，关闭时把 FLIP 动画反向播放。
- 行内的目标胶囊（§8.1）：显示快照 `routing.primary`、名单项数，以及三种徽标——“置顶”（`routing.pin` 非空）、“冷却”（首选在冷却中）、“首选不可用”（`routing.unavailable` 非空）。胶囊上的展开按钮删除。
- 是否“不兼容”以 Task 16 的预览结果 `incompatible` 为准，非空即禁用“生效”。

- [ ] **Step 1: 写失败测试**：
  - `RoutePill.test.ts`：三种徽标分别出现；没有展开按钮。
  - `opens on model or target pill with that area lit`
  - `strip click swaps area`
  - `escape and backdrop stash`
  - `footer shows 关闭 when unchanged`
  - `apply disabled with block reason when incompatible`
  - `reduced motion skips animations`
  - `apply.test.ts`：先 PUT 再置顶；置顶失败时返回 `{ failed }`，界面文字为“配置已生效，置顶没有生效”。
- [ ] **Step 2:** 运行 `bun run check`，确认 FAIL。
- [ ] **Step 3: 实现。**
- [ ] **Step 4:** 运行 `bun run check`，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(gui): route dialog shell with FLIP header and two-area layout"`。

### Task 15: 模型区

**Files:**
- Create: `apps/gui/src/components/routing/ModelArea.vue`、`apps/gui/src/components/routing/ThinkingSlider.vue`、`apps/gui/src/routing/vendors.ts`、`apps/gui/src/routing/thinking.ts`，以及各自的测试
- Modify: `apps/gui/src/routepure.ts`（导出 `brandName` 供 `vendors.ts` 使用；不改它的映射）

**Interfaces:**
- `vendors.ts`：
  - `groupModelsByVendor(models: ConfigModel[]): { vendor: string; models: ConfigModel[] }[]`：映射不到的归入“其他”，只返回有模型的厂商。
  - `recentProviders(model: string, providers: ConfigProvider[], recency: ProviderRecency | null): { shown: string[]; more: boolean; rows: { provider: string; label: string }[] }`。`label` 取以下三种之一：
    - “N 前用过”
    - “没有使用记录”
    - recency 为 `null` 时，统一为“最近使用：未知”，并按名称排序。
- `thinking.ts`：`thinkingWrite(doc, linkId, model, state: { follow: boolean; level: Thinking; scope: "local" | "global" }): { linkThinking: Record<string, Thinking>; modelThinking?: Exclude<Thinking, "follow"> | "" }`。规则（§8.3）：
  - 开关开着：删除该模型的路由单独设置。
  - `local`：写路由单独设置，可以写 `follow`。
  - `global`：写全局，同时删除路由单独设置；全局选 `follow` 时写空字符串。
- `ThinkingSlider.vue`：
  - props：`{ levels: Thinking[]; value: Thinking }`；emits：`update(value)`。
  - 轨道 20px，渐变 `#63c084 → #14b89c → #0ea5c9 → #1f8ef8 → #4b6ef5`，圆钮 22px。
  - 标签可以点击；“跟随”带说明“按 agent 请求里的设置”。没有快捷键。
- `ModelArea.vue`：
  - 左栏 48px 宽，每项 36px，选中项的白底会滑动。
  - 列表行 48px，显示 3 个提供商图标（20px）；超过时加一个“···”圆形图标。
  - 右栏 300px 宽，占满整列。鼠标停到别的模型上时，换成它的详情面板，淡入淡出；离开 80ms 后切回。
  - 详情面板的提示语：“点左边这一行即可选用；思考强度在选用后设置。”
  - 已选模型面板（§8.3）依次显示：名称、ID、徽标“当前”或“选后加入”；思考强度框；厂商、上下文长度、最大输出、支持的思考档位；提供商列表（带“在名单里”标记）；一行兼容情况说明。
  - 没有收录思考档位的模型，用现有的默认档位，并显示“这个模型还没收录”。
  - 收起时的模型窄条：只显示模型 logo，当前选中的高亮。

- [ ] **Step 1: 写失败测试**：
  - `vendors.test.ts`：分组和“其他”；最近使用的排序；“没有使用记录”；“最近使用：未知”。
  - `thinking.test.ts`：三种写入；全局 `follow` 写空值。
  - `ModelArea.test.ts`：点“全部”出现分组标题；悬停切换面板；点一行即选用；选中不兼容的模型时，向外层报告不兼容。
  - `ThinkingSlider.test.ts`：点标签切换档位；拖动滑块后自动关掉“跟随全局设置”开关。
- [ ] **Step 2:** 运行 `bun run check`，确认 FAIL。
- [ ] **Step 3: 实现。**
- [ ] **Step 4:** 运行 `bun run check`，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(gui): model area with vendor rail, recency and thinking slider"`。

### Task 16: 目标区

**Files:**
- Create: `apps/gui/src/components/routing/TargetArea.vue`、`apps/gui/src/components/routing/ActualOrder.vue`、`apps/gui/src/routing/list-edit.ts`，以及各自的测试

**Interfaces:**
- `list-edit.ts`：
  - `cardKey(c: Card): string`
  - `moveCard(list: Card[], from: number, to: number): Card[]`
  - `removeCard(list: Card[], i: number): Card[]`
  - `addCard(list: Card[], c: Card, at?: number): Card[]`：同一张卡片已经存在时，返回原列表。
  - `notParticipating(doc: ConfigDocument, list: Card[], query: string): Card[]`
  - `pinChoices(doc: ConfigDocument, model: string): string[]`：只列出支持该模型的提供商。
- `TargetArea.vue`：
  - 顶行：“现在走 X”或“置顶 X”，后者带“恢复名单顺序”按钮；另有“临时改用”选择器。
  - 名单：用 pointer 事件拖动，另有 ↑、↓、× 按钮，键盘也能操作。
  - “不参与”区带搜索框；“最多尝试”提供 1–4 四个选项。
- `ActualOrder.vue`：
  - 草稿变化后防抖 200ms，再调用 `previewRouting`。只采用最新一次请求的结果，迟到的旧结果丢弃。
  - 画出“只试到这里”分割线；冷却中的项标“冷却中 · 跳过”。
  - N = 1 且全部冷却时显示“仍发给首选一次”，不显示成“全部跳过”。
  - 在“现在”和“<时间> 起”之间切换；后者有置顶时注明“置顶同时取消”。`next_change` 为 `null` 时显示“顺序固定”的说明文字；有置顶时改为“置顶会一直保持”。
  - 置顶名单外的提供商时，注明“置顶期间它排在最前，后面接名单”。
- 收起时的目标窄条：名单项的 logo 加序号；`incompatible` 里的标红；有置顶时置顶项排最上；底部写“试 N 个”。

- [ ] **Step 1: 写失败测试**：
  - `list-edit.test.ts`：移动、删除、去重、“不参与”的搜索、置顶候选只含支持模型的提供商。
  - `TargetArea.test.ts`：用键盘上下移动；拖动排序；点“恢复名单顺序”把草稿的 `pin` 设为 `null`；选“临时改用”把它设为该提供商。
  - `ActualOrder.test.ts`：分割线的位置跳过冷却项；N = 1 全部冷却时显示“仍发给首选一次”；迟到的预览结果被丢弃；顺序固定时的文字；置顶名单外提供商时的说明。
- [ ] **Step 2:** 运行 `bun run check`，确认 FAIL。
- [ ] **Step 3: 实现。**
- [ ] **Step 4:** 运行 `bun run check`，确认 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(gui): target area list editor and actual order preview"`。

### Task 17: 组和时段标签页、清理旧界面

**Files:**
- Create: `apps/gui/src/components/routing/GroupsTab.vue`、`SchedulesTab.vue`、`GroupEditor.vue`、`ScheduleEditor.vue`，以及测试
- Modify:
  - `apps/gui/src/pages/Providers.vue`：增加“组”“时段”两个标签页。
  - `apps/gui/src/App.vue`：删除目标组的导航入口和路由。
  - `apps/gui/src/components/RequestDecision.vue`：来源显示为“置顶”“名单”或“<组名> › 如果 <时段名>／否则”。
  - `apps/gui/src/pages/Routes.vue`：有转换说明时显示，并加“查看转换说明”入口。
- Delete:
  - `apps/gui/src/pages/TargetGroups.vue`
  - `apps/gui/src/components/TargetGroupDetail.vue`
  - `apps/gui/src/components/targetgroups/TargetGroupEditor.vue`
  - `apps/gui/src/targetgroups/{draft,storage}.ts`（确认没有调用方后再删）
  - `apps/gui/src/composables/useTargetGroupDraft.ts`

**Interfaces:**
- `ScheduleEditor.vue`：复用 `RuleConditionEditor.vue`、`TimezoneSelect.vue` 和 `RulePreview.vue`。`RulePreview` 改为调用 `previewRouting`，subject 为 `{ schedule }`。
- `SchedulesTab.vue`：本机有旧条件模板（`useTargetGroupTemplates`）时显示“导入为时段”。导入只生成时段草稿；用户点“生效”后才写配置；导入完成或关闭提示后不再显示。
- `GroupEditor.vue`：
  - 故障转移组的成员编辑复用 Task 16 的 `list-edit.ts`，但没有尝试次数。
  - 规则组每行是“如果 [时段] → [卡片]”，行可以排序；最后一行固定为“否则 → [卡片]”。
- 删除被引用的组或时段时，弹出提示，列出引用它的路由并提供跳转。
- 转换说明：按原始字节的 SHA-256 摘要在 localStorage 里记录“已读”，同一份说明只自动弹出一次。读写 localStorage 时都要用 try/catch 包住。

- [ ] **Step 1: 写失败测试**：
  - `GroupEditor.test.ts`：规则行排序；“否则”必填且固定在最后。
  - `SchedulesTab.test.ts`：导入后才生成草稿；关掉提示后不再显示。
  - `GroupsTab.test.ts`：删除被引用的组时受阻并提供跳转。
  - `RequestDecision.test.ts`：四种来源的显示文字。
  - `Routes.test.ts`：转换说明只自动弹出一次。
- [ ] **Step 2:** 运行 `bun run check`，确认 FAIL。
- [ ] **Step 3: 实现**，并删除旧文件。
- [ ] **Step 4: P4 关口。** 运行 `bun run check` 和 `bun run build`，确认都 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(gui): groups and schedules tabs; remove target group pages"`。

---

## P5 验收

### Task 18: 回归、文档与真实 App 验收

**Files:**
- Modify: `README.md` 和 GUI 说明里提到目标组或故障转移的段落、`docs/release-notes.md`；新建验收记录 `docs/evidence/2026-11-05-routing-policy.md`（目录沿用现有 evidence 的位置）。
- 发布说明写明：旧版 GUI 只认 capabilities v1/v2，会拒绝 v3；这是有意的、安全的不兼容。

- [ ] **Step 1: 全量检查。** 依次运行：
  - `go run ./scripts/verify fast`
  - `go run ./scripts/verify integration`
  - `go run ./scripts/verify race`
  - `go run ./scripts/verify platform`
  - `bun run check && bun run build`（在 `apps/gui`）
  - `cargo test`（在 `apps/gui/src-tauri`）

  把结果记进验收记录。基线失败单独列出。
- [ ] **Step 2: 遗留检查。** 运行 `grep -rn "target_group\|TargetGroup\|failover\"\|FailoverEditor" internal apps/gui/src --include='*.go' --include='*.ts' --include='*.vue'`。剩下的匹配只能是以下三类，其余都要清掉：读取旧版本的代码、历史记录里的 `target_group` source 值、capabilities 的路径名。
- [ ] **Step 3: 真实 App 验收（§10.4）——先停下来问用户。** 列出下面几件事，等用户明确同意后再做：
  - 安装新版本。
  - 让真实的 router.json 和数据库完成迁移。
  - 可能发出付费的真实请求。
  - 用 commandcode。

  用户同意后：
  1. 先做停机状态下的整体备份（router.json、数据库、转换前的备份文件）。
  2. 逐项验收：3 条路由转换后的名单和尝试次数；转换说明能看到；group-2 已转换但没有被引用；置顶和恢复名单顺序；把尝试次数改成 3 后，冷却跳过的表现。
  3. 结果写进验收记录。
- [ ] **Step 4:** 提交：`git commit -m "docs: routing policy v5 docs and acceptance record"`。
- [ ] **Step 5: 交付。** 向用户报告分支状态和验收结果，询问是否推送并提 PR（PR 合并时用 Squash and merge）。不要自行推送。
