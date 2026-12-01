# Model Router 模块化 Provider–Model–Endpoint 基础设计

> 授权时点补记：执行摘要是验证时的未提交候选记录；用户后续已授权提交并合并到 main，具体 SHA 以 Git 历史/集成回执为准。本次任务仅提交功能分支，合并由下一独立任务执行；push/PR/release 未授权。原批准规范不改，下文未授权/未提交措辞保留原记录时点。

- 版本：R0.3 · 2026-10-04
- 状态：**APPROVED_FOR_PLANNING**（用户已批准 R0.3）
  实施状态：**AUTHORIZED_EXECUTED_READONLY_REVIEWED（仅 Slice 1）**；T0–T8 与最终修复全 scope 完成，独立 SPEC/QUALITY PASS，post-fix tester 25 commands 全 0，待用户验收。R0.3 正文不是新设计；未授权 commit/merge/PR、发布或 Slice 2。
- canonical base：**main@990f20a443da3a0f30b69d739aa122fa3bfd11ee**
- 授权范围：用户已批准 R0.3 书面设计；已批准 Slice 1 实施计划，执行方式为 subagent-driven-development，实施 Slice 1 已授权（含在隔离工作树/预批准临时目录内按需局部下载安装锁定工具链）；commit/push/merge 仍未授权。

本文件是自包含的设计规范，不是逐任务实施计划。四项用户决定（见第 2 节）及 R0.3 书面成稿均已获用户批准；用户随后批准了 Slice 1 实施计划并授权实施。所有产品验收、迁移演练、构建和测试在本文档成稿时为 **NOT_RUN / 待运行**，实际状态以执行期 evidence 为准；只读代码核对不能替代验证证据。
当前执行摘要见 `docs/evidence/modular-foundation/final-handoff.md` 与 `slice-1-readonly-registry.md` 当前 section；第 12 节 NOT_RUN 是批准成稿时的历史状态，保留不改验收规范，不代表当前独立验证 pending。0500 SKIP、optional discovery 与 Linux/Windows native NOT_RUN 仍明确保留。

## 1. 产品目的、选择与不变式

目标是逐步将固定双 target Router 演进为模块化的本地路由基础，而非重写 Router、扩展验证系统或继续增加硬编码 target。Harness 始终连接一个稳定的本地 OpenAI-compatible `/v1` 入口；Router 分别管理 Provider、Credential、Model、Offering、Endpoint。最终用户能通过 CLI、随后通过 TUI 选择 Endpoint 的 Offering，切换只影响新 session，既有 session 保持 pinning。

最终产品可表示 OpenCode Zen、CommandCode、OpenRouter、DeepSeek 等服务及其模型，但**表示能力不等于已经支持这些服务的付费流量**。Slice 1 只表示现有 OpenCode Go / OpenRouter 配置；新增供应商流量属于后续单独审批范围。峰谷调度保留为 legacy policy，不再是本里程碑的新产品中心；在 Slice 1–3 中它仍是实际路由，不提前变为 dormant。

选用 additive shadow registry：先建立元数据和只读视图，随后管理，再显式激活 manual Endpoint。与一次性替换 V1 相比，它降低迁移、secret、session 和付费流量同时出错的风险；代价是阶段性双数据源，必须准确标示影子记录。继续增加硬编码 target 不能解决对象耦合；动态 plugin SDK / WASM / provider marketplace 则超过当前需求，均不采用。

全过程保留：

- 每个入站请求在 Router 应用层至多一次 upstream dispatch；无自动 retry、跨 Provider fallback 或重启后重放。
- durable session pinning；当前 24h idle expiry 和 in-flight 保护不弱化。
- 只 resolve 被选中的 upstream Credential；secret bytes 不进入其他 Provider、客户端、SQLite、TOML、日志、错误、request metadata、快照、TUI 或 evidence。
- usage 缺失仍是 unknown，不填零；stream、tool、reasoning、取消与 completion 语义保持。
- data/control listeners 仅 loopback，Host/Origin 和 token 隔离不弱化；TUI 退出不停止 Core。
- 打包运行不要求安装 Bun/Node；复用现有工具链，不增加运行期 plugin 或通用框架。
- 保留所有现有代码、测试、历史 evidence 与 Hard-Audit V2/V3；Hard-Audit 保持暂停、隔离，不进入产品 runtime/build 依赖，不由本设计恢复执行。

## 2. 已批准决定与仓库基线

### 2.1 四项批准决定

| 决定 | 已批准的约束 | 本设计落实位置 |
|---|---|---|
| D1 — canonical base | 精确采用 `main@990f20a443da3a0f30b69d739aa122fa3bfd11ee`；main 已包含 PR #3/#4/#5，不再要求收敛合并 | 本节；Slice 0 仅保留基线记录，不安排 merge |
| D2 — startup fail-closed | registry 损坏、migration 失败、partial/import 失败时，Core 在监听前失败；不降级为忽略 registry 的 V1 | 第 5–6 节 |
| D3 — TOML drift | 后续有效 TOML 变化只检测并提示；V1 使用当前加载 TOML，registry 不覆盖、不自动 sync/重建；CLI/TUI 明示影子记录非当前配置；无效 config 仍拒绝 | 第 7–9 节 |
| D4 — 兼容范围 | 仅保证同发行版 CLI/TUI/Core；明确兼容提示，保留 unknown additive 字段容忍；不保证新 TUI 读旧 Core，不做多版本适配；新 binary 可迁移 v1 DB，旧 binary 无法打开 002 | 第 8、10 节 |

### 2.2 本次只读观测

写文档前仓库位于 `main`，HEAD 为上述精确 SHA，`git status --porcelain=v1` 为空，目标文件不存在；未发现适用的 `AGENTS.md` / `CLAUDE.md`。这些是仓库观测，不是产品测试通过声明。

本地 `integration/d24-pre-t18-closure` 指向 `dd58ffe0d6d685fdbaa0cc40b267c488174cd2c7`，并非 canonical base；main 已包含该提交。源包基线所用 `1470b5b3aa1d7eace98b4d9e612c01e57df03a4e..main` 在 `internal/`、`apps/`、`api/`、`configs/` 无差异。旧包关于 main 尚未包含产品、PR #3/#4 尚待合并的假设已失效。

代码锚点与约束：

