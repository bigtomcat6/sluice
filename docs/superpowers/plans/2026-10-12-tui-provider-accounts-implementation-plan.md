# TUI 与服务商账号管理 Implementation Plan

> **2026-10-18 已被取代**：Task 1–13 已完成；Task 14–34 不再按本计划执行，见 `2026-10-18-slim-dogfood-plan.md` §3。Task 1 里钉住的 sha256 已不再适用。

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 一次完成 A+B 的 schema 3、账号生命周期、失败跟随、OpenRouter 账号精度、API3、CLI 与中文鼠标 TUI；保留 R1.2 的34任务与契约，当前 M1 批准范围及本轮仅修订计划的边界以下述2026-10-13说明为准。

**Architecture:** 复用 configured.Graph、session.Router、SQLite 事务、严格 JSON、现有派发/relay 与 OpenTUI 纯投影。运行时用一个不可变 View 的原子指针统一图、无密钥账号元数据和 revision；账号变更与选择共用 mutation mutex，决策/删除共用 decisionRW。Core 独占写入和凭据解析，CLI/TUI 只使用 API3；不引入下一版功能或通用框架。

**Tech Stack:** Go 1.25.0、go-toml/v2 2.2.4、modernc SQLite 1.59.0；Bun 1.3.14 锁文件、TypeScript 5.9.2、Solid 1.9.15、OpenTUI 0.5.11；Python 3.12+ 合成工具；OpenCode 1.18.35（真实 CLI，假上游）。

**Spec:** `docs/superpowers/specs/2026-10-12-release-a-b-handoff.md`（H，R1.2）> `docs/superpowers/specs/2026-10-12-provider-accounts-design.md`（B，R1.2，§13/§14 专项契约覆盖正文）> `docs/superpowers/specs/2026-10-12-tui-minimal-mouse-design.md`（A，R1.0历史原文）。

**历史 Plan revision:** R1.2 · 2026-10-12，保留34任务及其余设计；此前独立review已纠正精度raw请求类型与规范响应类型的边界。当次用户指定执行前校订仅同步H/B/P的四批资格预算、应用/SDK重试观测及审批状态，不新增R1.3 scope。修订完成并校验后M0、M0.5已获执行批准，不重复索取同范围审批；当时M1未获放行，实施checkbox未执行。

**当前批准 / 机械修订 · 2026-10-13（优先于下文历史未批准文字）：** 用户已放行 M1 Tasks 5–13，并批准剩余顺序 **7→8→6→9→10→11→12→13**。Task5已审计、常量符合B §3.1；既有进度记录其已review并本地提交 `28bbdcd0bd32cc3f5ab26d7310a4be7673a8b4bb`（当前用户指定WT HEAD），不改写历史。Task6此前BLOCKED且无source edits；Tasks7–13未执行，不能从本次规划自检获得PASS。

此次批准将初始View/Runtime、所有启动消费者、无选择持久化/零账号启动与全部对应测试从9/10前移6（不删减断言）；锁/publication并发/最终精度仍9。API2 snapshot只允许零账号/无选择所需最小内部适配，不准临时nullable wire、新字段或新API2兼容性；正式nullable wire仅M2 Tasks18–19，若不新增字段就无法实施，STOP并报告，不发明替代shape/字段。既有doctor解析/probe仅经Task7严格accounts来源、无fallback/无key输出的M1临时偏离获准，全部只fake keys/local tests；M3 Task24两项doctor命名测试均通过才关闭。

**本轮边界：** PLAN REVISION ONLY，仅用apply_patch改指定WT的本计划及ignored `plan-revision-report.md`；H/B/A/main副本不改，不改source/brief/ledger，不测试/install/stage/commit/实施/派子agent。既有四输入不提交限制仍有效：允许EDIT本计划不等于允许提交它。M0/M0.5历史证据不重写/不重跑；旧“等待M1批准”已被当前批准取代，M1报告后仍须停在M2之前。

**历史修订记录（2026-10-12，不是本轮权限）：** 当次委派为DOCUMENT/PLAN REVISION ONLY，仅用apply_patch改H/B/P；A保持原文。不创建worktree，不运行M0/M0.5、测试、install、build或OpenCode，不写probe/source，不checkout/commit/push/fetch，不读.env或用户真实config/auth/key。执行阶段权限另见Global Constraints，不能将此前“只改文档”的写作状态带入已批准的M0/M0.5。

**预算修订原因（历史说明，不是有效约束）：** 本机OpenCode应用重试上限5，尚未找到关闭底层SDK retry的设置，无法排除两层叠加；原整批预算48而既有场景最好约46–51，叠加后单持续失败约18又超过原子场景8。旧48/8已被下文24/64四批预算取代，不能将这些历史数字用于限流或PASS判定，也不据叠加wire次数直接断言程序bug。

## 已裁决变更 / 依据（Issue-01–04 已闭合，不再逐项批准）

此前用户回复“可以”接受 thinker 裁决及精度方案，当时授权写回规格与计划而非执行；该声明仅描述过去的写作阶段。2026-10-12审阅通过R1.2后M0/M0.5获执行批准、M1当时仍须放行；这项历史审批状态已被2026-10-13当前批准说明取代。以下四项裁决保持不变，真正新缺口单列，实施者不能自行改契约。

### Issue-01 — 一次002与M1顺序（已裁决）
- 依据：`internal/store/migrations/001_initial.sql:33`、`schema_hot_switch.go:12-33,99-100`、`turns.go:58-79` 的CHECK/DDL/Go校验不能接受新decision；旧H把002放M2与M1 store全绿冲突。
- 已定：001字节/checksum不变；一次002包含设置+request_records兼容重建，全部旧记录/NULL/主键/四请求索引保留、其他旧表不变；整个002前移M1冻结，M2不改checksum。锁/preflight/版本化DDL行surface/账本已知数+1/事务回滚/拒旧binary见B §13.6；Task8→11/13→15/21/34落实，不003或删库。

### Issue-02 — rename提交/成功warnings（已裁决）
- 依据：旧B §13.1的rename commit与后续dir fsync失败“旧文件不变/503”不可同时成立。
- 已定：rename前/自身失败503旧状态不变；rename后dir fsync失败仍publish/align成功，warning=`accounts_directory_sync_failed`；再有选择持久化失败追加`selection_not_persisted`，顺序固定/去重/正常[]。客户端cancel不跳过Core有界收尾，无后台重试；进程crash重读文件，断电持久性不保证（首次missing/retired丢失可能），坏文件不从SQLite猜key。Task7/10/18/22/28/34覆盖B §13.1。

### Issue-03 — DELETE exact wire（已裁决）
- 依据：204无body，不能承载统一mutation的warnings。
- 已定：唯一HTTP200 `{"warnings":[]}`（有警告填数组，无account，不204兼容/header）；单独AccountDeleteResult/AccountDeleteDTO，其他mutation201/200为safe account+warnings。CLI exit0/stderr、TUI已完成但warning/等snapshot，unknown不retry。Task18/20/22/28/34落实B §6/13.1。

### Issue-04 — 临时preflight与证据身份（已裁决）
- 依据：FakeAPI只有200；gateway已有roles/started_at（`:64-67`），但`:62,76`使失败锁死；现有runner要求200，plan.py有packaged/native identity门禁。旧Core relay.go:558-570把fake上游504映502，不能当CLI504证据。
- 已定：private temp一次性脚本工具授权，不改产品/repo测试，不绕过identity，不下载/安装探针资产（包括在线补齐）、不读用户data；H M0的bun frozen依赖安装另获批准，不新增安装功能。真实CLI1.18.35优先直连owned local stub，无Core需求，路径/version/SHA/probeSHA/参数和安全事件绑定。四批资格预算/双进程sandbox/清理见Global Constraints与Task3–4；历史M0/M0.5在指定修订校验后执行、报告后等待M1的门禁已由2026-10-13批准取代，不重跑历史证据；M6才newRouter闭环。

### OpenRouter精度 — 新增已确认范围
- B §14全契约纳入原34任务：M1 Task7/9/10/11；M2 Task17–20；M3 Task22/24；M4 Task25/26/28–30；M6 Task33；M7 Task34。静态官方12枚举/FP8语义已核对，真实backend/筛选/failover/cache/reasoning均NOT_RUN。

## Global Constraints

- 当前执行阶段授权（2026-10-13，不是本轮修订的行动许可）：已批准M1 Tasks5–13与剩余顺序7→8→6→9→10→11→12→13；每Task独立review、受影响整包tests与同包race通过后一个本地commit，message含Task编号，不合并任务、不改写Task5/history。最新授权覆盖旧proposal的NOT APPROVED/doctor待确认、旧brief/constraints中P不得EDIT及较宽TUI暂存描述；仅本计划可EDIT，四输入仍不得stage/commit，brief/ledger/proposal不在本轮编辑范围。M1报告后停止，M2及以后未放行；不授权真实files/services、付费、CI修改或打包。本轮不执行任何Task或提交。
- 实际 repo：`$HOME/Git/How/How/ModelRouter/model-router`；历史M0隔离基线 main/feature=`343974fd2d7af24ea94b72ff52a15c9e5e888b1a`（PR6已本地合并）保持为原始证据。当前WT=`$HOME/Git/How/How/ModelRouter/model-router-tui-provider-accounts`、feature HEAD=`28bbdcd0bd32cc3f5ab26d7310a4be7673a8b4bb`；本轮用read核对WT .git、worktree HEAD及branch ref一致，未运行Git/shell，不把此元数据核对当测试证据。
- 历史执行许可例外（2026-10-12 用户指令，仅元数据同步，不改 34 任务设计、24/64/180/20 分钟预算或四项裁决）：此前 hoisted 环境调整已由已合并的 PR6 覆盖；未来依赖安装只用 exact `bun install --frozen-lockfile`，不再使用 linker/hoisted 变通，umask 022。首个获批改动仅为 race-only 测试调整，作为 feature 分支第一个独立 commit，并作为“不允许跳过或删除现有测试”的唯一明文例外（对该禁令的例外仅此一处），精确限定为：`internal/app/race_on_test.go`（build tag `race`，`raceEnabled` const true）、`internal/app/race_off_test.go`（build tag `!race`，`raceEnabled` const false）、`internal/app/hot_snapshot_test.go`（仅在 `TestHotSnapshotHistoricalProviderBudget` 函数开头加 `if raceEnabled { t.Skip(...) }`，skip 文本注明 race 模式约 400–500ms、紧贴生产 500ms，普通模式约 10–15ms 且全部断言照常快速运行）。除这 3 个文件与这一处条件 skip 之外，不得删除、降级或跳过任何其它现有测试，生产 500ms 常量不变；该首个 feature commit 不得 stage 四份文档。M0.5 前置核实不依赖 repo 代码，可与 M0 并行或先跑；当时M0/M0.5报告后等待M1的门禁已由2026-10-13批准取代，不重跑历史阶段。
- 保留 main 的 `.github/workflows/{probe,release,verify}.yml`、未跟踪 `.agents/`、三份输入规格；不把脏改动复制进功能 worktree。
- 不碰 `.integration-backups/`、`tools/hard-audit-*`、`llm-router-mvp-r1.zip`；不 fetch/checkout/push/merge/tag/发布/分发/amend/rebase。当前用户许可仅M1每Task通过review/tests/race后的一个本地commit；H/B/A/P四输入不得stage/commit，本轮本计划EDIT例外不扩大为commit许可。
- 历史M0隔离流程（不重跑）：指定修订完成并校验后为现有feature创建独立worktree，不使用`git worktree add -b`；H/B/A/P复制并核验Task1校订后原始SHA256。未来M6按H M6在功能worktree B §10写事实日期/证据/身份/PASS/FAIL/NOT_RUN，记录相对R1.2校订后原始hash的补充diff/新hash，不改main副本、不擅改契约/模型常量。
- H 合并规则：四页为概览/会话/请求/服务商；直接 API3 `{account}`；两行确认条、只有一个确认按钮；不做 A 的配置页/过渡 API2，不保留“Go 零改动”。
- 本版仅 4 家模板、1 个目录模型 `deepseek-v4.1-flash`；不联网目录、不自定义 provider/model、不 OAuth、不改账号名、不 `--now`、不日历/高低峰、不主题/复制/拖拽占位。
- 默认 context `1,000,000`、output `384,000`，不随账号变化；hundred_k 整数 `1–10` 或 null，context=N×100,000，output 不变。
- accounts.json version=1，accounts 有序数组、retired 不复用；0600 原子替换；Core 是唯一在线写入方。离线 env 缺失可启动，在线创建在 Core 检查并返回 422。
- 001字节/checksum不变，一次002在M1冻结完整设置+decision兼容DDL；M2只用设置，不003/删库/writable_schema/ignore/REPLACE/disable constraints。未知schema/checksum preflight原DB/sidecar字节权限不变；合法迁移故障只保证逻辑数据/schema/ledger回滚；RecoverInterrupted另算。旧binary拒2，无downmigration，真实DB需授权。
- rename是逻辑commit；rename前/自身失败503旧file/View/选择不变，后dirsync失败仍成功publish/align；warnings固定dirsync后selection、去重、normal[]。已commit用Core自有有界收尾，复用选择持久化路径边界，不继承client cancel；无后台retry。断电未成功dirsync不保证旧/新二选一，不SQLite猜key。
- OpenRouter精度按账号共享各入口；固定顺序`int4,int8,fp4,mxfp4,nvfp4,fp6,fp8,mxfp8,fp16,bf16,fp32,unknown`，trim/lower/dedup；default无quantizations wire、FP8=[fp8]，unknown不是any。非OpenRouter不提供字段/设置；不SQLite精度列/API4/在线枚举fetch/改模型reasoninglimits。
- P15明确批准例外：一般inbound→template provider/model→endpoint顶层overlay后，按实际账号最后覆写quantizations/default删除/非OpenRouter strip顶层provider；OpenRouter最终provider非object且非absent派发前拒绝。不静默降级/Routerretry/改选择，不强制allow_fallbacks=false/require_parameters=true。
- DELETE成功只200 warnings对象（无account），其他account mutation 201/200 account+warnings；CLI成功exit0/warning stderr，TUI已完成但warning/等snapshot；所有unknown无自动retry/重发建议。
- key 非空、≤1024、可打印 ASCII 无空白；粘贴先 trim。不进 SQLite/日志/快照/响应/错误/报告；§13.5 例外仅短时引用，JS 不声称主动清零。
- 每个入站至多一次上游派发，Router 不重试/不自动改变选择；已提交下游不救急中断。失败跟随只影响已被用户切走的那个会话。
- data/control 只监听 `127.0.0.1`；不同 token、Host/Origin 校验；控制 body ≤4 KiB、严格 JSON、不重定向/重试/记录 body；快照 ≤512 KiB。
- 测试只用临时 HOME/XDG/状态目录、假 key、本地上游；公网请求、读写真实 OpenCode 文件、付费 probe 每项另行授权。真实配置、四家 live、Windows/Linux 均默认 NOT_RUN。
- M0.5/M6资格（Task14复用资格harness时同样适用）providerrequests=0/费用0；按**429 / 504 / 工具形状 / 用量超限**分四个独立批次，**每子场景最多24次实际入站local chat POST；每批最多64次、20分钟；每子场景总deadline180秒**。初次请求、应用/SDK两层重试、工具续请求及等待都计入场景总预算，180秒不是每attempt timeout。四批不共享64次总预算、不挪用余额，不能将每批64次当每场景64次。
- 各子场景所属批次、次数上限与monotonic总deadline及批次上限开跑前锁定（budget immutable）；预算耗尽后不得再发请求，未完成或超限即停止NOT_PASS，不运行后调高/重置/重分批凑PASS。保留原验证行为/场景/判据，不增加真实calls、不宽松PASS。应用层重试上限5，SDK retry尚未找到关闭设置：分别记录应用层重试、SDK层可见重试及stub/Core实际总入站次数/间隔；不可归因者如实说明不可观测，不反推、不将5-appretry当wire≤6，也不仅因叠加总数超过6判程序bug，必要证据不足仍停止。
- 资格隔离/隐私/清理不变：clean HOME/XDG禁update/models/project/plugins/MCP/LSP；所有参与进程network-deny实证非timeout，仅owned literal loopback/no proxy/redirect；key不argv/CLIenv，安全roles/count/relative monotonic/headers bool或tempHMAC，无messages/toolargs/output/reasoning/rawIDs/token。工具只临时marker、缺offline adapter停止、cleanup自有进程组/端口/files失败不是PASS。
- M0基线失败只报告不修、M0/M0.5报告后等待M1为历史门禁，已由当前M1批准取代；Tasks1–4保留原始证据，不重跑。GoUsageLimitError仍为用户接受的NOT_RUN，不重启M0.5、不运行真实quota测试；outer probe exit未捕获的限制保留至M1报告/M6 B §10，不伪造资格PASS。
- 每Task提交前受影响整包tests+race必须通过；Task7/8不得因尚未schema3切换新增回归。Task6切换完成后，只有逐例实测证明“API3尚未迁移”的app/control/integration失败可记M2暂存；不是受影响整包提交门禁或race豁免。配置/启动/功能/安全/存储/编译/Python/race均不得暂存，TUI/TS不在本次例外中；若必需门禁不能通过则STOP报告。M2清单必须全部关闭。
- M1 doctor临时偏离：只使用Task7严格ReadAccounts/ValidateAccountProviders及共享无key模板/ref组合替换旧TOML来源，保留既有credential resolution/单次probe安全断言；无额外parser/fallback/keycache/key输出，假key/本地transport，绝不运行真实provider `doctor --live`。M1报告列OPEN风险，M3 Task24仅在 `TestDoctorOfflineNoCredentialResolution` AND `TestDoctorLiveUsesCoreProbe` 均通过后关闭，不因Task19提供Core probe就先关闭。
- fixture/测试输入迁移须逐行保留断言覆盖并随Task报告交row map：`旧file::test/subtest/断言 → 新file::test/subtest/断言 → owner → 实测命令/结果`。覆盖所有config、constructor、startup、预算、doctor安全、Go/Python/integration/platform断言，不只替换schema数字或记录类别；已移除的custom-provider输入改为schema3显式拒绝，等价底层校验另有落点。遗漏/弱化/无落点即阻塞，不增加skip。

## Review Focus

1. 文件在 lstat、读取、rename 间被替换：不跟随链接、不覆盖已知新内容；Task 7/17 的替换竞态测试，毫秒外编辑残余窗口仍明确承认。
2. 最后账号删除与新请求/探测/切换重叠：检查和登记同一锁序，拒绝正在使用者；Task 10/19 的 barrier/race 测试，不凭睡眠猜顺序。
3. URL/其他值夹带凭据、终端控制序列：字段脱敏精确按 B §13.4；禁止把整个 preview/请求/异常写日志；显示再 sanitize，URL 凭据不得渲染。Task 17/28/30 的哨兵检查，不把它扩成新通用脱敏产品。
4. 多账号与历史账号把快照撑大、聚合出错：不裁成假 0/免费、不影响 ready；Task 16/19 的预算和 unknown 断言。
5. 表单收到 q/r/数字/问号、粘贴后异常退出：只编辑表单且释放 key 引用；Task 25/28/30，保留两段式 Ctrl+C 与 cursor/shutdown 覆盖。

---

## 只读调查结论与文件边界

