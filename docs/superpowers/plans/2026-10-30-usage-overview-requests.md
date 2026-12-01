# Usage Overview / Requests Implementation Plan

> **实施状态（2026-10-31）：** 已按本批准计划离线实施并通过独立审查与自动验证；用户明确跳过原生/人工验收。以下原始计划文本保持批准时内容不变。

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在现有 SQLite 请求历史上交付真实派发归属、未知可见、可下钻且可安全导出的 Usage Overview＋Requests。

**Architecture:** Go Core 记录最小派发证据，在现有 store 上执行有界、一致的聚合与 live 分页。固定 v3 控制契约经 Rust 白名单进入 Vue；CSV 由 native 分页读取并安全保存，不依赖前端缓存，不新建 ledger 或后台 job 服务。

**Tech Stack:** Go 1.25.0 / modernc.org/sqlite 1.59.0；Vue 3.5.44、TypeScript 5.9.2、GUI Bun 1.4.2；Tauri 2、Rust 1.91、现有 reqwest/tokio/serde/libc/tempfile/objc2。根目录 Bun 1.3.14 与 GUI 版本不同，遵循各自 packageManager。

**Spec:** [已批准的功能设计](../specs/2026-10-30-usage-overview-requests-design.md)。

**状态:** spec 已批准；本实施计划待用户 review 并选择执行方式。此轮不是实现，所有未来功能测试均 **NOT_RUN**；文档静态检查不能作为代码 PASS。

## Global Constraints

- 源基线为 `model-router-privacy-integration @7e72c7e`，不是旧 main；遵循 [AGENTS.md](../../../AGENTS.md)。
- 现在不创建 worktree，不 stage/stash/commit，不操作服务、安装包或真实数据库。
- no automatic commit：每任务结束只验证、审查、记录；仅单独明确授权后才可提交。
- 执行须先获计划批准与执行方式选择，再用 using-git-worktrees 准备隔离；只携带批准文档，不带三项 BrandLogo dirty。
- 单一 Usage 闭环，不拆成费用、Sessions、Context、Agent 日志或长期汇总子项目。
- TUI v2 冻结；Core/GUI 保持 v3；不修改旧 history 准入 Provider 过滤或旧 duration/TTFT 语义。
- 不改变路由/TTL/failover/privacy/恢复；不增加发送前同步持久屏障或网络重放。
- 不扩 512KiB snapshot；复用一个 controller/SSE；不把历史装进快照。
- 新查询请求≤8KiB、响应≤256KiB、DB预算500ms；详情64KiB；分页默认50、最大100；native每页5秒。
- 时间最多14×24h、最多337桶；排行20＋Other＋Unknown；排除键≤20；保留14天/50000终态不变。
- CSV上限100000行/64MiB/120秒；成功意味着未触限且遍历完live游标，不意味着冻结快照。
- 不新增图表/dialog依赖，不升级锁文件；图表用现有Vue/SVG，保存用现有AppKit模式。
- 所有测试使用temp目录、合成凭据、fake upstream；不打开默认GUI、不调用真实Provider、不读秘密。
- 本计划中的新文件/签名是待实现设计；“现有”只用于已核查基线，不伪造生成schema命令。

## Review Focus

1. **创建attempt但未调用／调用后崩溃**：不得多计派发或恢复重放；T1 `TestDispatchObservationRecoveryUnknown`、T2 `TestUsageDispatchObservationBoundaries`。
2. **跨Provider重试与字段缺失/大整数**：同unit筛选、父子不重复、部分已知不被清零；T4 `TestUsageSameUnitAndOtherUnion`、`TestUsagePartialAndOverflow`。
3. **DST与滚动summary/固定列表游标**：明确offset、旧scope不可覆盖，30秒刷新不改变列表三元组；T3 `TestUsageTimeDST`、T7 `usage summary advance preserves list cursor scope`、`usage scope guards late epoch and filter results`。
4. **CSV目标替换/保存面板等待/取消**：pending即占位，晚回调不启动孤儿任务，不覆盖或发布partial；T8 `usage_export_pending_reservation_and_late_picker`、`usage_export_parent_swap_and_no_replace`、`usage_csv_formula_and_controls`、`usage_export_cancel_cleans_owned_temp`。
5. **预算失败与live清理**：不得截断成成功，不以终态cap限制inflight；T4 `TestUsageBudgetNoPartial`、T5 `TestUsageCursorLiveAndEpoch`、T8 `usage_export_limits_and_cursor_failure`。

## 文件职责地图（路径相对执行checkout）

| Owner | 现有文件 | 新文件及职责 |
| --- | --- | --- |
| T1 存储观测 | `internal/store/{migrations,schema_hot_switch,requests,turns,attempts,completion_queue,recovery}.go` | `migrations/006_dispatch_observation.sql`；`dispatch_observation_test.go` |
| T2 调用证据 | `internal/app/{dispatch,failover_dispatch}.go`；`internal/session/failover.go` | `internal/app/dispatch_observation_test.go` |
| T3 查询与数学 | 无旧语义改写 | `internal/store/usage_types.go`、`usage_metrics.go`、`usage_time.go` 及各自 `_test.go` |
| T4 数据读取 | `internal/store/history.go`只复用，不改旧过滤 | `internal/store/usage_query.go`、`usage_query_test.go`、`usage_fixture_test.go` |
| T5 控制契约 | `internal/control/{snapshot,history}.go`、`internal/app/{serve,history_control}.go`、`api/control.openapi.yaml` | `internal/control/{usage,usage_types,usage_test}.go`；`internal/app/{usage_control,usage_control_test}.go` |
| T6 native查询 | `apps/gui/src-tauri/src/control.rs` | `control/usage.rs`，类型、解析、固定查询及模块内测试 |
| T7 TS与状态 | `apps/gui/src/{transport/tauri-fetch.ts,control/history-client.ts}` | `control/usage-{types,decode,client}.ts`、`composables/useUsage.ts`；`tests/usage-{client,state}.test.ts` |
| T8 原生导出 | `src-tauri/src/{main,error,opencode_picker,opencode}.rs` | `src-tauri/src/usage_export.rs`、`usage_export/{csv,sink}.rs`及模块内测试 |
| T9 Usage界面 | `src/App.vue`、`src/pages/{HistoryRequests,Requests}.vue`、`src/components/RequestDecision.vue` | `src/pages/Usage.vue`、`src/components/UsageOverview.vue`、`src/transport/usage-export.ts`；`tests/usage-ui.test.ts` |
| T10 闭环验证 | 复用现有离线集成设施 | `tests/integration/usage_test.go`；`apps/gui/tests/usage-flow.test.ts` |
| T11 文档验证 | `README.md`、`api/README.md`、`apps/gui/README.md` | 无新的产品模块 |

表中 T6–T9 的 `src/`、`tests/` 是 `apps/gui/` 下路径；store 的 migration 位于 `internal/store/migrations/`。
T1已有测试还需定点更新：`history_schema_test.go`、`attempts_test.go`、`completion_queue_test.go`、`recovery_test.go`。
T2已有回归：`internal/app/failover_dispatch_test.go`、`failover_review_regression_test.go`、`continuation_seq_test.go`。
T5已有契约回归：`internal/control/history_test.go`、`internal/app/history_control_test.go`。
T7定点增加现有 `apps/gui/tests/tauri-fetch.test.ts` 的新路由断言；T6现有native路由测试位于`apps/gui/src-tauri/src/control/tests.rs`。
T8还修改`apps/gui/src-tauri/build.rs`和`apps/gui/src-tauri/capabilities/main.json`注册两个导出命令，并在`src-tauri/src/control.rs`接入既有身份/epoch观察的失效钩子；生成的`permissions/autogenerated/usage_export_{start,cancel}.toml`由现有tauri_build产生，不手写。
不修改生成的冻结 `apps/tui/src/api/schema.d.ts` 或 `api/control.v2.openapi.yaml`。

## 依赖与执行顺序

主链：T1→T2；T1→T3→T4→T5→T6→T7；T6→T8；T7＋T8→T9；T2＋T5＋T9→T10→T11。
T3不依赖T2的采集完成，可在T1后独立审查；T8与T7文件互不重叠，可在T6稳定后并行。
默认逐任务串行；并行仅限明确不重叠的写集，不让两个任务同时改control.rs、App.vue或共用DTO。
T10/T11必须等待前置完成；发现契约决策冲突回到计划评审，不由implementer偷偷换口径。

## 跨层类型账本（以下均为新接口，除明确标“现有”外）

### 查询与统计类型：T3定义，T4使用

