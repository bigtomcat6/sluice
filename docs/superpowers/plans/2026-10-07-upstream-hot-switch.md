# 上游热切换 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 同一入口的同模型上游可通过 `router use` 热切换，保留正在输出的响应和当前轮的绑定，从新一轮跟随持久化选择，并提供无敏感内容的缓存与路由观测。

**Architecture:** TOML 编译为不可变 graph；SQLite 保存入口选择、轮绑定和请求元数据；每入口一个切换锁和一个原子 selection，每会话一个短期决定锁。请求在会话锁内只读取一次 selection，完成目标相关校验和绑定/请求的原子事务，随后用冻结的 route 完成一次派发；切换先提交数据库，再发布内存，既不等待也不修改已经开始的响应。复用现有严格 JSON、平台安全、单次 transport、Relay、完成队列及快照/TUI 验证，不增加协议插件、重试、配置 reload 或新依赖。

**Tech Stack:** Go 1.25.0；标准库 `net/http`、`database/sql`、`sync/atomic`、`log/slog`；现有 `github.com/pelletier/go-toml/v2 v2.2.4`、`modernc.org/sqlite v1.59.0`；Bun **>= 1.3.0**（`scripts/pkgbuild.MinimumBunVersion`，来自 OpenTUI 0.5.11 的 engines 下限；2026-10-07 已解除项目自己写死的 1.3.14，本机 1.4.2 已验证）、TypeScript 5.9.2、OpenTUI core/solid 0.5.11、Solid 1.9.15。这些版本来自当前 `go.mod` / `package.json`，不是本 spec 新加的版本要求。

**Spec:** `docs/superpowers/specs/2026-10-07-upstream-hot-switch-design.md`，R1.2，尤其 §§3–11。R1.1 吸收了用户审阅本计划 §0.3 后确认的七处修订，R1.2 补充了 Task 2 复审后的三处配置校验（spec 文末"修订记录"），本计划已同步；本计划获准编写不等于获准实施。

## Global Constraints

- “每个入站模型请求至多一次应用层上游派发；没有自动重试，没有跨上游 fallback。”
- “只解析被选中服务商的密钥；密钥不进入数据库、日志、错误信息、快照、TUI，也不会发给其他服务商。”`doctor` 按 §10.2 显式逐服务商检查是诊断命令例外，不是运行时预读。
- “数据库和日志不保存消息内容、工具参数、原始会话 ID。”
- “data 与 control 只监听 `127.0.0.1`；data token 与 control token 分离；校验 Host/Origin；不开放 CORS。”
- “TUI 退出不影响 Core；Core 是会话和用量数据的唯一来源。”
- “打包后的程序运行时不依赖 Bun、Node 或 Go。”
- “协议类型只实现 `openai-compatible`”；`schema_version` “只接受 `2`”；不兼容旧配置、旧数据库，不提供升级路径。
- `[server]`：“只能是 `127.0.0.1`，端口 1024–65535，两者不同”；provider/endpoint ID：“小写字母、数字和 `._-`，以字母或数字开头，长度 1–64”。
- 上游模型 ID：“任意非空、长度不超过 256 的可打印 ASCII 字符串”；limit 为正整数且 `output ≤ context`；入口两个 limit 分别取所有 upstream 的最小值。
- “按顶层键覆盖（嵌套对象整体替换，不做深合并）”；`include_usage` 先按配置优先合并，合并后仍缺失才补 `true`（客户端 `false` 只在配置未覆盖 `stream_options` 时保留）；`n` 只能省略或为 1；reasoning 双字段冲突在任何写入之前返回 400。
- 请求顺序：会话锁内决定上游 → 目标相关检查 → **解析选中密钥** → 绑定与请求记录事务。密钥失败 503、零写入、绑定不变。
- 请求记录保留：“14 天、最多 50,000 条终态记录”；会话绑定：“超过 14 天没有活动就清理”。这是保留策略，不是路由 TTL。
- “这个标记保持到重启为止，只用于显示，不影响 `/healthz` 的 ready。”完成统计失败不拒绝新请求；入站事务写失败仍 503、零派发。
- `router use` 退出码：0 成功，2 入口/服务商输入或凭据错误，3 Core/控制面/存储不可用；CLI 不直接写数据库。
- 不实现自动切换、自动重试、熔断、跨模型清理、TUI 切换、费用估算、reload 或其他协议；不增加新依赖、新审计/封存/回执流程及未来空接口。

## Review Focus

1. **提交后发布前与请求/切换竞态**：请求必须只看见一个完整的旧或新 selection；日志、请求行、实际目的地必须来自同一 frozen selection；写库失败不发布。Task 5 的暂停写入测试、Task 7 的冻结测试、Task 11 的 SSE 屏障测试落实。
2. **原始历史和覆盖组合输入**：空白、转义、超过 JS 精度的整数、嵌套 body 覆盖、配置覆盖 stream_options、显式 false、assistant 双 reasoning 键，不得破坏无改名时 messages 字节或先入库再报 400。Task 3、5、11 落实。
3. **幂等切换到凭据已丢失的当前 provider**：仍必须先本地校验引用，失败不返回成功；未选 provider 的坏 auth/OAuth 条目不能影响请求，任何 key sentinel 不得出现在错误/数据库/日志/快照中。Task 1、5、6、8、9 落实。
4. **完成写失败/队列满与真正入站写失败的区别**：前者标 degraded、继续派发、ready 不变，**写入线程不停止，后续完成记录照常落库**，只有出问题的那一条留 inflight；后者返回 503 且 upstream 计数为 0；重启只恢复 interrupted，不重放。Task 4、7、9、11 落实。
5. **标题请求、迟到的旧响应、重启与显示状态**：标题可以提前重绑定，这是 §6.7 明确例外；旧响应的完成不能写回旧 provider；重启 continuation 保留旧绑定，finishing 统计清零且不驱动路由。Task 4、5、6、9、11 落实。

---

## 0. 本轮探索事实、执行 gate 与保守解释

### 0.1 已探索事实（2026-10-07）

- 工作区：`$HOME/Git/How/How/ModelRouter/model-router-config-driven-endpoints`；`git status --short --branch` 为 `feature/config-driven-endpoints`，存在大量 tracked 修改和 untracked V2 文件。`git log --oneline -10` 顶端为 `d5fe3fe feat: add read-only modular router registry`。没有暂存、提交、切分支。
- 指定计划文件原先不存在；工作区内重新 glob 未发现 `AGENTS.md` / `CLAUDE.md`。
- 当前 graph：`internal/configured/graph.go:14–197`，独立 models/offerings，固定 `Endpoint.OfferingID`；`path.go` 用原始 RequestURI；`revision.go` 含旧 TTL。`config/v2.go`、`document.go` 仍支持旧 V1/V2。
- 当前路由：`internal/session/configured_service.go:20–126` 在 `BeginConfigured` 中做指纹/24h 判断，**先 resolve 再 Start**；`service.go` 的 `acquire/release/End` 是可复用锁生命周期，不应整包重造协调层。
- 当前派发：`internal/app/dispatch.go:191–297` 冻结 Selection 后一次 `RoundTrip`；`serve.go:166–246` 仍 bootstrap registry；`dispatch.go` 与 `serve.go:502–509` 都因 telemetry degraded fail-closed。
- 当前组装：`internal/upstream/configured_prepare.go:30–145` 有 whitelist/profile 限制，整体 `json.Marshal(top)`；它会压紧 RawMessage，不满足新增 raw messages byte 要求。
- 当前响应：`internal/gateway/relay.go` 的 `transformEvent`、`replaceDataLines`、提交/取消/计时可复用；mapping 来源是 profile 表。`chat_shape.go` 当前只接受一个 choice。`usage/normalize.go` 尚无 DeepSeek cache fallback。
- 当前库：001/002/003，binding 主键是 hash/local_model；`requests.go`、`recovery.go` 的 generation 门禁必须替换，不能残留旧完成回写规则。`retention.go` 目前只清请求、不清 binding。
- 当前控制：快照/SSE 为 `/api/v2/snapshot`、`/api/v2/events`；`control/snapshot.go` 没有 POST body 读取，因此不存在可直接复用的 POST body 上限。auth、Host/Origin、无 CORS 和响应预算已存在。
- 契约生成器确实存在于 `internal/control/control_test.go`：`dtoSchemas`、`TestGeneratedTypeScriptZeroDiff`、`-update-schema`。不手改 generated `schema.d.ts`。
- 集成已有 `newConfiguredCoreFixture`、`startConfiguredCore`、`configuredPost`、transport spy（`tests/integration/configured_endpoints_test.go`），隔离 home/密钥/外部网络；旧 helper 把 stderr 非空视为错误，新增 slog 后必须改成检查安全日志，而不是要求空 stderr。
- 发布入口：`scripts/build/main.go`、`scripts/package/main.go`、两份 `scripts/smoke/package-smoke.*`；native 产物验收使用 `ROUTER_TEST_ARCHIVE` 和 `ROUTER_TEST_DIFFERENT_CORE`。支持 native `darwin/arm64`、`linux/amd64`、`windows/amd64`；不能把跨编译视为 native PASS。

本轮**实际执行**，与 spec 文首的基线引用分开记录：

| 命令 | 本轮结果 |
|---|---|
| `git status --short --branch` / `git log --oneline -10` | 只读核对，结果见上 |
| `go version` | `go1.25.0 darwin/arm64` |
| `bun --version` | `1.2.20`，不满足仓库精确版本。之后应用户要求，Homebrew 的 Bun 已升级到 **1.4.2**，并解除了项目自己写死的 1.3.14（改为 >= 1.3.0）。之后 `go run ./scripts/verify fast` 通过（Go internal 全部通过，TUI 266 tests pass）；darwin/arm64 构建成功，打包的 TUI 在无 Bun/Node/Go 的 PATH 下 `ROUTER_TUI_SELFTEST=1` 渲染成功、原生库加载成功 |
| `go run ./scripts/verify selftest` | exit 0，`selftest OK` |
| `go build ./...` | exit 0 |
| `go test ./internal/... -count=1` | exit 0，所有 internal package 通过 |
| `go run ./scripts/verify fast` | exit 1，required Bun 版本不符，entry **NOT_RUN**；该 entry 没执行 Go/TUI steps，不是 feature RED |

本轮没有执行 integration/race/platform、Bun 测试、root tsc、打包或真实账号测试；没有下载或安装工具。spec 记载的测试仍是历史基线，不冒称本轮新结果。

### 0.2 执行前 gate（不是本轮操作）

- [ ] 用户审阅本计划、确认保守解释并明确授权实施。仍只保留本文，不把 spec 的状态改为“通过”。
- [ ] 用户决定**何时、哪些文件**作为 V2 基线提交；实施者先检查 status/diff/log，不能把大量现存修改、`node_modules`、真实凭据或 evidence 盲目加入提交。没有该决定就不做基线提交，也不开始产品改动。
- [ ] 依 using-git-worktrees 在获准执行时确认隔离方式；本轮不创建 worktree、不切分支。以下命令全部从获准执行的 repo root 运行。
- [x] Bun：已解除精确版本锁，`verify`/`build` 接受 Bun >= 1.3.0（`scripts/pkgbuild/bun.go`）；系统 Bun 1.4.2 满足要求，`verify fast` 已通过。CI 的 setup-bun 仍固定 1.3.14 以保证 CI 可复现（同样满足下限），不再是本地要求。重新记录 fast/integration/race/platform、root tsc 的执行前基线；已有问题不得伪装成功或用删测试/放宽检查绕过。
- [ ] 用户决定后续 task 是否及何时提交。每个 task 的 GREEN/review 完成后停在可审阅 diff；不含默认 `git add` / `git commit` 动作。

### 0.3 歧义与解释（2026-10-07 已由用户审阅；第 2、3、5、6、7、9 条按审阅结论修订，并已同步进 spec R1.1）

1. **同模型声明不可验证**：不凭模型字符串判断同一模型；不同 upstream ID 可以不同，用户保证模型相同。不联网探测能力。
2. **generation 不等于切换次数（已确认）**：初始为 1，启动时选择失效也会加 1。人类输出写“代次 3”，不伪造另外一个切换计数；API 按 §7.2 原样使用 generation。spec R1.1 已修正 §7.1 示例。
3. **控制接口版本统一为 v2（已修订）**：保留真实 `/api/v2/snapshot|events`，切换接口为 `/api/v2/endpoints/{id}/selection`（spec R1.1 §7.2）。不造 v1/v3 别名。同发行 Core/CLI/TUI一起更新，旧结构明确拒绝。
4. **控制 POST 上限未指定数值且旧 handler 无此能力**：新 selection body 用固定 **4 KiB**（足够一个 64-byte provider ID），严格单 JSON object、单字段、无重复/尾随；超限 413。这是必要的安全实现细节、计划审阅点，不推广为新的可配置资源层。
5. **body 与校验顺序**：入站只拒绝指定七个顶层 bypass 字段；对 stream/messages/tools 保留必需结构校验，删除 top-level whitelist 和 reasoning_effort 值限制。stream_options及输出 token 检查使用配置覆盖后的有效值、选中模型 limit；不沿用 profile capability 开关。不要新增 temperature/reasoning_effort 枚举限制。**`n` 只能省略或为 1（已修订，spec R1.1 §6.5）**，其他值入站 400；因此响应 shape 保持现有单 choice 检查，finish_reason 读 index 0，不扩展多 choice。reasoning_field 不允许与 role/content/tool_calls/tool_call_id/name/refusal/function_call/audio 等标准结构键冲突（已确认，spec R1.1/R1.2 §4.2），在配置校验阶段拒绝。**R1.2 补充（已在 Task 2 之后的单独提交中实现）**：配置 body 顶层 `n` 只能是整数 1，配置校验时拒绝；`headers` 禁止 `Accept-Encoding`。Task 3 的组装后 `n` 检查仍然保留。
   **include_usage（已修订，spec R1.1 §6.4）**：统一配置优先，没有单键例外。先做两级顶层覆盖；合并后的有效请求若 `stream=true` 且仍缺 `stream_options.include_usage`，补 `true`；已有值（来自客户端或配置）原样保留。因此客户端 `false` 只在配置未覆盖 `stream_options` 时保留。
6. **纯 JSON 的 body（已修订）**：任意 TOML 表的自由键不做 schema whitelist，但只接受能直接表示为 JSON 的值：字符串、数字、布尔、数组、表。**TOML 日期时间类型、NaN、Inf 一律字段级拒绝**（spec R1.1 §4.2），不定义转换规则，不能成为延迟的请求期编码错误。
7. **凭据与启动（已修订，spec R1.1 §6.1）**：启动仅载入选择，不读取 upstream 密钥值；switch 包括幂等都按 §7.3 先校验；请求在会话锁内**先 resolve 选中密钥，再 Start 事务**。请求期 credential failure 返回 503 `credential_unavailable`，零写入（无 binding 更新、无 request row、无 inflight、无 completion），不自动换 provider。密钥只作为 Begin 的独立返回值交给派发，不进入 RequestSelection。
8. **错误原文与密钥安全**：按 §8.1 返回有界上游消息，但 §2.1“密钥不进入错误”优先；若上游回显本请求的已解析 key/Bearer，返回前局部遮蔽。只把局部过滤函数传 Relay，不把 key 或原文放进 RelayResult / typed error / completion。
9. **完成队列退化（已修订，spec R1.1 §8.3）**：`degraded` 只是首次失败时置位并回调一行日志的显示标记，**不再取消 worker、不再让后续 Enqueue 失败**。写失败：丢弃该条、继续处理下一条；队列满：只丢弃当前这一条（Enqueue 对这一条返回错误），之后照常入队。只有被丢弃的那几条留 inflight，下次启动恢复为 interrupted；no replay 不变。admission 与 ready 不受影响。
10. **dispatch 时间**：Start 时实际 RoundTrip 尚未发生。新 schema 的 `dispatch_at_ms` 可空；实际时间随 completion 写入（credential failure 按第 7 条不产生任何行），不新加第二次阻塞入站写操作，不把 receipt 假称 actual dispatch。队列丢失则该时间未知。
11. **finishing 只是显示**：以同会话最新**完成的响应**更新 finish_reason；usage-only frame / `[DONE]` 不覆盖已知 finish_reason；响应没有该字段则置未知。title 的 new_turn 可以更新绑定，迟到旧 completion 只刷新时间/finish，不改 provider；重启不从库推测 finish/inflight。并行瞬时显示允许观测误差，不影响路由。
12. **retention 与内存回收**：超过 14 天的 binding 清理不因 degraded 留下的 inflight 行永久禁止；历史请求无 binding 外键级联。内存协调项仅在无 holder/waiter/inflight 时回收；回收缓存不是重新路由，持久化 binding 始终重新加载。
13. **缓存成功标准**：本地只保证确定性历史与逐请求如实 usage，不保证服务商缓存命中。“每会话只有切过去后首请求 miss”只在逐项授权的真实验收中验证；失败需如实说明 upstream 缓存机制/模型差异，不靠 router 伪造 cached_tokens。

上述均能以当前机制落地，未发现需要先停下来决策的阻断性架构缺口；如审阅改变上述解释，先修计划而非自行改变 spec。

## 1. 文件边界与可编译过渡

这里是**一个有顺序的计划**：配置/存储/路由/协议为同一个热切换 deliverable 的组成部分，不能各自发布。Task 1–6 先提供真实可测替代；Task 7 接通 Core；Task 8–10 接通用户表面；Task 11 验收；Task 12 最终删旧/发布验证。没有“先删旧包导致全仓编译失败”的 task。

