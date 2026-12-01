# 提供商限额（路由策略第二期）实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 每个提供商和单个模型都能设并发数和 RPS/RPM/TPS/TPM 速率上限。满了就跳过或排队，并按缓存把名额留给原来的会话。

**Architecture:**
- 新的纯逻辑包 `internal/capacity`：范围、占用、强弱保留、滑动窗口速率、等待和唤醒。一个 Core 一个引擎，所有路由和配置档共用。
- `credentials` 读写第 5 版的 `limits` 字段，`configured` 把它带进 `ProviderSpec` 和 `ModelSpec`。`session.Runtime` 持有引擎，每次发布视图时更新限额。
- `session` 负责会话相关的部分：算热提供商并在冻结候选时把它挪到第二位，估算 token，给出保留的强弱和到期时间。
- `app` 的派发循环在健康检查之后、写跳过记录之前占名额。满额时跳过，或者在热提供商上等、全部满额时等。
- 控制接口仍是 v3，capabilities 升到 4。GUI 等第一期 GUI 完成后再做。

**Tech Stack:**
- Go 1.25 标准库（`sync`、`time`、`context`）。
- Vue 3.5 / TypeScript / Vitest，Tauri 2 / Rust。
- 不新增依赖。

**Spec:** `docs/superpowers/specs/2026-11-08-provider-limits-design.md`。用户 2026-11-08 确认了 §0.3 的六条；§11 的 11 条是规格自定的细节，还在等用户审。实施者先读规格，再读本计划。本计划里的“§n”都指这份规格的章节，“第一期计划”指 `docs/superpowers/plans/2026-11-05-routing-policy-redesign.md`。文中的行号以 `feat/routing-policy` 的 e2db0bd 为准，变基后以函数名为准。

## Global Constraints

- **工作位置：** 工作树 `model-router-provider-limits`，分支 `feat/provider-limits`。开工前按下面“开工前”一节，把分支移到第一期 Task 11 验收后的提交上。第一期压缩合并进 main 以后，用 `git rebase --onto origin/main <第一期最后的提交>` 移到 main。
- **前置条件：**
  - L2（Task 6–9）开工前，基线必须已经包含全局排队修复（`fix/global-concurrency-queue`：全局上限 32，满了最多排队 60 秒）。
  - 没有的话，做完 Task 5 就停下汇报。
- **提交与发布：**
  - 每个任务结束时在本分支提交一次，提交信息不写署名行。
  - 整个第二期最后提一个 PR，压缩合并（squash）。
  - 没有用户的明确同意，不推送、不合并、不安装、不发布。
- **数值（逐字来自规格）：**
  - `concurrency` 取 1–1024；`rates` 0–4 条。
  - `unit` 是 `requests` 或 `tokens`；`per` 是 `second` 或 `minute`。
  - `limit`：按请求数 1–1,000,000，按 token 1–1,000,000,000。同一范围里 `unit` 和 `per` 相同的规则只能有一条。
  - 强保留 min(60 秒, 缓存有效期)，之后转弱保留，到缓存过期为止。缓存有效期为 0 时不保留。
  - 每个请求最多等 60 秒，在热提供商上等和全部满额时等共用。
  - token 估算默认比例 1/4（4 字节约等于 1 个 token）。
  - 全部满额时返回 429 `provider_capacity_full`。Retry-After 钳在 1–300 秒；只有并发满额时取 5 秒。
  - 每个请求最多 16 条跳过记录，`cooling_skip` 和 `capacity_skip` 合计。
  - capabilities 为 `version: 4`，另加 `limits: {"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128}`。
  - 全局并发上限（规格 §3.5）：router.json 顶层 `max_concurrent_requests`，1–128，不写时 32。排队数量 32 和最长等待 60 秒仍是常量。
  - 快照里的保留最多列 256 条。
- **版本号：** router.json 仍是第 5 版，不升第 6 版。控制接口 v3，数据库不迁移。冻结的 TUI v2 和 `control.v2.openapi.yaml` 不动。
- **锁顺序：**
  - 引擎锁是最内层：`MutationMu → DecisionRW → 会话 state.mu → 引擎锁`。
  - 持有引擎锁时不调用 session 或 store，也不做阻塞的发送（给等待者的 channel 带 1 格缓冲）。
- **安全：**
  - 测试只用离线夹具和合成凭据，不把任何密钥读进输出。
  - 不改用户真实的 router.json、数据库、OpenCode 配置，也不动正在运行的 Core。
  - OpenCode 测试只用 `OPENCODE_CONFIG` 指向 `router-lab/opencode-config/` 下的文件，不改任何 `opencode.json`。
  - 要用 commandcode 时，到时候先问用户。
- **本计划自己定的（规格没写到这么细）：**
  1. **速率按时间分段计数**：每个范围对四种组合（请求数/token × 每秒/每分钟）都记账，规则只决定检查哪几种。
     - 每种组合 100 段：每秒的 10 毫秒一段，每分钟的 600 毫秒一段。
     - 一笔用量从它所在分段的结束时刻起，再算一个窗口长度。所以只会多算、不会少算，最多多算一段（窗口的 1%）。这就是规格 §4.6 允许的“按时间分段”。
     - **预占**（规格 §4.1）：`TryAcquire` 成功时，用量先记进每种组合的“预占”计数，不进分段，也不过期。检查时，已用量 = 窗口内分段之和 + 预占 + 未过期的超大记录。
       - `Dispatched()` 在锁内把预占移进发出时刻所在的分段；超大的预占在这时才定下到期时刻。
       - 没发出就 `Finish`，从预占里整笔扣回。
       - 算 `RetryAt` 时，把预占当作此刻发出。
  2. **等待用“直接交给等待者”实现**：名额空出时，引擎在同一把锁里先交给热等待者，再按开始等待的先后交给其他等待者。新来的请求因此拿不到有人在等的名额。“到达顺序”就是开始等待的先后。
  3. **配置发布时**：先按新限额给等待者发名额，剩下的等待者一律收到 `capacity.ErrRepublished`。派发方重新走一遍候选，冻结授权在那时重查；60 秒预算不重置。
  4. **估算用的字节数**取冻结时的原始请求体（`failoverRequest.original.Body`），比例也按它算，两边口径一致。
  5. **关闭信号**：复用全局排队修复放在 `dataHandler` 上、在 `beginDrain` 里关闭的 channel，传给 Dispatcher 的新字段 `drainWake`。
     - 所有关闭路径最后都会调用 `handler.beginDrain()`（serve.go 约 617 行），手动关闭和自动空闲停止都一样。
     - 修复里没有这个 channel 的话，就在 `dataHandler.beginDrain` 里新建一个并只关闭一次。
  6. **隐私日志的错误码允许列表**目前没有 `failover_all_cooling`。本计划只加 `provider_capacity_full`，不顺手补别的。
- **测试红灯的范围：**
  - 每个任务结束时，`go build ./...`、`go vet ./...` 和本任务涉及的包的测试必须通过。
  - 全量检查只在切片末尾要求全绿：
    - Task 5 末（L1）：`go run ./scripts/verify fast`。
    - Task 9 末（L2）：`fast`、`integration`、`race`，再加 `apps/gui` 的 `bun run check`。
  - 已知的基线失败（`supervisor`、`lifecycle_probe`）单独列出，不能算作本次改动引入的问题。

## Review Focus

1. **同一会话同时有两个请求**（例如 OpenCode 主会话同时发标题生成）：两个都结束时只留一个保留。后结束的替换先结束的，被替换的名额立刻释放，占用从不超过上限。测试归 Task 3（`TestOneHoldPerHolder`）和 Task 5（`TestSameHolderWaiterUsesOwnHold`）。
2. **限额改小到低于当前占用**：在跑的请求不中断；释放后不再设保留，直到占用回到新上限以下；等待者在占用降下来以后才拿到名额。测试归 Task 3（`TestNoHoldWhenScopeOverLimit`）和 Task 5（`TestPublishShrinkKeepsInflight`）。
3. **等待中的客户端断开，而名额恰好同时交给了它**：交给它的名额要退回、再转给下一个等待者，不泄漏。测试归 Task 5（`TestWaitCancelRacingGrant`）和 Task 8（`TestCapacityWaitCancelNoSend`）。
4. **等待期间提供商被删除，或路由被删除**：等待者被唤醒，按冻结授权重查，返回 `config_changed`（或换到下一个候选）。被删范围的保留全部取消。测试归 Task 5（`TestPublishRepublishesRemainingWaiters`）和 Task 8（`TestCapacityWaitConfigChange`）。
5. **在 GUI 里改了提供商名称**：手写在 router.json 里的 `limits` 不能因此被清掉。测试归 Task 11（控制接口往返）。

---

## 开工前