`store.UsageTimeSelection`：Kind string（today/7d/custom）、Timezone string、From/To string。
From/To仅custom允许，为带offset的RFC3339毫秒边界；Kind不自动接受未知字符串。
`store.UsageSelector`：Mode string（all/key/unknown/other）、Key string、Excluded []string。
all无附加值；key只含Key；unknown无Key；other只含1..20个唯一合法Excluded，排除Unknown。
`store.UsageQuery`：Time UsageTimeSelection；Endpoint/Provider/Model UsageSelector；Status/ErrorCode/SessionHash string；Bucket string（hour/day）；Sort string（tokens/dispatch）。
`store.UsageBucket`：FromMS/ToMS int64、Label string（含offset）；时间键采用UTC毫秒。
`store.UsageScope`：Query UsageQuery（已解析为custom）、FromMS/ToMS int64、Buckets []UsageBucket。
`store.UsagePageInput`：Scope UsageScope、Limit int、AfterTimeMS *int64、AfterID string。
`store.UsageAvailability` string：available/partial/empty/unknown/numeric_unavailable。
`store.UsageMetric`：Value *float64；KnownSamples/CandidateSamples/UnknownSamples *int64；Availability UsageAvailability。
Value若表示计数或Token必须是JS安全整数；只有平均值/比率允许有限小数。
采样计数亦nullable：超过JSsafe则null；普通零样本是0且availability=empty，不是unknown。
`store.UsageMetrics`：LogicalRequests、Completed、Failed、Cancelled、Interrupted、Inflight、RetrySucceeded、RetryUnknown、DispatchConfirmed、DispatchFalse、DispatchUnknown、DispatchCoverage、AttemptFailed、AttemptCancelled、AttemptInterrupted、Input、Output、Cached、KnownTokens、InputOutputCoverage、CacheRate、LogicalElapsed、AttemptTTFT、Throughput，均为UsageMetric。
计数指标samples按对应候选集合定义；详情见T3，不允许前端反推coverage。
`store.UsageUnitView`：Number *int64（legacy为null）；Provider/Model/UpstreamModel *string；DispatchStarted *bool；EvidenceSource string（observed/response/usage/unknown）。
`store.UsageRow`：Request TurnRequestRecord（现有）；MatchingUnits []UsageUnitView（≤2）；Metrics UsageMetrics；LogicalElapsedMS *int64；LogicalElapsedAvailability UsageAvailability。
`store.UsageTrendMetrics`：LogicalRequests/DispatchConfirmed/DispatchUnknown *int64、CountsAvailability UsageAvailability；Input/Output/KnownTokens UsageMetric。
`store.UsageRankMetrics`：LogicalRequests/DispatchConfirmed/DispatchFalse/DispatchUnknown *int64、CountsAvailability UsageAvailability；Input/Output/Cached/KnownTokens UsageMetric。
`store.UsageSeries`：Bucket UsageBucket、Metrics UsageTrendMetrics。
`store.UsageRank`：Selector UsageSelector、Metrics UsageRankMetrics；各维榜最多22项。
`store.UsageRanking`：Items []UsageRank、Availability UsageAvailability；数值无法排序时Items=[]且numeric_unavailable。
`store.UsageAggregate`：Metrics UsageMetrics、Series []UsageSeries、Providers/Models/Endpoints UsageRanking。
series/rank只传展示必需投影，不逐桶复制全部性能卡片；以免337桶正常响应必然超过256KiB。
slice计数保留每字段safe值；某字段null才表示其数值不可用，CountsAvailability为组合提示，不清空其他安全字段。
`store.UsagePage`：Items []UsageRow、More bool；不包含签名游标或Core epoch。
T3定义`trendMetrics(m UsageMetrics) UsageTrendMetrics`、`rankMetrics(m UsageMetrics) UsageRankMetrics`，仅投影，不重新算指标。

### 控制响应：T5定义，T6/T7严格对应

Go JSON统一snake_case；Query中time/endpoint/provider/model/bucket/sort必填；父高级条件可省略但不能显式null。
`control.UsagePageQuery`：Query store.UsageQuery、Limit int、Cursor string（省略limit=50，省略cursor空）。
summary请求body直接是UsageQuery；page请求body为UsagePageQuery。
`control.UsageCoverage`：ConfiguredRetentionDays int=14、TerminalCap int=50000、Live bool=true、Completeness string、Evidence string。
`control.UsageMeta`：ServerEpoch、QueryIdentity、ResolvedFrom、ResolvedTo、Timezone、ReadStarted、ReadFinished string；ResolvedQuery store.UsageQuery；Coverage UsageCoverage。
resolved/read时间均RFC3339 UTC；ResolvedQuery.Time保留IANA及有效当地offset，供固定后续范围。
`control.UsageSummary`：嵌入UsageMeta与store.UsageAggregate（JSON平铺）。
`control.UsageRequestRow`：Request RoutingRequest（现有）；MatchingUnits []store.UsageUnitView；Metrics store.UsageMetrics；LogicalElapsedMS *int64；LogicalElapsedAvailability store.UsageAvailability。
`control.UsageRequestPage`：嵌入UsageMeta；Items []UsageRequestRow；NextCursor *string。
`control.HistoryDetail`增量DispatchStarted *bool表示父单派发观测；现有HistoryAttempt增量同名字段；不改RoutingRequest快照字段。
所有数组空时为[]，nullable明确null；新Usage响应字段缺失即契约错误，不能默认0。

### Rust / TS 对应与导出生命周期

Rust在`control/usage.rs`定义同名UsageQuery、UsagePageQuery、UsageSummary、UsageRequestPage及上述嵌套类型，serde snake_case。
输入deny_unknown_fields；嵌套解析也拒重复键/未知键/null误用。响应校验有限数、safe整数、长度及枚举，禁止Value透传导出。
TS在`usage-types.ts`定义同名接口，字段snake_case与wire一一对应；数值number|null，不能把nullable布尔变false。
旧detail缺少新增观测字段时解码为null，旧duration字段保留不重标。
T8定义`ExportEvent`判别联合：reserved{id}、progress{rows,bytes}、finished{rows,bytes}、cancelled{}、error{code}；不含路径。
`ExportStart`：Started{id:string} / Cancelled{}；opaque ID只关联本窗口当前Core身份的一次操作。
Rust `UsageExportManager`持有至多一个active reservation（PendingPicker或Running）、取消watch与进度channel；面板等待也占用名额，不持有全量记录。
TS `UsageExportHandle`：id:string、cancel():Promise<void>；start可因保存面板取消返回null。
TS `UsageExportScope`：query:UsageQuery、query_identity:string、server_epoch:string、source:'list'|'summary'、read_started:string、read_finished:string。
scope在点击导出时深拷贝；query必须custom，来源是固定列表或summary之一，不能引用可变Ref。
wire的UsageMeta.ResolvedQuery保持原名；客户端分别存summaryResolvedQuery/summaryQueryIdentity及listResolvedQuery/listQueryIdentity/nextCursor，不存在万能resolvedQuery。
导出只使用其独立scope副本；summary或列表手动刷新均不改正在等待面板或运行中的导出范围。

### 账本补充：候选集合与空值（T3/T4/T7共同遵守）

这些定义属于接口契约，不是要求增加独立模块。
记P为最终匹配父集合，M为其匹配单元，T/F/U为派发三态集合，C=T∪U。
所有samples均采用safe nullable整数；实际候选为空时是0，不能以null表示普通空集合。
每个count指标的known_samples是可判定该谓词的候选数，而不是命中数。
Value才是命中计数；unknown_samples=candidate_samples-known_samples，不能用Value推coverage。

| Metric | Value及samples候选定义 |
| --- | --- |
| LogicalRequests | |P|；候选P全已知 |
| Completed/Failed/Cancelled/Interrupted/Inflight | 父status命中数；候选P全已知 |
| RetrySucceeded | 父completed且真实调用≥2；候选completed父；证据不足者不计命中且列unknown |
| RetryUnknown | completed父中无法判定是否调用≥2的数量；候选completed父，unknown分类本身可判定 |
| DispatchConfirmed/False/Unknown | T/F/U大小；候选M，三态分类本身全已知 |
| DispatchCoverage | (T+F)/M；known=T+F、candidate=M、unknown=U |
| AttemptFailed/Cancelled/Interrupted | 相应已确认终态单元数；候选T，status从原记录判定 |
| Input/Output/Cached | C中该字段合格部分和；known=字段安全有效数，candidate=C |
| KnownTokens | Input已知和＋Output已知和；known按P/O都合格单元，candidate=C |
| InputOutputCoverage | P/O都合格单元数/C；即使cache未知也可100% |
| CacheRate | 合格P/C配对的SUM(C)/SUM(P)；known=配对数，candidate=C |
| LogicalElapsed | 合格actual finish-start的均值；candidate=非inflight父 |
| AttemptTTFT/Throughput | spec各自合格值；candidate=已确认派发且非inflight单元 |

Retry谓词可判定：若T≥2则true；若T+U<2则false；否则unknown，不因存在F宣称发生重试。
以上Retry使用完整父的全部单元判断逻辑结果，即使筛选只匹配A；仅消耗/派发/attempt性能限制到M。
因此Provider下Retry仍是“关联请求重试后成功”，不是该Provider独占结果。
KnownTokens仅一个字段有已知样本时仍给部分和并标partial；两个字段都全未知时null。
KnownTokens的input/output各自coverage同时展示，不能只显示联合coverage掩盖已知字段。
所有计数为0但candidate非空且谓词可判定时availability=available，属于真实零值。
合格样本存在但SUM不安全：value=null/numeric_unavailable，保留仍安全的samples。
合格配对P和为0：CacheRate value=null、availability=empty，known_samples仍保留配对数。
性能有候选却无合格样本：value=null、availability=unknown；候选为空则empty。
不能以旧usage_state=complete作为所有Token字段聚合的统一门槛；它仅保留在吞吐资格中。

### 账本补充：时间和分页输入示例（T3/T5/T6）

一个合法custom查询的JSON形状为：

```json
{"time":{"kind":"custom","timezone":"America/New_York","from":"2026-11-01T01:00:00-04:00","to":"2026-11-01T01:00:00-05:00"},"endpoint":{"mode":"all"},"provider":{"mode":"key","key":"a"},"model":{"mode":"all"},"bucket":"hour","sort":"tokens"}
```

