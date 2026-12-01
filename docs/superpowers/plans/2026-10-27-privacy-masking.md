# 本地隐私脱敏 Implementation Plan

> 当前状态（2026-10-30）：Tasks 1–17 的实现、修复及逐任务审阅已完成；后续真实固定模型、资源和原生 GUI 验收按各自源码身份保留。用户接受当前分页匹配索引，进一步优化延期，并授权解决最新 main 的集成冲突、创建 PR 及压缩合并。当前集成验证和剩余发行门槛见[集成报告](../../evidence/privacy-masking/2026-10-30-main-integration.md)。Apple 公证、公开发布和现用安装尚未授权执行；不作为此次源码合并的验收声明。下文未勾选的执行步骤及各轮状态是原始任务流程记录，不再代表当前待办。


> **For agentic workers:** 隔离工作树 + implementer/reviewer 逐任务执行已获批准，使用 superpowers:subagent-driven-development，顺序仍为 1..17；不是 Native，不再询问执行模式。**已获用户批准：本次 C + post-commit cleanup warning/重启契约修订已批准，Task 1 fix round 3 实施中。** Task 1 已实现并修复两轮但独立审阅仍 SPEC❌；现续接 fix round 3 和既有审阅循环，不重启 Task 1 或再次索取同步/执行批准。Steps use checkbox (`- [ ]`) syntax for tracking；不以代码存在/测试报告代替任务验收。

**Goal:** 在 ModelRouter 当前 Chat Completions 链路完整实现本机规则/模型脱敏、普通与流式回复及工具参数还原、隐私设置和脱敏观测。

**Architecture:** Core 实例持有不可变隐私策略和按会话分区的检测状态，在最终请求体合成后、唯一一次 RoundTrip 前替换敏感值；还原融入现有 Relay 的提交和计数流程。独立 helper 负责本地模型推理，独立有界 Journal 保存摘要和内存详情。GUI 通过现有 Rust 控制桥访问专用隐私 API。

**Tech Stack:** 当前 Go 1.25 module、标准库、现有 `internal/platform` / `internal/jsonstrict`；新增 `golang.org/x/net/publicsuffix@v0.56.0`；固定 Privacy Filter q8 GGUF / pf-v2 helper；Vue 3、TypeScript、Vitest、Tauri 2 / Rust；Python 标准库用于隔离验收。保持当前锁文件和 Rust 1.91 下限，不引入 Python/PyTorch 产品运行时。

**Spec:** [本地隐私脱敏、回复还原与脱敏观测](../specs/2026-10-27-privacy-masking-design.md)。审批沿革：2026-10-27 原设计、P07 澄清（生产 n=1/choice index=0，多 choice 仅作 Restorer 组件防串接）、文档同步及独立审阅后的执行均已获用户批准；详见只读 SDD ledger。保留全部既有批准，不把本次窄阻塞写成整个设计被拒。用户已批准本次保存语义修订；§4.2 和本计划相应投影/断言为已批准契约（Task 1 fix round 3 实施中）。此段保留原始审批沿革；Task 1 的历史 Go/race 报告和 baseline PASS 不替代后来任务验收。当前执行与提交授权以上方 2026-10-30 状态为准。

## Global Constraints

- 完整对齐仅指现有 `POST /v1/chat/completions` 链路；不增加 Responses、Anthropic、Gemini、搜索或媒体接口。生产请求 n 省略/1、响应单 choice index=0，保留 usage-only choices:[]；隐私开/关均不放宽，P07 的多 choice 仅是 Restorer 组件隔离验收。
- 脱敏默认关闭；`secrets=true`、`personal=false`、`model_enabled=false`、`preserve_format=false`。总开关控制全部请求检测。
- 每请求固定策略 revision 和模型制品身份；对每个实际目标的最终 Body 完成覆盖后再脱敏。默认一次上游 RoundTrip；沿用当前 main 已显式配置的受控 failover 资格，不新增重试。每次派发前分别准备映射，保留各自回复还原所有权；Journal 详细值/计数描述最终准备的尝试，路由尝试全量由 durable attempt 元数据负责。
- block/脱敏失败/取消时不得派发该尝试；若此前已收到具备 failover 资格的上游响应，不得把整条请求伪报为零次派发；启用模型而模型失败时不退化成仅规则的外发请求。
- 严格 UTF-8、JSON 重复键和深度检查；请求 8 MiB、SSE 帧 1 MiB、普通响应输入/还原输出各 32 MiB；路由快照仍为 512 KiB。
- 自定义规则最多 32 条，类别名最多 24 ASCII 字符，前缀 3–64 字节、RE2 最多 300 字节且不匹配空串；词和白名单各 200 项、每项 256 字节；设置 PUT 256 KiB。
- 持久隐私目录 0700，配置/密钥/模型/缓存/摘要 0600，可执行文件 0700；不改变 server TOML、router.json 版本或主 SQLite schema。
- **已批准 C 契约（规格 §4.2，原 Task 1 fix round 3 契约）：** 单 marker + 固定 staging；每次重试确认 marker、保留 key/父目录及最终配对的持久性。C 前故障不发布新 revision；C 后清理失败返回新 revision + nil 保存 error + 独立 `warning_code=privacy_cleanup_pending`，不把数据目录 sync 失败降成警告。只修改本提案涉及的保存/投影断言，不削弱其他 P 要求。
- 请求原值、原文、回复和还原映射不落盘；用户主动保存的词、规则和白名单是私有设置例外，不进入日志或全局快照。
- 独立 HMAC key、至少 128 位 tag；空闲状态最多 256 分区/200,000 值/64 MiB、30 分钟 LRU；活跃映射另有 64 MiB，单项至少计费原值+替代值+128 字节。
- 每流最多 128 个还原通道、256 KiB 候选尾部、两个最大 SSE 帧的待处理预算；不能缓存整个流，也不能伪造成功 `[DONE]`。
- 模型固定 1,637,572,192 字节；模型、helper 的 URL/修订/SHA 逐字采用规格 §7.1；不用 latest，不自动下载或自动启用。
- 单 helper / 单推理批次；请求队列不超过 8，预览最多一个等待槽且低优先级；GPU 加载 40 秒，整个隐私阶段 120 秒，空闲 10 分钟卸载；退避从 30 秒倍增至 10 分钟。
- 检测缓存最多 20,000 项/32 MiB，只留 HMAC 摘要、模型/格式身份和位置类别；缓存坏掉按未命中处理。
- Journal 队列容量 256；摘要保留 30 个 UTC 日期/100 MiB，详细值每请求最多 256 项；最近 400 条片段/100 个请求体、单体 4 MiB，详情连同原值映射共 64 MiB。
- preview 解码文本 16 KiB、响应 1 MiB、命中详情 512 项；列表默认 50/最多 200 条及 256 KiB；payload/reveal 仅自身路径允许 8 MiB 响应。
- 控制 API 仅 loopback/control Bearer，复用 Host/Origin、精确路径和 no-store；WebView 不获得控制 token、HMAC key 或凭据解析器中的秘密。
- 使用临时 HOME、隔离 config/state/端口、合成哨兵和假上游；不使用真实账号、付费上游、真实 Core 或 `/Applications` 安装。
- planner 本地编写/修订不执行依赖命令、下载模型、实现产品或运行产品试验；controller 的既有基线依赖安装/验证另见 §0。验收通过必须有执行记录，不能把计划中的预期写成 PASS。
- 每次提交先审阅工作区与暂存差异；下文目录级 git add 只适用于目录内全部变更均属该任务的情况，否则逐文件暂存；不把无关改动或其他任务的未完成代码纳入提交。

## Review Focus

1. JSON 转义键、嵌套 arguments 和非 BMP 字符可能让路径保护/区间切分失效；Task 4 的 `TestPrivacyJSONEscapedAliasAndUnicode` 验证未漏检且未破坏 UTF-8。
2. terminal、usage 或空帧到达时仍有部分替代值，用户应得到完整逻辑文本且 usage 只算一次；Task 6 的 `TestPrivacyTerminalAfterPartialAndNoDoubleUsage` 验证。
3. 中文/空格路径或校验后替换文件的竞争不应执行错误 helper/覆盖外部文件；Tasks 1、7、8 的私有路径和制品身份测试验证。
4. 模型删除、策略保存或连接切换后，旧下载完成/旧 UI 回复不得重新启用模型或显示旧原值；Tasks 10、14、15、16 的 generation/identity 测试验证。
5. UTC 跨日、时钟回拨、磁盘满和清空队列竞争时，统计应说明缺口并避免旧记录复活；Task 11 的 `TestJournalUTCClockStepCoverage` 等测试验证。

---

## 0. 基线、文件结构和任务依赖

执行基线固定为 `6f4858255bb18a726f66be527372430c04ff4749`，工作树为 `$HOME/Git/How/How/ModelRouter/model-router-privacy-masking`，分支 `feat/privacy-masking`。2026-10-27T04:14:33Z 观察 HEAD/main/该分支均指向此 SHA，修订开始时 tracked 工作区干净。其他 main checkout 的 workflow、权限文件和 `.agents/` 修改不在本工作树，不能写成“本目录有修改”。参考仓库固定为 `4a33cf0a986e419b93d1bb10f161291faba4e134`，只读使用。

同一时刻的非约束性 ref 观察：目标组 `feature/target-groups-rule-routing`=`fb274f20a7fe1176cfc23dbb76313f2f8ad51f8a`；生命周期 `feat/independent-core-lifecycle`=`3a668819d7fa52f2c548c7240a4c8e7eec9eb089`；stream fix=`af18152c61c9bc5789208268e4d559c0226d853f`；metrics=`9f2a21c3491463c6ba51d2b8aa8a60f9c2c06fe7`。它们不在本基线，可并发移动；不是执行依赖或合并授权。不 merge/cherry-pick/rebase、不移动 main。后续获准集成才重新记录 SHA 并协调共享文件；不能借“保留分支行为”引入与本规格冲突的 metrics 语义。

保留用户已选隔离工作树，不新建、不切换、不重新选择 Native。执行阶段按 using-git-worktrees 核实并复用此树；若其 HEAD 意外偏离固定基线，先停下报告，不 reset 或覆盖他人修改。本次 planner 本地修订不进行工作树管理、依赖命令、服务操作、模型下载或提交。

基线已由 `.superpowers/sdd/2026-10-27-privacy-masking/baseline-report.md` 记录：2026-10-27 04:01 UTC，`go test ./...`（18 包通过）、GUI `bun run check`（35 文件/776 tests）、`src-tauri` `cargo test --locked`（116 tests）均 PASS；无既有失败。使用 Go 1.27.1、Bun 1.4.2、Rust/Cargo 1.91.1；这不改变产品 Go 1.25/Rust 1.91 下限。controller 委派的 baseline tester 已执行 `bun install --frozen-lockfile`，没有依赖版本/锁文件变更；本轮文档修订不重做。baseline PASS 只证明原代码状态，执行审批已经完成，不能把基线或 Task 1 历史测试报告当作 P01–P22 验收。原有 TDD/全量验证命令逐字保留，本次窄修订批准后继续相应验证，不声称已重跑。

| 所有者 | 新建/修改位置 | 责任 |
| --- | --- | --- |
| 设置/共享类型 | 新 `internal/privacy/types.go`、`errors.go`、`limits.go`、`settings.go`、`repository.go`、`private_files.go` | 严格策略、私有原子保存、密钥及快照 |
| 检测与映射 | 新 `internal/privacy/rules.go`、`personal.go`、`custom.go`、`tokens.go`、`known.go`、`memory.go`、`shape.go` | 规则、动作、稳定替换、分区与预算 |
| 内容转换 | 新 `internal/privacy/json_walk.go`、`json_paths.go`、`engine.go`、`restore.go`、`restore_stream.go` | 保字节 JSON 变换和纯文本增量还原 |
| 模型 | 新 `internal/privacy/pii/artifacts.go`、`fetch.go`、`install.go`、`protocol.go`、`process.go`、`scheduler.go`、`cache.go`、`backend.go` | 制品、进程、排队与缓存 |
| 协调与记录 | 新 `internal/privacy/service.go`；新 `internal/privacy/journal/types.go`、`store.go`、`memory.go`、`query.go`、`journal.go` | 模型/策略协调；摘要与有界详情 |
| 数据接缝 | 新 `internal/gateway/privacy_restore.go`；新 `internal/app/privacy_runtime.go`、`dispatch_privacy.go`、`privacy_control.go`；改 `internal/app/run.go`、`serve.go`、`dispatch.go` 和 `internal/gateway/relay.go` | 实例装配、唯一派发和真实写入计数 |
| 控制接缝 | 新 `internal/control/privacy.go`、`privacy_decode.go`；改 `internal/control/snapshot.go`、`api/control.openapi.yaml` | 鉴权后的隐私专用接口与严格 DTO |
| 原生/前端传输 | 改 `apps/gui/src-tauri/src/control.rs`、`control/tests.rs`、`src/transport/tauri-fetch.ts`；新 `src/control/privacy-client.ts`、`privacy-decode.ts` | 显式 allowlist、分路径预算、解码 |
| 界面 | 新 `apps/gui/src/composables/usePrivacy.ts`、`useMasking.ts`；新 `components/PrivacySettings.vue`、`PrivacyPreview.vue`、`PrivacyModel.vue`、`MaskingDetail.vue`；新 `pages/Masking.vue`；改 `pages/Settings.vue`、`App.vue`、`workspace-theme.css` | 草稿/预览、模型管理与观测 |
| 来源与验收 | 新 `THIRD_PARTY_NOTICES.md`、`third_party/magpie/LICENSE`、`native/privacy-filter/`、`scripts/privacy_trial/`、`docs/evidence/privacy-masking/README.md` | 来源、固定构建、隔离试验与证据 |