| 已核对位置 | 当前事实及设计影响 |
|---|---|
| `internal/config/config.go`、`validate.go`、`configs/example.toml` | V1 严格 TOML，alias `deepseek-auto`，两个固定 target；Go upstream model 是 `deepseek-v4.1-flash`，OpenRouter 是 `deepseek/deepseek-v4.1-flash`；不能用泛称 `deepseek-chat` 替代实际导入值 |
| `internal/upstream/profile.go`、`go.go`、`openrouter.go`、`prepare.go` | 仅 `go-deepseek-v1`、`openrouter-deepseek-v1`；Go URL 固定为 `https://opencode.ai/zen/go/v1/chat/completions`，OpenRouter 固定为 `https://openrouter.ai/api/v1/chat/completions` |
| `internal/credentials/ref.go`、`resolve.go` | 现有 resolver 仅 env / 显式 opencode auth entry，无 managed-local backend |
| `internal/store/migrations.go`、`sqlite.go` | 仅迁移 001；`expectedColumns` / `expectedIndexes` 严格匹配完整集合，拒绝额外 table/column/index/view/trigger；新 schema 返回 `store_schema_too_new`；迁移与 ledger 在事务内提交 |
| `internal/store/sqlite.go` | writable pool 的每个连接开 FK；migration DSN 当前未开 FK，不能以 writable pool 设置冒充迁移连接完整性保障 |
| `internal/app/serve.go` | config 校验在前；`EnsureState` → `AcquireLock` → Router 自有 token/HMAC 读取 → `store.Open` → recovery → dispatcher/snapshot → listeners |
| `internal/session/service.go` | V1 按当前加载 config 构建；已有 binding 验证 target fingerprint，不因配置变化偷偷重新选路 |
| `internal/control/dto.go`、`snapshot.go`、`control_test.go` | 当前 `APIVersion=1`，完整 JSON 上限 512 KiB；`dtoSchemas` 与 OpenAPI 精确映射；TS 声明由 `go test ./internal/control -update-schema` 生成 |
| `apps/tui/src/api/decode.ts`、state、Overview | old TUI 忽略 unknown additive JSON 字段，但检查已知 required/type/enum；快照深拷贝、epoch/sequence 与 stale 语义已经存在 |
| `scripts/verify/main.go`、`package.json`、`tsconfig.json` | 验证入口为 `go run ./scripts/verify fast\|integration\|race\|platform`；无现成 scoped typecheck 或专用 reopen 命令；fast 含锁定 Bun 1.3.14 的 TUI 测试 |

目前无 `internal/provider`、`internal/model`、`internal/endpoint` registry domain，也无上述五类 registry 表。本设计描述的是拟新增行为，不将它们写成当前已经实现。

## 3. 五类对象与依赖边界

### 3.1 对象职责

| 对象 | 所有权 | 明确不包含 |
|---|---|---|
| Provider | 稳定 ID、display name、adapter kind、base URL、enabled、可空 active Credential ID、UTC timestamps | 模型 canonical identity、Endpoint 选择、session、secret bytes、health policy |
| Credential metadata | 稳定 ID、所属唯一 Provider ID、label、kind、该 kind 的显式 reference、enabled、最后观察状态/时间、timestamps | key/token value、授权 header、secret content；Credential 自己不选路 |
| Model | canonical ID、display name、可选 family/version/notes、enabled、timestamps | URL、credential、provider-specific upstream model ID、wire 行为；不声称跨 Provider capability 一致 |
| Offering | 稳定 ID、Provider ID、Model ID、**实际 upstream model ID**、wire profile、enabled、verification、timestamps | secret bytes、任意 JSON 参数/policy map；它是未来唯一具体 dispatch selection |
| Endpoint | 稳定 ID、display name、public local alias、mode、可空 active Offering ID、route generation、enabled、timestamps | 任意独立 provider/model 配对、secret、session 内容 |

初期单 Endpoint 为 `default`，保留现有 listener、`/v1` API 和 `deepseek-auto` alias。`legacy_schedule` 中 active Offering **必须为 null**；`manual` 中必须引用存在且满足激活条件的 Offering。`route_generation` 从 1 开始，只有未来成功路由变更才能增加。Slice 1 不把按时间变化的 legacy new-session target 写成 Endpoint 的单一“current Offering”。

Provider 可以有多个 metadata records，但最多一个 active Credential；不实现 key pool/rotation。active Credential 必须属于该 Provider。Offering 必须引用存在的 Provider/Model；Endpoint 的非空 Offering 引用必须有效。metadata 可表示未启用/未验证对象，**存在或 enabled 不等于 credential available、上游验证成功或已经可激活**。

### 3.2 closed validation

- 稳定对象 ID 均为不可变 lowercase ASCII slug：`^[a-z0-9][a-z0-9._-]{0,63}$`。upstream model ID 是独立字符串，保留 slash 等合法上游语法，不应用 slug 规则。
- 新 registry 的 display name、alias、label、family/version、notes、upstream ID 均最多 256 UTF-8 bytes，拒绝控制字符和超限值，不静默裁切 DTO。此上限不缩小既有 Settings 的 config-path 等字段边界。时间为非负 UTC Unix milliseconds，`updated >= created`，测试可注入时钟。
- Provider base URL 是显式非 secret connection metadata：绝对 HTTPS、无 userinfo/query/fragment；仅测试 seam 可用 loopback HTTP。导入从既有固定 endpoint 常量得到 API base：Go `https://opencode.ai/zen/go/v1`、OpenRouter `https://openrouter.ai/api/v1`，不从请求输入派生。
- Slice 1 的 adapter 分类为 `opencode_zen`、`openrouter`，profile 集合**固定为上述两个既有 profile**，有效 pairing 分别为 `opencode_zen + go-deepseek-v1` 和 `openrouter + openrouter-deepseek-v1`。`opencode_zen` 是新增 registry 分类名，用于表达现有 URL 所属服务；它不把 OpenCode Go 改成其他 Zen 接口，不扩展流量、不改 URL/header/model。未来 `openai_compatible` 等分类及 profile 只在所属 slice 扩展。
- verification 仅 `unverified / verified_offline / verified_live`；导入为 `unverified`。已有测试或历史 evidence 不自动构成这些新 records 的 live verification。
- registry Credential 的本切片 LastState 仅 `unknown / not_checked`，LastCheckedAt 必须为 null；不提前持久化 availability。Endpoint mode 仅 `legacy_schedule / manual`，generation 为正 int64；数据形状可识别 manual 不授予创建或激活 manual 的操作。
- Credential kind 为 `env / opencode / managed_local`。env 仅有 EnvName；opencode 仅有显式 AuthFile 与 AuthProviderID；managed_local 仅有 Router-owned relative secret reference。字段互斥、禁止绝对/逃逸 managed path，无 secret-value 字段及任意扩展 map。
- Slice 1 的 managed_local **仅是 metadata 可识别种类**；resolver 继续返回 unsupported，不读写 managed secret 文件。实际导入只使用 env/opencode；不以 metadata validation 成功冒充 secret 可 resolve。

### 3.3 依赖方向

domain records/纯 validator 不依赖 `store`、`app`、`control` 或 TUI；Credential metadata validator 不调用 resolver。store 依赖 domain 并负责 SQL/reference 完整性；app 组合 config → 专用 bootstrap → store → 显式 redacted DTO；control 只序列化缓存 DTO；CLI/TUI 只消费 control read contract。