示例测试的Core now必须晚于该范围；不能用当前墙钟让future检查偶然通过。
today/7d只给kind/timezone，不允许同时给from/to；custom两边都必需。
page body固定为`{query:<上述对象>,limit:100,cursor:<后续页字符串>}`；首请求省略cursor。
summary与page请求shape不同，在Rust Route/TS fetch适配时不能误包一层query。
ResolvedFrom/To是UTC字符串，但ResolvedQuery.Time的custom边界按同IANA输出正确offset。
hour桶按UTC小时步进再标当地offset，首尾裁剪；day桶用当地日历边界。
自选不足一小时也生成1个裁剪桶；from==to拒绝，不返回貌似空数据成功。
Other的selector模式专用，Excluded集合≤20，必须明确排除Unknown；全已知键都被排除可合法匹配空结果。
query_identity包含完整resolved query，不能从JSON字段顺序或排除键顺序制造不同身份。
错误HTTP映射：shape/time/selector非法400 invalid_request；游标签名/过滤不符400 invalid_cursor。
epoch不符409 usage_cursor_expired；不存在能力404 usage_unsupported；读预算/损坏/超响应503 usage_unavailable。
请求超过8KiB返回413 request_too_large，沿现有认证边界处理401/403，不能主动重试认证失败。
客户端只显示安全错误码与固定文案，不能把Core body原样插到页面或文件名。

### 账本补充：native管理器接口（T6/T8/T9）

ExportStart与ExportEvent均serde `tag="kind", rename_all="snake_case"`，TS采用同名判别字段kind。
ExportStart线上为`{kind:'started',id}`或`{kind:'cancelled'}`；id必须是32位小写hex。
manager随机ID复用现有随机能力：从操作系统读取16字节，以hex编码，不用时间戳或路径哈希。
一个manager最多一个active reservation，包含窗口与Core身份；start在打开面板前加短锁原子占位，重复start立即export_busy。
`ExportIdentity`：window_label:String、core_identity:String（native地址/设置身份，不回传WebView）、server_epoch:String、generation:u64。
`ExportReservation`：id:String、identity:ExportIdentity、scope:UsageExportScope的Rust对应类型、phase:PendingPicker/Running、cancel:watch::Sender<bool>。
native核对传入scope.server_epoch与当前身份，Core身份由native确定而非信任WebView；reservation generation用于防晚回调。
定义安全Code值：export_busy、export_cancelled、export_limit、export_cursor_invalid、export_target_exists、export_target_changed、export_unavailable。
已有Code如Io/Timeout保留；command输出统一safe_code，不输出底层io错误路径。
cancel未知ID返回安全无作用错误，不允许取消另一个窗口任务；重入cancel对同任务幂等。
manager在Running保存JoinHandle；PendingPicker保存本次面板的取消控制及oneshot，不持有任务锁等待面板。
`cancel_all`原子使pending/running generation失效并发取消信号；只在AppKit主线程取消本reservation的sheet，不能取消其它对话框。
新增async `join_cancelled(&self)->Result<(),Code>`供退出协调等待；pending取消也必须收敛而非无限等待用户操作。
新增`invalidate_identity(&self,current:ExportIdentity)->Result<(),Code>`：窗口/Core身份或epoch变化取消旧reservation，普通summary时间变化不是身份变化。
native沿既有control身份/epoch观察与page-load/窗口关闭调用该钩子，不增加全局连接或新轮询；回调进入Running前再次核验当前身份和generation。
main.rs退出协调在异步层等待join，不能阻塞AppKit主线程等待HTTP或文件写入。
进度channel不作为完成证明：文件publish成功后finished事件发送失败仍不得删除已成功文件，但不得给GUI伪确认。
用户再次导出需另选目标；同路径不覆盖，即使上次GUI未收到完成事件。
保存面板取消释放pending占位；页面reload/关闭/身份变化先使其失效，再关闭本sheet。
回调仅能对匹配id/generation的PendingPicker做一次CAS式状态转换；失效、重复、oneshot失败均不能创建文件或启动读取。
旧回调不能释放后来新建reservation；native cancel_all即使UI没有拿到ExportStart.id也覆盖pending。
占位成功即经既有channel发送reserved{id}，UI可在start Promise等待面板时用原usage_export_cancel(id)取消；发送失败即撤销占位，不开面板。
这是既有导出进度channel的事件，不新增IPC路由；正确性仍由native reservation保证，不能依赖UI接收reserved。
CSV test page source通过测试内trait `PageSource`注入，产品实现只调用T6的固定usage_page。
trait方法定义为`fn page(&mut self,q:UsagePageQuery,cancel:watch::Receiver<bool>)->Pin<Box<dyn Future<Output=Result<UsageRequestPage,Code>>+Send+'_>>`。
测试fake与产品adapter均由T8定义；不为测试新增IPC endpoint或允许任意URL。
CsvWriter的字节计数以实际UTF8输出为准，限制写入器在每次Write前checked_add，不能按字符数计64MiB。
publish前错误用Drop清理，publish后不得再用Drop删除最终目标；清理仅对比expected File的dev/ino。
fcntl/fstatat/linkat等操作使用现有libc依赖；不引入另一个文件安全库。

### 附加红测试断言归属（不是额外任务）

- T1 `TestDispatchObservationQueueAndFinalize`补收尾hash不同观测冲突、同内容重试幂等。
- T2 `TestUsageDispatchObservationBoundaries`补第一次true/第二次privacy false组合，父结果失败仍只1次真实调用。
- T3 `TestUsageMetricsPartialAndSafe`补KnownTokens只有P已知、C为零配对、Retry T=1/U=1未知。
- T3 `TestUsageTimeBounds`补from==to、亚毫秒输入拒绝、无效offset以及337桶边界。
- T4 `TestUsageSameUnitAndOtherUnion`补Other和Unknown互斥、同父多个Other组只计1关联请求。
- T4 `TestUsageSummarySingleRead`补写入出现在transaction初次SELECT前则全部看到，之后则全部看不到。
- T5 `TestUsageHTTPGuards`所有恶意shape只改一个合法fixture字段，避免“缺字段也失败”的假阳性。
- T5 `TestUsageContractBounds`用337桶、三榜各22项、最长合法ID和safe边界计数构造响应，检查压缩投影后的完整JSON≤256KiB；意外超限必须修正投影冗余或明确unavailable，不能截断数据。
- T6 `usage_route_allowlist_and_bounds`重复键测试用其余字段合法的完整query，不能仅靠time:{}不合法通过测试。
- T7 `usage summary advance preserves list cursor scope`补首屏→30秒summary前移→loadNext仍用原列表scope/cursor并成功追加。
- T9 `usage export scope stays fixed across summary and list refresh`补启动导出后刷新两视图，传给native的scope.query_identity不变。
- T8 `usage_export_pending_reservation_and_late_picker`补pending期间重复start、cancel_all、旧回调与重复回调，均不得启动孤儿任务或发布文件。
- T8 `usage_export_limits_and_cursor_failure`补100000允许、100001拒绝及metadata/summary字节也计总额。
- T8 `usage_export_parent_swap_and_no_replace`补目标存在symlink、临时名被替换、publish后发送channel失败。
- T9 `usage keyboard and accessible states`补Enter/Space展开、SVG替代表格、非可见页面无新fetch。
- T10 `TestUsageAuthAndOldContracts`补新query失败不让旧snapshot变不可用，不改admission ready。
- T11文档说明明确metadata读取起止不是数据库冻结时间，测试不应断言live页总和恒等于先前卡片。

## Task 1 — 持久三态观测与迁移完整性

**Files:** 修改地图T1现有文件与其四个现有测试；新建`internal/store/migrations/006_dispatch_observation.sql`、`internal/store/dispatch_observation_test.go`。
**Consumes:** 现有`Store.Complete(ctx context.Context,c Completion) error`、`StartAttempt(ctx,AttemptStart) error`、`FinishAttempt(ctx,AttemptOutcome) error`、`FinalizeFailover(ctx,FailoverFinalization)(BindingResult,error)`。
**Produces:** Completion、TurnRequestRecord、AttemptOutcome、AttemptRecord新增`DispatchStarted *bool`；其余公开签名不变。
依赖：无；禁止修改001–005字节。

- [ ] **红测试：** `TestDispatchObservationMigrationV5`、`TestDispatchObservationRecoveryUnknown`、`TestDispatchObservationQueueAndFinalize`。
  在新测试中复用已存在`attemptFixture(t)`、`startedAttempt(in,n,provider)`、`attemptOutcome(in,n,status)`；新增测试helper `boolPtr(v bool)*bool`仅本测试文件定义。
  migration fixture先用既有迁移测试模式构造v5，再升级；逐stage注错验证回滚、NULL旧行、非法2约束拒绝。
  决策性断言（rows来自s.ReadAttempts，err先检查）：
  ```go
  if rows[0].DispatchStarted != nil { t.Fatal("new/recovered attempt must remain unknown") }
  if latestVersion() != 6 { t.Fatal("new migration not registered") }
  ```
  table驱动nil/false/true分别经Complete/FinishAttempt/FinalizeFailover落盘；队列重试不得改变值。
- [ ] **运行红测试：** 仓库根`go test ./internal/store -run TestDispatchObservation -count=1`；预期FAIL：字段/迁移缺失，不是环境错误。
- [ ] **最小存储实现：** 006只ADD COLUMN两表nullable INTEGER，CHECK允许NULL或0/1；每表一个stage。
  migrations.go注册V6列/索引/DDL期望，保留V1–V5校验；将现有V5 ADD COLUMN的authoredDDL拼接逻辑同样用于V6，不能只改expectedColumns。
  schema_hot_switch合法字段解析bool整数，不破坏历史version读取；V6复用V5索引，不新增统计索引作为默认动作。
  turns.go扫描附加字段，requests.go预编译finish SQL与参数同步；attempts.go扫描、outcome写入、最终收尾SQL全部传播。
  completion_queue保持现有值对象所有权；若复制需复制bool值避免可变指针竞争，不添加新的持久等待点。
  FinalizationHash必须纳入新观测，防止不同观测被当同一重试内容；同观测重复收尾幂等。
  recovery保持NULL或原有证据，不凭interrupted写false，不伪造finished；所有列序号和热投影一起验证。
