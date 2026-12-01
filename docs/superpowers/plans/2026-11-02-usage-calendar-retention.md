# 有界全年使用统计 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking. 用户已批准计划并选择本会话直接实施；代码已实施；最终验证结果见文末。

**Goal:** 明细清理后仍保留全年日历的已记录总量，同时将长期筛选汇总限制在 400 个日期、50000 个父分组内。

**Architecture:** 清理明细前同事务归档；独立保存每日全局总量和可淘汰的筛选分组；单次只读事务合并归档与尚存明细。新增精确 calendar 接口及跨 Go/Rust/TS 的严格合同，现有热点图接入简单日期日项。

**Tech Stack:** 沿用 Go 1.25、modernc SQLite、Rust/Tauri、Vue/TypeScript/Vitest；版本与锁文件保持不变，不新增依赖。

**Spec:** [已确认设计](../specs/2026-11-02-usage-calendar-retention-design.md)。[空间模型证据](../../evidence/2026-11-02-usage-calendar-storage-probe.md)仅作估算，不能代替最终生产 DDL 测量。

## Global Constraints

- 工作目录仅为 `$HOME/Git/How/How/ModelRouter/model-router-usage-settings-ux`，分支 `feat/gui-usage-settings-ux`，源码基线 `905018a`；保留本轮已有文档和其他后续改动，不同步或重置 sibling worktree。
- 日期只使用 `YYYY-MM-DD`，Core 按父请求开始时间的本机日历日期写入一次；不增加统计时区设置或接收 timezone 参数。
- 每日总量最多 400 行；所有日期合计最多 50000 个父分组，每组最多两个单元，子单元最多 100000 行。
- 明细仍为 14 天/50000 终态请求，每批最多 1000 条；inflight 不删除。窗口外晚完成不恢复过期统计。
- 保留原有筛选和 unknown/other 语义；分组淘汰不丢每日全局总量，且缺口标记不可被后续写入抹掉。
- input 含 cached，已知 Token 为 input＋output；未知、无样本、数值不可用与真实零不同，不重复统计父 usage 和 attempts。
- `POST /api/v3/usage/calendar` 为 v3 additive；8 KiB 请求、256 KiB 响应；旧 summary/query 和冻结 TUI v2 的合同不扩大。
- 不运行全库 VACUUM，不设置共享 DB 页数上限；不把统计行数上限称为整个数据库的硬字节上限。
- 只用合成请求、临时数据库和隔离测试目录，不接真实 Core/Provider，不迁移真实用户数据，不提交、推送、合并、安装或发布。

## Review Focus

- 归档成功而删除失败或反向失败：两者必须回滚；读者只能看到事务前或事务后的完整状态。
- 筛选分组耗尽后无匹配行：不得把剩余空结果显示为真实零或回退到未筛选总量。
- A→A 与 A→B 重试、provider/model 跨单元组合：父计数去重，Token 仅取同单元匹配。
- 时钟回拨、超过 400 天才完成、同日淘汰后再次写入：不得复活过期日或恢复错误的完整标记。
- 大量会话及最长合法 ID：父/子行上限均成立，且 DB/WAL 峰值、空闲页复用和接口字节预算有实测证据。

## 共享接口约定

以下是本计划内部接口，不修改现有 `UsageQuery` 的最长范围：

```go
// internal/store/usage_calendar_types.go
type UsageCalendarQuery struct {
    Endpoint UsageSelector `json:"endpoint"`
    Provider UsageSelector `json:"provider"`
    Model UsageSelector `json:"model"`
    Status string `json:"status,omitempty"`
    ErrorCode string `json:"error_code,omitempty"`
    SessionHash string `json:"session_hash,omitempty"`
}
// 指标继续使用 UsageMetric；请求数用 nullable safe integer + counts_availability。
// 日项字段：date, logical_requests, counts_availability,
// known_tokens, coverage, filter_coverage, detail_state, drill。
// coverage: complete|partial|missing；filter_coverage: complete|pruned。
// detail_state: retained|partial|summary_only|none|unknown。
// drill: null 或 {from_ms,to_ms}；只在仍有匹配明细时提供。
func CanonicalUsageCalendarQuery(UsageCalendarQuery) (UsageCalendarQuery, error)
func (s *Store) ReadUsageCalendar(context.Context, UsageCalendarQuery, time.Time) (UsageCalendarData, error)
func (s *Store) RunUsageCalendarRetention(context.Context, int64) (int, error)
```