未来运行链为 Endpoint → Offering → Provider/Model → 选定 Credential reference → frozen binding → 单 Dispatcher → built-in profile。upstream adapter 不直接查询 registry/SQLite。Slice 1 的 runtime 仍走现有 config → session service → upstream 链，registry 不成为 per-request routing dependency。不增加 Repository interface、通用 UoW、plugin host、通用 table/validation 框架。

## 4. Slice 1 的可交付边界

用户得到有用但明确只读的影子视图：五类 metadata、确定性 V1 导入、Provider/Model/Offering inspection、`default` Endpoint 摘要及配置漂移提示。普通 CI/import/inspection 不访问 Provider、不做 DNS、model discovery、auth probe 或 secret resolve。

本切片不含：management token、write API、Provider/Model/Offering mutation、secret storage backend、Switch/CAS store operation、manual resolver、session/request 新身份列、新 upstream flow、TUI 编辑/credential entry/Endpoint 管理页、运行期主动 registry 完整性监控或 registry 故障自动停 Core 策略。mode/generation/reference 的数据校验是 foundation，不是提前实现切换。

“不改变 V1 routing”指通过启动闸门后，target 选择、pinning、payload、header、dispatch 次数、relay/recovery 及 runtime lifecycle 保持既有 V1 语义，registry 不参与选路。**这不意味着 registry 失败仍允许 Core 启动**：D2 批准的是监听前完整性闸门，不是忽略 registry 的降级启动。运行期 registry 失败只影响只读快照，按第 8.2 节处理，不新增停 Core 决策。

## 5. 增量持久化、迁移与完整性

### 5.1 数据来源与五张表

TOML 继续负责 process/bootstrap 和本切片实际 V1 routing；SQLite 负责 registry metadata 的持久事实，但在 Slice 1 只用于显示。secret bytes 只存在于当前选中 reference 的既有来源及短生命周期请求内存；未来 managed backend 在 private file，不在 DB。

迁移 `002_registry_foundation.sql` 仅新增：

| 表 | 主要内容与约束 |
|---|---|
| `providers` | domain 字段，PK ID，nullable active Credential；同 Provider ownership 约束 |
| `credential_metadata` | domain metadata/reference 字段，PK ID，Provider FK，unique `(provider_id, id)`；无 secret-value/blob/header 列 |
| `models` | domain 字段，PK ID |
| `offerings` | domain 字段，Provider/Model FK，unique `(provider_id, upstream_model_id, wire_profile)` |
| `endpoints` | domain 字段，unique public alias、Offering FK、mode/generation CHECK；`default` 上保存内部 bootstrap 完成凭据 |

完成凭据只有 `bootstrap_version=1`、导入相关非 secret projection 的内部 `bootstrap_source_fingerprint`、`bootstrap_completed_at_ms`，三者同为 null 或同为有效值，后者表示**已经完整导入**。fingerprint 为 canonical projection 的 SHA-256 lowercase 64-hex，completed time 为不早于 Endpoint created time 的 UTC milliseconds；只有 `default` 可持有完成凭据。它们不是第六类业务对象、独立 registry metadata 表或管理 journal，且不进入 read DTO。持久化完成凭据而不是靠行数猜测，可避免把未来合法管理状态误当作中断导入。

**不改 `001_initial.sql` 字节/checksum，不新增或重写 `session_bindings` / `request_records` 的列或历史行**。未来需要 Endpoint/Offering/Provider/Model/generation 标识时另走所属 slice 的增量 migration；不能为历史记录虚构身份。

### 5.2 schema guard 与连接保障

- migration 列表、version-aware `expectedColumns` / `expectedIndexes` 同步覆盖 001 与 002 的完整 surface；新 binary 在写入升级前校验已有 v1 surface，升级后校验 002，不能只扩 SQL 而让 strict guard 拒绝新增表，也不能放宽为“只要旧表还在”。
- 继续拒绝未知 table/column/index/view/trigger、损坏 ledger、checksum mismatch、schema too new。所有新增显式 indexes 的 table/columns/order/collation/unique/partial 属性均纳入 guard；SQLite 自动 UNIQUE/PK indexes 的约束也必须按实际规则核验，不能仅依赖忽略 `sqlite_%` 的集合比较。
- 新 registry 所需 FK、unique、CHECK 是 migration 的契约；启动同时核对引用定义及实际 graph 完整性。不能以当前 column/index 检查误称已验证 FK/CHECK。保留现有 non-mutating preflight、安全临时副本和 journal/WAL 边界。
- migration connection 在 BeginTx 前启用并确认 `foreign_keys=ON`，所有 writable pooled connections 保持现有 FK 设置；不能在事务内开 pragma 或只开某一个 pool connection。启动/导入执行 reference integrity 检查，包括 FK 和跨表 ownership。
- 引用删除用 RESTRICT，不以 cascade 删除依赖。纯 domain validator 校验字段形状；SQL 及具体 store operation 校验跨记录关系，两者不相互替代。

Provider ↔ Credential 的循环引用有可行方案：Provider 的 active reference 可空，且 providers 表以 composite FK `(id, active_credential_id)` 引用 metadata 的 unique `(provider_id, id)`；metadata 的 Provider FK 引用 Provider PK。因此同一 bootstrap 事务可以先插入 active 为 null 的 Provider，再插入 Credential，随后设置属于该 Provider 的 active Credential。不关 FK、不留下事务外的悬空引用，也不要求通用 UoW 或所有 FK 都 deferred。

### 5.3 原子性与失败边界

002 的 DDL、完整新 surface 校验和 migration ledger 必须在该 migration 的事务提交前全部成立；注入 SQL/ledger/约束校验失败时回滚到原 v1，不能留下“version=2 但少表”的成功记录。fresh DB 先完成 001，再完成 002；不声称多次独立 migration 是一笔整体事务。

数据 bootstrap 是 schema migration **之后**的另一笔专用事务。若 bootstrap 失败，002 schema 可以已经存在，但五表数据不得局部提交；不把“schema 已升级”和“registry 已导入”混为一谈。对没有完整导入数据的、合法空 002 可再次尝试原子导入；非空 partial 不修补。错误暴露 stable category，不回显原始 SQL、reference、路径或 record 内容。

## 6. 原子 legacy bootstrap 与启动 fail-closed

### 6.1 确定性来源与 IDs

仅接受通过现有严格 config validator 的有效 V1 配置；不得使用示例 credential 代替用户 references。源包 readonly 详案中的确定性 IDs 保留：

