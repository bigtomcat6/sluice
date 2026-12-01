# Local LLM Router MVP Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use `superpowers:executing-plans` for sequential implementation, or `superpowers:subagent-driven-development` only after the user selects that execution method. Steps use checkbox (`- [ ]`) syntax for tracking. 本计划只授权阅读；开始实施仍需用户批准规格、计划与实际仓库位置。

**Goal:** 构建两上游、单模型、时段选择与会话固定的本地 Router，并交付三个只读视图的独立 TUI。

**Architecture:** Go Core 独立处理模型流量和 SQLite 元数据。TypeScript/SolidJS/OpenTUI 仅通过两个只读控制端点访问 Core。静态凭据从环境或用户指定的 OpenCode API-key 条目引用，任何自动 OAuth/重试/跨上游 fallback 均不属于本计划。

**Tech Stack:** Go 标准库、TOML、modernc SQLite；TypeScript、SolidJS、OpenTUI、Bun；OpenAPI 3.1、HTTP JSON、SSE。

**Spec:** [MVP 范围基线](../specs/2026-09-20-llm-router-mvp-scope.md) 与 [架构规格](../specs/2026-09-20-llm-router-architecture-design.md)。范围冲突先服从 MVP 基线，再修改本计划，不允许执行者自行增加功能。

版本：R1.0 · 2026-09-20  
状态：已完成文档自审；全部实现任务未执行。代码块是任务内的测试/算法契约，不是已验证能直接编译的完整仓库。

## Global Constraints

- 一个逻辑模型 `deepseek-auto`；两个 target ID `opencode-go`、`openrouter`。
- Core 使用 Go；TUI 使用 TypeScript + SolidJS + OpenTUI + Bun，且不得直接读 SQLite 或上游 credential。
- UTC 高峰仅周一至周五 `[01:00,04:00)` 和 `[06:00,10:00)`；其他为低峰。
- Session idle TTL 默认 24h；有在途请求不允许过期；重启后不重放。
- Router 对每个入站模型请求最多一次应用层上游派发；自动 retry/fallback 数量为 0。
- API key 来源只允许 env 和显式授权只读 OpenCode；OAuth、keyring 和 Credential Broker 不实现。
- 监听默认 `127.0.0.1:8787` / `127.0.0.1:8788`；data/control token 分离。
- 并发模型请求 8；请求体 8 MiB；头 32 KiB；JSON 深度 64；SSE event 1 MiB；非流式响应 32 MiB。
- 上游 header/首字节/流空闲上限分别 180s；单请求 60min；下游单次写 30s。
- 完成队列 1024；终态请求保留 14 天且最多 50,000 条；绑定最多 10,000；不删有效绑定腾位置。
- 控制端点只有 snapshot 与 events；最多 4 个 SSE 订阅者；最新快照 1 次/秒；单快照 512 KiB。
- TUI 只有 Overview、Sessions、Settings；Settings 只读；最低可用尺寸目标 80×24。
- 配置修改后重启；不做热重载、服务安装器、自动更新、账号/Profile/MCP/Skills 管理。
- 所有第三方内容核查、真实上游测试、最低 OS 和 native 打包验证记录版本/日期，不预填 PASS。
- 快测默认不访问外网、不使用付费模型、不读取用户真实 auth 文件。

## Review Focus

1. **客户端辅助请求没有 session header**：必须明确拒绝或在 M0 修订受支持版本，不从 prompt/连接信息猜；T01、T05、T09 有覆盖。
2. **并发首请求恰逢高峰边界/24h 过期**：一个有效 binding generation 只产生一个目标；T07、T08、T09 有覆盖。
3. **thinking/tool 历史在两端字段不同**：不能“普通聊天能返回”就认定兼容，不能隐式关闭 reasoning；T01、T05、T06 有覆盖。
4. **上游请求已发出但客户端取消或 DB 写失败**：不能重放、不能把未知账单当零；T06、T11、T16 有覆盖。
5. **Windows 成功编译但权限/终端/native 库失败**：提前原生测试，最终按证据限制支持等级；T01、T03、T14、T17 有覆盖。

---

## P01. 执行前状态与仓库纪律

这次没有可确认的 Router 实际代码仓库；不要把 HostToolsMCP、量化系统或其他项目当作本项目。正式执行前必须取得用户指定的本地仓库目录，检查其 Git 状态和已有文件，再决定 Create/Modify。

文档以新项目为基线。发现同名文件已有实现时，先对照契约审查，不允许直接覆盖。执行者先读取工作目录中的 AGENTS.md 等项目约束；记录基线 SHA；按已批准方式使用独立工作树/功能分支。不能把本次文档自审当作实施授权。

默认建议按 T01–T18 顺序逐项完成，因为绑定、stream、usage 与控制快照高度依赖共同契约。并行最多用于独立平台验证或已有固定契约后的 TUI 与 CLI，不让多个 agent 同时改变 schema 或协议。

每个任务都遵循：写最小失败测试 → 运行确认失败原因 → 最小实现 → 目标测试与相关回归 → 自审并提交。编译错误的 RED 只能说明接口尚未实现；至少一条行为断言必须在后续回退实现时重新变红，证明不是空测试。

`git commit` 只包含本任务涉及文件；不使用 `git add .` 收集陌生改动。不存在代码时不能报告测试 PASS。下文列出的文件是**将来创建的位置**，本交付包本身不含产品实现。

## P02. 阶段、任务和可演示交付

| 阶段 | 任务 | 可演示结果 | 退出门槛 |
|---|---|---|---|
| M0 Protocol/Packaging Probe | T01 | 已锁版本、两条 wire profile 证据、三系统 TUI 装载探针 | session/reasoning/tool/分发路线均无未解释阻塞 |
| M1 Transparent Gateway | T02–T06 | 单目标通过本地 endpoint 完成合成 stream/tool 请求 | 正确取消、隔离密钥、无 retry；尚非正式版本 |
| M2 Scheduled Session Router | T07–T09 | 新会话按时段选择，旧会话固定并可恢复 | 边界、并发、失效身份均通过 |
| M3 Metadata & Read-only Control | T10–T12 | 有来源标识的估算、元数据恢复、snapshot/SSE | 不泄漏内容，缺失用量不冒充零 |
| M4 Minimal TUI & CLI | T13–T15 | 三个只读视图与最小命令完成闭环 | TUI 退出不影响流、集成命令不修改外部文件 |
| M5 Validation & Preview | T16–T18 | 当前平台真实 OpenCode 使用与可分发预览包 | 证据矩阵、用户试用和最终范围审查 |

任何阶段增加 OAuth、第三个 target、quota engine、自动 fallback 或设置写 API，都先停止并提出范围变更，而不是创建临时分支绕过本计划。

## P03. 共享接口词汇和文件归属

以这些名称保持任务间一致；具体序列化字段以架构为准。实现可以保持 unexported，但跨包调用处的语义不能随意变化。

