# 模型实例、min/max 与有序路由实施计划

**目标：** 将调用与规格的最小单位变为“提供商端点 + 上游模型 ID”，允许异构模型混组，按真实容量/能力过滤后保序尝试。
**Spec：** 本次交接确认的六条需求；不是新增模型家族、调度器或协议功能的设计。
**技术栈：** Go 1.25 Core；Vue 3 / TypeScript GUI；现有 Rust 有界控制传输。
**状态：** 已按 thinker“方向可执行，需修订”的决定修订；D1–D4 已定，不再等待产品取舍。本轮只修计划，不授权实现或真实数据写入。
**试用假设：** 首版仅处理现有支持的文本协议；容量判断使用最终紧凑协议体 UTF-8 字节数 + 1024 余量的试用估算，**不是精确 token 计数，也不是经证明的 token 上界**。

## 完成标准与边界

- 普通/ECO 或不同提供商上的同一上游模型可以分别保存实际上下文、输出上限与能力。
- GLM 与 DeepSeek 可在组和路由名单中混合；不再依靠相同全局模型 ID 判断能否成为成员。
- 新组和新直接名单默认 min；max 的逐项上限只表示可选范围，实际请求必须由当前命中分支的同一个实例完整承接。
- 所有组和路由名单均可在 GUI 调整并持久化顺序；没有 Free 特判，不按名称或价格重排已选名单。
- 新实例路由先按成员真实规格及试用输入估算过滤，再严格按用户顺序尝试；包含完整历史、工具定义和冻结输出预算 B；不截断历史、不暗改 B。
- 新实例路由不因 continuation/hot/primary/pin 提前成员或专等 hot；保留健康/并发跳过、真实发送上限、流式提交边界和安全失败矩阵。
- 旧配置、旧路由 ID 和已有模型声明不被静默重新解释；不得为了混组伪造相同模型 ID。
- 不碰现有无关改动：`apps/gui/src/quotapure.ts`、`apps/gui/tests/live-routing.test.ts`、`apps/gui/tests/quotapure.test.ts` 和已有未跟踪计划；复核期间另有 `apps/gui/src/components/ProviderQuotaSummary.vue`、`apps/gui/tests/provider-list.test.ts` 被其他工作修改，也须保留。
- 不改运行服务、真实 router.json/数据库、凭据、冻结的 TUI v2、安装与发布；不提交、不安装依赖、不新增家族系统。
- 本轮只修订本文件；不执行实现、应用测试或迁移。

## 已核对的现状（相对主项目根目录）

主项目：`$HOME/Git/How/How/ModelRouter/model-router`，检查基线 HEAD `71d73b4`，分支 `feat/gui-live-session-counts`。同级 `model-router-openai-rate-limit-observation` 是另一个 worktree，不是本计划的修改目标。

