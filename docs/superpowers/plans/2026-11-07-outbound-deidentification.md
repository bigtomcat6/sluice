# 出站去标识（切片 S1）Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让 Core 发往外部的每一个 HTTP 请求都不带任何“来自 ModelRouter”的信息：推理请求只带 OpenCode 给的 User-Agent，其余请求不带 User-Agent，所有 `X-ModelRouter-*` 都不出 router。

**Architecture:** 新增 `internal/outbound`，提供一个包装 `http.RoundTripper` 的出口：克隆请求、删 `X-ModelRouter-*`、按“已有值 > context 里的客户端值 > 置空”设 User-Agent。推理派发在 `DispatchRequest` 开头把入站 User-Agent 放进 context，出口在每次尝试时读出来。每个对外客户端在自己的包里、紧挨着建客户端处套上出口，测试注入的假传输层因此也经过它；一个守卫测试登记全部客户端构造点，防止以后漏套。

**Tech Stack:** Go 1.25.0，标准库 `net/http`、`net/http/httptest`；不新增依赖。

**Spec:** [2026-11-07-opencode-config-profiles-design.md](../specs/2026-11-07-opencode-config-profiles-design.md) 第 2 节、§10.1、§11、§12、§13 第 10–12 条。本计划只覆盖切片 S1；S2–S4 依赖路由策略第一期合并后的 main，到时另写计划。执行者必须同时读规格和本计划。

## Global Constraints

- 工作树 `$HOME/Git/How/How/ModelRouter/model-router-config-profiles`，分支 `feat/config-profiles`，基线 `origin/main` c9a0d053；不碰其他工作树。
- 所有对外 HTTP 请求：去掉名字以 `X-ModelRouter-` 开头的所有请求头（不分大小写）。
- User-Agent 只有两种来源：推理请求里客户端发给 router 的值；S2 才加的提供商自定义值。都没有时不发，必须显式置空（`Header["User-Agent"] = []string{""}`），绝不出现 `Go-http-client`。
- 客户端 User-Agent 有效条件：恰好一个值、1–256 字节、每个字节在 0x20–0x7E；无效或没有都当作没有，不拒绝请求。这个值不写进数据库、日志或控制接口。
- 删除 `upstream.UserAgent` 常量、OpenDesign 的 `clientHost` User-Agent、额度查询的 `ModelRouter/SubscriptionQuota`；不允许新写任何 ModelRouter 标识。
- OpenDesign 登录请求体 `host` = `os.Hostname()` 去掉首尾空白后的值，须 1–64 字节且全是 0x20–0x7E，否则 `localhost`（规格 §13 第 12 条，用户 2026-11-07 已确认用本机主机名）。
- 预设模板请求头（`route.Headers`）里的 `User-Agent` 和所有 `X-ModelRouter-*` 都不发。
- `configuredRoundTripper` 不改，仍返回 `*http.Transport`。
- 只连本机的客户端（控制接口、`run`、`stop`、`supervisor`）不在范围内。
- 不改 `PrepareRequest` 的签名、不改控制接口、不改数据库、不改配置格式。
- 不 push、不开 PR、不合并、不安装；本地按任务提交。

## Review Focus

1. **重定向后的第二跳**（模型发现同源 307、模型下载跳 CDN）：第二跳也不能带 User-Agent 或 `X-ModelRouter-*`。→ Task 5 的两个重定向测试逐跳断言。
2. **测试注入的假传输层绕过出口**（例如额度测试在 `New()` 之后直接替换 `client.Transport`）：这样的测试会在代码没套出口时照样通过。→ Task 3 改成 `newService(base)` 注入；Task 4 在 `httpClient()` 里套。
3. **HTTP/2 上游**（真实提供商基本都是 HTTPS + h2）：空 User-Agent 在 h2 上也必须不发。→ Task 1 的线上测试同时跑 HTTP/1.1 和 HTTP/2。
4. **客户端 User-Agent 带控制字符、非 ASCII、超长或多个值**：上游收不到 User-Agent，请求照常 200，不是 400。→ Task 1（边界）和 Task 2（派发）。
5. **故障转移的第二次尝试**：context 里的客户端 User-Agent 必须带到后面的尝试。→ Task 2 的故障转移测试。