| 包 | 输入/输出接口 | 首次提供任务 |
|---|---|---|
| config | `Parse([]byte) (Config, error)`；`Validate(Config) error`；`Revision(Config) string` | T02 |
| platform | `EnsurePrivateDir(string) error`；`WritePrivateFile(string, []byte) error`；`AcquireLock(string) (func() error, error)` | T03 |
| credentials | `Resolve(context.Context, Ref) (string, error)`；Ref 字段为 Kind、Env、Path、ProviderID | T04 |
| upstream | `Prepare(ConfiguredTarget, json.RawMessage, string, string) (PreparedRequest, error)`，后两个参数为仅目标 key 与会话 HMAC；不接受下游 header | T05 |
| gateway | `Relay(context.Context, http.ResponseWriter, *http.Response, Profile, requestID string) (RelayResult, error)`，requestID 为 T09 已创建的本地 request_id；不接受 context key、也不由 T06 生成 | T06 |
| routing | `BandAt(Schedule, time.Time) Band`；`NextBoundary(Schedule, time.Time) time.Time`；`Choose(Band) TargetID` | T07 |
| store | `Open(string) (*Store,error)`；`(*Store).LoadBinding(context.Context,string,string) (Binding,error)`；`Start(context.Context,StartInput) error`；`Complete(context.Context,Completion) error`；`Close() error` | T08、T11 |
| session | `Identify(http.Header,string,[]byte) (string,error)`；绑定流程位于 `Service` 与 app.Dispatch，不再创建会单独落盘的第二套 Bind API | T09 |
| usage | `Normalize(Profile, json.RawMessage) (Usage,UsageState,error)`；`EstimateNano(Usage,Rates) (*int64,error)` | T10 |
| control | `NewHandler(SnapshotSource,string,string) http.Handler`，后两个参数为 controlToken 与允许的 host:port | T12 |
| TUI api/state | `decodeSnapshot`、`applySnapshot`、`connectEvents`、`disconnect` | T13 |
| app/CLI | `Run(context.Context,[]string,io.Writer,io.Writer) int`；依赖由显式 --config/--state-dir 指定，测试全部使用临时目录 | T15 |

**Profile** 是固定枚举 `go-deepseek-v1` / `openrouter-deepseek-v1`，不是动态插件。credential 参数是仅供 Core 内部使用的 string，禁止出现在公开 DTO。**Usage** 的计数是 nullable，**Rates** 为十进制字符串和有效日期。**SnapshotSource** 输出完整脱敏快照，不暴露 Store 对象。

### P03.1 跨任务数据类型冻结点

`Profile` 位于 upstream，取 GoDeepSeekV1/OpenRouterDeepSeekV1；其字符串分别为两个 wire_profile 值。`ConfiguredTarget` 的 ID、Model、ProviderSlug、MaxPromptPrice、MaxCompletionPrice 为 string，Profile 为枚举，ZDR 为 bool。`PreparedRequest` 的 URL 为 string、Header 为 http.Header、Body 为 []byte、Profile 为枚举。

`Binding` 位于 store：SessionHash、LocalModel、TargetID、TargetFingerprint、CreatedBand 为 string，Generation/CreatedAtMS/LastActivityAtMS 为 int64。`StartInput` 含 RequestID、Binding、UpstreamModel、ConfigRevision、DecisionReason、DispatchBand、StartedAtMS、DispatchAtMS；事务前生成确定 candidate，事务必须防止覆盖仍有效的不同 generation。

`Completion` 含 RequestID、BindingGeneration、FinishedAtMS、DurationMS、TTFTMS、CommitState、Status、UpstreamStatus、ErrorCode、Usage、EstimatedUSDNano、PriceRevision、CostKind；可未知的数值/时间使用指针，不把 nil 强制变为 0。恢复另设 RecoveredAtMS。完整字段与 null 规则对齐架构 A15–A17，不能把闭包中的原始请求体放进 Completion。

`SnapshotSource` 只暴露 `Latest(context.Context) (Snapshot,error)`，返回 Core 当前已生成快照；生成器由 app 按 1s 节奏驱动，控制 handler 的每次 GET 不直接查询 DB。`NewHandler` 的允许 host:port 来自已加载配置，不能写死测试地址进入生产。

为避免包循环，store 与 usage 的少量基础值类型放在各自所属包，RelayResult 只携带 RawUsage 与计时结果；app 负责 Normalize/Estimate 并构造 Completion。任何接口签名变化必须同时修改此节、所属 Task、架构字段与测试，不能依赖后续 agent 自行猜测。

**Relay 的 request_id 冻结**：T09 在接纳请求时创建唯一的本地 `request_id`，并把它作为 `Relay` 的显式最后一个参数传入；T06 不得从 context key 读取、不得自行生成或补写。A13 要求错误响应含稳定 code、脱敏 message 与 `request_id`，而 T06 会在 pre-commit 路径（非 2xx 映射、首帧 SSE error）自行写出响应，所以该 ID 必须随接口一次性传入。T06 的每一个 pre-commit sanitized JSON error 都必须在 body 中回显同一个 `request_id`；空或非法 ID 在提交前以稳定本地错误失败（不写出 body）。T09/T11 的记录与 T06 的响应因此可以按同一 ID 对齐。

## P04. Task T01 — 协议和跨平台分发探针

**目标**：在投入主实现前证明 OpenCode session、两个上游 wire 与 OpenTUI 打包路线可行。对应 AC03、AC07、AC13、AC25、AC27、AC28。

**Files — Create**：`tests/probe/manifest_test.go`、`tests/fixtures/profiles/manifest.json`、`tests/fixtures/wire/`、`scripts/probe-tui.tsx`、`docs/evidence/m0-compatibility.md`、`.github/workflows/probe.yml`。建立本项目自己的 Go/Bun 锁文件，模块路径使用已经确认的实际仓库身份，不冒充 OpenCode 官方仓库。

**Consumes**：三个规划文档、实际 repo、用户安装的 OpenCode 版本、用户明确授权的测试凭据。

**Produces**：每个 profile 的固定合成 fixture、模型 ID、请求头/响应头白名单、reasoning/tool 归一规则、工具版本、OS/CPU/终端以及 PASS/FAIL/NOT_RUN 状态。其 JSON 必须包含 `schema_version`、`opencode_version`、`profiles`、`platforms`、`observed_on`、`fixture_origin`（synthetic 或 authorized_live）与 `user_authorized_live`，不能把待测项写成通过。

- [ ] **RED：先规定证据完整性。** 每条 profile 至少有 stream、nonstream、reasoning、tool_roundtrip、cancel 五个 case，全部绑定 fixture 文件及结果。以下测试的 `validateManifest` 是此任务同一 test 包内实现的测试资料校验函数，不进入生产代码：

```go
func TestRejectIncompleteProbeManifest(t *testing.T) {
    raw := []byte(`{"schema_version":1,"profiles":[]}`)
    if err := validateManifest(raw); err == nil {
        t.Fatal("incomplete evidence must not authorize implementation")
    }
}
```

- [ ] 运行 `go test ./tests/probe -run TestRejectIncompleteProbeManifest -count=1 -v`，确认缺少校验器或未拒绝缺失证据导致失败。实现校验器后保留该负面样例。
- [ ] 采集**合成** coding 请求：定义纯函数工具 `add(a,b)`，让模型请求工具、回传结果、再结束。覆盖首次、继续、辅助调用、stream=false、客户端取消。请求记录移除所有 auth/header 值，仅保留必要结构；真实源码不得加入 fixture。
- [ ] 固定 profile：检查 reasoning 是否为文本别名，是否需要不可丢失 details，OpenCode 能否回传。若不兼容，不把缺失字段补成自创格式，不自动切换关闭思考模式，回到规格修订。
- [ ] 构建最小 Solid/OpenTUI 画面，在 macOS arm64、Linux amd64、Windows amd64 原生 runner 启动编译产物。移除开发 Bun/Node 的 PATH 后再启动；记录所有 native 库装载结果。只有 compile 结果不能满足本项。
- [ ] **GREEN + 审查**：完整 manifest 校验通过；无法运行的组合保持 NOT_RUN 并作为后续平台 gate。人工确认不包含 secret。提交 `test: capture router protocol and packaging probes`。

