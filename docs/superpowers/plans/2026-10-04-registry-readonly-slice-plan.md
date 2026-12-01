# Registry Foundation / Read-Only Slice 1 实施计划

> 授权时点补记：执行摘要是验证时的未提交候选记录；用户后续已授权提交并合并到 main，具体 SHA 以 Git 历史/集成回执为准。本次任务仅提交功能分支，合并由下一独立任务执行；push/PR/release 未授权。原批准规范、条件 commit gates 与历史 checklist 不改，下文未授权/未提交措辞保留原记录时点。

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在现有 V1 Router 旁增加确定性、无 upstream secret 读取的五类 shadow registry，以及脱敏的同发行版 CLI/TUI 只读 inspection，不改变请求选路或 Core runtime lifecycle。

**Architecture:** 五类纯 domain records → additive SQLite 002 → instance lock 下专用 bootstrap transaction → app 构建缓存的显式 redacted DTO → 现有 control GET/REST/SSE → CLI/TUI。TOML 仍是 V1 routing 来源，registry 只显示；启动故障监听前 fail-closed，运行期 registry 失败只影响 snapshot unavailable/stale。构建链从同一 Version/Commit 注入 Core、CLI 与 TUI，不加入多版本 adapter。

**Tech Stack:** Go module `local-llm-router`（`go 1.25.0`）、modernc SQLite `v1.59.0`、go-toml/v2 `v2.2.4`；Bun `1.3.14`、OpenTUI core/solid `0.5.11`、Solid `1.9.15`、TypeScript `5.9.2`、`@types/bun 1.2.20`；现有 OpenAPI 3.1/Go DTO/TS generator。不新增依赖。

**Spec:** `docs/superpowers/specs/2026-10-04-modular-provider-model-endpoint-design.md`，用户已批准 **R0.3**；本计划只覆盖执行前基线闸门和 **Slice 1**。

**Status:** **APPROVED — AUTHORIZED_EXECUTED_READONLY_REVIEWED (Slice 1)**。执行方式 **subagent-driven-development**。R0.3 与计划批准及局部锁定工具链安装授权不变。T0–T8 与最终修复全 scope 已完成，独立 SPEC/QUALITY PASS、post-fix tester 25 commands 全部 exit 0；待用户验收，不代表发布或 clean worktree。下文 Expected/任务条款保持批准版本，不以改勾选冒充全部首次 RED 或执行 conditional commit；commit/stage/push/merge/PR 未授权，commit gates 均 SKIP。

### 当前执行进度摘要（不修改批准任务条款）

| 完成范围 | 对应执行报告（私有 `.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/`） |
|---|---|
| T0 基线、types/probe 修复 | `task-0-report.md`、`task-0-dependency-fix-report.md`、`task-0-probe-fix-report.md` |
| T1 domain | `scratch/task-1-report.md` |
| T2 schema/store | `task-2-report.md` |
| T3 bootstrap/drift | `task-3-report.md` |
| T4 脱敏只读 contract | `scratch/task-4-report.md` |
| T5 同构建身份 | `task-5-report.md`、`task-5-validation.md` |
| T6 只读 CLI | `task-6-report.md` |
| T7 只读 TUI | `task-7-report.md` |
| T8 regression/native/recovery 与最终修复 | `task-8-report.md`、`scratch/final-fix-report.md` |

全 scope 完成，待用户验收。最终 reviewer `ses_ef7425d07ffeqvsoNYQe5JygK4`：五表 strict enabled P2 ADDRESSED、无新 material、SPEC PASS / QUALITY PASS / READY（controller/user 提供的未落文件结论，见 `final-acceptance-report.md`）。Tester `ses_ef7425cfcffeoFfD3CkH64B6Lk`：`final-validation-after-fix-report.md/json` 与 receipts 为真实 post-fix 25 commands 全 0、Bun225/0。当前公开摘要见 `docs/evidence/modular-foundation/final-handoff.md`；原 pre-fix 历史、SKIP/NOT_RUN、TDD characterization/partial deviations 均保留。后续仅用户决定是否授权 commit/merge/PR；Slice 2 设计/实施另授权，未发布。

## Global Constraints

- canonical product base 固定 `main@990f20a443da3a0f30b69d739aa122fa3bfd11ee`；不安排 PR #3/#4/#5 再合并，不拿 integration 历史 ref 当执行基线。
- 先获计划批准、明确实施授权及执行方式，再按 using-git-worktrees skill 确认隔离 workspace；本次不创建 worktree、不 checkout、不安装、不跑产品命令。
- 保留既有代码、tests/evidence/Hard-Audit；不进入 `tools/hard-audit-v3-go` 的独立 module，不执行 live/audit，不 push/merge。
- `001_initial.sql` 字节/checksum、binding/request columns 和历史 rows 不变；002 仅五表：`providers / credential_metadata / models / offerings / endpoints`。
- domain 不 import store/app/control/TUI；metadata 只有 reference，无 secret-value/header/blob；env/opencode 继续可用；managed_local 只识别 metadata，Resolve 仍 unsupported。
- 仅现有 `go-deepseek-v1 / openrouter-deepseek-v1`；分类 `opencode_zen` 表示现有 Go URL，不扩大 Zen 流量；保留实际 upstream IDs，不能换成泛称模型。
- 初次 import 精确 2/2/1/2/1；固定 IDs 见 Task 3；`default / deepseek-auto / legacy_schedule / active_offering=null / generation=1`，绝不虚构单一 current route。
- PK/unique/FK/ownership、version-aware 完整 schema surface、迁移连接及每个写连接 FK、DDL/surface/ledger 事务全部成立；拒绝 partial，不补齐或重建。
- bootstrap 完成 marker 与数据同事务；完成后零写入，不用永久 seed 数量/当前 TOML 等同判据覆盖合法 managed state。
- drift 只比较 typed 有效非 secret import projection；不 resolve、不读 env value、不读/Stat auth file、不 DNS/Prepare/dispatch；references 和 fingerprint 私存，不公开差异。
- **D2 只限启动监听前 fail-closed**；运行期任何 registry read/integrity failure 只标 snapshot unavailable/stale，不新增监控、admission latch、drain、自动停/重启 Core，不 sync/重建/换路；下一启动仍完整验证。
- 显式 DTO 白名单；unknown/not_checked 不能叫 available；generation 正十进制 string；所有 arrays 非 null、稳定排序。
- registry caps **2/2/1/2/1**，complete JSON **512 KiB**，不删 Endpoint、不截字符串/registry、不缩短旧 100/50 列表伪造成功。
- 仅同发行版 CLI/TUI/Core 保证；API major 保留 1；新客户端缺 core_build/registry 或身份不匹配明确 incompatible、停止盲重连；unknown additive 字段仍忽略。
- CLI 只读取 Core redacted snapshot，不打开 DB；唯一 auth secret 是短生命周期 control token，不读取或输出 data/HMAC/upstream key bytes。
- TUI 只有最小 Overview 摘要和 Providers/Models 只读页；无 Endpoint 管理页、写 action、secret entry、Switch/CAS、manual resolver、secret backend 或新 upstream flow。
- 每请求至多一次 upstream dispatch，无 retry/fallback；V1 pinning、旧 fingerprint refusal、expiry、stream/tool/reasoning/cancel/recovery 原有测试不弱化。
- 所有 commit 步骤均为 **另获用户明确授权才可进行，否则 SKIP**；不提供或执行自动 commit/push/merge。staging 文档不等于 git clean。
- 任一安全/并发/容量条件无法满足时停止该 bounded task，报告证据；不得静默改 R0.3 或降低验收。

## Review Focus

1. **RF1 — 历史 DB 被升级/拒绝时损坏：** malformed v1、002 中段/ledger/commit 失败、too-new 都不得误提交或破坏 preflight 源文件/sidecars；Task 2、8。
2. **RF2 — partial 被误修复或合法 managed state 被误判：** 完成 marker 是原子历史事实，初次精确 seed 与 reopen/lifecycle 判据分离；Task 3。
3. **RF3 — credential-ref drift 被当 current、无效比较或泄密：** 有效引用/OR provider policy变化提示drift，Go profile忽略的合法policy字段（包括paired prices）不产生drift，secret value不比较；全输出不泄漏env/path/auth selector/fingerprint；Task 3、4、6、7。
4. **RF4 — API major 同为 1 但发行版/新字段不匹配：** 新 TUI 读旧 Core 不无限 reconnect，packaged TUI 身份必须来自同一 build 参数；Task 4、5、6。
5. **RF5 — registry 读失败、最大合法快照或小终端造成假 ready：** unavailable 不冒称空库/当前值，Core 不被新策略停止，512 KiB 和 60×16 不靠丢数据/隐藏警告达标；Task 4、7、8。

---

## 只读事实、执行依赖及 Files 责任地图

### 本次核对事实

- HEAD/main 精确为 canonical SHA；写计划前唯一 untracked 是批准 spec，tracked diff 为空。计划写完会有两个预期文档 delta，不能记录成 clean。
- `Store.Open(path string) (*Store,error)` 有 non-mutating 副本 preflight；`validatePreflightSnapshot` 当前只校验 latest surface，v1→002 必须补 version-aware 校验。
- `applyMigration(ctx,m)` 当前仅 SQL + ledger transaction，surface 校验在 commit 后；Task 2 将校验移入同一 tx，不能持 tx 再通过单连接 `s.db` 查询造成 deadlock。
- `serveRuntime.run` 在 AcquireLock / store.Open 后、RecoverInterrupted 前接 bootstrap；在第一个 `r.listen` 前完成。已有 listen/newDispatcher/newProducer seams 可复用。
- `NewSnapshotProducer(cfg,path,st,d,q)`、`Latest`、`generate`、`publishUnavailable` 已存在；handler 只读取缓存。现有 read failure 只反映 snapshot，不 latch queue。
- OpenAPI 文件是 JSON；`dtoSchemas` 精确映射当前 11 个 components；`go test ./internal/control -update-schema` 是真实生成入口。
- TUI 当前 decoder 忽略 unknown；controller 的 ApiVersionError 会停止 retry；`Screen` 仅 Overview/Sessions/Settings。低于 80×24 当前只显示 resize 提示，Task 7 要改变这一只读布局行为。
- `scripts/build/main.go` 的 Core 已注入 app.Version/Commit，`buildTUI` 尚未传递它们；`scripts/build-tui.ts` 的 Bun.build 尚无 identity define。不是现有能力。
- build/package 仅允许 matching native host；支持 darwin/arm64、linux/amd64 glibc、windows/amd64。`scripts/smoke/package-smoke.sh/.ps1` 是现成 runtime-stripped package smoke。
- 已只读核对package/main.go、pkgbuild/manifest.go与TestActualPackageSmoke：`--out`接archive文件名；`--maturity NOT_RUN --tested-native --tested-os <实际OS>`可并存，native test要求tested_native而不要求maturity PASS。packager的writeArchive使用os.Create、sidecar使用os.WriteFile，**没有拒绝覆盖旧产物的行为**；T8必须使用fresh private directory/不同文件名/存在性检查，不能假称CLI防覆盖。
- 已读取go.mod/package.json/tsconfig和已安装TS manifest；声明版本见Tech Stack。上层核对普通`go version`为go1.25.0、`go env GOTOOLCHAIN`为auto，GOROOT为`$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.25.0.darwin-arm64`；此前`GOTOOLCHAIN=local go version`的1.24.5只是PATH launcher自带版本。该缓存目录/bin/go现已直接以GOTOOLCHAIN=local只读确认输出go1.25.0及相同GOROOT，**合规Go已缓存存在，并非所有本地Go缺失/不合格**。PATH上的Bun仍1.2.20，不合精确1.3.14；已安装TypeScript manifest为5.9.2。没有安装或下载。
- 已核对upstream/prepare.go的profile分支：仅OpenRouter构造providerBlock，Go删除provider字段；config仍允许Go合法paired max prices，它们不影响该profile的dispatch policy。T3只为OR projection填ProviderSlug/ZDR/MaxPromptPrice/MaxCompletionPrice，Go固定zero，不改config接受规则。
- 不安装 Context7 CLI；Bun `define: Record<string,string>` 已由安装的 bun-types 和官方 `https://bun.com/docs/bundler#define` 核对。新版网站不是目标版本已运行证据；执行仍须锁定 Bun 1.3.14。

### Files 地图（这里列的是未来获授权后的改动，不是本次写文件清单）

| Owner | Create / Modify / Test（相对 repo root 的精确路径） | 责任 |
|---|---|---|
| T0 | Create `docs/evidence/modular-foundation/baseline.md` | canonical SHA、execution SHA、预期文档 delta、工具链/原始基线结果 |
| T1 | Create `internal/provider/provider.go`, `internal/provider/provider_test.go`, `internal/model/model.go`, `internal/model/offering.go`, `internal/model/model_test.go`, `internal/model/offering_test.go`, `internal/endpoint/endpoint.go`, `internal/endpoint/endpoint_test.go`, `internal/credentials/metadata.go`, `internal/credentials/metadata_test.go`; Modify `internal/credentials/ref.go`, `internal/credentials/resolve_test.go` | closed records/纯校验、metadata kind、无 managed resolver |
| T1 | Create `internal/provider/boundary_test.go` | 对 domain imports 的 AST 检查；不加生产框架 |
| T2 | Create `internal/store/migrations/002_registry_foundation.sql`, `internal/store/schema_registry.go`, `internal/store/registry.go`, `internal/store/registry_test.go`; Modify `internal/store/migrations.go`, `internal/store/sqlite.go`, `internal/store/store_test.go`, `internal/store/dsn_test.go`, `internal/store/preflight_snapshot_test.go` | 002、严格 version-aware guard、内部 registry data/read，FK/non-mutating/upgrade/rollback |
| T3 | Create `internal/store/registry_bootstrap.go`, `internal/store/registry_bootstrap_test.go`, `internal/app/registry_bootstrap.go`, `internal/app/registry_bootstrap_test.go`; Modify `internal/app/serve.go`, `internal/app/cli_test.go` | 专用原子 seed/marker、typed projection、startup fail-closed |
| T4 | Modify `api/control.openapi.yaml`, `internal/control/dto.go`, `internal/control/control_test.go`; Create `internal/control/decode.go`, `internal/control/decode_test.go`; Modify generated `apps/tui/src/api/schema.d.ts` | redacted wire contract、Go strict-known decoder、不增 GET 路径 |
| T4 | Create `internal/app/registry_snapshot.go`, `internal/app/registry_snapshot_test.go`; Modify `internal/app/snapshot.go`, `internal/app/snapshot_test.go` | projection、容量/clone、startup read、runtime unavailable 边界 |
| T4 | Create `apps/tui/src/build-info.ts`; Modify `apps/tui/src/api/decode.ts`, `apps/tui/src/api/client.ts`, `apps/tui/src/api/events.ts`, `apps/tui/src/state/store.ts`, `apps/tui/src/state/connection.ts`, `apps/tui/src/state/connection.test.ts`, `apps/tui/src/state/test-fixtures.ts`, `apps/tui/src/app.tsx` 的 syntheticSource | TS decoder/compat、state deep copy/freeze、required-field fixtures；先声明 identity，T5 注入 |
| T5 | Modify `scripts/build/main.go`, `scripts/build-tui.ts`; Create `scripts/build/main_test.go`, `scripts/build-tui-options.ts`, `apps/tui/tests/build-identity.test.ts`; Modify `apps/tui/src/app.tsx` 的 emitSelftest、对应 `apps/tui/tests/render.test.tsx` | 从唯一 version/commit 参数注入及核验 compiled identity，保留 build/package 边界 |
| T6 | Create `internal/app/control_client.go`, `internal/app/registry_cli.go`, `internal/app/registry_cli_test.go`; Modify `internal/app/run.go`, `internal/app/cli_test.go`, `docs/quickstart.md` | status/new inspection 共用 redacted client、参数/输出/no-DB |
| T7 | Create `apps/tui/src/screens/providers.tsx`, `apps/tui/src/screens/models.tsx`; Modify `apps/tui/src/screens/overview.tsx`, `apps/tui/src/app.tsx`, `apps/tui/src/keymap.ts`, `apps/tui/src/components/status-line.tsx`, `apps/tui/tests/render.test.tsx`, `apps/tui/tests/keyboard.test.ts`, `apps/tui/tests/startup.test.ts` | 五个只读 screens 的导航、compact viewport、警告；无 Endpoint 页 |
| T8 | Create `internal/app/registry_regression_test.go`, `tests/integration/registry_readonly_test.go`, `docs/evidence/modular-foundation/slice-1-readonly-registry.md`; Modify `docs/quickstart.md` | 组合回归/恢复证据与只读 UX 文档 |

