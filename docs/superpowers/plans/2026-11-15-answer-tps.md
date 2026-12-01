# 回答文本 TPS 第一版实施计划（试用）

## 目标与完成标准
- 保留既有 TPS，新增避开隐藏推理 token 虚高的回答文本 TPS；缺证据显示未知，不制造可比性。
- 新记录保存 reasoning 计数和必要首正文时间；旧记录缺字段不反推、不回填、不覆盖。
- 完成指采集认证、持久化、同源聚合、v3 契约和现有速度位置展示贯通，必要短离线测试通过。
- 本文已合入 thinker 明确裁定，无待决产品取舍；本轮仅修订本文，不实现、不迁移、不安装、不发布。

## 基线、边界与假设
- 2026-11-15 复核 HEAD `71d73b4b0ed56b314937dcc6707c226bfbe8ea64`，分支 `feat/gui-live-session-counts`。
- 已有源码修改：`apps/gui/src/components/ProviderQuotaSummary.vue`、`apps/gui/src/quotapure.ts`；不得触碰。
- 已有测试修改：`apps/gui/tests/{live-routing,provider-list,quotapure}.test.ts`；不得覆盖、回退或顺手格式化。
- 已有其他计划：`2026-11-14-openai-rate-limit-observation.md`、`2026-11-15-model-instance-routing-refactor.md`；不得修改。
- 实施开始时重读 status；新验收用专用 `answer-tps` 测试文件，不与已有 dirty 测试混写。
- 不改路由排序、故障回退、容量 TPS 限额、TTL、隐私内容处理、协议线缆输出或既有 usage 三计数口径。
- 不做 Magpie burst 过滤、100-token 门槛、测速 benchmark、p50/p95、排名、新日历指标、CSV 扩展或依赖升级。
- 新指标在现有速度位置并列展示并标“试用”；旧速度仍可直接查看，不新增页面。
- 原始记录仍受既有保留策略约束；不扩展日历归档，不恢复已删除历史。
- 假设上游所报计数正确；本版仅认证计数来源和交付窗口，不验证服务商账本或实际模型，宁可低覆盖也不估算。

## 已复核接口与既有语义
- `internal/protocol/usage.go:156–224` 已读 Chat/Responses reasoning，Gemini 输出为 candidates+thoughts；Anthropic/Ollama 无独立 reasoning 计数读取。
- `internal/usage/{usage,native,normalize}.go` 的 Usage/NormalizeNative/MergeNative/NormalizeChat 尚未保留 reasoning；MergeNative 保留跨帧旧计数，invalid 为 sticky。
- `internal/store/requests.go` 的 Completion/CompletionUsage、`attempts.go` 的 AttemptOutcome/AttemptRecord 是写入边界。
- FirstSemanticAt 包含正文、可见推理和工具名/参数；工具-only 仍有旧 TTFT，不得误判为“无 TTFT”。
- `relay.go`/`native_stream.go` 在下游 write/flush 成功后记语义时间；Gemini/Ollama 编码器可把工具输出缓冲到 End。
- 旧 TPS 为 `1000*ΣOutputTokens/Σ(DurationMS-TTFTMS)`；成功、完整三计数、输出>0、窗口至少200ms；不平均逐行速率。
- `route_stats.go:94–108` 去掉有 attempts 的父行再 UNION attempts；概览按 dispatch unit，livepure.requestMetrics 按 recent_requests 父行。
- `dispatch.go:236–267` 投影父行；`failover_dispatch.go:117–139` 投影 attempt，`:235–240` 又改写父行 result 起止时间。
- 父行旧 duration/TTFT 扣 privacyPreparation，attempt 不扣；这些旧坐标和统计语义均保持不变。
- DB 当前010；migrations.go 有 checksum/版本化列索引及 authored DDL，schema_hot_switch.go 精确核对实际 DDL；finalization 对 JSON 做摘要。