| 单元 | 路径/责任 |
|---|---|
| 引用与只读 resolver | 现有 `internal/credentials/ref.go`、`resolve.go`、`opencode.go`；新 `reference.go`、`file.go`、`path.go` |
| 新配置和 immutable graph | 新 `internal/config/loaded.go`、`internal/configured/routing_graph.go`、`url.go`；保留现有 path 检查机制和 revision 机制；Task 12 再删旧 graph/doc/profile 身份 |
| 严格请求与字节组装 | 新 `internal/gateway/request.go`、`internal/upstream/assemble.go`；复用 validate.go 中结构/工具 helper 和 jsonstrict；新入口不会调用旧 whitelist |
| 持久化 | 新 `internal/store/turns.go`、`selection.go`；改初始 SQL/检查/Complete/recovery/retention；新 schema 只有四张表 |
| 运行时路由与唯一切换 | 新 `internal/session/router.go`，含每 endpoint selection cell、现有 keyed-lock 模式、Begin/End/Switch/只读 observations，不另造 selection manager |
| Core 装配 | `internal/app/dispatch.go`、`serve.go`、`transport.go`；保留一次 RoundTrip 和现有 drain/timeout |
| 控制与 CLI | 新 `internal/control/selection.go`、`internal/app/use.go`；已有 auth、snapshot handler、control client、run.go |
| 观测与只读 TUI | `store/snapshot.go` → `app/snapshot*.go` → control DTO/OpenAPI/generated TS → TUI api/state/screens；日志独立 `internal/app/log.go` |
| 其他命令与发行 | init/integrate/list/doctor 的现有 app 文件；现有 verify/build/package/smoke 与 tests，不引入另一套 runner |

**过渡规则：**新类型用有意义的 `config.Loaded`、`configured.Graph`、`session.Router`、`store.TurnBinding`；不是旧配置兼容入口，也不添加模式开关。旧 `Config/Document/CompiledCurrentGraph/Service` 暂时保留，只为未迁完的调用者能编译；每个 owner 移植测试时删除其旧行为断言，保留安全/资源/协议回归。Task 4 改 schema 后，未移植 app/registry 的旧运行测试暂不代表新功能；逐 task 运行准确 scoped suite 和 `go build ./...`，Task 12 前不宣称全仓可发布。旧 SQL 函数仅编译存活、不在新路径执行；最终必须删净，不交付双配置/双请求模式。

所有新 API 都在下列 Interfaces 块定义。代码块为跨文件契约或局部实现片段；普通标准库 imports 由实现者按片段补齐，不要求把不同 package 的片段拼成一个文件。新增 helper 必须有实际使用与测试，不能先放空实现。

### Task 1：三种凭据引用与安全的文件密钥解析

**Files:**
- Modify: `internal/credentials/ref.go`, `internal/credentials/resolve.go`, `internal/credentials/resolve_test.go`, `internal/credentials/opencode.go`
- Create: `internal/credentials/reference.go`, `internal/credentials/path.go`, `internal/credentials/file.go`, `internal/credentials/reference_test.go`
- 复用来源：`internal/routeidentity/reference.go` 的路径规则；此时不删该文件，Task 12 才删除旧消费者。

**Interfaces:**
- Consumes: `platform.ReadPrivateFile(path string, max int64) ([]byte, error)`，现有 `credentials.Ref{Kind,Env,Path,ProviderID string}`，`Resolve(context.Context, Ref) (string,error)`。
- Produces: `KindFile = "file"`；`ParseReference(raw, authFile string) (Ref,error)`；`CredentialPathReason(path string, windows bool) string`；`SafeReason(err error) string`；`ValidKey(value string) bool`。以上均在 credentials 包；ParseReference 无 I/O，Resolve 才读值；SafeReason 只接受本包安全类别，否则固定原因。

- [ ] **Step 1：添加引用与文件 resolver 的 RED 测试。**

```go
func TestHotCredentialReferences(t *testing.T) {
    keyPath:=filepath.Join(t.TempDir(),"router-key")
    authPath:=filepath.Join(t.TempDir(),"auth.json")
    for _, tc := range []struct{ raw, auth, kind, env, path, id string }{
        {"{env:HOT_KEY}", "", "env", "HOT_KEY", "", ""},
        {"{file:"+keyPath+"}", "", "file", "", keyPath, ""},
        {"{opencode:commandcode2}", authPath, "opencode", "", authPath, "commandcode2"},
    } {
        ref, err := ParseReference(tc.raw, tc.auth)
        if err != nil || ref != (Ref{Kind:tc.kind, Env:tc.env, Path:tc.path, ProviderID:tc.id}) {
            t.Fatalf("reference kind mismatch: %v", err)
        }
    }
    for _, raw := range []string{"plain-secret-sentinel", "{env:}", "{file:relative}", "{file:/dev/null}", "{opencode:p}"} {
        if _, err := ParseReference(raw, ""); err == nil || strings.Contains(err.Error(), "plain-secret-sentinel") {
            t.Fatal("unsafe reference accepted or echoed")
        }
    }
}
func TestHotFileKey(t *testing.T) {
    dir := t.TempDir()
    if err := os.Chmod(dir, 0700); err != nil { t.Fatal(err) }
    path := filepath.Join(dir, "key")
    if err := os.WriteFile(path, []byte("synthetic-secret\r\n"), 0600); err != nil { t.Fatal(err) }
    value, err := Resolve(context.Background(), Ref{Kind:KindFile, Path:path})
    if err != nil || value != "synthetic-secret" { t.Fatal("file key unavailable") }
}
```

- [ ] **Step 2：运行 RED。** `go test ./internal/credentials -run '^TestHot' -count=1`，应因新 parser/KindFile 未定义失败，不能以平台 skip 当 RED。
- [ ] **Step 3：实现纯 parser 与有界 file resolver。** 沿用跨平台路径词法规则，绝对路径/设备/目录语法拒绝不 stat；引用须完整包在 `{...}` 中，不允许尾随文本。file 值仅去掉一个文件末尾 LF 或 CRLF，env 不自动 trim；所有解析结果在 Authorization 边界验证 1–8192 printable non-space ASCII。

```go
func resolveFile(ref Ref) (string, error) {
    raw, err := platform.ReadPrivateFile(ref.Path, 8194)
    if err != nil { return "", mapSourceError(err) }
    value:=string(raw)
    if strings.HasSuffix(value,"\r\n") {value=strings.TrimSuffix(value,"\r\n")} else {value=strings.TrimSuffix(value,"\n")}
    if !ValidKey(value) { return "", credErr(CodeFileInvalid, "credential file does not contain a valid API key") }
    return value, nil
}
func ValidKey(value string) bool {
    if len(value) < 1 || len(value) > 8192 { return false }
    for i := range value { if value[i] < 0x21 || value[i] > 0x7e { return false } }
    return true
}
```

在 Resolve 的统一出口调用 ValidKey；无效 key 的 error 不包含 value。保留 OpenCode 只解码选中 entry、只接受 `type=api`、最多一次本地 incomplete reread；不新增上游重试或密钥缓存。

- [ ] **Step 4：增加安全边界 RED→GREEN。** 用 table 测试 empty/8193-byte/internal whitespace/CRLF injection、private file symlink/目录/权限失败、选中 OAuth 失败、未选 entry 的非法 key 不影响选中 api entry。每个失败断言 SafeReason 不含 synthetic key；路径测试同时覆盖 POSIX、Windows drive/UNC/DOS devices，不因本机 darwin 跳过词法表。
- [ ] **Step 5：GREEN/review。** `go test ./internal/credentials -count=1 && go build ./...`；只确认本地读引用，没有真实 auth.json 访问。

### Task 2：严格新 TOML、不可变 graph 与入口 limit

**Files:**
- Create: `internal/config/loaded.go`, `internal/config/loaded_test.go`, `internal/configured/routing_graph.go`, `internal/configured/routing_graph_test.go`, `internal/configured/url.go`
- Modify: `internal/config/config.go`（复用 Server/Error/资源常量）, `internal/configured/path.go`, `internal/configured/revision.go`
- `configs/example-v2.toml` 的替换归 Task 10；Task 2 用上面的完整新格式 fixture，避免此时破坏仍由旧Parser读取的全仓共享fixture。
- 旧 `v2.go/document.go/graph.go` 此时保留编译，不把旧 schema 解码函数当新入口。

**Interfaces:**
- Consumes: Task 1 的 ParseReference/CredentialPathReason；现有严格 TOML tree+typed 双层检查、ID/prefix/URL规则。
- Produces: 如下完整跨任务数据契约；Graph maps 私有、输入和输出 maps/slices 都复制；Route 不可变使用，不包含密钥**值**。

```go
// package configured
type Limit struct { Context, Output int64 }
type ModelSpec struct { Limit Limit; Body map[string]json.RawMessage }
type ProviderSpec struct {
    ID, Name, API, BaseURL, ReasoningField string
    Credential credentials.Ref
    Headers map[string]string
    Body map[string]json.RawMessage
    Models map[string]ModelSpec
}
type Upstream struct { Provider, Model string }
type EndpointSpec struct {
    ID, PathPrefix, Default string
    Upstreams []Upstream
    Limit Limit // computed, never decoded from endpoint TOML
}
type GraphInput struct { DataAddr, ControlAddr string; Providers []ProviderSpec; Endpoints []EndpointSpec }
type Graph struct {
    providers map[string]ProviderSpec
    endpoints map[string]EndpointSpec
    byPath map[string]string
    dataAddr, controlAddr, publicRevision, privateRevision string
}
// 扩展现有configured.Error；Code供调用者分类，Path/Reason均安全且无配置值。
// type Error struct { Code, Path, Reason string }
type Route struct {
    EndpointID, ProviderID, UpstreamModel, API, BaseURL, ReasoningField string
    Credential credentials.Ref
    Headers map[string]string
    ProviderBody, ModelBody map[string]json.RawMessage
    Limit Limit
}
// CompileGraph(GraphInput) (*Graph,error)
// (*Graph).Route(endpointID, providerID string) (Route,error)
// (*Graph).Provider(id string) (ProviderSpec,bool)
// (*Graph).Endpoint(id string) (EndpointSpec,bool)
// (*Graph).Providers() []ProviderSpec; (*Graph).Endpoints() []EndpointSpec
// (*Graph).ResolvePath(rawRequestURI string) (RequestContext,error)
// (*Graph).PrivateRevision() string; (*Graph).PublicRevision() string
// CanonicalBaseURL(raw string) (string,error) // copied generic URL rules, not fixed-profile rules

// package config
type Loaded struct { SchemaVersion int; Server Server; Graph *configured.Graph }
// ParseLoaded(raw []byte) (Loaded,error)
// package app, first introduced in Task 7:
// loadRoutingConfig(path string) (config.Loaded,error)
```

- [ ] **Step 1：建立新格式的完整 fixture 与 RED。** Task 2 测试文件中的 `hotConfig` 是以下常量，其他 task 不隐式依赖该 unexported helper。

```go
const hotConfig = `schema_version = 2
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
[providers.a]
name = "A"
api = "openai-compatible"
base_url = "https://a.example.invalid/v1"
api_key = "{env:HOT_A}"
headers = { "x-opencode-session" = "{session}" }
[providers.a.models."deepseek/a"]
limit = { context = 1000000, output = 393216 }
[providers.b]
name = "B"
api = "openai-compatible"
base_url = "http://127.0.0.1:19002/v1"
api_key = "{env:HOT_B}"
reasoning_field = "reasoning"
[providers.b.models."deepseek-b"]
limit = { context = 262144, output = 32768 }
[endpoints.deepseek]
path_prefix = "/deepseek"
upstreams = [{provider="a", model="deepseek/a"}, {provider="b", model="deepseek-b"}]
default = "a"
`
func TestHotConfigLimits(t *testing.T) {
    doc, err := ParseLoaded([]byte(hotConfig))
    if err != nil { t.Fatal(err) }
    ep, ok := doc.Graph.Endpoint("deepseek")
    if !ok || ep.Limit != (configured.Limit{Context:262144, Output:32768}) { t.Fatal("minimum limits") }
    route, err := doc.Graph.Route("deepseek", "b")
    if err != nil || route.UpstreamModel != "deepseek-b" || route.ReasoningField != "reasoning" { t.Fatal("declared route") }
}
```

- [ ] **Step 2：运行 RED。** `go test ./internal/config ./internal/configured -run '^TestHot' -count=1`，新 API 未定义失败。
- [ ] **Step 3：实现 TOML decoder/graph。** File shape 与 spec §4.2 完全对应：顶层 schema/opencode_auth_file/server/providers/endpoints；provider 必填 name/api/base_url/api_key/models，可选 headers/body/reasoning_field；model 仅 limit/body；endpoint 仅 path_prefix/upstreams/default。tree 检查覆盖空表未知键、错误 scalar type、inline upstream 多余字段；body 子树为自由键，不对其递归做业务字段 whitelist。

```go
func minLimit(a, b Limit) Limit {
    return Limit{Context:min(a.Context,b.Context), Output:min(a.Output,b.Output)}
}
// CompileGraph 的 endpoint loop 中，从首 upstream 初始化 limit，再累积。
// 模型级 body 不预深合并；两级 raw JSON 表分别复制到 Route。
// package config
func fieldError(path, reason string) error {
    return &Error{Code:CodeInvalidSchema, Detail:path+": "+reason}
}
```

`fieldError` 放在 config 包（使用 `Error/CodeInvalidSchema`，不从 configured 反向 import config）；graph error 自带 `Path,Reason`，config 将其投影为安全字段级错误。不回显 TOML parser 原始行/明文 api_key。默认 ReasoningField=`reasoning_content`。模型 ID byte 范围 0x20–0x7e、1–256，不能沿用 canonical model ID regex。上游 HTTPS / HTTP literal 127.0.0.1 或 ::1 沿用 URL检查，拒绝用户信息/query/fragment/百分号/重定向式路径；不把新 `file` source 当旧 URL checker 的 unsupported source。

- [ ] **Step 4：加入禁止键、header 与 graph 约束 table RED→GREEN。** case 包含 schema1/3、旧 models/offerings/session/enabled/display_name、不存在 provider/model、同 provider 重复、空 upstream/default缺失/不在列表、api不支持、重复/保留 prefix、limit0/负数/output>context、模型256/257/nonASCII、合法 file/opencode 与缺 auth path、body 中的 NaN/Inf/TOML 日期时间（provider 级与 model 级都测）、`reasoning_field` 取 role/content/tool_calls/tool_call_id/name。所有失败含准确路径（含 upstream 数组索引），不含测试 secret。
- [ ] **Step 5：测试 header 的大小写/CRLF/同名重复。** 禁止 Authorization/Host/Content-Type/Content-Length/Accept、Connection/Keep-Alive/Proxy-Authenticate/Proxy-Authorization/TE/Trailer/Transfer-Encoding/Upgrade 以及 `Proxy-Connection`、`Accept-Encoding`（R1.2），大小写不敏感；header name 用 HTTP token语法，value拒绝CR/LF/NUL/control。User-Agent 可覆盖；`{session}` 以外文本不做替换。body 顶层 model/messages/stream 两级都拒绝，顶层 `n` 只能是整数 1（R1.2），嵌套同名允许。
- [ ] **Step 6：测试 immutable graph / revision / path。** 修改输入/返回 Headers/Body/Models/Upstreams 不影响下一次 Route；排序 keys 保证 revision 与 TOML 顺序无关；private revision包含引用/配置且绝无解析值，public只hash可展示投影。路径复用 RequestURI 原始规则；没有 `/v1` 根 fallback。不移植旧 offering/model容量作为新配置要求，继续 1MiB输入和快照静态预算。
- [ ] **Step 7：GREEN/review。** `go test ./internal/config ./internal/configured ./internal/credentials -count=1 && go build ./...`；新fixture只含portable env引用，不装填本机 auth 路径或真实 key。

### Task 3：请求轮次、宽进校验与保留 raw messages 的确定性组装

**Files:**
- Create: `internal/gateway/request.go`, `internal/gateway/request_test.go`, `internal/upstream/assemble.go`, `internal/upstream/assemble_test.go`
- Modify: `internal/gateway/validate.go`（ValidatedRequest/helper）, `internal/upstream/prepare.go`（新 PreparedRequest 所需字段）
- 旧 `configured_validate.go/configured_prepare.go` 暂时只为旧消费者编译，不把旧 profile 规则移植进新函数。

**Interfaces:**
- Consumes: `configured.Route`，`gateway.ValidatedRequest{Model string, Stream bool, Body json.RawMessage}`，Task 2 graph。
- Produces: ValidatedRequest 增加 `TurnKind string`；`gateway.ValidateRequest(raw []byte) (ValidatedRequest,error)`；`gateway.ValidateSelectedRequest(req ValidatedRequest, route configured.Route) (json.RawMessage,error)`；`upstream.AssembleBody(route configured.Route, raw json.RawMessage) (json.RawMessage,error)`；`upstream.PrepareRequest(route configured.Route, assembled json.RawMessage, credential, sessionHMAC string) (PreparedRequest,error)`。PreparedRequest 保留 URL/Header/Body/ExpectedStream，增加 ReasoningField，最终删除 Profile。ValidateSelectedRequest 无 credential/SQL/network；返回值是已经校验的冻结 body。

- [ ] **Step 1：轮次与宽进策略 RED。**