- [ ] **运行绿测试：** 上述命令预期PASS；再`go test ./internal/store -count=1`验证旧schema、queue/TTL、恢复和收尾。
- [ ] **任务审查/记录：** reviewer逐个核对finishRequestSQL所有调用、attempt scan和版本map；记录实际命令/结果，不commit。

## Task 2 — 单派发与failover真实调用证据

**Files:** 修改`internal/app/dispatch.go`、`failover_dispatch.go`；仅必要传播修改`internal/session/failover.go`；新建`internal/app/dispatch_observation_test.go`，定点补现有failover测试。
**Consumes:** T1新增字段；现有`failoverDispatcher(t,enabled,rt,options...)`测试fixture、`session.Router.FinishAttempt(ctx,store.AttemptOutcome) error`。
**Produces:** `completionForRequest(sel *session.RequestSelection,result gateway.RelayResult,dispatchAt *time.Time,finishedAt time.Time)`保持签名；新增观测由调用点显式赋给Completion，不从dispatchAt推导。
保留`attemptOutcome`既有签名，在每个调用结果分支显式赋DispatchStarted；不新增采样timestamp。
依赖：T1。

- [ ] **红测试：** `TestUsageDispatchObservationBoundaries` table覆盖single/failover × Prepare/privacy/NewRequest/precall cancel/transport error/postcall cancel/response。
  复用fake RoundTripper，记录调用计数calls并读取持久结果；测试helper `observedBool(t,*bool,want bool)`在新文件定义，nil即失败。
  ```go
  if calls.Load() != wantCalls { t.Fatal("observation changed network behavior") }
  observedBool(t, got.DispatchStarted, wantCalls > 0)
  ```
  `TestUsageDispatchCrashRemainsUnknown`：已有持久attempt但无outcome时恢复，calls不能增加，观测nil。
  `TestUsageDispatchObservationFinalBarrier`：收尾写失败再metadata重试，不新增发送、不改变绑定最终选择。
- [ ] **运行红测试：** 根`go test ./internal/app -run 'TestUsageDispatch' -count=1`；预期FAIL：当前分支未设置观测。
- [ ] **实现调用边界：** 调用前可确定终止写false；RoundTrip返回后所有响应/错误路径写true，包括nil响应异常、取消。
  为单派发finishRequestFailure赋false，正常finishRequest从实际返回路径赋true；不能对没有调用证据的通用恢复路径默认false。
  failover每个outcome独立；上一次true不复制给下一个未调用attempt；父Completion有attempt时不冒充逐次结果。
  不改RoundTrip顺序、privacy ticket、health观察、TTL或重试资格；不引入网络重试或同步durability barrier。
  构造请求失败用现有seam/受控输入触达，不为测试扩展产品配置接口。
- [ ] **运行绿测试：** 红命令PASS；根`go test ./internal/app ./internal/session ./internal/store -count=1`，再`go test -race ./internal/app ./internal/store -run 'UsageDispatch|DispatchObservation|Failover|Completion' -count=1`。
- [ ] **任务审查/记录：** reviewer列出单派发及failover全部终止分支与观测值；缺分支不能以测试总数代替。保留旧计时行为。

## Task 3 — 查询时间、指标类型与安全数学

**Files:** 新建`internal/store/usage_types.go`、`usage_time.go`、`usage_metrics.go`、对应`usage_time_test.go`/`usage_metrics_test.go`。
**Consumes:** T1记录类型、既有usage complete/partial规范；此任务不修改NormalizeChat。
**Produces:** 类型账本全部store类型；`ResolveUsageQuery(in UsageQuery,now time.Time)(UsageScope,error)`；`LogicalElapsed(r TurnRequestRecord) UsageMetric`。
新增内部`usageUnit{View UsageUnitView; Status string; FinishedAtMS,DurationMS,TTFTMS *int64; Usage CompletionUsage}`；T4投影填写。
`resolveDispatch(observed *bool,upstreamStatus *int64,u CompletionUsage)(*bool,string,error)`；不物化全量历史行，T4使用下述增量器。
`usageAccumulator`提供`addParent(r TurnRequestRecord,matching []usageUnit,all []usageUnit) error`、`metrics() UsageMetrics`；每次add是一父，组内不重复add同父。
all只用于逻辑重试结果判定，matching用于消耗/派发/attempt性能；二者不得在Provider筛选时混用。
依赖：T1类型；不依赖T2运行采集。

- [ ] **红测试：** `TestUsageTimeDST`、`TestUsageTimeBounds`、`TestUsageMetricsPartialAndSafe`、`TestUsageLogicalElapsedNotLegacyDuration`。
  新测试helper `metricInt(t,m UsageMetric,want int64)`校验Value非nil、值相等、整数安全；`sampleCount(t,p *int64,want int64)`校验非nil并相等。
  纽约2026-11-01重复01:30分别-04:00/-05:00有效且不同；2026-03-08 02:30不存在拒绝。
  自选14日历日跨秋季回拨=337h拒绝，未来拒绝，非法IANA拒绝；7d按日历而非168h减法。
  ```go
  r := TurnRequestRecord{StartedAtMS: 1000, FinishedAtMS: ptrI(1800), DurationMS: ptrI(200), Status: "completed"}
  metricInt(t, LogicalElapsed(r), 800)
  r.FinishedAtMS = nil
  r.RecoveredAtMS = ptrI(1900)
  if LogicalElapsed(r).Value != nil { t.Fatal("recovery is not finish") }
  ```
  coverage分子、分母均断言；增加零差、negative、inflight、unsafe timestamp及SUM溢出。
- [ ] **运行红测试：** 根`go test ./internal/store -run 'TestUsage(Time|Metrics|Logical)' -count=1`；预期FAIL：新增类型/函数不存在。
- [ ] **时间实现：** 使用Go time.LoadLocation并嵌入标准time/tzdata确保离线IANA；无外部依赖。
  custom解析带offsetRFC3339并转换回zone比对墙钟与offset；禁止time.Date自动修复不存在小时；输入限制毫秒精度。
  today/7d由Core now计算；默认bucket由调用者明确传，hour/day均实际裁剪，重复小时用instant key。
  跨日使用AddDate而非固定24h；若时区历史某日零点不存在，拒绝该选择而不是隐式挪动。
  规范化Selector排序排除键、拒重复与非法组合，Other不包含Unknown；scope用于后续签名和查询。
- [ ] **数学实现：** 非负计数用checked JSsafe加法，超过max=9007199254740991即该值numeric_unavailable，不能SQLite SUM原始Token。
  Kf仅有效安全字段，未知|C|-Kf；无C输出empty/0，有C全未知unknown/null，部分已知partial和值；计数类Value同样受safe限制。
  DispatchCoverage=(T+F)/(T+F+U)；无单元为empty/null；InputOutputCoverage为P/O均合格单元数/|C|。
  缓存率以成对有效P/C的和计算；TTFT/吞吐按spec资格，累加器保存合格分子/分母，不平均行比率。
  LogicalElapsed仅actual finished-start；终态候选包含仅恢复行，但合格数不含它；旧duration不改。
  observed false+正向证据冲突返回数据错误；历史usage证据要求状态complete/partial且至少一个有效字段（零也有效）。
  正向response证据仅同单元合法100..599 upstream_status；下游status、0或其它非法整数不能推true，损坏证据返回数据异常。
- [ ] **运行绿测试：** 红命令PASS；`go test ./internal/usage ./internal/store -count=1`；固定时区测试不依赖宿主TZ。
- [ ] **任务审查/记录：** 核对每个Metric的Value单位、samples集合和availability；其余层不得重新定义数学公式。

## Task 4 — SQLite一致聚合与实际单元分页

**Files:** 新建`internal/store/usage_query.go`、`usage_query_test.go`、`usage_fixture_test.go`；旧history.go不改语义。
**Consumes:** T3 Scope/Metrics/Unit/Accumulator；现有`scanTurnRequest`、`scanAttempt`、readDB与hotProjection校验。
**Produces:** `(*Store).ReadUsageSummary(ctx context.Context,q UsageScope)(UsageAggregate,error)`；`(*Store).QueryUsageRequests(ctx context.Context,q UsagePageInput)(UsagePage,error)`。
测试fixture `usageFixture(t *testing.T) (*Store,UsageScope)`在usage_fixture_test.go定义：独立TempDir DB、固定UTC范围、A100/B200父、false本地失败、unknown旧父。
fixture复用openTestStore/hotInput/StartTurn/StartAttempt/FinishAttempt/FinalizeFailover，不绕过正式写入；只有损坏/旧记录测试直接SQL。
依赖：T1、T3。

- [ ] **红测试：** `TestUsageRetryAccounting`、`TestUsageSameUnitAndOtherUnion`、`TestUsagePartialAndOverflow`、`TestUsageBudgetNoPartial`、`TestUsageSummarySingleRead`。
  A100/B200用P/O合计定义，另给cache子集；父final=200，总不可500；同Provider重复attempt父只计1。
  ```go
  got, err := s.ReadUsageSummary(context.Background(), scope)
  if err != nil { t.Fatal(err) }
  metricInt(t, got.Metrics.LogicalRequests, 1)
  metricInt(t, got.Metrics.DispatchConfirmed, 2)
  metricInt(t, got.Metrics.KnownTokens, 300)
  ```
  此断言使用fixture仅保留A/B父的scope，其他fixture记录在不同endpoint；测试必须显式过滤该endpoint。
  sameunit用A/model1＋B/model2，A/model2不得匹配；false可关联但不计token，零单元父仅无unitfilter可见。
  >20组有共享父，Other distinct按父并集；Unknown/retired身份不丢；计数跨组不承诺可加。