**停止条件**：缺稳定 session；思考/工具历史往返失败；MVP 主平台 native 包不能运行。此时不开始 TUI 正式页面或通用 adapter 平台。

## P05. Task T02 — 类型化配置与固定目标校验

**Files — Create**：`internal/config/config.go`、`internal/config/validate.go`、`internal/config/config_test.go`、`internal/config/testdata/config-valid.toml`、`configs/example.toml`。

**Consumes**：架构 A06、M0 model/profile 名称。

**Produces**：Config 的 Go 结构与 Parse/Validate/Revision。Config 包含 Server、Model、Routing、两个 Target、可选 PriceSnapshots；未知字段必须拒绝。`Revision` 稳定序列化非 secret 配置后计算 SHA-256。

- [ ] **RED：写未知键、非 loopback、额外 target、空宿主、两个凭据源同时配置的 table test。** 测试配置从此任务创建的合成 `testdata/config-valid.toml` 读取，不用用户配置。

```go
func TestUnknownConfigKeyRejected(t *testing.T) {
    raw := []byte("schema_version = 1\nunknown_feature = true\n")
    if _, err := Parse(raw); err == nil {
        t.Fatal("unknown configuration keys must fail")
    }
}
```

- [ ] 运行 `go test ./internal/config -count=1 -v` 确认 RED，尤其防止仅依赖 TOML 语法成功。
- [ ] 实现严格解码，再依次检查必填项、枚举、8 MiB 等固定资源边界、两个地址、目标限制、窗口和凭据互斥。测试必须区分 `config_unknown_key`、`config_invalid_address`、`config_invalid_target`、`config_invalid_calendar`。
- [ ] 对调配置 key 顺序后 Revision 不变；改变时段后配置 revision 改变；target fingerprint 不因价格改变而改变。将 fingerprint 的确切字段列在单独 table test 中。
- [ ] GREEN：`go test ./internal/config -count=1`；对例子执行 Parse，不允许无意生成不可解析 TOML。提交 `feat: validate minimal router configuration`。

**不做**：配置 watch、热重载、环境变量泛化插值、规则 DSL、第三 target。

## P06. Task T03 — 私有目录、本地 token 与实例锁

**Files — Create**：`internal/platform/paths.go`、`internal/platform/private_unix.go`、`internal/platform/private_windows.go`、`internal/platform/lock_unix.go`、`internal/platform/lock_windows.go`、`internal/platform/platform_test.go`、`tests/platform/permissions_test.go`。

**Consumes**：实际 state/config 路径；不读取 OpenCode 文件。

**Produces**：跨系统路径解析、私有文件创建、锁 release 函数、三个互不相同的 32-byte 随机值；已有 DB 且缺 secret 时拒绝自动重建。采用 OS 级锁，Windows 私有 DACL 通过平台实现校验。

- [ ] **RED：编写同目录二次加锁失败、释放后可再次加锁的测试。**

```go
func TestInstanceLockExclusive(t *testing.T) {
    dir := t.TempDir()
    release, err := AcquireLock(dir)
    if err != nil { t.Fatal(err) }
    if _, err := AcquireLock(dir); err == nil {
        t.Fatal("second owner unexpectedly acquired lock")
    }
    if err := release(); err != nil { t.Fatal(err) }
    release2, err := AcquireLock(dir)
    if err != nil { t.Fatal(err) }
    defer release2()
}
```

- [ ] 三系统运行 `go test ./internal/platform ./tests/platform -count=1`，确认初始 RED；不得用 build tags 把 Windows 测试全部跳过。
- [ ] 实现用户级路径与私有权限。已有文件不覆盖；symlink/属主/ACL 不安全时拒绝；错误消息不包含文件内容。创建 data-token、control-token、session-hmac-key，三者不相同。
- [ ] 加入空格、中文、未设置 XDG、旧 lock 文件但无活锁、权限拒绝的测试。验证停止后锁能由 OS 释放，不能基于残留 PID 误杀其他进程。
- [ ] GREEN：原生三系统结果分列；Windows 真实权限测试失败则不发布 Windows。提交 `feat: isolate local runtime files and instance ownership`。

## P07. Task T04 — 两种只读静态凭据来源

**Files — Create**：`internal/credentials/ref.go`、`internal/credentials/resolve.go`、`internal/credentials/opencode.go`、`internal/credentials/resolve_test.go`。

**Consumes**：Config 的明确 Ref。`Ref{Kind, Env, Path, ProviderID string}`。

**Produces**：`Resolve(ctx, Ref) (string,error)`，错误稳定为 missing/type_not_supported/file_invalid/permission_denied。返回值只供 Core 当前请求使用，绝不经控制 API 返回。

- [ ] **RED：用临时 JSON 文件证明 OAuth 不会被当作 API key。**

```go
func TestOAuthRejectedWithoutWritingSource(t *testing.T) {
    path := filepath.Join(t.TempDir(), "auth.json")
    raw := []byte(`{"openai":{"type":"oauth","access":"TEST_ACCESS","refresh":"TEST_REFRESH","expires":1}}`)
    if err := os.WriteFile(path, raw, 0600); err != nil { t.Fatal(err) }
    _, err := Resolve(context.Background(), Ref{
        Kind: "opencode", Path: path, ProviderID: "openai",
    })
    if err == nil { t.Fatal("OAuth must not be borrowed by V1") }
    after, err := os.ReadFile(path)
    if err != nil { t.Fatal(err) }
    if !bytes.Equal(raw, after) { t.Fatal("credential source was modified") }
}
```

- [ ] 运行 `go test ./internal/credentials -count=1 -v` 确认 RED。
- [ ] 实现 env 精确变量读取、文件 1 MiB 上限、严格选择 api 条目。文件读到不完整 JSON 只允许一次本地重读，不包含任何上游调用。不同来源不 fallback。
- [ ] 测试选定 API key 与未选 OAuth 共处；新请求前删除/替换条目；未选 key 的合成敏感值不出现在错误/日志；从未写回 auth 文件。
- [ ] GREEN：targeted tests + synthetic secret scan；提交 `feat: reference static credentials without importing accounts`。

**不做**：账户发现 UI、读取所有登录、refresh、keychain、token 前缀展示。

## P08. Task T05 — 模型契约、入站校验与两目标请求适配

**Files — Create**：`internal/upstream/profile.go`、`internal/upstream/prepare.go`、`internal/upstream/go.go`、`internal/upstream/openrouter.go`、`internal/upstream/prepare_test.go`、`internal/gateway/validate.go`、`internal/gateway/validate_test.go`。

**Consumes**：T01 fixtures、T02 Config、T04 Credential、会话 HMAC 字符串。

**Produces**：`PreparedRequest{URL, Header, Body, Profile}`；本地 `deepseek-auto` 映射；允许字段/内容类型校验；OpenRouter 单 slug 与静态 request constraints。测试用 URL 从构造依赖注入，生产 endpoint 固定。

- [ ] **RED：写上游 header 隔离测试。** `ConfiguredTarget` 在此任务定义，包含 ID、Model、Profile、ProviderSlug、ZDR、MaxPromptPrice、MaxCompletionPrice；Prepare 不接受下游 headers，网关必须构造全新 Header。以下两个固定字符串都实际作为输入参与测试。