- `config.ParseLoaded(raw []byte) (Loaded,error)` 在 `internal/config/loaded.go:77`；目前强制 schema2，`Loaded.Graph` 由 providers/models 编译。保留纯离线解析接口，改 schema3 与入口 body，不读取凭据。
- `configured.CompileGraph(GraphInput) (*Graph,error)`、`Graph.Route(string,string) (Route,error)` 在 `internal/configured/routing_graph.go:73,327`；当前拒空 provider/upstream，宣告按已配置账号算。改为允许空账号图、声明目录模型和固定宣告，复用 URL/headers/body 校验及深拷贝。
- `session.Router.Switch/Begin/End` 在 `internal/session/router.go:173,241,313`；目前只记 inflight/finishReason，无 seq/failed/救急。保留唯一 Switch，扩展短时观测，不改变 HMAC 域 `local-llm-router/v2/endpoint-session`（避免旧绑定全部失效）。
- 三处图：`internal/session/router.go:70`、`internal/app/serve.go:425-426`、`internal/app/routing_snapshot.go:35,55,69`。都改读同一 Runtime，不留兼容旧图的第二真相。
- `credentials.Resolve(ctx,Ref)`、SafeReason、ValidKey 与 `jsonstrict.CheckNoDuplicateKeys` 已有；managed_local 尚未支持。凭据文档读写置于 credentials 包，避免 accounts↔credentials 循环依赖。
- `upstream.AssembleBody(Route,RawMessage)` 在 `internal/upstream/assemble.go:18-34`；追加EndpointBody后实现B §14.4获批精度最后应用例外，不另写派发器；relay.go:558-570保持现有4xx/5xx安全映射，不声称所有status/body透传。
- `configuredRoundTripper` 在 `internal/app/transport.go:52-57` 已禁代理；Dispatcher 直接 RoundTrip，不跟随 3xx；probe 必须复用这个传输，不复用旧 doctor 的默认代理。
- `[::1]` 是测试上游，不是产品 listener：`internal/configured/url.go:51-71` 已允许 literal IPv6 回环；`internal/control/auth.go:11-27` 仍 IPv4-only。二者无矛盾，不增加监听功能。
- OpenAPI 实际是 JSON 格式的 YAML；`internal/control/control_test.go:763-768,981-1006` 已有生成器和 zero-diff 测试，不能手改 schema.d.ts。
- OpenTUI 已安装声明：`node_modules/@opentui/solid/src/elements/hooks.d.ts:30` 有 usePaste；`node_modules/@opentui/core/testing/mock-mouse.d.ts:29,34` 有 click/scroll。测试命令必须带 solid preload。
- API3 细节方案供计划审阅：无账号时 data 503 `no_account`；有账号但对齐故障无选择时复用 data 503 `store_unavailable`，0 派发。选择 DTO 的 current/default/previous 改可空，不伪造账号；该适配不是新增未决决定。
- 内部 provider_id 列按账号 id 使用，历史列不重命名；API 保留请求历史 provider 字段表示账号，selection 请求仅接受 account。目录 template id 另在 account.provider 中提供。

### 文件责任（新文件均是未来创建）
- `internal/catalog/{catalog.go,catalog_test.go,override_routertest.go,override_product.go}`：冻结四家常量、无 key、仅测试覆盖入口。
- `internal/config/{loaded.go,config.go}`、`internal/configured/{routing_graph.go,view.go}`：schema3/入口声明、候选图与不可变无 key View。
- `internal/credentials/{accounts.go,accounts_test.go,precision.go,precision_test.go,managed.go,opencode.go,resolve.go}`：版本数组/精度纯规范化/retired/原子写/三种凭据；不存运行时密钥缓存。
- `internal/session/{runtime.go,accounts.go,router.go,stalled.go}`：两把锁、账号 mutation、统一选择与 seq/无响应计时。
- `internal/store/{sqlite.go,migrations.go,schema_hot_switch.go,selection.go,endpoint_settings.go,activity.go}`：私有preflight/版本校验/一次002设置+decision兼容重建，M1冻结迁移/M2设置行为；无选择/全历史聚合，不放宽未知schema拒绝。
- `internal/opencode/{config.go,config_test.go}`：迁移并复用 app 的 fragment 结构/生成，预览/顺序保留写入；不碰 agent/auth。
- `internal/control/{api3.go,accounts.go,opencode.go,probe.go,dto.go,decode*.go}` 与 `api/control.openapi.yaml`：鉴权边界、DTO、回调适配、生成源。
- `internal/app/{serve.go,dispatch.go,routing_snapshot.go,snapshot*.go,run.go,use.go,control_client.go,auth.go,limit.go,doctor.go,integrate.go}`：组装一个 Runtime，CLI/安全 probe；旧回归测试原位迁移。
- M1顺序文件责任：Task7仅credentials原语/ref及configured managed引用校验，保留旧schema2；Task8仅store一次002/version-sensitive测试与serve锁/ready门禁，仍旧schema2。Task6创建configured View、session Runtime并迁移Router/HTTP edge/snapshot/全部constructor callers、store selection删除DML、app启动/离线目录/doctor来源、Go/Python/集成/platform fixtures与内部静态预算。Task9在这些共享文件上仅补两锁/publication/frozen-body并发与末层精度；Task10消费6的无选择原语实现mutation，不重复建构造路径。共享文件按顺序有限编辑，不并发写；001/冻结002只读，API3/OpenAPI/生成类型仍M2。
- `apps/tui/src/{keymap.ts,rows.ts,app.tsx,display.ts,api/*,screens/*,components/*}`：单 Action、Row 投影、有限写请求、表单/确认；保留 cursor/platform 生命周期文件。
- `scripts/live_opencode/{fixture.py,runner.py,switching.py,plan.py,tests/*}`：契约同期迁移、测试构建身份与真实 CLI 证据；付费授权路径不被 synthetic 绕过。
- `scripts/{build/main.go,package/main.go,pkgbuild/manifest.go}`：拒 test_build 的测试；本项目无授权发布/打包动作，不修改 workflows。
- `README.md`、`docs/{quickstart.md,live-opencode-tests.md}`、旧设计、`configs/{example.toml,example-v2.toml,live-opencode-profiles.json}`：同一契约说明/示例，不新增旧格式兼容产品。

## 公共接口草案（已定规格的实施细节，随计划审阅）

- `catalog.Template` 字段：`ID,Name,BaseURL,WireModel,ReasoningField string; Headers map[string]string; Body map[string]json.RawMessage; Limit configured.Limit; Verified bool`；`Builtins() []Template`、`Load() ([]Template,error)`，均返回深拷贝。
- `credentials.AccountAuth`：`Type,Key,Ref,Env string`；`Account`：`ID,Provider string; Auth AccountAuth; OpenRouterQuantizations []string`（nil=default）；`AccountFile`：`Version int; Accounts []Account; Retired []string`。磁盘扁平id/provider/type/key或ref或env、可选openrouter_quantizations（defaultomit），HTTP才嵌套auth；禁默认marshal内部Account泄secret/错格式。
- `credentials.NormalizeQuantizations(values []string) ([]string,error)`：nil=default，非nil空切片error，trim/lower/12枚举/dedup/固定顺序；`ParsePrecision(text string) ([]string,error)`：trim/lower整项default→nil、fp8→[fp8]或ASCIIcomma列表，空自定义/JSON/wildcard/空项error，不回退default。纯函数无catalog导入，避免循环依赖；离线文件验证非默认数组已经规范，null/[]/非OpenRouter字段拒绝。
- `ReadAccounts(path string) (AccountFile,error)`、`WriteAccounts(path string,doc AccountFile) (AccountWriteResult,error)`、`AccountWriteResult{Committed bool; Warnings []string}`；读取缺文件为 version1 空数组，坏文件拒启动。
- `ValidateAccountProviders(doc AccountFile,providerIDs []string) error`：Core/离线doctor在结构解析后用catalog.Load提供的id严格校验；credentials不导入catalog（catalog→configured→credentials，反向导入会成环）。在线managed解析沿用已经核验的文件/来源，不新增来源回退。
- `configured.AccountMetadata{ID,Provider,AuthType,OpenCodeRef string; Credential credentials.Ref; OpenRouterQuantizations []string}`；View私有graph/accounts/revision，`Graph() *Graph`、`Accounts() []AccountMetadata`（深复制）、`Revision() string`；`CompileView(in GraphInput,accounts []AccountMetadata,revision string) (*View,error)`。
- `configured.EndpointSpec`增`Model string; Body map[string]json.RawMessage`；`ProviderSpec`与`Route`均增`TemplateID string; OpenRouterQuantizations []string`（ProviderID仍账号id），Route再增EndpointBody；GraphInput增DefaultLimit，Loaded保留无账号入口声明。CompileView从同一账号元数据构建ProviderSpec/Route，不另设当前选择精度真相。
- `session.Runtime{MutationMu sync.Mutex; DecisionRW sync.RWMutex; view atomic.Pointer[configured.View]}`；`NewRuntime(*configured.View) *Runtime`、`Load() *configured.View`；发布只在变更流程内调用，不对外提供任意热加载。
- `RouterDeps` 用 `Runtime *Runtime` 取代 Graph，增 `AccountsPath string; Catalog []catalog.Template`；`NewRouter(RouterDeps) (*Router,error)`；`Switch(ctx context.Context,endpointID,accountID string) (SwitchResult,error)` 仍唯一入口。
- `Router.CreateAccount(ctx context.Context,id,provider string,auth credentials.AccountAuth,quantizations []string) (AccountMutationResult,error)`、`ReplaceAccountAuth(ctx context.Context,id string,auth credentials.AccountAuth) (AccountMutationResult,error)`、`SetAccountPrecision(ctx context.Context,id string,quantizations []string) (AccountMutationResult,error)`；`AccountMutationResult{Account configured.AccountMetadata; Warnings []string}`（成功account非空）。`DeleteAccount(ctx context.Context,id string) (AccountDeleteResult,error)`；`AccountDeleteResult{Warnings []string}`，不返回已删账号。
- `RequestSelection` 增 `Seq uint64`、冻结 `ViewRevision string`；`End(sel *RequestSelection,activity time.Time,finishReason *string,failed bool)`；RuntimeObservation 增 `NextSeq,CompletedSeq uint64; ResultAccount string; Failed bool`。
- `gateway.CommitGate` 复用committer的提交权威：`NewCommitGate() *CommitGate`、`TryCommit() bool`、`TryAbort() bool`、`State() CommitState`；短临界区内只能commit或abort赢。TryAbort只在CommitNo时赢，abort后relay不写任何header/status，由Dispatcher写唯一安全504。
- `Router.WatchStalled(ctx context.Context,sel *RequestSelection,gate *gateway.CommitGate,cancel context.CancelCauseFunc) func()` 返回释放函数；30 秒用可注入时钟验证，生产值固定；cause 为内部 `ErrStalledAfterSwitch`。
- `store.EndpointSettings{EndpointID string; HundredK *int64; LastWrittenHash *string}`；`LoadEndpointSettings(ctx context.Context,id string) (EndpointSettings,error)`、`PutEndpointSettings(ctx context.Context,row EndpointSettings) error`；`DeleteEndpointSelection(ctx context.Context,id string) error` 表达无选择，不写非法空 provider_id。
- `store.AccountActivity{Account string; Sessions,PromptTokens,UsageUnknownSessions int64}`；`ActiveByAccount(ctx context.Context,endpoint string,nowMS int64) ([]AccountActivity,error)`。
- M1接口ownership：Task7先产accounts/auth/precision原语；Task6产CompileView/初始Runtime/RouterDeps及 `DeleteEndpointSelection`，Task9才激活两锁/publication及 `RequestSelection.ViewRevision`/finalbody冻结，Task11才产Seq/failed观测，Task12才产WatchStalled。Task6初始revision为随机64位lowerhex，不含key；不提前实现9–12行为。
- Task6在app边界把catalog模板转无key的 `GraphInput.Providers` 模板输入，CompileView按accounts有序数组实例化实际账号Route/default，不用provider排序或凭据是否可用选首项。Loaded.Graph只保留声明、无accounts/auth，不是生产路由真相；configured/credentials不反向导入catalog，不新增Loaded.Input/第二Runtime/旧Graph构造兼容。
- Task6固定 `app.NewRoutingDispatcher(cfg config.Loaded,st *store.Store,q *store.CompletionQueue,secret []byte,runtime *session.Runtime) (*Dispatcher,error)` 与private `newRoutingDispatcher(cfg config.Loaded,st *store.Store,q *store.CompletionQueue,secret []byte,runtime *session.Runtime,hooks seams) (*Dispatcher,error)`；既有seams仅追加 `accountsPath string; catalog []catalog.Template`。Serve将绝对accountsPath及同一已验证catalog传入private构造，exported构造保留静态Runtime harness用途；不从Ref猜路径/重读另一catalog/nil时暗建Runtime。
- Task6固定 `newRoutingSnapshotProducer(cfg config.Loaded,path string,st *store.Store,d *Dispatcher,q *store.CompletionQueue,runtime *session.Runtime) (*SnapshotProducer,error)` 与 `newRoutingSnapshotProducerWithBudget(cfg config.Loaded,path string,st *store.Store,d *Dispatcher,q *store.CompletionQueue,runtime *session.Runtime,check func(control.Snapshot) error) (*SnapshotProducer,error)`；保留既有budget callback seam。`serveRuntime.newRoutingDispatcher` 追加同一 `*session.Runtime`（在secret后），`newRoutingProducer` 追加同一Runtime（在queue后），返回类型分别仍为`(*Dispatcher,error)`/`(snapshotProducer,error)`，生命周期Start/Stop/Wait不变；全部callers同期迁移。HTTP edge/Router/snapshot持同一个Runtime，不留生产Graph字段，测试callback不成为生产绕过内部事实/512KiB门禁的路径。
- Task6的 `CurrentSelection(endpointID string) (store.EndpointSelection,bool)` 保持，false是真正无选择/nil cell。空账号删除选择行但保留bindings/history；失效saved账号在有账号时按有序首项重置并记reset_from，对齐写失败无选择/503 store_unavailable/0派发；坏accounts/不可读或畸形storage拒启动。零账号Core正常ready/模型声明可用，valid data请求503 no_account/安全提示/0派发且不造request/binding行。
- Task6仅app内部 `validateRoutingStaticSnapshotBudget(cfg config.Loaded,view *configured.View,path string,s control.Snapshot) error` 分离真实schema3/View静态事实+512KiB序列化预算与旧API2 decode门禁；保留历史动态预算/遥测降级/准入规则。不得跳过坏metadata/超大候选/序列化失败、造账号或空ID选择；API2 DTO/schema/decoder/路径/wire字段和兼容契约不扩张，不发布临时nullable wire。所需改动超出最小内部适配或必须新增字段时STOP报告；正式nullable wire由18–19承担。
- `opencode.Input{View *configured.View; Limits map[string]configured.Limit; DataTokenPath,TargetPath string}`；`Generate(Input) ([]byte,error)`、`Service.Preview(ctx context.Context) (Preview,error)`、`Service.Apply(ctx context.Context,previewID string) (ApplyResult,error)`；`Preview{PreviewID,Path,Action string; Before,After json.RawMessage; Warnings []string; Fragment json.RawMessage}`；`ApplyResult{BackupPath *string}`。
- API3 `SelectionSummary.Current/Default *string`，零账号时均null；generation/selected_at 无已发布选择时 null；`SelectionResult.Previous *string`，无选择恢复成功previous=null，成功切换current为string、generation仍int64。正式DTO/OpenAPI/strict decoder/生成类型归18，快照投影/roundtrip归19；6不提前改API2 wire。不把 null 当无效 id，也不让历史 provider 字段变 nullable。
- `control.LimitDTO{Context,Output int64}`；`AccountActivityDTO{Account string; Sessions,PromptTokens,UsageUnknownSessions int64}`；`EndpointConfig` 加 `Model string; LimitDefault,LimitAdvertised LimitDTO; LimitCustom *int64; OpenCodeSync string; ActiveByAccount *[]AccountActivityDTO`（null=聚合不可用）；sync 枚举精确为 file_in_sync/file_out_of_sync/never_written。
- `control.CatalogTemplateDTO{ID,Name,BaseURL,WireModel string; Verified bool; LimitDefault LimitDTO}`、`CatalogModelDTO{ID string; LimitDefault LimitDTO}`、`CatalogDTO{Templates []CatalogTemplateDTO; Models []CatalogModelDTO}`；`Snapshot.Catalog CatalogDTO; Accounts []AccountDTO`。模板与实例分开，公开目录不直接marshal内部Template/Graph。
- `control.AccountDTO{ID,Provider,AuthType,CredentialState,CredentialReason string; OpenCodeRef *string; OpenRouterQuantizations *[]string}`：精度json字段omitempty，非OpenRouter=nil pointer→omit；OpenRouter default=pointer to nil slice→null，nondefault=pointer to规范slice→array。OpenCodeAuthEntry/ProbeResult沿原；`AccountMutationDTO{Account AccountDTO; Warnings []string}`、`AccountDeleteDTO{Warnings []string}`，warnings非nil/必有；HTTP201/200与exact DELETE见B §6。
- `control.OpenCodeAuthEntry{ID,Type string}`；`ProbeResult{State,ErrorCode string; HTTPStatus *int64; DurationMS int64}`，只安全结果，不含上游原body/key。
- `control.ConfigPreview{PreviewID,Path,Action,Before,After,Fragment string; Warnings []string}`：before/after/fragment为Core生成的JSON文本；`ConfigApplyResult{BackupPath *string}`。不把json.RawMessage当生成器的[]byte/整数数组，也不返回非router内容；opencode内部RawMessage在回调适配层转这些安全文本。
- `control.AccountAuthInput{Type string; Key,Ref,Env *string}`；Go `AccountCreateInput{ID,Provider string; Auth AccountAuthInput; OpenRouterQuantizations *[]string; PrecisionPresent bool}`原pointer/slice语义不变（PrecisionPresent json:-，strict decoder从raw字段存在性设置，explicit null也true）；非OpenRouter present即400。Go `PrecisionInput{Quantizations []string}`仍必含json字段/null→nil、[]拒绝。raw OpenAPI/生成TS：create `openrouter_quantizations?: string[] | null`，PUT `quantizations: string[] | null`（required）；数组均minItems=1，raw items仅string、不enum/引用Quantization，不声明uniqueItems。服务器boundary统一调用`credentials.NormalizeQuantizations`，trim/lower后按固定12枚举校验、去重/固定排序，空项/[]/未知值仍400，不回退default。生成`Quantization`类型用于规范输出（AccountDTO仍`openrouter_quantizations?: Quantization[] | null`）及UI内部已规范数据，不窄化HTTP raw输入；boundary转credentials值并释放key引用，不发送presence标记。
- 默认id的实施方案：未手改时客户端把id空串交Core分配，Core在MutationMu内从accounts+retired选第一个未用编号，201回传实际id；手改id严格P3、存在/retired返回409。客户端建议只是placeholder，不能以不含retired的快照保证id可用。
- `control.NewAPI3Handler(deps API3Deps) http.Handler`：deps含 `Source SnapshotSource; Token,Host string; Switch SelectionSwitch`；下面函数字段均显式，无app导入或key来源文件解析。
  - `CreateAccount func(context.Context,AccountCreateInput) (AccountMutationDTO,error)`；`ReplaceAuth func(context.Context,string,AccountAuthInput) (AccountMutationDTO,error)`；`SetPrecision func(context.Context,string,PrecisionInput) (AccountMutationDTO,error)`；`DeleteAccount func(context.Context,string) (AccountDeleteDTO,error)`。
  - `SetLimit func(context.Context,string,*int64) (EndpointConfig,error)`；`AuthList func(context.Context) ([]OpenCodeAuthEntry,error)`；`Probe func(context.Context,string) (ProbeResult,error)`。
  - `Preview func(context.Context) (ConfigPreview,error)`；`Apply func(context.Context,string) (ConfigApplyResult,error)`；app负责适配opencode service，control不循环导入app。
- TUI `Screen = "overview"|"sessions"|"requests"|"providers"`；`Row{key,text,tone?,target?,selectable?}`，tone 为 normal/dim/accent/warn/error；`PageProjection{rows:Row[];selectedKey:string|null;maxOffset:number}`。
- `routeKey(context:KeyContext,key:string):Action`、`routeMouse(target:HitTarget,event:"down"|"scroll",direction?:"up"|"down"):Action`；Action 覆盖 screen/select_move/scroll_by/select/activate/open_switch/confirm/cancel/help_toggle/quit/interrupt/refresh/search/text/表单操作，只有 applyAction 改状态。
- `MutationFetch = (url:string,init:{method:string;headers:Record<string,string>;body?:string;redirect:"error";signal:AbortSignal})=>Promise<HttpResponse>`；`Outcome<T> = {kind:"ok";result:T}|{kind:"http_error";status:number;code?:string;message?:string;fragment?:string}|{kind:"unknown"}`；SwitchOutcome=Outcome<SelectionResult>。
- `selectAccount(options:{fetch:MutationFetch;baseUrl:string;token:string;endpoint:string;account:string;signal:AbortSignal}):Promise<SwitchOutcome>`；不冒充当前只读FetchLike，严格decode响应。
- `AppSource.selectAccount(endpoint:string,account:string):Promise<SwitchOutcome>`；`createAccount(input:AccountCreateInput):Promise<Outcome<AccountMutationDTO>>`；`replaceAuth(id:string,auth:AccountAuthInput):Promise<Outcome<AccountMutationDTO>>`；`setAccountPrecision(id:string,quantizations:string[]|null):Promise<Outcome<AccountMutationDTO>>`；`deleteAccount(id:string):Promise<Outcome<AccountDeleteDTO>>`。TS raw请求类型来自生成schema，create精度可选string[]|null且无Go的PrecisionPresent字段，PUT精度required string[]|null；客户端可先规范化，但HTTP签名/生成类型不提前拒合法大小写/首尾空白/重复值。响应decoder仍验证OpenRouter required-null/规范Quantization数组、其他provider省略。
- `AppSource.listOpenCodeAuth():Promise<Outcome<OpenCodeAuthEntry[]>>`；`setContextLimit(endpoint:string,hundredK:number|null):Promise<Outcome<EndpointConfig>>`；`previewConfig():Promise<Outcome<ConfigPreview>>`；`applyConfig(previewId:string):Promise<Outcome<ConfigApplyResult>>`；类型从生成schema导入，ConfigPreview/ConfigApplyResult为opencode DTO对应OpenAPI名称；synthetic全部unknown、不联网。