- [ ] 等第一期 Task 11 验收，记下验收后的提交 `<T11>`。
- [ ] 在 `model-router-provider-limits` 里运行 `git status --short --branch`。期望只有规格和本计划两个未跟踪文件，分支没有自己的提交。
- [ ] 运行 `git reset --keep <T11>`。分支没有自己的提交，未跟踪文件会保留。
- [ ] 提交规格和计划：

```bash
git add docs/superpowers/specs/2026-11-08-provider-limits-design.md docs/superpowers/plans/2026-11-08-provider-limits.md
git commit -m "docs(limits): add provider limits spec and plan"
```

- [ ] 确认基线里已有全局排队：`gateway.MaxConcurrentRequests` 为 32，并且满了排队。没有就只做 L1。

## 文件边界与执行顺序

| 任务 | 切片 | 创建 | 主要修改 | 依赖 |
|---|---|---|---|---|
| 1 | L1 | `internal/capacity/types.go`、`internal/credentials/router_limits.go` | `internal/credentials/router.go` | — |
| 2 | L1 | `internal/configured/capacity.go` | `configured/routing_graph.go`、`app/router_view.go` | 1 |
| 3 | L1 | `internal/capacity/engine.go` | — | 1 |
| 4 | L1 | `internal/capacity/rate.go` | `capacity/engine.go` | 3 |
| 5 | L1 | `internal/capacity/wait.go` | `capacity/engine.go` | 4 |
| 6 | L2 | `internal/session/capacity.go` | `session/{runtime,router,failover}.go` | 2、5 |
| 7 | L2 | — | `store/attempts.go`、`session/failover.go`、`app/dispatch.go`、`privacy/journal/types.go`、`api/control.openapi.yaml`、GUI `history-client.ts`、`display.ts`、`RequestDecision.vue` | — |
| 8 | L2 | `internal/app/capacity_dispatch.go` | `app/{failover_dispatch,health_observation,dispatch,serve,log}.go`、`AGENTS.md` | 6、7 |
| 9 | L2 | `tests/integration/provider_limits_test.go` | — | 8 |
| 10–11 | L3 | 见提纲 | 控制接口、Rust、GUI 解码 | 9，第一期 Task 10/11 |
| 12–14 | L4 | 见提纲 | GUI | 11，第一期 GUI（Task 13–17） |

Task 3–5 测试里用的假时钟：`Now` 返回可调的时间；`AfterFunc` 记下回调；测试调用 `Advance(d)` 时按到期顺序执行回调。假时钟写在 `internal/capacity/clock_test.go`，三个任务共用。

---

## L1 配置与引擎

### Task 1: `limits` 字段的读取与校验

**Files:**
- Create: `internal/capacity/types.go`、`internal/credentials/router_limits.go`、`internal/credentials/router_limits_test.go`
- Modify: `internal/credentials/router.go`（`RouterProvider`、`RouterProviderModel`，以及 `parseRouter` 里的提供商循环，约 290–326 行）

**Interfaces:**
- Produces（`capacity/types.go`，只放词汇和常量，没有逻辑）：
  - `type Unit string`：`UnitRequests = "requests"`、`UnitTokens = "tokens"`。
  - `type Window string`：`PerSecond = "second"`、`PerMinute = "minute"`；`func (w Window) Duration() time.Duration` 分别返回 1 秒和 60 秒。
  - `type Rate struct { Unit Unit; Per Window; Limit int64 }`
  - `type Limits struct { Concurrency int; Rates []Rate }`，`Concurrency` 为 0 表示不限；`func (l Limits) IsZero() bool`。
  - `type ScopeKey struct { Provider, Model string }`，`Model` 为空表示提供商范围，否则是公共模型 ID。
  - `type Config map[ScopeKey]Limits`，只含有限额的范围。
  - 常量：`MaxConcurrency = 1024`、`MaxRates = 4`、`MaxRequestRate = 1_000_000`、`MaxTokenRate = 1_000_000_000`、`StrongHoldMax = 60 * time.Second`、`BucketsPerWindow = 100`。
- Produces（`credentials`）：
  - `type RouterLimits struct { Concurrency *int \`json:"concurrency,omitempty"\`; Rates []RouterRate \`json:"rates,omitempty"\` }`
  - `type RouterRate struct { Unit string \`json:"unit"\`; Per string \`json:"per"\`; Limit int64 \`json:"limit"\` }`
  - `RouterProvider` 和 `RouterProviderModel` 各加 `Limits *RouterLimits \`json:"limits,omitempty"\``。
  - `func validateRouterLimits(path string, l *RouterLimits) error`：报错路径照现有写法，例如 `providers[2].models[0].limits.rates[1].per`。
  - `func normalizeRouterLimits(l *RouterLimits) *RouterLimits`：没有任何限额时返回 nil，`Rates` 为空时置 nil。

**说明：**
- 未知字段、缺字段、null、非整数由现有的 `routerShape` 反射检查挡住，不重复写。`RouterRate` 的三个字段都不带 omitempty，所以每条恰好三个字段。
- 第 1–4 版：只要提供商或任何模型带 `limits`，就报 `<path>.limits`，原因写 `requires router version 5`。
- 校验通过后，在循环里把规范化结果写回 `doc.Providers[i]`（注意 range 变量是副本）。这样内存里的文档不含空对象，保存时自然不写。

- [ ] **Step 1: 写失败测试**（`router_limits_test.go`）：
  - `TestRouterLimitsAcceptedAndRoundTrip`：
    - 提供商 `concurrency` 取 1 和 1024。
    - 规则：`requests/minute 60`、`tokens/minute 4000000`、`requests/second 1`、`tokens/second 1000000000`。
    - 模型上单独设 `concurrency 8`。
    - `ParseRouter` → `WriteRouter` → `ParseRouter` 结果相等。
  - `TestRouterLimitsRejected`：表格测试，断言错误路径和原因：
    - `concurrency` 为 0、1025、-1、1.5、`"1"`、null。
    - 5 条规则。
    - `unit` 为 `"request"`；`per` 为 `"hour"`；`limit` 为 0。
    - 按请求数 1000001；按 token 1000000001。
    - 规则多出字段 `"window"`；规则缺 `per`。
    - 同一范围里 `requests/minute` 出现两次。
  - `TestRouterLimitsSameUnitDifferentWindowAllowed`：`tokens/second` 和 `tokens/minute` 可以并存；`requests/minute` 和 `tokens/minute` 也可以。
  - `TestRouterLimitsRejectedBeforeVersion5`：第 4 版文档的提供商带 `limits` 时，报 `providers[0].limits`；模型带时，报 `providers[0].models[0].limits`。
  - `TestRouterLimitsEmptyDropped`：`"limits":{}` 和 `"limits":{"rates":[]}` 能读入；读入后 `Limits == nil`；`WriteRouter` 写出的文件里没有 `"limits"`。
- [ ] **Step 2:** 运行 `go test ./internal/credentials -run 'TestRouterLimits' -count=1`，期望 FAIL（类型和字段不存在）。
- [ ] **Step 3:** 实现上面的类型和函数，并在 `parseRouter` 的提供商循环里调用。
- [ ] **Step 4:** 运行 `go test ./internal/credentials -count=1`，期望 PASS，第一期已有的测试也要通过。
- [ ] **Step 5:** 提交：`git commit -m "feat(limits): parse provider and model limits in router v5"`。

### Task 2: 限额进入编译后的图

**Files:**
- Create: `internal/configured/capacity.go`、`internal/configured/capacity_test.go`
- Modify:
  - `internal/configured/routing_graph.go`：`ProviderSpec` 和 `ModelSpec` 各加 `Capacity capacity.Limits`。
  - `internal/app/router_view.go`：提供商约 57–90 行，模型约 101 行。
  - `internal/app/router_view_test.go`：没有就新建。

**Interfaces:**
- Consumes：Task 1 的 `credentials.RouterLimits` 和 `capacity` 类型。
- Produces：
  - `func capacityLimits(l *credentials.RouterLimits) capacity.Limits`（`app/router_view.go`）：nil 返回零值。
  - `func (g *Graph) CapacityConfig() capacity.Config`（`configured/capacity.go`）：
    - 提供商有限额时，键为 `{p.ID, ""}`。
    - 模型有限额时，键为 `{p.ID, 公共模型 ID}`。用公共模型 ID，不用上游 wire 名。
- `Route` 不加限额字段，`SameTarget` 不变。所以改限额不会让已准入的请求变成 `config_changed`。

- [ ] **Step 1: 写失败测试**：
  - `TestRouterViewCarriesLimits`（app）：编译后提供商的 `Capacity` 和模型的 `Capacity` 与文档一致；没设限额时为零值。
  - `TestGraphCapacityConfig`（configured）：
    - 只有设了限额的范围才有键。
    - 模型键用公共模型 ID：模型 `glm-5-3-flash-0d8724178b`、上游 `GLM-5.3-Flash`，键里是前者。
  - `TestLimitsChangeKeepsSameTarget`（configured）：只改限额的两个视图，同一路由的 `SameTarget` 为真。