地图中每个路径都完整相对 repo root，不采用依上下文猜测的目录缩写。下面接口块是跨任务契约声明，implementation blocks是局部关键代码；不是把多个package的声明直接粘成一个Go文件。不改 go.mod/go.sum/package.json/bun.lock/tsconfig 来绕过工具链或类型错误。不新增 Endpoint write API、CRUD service 或 migration 003。

### 依赖与审阅单元

顺序 T0 → T1 → T2 → T3 → T4 → T5 → T6 → T7 → T8。每个 task 是一个可独立否决的交付单元，不按每文件拆任务。共享 wire/state 文件的任务顺序执行，避免并行写同一文件。Task 内每组测试按 RED → 确认该 oracle 失败 → minimal change → GREEN；`[no tests to run]`、工具链/网络缺失、无关基线失败均不算有效 RED。

## Task 0：执行前基线与工具链闸门（不借设计批准实施）

**Files:** 未来创建 `docs/evidence/modular-foundation/baseline.md`；不改产品。

**Interfaces:** 消费 approved spec R0.3、用户的计划批准/实施授权/执行方式；产出 baseline record，字段 `canonical_product_sha / execution_start_sha / execution_branch / approved_doc_deltas / worktree_status / toolchain / commands_results`。此 task 不产生业务 API。

- [ ] **授权/隔离检查：** 三项实施前授权齐备后才调用 using-git-worktrees skill。未齐备立即 STOP；仅写计划不能执行本 task。隔离区复制批准的 spec/plan 时保留内容与 checksum，不覆盖他人改动。
- [ ] **记录实际 refs/diff：** 在执行 workspace 用下列只读命令，execution_start_sha 取实际输出，不预填 canonical 值；允许已批准两文档为已知 dirty delta，staged 也如实记 dirty。

```text
git rev-parse HEAD
git branch --show-current
git status --short --branch
git diff --name-status
git diff --cached --name-status
git ls-files --others --exclude-standard
git diff 990f20a443da3a0f30b69d739aa122fa3bfd11ee -- internal apps api configs scripts go.mod go.sum package.json bun.lock tsconfig.json
```

最后一条须无未经批准的 product/tooling delta；若 execution HEAD 有文档后提交，记录真实 SHA 和 ancestry/diff，而非假造 git clean。不要为清理文档自动 commit、stash 或 delete。

- [ ] **RED gate：** 核对实际选中的已安装Go ≥1.25.0、Bun精确1.3.14、TS精确5.9.2。缓存的Go1.25.0可供用户选用；不要因PATH launcher在GOTOOLCHAIN=local下为1.24.5就声称合规Go不存在。若仍选该launcher则Go检查失败；选缓存binary可满足Go版本项，但当前Bun1.2.20仍使整体gate NOT_READY，未提供合规Bun路径前不运行产品命令。只使用已安装/已缓存路径，不自动下载、安装或修改全局配置；未来execution PATH/ROUTER_BUN及实际GOROOT写入证据。

用户选用该已缓存Go时，以下仅为未来执行前的版本核对示例（本次未运行产品验证）；仅临时execution环境，不用go env -w：

```bash
GO_BIN="$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.25.0.darwin-arm64/bin/go"
test -x "$GO_BIN"
GOTOOLCHAIN=local "$GO_BIN" version
GOTOOLCHAIN=local "$GO_BIN" env GOROOT
export PATH="${GO_BIN%/go}:$PATH"
export GOTOOLCHAIN=local
```

后续go及scripts/build子进程均继承显式cached binary的PATH/GOTOOLCHAIN=local，不依赖auto模式补下载。Bun1.3.14须另有已安装路径并核对，不把本示例当Bun已达标；缺缓存依赖或native资源时STOP，不安装补救。
- [ ] **GREEN baseline：** 合规环境中执行并逐条记录下列真实入口（本次全部 NOT_RUN）。失败时归为 baseline FAIL，不当新 feature RED；必需 job NOT_RUN 时不得放行。

```text
go run ./scripts/verify fast
go run ./scripts/verify integration
go run ./scripts/verify race
go run ./scripts/verify platform
go test ./... -count=1
go vet ./...
./node_modules/.bin/tsc --noEmit --project tsconfig.json
```

root Go 命令不跨入 nested Hard-Audit module；probe tests 只读 synthetic/历史 evidence，不调用 live。root TS 包含 scripts 与 TUI，没有 scoped 命令；原样保存 errors/exit code，不能删 include/加 skip/换依赖制造绿。baseline type errors 不隐瞒；T8 必须没有新增错误，仍存在的阻塞另报告，不写 PASS。

- [ ] **保存 old binary 与一致 v1 fixture：** 仍未改产品代码时，先确认dist是正确existing parent，再创建专用dist/slice-1-checks；已有同名artifact不覆盖，选新私有路径并同步证据/命令。使用 `CGO_ENABLED=0 go build -o dist/slice-1-checks/router-v1 ./cmd/router` 保存当前 V1（仅未来执行）；记录文件 SHA/版本及 build 对应 execution_start_sha。测试在私有临时目录用真实 001 + synthetic binding/request rows 建 v1 fixture，DB/sidecars 必须同停机一致状态，不拷贝用户 DB/secret。T2 给出 fixture code；T8 使用该 binary 证明旧程序拒绝 002。
- [ ] **审阅闸门：** 审阅授权、actual SHA、known dirty docs、版本 mismatch、baseline errors/NOT_RUN。基础验证未通过则 STOP T1；不存在 convergence merge 工作。
- [ ] **Commit gate：** 未另获用户明确 commit 授权则 SKIP；即使获授权也只提交经审阅的 baseline evidence，不自动提交现有 untracked 文档或任何 secret。

## Task 1：五类 closed domain records（RF3 的 metadata 边界）

**Files:** Files 地图 T1 所有文件。

**Interfaces before:** `credentials.Ref{Kind,Env,Path,ProviderID string}`；`Resolve(ctx,Ref)(string,error)` 仅 env/opencode。

**Interfaces after:** Ref/Resolve 签名与行为不变，仅新增 `KindManagedLocal="managed_local"`；以下是实际 record shapes，分属标示包，无 JSON 自动导出 contract：

```go
// internal/provider/provider.go
type ID string
type AdapterKind string
const (
    AdapterOpenCodeZen AdapterKind = "opencode_zen"
    AdapterOpenRouter AdapterKind = "openrouter"
)
type Provider struct {
    ID ID
    DisplayName string
    Adapter AdapterKind
    BaseURL string
    ActiveCredentialID *string
    Enabled bool
    CreatedAtMS int64
    UpdatedAtMS int64
}
func Validate(p Provider) error
func SupportsProfile(adapter AdapterKind, profile string) bool

// internal/model/model.go, offering.go
type ID string
type OfferingID string
type Model struct {
    ID ID
    DisplayName string
    Family string
    Version string
    Notes string
    Enabled bool
    CreatedAtMS int64
    UpdatedAtMS int64
}
type Offering struct {
    ID OfferingID
    ProviderID string
    ModelID string
    UpstreamModelID string
    WireProfile string
    Verification string
    Enabled bool
    CreatedAtMS int64
    UpdatedAtMS int64
}
func ValidateModel(m Model) error
func ValidateOffering(o Offering) error

// internal/endpoint/endpoint.go
type ID string
type Mode string
const (
    ModeLegacySchedule Mode = "legacy_schedule"
    ModeManual Mode = "manual"
)
type Endpoint struct {
    ID ID
    DisplayName string
    PublicModelAlias string
    Mode Mode
    ActiveOfferingID *string
    RouteGeneration int64
    Enabled bool
    CreatedAtMS int64
    UpdatedAtMS int64
}
func Validate(e Endpoint) error

// internal/credentials/metadata.go（已有 KindEnv/KindOpenCode 不重新定义）
type ID string
const KindManagedLocal = "managed_local" // 实际放在 ref.go 的 kind const group
type Metadata struct {
    ID ID
    ProviderID string
    Label string
    Kind string
    EnvName string
    AuthFile string
    AuthProviderID string
    ManagedSecretRelPath string
    Enabled bool
    LastState string
    LastCheckedAtMS *int64
    CreatedAtMS int64
    UpdatedAtMS int64
}
func ValidateMetadata(m Metadata) error
```

消费方：T2 store 的 typed rows、T3 seed、T4 explicit DTO。所有 cross-record 引用用 string；不让 domain import store/control 以取得 ID 类型。

- [ ] **RED：先写 table tests 与 dependency test。** 各 package 用相同 slug edge cases `"" / "A" / "a/b" / "a b" / 65 bytes / valid 64 bytes`；公开文本 256/257 UTF-8 bytes、C0/DEL/C1、invalid UTF-8；时间负值/updated<created。至少加入下面两个 oracle：

```go
// internal/provider/provider_test.go，package provider
func TestProviderClosedValidation(t *testing.T) {
    good := Provider{ID:"legacy-opencode-go", DisplayName:"OpenCode Go",
        Adapter:AdapterOpenCodeZen, BaseURL:"https://opencode.ai/zen/go/v1",
        Enabled:true, CreatedAtMS:1, UpdatedAtMS:1}
    if err := Validate(good); err != nil { t.Fatal(err) }
    for _, id := range []ID{"", "UPPER", "a/b", ID(strings.Repeat("a",65))} {
        bad := good; bad.ID = id
        if Validate(bad) == nil { t.Fatalf("accepted invalid ID %q", id) }
    }
    if SupportsProfile(AdapterOpenCodeZen,"openrouter-deepseek-v1") {
        t.Fatal("profile pairing escaped the closed set")
    }
}
// internal/credentials/resolve_test.go，package credentials
func TestManagedLocalRemainsUnsupported(t *testing.T) {
    key, err := Resolve(context.Background(), Ref{Kind:KindManagedLocal})
    var ce *Error
    if key != "" || !errors.As(err,&ce) || ce.Code != CodeTypeNotSupported {
        t.Fatal("metadata kind unexpectedly resolved a secret")
    }
}
```

boundary test 用 go/parser.ParseFile + ast.Imports 遍历四 domain 目录的 `.go` 文件（排除 tests），拒绝 module 的 `/internal/store /internal/app /internal/control` 和 TUI import；metadata 文件另外拒绝调用 Resolve/os/env/file/network。只查源码，不增加运行框架。测试名 `TestRegistryDomainImportBoundary`。

- [ ] **确认 RED：** `go test ./internal/provider ./internal/model ./internal/endpoint ./internal/credentials -count=1`。新 types/package 或 KindManagedLocal 缺失是有效 RED；工具链错误不是。
- [ ] **minimal validators：** 每 package 私有 helper，仅 stdlib，不新建 generic validation package。公开字段 Text 判据如下，slug/time 直接表达：

```go
var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
func validText(s string, required bool) bool {
    if !utf8.ValidString(s) || len(s)>256 || (required && s=="") { return false }
    for _, r := range s {
        if r<0x20 || r==0x7f || (r>=0x80 && r<=0x9f) { return false }
    }
    return true
}
func validTimes(created, updated int64) bool { return created>=0 && updated>=created }
// provider：错误只静态 code，不回显 BaseURL/reference/value。
func SupportsProfile(a AdapterKind, p string) bool {
    return (a==AdapterOpenCodeZen && p=="go-deepseek-v1") ||
        (a==AdapterOpenRouter && p=="openrouter-deepseek-v1")
}
func Validate(p Provider) error {
    u, err := url.Parse(p.BaseURL)
    if !slugRE.MatchString(string(p.ID)) || !validText(p.DisplayName,true) ||
        !validTimes(p.CreatedAtMS,p.UpdatedAtMS) ||
        (p.Adapter!=AdapterOpenCodeZen && p.Adapter!=AdapterOpenRouter) ||
        err!=nil || u.Scheme!="https" || u.Host=="" || u.User!=nil ||
        u.RawQuery!="" || u.ForceQuery || u.Fragment!="" || strings.Contains(p.BaseURL,"#") ||
        (p.ActiveCredentialID!=nil && !slugRE.MatchString(*p.ActiveCredentialID)) {
        return errors.New("provider_invalid")
    }
    return nil
}
```

HTTPS 是 registry production validator；loopback HTTP 只用于既有 upstream prepareAt/transport test seam，不开放 request-supplied URL。其余 validator 具体条件：

| 函数 | 必须拒绝的条件；统一返回静态 `<object>_invalid` |
|---|---|
| ValidateModel | ID 非 slug、required DisplayName 无效、可选 Family/Version/Notes invalidText、invalidTimes |
| ValidateOffering | ID/ProviderID/ModelID 非 slug、UpstreamModelID 空/控制字符/超256、profile 不在固定两个、verification 非三值、invalidTimes；upstream slash 合法 |
| endpoint.Validate | ID 非 slug、DisplayName/PublicModelAlias requiredText 无效、generation<1、invalidTimes、mode 未知；legacy active 非 null；manual active null 或非 slug |
| ValidateMetadata | ID/ProviderID 非 slug、Label requiredText 无效、invalidTimes、LastState 不为 unknown/not_checked、LastCheckedAtMS 非 null；kind/reference 不满足下表 |

```go
// ValidateMetadata 的 reference 分支；其他字段先按上述表检查。
validRef := false
switch m.Kind {
case KindEnv:
    validRef = m.EnvName!="" && m.AuthFile=="" && m.AuthProviderID=="" && m.ManagedSecretRelPath==""
case KindOpenCode:
    validRef = m.EnvName=="" && filepath.IsAbs(m.AuthFile) &&
        !strings.Contains(m.AuthFile,"://") && m.AuthProviderID!="" && m.ManagedSecretRelPath==""
case KindManagedLocal:
    ref := m.ManagedSecretRelPath
    validRef = m.EnvName=="" && m.AuthFile=="" && m.AuthProviderID=="" &&
        ref!="" && !path.IsAbs(ref) && !strings.Contains(ref,"\\") &&
        path.Clean(ref)==ref && ref!=".." && !strings.HasPrefix(ref,"../") && !strings.Contains(ref,":")
}
if !validRef { return errors.New("credential_metadata_invalid") }
```

reference 字段不属于 256-byte public display；env/opencode按现有typed config的reference语法持久化，不借display limit裁切auth path，也不额外扩张旧config的ref拒绝规则；只拒绝缺required/mixed kind fields。managed relative ref按上述新种类的closed规则校验。fixture用native filepath的absolute nonexistent auth path；不通过stat验证文件。Resolve不加managed分支。