```go
func TestCredentialsRemainBoundToTheirTargets(t *testing.T) {
    body := json.RawMessage(`{"model":"deepseek-auto","messages":[{"role":"user","content":"test"}]}`)
    goTarget := ConfiguredTarget{ID: "opencode-go", Model: "deepseek-v4.1-flash", Profile: GoDeepSeekV1}
    orTarget := ConfiguredTarget{ID: "openrouter", Model: "deepseek/deepseek-v4.1-flash",
        Profile: OpenRouterDeepSeekV1, ProviderSlug: "deepinfra", ZDR: true,
        MaxPromptPrice: "0.25", MaxCompletionPrice: "0.75"}
    a, err := Prepare(goTarget, body, "TEST_GO_KEY", "test-session")
    if err != nil { t.Fatal(err) }
    b, err := Prepare(orTarget, body, "TEST_OR_KEY", "test-session")
    if err != nil { t.Fatal(err) }
    if a.Header.Get("Authorization") != "Bearer TEST_GO_KEY" ||
       b.Header.Get("Authorization") != "Bearer TEST_OR_KEY" {
        t.Fatal("credentials crossed target boundaries")
    }
    if strings.Contains(fmt.Sprint(b.Header), "TEST_GO_KEY") ||
       bytes.Contains(b.Body, []byte("TEST_GO_KEY")) {
        t.Fatal("Go credential leaked into OpenRouter request")
    }
}
```

- [ ] 运行 `go test ./internal/upstream ./internal/gateway -count=1` 确认 RED。网关集成另外实际输入 `Authorization: Bearer TEST_DOWNSTREAM_TOKEN`、Cookie 与恶意 provider 字段，捕获 fake 上游请求并验证拒绝/去除，不能只检查从未传入的敏感标记。
- [ ] 实现方法/content-type/模型/文本内容校验、duplicate-key 与深度上限、策略逃逸字段拒绝。构造新请求头，不能复制下游 Authorization 再覆写一部分。
- [ ] 对完整输出 JSON 断言 `only` 只有指定 slug、`allow_fallbacks=false`、`data_collection=deny`、参数/隐私/cap 完整；客户端顶层 provider 对象一律拒绝。
- [ ] 依据 M0 wire profile 实现最小 reasoning 字段映射；无法往返 details 的 fixture 作为拒绝 case，不用“删字段”通过。测试非流式与流式处理共用同一映射表。
- [ ] GREEN：每个 Profile 的 golden payload 完全匹配；未知模型/图片/Responses 请求不会触发 fake 上游。提交 `feat: prepare constrained model requests for two upstreams`。

## P09. Task T06 — 有界 SSE 转发、提交与取消

**Files — Create**：`internal/gateway/relay.go`、`internal/gateway/sse.go`、`internal/gateway/commit.go`、`internal/gateway/limits.go`、`internal/gateway/relay_test.go`、`internal/gateway/sse_test.go`、`tests/fixtures/wire/synthetic-stream.sse`。

**Consumes**：已验证 Profile、上游 `*http.Response`、下游 ResponseWriter、context、T09 已创建的本地 `request_id`。

**Produces**：`Relay(context.Context, http.ResponseWriter, *http.Response, Profile, requestID string) (RelayResult, error)`；`RelayResult` 含 bytes、first_byte_at、commit_state、usage raw fields、terminal_state、UpstreamStatus/DownstreamStatus；不保存内容。requestID 由参数显式传入，T06 不读 context key、不自行生成。所有 pre-commit sanitized JSON error（非 2xx 映射、首帧 SSE error）都在 body 中回显同一 `request_id`；空/非法 ID 在提交前以稳定本地错误失败且不写 body。SSE 事件 parser 提供 `ParseSSE(io.Reader, maxEventBytes) ([]Event,error)` 仅用于有限测试输入；生产通过 callback/iterator 流式处理，不累计整个事件数组。

- [ ] **RED：证明一个合法事件任意拆包都不损坏。**

```go
func TestSSESplitAtEveryByte(t *testing.T) {
    raw := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"中\"}}]}\r\n\r\ndata: [DONE]\r\n\r\n")
    for cut := 1; cut < len(raw); cut++ {
        reader := io.MultiReader(bytes.NewReader(raw[:cut]), bytes.NewReader(raw[cut:]))
        events, err := ParseSSE(reader, 1024*1024)
        if err != nil { t.Fatal(err) }
        if len(events) != 2 { t.Fatalf("cut %d lost an event", cut) }
    }
}
```

- [ ] 运行 `go test ./internal/gateway -run 'TestSSE|TestRelay|TestCommit|TestCancel' -count=1 -v` 确认 RED。
- [ ] 实现 LF/CRLF、多行 data、UTF-8、comment、usage-only、tool delta、DONE/error 处理；最大只缓存一个事件。HTTP 头提交之前置 committed，注释同样会触发提交，不能等可见正文。
- [ ] 用 fake upstream 等待 `r.Context().Done()`，客户端取消后 2s 测试窗口内必须收到取消；这 2s 是测试调度容忍，不是额外生产等待。覆盖慢客户端阻塞、超大事件、首字节前/后断流，始终只派发一次。
- [ ] 非流式独立测试 32 MiB 上限和 usage 提取；profile 无变换时逐字节比较响应，profile 有变换时比较约定语义和完整工具 ID/参数分片。
- [ ] 非 2xx 映射与首帧 SSE error 的 sanitized body 断言同一 `request_id`，且不含上游 sentinel；空/非法 request_id 必须在 commit 前以稳定本地错误失败、不泄漏。
- [ ] GREEN：`go test ./internal/gateway -count=1`、流 parser 有界 fuzz；提交 `feat: relay model streams with cancellation and no replay`。

## P10. Task T07 — UTC 周历与简单目标选择

**Files — Create**：`internal/routing/calendar.go`、`internal/routing/choose.go`、`internal/routing/calendar_test.go`。

**Consumes**：已校验 Schedule，UTC clock。

**Produces**：BandAt、NextBoundary、Choose。`Band` 为 `peak`/`off_peak`；Choose 只映射到两个固定 TargetID。

- [ ] **RED：固定六个边界点及周末。** DefaultSchedule 为此任务创建的默认值构造器，实际服务必须使用 Config 的 Schedule。

```go
func TestPeakBoundaries(t *testing.T) {
    cases := []struct{ at string; want Band }{
        {"2026-09-21T00:59:59Z", OffPeak},
        {"2026-09-21T01:00:00Z", Peak},
        {"2026-09-21T04:00:00Z", OffPeak},
        {"2026-09-21T06:00:00Z", Peak},
        {"2026-09-21T10:00:00Z", OffPeak},
        {"2026-09-26T02:00:00Z", OffPeak},
    }
    for _, tc := range cases {
        at, err := time.Parse(time.RFC3339, tc.at)
        if err != nil { t.Fatal(err) }
        if got := BandAt(DefaultSchedule(), at); got != tc.want {
            t.Errorf("%s: got %s, want %s", tc.at, got, tc.want)
        }
    }
}
```

- [ ] 运行 `go test ./internal/routing -count=1 -v` 确认 RED。
- [ ] 使用 UTC weekday 与分钟区间计算，边界左闭右开。NextBoundary 枚举未来 8 天候选边界并取最早一次实际 Band 变化；不在 TUI 另写算法。
- [ ] 增加周五到周一、使用其他 Location 表示同一 instant、时钟回退、不把国家节假日/调休塞入周历的测试。
- [ ] GREEN：随机抽样验证 NextBoundary 前后 Band 不同、不会返回过去时间；提交 `feat: route new sessions by an explicit UTC calendar`。