```go
func TestHotTurnAndUnknownField(t *testing.T) {
    for _, role := range []string{"user","system","assistant"} {
        raw := []byte(`{"model":"router","messages":[{"role":"`+role+`","content":"x"}],"top_p":0.8,"reasoning_effort":{"vendor":"any"}}`)
        req, err := ValidateRequest(raw)
        want := "new_turn"; if role == "assistant" { want = "continuation" }
        if err != nil || req.TurnKind != want { t.Fatalf("role=%s: %v",role,err) }
    }
    if _, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}],"provider":"b"}`)); err == nil {
        t.Fatal("bypass accepted")
    }
    for _, n := range []string{`1`} {
        if _, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}],"n":`+n+`}`)); err != nil { t.Fatalf("n=%s rejected: %v", n, err) }
    }
    for _, n := range []string{`2`, `0`, `null`, `"1"`} {
        if _, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}],"n":`+n+`}`)); err == nil { t.Fatalf("n=%s accepted", n) }
    }
}
```

- [ ] **Step 2：运行 RED。** `go test ./internal/gateway ./internal/upstream -run '^TestHot' -count=1`。
- [ ] **Step 3：实现结构验证，不再 whitelist。** 先严格UTF-8/重复键/depth64/8MiB/单JSONobject；model=`router`，messages非空合法role，复用工具序列检查；只以 messages 最后 role 得到 TurnKind。普通消息额外字段保留，使自定义 reasoning_field 冲突检查能在 selected阶段完成。content/tool_calls等标准结构仍检查，不解码工具 arguments 内部JSON。工具循环中途 user/system按新轮；tool tail必须有匹配前序，不能为了轮次单测放过无效历史。

```go
for _, key := range []string{"provider","models","route","transforms","plugins","base_url","api_key"} {
    if _, exists := top[key]; exists { return ValidatedRequest{}, errf(CodeUnsupportedParam,"routing override is not allowed") }
}
if raw, ok := top["n"]; ok && string(bytes.TrimSpace(raw)) != "1" { // spec R1.1 §6.5：唯一的原样转发例外
    return ValidatedRequest{}, errf(CodeUnsupportedParam,"n must be omitted or 1")
}
var tail struct { Role string `json:"role"` }
if err := json.Unmarshal(messages[len(messages)-1], &tail); err != nil { return ValidatedRequest{}, errf(CodeInvalidMessages,"invalid final message") }
turn := "continuation"
if tail.Role == "user" || tail.Role == "system" { turn = "new_turn" }
```

- [ ] **Step 4：添加 raw byte/覆盖顺序 RED。**

```go
func TestHotAssemblyPreservesMessages(t *testing.T) {
    history := `[ { "role" : "user", "content" : "<x>\u4e2d", "extra":9007199254740993 } ]`
    raw := json.RawMessage(`{"model":"router","messages":`+history+`,"stream":true,"stream_options":{"include_usage":false},"vendor":{"client":1}}`)
    route := configured.Route{UpstreamModel:"deepseek/a", ReasoningField:"reasoning_content",
        ProviderBody:map[string]json.RawMessage{"vendor":json.RawMessage(`{"provider":1,"keep":2}`),"stream_options":json.RawMessage(`{"include_usage":true}`)},
        ModelBody:map[string]json.RawMessage{"vendor":json.RawMessage(`{"model":3}`)}}
    first, err := AssembleBody(route,raw); if err != nil { t.Fatal(err) }
    var top map[string]json.RawMessage
    if err := json.Unmarshal(first,&top); err != nil { t.Fatal(err) }
    if string(top["messages"]) != history || string(top["vendor"]) != `{"model":3}` { t.Fatal("raw/deep-merge regression") }
    if string(top["stream_options"]) != `{"include_usage":true}` { t.Fatal("config stream_options must win") }
    for i:=0; i<20; i++ { next,err:=AssembleBody(route,raw); if err!=nil || !bytes.Equal(first,next) { t.Fatal("nondeterministic") } }
    plain := configured.Route{UpstreamModel:"deepseek/a", ReasoningField:"reasoning_content"}
    for _, tc := range []struct{ client, want string }{
        {`,"stream_options":{"include_usage":false}`, `{"include_usage":false}`}, // 配置未覆盖：保留客户端 false
        {``, `{"include_usage":true}`},                                         // 缺失：补 true
    } {
        out, err := AssembleBody(plain, json.RawMessage(`{"model":"router","messages":`+history+`,"stream":true`+tc.client+`}`)); if err != nil { t.Fatal(err) }
        var got map[string]json.RawMessage
        if err := json.Unmarshal(out,&got); err != nil || string(got["stream_options"]) != tc.want { t.Fatalf("include_usage %q", tc.client) }
    }
}
```

- [ ] **Step 5：实现排序对象 writer 与组装。** 顶层 map存RawMessage，以raw输入开始；model替换，provider body、model body各覆盖同名顶层。合并后的有效结果若stream=true且缺include_usage才补true，已有值原样保留，不追溯客户端原值（spec R1.1 §6.4，没有单键例外）；有效非bool/null等400。嵌套对象一律整体替换。reasoning只改assistant的指定键，冲突即400；不按刚切换/时间/随机/旧provider删除历史。无实际改名时 `messages` 原raw值直接写入，连压紧/HTML转义也不做。

```go
func marshalRawObject(top map[string]json.RawMessage) json.RawMessage {
    keys:=make([]string,0,len(top)); for k:=range top { keys=append(keys,k) }; sort.Strings(keys)
    var out bytes.Buffer; out.WriteByte('{')
    for i,k:=range keys {
        if i>0 { out.WriteByte(',') }; key,_:=json.Marshal(k)
        out.Write(key); out.WriteByte(':'); out.Write(top[k])
    }
    out.WriteByte('}'); return out.Bytes()
}
```

仅合法JSON raw进入该writer；reasoning需要改名时才marshal受影响message，未改消息raw不动。重建array确定性，无重复键。ValidateSelectedRequest先AssembleBody，再验证有效输出限制/stream_options/reasoning冲突；返回安全gateway错误，**不要**把合法unknown顶层字段再次交旧whitelist。

- [ ] **Step 6：测试 headers、usage补齐和双字段。** table覆盖 stream_options absent/empty/false/true、provider配置false/model覆盖false、客户端false与配置true冲突时为配置的true、配置未覆盖时保留客户端false（上面已有实际测试）、其他嵌套整体替换、assistant `reasoning_content`+`reasoning`（含null仍冲突）、目标默认字段时不冲突、没有reasoning时整个history字节不变。PrepareRequest仅从Route生成头，`strings.ReplaceAll(value,"{session}",sessionHMAC)`；默认头后应用允许的provider头，User-Agent可覆盖；不接受客户端headers。凭据为空/不安全返回安全错误，不返回Header用于错误日志。
- [ ] **Step 7：补工具/严格JSON回归。** 覆盖多个并行tool_calls及逐个tool结果、assistant continuation、tool循环插user、重复嵌套键、65层深度、invalidUTF-8、body超限、原始大整数/科学计数法；selected检查失败不得留DB row的测试归Task5。
- [ ] **Step 8：GREEN/review。** `go test ./internal/gateway ./internal/upstream ./internal/jsonstrict -count=1 && go build ./...`。有效include_usage在selected阶段校验，不在入站阶段先拒绝一个会被配置合法覆盖的值。

### Task 4：全新 SQLite schema、事务写入、保留与恢复

**Files:**
- Modify: `internal/store/migrations/001_initial.sql`, `internal/store/migrations.go`, `internal/store/sqlite.go`, `internal/store/requests.go`, `internal/store/recovery.go`, `internal/store/retention.go`, `internal/store/store_test.go`, `internal/store/recovery_test.go`, `internal/store/retention_test.go`, `internal/store/completion_queue_test.go`
- Create: `internal/store/turns.go`, `internal/store/selection.go`, `internal/store/hot_switch_test.go`
- Delete SQL in this task: `internal/store/migrations/002_registry_foundation.sql`, `internal/store/migrations/003_configured_binding_identity.sql`（同时更新embed列表，不先孤立删文件）。
- 移植 store 测试：`configured_bindings_test.go`, `configured_schema_test.go`, `configured_snapshot_test.go`, `preflight_snapshot_test.go`；移除旧registry/旧migration/TTL专属断言，保留preflight/权限/rollback/null/约束损坏检查；源码旧registry依赖最后删。

**Interfaces:**
- Consumes: `Store.Open/Close`、existing SQLite immediate transaction/private pools/error分类；没有credential/graph依赖。
- Produces: 以下store-owned类型与方法；Selection row不存config/ref/key。

```go
type EndpointSelection struct { EndpointID, ProviderID string; Generation, SelectedAtMS int64 }
type TurnBinding struct { SessionHash, EndpointID, ProviderID string; CreatedAtMS, LastActivityAtMS int64 }
type TurnStartInput struct {
    RequestID string; Binding TurnBinding; UpstreamModel, ConfigRevision, TurnKind, Decision string
    SelectionGeneration, StartedAtMS int64
}
type TurnRequestRecord struct {
    RequestID, SessionHash, EndpointID, ProviderID, UpstreamModel, ConfigRevision, TurnKind, Decision string
    SelectionGeneration, StartedAtMS int64
    DispatchAtMS, FirstByteAtMS, FinishedAtMS, RecoveredAtMS, DurationMS, TTFTMS, UpstreamStatus *int64
    Status, CommitState string; ErrorCode *string
    PromptTokens, CachedTokens, OutputTokens *int64; UsageState *string
}
// (*Store).LoadEndpointSelection(ctx context.Context, endpointID string) (EndpointSelection,error)
// (*Store).PutEndpointSelection(ctx context.Context, row EndpointSelection) error
// (*Store).LoadTurnBinding(ctx context.Context, hash, endpoint string) (TurnBinding,error)
// (*Store).StartTurn(ctx context.Context, in TurnStartInput) error
// (*Store).LoadTurnRequest(ctx context.Context, id string) (TurnRequestRecord,error)
// (*Store).Complete(ctx context.Context, c Completion) error
// Completion保留RequestID/terminal/timing/Usage，新增DispatchAtMS *int64；最终删除所有费用和BindingGeneration字段。
// (*Store).RecoverInterrupted(ctx context.Context) error
// (*Store).RunRetention(ctx context.Context, nowMS int64) (int,error)
```

- [ ] **Step 1：新库形状/事务回滚 RED。**

```go
func TestHotStartRollback(t *testing.T) {
    st,err:=Open(filepath.Join(t.TempDir(),"router.db")); if err!=nil { t.Fatal(err) }; defer st.Close()
    ctx:=context.Background()
    b:=TurnBinding{SessionHash:strings.Repeat("a",64),EndpointID:"deepseek",ProviderID:"a",CreatedAtMS:1000,LastActivityAtMS:1000}
    in:=TurnStartInput{RequestID:strings.Repeat("1",32),Binding:b,UpstreamModel:"deepseek/a",ConfigRevision:strings.Repeat("b",64),TurnKind:"new_turn",Decision:"new_session",SelectionGeneration:1,StartedAtMS:1000}
    if err:=st.StartTurn(ctx,in); err!=nil { t.Fatal(err) }
    in.Binding.ProviderID="b"; in.Decision="follow_selection"; in.SelectionGeneration=2
    if err:=st.StartTurn(ctx,in); err==nil { t.Fatal("duplicate request accepted") }
    got,err:=st.LoadTurnBinding(ctx,b.SessionHash,b.EndpointID)
    if err!=nil || got.ProviderID!="a" { t.Fatal("partial binding mutation") }
}
```

- [ ] **Step 2：运行 RED。** `go test ./internal/store -run '^TestHot' -count=1`。
- [ ] **Step 3：重写唯一初始schema与surface检查。** 请求columns准确为 Interfaces 的字段（snake_case，CommitState列为downstream_commit_state）；只保留四表，migration版本1/checksum新字节；不ALTER旧库，不删除用户数据库，旧校验和/表面拒绝且preserve原字节/sidecars。

```sql
CREATE TABLE endpoint_selection (
  endpoint_id TEXT PRIMARY KEY NOT NULL,
  provider_id TEXT NOT NULL,
  generation INTEGER NOT NULL CHECK(generation >= 1),
  selected_at_ms INTEGER NOT NULL CHECK(selected_at_ms >= 0)
);
CREATE TABLE session_bindings (
  session_hash TEXT NOT NULL,
  endpoint_id TEXT NOT NULL,
  provider_id TEXT NOT NULL,
  created_at_ms INTEGER NOT NULL,
  last_activity_at_ms INTEGER NOT NULL,
  PRIMARY KEY(session_hash, endpoint_id)
);
```

request_records含request_id主键、hash/endpoint/provider/upstream_model/turn_kind/decision/selection_generation/config_revision/started必填，dispatch/first_byte/finished/recovered/duration/ttft/upstream_status/error_code/token/usage可空，status及commit有CHECK；turn_kind仅new_turn/continuation，decision仅五个表值，usage/terminal/非负与cached≤prompt保留。Store输入和row读取验证HMAC=64 lowercase hex、requestID=32 lowercase hex、endpoint/provider ID规则、upstream模型1–256 printable ASCII、revision64-hex、error code安全64-byte形式及SQLite typeof；不要让损坏行/驱动文本进入日志。索引为started、finished、hash+endpoint、binding last_activity；日聚合可用provider+started索引，不新增聚合表。没有local_model/target/fingerprint/binding_generation/dispatch_band/identity/费用列，没有binding FK级联历史删除。

- [ ] **Step 4：实现StartTurn和Complete。** StartTurn一个immediate事务先capacity/输入检查、UPSERT binding（保留最初created、MAX activity、允许更换provider），再insert request；任何一步/commit失败rollback。Complete按request_id取冻结hash/endpoint，更新仅inflight，重复completion no-op；只MAX更新同key的activity，绝不重写provider或判断旧generation。

```sql
INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms)
VALUES(?,?,?,?,?) ON CONFLICT(session_hash,endpoint_id) DO UPDATE SET
 provider_id=excluded.provider_id,
 last_activity_at_ms=MAX(session_bindings.last_activity_at_ms,excluded.last_activity_at_ms);
UPDATE session_bindings SET last_activity_at_ms=MAX(last_activity_at_ms,?)
 WHERE session_hash=? AND endpoint_id=?;