| 证据路径 | 当前行为与本次改动落点 |
| --- | --- |
| `internal/credentials/router.go:39–88` | 全局 RouterModel 持有数值规格；RouterProviderModel 只有 model/upstream 和并发/速率 limits；RouterLink 保留 model/models。现有 `limits` 不是上下文规格，不能复用其字段含义。 |
| `internal/app/router_view.go:101–124` | 每个提供商模型复制全局规格；路由公布值是其 `models` 声明的逐项 min，**不是组成员聚合**。 |
| `internal/routepolicy/types.go:31–64`、`validate.go:68–77` | Card 只有 provider/group；保存校验要求所有可达提供商支持路由当前全局模型。 |
| `internal/routepolicy/expand.go` | 名单/故障转移组按顺序展开；规则组取首个命中分支；PlanItem 和去重仍以 provider 为单位。 |
| `internal/configured/routing_graph.go:540–586` | RouteModel(endpoint, provider, model) 可以解析具体模型，但 Route(endpoint, provider) 只有一个当前模型。 |
| `internal/session/router.go:566–685`、`failover.go:41–80,173–271` | 准入先验证单个当前目标；continuation 优先绑定，hot 被移到第二；候选只留相同公共模型，started 以 provider 去重。 |
| `internal/gateway/request.go:104–134`、`native_selected.go:29–66` | 只验证所选目标输出上限，没有上下文计数；native 缺省输出用成员上限。 |
| `internal/session/capacity.go:50–74`、`go.mod` | 现有速率预算为 body 字节数×历史比例，不能当上下文 token 证明；依赖中没有 tokenizer。 |
| `internal/app/capacity_dispatch.go:59–63,147–151`、`internal/session/capacity.go:123,147` | granted 票据和等待结果以 provider 标识；容量 Want 使用首选模型，需贯通实例身份以免同 provider 不同模型串票据。 |
| `internal/app/failover_dispatch.go:43–95,258–420` | HTTP 拒绝、健康/并发跳过、等待与取消逻辑已存在；候选接口仍是 provider 字符串。 |
| `internal/store/attempts.go:86–89,142,318–355` | attempt 已有真实 model/upstream，但 StartAttempt 要求与父请求 ModelID 相同；成功绑定也取父请求 ModelID，必须一起解除这一同模型假设。 |
| `internal/session/failover.go:354,410,447`、`internal/app/failover_dispatch.go:945` | 终结准备/复验/运行态结果携带初始模型；是否切目标只比较 provider/尝试号，会漏掉同 provider 换模型且首次真实发送成功。 |
| `internal/app/serve.go:1288–1305`、`routing_snapshot.go:124–150` | `/v1/models` 公布路由 ID + limit.context/output；快照有成员规格与 endpoint 规格。 |
| `internal/control/configuration.go`、`api/control.openapi.yaml` | v3 配置写门为 router_version=6；整文档保存和 base_revision；新语义不能被旧 writer 丢掉。 |
| `apps/gui/src/control/config-client.ts`、`routepure.ts` | GUI 严格解码并自己算 declaredLimits、限制相同模型；不能只改 Go。schema.d.ts 是 GUI 自有 DTO，未查到现有生成命令。 |
| `apps/gui/src/components/routing/{GroupEditor,TargetArea}.vue`、`routing/list-edit.ts` | 已有上下移/键盘排序，路由还有拖排；复用，不重做交互。 |
| `apps/gui/src/components/ProviderForm.vue` | 上游名可编辑，但真实规格仍在全局 ModelForm，需加实例规格入口。 |
| `apps/gui/src-tauri/src/control/tests.rs:270–318,770–824` | config PUT 传有界不透明字节；无需为实例字段再造 Rust 配置 DTO 或新路径。 |
| `internal/app/router_upgrade.go:33–105`、`api/README.md:3–47` | v1–5 启动时备份并原子写成 v6；提高 Current 会触发真实写回，不能仅改常量。 |

## 已落实的 thinker 决定

### D1：新实例路由严格顺序，旧模式显式兼容

- 新实例路由只按用户保存顺序，深度优先展开、首次出现去重、请求适配过滤后保序尝试；continuation/hot/primary/pin 不提前成员，也不专等 hot。
- 新模式 pin 入口明确拒绝并提示“请调整成员顺序”；不删除已存旧 pin，不为实例 pin 加新存储语义。
- 未转换的旧组/路由保留并标示 legacy；用户编辑其排序时，草稿明确展示将转换到实例有序语义，保存后才转换，不暗转或先写数据。
- 健康/并发跳过、总等待预算和安全失败矩阵保留；真实发送上限仍为 1–4，按不同实例而非不同 provider 去重，真实同实例别名也只能发送一次。
- 票据、等待结果、容量 Want 和完成归属贯通实例身份；不能让同 provider 的两模型共用模型级票据。原 provider 级配额共享仍保留。
- 落点 T2、T7–T10、T11、T14–T15b；没有新增权重或调度模式。

### D2：固定试用估算与每请求冻结预算

- 首版不建通用 tokenizer，不因 tokenizer 未知而全拒；输入估算 I = 最终紧凑协议体 UTF-8 字节数 + 1024。正文包含 system/完整历史/工具定义/调用/结果，不按字符数、bytes/4 或会话经验比例估算。
- 每请求冻结正整数预算 B：客户端明确预算优先，缺省取路由公布 output；各候选的协议实际发送同一 B，覆盖层不得修改或压低 B。
- 按每候选的覆盖、协议转换及隐私处理结果计算/复核 I，检查 B ≤ 实例 output 且 I+B ≤ 实例 context；溢出安全拒绝，不截断或缩限。无法完整表示内容保持原拒绝边界。
- 目录/GUI 的新模式容量信息显著标试用，说明该方法不是精确 token 计数或经证明的 token 上界；max 仍不得把不同成员/分支的能力拼成保证。
- 原速率估算继续服务速率预算，不复用为上下文判断；不增加长期 tokenizer 校准或全量测试前置项。落点 T6、T7、T10、T12–T15b。

### D3：v7 显式保存，v6 启动只读归一化