下文简称 GUI 根为 `apps/gui/`；其中 `src/`、`tests/` 路径均相对这个根。Go 路径相对仓库根。每个新生产文件配套同目录 `_test.go`，前端/原生测试位置在任务中列出。

执行顺序固定 1→2→…→17；接口依赖：1→2→3→4→5→6；1→7，4+7→8→9；4+9→10；3+4+10→11；6+10+11→12→13→14→15→16→17。补上 10→11 是标注修正，不是重排任务或原顺序不能编译的证据。共享文件不并行改动。

`internal/privacy` 定义共享类型及依赖接口，**不导入自己的 `pii`、`journal` 子包**；子包可使用父包的类型，`internal/app` 负责装配，防止循环依赖。

## Task 1: 私有策略仓库与可恢复的失败状态（P10、P15）

**历史状态（原 Task 1 fix round 3 前）：** 已实现 + fix rounds 1/2，当时未获独立审阅通过；其他三项审阅 finding 已解决，最后证据 unlink 后目录 sync 失败的 finding 由本次已批准 C 契约处理。`task-1-report.md` 的历史“addressed”不覆盖独立审阅结论；原生 Windows durability NOT_RUN。以下 C/清理与 warning 改动已获用户批准，本轮按批准修改现有 untracked 代码与测试。

**Files:** 创建结构表中的设置/共享类型文件及 `internal/privacy/repository_test.go`、`settings_test.go`、`private_files_test.go`。不改真实 state；Core 的 init/serve 接线留到 Task 12。

**Interfaces:** 定义 `Settings`（规格 §4 全字段与 JSON 名称）、`Rule{Kind,Prefix,Regex string}`、`UpdateRequest{BaseRevision string; Settings Settings; RepairKey bool}`、`Snapshot{Revision string; Available bool; Settings Settings; ErrorCode string; WarningCode string}`；新增 `WarningCode` 的 JSON tag 精确为 `json:"warning_code"`，必填字符串，仅 `""` / `"privacy_cleanup_pending"`，不复用 ErrorCode。`Policy` 是不可变句柄，`Revision() string`。`OpenRepository(stateDir string, opts RepositoryOptions) (*Repository,error)`、`Inspect() Snapshot`、`Freeze() Policy`、`Update(ctx context.Context,in UpdateRequest) (Snapshot,error)`、`DeriveKey(purpose string) ([]byte,error)`；purpose 仅 tokens/cache，只从已发布且 available 的 key 返回独立域派生键副本，根 key 不导出。opts 保留时钟/文件接缝，已批准新增 `DurableAncestor *os.Root` 作为调用方已持久 provision 的 anchor 前提；模型状态仍由 Task 10 的 Service 验证。操作性配置错误产生 unavailable 仓库而非使控制服务退出。定义只含固定 `Code` 的 `privacy.Error` 和 `StatusCode(error) int`，不能保存原文错误。

`Settings.Categories` 为 `map[string]bool`，`Actions` 为 `map[string]string`，Words/Allow/UnmaskedProviders 为 `[]string`，Rules 为 `[]Rule`，其余规格开关为 bool；wire 键逐字用规格 §4.1。类别表/默认值来自固定 reference，动作仅 mask/warn/block；Rule 的 kind 为参考规则的安全类别名（最多 24 ASCII 字符），prefix/regex 二选一。Policy 的编译内容可由同包访问，不要求公开可变 Settings；增补安全值访问器 `ModelArtifact() ModelIdentity`，其中 `ModelIdentity{ModelSHA256,HelperArchiveSHA256,Target,DetectorVersion string}` 只含固定身份、不含路径/原文/密钥，零值表示未选用模型。Task 7 产生清单身份，Task 10 在 Service.Freeze 内绑定副本；Repository.Freeze 不读取动态模型状态。操作性读盘/密钥故障返回非 nil unavailable Repository、nil error；只有取消/非法装配等无法提供服务对象的错误返回 nil、error，Task 12 必须中止启动而非省略隐私服务。

**已批准 package-private 准备接缝（Task 1 定义，Task 10 消费）：** `(*Repository).updateWithKeyPreparation(ctx context.Context, in UpdateRequest, prepare func(ctx context.Context, tokenKey []byte, keyChanged bool) (publish func(), abort func(), err error)) (Snapshot, error)`。public Update 委托同一路径且 prepare=nil，仅供尚无 Service 的仓库使用；Core 装配后 mutation 只经 Service。CAS/资格通过后每次调用非 nil prepare：参数是本次候选配对的 tokens 域派生键临时借用 slice（settings-only 来自保留 key），绝非根 key；keyChanged 只由 Repository 的实际 key-repair 决定。Task 1 不依赖未来 TokenStore/Service 类型，Task 10 定义精确 consumer `(*Service).prepareKeyChange(ctx context.Context, tokenKey []byte, keyChanged bool) (publish func(), abort func(), err error)`。健康 settings-only 返回无副作用的 publish/abort；若 unavailable 启动尚无 TokenStore，即使 keyChanged=false 也须准备首次绑定，不能在 C 后再调可能失败的 DeriveKey/NewTokenStore。cache 仍通过已发布 key 回调读取。

**锁/CAS/取消与所有权：** Repository 的 updateMu 串行整个更新，mu 只保护已发布状态；持 updateMu 后在 mu 下复核 CAS/故障修复资格，释放 mu 才生成候选和调用 prepare，CAS 拒绝或预先取消零 prepare。Task 10 以 Service.opMu 串行 mutation，Service.mu 只短时保护策略/TokenStore/修复准入标志；任何 prepare/abort/publish 调用或等待 Backend 工作均不持 Repository.mu，等待期间也不持 Service.mu。正常取锁方向为 Service.opMu→Repository.updateMu→短时 Repository.mu；Service 读状态可在 Service.mu 下读 Repository.mu，Repository 不反向持 mu 获取 Service.mu。worker 的 CacheKey 只获取 Repository.mu，不取两个更新串行锁，不能因 ResetCache 等待它而死锁。prepare 开始修复 gate 后保持 unavailable，完成后及每次 C 前发布屏障前复核取消；C 前失败调用 abort，C 后不再将取消变成未提交。

prepare 失败须自行销毁部分资源并返回 nil callbacks；成功须返回非 nil publish/abort，Repository 恰调用其中一个：C 时在 mu 下发布仓库状态，释放 mu 后立即调用不失败 publish（仅内存指针/准入切换），再做磁盘清理；修复 gate 在 publish 完成前阻止 Service.Freeze/Prepare 使用不匹配状态。返回的 publish/abort 不重入 Repository 更新、不做 I/O 或等 worker；abort 保持故障准入关闭并销毁候选，不能恢复已作废缓存。Repository 在 prepare 返回后清零借用派生键，Task 10 仅可复制进私有候选 TokenStore；abort 清零其密钥、丢弃 scope，Repository 同时清零未提交根 key/临时副本；publish 才转移候选所有权。所有候选对象无 DTO/日志/WebView 投影。

**已批准 anchor producer/consumer：** Task 12 的 `provisionPrivacyAncestor(stateDir string) (*os.Root,error)` 在 app 内按规格 §4.2 的宿主 provisioning 前提获取/固定已持久用户数据容器，并只在拥有写权限的应用 state 范围内建立 anchor；不是仅从最近存在目录猜测持久性。它确认所有新建或此前未确认的应用祖先及父目录项屏障、接至该容器后才返回 pinned anchor，测试调用方也须显式提供相同前提。Task 1 从 opts.DurableAncestor 取得独立 pinned handle（调用方可在 Open 返回后关闭自己的 handle），验证 stateDir 同卷、相对包含关系及路径/身份；只同步 anchor 以下新建或未确认的链接及所需父项，包含 anchor 内新子项的 sync，不同步 anchor 以上的系统祖先。缺失/不可信 anchor、逃逸/换身份或必要屏障不支持返回 unavailable 仓库且零最终数据 rename，不生成第二种恢复协议。

- [ ] **Step 1 — 写测试：** `TestPrivacyDefaultsAndStrictSettings` 检查 `!got.Enabled && got.Secrets && !got.Personal && !got.ModelEnabled`；`TestPrivacyRepositoryCASAndFailure` 检查 **C 前**失败后 `got.Revision == before.Revision`、两个相同 base 写入只有一个成功（含成功带 warning）；`TestPrivacyUnavailableAndExplicitRepair` 检查已有状态缺配置为 503、`repair_key` 仅故障态允许。`TestPrivacyPrivatePathIdentity` 覆盖中文/空格路径、symlink/父目录替换与 0700/0600。
  同一测试表补全 preserve_format=false、类别默认值/空容器、并发 CAS、未知/重复键、非法 UTF-8、256 KiB±1、规则/词/白名单的规格长度边界；故障注入覆盖临时写入、fsync/发布失败和修复中断，不新增功能。
  **已批准断言矩阵（继续原测试名/命令，不删掉失败路径）：**
  - `TestPrivacyRepositoryCASAndFailure` 对 settings-only/key-repair 分别覆盖 staging 写/fsync/close/身份、marker 确认、各数据 rename 及最终数据目录 sync 的 C 前错误/取消：旧 revision、非 nil 安全 error、事务故障 unavailable、Freeze/DeriveKey 拒绝新值；保留 `failed settings publication cannot reopen available` 的数据 sync 负向含义。不匹配的新 key/旧 settings 等中间配对重开从不放行。
  - 同一测试在 C 后分别注入最后 marker unlink 失败、unlink 成功后最终清理 sync 失败及取消；必须新 revision、`Available=true`、`ErrorCode=""`、`WarningCode="privacy_cleanup_pending"`、`err==nil`，Inspect/Freeze/派生 key 与新配对一致。重开覆盖 marker 残留/不可验证/复现→unavailable，以及 marker 缺失+有效配对→available；不是两种结果随意任选。
  - 保留 `compound` 子测试组及 `go test ./internal/privacy -run 'TestPrivacyRepositoryCASAndFailure/compound' -count=1` 的定位意义：在最后清理故障后再让所有 create/write/rearm 失败，仍断言已提交+warning，无补偿写依赖/新 guard。旧 `late ... stays unavailable` 子例仅在批准后按 C 后语义改名/改断言并记录映射，不能把其 503 期待删除后宣称原契约已通过。新 base 的后续保存正常 CAS，旧 base 为 409、不轮换 key；重启 settings 恢复保留 key、key-repair 仍须显式 repair_key 且可再轮换。
  - `TestPrivacyUnavailableAndExplicitRepair` 从**第一次** OpenRepository 就注入故障（不能先用成功初始化掩盖前提），覆盖显式 anchor 以下新建/既有未确认链接屏障、anchor 缺失/不支持/替换/跨卷、保留 key 的实际 fsync/close/身份和首次 pair 的 C 前/C 后分支；断言不对 anchor 以上系统祖先请求写/flush。Open 的操作错误仍返回非 nil unavailable 仓库+nil error，C 后则已提交仓库+warning。两种 marker 的 retry 确认失败都记录 **零数据 rename**，不能只检查返回码或可读性；marker 未持久时不伪造跨重启永久错误保证。
  - `TestPrivacyDefaultsAndStrictSettings`/`TestPrivacyPrivatePathIdentity` 保留 safe formatting、BaseRevision 哨兵及所有权限/身份断言，增加 warning JSON 必填/安全枚举、String/GoString/错误/日志无输入/路径/原始诊断；不得借字段是 string 原样打印恶意值。C 前未触及事务的校验/CAS/取消继续不改变原可用性，事务开始后的取消则按 §4.2 失败表。
  - `TestPrivacyRepositoryCASAndFailure` 用窄 prepare fake 验证只传候选 tokens 派生键、公开 DeriveKey 在 unavailable 时仍拒绝；CAS/早取消零回调，prepare 内可由 worker 调 Inspect/DeriveKey 而不死锁；prepare 后取消/数据屏障失败仅 abort，C 后仅 publish，借用键清零且失败候选无泄漏。真实 TokenStore/缓存消费留给 Task 10，不提前引用后续类型。
- [ ] **Step 2 — RED：** `go test ./internal/privacy -run 'TestPrivacy(Default|Repository|Unavailable|Private)' -count=1`；预期缺少新接口或上述命名断言失败，排除测试语法/夹具错误。
- [ ] **Step 3 — 实现（本修订已批准）：** settings 编译使用 RE2 和既有 jsonstrict；内部深拷贝 slices/maps。按上述分锁/prepare 接缝复核 revision，按规格 §4.2 确认 anchor 以下未确认链接/保留 key 的实际持久性，每次尝试均建立或重新确认单个有界 kind marker；marker 确认成功前不得 rename 任一最终数据文件。staging 写入/fsync/close/私有身份验证后 rename，确认最终文件身份与全部数据/目录屏障，在 C 发布不可变策略/key/revision 和准备好的内存状态，随后才 unlink marker 并 sync 清理。内部明确区分未提交错误与已提交清理待办，不能让 cleanup error 折返为旧 revision；C 后返回新 Snapshot、nil 保存 error，清理失败或取消致清理未完成才带独立 warning，清理已确认完成则为空串。只保留两个最终文件、单 marker、固定 staging，不添加 WAL 或更多末端 evidence。启动时双缺失且无其他隐私状态才初始化；marker 存在/不可验证重开 unavailable，不能接受混合配对。`String`/`GoString`/日志投影只输出安全摘要。
  `jsonstrict.CheckNoDuplicateKeys` 只负责结构/深度/重复键，调用者另查原始大小、UTF-8、字段集合/类型。`private_files.go` 拥有私有原子替换顺序（参考 `credentials.writeAccountsAtomic`，不访问账号数据），不假定 platform 有 atomic-replace API。以 Go 1.25 的 `os.Root` 固定已验证目录做相对创建/rename/清理，拒绝 symlink，并复核目录/文件身份及权限；不能仅 Lstat 后用绝对路径写入。Windows 保留现有 owner/DACL 及修复后的身份核对 sync 原语，不能以 chmod 代替。**数据** rename 后目录 fsync 未成功仍属 C 前错误，不照搬凭据写入的“目录 fsync 失败仍成功”；只有 C 后清理同步可返回 warning。保留 Inspect 的 warning，直到确认清理完成；活进程已知已提交 marker 不误判为未提交，后续新 base 仍需所有屏障，重启则不推断历史成功送达。无任意介质/fsync 谎报成功保证。