```

PutEndpointSelection只更新此row，有界generation/int64溢出拒绝；同endpoint序列由Router锁保证，SQLite事务提供持久化。Store不自动替换default。

- [ ] **Step 5：加入迟到完成和恢复 RED→GREEN。** A请求Start→B新轮Start→A完成，binding仍B且A row provider仍A；重开后RecoverInterrupted将inflight标interrupted/commit unknown/recovered time，不造finish/ttft/usage/dispatch、不重放、不改变provider；重复恢复幂等。nullable真正unknown与已知0区分。
- [ ] **Step 6：扩展RunRetention。** 每次各有界1000条，request14天/50000终态规则保持，inflight不删；binding活动超过14天删除，不能把遗留inflight当无限活跃。返回两个删除数之和供现有drain loop继续；10000 binding cap回收只用14天，不再24h。测试截止边界、50001条终态、inflight保护、binding清理后历史仍在、空绑定continuation由Task5 forced_switch。
- [ ] **Step 7：GREEN/review。** `go test ./internal/store -count=1 && CGO_ENABLED=0 go test ./internal/store -count=1 && go build ./...`。旧store SQL helper暂存编译但新API不能调用；明确未迁app tests的旧schema失败，不假称全仓绿色。

### Task 5：持久化 selection 的发布、按轮决定与会话内存生命周期

**Files:**
- Create: `internal/session/router.go`, `internal/session/router_test.go`
- Modify/reuse: `internal/session/service.go` 的锁算法、`internal/session/observations.go` 的安全投影；旧Service路径最后清理，不删除 `internal/session/identity.go`。

**Interfaces:**
- Consumes: Task 2 Graph，Task 3 ValidateSelectedRequest，Task 4 Selection/TurnBinding/StartTurn。
- Produces: 唯一切换函数及冻结请求Selection；Begin 在会话锁内、写库**之前**解析选中密钥（spec R1.1 §6.1），密钥作为独立返回值交给派发，**不进入** RequestSelection。

```go
type RouterDeps struct {
    Graph *configured.Graph; Store *store.Store; Now func() time.Time
    ResolveCredential func(context.Context,credentials.Ref)(string,error)
    NewRequestID func()(string,error)
    SaveSelection func(context.Context,store.EndpointSelection) error // nil=真实PutEndpointSelection；窄测试seam
}
type RequestSelection struct {
    Route configured.Route; Current store.EndpointSelection
    SessionHMAC, RequestID, TurnKind, Decision string
    StartedAt time.Time; Body json.RawMessage
}
type SwitchResult struct {
    Endpoint, Previous, Current string; Changed bool; Generation int64; SelectedAt time.Time
    FinishingSessions map[string]int64
}
type RuntimeObservation struct {
    SessionHMAC, EndpointID, ProviderID string
    Inflight, LastActivityMS int64; FinishReason *string
}
type StartupSelection struct { Selection store.EndpointSelection; PreviousInvalid *string }
type turnKey struct { SessionHMAC, EndpointID string }
type turnState struct { mu sync.Mutex; refs int; observation atomic.Pointer[RuntimeObservation] }
type Router struct {
    graph *configured.Graph; store *store.Store; now func() time.Time
    resolve func(context.Context,credentials.Ref)(string,error)
    newID func()(string,error)
    saveSelection func(context.Context,store.EndpointSelection) error
    selections map[string]*selectionCell; startup []StartupSelection
    mapMu sync.Mutex; states map[turnKey]*turnState
    credMu sync.Mutex; observedCredentials map[string]credentialObservation
}
// selectionCell在Step4定义，credentialObservation是现有observations.go中的安全state/time类型。
// (*Router).acquire(key turnKey,now time.Time)(*turnState,error)
// (*Router).release(state *turnState)
// NewRouter(RouterDeps) (*Router,error) // 在监听前加载选择，失败不给部分Router
// (*Router).Begin(ctx context.Context, endpointID, hash string, request gateway.ValidatedRequest, receipt time.Time) (*RequestSelection, string, error)
//   第二个返回值是选中 provider 的密钥：决定→目标检查→resolve→StartTurn；resolve 失败返回 credential_unavailable 且零写入
// (*Router).End(sel *RequestSelection, activity time.Time, finishReason *string)
// (*Router).Switch(ctx context.Context, endpointID, providerID string) (SwitchResult,error)
// (*Router).CurrentSelection(endpointID string) (store.EndpointSelection,bool)
// (*Router).StartupSelections() []StartupSelection
// (*Router).Observations() []RuntimeObservation
// (*Router).FinishingSessions(endpointID string, currentProvider string) map[string]int64
// (*Router).ResolveSelected(ctx context.Context, route configured.Route) (string,error) //只解析route.Credential；记安全credential observation；Begin与Switch内部共用，派发层不再单独调用
// (*Router).CredentialObservations() []ConfiguredCredentialObservation
```

session错误保留 `*session.Error{Code,Detail}` 安全形式：endpoint_not_found/provider_not_in_endpoint/credential_unavailable/store_unavailable/session_capacity。不再binding_target_changed/409；route不存在按表forced_switch，不把DB错误误当missing。

- [ ] **Step 1：给五行路由矩阵写RED，测试helper本task完整定义。**

```go
func hotRouter(t *testing.T) (*Router,*store.Store) {
    t.Helper()
    in:=configured.GraphInput{DataAddr:"127.0.0.1:8787",ControlAddr:"127.0.0.1:8788"}
    for _,id:=range []string{"a","b"} {
        in.Providers=append(in.Providers,configured.ProviderSpec{ID:id,Name:id,API:"openai-compatible",BaseURL:"https://"+id+".example.invalid/v1",ReasoningField:"reasoning_content",Credential:credentials.Ref{Kind:"env",Env:"HOT_"+strings.ToUpper(id)},Models:map[string]configured.ModelSpec{"deepseek":{Limit:configured.Limit{Context:8192,Output:4096}}}})
    }
    in.Endpoints=[]configured.EndpointSpec{{ID:"deepseek",PathPrefix:"/deepseek",Default:"a",Upstreams:[]configured.Upstream{{Provider:"a",Model:"deepseek"},{Provider:"b",Model:"deepseek"}}}}
    g,err:=configured.CompileGraph(in); if err!=nil { t.Fatal(err) }
    st,err:=store.Open(filepath.Join(t.TempDir(),"router.db")); if err!=nil { t.Fatal(err) }; t.Cleanup(func(){st.Close()})
    r,err:=NewRouter(RouterDeps{Graph:g,Store:st,ResolveCredential:func(context.Context,credentials.Ref)(string,error){return "synthetic-key",nil}})
    if err!=nil { t.Fatal(err) }; return r,st
}
func TestHotTurnBinding(t *testing.T) {
    r,st:=hotRouter(t); ctx:=context.Background(); hash:=strings.Repeat("a",64)
    request:=func(role string) gateway.ValidatedRequest {
        q,err:=gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"`+role+`","content":"x"}]}`)); if err!=nil {t.Fatal(err)}; return q
    }
    first,_,err:=r.Begin(ctx,"deepseek",hash,request("user"),time.Now()); if err!=nil {t.Fatal(err)}
    if first.Decision!="new_session" {t.Fatal(first.Decision)}; r.End(first,time.Now(),nil)
    if _,err:=r.Switch(ctx,"deepseek","b"); err!=nil {t.Fatal(err)}
    cont,_,err:=r.Begin(ctx,"deepseek",hash,request("assistant"),time.Now()); if err!=nil {t.Fatal(err)}
    if cont.Route.ProviderID!="a" || cont.Decision!="turn_continuation" || cont.Current.Generation!=2 {t.Fatal("continuation lost frozen facts")}
    r.End(cont,time.Now(),nil)
    next,_,err:=r.Begin(ctx,"deepseek",hash,request("user"),time.Now()); if err!=nil {t.Fatal(err)}
    got,err:=st.LoadTurnBinding(ctx,hash,"deepseek")
    if err!=nil || got.ProviderID!="b" || next.Decision!="follow_selection" {t.Fatal("new turn did not follow")}; r.End(next,time.Now(),nil)
}
```

- [ ] **Step 2：运行RED。** `go test ./internal/session -run '^TestHot' -count=1`。
- [ ] **Step 3：实现启动选择三分支。** 有效saved原样；无row default/gen1；saved不再upstreams default/gen+1，StartupSelection记invalid旧provider用于日志/status。仅missing用默认，其他读/写错终止启动。一个入口的valid selection不会被另一个入口默认覆盖；未配置endpoint的历史selection不展示，不创建清理迁移。
- [ ] **Step 4：实现切换提交顺序并做暂停屏障测试。**

```go
type selectionCell struct {
    switchMu sync.Mutex
    current atomic.Pointer[store.EndpointSelection]
}
// Switch内先找到cell，然后：
cell.switchMu.Lock()
defer cell.switchMu.Unlock()
route,err:=r.graph.Route(endpointID,providerID); if err!=nil { return SwitchResult{}, err }
if _,err:=r.ResolveSelected(ctx,route); err!=nil { return SwitchResult{},err }
previous:=*cell.current.Load()
if previous.ProviderID==providerID { return r.switchResult(previous,previous,false),nil }
next:=store.EndpointSelection{EndpointID:endpointID,ProviderID:providerID,Generation:previous.Generation+1,SelectedAtMS:r.now().UTC().UnixMilli()}
if err:=r.saveSelection(ctx,next); err!=nil { return SwitchResult{},sessionErr("store_unavailable","selection persistence is unavailable") }
cell.current.Store(&next)
return r.switchResult(previous,next,true),nil
```

`switchResult(previous,next store.EndpointSelection,changed bool) SwitchResult` 是本task私有helper，只从row组装+FinishingSessions，不再次读取current。先检查MaxInt64再加代次；保留credential校验即使幂等，不缓存值。FinishingSessions只读取atomic observation，不能等待session锁；成功后app层打一行switch日志，不在此另造审计表。

测试使用RouterDeps.SaveSelection包住**真实**st.PutEndpointSelection：commit后通知channel并等待release，断言库为B、CurrentSelection仍A，Begin得到完整A；释放后Current为B。另用st.Close制造write失败，内存代次/provider/time均不变。重建Router读取B证明commit→publish间崩溃恢复，不实际杀本测试进程。可执行的关键屏障测试如下（复用本task已经定义的hotRouter）：

```go
func TestHotCommitBeforePublish(t *testing.T) {
    r,st:=hotRouter(t)
    committed,release:=make(chan struct{}),make(chan struct{})
    var once sync.Once
    unblock:=func(){once.Do(func(){close(release)})}; defer unblock()
    r.saveSelection=func(ctx context.Context,row store.EndpointSelection) error {
        if err:=st.PutEndpointSelection(ctx,row); err!=nil {return err}
        close(committed)
        select {case <-release:return nil; case <-ctx.Done():return ctx.Err()}
    }
    ctx,cancel:=context.WithTimeout(context.Background(),5*time.Second); defer cancel()
    done:=make(chan error,1)
    go func(){_,err:=r.Switch(ctx,"deepseek","b"); done<-err}()
    select {case <-committed:case <-ctx.Done():t.Fatal("commit barrier timeout")}
    saved,err:=st.LoadEndpointSelection(ctx,"deepseek"); if err!=nil || saved.ProviderID!="b" {t.Fatal("write missing")}
    current,ok:=r.CurrentSelection("deepseek"); if !ok || current.ProviderID!="a" {t.Fatal("premature publication")}
    req,err:=gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}]}`)); if err!=nil {t.Fatal(err)}
    sel,_,err:=r.Begin(ctx,"deepseek",strings.Repeat("c",64),req,time.Now()); if err!=nil {t.Fatal(err)}
    if sel.Route.ProviderID!="a" || sel.Current.Generation!=1 {t.Fatal("mixed selection")}; r.End(sel,time.Now(),nil)
    unblock()
    select {case err:=<-done:if err!=nil {t.Fatal(err)};case <-ctx.Done():t.Fatal("publication timeout")}
    current,ok=r.CurrentSelection("deepseek"); if !ok || current.ProviderID!="b" || current.Generation!=2 {t.Fatal("publication missing")}
}
```

- [ ] **Step 5：实现Begin的短会话锁与事务。** key为 `(hash,endpointID)`，不能再local_model。acquire先map锁、放开再state锁，defer先unlock再release；没有锁跨网络/Relay。**在state锁内、决定前只load一次** `cell.current`；LoadTurnBinding后按五行表决定provider；Graph.Route取目标模型/配置；ValidateSelectedRequest返回冻结Body；成功后**仍在state锁内**调用ResolveSelected解析目标Route的密钥，失败返回credential_unavailable且零写入（不调用StartTurn、不增inflight、不改内存或持久binding）；成功才NewRequestID/StartTurn。事务失败503，不增inflight、不改内存binding；成功先更新state provider/activity/inflight，再返回Selection（无key）和独立的key。continuation绑定旧provider时仍记录本请求读到的current代次，不把它误当bound provider代次。

```go
current:=*cell.current.Load() // 本请求唯一读取点
provider,decision:=current.ProviderID,"new_session"
if binding!=nil {
    if req.TurnKind=="continuation" {
        if _,err:=r.graph.Route(endpointID,binding.ProviderID); err==nil {provider,decision=binding.ProviderID,"turn_continuation"} else {decision="forced_switch"}
    } else if binding.ProviderID==current.ProviderID {decision="same_provider"} else {decision="follow_selection"}
} else if req.TurnKind=="continuation" {decision="forced_switch"}
```

除了明确route缺失，Graph错误不能吞成forced_switch。End只减inflight/MAX activity/记录最近响应finish，不改binding/provider/selection，不把旧响应迟到当重新绑定。Observations在map锁内读immutable atomic快照，无SQL/state锁嵌套；回收不使用24h决定。

- [ ] **Step 6：补完整矩阵/例外RED→GREEN。** same_provider、无binding continuation、removed bound provider forced、>24h仍continuation旧provider、14d清理后forced、同hash不同endpoint、两个同时new_turn；title新轮后continuation跟B（明确例外）；工具中途user跟B。配置B自定义reasoning字段冲突时Start未调用/无row/旧binding不变；检查effective output limit失败也零写入。Begin只解析实际Route的ref（未选provider的坏auth/OAuth条目不影响）；new_turn跟随B但B密钥缺失→503、无row、binding仍为A；continuation绑定A但A密钥缺失→503、无row、不换B。
- [ ] **Step 7：锁与幂等失败测试。** 相同endpoint Switch串行代次、不同endpoint在A credential屏障阻塞时B仍能切；同provider但key丢失返回credential_unavailable、generation不动。并发End/Observations/Switch/Begin不死锁；旧response End不覆盖title建立的新provider。新进程finishing为空、durable绑定继续有效。
- [ ] **Step 8：GREEN/review。** `go test ./internal/session -run '^TestHot|^TestIdentify' -count=1 && go test -race ./internal/session -run '^TestHot' -count=1 && go build ./...`。旧Service tests仍依赖旧schema，Task12移植后才运行全session套件；这里不冒称它们通过。核对锁图：Switch只有endpoint锁→credential/SQL→atomic；Begin只有session锁→本地credential读取→SQL，绝不获取endpoint切换锁；read observation不持有endpoint/state互锁。SQLite短写事务仍由数据库串行，这是持久化机制，不增加全局切换锁。

### Task 6：配置驱动响应、finish_reason、usage与错误透传

**Files:**
- Modify: `internal/gateway/relay.go`, `internal/gateway/chat_shape.go`, `internal/gateway/relay_test.go`, `internal/gateway/chat_shape_test.go`, `internal/upstream/profile.go`, `internal/usage/normalize.go`, `internal/usage/usage.go`
- Create: `internal/gateway/hot_response_test.go`, `internal/usage/hot_usage_test.go`

**Interfaces:**
- Consumes: Task3 PreparedRequest.ReasoningField、frozen providerID；已有SSE scanner/transformEvent/replaceDataLines/committer/limits。
- Produces: `RelayOptions` 增加 `ProviderID, ReasoningField string; RedactError func(string) string`；`RelayResult` 增加 `FinishReason *string`；不保存error原文。`usage.NormalizeChat(raw json.RawMessage) (Usage,UsageState,error)`。最终删除profile-driven table；过渡期旧Profile字段只供未迁测试编译，新分支从新配置驱动。

- [ ] **Step 1：上游HTTP状态表与cache优先级RED。**

```go
func TestHotUpstreamStatus(t *testing.T) {
    for _,tc:=range []struct{ upstream,want int; code string }{
        {401,401,"upstream_auth_failed"},{403,403,"upstream_auth_failed"},
        {429,429,"upstream_rate_limited"},{400,400,"upstream_rejected"},
        {422,422,"upstream_rejected"},{500,502,"upstream_unavailable"},{599,502,"upstream_unavailable"},
    } {
        w:=httptest.NewRecorder()
        resp:=&http.Response{StatusCode:tc.upstream,Header:http.Header{"Content-Type":{"application/json"}},Body:io.NopCloser(strings.NewReader(`{"error":{"message":"context too long"}}`))}
        result,err:=Relay(context.Background(),w,resp,RelayOptions{RequestID:"hot-request",ProviderID:"a",ReasoningField:"reasoning_content"})
        if err==nil || w.Code!=tc.want || result.ErrorCode!=tc.code || !strings.Contains(w.Body.String(),"[a] context too long") {t.Fatalf("status %d",tc.upstream)}
    }
}
func TestHotCacheFallback(t *testing.T) {
    u,state,err:=NormalizeChat(json.RawMessage(`{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":8}`))
    if err!=nil || state!=UsageComplete || u.CachedTokens==nil || *u.CachedTokens!=0 {t.Fatal("primary known zero")}
    u,state,err=NormalizeChat(json.RawMessage(`{"prompt_tokens":10,"completion_tokens":2,"prompt_cache_hit_tokens":8}`))
    if err!=nil || state!=UsageComplete || u.CachedTokens==nil || *u.CachedTokens!=8 {t.Fatal("DeepSeek fallback")}
}
```

- [ ] **Step 2：运行RED。** `go test ./internal/gateway ./internal/usage -run '^TestHot' -count=1`。
- [ ] **Step 3：把mapping替换为配置值，同时保留标准响应校验。** new Relay分支总是shape-check，不把reasoning当generic unsupported；mapping={UpstreamField:options.ReasoningField,LocalField:"reasoning_content"}。SSE逐event/nonstream整对象复用transform；reasoning_details和未知字段转发，不保留OpenRouter RequiresDetails。非改名响应继续raw pass-through。双字段响应碰撞安全失败，未commit502、已commit终止，不产生DONE。

```go
mapping:=upstream.ReasoningMapping{UpstreamField:options.ReasoningField,LocalField:"reasoning_content"}
// observeFinish在验证后从choices的index=0读取非null finish_reason：
var choices []struct { Index int `json:"index"`; FinishReason *string `json:"finish_reason"` }
if json.Unmarshal(top["choices"],&choices)==nil {
    for _,c:=range choices { if c.Index==0 && c.FinishReason!=nil {v:=*c.FinishReason; r.res.FinishReason=&v} }
}
```

choice shape**保持现有单choice检查**（入站已限定n=1，spec R1.1 §6.5）；stream空choices只允许usage。FinishReason只进入RelayResult/内存observation，不进入store.Completion、RelayError或数据库；最后usage frame和DONE不重置。

- [ ] **Step 4：实现有界上游消息提取与状态映射。** error body固定64KiB读取上限，读cap+1检测超限，超限整体用安全固定说明，不能把截断的key片段反射出来；先JSON error.message string，否则文本。invalidUTF-8替换后去control，按rune边界限**2KiB**，再加 `[provider] `。body读取错误用安全固定消息，不暴露底层err。redact在截断前执行，避免partial credential泄露；typed RelayError始终仅code/安全detail。

```go
func truncateUTF8(s string, max int) string {
    if len(s)<=max {return s}; end:=max
    for end>0 && !utf8.RuneStart(s[end]) {end--}; return s[:end]
}
// 401/403原码；429合法Retry-After；其他4xx原码；5xx→502。
// 3xx不跟随，维持本地502 upstream_unavailable，不增加重试。
```

测试JSON/text/control字符/多字节边界/空error/超限/回显synthetic key，error返回客户端但结果/err对象不含原文。connection502/timeout504沿用classifyRoundTrip；2xx wrongmode或坏shape502；流已commit后错误只终止。

- [ ] **Step 5：实现NormalizeChat。** primary cached field**存在且有效**（包括0）优先；缺失/null为unknown时读DeepSeek fallback，invalid primary不掩盖为fallback；两者都缺失则nil。负值/小数/溢出/cached>prompt保留invalid；output仍completion_tokens，不造0或费用。
- [ ] **Step 6：响应验证RED→GREEN。** stream/nonstream自定义reasoning字段、默认字段reasoning TTFT、reasoning_details保留、finish_reason=tool_calls→usage→DONE仍tool_calls、stop覆盖tool_calls、无reasoning history、response双键、每个§8.1状态、合法/非法Retry-After、read/cancel/timeout、错误stream不伪造DONE。运行 `go test ./internal/gateway ./internal/usage -run '^TestHot' -count=1 && go build ./...`；受状态码新策略影响的旧断言在owner移植，不要求旧拒绝行为继续通过。

### Task 7：接通唯一新Core请求路径、启动与telemetry非阻断降级

**Files:**
- Modify: `internal/app/dispatch.go`, `internal/app/serve.go`, `internal/app/transport.go`, `internal/store/completion_queue.go`, `internal/store/completion_queue_test.go`, `internal/app/configured_serve_test.go`, `internal/app/configured_completion_test.go`, `internal/app/completion_integration_test.go`
- Create: `internal/app/hot_dispatch_test.go`, `internal/app/routing_snapshot.go`
- 过渡装配：`app/run.go` 的runServe走新loadRoutingConfig；旧dispatcher constructor/legacy functions留到Task12删除，禁止新serve调用它们。

**Interfaces:**
- Consumes: Tasks 1–6；data edge RequestContext/IdentifyEndpoint；store CompletionQueue现有bounded行为。
- Produces: `NewRoutingDispatcher(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte) (*Dispatcher,error)`；`Dispatcher.DispatchRequest(ctx context.Context,w http.ResponseWriter,rc configured.RequestContext,header http.Header,body json.RawMessage) error`；Dispatcher增加router *session.Router字段（同一个实例供switch/snapshot）。`loadRoutingConfig(string)(config.Loaded,error)`用readBoundedFile+ParseLoaded。`store.NewCompletionQueue(s *Store,onDegraded ...func()) *CompletionQueue` 支持0或1个callback，既有单参调用保持编译；nil正常默认，无logger全局。
- `newRoutingSnapshotProducer(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue) (*SnapshotProducer,error)` 复用现有producer生命周期/epoch/cache，绕开所有registry/旧ReadSnapshot调用。此阶段将真实graph endpoints/选择投影到仍存在的安全Configured envelope；durable部分尚未接上新read projection，必须明确 `data_state=unavailable` / counts=null / usage=null，不能虚构0或声称全合同完成。Task9原位接上真实ReadRoutingSnapshot，不另建第二个producer或返回always-ready空stub。现有 `Start(context.Context)`、`Stop()`、`Wait(context.Context) error` 签名保持。Task8的CLI临时从该真实Configured.Endpoints读取入口ID，Task9改为最终Snapshot.Endpoints；不新增兼容wire路径。

- [ ] **Step 1：冻结与零派发RED。** 复用现有 `seams.roundTrip` 计数，新增helper `newRoutingDispatcher(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, hooks seams) (*Dispatcher,error)`。以 `seams.resolveCredential` 屏障暂停请求A——此时它在Begin内已读取选择A、尚未写库（spec R1.1 §6.1 先resolve后Start）——再通过同一个Router.Switch切B，释放解析后断言该请求写入的request row以及实际URL/model/provider/decision/generation全部仍来自旧Selection A。resolve hook只阻塞请求A的ref、不阻塞SwitchB自己的校验；坏reasoning/Start失败计数0；credential失败**无row、无binding变化、无completion**且计数0。测试输出只写recorder，不使用真实credentials。

关键“写失败仍服务”测试直接使用真实queue/store，不靠always-success存储：

```go
type hotRoundTripFunc func(*http.Request)(*http.Response,error)
func (f hotRoundTripFunc) RoundTrip(r *http.Request)(*http.Response,error){return f(r)}
func TestHotCompletionWriteFailureKeepsServing(t *testing.T) {
    g,err:=configured.CompileGraph(configured.GraphInput{DataAddr:"127.0.0.1:8787",ControlAddr:"127.0.0.1:8788",
        Providers:[]configured.ProviderSpec{{ID:"a",Name:"A",API:"openai-compatible",BaseURL:"https://a.example.invalid/v1",ReasoningField:"reasoning_content",Credential:credentials.Ref{Kind:"env",Env:"HOT_TEST_A"},Models:map[string]configured.ModelSpec{"deepseek":{Limit:configured.Limit{Context:8192,Output:4096}}}}},
        Endpoints:[]configured.EndpointSpec{{ID:"deepseek",PathPrefix:"/deepseek",Default:"a",Upstreams:[]configured.Upstream{{Provider:"a",Model:"deepseek"}}}}})
    if err!=nil {t.Fatal(err)}
    st,err:=store.Open(filepath.Join(t.TempDir(),"router.db")); if err!=nil {t.Fatal(err)}; defer st.Close()
    degraded:=make(chan struct{})
    q:=store.NewCompletionQueue(st,func(){close(degraded)})
    defer func(){ctx,cancel:=context.WithTimeout(context.Background(),time.Second); defer cancel(); _=q.Shutdown(ctx)}()
    // 真实Complete的metadata校验失败，只影响统计worker，不关闭Store。
    if err:=q.Enqueue(store.Completion{RequestID:"invalid-completion"}); err!=nil {t.Fatal(err)}
    select {case <-degraded:case <-time.After(5*time.Second):t.Fatal("missing degraded flag")}
    var calls atomic.Int32
    d,err:=newRoutingDispatcher(config.Loaded{SchemaVersion:2,Server:config.Server{DataAddr:"127.0.0.1:8787",ControlAddr:"127.0.0.1:8788"},Graph:g},st,q,bytes.Repeat([]byte("s"),32),seams{
        resolveCredential:func(context.Context,credentials.Ref)(string,error){return "synthetic-key",nil},
        roundTrip:hotRoundTripFunc(func(r *http.Request)(*http.Response,error){
            calls.Add(1)
            return &http.Response{StatusCode:200,Header:http.Header{"Content-Type":{"application/json"}},Body:io.NopCloser(strings.NewReader(`{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`))},nil
        }),
    }); if err!=nil {t.Fatal(err)}
    w:=httptest.NewRecorder()
    _=d.DispatchRequest(context.Background(),w,configured.RequestContext{EndpointID:"deepseek",PathPrefix:"/deepseek",Resource:"chat"},http.Header{"X-Session-Id":{"synthetic-session"}},json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"x"}]}`))
    if w.Code!=200 || calls.Load()!=1 || !q.TelemetryDegraded() {t.Fatal("telemetry blocked successful request")}
    h:=&dataHandler{current:g,hostPort:"127.0.0.1:8787"}
    health:=httptest.NewRecorder(); h.ServeHTTP(health,httptest.NewRequest("GET","http://127.0.0.1:8787/healthz",nil))
    if health.Code!=200 || !strings.Contains(health.Body.String(),`"ready":true`) {t.Fatal("degraded changed readiness")}
}
```
- [ ] **Step 2：运行RED。** `go test ./internal/app -run '^TestHot' -count=1`。
- [ ] **Step 3：按spec顺序重写新pipeline。** ValidateRequest→IdentifyEndpoint→Router.Begin（决定→selected检查→resolve选中ref→事务，spec R1.1 §6.1）→PrepareRequest（只用冻结body/route）→一次RoundTrip→Relay。credential失败在Begin内返回、零写入，不是post-Start出口；Prepare/transport/Relay每个post-Start出口都End+completion；不会因Queue.Enqueue返回error改写已经成功/失败的客户端主响应。