## P11. Task T08 — SQLite 绑定与请求开始事务

**Files — Create**：`internal/store/sqlite.go`、`internal/store/migrations.go`、`internal/store/migrations/001_initial.sql`、`internal/store/bindings.go`、`internal/store/requests.go`、`internal/store/store_test.go`。

**Consumes**：T03 私有 state 与实例锁；A15 的 schema；数据库采用 file-based 临时库而非会逃过 WAL 行为的纯内存替代。

**Produces**：Open/LoadBinding/Start/Close；Complete 接口先定义，完成队列与实际恢复由 T11 实现。Start 在同一事务中写绑定与 inflight 请求。StartInput 包含 request_id、binding、target fingerprint、config revision、dispatch band 与 start time。此层不读取 credentials 或执行 HTTP。

- [ ] **RED：先证明重新打开不会丢失已经建立的绑定。** `fixtureStart` 是此文件内构造完整合成 StartInput 的 helper，必须明列两个静态目标与固定时间，不引用用户数据。

```go
func TestBindingSurvivesReopen(t *testing.T) {
    path := filepath.Join(t.TempDir(), "router.db")
    db, err := Open(path)
    if err != nil { t.Fatal(err) }
    input := fixtureStart("request-1", "session-hash-1", "opencode-go")
    if err := db.Start(context.Background(), input); err != nil { t.Fatal(err) }
    if err := db.Close(); err != nil { t.Fatal(err) }
    db, err = Open(path)
    if err != nil { t.Fatal(err) }
    defer db.Close()
    binding, err := db.LoadBinding(context.Background(), "session-hash-1", "deepseek-auto")
    if err != nil { t.Fatal(err) }
    if binding.TargetID != "opencode-go" { t.Fatal("binding changed after reopen") }
}
```

- [ ] 运行 `go test ./internal/store -count=1 -v` 确认 RED。
- [ ] 建三表、唯一键、索引、WAL、busy timeout 与 schema checksum。Start 的所有写操作在事务中，失败回滚；不能绑定写成功而请求记录丢失后仍派发。
- [ ] 添加重复 request_id、同 session 并发唯一性、schema 比程序新、migration 失败、写入权限拒绝与损坏 DB 的测试。错误不得触发删除重建。
- [ ] GREEN：关库/重开与迁移负面测试全部通过；提交 `feat: persist bindings and request starts transactionally`。

**索引**：request finished_at、started_at、session_hash+binding_generation；绑定 last_activity。不要先加价格目录或额度表。

## P12. Task T09 — 会话身份与路由协调器

**Files — Create**：`internal/session/identity.go`、`internal/session/binding.go`、`internal/session/service.go`、`internal/session/service_test.go`、`internal/app/dispatch.go`、`internal/app/dispatch_test.go`。

**Consumes**：T07 routing、T08 store、T04 credentials、T05 request adapter、T06 relay。

**Produces**：完整入站流水线；按键互斥的会话选择；24h 空闲过期；target fingerprint 检查；最多一次 Dispatch。

- [ ] **RED：先写冲突 header 不能静默选择的测试。**

```go
func TestConflictingSessionHeadersRejected(t *testing.T) {
    h := make(http.Header)
    h.Set("X-Session-Id", "session-a")
    h.Set("X-Session-Affinity", "session-b")
    _, err := Identify(h, "deepseek-auto", bytes.Repeat([]byte{1}, 32))
    if err == nil { t.Fatal("conflicting identity must be rejected") }
}
```

- [ ] 运行 `go test ./internal/session ./internal/app -count=1` 确认 RED。
- [ ] 实现顺序：验证 identity → 按 session key 加锁 → 查询有效绑定或计算 candidate → 校验 target fingerprint → 解析**选中目标**的 credential → 创建本次唯一本地 `request_id` → Start 事务 → 增加在途计数/释放锁 → 一次 RoundTrip → `Relay(ctx, w, resp, profile, requestID)`（传入同一次已创建的 ID，不得另生成也不得用 context key）→ 同 session 锁内更新内存 last_activity 后减少在途数 → 提交完成元数据。凭据错误不换目标；数据库错误不发送请求。credential 读取后、Start 前立即冻结 dispatch_at/dispatch_band/price snapshot，不能将 binding_created_band 当作本次费率。完成队列锁存 degraded 后拒绝新接纳，已有请求只结束不重放。
- [ ] 用 barrier 同时释放两个首请求，时钟恰位于 01:00 边界；二者必须共享一个 generation 和 target。用另一会话证明不同 session 不因锁被串行等到整个生成结束。
- [ ] 加入跨时段已绑定、24h 前一秒/恰好过期、有在途不允许过期、fingerprint 改变、缺失 session、case-insensitive header、长值与控制字符测试。
- [ ] fake Go/OR 各有计数器；429、401、503、断流时总派发都为 1。OpenRouter 返回错误不能流入 Go 分支。断言非 2xx / 首帧 SSE error 的 sanitized body 携带 T09 创建的那个 `request_id`，且与完成记录一致。GREEN 后提交 `feat: bind sessions to a single scheduled upstream`。

## P13. Task T10 — Usage 字段与十进制估算

**Files — Create**：`internal/usage/usage.go`、`internal/usage/normalize.go`、`internal/usage/estimate.go`、`internal/usage/usage_test.go`、`internal/usage/estimate_test.go`。

**Consumes**：T01 usage fixtures、T06 旁路字段、可选人工 Rates。

**Produces**：Usage nullable 计数、UsageState、EstimateNano；不提供额度预测接口。`Usage{PromptTokens, CachedTokens, OutputTokens *int64}`；`Rates{Input, Cached, Output string}`，日期有效性在调用前校验。

- [ ] **RED：缓存不能重复加到输入，且未知不能当 0。**

```go
func TestEstimateDoesNotDoubleCountCache(t *testing.T) {
    p, c, o := int64(1000), int64(900), int64(100)
    amount, err := EstimateNano(Usage{&p, &c, &o}, Rates{
        Input: "0.15", Cached: "0.003", Output: "0.60",
    })
    if err != nil { t.Fatal(err) }
    if amount == nil || *amount != 77700 {
        t.Fatal("expected 0.000077700 USD in nanodollars")
    }
}
```

- [ ] 运行 `go test ./internal/usage -count=1 -v` 确认 RED；添加 C=nil、P=nil、C>P、负计数、无价格和过期价格测试。
- [ ] 实现 `P-C`、十进制 big.Rat 运算和一次舍入；reasoning 已包含在 O 时不再加一次。每条 request 保存自己的价格 revision 和结果。
- [ ] 测试同一低峰 binding 进入高峰后用新的 dispatch band 费率；测试汇总 Go 与 OR 分列、缺失条数和零 token 的区别。不要计算含手续费或税的“实付总额”。
- [ ] GREEN：独立计算器/有理数 oracle 复核样例与随机值；提交 `feat: record nullable usage and explicit cost estimates`。

## P14. Task T11 — 完成写入、崩溃恢复与保留策略

**Files — Create/Modify**：`internal/store/completion_queue.go`、`internal/store/retention.go`、`internal/store/recovery.go`、`internal/store/completion_queue_test.go`、`internal/store/retention_test.go`、`internal/store/recovery_test.go`；修改 T08 requests 实现，不改其公共字段语义。

**Consumes**：Start 记录、RelayResult、Usage、Binding 活动状态。