## 执行与命令约定

- **34 个任务**，编号是身份不是执行位置，依赖以末尾全34任务表为准；M1剩余顺序7→8→6→9→10→11→12→13。每个功能任务先写命名测试→跑出对应RED→最小实现→GREEN→review→一个本地task commit。Task5状态另记，其余命名测试是未来新增/迁移契约，不声称已通过；原checkbox不替代既有执行ledger。
- 执行委派采用 implementer-first：每个已定任务交 fresh implementer，tester/reviewer 验证；只有 IMPLEMENTER_BLOCKED 的具体证据或不可分解跨子系统复杂问题才升级 General，提示中写 Escalation reason。契约未决回用户，不叫实现者裁决。
- 所有命令在功能 worktree 根目录执行（Task 1 的 git 命令在 main repo）；工具的 workdir 指定 cwd，不用 `cd ... && ...`。以下是运行时变量而非可留空占位：`WT=$HOME/Git/How/How/ModelRouter/model-router-tui-provider-accounts`；`TMP` 由该次 `mktemp -d` 返回。
- `F=go run ./scripts/verify fast`；`I=go run ./scripts/verify integration`；`R=go run ./scripts/verify race`；`TS=bunx tsc --noEmit -p tsconfig.json`；`PY=python3 -m unittest discover -s scripts/live_opencode/tests -p 'test_*.py' -v`。执行时运行等号后的完整命令，不把 F/I/R 当 shell 别名。
- 单文件Bun与定向Go命令均已逐任务列出；Go整包验证移除-run，race在该相同完整包列表前加-race -p=1。所有新增测试须先观察命名断言RED，不能以“没有匹配测试”的exit0充当GREEN。
- 关卡报告保存原始安全输出/exit code/耗时/Go package 和 test+subtest pass-events/Bun passed failed skipped/Python Ran tests/TS 诊断数；不把包数当测试数，不拿旧文档的 2072/269 当新基线。
- M0 为取得 Go 成功数，额外运行 `go test -json ./internal/... -count=1`、`go test -json ./tests/integration -count=1`、`go test -json -race -p=1 ./internal/... ./tests/integration -count=1`；按 `Action=pass` 且 Test 非空统计，并单列 package-pass 和 skip/fail。该重复计数运行也必须报告失败，不能覆盖 verify 的失败。
- 后续只运行明确本地测试；不调用 verify live，不执行默认 `scripts.live_opencode run`（会走真实 .env/人工费用路径），不调用 package 归档。新 synthetic runner 入口仅在 Task 32 明确测试构建身份后可用。
- 每个M1 checkpoint均运行受影响包全量及相同包列表的 `go test -race -p=1`（有tag则两者相同tag），并复用Task13所列八个Core包完整tests/race、PY、app/control/integration全量发现及其完整race；`go test ./... -run '^$'`只作显式compile-only门禁，不能算测试GREEN。after-6例外必须填实际失败名/断言/wire因果/独立通过的Core启动功能证明/M2 owner18或19或20，不预批准名称、不替代整包提交门禁；唯一既有race-only skip不扩大。

### M1公共checkpoint命令（未来执行；本轮NOT_RUN）

7/8/6/9/10各Task的定向RED/GREEN后运行以下完整命令；11/12同样遵守受影响整包/race提交门禁，13汇总不代替逐Task验证。受影响包超出列表须补全量及相同race，不以仅定向`-run`充当提交gate。

```text
go test ./internal/config ./internal/configured ./internal/credentials ./internal/session ./internal/store ./internal/catalog ./internal/upstream ./internal/gateway -count=1
go test -race -p=1 ./internal/config ./internal/configured ./internal/credentials ./internal/session ./internal/store ./internal/catalog ./internal/upstream ./internal/gateway -count=1
python3 -m unittest discover -s scripts/live_opencode/tests -p 'test_*.py' -v
go test ./internal/app ./internal/control ./tests/integration -count=1 -v
go test -race -p=1 ./internal/app ./internal/control ./tests/integration -count=1
go test ./... -run '^$'
```

前两项/PY/全部编译与race必须通过。7/8当前schema2 startup保持不变，无新增回归可暂存；6完成后仅逐例证明API3尚未迁移的app/control/integration普通测试发现可列M2清单，不放宽受影响整包tests/race提交gate。无配置/startup/storage/功能/安全/doctor-source/编译/Python/race/TUI/TS例外；不能据未运行命令写GREEN。

---

## M0 — 隔离与基线（2 任务）

**历史步骤保留：** Tasks1–4的原审批门禁/身份/预算/证据不重写、不重跑；其中“等待M1放行”已由2026-10-13当前批准说明取代，不作为当前M1未获批准的结论。

### Task 1: 已有分支隔离与输入身份
**依赖：** 用户已审阅通过R1.2并批准M0/M0.5；先完成指定H/B/P修订与只读校验，无需再审批同一范围。本次文档委派不执行。**Files:** 执行时仅worktree元数据、同路径的四份输入副本，不修改main文件。
**Interfaces:** 输出 WT、基线 SHA、四文件 hash、初始 status/worktree 清单给后续任务。
- [ ] 只读复核 `git status --short`、`git branch --list --verbose`、`git worktree list`、`git rev-parse main feature/tui-provider-accounts`；此身份比较是 baseline reset 之后、首个 feature 提交之前的检查，此时两 SHA 必须等于 `343974fd2d7af24ea94b72ff52a15c9e5e888b1a`。首个获批的 race-only 测试 commit 落盘后，M0 需独立记录当时 feature HEAD 及其 parent，不得再要求 feature 永远等于 main。
- [ ] 用 `ls "$HOME/Git/How/How/ModelRouter"` 核对父目录，确认 WT 不存在/未被占用；执行 `git worktree add "$HOME/Git/How/How/ModelRouter/model-router-tui-provider-accounts" feature/tui-provider-accounts`，不带 -b。
- [ ] 在 WT 创建缺失的 docs/superpowers/{specs,plans} 父目录，仅复制 H/B/A 与本计划；不复制 .github/.agents/node_modules/真实配置或 state。
- [ ] 用 `shasum -a 256` 比较 main 与 WT 四文件；R1.2执行前校订原始输入H=08c277e745d27a3c891cf2c60d05795b6f37367dc25857ad6fa4ace1a0db9c2d，B=0e0d2abe12f3fa9d6838c804a21e29116fca0d6c0e91a04629d27c2ad822a53e，未改A=048176335165717ded6577cd30a7c4ef788657285219ff635c917c923f890d39；P hash在复制时计算并比较（不在P中硬编码自身hash）。保存R1.2执行前校订原始身份/hash快照；M6 B10事实补充另记diff/新hash，不覆盖原始快照，也不要求未来B副本永远等于原始hash。
- [ ] 验收：WT HEAD/branch 正确、tracked diff 空、只有四份副本 untracked；main 原三工作流 diff 仍原样。分支/哈希/路径不符停止，不 checkout/reset/clean/re建分支。

### Task 2: M0 全量基线与成功计数
**依赖：** Task 1。**Files:** 仅本次私有临时输出目录，不改产品/测试。**Interfaces:** 基线命令/计数/输出供所有关卡比较。
- [ ] 核对 Go/Bun/Python 原生版本；不打印环境；日志目录由 `mktemp -d` 在获批临时父目录中创建，0700，文件0600。
- [ ] 执行 `bun install --frozen-lockfile`；必须 exit0 且 bun.lock/package.json 没有变化；缺依赖/锁不符先报告，不改锁。
- [ ] 分别执行 F、I、R、TS，保留每项完整输出；期望分别出现 `verify: entry=fast OK`、`verify: entry=integration OK`、`verify: entry=race OK`，TS exit0/0诊断。
- [ ] 按命令约定补跑三个 Go JSON 计数命令，记录 test/subtest pass-events、skip、fail 和包数；Bun/Python 不沿用历史数字。
- [ ] 为后续 Python 增基线 PY，记录 Ran N tests/OK；这是附加离线检查，不代替 H 四条关卡。
- [ ] 任何基线失败立即报告具体名字/输出并停止，不修基线。成功时交 M0 报告，再进入获准的 M0.5；没有安装/测试记录不得写 PASS。

## M0.5 — 真实 OpenCode 自定义 provider 前置核实（2 任务）

### Task 3: 核实工具能力与零费用安全边界
**依赖：** Task 2；指定修订已完成并校验，M0.5及临时工具范围已获批准，不再重复审批。**Files:** 执行时仅`$TMP/preflight_cli.py`与私有证据，不修改repo测试/产品。
**Interfaces:** `python3 "$TMP/preflight_cli.py" --opencode /opt/homebrew/bin/opencode --case retry-429 --fault-mode persistent`；case为retry-429/retry-504/tools-shape/go-usage-limit，fault-mode为persistent/two-fail-then-success，retry场景可加`--tool-continuation`。M0.5真实CLI custom provider直连stub，无--core；M2/M6增加Core时另记binary/source身份，不冒称packaged qualification。
- [ ] 复核现有helper与工具授权范围，复用child_environment/OwnedProcess/sandbox/成功SSE形状，临时fault逻辑独立；不调用生产capture_identity/plan来绕过archive/native要求，不download/install探针资产（包括在线补齐）或读用户cache/data。Task2的M0 bun frozen安装另行适用，不在M0.5补装。
- [ ] 核实 OpenCode --version=1.18.35、resolved path、binary SHA、离线 adapter 资产；身份命令也用临时 HOME/XDG。缺资产停止，不安装/下载、不读用户缓存。
- [ ] 不构建旧Core；以resolved CLI path/version/SHA256、probe SHA256/参数标身份。若后来确需Core先说明证据目的，须sandbox且记hash，不能把旧Core的502当CLI504。缺offline adapter资产停止，不拿用户缓存补齐。
- [ ] 对临时 harness 先写断言自检：`test_public_network_denied`、`test_error_sequence_bounded`、`test_evidence_redacts_sentinels`；确认故意公网地址被拒绝、每子场景24次/总deadline180秒与每批64次/20分钟任一超限停止、四批计数独立且预算运行中不可改、报告无 key/token/header 原值。180秒验证整个场景而非每attempt重新起表。
- [ ] clean HOME/XDG白名单禁update/models/project config/plugins/MCP/LSP/代理；分别证明OpenCode和stub的network deny是OS拒绝不是timeout（后来Core参与也证明），核现有sandbox helper针对CLI/Core差异，不假设一次证明覆盖所有进程。仅自有literal 127.0.0.1/[::1] ports，无redirect。
- [ ] 开跑前锁定429/504/工具形状/用量超限四批及全部子场景清单/预算（budget immutable）：每子场景≤24次实际入站local chat POST、总deadline≤180秒；每批≤64次、≤20分钟，四批独立、不共享/挪用、不把批次64当子场景64，providerrequests0/费用0。预算耗尽后不得再发请求，未完成或超限即停止NOT_PASS，不运行后提高/重置预算。fake key放私有临时配置/file引用，不argv/CLIenv；只记roles/lastrole/count/status/相对monotonic时间/headers presence-equality-stability bool或tempHMAC，无messages/toolargs/output/reasoning/rawIDs/token。owned进程组/端口/安全files清理失败NOT_PASS。

### Task 4: 429/504/工具/GoUsageLimitError 实测与 M0.5 汇报停止
**依赖：** Task 3。**Files:** 临时探针/私有证据。**Interfaces:** 结论给Task11/12/14/33；身份绑定真实CLI/probe，不存在基线Core资格证据。
- [ ] 按开跑前锁定的四批运行：429批和504批分别保留persistent、two-fail-then-success及各自tool continuation retries，工具形状批保留tools-shape/双头/跨session，用量超限批保留go-usage-limit；不能删原子场景或将四批合成一个64次/20分钟批次。无retry-after，应用层上限5及约2/4/8/16/30秒只作分层对照，SDK retry不能排除叠加；持续失败实际wire次数不预断≤6。CLI收到的必须是stub直接429/504，不经旧Core502。
- [ ] 每次重试比roles/count/lastrole、两个会话头presence/equality/stability；分别记录应用层重试、SDK层可见重试以及stub实际总入站次数/间隔（含初次和工具续请求），不能归因者明确不可观测、不凭总数反推。raw值只短时比较或tempHMAC，报告无原值。请求只能到owned stub，不把CLI重试归给Router（本阶段无Router），也不仅因SDK叠加总数超过6判程序bug。
- [ ] tools-shape用真实read tool只读临时marker，断言assistant/tool顺序与续请求；另起session核双头内部相等、session之间不同/不串。marker命中只存bool，不保留工具参数/输出或message摘要。
- [ ] go-usage-limit核公开1.18.35 envelope及HTTPstatus/body关联，实测custom path是否识别/是否retry、次数/间隔；仅出现名字或SDK定义不是识别证据。路径不能识别则明确NOT_RUN/报告，不虚构该错误资格PASS。
- [ ] 用Task3参数运行各子场景；记录CLI/probe SHA/参数、开跑前锁定的批次/子场景预算与总deadlines、分层retry和实际总入站observed/exit/elapsed/cleanup/安全scan。每子场景≤24次/总180秒、每批≤64次/20分钟且独立；exit0+完整事件+cleanup=true及原判据满足才有相应PASS，超限停止NOT_PASS、不运行后调高。未重试可符合B预留可能性，但必须有真实CLI识别结论。
- [ ] 历史门禁：与 B §3.6 假设不符、缺证据/清理失败任一发生，报告并停止；全部符合也须提交M0+M0.5汇报，当时等待M1明确放行。**当前override（2026-10-13）：M1已批准、Task5已review/commit，不重跑本Task或重复索取M1批准；GoUsageLimitError NOT_RUN及未捕获outer probe exit仍保留，不追补假PASS。**

## M1 — Core 数据层（9 任务）

### Task 5: 四家目录冻结与 routertest 注入
**依赖：** Task 4 用户放行。**Files:** Create `internal/catalog/{catalog.go,catalog_test.go,override_routertest.go,override_product.go,override_routertest_test.go,override_product_test.go}`、`internal/app/{test_build_routertest.go,test_build_product.go,test_build_test.go}`；Modify `internal/app/run.go` version 输出。
**Interfaces:** Builtins/Load/Template；产品输出 `test_build=false`，routertest 输出 `test_build=true`；无网络目录读取。
**当前记录（非本轮复跑）：** 已审计符合B §3.1，P2 bounded/regular override read已关闭、review clean；既有progress记Task5本地commit `28bbdcd0bd32cc3f5ab26d7310a4be7673a8b4bb`，parent `68007bd003a39d53db30c045c9f5182afdbcd6d0`。证据在ignored `task-5-report.md`/`task-5-review.md`/`progress.md`；保留下面原测试契约，不改checkbox冒称本轮PASS、不重写commit。
- [ ] RED：`TestCatalogFrozenFourProviders` 精确断言 B §3.1 四个 URL/wire model/上下文/输出、默认1M/384K、Go 会话 header、OpenRouter Verified=false，返回值修改不污染常量。
- [ ] RED：`TestRoutertestDropsUncoveredAndNonLoopback` 置routertest tagged测试，覆盖 127.0.0.1/[::1] 允许、hostname/public/URL userinfo拒绝，未覆盖模板移除；`TestProductIgnoresTestCatalog` 置!routertest测试，验证产品设置env无效。redirect/代理在Task19/32测传输，不把URL解析当重定向测试。
- [ ] 运行 `go test ./internal/catalog -run 'TestCatalog|TestProduct' -count=1 -v` 与 `go test -tags routertest ./internal/catalog -count=1 -v`，先观察缺符号/行为 RED。
- [ ] 最小实现：沿用 configured.CanonicalBaseURL；override 只取模板覆盖，不能复活未验证任意模型；固定四家默认宣告不因测试移除而下降。headers/body/reasoning_field 注释列 B/profile/已有公开结论来源，没证据的值停止询问，不读真实 opencode.json。
- [ ] 冻结记录逐家列headers/body/reasoning_field实际常量及来源定位；Go的x-opencode-session={session}来自profile第2行，common reasoning_content默认来自routing_graph.go:108-110/现有adapter，fixture.py:21的low/max_tokens是测试入口body，不凭它增加生产模板参数。OpenRouter reasoning_details/backend pin没有真实证据，保留原样透传/未验证，不写假PASS。
- [ ] GREEN：上述命令全过；`go test -tags routertest ./internal/app -run '^TestTestBuildIdentity$' -count=1` 断言 version 标记真；产品对应测试标记假，不通过真的打包来验证拒绝。
- [ ] `go test -race -tags routertest ./internal/catalog -count=1` 全PASS无race；测试覆盖不会被产品tag测试的skip替代。

### Task 6: schema3、入口 body、init 与 fixture 同期迁移
**依赖：** Tasks5/7/8，整个002先冻结，Task7/8旧schema2启动保持可用后才切换。**Files:** 保留原 `internal/config/{config.go,loaded.go,*_test.go}`、`internal/configured/{routing_graph.go,routing_graph_test.go}`、`internal/upstream/{assemble.go,assemble_test.go}`、`configs/{example.toml,example-v2.toml}`、`scripts/live_opencode/{fixture.py,tests/test_fixture.py}`；Create `internal/configured/{view.go,view_test.go}`、`internal/session/{runtime.go,runtime_test.go}`（初始NewRuntime/Load测试随接口迁入）；Modify `internal/session/{router.go,router_test.go}`及全部constructor/no-selection测试、`internal/store/{selection.go,hot_switch_test.go}`及删除测试。
**消费者/fixture ownership：** `internal/app/{serve.go,dispatch.go,routing_snapshot.go,snapshot.go,snapshot_budget.go,registry_cli_configured.go,doctor.go,integrate.go,run.go,use.go}`及共享accounts→View组合；所有受影响app测试（含hot_dispatch/hot_cli/hot_log/use/snapshot_configured/snapshot_budget/snapshot_composition_proof/configured_serve/config_document/cli/integrate_v2）、`tests/integration/{router,hot_switch,fault}_test.go`、`tests/platform/configured_pairing_test.go`全部同期迁移。不新增API3/DTO/OpenAPI/type generation，不改002，不提前实现mutation/锁并发/最终精度/CLI auth或limit。
**Interfaces:** 原ParseLoaded/Loaded、EndpointSpec.Model/Body、Route.EndpointBody及server路径规则不变；承接公共接口中CompileView/初始Runtime/RouterDeps/所有app构造签名/内部预算校验/无选择DML，初始View只发布一次，不提供任意publish/reload API。
- [ ] RED：`TestSchema3MinimalAndMultipleEndpoints` 断言无 providers/models 也合法、main/path 默认、未知字段/重复 TOML/未知模型拒绝；`TestSchema2RejectedWithUpgradeHint` 指向 schema3，离线无凭据 I/O。
- [ ] RED：`TestEndpointBodyOverlayPrecedence` 断言 inbound→模板 provider/model→endpoint 顶层覆盖，嵌套对象整体替换；model/messages/stream 拒绝、n只整数1、大整数/严格JSON规则不退化。
- [ ] RED：`TestInitSchema3MainWithoutAccounts` 验证模板 main、两端口、已有文件不覆盖、0600；`test_schema3_fixture_accounts_and_env_scope` 验证 TOML3、accounts数组/env、retired空、Core env有哨兵且CLI env无哨兵。
- [ ] RED（从9迁入）：`TestViewImmutableAndEmptyAccounts` 保留全部深拷贝/无secret/空图入口与models/账号增删不改1M/384K断言；初始Runtime constructor/Load断言由6的runtime_test.go保留，单次初始View发布、无第二Runtime。Task9保留另外四项并发/精度测试，不重复承接此基础测试。
- [ ] RED（从10迁入startup/no-selection责任）：`TestSchema3ServeWithoutAccounts` 验证真实Core ready、模型及1M/384K宣告、认证valid chat精确503/no_account、transport0次且无非法selection/request/binding写入；`TestSchema3StartupAccountOrderAndReset` 保留旧startup reset_from断言，按accounts文件顺序选首项、无凭据可用性fallback。
- [ ] RED：`TestNoSelectionDoesNotPersistEmptyID` 空账号清除saved选择、nil cell/CurrentSelection false、旧bindings/request_records/用量history逐项保留，Go ID guard与001 CHECK仍拒空provider_id，绝不持久空ID；有账号对齐写失败无选择/503 store_unavailable/0attempt，用户Switch可恢复。`TestSchema3BadAccountsRejectBeforeListen` 坏文件安全拒启动且原文件不改；`TestSchema3MissingEnvDoesNotBlockStartup` 合法缺env账号仍启动，不因startup解析key。
- [ ] RED：`TestSchema3StaticBudgetWithoutAPI2Gate` 零账号与一个OpenRouter/managed_local账号可启动、三个消费者持同一个Runtime；坏内部事实/超大静态候选/序列化失败listen前拒绝，真实512KiB及动态预算断言保留。只最小内部适配，不改API2字段/nullable wire/decoder兼容，无法满足则STOP报告。
- [ ] RED（仅承接23的离线source修复）：`TestProviderListOfflineCatalogAndEndpointList` provider取静态4家并标未验证，endpoint纯schema3声明；config check/integrate --print/endpoint list无credential/SQLite/network/Core I/O。M3的API3 integrate preview边界仍Task24，不提前实施。
- [ ] 运行 `go test ./internal/config ./internal/configured ./internal/upstream ./internal/app -run 'TestSchema|TestEndpointBody|TestInit' -count=1 -v` 和 `python3 -m unittest discover -s scripts/live_opencode/tests -p test_fixture.py -v`，先 RED 后最小改动。
- [ ] 迁入/新增测试另运行 `go test ./internal/configured ./internal/session ./internal/store ./internal/app -run 'TestViewImmutableAndEmptyAccounts|TestSchema3|TestNoSelectionDoesNotPersistEmptyID|TestProviderListOfflineCatalogAndEndpointList' -count=1 -v`，逐名观察RED→GREEN；全部真实构造caller、HTTP edge/model list/snapshot启动预算同期改读Runtime，不留declaration Graph runtime fallback。
- [ ] 实际startup handoff在现有state-dir实例锁内完成：strict accounts/catalog验证→版本化store preflight/已冻结002升级/RecoverInterrupted→CompileView→一个NewRuntime→selection对齐→全部消费者/真实静态预算→两个listen/ready。仅账号结构/ref参与编译，无startup key解析；accounts/storage/内部预算错误安全拒启动，不用API2 decode成败代替Core启动证明。
- [ ] 配置相关 Go/app/integration fixture 同期迁移为 schema3+代码注入目录/临时 accounts；不得把 schema2 引起的失败归 API3。fixture offline预置 accounts 只在 Core 尚未启动时写，routertest overlay私有文件由M1使用；该文件仅提供覆盖URL，不把public profile中的旧默认上限覆盖回模板。
- [ ] 依Global Constraints随Task报告交逐断言row map，涵盖所有受影响config/app/session/store/integration/platform/Python fixtures、构造caller、doctor与预算证明：schema/body/path/安全诊断→schema3 config；auth/ref/union/权限→7 credentials；模板URL/header/model/body/compiler→catalog/configured/upstream注入模板测试；旧minima→固定目录宣告断言；旧custom-provider字段→schema3显式拒绝。每行列旧/新file::test/subtest及等价断言、owner/实测证据；不删/减断言、不把“旧config”当遗漏理由。
- [ ] doctor仅用Task7严格reader/模板ref替换移除的TOML来源，保留filters/单次probe/body caps/redirect/deadline/安全输出全部既有fake测试，无fallback/真实key/真实live；临时偏离写入M1报告，Task24两项测试均过才关闭。
- [ ] GREEN：M1公共checkpoint及全部受影响包全量tests/race通过；Task6额外运行 `go test ./tests/platform -count=1` 和 `go test -race -p=1 ./tests/platform -count=1`，不以compile-only代替受影响platform测试。Python权限/cleanup/环境隔离断言保留。platform pairing fixture为schema3零账号、不往product archive种fake账号/override，保留pairing/0dispatch；缺原生资产的实际archive pairing仍NOT_RUN，不新增skip且不授权打包。示例-v2文件名保留、内容schema3/无账号可启动，不增schema2兼容。独立review/material findings关闭后仅一个Task6本地commit，四输入不stage/commit。