| 类别 | 固定 ID | 导入来源/值 |
|---|---|---|
| Provider | `legacy-opencode-go` | target `opencode-go`；adapter `opencode_zen`；Go 固定 base URL |
| Provider | `legacy-openrouter` | target `openrouter`；adapter `openrouter`；OpenRouter 固定 base URL |
| Credential | `legacy-opencode-go-default` | 所属 `legacy-opencode-go`，原 config 中 env/opencode reference |
| Credential | `legacy-openrouter-default` | 所属 `legacy-openrouter`，原 config 中 env/opencode reference |
| Model | `deepseek-v4.1-flash` | canonical logical model，display name 明示版本 |
| Offering | `legacy-opencode-go-deepseek-v4.1-flash` | Go Provider + canonical Model；upstream `deepseek-v4.1-flash`，`go-deepseek-v1` |
| Offering | `legacy-openrouter-deepseek-v4.1-flash` | OpenRouter Provider + 同一 Model；upstream `deepseek/deepseek-v4.1-flash`，`openrouter-deepseek-v1` |
| Endpoint | `default` | alias `deepseek-auto`，`legacy_schedule`，active Offering null，generation 1 |

首次导入结果严格为 **2 Providers / 2 Credentials / 1 Model / 2 Offerings / 1 Endpoint**，IDs、所属关系、URL/profile/upstream IDs 均须验证，Provider active Credential 指向各自 metadata；records enabled，Offering unverified，Credential `not_checked` 且 checked time null。active Offering null 不表示运行中“没有 target”，而表示 registry 没有单一路由选择；实际 new-session target 仍由 V1 scheduler 提供。

### 6.2 导入状态判据

| schema 合法后的状态 | bootstrap 行为 |
|---|---|
| 五表全部为空、无完成凭据 | 一笔专用事务插入上述完整 seed，验证精确集合/数量、references 和 Endpoint 状态，最后写完成凭据，同一事务 commit |
| 五表任一非空、无有效完成凭据 | `registry_partial`，拒绝补齐、覆盖、删除或重建 |
| `default` 有完整有效完成凭据，当前 graph/domain/schema 均有效 | 已完成；bootstrap **零 insert/update/delete**，不刷新 timestamps、generation、verification、credential 状态或 source fingerprint |
| 完成凭据字段部分存在/格式不合法，或出现在非 `default` Endpoint | `registry_partial`；不重导入、不当成 drift |
| 有效完成凭据存在，但当前 graph 的 ownership/reference/字段失效 | `registry_invalid`；不重导入、不当成 drift |

完整导入的依据是**原子提交的完成凭据 + 当前有效 schema/graph**，不是“任一表非空”、仅有 `default`，或与**当前** TOML 一致。首次事务提交前必须证明完整 seed，reopen 不再用永久精确 2/2/1/2/1 判断已经完成；完成凭据记录历史 provenance，不把 seed 当成永久不可变管理模板。

未来获批的管理操作可以更改 display/enabled/active credential、合法删除无引用对象或添加对象；它们保留不可改写/清除的 `default` bootstrap provenance，按该发行版的 graph/lifecycle/capacity 规则验证，**不得因偏离初始数量、seed 字段或 TOML 就返回 partial 或恢复 seed**。Slice 1 本身没有这些管理操作；新的 mode/profile/capacity/schema 由后续 slice 扩展，旧发行版也不因此获得跨版本读取保证。

bootstrap 专用 store transaction 在 instance lock 下检查状态并写入；不允许一串公共 Create 调用分别 commit。失败/取消在任何 dependent insert、active-reference 更新或 marker 写入处都必须整笔 rollback。重复调用、重启或并发同 DB bootstrap 检查不生成 duplicate 或局部状态，使用具体事务及现有 instance lock，不创建通用事务协调框架。

### 6.3 启动顺序与 secret 隔离

保留现有 config/private-state/lock/token 顺序；在 `store.Open` 成功后、recovery 和 dispatcher/snapshot 构造之前完成 registry bootstrap、graph/capacity 验证与 drift classification。该启动阶段的任何 registry/migration/import/partial 错误均返回安全错误并逆序释放 store/lock，**尚未调用 data/control listen，更不能接受流量**。不存在绕过启动校验、以禁用 registry 继续 V1 serve 的自动启动路径或开关；每次启动均执行 D2 验证。

import 与 drift classification 仅处理已经加载的 typed config、固定 endpoint 常量和 metadata references，不调用 `credentials.Resolve`、不读取 upstream secret env value、不打开/Stat auth file、不枚举 OpenCode provider/account、不 Prepare/dispatch upstream。Core 原本读取自己的 data/control token 和 HMAC key 不属于读取 upstream secret；实际 V1 请求仍可按现有规则 resolve 选中的 upstream Credential。

## 7. 有效 TOML drift 与 registry 故障的区别

### 7.1 比较范围与时间

导入时对**导入相关的有效非 secret 配置 projection**做确定性 canonical fingerprint，私存于完成凭据；每次启动用当前成功解析、校验、加载的 TOML 计算同一 projection 后比较。V1 不热加载：运行中仅改磁盘文件不改变当前 process 的 routing/已加载配置；下一次成功启动时检测变化。不添加 file watcher 或后台自动 sync。

projection 包含 alias/模型限制、两个有效 target 的 ID/实际 upstream model/profile/固定 endpoint identity、Credential reference kind 与该 kind 的 reference identity，以及相关 legacy route calendar/peak-off-peak mapping/TTL、OpenRouter host constraint/ZDR/max-price policy。列表按语义规范排序；格式、注释、键顺序不构成变化。

不包含 listener 地址、config 文件路径、display-only price snapshots、timestamps、request/session 内容，也不包含 env **value**、auth 文件 **content**、secret file bytes、Credential 可用性或任何网络探测结果。不直接拿现有整个 `config.Revision` 当作 drift projection。EnvName/AuthFile/AuthProviderID 等只用于内部 reference identity 比较，**不 resolve、不比较 secret bytes、不公开 reference 值或该内部 fingerprint**，防止通过差异/低熵 hash 泄漏本地配置。

### 7.2 有限状态与操作含义

registry read envelope 的 `configuration_match` 仅为 `matches_import / drifted / unknown`；`unknown` 用于当前无法取得有效 registry read 的状态，不把未知算匹配。`configuration_checked_at` 是 required nullable UTC timestamp：有可靠比较时给出比较时间，unknown 时为 null；不提供旧值、新值、字段名清单、逐 Provider diff、env 名、auth path/provider selector 或 source fingerprint。

- **有效 TOML + 健康已完成 registry + projection 相等**：Core 可启动；registry 标为 shadow，提示“导入相关配置一致，影子记录不是运行配置来源”。
- **有效 TOML + 健康已完成 registry + projection 不等**：Core 可启动；V1 使用本次加载的 TOML，registry 原样保留，显示 `drifted` 及“影子记录与当前加载配置不同；不作为当前配置”的警告。无自动覆盖、同步、删除重建或重新导入。
- **TOML 无效/缺失/读取失败**：沿用 config 拒绝，不借 registry 兜底启动；不是可忽略 drift。
- **启动时发现 registry 损坏、migration/import/partial/integrity 错误**：依 D2 监听前 fail-closed；不是普通 `drifted`，不借有效 TOML 兜底。启动成功后的 registry 读取/完整性失败按第 8.2 节标 unavailable，不将其伪报为配置 drift。