- [ ] **运行红测试：** 根`go test ./internal/store -run 'TestUsage(Retry|SameUnit|Partial|Budget|Summary)' -count=1`；预期FAIL：查询能力缺失。
- [ ] **读取实现：** 一次read transaction内迭代父＋单元，父时间走已有started索引；参数化父条件与同unit EXISTS筛选。
  每父只保留至多2单元，legacy条件严格匹配spec；非法attempt_count/failover组合返回CodeSchemaMalformed。
  500ms context覆盖事务和全部迭代；每父检查取消，不限制原始行数冒充完整结果。
  summary第一遍得到全局/桶/每维组指标与top20；第二遍同事务聚合Other父并集，避免全量request ID集合。
  为内存有界，每维最多4096个distinct键；超出返回整体unavailable，不截断榜；这是读取资源保护，不改变匹配范围。
  每榜top20 key＋Other＋Unknown；safe计数/Token不可用时该维排名不可用，不将null排序成0。
  page按started_at_ms DESC/request_id ASC，返回limit+1判More；同父的matching数据由同一页read transaction获取。
  单页≤100，inflight不受terminal cap；只按page界限读取，不能复用前端已加载500条。
- [ ] **补实时/隔离测试：** `TestUsagePageLiveRetention`在页间完成/删除请求，验证稳定键不冻结事实；`TestUsageLegacyAndInvalidMetadata`验证无父子重复。
  `TestUsageSummarySingleRead`通过两SQLite连接控制写时机，在首读后提交新attempt，卡/桶/榜均应使用原read snapshot。
  budget用已取消context或受控锁/时钟，不用脆弱wall-time性能断言；4097组应整体失败。
- [ ] **运行绿测试：** 根`go test ./internal/store -run TestUsage -count=1`及`go test -race ./internal/store -run TestUsage -count=1`预期PASS。
- [ ] **任务审查/记录：** 查看query plan是否使用既有时间索引、读取无N+1全历史扫描；超过预算应返回不可用，不临时改统计范围或引入未审查索引迁移。

## Task 5 — v3契约、游标及应用组合

**Files:** 地图T5全部文件；不修改冻结v2或旧history Query定义。
**Consumes:** T4两个Store方法、T3 ResolveUsageQuery；现有`historyForControl`/routingRequest/historyAttempt投影与Handler鉴权框架。
**Produces:** `control.UsageAPI{Summary func(context.Context,store.UsageQuery)(UsageSummary,error); Query func(context.Context,UsagePageQuery)(UsageRequestPage,error)}`。
`control.WithUsage(h http.Handler,api UsageAPI) http.Handler`；`usageForControl(st *store.Store,epoch string,now func()time.Time)(control.UsageAPI,error)`。
契约采用前述类型账本；新错误usage_unsupported、usage_unavailable、usage_cursor_expired、invalid_request、invalid_cursor。
依赖：T3、T4；收集观测的T2可独立完成。

- [ ] **红测试：** `TestUsageHTTPGuards`、`TestUsageCursorLiveAndEpoch`、`TestUsageContractBounds`、`TestUsageOldHistoryUnchanged`。
  control测试复用staticSource/staticSnapshot/testToken/testHost；app测试新helper `usageControlFixture(t) (control.UsageAPI,*store.Store,time.Time)`在usage_control_test.go定义，按现有history_control_test隔离构造。
  ```go
  if response.Code != http.StatusBadRequest { t.Fatal("duplicate query key accepted") }
  if page.Items[0].LogicalElapsedMS == nil || *page.Items[0].LogicalElapsedMS != 800 { t.Fatal("legacy duration reused") }
  ```
  测试分别设置response/page变量，不引用跨包helper；第二条fixture持久start=1000/finish=1800/duration=200。
- [ ] **运行红测试：** 根`go test ./internal/control ./internal/app -run 'TestUsage(HTTP|Cursor|Contract|Old)' -count=1`；预期FAIL：接口不存在。
- [ ] **控制实现：** 新usage.go只接两个精确POST路径；在snapshot.go现有认证/Host/Origin/方法/raw URI分派中注册，不旁路鉴权。
  拒query字符串、尾斜线、编码变体、重复键、未知字段、错误content-type、非法UTF8、空/超8KiB body。
  用既有jsonstrict/configShape模式；先验证再调用服务，过256KiB整份summary失败而非截断。
  page若字节超限可缩小items并从最后实际返回父重签游标；单行仍超界则unavailable，不能丢行继续成功。
  history详情additive父/子观测字段，父不塞RoutingRequest快照；缺值null。history旧filter和duration保持。
- [ ] **组合实现：** serve.go在现history注册旁边注册usageForControl；签名key每Core epoch内生成，不进WebView。
  新游标HMAC域`modelrouter/usage-cursor/v1`，绑定epoch/queryIdentity/首次绝对上界/last started+id；最大2048字节。
  queryIdentity=规范化resolved query JSON的SHA256，含sort/bucket但不含page limit/cursor；Other排除键排序后签。
  将resolved_query传回，GUI/native后续请求必须用它，不重算today；非法cursor400、跨epoch409。
  读起止在每次Store调用外采样；coverage默认unknown、live=true，不能根据最早记录或configured cap设complete。
  Store错误安全映射503 usage_unavailable；401/403由既有边界返回；没有API返回404 usage_unsupported。
- [ ] **OpenAPI落实：** 手动维护v3 schema/路径和nullable/枚举/长度；GoDTO与其一致。
  现有`go test ./internal/control`包含v2内存比对，不使用-update-schema；GUI新类型在T7手写并用契约fixture校验。
- [ ] **运行绿测试：** 根`go test ./internal/control ./internal/app -run 'Usage|History' -count=1`，再`go test ./internal/control -count=1`预期PASS。
- [ ] **任务审查/记录：** 逐字段比对OpenAPI与Go账本，确认旧Core/新GUI不会使用旧数据伪回退；记录bytes/time/cursor负例。

## Task 6 — Rust固定查询与可复用分页传输

**Files:** 修改`apps/gui/src-tauri/src/control.rs`；新建`apps/gui/src-tauri/src/control/usage.rs`（内含测试）。
**Consumes:** T5 wire DTO与路由；现有ControlClient/settings/core_paths/read_token/reqwest client与cancel所有权。
**Produces:** `Route::UsageSummary{query:UsageQuery}`、`Route::UsageQuery{query:UsagePageQuery}`。
新增`ControlClient::usage_page(&self,query:UsagePageQuery,cancel:tokio::sync::watch::Receiver<bool>)->Result<UsageRequestPage,Code>`（async）。
新增内部`usage_request_bytes(&self,route:UsageRoute,cancel:watch::Receiver<bool>)->Result<Vec<u8>,Code>`（async）；UsageRoute仅`Summary(UsageQuery)`/`Query(UsagePageQuery)`两个typed变体。
`usage::parse_query(raw:&str)->Result<UsageQuery,Code>`和`parse_page_query(raw:&str)->Result<UsagePageQuery,Code>`用于native/TS适配边界。
ControlClient新增Clone实现，仅clone既有Arc<Inner>供manager共享；不新建reqwest client、认证状态或controller。
依赖：T5；这两个请求不能创建新的controller/SSE。

- [ ] **红测试：** 模块tests `usage_route_allowlist_and_bounds`、`usage_page_cancel_and_identity`、`usage_decode_null_and_safe_integer`。
  ```rust
  assert!(parse_query(r#"{"time":{},"time":{}}"#).is_err());
  assert!(parse_query(&"x".repeat(8193)).is_err());
  ```
  fakeHTTP响应256KiB+1、5秒策略校验与受控server取消、401/403；不访问真实Core、不输出token。
  超时单测给模块私有请求helper注入短Duration，公开接口固定5秒；不假设当前tokio已启用test-util，不为测试升级依赖。
  typed响应numeric_unavailable允许null；裸unsafe整数、NaN、未知枚举、非法UTF8拒绝。
- [ ] **运行红测试：** `apps/gui/src-tauri`下`cargo test usage_`；预期FAIL：模块/路由未实现。
- [ ] **最小实现：** control.rs Routevalidate与transfer为Usage走同一有界helper；Channel只转发已验证字节，导出直接获得typed page。
  helper仅构造固定loopback路径，读取Rust私有token，复用client，不开放任意URL/header/body文件路径。
  5秒总timeout、8KiB请求、256KiB分块累计上限；取消使用watch，退出即释放response；无重定向/自动重试。
  binding使用当前Core地址/epoch身份；page-load/cancel_all取消归属请求，不允许旧身份续传。
  响应复用T5字段校验；历史详情64KiB路径保持，已有其他路由budget不受新5秒策略影响。
- [ ] **运行绿测试：** `cargo test usage_`、`cargo test`、`cargo clippy -- -D warnings`、`cargo fmt --check`；预期全部PASS。
- [ ] **任务审查/记录：** reviewer确认typed page helper与Channel路径共用鉴权/限额，不出现第二套宽松fetch；不添加依赖。

## Task 7 — TS解码、查询客户端与可见页面状态机