## 已定稿认证与时间规则
- 仅认证单回答文本流，可伴 reasoning；任意工具/非文本/无法归属的多分支输出均令新 TPS 未知。
- 分类同时看转换前完整响应与实际交付，不只看转换后剩余 EventText；工具先于/晚于正文、空工具片段均不得漏判。
- 普通 JSON 正文仍是文本，不因内容格式失格；不扩大或改名为“非推理输出 TPS”。
- reasoning 缺失/null 不等于0；只有明确报告0才存0，不从没看到 thinking、模型名或本地 tokenize 推断。
- Anthropic/Ollama 或其他无独立 reasoning 计数的响应保留旧用量和已观测首正文时间，新 TPS 未知。
- 新增 reasoning 边界检查只影响新指标；既有协议解析非法计数使旧 usage invalid 的行为保持，不清洗、不放宽。
- MergeNative 继续按原规则跨帧保留计数；新指标必须在 merge 前独立认证每次 usage 的原始 output/reasoning 对，不能从合并结果推断同源。
- 最后一次报告有效 output 的 usage 必须同次提供有效 reasoning（含明确0，且0<=reasoning<=output），才有计数认证。
- 后续无计数帧（含 DONE）不撤销认证；后续 output-only 或 output+缺失/非法 reasoning 撤销，之后完整有效计数对可重新认证。
- 若最后 output 的认证对与最终落库计数不一致，仍令窗口NULL，避免后续 reasoning-only 合并造成另一种混源。
- 认证状态仅内存且逐 attempt 重置；计数失格令 answer_generation_ms 为NULL，不新增认证列，不改变原跨帧计数保留行为。
- `FirstTextAt *time.Time` 只在首次非空正文成功 write/flush 后设置；role、reasoning、tool、usage、空串不触发。
- `AnswerGenerationMS *int64` 在 relay 返回前按原始 `relay.FinishedAt.Sub(FirstTextAt)` 单调时间差冻结，早于父级起止时间改写。
- 不用持久化父 FinishedAt、旧 duration-TTFT 或绝对毫秒相减重算新窗口；父行与末 attempt 复制同一冻结事实，不减 privacyPreparation。
- 指标定义为“交付窗口平均速率，含尾帧/转发耗时”，也含正文开始后的 reasoning 交错；不是纯 decode，不含后续持久化/连接关闭。
- nonstream、reasoning-only、工具-only/mixed、影响正文时序的隐私/编码缓冲、不能证明无损交付的转换均令新 TPS 未知。
- 隐私开关本身不排除；不能证明未改变正文时序时保持NULL，不为提高覆盖率改造协议或缓冲器。
- 仅当计数同源、单回答文本分类、真实流交付和正常完成都已认证才保留窗口；首正文时间可独立保留。

## 数据与统计契约
- request_records/request_attempts 各只增加三个 nullable INTEGER 列：reasoning_tokens、first_text_at_ms、answer_generation_ms；不存 firstReasoning 或额外 eligibility 列。
- usage.Usage/store.CompletionUsage 新增 `ReasoningTokens *int64`；原三计数决定旧 UsageState 的规则不变。
- Completion/AttemptOutcome/TurnRequestRecord/AttemptRecord 新增 `FirstTextAtMS, AnswerGenerationMS *int64`；两个 record 另带 ReasoningTokens。
- CompletionUsage.ReasoningTokens 及 Completion/AttemptOutcome 新时间字段使用 `json:",omitempty"`；nil 精确保留旧 finalization 字节，新记录的新值参与幂等比较。
- 新样本还要求原有成功/完整 usage 条件、0<=reasoning<=output、output-reasoning>0、认证窗口>=200ms；199ms不合格，200ms合格。
- 新聚合公式为 `1000*Σ(output-reasoning)/Σ(answer_generation_ms)`，分子分母来自同一合格 unit；不增加 token 下限。
- `UsageMetrics.AnswerThroughput` 对应 `answer_throughput: UsageMetric`，复用 value/availability/known_samples/candidate_samples/unknown_samples 与安全整数/溢出行为。
- 概览候选集沿用旧 performanceCandidate；新指标不合格计 unknown，不改旧 Throughput 的候选集、样本或计数。
- RouteStats 的 `AnswerSpeedRequests, AnswerSpeedOutputTokens, AnswerGenerationMS` 分别对应 `answer_speed_requests, answer_speed_output_tokens, answer_generation_ms` 可加总字段。
- RouteStats.AnswerGenerationMS 是合格窗口总和；请求/attempt 的同名字段是单次窗口；无合格样本可累加为0，但显示须因 answer_speed_requests=0 而未知。
- v3 请求 `usage.reasoning_tokens`、请求/attempt `first_text_at_ms, answer_generation_ms`、attempt `reasoning_tokens` 均为 optional nullable 安全整数。
- GUI 对旧 Core 缺字段归一为未知；route additive 三字段整体缺失为未支持，不造已知样本；部分缺失或畸形字段仍拒绝。
- attempt reasoning 独立可空，不改既有全尝试三计数 known 判定，不加全尝试 reasoning 总计。
- SQL 沿用父/attempt 去重，仅追加新聚合资格，不改旧统计；父会话小计仍标“最近父请求”，不冒充所有 attempt 服务统计。