- [ ] **GREEN：** 同 RED 命令，再 `go test ./internal/config ./internal/credentials ./internal/upstream -count=1`。加入 Endpoint legacy null/manual required、mutually exclusive ref、profile/verification 所有 negative cases；不减弱旧 assertions。
- [ ] **审阅：** record field/type/validator 与 Spec §3 一致，metadata 无 secret-value/任意 map，无 IO/import cycle。
- [ ] **Commit gate：** 只有另获明确授权才提交本 task 的已审阅文件，否则 SKIP。

## Task 2：002、version-aware strict guard、bounded registry read（RF1）

**Files:** Files 地图 T2。`001_initial.sql` 仅读，禁止改。

**Interfaces before:** `Open(path)(*Store,error)`、`ReadSnapshot(ctx,nowMS)(SnapshotData,error)`、Store.db/readDB、migrationFS；全部已核对。ReadSnapshot/V1 Start/Completion public signatures 不变。

**Interfaces after（T3/T4 消费）：**

```go
// internal/store/registry.go；这是内部非 redacted data，不可直接 Marshal 给客户端。
type RegistryBootstrap struct {
    Version int64
    SourceFingerprint string
    CompletedAtMS int64
}
type RegistryData struct {
    Providers []provider.Provider
    Credentials []credentials.Metadata
    Models []model.Model
    Offerings []model.Offering
    Endpoints []endpoint.Endpoint
    Bootstrap *RegistryBootstrap
}
func (s *Store) ReadRegistry(ctx context.Context) (RegistryData,error)
func validateRegistryGraph(data RegistryData) error // 不判断是否等于 seed/current TOML
func readRegistryRows(ctx context.Context, tx *sql.Tx) (RegistryData,error)
// migrations/schema 内部唯一的小 SQL query surface，支持 *sql.DB 与 *sql.Tx。
type schemaQueryer interface {
    QueryContext(context.Context,string,...any) (*sql.Rows,error)
}
func validateSchemaSurface(ctx context.Context, q schemaQueryer, version int64) error
func expectedRegistryTableSQL(name string) (string,error)
func (s *Store) applyMigration(ctx context.Context, m migration) error
func (s *Store) applyMigrationWithHook(ctx context.Context, m migration, hook func(string) error) error
```

Store stable codes 新增 `CodeRegistryPartial="registry_partial" / CodeRegistryInvalid="registry_invalid" / CodeRegistryCapacity="registry_capacity" / CodeRegistryImportFailed="registry_import_failed"`；继续使用 `store_schema_malformed / store_schema_too_new / store_schema_checksum_mismatch / store_migration_failed`。新 registry 的 driver/domain 错误转静态 code/安全 Detail，不传 raw SQL/record/ref。内部 hook 只为精确 rollback 测试，生产 applyMigration 传 nil，不暴露通用 UoW。

- [ ] **RED：fresh 八表、真实 v1 upgrade/reopen、坏旧 schema non-mutating、migration rollback。** 首个测试可在旧实现直接得到 version=1 的 assertion failure：

```go
// internal/store/registry_test.go，package store；复用已存在 helpers。
func TestRegistrySchema002Fresh(t *testing.T) {
    s := openTestStore(t,filepath.Join(t.TempDir(),"router.db"))
    var version int64
    if err:=s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err!=nil { t.Fatal(err) }
    if version!=2 { t.Fatalf("schema=%d, want 2",version) }
    want:=[]string{"credential_metadata","endpoints","models","offerings","providers","request_records","schema_migrations","session_bindings"}
    if !slices.Equal(userTableNames(t,s),want) { t.Fatal("not exactly eight tables") }
    for _, table:=range []string{"providers","credential_metadata","models","offerings","endpoints"} {
        if countRows(t,s,"SELECT COUNT(*) FROM "+table)!=0 { t.Fatal("Open unexpectedly imported data") }
    }
}
// v1 fixture：真实 embedded 001，无模拟新 schema，无全局替换 migrations。
func registryV1Fixture(t *testing.T, path string) {
    t.Helper()
    db,err:=sql.Open("sqlite",migrationDSN(path)); if err!=nil { t.Fatal(err) }
    defer db.Close()
    s:=&Store{db:db}
    if err:=s.applyMigration(context.Background(),mustMigration(1,"migrations/001_initial.sql")); err!=nil { t.Fatal(err) }
    if err:=s.Start(context.Background(),fixtureStart("v1-request","v1-session",fixtureTargetGo)); err!=nil { t.Fatal(err) }
}
```

新增测试名 `TestRegistryUpgradeV1PreservesRowsAndColumns`、`TestRegistryV1MalformedPreflightPreservesBytes`、`TestRegistryMigration002Rollback`、`TestRegistrySchemaConstraintTamperingRejected`、`TestRegistryAllWriteConnectionsFK`。v1 fixture 先捕获原 binding/request columns、ledger 001 checksum、LoadBinding/LoadRequest，再 Open/Close/Reopen 比较；002 五表空，未 import。malformed v1 分别改 table/column/index、加 view/trigger/extra column；用既有 snapshotDB/requireSameSnapshot 证明源 DB 和 sidecars 不动。

- [ ] **确认 RED：** `go test ./internal/store -run 'TestRegistry(Schema002|UpgradeV1|V1Malformed|Migration002|SchemaConstraint|AllWrite)' -count=1 -v`。确保列出的测试实际运行。
- [ ] **minimal 002 schema：** 按以下固定 columns/order 写迁移；声明约束和 timestamps，非适用 reference 存空 string；nullable 指针存 SQL NULL。

```sql
CREATE TABLE providers (
 id TEXT NOT NULL PRIMARY KEY,
 display_name TEXT NOT NULL,
 adapter TEXT NOT NULL CHECK(adapter IN ('opencode_zen','openrouter')),
 base_url TEXT NOT NULL,
 active_credential_id TEXT,
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 created_at_ms INTEGER NOT NULL CHECK(created_at_ms>=0),
 updated_at_ms INTEGER NOT NULL CHECK(updated_at_ms>=created_at_ms),
 CHECK(length(id) BETWEEN 1 AND 64),
 FOREIGN KEY(id,active_credential_id) REFERENCES credential_metadata(provider_id,id) ON UPDATE RESTRICT ON DELETE RESTRICT
);
CREATE TABLE credential_metadata (
 id TEXT NOT NULL PRIMARY KEY,
 provider_id TEXT NOT NULL,
 label TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('env','opencode','managed_local')),
 env_name TEXT NOT NULL,
 auth_file TEXT NOT NULL,
 auth_provider_id TEXT NOT NULL,
 managed_secret_rel_path TEXT NOT NULL,
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 last_state TEXT NOT NULL CHECK(last_state IN ('unknown','not_checked')),
 last_checked_at_ms INTEGER CHECK(last_checked_at_ms IS NULL),
 created_at_ms INTEGER NOT NULL CHECK(created_at_ms>=0),
 updated_at_ms INTEGER NOT NULL CHECK(updated_at_ms>=created_at_ms),
 UNIQUE(provider_id,id),
 FOREIGN KEY(provider_id) REFERENCES providers(id) ON UPDATE RESTRICT ON DELETE RESTRICT,
 CHECK((kind='env' AND env_name<>'' AND auth_file='' AND auth_provider_id='' AND managed_secret_rel_path='') OR
       (kind='opencode' AND env_name='' AND auth_file<>'' AND auth_provider_id<>'' AND managed_secret_rel_path='') OR
       (kind='managed_local' AND env_name='' AND auth_file='' AND auth_provider_id='' AND managed_secret_rel_path<>''))
);
CREATE TABLE models (
 id TEXT NOT NULL PRIMARY KEY,
 display_name TEXT NOT NULL,
 family TEXT NOT NULL,
 version TEXT NOT NULL,
 notes TEXT NOT NULL,
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 created_at_ms INTEGER NOT NULL CHECK(created_at_ms>=0),
 updated_at_ms INTEGER NOT NULL CHECK(updated_at_ms>=created_at_ms)
);
CREATE TABLE offerings (
 id TEXT NOT NULL PRIMARY KEY,
 provider_id TEXT NOT NULL,
 model_id TEXT NOT NULL,
 upstream_model_id TEXT NOT NULL,
 wire_profile TEXT NOT NULL CHECK(wire_profile IN ('go-deepseek-v1','openrouter-deepseek-v1')),
 verification TEXT NOT NULL CHECK(verification IN ('unverified','verified_offline','verified_live')),
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 created_at_ms INTEGER NOT NULL CHECK(created_at_ms>=0),
 updated_at_ms INTEGER NOT NULL CHECK(updated_at_ms>=created_at_ms),
 UNIQUE(provider_id,upstream_model_id,wire_profile),
 FOREIGN KEY(provider_id) REFERENCES providers(id) ON UPDATE RESTRICT ON DELETE RESTRICT,
 FOREIGN KEY(model_id) REFERENCES models(id) ON UPDATE RESTRICT ON DELETE RESTRICT
);
CREATE TABLE endpoints (
 id TEXT NOT NULL PRIMARY KEY,
 display_name TEXT NOT NULL,
 public_model_alias TEXT NOT NULL UNIQUE,
 mode TEXT NOT NULL CHECK(mode IN ('legacy_schedule','manual')),
 active_offering_id TEXT,
 route_generation INTEGER NOT NULL CHECK(route_generation>=1),
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 created_at_ms INTEGER NOT NULL CHECK(created_at_ms>=0),
 updated_at_ms INTEGER NOT NULL CHECK(updated_at_ms>=created_at_ms),
 bootstrap_version INTEGER,
 bootstrap_source_fingerprint TEXT,
 bootstrap_completed_at_ms INTEGER,
 CHECK((mode='legacy_schedule' AND active_offering_id IS NULL) OR (mode='manual' AND active_offering_id IS NOT NULL)),
 CHECK((bootstrap_version IS NULL AND bootstrap_source_fingerprint IS NULL AND bootstrap_completed_at_ms IS NULL) OR
       (bootstrap_version IS NOT NULL AND bootstrap_source_fingerprint IS NOT NULL AND bootstrap_completed_at_ms IS NOT NULL AND
        id='default' AND bootstrap_version=1 AND length(bootstrap_source_fingerprint)=64 AND
        bootstrap_source_fingerprint NOT GLOB '*[^0-9a-f]*' AND bootstrap_completed_at_ms>=created_at_ms)),
 FOREIGN KEY(active_offering_id) REFERENCES offerings(id) ON UPDATE RESTRICT ON DELETE RESTRICT
);
```

为所有 stable IDs 加同一 SQL slug CHECK（包括首字符）：`length(id) BETWEEN 1 AND 64 AND id NOT GLOB '*[^a-z0-9._-]*' AND substr(id,1,1) GLOB '[a-z0-9]'`；required display/alias/label/upstream 字段用 `length(CAST(field AS BLOB)) BETWEEN 1 AND 256`，可选 display 字段 `<=256`。这些固定 CHECK 必须进入 authored migration 和 exact DDL guard；controls/URL/reference 的完整 lexical 与跨行 profile pairing 仍由 domain/graph 检查。不要添加 secret column、trigger、6th 表。有限规模只需 PK/上述 UNIQUE autoindexes，**新显式 index 集合不增加**，原四显式 indexes 仍精确检查，不能只检查子集。

- [ ] **version-aware guard / transaction：** `expectedColumnsByVersion` 与 `expectedIndexesByVersion` 的 1 保留现有 complete maps；2 用 `maps.Clone` 增加五表全部 ordered columnSpec，原 columns/explicit indexes 不改。新表的 autoindexes 通过 index_list 的 `origin=pk/u`、unique、ordered index_xinfo 验证（metadata `(provider_id,id)`、Offering triple、Endpoint alias 与各 PK），不能依靠过滤 `sqlite_%`。FK 定义通过 foreign_key_list 验证 referenced columns/order/RESTRICT；CHECK 用 authored DDL 的 exact SQL 校验，不开发 SQL parser。

`expectedRegistryTableSQL(name)` 仅处理五个常量表名：读取已 embed 的 002，`strings.Split(sql,";")`，找到含 `CREATE TABLE <name> (` 的唯一 statement，截取 CREATE 起始、TrimSpace/去结尾分号，与 sqlite_master.sql 的 TrimSpace 字节比较。002 不允许字符串/注释含分号；同一 authored bytes 同时供 migration 和 guard，避免手抄两份约束漂移。未知名字/多匹配静态 schema error。辅助 PRAGMA 检查补 semantic index/FK 表面，exact DDL 检查不可被“同 columns 但删 CHECK”绕过。

```go
// migrations.go：applyMigration 委托 per-call helper，tx 查询不能绕回 s.db。
func (s *Store) applyMigration(ctx context.Context,m migration) error {
    return s.applyMigrationWithHook(ctx,m,nil)
}
// applyMigrationWithHook 内的固定阶段顺序：
tx,err:=s.db.BeginTx(ctx,nil)
if err!=nil { return storeErr(CodeMigrationFailed,"migration transaction unavailable") }
defer tx.Rollback()
if _,err=tx.ExecContext(ctx,m.sql); err!=nil { return storeErr(CodeMigrationFailed,"migration SQL failed") }
// hook("after_sql")，若非 nil 且失败，返回同一安全 CodeMigrationFailed。
if _,err=tx.ExecContext(ctx,`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(?,?,?)`,m.version,time.Now().UTC().UnixMilli(),m.checksum); err!=nil {
    return storeErr(CodeMigrationFailed,"migration ledger failed")
}
// hook("after_ledger")；校验完整 surface/ledger chain/FK，q=tx，不是 s.db。
if err=validateSchemaSurface(ctx,tx,m.version); err!=nil { return storeErr(CodeMigrationFailed,"migration surface rejected") }
// hook("before_commit")；测试可 cancel ctx 或返回错误。
if err=tx.Commit(); err!=nil { return storeErr(CodeMigrationFailed,"migration commit failed") }
```

inspectSchema 校验 contiguous ledger `1..current`、checksum、too-new；zero-version 只允许真正无用户表。`validatePreflightSnapshot` 在私有副本上对每个 recognized `current`（包括 1，而非仅 latest）执行 version-aware guard；保持 mode=ro、源文件不打开、不 WAL、不 immutable。Open 在 migrationDB 上也先校验 current surface，再 applyPending；所有调用最终校验 2。小 schemaQueryer 仅用于 schema reader DB/Tx，不改 Store.db 类型或 V1 queries。

`migrationDSN` 加 `_pragma=foreign_keys(ON)`；BeginTx 前读取确认为 1。write DSN 原 FK 设置保留。T2 测试同时持有 writable pool 的四条 sql.Conn，逐条 PRAGMA=1；单独 migration connection 同样确认，而非顺序 QueryRow 反复复用一条连接。migration connection 仍单连接/no WAL。