### Task 7: 私有 accounts 文档、retired 与凭据解析
**依赖：** Task5，不依赖6/schema3/Runtime。**Files:** Create `internal/credentials/{accounts.go,accounts_test.go,precision.go,precision_test.go,managed.go}`；Modify `resolve.go`、`opencode.go`、`resolve_test.go`、`ref.go`及引用测试、`internal/configured/routing_graph.go`及managed引用校验测试。
**Interfaces:** AccountAuth/AccountFile/ReadAccounts/WriteAccounts/ValidateAccountProviders/NormalizeQuantizations/ParsePrecision；ReadAccounts缺文件返回version1及非nil空accounts/retired数组，坏文件安全拒绝不修改。`Resolve(context.Context,credentials.Ref) (string,error)` 的managed_local Ref.Path=accounts绝对路径、ProviderID=账号id，每次严格重读/精确匹配、无fallback/keycache；未来View只引用无key。
- [ ] RED：`TestAccountsVersionedStrictArray` 联合ReadAccounts+ValidateAccountProviders覆盖所有层级重复键/未知字段/未知模板/重复id/非法version/active-retired相交；扁平磁盘格式、数组顺序保留、accounts/retired不序列化成null；api/opencode/env分支禁止混入其它凭据字段。
- [ ] RED：`TestAccountsAtomic0600` 临时0600，write/filefsync/close/rename前或自身失败Committed=false/error、旧hash不变、无残留；symlink/FIFO及lstat/read/rename间替换竞态检测拒绝、不跟随新链接。`TestAccountsPostRenameDirectorySyncFailure` rename后dirsync失败Committed=true/error=nil、Warnings=[accounts_directory_sync_failed]，文件为新内容，不伪称旧文件未变。
- [ ] RED：`TestPrecisionNormalizationAndDiskContract` nildefault/非nil[]拒、FP8、12枚举、trim/lower/dedup/固定序、unknown合法非any；空/空项/尾ASCIIcomma/中文逗号/JSON/wildcard/未知值/混合types拒。OpenRouter磁盘defaultomit、非空规范array roundtrip；非OpenRouter字段即使null拒，OpenRouter磁盘null/[]/非规范array拒，retired不变。
- [ ] RED：`TestManagedKeyReadEachRequestNoFallback` 改文件后下次取新key，不缓存；OpenCode OAuth拒绝、不跨env/file回退；key空/1025/非ASCII/空白拒绝，错误不含值。
- [ ] 运行 `go test ./internal/credentials -run 'TestAccounts|TestManaged|TestPrecision' -count=1 -v` RED；复用ReadPrivateFile/ValidKey/strictJSON，实现精度纯parser和有限原子writer。WritePrivateFile只创建不替换，不能充当原子writer；write结果按rename提交点，不把postcommit warning转error。
- [ ] 保留旧schema2 config/app/integration启动测试；新增等价auth/ref/union/env/file/opencode lexical/权限断言给6迁移使用，不在此删旧config测试。不改EndpointSpec/schema3/init/fixtures/View消费者；仅additive managed ref校验，credentials不导入catalog，坏文件/missing file非nil空数组及未知template校验均由严格reader证明。
- [ ] GREEN：`go test ./internal/credentials ./internal/configured -count=1`、`go test -race -p=1 ./internal/credentials ./internal/configured -count=1` 及M1公共checkpoint全过，旧schema2 app/integration startup无新增回归；失效env账号结构合法、Resolve失败，Task6启动不解析它；只在线创建验证变量可用。所有reader/Resolve错误无key输出、无source fallback。独立review/material findings关闭后仅一个Task7本地commit，四输入不stage/commit。

### Task 8: M1一次002完整DDL与decision兼容升级冻结
**依赖：** Task7，不依赖schema3/View。**Files:** Create `internal/store/migrations/002_endpoint_settings.sql`、`internal/store/accounts_migration_test.go`；Modify `sqlite.go`、`migrations.go`、`schema_hot_switch.go`、`turns.go`及version-sensitive `hot_switch_test.go`/`configured_schema_test.go`/preflight测试，`internal/app/serve.go`仅锁/启动顺序seams及测试；001只读，无003。
**Interfaces:** store.Open/StartTurn/LoadTurnRequest签名不变；latestVersion=2，仅001→002；endpoint_settings列`endpoint_id TEXT NOT NULL PRIMARY KEY`、`hundred_k INTEGER nullable`（1–10）、`last_written_hash TEXT nullable`（64位lowerhex）；版本化DDL/row/surface完整覆盖新设置表及follow_after_failure。Task15只消费该surface。
- [ ] 验证Core持platform.AcquireLock(state-dir)后才进入preflight/升级且ready之前完成；开发只fake/tempstate。不临时改decision存旧值、不disable CHECK/FK、不ignore/REPLACE、不writable_schema/删库/003。
- [ ] RED：`TestDecisionMigrationPreserves001Rows` 从原001字节建库，写选择/绑定/全部旧decision/用量，升级002后全部原记录逐列相同、原索引定义保留、新设置表存在，新decision能写/读/重启；除批准的request_records兼容重建外其它旧表不变。
- [ ] RED：`TestMigrationUnknownAndChecksumPreserveBytes` 私有副本识别1/2，未知尾版本/checksum/DDL/列索引/行/surface损坏原DB与wal/shm/journal字节权限不变；`TestDecisionMigrationRollbackAtEachStage` 设置建表、重建/复制/索引/ledger/验证/commit故障逻辑数据+schema+ledger回滚、ready=false，不要求sidecar字节相同。
- [ ] RED：`TestMigrationRecoveryAndOldBinaryBoundary` 拷贝前后逐列比含NULL/inflight记录，正常RecoverInterrupted另测只恢复inflight，不把它当迁移丢记录；已知1的旧binary验证逻辑拒版本2，无自动downmigration；`TestMigrationRequiresStateLockBeforeTraffic` 实际启动锁/门禁，竞争Core不升级。
- [ ] 运行 `go test ./internal/store -run 'TestDecisionMigration|TestMigration' -count=1 -v` 得到真实拒绝RED，锁/ready测试另跑`go test ./internal/app -run '^TestMigrationRequiresStateLockBeforeTraffic$' -count=1 -v`；仅注册一次002与版本1/2 surface。ledger有界读取已知数+1（3行），不LIMIT2漏尾未知；拒未知/checksum/不连续账本，不删库重建。
- [ ] 将validateHotSchema/HotRows/projection改按版本1/2严格校验（旧1不接受新decision），私有副本保留已提交WAL内容；不能遍历旧expectedColumns假覆盖设置表。一个002事务DDL/全列拷贝/四请求索引恢复/账本/最终验证后commit；M1记录001不变及002完整字节/checksum冻结，M2不能改它。
- [ ] 迁移而不删减 `TestHotOnlyInitialMigration`/`TestHotSchema`：精确版本1/2、完整新surface、显式冻结001断言，不用“至少”计数。当前schema2 fake Core在lock/preflight/002后ready，竞争Core既不迁移也不serve；账户启动组合/初始View留6。
- [ ] GREEN：`go test ./internal/store ./internal/app -count=1`、`go test -race -p=1 ./internal/store ./internal/app -count=1` 及M1公共checkpoint全绿，覆盖serve锁/ready整包回归，旧schema2仍可启动；报告001文件hash不变、001→002升级链、保留记录数/索引及失败回滚证据；这不是M1允许暂失败项。独立review/material findings关闭后仅一个Task8本地commit，完整002的checksum在View实施前冻结，四输入不stage/commit。

### Task 9: 一个 View 指针与短决策锁
**依赖：** Task6（传递依赖7/8，整个002已冻结）。**Files:** Modify 已由6创建的 `internal/configured/{view.go,view_test.go}`、`internal/session/{runtime.go,runtime_test.go,router.go,router_test.go}`、`internal/upstream/{assemble.go,assemble_test.go}`与focused `internal/app/{dispatch.go,routing_snapshot.go}`并发测试，及冻结body签名所需integration callers；runtime_test.go在此只追加锁/publication测试，不再创建初始Runtime测试或做广泛schema/constructor/fixture切换。
**Interfaces:** 消费6的CompileView/Runtime/RouterDeps/共享app构造；本Task实现真实两锁/publication与actual-account最终精度，产RequestSelection.ViewRevision/frozen finalbody。基础 `TestViewImmutableAndEmptyAccounts` 唯一实施owner改6，下面四项仍9。
- [ ] RED：`TestRuntimeSinglePublicationAllConsumers` 三消费者观察同一revision；进行中请求冻结旧Route，新请求见新图；`TestDecisionLockNotHeldDuringNetwork` 卡住上游不阻塞允许的mutation。
- [ ] RED：`TestAccountPrecisionFinalOverlay` inbound/template/model/endpoint冲突后账号值最终胜出，保留provider其它members；default删除lower quantizations、空provider省略，nonOpenRouter删除顶层provider（包括共享body），有效OpenRouterprovider为null/scalar/array则0dispatch/invalid body；model/reasoning/limits/大整数原规则不变。
- [ ] RED：`TestViewPrecisionDeepCopyAndActualRoute` 两OpenRouter账号精度独立、同账号多入口共享，metadata/ProviderSpec/Route值一致且不被外部slice改写，非OpenRouter无精度；Begin读锁内冻结实际Route/precision/Viewrevision/finalbody，不在dispatch重新按current覆盖。
- [ ] 运行 `go test ./internal/configured ./internal/session ./internal/upstream ./internal/app -run 'TestViewPrecision|TestRuntimeSinglePublication|TestDecisionLock|TestAccountPrecision' -count=1 -v` RED；在6的单View上实现两锁/session内部publication及P15获批末层例外，不另造派发器/Graph fallback/生产任意publish API。
- [ ] 锁序固定：MutationMu→DecisionRW→单会话state.mu→store；mapMu只短时获取/释放且不反向等待；Begin/End登记在决策锁保护内，network/relay不持任一锁。View revision为64字符hex的不含key随机修订身份，换key即使Ref不变也更新，不hash密钥。
- [ ] barrier证明一次publication被三消费者观察、活动请求冻结旧actual Route/body/revision、新决策取新View；网络stall不持decision/mutation/session锁。Task6只携带/深复制精度metadata，不算本Task最终overlay完成；Seq/failed/30秒watch仍11/12。
- [ ] GREEN：`go test ./internal/configured ./internal/session ./internal/upstream ./internal/app ./tests/integration -count=1`、`go test -race -p=1 ./internal/configured ./internal/session ./internal/upstream ./internal/app ./tests/integration -count=1` 及M1公共checkpoint通过，四项原测试断言不减；精度/actual-route/并发失败不属于wire例外。独立review/material findings关闭后交付有实质代码与测试的一个Task9本地commit，不能拿6的基础View工作代替，四输入不stage/commit。

### Task 10: 账号统一 mutation、删除与崩溃恢复
**依赖：** Task7/9（6的startup/no-selection已完成）。**Files:** Create `internal/session/{accounts.go,accounts_test.go}`；Modify `internal/session/{router.go,router_test.go}`、`internal/store/selection.go`仅mutation消费所需、`internal/app/serve.go`及接线测试；Test `internal/store/hot_switch_test.go`。初始Runtime/constructor/startup/无选择删除DML与全部基础测试已移6，不在此重复实施；mutation后端到端断言仍本Task。
**Interfaces:** CreateAccount/ReplaceAccountAuth/SetAccountPrecision返回AccountMutationResult，DeleteAccount返回AccountDeleteResult；消费6已实现的DeleteEndpointSelection/nil cell/启动对齐；next default取有序首项，不按id排序。
- [ ] RED：`TestAccountMutationCommitPublishAlign` 候选编译失败/rename失败不变；对齐SQLite失败磁盘+View已提交、success warning=selection_not_persisted、该入口无选择、下次mutation/启动重试。
- [ ] RED：`TestAccountPostCommitWarningsAndClientCancel` rename后dirsync失败仍publish/align，dirsync+selection双故障顺序固定去重/正常[]；client在rename后cancel不跳收尾、成功（响应不能送达则客户端unknown）、Core有界结束/no background retry。rename前cancel/故障不commit；process crash重启重读file，断电未dirsync不得断言旧/新二选一，首次missing/retired丢失风险报告。
- [ ] RED：`TestPrecisionMutationSharedAccountAndAuthPreserved` 一次create精度+auth原子成功/失败，修改精度所有入口下一请求可见、其它账号/retired不变；replaceauth保留精度；非OpenRouter精度拒、坏文件不从DB猜key；Viewrevision更新但绑定/selectiongeneration/limits/stall起点不变。
- [ ] RED：`TestAccountDeletionGuards` 当前且有其它账号/inflight/finishing三类409 account_in_use及安全原因；唯一且无inflight/finishing可删，所有入口无选择、data503 no_account；历史用量不删除。
- [ ] RED：`TestRetiredIDAndDefaultAllocation` 默认commandcode→-2→-3跳过retired，手动复用409 account_id_retired；换key保持id；第一次账号mutation使所有入口选首项。原启动reset_from失效id断言迁入6的 `TestSchema3StartupAccountOrderAndReset`，不删除或降低覆盖。
- [ ] RED：`TestAccountMutationCrashRecovery` 在预校验/临时sync/rename/发布/对齐间故障后从磁盘重启；`TestDeleteVersusBeginAndSwitch` barrier断言被使用账号不删除、已删除账号不派发，race无报告。
- [ ] RED：`TestDeletionTracksFrozenInflightAccount` 同会话A请求未完、绑定已去B时仍不能删除A；独立按冻结sel.Route.ProviderID记每账号inflight，不能从单个RuntimeObservation.ProviderID和总Inflight反推。计数map成员受DecisionRW保护、成员值用atomic.Int64，并发读锁登记不竞争map写。
- [ ] 运行 `go test ./internal/session ./internal/store -run 'TestAccount|TestRetired|TestDelete|TestPrecisionMutation' -count=1 -v` RED；所有mutation用MutationMu、commit/publish用DecisionRW协调，删除写锁检查+commit+publish。rename后Core自己的finalization ctx复用既有选择5秒边界（use.go deadline/SQLite5000ms busy timeout），不依赖client ctx、所有入口共享一次deadline；超界未对齐入口无选择+warning，SQLite先写再改选择。精度不保存整轮oldprecisionhistory，真实stalltimer无变化在Task12复验。
- [ ] 无选择原语由6实现；本Task保留mutation/deletion端到端证明：最后账号删除后所有入口无选择/503 no_account/0dispatch，对齐失败无选择/503 store_unavailable/0attempt，Switch可恢复。`TestAccountMutationCommitPublishAlign`/`TestAccountDeletionGuards`/`TestAccountMutationCrashRecovery` 等原命名测试不删减；startup基础测试迁6不替代mutation后的warning/cancel/crash证据。正式nullable wire仍M2，无临时API2兼容。
- [ ] GREEN：`go test ./internal/session ./internal/store ./internal/app -count=1`、`go test -race -p=1 ./internal/session ./internal/store ./internal/app -count=1` 及M1公共checkpoint/其它受影响包tests/race通过，全部postcommit/cancel警告分支有证据；坏accounts启动基础证明见6的 `TestSchema3BadAccountsRejectBeforeListen`，crash后重启覆盖仍本Task。warning不能转成503或提示重发mutation。独立review/material findings关闭后仅一个Task10本地commit，四输入不stage/commit。

### Task 11: 续请求失败跟随与完成 seq
**依赖：** Task 8/9/10。**Files:** Modify `internal/session/{router.go,router_test.go,observations.go}`、`internal/app/{dispatch.go,hot_dispatch_test.go}`；Test `internal/store/hot_switch_test.go`。
**Interfaces:** RequestSelection.Seq、RuntimeObservation结果三元组、`End(sel *RequestSelection,activity time.Time,finishReason *string,failed bool)`；Store真实保存decision，不仅内存断言。
- [ ] RED：`TestContinuationDecisionMatrix` 覆盖B §3.6五行，new user/system跟当前、tool/assistant续请求粘滞；凭据不可用且旧!=当前才follow，缺绑定forced_switch。
- [ ] RED：`TestFailureClassificationAndSessionIsolation` 408/429/5xx/connect/timeout=true，400/客户端取消=false；当前没切走的失败不改选择，两个并行会话只失败者跟随，每入站attempt≤1。
- [ ] RED：`TestCompletedSeqWinsAndCarriesAccount` seq2先完成后seq1迟到不能覆盖，绑定到B后A迟到失败不作用于B；进程重启观测清零、不清SQLite绑定。
- [ ] RED：`TestFinishingObservationNotOverwrittenOrEvicted` finishReason与failed/account/seq一起仅接受最大已完成seq，旧tool_calls不能让新B重新finishing；registry容量回收不能丢掉仍在跑完轮的观测而使删除放行。过期/inflight计数按各冻结请求独立释放，不能被较新绑定盖掉。
- [ ] RED：`TestContinuationActualBoundPrecisionAndNextToolUpdate` current=B而绑定A正常时取A精度，A活动请求保持旧冻结、Aprecision publish后新tool/retry取A新精度；失败后合法follow到B取B值。precision不改变绑定/generation、不启动/重置stall计时，不保存整轮旧精度；fake no-matching4xx/503各只有1attempt、无downgrade/自动改选择（503安全映502、upstream_status503），仅已有用户切换后失败跟随语义可用。
- [ ] 运行 `go test ./internal/session ./internal/app -run 'TestContinuation|TestFailureClassification|TestCompletedSeq|TestFinishing' -count=1 -v` RED；包含实际绑定精度测试，End按最大seq更新/减inflight，复用既有safe relay，无匹配不引入特殊fallback。
- [ ] Dispatcher传入基于上游status/连接cause的failed值，不以所有relay error/HTTP4xx一概算失败；不把客户端cancel转救急失败，completion仍一次。
- [ ] GREEN：session/store全量及race、定向app通过；新decision真实DB相同，actual精度/finalbody断言从fake上游观察，不靠mock隐藏迁移/最后覆盖。