- 接受 router-document v7 与新写门；v6 启动只读归一化，不因提高 Current 写回。既有 v1–5→v6 的备份/报告/原子升级路径独立保留，不继续自动升到 v7。
- 未转换旧组/路由保持 legacy，公布算法仍为 min(全局 `link.models`)，不改成成员聚合；新组和新直接名单默认 min。
- 首次显式保存转换实例时实体化独立 spec，重启后读已存 spec，不再继承全局模型后续更改；不相关编辑不转换旧路由。
- 所有配置写入口防止旧 writer 丢失 v7 字段；整文档保存保留未转换旧模式及其 pin。只改代码和临时 fixture 不等于获准覆盖真实配置。
- 复用已有 attempt/binding model_id 与成功 attempt，不新增冗余列或 SQLite 迁移。真实配置覆盖/迁移须另行确认，本轮无授权。
- 落点 T1、T4、T5、T11、T13–T16。

### D4：父级聚合真实叶子，声明与实际分支分开

- 父组和直接名单各按自身 min/max 模式聚合真实叶子，不把子组摘要当实例；静态声明覆盖所有可能规则分支，不随时钟或健康跳动。
- 实际请求只展开当前首个命中规则分支，否则走 else；深度优先、首次出现保序去重，再按完整请求筛选，不借未命中分支接单。
- min 为数值逐项下限/能力交集；max 为数值逐项上限/能力并集，目录与 GUI 明确标“可选范围”，不能跨成员/分支拼接支持。
- 完整请求由当前展开分支的同一个实例承接；新组和新直接名单默认 min。
- 当前主分支明确拒绝图片等多模态；本次仅正确表达/筛选能力，不引入图片解析、下载或转码实现，也不合并旁支多模态 worktree。
- 落点 T2、T3、T5、T11–T15b；原分支语义见 `internal/routepolicy/expand.go:211–230`。

## 最小接口契约（以下新增接口尚未实现）

- 复用提供商模型条目作实例：引用键为 `(provider, model)`，其中 model 是已有本地稳定键，解析到该端点的 `upstream`；空 upstream 继续回退 model。不增加必须填写的家族字段。
- `RouterProviderModel.spec` 新增独立数值和能力声明，与原并发/速率 `limits` 分开；legacy 缺失 spec 时只读生成兼容视图，首次显式转换保存时实体化，之后不继承全局。
- 组和直接名单以明确的模式字段区分 legacy/min/max；legacy 仅由旧配置兼容带入，新建默认 min，不能靠 spec 缺失猜测模式。
- Card 新形态为 `{provider, model}` 或 `{group}`；旧 `{provider}` 只在 legacy 路由按原 model 解析，不猜某提供商的第一个模型。
- PlanItem 带 provider/model/source；实例候选使用现有 `configured.Upstream{Provider, Model}`，向 `RouteModel` 解析；实际发送/去重不能再只有 provider 字符串。同一端点/上游模型不能借两个本地别名重复发送。
- `gateway.RequestBudget{Output int64}` 保存一次冻结的 B；`gateway.EvaluateCandidate(req, route, budget)` 返回该候选有效紧凑 body、I 与 fits/mismatch，错误保留原类别；不能在候选内重新取缺省 B。
- `gateway.CheckCandidateBody(finalBody, route, budget)` 复用同一紧凑 UTF-8 字节数 + 1024 规则，验证最终隐私处理后 body 与冻结 B；T6 定义，T7 准入筛选调用 EvaluateCandidate，T10 派发前调用 CheckCandidateBody。
- `configured.AggregateSpecs(mode, leaves)` 只接受真实叶子规格；数值与能力分开按 D4 聚合，不以子组摘要代替 leaves。
- `FailoverCandidates`、`WaitCapacity` 与 `awaitCapacity` 的候选/返回身份统一为 `configured.Upstream{Provider, Model}`，等待失败用无候选结果而非空 provider 猜测；granted 票据按同一实例键存取。实际目标解析后按真实同实例去别名。
- mismatch 在发送前跳过且不消费 attempts；格式、安全、未知语义错误保持原失败类别，不能把任意解析失败当成可重试。
- 新实例路径与 legacy 解析分开；新模式无 pin/hot 例外，legacy 保留旧解析，不全局替换 RouteModel 语义破坏已有绑定。
- 成功终结以已核验 final attempt 的 provider/model/upstream 为权威，PendingFinalization 保存成功实例而非初始模型；幂等重试、Owner/head CAS 与运行态结果均沿用该实例。

## 有序实施任务

每项为一个可独立审阅的关注点，通常最多三个生产文件；测试文件不计此限。新增文件以下均注明“新建”。先补对应行为回归，再做最小实现，运行列出的相关包/GUI 检查；不要求逐项提交。D1–D4 已定，以下是实现任务，不是本轮执行授权。

### T1 · 实例实际规格与旧条目继承