drift 提示不改变 V1 pinning：仅 schedule 变化不会改已有 binding；若当前 TOML 改了被绑定 target 的关键 fingerprint（例如 credential reference），既有 V1 仍可拒绝该请求为 bound-target-changed，而不是悄悄迁移、fallback 或由 shadow records 恢复旧配置。有效 TOML 不等于每个已有 binding 都可继续 dispatch。

## 8. 显式 redacted read contract、容量与兼容

### 8.1 DTO 与观察状态

扩展现有 snapshot，不序列化 domain/store structs。OpenAPI 定义 authored contract，Go DTO、`dtoSchemas`、生成 TS、decoder/state clone/freeze 同步匹配。新增 required `registry` envelope 与 `core_build`（version/commit 的 bounded 非 secret 构建身份）；`APIVersion` 和 `/api/v1/snapshot`、`/api/v1/events` 保留 1，不改变现有字段语义。

`registry` 固定 `role=shadow`，包含 `state=ready/unavailable`、第 7 节的有限配置匹配状态/时间，以及下列显式、稳定 ID 排序的 complete arrays：

| DTO | 公开字段白名单 |
|---|---|
| ProviderSummary | ID、display name、adapter kind、enabled、active Credential 的观察 state、Offering count |
| CredentialSummary | ID、Provider ID、kind、enabled、观察 state、nullable checked time |
| ModelSummary | ID、display name、family/version、enabled、Offering count |
| OfferingSummary | ID、Provider ID、Model ID、实际 upstream model ID、wire profile、verification、enabled |
| EndpointSummary | ID、display name、public alias、mode、nullable active Offering ID、route generation、enabled |

新 DTO 不含 BaseURL、EnvName、AuthFile、AuthProviderID、ManagedSecretRelPath、metadata label/notes、bootstrap fingerprint、secret value 或 raw error。registry Provider ID 是稳定业务 ID，不是 OpenCode auth provider selector。原 V1 Settings 的 config path / OpenRouter `provider_slug` 仍是已有合同字段；不能把它们误当 Credential auth path/selector，也不能将 Credential references 塞入这些旧字段逃过 redaction。

Credential 观察不是 availability promise：导入显示 `not_checked` / checked time null；`unknown` 表示没有可信观察。Slice 1 registry 不额外 resolve、不借 enabled/ref 存在判定 available，不把 V1 target 最新观察无条件移植到可能已漂移的 shadow Credential。原 V1 Settings 可继续显示其真实 process-local `locally_available/unavailable` observation，且 locally available 仍不代表上游鉴权验证成功。新增 registry 当前没有 observation 更新路径，不能显示假 checked time。

nullable unknown 值不填零；generation 使用正十进制 string 表达 domain int64，避免 JS 精度损失。快照的缓存、1 Hz producer、deep copy/freeze、epoch/sequence、REST/SSE 同一 serializer、连接 stale 规则继续适用；control handler 不查询 DB，CLI/TUI 不打开 DB。

### 8.2 完整性与 512 KiB 上限

Slice 1 registry object caps 为最多 **2/2/1/2/1**，公开字符串按第 3 节上限；这是本发行版 shadow read 的资源边界，不是 lifetime 导入判据。新管理 slice 必须在增加规模前重新证明容量预算并调整 caps，不能将超过旧 cap 解释为 partial。

所有 registry rows 都读取、验证并展示，**没有 registry truncation、分页或 silently dropping Endpoint**。超 cap / 超字符串上限返回稳定 `registry_capacity` / validation 类错误，启动时拒绝；单个 `default` 必须完整保留。已有 session/request 列表继续使用原来带 flags 的 100/50 cap，不削弱或伪造 retained totals。

合并后的完整 JSON（包含最坏合法 Unicode 转义、原有列表、registry、构建字段）必须不超过现有 **512 KiB**。验收需实测边界，而不是把“五类对象很少”当证据。全 JSON 超限沿用安全 snapshot error，SSE 不发半帧，客户端报不可用；不得截字符串、删 Endpoint、删除新 required section 或缩短已有列表以假装成功。

启动初次 registry 校验/read 失败依 D2 拒绝。启动成功后，任何运行期 registry 读取或读取中发现的完整性失败（包括 timeout 和 durable integrity failure），均只按现有 snapshot 失败边界发布形状完整的 unavailable envelope：`registry.state=unavailable`、arrays 空、`configuration_match=unknown`、checked time null；客户端仅可将上次有效 registry 数据作为 stale/unavailable 历史信息展示，不能继续当作当前 ready 真实数据，也不能把失败的空数组解释为“没有 records”。

该失败只影响快照状态，不新增主动完整性监控、停止 admission、drain、自动退出/重启 Core，或借快照失败 latch 新的 admission 控制；保持既有 V1 runtime lifecycle 及其原有故障处理。不重建、不 sync、不切换路由，下一次启动仍完整验证并依 D2 在监听前 fail-closed。**这是删除先前超出范围的运行期自动退出要求，不是允许绕过 D2 降级启动，也不追加故障决策或阻塞只读阶段。**

### 8.3 同发行版兼容承诺

保证范围只含同一发行版、同一 version/commit 构建身份的 CLI/TUI/Core，且 API major 匹配。Core/CLI 已有 `Version/Commit` 构建元数据；TUI 当前打包链尚未注入同样身份，Slice 1 后续计划必须包含最小的同源身份传递和打包验证，不能假称现有 TUI 已能核对发行版。OS/arch 或 BuildDate 不作为发行版 mismatch 原因。

- match：验证身份及本发行版全部 required fields 后正常工作；UI 可显示同发行版提示。
- version/commit 或 API major mismatch：CLI 返回 unavailable 和“请使用同发行版 CLI/TUI/Core”；TUI 进入 incompatible，显示兼容提示并停止盲目重试，不把旧 snapshot 当成当前数据。
- 旧 Core 缺 `core_build` / `registry`：新客户端提示不兼容、升级整套发行版；不合成空 registry，不接入旧合同 decoder，也不将兼容缺字段当普通网络故障无限重试。
- `dev/none/unknown` 等未注入身份：仅本地开发/test fixture 可标“构建身份未核验”，不声明同发行版保证；发布包缺有效身份不得宣称兼容验收通过。
- **unknown additive 字段继续忽略**，包括嵌套未知字段；known required/type/nullability/enum/数字仍严格校验。生产端只输出白名单，client 的未知字段容忍不是允许 producer 输出 secret。

old TUI 当前忽略未知字段的行为保留，但不承诺任何混用组合可工作；尤其不保证 new TUI → old Core。新增 required fields 在本发行版严格要求，不做多版本适配、能力协商、dual decoder 或自动降级。仅写“保证同发行版”而没有 identity/缺字段明确提示不满足 D4。