---

### Task 1: 出口包装 `internal/outbound`

**Files:**
- Create: `internal/outbound/outbound.go`
- Create: `internal/outbound/outbound_test.go`
- Create: `internal/outbound/outboundtest/outboundtest.go`（非 `_test` 文件，供其他包的测试导入，仿照 `net/http/httptest`）

**Interfaces:**
- Produces:
  - `func Transport(base http.RoundTripper) http.RoundTripper`：`base == nil` 时用 `http.DefaultTransport`；`base` 已是本包的包装时原样返回。
  - `func WithClientUserAgent(ctx context.Context, h http.Header) context.Context`：只有 `h` 里的 User-Agent 有效（见 Global Constraints）时才把它放进 context，否则原样返回 `ctx`。
  - `func ClientUserAgent(ctx context.Context) string`：没有时返回 `""`。
  - `outboundtest.AssertNoRouterIdentity(t testing.TB, h http.Header)`：任一请求头名以 `x-modelrouter-` 开头（不分大小写），或任一名/值转小写后含 `modelrouter`、`local-llm-router`、`go-http-client`，就 `t.Errorf`。
  - `outboundtest.AssertBlankUserAgent(t testing.TB, h http.Header)`：`h["User-Agent"]` 不是恰好 `[]string{""}` 就 `t.Errorf`。给进程内假传输层用：它看到的是出口置空后的请求头，线上不发由本任务的线上测试证明。
  - 两个断言函数只用 `t.Errorf`，不用 `Fatal`：额度查询等会在别的 goroutine 里调用假传输层。

- [ ] **Step 1: 写失败的测试**（`outbound_test.go`）

  线上测试用一个辅助函数起服务器：`proto` 为 1 时 `httptest.NewServer`；为 2 时 `httptest.NewUnstartedServer` + `srv.EnableHTTP2 = true` + `srv.StartTLS()`。客户端统一是 `&http.Client{Transport: Transport(srv.Client().Transport)}`。handler 记录 `r.Header.Values("User-Agent")`、全部请求头名和 `r.ProtoMajor`。

  ```go
  func TestTransportSuppressesUserAgentOnWire(t *testing.T)        // proto 1、2 各一次：没设 UA → 服务器收到的 Values("User-Agent") 为空，ProtoMajor == proto
  func TestTransportSendsClientUserAgentOnWire(t *testing.T)       // ctx := WithClientUserAgent(ctx, {"User-Agent": {"opencode/2.2.5 ai-sdk/3"}}) → proto 1、2 都收到恰好 ["opencode/2.2.5 ai-sdk/3"]
  func TestTransportKeepsExplicitUserAgent(t *testing.T)           // 请求头已有 "custom/1"，ctx 里另有客户端值 → 收到 ["custom/1"]
  func TestTransportStripsModelRouterHeaders(t *testing.T)         // 直接写 map：X-ModelRouter-Client、x-modelrouter-profile、X-MODELROUTER-ANY 都收不到；X-Opencode-Session 原样收到
  func TestTransportCanonicalizesUserAgentKey(t *testing.T)        // 直接写 map {"user-agent": {"x/1"}} → 收到恰好 ["x/1"]，没有 Go-http-client
  func TestTransportFollowsRedirectWithoutIdentity(t *testing.T)   // /a 302 到 /b，ctx 没有客户端值 → 两跳都收不到 UA
  func TestTransportDoesNotMutateRequest(t *testing.T)             // 用假 RoundTripper：调用后原请求仍有 X-ModelRouter-Client、仍没有 User-Agent 键；假 RoundTripper 收到的指针 != 原请求
  func TestTransportIsIdempotent(t *testing.T)                     // w := Transport(fake); Transport(w) == w；Transport(nil) != nil
  func TestWithClientUserAgentValidation(t *testing.T)
  ```

  `TestWithClientUserAgentValidation` 的表：

  | 入站 User-Agent | `ClientUserAgent` 结果 |
  |---|---|
  | `{"a"}` | `"a"` |
  | `{strings.Repeat("a", 256)}` | 原值 |
  | 没有这个键 | `""` |
  | `{""}` | `""` |
  | `{strings.Repeat("a", 257)}` | `""` |
  | `{"a\tb"}`、`{"a\x7f"}`、`{"opencode ü"}` | `""` |
  | `{"a", "b"}` | `""` |

  `outboundtest` 两个函数各写一个小测试，用一个只记录 `Errorf` 的假 `testing.TB`（嵌入 `testing.TB`、重写 `Errorf` 和 `Helper`）证明：含 `X-Modelrouter-Profile` 头、值含 `Go-http-client/1.1`、值含 `local-llm-router/0.1` 各报一次；干净的请求头不报；`AssertBlankUserAgent` 对 `nil`、`{"x"}`、`{"", ""}` 报，对 `{""}` 不报。

