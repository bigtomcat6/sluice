# Usage Overview / Requests 功能设计

> **实施状态（2026-10-31）：** 已按本批准设计离线实施并通过独立审查与自动验证；用户明确跳过原生/人工验收。以下原始设计文本保持批准时内容不变。

## 1. 状态、授权与基线

- 日期：2026-10-30。
- 状态：聊天功能设计及本书面 spec 已获用户批准；实施计划待评审，尚未授权实施。
- 源码基线：`model-router-privacy-integration @7e72c7e`。
- 批准包含必要的三态派发观测字段，不仅是只读界面整理。
- 本文件不是实施计划，不代表功能已交付，不授权实施、提交、安装或真实数据迁移。
- 既有 package 测试结果不能证明本设计或 GUI 验收通过；新功能验证均为 NOT_RUN。
- 本次只新增本文件；现有三项 BrandLogo 工作区改动不属于本设计。

## 2. 目标与范围

目标是在现有请求记录上提供可信、可下钻的 Usage，而不是复制 Magpie 架构。
仅统计经过本 Router 并被记录的流量，不宣称覆盖全部 Agent 或厂商账单。

首版包含：

- 独立“用量 Usage”入口，Overview 与 Requests 两个 tab。
- 逻辑请求结果、重试成功、派发、已知 Token、缓存率与性能。
- 一张主趋势图，Provider、模型、路由三个排行。
- 一致的时间、筛选、下钻，以及全部匹配保留请求的 CSV 导出。
- 对未知、部分已知、历史缺口、读取时间和资源限制的明确表达。

不包含费用、Sessions、Context、reasoning/cache-write 独立统计或占位卡。
不包含 Agent 本地日志、插件、OTLP、CLI/TUI 扩展、长期汇总、30 天、All、53 周热图。
额度与脱敏维持既有入口，Usage 仅跳转，不新增重复轮询。
不改变路由、failover、隐私处理、会话 TTL 或原始明细保留策略。

## 3. 当前事实与设计差量

以下链接均指本 checkout，函数名用于定位；不是其他工作树的能力声明。

| 当前证据 | 事实及本设计责任 |
| --- | --- |
| [README](../../../README.md)，历史记录与目录辅助导入 | 已有真实分页历史和决策解释；不是新建 ledger |
| [API README](../../../api/README.md)，历史扩展与 Controlled failover、147–151 行 | Core/GUI v3、TUI v2 冻结；snapshot 仍限 512 KiB；既有逻辑 duration/TTFT 剔除隐私准备时间 |
| [GUI README](../../../apps/gui/README.md)，订阅额度 | 额度独立读取，不等于推理成本 |
| [attempts.go](../../../internal/store/attempts.go)，AttemptStart / AttemptOutcome / StartAttempt（16–51、96–122 行） | attempt 先创建，当前没有逐 attempt 的真实调用证据字段 |
| [failover_dispatch.go](../../../internal/app/failover_dispatch.go)，BeginAttempt 至 RoundTrip（167–295 行） | Prepare、隐私、取消、NewRequest 均可能在调用前失败；dispatchAt 也不足以证明调用 |
| [dispatch.go](../../../internal/app/dispatch.go)，dispatchRequestSelection / finishRequest / completionForRequest | 非 failover 单派发路径也必须获得观测；既有 duration 来自 Relay 时间差，不等于父记录准入至结束 |
| [normalize.go](../../../internal/usage/normalize.go)，NormalizeChat（24–64 行） | 输入含缓存；缺失字段与零不同，usage 有 partial 状态 |
| [route_stats.go](../../../internal/store/route_stats.go)，routeStatsQuery / dispatchRowsSource（92–108 行） | 已有 attempts UNION legacy 与合格样本求和思路；不是新的真实派发证据 |
| [retention.go](../../../internal/store/retention.go)，RunRetention（8–16 行） | 14 天、50000 终态、1000 条分批；inflight 不清理 |
| [control/history.go](../../../internal/control/history.go)，HistoryQuery / serveHistory | 原 history 查询按准入 Provider；不能静默改为实际 Provider |
| [store/history.go](../../../internal/store/history.go) | 复用底层历史、游标与读取边界，不把 live 读取误称快照 |
| [HistoryRequests.vue](../../../apps/gui/src/pages/HistoryRequests.vue)（20–29 行） | 已有分页和 500 条界面加载上限；不是保留记录总上限 |
| [RequestDecision.vue](../../../apps/gui/src/components/RequestDecision.vue) | 复用决策与 attempt 详情，不另建解释体系 |
| [App.vue](../../../apps/gui/src/App.vue)（261–263 行） | 现内联统计不能直接替代任意时间的 Usage 聚合 |