## 9. Slice 1 CLI/TUI 表面

新增 CLI 只读 inspection：`provider list/show`、`model list/show`、`offering list`（可按 Provider/Model 过滤）、`endpoint show default`，均支持 human / `--json`。它们复用现有 bounded、no-redirect loopback control client 与 control token，读取运行 Core 的 redacted snapshot；不 offline open/migrate/bootstrap SQLite，不要求 management token。未知 verb、缺 ID、多余参数或非法 filter 在连接前以 `ExitInput=2` 拒绝；unknown ID 同为 input 类，Core/registry unavailable 或 incompatible 以 `ExitUnavailable=3` 及不同安全提示区分，错误不回显 raw payload/reference。

每种输出都带或保留 shadow/configuration-match 上下文，不能在 filtered JSON 中丢掉漂移警告。Endpoint 输出明示 `legacy_schedule / active_offering=null / generation=1`，不把按当前时段推导的 target 冒充已选择 Offering。当前 V1 new-session target 继续来自既有 Status，与 registry 摘要分开展示。

TUI 最小变化：

- Overview 增加 `default`、public alias、legacy/read-only/shadow、generation 与 match/drift 警告；Provider/Model 选择显示“无 manual selection”，不虚构单一 current route。保留原当前 new-session target、已有 pinned-session 分布与 usage。
- Providers 只读页显示 adapter/enabled/credential observation/Offering count；Models 只读页按 canonical Model 展示 Provider Offerings、实际 upstream IDs、profile 和 verification。无独立 Endpoint 管理页。
- 无 add/edit/delete/switch/secret entry 或管理快捷键；不做通用 table framework。沿用现有 viewport、sanitize/wide-character、键盘导航和 stale/disconnect 状态；小终端滚动可见，重要 shadow/drift/incompatible 提示不被新内容永久遮蔽。
- 不把 shadow records 写回 config 或运行状态；不从本地 env/auth file 补充 credential availability。无 control token 时沿用认证提示，退出 TUI 不改变 Core 生命周期。

## 10. 升级、恢复与降级的真实边界

新 binary 可打开 fresh DB 或合法 v1 DB并前向迁移到 002；升级前须有一致的、可恢复 v1 备份及停机恢复流程，验收证明而非口头承诺 rollback-safe。

迁移 002 内失败的 rollback 是事务回到 v1；bootstrap 数据事务失败的 rollback 是保持已完成 schema 002、五表仍全空，或保留导入前已有数据，Core 不监听。二者不同，不能承诺任意失败都自动退回旧 DB version。

**旧 binary 的 latest=001，打开成功迁移的 002 会返回 `store_schema_too_new`，不能直接运行**。不改 old binary、不提供自动 down migration、不删除 registry 表/ledger 伪装 v1。若确需旧 binary，须在完全停机后按已验证流程恢复升级前一致 v1 DB/sidecars/相关状态；恢复会舍弃备份之后记录，需要明确告知并取得恢复授权，不自动执行。

未来切回 `legacy_schedule` 是**新 binary 内的 routing policy rollback**，不删除 registry/secret files，不迁移现有 session，不等于 binary/DB downgrade，且旧 manual bindings仍按其冻结身份处理。保留 legacy 代码不构成任意版本可随意互开 DB 的保证。

## 11. 整体分阶段与后续安全闸门

各 slice 都有独立书面设计/计划审阅、实施授权、验收 stop gate；不能因为 master roadmap 存在而连续实施。能力依次经历 internal → read-only → managed → selectable → 显式 active → interactive → 是否 default 的用户决定，不因后续代码存在而跳级。以下是能力边界和前置安全条件，不是当前未决实现或逐任务步骤。

| Slice | 用户结果与 runtime | 开放前闸门 |
|---|---|---|
| 0 — 基线固定 | canonical main 已按 D1 选定；不再合并分支；保留历史内容 | 实施前记录 exact SHA/工作区并运行当前基线验证；本次产品验证未运行 |
| 1 — Shadow/read-only | 第 3–9 节；V1 runtime 不用 registry 选路 | migration/import/drift/redaction/compatibility/capacity 与完整 V1 回归证明，用户审阅只读对象和 UI |
| 2 — Provider/Credential 管理 | CLI 管理非 secret metadata 与 private-file credential；runtime 仍 V1 | 独立 management token、secret file/DB 故障恢复、引用/生命周期保护、CLI secret UX 验收 |
| 3 — Model/Offering 管理 | 合法配对、built-in/profile 验证；runtime 仍 V1 | 同模型跨 Provider 表示正确；未验证/unsupported Offering 不可激活；新增 upstream flow 单独明确批准 |
| 4 — CLI manual Endpoint | 显式 activation、原子 switch、只影响新 session；保留 legacy policy rollback | 关键 route-field pinning、CAS/new-binding 线性化、身份增量 migration、single-dispatch/fallback 回归与获批 bounded pilot |
| 5 — TUI management | 消费已验证的同一 management API | 只读 token 无写权、generation conflict/refetch、确认 new-session-only、小终端/secret 输入安全验收 |
| 6 — Pilot/default 决定 | 记录实际能力与兼容；决定新安装是否默认 manual | 用户 sign-off；既有安装不静默换模式，live 使用另获授权 |

### 11.1 管理认证与 secret file/DB 恢复（Slice 2 前）

既有 control token 永远只读；任何 live write 先建立独立 management bearer token，不能复用 data/control/HMAC secret、不能靠新增 CLI verb 绕过认证。保持 loopback/Host/Origin/no-redirect、bounded strict request schema、safe error/no-secret response；运行中的 Core 是 registry 唯一 writer。数据/control/management token 的跨用途认证全部拒绝。

managed_local 复用现有跨平台 private directory/file owner、symlink、ACL/permission boundary；只声明 filesystem/ACL 隔离，**不声明 encrypted at rest**，不自研 encryption/keychain 抽象。secret 通过 stdin 或后来获批的 masked field 输入，不走普通 positional argv，不进入 read state/log/evidence。支持 env/opencode 且没有 source fallback。

文件与 SQLite 不是同一 ACID resource。set/replace/delete 开放前须证明：先产生完整、安全、持久且有独立 reference 的新文件，DB 只原子切换 reference；DB 失败不会损坏旧引用/旧 secret；crash/restart 时只使用完整已提交 reference，缺失/权限错误 fail-closed，不复活旧 credential 或串 Provider；孤儿新文件及旧文件清理由明确、可验证恢复规则处理，不能删仍被 binding/reference 使用的文件。不引入通用分布式事务。disk-full/rename/fsync/DB commit failure 与各 crash 边界必须有演练；闸门未过不得开放 secret 管理。

### 11.2 关键 route fields 与 pinning（相关管理开放前）