### Task 12: 切换后未提交的30秒救急中断
**依赖：** Task 11。**Files:** Create `internal/session/{stalled.go,stalled_test.go}`；Modify `internal/app/{dispatch.go,transport_test.go}`、`internal/gateway/{commit.go,relay.go}`；Test `internal/app/hot_dispatch_test.go`。
**Interfaces:** WatchStalled/CommitGate；内部ErrStalledAfterSwitch；`gateway.RelayOptions` 增 `CommitGate *CommitGate`，committer在真正写header前调用TryCommit，与watch的TryAbort共享短临界区。
- [ ] RED：`TestStalledSwitchTimeline` fakeclock断言29.999秒不中断/30秒中断、起点max(start,noncurrentSince)、A-B-A撤销、A-B-C不重置、迟到continuation从自己start计时；precision mutation既不启动timer也不重置已存在起点/改变绑定generation。
- [ ] RED：`TestStalledCommitRace` header提交即CommitYes，只有header无body也不能中断；CommitUnknown不救急；切换/commit/timeout同刻只有一个status和一次completion。
- [ ] RED：`TestDispatchStalledAfterSwitch504` 卡住RoundTrip和relay首提交两种，返回504 upstream_timeout、内部细因stalled_after_switch、failed=true、后续续请求follow；无切换保留原timeout。
- [ ] 运行 `go test ./internal/session ./internal/gateway ./internal/app -run 'TestStalled|TestDispatchStalled' -count=1 -v` RED，再给现有请求ctx加cancelCause/生产30秒watch；不要跨网络持决策锁。
- [ ] cause安全传给完成观测/测试证据；SQLite error_code仍upstream_timeout，不为细因新增未约定列；释放watch、计时器、response body，无 goroutine泄漏。
- [ ] GREEN：上述定向+session/gateway/race全绿；旧commit、idle/total timeout、cancel回归保留。M0.5只证明CLI会重试，Task33才证明新Router真能救急。

### Task 13: M1 包级关卡与精确失败归属
**依赖：** Task 5–12，M0.5报告及M1用户放行。**Files:** 原测试/fixture修订，不创建通用失败豁免文件。
**Interfaces:** M1报告给Task20；只允许实测的API3未迁移失败，不接受空白checklist。
- [ ] 执行 `go test ./internal/config ./internal/configured ./internal/credentials ./internal/session ./internal/store ./internal/catalog ./internal/upstream ./internal/gateway -count=1`；全部PASS、无新增skip。
- [ ] 执行 `go test -race -p=1 ./internal/config ./internal/configured ./internal/credentials ./internal/session ./internal/store ./internal/catalog ./internal/upstream ./internal/gateway -count=1`；全部PASS/无race，不能只跑session或给store豁免。
- [ ] 执行 PY；accounts fixture/TOML3 同期通过，不能留M2补。
- [ ] 探测 app/control/integration/TUI 全量实际结果：`go test ./internal/app ./internal/control ./tests/integration -count=1 -v`、`bun test --preload @opentui/solid/preload apps/tui`、TS；记录编译失败也属于失败，不可豁免。
- [ ] 同期运行 `go test -race -p=1 ./internal/app ./internal/control ./tests/integration -count=1` 与 `go test ./... -run '^$'`；race/编译全过，后者仅compile-only不算GREEN。受影响整包提交门禁不能用API暂存或Task13迟跑代替。
- [ ] 每条暂存仅after-6经实测的app/control/integration项，填 `包/测试(含subtest)、断言/输出、旧API2字段/路由与API3未迁移的因果、独立通过的Core启动/功能证明、M2责任Task18/19/20`；TUI/TS不在本次例外。配置、startup、signature、race、存储、功能、安全错误立即修/报告，不能笼统写“API失败”或预批准测试名。
- [ ] 预期受影响覆盖面包括现有 TestAPI2ConfiguredGraphIntegrity/TestAPI2WholeLargestRoundtrip、TestHotUsePostTransportNoRedirectRetryAndStrictDTO、TestHotRestartSelectionAndContinuation 与 api2.test.ts 解码；它们不是预先获准失败名单，必须逐例证明因果。
- [ ] 报告新增测试/计数对比、模板证据、002完整hash冻结/001不变、逻辑回滚与preflight字节保护分别证明、rename warnings/cancel收尾/账号精度actual-finalbody覆盖；四Issue已裁决不算运行PASS。任一强制包/Python失败停止，M2关闭暂存清单需0遗留。
- [ ] 下次M1报告记录实际顺序7→8→6→9→10→11→12→13、迁入6的全部测试名/旧断言映射/三消费者同Runtime与零账号ready/503/0dispatch/no-selection持久化证据、API2无新字段/无临时nullable wire；不得把proposal/本计划自检算执行PASS。doctor临时偏离必须列OPEN（严格reader/no fallback/no key输出/全fake local），关闭owner为M3 Task24的两项doctor测试AND通过。保留GoUsageLimitError NOT_RUN/outer probe exit限制，报告后STOP M2，未批准不执行Task14。

## M2 — 控制面、设置与同期消费迁移（8 任务）

### Task 14: N=1 自动压缩与最终配置片段的前置实测
**依赖：** Task13报告后另获M2明确放行；M0.5 harness授权/证据仍有效但不自动放行M2。**Files:** 仅临时probe/配置/安全证据；最终生成源在Task17，先复用现有 `internal/app/integrate.go:84-98` 的最小片段形状。
**Interfaces:** 探针结论给Task15/17/29，身份绑定OpenCode1.18.35及fragment hash；临时case参数明确为本任务新增加的工具接口，没有结果不开始上下文/写入功能。
- [ ] 复用资格harness时沿Global Constraints四批预算：429/504/工具形状/用量超限，每子场景≤24次实际入站local chat POST/总deadline180秒、每批≤64次/20分钟。开跑前锁定已有子场景的类别和预算，不共享/挪用、不在运行后调高；无故障的配置/压缩/工具/reasoning复核归工具形状批，不删下列四case或为凑批增加场景。分别记应用/SDK可见retry与实际总入站，隔离/隐私/cleanup及零费用不变。
- [ ] 为M1后的Core新建TMP并运行 `go build -tags routertest -trimpath -o "$TMP/router" ./cmd/router`；只给假账号/ROUTER_TEST_CATALOG回环URL，核binary hash/test_build=true。M0.5直连CLI证据不含Core，不能当M2新Core证据；所有参与进程独立证明sandbox。
- [ ] 先用拟最终fragment（@ai-sdk/openai-compatible、file:data-token、router、limit100000/384000）测试配置接受；禁止改成fixture的output小值来假证N=1。
- [ ] `n1-compaction` probe移除OPENCODE_DISABLE_AUTOCOMPACT，compaction.auto=true、不设reserved；本地usage分阶段推过68000，并断言压缩请求出现/时机、工具历史保留；同时记录B例N3约268000阈值。不只看配置schema接收。
- [ ] `final-fragment-tools-reasoning` 不使用fixture额外 reasoning/interleaved/variants 打补丁；用合成tool loop/reasoning delta证明最终片段能力。若最小片段不支持，报告最小修订/扩展来源，未审批不写猜测字段。
- [ ] `json-jsonc-merge` 在临时全局config同目录放冲突/不冲突json+jsonc，实测OpenCode1.18.35的加载优先/深浅合并；这是OpenCode加载行为characterization，不是Router写入验收，不调用OpenCode `PATCH /config` 作为Router拒写证明。Router仍按B §5/13.4拒绝含注释/尾随逗号的目标文件，由Task17真实 `Service.Preview/Apply` 的 `TestApplyRefusesUnsafeFiles` 证明，并在Task21闭合；Task14不提前实现写入器。`config-reload` 在同一存活OpenCode服务改配置并观察是否加载，再重启对照，不用新起CLI证明热加载。
- [ ] 临时入口增加上述四case是M2测试工作；命令 `python3 "$TMP/preflight_cli.py" --opencode /opt/homebrew/bin/opencode --core "$TMP/router" --case n1-compaction`，其余换case；0exit/真实请求事件/cleanup/安全scan完整。
- [ ] 身份不符、公网被允许、工具/reasoning/压缩不符合或热加载证据不足：停止依赖任务，报告，不自行改设计。即使支持热加载，同步命名仍只说明文件一致。

### Task 15: 复用002入口设置的上限/同步行为、宣告与无选择持久化
**依赖：** Task 14/8。**Files:** Create `internal/store/{endpoint_settings.go,endpoint_settings_test.go}`；Modify `internal/session/runtime.go`、`internal/app/serve.go`；消费Task8在M1已冻结的002，不改迁移文件/checksum/账本定义。
**Interfaces:** 消费M1已完成的001→002升级与设置surface；实现EndpointSettings Load/Put、`Router.SetContextLimit(ctx context.Context,endpoint string,hundredK *int64) (configured.Limit,error)`，沿MutationMu、SQLite先行。
- [ ] RED：`TestEndpointSettings002UpgradeAndRestart` 从原001升级批准的002，原记录/索引保留、request_records仅有批准的decision兼容DDL变化，其它旧表不变；最后写入hash/自定义值重启保留；分别验证版本1/2及unknown/checksum拒绝，不另加迁移。
- [ ] RED：`TestContextLimitBoundariesAndDefault` 0/11/非整数400，1=100000、10=1000000、null恢复默认；output384000不变；未知入口404，账号增删不改上限。
- [ ] RED：`TestContextLimitPersistenceFailureNoPublish` SQLite失败内存/宣告不变；修改成功file_out_of_sync，未写入never_written；重新读文件计算一致性而非只信DB旧flag。
- [ ] 运行 `go test ./internal/store ./internal/session -run 'TestEndpointSettings|TestContextLimit' -count=1 -v` RED；在Task8已建settings表上实现上限/同步读取、写入与宣告行为，不重复DDL或改002 checksum，不将真实文件内容或token存DB。
- [ ] 默认/fallback选择仍由统一Switch/对齐持久化，no-selection由删除选择行表达；不改旧provider_id CHECK允许空字符串。
- [ ] GREEN：store/session全量/race；升级拒绝仍保留文件；Task14证据支持N1，不能沿用Graph中output≤context约束来拒合法自定义值。

### Task 16: 全历史60分钟活跃成本聚合
**依赖：** Task 11/15。**Files:** Create `internal/store/{activity.go,activity_test.go}`；Modify `internal/store/snapshot.go`、`internal/app/routing_snapshot.go`、`internal/app/snapshot_budget.go`。
**Interfaces:** ActiveByAccount返回AccountActivity；失败=nil不可用，空成功=[]，不是同义。
- [ ] RED：`TestActiveByAccountWindowAndLatestKnown` 精确now-60min边界纳入、早1ms排除；同会话取最近已完成且prompt已知记录，更新的未知不抹掉之前已知；无已知则UsageUnknownSessions+1。
- [ ] RED：`TestActiveByAccountEndpointIsolation` 当前绑定到目标者排除在CLI/TUI求和层验证，多入口独立，同会话一次计数；历史retired账号记录仍可求和、不得仅查recent50。
- [ ] RED：`TestActiveByAccountReadFailureUnavailable` 读失败不返0；`TestActiveAccountsSnapshotBudget` 多账号/历史组合仍≤524288，统计降级只影响成本/本地数据，不改ready或路由。
- [ ] 运行 `go test ./internal/store ./internal/app -run 'TestActiveByAccount|TestActiveAccounts' -count=1 -v` RED；复用只读pool/有限查询deadline，聚合只读metadata、不保存金额、不新增路由TTL。
- [ ] 处理JS安全整数：超出可安全表达范围标不可用，不夹成0；所有记录只按账号id汇总，不合并同模板不同账号。
- [ ] GREEN：store全量/race与定向app；报告其与snapshot50条的独立性，已有快照预算proof迁移保留。

### Task 17: opencode.json preview/apply 与安全顺序保留
**依赖：** Task 14/15/9。**Files:** Create `internal/opencode/{config.go,config_test.go}`、`internal/opencode/testdata/{existing.json,expected.json}`；Modify `internal/app/integrate.go`（生成逻辑迁移复用）。
**Interfaces:** Generate/Input/Service.Preview/Apply/Preview/ApplyResult；Service持自己的apply串行锁，并在写入期间用Runtime.MutationMu保护view/limits稳定。
- [ ] RED：`TestPreviewIDBindsAllInputs` 路径规范化、旧sha/不存在、完整generated段、viewrevision、各入口limit任一变动409；apply只收preview_id，不收客户端生成段。
- [ ] RED：`TestPrecisionRevisionStalesPreviewWithoutFileSyncChange` 精度publish使旧preview409，新preview片段字节/宣告limits与原相同，原file_in_sync保持；未写仍never_written，无自动apply或同步精度到opencode文件。
- [ ] RED：`TestApplyMissingPrivateParents` 新建父0700/文件0600/backup_path=null；`TestApplyGoldenPreservesOtherKeysAndOrder` 原非router内容与key顺序不变、未管理local-router-*不动且warning、不改agent.model。
- [ ] RED：`TestApplyRefusesUnsafeFiles` 通过真实Router `Service.Preview/Apply` 证明B §5/13.4拒写：lstat symlink/非regular/JSONC注释及尾逗号（子项 `jsonc_line_comment` / `jsonc_block_comment` / `jsonc_trailing_comma`）/所有层重复key/provider非object/无法解析422并有可复制fragment，拒写不改变目标文件；不跟随原文件或新建父链的symlink。仅由本Task承担产品writer证明，OpenCode加载/自身writer观察不代验；json/jsonc并存警告按B §5保留，不按扩展名或邻居存在新增拒绝规则。
- [ ] RED：`TestApplyBackupAndStaleBeforeRename` backup UTC名/0600/原字节、主文件保留0644等原权限、rename前sha变化409无覆盖；故障备份/写临时失败主文件不变；并发apply串行。
- [ ] RED：`TestPreviewBeforeFieldRedactionAndNoLogs` key|token|secret|authorization|password不区分大小写递归string→<已隐藏>，只返当前router段；URL/userinfo/其它值哨兵不进日志/错误，ANSI先sanitize再显示，不能把该测试误写成扩大字段契约。
- [ ] 运行 `go test ./internal/opencode -count=1 -v` RED；最小实现strictJSON检查+有序原始JSON对象编辑，不用map重新marshal整个原文件，复用现有fragment生成且使用Task14验证过的能力字段。
- [ ] GREEN及race全过；不加不协作文件锁，文档承认最后hash检查与rename残余窗口；同步只比较文件hash/当前generated，不宣称运行进程已加载。

### Task 18: API3 mutation 边界、OpenAPI 与schema生成
**依赖：** Task 10/15/17。**Files:** Create `internal/control/{api3.go,accounts.go,opencode.go,api3_test.go}`；Modify `dto.go`、`selection.go`、`snapshot.go`、`decode*.go`、`control_test.go`、`api/control.openapi.yaml`、`internal/app/{serve.go,use.go}`；Generate `apps/tui/src/api/schema.d.ts`。
**Interfaces:** NewAPI3Handler/API3Deps/SetPrecision；AccountMutationDTO与AccountDeleteDTO分开；AccountCreateInput/PrecisionInput为raw string数组输入，Quantization组件只描述规范输出/UI内部值，B §6/14路径与wire；SelectionSummary可空、ConfigPreview/ConfigApplyResult映射opencode DTO；旧requests.provider表示账号，decision加follow_after_failure。
**跨owner注记（不是M2许可）：** Task6仅内部absence/预算适配，不实现临时API2 nullable/new-field兼容；本Task独占正式nullable DTO/OpenAPI/strict decode/生成类型：SelectionSummary current/default、无已发布选择时generation/selected_at，SelectionResult previous。19接真实snapshot投影与roundtrip，20迁移消费；历史requests.provider仍非null账号id，所有下面原命名测试/生成契约不减。
- [ ] RED：`TestAPI3AccountMutationMatrix` create201/auth200/precision200均safe account+warnings（normal[]），delete唯一200精确`{"warnings":[]}`/双warning有序数组，无account/204/header兼容；create400/409/422、auth400/404/422、delete404/409、precommit503/postcommit成功警告覆盖。auth文件不存在200空列表，OAuth只列type不借用；key仅request。
- [ ] RED：`TestAPI3PrecisionInputAndOptionalNullDTO` ORcreate omit/null default、array规范化（重复值dedup）、[]/mixedtypes/未知enum拒；非ORcreate含字段explicitnull也400。PUT必含quantizations/null或nonemptyarray、省略/[]/types/duplicatekeys/unknownfields400，id404/非OR400；authpreserve且不收precision字段。OR响应必有null|array、非ORomit，线上create/precision0probe/network。
- [ ] RED：`TestAPI3PrecisionCreateAndPutNormalizeRawArrays` 分create/PUT子测试：分别以`openrouter_quantizations`/`quantizations`传`[" FP8 ","bf16","FP8"]`，HTTP201/200均接受，boundary调用同一NormalizeQuantizations，返回/保存精确`["fp8","bf16"]`及warnings=[]，大小写/空白/重复值不被raw schema/client先拒。`["fp8","not-a-quantization"]`、`[""]`、`["   "]`、[]均server400且不mutation；raw schema允许未知字符串到达服务器，不等于放宽固定12枚举规则。
- [ ] RED：`TestAPI3SharedAuthStrictAndBounded` 每mutation均token交叉401、Host/Origin403、4KiB+1=413、media415、重复/尾随/unknown字段400、raw URI无clean/redirect；保存账号不访问网络。
- [ ] RED：`TestAPI3SelectionAllStatusesAndNullPrevious` account字段唯一，旧provider拒绝；200 changed/unchanged、400非法账号、404入口、422凭据、503store、401/403/413/415/500；无选择恢复成功previous=null。
- [ ] 运行 `go test ./internal/control ./internal/app -run 'TestAPI3' -count=1 -v` RED；把新增接口接已有Core service回调，不在handler里另造graph/key缓存。
- [ ] 同期修改OpenAPI组件/路径、dtoSchemas反射表、Go strict decode/optional精度编码；raw create/PUT精度均string[]|null、数组minItems1，不把raw items绑Quantization enum或声明uniqueItems，服务器统一规范化/校验。responses不能统一所有字段required，AccountDTO precision为optional+nullable规范Quantization数组且provider语义decoder验证；Go输入pointer/slice/presence语义不变。AccountMutationDTO成功account必有非null，AccountDeleteDTO只有warnings，所有warnings必有array非null。Task20消费生成类型，无手写TS副本，版本仍API3。
- [ ] RED：`TestSchemaGeneratorAPI3AuthUnionAndNullableArray` 断言TypeScript auth为api/key、opencode/ref、env/env三互斥分支，ActiveByAccount为 `AccountActivityDTO[] | null`（数组联合须正确加括号）；正式SelectionSummary/SelectionResult上述nullable字段与Go编码/OpenAPI/生成TS一致，null不是空串/假ID。输入可选字段与required一致，不产生unknown。现有control_test.go:1027-1040/1054-1068生成器只会object/单nullable，最小补required/oneOf/const支持，新增 `TestOpenAPIAuthRequestBranches` 验证Go边界与每分支精确键一致，不能让输入union沿用“所有字段required”的response反射规则。
- [ ] RED：`TestSchemaGeneratorPrecisionOptionalNullAndDeleteResult` 输出Quantization精确12enum，AccountDTO生成`openrouter_quantizations?: Quantization[] | null`，ORdefaultnull/规范array、nonORomit与Go编码/响应decoder一致；delete200只AccountDeleteDTO。不把PrecisionPresent内部标记生成或发wire，不将response enum复用于raw request items。
- [ ] RED：`TestSchemaGeneratorPrecisionRawStringArraysAndCanonicalOutput` 断言create生成`openrouter_quantizations?: string[] | null`、PUT生成required `quantizations: string[] | null`，两raw schema的数组分支minItems=1/items.type=string、无items.enum/Quantization引用、无uniqueItems；`[" FP8 ","bf16","FP8"]`满足raw schema且可赋给生成TS请求类型/客户端签名，未知字符串也能表达但由server400，[]不满足raw schema。output AccountDTO仍引用12枚举Quantization；Go create pointer/slice保留omit/null/array与explicitnull presence判定，PUT null/非nil[]区分不变。
- [ ] 运行`go test ./internal/control -run '^TestSchemaGeneratorPrecision' -count=1 -v`观察上述生成断言RED；HTTP组合测试由本任务`TestAPI3`定向命令覆盖。此处仅在未来另获M2明确批准后依序执行，不在本次文档修订或当前M1批准范围中运行。
- [ ] 执行 `go test ./internal/control -update-schema`，再 `go test ./internal/control -run 'TestOpenAPIMatchesDTO|TestGeneratedTypeScriptZeroDiff' -count=1`；期望两测试PASS、生成后再生成0diff，不手改schema。
- [ ] API2旧路径不再接受写入，配套版本不符禁止操作；所有mutations严格一次/no retry，成功warning分支不得当503，不允许DELETE204+body。