设计差量是有界 Usage 查询、最小派发观测、原生导出和界面整合。
现有今日 Provider 表与短窗口路由统计不直接拼成新报表，也不在本版顺带改变旧消费者语义。

## 4. 统一统计模型

### 4.1 逻辑请求与统计单元

`R` 为时间范围内、满足父级条件的保留逻辑请求。
时间谓词固定为 `from <= logical.started_at < to`，不按 attempt 时钟选期。
父级条件包括历史准入 endpoint、logical status、error_code、session_hash。
路由排行以历史 endpoint 标识为键，不用当前配置重建过去路由。

每个请求的统计单元 `U`：

1. 存在 attempt 行时，只使用这些 attempt，父 usage 不再计入。
2. 无 attempt 且为单派发路径（attempt_count=0、failover_state=none）时，使用一个父记录兼容单元。
3. 无 attempt 的 failover 本地失败不凭空生成一次派发；仍保留逻辑请求。
4. 元数据矛盾或损坏不能退回父 usage 再猜一次；返回不可用或明确异常状态。

Provider 与模型过滤必须由同一个单元同时满足，不能跨两次 attempt 拼接匹配。
模型排行键为历史单元的 model_id；upstream_model 作为实际发送名称展示，不与 model_id 混组。
已删除 Provider、历史模型仍按历史 ID 参与；当前名称仅作辅助，不能重归属。
缺少身份进入 Unknown，不猜当前 Provider。Unknown 是独立过滤值，不使用空串代替全部。

### 4.2 筛选与父行

匹配单元 `M` 是 U 中符合 Provider／模型条件的单元，包括 false 和 unknown。
有单元条件时，仅保留至少一个 M 的逻辑父行；无单元条件时保留所有 R，包括零派发本地失败。
因此 Provider 下称“关联请求数”，不冒称这些请求全部实际调用了该 Provider。
已知 false 单元可被关联筛选找到，但不计派发、Token 或上游性能。
无单元的本地失败不会出现在某个实际 Provider／模型筛选中。

逻辑请求数是最终父集合去重数；status/error_code 始终过滤父结果，不隐式过滤 attempt 结果。
Provider 筛选后的“逻辑请求耗时（准入至结束）”仍是关联整次请求耗时，不代表该 Provider 独占耗时。
Requests 一行一个父，主列只汇总 M；详情区分 M、筛选外单元、父最终响应用量。

### 4.3 派发观测与数量

派发定义为 transport.RoundTrip 被调用，不是厂商收到、执行或扣费证明。
对 M 统计 T=true、F=false、U=unknown，三者互斥。
“已确认派发”为 T；“派发未知”为 U；“确认未派发”为 F。
派发判定覆盖率为 `(T+F)/(T+F+U)`，无候选时显示无样本，不显示 100%。
有 U 时 T 是已确认下界，不以 attempt_count 冒充精确派发数。

父结果分别计 completed、failed、cancelled、interrupted、inflight，不把取消全部叫错误。
“重试后成功”要求父 completed 且至少两次已确认调用；可能重试但证据不足另标未知，不猜。
“失败尝试”只计已确认调用且终态为 failed 的单元，与逻辑失败分开；取消／中断分列。
inflight 参与关联请求和派发证据统计，不进入终态性能样本；仅已落盘事实可见。