- [ ] **Step 2:** 运行 `go test ./internal/configured ./internal/app -run 'Capacity|CarriesLimits|SameTarget' -count=1`，期望 FAIL。
- [ ] **Step 3:** 实现。
- [ ] **Step 4:** 运行 `go test ./internal/configured ./internal/app -count=1`，期望 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(limits): carry limits into the routing graph"`。

### Task 3: 引擎：并发与保留

**Files:**
- Create: `internal/capacity/engine.go`、`internal/capacity/engine_test.go`、`internal/capacity/clock_test.go`

**Interfaces:**
- Produces：
  - `type Clock struct { Now func() time.Time; AfterFunc func(time.Duration, func()) func() }`：签名和 `session.RouterDeps.AfterFunc` 相同；字段为 nil 时用 `time.Now` 和 `time.AfterFunc`。
  - `func New(clock Clock) *Engine`；`func (e *Engine) Publish(cfg Config)`（本任务只处理并发部分）。
  - `type Holder struct { Session, Route string }`：会话 HMAC 加路由 ID。
  - `type Want struct { Provider, Model string; Tokens int64 }`：`Model` 是公共模型 ID，`Tokens` 是估算值（Task 4 起使用）。
  - `type Full struct { RetryAt *time.Time }`：实现 `error`，`Error()` 返回 `"provider_capacity_full"`。并发满额时 `RetryAt` 为 nil。
  - `func (e *Engine) TryAcquire(h Holder, w Want) (*Ticket, error)`：
    - 不阻塞；返回的错误只可能是 `*Full`。
    - 目标没有任何有限额的范围时，返回 nil 票据和 nil 错误，但仍取消这个会话在别处的保留。
  - `func (t *Ticket) Dispatched()`：标记真正发往上游。Task 4 起，速率的预占在这一刻定下时间点（“本计划自己定的”第 1 条）。派发方要在 `RoundTrip` 前一刻调用，不能提前。
  - `func (t *Ticket) Finish(f Finish)`：只有第一次调用生效。
  - `type Finish struct { Tokens *int64; Hold *Hold }`
  - `type Hold struct { StrongUntil, ExpiresAt time.Time }`：`StrongUntil` 为零值表示一开始就是弱保留。
  - `func (e *Engine) DropHold(h Holder)`
  - `Ticket` 的方法对 nil 是空操作。
- **准入规则**（§4.2）：
  - 目标范围 = 提供商范围和模型范围中有配置的那几个。
  - 对每个有并发上限 L 的目标范围，要求：占用 − 本会话在这个范围里的保留 + 1 ≤ L。
  - 不满足时先试算：按空闲最久的先收的顺序，收回别的会话的弱保留，能否让所有范围都满足（Task 4 起还要满足所有速率规则）。能满足才真正收回；不能就一个都不收，返回 `Full`。
  - 准入成功时，会话自己的保留整个删掉。共用的范围里，名额转成在跑。
- **保留规则：**
  - `Finish` 时满足以下全部条件才设保留：票据已 `Dispatched`、`Hold` 不为 nil、`ExpiresAt` 晚于现在、至少一个目标范围有并发上限、释放后每个有上限的目标范围仍有空位。
  - 新保留替换这个会话原有的保留；在每个有并发上限的目标范围各占一个名额；空闲起点记为现在。
  - 过期的保留在每次访问时按当前时间清理，强弱也按当前时间判断。没有专门的定时器。
- **未发出的票据**：`Finish` 时退回占用（Task 4 起也退回用量），忽略 `Hold`。

- [ ] **Step 1: 写失败测试**（假时钟，t0 对齐到整秒）：
  - `TestConcurrencyBothScopes`：提供商上限 2、模型 m1 上限 1。同一会话外的两个 m1 请求，第二个返回 `Full` 且 `RetryAt == nil`；另一个模型 m2 能占到；第三个请求在提供商范围满额。
  - `TestStrongHoldBlocksOthers`：持有者在 t0 结束，`Hold{StrongUntil: t0+60s, ExpiresAt: t0+300s}`，上限 1。别的会话在 t0+59s 满额；在 t0+60s 能占到，持有者的保留被收回。
  - `TestOwnHoldReused`：同一持有者在 t0+10s 用自己的强保留占到名额，占用仍为 1。
  - `TestWeakHoldReclaimedOldestIdleFirst`：上限 2，H1 在 t0 空闲、H2 在 t0+5s 空闲。H3 在 t0+10s 占名额时收回 H1 的保留，H2 的还在。
  - `TestNoReclaimWhenStillFull`：提供商范围有一个弱保留可收；模型范围被强保留占满。返回 `Full`，弱保留没被收。
  - `TestHoldExpires`：`ExpiresAt` 一过，名额就空出来。
  - `TestDispatchElsewhereDropsHold`：持有者在 U 上有保留，又去 P 上占名额，U 的占用归 0。
  - `TestOneHoldPerHolder`：上限 2，同一持有者两个在跑的请求先后带 `Hold` 结束，最后占用是 1。
  - `TestNoHoldWhenScopeOverLimit`：上限从 3 改成 1 时有 3 个在跑。第一个带 `Hold` 结束时不设保留，占用变成 2。
  - `TestUndispatchedTicketRefunds`：没调 `Dispatched` 就 `Finish{Hold: ...}`，占用归 0，没有保留。
  - `TestNoHoldWithoutConcurrencyScope`：只有速率规则的范围，`Finish` 带 `Hold` 也不设保留。
  - `TestDropHold`，以及 `TestNilTicketNoop`。
  - `TestConcurrentAcquireFinishNoLeak`：50 个 goroutine 各跑 200 轮，随机做占用、`Dispatched`、带或不带 `Hold` 的结束。最后把时钟拨过所有 `ExpiresAt`，所有范围占用为 0。用 `-race` 跑。
- [ ] **Step 2:** 运行 `go test ./internal/capacity -count=1`，期望 FAIL。
- [ ] **Step 3:** 实现 `engine.go`。所有状态用一把互斥锁保护。票据记下它占了哪些范围，以及所在范围状态的指针，这样范围被发布删掉以后，票据仍能正确释放。
- [ ] **Step 4:** 运行 `go test ./internal/capacity -race -count=3`，期望 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(capacity): add concurrency engine with cache holds"`。

### Task 4: 引擎：速率与 token

**Files:**
- Create: `internal/capacity/rate.go`、`internal/capacity/rate_test.go`
- Modify: `internal/capacity/engine.go`：准入时同时检查速率；`Finish` 时结算或退回用量。

**Interfaces:**
- Consumes：Task 3 的 `TryAcquire`、`Finish`。
- 行为：
  - **记账**：每个有配置的范围，对四种组合都按“本计划自己定的”第 1 条记账。按请求数每次计 1，按 token 计 `Want.Tokens`。
    - `TryAcquire` 成功时先记成预占；`Dispatched()` 时才移进发出时刻的分段。
    - 预占不过期。这是为了从占住到发出之间隔了一个窗口以上时，仍然不会超出上限（规格 §4.1）。
  - **检查**：只检查配置了规则的组合，要求“已用量 + 本次用量 ≤ 上限”。
  - **超大请求**（§4.4）：本次用量 > 上限时，只在这个组合的已用量为 0 时放行。放行后它单独成一条记录，到 `发出时刻 + 窗口 × 用量 ÷ 上限` 为止（毫秒向上取整），不进分段。
  - **RetryAt**：
    - 每条不满足的规则，算出假设不再有新用量时最早满足的时刻。
    - 取所有不满足的规则里最晚的那个时刻。
    - 只要有并发满额，`RetryAt` 就是 nil。
  - **结算**：
    - 已发出、并且 `Finish.Tokens` 不为 nil 时，对每种 token 组合分别处理，时间点都是发出时刻 td：
      1. 先去掉原来那笔估算。在分段里的，分段还没滑出窗口就扣掉；原来是超大记录的，删掉那条记录。
      2. 再按实际值判断。这个组合配了规则、并且实际值超过上限时，新建超大记录，到 `td + 窗口 × 实际值 ÷ 上限` 为止；这个时刻已经过去就不建。
      3. 没超过上限时，td 所在分段还在窗口里就把实际值加回去，否则什么都不做。
    - 先看要不要生成超大记录，再决定能不能忽略已过期的分段（规格 §4.5）。
  - **`Tokens` 为 nil**：已发出的保留估算值。没发出的，请求数和 token 全部退回。
  - **内存**：每种组合的分段数固定。超大记录的条数不超过在跑请求数加 1，过期就清理。