`UsageCalendarData` 含 `today`、`coverage_started`、`retention_days`、`max_filter_groups`、`days`；control 的 `UsageCalendar` 另外加 `server_epoch`、`query_identity`、`read_started`、`read_finished`、`resolved_query`。所有日项字段必填，nullable 只用于确实可能缺失的值；`resolved_query` 仅回显严格校验的筛选，日项不返回额外会话标识、request_id 或秘密。

`UsageCalendarDrill` 仅返回原始绝对时间边界；GUI 沿用现有 formatter 转成当前明细查询需要的合法 offset，不用该 formatter 重新划分 calendar 日期。

## Task 1: DB007、日期键与可校验的汇总载荷

**Files:** 新建 `internal/store/migrations/007_usage_calendar.sql`、`internal/store/usage_calendar_types.go`、`internal/store/usage_calendar_schema.go`、`internal/store/usage_calendar_metrics.go`、`internal/store/usage_calendar_migration_test.go`、`internal/store/usage_calendar_metrics_test.go`；修改 `migrations.go`、`schema_hot_switch.go`、`turns.go` 及当前迁移版本断言测试。

**Interfaces:** 产出上述 Query/Data/Day/Drill 类型、`CanonicalUsageCalendarQuery`，以及后续归档/读取共用的未导出 `calendarTokenTotals`：输入/输出的 sum、known、candidate、unknown、overflow，以及输入输出联合 known/unknown。投影复用现有 UsageMetric/安全整数逻辑，不存未来不用的性能指标。

- [ ] **Step 1: 新增失败测试并运行。** `TestUsageCalendarMigrationRollback` 在 `calendar_tables`、`calendar_backfill`、`ledger`、`final_validation`、`before_commit` 注入失败，比较 DB006 原有所有表、ledger、journal mode；`TestUsageCalendarDateFrozenAtAdmission` 对跨午夜完成和重开断言日期键未变。命令：`go test ./internal/store -run 'TestUsageCalendar(Migration|Date)' -count=1`，确认因 DB007/日期功能缺失失败。
- [ ] **Step 2: 实施表结构与回填。** 新增五张表：`usage_calendar_meta`（单行 enabled_date/high_water_date）、`usage_calendar_request_days`（request_id→date，随原始请求 FK 删除）、`usage_calendar_days`（date 主键、全局归档计数/Token 载荷、filtered_pruned）、`usage_calendar_groups`（date＋32 字节 fingerprint 主键、父维度、unit_signature、logical_requests）、`usage_calendar_units`（组主键＋0/1 ordinal、nullable Provider/model、Token 载荷，组删除级联）。日期映射和归档组各有日期顺序读取所需索引；group/unit 使用 `WITHOUT ROWID`，不为每个筛选值增加索引。
- [ ] **Step 3: 完整接入迁移验证。** 在既有迁移事务中、DDL 后/ledger 前运行 Go 回填，用 `time.UnixMilli(started).In(time.Local)` 形成日期，分批读并关闭 cursor 后写入，整次迁移仍原子。增加 `calendar_backfill` 故障点。注册 version 7 的 columns/indexes/authored DDL；为新表做有界读取、载荷/日期/主外键/计数交叉校验，不削弱旧表校验。`StartTurn` 同事务插入日期映射；旧迁移 SQL/checksum 不变。
- [ ] **Step 4: 新增指标失败测试，然后实现最小累加。** 对字面样本断言：input=10、output=3、cached=4 时已知 Token=13；已知 input=0＋未知 output 显示 partial；false 单元没有候选；一次值/累计超过 JS 安全整数时持续 `numeric_unavailable`。从既有 `resolveParent`/`resolveDispatch` 取单元，序列化/合并后结果不变。命令：`go test ./internal/store -run 'TestUsageCalendar(Metric|Migration|Date)' -count=1`，完成 RED→GREEN。
- [ ] **Step 5: 运行整个 store 包。** `go test ./internal/store -count=1`。旧 DB006 迁移测试继续验证它命名的版本，不把其预期 ledger 6 直接改成 7；只调整把“最新版本必须等于 6”写死的断言。记录实际结果；本任务不 commit。