## 迁移与授权边界
- 011 只 ADD nullable 列，无默认0、无历史 UPDATE、无表重建；不改001–010，保留 checksum、staged transaction 与 fail-closed。
- 同步版本化 expected columns/indexes/authored DDL 与行校验；旧行新列保持NULL，原始计数、时间、attempts、日历、摘要不改写。
- 旧二进制仍拒绝 schema011；现有机制无 downmigration，备份恢复不等于无损回滚，会失去备份后的新写入。
- 将来仅代码开发及 tempDB 测试无需再次确认产品取舍，但本轮授权仍仅为修订计划。
- 真实库升级必须由用户明确授权并限定目标库及操作范围；备份/停机恢复安排不能替代该授权。
- 若启动程序会自动升级真实数据库，未获该范围授权不得启动；本轮跳过真实升级、安装、付费请求及发布，发布也不在当前授权内。

## 五个实施包及依赖
- 包是交接范围，不是一次大改或逐包审批要求；包内按下面关注点顺序推进，保持小而可审阅，生命周期与持久化安全分别检查。
- 顺序建议：采集认证与存储迁移可并行 → 契约 → 投影聚合 → GUI展示；不为并行另拆任务。
- 采集认证只拥有 internal/usage 与 internal/gateway；存储迁移只拥有下列 store 写入/schema 文件，二者无共享文件。
- 契约包拥有 `internal/store/usage_types.go` 的公共metric声明及Go/GUI DTO；投影包拥有usage_query/usage_metrics/route_stats及app投影，不与契约包共享文件。
- 契约依赖存储写入类型，按本文固定字段声明新metric/route字段；投影依赖采集、存储和契约。包3/包4不互为前置，不安排并行竞争公共类型。
- GUI展示在新契约、投影完成后执行；测试文件按下列归属，不改已有 dirty 测试，不安排包内竞争写。

### 包1 — 采集认证
- 接口/计数：`internal/usage/{usage.go,native.go,normalize.go}` 贯通 ReasoningTokens；NormalizeNative/MergeNative/NormalizeChat 保留已知0、缺失和原跨帧规则。
- Chat 认证：`internal/gateway/relay.go`、新增 `answer_timing.go`、必要时 `privacy_restore.go`；observeNativeUsage 在 merge 前读取原始计数对，独立认证且不持久化状态。
- RelayResult 提供 FirstTextAt/AnswerGenerationMS；正文/全响应分类在现有成功交付点观察，原始 FinishedAt 确定后冻结窗口，不改 FirstSemanticAt、回调或业务成功。
- native/转换：`internal/gateway/{native_stream.go,native_relay.go,native_restore.go}` 区分 EventText/Thinking/tool，结合转换前响应分类；缓存输出真正 write/flush 后才记首正文。
- 验收 `TestAnswerTPSUsageReasoning`：五协议、missing/null/0、merge、非法/超大值、reasoning>output；新增检查不影响旧三计数，既有 invalid 行为保留。
- 验收 `TestAnswerTPSUsageSameObservation`：early reasoning90 + later output1000无reasoning，合并计数可保留但窗口NULL，绝不以910作为合格分子；output-only 撤销及有效同次计数对重新认证。
- 同源测试另含有效计数对后无计数/DONE保留认证、final output+reasoning0有效、reasoning-only改动最终计数不产生混源窗口、attempt间不复用认证。
- 验收 `TestAnswerTPSChatTiming`：reasoning→text、text→tool、tool→text、空工具、多分支、普通JSON文本、nonstream、空帧、写/flush失败、取消、隐私缓冲。
- 验收 `TestAnswerTPSNativeTiming`：五协议及转换前工具/多分支不能被转换后文本掩盖、Gemini/Ollama缓冲、reasoning-only/tool-only/mixed、nonstream、取消/flush失败；旧TTFT/tool回调不变。