- [ ] **Step 1: 写失败测试**（t0 对齐到 600 毫秒的整数倍）：
  - `TestRequestsPerMinute`：RPM 60。t0 连续 60 次成功；第 61 次 `Full.RetryAt == t0+60.6s`。t0+60.599s 仍满额，t0+60.6s 成功。
  - `TestRequestsPerSecond`：RPS 2。第 3 次的 `RetryAt == t0+1.01s`。
  - `TestTokensSettleToActual`：TPM 10000。6000 已发出，结算成 3000 后，再来 7000 能成功、再来 1 满额。结算成 9000 后，2000 满额。
  - `TestOversizeOnlyWhenEmpty`：TPS 10000，窗口为空时 230000 放行。t0+22.999s 来 1 token 满额，`RetryAt == t0+23s`；t0+23s 成功。
  - `TestOversizeWaitsForEmptyWindow`：t0 先有 1 token；t0+0.5s 来 230000，满额，`RetryAt == t0+1.01s`。
  - `TestSettleBeyondLimitExtends`：TPS 10000，估算 8000，实际 23000，结算后到 t0+2.3s 为止。
  - `TestSettleAfterWindowStillExtends`：TPS 10000，t0 发出、估算 8000，t0+2s 结算出 230000。t0+22.999s 来 1 token 满额，`RetryAt == t0+23s`；t0+23s 成功。
  - `TestSettleAfterWindowWithinLimitIgnored`：同上，但 t0+2s 结算出 9000，之后的请求不受影响，也没有新增记录。
  - `TestPendingReservationDoesNotExpire`：RPS 1。t0 占住但不调用 `Dispatched`。t0+1.5s 再来一个，满额。t0+1.5s 对第一个调用 `Dispatched`，t0+2.0s 仍满额，t0+2.51s 成功。
  - `TestPendingReservationRefund`：TPM 10000。占住 6000 没发出就 `Finish`，之后 10000 能成功。
  - `TestFailedKeepsEstimate`、`TestUndispatchedRefundsUsage`。
  - `TestRetryAtIsLatestFailingRule`：同时满额时，RPM 在 t0+60.6s 才放开，TPM 在 t0+30.6s 放开，`RetryAt == t0+60.6s`。
  - `TestConcurrencyAndRateFullHasNilRetryAt`。
  - `TestClockJumpExpiresUsageAndHolds`：时钟一次拨快 10 分钟，不触发任何定时器。下一次 `TryAcquire` 时，之前的用量和保留都不再算。
  - `TestRateMemoryBounded`：60 秒内 100000 次占用和结束，用测试辅助函数 `usageEntriesForTest` 检查记录条数，始终不超过固定上限。
- [ ] **Step 2:** 运行 `go test ./internal/capacity -run 'Rate|Requests|Tokens|Oversize|Settle|Pending|Retry|Clock' -count=1`，期望 FAIL。
- [ ] **Step 3:** 实现 `rate.go`。准入时先试算速率，速率不过就不收回任何弱保留（Task 3 的试算）。
- [ ] **Step 4:** 运行 `go test ./internal/capacity -race -count=3`，期望 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(capacity): add sliding rate windows and token settlement"`。

### Task 5: 引擎：等待、唤醒与发布

**Files:**
- Create: `internal/capacity/wait.go`、`internal/capacity/wait_test.go`
- Modify: `internal/capacity/engine.go`：`Publish` 的完整语义；状态变化后发名额。

**Interfaces:**
- Consumes：Task 3、Task 4。
- Produces：
  - `type WaitSpec struct { Holder Holder; Wants []Want; Hot int }`：`Wants` 按候选顺序排；`Hot` 是热提供商在 `Wants` 里的下标，没有时为 -1。
  - `func (e *Engine) Wait(ctx context.Context, spec WaitSpec, deadline time.Time) (int, *Ticket, error)`：
    - 拿到名额时，返回下标和票据；目标没有限额时票据是 nil。
    - 到截止时间，返回 `ErrWaitExpired`。
    - 配置发布后仍没拿到名额，返回 `ErrRepublished`。
    - `ctx` 结束，返回 `ctx.Err()`。
    - `Wants` 为空或截止时间已过，立刻返回 `ErrWaitExpired`。
  - `var ErrWaitExpired`、`var ErrRepublished`
- **发名额**：在每次可能空出名额后执行，都在引擎锁内：
  - 时机：`Finish`、`DropHold`、`Publish`、新等待者登记、定时器触发、等待者撤销后退回名额。
  - 先清理过期状态。
  - 第一遍：按开始等待的先后，给 `Hot` 那一项能准入的等待者发名额。
  - 第二遍：按先后，给每个等待者发它 `Wants` 里第一个能准入的。
  - 发名额就是在锁内完成一次准入（包括收回弱保留），结果写进等待者带 1 格缓冲的 channel，并把它移出队列。
- **定时器**：
  - 只有有等待者时才设，全局只有一个。
  - 时刻取等待者想要的范围里最早的那个：强保留转弱、保留到期、速率记录滑出窗口。
  - 触发时执行发名额，再重新设定。
- **撤销**：`ctx` 结束或到截止时间时，在锁内检查等待者是否还在队列里。
  - 在：移出，返回错误。
  - 已经被发了名额：取出票据，按未发出退回（这会再触发一次发名额），然后返回错误。
- **`Publish`**：
  - 按键更新限额；在跑数、保留和用量都保留。
  - 去掉的范围：保留取消。票据仍持有旧范围状态的指针，可以释放。
  - 某个保留覆盖的范围都没有并发上限了，就取消它。
  - 先发名额，剩下的等待者一律收到 `ErrRepublished`。

- [ ] **Step 1: 写失败测试**：
  - `TestWaitGrantedOnRelease`：上限 1 被占着，等待者在占用者 `Finish` 后拿到名额，占用仍是 1。
  - `TestWaitHotFirstThenArrival`：W1（不热，最先开始等）、W2（U 是它的热提供商）、W3（不热）都在等 U。依次释放三次，拿到的顺序是 W2、W1、W3。
  - `TestNewcomerCannotStealFromWaiter`：释放后、等待者的 goroutine 还没运行时，新来的 `TryAcquire(U)` 返回 `Full`。
  - `TestWaitDeadline`：假时钟拨到截止时间，返回 `ErrWaitExpired`，不占任何名额。
  - `TestWaitCancelRacingGrant`：用测试钩子在名额已写进 channel 之后取消 `ctx`。`Wait` 返回 `context.Canceled`；名额转给下一个等待者；最后占用正确。
  - `TestWaitWakesOnStrongToWeak`：强保留到 t0+60s 转弱；等待者在 t0+60s 由定时器唤醒并拿到名额，持有者的保留被收回。
  - `TestWaitWakesOnRateRefill`：RPM 满额，等待者在 `RetryAt` 由定时器唤醒并拿到名额。
  - `TestWaitWakesOnRaisedLimit`：上限从 1 改成 2，等待者在 `Publish` 时拿到名额。
  - `TestPublishRepublishesRemainingWaiters`：范围被删除时，等待者拿到 nil 票据；另一个范围仍满额，它的等待者收到 `ErrRepublished`；被删范围的保留已取消。
  - `TestPublishShrinkKeepsInflight`：上限从 3 改成 1，3 个在跑不受影响。新的 `TryAcquire` 满额，直到在跑数降到 0；强保留留到 `StrongUntil`。
  - `TestWaitFirstAdmissibleInOrder`：等待 `[A, B]`，B 先空出，返回下标 1。
  - `TestSameHolderWaiterUsesOwnHold`：同一会话的 R1 在 U 上跑，R2 在等 U。R1 以 `tool_calls` 结束、设了强保留，R2 立刻拿到名额。
  - `TestNoTimerWithoutWaiters`：没有等待者时不调用 `AfterFunc`。
  - `TestWaitStressNoLeak`：32 个等待者，随机取消、超时、释放，用 `-race` 跑。最后队列为空、占用为 0。
- [ ] **Step 2:** 运行 `go test ./internal/capacity -run 'Wait|Publish|Newcomer|Timer' -count=1`，期望 FAIL。
- [ ] **Step 3:** 实现 `wait.go` 和 `Publish`。
- [ ] **Step 4:** 运行 `go test ./internal/capacity -race -count=5`，期望 PASS。
- [ ] **Step 5: L1 关口。** 运行 `go run ./scripts/verify fast`，期望全绿，基线失败除外。
- [ ] **Step 6:** 提交：`git commit -m "feat(capacity): wait for capacity with hot-session priority"`。前置条件不满足时到此停下汇报。

---

## L2 派发接入

### Task 6: 会话接入：引擎、热提供商、token 比例、保留

**Files:**
- Create: `internal/session/capacity.go`、`internal/session/capacity_test.go`
- Modify:
  - `internal/session/runtime.go`：引擎字段和发布。
  - `internal/session/router.go`：`NewRouter` 装引擎、`beginLocked` 算热提供商、`turnState` 加比例和最后成功回答。
  - `internal/session/failover.go`：`freezeAttempts`、`failoverRequest.hot`。
  - `internal/session/failover_test.go`：调用 `freezeAttempts` 的地方补参数。