**Produces**：1024 有界完成队列、锁存 telemetry_degraded 状态、恢复标记、14 天/50,000 行终态记录保留、10,000 binding 上限。补充接口 `RecoverInterrupted(context.Context) error` 与 `LoadRequest(context.Context,string) (RequestRecord,error)`。

- [ ] **RED：崩溃遗留记录不能被标成成功或再次发送。** 此任务提供 `RecoverInterrupted(ctx)`。

```go
func TestInflightRecoveredAsInterrupted(t *testing.T) {
    db, err := Open(filepath.Join(t.TempDir(), "router.db"))
    if err != nil { t.Fatal(err) }
    defer db.Close()
    input := fixtureStart("r-crash", "s-crash", "opencode-go")
    if err := db.Start(context.Background(), input); err != nil { t.Fatal(err) }
    if err := db.RecoverInterrupted(context.Background()); err != nil { t.Fatal(err) }
    rec, err := db.LoadRequest(context.Background(), "r-crash")
    if err != nil { t.Fatal(err) }
    if rec.Status != "interrupted" || rec.CommitState != "unknown" {
        t.Fatal("crash must preserve uncertainty")
    }
}
```

- [ ] 运行 `go test ./internal/store -run 'TestInflight|TestRetention|TestQueue|TestDisk' -count=1 -v` 确认 RED。
- [ ] 完成记录失败锁存 degraded 并让新模型请求返回 503，直到重启恢复；在途流不重发也不无限阻塞。已有 inflight 行用于标记不完整结果，不伪造零费用。恢复保留真实完成时间未知，仅设 recovered_at；推进关联绑定活动时间，防止崩溃立即迁移。
- [ ] Retention 每批最多 1,000 行，只删 completed/failed/cancelled/interrupted 终态且满足保留策略的请求；不删有效/在途绑定。有效 binding 达上限拒绝新 session。
- [ ] 故障注入覆盖 SQLite busy、disk full、worker 写失败、重复 completion 去重、旧 generation 完成乱序、队列未落盘时的 TTL 判定、停机 flush 超时。旧版本读取新 schema 失败必须保留文件。
- [ ] GREEN：恢复测试与 queue 压力验证；提交 `feat: recover telemetry without replaying model requests`。

## P15. Task T12 — 脱敏 snapshot 与只读 SSE

**Files — Create**：`api/control.openapi.yaml`、`internal/control/dto.go`、`internal/control/snapshot.go`、`internal/control/events.go`、`internal/control/auth.go`、`internal/control/control_test.go`；生成 `apps/tui/src/api/schema.d.ts`。

**Consumes**：app 的已加载 Config、Store 的脱敏投影、在途计数、Usage。

**Produces**：两个只读 endpoint；OpenAPI 3.1 schema；SnapshotSource；受控大小/数量的全量快照。

- [ ] **RED：data token 不能进入 control。** `staticSource` 是本 test 文件实现的 SnapshotSource，返回无请求的合法快照。

```go
func TestDataTokenCannotReadControl(t *testing.T) {
    handler := NewHandler(staticSource(), "TEST_CONTROL_TOKEN", "127.0.0.1:8788")
    request := httptest.NewRequest("GET", "http://127.0.0.1:8788/api/v1/snapshot", nil)
    request.Header.Set("Authorization", "Bearer TEST_DATA_TOKEN")
    result := httptest.NewRecorder()
    handler.ServeHTTP(result, request)
    if result.Code != http.StatusUnauthorized { t.Fatal("auth domains were merged") }
}
```

- [ ] 运行 `go test ./internal/control -count=1 -v` 确认 RED。先给 OpenAPI 定义全部 JSON 类型，再实现 DTO，不在前后端各自猜字段。
- [ ] 加入 Snapshot fields：api_version、server_epoch、sequence、generated_at、config_revision、data_state、status、完整 settings、sessions、recent_requests、usage_today_utc、truncated、counts。金额/sequence 用字符串，可空值按架构 A17.2 保留；合法空请求集仍必须有完整 Settings。DB 查询失败使数据对象 unavailable/null，不能返回成功全零。
- [ ] 每秒最多发布一次完整心跳快照（空闲也发布）；REST 读取缓存快照而非额外查询 DB。新 SSE 连接立即发送最新快照；最多 4 订阅者；一个慢订阅者不能延迟模型 Relay；512 KiB/100 sessions/50 requests 上限都测试。任意未知写请求 405/404，不存在隐式管理端点。
- [ ] 用 TEST_ONLY_PROMPT、TEST_ONLY_KEY、TEST_ONLY_TOOL_ARGUMENT 等标记注入内部结果，扫描 HTTP/SSE/日志，确保 DTO 投影不含原始敏感值。测试 Host/Origin 拒绝。
- [ ] GREEN：schema validation、snapshot golden、control tests、TS 生成类型零 diff；提交 `feat: expose bounded read-only router snapshots`。

## P16. Task T13 — TUI 连接层与只读状态模型

**Files — Create**：`apps/tui/src/api/client.ts`、`apps/tui/src/api/events.ts`、`apps/tui/src/api/decode.ts`、`apps/tui/src/state/store.ts`、`apps/tui/src/state/connection.ts`、`apps/tui/src/state/test-fixtures.ts`、`apps/tui/src/state/connection.test.ts`。

**Consumes**：T12 生成 schema 与真实 snapshot fixture；control endpoint 和 control token。

**Produces**：独立 connect/disconnect、版本/epoch/sequence 校验、重连退避和 stale 标记。TUI 不访问产品数据库。

- [ ] **RED：旧 epoch 的事件不能覆盖新进程快照。** 先写纯 reducer 测试；此任务定义 `ConnectionState`、`applySnapshot` 与本地 test fixture 构造器 `snapshot(epoch, sequence)`。

```typescript
import { expect, test } from "bun:test"
import { applySnapshot, emptyState } from "./store"
import { snapshot } from "./test-fixtures"

test("new server epoch resets sequence tracking", () => {
  const a = applySnapshot(emptyState(), snapshot("old", "100"))
  const b = applySnapshot(a, snapshot("new", "1"))
  expect(b.snapshot?.server_epoch).toBe("new")
  expect(b.snapshot?.sequence).toBe("1")
})
```

- [ ] 在 `apps/tui` 目录运行 `bun test src/state/connection.test.ts` 确认 RED；断线/迟到事件需以 connection generation 丢弃，不能只比较 epoch 字符串。
- [ ] 实现 1/2/4/10s 带小抖动的只读重连；token 401 和 API major mismatch 停止盲重试，显示明确状态。超过 5s 无新快照标记 stale。
- [ ] 测试未知 event、非法 JSON、null usage、sequence 超过 JS safe integer、断线保留快照、用户退出后不重连。API event decode 不使用 eval。
- [ ] GREEN：`bun test src/api src/state`、TypeScript typecheck；提交 `feat: connect TUI to the read-only control API`。

## P17. Task T14 — 三个 TUI 视图与终端行为

**Files — Create**：`apps/tui/src/app.tsx`、`apps/tui/src/keymap.ts`、`apps/tui/src/screens/overview.tsx`、`apps/tui/src/screens/sessions.tsx`、`apps/tui/src/screens/settings.tsx`、`apps/tui/src/components/status-line.tsx`、`apps/tui/tests/render.test.tsx`、`apps/tui/tests/keyboard.test.ts`。

**Consumes**：T13 store；只消费 DTO。