### 包2 — 存储迁移
- schema：新增 `internal/store/migrations/011_answer_tps.sql`，修改 `migrations.go, schema_hot_switch.go`；两表三列及非负整数约束，登记版本表/DDL/字段校验。
- 父行/队列：`internal/store/{requests.go,turns.go,completion_queue.go}` 扩展类型、finishRequestSQL/参数、scanner；保持 inflight→terminal 屏障，队列脱离新增指针。
- attempt/finalization：`internal/store/attempts.go` 扩展写入、扫描、父行SQL参数与相等重试比较；nil omitempty，不把新字段从新记录摘要/幂等比较排除。
- 验收 `TestAnswerTPSMigration`（专用 answer_tps_migration_test.go）：按原010迁移构造合成fixture，升级后旧投影/attempts/日历/摘要不变、新列全NULL；各stage/ledger故障原子回滚、重开幂等、外来/较新schema拒绝。
- 只更新既有测试中“当前版本=10”的断言，不改历史版本fixture或已应用SQL；临时库升级不接触真实用户库。
- 验收 `TestAnswerTPSRequestPersistence`：null/0/正值往返、非法负值拒绝、调用者变更指针不改排队事实、旧终态不覆盖。
- 验收 `TestAnswerTPSAttemptFinalization`：pre-011 payload摘要字节精确回归、同新值幂等/不同新值冲突、两次attempt不串数据、父/末attempt同事务。

### 包3 — 投影聚合
- 依赖包1/包2/包4已完成的类型与Go DTO；不修改包4拥有的usage_types.go或验证/预算文件。
- dispatch：`internal/app/{dispatch.go,failover_dispatch.go}` 的 completionForRequest/attemptOutcome 复制计数、首正文和冻结窗口；本地错误不得借用前attempt的新时间。
- unit/metric：`internal/store/{usage_query.go,usage_metrics.go}` 的 attemptUsageUnit/兼容父unit携带新值，填充 AnswerThroughput；认证窗口NULL不能由计数非NULL补救。
- route：`internal/store/route_stats.go` 扩展两条dispatch source、资格与SQL/scanner，保留无attempt快路径/UNION去重与所有旧speed条件。
- 对外投影/克隆：`internal/app/{history_control.go,routing_snapshot.go,snapshot.go}` 贯通 routingRequest/historyAttempt/route_stats 并克隆新增指针。
- 验收 `TestAnswerTPSPrivacyFailoverCoordinates`：隐私准备/两次attempt/晚finalization不改变冻结窗口，父旧duration/TTFT与attempt坐标不变，不用持久化父FinishedAt重算。
- 验收 `TestAnswerTPSThroughput`：output1000/reasoning900/新旧窗口各1000ms，新100、旧1000 tok/s；已知0/未知、199/200ms、工具/无正文排除、重试筛选、安全整数/总和溢出。
- 加权回归：合格非推理token各100、窗口1000/3000ms，合计50 tok/s而非66.67；旧Throughput值及覆盖率不变；跨帧失格窗口NULL不参与分子分母。
- 验收 `TestAnswerTPSRouteStats`：快路径/UNION同义、父行不重计、tool/未知排除、provider/model先加总后除。
- 验收 `TestAnswerTPSProjection`：历史/usage行/快照同记录一致，父/attempt区分，超JS安全整数变未知不舍入；各合成记录都验证新旧指标。