**Interfaces:**
- Consumes：Task 2 的 `Graph.CapacityConfig()`；Task 3–5 的引擎。
- Produces：
  - `func (r *Runtime) Capacity() *capacity.Engine`
  - `func (r *Runtime) installCapacity(e *capacity.Engine)`：
    - 由 `NewRouter` 调用，持 `DecisionRW` 写锁安装，并立刻 `Publish(view.Graph().CapacityConfig())`。
    - 引擎的时钟用 Router 的 `now` 和 `afterFunc`，测试注入的假时钟因此也作用于引擎。
    - 已经装过就保留原来的，不替换。
  - `publishCandidateLocked` 在换视图后调用 `r.capacity.Publish(view.Graph().CapacityConfig())`（已安装时）。
  - `freezeAttempts(..., graph *configured.Graph, hot string)`：去重和过滤之后：
    - 记热标记和调整顺序是两件事，分开处理。
    - `hot` 在候选里（包括它就是起点）时，记进 `failoverRequest.hot`；不在候选里或为空时，`failoverRequest.hot` 为空。
    - 只有它在候选里、又不是起点时，才挪到第二位，其余顺序不变。
  - `func (sel *RequestSelection) HotProvider() string`
  - `func (sel *RequestSelection) CapacityHolder() capacity.Holder`：`{SessionHMAC, Route.EndpointID}`。
  - `func (sel *RequestSelection) AttemptStarted(provider string) bool`：重走候选时跳过已经发过的。
  - `func (sel *RequestSelection) EstimatedTokens() int64`：`ceil(len(original.Body) × r)`，至少为 1。`r` 取 `turnState.tokenRatio`（`atomic.Uint64` 存 float64 的位，0 表示没有），没有时取 0.25。
  - `func (r *Router) RecordTokenRatio(sel *RequestSelection, promptTokens int64)`：两个数都大于 0 时，存 `promptTokens ÷ len(original.Body)`。
  - `func (r *Router) AcquireCapacity(sel *RequestSelection, route configured.Route) (*capacity.Ticket, error)`：用 `CapacityHolder()`、`route.ProviderID`、`sel.Route.ModelID`、`EstimatedTokens()` 调 `TryAcquire`。引擎为 nil 时返回 `(nil, nil)`。
  - `func (r *Router) WaitCapacity(ctx context.Context, sel *RequestSelection, providers []string, deadline time.Time) (string, *capacity.Ticket, error)`：返回拿到名额的提供商 ID；`Hot` 取 `HotProvider()` 在 `providers` 里的下标。
  - `func (r *Router) CapacityHold(provider string, finishReason *string, finished time.Time) *capacity.Hold`：
    - 用当前视图里这个提供商的 `CacheTTLSeconds`。提供商已删除或 TTL 为 0 时返回 nil。
    - `ExpiresAt = finished + TTL`。
    - `finishReason` 为 `"tool_calls"` 时，`StrongUntil = finished + min(capacity.StrongHoldMax, TTL)`。
  - `func (r *Router) RecordAnswered(sel *RequestSelection, provider string, finished time.Time)`：在 `turnState` 里记下最后成功回答 `{provider, model: sel.Route.ModelID, atMS}`。用 `atomic.Pointer` 存；已有记录比这次晚时不覆盖，因为同一会话可能有两个请求同时在跑。
  - `func (r *Router) ForgetAnswered(sel *RequestSelection)`：清掉最后成功回答，并调用 `Capacity().DropHold(sel.CapacityHolder())`。引擎锁在最内层。
  - 这两个方法只由派发方调用（Task 8），时机见规格 §4.2：成功结束时记，终态是真实上游失败时清。
  - `Router.End` 不动。它的 `failed` 参数对所有本地结束也为真，不能用来清保留或热提供商。
- **热提供商**（在 `beginLocked` 里，`freezeAttempts` 之前）：
  - 不读会话绑定。第一期的 `StartTurn` 在准入时就把绑定改成冻结的起点（`internal/store/turns.go` 第 95 行起的 upsert），哪怕后来一次都没发出。
  - 取 `turnState` 里的最后成功回答，同时满足下面三条才算：
    - 它的 model 等于 `route.ModelID`。
    - 它的提供商还在图里，`CacheTTLSeconds > 0`，并且 `now − atMS ≤ TTL × 1000`。
    - 没被 `ForgetAnswered` 清掉。
  - 这份记录只在内存里。`turnState` 因注册表满被回收，或 Core 重启以后，就没有热提供商，候选退回第一期的顺序。

- [ ] **Step 1: 写失败测试**：
  - `TestFreezeAttemptsMovesHotSecond`：计划 `[P1, P2, U]`、起点 P1、热提供商 U，候选为 `[P1, U, P2]`，`HotProvider() == "U"`。另外三种情况候选不变：
    - 热提供商就是起点：候选不变，`HotProvider()` 仍是起点。
    - 热提供商不在候选里：`HotProvider()` 为空。
    - 热提供商为空。
  - `TestBeginHotProvider`：
    - U 在 100 秒前成功回答过、TTL 300：`HotProvider() == "U"`。
    - 以下情况都为空：距今 301 秒；之后调用过 `ForgetAnswered`；TTL 为 0；记录的模型和本次不同；从没成功回答过。
  - `TestHotProviderIgnoresAdmissionBinding`：
    - 会话第一次请求冻结在 U，派发方没调用 `RecordAnswered` 就结束（模拟本地 429）。此时绑定已经指向 U，但下一次请求的 `HotProvider()` 为空。
    - 另一种情况：U 成功回答后，首选切到 P；下一次请求冻结在 P，没发出就取消。再下一次请求的 `HotProvider()` 仍是 U。
  - `TestRecordAnsweredKeepsLatest`：同一会话两个请求，晚结束的先调用 `RecordAnswered`，早结束的后调用，最后记录的是晚结束的那个。
  - `TestEstimatedTokensUsesSessionRatio`：默认时 4000 字节估 1000。`RecordTokenRatio` 以 3000 字节、1500 token 记录后，4000 字节估 2000。
  - `TestCapacityHoldSpec`：
    - `tool_calls`、TTL 300：强保留 60 秒，300 秒后到期。
    - `tool_calls`、TTL 30：强保留和到期都是 30 秒。
    - `stop`：没有强保留。
    - TTL 0，或提供商已删除：返回 nil。
  - `TestForgetAnsweredDropsHold`：`ForgetAnswered` 清掉保留和热提供商；`End(failed=true)` 两样都不清。
  - `TestRuntimePublishUpdatesCapacity`：发布一个把上限从 1 改成 2 的视图后，第二个 `TryAcquire` 能成功。
- [ ] **Step 2:** 运行 `go test ./internal/session -run 'Hot|EstimatedTokens|CapacityHold|ForgetAnswered|RecordAnswered|PublishUpdatesCapacity' -count=1`，期望 FAIL。
- [ ] **Step 3:** 实现，并补上第一期测试里 `freezeAttempts` 的新参数（传 `""`）。
- [ ] **Step 4:** 运行 `go test ./internal/session -race -count=1`，期望 PASS。如果第一期有测试断言“新一轮起点不可用时走计划顺序的下一个”，而夹具里的会话恰好有热提供商，就按 §5.3 改断言，并在汇报里逐个列出。
- [ ] **Step 5:** 提交：`git commit -m "feat(session): freeze hot provider second and wire capacity holds"`。

### Task 7: 记录与错误码：`capacity_skip`、`provider_capacity_full`

**Files:**
- Modify:
  - `internal/store/attempts.go`：`validFailoverSkips`、`RecordFailoverSkip`。
  - `internal/session/failover.go`：`RecordCoolingSkip` 改成委托给共用实现，新增 `RecordCapacitySkip`。
  - `internal/app/dispatch.go`：`errorMessages`。
  - `internal/privacy/journal/types.go`：`knownErrorCodes`，同时更新上面那段注释里的个数。
  - `api/control.openapi.yaml` 第 93 行：`FailoverSkip.reason` 的枚举。
  - `apps/gui/src/control/history-client.ts` 第 49 行、`apps/gui/src/control/display.ts` 的 `requestErrors`、`apps/gui/src/components/RequestDecision.vue` 的跳过行。
- Test：`internal/store/attempts_test.go`、`internal/control`（OpenAPI 对照检查）、`history-client.test.ts`、`RequestDecision.test.ts`。

**Interfaces:**
- Produces：
  - `const SkipReasonCooling = "cooling_skip"`、`SkipReasonCapacity = "capacity_skip"`（store）。
  - `func (s *Store) RecordFailoverSkip(ctx context.Context, id, provider, reason string, retryAtMS *int64) error`：其他原因返回 `CodeInvalidInput`。同一提供商不论原因只记一次，16 条上限两种原因合计。
  - `func (r *Router) RecordCapacitySkip(ctx context.Context, sel *RequestSelection, provider string, retryAt *time.Time) error`：语义和 `RecordCoolingSkip` 相同。
  - `errorMessages["provider_capacity_full"] = "the selected providers are at their configured concurrency or rate limit; retry after the indicated delay"`
  - GUI `requestErrors.provider_capacity_full = "所选服务的并发或速率已满，请稍后重试"`。
  - 跳过行按原因显示：`cooling_skip` 保持“冷却中，已跳过（未派发）”，`capacity_skip` 显示“满额跳过”（§8）。