**Produces**：三视图、键盘、80×24 与 resize 空态、宽字符清洗、退出恢复。

- [ ] **RED：搜索输入中的 q 不退出。** 将快捷键解释写成可测纯函数 `routeKey({screen, inputFocused}, key)`，返回 `insert_text`/`quit_tui` 等动作。

```typescript
import { expect, test } from "bun:test"
import { routeKey } from "../src/keymap"

test("q belongs to a focused search input", () => {
  expect(routeKey({ screen: "sessions", inputFocused: true }, "q"))
    .toBe("insert_text")
  expect(routeKey({ screen: "overview", inputFocused: false }, "q"))
    .toBe("quit_tui")
})
```

- [ ] 在 `apps/tui` 目录运行 `bun test tests/keyboard.test.ts` 确认 RED，再实现 keymap，不让组件各自注册冲突 global key。
- [ ] Overview 将“新会话路线”和“现有绑定路线”分开展示；费用分列；partial/missing 显示 N/A。Sessions 顶部展示 loaded/total，不冒充完整历史。Settings 只读，不创建 credential 或修改 API。费用汇总标明 retained_records；有 unknown_count 时不能把已知小计当作完整总额。凭据仅呈现本进程最近读取状态，doctor --live 的结果不经新写接口返回。
- [ ] 写 80×24、120×40、小于 80×24、空数据、全部错误、中文/emoji/ANSI escape、长 target label 的 renderer/golden 测试。颜色之外必须有状态文字。
- [ ] 手工验证 macOS 实际终端和 Windows/Linux 预览终端；断线显示上次时间；退出后 terminal 恢复，fake model stream 仍继续完成。
- [ ] GREEN：TUI tests + native smoke；依赖扫描不存在 SQLite/OpenCode auth reader。提交 `feat: show three focused read-only router views`。

## P18. Task T15 — CLI 组合、诊断与 OpenCode 配置输出

**Files — Create/Modify**：`cmd/router/main.go`、`internal/app/run.go`、`internal/app/serve.go`、`internal/app/doctor.go`、`internal/app/integrate.go`、`internal/app/cli_test.go`；`docs/quickstart.md`。

**Consumes**：T02–T14；使用统一配置与 SnapshotSource，不另建业务实现。

**Produces**：Scope R16 中列出的命令。退出码 0 为成功，2 为输入/配置错误，3 为本地服务/存储不可用，4 为显式 live probe 失败；stderr 为安全人类错误，`--json` stdout 只含结构化结果。

- [ ] **RED：`integrate --print` 不修改任何外部文件。** 此任务测试通过 `Run(ctx,args,stdout,stderr) int`，通过实际支持的 --config/--state-dir 选项指定临时目录；prepareTestRouterConfig 是本 test 文件创建合法合成配置和 token 的 helper，不访问用户目录。

```go
func TestIntegratePrintHasNoWrites(t *testing.T) {
    root := t.TempDir()
    target := filepath.Join(root, "opencode.json")
    before := []byte(`{"agent":{"build":{"model":"existing/model"}}}`)
    if err := os.WriteFile(target, before, 0600); err != nil { t.Fatal(err) }
    configPath, stateDir := prepareTestRouterConfig(t, root)
    t.Setenv("HOME", root)
    t.Setenv("USERPROFILE", root)
    var out, stderr bytes.Buffer
    code := Run(context.Background(), []string{
        "--config", configPath, "--state-dir", stateDir,
        "integrate", "opencode", "--print",
    }, &out, &stderr)
    if code != 0 { t.Fatal("print command failed") }
    after, err := os.ReadFile(target)
    if err != nil { t.Fatal(err) }
    if !bytes.Equal(before, after) { t.Fatal("external config was modified") }
}
```

- [ ] 运行 `go test ./internal/app -run 'TestCLI|TestIntegrate|TestDoctor|TestShutdown' -count=1 -v` 确认 RED。除 fixture 外，禁用对真实 home/config 的解析。
- [ ] 实现 init 不覆盖、serve 前台、status 读取、config check 本地、doctor 默认离线。`--live` 必须是显式选项，不在 config 文件中隐式启用；其内置内容固定且非敏感。init 模板空 provider_slug 与可校验的 configs/example.toml 分开测试；已有数据库缺 HMAC key 时不自动修复。
- [ ] integrate 输出 `local-router/deepseek-auto` 的必要 provider、profile 字段、context/output limits 和本地 token 文件引用。不得修改用户主 agent/OpenAI OAuth；不打印实际 token。
- [ ] 正常停机停止接收请求，等待 30s 后取消在途、flush、关 DB/监听、释放锁。TUI q 不调用该停机逻辑。
- [ ] GREEN：命令矩阵、JSON stdout、无网络默认、无外部写入及终止行为；提交 `feat: add minimal CLI and non-destructive OpenCode setup`。

## P19. Task T16 — 故障矩阵、安全扫描与测试入口分层

**Files — Create**：`tests/integration/router_test.go`、`tests/integration/security_test.go`、`tests/integration/fault_test.go`、`scripts/verify/main.go`（快测入口）、`.github/workflows/verify.yml`。

**Consumes**：完整 M0–M4 实现与全部 fixtures。

**Produces**：fake-provider 端到端证据、快/全/race/fuzz/平台/live 分层入口、敏感标记报告。

- [ ] **RED：故障用例必须断言上游计数，不只断言客户端看到错误。** 测试 helper `runScenario` 在此 test 包中创建全隔离 Core、两个 fake upstream 和临时 DB；结果类型含 AttemptsGo、AttemptsOR、ClientStatus、Records。

```go
func TestNoFallbackOnGoRateLimit(t *testing.T) {
    result := runScenario(t, Scenario{
        Now: "2026-09-21T00:30:00Z", GoStatus: 429, ORStatus: 200,
    })
    if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
        t.Fatal("a failed Go request triggered hidden replay")
    }
    if result.ClientStatus != 429 { t.Fatal("rate limit was hidden") }
}
```

- [ ] 将 fake client 重试关闭；然后再单独测试“客户端主动重试是第二个入站请求”，不能混淆两个次数概念。
- [ ] 场景矩阵包含 401/403/429/5xx、redirect 到恶意 host、首字节前/后断开、SSE comment 已提交、慢客户端、缺 usage、C>P、队列满、磁盘满、header 冲突、两类 token 串用、Host/Origin 攻击与终端 escape。
- [ ] 扫描合成 sensitive sentinel 在 DB、WAL、stderr、snapshot 和 TUI 输出中的出现；fixture 内的测试标记允许，运行产物不允许。不要以简单“没有 sk-”当成完整敏感扫描。
- [ ] 建立下列执行入口，所有运行记录耗时和结果；不能让“fast”调用付费网络或全平台构建。

```text
Fast:       go test ./internal/... -count=1；TUI pure-state tests
Integration: go test ./tests/integration -count=1
Race:       支持 race toolchain 的原生平台，单独 job
Fuzz:       SSE/JSON/identity bounded corpus，夜间或手工
Platform:   locks/ACL/paths/native TUI bundle，矩阵 job
Live:       router doctor --live，仅用户显式授权，不进普通 CI
```

- [ ] GREEN：fault matrix 每条有 oracle 与计数；收集平台未测项，不能删除测试来清空红灯。提交 `test: verify safety and recovery across router failures`。

## P20. Task T17 — 跨平台产物和有限发布承诺

**Files — Create**：`scripts/build/main.go`、`scripts/build-tui.ts`、`scripts/package/main.go`、`tests/platform/package_test.go`、`docs/release-matrix.md`、`.github/workflows/release.yml`。