```go
sel,key,err:=d.router.Begin(ctx,rc.EndpointID,hash,request,receipt) // key已在写库前解析
if err!=nil {status,code:=classifyBeginError(err); return d.fail(w,status,code,"")} // 含credential_unavailable：零写入
prepared,err:=upstream.PrepareRequest(sel.Route,sel.Body,key,hash)
if err!=nil {return d.finishRequestFailure(w,sel,500,"internal_error")}
req,err:=http.NewRequestWithContext(upstreamCtx,http.MethodPost,prepared.URL,bytes.NewReader(prepared.Body))
if err!=nil {return d.finishRequestFailure(w,sel,500,"internal_error")}
req.Header=prepared.Header; req.GetBody=nil
resp,err:=d.roundTrip.RoundTrip(req) //唯一派发点，无Client.Do/no redirect
```

新私有方法 `(*Dispatcher).finishRequestFailure(w http.ResponseWriter, sel *session.RequestSelection, status int, code string) error`、函数 `completionForRequest(sel *session.RequestSelection, result gateway.RelayResult, dispatchAt *time.Time, finishedAt time.Time) store.Completion`、`classifyBeginError(err error) (int,string)` 在本task定义并测试所有出口。classifyBeginError对gateway.Error→400、session_required/conflict→400、credential_unavailable→503、capacity→503、store/read/Start错误→503 store_unavailable，不延用旧409。completion不读取router当前选择；局部RedactError闭包替换实际key/Bearer，Relay返回后释放引用，不放typed error。return因上游错误已commit不二次fail；400原码透传不被statusForRelayCode重包502。

- [ ] **Step 4：启动迁移到loaded graph/router。** 解析失败先退出→EnsureState/instance lock/secrets→Open新schema/RecoverInterrupted→queue→NewRoutingDispatcher内部唯一一次NewRouter加载选择→真实producer→双listener→retention/server。任何constructor失败关闭queue/store而不listen，禁止serve再创建第二个Router。remove ensureDocumentRegistry调用；所有data path用Graph.ResolvePath，没有根/v1 fallback。producer此时缓存真实selection和既有安全字段，Task9加入最终schema；启动阶段失败绝不开始监听。继续drain后再join队列/producer/closeStore/放锁，不因TUI退出停止Core。
- [ ] **Step 5：添加degraded/healthz双故障RED。** `TestHotCompletionQueueFullKeepsReady` 用真实SQLite持有write事务堵住worker并塞满1024队列（store包已有queue seams/同包DB可访问），release锁后用同一个Dispatcher发新请求，确认Start成功且一次派发、health200 ready=true，**并且这个新请求的完成记录最终落库为终态**（队列满只丢了当时那一条）；`TestHotCompletionWriteFailureKeepsServing` 用一条invalid completion让真实Complete失败、置degraded，再发合法请求，Shutdown队列后断言该合法请求的行是completed而不是inflight（worker未停止）；`TestHotStartWriteFailureNeverDispatches` 关闭store或占用写锁使Start失败，503、0派发。不能用关闭store同时声称后续Start仍能成功。
- [ ] **Step 6：移除所有telemetry admission门禁，degraded只做显示标记（spec R1.1 §8.3）。** Queue.full/write failure用CompareAndSwap首次置位并回调一行日志；**不取消worker**：写失败丢弃该条后继续循环处理下一条，队列满只让当前这一条Enqueue返回错误；Enqueue不再因degraded拒绝后续记录。丢弃的completion不重放；新pipeline不提前拒绝degraded。`dataHandler.ready()`只依赖draining，本地健康不因统计改变；快照Ready也不能用!degraded。关机queue失败只返回安全降级信息，不伪造正常写完。

```go
func (q *CompletionQueue) degrade() {
    if q.degraded.CompareAndSwap(false,true) && q.onDegraded!=nil {q.onDegraded()}
    // 不调用q.cancel()：worker继续处理后续completion
}
// run()中：if err:=q.store.Complete(q.ctx,c); err!=nil { q.degrade(); continue }
// Enqueue中：删除 if q.degraded.Load() { return ... } 的提前拒绝；队列满时 q.degrade() 并只对这一条返回错误
func (h *dataHandler) ready() bool {return !h.isDraining()}
```

- [ ] **Step 7：GREEN/review。** `go test ./internal/app -run '^TestHot' -count=1 && go test ./internal/store -count=1 && go build ./...`；`go test -race ./internal/app -run '^TestHot' -count=1`。明确该阶段不把旧CLI/TUI/registry套件失败当作新Core已兼容；后续task要移植，不屏蔽到发行版。

### Task 8：唯一selection POST、安全错误与 `router use`

**Files:**
- Create: `internal/control/selection.go`, `internal/control/selection_test.go`, `internal/app/use.go`, `internal/app/use_test.go`
- Modify: `internal/control/snapshot.go`, `internal/control/auth.go`, `internal/app/run.go`, `internal/app/control_client.go`, `internal/app/serve.go`, `api/control.openapi.yaml`

**Interfaces:**
- Consumes: `(*session.Router).Switch`（唯一写选择函数）、Current/Finishing结果、control现有auth。
- Produces: control DTO：`SelectionResult{Endpoint,Previous,Current string; Changed bool; Generation int64; SelectedAt string; FinishingSessions map[string]int64}`，json键精确endpoint/previous/current/changed/generation/selected_at/finishing_sessions；`SelectionError{Status int; Code,Message string}`，`(*SelectionError).Error() string` 返回安全code+message，Status字段 `json:"-"` 只控制HTTP状态，不当wire错误字段。
- `type SelectionSwitch func(context.Context,string,string)(SelectionResult,error)`；`NewSelectionHandler(source SnapshotSource, token, host string, switcher SelectionSwitch) http.Handler`，复用Handler，不重复一套auth。
- app：`runUse(args []string) int`；`postSelection(ctx context.Context, addr, token, endpoint, provider string) (control.SelectionResult,error)`；`switchForControl(router *session.Router) control.SelectionSwitch`（安全分类/DTO转换而非第二个writer）；`cliDeps`增加controlPost窄seam，nil真实postSelection。

- [ ] **Step 1：POST合同RED。**

```go
func TestHotSelectionAuth(t *testing.T) {
    var calls atomic.Int32
    callback:=func(context.Context,string,string)(SelectionResult,error){calls.Add(1); return SelectionResult{Endpoint:"deepseek",Previous:"a",Current:"b",Changed:true,Generation:2,SelectedAt:"2026-10-07T08:00:00Z",FinishingSessions:map[string]int64{}},nil}
    // staticSource/staticSnapshot是已核对的现有control_test.go helper。
    handler:=NewSelectionHandler(staticSource{snap:staticSnapshot()},"control-token","127.0.0.1:8788",callback)
    req:=httptest.NewRequest("POST","http://127.0.0.1:8788/api/v2/endpoints/deepseek/selection",strings.NewReader(`{"provider":"b"}`))
    req.Header.Set("Content-Type","application/json")
    w:=httptest.NewRecorder(); handler.ServeHTTP(w,req)
    if w.Code!=401 || calls.Load()!=0 {t.Fatal("unauthenticated write")}
    req=httptest.NewRequest("POST","http://127.0.0.1:8788/api/v2/endpoints/deepseek/selection",strings.NewReader(`{"provider":"b"}`))
    req.Header.Set("Content-Type","application/json"); req.Header.Set("Authorization","Bearer control-token")
    w=httptest.NewRecorder(); handler.ServeHTTP(w,req)
    if w.Code!=200 || calls.Load()!=1 {t.Fatal("authorized switch")}
}
```

该测试不访问snapshot endpoint；Task9将同一个staticSnapshot helper移植为最终新合同，不增加产品stub。

- [ ] **Step 2：运行RED。** `go test ./internal/control ./internal/app -run '^TestHotSelection|^TestHotUse' -count=1`。
- [ ] **Step 3：实现唯一POST route与安全边界。** 先Host/Origin/control Bearer再读body；路径匹配raw RequestURI，拒绝percent/query/dot/double-slash/任意extra path、不ServeMux重定向；GET/PUT本路径405 AllowPOST；snapshot/events仍GET。media type非JSON415；4KiB MaxBytesReader413；jsonstrict重复/尾随/非object、缺provider/额外字段/空值400 invalid_request，不打印body。请求失败无callback、无SQLite I/O；data token不能控制切换、control token不能调用data，OPTIONS无CORS。

```go
raw,err:=io.ReadAll(http.MaxBytesReader(w,r.Body,4<<10))
if err!=nil {h.writeSelectionError(w,413,"request_too_large","selection request is too large"); return}
if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw)!=nil {h.writeSelectionError(w,400,"invalid_request","selection request must be one JSON object"); return}
var body struct {Provider string `json:"provider"`}
dec:=json.NewDecoder(bytes.NewReader(raw)); dec.DisallowUnknownFields()
if dec.Decode(&body)!=nil || body.Provider=="" {h.writeSelectionError(w,400,"invalid_request","provider is required"); return}
```

确保strict scanner拒绝trailing JSON；私有 `(*Handler).writeSelectionError(w http.ResponseWriter,status int,code,message string)` 输出 `{"error":{"code":code,"message":message}}`，不包含SelectionError.Status。Router errors分别404 endpoint_not_found、400 provider_not_in_endpoint、422 credential_unavailable带SafeReason、503 store_unavailable。幂等的credential失败仍422、不是200。credential可用不代表联网认证成功。

- [ ] **Step 4：实现CLI flag解析与请求。** 支持spec的provider-first `use b --endpoint deepseek --json`（标准flag不能直接忽略尾随flags）；可同时支持flags-first但只允许一个provider。多入口遗漏endpoint退出2；依据**运行中snapshot**的入口列表选择默认，而非编辑后未激活TOML。配置文件仅用于定位control地址；私有control token只读；5s/no redirects/有界JSON读取；不store.Open、不resolve upstream credential。