### 4.4 可加和边界

Provider、模型各自对单元作互斥分组，其派发与已知 Token 可加和。
同一父可能关联多个 Provider／模型，各组去重请求数不可加成全局请求数。
路由按父历史 endpoint 单一归属，包含无单元请求；Unknown 单列。
时间桶按父 started_at 归属，父与其所有匹配单元在同一个桶。
这表示“该期间发起请求的已记录消耗”，不是按每次物理发送时间记账。

## 5. 派发证据数据与兼容

新增 nullable boolean `dispatch_started`，存储仅允许 NULL、0、1。
在 request_attempts 与 request_records 单派发兼容路径分别记录同一语义。
有 attempt 时父字段不代表任意一个子 attempt，也不参与派发聚合。
字段是最小观测补充，不新增 ledger 或强制给单派发合成持久 attempt。

| 情况 | 观测 |
| --- | --- |
| 新建记录、尚无持久结果 | NULL |
| 可证明 RoundTrip 前终止，包括 Prepare／隐私／取消／构造请求失败 | 随既有终态写 false |
| RoundTrip 已调用，其返回为响应、transport error 或取消 | 随既有结果写 true |
| 调用后结果未持久化即崩溃 | NULL，不靠恢复猜测 |
| 恢复中没有直接证据 | NULL；恢复绝不重放网络请求 |

观测在内存中随实际控制流维护，借现有结果持久化路径写入。
不添加调用前同步持久屏障，不把 durable intent、parentDispatchAt 或 attempt 创建当发送证明。
持久失败仍服从既有错误／恢复机制，不为统计改变请求成功、重试或路由决策。

历史 NULL 可以由同单元的有效 upstream response status 或有效、来自上游的 usage 正向确认为 true。
HTTP 下游状态、错误字符串、父最终 usage 均不能证明某个子 attempt 已调用。
无直接证据保持 unknown；缺响应不推 false。false 与响应证据冲突属于数据异常，不强行消解。
旧单派发父行只使用该父本身的直接证据；未知身份保持 Unknown。
读取投影可给出 evidence_source=observed / response / usage / unknown，避免假装历史有新字段。

数据库使用 005 之后的新编号迁移，禁止改写已应用 001–005。
迁移只加 nullable 字段及必要约束，不将旧 NULL 批量填 false，不清空或重估原 usage。
沿用现有事务迁移与 schema 校验；迁移失败不得留下“已升级”的半状态。
旧二进制回滚使用兼容的完整停止态备份，不承诺旧程序能读取新 schema。
本 spec 不授权执行迁移、备份真实用户状态或安装新二进制。
逻辑请求耗时只使用既有持久 started_at_ms / finished_at_ms 的读取投影，不新增计时字段或改变路由计时。
既有 duration_ms / TTFT 与恢复时间语义保持不变，不为新指标回填或改写历史。

## 6. Token、覆盖与性能

### 6.1 字段级已知量

Token 候选集合 C 为 M 中 true 或 unknown 的单元；false 明确不产生上游消耗。
有效 usage 通常也能正向证明派发，但派发覆盖与 usage 覆盖仍独立计算。
对字段 f（input/output/cache），Kf 是 C 中有有效且安全可表达 f 的单元数，覆盖为 Kf/|C|。
该字段未知数为 |C|-Kf；输入输出联合覆盖要求二者同时合格，缓存覆盖另列。
字段值部分已知时，汇总只称“已知量”，不声称完整总消耗。
无候选时已知量可为 0，同时显示无样本；有候选但全未知时显示 —，不能展示裸 0。
有已知零与未知候选时可显示“已知 0，另有未知 N”，不等于总消耗为零。

input 含 cached，cached 是子集；总已知 Token 展示 input 与 output 已知部分之和，不再次加 cached。
总值同时带两字段覆盖；完整 input/output 不要求 cache 已知。
invalid usage 不凭前端从原响应抢救；使用 Core 校验后的有效字段。
单元、父行、桶与排行均保留已知字段，不因缺 cache 抹掉已知 input/output。
不采集或展示独立 reasoning/cache-write，不使用 total_tokens 代替缺失字段。