### Task 19: API3快照、probe与预算/保密闭环
**依赖：** Task 16/18。**Files:** Create `internal/control/{probe.go,probe_test.go}`、`internal/app/{probe.go,probe_test.go}`；Modify `routing_snapshot.go`、`snapshot.go`、`snapshot_budget.go`、相关capacity/proof测试。
**Interfaces:** ProbeResult与`ProbeAccount(ctx context.Context,id string) (control.ProbeResult,error)`；Snapshot catalog/accounts/limits/sync/activity安全投影。
**跨owner注记（不是M2许可）：** 承接6的真实no-selection并在API3正式投影null，保留全部snapshot/512KiB/哨兵测试。Core probe由本Task提供，但M1临时doctor deviation不能在此提前关闭；CLI终止直接credential resolution/probe由M3 Task24落实，两项doctor测试AND通过才关闭。
- [ ] RED：`TestAPI3SnapshotAccountAndLimitsRoundtrip` 凭据三类型、OpenCodeRef仅id、可用原因安全、无key片段；消费18的正式nullable类型，零账号current/default=null，无已发布选择的generation/selected_at=null而非假0/时间/ID，unknowncost合法；无选择恢复成功previous=null由18的selection测试证明，历史requests.provider非null语义保留。file_in_sync等枚举精确；版本/build配对仍拒错，所有512KiB/哨兵断言保留。
- [ ] RED：`TestAPI3SnapshotPrecisionBudgetAndNoSecrets` 两OR账号独立/各入口共享、ORdefaultnull/非ORomit，精度slice深复制/DTO无Ref/env/path/key；精度mutation static预算超限预校验拒不commit，Snapshot仍≤524288，events同契约。精度改变revision但limits/filesync不变，OpenRouter仍未验证。
- [ ] RED：`TestProbeSingleAccountAndSafeResult` 同账号并发409、不存在404、只一次极小请求/30秒/64KiB、不跟随redirect/代理；key由Core解析，结果只有state/error_code/status/duration，不改选择/绑定/用量。
- [ ] RED：`TestProbeVersusDeleteRetainsInflight` probe持账号使用引用，删除409到probe释放；不持mutation锁跨网络，异常/cancel也释放；结合Task10防止删掉正在使用账号。
- [ ] RED：`TestAPI3SnapshotBudgetAndUnavailableCost` 最大允许静态账号元数据先验证预算，超限候选拒绝而非发布超大view；历史动态撑大降级，不把unknown显示免费、不改变ready。
- [ ] RED：`TestAccountsSentinelEndToEnd` 哨兵创建→成功/错误request→snapshot/events/logs/probe/SQLite含sidecar扫描，key及Bearer组合全部无命中，只有目标上游Authorization有值。
- [ ] 运行 `go test ./internal/app ./internal/control -run 'TestAPI3Snapshot|TestProbe|TestAccountsSentinel' -count=1 -v` RED；复用configuredRoundTripper/PrepareRequest、安全结果分类；Core-only key/probe边界在本Task服务路径成立，CLI doctor的临时旧路径由Task24关闭，不在此冒称已关闭。
- [ ] GREEN：此任务定向及受影响两包全量/race按当前全局每Task提交门禁通过，不以Task20/21迟跑替代；Task20消费迁移/Task21全绿仍保留。snapshot clone深拷贝新slice/map/raw段，不泄露内部Ref/env/path/key，OpenRouter仍未验证；test_build进入version/测试证据，不擅改core_build配对字段。

### Task 20: runner/switching、CLI读链与现有TUI最小API3迁移
**依赖：** Task 18/19。**Files:** Modify `scripts/live_opencode/{runner.py,switching.py,tests/test_runner.py,tests/test_switching.py}`、`internal/app/{run.go,control_client.go,use.go,*_test.go}`、`tests/integration/{hot_switch_test.go,configured_endpoints_test.go,security_test.go,tui_restart_isolation_test.go}`、`apps/tui/src/{api/client.ts,api/events.ts,api/decode.ts,app.tsx,state/test-fixtures.ts,screens/*.tsx}`、既有TUI测试。
**Interfaces:** 保留旧只读TUI页面布局至M4；API3路径/account/nullable选择、新Snapshot；生成请求精度string[]|null与规范响应Quantization[]|null分开消费，沿公共AppSource raw签名；Python内部select_provider函数可保留名字但wire仅account。
- [ ] RED：`test_api3_snapshot_and_selection_wire` 断言路径/api_version3/account字段、错build拒绝；不得只把version数字换3而忽略nullable/decision/limits。
- [ ] RED：`API3 decoding preserves accounts, null selection and unknown activity`、`wrong API/build disables reads and mutations`；api2.test.ts原覆盖原位迁移，不删除严格大小写/未知字段/Unicode/计数测试。
- [ ] RED：`API3 precision decoder requires OR null or canonical array and non OR omission` OR缺字段/非法array、非OR出现精度拒响应；`TestControlClientAccountDeleteExactDTO` DELETE严格只200/warnings对象，AccountMutationDTO需account+warnings，204/错误DTO视unknown/no retry。控制client签名与公共接口一致，新写UI在M4使用。
- [ ] 最小改只读消费；新增账号写操作到M3/M4才用。CLI status/use运行路径此时必须适配API3；所有生产Graph schema/signature调用已经在M1迁移，不能补编译错误当API豁免。
- [ ] 按Task13实测失败清单逐项迁移对应Go/集成/Bun断言，保留semantic覆盖；工具case仍保证正常turn_continuation，不直接把所有continuation改follow。
- [ ] 运行 PY、`go test ./internal/app ./internal/control ./tests/integration -count=1`、`bun test --preload @opentui/solid/preload apps/tui`、TS；期望全绿/0诊断。
- [ ] 核验失败清单每项给关闭测试/因果/任务，不留未知名占位；任何新配置/DB/安全失败不能借旧清单放行。

### Task 21: M2 全绿关卡恢复
**依赖：** Task 14–20完成。**Files:** 无新增产品；只修所归属任务普通review findings。
**Interfaces:** M2全绿报告和前置核实结论，作为M3输入。
- [ ] 执行F、I、R、TS、PY，完整命令均exit0；TS0诊断、M1暂存失败清单剩余数=0。
- [ ] 复跑schema zero-diff（精度optional/null与delete独立DTO）、一次001→002升级/NULL记录/主键四索引保留、版本1/2/尾未知/checksum保护与合法故障逻辑回滚；001/002 hash与M1冻结一致。同时核验Task14四case完整合规前置证据与Task17真实Router writer的 `TestApplyRefusesUnsafeFiles`（含注释/尾逗号）及其它preview/apply测试、整包/race/review证据，核对Task14验证输入与Task17 Generate的fragment能力/limits身份对应；两条证据链缺一均不关闭M2。precision preview/filesync相互一致，不第二迁移。
- [ ] reviewer检查API3同发行build/token边界、空选择、warning成功语义、所有新DTO预算与strictJSON；material finding回fresh implementer修所属任务并复验。
- [ ] 报告包/测试数与M0/M1对照，分别列Task14前置结果、Task17 JSONC拒写产品测试结果与剩余真实NOT_RUN；保留Task14历史NOT_PASS及其独立缺陷，不以writer补齐改判历史。缺任一必要证据、material finding未闭合或关卡FAIL停止，不进入M3。

## M3 — CLI（3 任务）

### Task 22: auth login/list/logout/precision 与无回显stdin
**依赖：** Task 21。**Files:** Create `internal/app/{auth.go,auth_test.go,auth_unix.go,auth_windows.go}`；Modify `run.go`、`control_client.go`；复用现有x/sys，必要时go.mod只调整已安装依赖直接性，不增版本。
**Interfaces:** `runAuth(args []string) int`；cliDeps增 `stdin io.Reader; readKey func(context.Context,io.Reader) ([]byte,error)`；API3 auth 请求类型从control复用，密钥不用string格式化错误。
- [ ] RED：`TestAuthLoginModesAndNoArgumentKey` 模板/id默认分配、key-stdin/opencode/env互斥、--key/额外位置key拒绝且不回显；交互模板/id/key来源流程与非交互同API。
- [ ] RED：`TestAuthEnvCheckedInCoreNotCLI` CLI仅传变量名，CLI env缺也可Core创建，Core缺422；auth list只安全元数据、logout409原因/warnings正确，Core离线exit3提示router serve且不写文件。
- [ ] RED：`TestAuthPrecisionGrammarAtomicLoginAndList` `auth precision <id> <default|fp8|comma-list>`使用ParsePrecision/null|规范array，空/尾逗号/混合default/未知/JSON/wildcard拒exit2不POST；login --precision一次create不追加PUT，nonOR显式default也拒；list显示default/FP8/规范集合，replaceauth精度保留。命令从生成契约/控制DTO消费，不读凭据文件。
- [ ] RED：`TestAuthMutationWarningsExitZeroAndUnknownNoRetry` create/auth/precision account+warnings、delete200仅warnings，正常[]/dirsync/selection/双warning固定顺序；成功exit0/warning只stderr不污染stdout，不新增auth --json选项；解码失败/timeout结果未知，无retry/重发建议，fake fetch只一次。
- [ ] RED：`TestAuthNoEchoAndBufferRelease` 交互终端echo关闭、原termios在成功/取消/read错误/异常恢复；非TTY仅显式key-stdin；输入trim后ValidKey，报错/帮助/stdout/stderr无哨兵。
- [ ] 运行 `go test ./internal/app -run '^TestAuth' -count=1 -v` RED；最小实现API client、注入stdin/noecho seam，unix用已有x/sys系统能力；未验证平台交互安全失败关闭、不用有回显fallback。
- [ ] GREEN及app全量；在线不读accounts/auth文件、只读control token；不提供TUI env选项或自动probe。

### Task 23: use代价、limit与离线目录/入口list
**依赖：** Task 22/16。**Files:** Create `internal/app/{limit.go,limit_test.go}`；Modify `use.go`、`registry_cli_configured.go`、`use_test.go`、`hot_cli_test.go`、`run.go`。
**Interfaces:** `runLimit(args []string) int`；`switchCostText(stats *[]control.AccountActivityDTO,target string) string`（供CLI，TUI同契约纯函数另测）；现有runRoutingList。
**跨owner注记（不是M3许可）：** 离线provider list从移除的TOML providers改用catalog及对应 `TestProviderListOfflineCatalogAndEndpointList` 已机械前移6，只是bounded source迁移，无额外parser/兼容Graph/凭据I/O；本Task保留该命名测试回归与最终CLI use/limit成本等全部责任，不重复实现source切换或将Task6当M3已完成。
- [ ] RED：`TestUseCostBeforeExactlyOneSelection` 求a!=target、未知会话独计；known1200000→120.0万，≥10000一位小数；0活跃精确“不产生额外缓存成本”，nil统计→代价未知；不另询问。
- [ ] RED：`TestUseJSONDoesNotMixCostIntoStdout` 已有--json保持机器JSON，成本提示stderr；多入口必须--endpoint、错build禁POST、超时unknown不retry，changed=false仍检查可用凭据。
- [ ] RED：`TestLimitCLIValuesAndCoreRequired` 1/10/default传精确integer/null，0/11/小数错误exit2，离线exit3无状态写入。
- [ ] 回归（基础RED/GREEN owner为6）：`TestProviderListOfflineCatalogAndEndpointList` 保留provider内置4家/标未验证、无凭据/SQLite/socket I/O、endpoint纯schema3声明及不伪造当前选择的全部断言。
- [ ] 运行 `go test ./internal/app -run 'TestUseCost|TestUseJSON|TestLimitCLI|TestProviderList' -count=1 -v` RED后GREEN；沿用唯一postSelection(account)，禁--now、不计金额。

### Task 24: doctor Core probe、integrate打印/确认写入及M3关卡
**依赖：** Task 22/23/17/19。**Files:** Modify `internal/app/{doctor.go,integrate.go,run.go,cli_test.go,integrate_v2_test.go,final_fix_help_test.go}`；Test `internal/app/auth_test.go`。
**Interfaces:** runDoctor/runIntegrate保持返回exit码；live只POST accounts/id/probe；--print也取Core preview的fragment，不擅自继续旧离线生成模式。
**跨owner关闭注记（不是M3许可）：** 6的严格accounts source adapter只获M1临时批准，限Task7 ReadAccounts/ValidateAccountProviders与共享无key模板/ref，保留旧credential resolution/单次probe及全部fake安全断言，不新增parser/fallback/cache或真实live测试。此Task必须删除CLI直接credential resolution/上游probe执行路径，并按row map将旧过滤/单次调用/body caps/无redirect/retry/deadline/输出安全断言保留到相应CLI与Core probe测试，不能随旧路径删减。M1报告OPEN项只有下列 `TestDoctorOfflineNoCredentialResolution` AND `TestDoctorLiveUsesCoreProbe` 实测通过才CLOSED，Task19的Core probe证据不替代这两项。
- [ ] RED：`TestDoctorOfflineNoCredentialResolution` 只路径/配置/accounts结构权限，不Resolve env/opencode/api；`TestDoctorLiveUsesCoreProbe` --live --account必须显式，CLI不持上游key、warning费用，结果exit0/4，离线Coreexit3。
- [ ] RED：`TestIntegratePrintWriteAndStale` print只显示fragment/预览无apply；write默认y/N、yes跳确认；否/EOF不写，stale409要求重新预览不自动重试，backup null与路径两类成功文案。
- [ ] RED：`TestCLIHelpMatchesAccountContract` help所有新命令（含auth precision/login --precision及允许集合非priority/作用所有入口/下次请求/backend-cache风险）、Core要求/schema3、doctor不再--provider、不接受--key；unknown参数不回显疑似key。
- [ ] 运行 `go test ./internal/app -run 'TestDoctor|TestIntegrate|TestCLIHelp' -count=1 -v` RED；复用控制client严格body/read限制、无redirect/代理/重试，释放stdinkey引用。
- [ ] 执行F、I全部PASS并报告M3计数；真实doctor --live仍NOT_RUN，本任务probe测试仅本地fake，不从命令实现自动进行收费测试。

## M4 — 完整中文鼠标TUI（6 任务）

### Task 25: Row与统一Action、焦点优先、稳定选中
**依赖：** Task 24。**Files:** Create `apps/tui/src/rows.ts`、`apps/tui/tests/mouse-keymap.test.ts`；Modify `keymap.ts`、`app.tsx`、`tests/keyboard.test.ts`。
**Interfaces:** Row/PageProjection/Action/HitTarget、routeKey/routeMouse；HitTarget含screen/row/open_switch/connect/auth/delete/precision/limit/preview/confirm/cancel/refresh/quit，负载仅稳定id。
- [ ] RED：`keyboard and mouse produce identical actions` 完整四页/搜索/帮助/确认/表单表，1–4/Tab/ShiftTab/上下/PgUp/PgDn/Enter/r/q/?/Esc/CtrlC都明确映射；无target鼠标ignore。
- [ ] RED：`form focus consumes printable global shortcuts` q/r/1–4/?只文本、不退出/换页/刷新；Esc先关表单；确认只Enter/Esc，其余可打印忽略；帮助任意键/点击关闭。
- [ ] RED：`precision form tab shift arrows paste enter escape share action` 模式与自定义输入focus顺序、键入/粘贴/保存/取消键鼠等价；全局shortcut不泄漏、pending重复Enter/点击仅一次、mouse=0完整键盘路径。
- [ ] RED：`stable selection survives reorder and wheel changes only viewport` 快照重排保key，删除回最近可选行，scroll每格3行，不修改selectedKey。
- [ ] 运行 `bun test --preload @opentui/solid/preload apps/tui/tests/mouse-keymap.test.ts apps/tui/tests/keyboard.test.ts` RED；最小用tagged Action和applyAction，删除string actions分叉。
- [ ] GREEN、TS0诊断；CtrlC两段式仍单独允许，不引入新通知timer/scrollbox/坐标命中算法。

### Task 26: 四页纯投影与80×24当前账号优先
**依赖：** Task 25/20。**Files:** Modify `screens/{overview.tsx,sessions.tsx,providers.tsx}`、`display.ts`、`components/status-line.tsx`；Create `screens/requests.tsx`、`tests/projections.test.ts`；Delete `screens/{settings.tsx,models.tsx}`（覆盖迁入四页，不删除测试能力）。
**Interfaces:** `PageInput{state:ConnectionState;width:number;height:number;selectedKey:string|null;offset:number}`；`projectOverview(input:PageInput):PageProjection`、`projectSessions(input:PageInput & {query:string}):PageProjection`、`projectRequests(input:PageInput & {expandedKey:string|null}):PageProjection`、`projectProviders(input:PageInput & {expandedAccount:string|null}):PageProjection`。
- [ ] RED：`four projections at 120 80 and narrow widths` 行/文字断言：概览账号/finishing/reset/+连接/今日UTC用量；会话loaded/total/截断/12hash/底部2行详情；请求时间/error/ttft/2–3行单展开/unknown?；服务商4模板/账号auth/limit/sync/地址路径。
- [ ] RED：`OpenRouter precision projection is per account and other templates hide edit` 展开OR含[精度]/default/FP8/自定义规范值、仍未验证，非OR无精度action；两同key假实例不显示隔离保证、不把精度列当入口limit。80×24当前账号优先仍成立。
- [ ] RED：`80x24 shows current for all three endpoints before usage` 3入口×4账号首屏各current可见；优先排列入口标题/current，再放其它账号/可滚用量，确认条打开也不把关键current完全挤掉。
- [ ] RED：`fixed warnings survive narrow body scrolling` 遥测降级/不接受新请求/本地记录不可用置顶可见，时间先截；所有连接阶段中文、无snapshot启动提示、stale禁写。
- [ ] RED：`CJK and ambiguous glyphs do not control alignment` clip/pad中文/组合字、●○↻✕▌按1格测宽；列不靠符号宽度对齐，超窄中文下限提示且可滚到所有条目。
- [ ] 运行 `bun test --preload @opentui/solid/preload apps/tui/tests/projections.test.ts apps/tui/tests/render.test.tsx` RED后GREEN；技术id/model/ctx/out原样，控制字符串统一sanitize，不隐藏unknown成本。

### Task 27: selection客户端与两行确认状态机
**依赖：** Task 25/26/18。**Files:** Create `apps/tui/src/api/selection.ts`、`apps/tui/tests/selection.test.ts`、`switch-state.test.ts`；Modify `api/client.ts`、`app.tsx`、`state/connection.ts`。
**Interfaces:** MutationFetch/selectAccount/SwitchOutcome；controllerSource用同baseUrl/token，synthetic返回unknown；idle→confirming(endpoint,account)→pending→notice。
- [ ] RED：`selection request is one bounded API3 POST` method/path编码/headers/account body/无Origin/redirect:error/10秒，所有200changed两类、400/401/403/404/422/503/413/415/500/其他、timeout/network/解码错覆盖；fetch恰一次。
- [ ] RED：`confirmation has one button and live cost text` 当前来自最新snapshot、两行正文少一行、a!=target实时成本/unknown，不出现立即生效第二按钮。
- [ ] RED：`cancel and invalidation never dispatch` Esc/取消/切页/其它正文/目标已current/账号入口消失取消；未连/stale/no snapshot/incompatible禁确认；pending双击/Enter连发仍一次。
- [ ] RED：`notice waits for input and current waits for snapshot` 200也不乐观改current；changed=false/错误中文；notice无timer直到下一输入；unknown提示status核实，不自动retry。
- [ ] 运行 `bun test --preload @opentui/solid/preload apps/tui/tests/selection.test.ts apps/tui/tests/switch-state.test.ts` RED后GREEN；422安全信息sanitize截断，503说明未生效，unknown不装成失败可重试。