### 包4 — 契约
- 依赖包2写入类型，可与包1尚未完成的采集工作并行；按已定稿字段声明契约，无需等待包3实现。
- 公共metric：`internal/store/usage_types.go` 增加 UsageMetrics.AnswerThroughput；RouteStats的store类型由包3实现，Go/GUI契约按本文同名字段对齐。
- Go：`internal/control/{dto.go,decode_metadata.go,history.go}`；OpenAPI：`api/control.openapi.yaml`，同步请求/usage/attempt/route新增字段和新metric。
- 验证/预算：`internal/app/{routing_snapshot_validation.go,snapshot_budget.go}` 扩展最坏快照和校验；保持512KiB snapshot及既有history/usage响应界限，不抬上限。
- GUI解码：`apps/gui/src/control/api/{schema.d.ts,decode.ts}`、`control/history-client.ts`、`control/{usage-types.ts,usage-decode.ts}`（后两组均相对 apps/gui/src/）。
- 新GUI兼容旧payload：缺字段为未知metric/null，available/partial/unknown/empty/numeric_unavailable及样本数保持，不将缺失归0，不损坏旧throughput。
- 验收 `TestAnswerTPSControlContract` 及现有schema对照、Snapshot.*(Budget|Capacity|Bounds)：旧字段不变，缺失/null/0/非法类型、安全整数、无新路由和敏感信息泄漏。
- 专用 `apps/gui/tests/answer-tps-contract.test.ts` 覆盖请求/attempt/route/usage新旧payload和上述availability；复核 `apps/gui/src-tauri/src/control.rs` 既有透传，未有必要不改Rust边界。

### 包5 — GUI展示
- 依赖包3/包4；实时/请求文件：`apps/gui/src/{livepure.ts,pages/LiveRouting.vue,pages/Requests.vue}`。
- 保持 `.tps` 旧含义，新增 `.answerTps`；并列“回答文本 TPS（试用）”，父小计与route_stats各按自身样本加权。
- usage/详情文件：`apps/gui/src/{components/UsageOverview.vue,control/usage-display.ts,components/RequestDecision.vue}`；并列独立样本，详情显示reasoning与首正文时间，不改总输出token或排名。
- 文案明确“交付窗口平均速率，含尾帧/转发耗时”，不是纯decode；工具/计数不合格/未知不显示0，旧速度明确包含reasoning。
- 专用 `apps/gui/tests/{answer-tps-display,answer-tps-usage-display}.test.ts` 验收旧值可见、tool-only旧TTFT不丢、未知非0、200ms边界、加权合并、独立样本及窄窗口可读。

## 必要短验证与交接
- 实施阶段只做一轮最终review，重点为计数同源、交付因果、旧摘要/旧值兼容及迁移安全；不要求逐包commit/review或发布。
- 本轮只做文档检查；此前Go PASS为历史证据，下列为未来实现验收命令，本轮均未运行。
- 不加长周期调研、性能实测或长验证前置任务；若未来必要验证预计>15min，须另向用户问一次“落地和验证同时进行 / 先验证再落地”，未询问不视为已获并行授权。
- 下列命令在 model-router/ 执行，GUI子命令自行进入 apps/gui；测试仅用隔离tempDB/合成凭据/本地fake upstream，不启动会升级真实库的程序。
- 每包须实际新增对应 TestAnswerTPS 前缀测试；无匹配/工具缺失记NOT_RUN，不得当PASS，不能以旧回归测试通过冒充新验收通过。
```sh
go test ./internal/usage ./internal/store -run 'TestRouteStatsUsageAndSpeedFilters|TestRouteStatsTupleGroupingAndAdditiveCounts|Test.*(Throughput|Reasoning)|TestAnswerTPS' -count=1 -v
go test ./internal/gateway ./internal/app ./internal/control -run 'TestAnswerTPS|Test.*(FirstSemantic|PrivacyFailoverTiming|Snapshot.*(Budget|Capacity|Bounds))' -count=1 -v
go test -race ./internal/gateway ./internal/app ./internal/store -run '^TestAnswerTPS' -count=1
(cd apps/gui && bun run check)
```
- 合成迁移覆盖schema完整性/interrupted-write，定向race覆盖新队列及交付时序；实际时长若超出短验证预算，先按上一规则询问，不扩成未授权长任务。
- 交接仅报告改动、实跑命令/结果、NOT_RUN和真实升级未授权等限制；不生成独立spec/验收报告，不实施真实迁移、安装或发布。