- [ ] **Step 2: 运行，确认失败**

  Run: `go test ./internal/outbound/... -count=1`
  Expected: 编译失败，`undefined: Transport` 等。

- [ ] **Step 3: 实现**

  - 包装是未导出的 `type transport struct{ base http.RoundTripper }`。`RoundTrip` 先 `req.Clone(req.Context())`，只改克隆。
  - 遍历克隆的请求头：名字前 14 个字符和 `X-ModelRouter-` 不分大小写相等就删；名字和 `User-Agent` 不分大小写相等但不是规范写法的，值并入 `User-Agent` 后删掉原键（Go 只认规范键，否则会补默认值）。
  - 之后没有 `User-Agent` 键时：`ClientUserAgent(ctx)` 非空就设它，否则设 `[]string{""}`。
  - context key 用未导出的空结构体类型。

- [ ] **Step 4: 运行，确认通过**

  Run: `go test ./internal/outbound/... -count=1 -race`
  Expected: PASS

- [ ] **Step 5: 提交**（规格和本计划一起入库，S1 的 PR 要带规格）

  ```bash
  git add internal/outbound docs/superpowers/specs/2026-11-07-opencode-config-profiles-design.md docs/superpowers/plans/2026-11-07-outbound-deidentification.md
  git commit -m "feat(outbound): add identity-free outbound transport"
  ```

### Task 2: 推理请求（派发、故障转移、`doctor`）

**Files:**
- Modify: `internal/upstream/profile.go:4`（删 `UserAgent` 常量）
- Modify: `internal/upstream/assemble.go:254-259`
- Modify: `internal/upstream/assemble_test.go:153-177`
- Modify: `internal/app/dispatch.go:117`、`internal/app/dispatch.go:135-136`
- Modify: `internal/app/doctor.go:237`
- Modify: `internal/app/cli_test.go`（`TestDoctorLiveProbesEachTargetOnce`）
- Create: `internal/app/outbound_identity_test.go`

**Interfaces:**
- Consumes: `outbound.Transport`、`outbound.WithClientUserAgent`、`outboundtest.AssertNoRouterIdentity`、`outboundtest.AssertBlankUserAgent`（Task 1）。
- Produces: `PrepareRequest` 返回的请求头不再有 `User-Agent` 键；S2 要设提供商自定义 User-Agent 时就在这里 `Set`，出口会保留它。

- [ ] **Step 1: 写失败的测试**（`internal/upstream`）

  - 新增 `TestPrepareRequestCarriesNoRouterIdentity`：`route.Headers` = `{"User-Agent": "custom", "x-modelrouter-profile": "oss", "X-ModelRouter-Client": "opencode", "X-Test": "config"}`。断言 `prepared.Header` 没有 `User-Agent` 键（`_, ok := h["User-Agent"]; ok == false`），没有任何不分大小写以 `x-modelrouter-` 开头的键，`X-Test` 为 `config`。
  - 改现有测试（153–177 行）：期望表里去掉 `"User-Agent"` 一项；177 行 `plain.Header.Get("User-Agent") != UserAgent` 改为“`plain.Header` 里有 `User-Agent` 键就失败”。168 行“模板不被修改”的断言保留。