## Task 2: 原子归档、400 日期限与 5 万组上限

**Files:** 新建 `internal/store/usage_calendar_archive.go`、`internal/store/usage_calendar_archive_test.go`、`internal/store/usage_calendar_retention_test.go`；修改 `internal/store/retention.go`、`internal/app/serve.go` 及相关维护循环测试。

**Interfaces:** `archiveUsageCalendarBatch(ctx context.Context, tx *sql.Tx, requestIDs []string, nowMS int64) error` 在调用方同一事务内读取并归档最多 1000 个已选终态；`RunUsageCalendarRetention(ctx, nowMS)` 只做独立的有界统计维护并返回清理数。`RunRetention` 原有明细/绑定返回计数保持原意，维护循环同时 drain 统计清理数。

- [ ] **Step 1: 新增失败测试并运行。** `TestUsageCalendarArchiveAtomic` 用真实 SQLite 约束/临时测试 trigger 在归档或删除阶段拒绝写入，断言父/attempt/日期映射仍在且总量未变；重试成功只归档一次。`TestUsageCalendarRetainsTotalsAtGroupCap` 准备 50000 组再加入一组，断言 groups=50000、units<=100000、每日全局请求数完整、最旧分组消失且该日 pruned=true。命令：`go test ./internal/store -run 'TestUsageCalendar(Archive|Retains)' -count=1`，先确认失败。
- [ ] **Step 2: 改造清理事务。** 复用原有 retention eligibility/order/limit，一次固定候选 ID；关闭读 cursor 后归档、再只删除这批 ID。使用完整父身份和最多两单元身份的规范化 signature 建组；fingerprint 命中时比较真实维度，碰撞/矛盾拒绝归档。A→A 保留两个单元的 Token，但每组父计数每请求只加 1。无单元本地失败只加父计数。
- [ ] **Step 3: 实现两个归档目标。** 每请求同时累加独立 `usage_calendar_days` 全局载荷和对应筛选组/单元；禁用从分组求和重建全局计数。先跳过窗口外日期，再写入；高水位使用 `max(stored_date, observed_date)`，400 日范围为 `[high_water-399, high_water]`。重复命中现有组只更新计数；新增组后按 `(date,fingerprint)` 淘汰超额旧组，同事务置 affected day 的 pruned=true。
- [ ] **Step 4: 新增滚动失败测试，然后接入清理。** `TestUsageCalendarRetentionWindow` 对边界 high_water-399 保留、-400 过期断言；`TestUsageCalendarClockRollback` 验证回拨和过期晚完成不复生；`TestUsageCalendarPrunedDayStaysPruned` 验证新写入不恢复完整。每次统计维护最多删除 1000 个过期父组、最多两倍子单元，并清理过期日总量；查询始终按有效窗口排除清理中的过期组。维护循环没有原始明细可删时也能 drain 统计。先测 RED，再实现并跑 GREEN。
- [ ] **Step 5: 验证原策略不变。** `go test ./internal/store -count=1`、`go test ./internal/app -run 'Retention' -count=1`。既有 50001 请求 cap、14 天边界、1000 分批、inflight 保护必须仍通过；记录维护循环停止/取消行为。本任务不 commit。

## Task 3: 一致日历读取与 Core/OpenAPI 合同