**Files:** 新建`apps/gui/src/control/usage-types.ts`、`usage-decode.ts`、`usage-client.ts`、`src/composables/useUsage.ts`；修改`src/transport/tauri-fetch.ts`、`src/control/history-client.ts`；新建`tests/usage-client.test.ts`、`usage-state.test.ts`。
**Consumes:** T5 wire类型、T6 route枚举；现有FetchSnapshotOptions/FetchLike、AuthError/HttpError、readSnapshotJSON、hasDuplicateJSONKeys、readHistoryDetail。
**Produces:** `decodeUsageSummary(raw:unknown):UsageSummary`、`decodeUsagePage(raw:unknown):UsageRequestPage`、`decodeUsageQuery(raw:unknown):UsageQuery`。
`readUsageSummary(options:FetchSnapshotOptions,query:UsageQuery):Promise<UsageSummary>`；`queryUsageRequests(options:FetchSnapshotOptions,query:UsagePageQuery):Promise<UsageRequestPage>`。
`useUsage(snapshot:Ref<Snapshot|null>,active:Ref<boolean>,fetch:FetchLike):UsageFlow`。
`UsageFlow`暴露filters:Ref<UsageQuery>、summary:ShallowRef<UsageSummary|null>、rows:ShallowRef<UsageRequestRow[]>、detail:ShallowRef<HistoryDetail|null>。
独立summary状态：summaryResolvedQuery:ShallowRef<UsageQuery|null>、summaryQueryIdentity:Ref<string|null>。
独立列表状态：listResolvedQuery:ShallowRef<UsageQuery|null>、listQueryIdentity:Ref<string|null>、nextCursor:Ref<string|null>、listReadStarted:Ref<string|null>、listReadFinished:Ref<string|null>。
新增`captureExportScope():UsageExportScope|null`：优先当前有效列表scope，否则有效summary scope；原子读取完整tuple并深拷贝，无有效scope返回null。
另有phase:Ref<'idle'|'loading'|'ready'|'stale'|'unsupported'|'auth_error'|'error'>、error:Ref<string>、refresh():Promise<void>、loadNext():Promise<void>、openDetail(id:string):Promise<void>、setFilters(query:UsageQuery):void。
依赖：T5/T6稳定；本任务不写Vue展示。

- [ ] **红测试：** `usage strict decode preserves unknown and rejects unsafe values`、`usage scope guards late epoch and filter results`、`usage visible refresh and stale states`、`usage summary advance preserves list cursor scope`。
  使用Vitest fake timers、deferred Promise和测试内mock FetchLike，不启动网络；fixture helper `makeUsageSummary():UsageSummary`、`makeUsagePage():UsageRequestPage`在usage-client.test.ts定义，不供产品调用。
  ```ts
  expect(decoded.metrics.input.value).toBe(100);
  expect(decoded.metrics.cached.value).toBeNull();
  expect(decoded.metrics.cached.availability).toBe('unknown');
  ```
  state测试在自己的fixture中构造同contract；A请求挂起→换filter/epoch→B成功→A返回，B值不变。
  游标测试fixture先返回page1（custom上界t0、identity i0、cursor c0），推进fake timer30秒，summary返回上界t1/identity i1；loadNext的mock只接受原tuple，返回page2。
  决策性断言（page1/page2为本测试typed fixture，pageCalls由mock记录UsagePageQuery）：
  ```ts
  expect(pageCalls.at(-1)?.query).toEqual(page1.resolved_query);
  expect(pageCalls.at(-1)?.cursor).toBe(page1.next_cursor);
  expect(flow.listQueryIdentity.value).toBe(page1.query_identity);
  expect(flow.summaryQueryIdentity.value).toBe(newSummary.query_identity);
  expect(flow.rows.value.map(r => r.request.request_id)).toEqual([...page1.items, ...page2.items].map(r => r.request.request_id));
  ```
- [ ] **运行红测试：** `apps/gui`下`bun x vitest run tests/usage-client.test.ts tests/usage-state.test.ts --maxWorkers=1`；预期FAIL：新模块缺失。
- [ ] **客户端实现：** 新路由只允许精确POST原始路径；在JSON.parse前拒重复key/UTF8大小超限，再typed转换到Rust route。
  响应字段snake_case、samples关系、数组上限337/22/100/2、整数安全、时间/identity必填；nullable不是默认零。
  HistoryDetail观测缺字段兼容null但非法present拒绝；旧history/快照decoder不改用量语义。
- [ ] **状态机实现：** 复用同fetch/controller；active且document可见每30秒summary一次，不叠加在途；filter变更250ms合并后请求。
  原始today/7d筛选用于刷新summary；自动summary响应仅更新summary及其summaryResolvedQuery/summaryQueryIdentity，绝不改变列表rows/scope/cursor。
  首次进入/改筛选时先取summary，捕获该响应的固定query用于列表首屏；首屏成功后原子建立listResolvedQuery/listQueryIdentity/nextCursor及rows。
  loadNext只复制当前列表三元组发请求；响应须与发起时listQueryIdentity、list generation和epoch一致，才可追加并替换nextCursor。
  summary前移后列表仍显示其原范围和读取时间；不能拿summary最新query替换已有游标的query。
  手动“刷新用量”明确同时重开summary与列表：取消旧列表在途、递增list generation、清旧rows/scope/cursor/detail；新summary成功后按其固定范围请求新首屏。
  手动刷新失败不恢复旧游标；同scope旧summary可stale，列表显示未建立，不把旧范围伪装新列表。单纯自动summary失败不清既有列表。
  列表首次读取起止来自首屏meta并固定用于范围标注；后续页可另显示最近页读取时间，但不能覆盖固定scope来源时间。
  captureExportScope优先已有且同epoch/filter generation的列表tuple与首屏读取时间；无列表用有效summary及其读取时间。空列表成功也建立scope，不以rows.length判断。
  query key/epoch/generation三重guard；切scope清summary/rows/detail，取消先前请求；同scope异常保留lastvalue标stale。
  summary generation与list generation分开；筛选/身份/epoch变化清两套query/identity、list时间与cursor，旧首屏/下一页响应均不可重建新scope。
  导出generation独立于这两个读取generation；自动summary及手动刷新不使导出失效，实际筛选编辑/离开页面/身份变化才取消导出reservation或running handle。
  404unsupported停止轮询；401/403清敏感状态并fatal；409清游标要求刷新，不自动拼旧页。
  list最多显示500但loadNext按钮明确限制；所有可见筛选均服务端，不提供第二套本地搜索。
  本机IANA使用Intl.DateTimeFormat().resolvedOptions().timeZone，失败明确UTC；custom输入保留offset，不能hostlocal静默转换DST。
- [ ] **运行绿测试：** 红命令PASS，`bun run check`、`bun run build`预期PASS。
- [ ] **任务审查/记录：** fake timer证明隐藏/离开页面无轮询；晚到、abort、auth、unsupported与true-zero分别有断言。

## Task 8 — 原生安全CSV保存与分页导出

**Files:** 新建`apps/gui/src-tauri/src/usage_export.rs`、`usage_export/csv.rs`、`usage_export/sink.rs`；修改`main.rs`、`error.rs`、`opencode_picker.rs`、`opencode.rs`。
**Consumes:** T6 `ControlClient::usage_page`及UsagePageQuery/UsageRequestPage；现有NSSavePanel sheet模式、opencode Directory/open_at私有路径安全逻辑。
**Produces:** Tauri命令`usage_export_start(app:AppHandle,scope:UsageExportScope,channel:Channel<ExportEvent>,state:State<UsageExportManager>)->Result<ExportStart,Code>`（async）、`usage_export_cancel(id:String,state:State<UsageExportManager>)->Result<(),Code>`。
Rust UsageExportScope与TS账本字段一一对应；新增scope是固定query与已有响应身份/读取时间的交接，不是新Core路由。
`UsageExportManager::new(client:ControlClient)->Self`；`cancel_all(&self)->Result<(),Code>`供page-load/退出清理，不能仅取消UI请求。
`CsvWriter<W:std::io::Write>`：`new(writer:W)->Self`、`metadata(&mut self,meta:&UsageMeta)->Result<(),Code>`、`request(&mut self,row:&UsageRequestRow)->Result<(),Code>`、`finish(&mut self,ended:&str,rows:u64)->Result<(),Code>`。
`ExportSink::create(path:&Path)->Result<Self,Code>`、实现Write、`publish(self)->Result<(),Code>`；Drop只删自己临时文件。
依赖：T6；可与T7并行，control.rs在本阶段仅T8写，T7写TS适配文件，不共享写集。

- [ ] **红测试：** `usage_export_parent_swap_and_no_replace`、`usage_csv_formula_and_controls`、`usage_export_cancel_cleans_owned_temp`、`usage_export_limits_and_cursor_failure`、`usage_export_over_500_live_pages`、`usage_export_pending_reservation_and_late_picker`。
  tempfile::TempDir隔离；fake page source用测试内定义`fixture_page(index:usize)->UsageRequestPage`，7页各100父共700，不绑定前端500。
  ```rust
  assert_eq!(written_rows, 700);
  assert!(bytes.starts_with(&[0xef, 0xbb, 0xbf]));
  assert_eq!(std::fs::read(&existing).unwrap(), b"KEEP");
  ```
  existing预建KEEP，测试publish返回错误；取消后临时文件0且finished事件0。
  pending测试注入可手动完成的picker oneshot：start1停在面板，start2必须立即export_busy且picker打开次数仍1；native cancel_all释放/失效start1，late OK不得读取页或创建文件。
  再开start3后触发start1重复回调，start3 reservation仍有效；关闭/epoch变化覆盖同断言，正常OK只消费一次并只启动一个任务。
  测试内部记录picker_open_count/page_call_count/publish_count；取消场景分别断言1/0/0，不依赖UI busy防并发。
