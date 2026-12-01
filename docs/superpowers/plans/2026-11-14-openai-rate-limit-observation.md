# OpenAI Rate-Limit Observation Implementation Plan

> **For agentic workers:** 由 implementer 按以下短 checkbox 执行；只安排一次最终整体 review，不要求逐任务 review 或 commit。

**Goal:** 被动采集官方 OpenAI Chat/Responses 已有响应的限流头，提供有界、内存内、内部只读观测，不改变请求或调度策略。
**Architecture:** `internal/ratelimit` 负责解析、最终请求身份证明与 Store；`session.Runtime` 用 `sync.Once` 懒建唯一 Store。Dispatcher 在已有 RoundTrip 返回头后、任何 body 读取或 relay 前记录观测。
**Tech Stack:** Go 1.25.0；仅标准库，沿用现有 Go 测试及 transport seams。
**Spec:** 本次聊天已批准范围及 thinker 定案（2026-11-14）；[OpenAI rate limits / Rate limits in headers](https://platform.openai.com/docs/guides/rate-limits#rate-limits-in-headers)。不另建或修改 spec。
**Baseline:** `adb572d5c4cd3254200d12d77c885594dbd41105`（#79）；本轮 fetch 后 main 与上一轮一致。

## Global Constraints

- 遵守仓库根 `AGENTS.md`；保留其他 agent 的分支及未提交内容，不 checkout/reset/pull。
- 不改 quota/capacity 合同、LB 策略、auth 行为、对外 API/OpenAPI、GUI、数据库或 OAuth。
- 不主动发请求，不调用真实计费 API；不新增配置项或持久化。
- 观测仅 advisory；不推断真实可调度容量，不替代 429、Retry-After、cooldown 或健康判断。
- 只处理既有 API-key 解析链路；`api`、`env`、`opencode` 来源均以最终请求身份为准，不增加凭据读取。
- 不复用 managed-only `CredentialDigest`，也不复用 billing quota 或配置 capacity 数据模型。
- 按 provider、精确 wire model、官方 endpoint 和最终身份隔离，不跨组织、项目或模型族合并、相加。
- 原文身份头只用于当次计算；不保留请求、原文头或 body，不持久化、打印或返回 HMAC 摘要。
- 初始化失败、头无效或观测不可用均降为 unknown，不阻止或改变原请求。
- 4096 条及 60 秒是已批准的可逆试用值，无校准或长期实测前置。

## Done Criteria / Assumptions

- 普通及流式、2xx 及非 2xx 响应均在 body 未读时完成合法头采集；transport error 不采集。
- 缺失、非法、过期明确 unknown；合法整数零仍 known，不用零代替 unknown。
- 只有本次最终请求可证明身份时，内部快照才可能可用；读口无网络、无凭据解析、无续期。
- 全配置 revision 隔离；新 revision 初始 unknown；旧 Handle 不能写入新 revision。
- 当前 LB 在尚无最终请求身份时只能得到 unknown；本功能不承诺已接入或改善调度。
- 省略 org/project 只代表显式缺省状态，不宣称知道服务端默认组织或项目。
- `ObservedAt` 是本地收头时间，Observe 锁顺序只是本地接受顺序，均非服务端先后证明。
- Core 重启丢弃全部观测；无后台 goroutine/timer，也不新增关闭或 drain 协议。

## Shared Types and Interfaces

以下是共享契约：四个值类型放在 `types.go`；`Handle`、Store 及其方法在 Task 2 的 `store.go` 定义，避免 Task 1 引用尚不存在的类型。

```go
type Target struct { Revision, ProviderID, UpstreamModel string }
type Number struct { Value int64; Known bool }
type Window struct {
    Limit, Remaining Number
    ResetAt time.Time // 零值表示 reset unknown。
}
type Observation struct {
    ObservedAt time.Time
    Requests, Tokens, ProjectTokens Window
}
type Handle struct {
    store *Store
    slot *entry
    generation uint64
}

func Parse(header http.Header, observedAt time.Time) Observation
func NewStore() (*Store, error)
func (s *Store) Prepare(target Target, req *http.Request) Handle
func (s *Store) Observe(handle Handle, observation Observation)
func (s *Store) Snapshot(target Target, req *http.Request, now time.Time) (Observation, bool)
```

- `Store`、`entry` 的状态私有；Handle 零值无效，只绑定 owner、entry 与 generation，不暴露 key 或摘要。
- `NewStore` 使用进程内随机 32-byte HMAC-SHA256 密钥，固定最大 4096 条、硬 TTL 60 秒。
- `Prepare` 验证并 HMAC 本次最终请求身份，取得或创建 entry；零 Handle 表示不观测，不返回请求错误。
- Store 内部 key 包含完整 Target、规范化官方 endpoint 及身份 HMAC；摘要仅作为内存键使用。
- HMAC 对 Authorization、org/project 的存在标记及长度前缀值作无歧义编码，避免拼接碰撞。
- `Snapshot` 重新验证当次最终 `req`，只查完全同 key；禁止 Target-only 查询或缓存旧请求作为本次证明。
- `Snapshot` 不创建 entry、不更新访问顺序或时间；没有任何有效窗口时返回零 Observation、false。
- 部分有效时返回 true；无效窗口清零，合法窗口的缺失数字仍是 `Known=false`。
- 每个窗口必须有有效且尚未到达的 reset 才可出现在快照中；不是仅隐藏 Remaining 而保留可误用余额。
- 窗口在 `now >= ResetAt` 或 `now >= ObservedAt+60s` 时失效，不估计补充量。
- 每次 Observe 完整替换三个窗口，缺失字段不继承；同 key 依 Observe 持锁次序替换。
- Prepare 不续期旧观测；所有 Store 索引的条目合计不超过 4096，不另建无界身份、generation 或 tombstone 表。
- 淘汰先取过期项，否则取最早写入项；移除时使 Handle 失效，迟到 Observe 不创建或复活 entry。

## Review Focus

- 模板覆盖 Authorization、实际 org/project 与缺省状态必须隔离；重复身份头只停用观测。
- 同名大小写变体及多值头不得被 `Header.Get` 掩盖；非法 reset 不能产生可用 Remaining。
- 未读 body 的流式和错误响应都要采集；采集不改变 body 所有权及已有取消路径。
- revision、淘汰及并发 Observe 不得串写；读不续期，随机源失败不影响服务。
- 无最终请求证明时保持 unknown；任何内容、身份原文或 HMAC 都不进入日志及对外 DTO。

## Task 1 — 固定共享类型并实现纯解析器

**Files:** 新增 `internal/ratelimit/types.go`、`parse.go`、`parse_test.go`。
**Consumes / Produces:** 官方头及本地接收时间 → 上述 `Observation`；先固定共享类型，再进入 Task 2。

- [ ] 在 `types.go` 落定 Target/Number/Window/Observation 及 `maxEntries=4096`、`maxAge=60*time.Second` 常量；本任务不声明依赖 Store/entry 的 Handle。
- [ ] 在 `parse.go` 实现 `Parse`；读取 `x-ratelimit-{limit,remaining,reset}-{requests,tokens,project-tokens}`。
- [ ] 单字段须大小写无关地恰有一个值；缺失、重复（包括不同大小写 map key）、逗号列表均 unknown。
- [ ] 整数只接受非负十进制数字且不溢出 int64；`0` known，拒绝符号、指数及小数。
- [ ] reset 值上限 128 字节，接受无符号 Go duration 和裸 `0`；拒绝负数、正号、overflow、重复单位及多值。
- [ ] 使用 Go duration 单位语义；`us`、`µs`、`μs` 视作同一单位，重复使用仍拒绝，不额外引入 epoch/reset 格式。
- [ ] reset 换算为 `observedAt+duration`；`0` 得到当时刻，快照立即过期；解析失败不影响其他字段或窗口。
- [ ] `TestRateLimitParseHeaders`：断言三窗口、`1s`/`6m0s`/`1s6ms`、数值零及裸 reset 零。
- [ ] `TestRateLimitParseInvalid`：断言缺失、多值/大小写重复、逗号、负数、正号、溢出、重复单位、超长 reset 各自 unknown。
- [ ] 运行：`go test ./internal/ratelimit -run '^TestRateLimitParse' -count=1`；期望 PASS。

## Task 2 — 最终请求证明与有界 Store

**Files:** 新增 `internal/ratelimit/identity.go`、`store.go`、`identity_test.go`、`store_test.go`。
**Consumes / Produces:** Task 1 类型 → `NewStore/Prepare/Observe/Snapshot`；不修改 Task 1 文件。

- [ ] 在 `identity.go` 验证最终 URL：HTTPS，`api.openai.com`，空端口或 `443`，精确 `/v1/chat/completions` 或 `/v1/responses`。
- [ ] 拒绝 userinfo、冲突 Host、encoded/RawPath 路径变体及非官方目的地；规范化等价官方 host/443 表达。
- [ ] Authorization 必须是单一非空 Bearer API key；org/project 可缺省，若存在则须单一非空值；大小写重复身份头拒绝观测。
- [ ] 按 Shared Interfaces 计算私有 HMAC；不保存 req 或原始身份；Handle 不持有摘要字段。
- [ ] 在 `store.go` 定义上述 Handle 并实现全部 Store 公开签名；独立 mutex 保护单一有界 entry 索引，不获取 `DecisionRW`，也不回调 runtime。
- [ ] 提供仅包内构造测试缝 `newStore(maxEntries int, maxAge time.Duration, now func() time.Time, random io.Reader) (*Store, error)`。
- [ ] `NewStore()` 使用固定上限、TTL、`time.Now`、`crypto/rand.Reader`；熵读取失败返回 nil,error，不输出底层身份或密钥。
- [ ] `TestRateLimitIdentity`：覆盖两路径、等价 443、模板覆盖身份、org/project/缺省隔离及重复身份头。
- [ ] `TestRateLimitIdentityRejectsURL`：覆盖仿冒 host、HTTP、非443、userinfo、Host 冲突、encoded path 及其他路径。
- [ ] `TestRateLimitStoreExpiry`：用注入时钟断言 TTL/reset 边界、reset0、无 reset 时无可用快照、读不续期及缺字段不继承。
- [ ] `TestRateLimitStoreIsolation`：断言 revision/provider/wire model/endpoint/最终身份隔离；不同请求对象但同实际身份可读；错误身份不可读。
- [ ] `TestRateLimitStoreEviction`：小容量及4096上限覆盖所有索引；淘汰旧 Handle 后 Observe 不复活，其他 Store 的 Handle 无效。
- [ ] `TestRateLimitStoreConcurrent`：并发 Prepare/Observe/Snapshot 无 race，快照是单次完整替换；顺序 Observe 以后一次为准。
- [ ] `TestRateLimitStoreRandomFailure`：注入失败 Reader，断言无可用 Store，不打印密钥或摘要。
- [ ] 运行：`go test -race ./internal/ratelimit -count=1`；期望 PASS，无 race。

## Task 3 — Runtime 单例生命周期

**Files:** 修改 `internal/session/runtime.go`；新增 `runtime_rate_limits.go`、`runtime_rate_limits_test.go`。
**Consumes / Produces:** Task 2 Store → `func (r *Runtime) RateLimits() *ratelimit.Store`；不提供公开 Install。

- [ ] 在 Runtime 增加私有 `sync.Once` 及 Store 指针；公开 accessor 只懒建一次，可返回 nil 表示本 runtime 观测停用。
- [ ] `runtime_rate_limits.go` 实现 `RateLimits`，经包内 `func (r *Runtime) rateLimitsWith(create func() (*ratelimit.Store, error)) *ratelimit.Store` 执行 Once，便于注入失败工厂测试。
- [ ] 构造失败留 nil，不重试、不使 Runtime/Dispatcher 构造失败；accessor 不拿 `DecisionRW`，不更改发布和关闭流程。
- [ ] revision 由调用者完整传入 Target；Store 保留相同生命周期但不同 revision 键互不可见，无需发布回调或主动清表。
- [ ] `TestRateLimitRuntimeOnce`：并发 accessor 仅一次构造、同指针；已持 `DecisionRW` 时访问也能完成，无嵌套取锁。
- [ ] `TestRateLimitRuntimeInitFailure`：失败工厂调用一次，此后 nil，原有 Runtime.Load/发布仍可用。
- [ ] `TestRateLimitRuntimePublication`：用现有发布测试路径换 revision，Store 不重建，新 Target unknown，旧 Handle 不能填充新 Target。
- [ ] 运行：`go test -race ./internal/session -run '^TestRateLimitRuntime' -count=1`；期望 PASS。

## Task 4 — Dispatcher 被动采集与回归

**Files:** 修改 `internal/app/failover_dispatch.go`；新增 `rate_limit_observation.go`、`rate_limit_observation_test.go`。
**Consumes / Produces:** Task 3 accessor 与 Task 2 Store → 已有响应的被动记录；不新增 Dispatcher Store 副本或控制 API。

- [ ] 接入前与 LB agent 协调 `runtime.go`、`failover_dispatch.go`；本任务无需修改 `dispatch.go`，但其并行编辑仍须协调。
- [ ] 新 helper 签名为 `func (d *Dispatcher) prepareRateLimitObservation(target ratelimit.Target, req *http.Request) (*ratelimit.Store, ratelimit.Handle)`；nil Store/零 Handle 均安全忽略。
- [ ] helper 从 `d.runtime.RateLimits()` 取唯一 Store 并 Prepare，不重新解析凭据、不改请求或头。
- [ ] 仅 upstream protocol 为 OpenAI Chat/Responses 的既有 API-key 路径调用；Target 使用 `sel.ViewRevision`、`lease.Route.ProviderID`、`lease.Route.UpstreamModel`。
- [ ] 最终 req 组装完成后、RoundTrip 前 Prepare；在基线751行 RoundTrip 返回后，仅 `e==nil && resp!=nil` 时以 `d.now().UTC()` Parse/Observe。
- [ ] 采集在非2xx body 读取和成功 relay 前完成；不读/关/替换 body，不更改已有 Retry-After、健康、capacity、取消或失败分支。
- [ ] `TestRateLimitDispatchBeforeBody`：fake transport 返回普通/SSE及429头；body 首次 Read 和 relay 入口已能以本次 req 查询观测。
- [ ] `TestRateLimitDispatchFinalIdentity`：api/env/opencode 测试凭据及模板覆盖 Authorization、org/project 都按实际请求隔离；不额外 resolve。
- [ ] `TestRateLimitDispatchRevision`：在途旧请求晚返回后，新 revision 仍 unknown。
- [ ] `TestRateLimitDispatchNeutral`：transport error（含非nil resp）、nil resp、非法头/非官方 URL 均不改变既有结果及发送次数；初始化失败由 Task 3 的降级测试覆盖。
- [ ] `TestRateLimitDispatch429Unchanged`：断言429原 Retry-After、cooldown、fallback/发送次数与既有行为一致；不存在新增上游请求。
- [ ] 以上 app 测试复用现有 synthetic credential、临时状态及 fake transport；不联网、不读取真实用户凭据。
- [ ] 运行：`go test -race ./internal/app -run '^TestRateLimitDispatch' -count=1`；期望 PASS。

## Ordering / Verification / Handoff

- 默认按 Task 1 → 2 → 3 → 4 串行，降低协调成本；Task 2 依赖 Task 1，不宣称零前置独立。
- 若需并行，必须先固定 Task 1 的 types.go；之后 parser 与 store 可各自仅写所属文件，禁止并行改共享类型。
- Runtime/dispatcher 共享文件最后协调接入；LB agent 可继续其独立文件工作，本计划不增加其策略或 auth 工作。
- 完成实现后一次必要包回归：`go test ./internal/ratelimit ./internal/session ./internal/app -count=1`；期望全 PASS。
- 上述定向 race 命令覆盖新增 Store/生命周期/接入；失败先修复，不把长周期实测变成落地前置。
- 最终一次整体 review 只聚焦身份隔离、资源界限、并发/过期、流式时序及既有行为回归。
- 实施完成后报告实际命令结果、试用值及 LB 的最终请求证明限制；不要求用户再选择执行方式。
- **当前状态：仅计划；上述全部产品测试命令均 NOT_RUN。** 文档保存不代表实现、测试通过、调度接入或发布。