**文件：** `internal/credentials/router.go`；新建 `internal/credentials/router_instance.go`。测试新建 `router_instance_test.go`。
**产出：** provider model 的 spec 严格解析和旧条目的有效规格读取；正整数、output ≤ context、Go/JS 安全整数边界；能力与数值分别验证。
- [ ] 覆盖同名模型在普通/ECO 的不同规格、缺字段/null/未知字段、重复实例键及旧数据不变。
- [ ] 缺省 spec 只走 legacy 只读兼容；转换首次保存实体化，各实例后续修改不串联；不读取网络目录或从名称推断工具/图片支持。
**验收/命令：** `go test ./internal/credentials -count=1`；T2 可并行（不同文件）。

### T2 · 卡片严格联合与实例展开

**文件：** `internal/routepolicy/types.go`、`decode.go`、`expand.go`、`compile.go`；这四个文件共同定义/解码/展开及 cardKey，作为一个小契约任务；邻近 decode/expand 测试。
**产出：** `{provider,model}` 与 `{group}` 的 Card；PlanItem 实例身份和顺序；去重按实例而非提供商。
- [ ] GLM→DeepSeek、同提供商两模型、同实例重复嵌套、规则命中/else、边界深度和成员数可测试。
- [ ] 深度优先、首次出现保序；规则只取首个命中分支/else，不拼接其他分支；真实同实例别名由 T5 解析后去重。旧 provider-only 卡片交 legacy 适配，不悄悄补任选模型。
**验收/命令：** `go test ./internal/routepolicy -count=1`；可与 T1 并行。

### T3 · 实例引用校验和不可拼接聚合

**文件：** `internal/routepolicy/validate.go`、`compile.go`；新建 `internal/configured/instance_spec.go`。测试新增各包对应测试。
**产出：** 校验真实实例存在，替换同公共模型约束；聚合 min/max 数值与独立能力，保留叶子实际规格供请求筛选。
- [ ] A=(context 128k, output 8k, 无 tools)，B=(64k, 32k, tools)：max 范围可以显示 128k/32k，但不能承诺 100k 输入+tools 或 100k 输入+32k 输出可用。
- [ ] 父组/直接名单按自身模式重新聚合真实叶子，子组 max 摘要不得替代叶子；min 数值下限/能力交集、max 数值上限/能力并集、空集合不可用。
- [ ] 静态声明覆盖全部可能规则分支，但实际请求仅能用当前分支的同一实例；覆盖“另一分支才支持 tools/容量”的请求不能跨分支接单。
**验收/命令：** `go test ./internal/routepolicy ./internal/configured -count=1`；依赖 T1/T2。

### T4 · 新文档读写门与旧文件不变

**文件：** `internal/credentials/router_policy.go`、`router_candidate.go`；新建 `internal/credentials/router_instance_version.go`。邻近 candidate/policy 测试。
**产出：** v7 版本判别、legacy/min/max 模式保存/保留、独立实例 spec 整文档 round-trip；遗漏可保留字段不丢失旧值，显式修改按实例身份生效。
- [ ] 旧组/路由不自动变 min/max；新组/新直接名单明确 min；legacy 卡片不得进入新实例路由。
- [ ] 排序编辑的显式转换草稿保存后才生效；转换首次保存实体化所有被转换实例 spec，重启及修改全局模型后仍保持独立值；不相关保存保留 legacy 声明和旧 pin。
- [ ] 原鉴权 keep、retired、body、thinking、并发/速率 limits 的保留语义不变；重排不把规格搬给另一成员。
- [ ] 新写门覆盖配置保存及其他配置写入口，不能让旧调用者删掉 v7 字段；v1–5→v6 专用兼容升级与显式 v7 保存分开验证。
**验收/命令：** `go test ./internal/credentials -count=1`；依赖 T1–T3；不可与 T1 并行写。

### T5 · 编译真实实例与路由公布值

**文件：** `internal/app/router_view.go`、`internal/configured/routing_graph.go`、`route_policy.go`；复用 router_view、route_model、model_compatibility 测试。
**产出：** 编译每实例真实 spec、叶子集合、聚合模式；已有 RouteModel 解析具体实例，新增实例解析路径不依赖 ep.Model 相等。
- [ ] legacy endpoint 保持 min(全局 link.models)；新组/直接名单按自身模式聚合全部可达真实叶子，数值与能力分开，不能读取子组摘要当叶子。
- [ ] 实例引用解析到真实端点/upstream 后，别名保留首次出现的代表，不导致重复发送；不同真实实例仍保留用户相对顺序。
- [ ] 旧协议 wire 名回退、thinking 层级、SameTarget 的发布撤销安全仍有效；limit 更新不把已准入目标偷偷替换。
**验收/命令：** `go test ./internal/configured ./internal/app -count=1`；依赖 T3/T4；可与 T6、T11 并行。