- **第一期可能动过的地方：**
  - `history-client.ts` 里 `skipRows.length>4` 的上限要和控制接口的跳过上限一致。第一期 Task 10 改过历史上限的话，以它为准；仍是 4 的话，改成 16。
  - `RequestDecision.vue` 第一期 Task 17 也会改，这里只改跳过行的文字。

- [ ] **Step 1: 写失败测试**：
  - `TestRecordFailoverSkipReasons`（store）：
    - `capacity_skip` 的 `retry_at_ms` 为 null 或为值都能写入。
    - 原因 `"full"` 被拒绝。
    - 同一提供商先冷却后满额，只留第一条。
    - 两种原因混合时，第 17 条返回 `ErrSkipLimit`。
    - 读出的 `failover_skips` 通过 `validFailoverSkips`。
  - `go test ./internal/control`：OpenAPI 与 DTO 对照检查在改枚举后仍通过。
  - GUI：`history-client` 能解码 16 条、两种原因混合的跳过；未知原因仍然解码失败。
  - GUI：`RequestDecision` 对 `capacity_skip` 显示“满额跳过”。
  - GUI：`requestErrors` 里有 `provider_capacity_full` 的文案。
  - `TestProviderCapacityFullIsKnownJournalCode`（journal）：不会被存成 unknown。
- [ ] **Step 2:** 运行 `go test ./internal/store ./internal/privacy/journal -count=1` 和 `cd apps/gui && bun x vitest run --maxWorkers=1 history-client RequestDecision display`，期望 FAIL。
- [ ] **Step 3:** 实现，并更新现有调用 `RecordFailoverSkip` 的地方（session 和测试）。
- [ ] **Step 4:** 运行 `go test ./internal/store ./internal/session ./internal/control ./internal/privacy/journal -count=1` 和 `cd apps/gui && bun run check`，期望 PASS。
- [ ] **Step 5:** 提交：`git commit -m "feat(limits): record capacity skips and provider_capacity_full"`。

### Task 8: 派发：满额跳过、等待和 429

**Files:**
- Create: `internal/app/capacity_dispatch.go`、`internal/app/capacity_dispatch_test.go`
- Modify:
  - `internal/app/failover_dispatch.go`：`runFailover`。
  - `internal/app/health_observation.go`：`providerHealthConfig` 的摘要投影排除提供商和模型的 `Capacity`，仅改限额不作废发送前已取得的健康票据。
  - `internal/app/dispatch.go`：`Dispatcher` 加 `drainWake <-chan struct{}` 和 `capacityWaitBudget time.Duration`；`seams` 加 `capacityWaitBudget`。
  - `internal/app/serve.go`：约 524 行，在设 `dispatcher.draining` 的旁边接上 `drainWake`。
  - `internal/app/log.go`：`requestFacts.capacityWait`，以及日志行的 `capacity_wait_ms`。
  - `AGENTS.md`。

**Interfaces:**
- Consumes：Task 6 的 session 方法；Task 7 的 `RecordCapacitySkip`、错误码。
- Produces（`capacity_dispatch.go`）：
  - `const capacityWaitBudget = 60 * time.Second`；`const capacityConcurrencyRetryAfter = 5`（秒）。`Dispatcher.capacityWaitBudget` 为 0 时用前者，测试可以注入更短的值。
  - `type skipRecord struct { provider, reason string; until *time.Time }`：替换 `coolingSkip`。`flushSkips` 按原因调用 `RecordCoolingSkip` 或 `RecordCapacitySkip`。
  - `func (d *Dispatcher) capacityGuard(sel *session.RequestSelection, granted map[string]*capacity.Ticket, out **capacity.Ticket) func(configured.Route, string, uint64) error`：
    - `granted` 里有这个提供商的票据（可能是 nil），就取出来用。
    - 否则调用 `d.router.AcquireCapacity`。
    - 结果写进 `*out`。
  - `func capacityRetryAfter(earliest *time.Time, now time.Time) string`：`earliest` 为 nil 时返回 `"5"`；否则向上取整到秒，钳在 1–300。
  - `func withDrain(ctx context.Context, drain <-chan struct{}) (context.Context, context.CancelFunc)`：`drain` 关闭时以 `errCapacityDraining` 为原因取消。只起一个 goroutine，`ctx` 结束时退出。
- **守卫顺序**：健康检查（N = 1 例外时没有）→ 限额 → 写跳过记录，对应 §5.1。
- **健康身份投影**（`health_observation.go`）：
  - `func providerHealthConfig(p configured.ProviderSpec) string` 签名不变；只在摘要副本里清零 `p.Capacity`，复制 `Models` map 后再清零每个 `ModelSpec.Capacity`，不修改图、冻结输入或共享 map。
  - 其余原有字段和摘要域分隔符不变，包括模型映射、凭据引用和 `CredentialDigest`；凭据内容的 HMAC、观察顺序和 generation guards 保持原样。
  - 仅改提供商或模型限额后，`syncHealthConfig` / `ReplaceProviders` 必须保留原健康身份和已取得的票据；真实 target 或凭据变化仍按原保护拒绝发送。不能忽略 `MarkDispatched()` 的失败或放宽配置栅栏来绕过。

**派发循环的改动**（只有这段控制流靠测试定不下来，所以写成伪代码）：

```text
状态：skipped（已记或待记跳过的提供商）、fullThisPass、rateEarliest、
      granted（等来的票据）、deadline（第一次等待时设为 now + 预算）、capacityWait、
      finalPass = false（只允许置 true，重走、N = 1 旁路或真实发送后都不复位）
      “可等待” = !finalPass 且（deadline 还没设，或 now 早于 deadline）
      两处 WaitCapacity 都只在 deadline 未设时赋值，之后共用它，绝不重置
      每一遍开始时（index = 0）：fullThisPass = nil，rateEarliest = nil，
                                第一期冷却汇总 earliest / busySeen 也清空

进入最终重查:
  finalPass 已为 true → 转终态，不再从头重走
  finalPass = true；index = 0；continue
  从冻结候选开头重走未发提供商，重新检查授权、健康和容量，不沿用等待前的 Full；
  尝试次数、已发提供商、skipped 去重/16 条预算和 granted 退款规则都不重置；
  N = 1 已进入健康旁路时仍只检查起点，而且仍过 capacityGuard

走候选:
  第一期的取消、关闭、提交栅栏和冻结授权检查照常，最终重查也不能绕过
  sel.AttemptStarted(p) → continue
  跳过上限检查（第一期的 recordedSkips + len(pendingSkips) ≥ 16 就停止往后走）：
    只对 skipped 里没有、granted 里也没有的 p 生效。
    已经记过跳过的候选重查时不会再加记录，已经等到名额的候选更要放行；
    否则攒满 16 条以后，重走时会在第一个候选就停下，永远走不到等到名额的那个
  BeginAttempt(guards)，guards = [健康, capacityGuard, flushSkips]:
    capacityGuard 占到名额（或用了 granted[p]）时，在返回 nil 之前，
    先把 p 从 pendingSkips 和 skipped 里去掉。这样紧接着的 flushSkips 不会写 p 的跳过。
    已经写进数据库的跳过记录不动。
  BeginAttempt 出错:
    退回 capTicket；放掉健康票据；如果 granted 里有 p，把它退回并删掉
    *capacity.Full:
      p 是热提供商、可等待 → WaitCapacity(ctx, [p], deadline)
        拿到 → granted[p] = 票据；index--；continue
        ErrRepublished → index--；continue          （回到循环顶部重查授权）
        ErrWaitExpired → 进入最终重查，不按等待前的 Full 记满额或跳过
        取消 → classifyRoundTrip；关闭 → local(503, "router_draining")
      skipped 里没有 p → 记一条 capacity_skip 待写
      fullThisPass += p；按 Full.RetryAt 更新 rateEarliest
      continue
    其他错误：第一期原样
  成功:
    退回 granted 里其他提供商的票据
    照第一期发送；RoundTrip 之前一刻调用 capTicket.Dispatched()

候选走完:
  先按第一期处理取消、关闭和配置失效，优先于下面的终态
  !finalPass 且 deadline 已设且 now 不早于 deadline → 进入最终重查
  N = 1 例外：在第一期条件之外，再要求起点不在 fullThisPass 里
  还有次数、fullThisPass 非空、可等待 → WaitCapacity(ctx, fullThisPass, deadline)
    拿到 → granted[p] = 票据；index = 0；continue
    ErrRepublished → index = 0；continue
    ErrWaitExpired → 进入最终重查，不使用入睡前的 fullThisPass / rateEarliest
    取消 → classifyRoundTrip；关闭 → local(503, "router_draining")
  终态（只看最后一遍，规格 §5.5）：
    last != nil → 最后一次真实失败（第一期原样）；调用 ForgetAnswered
    fullThisPass 非空 → 429 provider_capacity_full，Retry-After = capacityRetryAfter(rateEarliest, now)，
                         failover_state = "all_cooling"，先写跳过记录
    否则 → 503 failover_all_cooling（第一期原样，前几遍见过满额也一样）
```