- [ ] **bounded ReadRegistry：** dedicated readDB、deferred read-only tx、沿用500ms deadline；先COUNT五表，并以至多两条非全null-marker rows的查询检查完成事实（多于一条或非default→partial）。nonempty无/坏marker先返回partial；合法marker存在但count>2/2/1/2/1返回capacity，不能误判partial，也不能LIMIT后当complete。其余逐表显式SELECT、ORDER BY id、所有rows.Err/Close/Commit检查。marker用sql.NullInt64/NullString扫描，部分null/错误version/hash/time→partial；正常data经各domain validator、ID maps、Provider active Credential同所属、Offering refs/profile pairing、Endpoint ref/mode校验→invalid。读取错误返回安全error，空schema002允许RegistryData全空/Bootstrap nil供T3首次导入判断；T4不可将该状态发布ready。
- [ ] **GREEN/回归：** 同 RED 命令，`go test ./internal/store -count=1`、`CGO_ENABLED=0 go test ./internal/store -count=1`；真实 reopen 是测试代码的 Close/Open，不虚构 reopen CLI。保留 rejected-open byte/sidecar tests；旧 three-table 测试拆成 001 fixture 不变 + fresh latest 八表，ledger 按 version 查询。原 malformed zero-ledger fixture现在应更早 CodeSchemaMalformed，仍证明保全原对象；002 rollback 另用有效 v1 注入，不删除旧安全断言。
- [ ] **审阅：** hook 每阶段 rollback 后验证 v1 schema/ledger/rows/journal；额外/missing/modified autoindex/FK/CHECK 都拒绝；ReadRegistry 无网络/secret IO/DTO serialization。
- [ ] **Commit gate：** 仅另获明确授权才提交，否则 SKIP。

## Task 3：专用 bootstrap、typed drift projection 与启动接入（RF2、RF3）

**Files:** Files 地图 T3。

**Interfaces（与 T2 exact types 配套）：**

```go
// store/registry_bootstrap.go
type RegistrySeed struct {
    Data RegistryData // Bootstrap 必须为 nil，首次 seed 完成事实由本事务产生
    SourceFingerprint string
    CompletedAtMS int64
}
func (s *Store) BootstrapRegistry(ctx context.Context,seed RegistrySeed) (RegistryData,error)
func (s *Store) bootstrapRegistryWithHook(ctx context.Context,seed RegistrySeed,hook func(string) error) (RegistryData,error)
func validateLegacySeed(seed RegistrySeed) error
// app/registry_bootstrap.go；无 os/auth/network import 或 resolver seam。
func registryConfigFingerprint(cfg config.Config) (string,error)
func legacyRegistrySeed(cfg config.Config,nowMS int64) (store.RegistrySeed,error)
func ensureRegistryBootstrap(ctx context.Context,st *store.Store,cfg config.Config,nowMS int64) error
```

首次固定 IDs：Provider `legacy-opencode-go / legacy-openrouter`；Credential `legacy-opencode-go-default / legacy-openrouter-default`；Model `deepseek-v4.1-flash`；Offering `legacy-opencode-go-deepseek-v4.1-flash / legacy-openrouter-deepseek-v4.1-flash`；Endpoint `default`。display 固定 `OpenCode Go / OpenRouter / DeepSeek V4.1 Flash / Default`；Credential label `Default`，Model family `deepseek`/version `v4.1-flash`/notes 空；enabled true、Offering unverified、Credential not_checked/time null。时间全部来自同一个 nowMS。

- [ ] **RED：精确 seed、no-read、reopen 幂等、partial 与合法 managed fixtures。** app tests 使用已存在 testConfig/newHarness/mustTime；不触发 dispatcher：

```go
func TestRegistryBootstrapDeterministicNoResolve(t *testing.T) {
    cfg:=testConfig()
    g:=cfg.Targets[config.TargetOpenCodeGo]
    g.CredentialSource=credentials.KindOpenCode; g.CredentialEnv=""
    g.CredentialFile=filepath.Join(t.TempDir(),"does-not-exist-auth.json")
    g.CredentialProviderID="AUTH_SELECTOR_SENTINEL"
    cfg.Targets[config.TargetOpenCodeGo]=g
    h:=newHarness(t,cfg,mustTime(t,"2026-10-04T00:00:00Z"),
        func(context.Context,credentials.Ref)(string,error){ t.Fatal("import resolved secret"); return "",nil })
    if err:=ensureRegistryBootstrap(context.Background(),h.st,cfg,1000); err!=nil { t.Fatal(err) }
    data,err:=h.st.ReadRegistry(context.Background()); if err!=nil { t.Fatal(err) }
    if len(data.Providers)!=2 || len(data.Credentials)!=2 || len(data.Models)!=1 || len(data.Offerings)!=2 || len(data.Endpoints)!=1 { t.Fatal("incomplete seed") }
    e:=data.Endpoints[0]
    if e.ID!="default" || e.Mode!=endpoint.ModeLegacySchedule || e.ActiveOfferingID!=nil || e.RouteGeneration!=1 { t.Fatal("invented current route") }
    if data.Bootstrap==nil || data.Bootstrap.Version!=1 || h.rt.callCount()!=0 { t.Fatal("bad completion or import network") }
    if err:=ensureRegistryBootstrap(context.Background(),h.st,cfg,9000); err!=nil { t.Fatal(err) }
    again,err:=h.st.ReadRegistry(context.Background()); if err!=nil { t.Fatal(err) }
    if !reflect.DeepEqual(data,again) { t.Fatal("idempotent import changed rows/timestamps") }
}
```

store tests不用app helper，采用以下完整test-only factory；它不读取config或secret。测试 `TestRegistryBootstrapRollback` 在下面固定 stages 注入错误/cancel，五表全空、marker 无，002 ledger仍在；`TestRegistryPartialRefused` 只插 Provider 或无 marker default/半 marker（用 raw test connection关闭 CHECK作损坏 fixture），返回 partial 且不写。

```go
// internal/store/registry_bootstrap_test.go，package store
func registrySeedFixture() RegistrySeed {
    data:=RegistryData{}
    for i,id:=range []string{"legacy-opencode-go","legacy-openrouter"} {
        cid:=id+"-default"
        adapter:=provider.AdapterOpenCodeZen
        name,base,profile,upstreamID,env:="OpenCode Go","https://opencode.ai/zen/go/v1","go-deepseek-v1","deepseek-v4.1-flash","REGISTRY_FIXTURE_GO"
        if i==1 {
            adapter=provider.AdapterOpenRouter
            name,base,profile,upstreamID,env="OpenRouter","https://openrouter.ai/api/v1","openrouter-deepseek-v1","deepseek/deepseek-v4.1-flash","REGISTRY_FIXTURE_OR"
        }
        data.Providers=append(data.Providers,provider.Provider{ID:provider.ID(id),DisplayName:name,Adapter:adapter,BaseURL:base,ActiveCredentialID:&cid,Enabled:true,CreatedAtMS:1,UpdatedAtMS:1})
        data.Credentials=append(data.Credentials,credentials.Metadata{ID:credentials.ID(cid),ProviderID:id,Label:"Default",Kind:credentials.KindEnv,EnvName:env,Enabled:true,LastState:"not_checked",CreatedAtMS:1,UpdatedAtMS:1})
        data.Offerings=append(data.Offerings,model.Offering{ID:model.OfferingID(id+"-deepseek-v4.1-flash"),ProviderID:id,ModelID:"deepseek-v4.1-flash",UpstreamModelID:upstreamID,WireProfile:profile,Verification:"unverified",Enabled:true,CreatedAtMS:1,UpdatedAtMS:1})
    }
    data.Models=[]model.Model{{ID:"deepseek-v4.1-flash",DisplayName:"DeepSeek V4.1 Flash",Family:"deepseek",Version:"v4.1-flash",Enabled:true,CreatedAtMS:1,UpdatedAtMS:1}}
    data.Endpoints=[]endpoint.Endpoint{{ID:"default",DisplayName:"Default",PublicModelAlias:"deepseek-auto",Mode:endpoint.ModeLegacySchedule,RouteGeneration:1,Enabled:true,CreatedAtMS:1,UpdatedAtMS:1}}
    return RegistrySeed{Data:data,SourceFingerprint:strings.Repeat("a",64),CompletedAtMS:1}
}
func TestRegistryBootstrapRollback(t *testing.T) {
    for _,stage:=range []string{"after_providers","after_credentials","after_model","after_offerings","after_active_credentials","after_endpoint","after_marker","before_commit"} {
        t.Run(stage,func(t *testing.T){
            s:=openTestStore(t,filepath.Join(t.TempDir(),"router.db"))
            _,err:=s.bootstrapRegistryWithHook(context.Background(),registrySeedFixture(),func(got string)error{
                if got==stage { return errors.New("synthetic bootstrap fault") }; return nil
            })
            requireCode(t,err,CodeRegistryImportFailed)
            for _,name:=range []string{"providers","credential_metadata","models","offerings","endpoints"} {
                if countRows(t,s,"SELECT COUNT(*) FROM "+name)!=0 { t.Fatal("partial import committed") }
            }
            if countRows(t,s,"SELECT COUNT(*) FROM schema_migrations WHERE version=2")!=1 { t.Fatal("bootstrap incorrectly rolled back schema") }
        })
    }
}
```

`TestRegistryCompletedManagedFixtureNotPartial` 在已完成 seed 上用 test-only SQL 更改 display/enabled、清除合法 active Credential、删除无引用 Offering，再次 bootstrap零写且不是partial；另添加第三 Provider应 capacity，不是partial。不提供公共管理 API，不要求永久 seed count相同。graph 损坏另返回 invalid。并发 BootstrapRegistry 用同一 Store 两 goroutine收敛到一份 complete marker，instance lock 双进程保护沿用已有平台测试。

- [ ] **确认 RED：** `go test ./internal/app ./internal/store -run 'TestRegistry(Bootstrap|Partial|Completed|ConfigFingerprint|Serve)' -count=1 -v`。
- [ ] **minimal typed projection：** 先 config.Validate（只 lexical/offline）；Model 含 alias/context/output limits，Routing clone 并排序 weekdays/windows；targets 固定 Go/OR 次序。以下 private shapes不写 DTO、不日志输出原 JSON：

```go
type registryTargetProjection struct {
    ID string
    Endpoint string
    UpstreamModelID string
    WireProfile string
    CredentialSource string
    CredentialEnv string
    CredentialFile string
    CredentialProviderID string
    ProviderSlug string
    ZDR bool
    MaxPromptPrice string
    MaxCompletionPrice string
}
type registryImportProjection struct {
    Model config.Model
    Routing config.Routing
    Targets [2]registryTargetProjection
}
func canonicalRegistryPrice(s string) string {
    if s=="" { return "" }
    r,ok:=new(big.Rat).SetString(s)
    if !ok { return "invalid" } // config.Validate 已拒绝非法 decimal；不可绕过它调用主 fingerprint。
    return r.RatString()
}
func registryConfigFingerprint(cfg config.Config) (string,error) {
    if err:=config.Validate(cfg); err!=nil { return "",err }
    route:=cfg.Routing
    route.PeakWeekdays=slices.Clone(route.PeakWeekdays)
    route.PeakWindows=slices.Clone(route.PeakWindows)
    slices.Sort(route.PeakWeekdays); slices.Sort(route.PeakWindows)
    p:=registryImportProjection{Model:cfg.Model,Routing:route}
    ids:=[2]string{config.TargetOpenCodeGo,config.TargetOpenRouter}
    urls:=[2]string{upstream.GoEndpoint,upstream.OpenRouterEndpoint}
    for i,id:=range ids {
        t:=cfg.Targets[id]
        target:=registryTargetProjection{ID:id,Endpoint:urls[i],UpstreamModelID:t.Model,
            WireProfile:t.WireProfile,CredentialSource:t.CredentialSource,CredentialEnv:t.CredentialEnv,
            CredentialFile:t.CredentialFile,CredentialProviderID:t.CredentialProviderID}
        // 与prepare.go的providerBlock分支一致；Go的合法但被忽略字段保持zero。
        if id==config.TargetOpenRouter {
            target.ProviderSlug=t.ProviderSlug
            target.ZDR=t.ZDR
            target.MaxPromptPrice=canonicalRegistryPrice(t.MaxPromptPrice)
            target.MaxCompletionPrice=canonicalRegistryPrice(t.MaxCompletionPrice)
        }
        p.Targets[i]=target
    }
    raw,err:=json.Marshal(p); if err!=nil { return "",errors.New("registry_projection_invalid") }
    sum:=sha256.Sum256(raw)
    return hex.EncodeToString(sum[:]),nil
}
```

registryConfigFingerprint用fixed map key填ID，而非信任caller手改Target.ID；Endpoint从upstream.GoEndpoint/OpenRouterEndpoint常量取得。两target都填共同的有效route/model/profile/credential-reference identity，**仅OR填provider policy，OR max prices经canonicalRegistryPrice；Go的ProviderSlug=""、ZDR=false、两max-price字段=""固定zero**，即使config合法提供这些值也不参与projection。该选择来自prepare.go的实际profile分支，不改既有config.Validate、TargetFingerprint或config.Revision规则，也不把drift与全部V1 binding fingerprint变化等同。Routing slices clone/sort，不改变cfg；json.Marshal projection→sha256→lowercase hex。排除Server/configPath/PriceSnapshots/任何secret value/content/state/time；不使用整个config.Revision。

legacyRegistrySeed 遍历固定两 target：ProviderID `"legacy-"+targetID`，CredentialID `providerID+"-default"`，OfferingID `providerID+"-"+config.ModelOpenCodeGo`；BaseURL `strings.TrimSuffix(fixedEndpoint,"/chat/completions")`；adapter按 target的固定分类；Offering UpstreamModelID=`target.Model`（OR slash必须保留），profile=`target.WireProfile`；Credential仅复制源种类及对应 refs；唯一 Model/Endpoint按本节固定值。完成后调用所有 domain validators 和 validateLegacySeed：固定 IDs、准确2/2/1/2/1、所有关联/active pointers、固定URL/profile/upstreamIDs/legacy-null/gen1/同一时钟。`ensureRegistryBootstrap` 只调用 seed factory 与 st.BootstrapRegistry，不 resolve/Prepare。

- [ ] **minimal 原子 state machine：** BootstrapRegistry 委托 bootstrapRegistryWithHook(nil)；BeginTx在 writable immediate pool，一次读取五表+marker并分类。已有 valid marker + graph 合法时直接返回现有 data（无UPDATE，无时间刷新，无与当前cfg/seed比较）；nonempty无/坏 marker → partial；valid marker坏graph → invalid；empty 才验证完整 seed并插入。超过cap独立capacity。所有错误静态映射，defer rollback，tx内query而非pool。

```sql
-- 同一 tx：providers 暂时 active_credential_id=NULL → 两 credentials → model → 两 offerings。
-- 设置 active credential，affected rows必须各为1，composite FK负责同Provider ownership。
UPDATE providers SET active_credential_id=? WHERE id=?;
-- endpoint先无完成凭据，legacy active=NULL；核验 exact seed/graph。
-- 最后在同一事务写完成 marker，不新建第六张表。
UPDATE endpoints SET bootstrap_version=1, bootstrap_source_fingerprint=?, bootstrap_completed_at_ms=?
 WHERE id='default' AND bootstrap_version IS NULL AND bootstrap_source_fingerprint IS NULL AND bootstrap_completed_at_ms IS NULL;
```

hook 固定阶段 `after_providers / after_credentials / after_model / after_offerings / after_active_credentials / after_endpoint / after_marker / before_commit`；任何 error/ctx cancel 都整笔 rollback。INSERT 每列显式占位参数、不拼 reference；RETURN typed data只在 commit成功后。代码路径不禁 FK、不通用 Create/UoW、不提供 SetActive/Switch/CAS。

- [ ] **启动接入：** 在 serve.go 的 Store关闭 defer注册后、RecoverInterrupted前插入：