### T6 · 请求预算与纯适配判断

**文件：** 新建 `internal/gateway/requirements.go`；`internal/gateway/request.go`、`native_selected.go`；新建 requirements 测试。
**产出：** 定义 RequestBudget、EvaluateCandidate 和 CheckCandidateBody；I 为紧凑协议体 UTF-8 字节数 + 1024，冻结 B 为客户端明确值或路由公布 output，不在每成员重算。
- [ ] 覆盖 system/历史/工具定义及调用结果、Unicode UTF-8 字节与字符差异、转义文本、紧凑化、不同模板、B 恰好 output/超一、I+B 恰好 context/超一、缺省 B 和加法溢出。
- [ ] 所有现有支持协议实际发同一个 B；覆盖层试图改 B 时不得生效；转换、覆盖和隐私处理后重新检查完整 body，文本可完整表示时不因未知 tokenizer 拒绝。
- [ ] 较小成员 mismatch 不终止整个可路由请求；无工具能力成员跳过；无任何成员支持完整请求时固定安全错误且零上游发送。
- [ ] 保留 Chat→Chat 原始 arguments 字符串等现有兼容，不能强行把 raw Chat 全转 IR；图片等本不支持内容保持拒绝。
**验收/命令：** `go test ./internal/gateway ./internal/protocol -count=1`；依赖 T1；可与 T5/T11 并行。实现及错误说明不得称该估算为 token 上界。

### T7 · 准入前保序筛选（独立审阅并发边界）

**文件：** `internal/session/router.go`；新建 `internal/session/instance_candidates.go`；`internal/session/primary.go`。新建准入测试并调整 model_compatibility 测试。
**产出：** 冻结本次展开实例候选和一次性 B，在当前目标输出校验终止请求之前调用 T6 过滤；选首个合格实例，不修改用户保存顺序。
- [ ] 大请求跳过名单第一个小实例，后面的合格成员可准入；spec 跳过不算真实 attempt；零合格成员不读无关凭据、不发网络请求。
- [ ] 新请求/续请求均不因 continuation/hot/primary/旧 pin 提前成员，当前 primary 不合格不挡后续实例；legacy 分支仍走原行为。
- [ ] 明确锁内仅纯判断；凭据解析继续在锁外且回读 revision/target，保留现有 admission 重入校验。
**验收/命令：** `go test ./internal/session -count=1`；依赖 T5/T6；与 T8/T9 串行。

### T8 · 实例尝试租约、撤销与终结（独立生命周期任务）

**文件：** `internal/session/failover.go`、`capacity.go`、`decision_trace.go`；相邻 failover/capacity/decision_trace 测试。
**产出：** 候选/started/initial 携带实例；新模式 hot 不参与改序；BeginAttempt 校验冻结候选授权并复验目标，PendingFinalization 保存已核验成功 attempt 的真实实例。
- [ ] 同 provider 的不同实例可各尝试一次；重复实例只发送一次；上限仍 1–4；规格跳过与并发/速率 capacity_skip 不混用。
- [ ] 发布后旧准入顺序不变；删除/改端点/改 wire/改凭据撤销对应实例；取消、重复 End、迟到完成不会串改新绑定或泄漏 holds。
- [ ] AcquireCapacity 的 Want.Model 取实际 route.ModelID；WaitCapacity 接收/返回实例，逐候选构造 Want，新模式 Hot=-1，不专等 hot；provider 级与 model 级容量作用域保持原含义。
- [ ] PrepareFinalizeFailover、目标复验与 effectiveOutcome 不再携带初始 model 代替成功 model；幂等终结重试和 RecordAnswered/运行态最后成功结果都记真实实例，包括同 provider 换模型且首次发送成功。
- [ ] EstimatedTokens 仍只用于速率预算，不能当上下文估算；取消/重复完成/重试不会串票据、丢绑定或覆盖较新请求。
**验收/命令：** `go test ./internal/session -count=1`；依赖 T7；与 T9/T10 串行。

### T9 · 严格顺序与 legacy pin 边界

**文件：** `internal/session/alignment.go`、`primary_worker.go`、`pins.go`；现有 continuation、primary、alignment 测试。
**产出：** legacy 绑定/TTL/pin 行为保留；新模式 primary 仅观察，不成为重排、准入阻断或选模型的权威。
- [ ] 覆盖新请求/续请求/过期/失败后跟随：新模式始终回到过滤后用户顺序；同 provider 多实例不得靠“第一个模型”消歧。
- [ ] 新模式 pin 请求明确拒绝并提示调整顺序，不写/删旧 pin；转换后存量 pin 不参与选路；legacy pin 仍正常工作，不增实例 pin 字段或迁移。
**验收/命令：** `go test ./internal/session -count=1`；依赖 T8；不可与 T7/T8 并行。