```go
func TestHotUseOffline(t *testing.T) {
    root:=t.TempDir(); cfgPath:=filepath.Join(root,"config.toml"); stateDir:=filepath.Join(root,"state")
    if err:=platform.EnsureState(stateDir); err!=nil {t.Fatal(err)}
    raw:=`schema_version=2
[server]
data_addr="127.0.0.1:18787"
control_addr="127.0.0.1:18788"
[providers.a]
name="A"
api="openai-compatible"
base_url="https://a.example.invalid/v1"
api_key="{env:HOT_TEST_A}"
[providers.a.models.deepseek]
limit={context=8192,output=4096}
[endpoints.deepseek]
path_prefix="/deepseek"
upstreams=[{provider="a",model="deepseek"}]
default="a"
`
    if err:=os.WriteFile(cfgPath,[]byte(raw),0600); err!=nil {t.Fatal(err)}
    var out,stderr bytes.Buffer
    code:=runWithDeps(context.Background(),[]string{"--config",cfgPath,"--state-dir",stateDir,"use","a","--endpoint","deepseek","--json"},&out,&stderr,cliDeps{
        controlFetch:func(context.Context,string,string)([]byte,error){return nil,errors.New("synthetic unreachable Core")},
        controlPost:func(context.Context,string,string,string,string)(control.SelectionResult,error){return control.SelectionResult{},errors.New("synthetic unreachable Core")},
    })
    if code!=ExitUnavailable || !strings.Contains(stderr.String(),"router serve") {t.Fatal("offline exit/message")}
    if _,err:=os.Stat(filepath.Join(stateDir,platform.DatabaseName)); !errors.Is(err,os.ErrNotExist) {t.Fatal("CLI created database")}
}
```

此unit用明确unreachable seam避免固定端口上的无关Core影响测试；Task11必须另跑实际未监听端口的端到端退出码测试。

如200打印changed/unchanged、代次和finishing按provider排序；`changed:false` 明确提示“已经是 X”，代次不变。JSON stdout只有DTO，errors stderr具体安全message；404/400/422→2，503/network/auth/contract错误→3。CLI超时不自动再POST：可能已提交但客户端未知，提示status核对，不能补偿切回或自增代次。
- [ ] **Step 5：错误与跨层RED→GREEN。** 覆盖所有API/exit类别、JSON错误message无secret、单/多入口、非法provider、同provider幂等代次不变、stored failure不发布、wrongtoken/Origin/Host、超过bodylimit、重复provider键、router未运行不创建DB、no redirects、response丢失不重试。启动绑定 `switchForControl(dispatcher.router)`，不能造第二个Router。
- [ ] **Step 6：GREEN/review。** `go test ./internal/control ./internal/app -run '^TestHot' -count=1 && go build ./...`。OpenAPI增加SelectionResult/SelectionError对应 `dtoSchemas`，schema生成与全合同验收在Task9执行；不能为了这一步生成器通过而漏声明新DTO。

### Task 9：每请求日志、provider日统计、最终snapshot/status与只读TUI合同

**Files:**
- Create: `internal/app/log.go`, `internal/app/hot_snapshot_test.go`, `internal/store/hot_snapshot_test.go`, `apps/tui/tests/hot-switch.test.ts`
- Modify: `internal/store/snapshot.go`, `internal/app/routing_snapshot.go`, `internal/app/snapshot.go`, `internal/app/snapshot_configured.go`, `internal/app/snapshot_budget.go`, `internal/app/run.go`, `internal/app/dispatch.go`, `internal/app/serve.go`
- Modify: `internal/control/dto.go`, `internal/control/snapshot.go`, `internal/control/decode.go`, `internal/control/decode_configured.go`, `internal/control/decode_metadata.go`, `internal/control/control_test.go`, `internal/control/decode_test.go`, `api/control.openapi.yaml`
- Modify snapshot regression consumers: `internal/app/snapshot_test.go`, `internal/app/snapshot_configured_test.go`, `internal/app/snapshot_review9_test.go`, `internal/app/snapshot_budget_test.go`, `internal/app/snapshot_composition_proof_test.go`, `internal/control/api2_test.go`, `internal/control/review9_fix_test.go`, `internal/control/snapshot_capacity_proof_test.go`（随DTO owner同步移植，不能留旧字段引用直到Task12才处理编译失败）。
- Generate: `apps/tui/src/api/schema.d.ts`
- Modify: `apps/tui/src/api/client.ts`, `apps/tui/src/api/decode.ts`, `apps/tui/src/api/events.ts`, `apps/tui/src/state/store.ts`, `apps/tui/src/state/connection.test.ts`, `apps/tui/src/state/test-fixtures.ts`, `apps/tui/src/app.tsx`, `apps/tui/src/components/status-line.tsx`, `apps/tui/src/screens/overview.tsx`, `apps/tui/src/screens/providers.tsx`, `apps/tui/src/screens/models.tsx`, `apps/tui/src/screens/sessions.tsx`, `apps/tui/src/screens/settings.tsx`, `apps/tui/tests/render.test.tsx`, `apps/tui/tests/api2.test.ts`, `apps/tui/tests/startup.test.ts`, `apps/tui/tests/task14-fix1.test.tsx`

**Interfaces:**
- Consumes: Router.CurrentSelection/StartupSelections/Observations/FinishingSessions，store冻结TurnRequestRecord/Completion，queue.TelemetryDegraded。
- Produces: `(*Store).ReadRoutingSnapshot(ctx context.Context,nowMS int64)(RoutingSnapshotData,error)`，真实只读短事务、无registry读；producer `Latest(ctx)(control.Snapshot,error)`、现有at-most1Hz/epoch/sequence缓存保持。

```go
// package store
type ProviderDayStats struct {
    ProviderID string
    Requests, Errors, CompleteUsageRequests, UnknownUsageRequests int64
    PromptTokens, CachedTokens, OutputTokens int64 // complete usage only; checked accumulation
}
type RoutingSnapshotData struct {
    Bindings []TurnBinding; RecentRequests []TurnRequestRecord
    SessionsTotal, RequestsRetainedTotal int64; UsageDay string; Providers []ProviderDayStats
}
// package control，json tags采用下方snake_case；代次在snapshot用decimal string保精度
type SelectionSummary struct {
    Endpoint, Current, Generation, SelectedAt, Default string
    ResetFrom *string; FinishingSessions map[string]int64
}
type ProviderStats struct {
    Provider string; Requests, Errors, CompleteUsageRequests, UnknownUsageRequests int64
    PromptTokens, CachedTokens, OutputTokens *int64; CacheHitRate *float64
}
type ProviderConfig struct { ID, Name, API, CredentialSource string; Models []ModelConfig }
type ModelConfig struct { ID string; ContextLimit, OutputLimit int64 }
type EndpointConfig struct { ID, PathPrefix, Default string; Upstreams []UpstreamConfig; ContextLimit, OutputLimit int64 }
type UpstreamConfig struct { Provider, Model string }
type RoutingSession struct {SessionHash, Endpoint, Provider, CreatedAt, LastActivityAt string; InflightRequests int64}
type RoutingRequest struct {
    RequestID, SessionHash, Endpoint, Provider, UpstreamModel, Turn, Decision, SelectionGeneration, StartedAt string
    DispatchAt, FinishedAt, FirstByteAt *string; DurationMS, TTFTMS, UpstreamStatus *int64
    Status, CommitState string; ErrorCode *string; Usage Usage
}
```

Snapshot最终字段：api_version(仍2)、core_build、server_epoch、sequence、generated_at、config_revision、data_state、status{ready,telemetry_degraded,inflight_requests}、settings{config_path,data_addr,control_addr}、providers[]、endpoints[]、selections[]、sessions[]、recent_requests[]、counts、usage_today_utc{day,coverage,providers[]}可空、truncated。`sessions`是RoutingSession，`recent_requests`是RoutingRequest。`ResetFrom` wire为reset_from，可空，UI文字“保存的选择 X 已不在配置中，已回到 default Y”。新snapshot不含registry/legacy/settings TTL/profile/offering/money/private credential refs/headers/body。旧Go字段可临时`json:"-"`保编译，Task12删除，不作为兼容wire。

同名字段的类型变化（尤其sessions/recent_requests）必须同时移植所有app snapshot组装与Go测试fixture；不能只加 `json:"-"` 就假定旧函数能编译，不能用cast、第二份wire或always-success producer绕过。保留的旧constructor/caller若仍编译依赖该DTO，也在本task更新类型使用；旧路由/registry独占行为不继续当合同要求。

- [ ] **Step 1：日聚合和unknown RED。** 在store tests用StartTurn/Complete写当天A两条完整usage(prompt10/cache5、prompt30/cache15)和一条missing，以及昨天完整B；ReadRoutingSnapshot A requests=3、complete=2、unknown=1、prompt40/cache20，rate0.5；不是每请求rate平均值，不把unknown当零。当天按started_at UTC `[day_start,next_day)`；error数failed/cancelled/interrupted，不把未终态inflight冒称成功/失败；全usage未知rate=null；prompt总0 rate=null，known cached0且prompt>0 rate=0。
- [ ] **Step 2：运行RED。** `go test ./internal/store ./internal/app ./internal/control -run '^TestHot' -count=1`。
- [ ] **Step 3：实现真实read projection/producer与log。** 专用mode=ro pool、500ms短read tx；bounded10k bindings/50 requests、total/truncated保持；provider统计来自全部保留当日rows，包括不再配置的历史provider，但不含消息/error原文。累加溢出安全报data unavailable，不wrap成0；JS安全值超范围null，generation string；静态512KiB预算在listen前检查，worst-case dynamic reserve/finishing map考虑所有upstreams。selection从同一个Router原子row复制，选中provider/time/gen成对；下一次cache包含switch新值，display统计不触发请求锁或路由变更。

```go
logger:=slog.New(slog.NewJSONHandler(stderr,&slog.HandlerOptions{ReplaceAttr:func(_ []string,a slog.Attr)slog.Attr{
    if a.Key==slog.TimeKey {a.Key="ts"}; return a
}}))
// 每入站请求唯一defer日志，成功与失败共有；nullable metrics显式null，不打印sel/route/header/body/err对象。
logger.Info("request","request_id",id,"endpoint",ep,"session",shortHash,"turn",turn,
    "provider",provider,"upstream_model",model,"decision",decision,"selection_generation",generation,
    "status",status,"upstream_status",upstreamStatus,"error_code",errorCode,"duration_ms",duration,
    "ttft_ms",ttft,"prompt_tokens",prompt,"cached_tokens",cached,"output_tokens",output)
```

shortHash只取已存在HMAC前12位，缺identity用空/unknown安全值。prevalidation拒绝仍一行，未选provider不猜值。terminalログ直接用Relay数据，不依赖queue写成功；degraded首次置位只打一行（之后的写失败不再重复刷日志，worker继续工作）。startup每endpoint记录provider/gen/reset，Switch changed打endpoint/previous/current/gen一行；不打印SQL/上游error原文。status打印selection/default/time/reset/finishing、逐provider日数/cache/unknown、degraded、recent三新增列与usage。Ready不能等于!degraded；store snapshot读失败仅data unavailable，不影响请求。

- [ ] **Step 4：安全与finish显示RED→GREEN。** 使用唯一synthetic消息/raw会话/key/error原文sentinel，捕获slogJSON/SQLite行/snapshot/status，断言均不存在；upstream error只客户端可见。finishing定义仅binding≠current且inflight>0或finish=tool_calls，每会话计一次；state stop不计、sameprovider不计、重启清零；标题例外binding跟新provider不计旧provider，即使旧响应未结束。reset warning跨本进程快照持续，后续重启有效saved时不虚构曾reset。
- [ ] **Step 5：同步Go/OpenAPI/生成TS及decoder。** 保留build pairing和sequence/epoch/stale/no blindretry，删除旧模式/费用字段允许分支，旧snapshot缺新section明确incompatible；known字段错类型拒绝，合法unknown additive仍沿用。更新dtoSchemas枚举所有新增components和json tags。已探索的checkStructure/jsonPrimitive/tsPrimitive目前不支持map和float；添加 `reflect.Map`（仅string键、int64值，对应additionalProperties integer）、float32/64→number、TS `Record<string, number>` 的最小支持，并以json有效字段计数（忽略过渡期 `json:"-"`，不把旧字段列入合同）。动态provider-key map decoder校验slug/非负有界integer，使用own entries/null-prototype对象，测试constructor键与非法__proto__键。然后运行 `go test ./internal/control -run '^TestGeneratedTypeScriptZeroDiff$' -update-schema -count=1`（实施期才写generated），再无update重跑合同测试。不得手改generated或把map生成unknown后用cast绕过。

```go
// 在现有tsPrimitive的switch新增object case：
case "object":
    if values,ok:=schema["additionalProperties"].(map[string]any); ok {return "Record<string, "+tsType(values)+">"}
    return "unknown"
// checkStructure的reflect.Map case检查base.Key().Kind()==reflect.String，
// additionalProperties的primitive必须等于jsonPrimitive(base.Elem().Kind())。
```
- [ ] **Step 6：给只读TUI项目加RED测试并实现显示。** Providers显示TOML provider/models；Models页面改成各endpoint upstream列表，不新加selection键。overview显示selection/default/gen/time/reset/finishing、cache已知/unknown/degraded、recent provider/turn/decision；sessions无TTL/费用。安全sanitize/clip/scroll保持；state深拷贝新数组/maps，不能让后来的snapshot改变过去state。

```ts
export function hotSnapshotFixture(): Snapshot {
  return {
    api_version: 2, core_build: CORE_BUILD,
    server_epoch: "11111111-1111-4111-8111-111111111111", sequence: "1",
    generated_at: "2026-10-07T08:00:00Z", config_revision: "a".repeat(64), data_state: "ready",
    status: { ready: true, telemetry_degraded: false, inflight_requests: 0 },
    settings: { config_path: "/example/config.toml", data_addr: "127.0.0.1:8787", control_addr: "127.0.0.1:8788" },
    providers: [{ id: "a", name: "A", api: "openai-compatible", credential_source: "env", models: [{ id: "deepseek", context_limit: 8192, output_limit: 4096 }] }],
    endpoints: [{ id: "deepseek", path_prefix: "/deepseek", default: "a", upstreams: [{ provider: "a", model: "deepseek" }], context_limit: 8192, output_limit: 4096 }],
    selections: [{ endpoint: "deepseek", current: "a", generation: "1", selected_at: "2026-10-07T08:00:00Z", default: "a", reset_from: null, finishing_sessions: {} }],
    sessions: [], recent_requests: [], counts: { sessions_total: 0, requests_retained_total: 0 },
    usage_today_utc: { day: "2026-10-07", coverage: "retained_records", providers: [] },
    truncated: { sessions: false, requests: false },
  }
}
test("degraded is visible while ready stays true", () => {
  const raw = hotSnapshotFixture()
  raw.providers.push({ id: "b", name: "B", api: "openai-compatible", credential_source: "env", models: [{ id: "deepseek", context_limit: 8192, output_limit: 4096 }] })
  raw.endpoints[0].upstreams.push({ provider: "b", model: "deepseek" })
  raw.status = { ready: true, telemetry_degraded: true, inflight_requests: 1 }
  raw.selections[0] = { endpoint: "deepseek", current: "b", generation: "2", selected_at: "2026-10-07T08:00:00Z", default: "a", reset_from: null, finishing_sessions: { a: 1 } }
  const state = applySnapshot(emptyState(), decodeSnapshot(raw), 1000)
  const text = projectOverview({ state, width: 100 }).join("\n")
  expect(text).toContain("b")
  expect(text).toContain("degraded")
  expect(text).toContain("Ready: yes")
})
```

以上fixture放在 `apps/tui/src/state/test-fixtures.ts`，复用真实 `CORE_BUILD` import；测试文件import本fixture和现有decodeSnapshot/applySnapshot/emptyState/projectOverview。它构造**所有最终必填字段**，不留old registry字段。对client fetch spy断言method只有GET，按现有keymap所有按键不会POST；TUI退出只disconnect，不signalCore。
- [ ] **Step 7：GREEN/review。** `go test ./internal/store ./internal/control -count=1`、`go test ./internal/app -run '^TestHot' -count=1`、`bun test --preload @opentui/solid/preload apps/tui`、`./node_modules/.bin/tsc --noEmit --project tsconfig.json`、`go build ./...`。Bun须1.3.14；没有合规runtime就NOT_RUN，不能降级为用1.2.20测试宣称通过。

### Task 10：init / integrate / 配置清单 / doctor 与具体CLI错误

**Files:**
- Modify: `internal/app/run.go`, `internal/app/integrate.go`, `internal/app/doctor.go`, `internal/app/registry_cli.go`, `internal/app/registry_cli_configured.go`, `internal/app/cli_test.go`, `internal/app/integrate_v2_test.go`, `internal/app/task13_cli_test.go`, `internal/app/final_fix_help_test.go`
- Create: `internal/app/hot_cli_test.go`
- Modify docs at implementation time: `README.md`, `docs/quickstart.md`, `docs/release-notes.md`, `configs/example.toml`, `configs/example-v2.toml`。历史spec/plan不修改。

**Interfaces:**
- Consumes: ParseLoaded/Graph.Endpoints/Providers/Route/Limit，PrepareRequest/AssembleBody，credentials.Resolve与SafeReason。
- Produces: 现有 `runInit/runConfigCheck/runIntegrate/runDoctor/printStatus` 新格式行为；`openCodeRoutingFragmentJSON(cfg config.Loaded,dataTokenPath string)([]byte,error)`；`probeRoute(ctx context.Context,deps cliDeps,route configured.Route,key string) error`；provider/endpoint命令从TOML投影，不读DB。doctor flags新增 `--provider <id>`，仅`--live`可用。