```go
if err:=ensureRegistryBootstrap(ctx,st,r.cfg,r.now().UTC().UnixMilli()); err!=nil {
    return r.failStore(err)
}
```

复用 `serveRuntime.listen` 测试 `TestRegistryServePartialBeforeListen`：prepareTestRouterConfig → store.Open创建002 → raw connection seed one Provider → r.run；listen/newDispatcher/newProducer若被调用即失败，exit=3/安全 registry_partial、AcquireLock可重获。有效config drift仍启动，invalidconfig保持runServe/loadConfig拒绝。初次 read/capacity异常同样在listeners前失败。**不添加运行期 lifecycle 分支。**

- [ ] **drift tests：** TestRegistryConfigFingerprintScope对有效的env-name/auth-path/auth-selector、peak weekdays/windows、model limits、**OR** slug/max-price变化要求fingerprint不同；Server/PriceSnapshots/键序/注释/语义列表排序/OR等值decimal要求相同，调用前后cfg不变。新增TestRegistryConfigFingerprintIgnoresGoPolicy和TestRegistryConfigFingerprintTracksORPolicy，如下：Go合法paired prices的增加/变化、合法Go slug/ZDR变化均不产生drift；有效OR policy变化产生drift。**OR** ZDR=false、非UTC、非24h TTL、改固定alias/model/profile仍是invalid config，返回config error，不伪造drift；Go ZDR=true/false均按原config接受并在projection归zero。env value sentinel任意改变不影响结果。source AST证明import无env读取/auth stat/Resolve/network；有效drift重复bootstrap不改五表/provenance，不要求整个DB字节在V1维护下不变。

```go
// internal/app/registry_bootstrap_test.go，package app；复用现有testConfig。
func TestRegistryConfigFingerprintIgnoresGoPolicy(t *testing.T) {
    cfg:=testConfig()
    base,err:=registryConfigFingerprint(cfg); if err!=nil { t.Fatal(err) }
    for _,prices:=range [][2]string{{"0.25","0.75"},{"0.50","1.50"}} {
        g:=cfg.Targets[config.TargetOpenCodeGo]
        g.ProviderSlug="ignored-go-host"; g.ZDR=true
        g.MaxPromptPrice=prices[0]; g.MaxCompletionPrice=prices[1]
        cfg.Targets[config.TargetOpenCodeGo]=g
        if err:=config.Validate(cfg); err!=nil { t.Fatalf("fixture must remain valid: %v",err) }
        got,err:=registryConfigFingerprint(cfg); if err!=nil { t.Fatal(err) }
        if got!=base { t.Fatal("ignored Go policy caused drift") }
    }
}
func TestRegistryConfigFingerprintTracksORPolicy(t *testing.T) {
    for _,field:=range []string{"provider_slug","max_prompt_price","max_completion_price"} {
        t.Run(field,func(t *testing.T){
            cfg:=testConfig()
            base,err:=registryConfigFingerprint(cfg); if err!=nil { t.Fatal(err) }
            or:=cfg.Targets[config.TargetOpenRouter]
            switch field {
            case "provider_slug": or.ProviderSlug="deepinfra-alternate"
            case "max_prompt_price": or.MaxPromptPrice="0.50"
            case "max_completion_price": or.MaxCompletionPrice="1.50"
            }
            cfg.Targets[config.TargetOpenRouter]=or
            if err:=config.Validate(cfg); err!=nil { t.Fatalf("fixture must remain valid: %v",err) }
            got,err:=registryConfigFingerprint(cfg); if err!=nil { t.Fatal(err) }
            if got==base { t.Fatal("effective OR provider policy change did not cause drift") }
        })
    }
}
```

这两个测试都由T3的`-run 'TestRegistry(...|ConfigFingerprint|...)'`命中；Go单边price缺失依原Validate仍拒绝，不能为negative drift case放宽config。RF3同时归入下方coverage mapping。
- [ ] **GREEN：** 同 RED 命令；`go test ./internal/app ./internal/store ./internal/config ./internal/credentials -count=1`；`CGO_ENABLED=0 go test ./internal/store -run 'Registry|Reopen' -count=1`。
- [ ] **审阅：** completion ≠ 最新配置一致，partial ≠ capacity ≠ graph invalid，合法已完成state零写；current V1 service仍来自cfg，listener之前失败才是D2。
- [ ] **Commit gate：** 仅另获明确授权才提交，否则 SKIP。

## Task 4：完整 redacted wire contract、decoder/state 与 snapshot 边界（RF3、RF4、RF5）

**Files:** Files 地图 T4。TS fixtures 和 syntheticSource 同此 task更新，不能留下生成声明 required fields 缺失的新增 type errors。

**Interfaces before:** control.Snapshot 当前11 components、API major1；`NewSnapshotProducer(config.Config,string,*store.Store,*Dispatcher,*store.CompletionQueue)(*SnapshotProducer,error)`、`Latest(ctx)(control.Snapshot,error)`、`generate(ctx)`；TUI `decodeSnapshot(raw:unknown):Snapshot`，connection/client/events 已有 seams。

**Interfaces after:** 上述 Go producer public signatures 不变；Snapshot 增加 `CoreBuild CoreBuild` / `Registry RegistrySnapshot` required fields，JSON名 `core_build / registry`。以下 Go shapes 是新 wire contract，所有字段总是输出，不用 omitempty：

```go
type CoreBuild struct {
    Version string `json:"version"`
    Commit string `json:"commit"`
}
type RegistrySnapshot struct {
    Role string `json:"role"`
    State string `json:"state"`
    ConfigurationMatch string `json:"configuration_match"`
    ConfigurationCheckedAt *string `json:"configuration_checked_at"`
    Providers []ProviderSummary `json:"providers"`
    Credentials []CredentialSummary `json:"credentials"`
    Models []ModelSummary `json:"models"`
    Offerings []OfferingSummary `json:"offerings"`
    Endpoints []EndpointSummary `json:"endpoints"`
}
type ProviderSummary struct {
    ID string `json:"id"`
    DisplayName string `json:"display_name"`
    Adapter string `json:"adapter"`
    Enabled bool `json:"enabled"`
    ActiveCredentialState string `json:"active_credential_state"`
    OfferingCount int64 `json:"offering_count"`
}
type CredentialSummary struct {
    ID string `json:"id"`
    ProviderID string `json:"provider_id"`
    Kind string `json:"kind"`
    Enabled bool `json:"enabled"`
    State string `json:"state"`
    CheckedAt *string `json:"checked_at"`
}
type ModelSummary struct {
    ID string `json:"id"`
    DisplayName string `json:"display_name"`
    Family string `json:"family"`
    Version string `json:"version"`
    Enabled bool `json:"enabled"`
    OfferingCount int64 `json:"offering_count"`
}
type OfferingSummary struct {
    ID string `json:"id"`
    ProviderID string `json:"provider_id"`
    ModelID string `json:"model_id"`
    UpstreamModelID string `json:"upstream_model_id"`
    WireProfile string `json:"wire_profile"`
    Verification string `json:"verification"`
    Enabled bool `json:"enabled"`
}
type EndpointSummary struct {
    ID string `json:"id"`
    DisplayName string `json:"display_name"`
    PublicModelAlias string `json:"public_model_alias"`
    Mode string `json:"mode"`
    ActiveOfferingID *string `json:"active_offering_id"`
    RouteGeneration string `json:"route_generation"`
    Enabled bool `json:"enabled"`
}
// app/registry_snapshot.go
func buildRegistrySnapshot(data store.RegistryData,fingerprint string,checkedAt time.Time) (control.RegistrySnapshot,error)
func unavailableRegistrySnapshot() control.RegistrySnapshot
// control/decode.go；既有 status 和新 CLI 统一消费。
type DecodeError struct { Code string }
func (e *DecodeError) Error() string { return e.Code }
func DecodeSnapshot(raw []byte,expected CoreBuild) (Snapshot,error)
func CheckCoreBuild(actual,expected CoreBuild) (string,error) // "match" / "unverified"；不匹配返回 error
```

新增 OpenAPI components 总数 **18**：CoreBuild、RegistrySnapshot、五 Summary + 现有11；逐一加入 dtoSchemas。required/types/nullability/JSON tags精确对应；producer闭集不输出未知字段，但client仍忽略unknown additive。保留路径/GET/auth/512KiB/SSE策略；不手编 schema.d.ts。

TS合同签名（实际定义在本 task 指定文件，不添加第二套legacy decoder）：

```ts
// build-info.ts；编译时变量，直接源码执行缺失时仅 development identity。
declare const __ROUTER_VERSION__: string
declare const __ROUTER_COMMIT__: string
export const CORE_BUILD = Object.freeze({
  version: typeof __ROUTER_VERSION__ === "undefined" ? "dev" : __ROUTER_VERSION__,
  commit: typeof __ROUTER_COMMIT__ === "undefined" ? "none" : __ROUTER_COMMIT__,
})
// api/decode.ts；CoreBuild/RegistrySnapshot 来自生成 schema
export class CompatibilityError extends DecodeError {
  constructor(reason: "api_version_incompatible" | "release_incompatible" | "legacy_core_incompatible")
}
export class ApiVersionError extends CompatibilityError { constructor() }
export function checkCoreBuild(actual: CoreBuild, expected: CoreBuild): "match" | "unverified"
export function decodeSnapshot(raw: unknown, expectedBuild: CoreBuild = CORE_BUILD): Snapshot
```

把 DecodeReason 加入 `release_incompatible / legacy_core_incompatible`；CompatibilityError只留稳定reason，ApiVersionError继续保留旧 major mismatch类/原因。FetchSnapshotOptions、StreamSnapshotsOptions、ConnectionDeps 各加 optional `expectedBuild?: CoreBuild`，REST/SSE都传 `options.expectedBuild ?? CORE_BUILD`；controller显式注入便于offline matching/mismatch测试，production默认compiled identity。不从runtime环境变量覆盖版本。

- [ ] **RED A：OpenAPI先加required components/fields；写 redaction与runtime失败 tests。** 真实生成一致性命令应先失败；app oracle复用已存在 harness/buildProducer：

```go
func TestRegistrySnapshotReadFailureDoesNotLatchAdmission(t *testing.T) {
    cfg:=testConfig(); at:=mustTime(t,"2026-10-04T00:00:00Z")
    h:=newHarness(t,cfg,at,nil)
    if err:=ensureRegistryBootstrap(context.Background(),h.st,cfg,at.UnixMilli()); err!=nil { t.Fatal(err) }
    p:=buildProducer(t,h,cfg)
    p.readRegistry=func(context.Context)(store.RegistryData,error){
        return store.RegistryData{},&store.Error{Code:store.CodeRegistryInvalid,Detail:"synthetic"}
    }
    p.generate(context.Background())
    snap,err:=p.Latest(context.Background()); if err!=nil { t.Fatal(err) }
    if snap.Registry.State!="unavailable" || snap.Registry.ConfigurationMatch!="unknown" ||
        snap.Registry.ConfigurationCheckedAt!=nil || len(snap.Registry.Endpoints)!=0 { t.Fatal("fake ready registry") }
    if h.q.TelemetryDegraded() { t.Fatal("snapshot failure latched admission") }
    handler:=&dataHandler{telemetryDegraded:h.q.TelemetryDegraded}
    if !handler.ready() { t.Fatal("registry read failure stopped V1 admission") }
}
```

SnapshotProducer只增加 private `readRegistry func(context.Context)(store.RegistryData,error)`（default st.ReadRegistry）与 `registryFingerprint string`；这是 per-producer test seam，不是 store Repository interface。buildProducer测试helper在 valid cfg路径调用ensureRegistryBootstrap并保留已存在负例constructor tests；其公共签名不变。

`TestRegistrySnapshotRedaction` 先创建含合成 EnvName/AuthFile/AuthProviderID/ManagedSecretRelPath 的各kind合法metadata fixture（私有store test SQL或完整seed）；marshal whole Snapshot，所有reference sentinels、BaseURL、Label/Notes、SourceFingerprint均不得出现。真实key sentinel只在测试env或resolver内，扫描DB/WAL只禁止key bytes，references允许私存。与旧Settings.config_path/provider_slug不同的sentinel，不能误报合法原字段。确保 Provider active state仅 unknown/not_checked，无偽checked time/available。

- [ ] **确认 RED A：** `go test ./internal/control -run 'TestOpenAPIMatchesDTO|TestGeneratedTypeScriptZeroDiff' -count=1`；`go test ./internal/app -run 'TestRegistrySnapshot' -count=1 -v`。
- [ ] **minimal projection与错误边界：** Go DTO手写白名单、OpenAPI映射；builder只接受T2读出并验证的typeddata，仍检查marker/caps/publicText/generation。在常量counts下建立ProviderID→Credential state与Offering counts，逐record显式field赋值；active nil→unknown，不拿V1观测填shadow。排序沿用ORDER BY id。marker.SourceFingerprint与当前加载cfg的private fingerprint比较，仅输出 matches_import/drifted；checkedAt.UTC().Format(time.RFC3339)。无marker不能ready。RouteGeneration用strconv.FormatInt(e.RouteGeneration,10)，指针复制。

```go
func unavailableRegistrySnapshot() control.RegistrySnapshot {
    return control.RegistrySnapshot{Role:"shadow",State:"unavailable",ConfigurationMatch:"unknown",
        Providers:[]control.ProviderSummary{},Credentials:[]control.CredentialSummary{},
        Models:[]control.ModelSummary{},Offerings:[]control.OfferingSummary{},Endpoints:[]control.EndpointSummary{}}
}
// Credential映射：没有ref/label/path字段，LastCheckedAt当前必须nil。
row:=control.CredentialSummary{ID:string(m.ID),ProviderID:m.ProviderID,
    Kind:m.Kind,Enabled:m.Enabled,State:m.LastState,CheckedAt:nil}
```

NewSnapshotProducer在listen之前同步ReadRegistry/验证complete/caps，计算registryConfigFingerprint(cfg)，失败返回error；不加额外FS/network。`generate`在构造Snapshot后读取registry，再读原V1 ReadSnapshot；registry读/映射失败走现有publishUnavailable，不触发signal/drain/queue latch：

```go
registryData,err:=p.readRegistry(ctx)
if err!=nil { p.publishUnavailable(now,globalInflight,settings); return }
snapshot.Registry,err=buildRegistrySnapshot(registryData,p.registryFingerprint,now)
if err!=nil { p.publishUnavailable(now,globalInflight,settings); return }
snapshot.CoreBuild=control.CoreBuild{Version:Version,Commit:Commit}
```

publishUnavailable及原ReadSnapshot/project失败分支也填CoreBuild与unavailableRegistrySnapshot；形状完整，旧data_state/status/read-failure语义保留，不latch q，不新增控制data handler。cloneSnapshot深复制新五数组、nullable pointers和build对象；TS cloneSnapshot/freezeSnapshot同步。handler继续用已存在marshalSnapshot whole-size拒绝，不改serializer截断。

- [ ] **RED B：最大合法快照/cap/clone tests。** 在control_test.go staticSnapshot添加完整synthetic registry，加入 `TestRegistrySnapshotWorstCaseFits512KiB`：100个真实长度64 hex HMAC Session、50个32 hex RequestID，使用固定V1target/profile/model、最大合法observed numeric/string值；新registry五类按cap全部存在，publicDisplay/Family/Version/Upstream text用256-byte `<`（EscapeHTML最高放大）及UTF-8宽字符各跑一遍，IDs最多64slug，generation MaxInt64 string。构造go DTO用完整合法enums/nullability，不把固定target字段改成不存在的256-char target，保持旧retained totals/flags。以下核心断言放在该测试中：