### T10 · 派发与成功绑定使用真实实例

**文件：** `internal/app/failover_dispatch.go`、`internal/app/capacity_dispatch.go`、`internal/store/attempts.go`；failover_dispatch、capacity_dispatch、attempts、configured_bindings 回归测试。
**产出：** Dispatcher/容量等待全链用实例身份，成功终结与绑定取已核验 final attempt；现有 turns.go 父请求字段保留原含义，无需增加冗余列。
- [ ] granted map、awaitCapacity 的候选/返回值、pending skip/等待结果均按实例区分；A/B 同 provider 不同模型的模型级票据不串用，真实同实例别名不重复派发；新模式不专等 hot，仍保留健康/并发跳过与总等待预算。
- [ ] A 拒绝后 B 成功：attempt、最终响应型号比较、session binding 都落到 B 的真实 model/upstream；旧父请求字段不伪改成所有 attempts 共同模型。
- [ ] Session 负责冻结候选授权；Store 移除 StartAttempt 父模型相等约束，但保留状态/revision/序号校验；成功绑定更新和 Owner 判断使用已验证 final attempt.ModelID，并保留 head CAS。重试无新的 FinalAttempt 时读取已存的成功 attempt，不回退到父模型。
- [ ] finish/finalizeCommitted 以实例而非仅 provider/lease.Number 判断目标变化；同 provider 换模型、首次真实发送即成功也进入正确终结路径。幂等重试不退回初始模型，绑定/Owner/运行态结果一致，不为冗余字段新增 DB 列。
- [ ] 失败后沿用原分类矩阵；流已提交、传输错误、取消不转下一成员；health/速率队列释放与 60s 等待保持原行为。
- [ ] 派发前对转换/覆盖/隐私处理后的最终紧凑 body 调用 CheckCandidateBody，确保同一 B；容量 mismatch 只保序跳过，无法表示/安全错误仍终止，不伪造 HTTP fallback；历史旧行保持原值/未知语义。
**验收/命令：** `go test ./internal/app ./internal/store -count=1`；依赖 T8/T9；并发回归另见验证轨道。

### T11 · 配置控制面与 wire 合约

**文件：** `internal/control/configuration.go`、`internal/control/routing_preview.go`、`api/control.openapi.yaml`；configuration/protocol_config/routing_preview 与 selection 测试。
**产出：** spec、实例卡片、legacy/min/max 和 v7 写门在 GET/PUT/preview 对称；旧 writer 在任何配置/凭据/额度绑定写入前拒绝；已有 selection 边界传播 T9 的新模式 pin 拒绝与调整顺序提示。
- [ ] 保留 256 KiB、严格未知/null/重复键校验、base_revision 和 credentials redaction；遗漏 groups/schedules 不改变原策略。
- [ ] preview 显示实例的静态展开顺序，不伪称已经知道某个尚未提交请求的容量筛选结果。
**验收/命令：** `go test ./internal/control -count=1`；配置/preview 依赖 T2/T4，可与 T5/T6 并行；pin 拒绝回归在 T9 后核对。

### T12 · 对外目录、快照和预览的同一规格来源

**文件：** `internal/app/serve.go`、`routing_snapshot.go`、`routing_preview_control.go`；configured_serve、snapshot_composition、routing_preview_control 回归测试。
**产出：** `/v1/models` 保留 route ID 和既有 limit 键，从 T5 公布视图读取；快照/preview 携带必要实例 model 身份与能力信息。
- [ ] min/max 与 legacy 三种情况下目录和控制快照一致；新模式容量显著标“试用：UTF-8 字节数 + 1024，非精确 token 计数/经证明上界”，max 同时标“可选范围”。
- [ ] 不把子组摘要当实例，不跨分支拼接能力；完整请求只在当前展开分支的同一实例筛选，不能用未命中分支满足静态 max。
- [ ] 规则切换与健康变化不意外更改静态公布值；普通/流式请求 model ID、Gemini 路径路由、响应还原保持兼容。
**验收/命令：** `go test ./internal/app ./internal/control -count=1`；依赖 T5/T11；与 T10 串行（同 app 包链路，避免交接契约漂移）。

### T13 · GUI 严格解码、保存与草稿语义