- 最终重查不再调用任何 `WaitCapacity`，但还有次数且候选当下可发时仍可立即发送；真实失败后的继续条件不变。无人可发时，429/503 及 Retry-After 都按这一遍的新结果判断，不从去重保留的旧跳过记录取值。
- 此次只补截止时的最终重查，不取消既有的提前唤醒/重查路径，不新增 L1 健康唤醒接口、定时器或忙等。
- **票据的结束：**
  - 每一处 `lease.End()` 的旁边都要显式结束票据，换下一个候选之前名额必须已经释放。
  - 成功时（`TerminalCompleted` 且 `relayErr == nil`）：
    - `Tokens` 只在 `usage.NormalizeChat` 的状态为 `UsageComplete` 时取 `prompt + output`，否则为 nil。
    - `Hold` 取 `d.router.CapacityHold(lease.Route.ProviderID, result.FinishReason, d.now())`。
    - 用量完整时调用 `RecordTokenRatio`。
    - 调用 `RecordAnswered(sel, lease.Route.ProviderID, d.now())`。
  - 其他情况一律 `capTicket.Finish(capacity.Finish{})`。
  - `ForgetAnswered` 只在终态是最后一次真实失败时调用。`local(...)` 的各种本地结束都不调用。
  - 循环里再加一个兜底的 defer。函数返回时，也把 `granted` 里剩下的票据全部退回。
- **等待时不持锁**：`WaitCapacity` 只在 `BeginAttempt` 之外调用，等待时不持 `DecisionRW`、会话锁或 `failoverRequest` 的锁。
- **等待的上下文**：`withDrain(root, d.drainWake)`。等待前后都累加 `capacityWait`，结束时写进 `requestFacts.capacityWait`。日志行在 `queue_wait_ms` 之后加 `capacity_wait_ms`；没有 `queue_wait_ms` 的话加在行尾。
- **AGENTS.md**（routing 那一条，原文照下面改，一字不差）：
  - 把 “followed by the deduplicated plan order” 改为 “followed by the session's hot provider (the last successful answer on this route whose cache TTL is still live) and then the deduplicated plan order”。
  - 在 “while N = 1 sends once to the start point without the health gate.” 之后插入：“Configured provider/model concurrency and rate limits are checked after health and before the attempt row: a full provider is skipped as `capacity_skip` without counting, a full start point never takes the N = 1 send, and a request waits at most 60 s in total (on its hot provider, then while every remaining candidate is full) before 429 `provider_capacity_full`, unless a real upstream failure is already the terminal. Capacity holds, waits and rate windows are memory-only.”

- [ ] **Step 1: 写失败测试**（`capacity_dispatch_test.go`，用现有的假上游和 `seams`，等待预算注入 200 毫秒）：
  - `TestCapacitySkipDoesNotCountAttempt`：N = 2，A 并发 1、被别的会话占着，B 空闲。请求发到 B，`attempt_count=1`，尝试原因 `cooling_skip`；跳过记录是 `[{A, capacity_skip, null}]`。
  - `TestCapacityRateSkipRecordsRetryAt`：A 设 RPM 1，刚发过一次，跳过记录的 `retry_at_ms` 等于引擎给的 `RetryAt`。
  - `TestHotProviderWaitGetsSlot`：
    - 名单 `[U, P]`，U 并发 1。S1 的第一轮在 U 上以 `stop` 结束。S2 收回 S1 的弱保留，正在 U 上跑。
    - S1 的新一轮在 U 上等。S2 结束后，S1 发往 U。
    - 没有跳过记录，`capacity_wait_ms > 0`。
  - `TestHotWaitExpiresThenSkips`：同上，但 S2 以 `tool_calls` 结束（强保留）。S1 等完预算后跳过 U、发往 P，跳过记录是 `[{U, capacity_skip}]`。
  - `TestAllFullWaitThenDispatch`：A、B 并发都是 1 且都被占着。B 先空出，请求发往 B。跳过记录只有 A（B 的那条在 `flushSkips` 之前就被去掉了），尝试只有 B 一次。
  - `TestGrantedCandidatePastSkipCap`：N = 2，候选 16 个都满额，第一遍攒满 16 条待写跳过。第 16 个先空出，重走时前 15 个仍满额、不再加记录，请求发往第 16 个；跳过记录是前 15 个，没有返回跳过上限的终态。
  - `TestOccupantFailsIntoCoolingNo429`：A、B 都满额，请求在等。A 的占用者真实失败、A 进入冷却，B 的占用者仍在跑。重走一遍时 A 冷却、B 满额，再等到预算用完，返回 429（最后一遍有满额）。另一种情况：B 的占用者也失败、也进入冷却，重走时全是冷却，立刻返回第一期的 503 `failover_all_cooling`，不等到预算用完。
  - `TestCapacityWaitExpiryRechecksCooling`（`hot_wait` / `all_full_wait` 表格测试）：N = 2，只有 A 一个冻结候选，速率被一笔超大用量占住 100 秒。分别让 A 是热提供商或不是热提供商，进入对应等待；另一已发请求在等待中真实返回 429（`Retry-After: 300`），使 A 冷却但速率仍满，`Engine.Wait` 一直不能授票。预算到期后最终重查返回 503 `failover_all_cooling` 而非 429，Retry-After 来自最终冷却状态；这个等待请求没有派发、没有尝试记录，跳过仍去重。用同步夹具/时钟控制，不实际等 100/300 秒。
  - `TestCapacityWaitExpiryUsesFinalPassRetryAfter`（同样覆盖两种等待）：A 在入睡前的 `Full.RetryAt` 为 t0+100s，等待期间另一已发请求结算用量，将该记录延长到 t0+200s。预算到期后仍满，返回 429；Retry-After 按最终重查的 `RetryAt` 和终态 `now` 向上取整/钳位，不沿用入睡前的值或旧跳过记录，不再次等待。
  - `TestLocalEndKeepsHotAndHold`：S1 在 U 上以 `stop` 成功结束。S1 的下一次请求全部满额，等到 429。之后 S1 的保留和热提供商都还在。客户端取消的情况也一样。
  - `TestRealFailureForgetsHot`：S1 在 U 上成功结束后，下一次请求在 U 上真实返回 503，并且是终态。S1 的保留没了，再下一次请求的 `HotProvider()` 为空。
  - `TestAllFullTimeout429`：全部满额，等完预算后返回 429 `provider_capacity_full`，上游一次都没收到，`failover_state=all_cooling`。只有并发满额时 Retry-After 为 `5`；B 是速率满额、`RetryAt` 为 now+12.3s 时为 `13`。
  - `TestAllFullAfterRealFailureKeepsRealTerminal`：N = 3。A 真实返回 503，B、C 满额并等到超时。最终重查后终态仍是 A 的 `upstream_unavailable`，没有 Retry-After；表格补真实 429（保留它原有的 Retry-After），以及 B、C 在等待中转冷却的情况，均不能被本地 429/503 覆盖。
  - `TestNOneStartFullNoBypass`：N = 1，起点 A 满额。等待期间 A 没收到请求；A 空出后发一次；超时则返回 429。
  - `TestNOneCoolingBypassStillCountsCapacity`：N = 1，A 冷却但不满额，照第一期发一次。这一次占着 A 的名额：同时来的别的请求看到 A 满额。
  - `TestCapacityWaitDrain503`：等待中关闭 `drainWake`，1 秒内返回 503 `router_draining`，没有派发。
  - `TestCapacityWaitCancelNoSend`：等待中客户端取消，没有派发、没有尝试记录，引擎占用回到原值。
  - `TestCapacityWaitConfigChange`：等待中删掉这条路由，被唤醒后返回 503 `config_changed`。
  - `TestCapacityRefundWhenNotSent`：占到名额后，写跳过记录失败（注入 store 错误），或发送前配置变化。引擎的请求数和占用都退回。
  - `TestCapacityHoldAfterSuccess`：以 `tool_calls` 结束后，另一个会话在 60 秒内拿不到 U；以 `stop` 结束后能收回；TTL 0 时不留保留。
  - `TestCapacityLimitsChangeKeepsAdmittedRequest`：请求在 U 上跑时发布一个改了 U 限额的视图，请求正常完成，不是 `config_changed`。
  - `TestCapacityLimitsExcludedFromHealthConfig`：分别只改提供商、模型或两层 `Capacity`，`providerHealthConfig` 摘要不变，调用前后的输入（含模型 map）不变；改 BaseURL、wire model、凭据引用或 `CredentialDigest` 时摘要仍改变。
  - `TestCapacityLimitsChangeKeepsHealthTicketBeforeSend`：N = 2，在现有 `d.prepare` 钩子中（健康守卫已取得票据、`RoundTrip` 尚未调用）分别发布仅改提供商/模型/两层限额的视图，再调用 `d.syncHealthConfig()` 后恢复发送。上游收到一次，请求成功而非 `config_changed`，健康请求计数为 1，证明原票据仍能 `MarkDispatched`；不以 already-running 测试代替这个窗口。
  - `TestCapacityTargetOrCredentialChangeFencesBeforeSend`：同一发送前窗口分别改真实 target、凭据源或同引用下的托管凭据内容（digest 改变），同步健康配置后恢复。仍返回 503 `config_changed`，上游零调用；保留第一期已有的凭据轮换保护测试。
  - 上述仅限额发布夹具通过现有 `seams.compileCandidate` 包装真实编译器，在候选文档中改 `limits` 后经 `Router.PutConfig` 的原发布路径生效；不提前开放 L3 的控制接口 `limits`，不新增 Runtime 发布 API。
  - `TestCapacityWaitLogged`：没有等待时 `capacity_wait_ms=0`，等过时大于 0。
  - `TestCoolingWinsOverCapacity`：A 同时冷却和满额，跳过记录的原因是 `cooling_skip`。
  - `TestCapacityFullNoHealthPenalty`：A 连续被满额跳过 5 次后，健康状态仍然允许、没有冷却，也没有占恢复位。