```go
blob,err:=marshalSnapshot(snap)
if err!=nil || len(blob)>MaxSnapshotBytes { t.Fatalf("legal maximum does not fit: size=%d err=%v",len(blob),err) }
var roundTrip Snapshot
if err:=json.Unmarshal(blob,&roundTrip); err!=nil { t.Fatal(err) }
if len(roundTrip.Sessions)!=100 || len(roundTrip.RecentRequests)!=50 ||
    len(roundTrip.Registry.Providers)!=2 || len(roundTrip.Registry.Credentials)!=2 ||
    len(roundTrip.Registry.Models)!=1 || len(roundTrip.Registry.Offerings)!=2 ||
    len(roundTrip.Registry.Endpoints)!=1 || roundTrip.Registry.Endpoints[0].ID!="default" {
    t.Fatal("size limit achieved by dropping data")
}
```

另加 `TestRegistrySnapshotCapsRefuseNotTruncate` 第三Provider/第二Model/第二Endpoint、257-byte字段拒绝；已有TestControlSnapshotSizeBound保留wholeoverflowerror，REST安全错误/SSE无半帧。app producer test用真实Store + 100/50 rows确认projection/新arraycounts，不只测handmadeDTO。若合法max不fit，STOP并报告Spec capacity blocker，不降旧caps或删Endpoint。clone test修改Latest返回的Endpoint.ActiveOfferingID/CheckedAt/DisplayName不得影响下次Latest。

- [ ] **确认 RED B / GREEN A+B：** `go test ./internal/control ./internal/app -run 'Snapshot|Registry' -count=1 -v`；未来执行时 `go test ./internal/control -update-schema` 后再 `go test ./internal/control -count=1` 确认 zero diff，不手改TS artifact。
- [ ] **RED C：同major混版本/缺新字段与unknown additive。** Go decoder测试在staticSnapshot的完整JSON上删registry/core_build或改version/commit，要求稳定incompatible而非nil；加unknown sentinel字段需被忽略且Marshal(decoded)无sentinel；knownrequired缺失/null/type/enum/unsafe number必须拒绝。TUI state/connection tests用现有FakeTimers、rawSnapshot/jsonResponse/flush，新增：

```ts
test("legacy Core api=1 stops instead of reconnecting", async () => {
  const timers = new FakeTimers()
  let calls = 0
  const raw = rawSnapshot() as Record<string, unknown>
  delete raw.registry
  const fetchLike: FetchLike = async () => { calls += 1; return jsonResponse(raw) }
  const controller = controllerFor(timers, fetchLike)
  controller.start(); await flush()
  expect(controller.state().phase).toBe("incompatible")
  expect(timers.pending()).toBe(0)
  await timers.advance(60000)
  expect(calls).toBe(1)
})
```

另外以ConnectionDeps.expectedBuild传 `{version:"0.1.0-registry-readonly",commit:"a".repeat(40)}`，REST和SSE各测试matching/mismatch；匹配→connected，版本/commit不同→incompatible且关闭reader/timers、snapshot=null，不把上一epoch数据当当前。保持原API major test、auth失败、epoch/sequence/out-of-order、disconnect竞争断言。unknown additive在root及nested都不拒绝、不进入typed state。

- [ ] **确认 RED C：** `go test ./internal/control -run 'TestRegistryDecode' -count=1 -v`；`bun test --preload @opentui/solid/preload apps/tui/src/state/connection.test.ts`。只有T0锁定环境才运行。
- [ ] **minimal strict-known decoder与compatibility：** Go使用下面的窄requiredObject helper，不reflection序列化、不JSONSchema新dependency。DecodeSnapshot先解析root/check major，再检查core_build/registry存在（缺失专用legacy incompatible code），检查identity，再json.Unmarshal已知DTO；显式nested required-field lists与non-null/type/enum/数值边界如下表。unknown keys完全不遍历回显。TS复用现有own/reqEnum/reqBool/reqInt/nullableTimestamp/asRecord等，显式构造新records，不能 `{...raw}`。

```go
// control/decode.go：字段lists由下表/已核对OpenAPI显式提供，不reflection生成schema。
func requiredObject(raw json.RawMessage,required,nonNull []string) (map[string]json.RawMessage,error) {
    var object map[string]json.RawMessage
    invalid:=func()(map[string]json.RawMessage,error){ return nil,&DecodeError{Code:"control_snapshot_invalid"} }
    if err:=json.Unmarshal(raw,&object); err!=nil || object==nil { return invalid() }
    for _,key:=range required { if _,ok:=object[key]; !ok { return invalid() } }
    for _,key:=range nonNull {
        value,ok:=object[key]
        if !ok || bytes.Equal(bytes.TrimSpace(value),[]byte("null")) { return invalid() }
    }
    return object,nil
}
```

| 已知字段 | Go/TS同样校验 |
|---|---|
| 原11 components所有keys | OpenAPI required lists全部存在、既有nullable保持null；primitive/array/object type不coerce，已知enum沿用现有decoder；safe integers，不填零 |
| Snapshot envelope | major=1、合法UUID epoch、非负decimal sequence、UTC timestamp；新section缺失返回legacy_core_incompatible |
| core_build | required bounded非control version/commit strings；Go/TS共用同一判断规则（下文），不比BuildDate/OS/arch |
| registry | role=shadow、state ready/unavailable、match三值、nullableUTC checked time、非null五arrays、caps；unavailable必须空arrays/match unknown/time null |
| 五 Summary | 上述完整keys；业务IDs slug、public文本UTF-8≤256，无controls；bool是真bool；offerCount安全整数0..2；kind三值、state unknown/not_checked且time null；adapter/profile/verification固定集合 |
| Endpoint | mode两值、generation正decimal且≤MaxInt64，legacy active null、manual非空slug；ready保留唯一default，关联IDs从DTO arrays有效；已完成合法削减其他对象不当partial |

Go错误只codes `control_snapshot_invalid / control_api_incompatible / control_release_incompatible / control_legacy_core_incompatible`。TUI对应稳定CompatibilityError；controller.handleFailure 对该基类 clear timers/active=false/snapshot=null，ApiVersionError仍给原incompatible_api提示，不无意变auth/transport重试。普通断网retry仍按原1/2/4/10s。

CheckCoreBuild/checkCoreBuild规则：有效非empty/noncontrol bounded strings；若客户端 expected为dev/none/unknown identity则仅development返回unverified（UI不称match）；published expected遇到缺/placeholder实际identity或version/commit不等→release incompatible；published两者完全一致→match。发布包缺identity在T5/T8构建门拒绝，不借unverified宣称同发行版PASS。

- [ ] **GREEN C/整任务：** `go test ./internal/control ./internal/app -count=1`；`bun test --preload @opentui/solid/preload apps/tui`；`./node_modules/.bin/tsc --noEmit --project tsconfig.json`，无新增errors且如实记录baselineerrors。新fixtures完整且沿用原V1字段语义，不弱化既有typechecks。`go test ./internal/control -update-schema`仅生成动作，不等于所有验证PASS。
- [ ] **审阅：** 18组件一致、reference bytes/fingerprint隔离、合法capacity实测、不造credential可用性、startup严格/runtime只snapshot、CLI与TUI不会混版本假ready。
- [ ] **Commit gate：** 仅另获明确授权才提交，否则 SKIP。

## Task 5：从唯一构建身份注入 TUI（RF4，不造现有能力）

**Files:** Files 地图 T5；不改package matrix/lock，不执行Hard-Audit。

**Interfaces before:** `buildCore(repoRoot string,target pkgbuild.Target,outPath,version,commit,buildDate string) error`已用app.Version/Commit；`buildTUI(repoRoot string,target pkgbuild.Target,bunPath,outfile,inventoryPath string) error`不传identity。

**Interfaces after：**

```go
func buildTUI(repoRoot string,target pkgbuild.Target,bunPath,outfile,inventoryPath,version,commit string) error
func tuiBuildCommand(repoRoot string,target pkgbuild.Target,bunPath,outfile,inventoryPath,version,commit string) *exec.Cmd
```

buildCore签名不变；run传同一`*version,*commit`给两者；tuiInventory新增Version/Commit JSON字段，与buildInventory的Version/Commit核对。TS纯build helper接口：

```ts
// scripts/build-tui-options.ts，不导入build-tui.ts以免test执行构建。
export function releaseDefines(version: string, commit: string): Record<string, string> {
  const valid = (s: string) => s.length > 0 && new TextEncoder().encode(s).length <= 256 &&
    !/[\u0000-\u001f\u007f-\u009f]/.test(s) && !["dev", "none", "unknown"].includes(s)
  if (!valid(version) || !valid(commit)) throw new Error("release_identity_required")
  return { __ROUTER_VERSION__: JSON.stringify(version), __ROUTER_COMMIT__: JSON.stringify(commit) }
}
```

只define两个identifier，不`env:inline`，不把process.env其它值编译进bundle。T4 build-info的源码default dev仅development；release build必须提供有效identity。

- [ ] **RED：Go命令传递与Bun define/unit。** scripts/build/main_test.go只构造cmd，不Run真实binary：

```go
func TestTUIBuildCommandCarriesSameIdentity(t *testing.T) {
    commit:=strings.Repeat("a",40)
    cmd:=tuiBuildCommand("/tmp/repo",pkgbuild.MustTarget("darwin/arm64"),"/installed/bun","/tmp/out","/tmp/inventory","0.1.0-registry-readonly",commit)
    for _, want:=range []string{"ROUTER_VERSION=0.1.0-registry-readonly","ROUTER_COMMIT="+commit} {
        if !slices.Contains(cmd.Env,want) { t.Fatal("TUI did not receive build flags identity") }
    }
}
```

```ts
// apps/tui/tests/build-identity.test.ts
import { expect, test } from "bun:test"
import { releaseDefines } from "../../../scripts/build-tui-options"
test("release identity is exact, quoted and limited to two fields", () => {
  const defs = releaseDefines("0.1.0-registry-readonly", "a".repeat(40))
  expect(Object.keys(defs).sort()).toEqual(["__ROUTER_COMMIT__", "__ROUTER_VERSION__"])
  expect(JSON.parse(defs.__ROUTER_VERSION__)).toBe("0.1.0-registry-readonly")
  expect(JSON.parse(defs.__ROUTER_COMMIT__)).toBe("a".repeat(40))
  expect(() => releaseDefines("dev", "none")).toThrow("release_identity_required")
})
```

加一条锁定Bun的`Bun.build` memory-output test，entrypoint为已存在T4 build-info.ts、define=releaseDefines、无outdir，读取outputs[0].text()确认含两literal且不含合成env/key sentinel；不能只测options就宣称compiled package已核验。actualcompiled-native身份在T8检查。

- [ ] **确认 RED：** `go test ./scripts/build -run TestTUIBuildCommandCarriesSameIdentity -count=1 -v`；`bun test --preload @opentui/solid/preload apps/tui/tests/build-identity.test.ts`。
- [ ] **minimal glue：** 提取旧buildTUI的exec.Command/Env为tuiBuildCommand，保留existing target/native/output参数，最后显式传入 `ROUTER_VERSION=<version> / ROUTER_COMMIT=<commit>`（以flags为准，不信任ambient同名值）；buildTUI仅配置stdout/stderr并Run。scripts/build-tui.ts读取required两变量，Bun.build existingOptions加`define: releaseDefines(version,commit)`，inventory增加version/commit。run解析tuiInventory后exact比较两身份，不一致或缺失返回安全构建错误，不修改输出manifest宣称成功。
- [ ] **编译身份可观察：** emitSelftest existing content-free报告加入 `core_build: CORE_BUILD`，保留所有旧native/render事实；不改runControlSelftest的四字段contract，不增加management功能。Go app.Version/Commit仍原变量，snapshot的core_build来自它们。相同package的Core和TUI身份必须能被T8真实运行核对。
- [ ] **GREEN：** 同RED命令、`go test ./scripts/build ./scripts/pkgbuild -count=1`、锁定Bun全TUI tests及root TS check（保留baseline报告）。native编译在T8，不将未执行native工作写PASS。
- [ ] **审阅：** one-source flags→Core ldflags/TUI compile defines/inventory；无runtime identity override、无secret env inline、无平台fallback/安装。
- [ ] **Commit gate：** 仅另获明确授权才提交，否则 SKIP。

## Task 6：统一 redacted control client 与只读 CLI（RF3、RF4）

**Files:** Files 地图 T6。status继续原输出字段，新inspection上下文独立。

**Interfaces before:** `fetchSnapshot(ctx context.Context,addr,token string)([]byte,error)`已经bounded/no-redirect；runStatus自己Unmarshal且未做新contract验证；cliDeps只有defaultPaths/probeURL/probeTransport。

**Interfaces after：**

```go
// cliDeps新增可注入的controlFetch，production为原fetchSnapshot；不是第二个HTTP实现。
controlFetch func(context.Context,string,string) ([]byte,error)
// control_client.go
func (e cliEnv) readControlSnapshot() (control.Snapshot,error)
type controlReadError struct { ExitCode int; Code string }
func (e *controlReadError) Error() string { return e.Code }
func (e cliEnv) failControlRead(err error) int
// registry_cli.go
type registryCLIQuery struct {
    Noun string
    Verb string
    ID string
    JSON bool
    ProviderID string
    ModelID string
}
type registryCLIResult struct {
    CoreBuild control.CoreBuild `json:"core_build"`
    BuildCompatibility string `json:"build_compatibility"`
    Role string `json:"role"`
    RegistryState string `json:"registry_state"`
    ConfigurationMatch string `json:"configuration_match"`
    ConfigurationCheckedAt *string `json:"configuration_checked_at"`
    Providers []control.ProviderSummary `json:"providers"`
    Models []control.ModelSummary `json:"models"`
    Offerings []control.OfferingSummary `json:"offerings"`
    Endpoints []control.EndpointSummary `json:"endpoints"`
}
func parseRegistryArgs(noun string,args []string) (registryCLIQuery,error)
func selectRegistryResult(q registryCLIQuery,s control.Snapshot,expected control.CoreBuild) (registryCLIResult,error)
func (e cliEnv) runRegistry(noun string,args []string) int
```

此result是filtered inspection，不冒称完整registry；始终保留shadow/state/match/checkedAt/core_build，数组非null。不导出credentials references，不直接Marshal RegistryData。

固定grammar（global --config/--state-dir仍在noun前；子命令flags在positional ID前，遵循Go FlagSet，不发明trailing-flag parser）：

```text
router provider list [--json]
router provider show [--json] <id>
router model list [--json]
router model show [--json] <id>
router offering list [--json] [--provider ID] [--model ID]
router endpoint show [--json] default
```

provider/model可各list/show，offering仅list，endpoint仅show；两个offering filters可并用做AND，filter IDs合法且在snapshot存在，否则ExitInput。空合法交集输出空Offerings但上下文仍在。无credential/write/switch/add/delete verb。

- [ ] **RED：invalid args在任何路径/HTTP之前拒绝、legacy Core拒绝、JSON脱敏与no offline DB。** reuse runCLIWithDeps/prepareTestRouterConfig/runCLI；第一oracle：