保护不止 delete/disable：Provider base URL/adapter/active Credential ID、Credential kind/reference/内容替换、Offering Provider/Model/upstream ID/profile/privacy policy，以及任何会影响解析身份的 enabled/state 都可能改变既有 binding 的目的地或凭据。保守 MVP 在存在非过期或 in-flight binding 时拒绝这些破坏性变更；要更换则创建新 ID/Offering 给新 session 使用，旧 identity 及所需 reference 保留至绑定安全到期。不允许在同一个 Offering ID 下换上游，让 pinned session 被暗中迁移。

display-only 字段可变，但不改变 routing identity。生命周期判断同时考虑 durable activity 与 in-flight 状态，不能仅凭旧 snapshot 判定“无使用”。Slice 2–3 即使仍 legacy routing，也必须保护被 V1 bindings 使用的关联目标；不以“registry 尚未 active”为由提前解除该安全要求。

### 11.3 CAS 与新 session 绑定线性化（Slice 4 前）

未来 switch 输入 Endpoint、desired Offering、expected generation；同一 store transaction 验证 Endpoint/Offering/Provider/Model/Credential ownership/enabled、adapter/profile 及 usable 条件，更新 selection 并递增 generation。失败、stale CAS、相同 selection 的 no-op 均不产生部分变化；no-op 不增加 generation。

switch 与**首次新 session binding commit**必须共享清晰的线性化顺序：新 binding 原子读取/验证 route generation 和完整身份并持久化，不能先从缓存选 A、switch B 成功后再提交声称是新 generation 的 A。并发跨界请求可按提交顺序属于任一侧，但 switch 成功返回后才开始创建的 binding 必须看到新 generation。外部 Credential IO 不放进长 SQL 事务；提交前 revalidate identity/generation，不一致返回安全 conflict、不以自动 fallback 重新选择付费目标。

binding 冻结 Offering、route generation 和足够的 route identity/reference，已有 binding 不重新读 Endpoint active selection；仅 resolve 自己冻结所属 Provider 的 Credential。数据身份字段使用新的所属 migration，历史 V1 null/legacy/unknown 不猜测补齐。single-dispatch/no-retry、stream/tool/reasoning/cancel/recovery、跨重启 pinning 全部通过后才显式 activation。TUI 后续用同一 CAS API，冲突显示并刷新，不覆盖更新值。

## 12. 验证设计与验收证据（全部待运行）

本节定义验收 oracle，不规定逐任务编码顺序。每项记录 exact SHA、环境、实际命令/退出码、结果和未运行项；原历史 evidence 只保留引用，不借用为新 Slice PASS。

| 验证主题 | 必须证明的具体结果 | 当前状态 |
|---|---|---|
| domain/dependency | slug/string/kind/profile/mode/timestamp 边界拒绝；metadata 无 secret-value surface；domain 不 import store/app/control/TUI；managed_local resolve unsupported | NOT_RUN |
| fresh / v1 upgrade / reopen | fresh 001→002；真实 v1 fixture 有 binding/request 行，升级后旧 columns/rows/checksum 不变；close/reopen/再次启动不重复 migration/import | NOT_RUN |
| migration rollback | 在 002 DDL 中段、约束/surface 验证、ledger 写入、commit failure 注入；v1 schema/ledger/原行不变，无 partial registry 表；失败不提前转 WAL；fresh 的 001 成功与 002 失败分别记录 | NOT_RUN |
| guards / version | 001/002 surface 精确检查；多/少/改 table/column/index/unique/FK、checksum/ledger、too-new 拒绝；旧 binary 开 002 返回 `store_schema_too_new`，无 DB/sidecar 破坏 | NOT_RUN |
| reference integrity | 跨 Provider active Credential 拒绝；Offering 无 Provider/Model、Endpoint 无 Offering 拒绝；legacy active null / manual active required；循环引用合法插入及失败整笔回滚；每类连接 FK 设置确证 | NOT_RUN |
| import / idempotency / partial | 精确 seed 2/2/1/2/1 和来源 IDs；resolver/env-value/auth-read/Stat/network seam 若调用就失败；不同 clock 二次调用及 reopen 不写；各插入/marker/取消处 rollback；单 Provider、无 marker Endpoint、半 marker、无效 graph 均拒绝而非补齐 | NOT_RUN |
| completed 后合法状态 | 使用完成凭据及合法 managed-state fixtures，改变 display/合法引用或扩展集合不会误分类 partial，不覆盖、不刷新 provenance；规模超当前 cap 明确 capacity 而非 partial；不要求未授权管理 API 存在 | NOT_RUN |
| drift 与启动失败 | 有效 credential-ref/calendar/policy 等变化显示 drift、registry 五表行/provenance 不写且 V1 使用当前加载 cfg（不要求整个 DB 在原有 recovery/request 维护下字节不变）；仅注释/顺序/price display/listener 改动不触发 projection drift；仅 secret value 变化不读不比较；无效 config、registry/migration/partial/import 故障在两个 listen seam 调用前退出并释放 lock/store | NOT_RUN |
| redaction / errors | 合成 secret-value、env-name、auth-path、auth-provider-selector、managed-path sentinel：secret 不在 DB/WAL；references 仅在 metadata，不在整个快照/CLI/TUI/log/error/evidence；无 raw SQL/upstream/body 反射，内部 drift fingerprint 不公开 | NOT_RUN |
| snapshot / limits | complete sorted DTO、clone/freeze 不共享 mutable memory、nullable 不变零、unavailable 不冒称空库；最大合法 counts/Unicode/旧 100/50 列表下 JSON ≤512 KiB；cap/字符串/whole-size 超限安全拒绝、不丢 Endpoint、不发半 SSE 帧 | NOT_RUN |
| compatibility / contract | OpenAPI↔Go↔dtoSchemas↔generated TS zero diff；同发行版身份 match 正常；version/commit/API mismatch 及旧 Core 缺新 section 明确 incompatible、无盲重试；unknown additive 容忍；已知字段错误拒绝；未注入 build 不冒称 match | NOT_RUN |
| CLI/TUI | human/JSON 全部有 shadow/drift 上下文；无写 verbs/HTTP mutation；Overview 最小摘要 + Providers/Models；80×24、较小 60×16 viewport、wide chars/键盘/滚动/Settings/Sessions/search/quit、disconnect/stale 保留；无 Endpoint 管理及 secret 输入 | NOT_RUN |
| V1 回归 | 两 fake upstream、固定 peak/off-peak clock：新 session target 同既有行为；跨 band 与 restart 的旧 session pinning、fingerprint-change refusal、24h expiry；每请求选中 upstream 1 次，另一方 0 次，selected failure 无 fallback；stream/tool/reasoning/cancel/completion/recovery 无回归 | NOT_RUN |
| 运行期 registry 失败边界 | timeout、读取错误及读取中发现的完整性失败均标 registry unavailable，match unknown / checked time null，不发布当前 ready registry 数据；旧 registry 信息只可作为 stale/unavailable 历史展示；不重建/sync/切路由，不新增主动监控、停 admission/drain/自动停 Core，既有 V1 runtime lifecycle 不变；下一次启动仍完整验证并在监听前 fail-closed | NOT_RUN |