### 6.2 比率与时间

缓存率：C 中 input/cache 配对有效且 `0 <= cache <= input` 的样本，SUM(cache)/SUM(input)。
分母为零时比例为空，仍返回配对样本数；不平均逐行命中率。
逻辑请求耗时（准入至结束）：匹配父集合中非 inflight、有实际 finished_at_ms 且 started_at_ms 合法、finished_at_ms>=started_at_ms 的样本。
新 Usage 投影 logical_elapsed_ms=finished_at_ms-started_at_ms，平均值为 SUM(logical_elapsed_ms)/合格样本数，单位 ms。
这是 Router 准入至记录结束的墙钟间隔，包含期间本地准备；不是客户端完整往返、纯上游时间或旧 duration_ms。
不使用 recovered_at_ms 代替实际结束时间；inflight、仅恢复时间、负时间差均无样本，不将异常差值钳为零。
该投影及求和遵守下述整数安全规则；零差值是真实合格零值，全部无样本时返回 null 与无样本状态。
逻辑耗时覆盖分子是上述时间戳与差值均安全可用的样本数，分母是匹配的非 inflight 父行数（包括仅恢复行）。
既有 history DTO 的 duration_ms 不被替换；详情标明“历史记录耗时（原计时口径）”，不得将其重新标作准入至结束。
finishFailover 会从旧 duration/逻辑 TTFT 扣除 privacyPreparation；单派发 duration 基于 Relay StartedAt，二者均不能替代此投影。
attempt TTFT：已确认派发、已结束且 TTFT 非负并不大于 duration 的样本，SUM(TTFT)/样本数。
attempt 性能覆盖分母是已确认派发的终态单元数，各指标合格样本数分别作分子；进行中数量单列。
吞吐沿用 routeStatsQuery 资格：completed、usage complete、output>0、合法 duration/TTFT，generation>=200ms。
吞吐为 `1000*SUM(output)/SUM(duration-TTFT)`；不是平均单元速率。
现有 attempt duration 是 attempt finish-start，可能含调用前准备，attempt TTFT 则从其网络开始计时；两者时间原点不保证相同。
吞吐沿用上述记录资格和算式，不将 duration-TTFT 冒称纯模型 decode 时长；界面标注“记录口径吞吐”及计时基础。
单派发兼容 duration 沿历史记录定义，混合来源必须展示“历史记录计时”，不宣称全体同一网络测量。
不存在合格持久计时则排除该性能样本，不用父 TTFT 填到子 attempt。

所有整数先由 Core 校验与安全累加；不能让 SQLite int64 溢出或 JS 舍入成为合法结果。
超过 JS safe integer 的计数／和返回 null 与 numeric_unavailable 原因，不能截断、取整或变零。
已知样本数与数值可表达性分别返回；某汇总溢出不使其他安全字段丢失。
百分比仅在安全分子分母上计算，UI 可格式化小数但不改变原始计数。

## 7. 时间与历史完整性

默认读取查看者本机 IANA 时区，页面持续显示；无法获取时明确回退 UTC，不静默冒充本机时间。
落盘仍是 UTC。Core 负责日历边界解析、UTC 转换与分桶，GUI 不自行拼不同口径。
今日为本地当日开始至查询开始时刻；7天为含今日的七个日历日开始至查询开始时刻。
自选为半开区间；自选日期的结束日按次日零点生成排他上界。
自选时刻遇到 DST 重复时间必须带 offset 选择，缺失小时明确拒绝，不自动平移。
每个本地边界携带时区及合法 offset，Core 校验其相符；不存在／无效时区返回明确错误。
跨度不得超过 `14*24h`，14 个日历日跨 DST 超限时提示缩短，不承诺总可选十四整天。
不接受未来范围；首次查询解析出的绝对边界用于该次列表及导出，不随分页移动“现在”。