```go
func TestRegistryCLIRejectsWritesBeforeControl(t *testing.T) {
    deps:=productionCLIDeps()
    deps.defaultPaths=func()(platform.Paths,error){ t.Fatal("invalid verb resolved paths"); return platform.Paths{},nil }
    deps.controlFetch=func(context.Context,string,string)([]byte,error){ t.Fatal("invalid verb used HTTP"); return nil,nil }
    for _, args:=range [][]string{{"endpoint","switch","default","x"},{"provider","add","x"},{"model","show"},{"offering","list","extra"}} {
        code,_,_:=runCLIWithDeps(t,deps,args...)
        if code!=ExitInput { t.Fatalf("invalid grammar exit=%d",code) }
    }
}
```

`TestRegistryCLIJSONContextAndNoDB` 在prepareTestRouterConfig返回的state内写synthetic非SQLite DatabaseName bytes；controlFetch返回完整T4 snapshot（JSON含shadow/drifted），调用provider/model/offering/endpoint所有human/JSON命令均成功、DB bytes不变且未创建WAL/SHM，不出现env/auth/key/token sentinel。controlFetch应只收到control token，never data/HMAC/upstream key。旧Core api1缺registry返回ExitUnavailable+同发行版提示，不空registry；knownbadfield返回safe invalid response，no raw body；emptyintersection保留drift警告；unknownID/filter返回2，Core/registry unavailable或incompatible返回3。

- [ ] **确认 RED：** `go test ./internal/app -run 'TestRegistryCLI' -count=1 -v`。
- [ ] **minimal client：** readControlSnapshot解析路径/loadConfig，读取`platform.SecretControlToken`，调用e.deps.controlFetch或原fetchSnapshot，随后`control.DecodeSnapshot(raw,control.CoreBuild{Version:Version,Commit:Commit})`。只用于control读取，不EnsureState/Open/Bootstrap，不读其它tokens/credential。e.runStatus和e.runRegistry共用此方法；保留fetchSnapshot的5s/512KiB/no-redirect/loopback auth。每阶段包装controlReadError：paths/config失败ExitInput=2（config.Error仅取其安全Code，其它config读失败用config_read_failed）；control-token/HTTP失败ExitUnavailable=3与静态control_unavailable；DecodeError保留安全Code并ExitUnavailable=3。failControlRead按该ExitCode输出，incompatible codes附同发行版提示，不回显原始error/Detail。这一小CLI分类类型不替代既有platform/config errors，不把两种文件缺失混为同一错误。
- [ ] **minimal grammar/output：** parseRegistryArgs先静态noun/verb whitelist、FlagSet输出io.Discard，再校验positional数量/slug/filters；错误返回静态`registry_cli_input`，usage不反射arg值。selectRegistryResult显式复制仅请求的collection（show单record、list全部或过滤Offerings），其它result arrays为空且上下文完整；未知ID静态error。runRegistry先parse再client，再检查Registry.State ready，最后MarshalIndent(result)或printf固定白名单。human第一行固定`Registry: shadow (read-only; not runtime config)`，第二行有限match；Endpoint行mode/null/generation，不从Status推导active Offering。

```go
q,err:=parseRegistryArgs(noun,args)
if err!=nil { return e.fail(ExitInput,"invalid registry inspection arguments") }
s,err:=e.readControlSnapshot()
if err!=nil { return e.failControlRead(err) }
if s.Registry.State!="ready" { return e.fail(ExitUnavailable,"registry unavailable; no current registry data") }
expected:=control.CoreBuild{Version:Version,Commit:Commit}
result,err:=selectRegistryResult(q,s,expected)
if err!=nil { return e.fail(ExitInput,"unknown registry ID or filter") }
```

selectRegistryResult显式调用CheckCoreBuild填build_compatibility（match/unverified），human同样给出“同发行版”或“开发构建身份未核验”；不能将dev/none当已核验match。加入config缺失/invalid exit2、control token缺失exit3、incompatible exit3各自assertions。productionCLIDeps和runWithDeps给controlFetch默认值，不改probe行为。usage仅添加只读grammar；quickstart写重启检测drift、shadow非配置来源、同发行版/002不能oldbinary降级。

- [ ] **GREEN：** 同RED命令、`go test ./internal/app ./internal/control -count=1`；保留TestStatusReadsSnapshot并更新完整requiredfixture，不放宽newdecoder去接受旧Core。
- [ ] **审阅：** 参数先于IO、一个bounded redacted client、control token短生命周期且no output、无offlineDB/metadata serialization、human/filtered JSON都有shadow/drift context。
- [ ] **Commit gate：** 仅另获明确授权才提交，否则 SKIP。

## Task 7：最小 Overview + Providers/Models 与 compact viewport（RF3、RF5）

**Files:** Files 地图 T7。不得创建screens/endpoints.tsx或management client/form。

**Interfaces before:** Screen三值、routeKey(KeyContext,key):KeyAction、AppSource读接口、projectOverview/Settings/Sessions、StatusLine固定2行、windowLines/clip/sanitize。

**Interfaces after：**

```ts
export type Screen = "overview" | "sessions" | "settings" | "providers" | "models"
// KeyAction只增screen_providers/screen_models，4/5映射；不增加任何write action。
export function projectProviders(state: ConnectionState, width: number): string[]
export function projectModels(state: ConnectionState, width: number): string[]
// 各screen component消费同一props，不创建table framework。
type RegistryScreenProps = { state: ConnectionState; width: number; height: number; offset: number }
export function Providers(props: RegistryScreenProps): JSX.Element
export function Models(props: RegistryScreenProps): JSX.Element
```

RegistryScreenProps各screen本地结构即可，不创建公共框架文件；JSX类型复用Solid JSX类型。AppSource/quit/refresh/control auth与runtime lifecycle不变。StatusLine第二行在registry警告后显示checkCoreBuild(snapshot.core_build,CORE_BUILD)的match/unverified提示；开发构建不得显示已核验match。

- [ ] **RED：纯key tests与真实native renderer。** 在keyboard.test.ts加入：

```ts
test("4/5 select read-only registry views; search still owns digits", () => {
  expect(routeKey({ screen: "overview", inputFocused: false }, "4")).toBe("screen_providers")
  expect(routeKey({ screen: "overview", inputFocused: false }, "5")).toBe("screen_models")
  expect(routeKey({ screen: "sessions", inputFocused: true }, "4")).toBe("insert_text")
  expect(routeKey({ screen: "sessions", inputFocused: true }, "5")).toBe("insert_text")
})
```

render.test.tsx复用已存在connected/withApp/press/setup.captureCharFrame/fixture；T4 fixture默认完整seed。`60×16`当前只resize提示，应真实失败：

```tsx
test("60x16 keeps shadow warning and scrollable Providers", async () => {
  await withApp(connected(), { width: 60, height: 16 }, async (setup) => {
    expect(setup.captureCharFrame()).toContain("shadow")
    await press(setup, "4")
    expect(setup.captureCharFrame()).toContain("Providers")
    expect(setup.captureCharFrame()).toContain("not_checked")
    await press(setup, "down")
    expect(setup.captureCharFrame()).not.toContain("Switch")
  })
})
```

加80×24Overview default/legacy/null/gen1/alias、Models canonical→Provider Offerings/upstream IDs、drifted、unavailable、disabled/unverified、wide字符与control injection、滚动边界、保持Sessions/Settings/search/q/Ctrl+C/退出不signalCore。incompatible提示“使用同发行版”，无snapshot仍看得见；registry unavailable不出现旧records为ready。若展示 retained历史必须带stale/unavailable，不保留也允许。无edit/switch/secret快捷键；keys4/5在search中只插入，不误触导航。

- [ ] **确认 RED：** `bun test --preload @opentui/solid/preload apps/tui/tests/keyboard.test.ts apps/tui/tests/render.test.tsx`。
- [ ] **minimal views：** 每screen返回简单string[]，requiredwarning在globalStatusLine第二行最前面，避免clip把drift/unavailable/incompatible放尾部；Overview前三行添加Endpoint摘要/alias-generation/no manual selection，保留原Status new-session target/分布/usage。Providers只显示adapter/enabled/state/count；Models按model已有offerings过滤并显示真实upstream/profile/verification；不根据enabled/no-check宣称available。

```tsx
// Providers的一条row，所有输入仍sanitize；无表格/可编辑字段。
const lines = ["Providers (shadow; not runtime config)"]
if (state.snapshot === null || state.snapshot.registry.state !== "ready") {
  return [...lines, "Registry unavailable; no current registry data"]
}
for (const p of state.snapshot.registry.providers) {
  lines.push(`${sanitize(p.display_name)} | ${sanitize(p.adapter)} | ${p.enabled ? "enabled" : "disabled"}`)
  lines.push(`  credential ${sanitize(p.active_credential_state)} | offerings ${p.offering_count}`)
}
// component沿用现有viewport，不丢逻辑rows：
return <>{windowLines(lines, props.height, props.offset).visible.map(line => <text>{clip(line,props.width)}</text>)}</>
```

真实实现projectProviders/Models返回lines，component调用它，不在component复制projection。source namespace/props/state传递保持上述签名。SCREEN_LABEL、emptyOffsets、maxOffset、applyAction、keymap/help同步五screens。StatusLine继续2行；bodyHeight在compact时`max(0,rows-4)`（2 status + 1 compact hint + 1 help），正常`rows-3`。去掉`<80×24`完全替换body的gate，仅显示compact提示并保留viewport；clip只作用终端宽度，DTO不截断。旧尺寸tests由“只Resize”升级为可用compact，不删除terminal安全/边界断言。

- [ ] **GREEN：** 同RED命令、`bun test --preload @opentui/solid/preload apps/tui`、root TS check；T8再跑locked verify fast。渲染泄密sentinels同时扫两新页、Overview、state/error与stale输出。
- [ ] **审阅：** 最小只读层级、固定警告不被滚动藏起、小屏有可达rows、旧快捷键不回归、Core独立、不添加Endpoint页或管理抽象。
- [ ] **Commit gate：** 仅另获明确授权才提交，否则 SKIP。

## Task 8：组合回归、升级恢复演练、真实构建与 Slice stop（RF1、RF5）

**Files:** Files 地图 T8。只新增测试/evidence并修正本slice普通integration发现的实现问题；禁止以修复名义改R0.3或开放后续slice。

**Interfaces:** 消费完整RegistryData/marker、CLI/DTO/compiled identity；复用既有app harness/newHarness与integration startCore/Scenario/coreSession.snapshotREST/postChat/coreDone/join/fake.counts。产出actual-SHA evidence；不产出新runtime API。session/upstream代码和public signatures原则上不改，测试失效先报告根因而非改选路。

- [ ] **RED：定时双目标、跨band pinning、旧fingerprint-refusal与读失败不停Core。** app固定clock测试让真实before/after bootstrap使用完全相同cfg：

```go
func TestRegistryBootstrapLeavesLegacySingleDispatch(t *testing.T) {
    for _, rawAt:=range []string{"2026-09-21T05:00:00Z","2026-09-21T06:00:00Z"} {
        t.Run(rawAt,func(t *testing.T){
            cfg:=testConfig(); at:=mustTime(t,rawAt)
            before:=newHarness(t,cfg,at,nil); after:=newHarness(t,cfg,at,nil)
            for _, h:=range []*harness{before,after} { h.rt.set(jsonResponse(200,`{"choices":[]}`)) }
            if err:=ensureRegistryBootstrap(context.Background(),after.st,cfg,at.UnixMilli()); err!=nil { t.Fatal(err) }
            for _, h:=range []*harness{before,after} {
                if err:=h.d.Dispatch(context.Background(),httptest.NewRecorder(),sessionHeader("same-session"),chatBody()); err!=nil { t.Fatal(err) }
                h.terminate("req-1")
            }
            if before.rt.callCount()!=1 || after.rt.callCount()!=1 || before.rt.request(0).URL.String()!=after.rt.request(0).URL.String() {
                t.Fatal("shadow bootstrap changed target or dispatch count")
            }
        })
    }
}
```

这是direct V1 service的baseline oracle，不提供serve禁registry开关。再加新tests：`TestRegistryDriftPreservesBindingFingerprintRefusal`（已有绑定后有效cfg更改selected credential ref，重构同DB legacy service，old绑定失败且网络0、shadow行不写）；`TestRegistryRuntimeFailureKeepsCoreLifecycle`（fullCore如下）；`TestRegistryRestartRejectsInvalidGraphBeforeListen`、`TestRegistryReadOnlyScope`（源码/API/CLI/keymap确认无写能力、无新dispatch接口）。跨band与24h/in-flight/restart复用现有session测试，不替换它们。

fullCore runtime测试用已核对的integration seam：

```go
func TestRegistryRuntimeFailureKeepsCoreLifecycle(t *testing.T) {
    c:=startCore(t,Scenario{Target:config.TargetOpenCodeGo}) // synthetic preseed固定目标
    raw,err:=sql.Open("sqlite",c.dbPath); if err!=nil { t.Fatal(err) }
    // 仅测试故障注入：该connection默认FK OFF，破坏registry ownership，V1表不动。
    _,err=raw.Exec(`UPDATE providers SET active_credential_id='legacy-openrouter-default' WHERE id='legacy-opencode-go'`)
    if closeErr:=raw.Close(); err==nil { err=closeErr }; if err!=nil { t.Fatal(err) }
    seen:=false; deadline:=time.Now().Add(5*time.Second)
    for time.Now().Before(deadline) {
        status,body,err:=c.snapshotREST()
        if err==nil && status==200 {
            var s control.Snapshot
            if json.Unmarshal(body,&s)==nil && s.Registry.State=="unavailable" { seen=true; break }
        }
        time.Sleep(20*time.Millisecond)
    }
    if !seen { t.Fatal("integrity failure still published ready") }
    select { case <-c.coreDone: t.Fatal("registry read failure stopped Core"); default: }
    status,_,err:=c.postChat(c.session,[]byte(t16ChatBody),nil)
    if err!=nil || status!=200 { t.Fatal("V1 runtime changed after snapshot failure") }
    goAttempts,orAttempts,_:=c.fake.counts()
    if goAttempts!=1 || orAttempts!=0 { t.Fatal("single dispatch or pinning changed") }
    if c.join()!=app.ExitSuccess { t.Fatal("normal owned shutdown changed") }
}
```

上述读取map保留unavailable arrays/match/time断言并检查安全stderr无sentinel；test私有rawconnection不引入product绕FK API。下次启动测试在保留同坏DB/config/state后用app serveRuntime.listen seam（app同包）或boundedapp.Run+尝试连接证明监听前拒绝；不能用“当前继续运行”推导下一启动可降级。

- [ ] **确认 RED：** `go test ./internal/app ./tests/integration -run 'TestRegistry(BootstrapLeaves|DriftPreserves|RuntimeFailure|RestartRejects|ReadOnlyScope)' -count=1 -v`。这些regression可能在既有行为已成立处直接GREEN：记录其characterization身份，不伪造RED；新missing scope/assertions需先见对应RED。若组合oracle失败，只做本slicebounded remediation并重新RED/GREEN/审阅，不添fallback。
- [ ] **迁移/恢复 drills：** 使用T0真实001 fixture与old binary，new binary fresh/upgrade/bootstrap/reopen都执行；比较旧rows/columns/checksum；002失败回到v1，bootstrap失败保留empty002；partial/坏marker/坏refs启动拒绝。old binary在独立syntheticstate指向已升级002时必须stderr含`store_schema_too_new`、非零exit、listeners未开、DB/sidecar未损坏。完全停机恢复升级前一致v1备份后old binary可reopen；标明备份后metadata会被舍弃、没有自动downgrade。只演练临时syntheticstate，绝不操作用户state/secret。
- [ ] **minimal integration补齐：** 按错误根因检查T2guard/T3bootstrap/T4snapshot/T5identity/T6/T7 read UX；实测日志/DB-WAL/REST-SSE/CLI-human-JSON/TUI渲染只使用合成sentinels。references只在typedconfig/metadata，key/value不入DB；新error只stablecode。Scope test解析GET paths仍只有snapshot/events，CLI verbs/keyactions无mutation，migrations latest=2、历史列不变，没有managed backend/Switch/CAS/Endpoint screen。
- [ ] **GREEN：完整仓库入口，不以scope少测取代旧suite。** 合规T0环境中逐条运行，实际结果全写evidence：