### Task 28: 服务商操作与连接/换key/删除/精度表单
**依赖：** Task 27/22。**Files:** Create `apps/tui/src/{api/accounts.ts,precision.ts,components/connect-dialog.tsx,components/precision-dialog.tsx}`、`apps/tui/tests/{accounts-dialog.test.tsx,precision.test.ts}`；Modify `screens/providers.tsx`、`app.tsx`、`keymap.ts`。
**Interfaces:** AppSource CRUD/setAccountPrecision/listOpenCodeAuth（delete→Outcome<AccountDeleteDTO>，其余account+warnings）；`parsePrecision(text:string):{kind:"valid";quantizations:Quantization[]|null}|{kind:"invalid"}`仅为UI内部已规范值，与Go/B14规范一致，可传入更宽的AppSource string[]|null；HTTP raw create/PUT生成类型不因此窄化为Quantization数组。usePaste读取PasteEvent.bytes/TextDecoder/trim，dialog key仅短时引用、关闭释放。
- [ ] RED：`connect dialog keyboard mouse and paste` 模板/默认id/可改id、key或OpenCodeRef二选一、只列typeapi、无条目置灰、Enter保存/Esc取消、只一请求；不提供env/probe。
- [ ] RED：`key mask boundary and references released` 长度11全遮/12只末4/1024合法/1025拒绝；trim粘贴、输入每一步渲染不含完整key；保存成功/失败取消/异常quit/unmount后signal/source/retryclosure不持key引用。
- [ ] RED：`account row expand replace and guarded delete` 键鼠等价、删除确认/409中文原因；delete唯一200/warnings对象、normal[]，create/auth/precision account+warnings；双warning按目录sync后selection显示已完成但有警告，不变成失败或204兼容。
- [ ] RED：`precision connect and edit normalize once and wait snapshot` OR default/FP8/custom单值/ASCIIcomma trim/lower/dedup/12enum规范序（unknown合法非any），空/尾comma/[]JSON/未知/非法自定义不恢复default；nonOR隐藏/不发送字段。连接一次create带精度而非create后PUT，编辑一次PUT null|array，不probe；Tab/ShiftTab/箭头/粘贴/Enter/Esc/focusguard覆盖。200也等snapshot，unknown不retry；replaceauth保留精度。
- [ ] RED：`dialog field names and URLs cannot escape terminal or logs` 账号/ref/安全message的ANSI被sanitize；错误/console不回显提交body、key、token或URL凭据；短key也不露后4。
- [ ] 运行 `bun test --preload @opentui/solid/preload apps/tui/tests/accounts-dialog.test.tsx apps/tui/tests/precision.test.ts` RED→GREEN；只生成类型/严格decoder，不重复发mutation，abort/关闭释放key引用、JS不称清零；精度提示影响账号所有入口/下次请求/backend-cache改变，仍未验证。

### Task 29: 上限编辑、预览浮层与帮助
**依赖：** Task 28/17/15/14。**Files:** Create `apps/tui/src/{api/opencode.ts,components/config-preview.tsx,components/help.tsx}`、`apps/tui/tests/config-preview.test.tsx`；Modify providers/app/display。
**Interfaces:** setContextLimit/previewConfig/applyConfig；Preview来自Core，只用preview_id提交，App不合并文件或读取token文件。
- [ ] RED：`context input 1 10 blank and invalid` blank=null、1/10整数，0/11/小数/非数字拒绝；成功仍等快照limit更新，不随账号增加重算。
- [ ] RED：`config preview mouse keyboard confirm and stale` 路径/动作/before/after/warnings显示，确认/取消、422可复制片段、409要求新预览不自动apply；backup null正确无备份文案、backup path安全显示。
- [ ] RED：`file sync copy never claims runtime loaded` file_in_sync显示“文件已同步（重启 OpenCode 后生效）”，其它为待同步/从未写入；根据Task14核实提示调整不能绕开§13.7。
- [ ] RED：`help includes all retained semantics` 鼠标Shift/iTerm2 Option/mouse0、按键表/unknown≠0/缓存前缀代价/轮内粘滞失败跟随/30秒未提交/压缩公式N3/配置重启；精度所有入口下次请求、FP8含mxfp8/OR集合非priority/unknown非any、不保同key隔离/不降级、可能改变backend/cache、default不发字段且不需同步opencode文件；warning已完成/unknown不retry。
- [ ] 运行 `bun test --preload @opentui/solid/preload apps/tui/tests/config-preview.test.tsx` RED后GREEN；正文删免责文案迁入帮助，不丢信息，不新增app定时器。

### Task 30: 真渲染鼠标、mouse=0 与M4关卡
**依赖：** Task 25–29。**Files:** Modify `apps/tui/src/app.tsx` 两个createCliRenderer调用、`tests/{render.test.tsx,startup.test.ts,hot-switch.test.ts,task14-fix1.test.tsx}`；Create `apps/tui/tests/mouse-render.test.tsx`；保留cursor/windows测试。
**Interfaces:** testRender返回mockMouse.click(x,y)/scroll(x,y,"down")；生产逐元素onMouseDown和正文onMouseScroll；只测试层选可见target坐标。
- [ ] RED：`real mouse tabs scroll details and one confirmed selection` 点四标签/↻/✕，滚正文不滚固定条，点会话详情、请求单展开，点非current→确认→source.selectAccount恰一次。
- [ ] RED：`real mouse connect precision limit preview and focus` 点OR连接精度/default/FP8/custom/保存/取消/展开precision，以及删除/limit/preview等价键盘；真实粘贴/Tab/ShiftTab/箭头/Enter/Esc/focus guard，q/r/1–4/?不全局操作；source.setAccountPrecision或原子create仅一次、warning已完成但等snapshot、unknown不retry，no-snapshot/stale禁mutation。
- [ ] RED：`mouse env disables capture in main and selftest` ROUTER_TUI_MOUSE=0两构造均useMouse:false，键盘可完成所有操作；未设置/其它值true。
- [ ] 运行 `bun test --preload @opentui/solid/preload apps/tui/tests/mouse-render.test.tsx` RED后GREEN；真实renderer每行text事件命中，不自己换算生产坐标，不scrollbox。
- [ ] 回归全量CtrlC/shutdown/selftest/cursor-lease/windows-cursor原断言，渲染失败恢复终端且释放key，TUI不启动/停止Core。Windows测试在Mac模拟通过不标Windows原生PASS。
- [ ] 执行F、TS，期望所有Bun+Go PASS/0诊断；报告A §7.1与B TUI三组覆盖、80/120帧证据；未跑Terminal.app/iTerm2人工标NOT_RUN。

## M5 — 文档与合成全流程（2 任务）

### Task 31: 统一文档/四家profile与测试构建拒发行
**依赖：** Task 30。**Files:** Modify `README.md`、`docs/{quickstart.md,live-opencode-tests.md}`、`docs/superpowers/specs/{2026-10-07-upstream-hot-switch-design.md,2026-09-20-llm-router-mvp-scope.md}`、`configs/live-opencode-profiles.json`、`scripts/live_opencode/plan.py`、`scripts/{build/main.go,package/main.go,pkgbuild/manifest.go}`；Create `scripts/package/main_test.go`；Modify `scripts/build/main_test.go`。本任务不擅改三份输入的设计契约，B §10事实结果由Task33按H写回功能worktree副本，不改main副本。
**Interfaces:** package/build在归档或发行前 `requireProductionCore(path string) error` 检查binary version test_build与inventory；Manifest.TestBuild bool且Validate拒true；profile允许第4家OPENROUTER变量名。
- [ ] RED：`TestBuildRejectsTestCoreIdentity`、`TestPackageRejectsTestBuildBeforeArchive` 用fake identity/io seam证明test_build=true拒、伪metadata=false也不能盖过binary；只单测，不实际打包/发布/修改CI。
- [ ] RED：`test_profiles_four_catalog_values` DeepSeek纠正为1M/384K，补OpenRouter、来源、未验证；不补未知backend pin/reasoning_details真实结论；公开tools规划校验认识OPENROUTER但不会读真实env。
- [ ] `go test ./scripts/build ./scripts/package ./scripts/pkgbuild -count=1` 与PY先RED后GREEN；脚本无全局构建标签继承把test构建当正式的路径。
- [ ] 文档写schema3流程/CLI/Core要求/单切换模式/成本/noecho/权限备份残余窗口/filesync≠已加载/mouse0/OR未验证；精度default/FP8/custom允许集合、12enum/unknown语义/所有入口下次request生效/同key不保隔离/no downgrade与实际safe error映射；rename成功warnings/断电风险、delete200-only、001→002旧binary拒2/无downmigration。真实无匹配/筛选/failover/cache/reasoning继续NOT_RUN。
- [ ] 旧设计对应D4/首次配置/CLI离线/续请求/--now/TUI只读/R15加被本版取代说明，保留历史其它内容；README历史证据不能替本版PASS。
- [ ] 核实结论先进入里程碑报告，绑定日期/source/core（参与才有）/CLI/probe/fragment身份与NOT_RUN；Task33按H M6写回功能worktree B §10事实，不回main。R1.2本轮H/B/P文档修订不算实施证据；未来事实补充不授权改契约/模型常量。

### Task 32: routertest身份适配与完整synthetic CLI
**依赖：** Task 31/20。**Files:** Modify `scripts/live_opencode/tests/{synthetic_cli.py,test_fixture.py,test_runner.py,test_gateway.py}`、`scripts/live_opencode/{fixture.py,runner.py,switching.py}`；Create `scripts/live_opencode/tests/test_synthetic_identity.py`；临时构建/证据只在TMP。
**Interfaces:** 新仅synthetic参数--test-core（接实际绝对路径）替代其--package，保留--opencode；`capture_test_identity(core:Path,opencode:Path) -> tuple[dict,dict]` 限测试模块，不改变付费capture_identity/approval/prerequisites。
- [ ] RED：`test_test_core_identity_requires_routertest` 核对binary SHA/version/commit/test_build=true和API3；普通产品core不能走新测试身份，真实live plan不能使用test身份解除真实gate。
- [ ] RED：`test_synthetic_catalog_only_owned_loopback` fixture产生ROUTER_TEST_CATALOG私有文件/移除未覆盖模板，Core收到env，OpenCode无供应商key；代理/重定向/public profile不能突破sandbox。
- [ ] 运行PY得到RED；最小适配create_plan测试identity注入和fixture/router启动，保留生产手工授权/新旧证据隔离；`evidence_origin=synthetic`绝不解锁真实费用。
- [ ] 新构建命令 `go build -tags routertest -trimpath -ldflags="-X local-llm-router/internal/app.Version=0.1.0-accounts-synthetic -X local-llm-router/internal/app.Commit=343974fd2d7af24ea94b72ff52a15c9e5e888b1a\" -o "$TMP/router" ./cmd/router`；源码dirty manifest/hash另记，commit不伪装涵盖未提交改动。
- [ ] 执行 `python3 -m scripts.live_opencode.tests.synthetic_cli --test-core "$TMP/router" --opencode /opt/homebrew/bin/opencode`；真实CLI+local fake，17个正常场景全PASS、末尾预期诊断失败捕获PASS、exit0/cleanup=true。
- [ ] 保留基础失败→高阶NOT_RUN、reasoning不落盘/离线回放/清理、预算、工具/stream/continuation/switch-context/stream/tools、缓存0/已知/未知，不能把失败场景删除来达17。
- [ ] M5关卡PY+synthetic全过，记录testcore/CLI/source身份与通过数；旧--package只用于另行授权的产品包/真实验证，不触及DIST/current、BUILD_INFO或归档。

## M6 — 新构建复验（1 任务）

### Task 33: 新Core与真实CLI失败跟随/救急闭环
**依赖：** Task 32/12/28。**Files:** Modify `scripts/live_opencode/tests/{synthetic_cli.py,test_gateway.py,test_runner.py,test_synthetic_identity.py}`；临时harness复用Task3/14，不新增产品派发路径。未来按H M6写回功能worktree的B §10事实，不改main副本；本轮不运行或写事实PASS。
**Interfaces:** synthetic新`--qualification-only`保留retry-tool-switch/stalled-switch/final-config-recheck/precision-routing-recheck四case及Task32正常全场景语义；case不等于budget batch。将既有子场景按429/504/工具形状/用量超限编排为四个独立批次，每子场景≤24次实际入站local chat POST/总deadline180秒、每批≤64次/20分钟；开跑前锁定类别/预算，不共享/挪用、不在运行后提高。独立记分层retry/实际总入站counts/deadlines/owned cleanup，providerrequests0/费用0，所有参与进程network-deny。
- [ ] RED：`test_expected_retry_errors_do_not_poison_synthetic_gateway` 仅测试专用场景允许已声明错误序列继续，验证每子场景24次/总180秒和每批64次/20分钟边界、四批独立/immutable、非预期错误立即停；次数/期限不在运行后增，不放宽真实runner.stage_ok、原PASS判据或付费预算。
- [ ] 开跑前给既有复合case拆出的子场景分配批次：retry-tool-switch归429、stalled-switch归504；final-config-recheck及precision-routing-recheck的非故障形状/配置项归工具形状，已有429/504子场景归各自故障批，已有用量超限待补项归用量超限批。保留全部原复核项；某类无待补项如实标无适用项，不为凑四批追加场景。同一`--qualification-only`命令必须编排四个独立预算批次，不能套一个全资格20分钟或64次总上限。
- [ ] 按Task32构建命令重新生成新TMP/router并核hash；M0.5只有CLI直连证据，没有Core资格可复用。先跑PY，新增fault序列自检PASS再跑真实OpenCode。
- [ ] retry-tool-switch：A工具调用后工具续请求返回429，在已观察失败/重试边界用户切换函数选择B；实际重试进入B、decision=follow_after_failure、同会话本轮marker完成、每次入站只一次上游、选择只改变一次。
- [ ] stalled-switch：A上请求无header提交，选择B后满30秒Router返回504 upstream_timeout/细因stalled_after_switch；真实CLI重试到B且完成；不是fake直接返回504。再核已提交header/body请求不中断。
- [ ] final-config-recheck：通过真实preview/apply取得最终fragment，复跑N1自动压缩、工具/reasoning、json/jsonc、重启/热加载与M0.5未覆盖项；不用额外fixture能力字段隐藏问题。
- [ ] precision-routing-recheck：真实CLI+newRouter+OR模板local fake，精度一次mutation、两账号独立/跨入口共享、活动旧请求冻结/新tool或CLI retry读取actual绑定账号新精度，current为另一账号时不能偷用current精度。stub只记录规范精度/安全assert bool，验证inbound/endpoint body不能绕过、default删除/nonORstrip。fake无匹配4xx保status/安全限长info、503→502且upstream_status503，Router一次派发不downgrade/retry/改变选择；preview stale而fragment/file sync/limits不变。
- [ ] 执行`python3 -m scripts.live_opencode.tests.synthetic_cli --test-core "$TMP/router" --opencode /opt/homebrew/bin/opencode --qualification-only`，按上述四批编排；exit0、原四case真实CLI/网关/Core安全事件与终态完整、每子场景≤24次/总180秒与每批≤64次/20分钟均未超、cleanup=true/哨兵scan通过才满足原PASS判据。资格上限不是预期retry次数，分别记录应用层/SDK层可见重试与Core/stub实际总入站，不用5-appretry推wire≤6；任何超限/清理失败停止NOT_PASS，不运行后调高/重置预算，不保留messages/toolargs/output/reasoning/rawIDs/token。
- [ ] M6报告每项日期/source/core/CLI/fragment身份、四批/子场景锁定预算与observed、应用层重试/SDK层可见重试/实际总入站次数及间隔、实际路由/decision和同步说明；不可归因层明确不可观测，不能仅因叠加总数超过6判程序bug。与规格不符或必要证据不足先报告停止，不自动调整30秒/重试/能力设计。真实OpenRouter/四家账户仍NOT_RUN。
- [ ] 按H写回功能worktree B §10日期/证据/source/core/CLI/probe/fragment身份/PASS/FAIL/NOT_RUN及未运行原因；对照Task1 R1.2原始hash另记补充diff/新hash，不回main、不改契约。真实OpenRouter模型无匹配/backend/筛选/failover/cache/reasoning仍NOT_RUN，官方docs/local fake不是live PASS。

## M7 — 全验收与最终交接（1 任务）

### Task 34: 全量验证、material review关闭与最终报告
**依赖：** Task 33、各阶段关卡全PASS，已裁决四项与B §14有实施/复验证据。**Files:** 不创建额外review报告文件；普通修复返回所属任务fresh implementer，不在主规划会话写代码。
**Interfaces:** H §5最终报告；A §7、B §11/14逐项PASS/NOT_RUN/FAIL，不能把文档自检checkbox当运行证据。
- [ ] 执行F、I、R、TS、PY、`go test ./scripts/build ./scripts/package ./scripts/pkgbuild -count=1`、OpenAPI zero-diff、Task32完整synthetic、Task33资格synthetic；全部exit0，无material race/失败/新增跳过（唯一已批准例外见 Global Constraints 执行许可例外的 3 文件 race-only 条件 skip）。
- [ ] 独立review看两锁/视图/一次派发、failure seq/commit救急竞态、001/002冻结/私有preflight/逻辑rollback与恢复区别、rename后warnings/clientcancel/Core有界收尾、原子文件/备份/权限、API3 exactDELETE/optionalnull/generatedschema/allclients、key/预算/清理；B §14逐项覆盖actual冻结精度/不downgrade/previewvsfilesync/TUIfocus等，不只看diff。
- [ ] review material发现修复后重新跑归属测试及受影响关卡；已定修复implementer-first，复杂阻塞才General且附Escalation reason，未决契约回用户。
- [ ] 核对main三工作流/三输入副本与用户其它改动仍保留、feature未夹带主工作区脏文件、001字节/checksum未改；Task1原始输入hash快照保留。核验功能worktree的B §10结果补充diff/新hash与H M6已请求范围一致，设计契约变化仅限用户明确批准的修订，不要求整个三份输入永久不变；当前提交许可仅M1逐Task且四输入不得提交，M2以后/发布/打包未获本次许可，不自动操作。
- [ ] 输出逐条验收矩阵、每关卡通过数与M0比较、M6核实结论及B §10事实写回证据/diff/身份、已批准契约修订与残余外编辑窗口/JS引用限制；缺证据标NOT_RUN，不称all platforms/live PASS。
- [ ] 单独列授权候选NOT_RUN：4家smoke、OpenRouter真实模型精度/无匹配/筛选/failover/backend/cache/reasoning_details、commandcode→deepseek/openrouter、同模板双账号真实切换、真实opencode写入/重启/近限压缩、真实用户DB升级；每项单独费用/文件访问授权，无自动downmigration。
- [ ] Terminal.app/iTerm2人工鼠标+keyboard-only核对由用户在授权的私有Core执行；Windows/Linux原生鼠标/路径/终端为NOT_RUN。不把Mac上的Windows模拟单测等同原生验收。

---

## 依赖、验收追踪与停止条件

### 全34任务依赖表（2026-10-13当前记录）

M1执行位置为5（已提交）→7→8→6→9→10→11→12→13，编号/标题/34个task身份不重排。7不再依赖6，8依赖7且完整002先于6的View，6显式依赖5/7/8；6/9/10及23/24仅上述bounded ownership变化，其余semantic依赖及M2/M3验收不减。表中未来关卡均不是PASS或执行许可；每Task受影响整包/race/review先于一个本地commit，13后STOP M2。