今日默认小时桶，多日默认日桶；可在小时／日之间切换，最多 337 个桶（含边界碎桶）。
DST 重复小时用 UTC instant 键及 offset 区分；每日桶可以是 23／25 小时。
桶以实际 from/to 裁剪，不从其他日期补数据。

14 天与 50000 终态是清理策略，不是完整性保证；批量清理延迟也不扩大查询跨度。
inflight 不受终态 cap，不能据此声称单次窗口始终最多 50000 行。
返回 retention 配置、live 标记及 completeness=complete / incomplete / unknown 和证据说明。
本版不新增长期覆盖账本；现有证据无法证明完整时一律 unknown，最早记录不作为完整性证据。
本次读取已直接发现删除／缺失时可标 incomplete；未知不伪装 complete。
空查询显示“当前保留记录中无匹配项”，与“历史请求确实为零”分开。

## 8. 交互与状态

Overview 卡片展示请求结果、重试后成功、已确认派发/未知、输入输出已知量、缓存率与性能。
主图切换请求、派发、Token；派发未知和 Token 缺失不是零高度的正常数据。
三个排行默认按已知 Token 降序，可切已确认派发；同值以历史 ID 稳定排序。
每榜显示前 20、Other、Unknown。Other 聚合全部剩余分组，不能相加各组去重请求数来生成 Other 请求数。
Other 下钻携带这次排行排除的键集合；Unknown 单独选择，二者均保留相同统计范围标签。
可加和字段覆盖全部分组；数值不可用时排行显式不可用，不按 null=0 伪排序。

统一筛选包括时间、Provider、模型、历史 endpoint；高级条件为父 status/error_code/session_hash。
Overview 与 Requests 共享条件；点击桶追加裁剪时间，点击榜追加单元身份或 route 条件。
列表提供清除筛选标签，不能把本地已加载文本搜索伪装全量过滤；本版不提供另一个隐含搜索口径。
主列含开始时间、逻辑结果、历史路由、匹配身份、确认/未知派发、匹配用量、逻辑请求耗时（准入至结束）。
卡片与列表采用同一 logical_elapsed_ms 投影；详情中的旧 duration/TTFT 保留原名义并给出口径说明，不混为同一指标。
详情保留既有决策和 skips；最终响应、匹配消耗、所有尝试分别命名，避免 A 筛选误显示 B 用量。
布局保留键盘、窄窗口、浅深色与 reduced-motion 能力，不要求新 UI 框架。

Usage 可见且已连接时每 30 秒刷新 summary；支持手动刷新，最多一条同类查询在途。
翻页列表与导出不随 summary 自动重置；各自显示读取时间及 live 提示。
切筛选、身份、Core epoch 或离开页面取消旧查询；generation 防止晚到响应覆盖。
同查询失败可保留旧值，但显式 stale 与读取时间；不同身份/epoch/筛选不得显示旧值为新结果。
旧 Core 404 显示 unsupported 并停止自动请求，不用旧今日表或500条列表拼假图。
401/403、超时、数值不可用、无样本、零值分别展示；错误不携带秘密或用户文件路径。

## 9. 控制契约与资源边界

以下是新增设计契约，不宣称已在 OpenAPI 中存在。
保持原 history provider 过滤语义；新增固定 Usage 路由，复用底层读取与界面组件。

| 路由 | 用途与边界 |
| --- | --- |
| POST /api/v3/usage/summary | 一次 SQLite 一致读返回卡片、series、三榜；请求≤8KiB，响应≤256KiB，数据库预算500ms |
| POST /api/v3/usage/requests/query | 实际单元筛选后的logical分页；请求≤8KiB，响应≤256KiB，limit默认50、最大100，数据库预算500ms |
| GET /api/v3/history/requests/{id} | 复用现有64KiB详情，增量加入观测字段；不改变旧筛选语义 |