```text
go run ./scripts/verify fast
go run ./scripts/verify integration
go run ./scripts/verify race
go run ./scripts/verify platform
go test ./... -count=1
go vet ./...
CGO_ENABLED=0 go test ./internal/store -count=1
go test ./internal/store -run 'Registry|Reopen|Preflight|Schema|Migration' -count=1 -v
go test ./internal/control -count=1
./node_modules/.bin/tsc --noEmit --project tsconfig.json
```

schema生成已在T4发生；最后无update flag检查zero diff。root TS完整输出与baseline比，新增errors必须修复；已有errors单列而非整个check PASS。race unsupported或requiredBun不可用=NOT_RUN，不能称slice验证完成。platform可选旧dist selftest不是新artifact证据；必须记录实际artifactSHA、或按下一组新package单独证明。

- [ ] **真实Core build/native package identity与runtime-free验证：** 下列是darwin/arm64的具体未来命令，本次不执行。先通过T0（显式缓存Go1.25+合规Bun），用目录工具确认dist/slice-1-checks是正确existing parent；在该parent新建唯一private run directory，阶段输出都在其中。build会RemoveAll其stage，package的os.Create会截断已有archive，故必须检查目标/sidecar不存在（含dangling symlink），不得覆盖原artifact、旧release目录或repo root。以下命令用新的provisional/final名称，不向原provisional改manifest；不需要stage copy或手工更新checksums。

已核对的真实接口：package/main.go的`--stage / --out / --maturity / --tested-native / --tested-os / --verify`；Manifest.Validate只在maturity=PASS时强制tested_native/OS，**maturity=NOT_RUN且tested_native=true合法**。TestActualPackageSmoke先os.Stat(ROUTER_TEST_ARCHIVE)，测试cwd为tests/platform，必须传绝对archive；它要求tested_native=true但不要求maturity PASS。provisional false不能直接交给该oracle，也不能改test放行。

```bash
set -euo pipefail
REPO_ROOT="$(pwd -P)"
test -d "$REPO_ROOT/dist/slice-1-checks"
PACKAGE_RUN_ROOT="$(mktemp -d "$REPO_ROOT/dist/slice-1-checks/native-package.XXXXXX")"
STAGE="$PACKAGE_RUN_ROOT/stage"
PROVISIONAL="$PACKAGE_RUN_ROOT/registry-readonly.provisional.tar.gz"
FINAL_ARCHIVE="$PACKAGE_RUN_ROOT/registry-readonly.native-tested.tar.gz"
for target in "$STAGE" "$PROVISIONAL" "$PROVISIONAL.sha256" "$FINAL_ARCHIVE" "$FINAL_ARCHIVE.sha256"; do
  test ! -e "$target"
  test ! -L "$target"
done
CGO_ENABLED=0 go build -o "$PACKAGE_RUN_ROOT/router-core" ./cmd/router
SLICE_SHA="$(git rev-parse HEAD)"
SLICE_VERSION="0.1.0-registry-readonly"
go run ./scripts/build/main.go --target darwin/arm64 --version "$SLICE_VERSION" --commit "$SLICE_SHA" --output "$STAGE"

# 阶段A：未运行native前，manifest真实为NOT_RUN/tested_native=false。
go run ./scripts/package/main.go --stage "$STAGE" --out "$PROVISIONAL" --channel primary --maturity NOT_RUN
shasum -a 256 "$PROVISIONAL" "$PROVISIONAL.sha256" > "$PACKAGE_RUN_ROOT/provisional-immutable.sha256"
go run ./scripts/package/main.go --verify "$PROVISIONAL"
scripts/smoke/package-smoke.sh "$PROVISIONAL" "$SLICE_VERSION" > "$PACKAGE_RUN_ROOT/provisional-smoke.log" 2>&1
go run ./scripts/package/main.go --verify "$PROVISIONAL"

# 阶段B：仅以上真实shell smoke/verify成功（set -e退出码为门）后记录真实OS并重包。
TESTED_OS="macOS $(sw_vers -productVersion) (Build $(sw_vers -buildVersion))"
test -n "$TESTED_OS"
test ! -e "$FINAL_ARCHIVE" && test ! -L "$FINAL_ARCHIVE"
test ! -e "$FINAL_ARCHIVE.sha256" && test ! -L "$FINAL_ARCHIVE.sha256"
go run ./scripts/package/main.go --stage "$STAGE" --out "$FINAL_ARCHIVE" --channel primary --maturity NOT_RUN --tested-native --tested-os "$TESTED_OS"

# 阶段C：最终bytes再次verify和真实smoke，然后将绝对path交给原native oracle。
go run ./scripts/package/main.go --verify "$FINAL_ARCHIVE"
scripts/smoke/package-smoke.sh "$FINAL_ARCHIVE" "$SLICE_VERSION" > "$PACKAGE_RUN_ROOT/final-smoke.log" 2>&1
go run ./scripts/package/main.go --verify "$FINAL_ARCHIVE"
ROUTER_TEST_ARCHIVE="$FINAL_ARCHIVE" go test ./tests/platform -run TestActualPackageSmoke -count=1 -v
shasum -a 256 -c "$PACKAGE_RUN_ROOT/provisional-immutable.sha256"
```

以上只是未来执行示例，当前各阶段仍NOT_RUN。任一命令失败STOP，不带失败证据设置tested-native、不预填tested OS、不标slice/native验收成功；保留失败产物/日志并用新的run directory重试，不覆盖原provisional。final的tested_native=true基于先前已真实运行的相同stage payload；packager先validateStaging核对inventory hash，再从未修改stage重新生成manifest、archive内SHA256SUMS和外部.sha256。metadata变化会改变archive SHA，所以最终产物还须再次shell smoke/verify/原ActualPackageSmoke；不手改manifest/checksum、不弱化oracle、不自动改maturity=PASS/release/upload。

package --verify验证archive内manifest/bytes/checksum inventory，并不读取外部.sha256 sidecar；未来证据须另比较外部sidecar记录的SHA与实际archive SHA。可在本段命令最后加入下面的stdlib检查（只未来运行，无额外依赖），路径参数均绝对，不依赖sidecar basename相对cwd：

```bash
python3 - "$FINAL_ARCHIVE" "$FINAL_ARCHIVE.sha256" <<'PY'
import hashlib, pathlib, sys
archive = pathlib.Path(sys.argv[1])
sidecar = pathlib.Path(sys.argv[2]).read_text(encoding="utf-8").strip()
expected_sha, expected_name = sidecar.split("  ", 1)
h = hashlib.sha256()
with archive.open("rb") as stream:
    for block in iter(lambda: stream.read(1 << 20), b""):
        h.update(block)
assert expected_name == archive.name and expected_sha == h.hexdigest(), "archive sidecar mismatch"
PY
```

Python3也是现有shell smoke所需的已安装工具；不存在就记NOT_RUN，不安装补救。这一步和provisional不可变receipt都是bytes检查，不替代真实native smoke。无需操作stage manifest或调用臆造的checksum-refresh API，真实package CLI已负责重生成。

snapshot core_build、router version、compiled TUI ROUTER_TUI_SELFTEST core_build、build inventory必须精确同Version/Commit；用existing smoke私有HOME/stripped PATH检查不需要开发runtime、不provider调用。将TUI与不同identity的synthetic Core配对，应incompatible且不重试；wrong identity/native缺失/secret envinline均拒绝。若workingtree有实现delta且commit未授权，SLICE_SHA仍是真实HEAD并附包含untracked实现文件的source/diff hash及每个产物SHA，称dirty candidate而非已提交同SHA代码；不得为得到clean identity自动commit。

Linux/Windows仅在matching native host执行同build/package入口（linux/amd64 glibc/windows/amd64）；Windows smoke为 `scripts/smoke/package-smoke.ps1 -Archive <实际archive> -Version <实际version>`，具体archive path记录，不用本macOS结果声称这些平台PASS。此计划不安排安装依赖、触发release workflow或live probe。

- [ ] **证据与文档：** slice evidence必须含canonical_product_sha与execution_start/final HEAD/branch、worktree/index状态、批准spec/plan摘要/checksums、每Task RED/characterization/GREEN输出、实际选中Go binary/GOROOT/GOTOOLCHAIN及Bun版本、migration/恢复/oldbinary结果、8个seed IDs、五表counts/marker事实（不公开fingerprint）、512KiB bytes/arrays、secret scan、drift有限状态及Go ignored-policy negative/OR有效policy positive结果、matching/mismatch身份、TUI80×24/60×16、dispatch attempts、全部NOT_RUN/FAIL。package证据分别保存provisional/final绝对path、各自archive/sidecar SHA、原provisional未被改写receipt、真实stage executable hashes、两次shell smoke退出码/日志、真实OS、最终manifest的maturity/tested_native、verify与绝对path ActualPackageSmoke结果；任何未运行项不称成功。quickstart只描述shadow read-only/no hotreload/drift与故障区别，不承诺management或downgrade。证据content-free，禁止key/refpath/envname/raw upstream/request内容。
- [ ] **Task审阅：** fresh reviewer核对R0.3全覆盖、归因明确的baseline/新errors、无scope增长、所有material findings解决并重新运行对应验证。
- [ ] **Slice stop：** 展示actual结果和未运行项给用户；不开始Slice2，不把本计划/源码存在当管理或manual授权。必需验证失败/NOT_RUN不宣称Slice完成；后续slice设计/计划/实施需另授权。
- [ ] **Commit gate：** 仅另获明确授权、完成status/diff/recent-log与secret审阅后才提交明确文件；否则SKIP并如实交付dirtytree，不stage全部、不push/merge。

## Spec coverage / Review Focus 映射

| R0.3 section / 条件 | 负责Task / oracle |
|---|---|
| §1 产品目的、不变式；§4 scope | T0基线，T8单dispatch/pinning/fingerprint/scope/full regression；T6/T7 read-only surfaces |
| §2 D1 base、D2启动、D3 drift、D4同发行版 | T0真实base/dirtydocs；T3监听前失败/typed fingerprint；T4新字段/known strict；T5同源build；T6/T7正确提示 |
| §3 五类 shapes/dependencies/closed profiles/managed unsupported | T1完整record/validator/import boundary；T2graph；T3固定actual IDs/model/profile |
| §5 五表/strict version guards/FK/事务/历史保留 | T2 fresh-v1-reopen/non-mutating/fullsurface/DDL-ledger回滚，T8真实oldbinary/recovery |
| §6 seed/marker/partial/idempotency/合法managed/atomic/secret isolation | T3 fixed8 IDs/phase fault/cancel/concurrent/合法fixture/noread及startup seams |
| §7 projection/有效drift/invalidconfig/pinning distinction | T3仅OR policy投影；Go合法但profile忽略paired prices不drift负例/有效OR policy变化正例、零写/noread；T4有限状态；T8保留原V1绑定refusal判据 |
| §8 redaction/unknown credstates/512KiB/caps/clone/runtime unavailable | T4 eighteencomponents/sentinel/max合法全arrays/overflow/clone/readerfault；T8fullCore不停/下次启动拒绝 |
| §8.3 同发行版/unknown additive/newTUI oldCore提示 | T4 Go+TS decode/REST+SSE FakeTimers；T5命令+define+inventory；T8真实compiled identity |
| §9 CLI/TUI | T6 client/grammar/JSON上下文/NoDB；T7 Overview+Provider/Models/compact/keys/stale/secret scan |
| §10 migration vs bootstrap rollback、binary/DB非降级 | T2分开事务断言；T8一致备份/old binary 002拒绝/v1恢复；T6 quickstart |
| §11 future闸门/分阶段、§13 non-goals/批准 | GlobalConstraints/T8scope/stop；**不实现后续管理token、secret backend、CAS、manual、新upstream或后续slice详案** |
| §12 全部待运行验证 | T0选显式已缓存Go/合规Bun；T1–T7每组RED/GREEN；T8provisional真实smoke后新建NOT_RUN+nativelytested最终archive，再smoke/verify/绝对path原oracle，不覆盖/预填/沿用历史结果 |
| RF1 / RF2 / RF3 / RF4 / RF5 | 分别T2+8 / T3 / T3+4+6+7 / T4+5+6 / T4+7+8，无“只有ReviewFocus文字没测试”的项 |

## 计划自审与审批门

- [x] 规范来源为已批准R0.3；未复制旧源包计划、未写master/后续slice详案。
- [x] Files职责、真实接入点、domain→store→app→control→clients方向完整；未增加Repository/UoW/table框架。
- [x] 跨Task名称一致：RegistryData/RegistryBootstrap/RegistrySeed、BootstrapRegistry/ReadRegistry、registryConfigFingerprint/legacyRegistrySeed/ensureRegistryBootstrap、RegistrySnapshot/CoreBuild、DecodeSnapshot、buildTUI参数、readControlSnapshot/failControlRead、selectRegistryResult(q,s,expected)、projectProviders/projectModels；before/after变化已明示。
- [x] 每个code task有实际RED命令、失败oracle、minimal key snippets、GREEN与审阅；baseline/task8 characterization不伪造RED；所有产品命令实际状态NOT_RUN。
- [x] D2仅启动；runtime失败只snapshot，不含自动停Core；drift不resolve/不公开diff，Go ignored policy固定zero、仅OR填policy，RF3正负例与projection一致；partial与合法managed/capacity分离。
- [x] 五表循环FK可插入；schema检查在同tx使用tx queryer，避免单连接deadlock；zero-v1-v2 surface/ledger/nonmutating分开。
- [x] 固定2wireprofiles/8seedIDs、legacy-null、五类cap及完整512KiB、unknown/not_checked、redacted/unknown additive、真实same-release构建链已映射测试。
- [x] root Go/vet/TS/native脚本已只读核对；合规Go1.25已缓存，区分auto所选binary和local launcher1.24.5，可显式缓存路径+GOTOOLCHAIN=local无下载；Bun1.2.20仍不合精确1.3.14，不安装、不假造验证结果。
- [x] package flags/manifest/native oracle已核对：NOT_RUN可与tested_native=true并存，但只有真实provisional shell smoke成功后才声明；packager不拒覆盖，fresh路径/两archive/存在性检查保护原artifact；最终artifact再验真且ROUTER_TEST_ARCHIVE绝对，不修改spec或弱化test。
- [x] 未安排自动commit/push/merge/checkout/worktree/live/audit；commit只在另获明确授权后，otherwise SKIP。

本计划已获用户批准，Slice 1 已执行并独立审阅/测试通过，状态 AUTHORIZED_EXECUTED_READONLY_REVIEWED；全 scope 完成待用户验收。批准设计、任务条款及历史 checklist 保持原样，实际进度以开头摘要及 evidence 为准。commit/stage/push/merge/PR 未获授权，conditional commit 一律 SKIP；不进入 Slice 2，不强行 release。