**文件：** `apps/gui/src/control/config-client.ts`、`control/routing-decode.ts`、`routepure.ts`；model-compatible-routing、protocol-config、routepure 测试。
**产出：** GUI 类型/decoder/PUT 保留独立 spec 和实例身份；declaredLimits/review 不再依全局模型约束混组；新组/直接名单默认 min，legacy 显式展示。
- [ ] 读→不相关编辑→写不丢原规格/顺序/模式；spec 的缺失/显式清理语义与 Go 一致；409 不自动重试或把草稿当已生效。
- [ ] cardKey、cardName、reachable 与错误提示能区别同 provider 两模型；review 明确说明排序编辑将转换 legacy 语义并实体化 spec，不相关编辑不得暗转；不改现有全局 thinking 为家族系统。
**验收/命令：** `apps/gui` 下 `bun run check`；依赖 T11/T12；T14/T15 依赖此项。

### T14 · 实例规格与组顺序编辑入口

**文件：** `apps/gui/src/components/ProviderForm.vue`、`components/routing/GroupEditor.vue`、`routing/list-edit.ts`、`composables/usePolicyDraft.ts`；最后一项只改默认 min 与 legacy 排序编辑的显式转换草稿；provider 表单测试、新建组实例编辑测试。
**产出：** 提供商模型条目可编辑独立 spec；组选择具体实例，min/max 有清晰说明；上下移与键盘排序通用且保存原序。
- [ ] 普通/ECO 两实例规格可分别改；GLM+DeepSeek 可加入；移动任意成员后保存/重载顺序不变，无价格/名称重排。
- [ ] 新组 min；旧组标 legacy，排序编辑明确展示转换与影响，提交前不生效，取消不转换；未编辑排序或模式的不相关保存不转换。
- [ ] 数值与能力分开，max 标可选范围，容量显著标 D2 试用估算而非经证明上界，不暗示 Router 新支持图片。
**验收/命令：** `apps/gui` 下 `bun run check`；依赖 T13；可与 T15 并行（生产及测试文件均分开，新建测试不改共享 fixture）。

### T15 · 路由名单、匹配展示与客户端声明衔接

**文件：** `apps/gui/src/components/routing/TargetArea.vue`、`control/api/schema.d.ts`、`control/api/decode.ts`；新建实例路由界面测试。
**产出：** 直接名单也选实例并复用排序；快照 decoder 不丢 model/spec；GUI 显示公布范围和 D1 的真实顺序规则。
- [ ] 移除“组里不是同模型就禁止”的界面阻断；合法实例缺失仍阻断；已选名单不被候选池排序带动。
- [ ] 现有接入片段沿用 Core/declaredLimits 的路由 ID 与数值；变小仍提示客户端更新，不私改用户 OpenCode 文件。
- [ ] 新模式隐藏/禁用 pin 操作并提示调整成员顺序；Core 仍拒绝绕过 GUI 的 pin 请求，不删除旧 pin；legacy 仍显示原操作。
- [ ] 排序编辑明确转换 legacy，保存仍经过现有 composable 的 revision/epoch/generation 确认；max 可选范围与容量试用说明可见，不新增保存状态机。
**验收/命令：** `apps/gui` 下 `bun run check`、`bun run build`；依赖 T13；可与 T14 并行。

### T15b · 草稿默认值和实际顺序展示收口

**文件：** `apps/gui/src/composables/useRouteDraft.ts`、`routing/order.ts`、`components/routing/ActualOrder.vue`；route-draft-v5 测试、新建实例顺序展示测试。
**产出：** 新直接名单默认 min；草稿保存/恢复和实际顺序行以实例区分，不能两个模型都只显示相同 provider。
- [ ] 同一 provider 两模型的行键、来源、第一尝试标记各自正确；展示与 D1 一致，不把静态 preview 冒充按某请求筛选后的顺序。
- [ ] 保留迟到响应丢弃和持久草稿旧格式防误读；legacy 排序编辑显式转换，新模式草稿不调用 pin、不删旧 pin，不能替用户任选模型。
**验收/命令：** `apps/gui` 下 `bun run check`；依赖 T14/T15；与其串行，避免组默认与新路由默认不一致。

### T16 · 格式兼容与升级入口（独立持久化任务）

**文件：** `internal/app/router_upgrade.go`、`internal/credentials/format_identity.go`、`internal/credentials/router.go`、`api/README.md`；router.go 仅收口已有配置写入口的版本保护；router_upgrade、router_v6_writers 测试。
**产出：** router-json-v7 格式身份与只读兼容；所有写入口遵守 v7 写门，代码升级不等于授权覆盖真实数据。
- [ ] 临时 v6 配置启动只读归一化，原 bytes 不变；提高 RouterVersionCurrent 不能触发 v6→v7 启动写回。v1–5 既有路径只升级到 v6，不能顺带写 v7。
- [ ] 首次显式转换保存写 v7 和独立 spec；重启不再受全局规格改变影响；未转换 legacy 声明/旧 pin 保留，旧 writer 在写入前拒绝。
- [ ] 对已存在配置写入口逐项核对版本门，使用临时文件覆盖中断/失败/重复运行的原有备份与 rename/sync 保护；不加真实迁移步骤，不改已应用 SQL migration。
**验收/命令：** `go test ./internal/credentials ./internal/app -count=1`；依赖 T4/T11；与其他 app 持久化任务串行。
**仅不可逆执行闸：** 对真实配置进行迁移/新格式写回，或执行任何外部发布前，须由调用方确认备份、恢复方式和目标；本计划不执行这些动作。