- [ ] **Step 4 — GREEN：** 重跑 Step 2，并运行 `go test -race ./internal/privacy ./internal/platform -count=1`；所有断言通过，合成秘密不在日志、错误和非设置文件中。
- [ ] **Step 5 — Commit：** `git add internal/privacy`；`git commit -m 'feat: add private revisioned privacy policy storage'`。

## Task 2: 规则、类别、自定义词与动作（P02、P03）

**Files:** 创建 `internal/privacy/rules.go`、`personal.go`、`custom.go`、`rules_test.go`、`personal_test.go`、`actions_test.go`；创建 `THIRD_PARTY_NOTICES.md`、`third_party/magpie/LICENSE`；修改 `go.mod`、`go.sum`。

**Interfaces:** `Candidate{Start,End int; Kind,By,Action string}` 只含位置/分类；`FindCandidates(text string,p Policy) ([]Candidate,error)`、`ResolveCandidates(text string,p Policy,in []Candidate) ([]Candidate,error)`；`CategoryDescriptor{ID string; Kinds []string; DefaultOn bool}`（wire `id,kinds,default_on`）和 `Categories() []CategoryDescriptor` 供 GUI 读取，不导出可变全局表。By 从本任务起固定为 rule/yours/word/model/known，Action 为 mask/warn/block；内置秘密及个人规则都用 rule，自定义规则用 yours。命中 Kind 保留检测器安全类别名，与 actions 的键一致；中文/模型后处理放在 personal.go，不要求复制原文件名。