summary/query 共用严格 Query DTO：时间选择、IANA、父条件、单元条件、bucket；query另含limit/cursor。
ID、hash、错误码沿现有校验；每维精确选择一个键或 Unknown，Other 使用最多20个排除键。
禁止任意 SQL、任意 group 字段、任意 URL、未知参数、重复 JSON 键和无界字符串。
summary 三榜固定，不支持无界 group-by 结果下载；内部聚合超预算整体不可用，不静默 LIMIT 原始样本。
资源超界不能返回成功但缺部分桶／分组；Other 是全剩余聚合，不是截断。
应用读取预算之外，native HTTP 每页总超时为5秒；取消传播到Core数据库context。

共同响应含 server_epoch、query_identity、resolved_from/to、timezone、read_started/finished、coverage。
summary 内卡片/桶/榜在同一 SQLite read transaction 中取得，不将事务跨越客户端等待。
metric DTO 同时提供 value、known_samples、candidate_samples、unknown_samples、availability。
Usage query 父行新增 nullable logical_elapsed_ms 与对应 availability；summary 以同一投影聚合并返回合格样本数/候选数。
它仅为新增 Usage DTO 的读取字段；不新增持久 timestamp，不更改旧 history DTO duration_ms 或原有 API 计时定义。
summary 数据一致性仅限该次事务，不能称其统计时刻与随后列表或CSV冻结一致。
query游标绑定epoch、规范化查询及首次读取上界，按(started_at, request_id)稳定键排序。
as_of仅约束查询边界，不冻结状态更新、attempt追加或清理；失效必须重新查询。
分页读取过滤可因live更新变化，返回实际读到结果，不承诺遍历期间数学意义上的固定集合。

OpenAPI、Go DTO、Rust固定allowlist/序列化、TS解码作为同一v3增量契约校验。
控制token仍仅在Rust；不扩大512KiB snapshot，不创建第二条全局SSE/controller。
新query不可用与snapshot预算失败分别报错，不能将统计失败变成路由不可用。

## 10. CSV 原生导出

导出复用 Usage query 固定白名单，由 native 顺序分页写文件，不增加Core后台任务服务。
导出单位是所有匹配的保留logical行，不依赖WebView已加载500条。
冻结查询绝对时间边界与条件，不冻结数据库；新增/更新/删除仍可能影响后续读取。
排序和游标稳定不等于跨页快照；每行至多写一次，发现游标循环／重复异常则失败，不伪造成功。

CSV使用UTF-8 BOM、CRLF、标准双引号转义；所有行同一表头，record_type区分metadata/request/summary。
metadata保存口径版本、规范化筛选、时区、时间边界、读取开始、epoch及live说明。
request保存logical ID/开始时间/状态/历史路由、匹配身份、派发true/false/unknown数、已知P/O/cache及覆盖。
最终响应用量如导出必须用final_response独立列，不能覆盖matching_attempt列。
summary保存读取结束、实际request行数、complete_export标记；没有成功summary不算完整文件。
不导出prompt、reply、密钥、credential reference、用户路径或配置私密字段。
自由文本单元格在去除前导空白后以=、+、-、@或控制字符开头时加单引号防公式注入；数值由类型化值输出。
拒绝非法UTF-8与危险控制字符，不把坏数据替换成看似有效身份。

原生保存对话框选择目标；WebView仅接收opaque export ID、进度和安全结果，不提供任意路径/URL能力。
在目标目录创建权限受限的排他临时文件；成功完成后以不覆盖方式发布目标文件。
目标已存在则要求重新选择，不静默覆盖；拒绝符号链接替换，取消/失败清理本任务临时文件。
取消原生HTTP和写入；不能把残留partial文件标为成功，退出时清理属于本任务的临时资源。
错误不回传真实保存路径；不触碰其他文件或服务。

单次导出上限：100000 logical行、64MiB最终字节、120秒总时长；每页仍遵守查询边界。
超过任一限制整个导出失败并提示缩小范围，不成功交付截断CSV。
终态cap不是此限制的证明，因为inflight及清理延迟可能超过50000。
“完整导出”表示成功遍历当次live游标且未触限，不保证导出开始瞬间所有后来被删除的记录仍可恢复。
静态数据可与summary精确核对；动态数据明确给出读取时间，不许用as_of声称强一致。