- [ ] **Step 2: 运行，确认失败**

  Run: `go test ./internal/upstream -run 'TestPrepareRequest' -count=1`
  Expected: FAIL，请求头里有 `User-Agent: local-llm-router/0.1`。

- [ ] **Step 3: 实现**

  删掉 `header.Set("User-Agent", UserAgent)` 和 `UserAgent` 常量；模板循环跳过条件改为：名字和 `User-Agent` 不分大小写相等，或名字以 `X-ModelRouter-` 开头（不分大小写）。

- [ ] **Step 4: 运行，确认通过**

  Run: `go test ./internal/upstream -count=1`
  Expected: PASS

- [ ] **Step 5: 写失败的测试**（`internal/app/outbound_identity_test.go`）

  ```go
  func TestDispatchForwardsClientUserAgent(t *testing.T)
  // hotHarnessRT(t, seams{roundTrip: roundTripFunc(记录 r.Header 后返回 hotResponse(200, hotOK))})
  // d.DispatchRequest(ctx, w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}, "User-Agent": {"opencode/2.2.5"}}, hotBody)
  // 断言：err == nil、w.Code == 200、记录到的 h["User-Agent"] == []string{"opencode/2.2.5"}、AssertNoRouterIdentity(h)

  func TestDispatchDropsInvalidClientUserAgent(t *testing.T)
  // 子测试：{"opencode\x01"}、{strings.Repeat("a", 257)}、{"opencode ü"}、{"a", "b"}、不带
  // 断言：w.Code == 200、AssertBlankUserAgent(h)、AssertNoRouterIdentity(h)

  func TestFailoverAttemptsShareClientUserAgent(t *testing.T)
  // failoverDispatcher(t, true, rt)，rt 第一次回 hotResponse(429, `{"error":"x"}`)，第二次回 hotResponse(200, hotOK)
  // 直接调 d.DispatchRequest，请求体同 failoverDispatch，请求头 {"X-Session-Id": {"synthetic-failover-session"}, "User-Agent": {"opencode/2.2.5"}}
  // 断言：调用 2 次，两次的 h["User-Agent"] 都是 []string{"opencode/2.2.5"}，两次都 AssertNoRouterIdentity
  ```

  `TestDoctorLiveProbesEachTargetOnce`：在现有的逐请求循环里，对 `rt.request(i).Header` 加 `AssertBlankUserAgent` 和 `AssertNoRouterIdentity`。

- [ ] **Step 6: 运行，确认失败**

  Run: `go test ./internal/app -run 'TestDispatchForwardsClientUserAgent|TestDispatchDropsInvalidClientUserAgent|TestFailoverAttemptsShareClientUserAgent|TestDoctorLiveProbesEachTargetOnce' -count=1`
  Expected: FAIL，假上游收不到客户端 User-Agent，且请求头里没有置空的 User-Agent 键。

- [ ] **Step 7: 实现**

  - `dispatch.go:117`：`roundTrip: outbound.Transport(configuredRoundTripper(roundTrip))`。
  - `DispatchRequest` 的第一条语句：`ctx = outbound.WithClientUserAgent(ctx, header)`（在 `privacyService` 判断之前，这样此后派生的所有 context 都带着它）。
  - `doctor.go:237`：`Transport: outbound.Transport(transport)`。

- [ ] **Step 8: 运行，确认通过**

  Run: `go test ./internal/app ./internal/upstream -count=1`
  Expected: PASS；如果 `internal/app` 里有别的测试断言过 `local-llm-router/0.1`，按新规则改，不要恢复常量。

- [ ] **Step 9: 提交**

  ```bash
  git add internal/upstream internal/app/dispatch.go internal/app/doctor.go internal/app/cli_test.go internal/app/outbound_identity_test.go
  git commit -m "feat(upstream): forward only the client user agent on inference"
  ```

### Task 3: 额度查询

**Files:**
- Modify: `internal/quota/service.go:60-65`、`internal/quota/service.go:290`
- Modify: `internal/quota/service_test.go:32`、`internal/quota/service_test.go:51`