- [ ] **运行红测试：** native目录`cargo test usage_export_`、`cargo test usage_csv_`；预期FAIL：新模块/行为缺失。
- [ ] **保存面板复用：** opencode_picker.rs提取`async fn choose_file(app:&AppHandle,initial:PathBuf,kind:SaveKind,cancel:watch::Receiver<bool>)->Result<Option<PathBuf>,Code>`，SaveKind仅Json/Csv。
  保持现有`pub async fn choose_json_file(app:&AppHandle,initial:PathBuf)->Result<Option<PathBuf>,Code>`签名；内部持有未取消watch sender并await choose_file，原有JSON选择行为不变。
  新增`pub async fn choose_csv_file(app:&AppHandle,initial:PathBuf,cancel:watch::Receiver<bool>)->Result<Option<PathBuf>,Code>`，await choose_file；调用者释放manager锁后await。
  沿run_on_main_thread＋beginSheet＋oneshot.await：AppKit操作在主线程，异步等待在调用方；不在主线程或tokio锁内同步等待，不增加dialog依赖；非macOS显式unsupported。
  cancel只调度关闭本次创建的sheet；回调与取消用一次性sender防重复消费，manager还须核验reservation generation。
  导出start只接typed scope与channel，路径只从原生面板返回；先建pending reservation，用户取消返回Cancelled并释放占位，不创建running任务或文件。
  build.rs debug/release command列表与main.rs两个generate_handler都注册start/cancel；main capability仅给main窗口，不开放其它窗口。
  使用当前tauri_build生成permission文件，不发明单独schema/permission生成CLI；cargo构建副产物须逐项审查。
- [ ] **私有保存实现：** 复用opencode.rs的Directory/open_at路径行走，最小`pub(crate) struct BoundDirectory(Directory)`封装及所需方法，不迁移整个配置写入器。
  暴露`bind_existing(path:&Path)->Result<BoundDirectory,Code>`、`open_exclusive(&self,name:&OsStr)->Result<File,Code>`、`verify_identity(&self)->Result<(),Code>`、`publish_noreplace(&self,temp:&OsStr,target:&OsStr,expected:&File)->Result<(),Code>`、`unlink_owned(&self,name:&OsStr,expected:&File)->Result<(),Code>`。
  这些方法仍在opencode.rs定义，sink复用；不暴露到IPC。沿现有系统/var固定别名处理，拒用户可控symlink组件。
  parent必须已存在；dirfd锚定、O_EXCL/O_NOFOLLOW/0600创建同目录临时文件；写完flush/sync后verify identity。
  发布使用dirfd相对linkat建立目标（存在则失败）再unlink临时名，不用会覆盖目标的rename；目录交换不能写入替换目录。
  发布前后校验路径仍对应绑定目录；交换时失败并仅清理本任务inode；竞态无法锁住外部目录重命名时只保证不写替换目录，不声称控制外部进程。
  文件数、owner、mode与inode检查防冒名删除；既有文件或symlink一律不覆盖。
- [ ] **CSV实现：** UTF8 BOM＋CRLF、固定表头、所有record_type同列数；metadata/request/summary三类。
  固定列：record_type、schema_version、query_json、server_epoch、read_started、read_finished、live、request_id、started_at、status、endpoint、matching_units_json、dispatch_confirmed、dispatch_false、dispatch_unknown、matching_input、matching_output、matching_cached、input_known、output_known、cache_known、token_candidates、logical_elapsed_ms、availability_json、row_count、complete_export。
  schema_version=1；matching_units_json仅公开身份/观测，不含上游URL；本版不导final_response列，避免额外详情读取。
  输入text先拒NUL/C0（除tab/CR/LF）及DEL；允许tab/CR/LF但正确quote，前导空白后首字符为=+-@或首字符为tab/CR/LF则加单引号。
  数字来源typed安全值，不按字符串猜数字；非法UTF8在Rust响应解析前拒绝；null输出空字段（零长度，不是字符串null或一个空格），availability_json保留原因，不输出0。
- [ ] **生命周期实现：** manager最多1个pending/running reservation；opaqueID使用本进程随机私有标识，不含路径；打开面板前占位并复制scope，顺序limit100分页。
  原子预留绑定window/Core identity/generation；不持锁await picker。取消/reload/关闭/epoch变化使pending失效，旧回调不能启动任务、发布文件或释放新reservation。
  首页meta的epoch/queryIdentity必须等于捕获scope.server_epoch/query_identity，后续也必须相同；不能用首页返回的新identity覆盖预期身份。
  scope在整个面板等待和导出期间不随summary/list刷新变化；发现循环cursor/重复requestID失败；有界HashSet最多100000项，不收集所有行。
  120秒覆盖读取和写入（面板选择不计），bytes包括BOM/头/元数据，100000/64MiB任一超限失败；summary写完、publish成功后才发finished。
  cancel watch同时取消page与阻塞写任务；sink文件操作跑spawn_blocking，逐行检查取消；main.rs既有on_page_load/退出处理同时调用manager.cancel_all并等待清理，不把任务留在后台。
  main.rs现有RunEvent::ExitRequested在Core ready_exit原条件满足后仍检查导出join；需清理时prevent_exit并异步join，完成再请求退出。
  原有Core退出确认/停止状态机不改；不能为CSV直接停止Core。CloseRequested隐藏窗口时取消导出，不能仅等Destroyed。
  进程被强杀时不能保证Drop执行：残留仅私有临时文件，不是成功CSV；下次仅在可证明属于本任务且同inode时清理，不能扫描删除任意目录文件。
  401/403、epoch变化、网络/文件错误安全码返回；不回显路径、token、query正文；progress只含rows/bytes。
- [ ] **运行绿测试：** 两个红命令PASS；`cargo test`、`cargo clippy -- -D warnings`、`cargo fmt --check`；复跑opencode已有保存/parent replacement测试。
- [ ] **任务审查/记录：** reviewer核对save取消、dir swap、publish失败后的所有退出路径；真实NSSavePanel体验仍NOT_RUN，需另行opt-in隔离验收。
  `usage_export_cancel_cleans_owned_temp`同时覆盖隐藏窗口、页面reload、正常退出三种取消入口；强杀残留按上述限制记录，不冒称必清理。

## Task 9 — Usage入口、图表排行与复用明细

**Files:** 地图T9全部文件；不启用死Overview/Sessions组件，不改额度/脱敏服务。
**Consumes:** T7 UsageFlow、UsageSummary/UsageRequestRow、readHistoryDetail；T8命令与ExportEvent。
**Produces:** `Usage.vue` props snapshot:Snapshot|null、connected:boolean、active:boolean、fetch:FetchLike；emits navigate:'providers'|'masking'。
`UsageOverview.vue` props summary:UsageSummary|null、phase:UsageFlow['phase']['value']；emits filter:UsageQuery。
`startUsageExport(scope:UsageExportScope,onEvent:(event:ExportEvent)=>void,deps?:TransportDeps):Promise<UsageExportHandle|null>` in transport/usage-export.ts。
同文件定义`cancelUsageExport(id:string,deps?:TransportDeps):Promise<void>`，只调用既有usage_export_cancel；reserved事件提供pending取消ID，最终handle.cancel复用它。
Requests增加可选`usageRows?:UsageRequestRow[]`、`usageTimezone?:string`，已有snapshot必需prop/旧模式行为不变；HistoryRequests增加可选`usageFlow?:UsageFlow`。
依赖：T7/T8；不用新的WebView文件/网络能力。

- [ ] **红测试：** usage-ui.test.ts具名 `usage drills actual provider with matching consumption`、`usage reuse history without local fake filter`、`usage keyboard and accessible states`、`usage export scope stays fixed across summary and list refresh`。
  用Vue Test Utils mount与fake fetch；A/B fixture与真实wire一致。
  ```ts
  expect(wrapper.text()).toContain('筛选内尝试用量');
  expect(wrapper.text()).toContain('逻辑请求耗时（准入至结束）');
  expect(wrapper.text()).not.toContain('全部 Agent');
  ```
  点击A排行后的请求body必须provider={mode:'key',key:'a'}；主列100，详情最终200标明final。
  导出测试先captureExportScope并start，保持picker pending，summary刷新及手动刷新列表；mock native记录的scope是独立副本而非Ref，完成picker后仍使用原identity。
  ```ts
  expect(nativeStarts[0].scope.query_identity).toBe(captured.query_identity);
  expect(nativeStarts[0].scope.query).toEqual(captured.query);
  expect(nativeStarts).toHaveLength(1);
  ```
  captured为测试点击前的UsageExportScope深拷贝，nativeStarts为mock invoke记录的typed参数；再覆盖无列表时取summary、空列表仍优先list。
- [ ] **运行红测试：** GUI目录`bun x vitest run tests/usage-ui.test.ts --maxWorkers=1`；预期FAIL：Usage未挂载。
- [ ] **入口实现：** App当前“运行状态”内部键可保留兼容，但展示名改“用量 Usage”；用Usage替换内联今日表＋HistoryRequests入口，不并排两套统计。
  仅复用现controller/fetch；active绑定页面，tab切换保留filters；额度/脱敏emit导航，不读取它们的数据。
  useUsage仅在Usage根创建一次，HistoryRequests注入时不再创建useRequestHistory轮询器，旧无flow模式仍可用。
- [ ] **展示实现：** 卡片区明确logical结果/重试成功/attempt派发；主SVG趋势图三个指标切换，缺失段/unknown样本提示，不画假0。
  SVG配可读数据表、键盘按钮下钻；Top20/Other/Unknown用服务器selector，不在前端重新分组或算coverage。
  请求表Usage模式关闭原本地query/status filter，所有控件写服务端filters；每行logical主列来自matching metrics，展开复用RequestDecision。
  RequestDecision增加可选matching单位标识与观测提示；final响应/全部attempt/匹配量区分，旧duration标签不改作logical_elapsed。
  数值展示区分empty/unknown/partial/numeric_unavailable/stale；Provider下标题“关联请求数”，已删除ID保留。
  时间控件显式IANA与UTC回退；重复小时offset选择，错误显示Core拒绝原因；不提供30d/All按钮。