| Task | 阶段 | 前置Task/门禁 | 当前记录/ownership |
|---|---|---|---|
| 1 | M0 | 当时R1.2隔离批准 | 历史身份/输入证据保留，不重跑 |
| 2 | M0 | 1 | 历史基线报告保留，不重跑 |
| 3 | M0.5 | 2 | 历史资格边界保留，不重跑 |
| 4 | M0.5 | 3 | 历史报告/NOT_RUN保留；等待M1文字已superseded |
| 5 | M1 | 4报告、M1用户放行 | 已review/本地commit 28bbdcd，常量审计符合B3.1 |
| 6 | M1 | 5、7、8（完整002冻结后） | 旧BLOCKED未实施；schema3+初始View/Runtime及runtime_test+全部startup/constructor consumers+无选择DML/零账号ready/全部对应测试 |
| 7 | M1 | 5；无6依赖 | 未执行；strict accounts/auth/ref/precision原语，当前schema2 config/startup与原测试不改 |
| 8 | M1 | 7；无schema3/View依赖 | 未执行；旧schema2在lock/preflight/升级后ready，一次完整002及checksum冻结 |
| 9 | M1 | 6（含7/8） | 未执行；消费6已有Runtime/test文件，仍实施两锁/publication/frozen actual body/revision/final precision及四项原测试 |
| 10 | M1 | 7、9（含6） | 未执行；消费6无选择/启动原语，mutation/warnings/删除/crash与全部端到端测试保留 |
| 11 | M1 | 8、9、10 | 未执行；failure follow/完成seq |
| 12 | M1 | 11 | 未执行；30秒/commit gate |
| 13 | M1 | 5–12、M0.5报告/M1放行 | 未执行；M1关卡/report，doctor OPEN，STOP M2 |
| 14 | M2 | 13；须另获M2放行 | 四case OpenCode前置characterization；Router JSONC拒写归17、M2汇合归21；本澄清不授运行权限，历史14 NOT_PASS及依赖NO-GO按最新status保留 |
| 15 | M2 | 14、8 | 未来settings行为，001/002不可变 |
| 16 | M2 | 11、15 | 未来全历史60分钟聚合 |
| 17 | M2 | 14、15、9 | 真实Router preview/apply与 `TestApplyRefusesUnsafeFiles` JSONC拒写；依赖14合规前置，不接受OpenCode writer代验 |
| 18 | M2 | 10、15、17 | 未来API3 mutation/正式nullable DTO/OpenAPI/decoder/生成类型，6不前置wire |
| 19 | M2 | 16、18 | 未来API3真实absence快照投影/roundtrip/Core probe/预算，doctor仍OPEN至24两测试通过 |
| 20 | M2 | 18、19 | 未来全消费迁移，逐例关闭M1 wire清单 |
| 21 | M2 | 14–20 | M2全绿/M1清单0遗留，AND核验14四case前置与17产品拒写/完整writer证据 |
| 22 | M3 | 21 | 未来auth/noecho/precision |
| 23 | M3 | 22、16 | 未来use/limit成本；仅catalog/endpoint list source及基础测试已分配6，最终回归不减 |
| 24 | M3 | 22、23、17、19 | 未来CLI doctor/integrate；取代6的M1-only source adapter，TestDoctorOfflineNoCredentialResolution AND TestDoctorLiveUsesCoreProbe通过才关闭偏离 |
| 25 | M4 | 24 | 未来Row/Action/focus |
| 26 | M4 | 25、20 | 未来四页投影 |
| 27 | M4 | 25、26、18 | 未来selection客户端/确认 |
| 28 | M4 | 27、22 | 未来账号/精度表单 |
| 29 | M4 | 28、17、15、14 | 未来limit/preview/help |
| 30 | M4 | 25–29 | 未来真渲染/mouse0/M4关卡 |
| 31 | M5 | 30 | 未来文档/profile/拒test-build发行单测 |
| 32 | M5 | 31、20 | 未来synthetic全流程 |
| 33 | M6 | 32、12、28 | 未来newCore资格/B10事实写回 |
| 34 | M7 | 33、各阶段必需关卡/review | 未来全验收/NOT_RUN交接 |

### M1测试ownership/断言迁移矩阵（命名契约，非运行结果）

| 原责任/测试名 | 当前唯一实施owner | 保留/迁移断言及后续回归 |
|---|---|---|
| 6：`TestSchema3MinimalAndMultipleEndpoints` / `TestSchema2RejectedWithUpgradeHint` / `TestEndpointBodyOverlayPrecedence` / `TestInitSchema3MainWithoutAccounts` / `test_schema3_fixture_accounts_and_env_scope` | 6 | 原schema/body/init/Python严格及环境隔离断言全部保留 |
| 9：`TestViewImmutableAndEmptyAccounts` | 6 | 深复制/无key/空账号图/模型/固定宣告；9不重复当交付 |
| 9初始NewRuntime/Load及所有startup消费者/constructor fixture断言 | 6：session/runtime_test.go与全部受影响app/session/integration/platform测试；`TestSchema3StaticBudgetWithoutAPI2Gate` | 初始View只发布一次、Runtime指针同一、HTTP edge/model list/Router/snapshot及WithBudget/serveRuntime/exported/private callers全覆盖；9仅追加publication/锁/冻结并发断言 |
| 10 startup reset_from/无选择/坏accounts基础断言；proposal新增命名 | 6：`TestSchema3ServeWithoutAccounts` / `TestSchema3StartupAccountOrderAndReset` / `TestNoSelectionDoesNotPersistEmptyID` / `TestSchema3BadAccountsRejectBeforeListen` / `TestSchema3MissingEnvDoesNotBlockStartup` / `TestSchema3StaticBudgetWithoutAPI2Gate` | ready/503 no_account/0dispatch/no非法写；有序reset_from/持久absence/坏文件/缺env/内部预算，mutation后同类端到端证明仍10 |
| 23：`TestProviderListOfflineCatalogAndEndpointList` | 6基础source切换；23回归 | 纯声明/目录、无credential/DB/network/Core I/O，不提前改M3 integrate preview |
| 被移除TOML-provider来源的既有doctor过滤/credential/probe/body-cap/安全断言 | 6仅迁strict accounts/template/ref source；19/24最终边界 | 旧fake credential resolution/单次probe/无redirect/retry/deadline/安全输出全部保留并交逐断言row map；13报告M1临时OPEN，24两项命名测试AND通过才关闭 |
| 7：`TestAccountsVersionedStrictArray` / `TestAccountsAtomic0600` / `TestAccountsPostRenameDirectorySyncFailure` / `TestPrecisionNormalizationAndDiskContract` / `TestManagedKeyReadEachRequestNoFallback` | 7 | 原全部断言保留；先增auth/ref/权限等价coverage供6迁移，旧schema2测试在6切换前不删 |
| 8：`TestDecisionMigrationPreserves001Rows` / `TestMigrationUnknownAndChecksumPreserveBytes` / `TestDecisionMigrationRollbackAtEachStage` / `TestMigrationRecoveryAndOldBinaryBoundary` / `TestMigrationRequiresStateLockBeforeTraffic`；既有 `TestHotOnlyInitialMigration` / `TestHotSchema` | 8 | 精确版本1/2/新surface与001冻结，旧值/NULL/四索引/锁/rollback全部保留 |
| 9：`TestRuntimeSinglePublicationAllConsumers` / `TestDecisionLockNotHeldDuringNetwork` | 9 | 原三消费者publication、旧请求冻结/新决策、无网络持锁barrier/race断言保留 |
| 9：`TestAccountPrecisionFinalOverlay` / `TestViewPrecisionDeepCopyAndActualRoute` | 9 | 原末层覆盖/无效body0dispatch/actual绑定/深复制/多账号多入口断言保留 |
| 10：`TestAccountMutationCommitPublishAlign` / `TestAccountPostCommitWarningsAndClientCancel` / `TestPrecisionMutationSharedAccountAndAuthPreserved` | 10 | commit→publish→align、warnings顺序/取消、精度/auth全部端到端断言保留，消费6原语 |
| 10：`TestAccountDeletionGuards` / `TestRetiredIDAndDefaultAllocation` | 10 | 删除in-use/最后账号503/0dispatch/历史保留；retired/首账号mutation分配保留，startup reset_from单独迁6 |
| 10：`TestAccountMutationCrashRecovery` / `TestDeleteVersusBeginAndSwitch` / `TestDeletionTracksFrozenInflightAccount` | 10 | mutation/crash重启与删除竞态/冻结账号inflight计数全部保留，不被6基础测试替代 |

### 验收追踪表（2026-10-13批准scope；未来证据要求，非本轮PASS）

| 阶段/验收来源 | 任务 | 必须证据/关卡 | 停止条件 |
|---|---|---|---|
| H工作区、M0（历史） | 1–2 | 保留当时分支/四hash/dirty隔离、install+F/I/R/TS及成功数，不用当前28bbdcd覆盖原343974f基线 | 任何身份/基线问题按原证据报告，不重跑或改写历史 |
| H M0.5，B3.6/10.4/13.6 | 3–4 | 真实CLI直连stub 429/504持续失败/两次后成功/tool retry/双头/GoUsage envelope识别，身份/四批各64次20分钟、子场景24次总180秒/分层retry与总入站/双sandbox/清理 | 缺证据/假设不符/超预算/cleanup失败仍停止；原等待M1门禁已由2026-10-13批准取代，历史NOT_RUN不补假PASS/不重跑 |
| B1–3，P1–17，13.1–3/6/7、14.1–2/4 | 5；7→8→6→9→10→11→12→13 | 一次002冻结/版本校验/回滚；账号文件/三路View/renamewarning/seq/30秒/actual精度-finalbody；每Task整包tests+race+PY/review | M1已批准；非API/配置/startup/安全/storage/编译/race失败不豁免，M1报告后STOP M2 |
| B零账号/no-selection启动；迁入9/10全部基础测试 | 6；10 mutation后回归 | `TestViewImmutableAndEmptyAccounts`及六项startup/absence/预算命名测试：真实Core ready+模型/1M/384K，valid data精确503/no_account/0dispatch；saved行删除/nil cell/不造空ID或request/binding；旧bindings/request_records/用量history逐项保留；失败对齐503/store_unavailable/0dispatch | 零账号不能ready、假账号/假选择/非法空ID持久化、历史丢失/旧断言减弱/非法派发均阻塞 |
| 单一Runtime/所有startup消费者及fixture | 6→9 | 初始Runtime NewRuntime/Load测试归6；Router、dispatcher/HTTP edge、SnapshotProducer及全部serveRuntime/WithBudget/exported/private callers共享一个Runtime；CompileView无key/无catalog循环，doctor/catalog list/config check/integrate离线source修复；9保留publication/无网络锁命名测试 | 留旧Graph真相/第二Runtime、漏caller/fixture/初始Runtime测试、构造/静态预算失败不得归wire |
| API2 snapshot无新wire→正式API3 nullable | 6→18/19/20 | 6仅内部零账号/无选择最小适配，API2字段/DTO/schema/strict decoder/兼容契约不扩张；18正式nullable DTO/OpenAPI/decoder/生成、19真实absence roundtrip/预算/哨兵、20消费，全部原测试保留 | 不新增字段无法实现即STOP报告，不发明shape/字段；临时nullable wire/新API2兼容均未批准，M2须另放行 |
| 每Task提交gate/唯一after-6例外 | 已获准每Task；13/20/21追踪 | 独立review+受影响整包tests/完整race通过；仅实证app/control/integration API3未迁移项有全名/输出/wire因果/独立Core通过证据/18–20 owner，M2遗留=0 | 暂存不替代提交gate；无配置/startup/功能/安全/storage/compile/Python/race/TUI/TS豁免，不增skip |
| 001/002冻结 | 8/13→15/21/34 | 原001字节/checksum、全002一次冻结/旧NULL/主键/四索引及versioned preflight/逻辑rollback；M2消费不改hash | 任一迁移hash漂移/删库/003/旧binary误用真实DB阻塞 |
| M1-only doctor临时偏离/M3关闭 | 7 primitives→6 source adapter/13报告→19/24 | 仅7严格ReadAccounts/ValidateAccountProviders及共享无key模板/ref，无fallback/parser/cache/key输出，全fake local且原安全断言有row map；13报告temporary deviation OPEN；24 `TestDoctorOfflineNoCredentialResolution` AND `TestDoctorLiveUsesCoreProbe` 实测PASS才CLOSED，19只提供Core probe | 真实provider doctor --live未获准；不得据M1 source适配/M2 Core probe提前关闭、伪造available/no-op或弱化两项M3测试 |
| fixture迁移断言覆盖/row map | 7/8/6/9/10；13汇总 | 每Task报告逐行旧file::test/subtest/断言→新落点/等价断言→owner→命令/实测结果；包括doctor、预算、初始Runtime/全部构造及Go/Python/integration/platform，10 mutation端到端证明不被6替代 | 丢行/减断言/仅改schema数字/无对应测试或新skip即阻塞，不以规划矩阵当GREEN |
| B4–6，4/5/6，13.4–6、14.3–4 | 14–21 | N1/finalfragment前置（14=OpenCode四case加载/能力/重启前置；17=Router JSONC拒写 `TestApplyRefusesUnsafeFiles`；21=两者AND闭合）、002设置行为不改checksum、preview/probe/精度API3/DELETE/schema/512KiB，F/I/R/TS/PY | 前置不符、迁移hash变化、M1遗留非0、DTO optional/null不一致、两条证据链任一缺失/误代验 |
| B7/13.5/14.5 | 22–24 | auth含precision/原子login/CLIwarning exit0stderr、use/limit/list/integrate/doctor，F/I | CLI读凭据/key argv/费用越界、unknown自动retry；关卡失败 |
| A7.1键鼠/投影/选中/selection/状态机 | 25–27/30 | Bun纯函数+testRender/mockMouse、四页中文、80×24、一次POST | 乐观current、无键盘等价、focus失效、privacy/race |
| A7.1生命周期、7.2；B8/11.2TUI/13.7/14.5 | 28–30 | 精度连接/编辑键鼠/focus/一次提交/等snapshot、usePaste/mask/清引用、limit/preview/help/mouse0，F/TS | 输入泄漏/乐观精度/非法custom变default、替Core启停、cursor覆盖丢失 |
| H M5，A6.2、B9/3.1/13.6 | 31–32 | 统一文档/profile、test_build拒发行单测、PY/17+诊断synthetic | 包身份偷绕过真实gate、公网/真实配置访问 |
| H M6，B11.2/10/14 | 33 | 新构建429/Router504闭环、最终片段/精度local fake复核；四批各64次20分钟、子场景24次总180秒/分层retry与总入站；功能worktree B10事实/身份/NOT_RUN/diff | 假设不符/超预算/cleanup失败停止；预算开跑前锁定不调高，不回main，不把local/docs当真实OR PASS |
| H M7/§5，A7、B11/14全部 | 34 | 全关卡/独立review/四裁决及精度逐条PASS NOT_RUN FAIL | material finding未解、授权/证据不足 |
| 已接受/未运行风险 | 13/33/34 | GoUsageLimitError用户接受NOT_RUN、outer probe exit未捕获限制逐报告；无真实quota测试，四家live/OR backend精度筛选failover/cache/reasoning、真实用户DB/配置/原生platform/人工终端依旧按原授权清单 | 不重启M0.5/追补真实quota或收费证据、不把local/规划自检当live或平台PASS |

- A中已被H覆盖项：配置页→服务商、API2→3、一行→两行、Go零改动作废，不是验收遗漏。
- B11.2逐组归属：accounts权限/严格解析=7；初始View/零账号ready/503/no-selection持久化及startup=6；哨兵全流程=19/30；并发旧view=9/10；mutation删除/503=10；上限=15/29；崩溃/失败=7/10；retired=7/10；seq/timeline=11/12；preview安全/golden=17；升级/routertest=5/8/15/31；续请求五行=11；60分钟/预算=16/19；真实CLI429=33。startup基础迁6不减10的mutation端到端断言。
- B14精度追踪：规范化/null/[]/mixed/dup/unknown与非OR离线拒=7/18；账号独立/入口共享/authpreserve/retired=9/10/19；ongoing冻结/newtools/actual绑定=9/11/33；末层覆盖/defaultremove/nonORstrip=9/33；no matching不retry/downgrade、安全4xx/503映502=11/33；previewstale/fileunchanged=17；API3optionalnull/generatedDTO/client=18–20；CLIgrammar/原子create/warnings=22；TUIfocus/一次提交/mouse0/未验证=25/26/28–30；512KiB/哨兵=19/34。
- B11.3四类真实费用验证全部留Task34授权清单NOT_RUN；B9其它平台NOT_RUN不阻塞Mac，但必须报告；A7.2用户Terminal/iTerm2人工同样不伪造PASS。
- 当前M1已明确获准，历史M0/M0.5报告门禁不再索取同范围审批；Task13报告后仍停在未批准的M2之前。M1–M7各必需关卡按H及当前更严格每Task规则通过；任何未授权偏离、删/跳/降级测试、需新wire字段或改CI均停止报告。
- 失败临时证据仅私有路径、0700/0600、假凭据；cleanup失败不算PASS，保留安全摘要供定位，不杀用户其他进程或用git clean删除未知文件。

## 历史写作自检（2026-10-12规划证据，不是执行验收）

以下保留当时自检记录，不表示本轮重读H/B/A或重跑验证；其中历史“M1未放行/全部未执行/commit未授权/仅改H/B/P”均由2026-10-13当前说明取代，不能用于当前审批或Task5状态判断。

- [x] H/B/A/P完整freshread；H最高优先、B13/14专项覆盖、A R1.0历史原文不改。四Issue已裁决不重开；用户已审阅通过R1.2，修订校验后M0/M0.5已批准，执行后报告等待M1，未重复索取同范围审批。
- [x] 34任务编号连续/里程碑计数不变，依赖无前向环；M1一次002冻结→M2设置、M0/M0.5报告后M1放行、M2 N1/finalfragment前置仍先于实现。所有实施步骤仍未勾选。
- [x] 规范化/磁盘/metadata/ProviderSpec/Route/请求末层规则→Core mutation→API3/生成→CLI/TUI签名一致；DeleteResult/DTO只有warnings，其他account+warnings，OR optional/null与nonORomit/explicitnull拒绝不混淆。
- [x] 001/checksum不变；002事务/旧NULL与四索引保留、版本化DDL行surface与账本尾未知、未知拒绝字节保护和合法故障逻辑rollback分开、RecoverInterrupted/旧binary风险单列。rename提交/警告顺序/clientcancel/断电限制全任务闭合。
- [x] B14全契约和Review Focus各有归属测试，512KiB/key哨兵/focus/一次提交/no retry/实际冻结/preview vs file sync均追踪；不新增SQLite精度列、API4、fallback UI或实现代码抄本。
- [x] 本次仅apply_patch修改H/B/P，A不改；当前文档委派未创建review文件/worktree/probe/source，未运行M0/M0.5/安装/构建/测试/OpenCode或真实provider/配置/auth/key访问，未checkout/commit/push/fetch。只读Git/哈希与文档一致性校验不算运行PASS；执行阶段worktree/M0 frozen安装/基线/临时probe授权与本次修订边界区分。
- [x] Task1原始输入hash更新为最终R1.2执行前校订H/B和未改A的实际SHA256，P在复制时计算避免自引用；未来M6 B10事实diff/新hash另记，不回写main，三workflow/.agents/其它现有改动保护。
- [x] 有效资格预算统一429/504/工具形状/用量超限四批，每子场景24次/总180秒、每批64次/20分钟，四批独立、不将64当每场景上限；budget immutable开跑前锁定、运行后不调高，旧预算数字仅存于修订原因。应用层5次不等于wire≤6，应用/SDK可见retry与实际总入站分列；原场景/PASS/隔离/隐私/cleanup及零providerrequests/费用保持。
- [x] 工具集无planner委派接口，未实际启动planner/thinker/implementer或冒称委派；本轮按规划职责写作自检，不以文档自检宣称实施已通过。未发现需要新增用户契约决策的缺口，资格/前置/live未运行项仍按关卡保留。
- [x] 此前独立review材料问题已在公共接口、Task18、AppSource及Task20/28输入描述闭合：raw string数组不enum/uniqueItems，server统一trim/lower/固定12枚举校验/dedup/排序，output仍Quantization；create/PUT组合与生成schema命名测试已纳入计划但未执行。34任务/依赖及其余设计不变；本次仅落实用户指定预算/审批修订，M1放行门禁不变，不重新裁决或扩特性。

## 本轮机械自检 / 交接（2026-10-13，仅规划证据）

- [x] 34身份/标题/原测试契约保留；全依赖表记录7→8→6→9→10→11→12→13，无环；迁移矩阵区分6基础startup和9/10实际并发/mutation，不删减或重复交付原断言。
- [x] 中止前已落盘的批准说明/ownership/table先读后保留；补齐初始Runtime测试文件归6、private/WithBudget/serveRuntime精确handoff、公共checkpoint/逐Taskgate与逐断言row map，实际依赖表及验收追踪表同步，不粘贴完整proposal。WT HEAD经read metadata核对28bbdcd，未执行Git/shell。
- [x] 当前M1及每Task本地commit许可与历史M0审批分开；四输入仍不stage/commit。6无新API2字段/临时nullable/兼容权限，18/19正式wire责任不变；doctor临时偏离由13报告OPEN、24两测试AND关闭。
- [x] 本轮仅apply_patch改WT本计划及ignored revision report，未改H/B/A/main/source/brief/ledger；无测试/install/build/stage/commit/实施/subagents。文档读回自检不是运行PASS，未来gate仍须实测。

**当前执行交接状态：** 本轮PLAN REVISION ONLY到此STOP。Task5已有本地提交/审计记录；未来M1剩余从7按新顺序执行，每Task整包tests/race/review后一个本地commit（不含四输入），13交M1报告与doctor OPEN风险后STOP M2。M2/M3未获本次执行权限；真实files/services/provider doctor --live/付费/CI/打包/发布仍未授权。未执行任务没有新增PASS。