**Interfaces:**
- Consumes: `outbound.Transport`、`outboundtest.*`（Task 1）。
- Produces: `func newService(base http.RoundTripper) *Service`（未导出，`base` 为 `nil` 时用默认传输层）；`func New() *Service` 签名不变，等于 `newService(nil)`。

- [ ] **Step 1: 写失败的测试**

  - `serviceWith` 改为 `return newService(f)`，让测试的假传输层经过出口。
  - 51 行去掉 `r.Header.Get("User-Agent") == ""` 条件，在该回调里加 `AssertBlankUserAgent(t, r.Header)` 和 `AssertNoRouterIdentity(t, r.Header)`。
  - 新增 `TestQuotaRequestsCarryNoRouterIdentity`：对 `https://opencode.ai/zen/go/v1` 和 `https://api.commandcode.ai/provider/v1` 两个提供商（用现有 `provider(t, base)`；CommandCode 的回复照 `TestCommandCodeNoPlanPartialAndUnknown` 的 plan 用例），记录每个请求的请求头。断言：至少记录到 1 个请求，每个都通过两个断言。

- [ ] **Step 2: 运行，确认失败**

  Run: `go test ./internal/quota -count=1`
  Expected: 编译失败（`undefined: newService`）。

- [ ] **Step 3: 实现**

  `newService` 里 `client.Transport = outbound.Transport(base)`，`Timeout` 和 `CheckRedirect` 不变；删掉 290 行设 User-Agent 的语句。

- [ ] **Step 4: 运行，确认通过**

  Run: `go test ./internal/quota -count=1 -race`
  Expected: PASS

- [ ] **Step 5: 提交**

  ```bash
  git add internal/quota
  git commit -m "fix(quota): stop identifying ModelRouter in quota requests"
  ```

### Task 4: OpenDesign 管理接口

**Files:**
- Modify: `internal/opendesign/client.go`（删 `clientHost`、`Client.userAgent`、`sanitizeUserAgentVersion`；改 `NewClient`、`httpClient`、`newRequest`）
- Modify: `internal/opendesign/client_auth.go:50`
- Modify: `internal/opendesign/client_test.go`（`testClient`、`requireUserAgent` 及其 7 处调用、`TestClientStart`）
- Modify: `internal/opendesign/client_transport_test.go:62,87,102`
- Modify: `internal/app/serve.go:516`
- Modify: `internal/app/quota_auth_control_test.go:377,582,619,742,873,948,1054`

**Interfaces:**
- Consumes: `outbound.Transport`、`outboundtest.*`（Task 1）。
- Produces:
  - `func NewClient() *Client`（去掉 `version` 参数）。
  - `func deviceHost() string`，读包级变量 `var hostname = os.Hostname`（测试替换用）。

- [ ] **Step 1: 写失败的测试**

  - `requireUserAgent` 改名为 `requireNoRouterIdentity(t, r)`，内容是对 `r.Header` 调用两个 `outboundtest` 断言；7 处调用一起改。
  - `TestClientStart`：开头替换 `hostname = func() (string, error) { return "synthetic-host.local", nil }`，`t.Cleanup` 里还原；把 `body["host"] != "ModelRouter"` 改成 `!= "synthetic-host.local"`。
  - 新增 `TestDeviceHost`：

    | `hostname` 返回 | `deviceHost()` |
    |---|---|
    | `" mac.local "`, nil | `"mac.local"` |
    | 64 个 `a`, nil | 原值 |
    | 65 个 `a`, nil | `"localhost"` |
    | `"mäc"`, nil | `"localhost"` |
    | `""`, nil | `"localhost"` |
    | `"x"`, `errors.New("x")` | `"localhost"` |

  - 所有 `NewClient("…")` 改成 `NewClient()`（包内测试和 `internal/app` 的 7 处、`serve.go:516`）。

- [ ] **Step 2: 运行，确认失败**

  Run: `go test ./internal/opendesign -count=1`
  Expected: 编译失败（`NewClient` 参数个数、`undefined: hostname`）。