**Consumes**：T01 锁定版本、T16 测试通过的提交。

**Produces**：macOS arm64 主包；Linux amd64/Windows amd64 的已测预览包；checksums、依赖/native 资源清单、版本元数据和许可证。未测平台不产生成熟度误导。

- [ ] **RED：包 manifest 中缺 native 资源或两个二进制之一必须失败。** manifest 校验 helper 属于 scripts/test，不进入 Core。

```go
func TestPackageRequiresCoreAndTUI(t *testing.T) {
    files := []string{"router", "LICENSE"}
    if err := ValidatePackageFiles("darwin", files); err == nil {
        t.Fatal("incomplete package must not be published")
    }
}
```

- [ ] 先打包再在隔离 PATH 的新环境中 `router version`、启动 Core、启动/退出 TUI；不得只运行源码 `bun run` 并称分发成功。
- [ ] Windows 验证 .exe、ACL、文件锁、反斜线/空格/中文路径、现代 terminal 的输入/退出。Linux 验证 glibc/native 依赖；不宣称 musl 包可用。macOS 的最低目标版本必须实际测试。
- [ ] 对实际包生成文件哈希；清单包括 Go/Bun/OpenTUI 和 native 依赖版本。保留上游许可，不从其他项目复制未核查的 NOTICE。
- [ ] GREEN：release-matrix 每格填 PASS/FAIL/NOT_RUN 和证据链接。某预览平台失败时仅不发布该平台，不改口称“仍然正式支持”。提交 `build: package verified router targets without runtime tooling`。

## P21. Task T18 — 用户真实闭环、试用与最终范围审查

**Files — Create/Update**：`docs/evidence/live-smoke.md`、`docs/evidence/pilot.md`、`docs/release-notes.md`、README；必要时修订三个主文档的实现偏差记录。

**Consumes**：已校验发布包、用户显式授权的小额 live 调用、用户实际 OpenCode。

**Produces**：真实集成记录、最小使用指南、限制说明、最终分支审查与发布候选。不能用合成测试替代该阶段，也不能为了阶段完成偷偷运行付费测试。

- [ ] **先定义验收记录 schema**：每条必须有时间、精确版本、目标、session 是否存在、stream/tool/reasoning/cancel 结果、是否涉及计费、是否有未知 usage；禁止 prompt/key。以下为有限记录的校验 oracle，不预填真实结果：

```json
{
  "required_cases": [
    "go_new_session", "openrouter_new_session", "same_session_boundary",
    "tool_result_roundtrip", "client_cancel", "tui_restart_during_stream"
  ],
  "allowed_states": ["PASS", "FAIL", "NOT_RUN"],
  "requires_user_authorization_for_live": true,
  "forbidden_fields": ["api_key", "access_token", "refresh_token", "prompt", "completion"]
}
```

- [ ] 在已取得授权后，用独立测试会话和内置无敏感数据工具做上述检查。按时间等待或受控测试时钟验证路由边界，不能通过在生产配置秘密伪造计价时间来声称节省费用。
- [ ] 至少覆盖一个高峰、一个低峰和一个跨边界长会话的实际试用。记录人工切换次数、OR 新增支出、错误、缓存变化和代理额外耗时；费用不完整明确说明，不宣称精准 ROI。
- [ ] 按 AC01–AC30 核对 evidence，检查 Deferred 功能没有混进代码/依赖/表结构。全分支审查重点为一次派发、凭据隔离、TUI 旁路与 unsupported profile 的失败方式。
- [ ] 文档展示经过验证的安装步骤、两类费用含义、配置需重启、无自动 fallback、平台限制和如何恢复原 OpenCode 路线。没有系统服务/卸载器就不写不存在的命令。
- [ ] 用户验收后才能发布候选。提交 `docs: close MVP verification and record release limitations`；是否 squash/merge 依用户仓库工作流执行，不自动推送 main。

## P22. 需求—任务—验收追踪

| 需求 | 实施任务 | 验收条件 |
|---|---|---|
| R01 | T03、T06、T15、T17 | AC01、AC14、AC28 |
| R02 | T05、T06、T15 | AC02、AC12 |
| R03 | T01、T05、T09 | AC03、AC10 |
| R04 | T01、T02、T05 | AC02、AC03、AC13 |
| R05 | T02、T07 | AC04、AC25 |
| R06 | T08、T09、T11 | AC05、AC06、AC26 |
| R07 | T01、T05、T09 | AC07 |
| R08 | T04 | AC08、AC09 |
| R09 | T06、T09、T16 | AC10、AC11 |
| R10 | T06、T16 | AC12、AC21 |
| R11 | T01、T05、T06 | AC13 |
| R12 | T08、T11、T16 | AC17、AC18、AC26 |
| R13 | T10、T11、T14 | AC16、AC25 |
| R14 | T12、T13 | AC15、AC19 |
| R15 | T13、T14 | AC14、AC22 |
| R16 | T03、T15 | AC23 |
| R17 | T01、T03、T17 | AC27、AC28 |
| R18 | T03、T05、T12、T16 | AC19、AC20 |
| R19 | T02、T08、T11 | AC18、AC26 |
| R20 | T16、T17、T18 | AC27、AC28、AC29、AC30 |
| R21 | T05、T16、T18 | AC24 |
| R22 | T01、T10、T17、T18 | AC16、AC25、AC27、AC30 |

反向检查：AC01→T17；AC02→T05；AC03→T01/T05；AC04→T07；AC05→T09/T10；AC06→T08/T09；AC07→T01/T09；AC08→T04；AC09→T04；AC10→T09/T16；AC11→T06/T16；AC12→T06；AC13→T01/T05/T18；AC14→T14/T18；AC15→T12/T14；AC16→T10/T14；AC17→T16；AC18→T08/T11；AC19→T12/T16；AC20→T05/T16；AC21→T06/T16；AC22→T14；AC23→T15；AC24→T05/T18；AC25→T01/T10；AC26→T08/T11；AC27→T01/T17；AC28→T17；AC29→T16；AC30→T18。

## P23. 每阶段的提交、证据和审查规则

每次任务完成报告包含：变更文件、实现的 R/AC、实际执行命令、结果/耗时、未执行项、兼容性影响、commit SHA。没有实际运行则写 NOT_RUN。不要写“所有测试通过”来代表只跑一个包。

每个示例 test 的 imports、test-only helper 与本任务新增文件必须在执行时一起补齐；示例是局部测试契约，不是已经编译通过的完整源文件。只有测试实际执行成功才勾选实现任务。自审记录属于文档/代码质量证据，不能替代上游 live/平台矩阵。平台缩减必须修改 release matrix；功能扩大必须修改 Scope，再经用户批准。

如果采用子代理，每个代理只接一项任务、相关规格和前置接口；审查者重点检查与已冻结契约的符合程度，不允许为“重构优雅”引入 Deferred 功能。若环境没有独立审查 agent，明确标注同一执行者自审，不伪造第三方 review。

## P24. 交接与当前完成状态

本文件的 T01–T18 均为未执行。当前完成的是三份规划文档及其自审和静态检查，不存在已完成的 Router、可用 TUI、有效 provider key 或真实支付/请求记录。

建议实施启动门槛：用户批准本范围与架构 → 明确实际仓库位置 → 用户确认按顺序执行本计划 → 从 T01 开始。这样既不把第一版做大，也不把最危险的协议和平台假设留到发布前。