- [ ] **导出UI实现：** 点击时只调用一次captureExportScope，优先当前列表scope，无列表才取summary；将独立副本交startUsageExport，未获有效scope不导出。
  显示“导出范围来源：列表/概览”、固定起止及来源读取时间；导出自己的读取起止另记，不能暗示其与来源数据冻结一致。
  summary自动刷新或手动刷新用量不改变已启动导出scope，也不自动再开导出；原生面板取消正常返回，进度可取消；finished才显示成功。
  离开/身份切换取消handle；不保存路径，不从表格rows生成CSV；metadata含live和读取区间提示。
  start未返回时保留reserved.id，离开/实际筛选编辑同样调用cancelUsageExport；已失效UI收到迟到reserved也立即取消该ID，不将其设为当前导出。
  使用现CSS变量和表格横向滚动、可见focus、light/dark、reduced-motion；图表不引新依赖。
- [ ] **运行绿测试：** GUI红命令、`bun run check`、`bun run build`；native导出mock测试不等于真实面板/键盘OS验收。
- [ ] **任务审查/记录：** 独立reviewer检查A筛选无B用量冒充、false关联标签、无重复轮询；UI可访问性保持且错误状态可辨。

## Task 10 — 离线闭环与跨层回归

**Files:** 新建`tests/integration/usage_test.go`、`apps/gui/tests/usage-flow.test.ts`；必要的回归只补上述任务所属测试文件。
**Consumes:** 全部前置接口；现有离线integration fake Core与HTTP fixture，不自行启动默认本机服务。
**Produces:** 无新生产接口；跨层契约及闭环行为证据。
依赖：T2/T5/T9全部完成。

- [ ] **红测试：** `TestUsageEndToEndRetryAndExportRows`、`TestUsageAuthAndOldContracts`、`TestUsageRecoveryNoReplay`；GUI `usage flow >500 export is native and query-bound`。
  integration依照tests/integration/history_usage_test.go现有fixture建隔离Core/fake upstream，不引用未定义公共helper。
  同请求A失败报告100、B成功200，summary1/2/300，筛选A1/1/100，detailfinal200；CSV用相同固定范围的static query页核对。
  时间/retention/unsafe fixture由各层已有tests负责；闭环需包含privacy precall false、transport error true、未知恢复和missingcache。
- [ ] **运行红测试：** 根`go test ./tests/integration -run TestUsage -count=1`；GUI `bun x vitest run tests/usage-flow.test.ts --maxWorkers=1`。
  若前置实现使新测试初次即PASS，记录为回归证据而非虚构红阶段；通过有控制的故障fixture证明测试会拒绝错误行为，不修改生产代码制造失败。
- [ ] **最小集成修复：** 只修复本闭环发现的契约错配，仍由fresh implementer按owner文件处理；改变已批统计语义需停止并升级设计讨论。
  重点对照field optional/null、三个read时间、query identity、Native保存error映射，禁止前端补算“修平”差异。
- [ ] **运行绿测试：** 上述测试PASS；根`go test ./internal/usage ./internal/store ./internal/control ./internal/app ./internal/session -count=1`。
  `go run ./scripts/verify fast`覆盖internal＋纯TUI既有tests；`integration`覆盖离线Core故障/安全；不得运行live。
  `go run ./scripts/verify race`覆盖internal/integration并发；`platform`覆盖Go权限/平台，不能冒称nativeUI验收。
- [ ] **任务审查/记录：** 汇总每条新验收的真实结果/NOT_RUN；保留frozen TUI文件字节不变证据；不把旧历史报告升级为本次PASS。

## Task 11 — 使用文档、回退说明与整体验证交接

**Files:** 修改`README.md`、`api/README.md`、`apps/gui/README.md`；不改历史evidence，不新增实施外的文档体系。
**Consumes:** 已验证的T1–T10行为与命令结果；spec范围和已知限制。
**Produces:** 当前用户/API/GUI文档与真实验证记录摘要；无新接口。
依赖：T10；本任务也是implementer职责，不因“文档”升级general。

- [ ] **先列失败断言：** 对照当前README/API/GUI内容查找尚未描述的Usage实际归属、DB006、logical_elapsed、liveCSV及限额；记录缺项文件段落。
  此处文档红检查预期为缺少新功能说明，不伪造自动测试名称或业务FAIL。
- [ ] **更新最小文档：** 明确actualtransport不是vendor扣费，Provider关联请求不可加和，false/unknown/partial与coverage样本，端到端计时来源。
  DB006新增nullable观测，回退需停止态whole backup；不提供当前会话操作真实备份/迁移的命令。
  记录IANA/DST14×24h限制、337桶/20榜、unknown历史完整性、CSV100000/64MiB/120秒与不冻结语义。
  GUI说明旧Coreunsupported、只可见轮询、安全原生保存取消，不把测试构建称原生体验验收。
- [ ] **文档绿检查：** 本地链接全部可达、无占位、`git diff --check`；新增未跟踪文件用`git diff --no-index --check /dev/null <file>`，无输出code1是正常差异。
- [ ] **最终检查命令：** 根复核T10的focused/fast/integration/race/platform；GUI目录`bun run check`、`bun run build`。
  native目录`cargo test`、`cargo clippy -- -D warnings`、`cargo fmt --check`；没有根`bun run check`、不编造schema生成命令、不执行`go test ./...`。
  若工具链缺失，明确NOT_RUN与原因，不安装/升级工具以越过授权。
- [ ] **独立整体审查：** reviewer核对spec全部章节、采集写入边界、API资源、安全文件发布与UI语义；material findings由fresh implementer修复并重验。
- [ ] **交付记录：** 报告修改文件、实际检查、限制及nativeOS opt-in仍未测项；不commit/push/merge/install，不操作用户服务。

## Spec覆盖与具名验收映射

| spec章节/验收 | Owner / tests |
| --- | --- |
| §1授权、§2范围、§12评审边界 | Global Constraints、T11文档与整体review |
| §3当前源码与差量 | 文件地图、T1/T5/T9，无重建ledger |
| §4实际归属、父子去重、sameunit | T4 TestUsageRetryAccounting / TestUsageSameUnitAndOtherUnion |
| §5新字段、单派发、旧证据、迁移 | T1 TestDispatchObservationMigrationV5 / RecoveryUnknown；T2 TestUsageDispatchObservationBoundaries |
| §6字段覆盖、零/未知/溢出 | T3 TestUsageMetricsPartialAndSafe；T4 TestUsagePartialAndOverflow；T7 strict decode |
| §6.2真实finished-start与历史计时 | T3 TestUsageLogicalElapsedNotLegacyDuration；T5 ContractBounds；T9标签测试 |
| §7跨日DST/未来/查询上限 | T3 TestUsageTimeDST / TimeBounds；T7可见时区及错误状态 |
| §7清理覆盖、inflight无cap保证 | T4 TestUsageBudgetNoPartial / PageLiveRetention；T5 coverage默认unknown |
| §8入口/下钻/三榜/未知状态 | T9 usage drills actual provider / reuse history / keyboard states |
| §8刷新/取消/旧scope/unsupported | T7 usage scope guards late epoch and filter results / visible refresh and stale states / summary advance preserves list cursor scope |
| §9预算/鉴权/旧契约/一致读 | T4 SummarySingleRead；T5 HTTPGuards / ContractBounds / OldHistoryUnchanged；T6 allowlist |
| §10 >500导出/live/cursor | T8 usage_export_over_500_live_pages / limits_and_cursor_failure；T10 GUI native export |
| §10取消/注入/原生路径安全 | T8 parent_swap_and_no_replace / cancel_cleans_owned_temp / csv_formula_and_controls / pending_reservation_and_late_picker |
| §10固定导出scope与异步面板 | T9 usage export scope stays fixed across summary and list refresh；T8 pending reservation / async picker取消与重复回调 |
| §11 A100/B200静态对账 | T4 RetryAccounting；T10 EndToEndRetryAndExportRows |
| §11零派发/错误/恢复不重放 | T2 Boundaries / CrashRemainsUnknown / FinalBarrier；T10 RecoveryNoReplay |
| §11旧Provider/模型/Other | T4 SameUnitAndOtherUnion / LegacyAndInvalidMetadata |
| §11性能资格/空结束/兼容 | T3 MetricsPartialAndSafe / LogicalElapsedNotLegacyDuration；T9明确历史计时 |
| §11冻结TUI/单controller/权限 | T5 OldHistoryUnchanged、T6路由、T7计时器、T10 AuthAndOldContracts、T11全检 |

## 自审与执行交接

- 类型/方法账本先定义后使用，store不import control，control显式映射现有RoutingRequest。
- 五个Review Focus都有owner与具名测试；无将CSV、DST、unknown或证据边界留给实现者猜测的空项。
- 每个实现任务包含红测试、命令、最小策略、绿验证与review；T10允许真实回归初次PASS，T11为文档检查而非假TDD。
- 本计划只规定未来动作；新功能所有命令当前NOT_RUN，静态链接/空白检查不构成功能验收。
- `Spec §12`保留原评审门说明；本次仅按授权更新spec第6行状态，其余正文不改。

请先评审本计划，再选择执行方式：

1. **推荐：逐任务fresh implementer＋独立reviewer**，每任务门通过才进入后续，最后整体审查。
2. **集中执行后整体审查**：仍由implementer按依赖完成任务，集中安排独立reviewer；不是主控自行写代码。

推荐方式1：采集证据、SQLite population、Rust安全保存和Vue呈现存在跨层契约，早发现错误更便宜。
只有收到计划review通过和执行方式选择后，才用using-git-worktrees准备以选定基线为源的隔离执行环境。
不得从旧main默认分叉，不夹带BrandLogo改动；只移交经批准spec/plan，保留原工作树内容。
任务普通实现/测试/文档/整改都交implementer；仅有具体IMPLEMENTER_BLOCKED证据才考虑升级执行代理。
此计划不授权提交、推送、合并、安装、启动服务、真实迁移或native用户环境验收。