- [ ] **Step 3: 实现**

  - `NewClient()` 返回 `&Client{transport: controlTransport()}`。
  - `httpClient()` 里 `Transport: outbound.Transport(c.transport)`：在这里套而不是在 `NewClient` 里套，测试替换 `c.transport` 后照样经过出口；`c.transport` 本身仍是 `controlTransport()` 的 `*http.Transport`，`client_transport_test.go` 的拨号测试不受影响。
  - `newRequest` 删掉设 User-Agent 的语句。
  - `Start` 里 `Host: deviceHost()`；`deviceHost` 按 Global Constraints 的规则实现。

- [ ] **Step 4: 运行，确认通过**

  Run: `go test ./internal/opendesign ./internal/app -count=1`
  Expected: PASS

- [ ] **Step 5: 提交**

  ```bash
  git add internal/opendesign internal/app/serve.go internal/app/quota_auth_control_test.go
  git commit -m "fix(opendesign): drop ModelRouter identity from control requests"
  ```

### Task 5: 模型发现和脱敏模型下载

**Files:**
- Modify: `internal/modelcatalog/service.go:108`
- Modify: `internal/modelcatalog/service_test.go`（`TestCatalogSameHostRedirectFollowed`，26 行起）
- Modify: `internal/privacy/pii/fetch.go:105-108`
- Modify: `internal/privacy/pii/fetch_test.go:335`、`internal/privacy/pii/fetch_test.go:412`

**Interfaces:**
- Consumes: `outbound.Transport`、`outboundtest.*`（Task 1）。

- [ ] **Step 1: 写失败的测试**

  - `TestCatalogSameHostRedirectFollowed`：在它的 `roundTripFunc` 里，对每一跳的 `r.Header` 加两个 `outboundtest` 断言（这个回调对重定向前后两跳都会被调用）。
  - `fetch_test.go:335` 和 `:412` 的允许请求头集合里删掉 `User-Agent`。这两处检查的是 TLS 假服务器真实收到的请求头（412 行在 `TestPIIDownloadFollowsSafeRedirects` 里，覆盖重定向后的一跳），删掉后，线上出现 User-Agent 就会失败。

- [ ] **Step 2: 运行，确认失败**

  Run: `go test ./internal/modelcatalog ./internal/privacy/pii -count=1`
  Expected: FAIL；模型发现的假传输层没收到置空的 User-Agent，下载测试的服务器收到了 `Go-http-client/1.1`。

- [ ] **Step 3: 实现**

  - `service.go:108`：`d.Transport = outbound.Transport(boundedCatalogTransport(d.Transport))`。顺序不能反：`boundedCatalogTransport` 只对 `*http.Transport` 关掉连接复用，`TestCatalogClientKeepsBothHTTPVersions` 守着这一点。
  - `fetch.go` 的 `downloadClient()`：`Transport: outbound.Transport(transport)`（`transport` 为 `nil` 时出口会用默认传输层）。`checkArtifactRedirect` 不改：它清空下一跳的请求头，之后出口再置空 User-Agent。

- [ ] **Step 4: 运行，确认通过**

  Run: `go test ./internal/modelcatalog ./internal/privacy/pii -count=1`
  Expected: PASS

- [ ] **Step 5: 提交**

  ```bash
  git add internal/modelcatalog internal/privacy/pii
  git commit -m "fix(catalog): route discovery and model downloads through the outbound transport"
  ```

### Task 6: 守卫测试、AGENTS.md 和整体验证

**Files:**
- Create: `internal/outbound/inventory_test.go`
- Modify: `AGENTS.md`（“Architecture and contracts” 末尾加一条）

**Interfaces:**
- Consumes: Task 1–5 完成后的源码树。