**Files:** 新建 `internal/store/usage_calendar_query.go`、`usage_calendar_query_test.go`、`internal/control/usage_calendar.go`、`usage_calendar_test.go`、`internal/app/usage_calendar_control.go`、`usage_calendar_control_test.go`、`tests/integration/usage_calendar_test.go`；修改 `internal/control/usage.go`、`control_test.go`、`internal/app/usage_control.go`、`api/control.openapi.yaml`、`api/README.md`。

**Interfaces:** 实施共享接口段的 `ReadUsageCalendar`；`UsageAPI` 新增 `Calendar func(context.Context, store.UsageCalendarQuery) (UsageCalendar, error)`，与既有 summary/query 独立可选。响应类型及字段严格对应共享接口段；不存在能力返回 404 `usage_unsupported`，输入错误400，读取失败/预算超限503 `usage_unavailable`。

- [ ] **Step 1: 新增失败测试并运行。** `TestUsageCalendarQuerySurvivesRetention` 用手算 fixture 断言：一次 A→B（A=10+2，B=20+3）时全局请求=1/Token=35；筛选 A 时请求=1/Token=12，B 为1/23；A→A 仍全局请求1；Provider A＋仅在 B 上的模型不匹配。归档前后完全一致。覆盖 endpoint/status/error/session/other/unknown、无单元失败、未知/溢出；不要调用产品累加函数生成预期值。命令：`go test ./internal/store -run 'TestUsageCalendarQuery' -count=1`。
- [ ] **Step 2: 实施单事务读取。** 从专用 read-only pool 开始一次受 `snapshotReadTimeout` 限制的事务，读取 meta/day、筛选组/单元及日期映射关联的原始父/attempt；复用有界 joined-row 扫描和单元解析，不放宽现有短窗口验证。只在全部选择器 all 且父级条件均为空时用独立全局归档；其他查询只用匹配组。匹配组父计数每组只加一次。按当前周周一向前 52 周生成至 today 的连续日项，最大371项。
- [ ] **Step 3: 新增覆盖/并发失败测试，然后补齐投影。** 启用前无证据为 missing，有证据为 partial；启用当天和当前未结束日为 partial；之后完整空日可为零。group pruned 在所有非全量筛选中保留，即使剩余匹配数为0。detail_state 依据匹配原始/归档证据确定，pruned 或旧数据不能宣称 retained 完整。只对匹配原始明细提供 drill。用事务 read hook 在读取期间提交 retention，断言输出等于提交前或提交后完整状态，不能双计。闰日和跨午夜按简单日期键分桶。
- [ ] **Step 4: 实施精确 HTTP 合同。** 先写只接受固定 POST raw path、拒绝 query/suffix/重复键/null/未知字段/别名/超8KiB/未来扩展字段的测试；再挂入既有 authenticated 路由和严格 JSON 验证。规范化筛选后计算 query identity；所有日期项同一读取时间范围。将新 DTO 纳入既有 OpenAPI reflect 合同检查；summary/query 和 TUI v2 不变化。
- [ ] **Step 5: 验证大小和失败行为。** 构造371项、最大合法安全数、最长合法 metadata 的响应，断言序列化 <=262144 字节；超过预算时整次503，不能删尾日或降精度。`go test ./internal/store ./internal/control ./internal/app -count=1`；`go test ./tests/integration -run 'Usage' -count=1`。如最大合法投影不能容纳，先减少冗余指标字段并同步全部合同，不能擅自扩大预算。本任务不 commit。

## Task 4: Rust/TS 的 typed calendar 传输

**Files:** 新建 `apps/gui/src-tauri/src/control/usage/calendar.rs`、`apps/gui/src/control/usage-calendar.ts`、`apps/gui/tests/usage-calendar-client.test.ts`；修改 Rust `control.rs`、`control/usage.rs`，TS `transport/tauri-fetch.ts`、`tests/tauri-fetch.test.ts`。