- [ ] **Step 1：init→check与integrate最小limit RED。**

```go
func TestHotInitAndIntegrate(t *testing.T) {
    root:=t.TempDir(); cfg:=filepath.Join(root,"config.toml"); state:=filepath.Join(root,"state")
    var out,errout bytes.Buffer
    flags:=[]string{"--config",cfg,"--state-dir",state}
    if Run(context.Background(),append(flags,"init"),&out,&errout)!=0 {t.Fatal(errout.String())}
    raw,err:=os.ReadFile(cfg); if err!=nil {t.Fatal(err)}
    doc,err:=config.ParseLoaded(raw); if err!=nil {t.Fatal(err)}
    tokenPath:=filepath.Join(state,platform.SecretDataToken)
    blob,err:=openCodeRoutingFragmentJSON(doc,tokenPath); if err!=nil {t.Fatal(err)}
    if !bytes.Contains(blob,[]byte(`"router"`)) || bytes.Contains(blob,[]byte(`"variants"`)) || !bytes.Contains(blob,[]byte("{file:"+tokenPath+"}")) {t.Fatal("fragment contract")}
}
```

- [ ] **Step 2：运行RED。** `go test ./internal/app -run '^TestHotInit|^TestHotCLI|^TestHotDoctor' -count=1`。
- [ ] **Step 3：实现新template/fragment/list/check与help。** init只一个示例provider+model+endpoint、api_key env引用，默认config check成功但key可未设置；保留私有目录/tokens/HMAC/key和不覆盖既有文件。config check不读环境值/文件密钥、无网络、无activation；integrate每endpoint `local-router-<id>`、`@ai-sdk/openai-compatible`、loopback prefix/v1、literal绝对data tokenfile，router模型两limit取endpoint.Min，不以default模型限额代替；name用endpoint ID，不复活display_name/variants。provider list仅id/name/api/credential_source/models/limits，endpoint listupstreams/default，选择只status；删除model/offering/help/source legacy-shadow/旧show专用路由，不另造CRUD。

```go
for _,ep:=range cfg.Graph.Endpoints() {
    providers["local-router-"+ep.ID]=openCodeProvider{NPM:"@ai-sdk/openai-compatible",Name:ep.ID,
        Options:openCodeOptions{BaseURL:"http://"+cfg.Server.DataAddr+ep.PathPrefix+"/v1",APIKey:"{file:"+dataTokenPath+"}"},
        Models:map[string]openCodeModel{"router":{Name:ep.ID,Limit:openCodeLimit{Context:ep.Limit.Context,Output:ep.Limit.Output}}}}
}
```

- [ ] **Step 4：实现doctor离线检查与显式live。** offline检查state路径/权限、每provider一条credential ref能否resolve；结果只kind/state/安全原因，不保存或展示值。live向指定provider（或显式全部）各**一次极小** synthetic请求，模型选择该provider Models排序的第一项（spec未选model，确定性保守取法）；使用通用AssembleBody/PrepareRequest，session为现有固定synthetic HMAC，30s/64KiB/no redirect/no retry；缺credential不派发、不改selection/binding/DB。