## 11. 验收矩阵与验证状态

所有下列新功能项状态均为 **NOT_RUN**；本次仅撰写设计，不启动GUI/Core或真实Provider。

| 场景 | 必须观察到的行为 |
| --- | --- |
| A100→B200且两次证据完整 | 全局logical1、派发2、Token300；A关联1/派发1/Token100；final200仅在明确final字段 |
| Provider+model组合 | 必须同一attempt同时满足；不跨attempt拼接，不将筛选外量算入主列 |
| 零派发隐私阻断 | 全局logical仍在；false不计派发/Token；关联筛选与无单元情况按第4节区分 |
| transport error/取消/崩溃 | 调用返回可true；调用前终止false；恢复缺证据unknown，不重放 |
| 旧数据及单派发 | 同单元证据可确认，父usage不复制子项；未知不补零，父子不重复 |
| missing cache但P/O已知 | P/O仍汇总，cache覆盖降低；派发与usage覆盖独立 |
| 部分、空、溢出 | 已知零/无样本/未知/不可用可区分；unsafe整数不舍入，sum溢出不伪零 |
| 性能资格 | 吞吐按合格SUM，attempt准备时间与网络TTFT原点区别可见，不称纯decode；inflight不入性能分母 |
| 逻辑请求耗时 | 使用合法finished-start而非旧duration；privacy准备包含在墙钟差中；Provider筛选后仍是整次关联请求耗时 |
| 结束时间缺失与异常 | 仅recovered_at、inflight、负差值不入合格样本；仅恢复行仍在终态候选分母；合法零差与null、unsafe数值明确区分 |
| 计时兼容 | 新Usage投影不改旧history duration/TTFT；单派发Relay起点与failover隐私扣减均不被误标为准入端到端 |
| 跨午夜及DST | 日历范围、重复小时、排他上界一致；超过14*24h明确拒绝 |
| 静态对账 | 卡片/桶/分组消耗/行/CSV一致；不错误相加跨Provider distinct请求数 |
| 超500及导出限制 | 500以上完整分页；超行数/字节/时间、取消、epoch失效均不交付成功partial |
| 删除/清理及live | 缺口或未知覆盖诚实；UI与CSV不同读取时间不声称冻结一致 |
| 已删除Provider/模型 | 历史ID仍可查，Unknown不猜，Other包含全部剩余组 |
| 旧Core与晚到响应 | unsupported不伪造报表；跨筛选/epoch旧结果不能覆盖；同scope旧值必须stale |
| 保存与注入安全 | 不覆盖既有文件，不导秘密；公式注入、路径/符号链接、非法UTF-8受控 |
| 迁移中断与恢复 | 不改001–005；失败无半升级；旧NULL保持未知，无真实用户状态迁移 |

后续实施验证沿用 [AGENTS.md](../../../AGENTS.md) 的仓库检查入口，不在本次执行：

- Go定向：`go test ./internal/usage ./internal/store ./internal/control ./internal/app -count=1`。
- 仓库离线入口：`go run ./scripts/verify fast`、`integration`；并发/迁移边界适用时使用`race`、`platform`。
- GUI目录：`bun run check`、`bun run build`。
- Rust目录：`cargo test`、`cargo clippy -- -D warnings`、`cargo fmt --check`。
- 原生保存、键盘、取消与文件权限需隔离测试实例验收，不能用单元测试替代。

## 12. 评审结论边界

本文件已将范围、记账、派发证据、资源上限和推荐默认值落实为书面设计。
未知历史与live差异是明确产品限制，不是待实施者自行猜测的契约。
没有授权扩大到长期覆盖账本、计费引擎、后台导出平台或新的路由持久屏障。
下一道门是用户评审本书面spec；未经该评审不得编写实施计划或开始实现。