**Interfaces:** Rust `Route::UsageCalendar { query: UsageCalendarQuery }` → `UsageRoute::Calendar`；TS 导出 `UsageCalendarQuery`、`UsageCalendar`、`UsageCalendarDay`、`decodeUsageCalendarQuery(unknown)`、`decodeUsageCalendar(unknown)`、`readUsageCalendar(options, query): Promise<UsageCalendar>`；复用现有 FetchSnapshotOptions/UsageMetric/选择器解码规则。

- [ ] **Step 1: 新增 transport/decoder 失败测试并运行。** 合法371日、真实零、全未知、partial、pruned 和 nullable drill 可往返；拒绝无效日期/非递增重复日期/未来日期/372日、不安全整数、非法 availability/coverage、缺字段/额外字段/null optional、错误时区输入。native 请求没有 control token 内容返回 WebView。运行 GUI `bun x vitest run tests/usage-calendar-client.test.ts tests/tauri-fetch.test.ts --maxWorkers=1`，先确认新路由缺失时失败。
- [ ] **Step 2: 实施 Rust 合同。** 在新 calendar 子模块中放 DTO 和 validate/decode，usage.rs 只扩展路由、kind、body、decode/transfer 分派；依旧 5秒总 deadline、8KiB/256KiB、无重定向/重试。Route exhaustive match、request body、响应 identity/筛选校验和 cancel 都覆盖新类型。复用 Optional/Nullable，不把 absent 和 null 混同。
- [ ] **Step 3: 实施 TS client。** 现有 safe JSON/重复键/UTF8 和 strict decode 先于 IPC；只 allowlist 精确新路径。复用 safe metric 验证，不复制整套 summary 类型。使用新 endpoint，不通过放宽旧 `decodeUsageQuery` 的14天限制实现。
- [ ] **Step 4: 验证 transport 行为。** Rust 测试覆盖 typed 请求、旧 Core 404、401/403、无重定向、超时/取消、超限、畸形日项；`cargo test control::usage -- --test-threads=1` 和 GUI 上述聚焦命令通过。新旧 usage 路由都可用，已有 export 流程不变化。本任务不 commit。

## Task 5: 热点图接入、空间稳态测试与交付证据

**Files:** 修改 `apps/gui/src/composables/useUsageHeatmap.ts`、`components/UsageHeatmap.vue`、`control/usage-display.ts`、`pages/Usage.vue`、`tests/usage-heatmap.test.ts`、`tests/usage-ui.test.ts`、必要的 fake-control fixture、根/GUI README；新建 `tests/usage-calendar-state.test.ts`、`internal/store/usage_calendar_storage_test.go` 和 `docs/evidence/2026-11-02-usage-calendar-verification.md`。

**Interfaces:** heatmap composable 返回 calendar 数据及独立 failed/loading/unsupported 状态；selector 只取非时间筛选。热点图 select 事件带 calendar day 的 drill 及 detail_state；页面复用 `drillBucket` 的绝对边界转换并加部分明细说明。