```go
raw:=json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"Reply OK."}],"max_tokens":1,"stream":false}`)
assembled,err:=upstream.AssembleBody(route,raw)
if err!=nil {return errors.New("invalid_probe_request")}
prepared,err:=upstream.PrepareRequest(route,assembled,key,liveProbeSession)
if err!=nil {return errors.New("invalid_probe_request")}
// probeRoute复用已有30s timeout/bounded read，只一次http请求，不记录任何response原文。
```

`doctor --provider`而没有`--live`退出2，unknown provider退出2；live失败沿用ExitLiveFailed=4。测试注入fake roundtripper，确认offline calls0、live每provider1、过滤只指定1；真实live命令必须附录逐项授权，不能用verify.live批量替代。
- [ ] **Step 5：修复failConfig/failPlatform安全具体信息。** 打印typed Error的code+Detail，配置字段路径清晰、平台路径原因清晰，不打印任意`err`或TOML parser raw source。doctor credential原因用SafeReason。table失败sentinel不出stdout/stderr；template重复init字节不改；list/check/integrate没有store.Open/credential resolve/外网（doctor offline为明确例外）。
- [ ] **Step 6：GREEN/review。** `go test ./internal/app -run '^TestHot' -count=1 && go build ./...`；此task移植命令owner fixtures，残余registry-only测试归Task12删除/通用不变量移植，届时才要求整个app套件通过。docs描述新setup/use/status、14天cleanup非TTL、模型由用户声明、无cache保证、live收费门禁、TUI只读。没有理由更改依赖锁文件。

### Task 11：三个fake upstream的热切换、重启、标题例外与单派发验收

**Files:**
- Create: `tests/integration/hot_switch_test.go`
- Modify: `tests/integration/configured_endpoints_test.go`, `tests/integration/configured_migration_test.go`, `tests/integration/router_test.go`, `tests/integration/security_test.go`, `tests/integration/fault_test.go`, `tests/integration/auth_init_test.go`, `tests/integration/tui_restart_isolation_test.go`（本task必须移植下列gate所列的通用回归及其共享fixture，不能延到Task12）。
- Modify only necessary fixtures: `tests/fixtures/wire/openai-compatible/tool-response.sse`, `tests/fixtures/wire/openai-compatible/tool-response.json`, `tests/fixtures/wire/openai-compatible/final-response.json`；保留raw content/工具/大整数oracle。

**Interfaces:**
- Consumes: app.Run+真实data/controlHTTP+SQLite+所有新协议，不绕过Router.Begin/Switch。
- 复用并更新现有helpers：`newConfiguredCoreFixture(t testing.TB,toml string)*configuredCoreFixture`，`startConfiguredCore(t testing.TB,f *configuredCoreFixture)(string,func())`，`configuredPost(t testing.TB,base,session,token,body string)(int,string)`。
- fixture新增 `StreamFirst chan struct{}`、`StreamRelease chan struct{}`；三个fake providers=a/b/c在同endpoint deepseek，env keys全synthetic，spy记录request path/body/header/目的地，`records()`仍返回copied attempts。新增 `runFixtureUse(t testing.TB,f *configuredCoreFixture,provider string) control.SelectionResult`：通过app.Run use --json并解码，用平台private状态，不直接调用Router.Switch。

- [ ] **Step 1：先添加SSE内切换RED。** fake A response第一event必须真实Write+Flush，close StreamFirst后等待StreamRelease；下一event tool_calls/usage/DONE。fake B/C立即响应。test使用真实data streamingclient收到first事件才调用use，必须在release前use成功（锁不能跨Relay）。

```go
func TestHotSwitchDuringStream(t *testing.T) {
    f:=newConfiguredCoreFixture(t,"")
    base,stop:=startConfiguredCore(t,f); defer stop()
    var releaseOnce sync.Once
    release:=func(){releaseOnce.Do(func(){close(f.StreamRelease)})}; defer release()
    type answer struct {status int; body string; err error}
    done:=make(chan answer,1); delivered:=make(chan struct{})
    go func(){
        result:=answer{}; defer func(){done<-result}()
        req,err:=http.NewRequest("POST",base+"/deepseek/v1/chat/completions",strings.NewReader(`{"model":"router","messages":[{"role":"user","content":"start"}],"stream":true}`))
        if err!=nil {result.err=err; return}
        req.Header.Set("Content-Type","application/json"); req.Header.Set("X-Session-ID","hot-session"); req.Header.Set("Authorization","Bearer "+t16DataToken)
        resp,err:=f.client.Do(req); if err!=nil {result.err=err; return}; defer resp.Body.Close(); result.status=resp.StatusCode
        reader:=bufio.NewReader(resp.Body)
        first,err:=reader.ReadString('\n'); if err!=nil {result.err=err; return}
        close(delivered)
        rest,err:=io.ReadAll(reader); result.body=first+string(rest); result.err=err
    }()
    select {case <-delivered: case got:=<-done:t.Fatalf("stream stopped before first line: %v",got.err); case <-time.After(5*time.Second):t.Fatal("A did not reach client")}
    switched:=runFixtureUse(t,f,"b")
    if !switched.Changed || switched.Current!="b" {t.Fatal("switch did not finish while stream active")}
    release()
    select {case got:=<-done: if got.err!=nil || got.status!=200 || !strings.Contains(got.body,"[DONE]") || !strings.Contains(got.body,"A-first") {t.Fatal("old stream truncated")}; case <-time.After(5*time.Second):t.Fatal("stream join")}
    // 下一两请求由下一个step的完整tool历史fixture执行；逐请求spy用request_id/输入序号计数。
}
```

goroutine只返回结果、主goroutine断言；defer先release再stopCore，所有屏障有deadline，不用sleep猜中间状态。fake首event必须是标准data行、包含A-first；client真实读到该行才切换。

- [ ] **Step 2：运行RED。** `go test ./tests/integration -run '^TestHot' -count=1`。
- [ ] **Step 3：完成当前轮旧/下一轮新断言。** 使用现有工具fixture：assistant并行tool_calls→两个tool result的continuation发A；追加user后发B；cacheusage来自fake预设值，仅验证解析/展示，不宣称真实缓存。spy按三个入站模型请求断言各1upstream、URL/model/Authorization仅对应provider，C无请求，headers传的是endpoint HMAC不是原会话ID。无rename比较raw messages bytes；unknown top_p到上游，provider顶层400且0请求。
- [ ] **Step 4：重启与forced_switch RED→GREEN。** tool_calls完成后stopCore（同state/config），start新Core，当前selection仍B、continuation绑定A、finishing初始空；newuser跟B。另case重新配置移除A/defaultC→重启，savedB有效保留；移除savedB→defaultC/gen+1/resetwarning；旧bindingA不再合法→forcedC，无409，无旧identity检查。不要拿旧DBmigration当新版本升级成功。
- [ ] **Step 5：标题例外与并发RED→GREEN。** A响应进行中switchB；同session标题new_turn到达更新B；主循环continuation允许B，A响应仍完整A；旧A completion不覆盖新binding。两个new_turn barrier同时到达、绑定事务串行且无半写；不同endpoint同raw会话互不干扰；一请求Begin读到A后switchB仍actualA/current_generation冻结不变。
- [ ] **Step 6：错误/降级/安全RED→GREEN。** fake400→client400+[provider]message，500→502，401/403透传，429合法Retry-After；stream途中error终止无DONE；无自动尝试B/C。router未运行use实际Exit3且DB不新建；凭据缺失请求503不fallback、零写入（无row、binding不变），幂等use422/Exit2；客户端`n=2`→400且0派发。完成fault queue full/write failure用Task7真实seam组合（不加产品公开故障开关），ready仍true且下一模型请求1dispatch，**并且该请求的完成记录落库为终态**（worker未停止）；入站fault5030dispatch；restart interrupted不重发。日志/status/snapshot全sentinel安全检查，error原文仅response可见。
- [ ] **Step 7a：先完成本task的回归fixture迁移。** 当前 `scripts/verify/main.go:216–219` 的 integration entry 实际执行 `go test ./tests/integration -count=1`，没有scope；它会执行仍留Task12清理的 `TestRegistryRuntimeFailureKeepsCoreLifecycle`、`TestConfiguredRetainedLegacyShadowUnchanged`、旧003/模式切换/identity migration cases、`TestPinnedSessionKeepsTargetAndRecordsDispatchBand` 等，故**不是Task11的阶段GREEN命令**。Task11必须先迁移以下回归到新格式/configured路径、通用fake upstream和新store/snapshot DTO；其共享 `t16ConfigTemplate/t16ConfigTOML`、`t16ChatBody/t16StreamBody`、`startCore/runScenario/reopen` 以及各文件的直接路径/body/SQL读取点一并更新，不能只改Hot fixture。

| 必须在Task11保留的覆盖 | 已核对的现有case/落点；具体函数名由下方scope逐个包含 |
|---|---|
| 请求零/单派发、禁止fallback、通用body配置实际到达上游、客户端policy bypass拒绝、无redirect、断连/半流/error frame、SSE分片/tool delta、usage未知/非法 | `tests/integration/router_test.go` 的wire组；原OpenRouter outbound policy case迁为显式provider.body配置的实际wire断言，不恢复profile硬编码。移植错误状态码为spec §8.1，usage只删除已移除的费用断言，不删除nullable/invalid计数断言 |
| 会话头冲突、token分离、坏Host/Origin、body/content-type/depth/model限制、重复键、8+1并发、oversize SSE | `tests/integration/router_test.go` 的safety组；保留拒绝后的0请求/0行和第9请求429断言 |
| 实际密钥选择的positive control、原始及解码后DB/WAL/stderr/REST/SSE非空敏感信息扫描 | `tests/integration/security_test.go` 的全部3个Test，不能缩减sentinel集合或跳过扫描表面；两次选中provider都通过通用配置表达，不恢复专用profile |
| queue full/完成失败/真正SQLite full、进行中的流不重放、客户端重试是两个入站、下游取消有界传播 | `tests/integration/fault_test.go` 的全部6个Test；历史名称中的RejectsNewAdmission/PausesAdmission不是新期望：完成统计故障改为degraded后继续服务且ready不变、后续完成记录照常落库（不再保留"之后全部留inflight"的旧期望），真正SQLite full造成Start失败仍503/0派发，不混淆两类错误 |
| 同会话工具轮、restart、选中失败不fallback、取消与下一轮选择、跨endpoint共用全局并发 | `tests/integration/configured_endpoints_test.go` 的4个通用Test；取消后的行为按新轮/continuation规则，不保留expired_rebind/TTL断言；shadow专属case留Task12处理 |
| 真实init生成token双面鉴权与TUI重启代理不影响Core流 | `tests/integration/auth_init_test.go` 的唯一Test、`tests/integration/tui_restart_isolation_test.go` 的唯一Test；仍是离线代理验收，不冒称真实TUI/live证据 |

新增本期集成case使用 `TestHot` 前缀；以上既有通用case在本阶段保留函数名供gate准确定位，更新fixture/断言而非删除case、`t.Skip`、提前return或缩小子测试矩阵。移植时复用共享transport锁，不 `t.Parallel` 改全局DefaultTransport。未选中的遗留行为case仍必须可编译：`-run` 只过滤执行，不过滤 `_test.go` 编译；如前序DTO/API变更导致编译失败，必要的引用/fixture类型调整必须提前完成，不能用build tag、排除文件或测试stub绕过。

- [ ] **Step 7b：运行明确scope的普通/race GREEN并review。** 从repo root执行以下命令；先编译整个integration包，再用 `-list` 核对wire/safety/privacy/lifecycle四组每个固定case都存在、Hot case非空，普通与race执行**完全相同**的scope。`-v` 中上述case及其原有子矩阵必须实际RUN/PASS，不以SKIP或空匹配当GREEN。

```bash
T11_WIRE='Test(FakeTransportDelegatesOnlyExactLoopback|JoinWaitsForCoreBeforeRestoreAndUnlock|NoFallbackOnGoRateLimit|GoFailureMatrixExactlyOneAttemptNoFallback|OpenRouterSelectedMirrorExactlyOneORAttempt|OpenRouterOutboundPolicyFieldsExecutable|RedirectToMaliciousHostIsNotFollowed|TransportDisconnectBeforeFirstByte|AbruptEOFAfterCommittedSSEEvent|CommittedSSECommentThenUpstreamError|SSEArbitraryFragmentationAndToolDeltas|MissingUsageStaysNullableWithNilEstimate|CachedGreaterThanPromptIsInvalidWithNilEstimate)'
T11_SAFETY='Test(SessionHeaderConflictRejectedWithoutUpstream|TokenCrossUseRejectedBothDirections|BadHostAndOriginRejectedWithoutUpstream|RequestLimitRejectionsDoNotReachUpstream|NestedDuplicateKeyRejectedWithoutRowsOrUpstream|ConcurrencyLimitRejectsNinthWithoutUpstream|OversizedSSEEventFailsBeforeCommitWithoutReplay|InitGeneratedTokensAuthenticateDataAndControl)'
T11_PRIVACY='Test(NoSensitiveSentinelsInPersistenceDiagnosticsOrControl|SensitiveScanOpenRouterSelected|ControlSnapshotIsContentFree)'
T11_LIFECYCLE='Test(QueueFullLatchesDegradedAndRejectsNewAdmission|CompletionWriteFailureLeavesInflightUnknownAndPausesAdmission|GenuineStoreSQLiteFullPreservesInflightAndPausesAdmission|QueueFullDuringActiveStreamDoesNotReplay|ClientRetryIsTwoInboundRequests|SlowDownstreamCancellationIsBoundedAndObserved|ConfiguredThreeAgentsToolCyclesSharedSessionRestart|ConfiguredSelectedFailureNoFallback|ConfiguredThreeAgentsCancelAndRebind|ConfiguredGlobalAdmissionAcrossEndpoints|API2TUIRestartIsolation)'
T11_SCOPE="^(TestHot.*|${T11_WIRE}|${T11_SAFETY}|${T11_PRIVACY}|${T11_LIFECYCLE})$"
go test ./tests/integration -run '^$' -count=1
go test ./tests/integration -list "$T11_SCOPE"
go test ./tests/integration -run "$T11_SCOPE" -count=1 -v
go test -race ./tests/integration -run "$T11_SCOPE" -count=1 -v
```

这是Task11的**阶段scope GREEN**，不等于 `verify integration` 或全量integration通过。仍未迁移的legacy-only执行断言及fuzz seed/shared fixture余项由Task12完成清理/移植，随后 `go run ./scripts/verify integration` 必须无 `-run` / 文件过滤通过；不能拿此scope代替最终门禁或为安全失败继续收窄scope。

### Task 12：最终删旧、全套验证、平台与runtime-free发行检查

**Files:**
- Delete（依赖已迁完才删）: `internal/config/v2.go`, `internal/config/document.go`, `internal/session/binding.go`, `internal/session/configured_service.go`, `internal/upstream/go.go`, `internal/upstream/openrouter.go`, `internal/upstream/configured_prepare.go`, `internal/gateway/configured_validate.go`
- Delete legacy-only package files/tests: `internal/routing/choose.go`, `internal/routing/calendar.go`, `internal/routing/calendar_test.go`；`internal/provider/provider.go`, `internal/provider/provider_test.go`, `internal/provider/boundary_test.go`；`internal/model/model.go`, `internal/model/model_test.go`, `internal/model/offering.go`, `internal/model/offering_test.go`；`internal/endpoint/endpoint.go`, `internal/endpoint/endpoint_test.go`；`internal/routeidentity/identity.go`, `internal/routeidentity/reference.go`, `internal/routeidentity/url.go`, `internal/routeidentity/identity_test.go`, `internal/routeidentity/reference_test.go`, `internal/routeidentity/url_test.go`（URL/path安全测试先迁到Task1/2）。
- Delete registry-only sources after import removal: `internal/app/registry_bootstrap.go`, `internal/app/registry_snapshot.go`, `internal/store/registry.go`, `internal/store/registry_bootstrap.go`, `internal/store/schema_registry.go`, `internal/store/schema_configured.go`, `internal/credentials/metadata.go`, `internal/credentials/metadata_test.go`；对应registry bootstrap/permission/enabled/CLI tests不再要求shadow行为。
- Delete费用实现/tests: `internal/usage/estimate.go`, `internal/usage/estimate_test.go`；删除旧cost种类/price/profile表，不是隐藏字段。
- Modify: `internal/config/config.go`, `internal/config/validate.go`, `internal/configured/graph.go`, `internal/configured/path.go`, `internal/configured/revision.go`, `internal/session/service.go`, `internal/session/observations.go`, `internal/upstream/profile.go`, `internal/upstream/prepare.go`, `internal/gateway/validate.go`, `internal/app/dispatch.go`, `internal/app/serve.go`, `internal/app/run.go`, `internal/app/snapshot.go`, `internal/store/bindings.go`, `internal/store/requests.go`, `internal/store/snapshot.go`, `internal/store/migrations.go`, `internal/store/sqlite.go`, `internal/usage/normalize.go`, `internal/usage/usage.go`（删旧类型/functions/import/legacy分支；移植后的公共helper可留原路径，不额外改包名）。
- Modify remaining regression tests: `internal/config/config_test.go`, `internal/config/document_test.go`, `internal/config/v2_test.go`, `internal/configured/graph_test.go`, `internal/session/service_test.go`, `internal/session/observations_test.go`, `internal/session/configured_service_test.go`, `internal/upstream/prepare_test.go`, `internal/upstream/configured_prepare_test.go`, `internal/gateway/validate_test.go`, `internal/gateway/configured_validate_test.go`, `internal/gateway/chat_shape_test.go`, `internal/usage/usage_test.go`, `internal/usage/configured_normalize_test.go`（旧功能专属case删除，共享不变量case迁到已定义的新API，不保留对已删除symbol的引用）。
- Modify remaining integration consumers: `tests/integration/registry_readonly_test.go`, `tests/integration/configured_migration_test.go`, `tests/integration/configured_endpoints_test.go`, `tests/integration/router_test.go`（处理Task11 scope以外的旧registry/003/模式切换/identity/pinning-calendar专属case及fuzz seed/shared fixture余项；仅删旧功能断言，保留新期仍成立的安全不变量，确保最终无scope过滤的integration entry通过）。
- Modify: `internal/store/hot_switch_test.go`（Task4创建、Task12时已存在；`package store`，在此补入 `TestHotOnlyInitialMigration`，可访问同包 `migrations/expectedColumns`）。
- Create: `internal/app/hot_cleanup_test.go`。
- Modify: `scripts/verify/main.go`, `scripts/smoke/package-smoke.sh`, `scripts/smoke/package-smoke.ps1`, `scripts/smoke/console/main_windows.go`, `scripts/smoke/console/main_windows_test.go`, `.github/workflows/verify.yml`, `.github/workflows/release.yml`（只替换旧config/DTO/命令oracle，不增加审计workflow）。
- Modify platform tests: `tests/platform/configured_package_test.go`, `tests/platform/configured_package_oracle_test.go`, `tests/platform/configured_pairing_test.go`, `tests/platform/control_api2_test.go`, `tests/platform/package_test.go`, `tests/platform/portability_test.go`, `tests/platform/status_cleanup_test.go`；移植保留permissions/smoke/runtime/buildpairing测试。
- Modify fixture `internal/config/testdata/config-valid.toml` 为新schema；移植引用该fixture的Go/platform tests；旧V1/profile-only tests删除，通用security/transport/JSON/Relay/storage tests保留并用新API。

**Interfaces:**
- Consumes: Task1–11所有最终接口；Produced API名字/类型不再改名，只删除无调用者旧接口，禁止发布两个Dispatch/Begin/Prepare配置模式。
- Produces: 仅新schema_version2路由；一份schema；一条真实模型请求路径；POST切换唯一writer；同发行合同；现有native release smoke和验证入口可运行。

- [ ] **Step 1：添加最终closure断言，不用注释文本误报。** `TestHotNoLegacyRuntimeImports` 在产品依赖图尚含旧包时RED；以下schema guard在Task4后应已GREEN，不能假称为新增RED。测试Go AST/imports/SQLite surface/CLIhelp：无internal/routing/provider/model/endpoint/routeidentity导入，无V1 Parse分支/Legacy dispatch，无shadow5表、identity/TTL/cost columns，无model/offering命令；data `/v1/chat/completions`→404，model deepseek-auto拒绝，unsupported api拒绝。历史文档和工具审计目录可以出现旧词，不作为需清掉的产品代码。

```go
// package store，文件internal/store/hot_switch_test.go（Task4创建）
func TestHotOnlyInitialMigration(t *testing.T) {
    if len(migrations)!=1 || migrations[0].version!=1 {t.Fatal("legacy migration chain remains")}
    for _,name:=range []string{"endpoint_selection","session_bindings","request_records","schema_migrations"} {
        if _,ok:=expectedColumns[name]; !ok {t.Fatalf("missing %s",name)}
    }
    if len(expectedColumns)!=4 {t.Fatal("shadow registry remains")}
}
// package app，文件internal/app/hot_cleanup_test.go
func TestHotNoLegacyRuntimeImports(t *testing.T) {
    command:=exec.Command("go","list","-deps","./cmd/router")
    command.Dir=filepath.Join("..","..")
    raw,err:=command.Output(); if err!=nil {t.Fatal("product dependency graph unavailable")}
    for _,name:=range strings.Fields(string(raw)) {
        for _,obsolete:=range []string{"routing","provider","model","endpoint","routeidentity"} {
            if name=="local-llm-router/internal/"+obsolete {t.Fatalf("legacy product dependency: %s",obsolete)}
        }
    }
}
```

- [ ] **Step 2：验证guard/RED后删除。** `go test ./internal/store -run '^TestHotOnlyInitialMigration$' -count=1`应PASS；`go test ./internal/app -run '^TestHotNoLegacyRuntimeImports$' -count=1`先FAIL（如旧依赖已全去除则作为GREEN guard记录，不倒造RED）。删除已无新消费者的旧路径，`go build ./...`每组删除后必须通过。`randomRequestID`、`identity.go`内Error/sessionErr与HMAC helper已供新Router使用的部分留下；不能误删。删除cost估算后NormalizeChat不需要upstreamProfile，删除旧Normalize(profile)与旧Rates；profile.go只留下UserAgent/ReasoningMapping所需通用type，不保留专用枚举/RequiresDetails。
- [ ] **Step 3：修改发布synthetic配置与smoke oracle。** 原package-smoke有V1和V2片段，改成三个假同模型provider+同endpoint新格式，file/env synthetickey，没有nonecredential；验证use→selection/gen→工具continuation→新轮、status/providerstats、same state restart。保留stripped PATH/私有home/空格+CJK/LFCRLF/Windows ACL+Job+cursor restoration/readonly TUI/buildpairing/no realnetwork，不创建新smoke runner。
- [ ] **Step 4：运行所有常规GREEN。** 完成剩余integration fixture/legacy-only清理后，以下 `go run ./scripts/verify integration` 是**必需的全量GREEN**，按真实runner执行整个包；Task11的阶段scope不能替代它，不能加入 `-run`、文件过滤、build tag或跳过应保留的安全回归。

```bash
go build ./...
go vet ./...
go test ./... -count=1
go run ./scripts/verify selftest
go run ./scripts/verify fast
go run ./scripts/verify integration
go run ./scripts/verify race
go run ./scripts/verify platform
CGO_ENABLED=0 go test ./internal/store -count=1
bun test --preload @opentui/solid/preload apps/tui
./node_modules/.bin/tsc --noEmit --project tsconfig.json
go test ./internal/control -run '^TestGeneratedTypeScriptZeroDiff$' -count=1
```

这些是执行期命令，不是本轮已通过列表。fast要求Bun1.3.14，platform会打印可选nativeartifact NOT_RUN；普通entry成功不能代替发行artifact测试。race不支持平台按真实NOT_RUN；不会加入live到默认CI。
- [ ] **Step 5：native provisional/final发行验收（仅在执行/发行获准后）。** 使用已有临时目录，先验证父目录，再创建；以下darwin本机命令精确引用现有flags，不发布远端、不自行commit/tag：

```bash
ls -d "/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode"
RUN_ROOT="$(mktemp -d "/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/router-hot-switch.XXXXXX")"
chmod 700 "$RUN_ROOT"
go run ./scripts/build/main.go --target darwin/arm64 --version 0.0.0-hot-switch --commit "$(git rev-parse HEAD)" --output "$RUN_ROOT/stage"
go run ./scripts/package/main.go --stage "$RUN_ROOT/stage" --out "$RUN_ROOT/provisional.tar.gz" --channel primary --maturity NOT_RUN
bash scripts/smoke/package-smoke.sh "$RUN_ROOT/provisional.tar.gz" 0.0.0-hot-switch
go run ./scripts/package/main.go --verify "$RUN_ROOT/provisional.tar.gz"
ROUTER_TEST_ARCHIVE="$RUN_ROOT/provisional.tar.gz" go test ./tests/platform -run '^(TestActualPackageSmoke|TestConfiguredActualPackageEndpoints)$' -count=1 -v
```

`RUN_ROOT` 必须是实施者创建并确认归属的绝对私有临时目录；值来自平台实际操作而非文本占位。matchingarchive与differentCore pairing按现有 `TestConfiguredActualPackageBuildPairing` 输入创建真实不同build，不能伪造JSON identity。已做native测试才能沿用现有packager `--maturity PASS --tested-native --tested-os`，tested-os从本机实际读得，不捏造版本；对重包后的最终archive重新smoke、verify和artifact tests。Linux/Windows由其nativehost执行同已有workflow；Windows按已有workflow中实际定义的 `$archive` 执行 `& scripts/smoke/package-smoke.ps1 -Archive $archive -Version '0.0.0-hot-switch'` 与现有consoleJob测试。无对应host/工具则记录NOT_RUN，不宣称全部release PASS。
- [ ] **Step 6：最终review与交接。** 核对本计划coverage表、diff范围、无secret/消息/原会话ID、generatedzero-diff、一次派发、锁顺序、故障矩阵；material findings修复并重跑owner+最终验证。实现只在必需验证通过、重大问题关闭后算完成；live项未授权可保持NOT_RUN，但缓存成功标准只能标待真实验收。是否提交/合并/发布另由用户明确决定。

## 2. 逐项授权的真实验收（独立gate，不属于离线task的默认执行）

所有项目只在用户**逐项**同意后执行；不读取实际账户文件作为本轮规划探索，不运行 `doctor --live` 或verify.live。人工验收记录使用现有正常输出/验证记录，不新建审计流程。

- [ ] **L1 commandcode**：用户同意账户/模型/预算后，显式 `router doctor --live --provider commandcode` 及该provider一段真实OpenCode流式+带reasoning工具轮，观察usage/cache字段和历史是否回传reasoning_content。失败不自动转其他账号。
- [ ] **L2 commandcode2**：单独同意后执行同等验证，不把L1授权扩展为L2；观察实际quota/费用，原始key不进入日志/记录。
- [ ] **L3 opencode-go**：单独同意后验证配置header的sessionHMAC、stream/reasoning/tools/usage两种cache字段；不为实测新增profile。
- [ ] **L4 真实会话中切换**：再次取得用户同意切换方向/预算；回答流进行中use，记录§1.1(1)完整旧输出、(2)同轮旧/新消息新、(3)不重建会话/不重启、(4)日志/status/TUI实际provider/cache、(5)逐会话切后首请求miss及后续hit的**实际结果**。若第5不满足，记录上游缓存/模型因素，不改历史或cached_tokens造成功。
- [ ] 真实OpenRouter reasoning_details暂不验收，本期不开新账号、不补跨家族能力；未来接入单独设计/授权。

## 3. Spec coverage 与规划self-review

| Spec条款 | 任务/验证归属 |
|---|---|
| §3复用和删V1/固定targets/calendar/alias/root path | Tasks2/7/10渐进接入，Task12最终closure |
| §3 profiles/shadow/model/offering命令/旧字段/TTL/fingerprint/费用 | Tasks3/4/6/9/10替代，Task12删除旧实现和专属测试 |
| §4 TOML字段/三引用/strict/URL/header/body/default/upstreams/limit/check | Tasks1–3、10；字段级安全错误与configcheck0网络测试 |
| §5四表/selection三启动情况/14天+50000/绑定cleanup/recovery | Tasks4/5/7；Task11restart/removedprovider |
| §6.1入口鉴权/limits/sessionHMAC/selected检查入库前/事务/只选key/一次派发 | Tasks3/4/5/7/11 |
| §§6.2–6.3最后role+五行矩阵/一次读取/frozenselection | Tasks3/5/7/11 |
| §6.4顺序/顶层覆盖/sessionheader/includeusage/改名/确定性/rawbytes | Task3；Task5冲突零写；Task11上游byteoracle |
| §6.5宽进denylist/strictJSON/messages/tools | Task3；Task11原样unknown/400 bypass |
| §6.6响应映射/finish/cache/提交取消超时资源限制 | Tasks6/7，沿用SSE/transport回归 |
| §6.7标题例外/首次router/坏绑定key/工具中途user | Tasks5/7/11 |
| §7命令/API/错误/锁/幂等凭据校验/DB后发布/唯一switch/finishing | Tasks5/8/9/11 |
| §8全部HTTP错误/2KiB/不记原文/写前失败/统计降级/CLI具体内容 | Tasks1/4/6/7/8/9/10 |
| §9一行日志/selectionreset/providerUTCstats/snapshot/TUI只读 | Task9合同+安全+render；Task11/12包装验证 |
| §10init/integrate/清单/doctoroffline+explicitlive | Task10；附录L1–L4独立许可 |
| §11单测/fake三上游/race/platform/Bun/真实环境 | Tasks1–12；附录逐项live，非本轮结果 |
| §§1–2与12–13不变量/风险/不做项 | Global Constraints、0.3解释、Review Focus、livegate |

**规划self-review（编写者本人完成，不替代实施review）：**

- [x] 逐项重读spec §§3–11，以上覆盖表指出owner与测试；§1.1缓存项留逐项授权live，未虚构本地保证。
- [x] 检查Files均为已探索的现有路径或明确Create；没有臆造现成runner/`reopen`命令，没有改spec状态。
- [x] 新接口在Interfaces明确产生/消费，Current.Generation是读到的入口代次而不是binding代次；Body/Route/key不进入store DTO；End与Complete不更新provider。
- [x] 检查五项Review Focus分别落到明确task的RED/GREEN/fake验证，不靠最终“注意风险”代替测试。
- [x] 扫描未完成占位/笼统校验/省略接口引用；例子是局部真实测试和关键实现，测试fixture明确归属；平台路径与runtime输入来自实际环境，不伪造结果。
- [x] 阶段build gate及最终删旧顺序已明确，未独立删除仍有调用者的产品包；无新依赖、无额外未来接口、无新审计体系。
- [x] 本次计划修订已实际核对integration runner及现有Test清单：Task11普通/race同scope覆盖Hot与必须提前移植的安全/取消/资源/隐私/TUI重启回归，整个包仍需编译；全量verify integration归Task12必需GREEN。store/app两项closure guard的Files归属已分别注明。本轮仅修文档，不重复执行baseline或上述未来实施命令。

**交接：**请用户审阅本文件及0.3保守解释。本轮到规划为止；没有实施授权，也不会自动开始Task1。建议获准后按12个task顺序使用新implementer任务执行，每个deliverable做独立review，再做整体review；真实账号测试仍按L1–L4分别询问。