- [ ] **Step 2:** 运行 `go test ./internal/app -run 'Capacity|HotProvider|HotWait|AllFull|NOne|Granted|Occupant|LocalEnd|RealFailure' -count=1`，期望 FAIL。
- [ ] **Step 3:** 实现，并按上面的要求修改 AGENTS.md。新增的等待最终重查（`failover_dispatch.go` / `capacity_dispatch.go`）和健康身份投影（`health_observation.go`）分开审查，各自以对应的具名回归为关口。
- [ ] **Step 4:** 运行 `go test ./internal/app ./internal/session -race -count=1 -timeout=30m`，期望 PASS，第一期的派发测试也全部通过。
- [ ] **Step 5:** 提交：`git commit -m "feat(dispatch): skip or wait on full providers"`。

### Task 9: 集成测试与 L2 关口

**Files:**
- Create: `tests/integration/provider_limits_test.go`

**说明：**
- 假上游按提供商记录同时在跑的最大请求数；可以挂住响应直到测试放行；`finish_reason` 可以配置。
- 集成测试如果起的是真实二进制、不能缩短 60 秒的等待预算，超时和 429 只在 Task 8 的包内测试里覆盖。

- [ ] **Step 1: 写测试**：
  - `TestProviderLimitsSoloProvider`：第 5 版配置，U 设 `{"concurrency":1}` 排第一，P 不限，`attempts` 2。
    1. S1 发请求，U 挂住。
    2. S2、S3 发请求，都落到 P，各有一条 U 的 `capacity_skip`。
    3. 放行 S1，以 `tool_calls` 结束。S1 的续接回到 U。
    4. 整个过程中 U 同时在跑的最大请求数为 1。
  - `TestProviderLimitsQueuedSessionTakesOver`：U 和 P 都设并发 1。S1 在 U 上，S2 在 P 上，都挂住。S3 发请求后在等。S1 这一轮以 `stop` 结束后，S3 由 U 处理，`capacity_wait_ms > 0`。
  - `TestProviderLimitsRPSWaitsThenSends`：A 设 RPS 1，且是唯一候选。连续两个请求，第二个约 1 秒后发出，A 在任何 1 秒窗口里只收到 1 个。
- [ ] **Step 2:** 运行 `go run ./scripts/verify integration`。新测试必须通过，第一期的集成测试也不能回退。
- [ ] **Step 3: L2 关口。** 运行 `go run ./scripts/verify fast`、`go run ./scripts/verify race`，以及 `cd apps/gui && bun run check`。期望全绿，基线失败除外。
- [ ] **Step 4:** 提交：`git commit -m "test(integration): cover provider limits end to end"`。

---

## L3 控制接口（提纲，等第一期 Task 10/11 验收后细化）

第一期 Task 10/11 会改快照、capabilities 和历史的形状。下面只定要求；具体字段名和任务步骤，要在那之后按当时的形状细化成任务，并补进本计划。细化之前不要开工。

- **Task 10 — Go 与 OpenAPI：**
  - capabilities 升到 `version: 4`，保留第一期的四个字段，另加 `limits`（数值见 Global Constraints）。
  - 配置对象：提供商和提供商下的模型都带 `limits`，写法与 router.json 相同，校验错误返回字段路径（§7.1）。
    - L1 的 a9032b2 让线上形状暂时不带 `limits`，并在 `BuildRouterCandidate` 里按提供商 ID 和模型 ID 保留旧值。这里把 `limits` 加回线上形状。
    - PUT 语义：省略时保留旧值（沿用 a9032b2 的保留逻辑）；`{}` 表示删除（规范化后不写进文件）；有内容就整体替换。要能区分“省略”和 `{}`。
  - 全局并发上限（规格 §3.5）：
    - credentials 解析顶层 `max_concurrent_requests`，第 1–4 版出现时拒绝；读写往返不变。
    - 配置对象顶层加这个字段：GET 总是返回生效值，PUT 省略时不改。
    - 热生效：启动时按文件里的值设置全局排队修复的上限；每次配置发布后，在发布路径上改成新值。调高时立刻放行排队者；调低时不打断在跑的请求。
    - 具体接在哪里（例如给全局 limiter 加一个改上限的方法，在 app 层的配置保存成功后调用），要看全局排队修复合并后的实现再细化。
  - 快照（§7.2）：
    - 由 `func (e *Engine) Snapshot(maxHolds int) capacity.Snapshot` 提供。
    - 每个范围给出：并发上限、在跑数、强保留数、弱保留数；每条速率规则的单位、窗口、上限和已用量；在等的请求数；预计最早有名额的时刻。
    - 保留最多列 256 条，超出的只给总数。会话标识的显示方式沿用快照现有的做法。
  - 同步更新 `api/README.md` 和 OpenAPI，`go test ./internal/control` 的对照检查要通过。
  - PR 描述（发布说明）写明两处有意的不兼容：旧版第 5 版 Core 读到 `limits` 会拒绝启动（§3.4）；只认 capabilities v3 的旧 GUI 会拒绝 v4（§7.3）。
- **Task 11 — Rust 与 GUI 解码：**
  - 改 Rust 传输层的允许列表和序列化（如有）、`api/schema.d.ts`、配置和快照的解码器，以及各调用方的测试。
  - 旧 GUI 遇到 capabilities v4 会拒绝，这是有意的，发布说明要写明。
  - GUI 保存提供商时必须把 `limits` 原样带回（Review Focus 第 5 条）。测试：router.json 里手写了提供商和模型的 `limits`，经控制接口改名并保存后，`limits` 不变。
  - 配置的解码器和 schema 加上顶层的 `max_concurrent_requests`。

## L4 GUI（提纲，等第一期 GUI Task 13–17 完成后细化）

- **Task 12 — 示意图：** 照 §8 出可点的示意页，用户确认后再定布局。
- **Task 13 — 提供商页的“限额”区：**
  - 并发上限留空表示不限。
  - 速率规则最多 4 条，每条是“数量 + 单位 + 窗口”，旁边标出 RPS、RPM、TPS 或 TPM。
  - 模型映射行可以展开“单独限额”。
  - 校验提示与 §3.3 一致。
- **Task 14 — 实时路由页与历史：**
  - 提供商卡片显示“在跑 2 · 保留 1 / 上限 3”、各条速率的用量、排队数和预计等待时间。
  - 会话卡片标出强保留和弱保留。
  - 历史里显示“等待 N 秒”。
  - `vue-tsc --noEmit && vitest run --maxWorkers=1` 要能通过。
- **Task 15 — 设置页：全局并发上限**（规格 §3.5、§8）：
  - 位置是“通用 → 请求 → 同时处理的请求上限”。
  - 读取和保存都走配置接口，带 `base_revision`；处理版本冲突、Core 未连接，以及“比各提供商并发上限之和还小”的提示。
  - 测试按规格 §9.2。

## L5 真实验收（需要用户执行或授权）

照 §9.3 做：在 router-lab 里，只用 `OPENCODE_CONFIG` 指定配置。

- 并发 1 的提供商排第一，同时跑三个子 agent。从快照和 core.log 核对 §9.3 的四件事。
- 把 AMD 设成 RPM 60 跑一段时间，确认没有因为超过每分钟请求数而收到 429。AMD 模型池满（“concurrency limit (32)”）返回的 429 不算。