- [ ] **Step 1: 写守卫测试 `TestOutboundClientInventory`**

  - 从 `../..`（仓库根）遍历 `internal` 和 `cmd` 下的非 `_test.go` 文件，用正则 `http\.Client\{|http\.Transport\{|http\.DefaultTransport|http\.DefaultClient|http\.(Get|Post|Head|PostForm)\(` 统计每个文件的命中次数。
  - 和一张审过的清单逐项比较：多出没登记的文件、登记了但没命中的文件、次数不同，都 `t.Errorf`，消息里写文件名、实际次数和“新增对外客户端须套 outbound.Transport 后再登记”。
  - 清单每项是 `{count int; kind string}`；`kind` 为 `"outbound"` 的文件，内容必须包含 `outbound.Transport(`，否则失败。
  - 预期清单（Task 1–5 完成后的状态；执行时用 Step 2 的命令核对，次数对不上要先查原因，不能直接改数字）：

    | 文件 | 次数 | kind | 说明 |
    |---|---|---|---|
    | `internal/outbound/outbound.go` | 1 | `wrapper` | `nil` 时的默认传输层 |
    | `internal/app/dispatch.go` | 1 | `outbound` | 推理派发 |
    | `internal/app/doctor.go` | 2 | `outbound` | `doctor --live` |
    | `internal/app/run.go` | 3 | `base` | 两处给 `doctor` 的基础传输层（在 `doctor.go` 里套）；一处本机快照客户端 |
    | `internal/app/serve.go` | 1 | `base` | 模型发现的基础传输层（在 `modelcatalog.NewService` 里套） |
    | `internal/app/control_client.go` | 1 | `local` | 本机控制接口 |
    | `internal/app/stop.go` | 1 | `local` | 本机控制接口 |
    | `internal/modelcatalog/service.go` | 2 | `outbound` | 模型发现 |
    | `internal/quota/service.go` | 1 | `outbound` | 额度查询 |
    | `internal/opendesign/client.go` | 3 | `outbound` | OpenDesign |
    | `internal/privacy/pii/fetch.go` | 1 | `outbound` | 脱敏模型下载 |
    | `internal/supervisor/core_client.go` | 2 | `local` | supervisor 连本机 Core |
    | `internal/supervisor/engine.go` | 2 | `local` | supervisor 连本机 Core |

- [ ] **Step 2: 核对并运行**

  Run: `grep -rcE 'http\.Client\{|http\.Transport\{|http\.DefaultTransport|http\.DefaultClient|http\.(Get|Post|Head|PostForm)\(' internal cmd --include='*.go' | grep -v '_test.go' | grep -v ':0$'`
  Expected: 和上表一致（`grep -c` 按行计数，同一行两次命中时以测试的正则计数为准）。

  Run: `go test ./internal/outbound/... -count=1`
  Expected: PASS。再临时把 `internal/quota/service.go` 的 `outbound.Transport(base)` 改回 `base` 跑一次，应 FAIL 并点名该文件；随即还原。

- [ ] **Step 3: 改 AGENTS.md**

  在 “Architecture and contracts” 列表末尾加：

  ```markdown
  - Every external HTTP client goes through `outbound.Transport`: it never sends
    `X-ModelRouter-*`, and `User-Agent` comes only from the inbound client (inference)
    or, later, a provider's custom value; otherwise it is sent blank. Never hard-code
    a ModelRouter identity in headers or bodies. `TestOutboundClientInventory` must
    list every client construction.
  ```

- [ ] **Step 4: 全量验证**

  Run: `go test ./... -count=1`
  Expected: 除已知基线失败（`internal/supervisor`、`lifecycle_probe`）外全部 PASS；基线失败要在 c9a0d053 上同样复现才算基线，结果原样报告。

  Run: `go run ./scripts/verify fast`
  Expected: PASS（或只有上面同样的基线失败）。

  Run: `go run ./scripts/verify race`
  Expected: 同上。

  Run: `git grep -nE 'local-llm-router/0\.1|ModelRouter/SubscriptionQuota|clientHost' -- '*.go'`
  Expected: 没有输出。

- [ ] **Step 5: 提交**

  ```bash
  git add internal/outbound/inventory_test.go AGENTS.md
  git commit -m "test(outbound): guard every external HTTP client"
  ```

## 不在本计划内

- 规格 §10.5 第 3、4 条真实验收：router-lab 里看推理请求的 User-Agent 和 OpenCode 发来的一致；真实 App 里 OpenDesign、CommandCode 额度查询在不带 User-Agent 时仍正常。需要用户执行或授权。
- 推送、开 PR（S1 单独一个 PR，含规格，压缩合并）。