- [ ] **Step 1: 新增 UI/state 失败测试并运行。** 请求不含 time/timezone/bucket/sort；页面时间变化不重取日历，其他筛选变化重取。pruned+空结果不显示零；无筛选总量在分组淘汰后仍显示；summary_only 能键盘聚焦/看提示且不进入无解释空列表；partial drill 显示“列表仅含尚存明细”。隐藏/离开/断线取消，epoch/filter 迟到响应不落入新状态，401/403/404停止自动请求。命令：GUI `bun x vitest run tests/usage-calendar-state.test.ts tests/usage-heatmap.test.ts tests/usage-ui.test.ts --maxWorkers=1`，先见失败。
- [ ] **Step 2: 接入 UI。** calendar 日期字符串用纯日历日期运算布局，不再从 UsageSeries 时间戳/页面时区推导热点日期；保留53列、周一至周日、底部月份、水平滚动、roving focus、浅深主题及193px左右原布局。展示各自历史/筛选/Token未知原因，不把未知设成零。无 capability 与错误只影响热点图。
- [ ] **Step 3: 编写生产存储稳态测试并运行。** 使用实际 Open/migration/archive SQL，覆盖400日、50001组、双attempt、最长64字节ID、重复累加100次不增行、滚动到第401日、淘汰日再写、回拨和新旧数据混合。断言 daily<=400/groups<=50000/units<=100000、无孤儿/完整性错误、未筛选日总量保持正确。空间测试读取 page_count/page_size/freelist_count，并记录 .db/-wal 的峰值；只 checkpoint 本次临时库，测量前后参数写入证据，不对用户库操作。
- [ ] **Step 4: 完成视觉与全套适用验证。** 依当前 GUI README 的隔离预检启动本地浏览器测试；走查浅/深色、1000×700/640×600、全数据/缺口/pruned/无数据、键盘/滚动、旧日明细提示与控制台错误。运行 Core `go run ./scripts/verify fast`、`integration`、`race`；GUI `bun run check`、`bun run build`；Rust `cargo test -- --test-threads=1`、`cargo clippy -- -D warnings`、`cargo fmt --check`；根 `bun x tsc --noEmit`。使用本次私有 TMPDIR/测试所有权目录，记录输出；只对新改动或失败进行必要补测，不凭历史日志标PASS。
- [ ] **Step 5: 全分支 review 与证据收尾。** 对照 spec 逐项检查，记录所有失败、基线问题、NOT_RUN、实际DB/WAL峰值、最终DDL与原模型差异和现有 chunk warning。更新 README 的新保留/筛选缺口语义，使用最终实测数字；检查 `git diff --check` 和敏感/生成产物未入源码。执行方式若允许独立 reviewer，则做一次全改动 review，修复后仅重跑相关验证。报告仍未做真实数据迁移、原生/物理验收、安装和发布；保留未提交工作供用户审阅。

## 计划自检与执行记录

- [x] 设计每项要求可映射到上面五个任务；新增存储上限在 Task 2/5 验证，缺口行为在 Task 3/5 验证。
- [x] 共享类型和函数名统一；旧 summary/query/export 不变，不修改冻结 TUI。
- [x] 五项 Review Focus 均有对应失败测试，预算以最终生产实现为准。
- [x] 用户审阅本计划并选择“本会话直接实施”。
- [ ] 实施前检查最新 git 状态和基线；此处填写每个任务实际 RED/GREEN、验证命令、结果、必要的设计裁定。

计划阶段只新增/修改设计、证据与计划文档，产品代码、真实数据库和运行服务均未改动。

## 执行收尾（2026-11-02）

本会话直接实施；独立review仅做全改动审查和复审。五个任务均已实施，具体偏离、补测和限制见[验证记录](../../evidence/2026-11-02-usage-calendar-verification.md)。原步骤checkbox作为最初计划保留，不以机械勾选代替证据。

- Task 1：DB007、回填/日期冻结、样本与溢出载荷、schema与事务回滚已实施验证。
- Task 2：原子归档、400日、50000/100000上限、回拨/晚完成/pruned单调性已实施验证。
- Task 3：单事务calendar、精确鉴权路径、OpenAPI、最大投影150712字节、真实隔离Core流程已实施验证；日项去掉重复input/output以遵守字节预算。
- Task 4：Rust/TS typed传输、严格字段、固定路由、取消/身份守卫已接入；原生395项及clippy通过。
- Task 5：GUI1493项及build通过；1000×700/640×600、浅深色、全零/部分未知/pruned及键盘走查通过；存储实测与独立审查完成。
- 验证边界：fast及integration完整入口通过；原完整race入口因中途合同压缩产生旧编译快照与新OpenAPI失配而FAIL，最终失败用例/改动聚焦race和缺少的race集成已补跑通过。全crate fmt仍有原有lifecycle_probe格式差异。不得宣称所有入口全绿。
- 未做提交/推送/合并、真实数据升级、安装、原生物理验收或发布。