### T17 · 离线整链验收

**文件：** 新建 `tests/integration/model_instance_routing_test.go`；仅按需新增独立 GUI 测试，不触碰用户当前修改的测试文件。
**产出：** 本地 fake upstream 证明“界面配置保存→公布 min/max→请求过滤→顺序派发→真实模型绑定”一致。
- [ ] 小请求按 A→B；A 容量不够直接 B（A 零发送）；A 拒绝再 B（保留原 fallback）；同 provider 不同模型容量票据不串用；真实同实例别名一次发送。
- [ ] 同 provider 换模型且首次真实发送成功：attempt、绑定、Owner、运行态最终模型都是真实成功模型，终结幂等重试不漏绑定；新模式 continuation/hot/primary/存量 pin 不改序且不专等 hot。
- [ ] max 无人支持的交叉组合、仅未命中规则分支支持的组合、所有成员不支持 tools，均零发送；父级按叶子而非子组摘要聚合。
- [ ] 非流式与流式 model ID 兼容；客户端优先/缺省公布 output 冻结同一 B，各协议实际值相同，覆盖层不暗改；隐私处理后 I+B 超限不发该成员，无静默截断。
- [ ] v6 启动 bytes 不变、legacy 无关保存不改语义；排序编辑显式转换并实体化 spec，重启不继承全局；新组/直接名单 min、pin 拒绝不删旧值；目录/GUI 可见试用与 max 可选范围说明。
- [ ] 配置更改不改变已冻结候选，取消不多发/租约归零；旧 fixture 保持原声明和续请求语义；只用临时目录与合成 key。
**验收/命令：** `go test ./tests/integration ./tests/compatibility -count=1`；依赖 T10/T12/T14–T16（含 T15b）。此处只核实入口存在，尚未运行。

## 依赖、并行与验证轨道

- 最短 Core 主线：T1/T2 并行 → T3 → T4 → T5 + T6 并行 → T7 → T8 → T9 → T10。
- 合约支线：T4 → T11（可与 T5/T6 并行）→ T12 → T13 → T14/T15 并行 → T15b。
- T16 与 app 写入任务串行；T17 在整链齐备后跑；不为了可编译的中间提交扩展新功能。
- 并行任务不得共改共享 fixture、OpenAPI 或公共类型；若新发现共享文件，顺序执行该小项，不用复制数据结构规避依赖。
- 实现时运行各任务相关检查即可；命令失败报告实际错误/环境缺失，不安装依赖修环境，也不将“入口存在”称作 PASS。本轮仅修计划，不运行这些命令。
- 现有更广入口 `go run ./scripts/verify fast`、`go run ./scripts/verify integration`、`go run ./scripts/verify race` 仅作可用入口参考，不新增为全量必跑前置项；GUI 不属于 fast。
- Rust 继续不透明有界配置传输；不要求改 DTO、全量打包或原生 App 试跑。
- 本次未确认任何需超过15分钟的验证，不设置额外校准/长周期任务。实现时如必要验证确实超时，先返回验证内容与具体时长，交用户一次选择“落地和验证同时进行”或“先验证再落地”；选并行才拆出不共改实现文件的验证轨道。
- 首版试用标识由 D2 的估算性质决定，不因短检查通过而消失；不把 tokenizer 校准、Magpie 调研、真实 provider 请求或多天观察加为必需步骤。

## 本轮计划检查边界

- 本轮预检执行 `git status --short --branch`；仅有限只读核对 thinker 指出的容量派发、session 容量和终结证据，没有读取真实配置/密钥、运行服务或安装依赖。
- 静态检查只针对本计划：文件 whitespace、引用源码路径存在性、D/T 决定一致性及过期待决策措辞；具体执行命令和结果随交接返回，不引用其他会话变更判断本计划是否通过。
- 应用测试/迁移均 **NOT_RUN（仅计划修订）**；D1–D4 已落实，无剩余产品决策。真实配置覆盖/迁移、外部发布仍须执行前另行确认，本轮不授权。