真实现有验证入口（均未在本次文档任务执行）：

```text
go run ./scripts/verify fast
go run ./scripts/verify integration
go run ./scripts/verify race
go run ./scripts/verify platform
go test ./internal/store ./internal/app ./internal/control -count=1
CGO_ENABLED=0 go test ./internal/store -count=1
```

fast 实际运行 internal Go tests 与 `bun test --preload @opentui/solid/preload apps/tui`，且要求锁定 Bun 1.3.14；race 要求本地支持的 toolchain。platform 的 native TUI artifact 缺失会单列 NOT_RUN，不能从 Go PASS 推导 native package PASS。全 suite 不能用少量新测试替代。

上列 CGO-disabled store 测试是直接 package invocation；fresh/v1/reopen drills 必须由真实 store tests/fixtures 覆盖，仓库**没有名为 reopen 的现成命令**。OpenAPI 更新后使用已有 `go test ./internal/control -update-schema` 生成声明，这是未来实施时会写 generated 文件的操作，本次不运行。

仓库无现成 scoped typecheck，也无 package.json typecheck script；现有 root `tsconfig.json` 包含 scripts 和 TUI。后续计划可用已安装锁定 TypeScript 的直接 `./node_modules/.bin/tsc --noEmit --project tsconfig.json` 检查完整范围，并如实区分 baseline 与新增 errors，不宣称它是已有 scoped 验证或保证全绿，不通过放宽/排除现有类型检查制造 PASS。native packaging、vet/build 及不同平台证据按实际入口/产物另记；不可声称 verify fast 自动覆盖这些。普通验收只用离线 synthetic upstream；不执行 live probe，live/pilot 需单独授权。

## 13. 非目标、成功标准与审阅状态

本里程碑不包含自动 model discovery/`/models` sync、quota/balance/price/latency/health routing、weighted/round-robin、retry/fallback、key pool/rotation、mid-session migration/unbinding、多账户、remote/Web control、cloud sync、plugin marketplace 或新的 audit/verifier 项目。保留 legacy schedule 不意味着开发更多峰谷功能。

Slice 1 成功标准是：deterministic、原子、无 upstream secret 读取的 shadow import；完整 redacted 同发行版只读 CLI/TUI；drift 解释准确；启动 registry 故障在监听前 fail-closed；运行期 registry 失败只按现有 snapshot 边界标 unavailable/stale、不冒称 ready；V1 paid-request path 不接 registry、pinning/single-dispatch/runtime lifecycle 不变，并有实际离线验收证据。它不是完整 modular MVP。

完整 MVP 还需要后续获批的 management、manual Endpoint switch、new-session-only pinning、TUI 安全管理及 bounded pilot；Harness 仍用单一稳定入口，所有 secret/route 安全闸门过关，不依赖任何非目标 policy 才能宣称完成。

### 13.1 批准记录

| 项目 | 当前记录 |
|---|---|
| 四项 consequential 决定 D1–D4 | 用户已批准，2026-10-04；内容见第 2.1 节 |
| 本次任务 | 用户批准 Slice 1 实施计划；执行方式 subagent-driven-development；实施 Slice 1 已授权 |
| 修订书面设计 R0.3 | 用户明确回复“批准设计”；APPROVED_FOR_PLANNING；R0.3 正文约束不变 |
| Slice 1 实施计划/执行方式 | 用户已批准计划；执行方式 subagent-driven-development |
| Slice 1 当前进度/验收 | AUTHORIZED_EXECUTED_READONLY_REVIEWED；T0–T8 与最终 P2 修复全 scope 完成，独立 SPEC/QUALITY PASS / READY、post-fix tester25/25 exit0；待用户验收，dirty 未提交、未发布。详见 evidence 与私有 final-acceptance-report.md |
| 实施、测试执行、安装、commit/merge/checkout/worktree | Slice 1 实施已授权；授权在隔离工作树/预批准临时目录内局部下载安装锁定工具链；commit/push/merge 仍未授权 |

### 13.2 修订记录与源包处理

- R0.1（源包）：2026-10-04 原 Provider/Credential/Model/Offering/Endpoint 架构、产品目的和分阶段方向保留。
- R0.2（前稿）：固定已批准 main；纠正旧合并基线；细化五表 guard/FK/循环引用、原子完成凭据、partial 与合法后续状态；明确 drift≠损坏、secret-reference redaction、fixed profiles、legacy active null、同发行版兼容/unknown additive、512 KiB 完整容量、最小 TUI 及后续安全闸门；去除 Slice 1 提前 Switch/CAS 与不可兑现的降级承诺。
- R0.3（本文件，独立 review 后范围收缩）：删除未获 D2 批准的运行期 registry 故障自动停 admission/drain/退出 Core 及主动完整性监控要求；统一为现有 snapshot unavailable/stale 边界，保持 V1 runtime lifecycle，下一次启动仍监听前 fail-closed；同步验收、成功标准和范围说明，不引入新降级启动或额外故障决策。基线段删除不同比较对象的提交计数，仅保留 canonical 相关事实。

已完整读取源包 `README.md`、`REPOSITORY_BASELINE.md`、原同名 spec、`2026-10-04-modular-provider-model-endpoint-master-plan.md`、`2026-10-04-registry-readonly-slice-plan.md`、`2026-10-04-design-review-checklist.md`。源包位于 `model-router-modular-foundation-package` 临时目录，仅作为修订来源，本次不修改或安装该包。

原 master / readonly 计划与 review checklist **需要在书面设计获批后刷新**：去掉 repository convergence merge、Slice 1 Switch/CAS/公共管理 CRUD/Endpoint 管理页/unknown-field 拒绝；补齐本设计的 schema guard、FK/原子完成判据、drift、仅限监听前的 D2 fail-closed、运行期现有 snapshot 失败边界、兼容构建身份、真实验证入口和 NOT_RUN 边界，不夹带主动完整性监控或自动停 Core 策略。它们不能直接作为可执行计划，本段也不构成刷新计划或实施授权。

本稿的文档自查覆盖：D1–D4 一致落实、drift 与故障分离、启动 fail-closed 与运行期 snapshot unavailable/stale 边界分离、V1 runtime lifecycle 不扩张、secret bytes 与敏感 references 分离、幂等不修复 partial/不覆写合法 managed state、兼容承诺可验证、Slice 1 不提前管理/选路。R0.3 已通过用户书面审阅；批准不替代实际验证。Slice 1 计划批准、实施和独立 post-fix 验证现已完成，实际结果及限制见 evidence；下一关口是用户验收及是否另授权 commit/merge/PR。Slice 2 设计与实施仍需另授权；不改本文批准规范，不宣称完整 modular MVP 或 release PASS。