- [ ] **Step 1 — 写测试：** 移植参考的内置秘密/个人信息/中文/误判样例为 `TestPrivacyRuleCorpus`、`TestPrivacyPersonalCorpus`；`TestPrivacyActionsAndOverlap` 检查白名单先排除、warn 原样、任意有效 block 不能被更大 mask 范围吞掉；`TestPrivacyWordsAndCustomRE2` 覆盖大小写、32/33 规则及空串正则拒绝。按规格最长范围及固定来源次序断言结果区间。
- [ ] **Step 2 — RED：** `go test ./internal/privacy -run 'TestPrivacy(Rule|Personal|Actions|Words)' -count=1`；预期检测和动作断言失败。
- [ ] **Step 3 — 实现：** 从固定参考提交改编 `redact.go` 的检测部分、`more.go`、`rules.go`、`model.go`/`zhname.go` 的过滤器；不带入其全局映射、插件或 Scrub 缓存。加入 `golang.org/x/net/publicsuffix@v0.56.0`，保留项目 Go 1.25（[依赖的固定 go.mod](https://raw.githubusercontent.com/golang/net/v0.56.0/go.mod) 声明 1.25.0），不照搬参考仓库的整个 go.mod。保留 MIT 通知与逐文件来源映射。
- [ ] **Step 4 — GREEN：** 重跑 Step 2；`go test ./internal/privacy -count=1`；`go list -m -json golang.org/x/net` 确认精确版本，检查 go.mod 未提高工具链下限。
- [ ] **Step 5 — Commit：** `git add internal/privacy go.mod go.sum THIRD_PARTY_NOTICES.md third_party/magpie/LICENSE`；`git commit -m 'feat: add privacy rules categories and actions'`。

## Task 3: 稳定替代值、会话映射及格式模式（P03、P04）

**Files:** 创建 `internal/privacy/tokens.go`、`known.go`、`memory.go`、`shape.go` 及 `tokens_test.go`、`known_test.go`、`memory_test.go`、`shape_test.go`。

**Interfaces:** `Scope{SessionHMAC,LinkID string}`；`NewTokenStore(key []byte,limits MemoryLimits) (*TokenStore,error)`、`Begin(scope Scope,p Policy) (*MappingLease,error)`；lease 的 `Replace(kind,value string) (string,error)`、`Known(text string) []Candidate`、`PublishKnown() error`、`Close()`。`MemoryLimits` 使用全局约束的生产值，测试可用更小预算；`Capture` 为不可 JSON 序列化/默认打印原文的只读内存对象，方法为 `Clone(maxBytes int) (Capture,bool)`、`SizeBytes() int`、`Reveal(hitID string) (string,bool)`。同包私有 `newCapture(valuesByHit map[string]string) Capture` 在 Task 4 绑定本请求 hit ID 与 lease 中对应值，不按任意 placeholder 对外查值。

- [ ] **Step 1 — 写测试：** `TestPrivacyStableTokensAndRebuild` 检查相同 key/类别/原值 tag 相同且重建后可还原；`TestPrivacyKnownScopeAndAllow` 检查同会话换语境识别、另一会话无映射、白名单生效；`TestPrivacyCollisionAndPinnedBudget` 注入碰撞与小预算，检查 `if err == nil { t.Fatal("collision/capacity accepted") }` 且活跃 lease 未被淘汰。`TestPrivacyFormatShape` 检查 8–4096 字节/至少 6 可替换字符、前缀/字符类、失败回退与原值不同。
- [ ] **Step 2 — RED：** `go test ./internal/privacy -run 'TestPrivacy(Stable|Known|Collision|Format)' -count=1`；预期映射/作用域/预算断言失败。
- [ ] **Step 3 — 实现：** tag 固定使用域 `modelrouter/privacy-token/v1` 的 HMAC-SHA256 前 16 字节；与 shape/cache 的域分开。索引采用参考的已知值加速方式，分区 LRU；先计费后插入，未成功 publish 的 lease 关闭回滚未发布资源。原值格式化/序列化入口均为安全摘要；Capture 单独克隆，不能把整个会话交给 Journal。
- [ ] **Step 4 — GREEN：** 重跑 Step 2，`go test -race ./internal/privacy -count=1`；并发 lease、重复 Close、LRU/30 分钟假时钟均通过。
- [ ] **Step 5 — Commit：** `git add internal/privacy`；`git commit -m 'feat: add scoped stable privacy replacements'`。

## Task 4: 保字节 JSON 脱敏引擎（P01、P05、P15）

**Files:** 创建 `internal/privacy/json_walk.go`、`json_paths.go`、`engine.go`、`json_walk_test.go`、`json_paths_test.go`、`engine_test.go`、`testdata/chat-privacy.json`（合成数据）；修改 `internal/privacy/types.go` 定义本任务引入的共享类型。

**Interfaces:** 定义 `Priority` 的 `RequestPriority`/`PreviewPriority`、`Found{Start,End int; Label string}`、`FindResult{Matches [][]Found; ModelArtifact ModelIdentity; Wait time.Duration}`、`ModelFinder.Find(ctx context.Context,texts []string,priority Priority,expected ModelIdentity) (FindResult,error)`；`NewEngine(store *TokenStore,model ModelFinder) *Engine`、`MaskJSON(ctx context.Context,p Policy,scope Scope,body json.RawMessage,priority Priority) (*Prepared,error)`。`Prepared` 暴露 `Body() json.RawMessage`、`Hits() []Hit`、`Restorer() *Restorer`、`Capture() Capture`、`Stats() ProcessingStats`、`Close()`；`ProcessingStats{ModelArtifact ModelIdentity; Masking,ModelWait time.Duration}` 为只读值。`Hit{ID,Kind,By,Action,Placeholder string; Length,Count int}` 无原文。本任务在 `types.go` 定义仅持映射 lease 的 opaque Restorer，Task 5 补方法。正常运行的失败也返回非 nil Prepared 的安全摘要/Stats，但 Body/Restorer 不可用于派发；调用方对非 nil 一律 Close。

身份/耗时链固定为 Service.Freeze→Policy.ModelArtifact→Find(expected)→FindResult→Prepared.Stats→Ticket.Prepared。Backend 校验 expected 等于本批/缓存实际身份，失败不能换成 Status() 的最新身份或退化规则；错误返回仍带已测 Wait。Engine 汇总各次 Find 的 Wait，Task 10 Service 在返回（含错误）前记录整个 Prepare 的单调时钟 elapsed 为 Masking，含规则、验证、排队、加载和推理但不含上游网络。ModelWait 只计成功入队至 worker 领取/取消的等待时长，排队取消计已等待值，缓存直接命中/无模型/入队即拒绝为 0；加载、推理及退避不伪称排队。并发观测不可从全局 ModelStatus.LoadMS/Waiting 推导请求耗时。

- [ ] **Step 1 — 写测试：** `TestPrivacyJSONPreservesStructure` 断言未修改字节、`9007199254740993`、model/tool IDs/schema/签名不变；`TestPrivacyJSONEscapedAliasAndUnicode` 覆盖 `\u` 键名、嵌套 arguments、反斜杠/emoji、业务 `signature/name/id` 不错误豁免；`TestPrivacyFinalBodyLimitAndBlock` 断言展开后超过 8 MiB 为 413、block 返回摘要且无可派发 Body。
  补入 `TestPrivacyFinalBodyStatsAndPriority`：假 finder 观察 request/preview priority 和冻结 identity；成功/排队取消/模型错身份都能提取安全 Stats，失败 Body 不可派发。原边界表补足最终 8 MiB±1、重复键/深度复检及签名对象/schema description/媒体引用保护。
- [ ] **Step 2 — RED：** `go test ./internal/privacy -run 'TestPrivacy(JSON|FinalBody)' -count=1`；预期路径/精度/上限断言失败。
- [ ] **Step 3 — 实现：** 采用参考 walker 的字节区间替换，不全体 map/float64 重编码；路径使用分段对象而非用 `.` 连接键，避免含点键冲突。工具 JSON 字符串按层解码/编码，扫描 schema 的 description、保留签名/结构。先计算候选/动作再统一替换，重检严格 JSON/8 MiB 成功后，仅 RequestPriority 才 PublishKnown；PreviewPriority 使用临时映射且不 publish。model 为 nil 且策略要求模型时安全失败。将检测耗时与待用正文保存在内存 Prepared，方法返回只读副本。
- [ ] **Step 4 — GREEN：** 重跑 Step 2，`go test -race ./internal/privacy -count=1`；新增 JSON round-trip fuzz seed 后运行 `go test ./internal/privacy -run '^$' -fuzz '^FuzzPrivacyJSONRoundTrip$' -fuzztime=15s`，所有输出满足结构/范围约束。
- [ ] **Step 5 — Commit：** `git add internal/privacy`；`git commit -m 'feat: mask final chat JSON without rewriting protocol structure'`。

## Task 5: 普通及增量文本还原器（P06、P07、P08）

**Files:** 创建 `internal/privacy/restore.go`、`restore_stream.go`、`restore_test.go`、`restore_stream_test.go`；补全 `engine.go` 的 Restorer 构造。

**Interfaces:** `TextMode` 为 `PlainText`/`JSONArguments`；`ChannelKey{Choice,ToolIndex int; Field string}`，Field 仅 content/reasoning/arguments；`TextResult{Text string; Restored map[string]uint64}`。`Restorer.RestoreText(text string,mode TextMode) (TextResult,error)`、`Push(key ChannelKey,fragment string,emit func(TextResult) error) error`、`Finish(key ChannelKey,emit func(TextResult) error) error`、`Pending() []ChannelKey`。流式结果同步逐块交给 emit，错误即停止；不把一个占位符的全部展开拼成超预算临时字符串。计数增量放在该替换的最后一块，**不自行认定已写出**；由 Task 6 在成功 write/flush 后累计。普通 RestoreText 仍受 32 MiB 输出界限，测试收集各 emit 块再比逻辑文本。

Choice 维度保留为组件隔离 key，不是 HTTP 多 choice 支持；128 通道是资源预算，不是 choice 数量承诺。生产 adapter 只在既有 shape 校验后传 choice0 的多工具/多字段片段。arguments 仍是字符串：只要求原本有效的内层 JSON 还原后有效，不以单片段或整个不透明 arguments 的 json.Valid=false 拒绝既有输入；外层 JSON 校验不变。

- [ ] **Step 1 — 写测试：** `TestPrivacyRestoreEscapedArguments` 对原本有效的内层 JSON，验证含 `"`、`\\`、换行、中文的原值还原后 `json.Valid(arguments)==true`；同表加入既有不透明字符串/未完成片段不被误拒、无匹配替代值时文本不变。`TestPrivacyRestoreEveryBoundary` 枚举占位符/shape 所有切分位置和逐字节输入，拼接输出等于原文；`TestPrivacyRestoreInterleavedChannels` 在组件层覆盖不同 choice/tool/field：A 半 token+B 后半不能还原且计数为零，A/B 各自交错完整 token 分别还原，跨 choice 的同 tool index 独立，Finish(A) 不清除 B 的 pending tail，按 key 收集的计数不串接；`TestPrivacyRestoreUnknownAndLimits` 保留未知值不恢复、128 通道/256 KiB 尾部边界及未完成普通尾部释放。
- [ ] **Step 2 — RED：** `go test ./internal/privacy -run 'TestPrivacyRestore' -count=1`；预期未还原或转义/通道断言失败。
- [ ] **Step 3 — 实现：** 从参考恢复算法改编，对当前 MappingLease 的值做有界精确匹配；支持规格列出的括号/大小写/空白变体；JSONArguments 的内部引号/转义状态跨 Push 保存，外层 JSON 由调用方编码。构造按替代值前缀查找的有限索引，不能每一字节遍历所有原值；取消/Close 后释放候选缓冲。
- [ ] **Step 4 — GREEN：** 重跑 Step 2，`go test -race ./internal/privacy -count=1`；每个 TextResult 的计数只对应该次输出，不包含仍缓冲的值。
- [ ] **Step 5 — Commit：** `git add internal/privacy`；`git commit -m 'feat: restore privacy values across text and tool fragments'`。

## Task 6: Relay 内部还原、分帧与真实计数（P06–P09）

**Files:** 创建 `internal/gateway/privacy_restore.go`、`privacy_restore_test.go`、`privacy_restore_stream_test.go`；修改 `internal/gateway/relay.go`；在现有 `chat_shape_test.go` 固定 main 的 null/缺失字段与单 choice 矩阵。保持 `chat_shape.go` 的单 index=0 验证，不新增 choice 选择器、不丢弃其他 choice，也不因隐私开关放宽请求或响应契约。

**Interfaces:** 给 `RelayOptions` 增加可空 `PrivacyRestorer *privacy.Restorer`；给 `RelayResult` 增加仅内存的 `PrivacyRestored map[string]uint64`，不得传给 store/全局 snapshot。网关内部 `restoreChatBody(data json.RawMessage,r *privacy.Restorer) (json.RawMessage,map[string]uint64,error)`、`newPrivacyStream(r *privacy.Restorer) *privacyStream`；`privacyStream.push(ev Event,emit func(privacyFrame) error) error`，frame 含 `Raw []byte; Semantic bool; Restored map[string]uint64`，同步 emit 到 Relay 的有界 write/flush，不返回全部展开帧数组。Task 5/6 的 emit 均无后台 goroutine，错误立即停止生产。

main 已接受 `tool_calls:null`、content:null、缺失的可选 tool delta 字段，但拒绝 role:null、tool id/type/function/name/arguments 的显式 null；adapter 不能把 null 当字符串、生成更新或清除 pending tail，也不能靠跳过 shape 校验“兼容”。现有接受/拒绝在 nil/non-nil restorer 下保持一致；stream-fix 的额外 null 放宽只在后来明确集成时处理。metrics 分支的 tool name/arguments 算 semantic 本轮不采用；仍只有上游非空 content/配置 reasoning 才有语义资格，延迟尾部携带原通道资格而不是当前 usage/terminal 帧的资格。

- [ ] **Step 1 — 写测试：** `TestPrivacyRelayOffIdentity` 检查 nil restorer 字节完全不变；`TestPrivacyTerminalAfterPartialAndNoDoubleUsage` 检查尾部在 finish/DONE 前恢复且原始 usage 只计一次；`TestPrivacyRelayWireAccounting` 检查 `result.BytesForwarded == int64(rec.Body.Len())`、tool-only 不算 semantic；`TestPrivacyRelayExpansionAndFailure` 覆盖普通输出 32 MiB、长原值分帧在 JSON 转义/framing 后各≤1 MiB、UTF-8 边界、两帧缓冲上限、write/flush 失败不累计未写出的还原计数和不合成 DONE。
  在这些测试中加入 keepalive 穿过 pending tail、scanner 下一帧重用缓冲不污染旧尾部、展开第 2 帧 partial-write/flush-failure；字节数断言对照 writer 实际接受的 n（包括报错前已接受字节），还原次数/semantic 只确认完整写入且 flush 成功的帧。增加 `TestPrivacyRelayMainNullCompatibility` 表驱动上述 main 矩阵，非流式必填值仍严格。
  `TestPrivacyRelayChoiceZeroInterleaving` 必须调用真实 Relay，验证 choice0 下多个 tool index 的 arguments 与 content/reasoning 交错、逐字节上游输入、keepalive/usage/finish/DONE 次序、归属和计数；原本有效的内层 JSON 仍有效，不透明 arguments/未完成片段不被额外 JSON 准入误拒。`TestPrivacyRelayRejectsUnsupportedChoices` 在 nil/non-nil restorer 下均拒绝单非零 index 和多 choice 的普通/流式响应：提交前安全 502；合法流片段提交后遇非法 choice 时返回固定失败、保留已提交状态、不转发非法帧也不伪造 DONE。HTTP edge 的差异只由 Task 12 已限定的 privacy-specific abort 测试验证；组件多 choice PASS 不代表 HTTP 多 choice 成功。
- [ ] **Step 2 — RED：** `go test ./internal/gateway -run 'TestPrivacy' -count=1`；预期 Relay 未接入、分帧和计数断言失败。
- [ ] **Step 3 — 实现：** 在现有形状校验、reasoning 改名后、commit/write 前调用 adapter。工具 `id/type/name` 和顶层 envelope 不受替换；长文本新片段只携带必要 envelope 和对应 delta，usage/finish 元数据保持一次、原顺序。keepalive 不被候选尾部阻塞。隐私写入路径按每次 Write 返回的 n 计真实字节（含失败前部分写入），不能在 flush 失败时丢掉已接受字节或再按帧长度双加；完整 write/flush 成功才计该帧还原次数及实际语义时间。nil restorer 路径保留基线行为。取消/坏帧失败不向客户端写原始错误内容。
  `Event.Raw`/Data 仅在下一次 scanner.next 前有效；跨帧留存必须克隆并计入两帧预算，展开输出按预算分批写，不一次构造全部帧切片。还原故障提交前调用本地安全 502；提交后只返回固定错误/已提交状态，不写第二个 JSON、不发送成功 DONE。Task 12 消费此状态做隐私流的 HTTP 失败终结。
- [ ] **Step 4 — GREEN：** `go test ./internal/gateway ./internal/app -count=1`，再 `go test -race ./internal/gateway -count=1`；保留已有 nullable tool delta、截断、错误 envelope 和 semantic 回归断言。
- [ ] **Step 5 — Commit：** `git add internal/gateway`；`git commit -m 'feat: restore privacy values inside bounded chat relay'`。

## Task 7: 固定模型/helper 的安全下载与安装（P12、P15）

**Files:** 创建 `internal/privacy/pii/artifacts.go`、`fetch.go`、`install.go`、`artifacts_test.go`、`fetch_test.go`、`install_test.go`；修改 `internal/privacy/types.go` 定义本任务新增共享 DTO；创建 `native/privacy-filter/CMakeLists.txt`、`build.sh`、`pf-serve.cpp`、`patches/weights-once.patch`、`patches/ner-cstdint.patch`、`patches/ggml-mingw-throttling.patch`、`mingw.cmake`；更新第三方说明。

**Interfaces:** `Artifact{ID,URL,SHA256,Target string; Size int64}`、`Manifest{Model Artifact; Helpers map[string]Artifact}`、`PinnedManifest() Manifest`；`NewInstaller(ctx context.Context,root string,m Manifest,deps InstallDeps) (*Installer,error)`、`Start() (privacy.DownloadReceipt,error)`、`Cancel()`、`Verify(ctx context.Context) (*VerifiedArtifacts,error)`、`Remove(ctx context.Context) error`、`Status() privacy.ModelStatus`。`VerifiedArtifacts` 为本包 installer 唯一签发的 opaque 单次启动凭证，字段全部私有，无路径/digest 参数构造器；绑定 owner、操作 generation、受验证目录/模型/各 helper 文件身份及预期完整摘要，并引用共享的单次消费状态，避免复制 struct 绕过消费检查。零值、重用、其他 installer 或删除后过期凭证拒绝。父包定义 `DownloadReceipt{OperationID,State string}` 和 `ModelStatus{Supported,Installed,Downloading,Loading,Running,GPU bool; Done,Total,Size int64; Waiting,LoadMS int; OperationID,ModelID,Device,ErrorCode string}`，wire 全为 snake_case；Device 仅 unknown/cpu/metal/vulkan，错误仅固定 code。HTTP client/时钟可注入，生产 URL 与 SHA 不接受控制请求覆盖。构造时的 ctx 必须来自 Backend 的 Core context，Start 不使用短命 HTTP context。

Task 7 将固定 manifest 投影为 Task 1 的 ModelIdentity（DetectorVersion 固定 `privacy-detection/v1`）。安装保留已校验的私有 helper ZIP；首次运行重新对照固定 ZIP SHA 校验，并从其白名单成员的实际字节派生 executable 摘要，不能信任可改写的 sidecar 自报 digest。模型对照固定模型 SHA。Task 8 StartHelper 消费凭证，在同一 installer 操作锁内重新核对 generation、目录/路径/权限和内容摘要，直到启动调用返回才释放；Remove/发布不能插入验证→启动窗口。发现文件或父目录换身份，即使长度相同也拒绝。此锁约束本 Core 操作，不宣称能抵御拥有同 UID 任意写权限者在 OS 按路径 exec 最后瞬间的攻击。

- [ ] **Step 1 — 写测试：** `TestPIIPinnedArtifacts` 与规格逐字比较模型大小、SHA 和 pf-v2 平台表；`TestPIIResumeAndHashFailure` 用本地 HTTP server 覆盖 206/200/416、Content-Range 不符、取消和错 SHA；`TestPIIArchivePathIdentity` 覆盖 ZIP symlink、zip-slip、压缩炸弹、父目录替换、中文路径及校验后替换的 executable。`TestPIIDownloadNoCredentialLeak` 检查服务端未收到任一合成秘密 Header。
  原测试表覆盖固定 reference 的全部五个平台 checksum、伪造/过期/重用启动凭证、同大小替换、伪造 digest sidecar、磁盘满不发布 installed；平台无固定制品仍 unsupported，不以测试注入开放生产 URL。
- [ ] **Step 2 — RED：** `go test ./internal/privacy/pii -run 'TestPII(Pinned|Resume|Archive|Download)' -count=1`；预期制品/下载断言失败，整个测试不得访问真实下载站。
- [ ] **Step 3 — 实现：** 移植固定 reference 的 manifest 与源码构建材料，不运行构建或真实下载。helper ZIP 压缩下载最多 64 MiB、最多 16 项、总展开 128 MiB；仅允许平台对应的 pf-serve/pf-serve-vulkan（Windows 为 .exe）及 `LICENSE-privacy-filter.cpp`、`LICENSE-ggml`，许可为 0600 而非可执行。模型 `.part` 不得超过固定模型大小，完整校验后原子发布。下载无响应头/无进展各 60 秒超时、显式取消保留安全 part。安装状态只在所有制品校验通过后为 true；启动前复核文件身份，制品更新与启动共用操作锁，变化则拒绝，不以相同大小文件代替校验。
- [ ] **Step 4 — GREEN：** `go test -race ./internal/privacy/pii -count=1`；核对每个平台清单及 MIT/模型/ggml/原生依赖许可来源，build.sh 不引用可变 latest 或未固定代码。
- [ ] **Step 5 — Commit：** `git add internal/privacy/pii internal/privacy/types.go native/privacy-filter THIRD_PARTY_NOTICES.md`；`git commit -m 'feat: add pinned privacy model artifact installation'`。

## Task 8: 有界 helper 协议、单次 GPU/CPU 启动和进程回收（P13、P15）

**Files:** 创建 `internal/privacy/pii/protocol.go`、`process.go`、`protocol_test.go`、`process_test.go`、`process_env_unix.go`、`process_env_windows.go`、`testdata/fake_helper.go`。

**Interfaces:** `StartHelper(ctx context.Context,artifacts *VerifiedArtifacts,cpu bool,deps ProcessDeps) (*Helper,error)`、`Helper.Classify(ctx context.Context,texts []string) ([][]privacy.Found,error)`、`Helper.Close(ctx context.Context) error`。不再接收任意 exe/model 字符串；路径、选择的 CPU/GPU 可执行文件及完整摘要来自 Task 7 凭证，StartHelper 本身必须执行凭证消费/再验证，不能让 factory 自报已验证。ProcessDeps 只提供启动/时钟接缝；fake helper 是测试进程，不进入发布包。StartHelper 每次只启动指定模式一次，不重试、不获取后续凭证，也不依赖 Task 9 的 Backend。Task 9 才拥有 GPU→CPU 决策、重新取凭证和一次 CPU 重试。

GPU 40 秒加载界限由 Task 8 StartHelper 唯一执行：制品再验证完成后，从即将调用进程启动到校验 hello/ready 成功为止，取 40 秒与传入 context 剩余期限的较小值；再验证仍服从传入 context。超时/启动失败必须取消并 join 本次进程后才返回安全错误；成功后撤销仅用于加载的 timer，不能在第 40 秒杀掉已就绪 helper。cpu=true 不另加 GPU timer，只服从传入期限。Task 9 不重开另一个 GPU 40 秒窗口；整个隐私操作的验证/加载/回收/重试均受原有 120 秒总期限约束。

- [ ] **Step 1 — 写测试：** `TestPIIProtocolBoundsAndUTF8` 构造 u32 溢出、负/越界 span、NaN score、未知标签和截断；保留测试名 `TestPIIHelperGPUFallbackAndJoin`，但本任务只断言实际 StartHelper 的单次 GPU 启动/40 秒加载限时（假时钟）、独立 cpu=true 启动成功或失败、失败回收和 Close 后 Wait 完成，不宣称该名称证明生产 fallback；`TestPIIHelperEnvironmentAndIdentity` 证明 env 无合成提供商秘密、argv 只有模型路径、校验后 executable 替换被拒；stderr 含哨兵也不能进入错误/日志。禁止在测试中手动串联 GPU/CPU 启动后将其当作 Backend fallback 通过。
- [ ] **Step 2 — RED：** `go test ./internal/privacy/pii -run 'TestPII(Protocol|Helper)' -count=1`；预期协议边界/生命周期断言失败，不启动真实模型。
- [ ] **Step 3 — 实现：** 严格实现参考 pf-serve 的小端长度协议和有界 hello 行（64 KiB）。单个 IPC 响应最大 32 MiB，总 span 最多 200,000；读取前检查长度/乘法溢出和 UTF-8 字节边界。按[官方模型卡](https://huggingface.co/openai/privacy-filter#output-shape)只接受 account_number/private_address/private_email/private_person/private_phone/private_url/private_date/secret 八种 span 标签；已知但不启用的 private_url/private_date 在检测映射时忽略，真正未知标签拒绝。环境显式 allowlist 必要 OS 运行变量，并固定 `GGML_METAL_NO_RESIDENCY=1`，CPU 模式加 `PF_DEVICE=cpu`，不复制整个 os.Environ。stderr 内存尾部最多 16 KiB、仅固定安全状态外传；所有 pipe/Wait/goroutine 路径可取消且 join。
- [ ] **Step 4 — GREEN：** `go test -race ./internal/privacy/pii -count=1`；验证成功、超时、stdout EOF、GPU 崩溃、父上下文取消和重复 Close 的进程/FD 都已回收。
- [ ] **Step 5 — Commit：** `git add internal/privacy/pii`；`git commit -m 'feat: supervise bounded local privacy inference helper'`。

## Task 9: 模型排队、缓存与检测适配（P13、P14、P22）

**Files:** 创建 `internal/privacy/pii/scheduler.go`、`cache.go`、`backend.go`、`scheduler_test.go`、`cache_test.go`、`backend_test.go`；修改 `internal/privacy/types.go` 定义 ModelManager 接口。

**Interfaces:** `NewBackend(ctx context.Context,stateDir string,deps BackendDeps) (*Backend,error)`；Backend 实现 Task 4 的 ModelFinder，并提供 `ArtifactIdentity() privacy.ModelIdentity`、`Status() privacy.ModelStatus`、`Verify(context.Context) error`、`StartDownload() (privacy.DownloadReceipt,error)`、`CancelDownload()`、`Remove(context.Context) error`、`ResetCache(context.Context) error`、`Close(context.Context) error`。该完整集合命名为父包的 `ModelManager` 接口，定义于 `types.go`；ArtifactIdentity 是固定 manifest 的只读投影，不触发磁盘 I/O。Verify 委托 Installer.Verify 并丢弃启用检查用凭证；真正启动/GPU→CPU factory 使用新的 VerifiedArtifacts 及 Task 8 精确签名。BackendDeps 注入 installer、helper factory、时钟及 `CacheKey func() ([]byte,error)`，仅检测/缓存操作调用派生键，安装和状态读取不依赖配置密钥可用。

**待批 C 前消费契约：** ResetCache 无需可用/候选 key；先提升缓存 generation，阻止旧 worker/写回重新发布，等待已开始的缓存写入收束并清除旧内存/磁盘缓存后才成功返回，服从 ctx。失败不撤回 fence，Service 保持 unavailable；C 后只让新 generation 经 CacheKey 读取已发布 cache 派生键，无额外 fallible rebind。`TestPIIModelCacheAndChunkOffsets` 补 ResetCache 在 Key 回调并发/旧写回晚到/取消时的 fencing，不能要求持 Repository 锁等待 worker。

Backend 是生产 fallback 唯一所有者：GPU 加载/运行失败后先确认旧进程 join，固定当前 Core 为 CPU，再向同一 Installer.Verify 取得新凭证，以 cpu=true 调用 Task 8 StartHelper，最多一次 CPU 重试；CPU 再失败则返回安全错误并进入既有退避，不循环重试。凭证再验证失败、调用方取消或总期限耗尽不得触发新启动。GPU 加载超时由 Task 8 返回，Backend 只协调降级并传递原操作剩余期限，不能以重试重置 120 秒预算。

Find 的 Priority 与 expected 是显式参数，跨长文本分块保持不变；身份不匹配在入队/读取缓存前失败。各优先级内 FIFO，每次可选下一批时先取真实请求，预览最多一个等待槽，不抢占已运行批次，也不承诺持续满载下预览不会超时。一次请求内多窗口仍受同一个 120 秒 deadline；worker 领取/排队取消时计算该 job 的 Wait，返回错误也保留测量。缓存直接命中为零等待；崩溃退避期间需要推理的调用直接 unavailable，不排队等待自动重试。不得为统计而另开无界 goroutine。

- [ ] **Step 1 — 写测试：** `TestPIISchedulerPriorityAndCancel` 检查 8/1 等待上限、取消及时返回且不泄漏槽；`TestPIIModelCacheAndChunkOffsets` 检查同历史推理次数不再增加、模型/格式/密钥变化未命中、20,000 项/32 MiB、损坏缓存重推、中文/长文本窗口边界；`TestPIIIdleBackoffAndBudget` 验证 120 秒隐私预算、10 分钟卸载、30 秒倍增至 10 分钟、GPU 失败后当前 Core 固定 CPU。
  `TestPIIIdleBackoffAndBudget` 必须经真实 Backend.Find 进入生产编排，用假 helper 子进程注入 GPU 加载超时/运行失败与 CPU 成功/失败，断言旧 GPU 已 join 才启动 CPU、CPU 仅尝试一次、Installer 重新签发且启动实际消费新凭证、没有复用旧凭证或重置总 deadline。以进程启动/协议及凭证消费事实为证，不由测试手动完成 fallback；取消/删除使凭证失效时零后续启动。
  加 barrier 断言活动 batch 结束后 request 先于已等待 preview、队列取消精确 Wait、错身份零推理；缓存测试关闭/重建 Backend 后从同一临时私有缓存命中，并确认真正的协议推理次数未增加。
- [ ] **Step 2 — RED：** `go test ./internal/privacy/pii -run 'TestPII(Scheduler|ModelCache|Idle)' -count=1`；预期队列、调用次数与假时钟断言失败。
- [ ] **Step 3 — 实现：** 显式有限队列，由一个 worker 持有唯一 helper；请求优先，预览不能积累。按参考 12 KiB 批次合并短文本、保留长文本窗口/位置映射。缓存键为域 `modelrouter/privacy-cache/v1` 的 HMAC + 制品/格式 ID，值只含位置/标签；原子保存 0600。取消的在途 batch 仍占资源至有界结束，排队任务立即移除。Close 停止下载、排队、timer、缓存写入并 join。
- [ ] **Step 4 — GREEN：** `go test -race ./internal/privacy/pii ./internal/privacy -count=1`；用假 helper 的实际协议计数证明缓存有效，不以 mock 调用参数代替用户结果验证。
- [ ] **Step 5 — Commit：** `git add internal/privacy`；`git commit -m 'feat: add bounded privacy model scheduling and result cache'`。

## Task 10: 策略、模型操作与预览的实例级协调（P10、P11、P17）

**Files:** 创建 `internal/privacy/service.go`、`service_test.go`、`preview_test.go`、`provider_exception_test.go`；修改 `repository.go`、`types.go` 的实际协调接缝。

**Interfaces:** `NewService(ctx context.Context,repo *Repository,deps ServiceDeps) (*Service,error)`（deps 含 ModelManager）；`Inspect() PrivacyDocument`、`Freeze() Policy`、`Update(context.Context,UpdateRequest) (PrivacyDocument,error)`、`Prepare(context.Context,Policy,RequestMeta,json.RawMessage) (*Prepared,error)`、`Preview(context.Context,PreviewRequest) (PreviewResult,error)`、`StartDownload() (DownloadReceipt,error)`、`CancelDownload()`、`RemoveModel(context.Context) error`、`Close(context.Context) error`。RequestMeta 含 request/session/link/provider/public-model/base-URL/known-agent/StartedAt；PrivacyDocument 合并 Snapshot、类别信息、ModelStatus 和 `PrivacyVersion=1`。PreviewRequest 为规格中的 base_revision/text/可选 settings，Result 含 text/hits/simulation/truncated。

精确 RequestMeta 字段为 `RequestID,SessionHMAC,LinkID,ProviderID,PublicModel,BaseURL,Agent string; StartedAt time.Time`。Task 12 从已冻结 selection/PrepareRequest 产生，Agent 本基线固定为 `unknown`（没有现成可信 classifier，不新增 UA 猜测/任意 Header 持久化）；BaseURL 仅供例外判断、不进入 Journal。PrivacyDocument 的 Settings/Categories/Model 分别为 Settings/`[]CategoryDescriptor`/ModelStatus 的副本。Service.Freeze 在短时 Service.mu 下先检查修复 gate，再调用 Repository.Freeze 并在 model_enabled 时绑定 ModelManager.ArtifactIdentity，之后安装/删除/状态变化不能改写该值；不等待 Service.opMu 或模型工作。Prepare 显式传 RequestPriority，Preview 同一引擎显式传 PreviewPriority；预览的草稿 Policy 也绑定该固定身份，但临时映射和结果绝不送入真实 Journal。

**待批投影：** 在共享 `types.go` 明确定义平铺 `PrivacyDocument{PrivacyVersion int; Revision string; Available bool; ErrorCode string; WarningCode string; Settings Settings; Categories []CategoryDescriptor; Model ModelStatus}`；WarningCode 精确使用 Task 1 的 `json:"warning_code"` 与安全枚举。Service.Inspect/Update 不丢 warning、不把它映成 ErrorCode/non-nil save error；available+warning 仍可 Freeze/Prepare。warning 不进入 Policy、PreviewResult 或 Journal。RemoveModel 即便关闭模型的保存带 warning 也已提交，继续报告实际删除结果，后续 Inspect 保留清理 warning，不回滚关闭策略。

- [ ] **Step 1 — 写测试：** `TestPrivacyFrozenPolicyAndRemoveRace` 检查已开始请求不混用策略、删除先发布 model=false、旧下载完成不自动启用；`TestPrivacyPreviewNoRequestState` 检查 preview 前后真实映射/Journal 无变化、关闭时 simulation=true；`TestPrivacyActualProviderException` 检查私有 literal/localhost/.local、普通域名不因假 DNS 内网解析豁免、地址转公网恢复脱敏。
  原竞争表补入删除时正在推理、密钥修复中 ResetCache/重绑失败保持 unavailable；preview/request 通过真实 Engine 的假 finder 断言优先级，不只测 scheduler 参数。
  **已批准契约：** 在 `TestPrivacyFrozenPolicyAndRemoveRace` 加入 Repository C 前失败/两种 C 后清理故障经 Service.Inspect/Update 的投影：旧 revision+失败与新 revision+warning+nil error 不混淆，已冻结请求仍用旧策略；显式修复经 Task 1 私有接缝准备真实 TokenStore（含 unavailable 启动后保留 key 的 settings-only 首次绑定），健康 settings-only 不重建。ResetCache/Key 回调并发不死锁、旧 worker 不能重建缓存、C 前取消销毁候选，C 后只发布一次。另覆盖 model_enabled=false 已提交+cleanup warning 后制品删除失败：RemoveModel 返回删除错误，而 Inspect 仍为新 revision/关闭策略/warning 和真实剩余制品。
- [ ] **Step 2 — RED：** `go test ./internal/privacy -run 'TestPrivacy(Frozen|Preview|ActualProvider)' -count=1`；预期状态隔离、例外和副作用断言失败。
- [ ] **Step 3 — 实现：** Service 串行协调 model enable/remove：启用前锁外 Verify，随后复核策略/操作 revision；先发布关闭模型策略再移除资源，保留已生成还原 lease。密钥不可用时控制服务仍可工作。**待批 C 同步：** Service.Update 及已持 Service.opMu 的 RemoveModel 内部策略提交调用 Task 1 的 updateWithKeyPreparation 并传 prepareKeyChange，不递归调用会重取 opMu 的 Service.Update。prepareKeyChange 在 keyChanged 或尚无 TokenStore 时，于短时 Service.mu 下关闭修复准入，释放该锁后 ResetCache/fence（Task 9 契约），再以借用 tokens 派生键准备私有 TokenStore，失败自行销毁候选；其余情况返回无副作用 callbacks。准备成功后的 publish/abort 只在短时 Service.mu 下切换或丢弃指针；publish 开放准入，abort 保持 unavailable，均不调用 Backend/Repository 或做 I/O。C 后保存只处理清理 warning，不能返回新 revision+非 nil 保存 error 或伪报旧 revision；RemoveModel 后续制品删除错误属于独立操作结果，不撤销该保存。Prepare 包括 120 秒子上下文、本机例外和完整 fail-closed；Preview 使用临时独立 TokenStore、不 PublishKnown、不自动下载。默认关闭和例外可返回无 Restorer 的 Prepared，但不可用设置永不当作关闭。
- [ ] **Step 4 — GREEN：** `go test -race ./internal/privacy/... -count=1`；并发模型删除/启用/预览在限定时间返回，正常配置编辑不接受 repair_key。
- [ ] **Step 5 — Commit：** `git add internal/privacy`；`git commit -m 'feat: coordinate privacy policies previews and model operations'`。

## Task 11: 持久摘要、有界内存详情与查询（P15–P17）

**Files:** 创建 `internal/privacy/journal/types.go`、`store.go`、`memory.go`、`query.go`、`journal.go` 及 `store_test.go`、`memory_test.go`、`query_test.go`、`journal_test.go`。

**Interfaces:** `Open(ctx context.Context,dir string,opts Options) (*Journal,error)`、`Begin(meta privacy.RequestMeta,p privacy.Policy) *Ticket`；磁盘操作性故障返回非 nil 内存 Journal、nil error 和 unavailable coverage；只有无法装配/取消时返回 nil、error，由 Task 12 中止启动。Ticket 的 `Prepared(*privacy.Prepared)`、`Dispatched()`、`Finish(Outcome)`。`Outcome{FinishedAt time.Time; ErrorCode string; DispatchAttempted bool; UpstreamStatus,DownstreamStatus *int; Restored map[string]uint64}` 无正文。查询为 `Summary(context.Context,int) (Summary,error)`、`List(context.Context,Query) (Page,error)`、`Get(context.Context,string) (Record,error)`、`Payload(context.Context,string) (Payload,error)`、`Reveal(context.Context,recordID,hitID string) (string,error)`、`Clear(context.Context) error`、`Close(context.Context) error`；Query 严格包含 cursor/limit/days/provider/model/link/kind/by/action，Page 含 Records/NextCursor/Truncated/Coverage。Record/统计字段按规格 §8 定义，敏感 Payload 不可默认打印。

Begin 从 Policy 复制 revision/选定 model identity，从 RequestMeta 只复制允许的摘要字段（SessionHMAC 缩短，不存 BaseURL）。Record.model_artifact 为 `*privacy.ModelIdentity`（未选模型为 null；模型失败仍保留冻结的预期身份，不声称成功运行）。Ticket.Prepared 在 Prepared.Close 前同步克隆有界 Capture/正文/命中/Stats，不保留 Prepared/lease 指针；`masking_us,model_wait_us` 为 `*int64`，未调用 Prepare 为 null，已测零为 0。Finish 接收 app 的两个独立可空状态：未有 HTTP 响应的上游为 null，未提交下游为 null，不能写内部 499 或以预计 status 冒充线上的 status；已提交 200 后失败仍记 200+安全错误码而非伪造 502。Dispatched 只在实际 RoundTrip 调用紧前置位，block/取消不发布“外发正文”。

- [ ] **Step 1 — 写测试：** `TestJournalDiskHasNoOriginal` 扫描所有持久文件无合成哨兵；`TestJournalBoundedMemoryAndScopedReveal` 检查 400/100/4 MiB/64 MiB 和跨记录 hit 拒绝；`TestJournalUTCClockStepCoverage` 覆盖 UTC 跨日/回拨、30 日/100 MiB、满队列/磁盘满后不伪装 complete；`TestJournalClearGeneration` 检查 `if lateRecordFound { t.Fatal("cleared record resurrected") }` 且活跃还原仍成功。
  加 `TestJournalObservationContract`：冻结身份不被后来 Status 覆盖；关闭 Prepared 后详情只依赖计费副本；未派发/网络连接失败/上游 429/提交后 200 失败/排队取消的双状态、null/0 时间和最终计数可区分。权限故障用真实临时私有目录，ENOSPC 用确定性文件接缝，不填满用户磁盘。
- [ ] **Step 2 — RED：** `go test ./internal/privacy/journal -run 'TestJournal' -count=1`；预期持久边界、容量和 generation 断言失败。
- [ ] **Step 3 — 实现：** Begin/Prepared 仅更新有界内存；Dispatched 标记正文为“已尝试发送”，不声称厂商已收到；Finish 幂等且只排队一条最终 JSONL。详细值最多 256 项但总数独立准确；查询 50/200/256 KiB，记录 ID 用本地 request ID，hit ID 用该记录内索引，游标为严格有界编码。用私有 clean-run 标记证明关闭/缺口，异常退出和丢失记录明确 partial；单写 worker/执行中计数/队列 256，业务入口不等磁盘。Capture 克隆计入独立详情预算，清空加 generation 丢弃晚到回调。
- [ ] **Step 4 — GREEN：** `go test -race ./internal/privacy/journal ./internal/privacy -count=1`；对 queue 满、权限故障、清空失败、重复 Finish/Close 和真实文件遍历做断言。
- [ ] **Step 5 — Commit：** `git add internal/privacy/journal`；`git commit -m 'feat: add bounded privacy masking records and queries'`。

## Task 12: Core 实例装配、最终派发与排空（P01、P05、P09–P11、P17）

**Files:** 创建 `internal/app/privacy_runtime.go`、`dispatch_privacy.go`、`privacy_runtime_test.go`、`dispatch_privacy_test.go`、`privacy_lifecycle_test.go`；修改 `internal/app/run.go`、`serve.go`、`dispatch.go`。

**Interfaces:** `newPrivacyRuntime(ctx context.Context,stateDir string) (*privacyRuntime,error)` 按 Repository→Backend→Service→Journal 顺序装配，Backend.CacheKey 仅调用 `repo.DeriveKey("cache")`；Service 首次可用装配使用 `repo.DeriveKey("tokens")`，显式修复的候选 TokenStore 则仅用 Tasks 1/10 的 package-private prepareKeyChange，不能从 unavailable 仓库公开 DeriveKey 取候选值。`Dispatcher.attachPrivacy(s *privacy.Service,j *journal.Journal) error` 仅启动时调用；`privacyRuntime.Close(context.Context) error` 排空并 join。保持现有 NewRoutingDispatcher 的签名，serve 在生产及测试 factory 返回后统一 attach，任何隐私操作性读取故障 attach unavailable 服务而非跳过它。

**待批 anchor 所有权：** 本任务在 `privacy_runtime.go` 定义 Task 1 所述 `provisionPrivacyAncestor(stateDir string) (*os.Root,error)`，init/serve 在 OpenRepository 前调用并传 opts.DurableAncestor；默认路径以受支持 OS 用户数据容器的既定持久 provisioning 为显式环境前提，确认应用自有链接后返回 anchor。自选 stateDir 必须同样处于可建立该前提的受控祖先内；仅环境变量/目录存在不能签发 anchor，失败保留 unavailable 控制修复面，不忽略隐私服务。不得向 C:\Users、卷根等 anchor 以上目录要求写/flush，不调整其权限。此为 app 的窄 provisioning 接线，不扩建 platform 框架；Task 1 拥有 anchor 以下的验证/屏障，不能让调用方“初始化成功”代替它们。

本任务只在首次 listen 前完成 privacyRuntime 和数据面 attach；隐私 HTTP API 的定义、绑定及控制面断言由 Task 13 生产/验证。Task 12 的代码及 GREEN 不引用或占位 `PrivacyAPI`、`WithPrivacy`、`newPrivacyControl`，不提前创建 Task 13 的 API。

Task 12 是 RequestMeta/Outcome 的唯一数据链路 producer：selection 提供真实 request/session/link/provider/public model，PrepareRequest 提供最终 URL，Agent 固定 unknown；请求入口冻结策略，路由成功后 Begin ticket，Prepare 的成功/失败结果均立即 Ticket.Prepared。完成顺序为现有 router.End/完成遥测一次、Ticket.Finish 一次、Prepared.Close 一次，最后才向 HTTP edge 传播 abort；任何已有 selection 的早退也要走此顺序。Outcome.UpstreamStatus 只取实际响应（包括 RoundTrip 返回 resp+error 时），DownstreamStatus 只取 Relay 已提交的状态或 dispatcher 实际写入的本地错误，取消未写时为 nil。Relay.StartedAt 继续在 RoundTrip 前，不能移至隐私开始来污染网络 TTFT。

- [ ] **Step 1 — 写测试：** 复用 `hotHarness`/`recordingTransport`，`TestPrivacyDispatchFinalBodyAndZeroSendFailure` 检查所有覆盖项已替换、认证 Header 保持、block/model 超时/取消时 `if rt.callCount()!=0 { t.Fatal("unsafe dispatch") }`；`TestPrivacyServeAlwaysAttachesOrFailsClosed` 通过真实 serve 的数据地址及装配接缝验证 listen 前 attach、配置 unavailable 时零上游派发，不调用尚未实现的隐私控制端点；`TestPrivacySelectionAndTelemetryCompletion` 检查失败请求无遗留 inflight、provider/public-model/TTL 续接和原有完成计数正确；`TestPrivacyShutdownJoinsAndGUIIndependent` 检查 worker/helper/lease 随 Core 而非 GUI 回收。
  增补 `TestPrivacyDispatchObservationAndCleanup` 表覆盖每个 selection 后早退、unavailable 仓库、unknown agent、双 HTTP status/耗时来源与 Finish/Close 次数；`TestPrivacyCommittedStreamAbort` 用本地 httptest HTTP server（不只 ResponseRecorder）验证隐私流失败是异常截断且无 DONE、提交前安全 JSON、成功流正常终结，completion enqueue 失败也不能掩盖 abort。`TestPrivacyInitDefaultsAndLegacyGuard` 验证成功的新/v4 init 创建默认文件，重复 init 不覆写，schema3 仍明确报迁移且不创建隐私文件。
  **已批准契约：** `TestPrivacyInitDefaultsAndLegacyGuard`/`TestPrivacyServeAlwaysAttachesOrFailsClosed` 加首次创建 C 前故障与 C 后清理 warning：前者 attach unavailable 且零派发，后者保留 Service.Inspect 新 revision/warning 并按已提交策略准入；覆盖 anchor provisioning/缺失/不支持及既有未确认链接，断言零系统祖先写/flush。重启 marker 分支重新 fail-closed，不因曾成功初始化而跳过检查。不提前引用 Task 13 API、不把 warning 加到全局 snapshot/日志原始诊断。
  `TestPrivacyDispatchSingleChoiceBoundary` 以隐私开/关的真实 Dispatcher+recordingTransport 验证客户端 n>1 与最终 provider/model/link 覆盖项合成 n>1 均被拒且 `rt.callCount()==0`；合法 n=1/省略请求仍仅一次 RoundTrip。`TestPrivacyCommittedStreamAbort` 加入上游先发送合法 choice0 帧再发送非法 choice 的双模式对照：non-nil restorer 按本任务已有范围 cleanup 后 abort，nil-restorer 保留基线失败终结而不被改成新的协议行为，两者均无伪造 DONE、无第二次 RoundTrip。测试不得把不支持的 choice 丢掉后声称成功。
- [ ] **Step 2 — RED：** `go test ./internal/app -run 'TestPrivacy' -count=1`；预期假上游仍收到原值或准入/生命周期断言失败。
- [ ] **Step 3 — 实现：** dispatcher 入口冻结 Policy，在 Begin 返回、PrepareRequest 之后对 Body 调 Service.Prepare，按上述顺序统一清理；RoundTrip 前调用 Dispatched。RelayOptions 带 Restorer，计数只进入 Ticket.Outcome、不进入 store.Completion。成功 init 在现有 schema3 拒绝之后创建默认私有策略，不改迁移行为。serve 持 state 锁后装配 privacyRuntime 并在首次 listen 前完成数据面 attach；本任务不绑定隐私 HTTP handler。复用现有数据请求排空 deadline，先等待请求终结/Journal flush，再取消并 join privacy/model；超时取消及启动半途失败也清理所有已建对象。Task 13 再将隐私控制准入/排空接入这一生命周期。
  仅对已启用还原的 SSE：Relay 失败且下游已提交 2xx 时，在完成所有记录/回收后由 app.Error 的内部 `abortStream bool` 传到 `serveChatContext`，HTTP edge 执行 `panic(http.ErrAbortHandler)`；不从 Relay panic、不在 cleanup 前抛出，不把遥测写入失败当正常流完成。未启用隐私、成功流、提交前 JSON 错误保留基线行为。此为本功能的失败接缝，不自动引入 stream/metrics 分支的其他变化。
  **条件性后续集成，不是 main 前置依赖：** 当前 main 没有 lifecycle maintenance Gate；本轮不新建通用活动框架。将来获准集成生命周期分支，才为 PUT/模型任务/preview/执行中 worker 与 Journal 待写工作确定原子活动所有权，不能只数 HTTP 202 的请求寿命；只读状态和空闲 helper 不阻止自然空闲。届时 Gate 的 Data/Mutation 和 completion-only persistence 不足以直接代表这些后台活动，必须另行复核而非假定已存在。
- [ ] **Step 4 — GREEN：** `go test ./internal/app ./internal/session ./internal/store ./internal/gateway -count=1`；`go test -race ./internal/app -run 'TestPrivacy' -count=1`；检查失败派发/正常派发/取消的所有 Finish 与 Close 次数。
- [ ] **Step 5 — Commit：** `git add internal/app`；`git commit -m 'feat: integrate privacy into core dispatch and shutdown'`。

## Task 13: 鉴权隐私控制 API 与 OpenAPI（P10、P12、P16–P18）

**Files:** 创建 `internal/control/privacy.go`、`privacy_decode.go`、`privacy_test.go`、`privacy_decode_test.go`；创建 `internal/app/privacy_control.go`、`privacy_control_test.go`；修改 `internal/control/snapshot.go`、`control_test.go`（dtoSchemas）、`internal/app/serve.go`、`api/control.openapi.yaml`。

**Interfaces:** `control.PrivacyAPI` 仅含 `ServePrivacy(http.ResponseWriter,*http.Request)`；`WithPrivacy(h http.Handler,api PrivacyAPI) http.Handler` 在 listen 前绑定。`app.newPrivacyControl(s *privacy.Service,j *journal.Journal) control.PrivacyAPI` 负责规格 §9 全部 12 条路径。DTO 以 PrivacyDocument/UpdateRequest/PreviewRequest 和 journal 类型为唯一源，wire 使用 snake_case，repair_key 缺省 false；状态错误只保留固定 code。

Task 13 消费 Task 12 已装配的 Service/Journal，在此任务内定义上述 API 后，将实际 privacy HTTP handler 构造和 WithPrivacy 绑定放到首次 listen 之前；不要求 Task 12 预先引用这些名字。此任务同时拥有隐私控制面准入/排空和真实 serve 双地址断言，保持 Task 12 数据面 attach 不变。

wire 字段固定如下；可空/不可用状态在 OpenAPI 明确，不能用空数组和零伪装为完整数据：

| DTO | JSON 字段 |
| --- | --- |
| PrivacyDocument / PreviewResult | `privacy_version,revision,available,error_code,warning_code,settings,categories,model` / `text,hits,simulation,truncated`；warning_code 为本次待批字段，preview 不增加 |
| Hit / Counts | `id,kind,by,action,placeholder,length,count` / `masked,warned,blocked,restored`；By 为 rule/yours/word/model/known，Action 为 mask/warn/block |
| Record | `id,time,link,provider,model,session,agent,policy_revision,model_artifact,counts,values,extra_values,truncated,masking_us,model_wait_us,dispatch_attempted,error_code,upstream_status,downstream_status,payload_available` |
| Summary / Page | `from,to,coverage,dropped,recorded_requests,counts,by_kind,by_source,by_provider,by_link,truncated` / `records,next_cursor,truncated,coverage`；统计范围为 retained_records，分布各最多 200 项且整个响应最多 256 KiB |
| Payload / Reveal | `body,snips`（snip 为 `hit_id,text`）/ `value`；Reveal 请求为 `hit_id`，不接受任意 placeholder 查询 |

表内 DTO 是包内类型称呼，不是占用现有组件名的要求。OpenAPI 新组件统一以 Privacy 为前缀：`privacy.Settings`→PrivacySettings、`journal.Counts`→PrivacyCounts、ModelIdentity→PrivacyModelIdentity，其字段为 `model_sha256,helper_archive_sha256,target,detector_version`；其余新 DTO 同样加前缀（已带 Privacy 的不重复）。现有 control.Settings/Counts 和 v2 TUI artifact 不改。dtoSchemas 注册各实际 Go 类型并逐层检查 required/nullability；PrivacyDocument 使用平铺 wire 字段，不依赖测试反射器自动展开匿名嵌入。Task 11 的 nullable model identity/两个时间/两个 status 在 OpenAPI 与 TS 同步，禁止把 null 解码为 0。

**已批准契约：** `warning_code` 在 Go/PrivacyDocument OpenAPI 都是 required、non-null 字符串，enum 为 `""` / `"privacy_cleanup_pending"`。GET/PUT 原样投影安全枚举；C 后清理故障返回 HTTP 200 和新 revision，不返回 503/旧 revision，也不将 warning 包装为 Error。所有预算（含保存前投影预算检查）、no-store、错误脱敏保持；不加入 snapshot/events、preview 或记录 DTO。

- [ ] **Step 1 — 写测试：** `TestPrivacyControlAuthAndRawPaths` 检查 data token 401、Host/Origin 403、百分号/重复斜线/额外路径无 redirect；`TestPrivacyControlStrictLimits` 检查重复键、未知字段、设置 256 KiB、preview 16 KiB/1 MiB/512 项、列表 50/200/256 KiB、仅 payload/reveal 为 8 MiB；`TestPrivacyControlRecordScopeAndCoverage` 检查淘汰 410、过大 413、跨记录揭示拒绝；`TestPrivacyModelHTTPNoAutoEnable` 检查下载任务幂等、取消、删除及明确启用。
  在 `internal/app/privacy_control_test.go` 增加 `TestPrivacyControlServeBindingBeforeListen`，用装配/listen 接缝确认隐私 handler 已在首次 listen 前绑定，再从真实 serve 的控制/数据双地址验证：unavailable 配置仍可鉴权读取/修复，数据面保持 fail-closed；排空后拒绝新隐私 mutation/preview/model 任务，已启动后台任务仍由 Core runtime 关闭和 join。测试名匹配本任务既有 `TestPrivacy(Control|ModelHTTP)` 命令。
  **已批准契约：** 同测试经真实 Service/Repository 故障接缝验证 settings-only/key-repair 的 C 前错误、C 后 unlink/清理 sync 故障为 PUT 200+新 revision+warning、GET 不丢 warning、旧 base 409；重开 marker 分支及显式修复要求不变。`TestPrivacyControlStrictLimits`/dtoSchemas 覆盖 warning 必填/枚举/预算与无路径、输入、原始 OS 错误；断连不能把已提交操作回滚或自动重发。
  `TestPrivacyModelHTTPNoAutoEnable` 补 remove 在关闭策略已提交且带 warning 后删除失败：POST 保留安全删除错误，随后 GET 返回新 revision、model_enabled=false、warning 和剩余制品，不将 POST error 解释为保存回滚。remove 的同步终结响应只在该次 Service.RemoveModel 操作结束、不会再有其延迟提交/删除后返回（不是下载式 202）；OpenAPI 明示确定响应后须新发 GET 获取完成后的文档，无确定响应时 GET 仅为观察快照。不增加错误 envelope/通知协议。
- [ ] **Step 2 — RED：** `go test ./internal/control ./internal/app -run 'TestPrivacy(Control|ModelHTTP)' -count=1`；预期 404 或对应安全边界断言失败。
- [ ] **Step 3 — 实现：** 在现有 Handler 的路径/方法识别及鉴权后进入专用 handler，不绕过共同校验；在本任务将实际 handler 构造/隐私绑定移到首次 listen 前，不能将当前 serve.go line 322 的 handler 构造误认为已在 line 280 的 listen 之前。停止隐私控制新任务准入后接入 Task 12 的既有排空/关闭次序，不另建生命周期框架。record/hit ID 限 128 字节安全 ASCII，cursor 限 256 字节，禁止作为文件名；payload/reveal 显式响应编码前检查。保存策略前确认 PrivacyDocument 投影能落入 256 KiB 小型控制预算，避免保存了无法读取的配置。将固定错误映射和 no-store 应用于成功/失败。模型任务使用 Core 根上下文，不能因为返回 HTTP 202 就被请求 context 取消。OpenAPI 同步全部端点、能力、预算和错误契约；snapshot/events 不附加正文或新命中列表。
- [ ] **Step 4 — GREEN：** `go test ./internal/control ./internal/app -count=1`，`go test -race ./internal/control -count=1`；既有 v3/config/SSE 安全测试与新增端点同时通过。
  单独运行 `go test ./internal/control -run 'TestOpenAPIMatchesDTO|TestGeneratedTypeScriptZeroDiff' -count=1`，新 schema 集与 dtoSchemas 一致、冻结 v2 生成文件零变化；TestPrivacyControlAuthAndRawPaths 的表覆盖全部 12 条端点（含方法差异）的百分号/重复斜线/尾随路径变体。
- [ ] **Step 5 — Commit：** `git add internal/control internal/app/privacy_control.go internal/app/privacy_control_test.go internal/app/serve.go api/control.openapi.yaml`；`git commit -m 'feat: expose authenticated bounded privacy control APIs'`。

## Task 14: Rust allowlist、前端严格解码和隐私客户端（P18、P19）

**Files:** 修改 GUI `src-tauri/src/control.rs`、`src-tauri/src/control/tests.rs`、`src/transport/tauri-fetch.ts`、`tests/tauri-fetch.test.ts`；创建 `src/control/privacy-client.ts`、`privacy-decode.ts`、`tests/control/privacy-client.test.ts`、`privacy-decode.test.ts`。

**Interfaces:** Rust Route 增加显式 `PrivacyGet`、`PrivacyPut{body}`、`PrivacyPreview{body}`、`PrivacyModel{operation}`（有限枚举）、`MaskingSummary{days}`、`MaskingRecords{query}`、`MaskingRecord{id}`、`MaskingPayload{id}`、`MaskingReveal{id,body}`、`MaskingClear`。TS 复用 `FetchLike` / `FetchSnapshotOptions`，导出与 API 名称对应的 `getPrivacy`、`putPrivacy`、`previewPrivacy`、`privacyModelOperation`、`getMaskingSummary`、`listMaskingRecords`、`getMaskingRecord`、`getMaskingPayload`、`revealMaskingHit`、`clearMaskingRecords`；返回类型逐项对应 Task 13 DTO，未知字段/非法状态解码失败。

**已批准契约：** Rust 保留专用 GET/PUT 响应的 `warning_code`，不将 200+warning 转成传输错误；TS PrivacyDocument 精确声明 `warning_code: '' | 'privacy_cleanup_pending'`，严格 decoder 拒绝缺失/null/非字符串/其他值，接受 available=true+warning，仍由 ErrorCode 表示失败/不可用。不得把该字段投影入全局 snapshot 或扩大预算。

remove 的低层 `privacyModelOperation` 保留“完整校验的同步终结 HTTP 响应（成功/安全操作错误）”与“超时/断连/取消/读取或解码失败，结果未知”的区别，不能将本地 fetch error 冒充确定的删除失败。Task 15 唯一拥有随后 getPrivacy：有完成证据才是完成后的权威刷新，否则只是最近观察快照；GET 成功不产生完成证据。使用同一仍有效 identity 的新有界 GET signal，不复用已取消 POST signal、不重复刷新或自动重发 POST；沿用既有响应/错误分类，不改 wire DTO，无法证明响应终结就按未知处理。

- [ ] **Step 1 — 写测试：** Rust `privacy_route_limits_and_no_arbitrary_url` 检查精确路径、token 仅 Rust 可见、旧路由预算不变；TS `privacy limits and strict decoding` 检查 512 KiB snapshot 不能因详情变 8 MiB、UTF-8 和列表/preview 边界；`privacy late response after identity switch` 检查 abort/cancel 后不交付原值；404 只产生 unsupported，不产生 enabled=false 的成功值。
  **已批准契约：** 原 Rust/TS 用例补 200+新 revision+warning 透传、strict decoder 的上述正负枚举矩阵，正常空串和 unavailable 文档均正确；warning 不变成 rejected promise，连接切换的旧 warning 也不污染新实例。
  原 `privacy-client` 用例用可控 barrier 固定 `remove 阻塞于 C 前 → POST 超时 → GET 旧文档成功 → remove 才达到 C 并产生 cleanup warning`：早期 GET 不将传输未知分类改成操作完成/失败/回滚，也不伪造 warning。补确定操作错误响应后新发 GET 解码关闭策略+新 revision+warning、以及 GET 失败/identity 切换的分支；客户端不自动重发 POST，不将快照解码成功作为终结证据。
- [ ] **Step 2 — RED：** 在 GUI 根运行 `bun run check -- tests/control/privacy-client.test.ts tests/control/privacy-decode.test.ts tests/tauri-fetch.test.ts`，在 GUI 的 `src-tauri` 运行 `cargo test privacy_`；预期新 Route/解码断言失败。
- [ ] **Step 3 — 实现：** 新增逐路径大小/超时策略：小型控制 256 KiB/30 秒，preview 1 MiB/125 秒，payload/reveal 8 MiB/30 秒；现有配置 GET/snapshot 仍保留各自预算。新增独立有界 JSON reader，不能提高 readSnapshotJSON 的常量或把大响应交给无界 response.json。Rust 仅手写拼接已校验固定路径与参数，reqwest 保持不跟随重定向；Error 只带 safe code。
- [ ] **Step 4 — GREEN：** GUI `bun run check`、`bun run build`；`src-tauri` 的 `cargo test`、`cargo check`；新增与现有 transport 取消/id race/限流测试全部通过。
- [ ] **Step 5 — Commit：** `git add apps/gui/src-tauri/src/control.rs apps/gui/src-tauri/src/control/tests.rs apps/gui/src/transport/tauri-fetch.ts apps/gui/src/control/privacy-client.ts apps/gui/src/control/privacy-decode.ts apps/gui/tests`；`git commit -m 'feat: bridge privacy APIs through bounded native routes'`。

## Task 15: 隐私设置、预览及模型管理 UI（P19）

**Files:** 创建 GUI `src/composables/usePrivacy.ts`、`src/components/PrivacySettings.vue`、`PrivacyPreview.vue`、`PrivacyModel.vue`、`tests/privacy-settings.test.ts`、`privacy-preview.test.ts`、`privacy-model.test.ts`；修改 `src/pages/Settings.vue`、`src/App.vue`、`src/workspace-theme.css`。

**Interfaces:** `usePrivacy(state: ShallowRef<ConnectionState>,fetch: FetchLike,results?: ResultSink)` 返回 `{document,draft,busy,available,unsupported,reload,save,preview,modelOperation,clearSensitive}`；实例身份采用现有 `generation/server_epoch`，另有请求 serial。Settings 子组件接收此 controller 和 visible 状态；模型只在 visible 且 downloading/loading 时每秒读取，下载完成后明确保存开启选项。

**已批准契约：** `document.warning_code` 是设置成功的独立警告来源，不新增通用通知协议。save 收到 200 后采用新 revision/设置、结束该草稿；warning 时仍显示已保存并展示规格 §10 的固定重启风险文案，不伪报失败/回滚、不自动重试。GET 保留警告；实际 unavailable 才转修复，settings-only 保留 key、key-repair 提醒可能再次轮换。

modelOperation 分开维护本地 remove 结果（未知/确定成功/确定操作错误）与文档同步状态，不从 document 推导操作终结。finally 对仍有效的同一 identity/generation/serial 必须发有界 getPrivacy；只有先收到完整校验的 remove 终结响应，且**此后新发**的 GET 成功，才能标记完成后状态已同步，不能复用早期或在途 GET。确定删除错误与新 revision/关闭策略/warning 并列保留；完成后 GET 失败则保留确定操作结果及“状态同步未完成”，下一次人工刷新须补取完成后的权威文档，下次 mutation 前先完成该重读，不回滚或自动重发 remove。

没有确定响应（含超时/断连/fetch 或解码失败）则保留“移除结果未知，可能仍在进行”，GET 成功仅更新最近观察的 document，不得清除未知或宣称完成/失败/回滚。人工检查可重复 GET 最新事实，但旧/新 revision、installed=false、cleanup warning、请求 serial 变化均不是完成证据。本轮选择显式保留未知，不增加自动轮询/状态 API/wire 字段，也不把人工重发 POST 当作旧操作的完成屏障；既有 Service.opMu 只串行 mutation，不自动向客户端提供终结证明。identity/serial 校验仍用于丢弃迟到结果而非证明终结；切换连接/卸载释放旧引用不能宣称旧操作完成。复用既有操作反馈，不把传输故障标成已确定的删除错误。

- [ ] **Step 1 — 写测试：** `privacy settings CAS and safe draft` 检查关闭默认值、类别/规则/动作/白名单、409 丢弃旧草稿并重读且不重试；`privacy preview has no persistent side effects` 检查 `simulation=true` 和 mask/warn/block 展示、localStorage/sessionStorage/console 无哨兵；`privacy model download remove identity race` 检查显示 1.64 GB、下载不自动启用、旧任务完成不能覆盖新实例、隐藏/卸载停止 polling 并清空原值。
  **已批准契约：** `privacy settings CAS and safe draft` 经实际 client/decoder/Vue 断言 200+warning 的新 revision、草稿已保存、固定警告且无失败通知/自动重发；随后保存使用新 base，409 不覆盖警告对应的已提交事实。覆盖 GET 保留警告、重启 available/unavailable 两分支、显式 key 修复提醒；旧 identity/serial 的成功或 warning 均被丢弃，非敏感文案不含路径/OS 错误。
  `privacy model download remove identity race` 经真实 client/decoder/Vue 固定上述交错：remove 阻塞 pre-C，POST 超时，GET 旧文档成功后仍显示未知，释放 barrier 后 remove 达 C+warning；没有终结响应时不得出现完成/删除失败/回滚通知，后续人工 GET 看到新文档+warning 也只更新事实、保留未知，且只有一次 POST/无永久 polling。另测确定成功/删除错误响应必须触发**响应后新发** GET，早期 GET 不得抵扣；新文档与确定删除错误/warning 并存。完成后 GET 失败保留同步待办，人工 GET 成功后才解除该待办；再覆盖断连、解码失败、serial 变化不误清未知及 identity 迟到结果拒绝。
- [ ] **Step 2 — RED：** GUI 根 `bun run check -- tests/privacy-settings.test.ts tests/privacy-preview.test.ts tests/privacy-model.test.ts`；预期新控件或状态断言失败。
- [ ] **Step 3 — 实现：** 复用现有通知/按钮/表单布局，独立于 GUI 启动路径保存；隐私草稿原值只在内存。禁用与不支持能力各有明确说明，不把断连视为关闭。词/白名单私密落盘说明、协议保护边界、模型不可用阻止发送、局域网服务可能转发等文案来自规格。下载/取消/卸载显式用户动作且不乐观更新；repair_key 仅在实际故障状态显示独立修复操作。
- [ ] **Step 4 — GREEN：** GUI `bun run check`、`bun run build`；用注入 FetchLike 的实际 Vue 组件断言保存后状态、原值生命周期和与 Settings 原有启动控件共存。
- [ ] **Step 5 — Commit：** `git add apps/gui/src apps/gui/tests/privacy-settings.test.ts apps/gui/tests/privacy-preview.test.ts apps/gui/tests/privacy-model.test.ts`；`git commit -m 'feat: add privacy settings previews and local model controls'`。

## Task 16: 脱敏观测页、筛选和按需原文对照（P16、P17、P19）

**Files:** 创建 GUI `src/composables/useMasking.ts`、`src/pages/Masking.vue`、`src/components/MaskingDetail.vue`、`tests/masking-page.test.ts`、`masking-detail.test.ts`；修改 `src/App.vue`、`src/workspace-theme.css`。

**Interfaces:** `useMasking(state: ShallowRef<ConnectionState>,fetch: FetchLike,results?: ResultSink)` 返回 `{summary,records,detail,coverage,busy,query,refresh,next,open,loadPayload,reveal,clear,close}`；query 对应 journal.Query。detail 默认只载摘要，payload/reveal 必须用户展开/点击；无永久额外轮询，无原文进入 URL、全局连接 store 或 SSE。

- [ ] **Step 1 — 写测试：** `masking page filters and partial coverage` 检查 1/7/30 天、实际目标、类型/来源/动作、next cursor 和 unknown 不显示零；`masking reveal requires user and record scope` 检查首次渲染无 reveal 请求、410 显示原文不可用、复制仅点击发生；`masking clear and stale response` 检查 clear 后原值/列表移除、迟到详情不得复活、切换实例/页面卸载清除敏感引用。
- [ ] **Step 2 — RED：** GUI `bun run check -- tests/masking-page.test.ts tests/masking-detail.test.ts`；预期页面/详情/清理断言失败。
- [ ] **Step 3 — 实现：** 在现有导航增加“脱敏”入口，卡片清楚区分 masked/warned/blocked/restored，时段显示完整边界；详情标记派发尝试而非承诺厂商收到。4 MiB 正文使用展开后按段渲染，每次 DOM 最多 200 行，按需加载后续片段；不创建包含全部原文的派生全局字符串。清空保留在途业务和策略，不暗示删除模型或密钥。
- [ ] **Step 4 — GREEN：** GUI `bun run check`、`bun run build`；补充键盘导航、窄窗口与深浅主题渲染检查，确认旧页面导航和操作忙碌保护仍有效。
- [ ] **Step 5 — Commit：** `git add apps/gui/src apps/gui/tests/masking-page.test.ts apps/gui/tests/masking-detail.test.ts`；`git commit -m 'feat: add masking observations and scoped request details'`。

## Task 17: 整体离线、真实模型、原生及性能验收（P01–P22）

**Files:** 创建 `scripts/privacy_trial/__init__.py`、`trial.py`、`test_trial.py`、`workload.py`、`README.md`；创建 `internal/privacy/privacy_benchmark_test.go`、`apps/gui/scripts/c4_trial/privacy_acceptance.py`、`test_privacy_acceptance.py`、`docs/evidence/privacy-masking/README.md`；修改 `README.md`、`apps/gui/README.md`、`docs/release-notes.md`、`THIRD_PARTY_NOTICES.md`。若需要原生 debug 探针，新增 `apps/gui/src-tauri/src/privacy_probe.rs` 并仅在 debug cfg 注册到 `main.rs`，不得使用或恢复当前被别人删除的 generated permission 文件。

**Interfaces:** `python3 -m scripts.privacy_trial.trial --mode MODE --run-root ABSOLUTE` 是显式、仅隔离目录的验收命令；MODE 只能是 offline、model、native 或 performance。新增 harness 复用 c4_trial 的路径/实例保护思路，不导入其固定真实 LAB 路径作为默认值。`model` 是唯一允许显式获取固定模型/helper 的试验模式，不使用真实提示词；native/performance 仅使用该 run 已验证的制品。结果逐条包含 P 编号、源码 SHA、制品 SHA、命令、PASS/FAIL/NOT_RUN 和限制。

P07 按已批准边界分层记录证据，不以单层 PASS 替代整项验收；下表不新增模式、任务或 P 编号：

| 验收层/所有者 | 必须证明的边界 | 不可替代的证据 |
| --- | --- | --- |
| Restorer 组件（Task 5） | 跨 choice/tool/field 的半 token 隔离、各自完整还原、独立 Finish 和计数 | 只证明组件隔离，不证明 HTTP 多 choice 成功 |
| 真实 Relay（Task 6） | choice0 多工具/多字段还原、顺序/预算/失败语义；隐私开/关拒绝非零 index/多个 choice | 不能以直接调用 adapter 或组件测试替代 |
| Dispatcher+假上游（Task 12、17 offline） | 客户端/最终覆盖项 n>1 零 RoundTrip；合法单 choice 请求的最终正文脱敏、实际多工具还原；非法上游 choice 在唯一一次派发后失败而不重试 | HTTP 提交前后终结须实测，保留 nil-restorer 与 privacy-specific abort 的既定范围 |
| 实际 helper/native（Task 17，P20/P21） | 固定制品与隔离原生流程中的单 choice 隐私能力、取消/释放 | 假 helper、组件或离线 PASS 不代替 P20/P21 的实际记录 |

生产多 choice 成功处理、候选选择/续接明确属于未来独立功能，不写成本轮 PASS，也不作为本轮验收的隐式跳过项；本轮必须通过的是其拒绝行为。

- [ ] **Step 1 — 写测试：** `test_trial.py`/`test_privacy_acceptance.py` 检查拒绝默认 HOME、非独占 run-root、真实端口/实例/账号路径，guard 失败前零写入/零业务网络。新 Go benchmark 用合成 8 MiB/重复历史/并发 8 请求，定义 `BenchmarkPrivacyRules`、`BenchmarkPrivacyWarmHistory`，统计不输出原文。原生脚本先以 fake adapter 断言探针结果来自实际 Vue/Rust 状态而非测试脚本自己推断。
  在现有 harness 测试中断言 P07 结果区分组件隔离、真实 Relay 与 Dispatcher/HTTP 证据；仅组件通过不能将其他层或 P20/P21 标为 PASS。offline 用例同时覆盖单 choice 多工具/字段成功与 n>1/非法 choice 的拒绝矩阵，不创建生产多 choice 成功用例。
- [ ] **Step 2 — RED：** `python3 -m unittest scripts.privacy_trial.test_trial`；GUI 根 `python3 -m unittest discover -s scripts/c4_trial -p 'test_privacy_acceptance.py'`；预期缺少新 harness 或路径保护断言失败，不调用模型/真实应用。
- [ ] **Step 3 — 实现：** 完成 harness 和 README 命令；offline 使用本地 fake upstream，model 模式逐项校验后运行固定 helper，native 模式构建并启动隔离 GUI，检查保存→预览→普通/流式/工具还原→观测→清空。需要生成/交付本地包时先遵循仓库 `install-local-test` 技能，验收进程不替换真实 App。记录被请求的正确/取消/坏帧、模型卸载和 worker 清理证据，不上传或发布远端资产。
- [ ] **Step 4 — GREEN 全量离线：** 仓库根 `go test ./...`、`go test -race ./internal/privacy/... ./internal/gateway ./internal/app ./internal/control`、Step 2 Python 测试；GUI 根 `bun run check`、`bun run build`，`src-tauri` 根 `cargo test`、`cargo check`。发现已有失败逐项记录名称/基线，不隐藏在总 PASS 中。
- [ ] **Step 5 — 实测：** 分别执行 harness 的 offline/model/native/performance 模式，记录精确 run-root。报告规则/模型冷/热 P50/P95、RSS、本地检测耗时、重复历史实际推理次数、8 请求并发和取消后的资源回收；只报告固定合成样本效果。对实际 helper 验证架构、签名/权限和下载后可运行性；校验和正确不等于正式发行通过。环境缺失的模式标 NOT_RUN，P20/P21 未跑不能宣称完整功能验收。
- [ ] **Step 6 — 审阅与 Commit：** 完成下表逐项映射和文档，以选定执行方式完成独立审阅、处理实质反馈后提交：`git add scripts/privacy_trial internal/privacy/privacy_benchmark_test.go apps/gui/scripts/c4_trial docs/evidence/privacy-masking README.md apps/gui/README.md docs/release-notes.md THIRD_PARTY_NOTICES.md`；若创建 debug probe，另外显式暂存其两个文件；`git commit -m 'test: verify complete local privacy masking workflow'`。不在本步骤发布 Release、合并 PR 或安装真实 App。

## 18. 覆盖核对与执行交接

| 规格验收 | 实现与验证任务 |
| --- | --- |
| P01 | 4、12、17 |
| P02 | 2、17 |
| P03 | 2、3、17 |
| P04 | 3、17 |
| P05 | 4、12、17 |
| P06 | 5、6、17 |
| P07 | 5、6、17 |
| P08 | 5、6、17 |
| P09 | 6、12、17 |
| P10 | 1、10、12、13、17；待批 warning 投影/反馈补充 14、15，不削减原覆盖 |
| P11 | 10、12、17 |
| P12 | 7、13、17 |
| P13 | 8、9、17 |
| P14 | 9、17 |
| P15 | 1、4、7、8、11、17 |
| P16 | 11、13、16、17 |
| P17 | 10、11、12、13、16、17 |
| P18 | 13、14、17 |
| P19 | 14、15、16、17 |
| P20 | 17 的 model 模式 |
| P21 | 17 的 native 模式 |
| P22 | 9 的缓存/并发断言与 17 的 performance 模式 |

此前接口修订及独立复核历史保留在 `.superpowers/sdd/2026-10-27-privacy-masking/planner-report.md`；已批准 P07 同步的自审见 `.superpowers/sdd/2026-10-27-privacy-masking/p07-sync-report.md`，均不改写。历史记录：当时 Task 1 已有 untracked 实现、两轮修复和测试报告但尚未获审阅通过，Tasks 2–17 尚未执行；当前完成状态见文首。原“以上均未实现/运行”仅是此前文档阶段的历史描述。此次静态自审见 `.superpowers/sdd/2026-10-27-privacy-masking/commit-boundary-proposal-report.md`；本轮未运行产品/依赖/测试命令，也未重跑 baseline，不勾选任何任务或 P 项。

**P07 已解决（2026-10-27 用户批准）：** 本轮维持 n=1/choice index=0 的生产协议，完整交付其中的隐私能力；多 choice 仅限 Restorer 组件防串接验收。真实链路完整验证单 choice 下多工具/多字段还原，并验证不支持的 n/choice 被拒绝。Task 5/6/12/17 按上述分层执行，P01–P22 编号及原映射保留；不扩展协议、choice 选择器或候选续接。

**历史批准记录（Task 1 fix round 3）：** 当时用户批准提交点 C、C 后 cleanup warning、保守重启/显式修复和必要生产者/消费者断言，并继续原有独立审阅循环。后续 Tasks 1–17 已完成实现与审阅；当前用户已授权集成冲突修复、PR 和压缩合并。原生 Windows durability 仍未获得实际运行证据，发行验收与源码合并边界见文首及集成报告。
