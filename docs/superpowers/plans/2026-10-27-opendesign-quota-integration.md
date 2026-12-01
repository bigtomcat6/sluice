# OpenDesign Login, Quota and Wallet Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在提供商详情完成 OpenDesign 设备登录、确认额度账户、查看套餐窗口和独立钱包、刷新及移除本地绑定。

**Architecture:** `internal/opendesign` 管理控制面协议、登录状态和私有绑定；`internal/quota` 复用有界缓存和并发预算。Core control API 经 Rust 受限传输连接 Vue；路由和推理凭据不因额度功能改变。

**Tech Stack:** Go 1.25 标准库（含 `math/big`）、现有 Vue 3/TypeScript/Bun、Tauri 2/Rust；不新增依赖。

**Spec:** [已确认设计](../specs/2026-10-27-opendesign-quota-integration-design.md)。执行者先读设计及本计划，再读 [研究记录](../../opendesign-quota-research.md)第3–5、11–12节。

状态（2026-10-29）：七项产品实现及原始离线验证已完成；本清单保留最初的执行步骤，不代表当前待办。可选账户 ID 兼容性和 Go 连接选择问题已修复；原生 GUI 新设备授权、确认绑定、额度/钱包、Core 与 GUI 重启恢复、本地解绑及解绑后重启均已跑通。早期超时与验收限制见[最新原生验收记录](../../evidence/2026-10-29-opendesign-native-acceptance.md)，原始实现见[历史记录](../../evidence/2026-10-27-opendesign-quota-integration.md)。

## Global Constraints

- 只编辑 `$HOME/Git/How/How/ModelRouter/model-router-subscription-quotas`，分支 `feat/subscription-quotas`；保留已有 OpenCode/CommandCode 未提交实现和其他工作树。
- 只识别 `https://amr-link.open-design.ai/v1`（允许尾斜线和显式443端口）；控制面固定 `https://amr-api.open-design.ai`。
- 产品登录由用户在界面主动发起，批准后再明确确认绑定；自动测试使用合成 Key。此前探测 Key 不读取、复制、导入或用于开发验收。
- Core 独占 controlKey、deviceSecret、设备内部ID和权威账户/工作区/成员标识；runtimeKey 不保存，不替换推理凭据。
- `quota-accounts.json` 文件版本1，128 KiB、最多256条绑定；Unix为0600，Windows沿用现有DACL策略；不修复不安全权限，不跟随符号链接。
- 每个提供商最多一个有效 attempt，整个 Core 最多4个；过期取服务端期限和本地15分钟上限的较早者；轮询至少2秒且不快于服务端要求。
- Core单次外部请求上限8秒，同一control操作的连续外部请求共享8秒deadline（含批准后的目录读取）；Rust采用10秒边界，网络操作不持有路由锁或登录管理锁。
- 登录控制body上限4 KiB、响应上限64 KiB；上游正文上限128 KiB；严格UTF-8/重复键/类型校验，不跟随重定向、不携带Cookie。
- 缓存60秒、手动刷新至少间隔5秒；所有额度读取共享四个提供商的并发上限；窗口最多32个，超出拒绝，不截断。
- 不新增数据库迁移，不向 `router.json` 插入控制 Key，不修改冻结v2 TUI；现有两家JSON输出保持不变。
- 不调用模型，不加入按额度切换路由、充值/购买、团队管理或远端撤销；不安装第三方插件/CLI，不读取其他应用凭据。
- 本计划不授权提交、推送、PR、安装或发布。每任务记录 RED/GREEN 和变更范围，不自动执行 Git commit。

## Review Focus

1. 确认绑定已落盘但响应丢失：重新读取状态恢复已绑定状态，不再次覆盖新账户。归属任务3、5、7。
2. 已绑定账户发起重新登录后取消：原绑定和原额度仍可用；新批准不能覆盖它。归属任务3、7。
3. 上游重排窗口或两个策略使用同一时长：窗口身份稳定、逐个保留，不按数组位置覆盖。归属任务4、6。
4. 钱包只有极小小数、credits超过安全整数或计数未知：保留精度，未知与零分开。归属任务4、6、7。
5. env/OpenCode引用名称不变但内容轮换，或无关配置revision变化：前者拒绝旧绑定；后者保留持久绑定但拒绝旧attempt确认。归属任务3、5。

## 文件职责与依赖

| 任务 | 主要文件 | 单一职责 | 依赖 |
| --- | --- | --- | --- |
| 1 | `internal/opendesign/{types,client,client_auth,client_billing}.go` | 上游协议和公开状态投影 | 无 |
| 2 | `internal/opendesign/{store,store_atomic}.go` | 私有绑定文件和提交结果 | 1 |
| 3 | `internal/opendesign/{manager,manager_auth}.go` | attempt、确认、取消和绑定代际 | 1、2 |
| 4 | `internal/opendesign/quota.go`、`internal/quota/{types,service}.go` | 归一化、精度和共享缓存 | 1、3 |
| 5 | `internal/{control,app}/quota_auth*.go` | API边界、当前身份和配置协调 | 3、4 |
| 6 | Rust `quota_auth.rs`、TS `quota-auth-client.ts` | 受限IPC、浏览器打开和解码 | 4、5 |
| 7 | `useOpenDesignAuth.ts`、`OpenDesignQuotaAuth.vue` | 登录到解绑的完整用户流程 | 5、6 |

包依赖固定为 `opendesign → quota → configured/credentials`、`control → opendesign/quota`、`app → control/opendesign/quota`；`quota` 不导入 `opendesign`。现有两家 reader 保留。下面声明的新类型均在所属任务文件内定义；测试夹具只包装临时文件、可控时钟和假HTTP响应，不复制生产解析/状态机。

### Task 1: 有界控制面客户端与公开投影

**Files:** Create `internal/opendesign/types.go`, `client.go`, `client_auth.go`, `client_billing.go`; Test `internal/opendesign/client_test.go`。

**Interfaces:**
- Produces `CanonicalBase(raw string) (string, bool)`；`NewClient(version string) *Client`，version只用于ModelRouter User-Agent，协议cliVersion固定兼容值0.1.4。生产固定 origin，测试只在包内替换 `http.RoundTripper`，无可配置生产origin。
- `Client.Start(ctx context.Context) (DeviceGrant, error)`；`Client.Poll(ctx context.Context, grant DeviceGrant) (TokenResult, error)`；`Client.CurrentWorkspace(ctx context.Context, controlKey string) (Workspace, error)`；`Client.ReadBilling(ctx context.Context, binding Binding) BillingResult`。
- Core-only 类型：`Identity{Provider, BaseURL, ConfigRevision string; InferenceDigest [32]byte}`；`DeviceGrant{DeviceID, DeviceSecret, UserCode, ActivationURL string; ExpiresAt time.Time; PollAfterSeconds int}`；`TokenResult{Status, ControlKey string}`；`Workspace{UserID, WorkspaceID, MemberID, AccountLabel, WorkspaceLabel string}`；`Binding{Identity Identity; ControlKey string; Workspace Workspace; Revision string}`。秘密类型不实现序列化/字符串打印接口。
- `BillingResult` 分别保存 `Preflight`、`Wallet`、`Summary` 的已解析可选值、各自成功时间和固定错误码；窗口原生计数字符串、钱包十进制字符串不转 float。
- Public-only `AuthState` 的JSON字段固定为 `provider, config_revision, status, binding_revision, account_label, workspace_label, attempt, error_code, warnings`。`attempt` 可空；其字段为 `id, user_code, activation_url, expires_at, poll_after_seconds, account_label, workspace_label`。顶层标签属于原绑定，attempt标签属于待确认账户，二者不混用。status只取 `none/pending/awaiting_binding/bound/expired/error`。
- 固定错误 `Error{Code string}`，仅代码可进入公开响应；`ValidateActivationURL(raw, deviceID, userCode string) (string, error)`。

- [ ] **Step 1: 写客户端 RED 测试。** 每个下列测试包含这些断言：
  ```text
  TestCanonicalBase: canonical("https://amr-link.open-design.ai:443/v1/") == "https://amr-link.open-design.ai/v1"; http/custom/query/userinfo/encoded-path => false
  TestClientStart: HTTP201; body.cliVersion == "0.1.4"; body.host == "ModelRouter"; body.profile == "prod"; Authorization absent
  TestClientPoll: pending -> approved; only controlKey retained; runtimeKey/user secrets absent from AuthState JSON
  TestClientPollStates: pending/denied/rejected/canceled/expired and HTTP401/403/404/429 map to explicit safe states/codes; unknown status/bad JSON never grants approval
  TestClientBillingScope: URL workspace == header workspace == bound workspace; workspace/member conflict => "identity_mismatch"
  TestClientBounds: redirect/invalidUTF8/duplicate keys/body129KiB => fixed error; no redirected request
  TestClientActivationURL: exact official path and matching two query values accepted; extra/duplicate query, fragment, userinfo, port444, foreign origin rejected
  TestClientTimeout: queue/network share deadline <= 8s; no Cookie; UA identifies ModelRouter
  ```
- [ ] **Step 2: 运行** `GOCACHE=/tmp/modelrouter-quota-go-cache go test ./internal/opendesign -run 'Test(CanonicalBase|Client)' -count=1`。预期 RED：新包/接口未定义，或上述行为断言失败。
- [ ] **Step 3: 实现上述签名。** 设备请求走已验证 `/api/v1/cli/device-authorizations` 和 `/{escaped-deviceId}/token`；读目录、工作区 preflight/wallet、账户summary固定路径。所有响应先有界读取及 `jsonstrict.CheckNoDuplicateKeys` 再解析；必要身份字段严格匹配。状态码、未知协议和类型错误映射固定码，绝不回传原文；summary不作为工作区身份或钱包来源。一次批准后目录请求失败时保留内存中的controlKey供重试目录，不再次兑换token。账户标签采用脱敏显示名/掩码，不发原始email或权威ID。
- [ ] **Step 4: 重跑 Step 2。** 预期全部 PASS；请求记录证明没有模型请求、Cookie、任意origin或未声明端点。

### Task 2: 私有绑定存储与原子提交

**Files:** Create `internal/opendesign/store.go`, `store_atomic.go`; Test `store_test.go`, `store_atomic_test.go`, `store_unix_test.go`, `store_windows_test.go`（均在 `internal/opendesign/`，平台测试加build tag）。

**Interfaces:**
- Consumes `Binding`；复用 `platform.ReadPrivateFile(path,maxBytes)`、`EnsurePrivateDir(path)`、`CreatePrivateTemp(dir,pattern)`，参考 `internal/credentials/accounts.go` 的提交点语义，不调用其仅测试用的兼容writer。
- Produces `ReadBindings(path string) ([]Binding,error)`；`WriteBindings(ctx context.Context,path string,bindings []Binding) (CommitResult,error)`；`CommitResult{Committed bool; Warnings []string}`。
- 磁盘为 `{ "version": 1, "bindings": [...] }`，字段严格白名单、provider唯一；保存摘要为64位小写hex，绑定版本为随机32位小写hex。`Identity.ConfigRevision`不作为持久绑定有效性条件，不写入文件；其余Core-only身份与控制Key按设计持久化。未找到文件返回空数组。

- [ ] **Step 1: 写存储 RED 测试。**
  ```text
  TestStoreRoundTrip: version == 1; missing => len==0; all private binding fields round-trip; runtimeKey absent
  TestStoreBounds: 257 bindings / 128KiB+1 / duplicate provider / unknown field / duplicate key / unsupported version => error, old bytes unchanged
  TestStorePrivate: unsafe permission / symlink / FIFO-or-reparse replacement => error; source not chmod/repaired; no blocked read
  TestStoreAtomic: injected write/sync/close/rename failure => !Committed && old bytes unchanged && no temp residue
  TestStoreDirectorySync: rename succeeds, dir sync fails => Committed && warnings==["quota_accounts_directory_sync_failed"] && new bytes readable
  TestStoreCancel: canceled before rename => !Committed; cancellation after rename never reports unchanged old file
  ```
- [ ] **Step 2: 运行** `GOCACHE=/tmp/modelrouter-quota-go-cache go test ./internal/opendesign -run TestStore -count=1`。预期 RED：接口未定义或边界断言失败。
- [ ] **Step 3: 实现读写与窄故障注入点。** 在已验证的私有state目录内创建 `.quota-accounts-*.tmp`，顺序为write→file sync→close→检查替换目标→rename→directory sync；rename是提交点。写前校验序列化后大小和条数，不因覆盖而修复已有不安全文件；验证持有的文件描述符/目标身份，拒绝替换竞态。错误对外只投影固定码。Windows目录同步能力按已有平台行为给出提交后警告，不能把交叉编译标为Windows权限验收。
- [ ] **Step 4: 重跑 Step 2，并运行** `GOCACHE=/tmp/modelrouter-quota-go-cache go test ./internal/platform ./internal/opendesign -count=1`。预期当前平台 PASS；Windows专属测试记录为待Windows运行，另作交叉编译检查。

### Task 3: 登录、确认和解绑状态机

**Files:** Create `internal/opendesign/manager.go`, `manager_auth.go`; Test `manager_test.go`, `manager_race_test.go`。

**Interfaces:**
- Consumes `Client`、存储函数和 `Identity`；`ManagerDeps{Client *Client; StateDir string; Now func() time.Time; Invalidate func(provider string)}`，测试以包内窄seam控制write和随机ID。
- Produces `NewManager(deps ManagerDeps) (*Manager,error)`；`Status(ctx context.Context,id Identity) (AuthState,error)`；`Start(ctx context.Context,id Identity) (AuthState,error)`；`Poll/Confirm/Cancel(ctx context.Context,id Identity,attemptID string) (AuthState,error)`；`Remove(ctx context.Context,id Identity,bindingRevision string) (AuthState,error)`；`Binding(ctx context.Context,id Identity) (Binding,error)`；`InvalidateBindings(ctx context.Context,providers []string) (CommitResult,error)`；`Close()`。`Poll/Confirm/Cancel`是三个具有同一参数/返回类型的独立方法。
- Manager只接收Core身份，不导入control/session。app协调器负责在持久确认、配置修改和读取绑定时提供已核验身份及串行提交边界（任务5）。持久确认不接受GUI传入的账户、工作区或Key。

- [ ] **Step 1: 写状态机 RED 测试。**
  ```text
  TestManagerFlow: none -> pending -> awaiting_binding; file absent until Confirm; then bound with nonempty new revision
  TestManagerPollSingleflight: 8 concurrent polls => tokenExchanges==1; directory failure retry => tokenExchanges still 1
  TestManagerLimits: fifth active provider => "authorization_busy"; new attempt for same provider replaces old; effective expiry==min(server,now+15m); poll >= max(2,server interval)
  TestManagerTerminal: denied/expired/401/403 stop; 429/network do not spin or extend TTL; fake clock at expiry releases active slot
  TestManagerCancelThenGrant: cancel wins before late approved response => no new binding or file write
  TestManagerReauthCancel: old binding A -> start B -> cancel B => binding A unchanged; late B cannot overwrite A
  TestManagerStaleIdentity: old revision confirmation / changed inference digest / old Core attempt => "config_changed" or "authorization_expired", no write
  TestManagerCommit: pre-rename failure != bound; committed+dir warning == bound; duplicate same-attempt Confirm returns committed state, never a second replacement
  TestManagerRemove: old binding revision cannot delete newer binding; remove cancels pending attempt and invalidates cache
  TestManagerRestart: committed binding survives; pending grant does not; revoked local binding never restored from pending memory
  ```
- [ ] **Step 2: 运行** `GOCACHE=/tmp/modelrouter-quota-go-cache go test ./internal/opendesign -run TestManager -count=1`。预期 RED：状态机未实现或断言失败。
- [ ] **Step 3: 实现上述方法。** 用单管理锁和每attempt代际/共享poll完成信号；网络前后分别快照及复核，不跨网络持锁。公共attempt ID为随机32位hex，绑定revision独立生成；有效attempt总数≤4，终止记录也有界并按过期回收。401/403/拒绝/过期终止轮询，429/网络按服务端间隔等待且受总TTL约束。确认提交前检查当前revision/digest；提交后即使响应丢失也能GET恢复，不盲重试替换其他账户。取消只清待完成状态；Remove同时清本地绑定、attempt及缓存。Close清内存secret、停止后台任务，不隐式远端revoke。
- [ ] **Step 4: 重跑 Step 2，并运行** `GOCACHE=/tmp/modelrouter-quota-go-cache go test -race ./internal/opendesign -run TestManager -count=1`。预期全部 PASS，无race，无超出生命周期的写入。

### Task 4: 额度、钱包精度与共享缓存

**Files:** Create `internal/opendesign/quota.go`, `quota_test.go`; Modify `internal/quota/types.go`, `service.go`, `readers.go`（仅适配可空余额类型）、`service_test.go`; Test `internal/quota/external_test.go`。

**Interfaces:**
- Consumes `Manager.Binding`、`Client.ReadBilling`。
- Produces `opendesign.ReadQuota(ctx context.Context,client *Client,binding Binding) quota.Report`；`quota.ReadRequest{Provider,ConfigRevision,BaseURL,Vendor,BindingRevision string; Identity [32]byte; Read func(context.Context) Report}`；`Service.GetPrepared(ctx context.Context,request ReadRequest,refresh bool) Report`；`Service.Invalidate(provider string)`。现有 `Service.Get`签名保留，共享同一缓存/slot实现。
- `Report.BindingRevision string`（omitempty）；`Window.DurationSeconds *int64, ResetMode string, UsedExact/LimitExact/RemainingExact string, UpdatedAt *time.Time`（新字段均可省略）；`Balance.Remaining *float64, ExactDecimal string, UpdatedAt *time.Time`（新增字段可省略）。JSON使用设计指定snake_case；原两家余额仍为数字、不输出null；新钱包id=`wallet`、unit=`USD`。
- 窗口ID：唯一18000秒=`rolling`，唯一604800秒=`weekly`；其他使用 `policy-` 加policyId的SHA256前16位hex；同已知时长出现多个policy时各加该hash后缀。重复policy或hash碰撞拒绝，不覆盖；重排不改变ID。

- [ ] **Step 1: 写归一化和缓存 RED 测试。**
  ```text
  TestOpenDesignQuotaPrecision: used="9007199254740993" => used numeric null, used_exact unchanged; exact ratio via math/big; wallet "0.00000001" unchanged
  TestOpenDesignQuotaWindows: reversed inputs => same IDs; two 18000s policies => 2 stable rows; 32 accepted, 33 rejected; reset null stays null
  TestOpenDesignQuotaIdentity: either side wrong workspace/member => entire account rejected, no other-side/stale fallback; later network failure cannot revive old good data
  TestOpenDesignQuotaPartial: wallet failure preserves verified windows; preflight failure preserves verified wallet; summary failure cannot erase either; independent successful timestamps retained
  TestOpenDesignQuotaNoPlan: eligible=false, windows=[], wallet="0.0000" is valid, != auth_required or unlimited
  TestOpenDesignQuotaInvalidCounts: missing/null count => partial, numeric null, exact omitted; negative/nondecimal/limit0/remaining>limit => invalid_response for preflight, never fabricated 0
  TestExternalCache: all vendors max4 provider reads; cache60s/forced5s/max256; canceled waiter does not cancel another; caller mutation cannot change cache
  TestExternalCacheBinding: rebind/remove during in-flight => old result cannot repopulate usable cache; 401/403 clears good data, then network/429 cannot revive it
  TestLegacyQuotaWire: existing OpenCode/CommandCode fixtures JSON unchanged, including numeric balances and omitted new fields
  ```
- [ ] **Step 2: 运行** `GOCACHE=/tmp/modelrouter-quota-go-cache go test ./internal/opendesign ./internal/quota -run 'Test(OpenDesignQuota|ExternalCache|LegacyQuotaWire)' -count=1`。预期 RED。
- [ ] **Step 3: 实现精度与缓存接口。** `Get`在解析旧供应商后调用共用缓存内核，`GetPrepared`接受Core闭包而非公开Key；不引入反向包依赖。缓存身份hash包含controlKey摘要、固定workspace/member、推理摘要和binding revision；清理后未完成entry可唤醒原等待者但不能回填当前缓存，app还须复核绑定版本。身份冲突或工作区端点401/403清除全部可展示旧数据；summary失败仅影响补充信息，保留本轮已核实工作区数据。未知计数保持null；无符号十进制用 `big.Int`，百分比用 `big.Rat` 后转有界0–100显示数值；钱包numeric remaining固定null、USD原串保留，禁止静态换算。添加可选 `updated_at` 到window/balance以承载各侧成功时间，旧供应商省略；Report时间只作整体检查/最近成功摘要，部分失败不冒充全部刚更新。
- [ ] **Step 4: 重跑 Step 2，再运行** `GOCACHE=/tmp/modelrouter-quota-go-cache go test -race ./internal/quota ./internal/opendesign -count=1`。预期全部 PASS，包含原两家已有测试。

### Task 5: Core control API、身份校验及配置协调

**Files:** Create `internal/control/quota_auth.go`, `quota_auth_test.go`, `internal/app/quota_auth_control.go`, `quota_auth_control_test.go`; Modify `internal/control/snapshot.go`, `control_test.go`, `internal/app/quota_control.go`, `configuration_control.go`, `serve.go`, `api/control.openapi.yaml`, `api/README.md`; Test `tests/integration/opendesign_quota_test.go`。

**Interfaces:**
- Consumes任务3、4接口；Produces `control.QuotaAuthAPI` 六个func字段：`Status(ctx,id)`、`Start(ctx,id,configRevision)`、`Poll(ctx,id,attemptID)`、`Confirm(ctx,id,attemptID,configRevision)`、`Cancel(ctx,id,attemptID)`、`Remove(ctx,id,bindingRevision)`，其中ctx为context.Context、其他参数为string，统一返回 `(opendesign.AuthState,error)`；`WithQuotaAuth(handler http.Handler,api QuotaAuthAPI) http.Handler`。
- app产生 `newQuotaCoordinator(runtime *session.Runtime,legacy *quota.Service,manager *opendesign.Manager,client *opendesign.Client) *quotaCoordinator`；方法 `AuthAPI() control.QuotaAuthAPI`、`Query(ctx context.Context,p configured.ProviderSpec,revision string,refresh bool) quota.Report`、`WrapConfiguration(api control.ConfigurationAPI) control.ConfigurationAPI`。
- API路径和方法逐项照设计表，body只接受各操作规定字段；固定错误HTTP映射：provider缺失404、配置/attempt/binding冲突409、无效body400、过大413、认证边界401/403、服务不可用503。业务拒绝/过期通过安全AuthState显示，不能把供应商401当作Core Bearer失效。

- [ ] **Step 1: 写API/协调器 RED 测试。**
  ```text
  TestQuotaAuthBoundary: unauth/badHost/badOrigin/encodedPath/query/unknownField/duplicateKey/wrongMethod/body4097 rejected before callbacks; body4096 allowed if valid
  TestQuotaAuthProjection: responses<=65536; no controlKey/runtimeKey/deviceSecret/raw IDs/email/path/upstream prose in GET/POST/error/snapshot/config
  TestQuotaAuthRevision: network in progress permits DecisionRW.TryLock(); changed revision rejects response; digest re-resolved outside routing lock
  TestQuotaAuthReferenceRotation: same env/ref string with new content => auth_required and old binding unusable; unrelated config revision preserves binding but invalidates old attempt
  TestQuotaAuthProviderReuse: delete/re-add identical provider ID/base/key cannot recover deleted binding, including restart after delete
  TestQuotaAuthCommitRace: confirm/remove/config change serialize; canceled/stale result never commits; lost Confirm response recovered by Status with same revision
  TestQuotaAuthUnavailableStore: unsafe/corrupt quota file disables auth/quota safely without preventing normal inference Core startup
  TestOpenDesignQuotaIntegration: fake device grant -> awaiting -> confirm -> scoped quota/wallet -> restart -> remove; router.json/inference credential unchanged
  ```
- [ ] **Step 2: 运行** `GOCACHE=/tmp/modelrouter-quota-go-cache go test ./internal/control ./internal/app ./tests/integration -run 'Test(QuotaAuth|OpenDesignQuotaIntegration)' -count=1`。预期 RED；需要本地监听时按环境权限运行。
- [ ] **Step 3: 实现control入口及协调器。** 正式凭据只由Core解析；先确认canonical域，再在短DecisionRW读段捕获provider/revision，释放锁后解析推理内容摘要/外部请求，回包前复核revision及binding。首次启动只读当前state新文件，存储异常使此功能不可用，不能影响推理服务启动。Core shutdown调用Manager.Close。
- [ ] **Step 4: 实现配置与绑定提交排序。** 协调器互斥门只覆盖无网络的确认/移除/配置提交和身份检查，不跨设备或账单请求；锁顺序为协调器→现有router变更锁/短DecisionRW→释放DecisionRW→manager/store，禁止反向获取。配置请求先检查base_revision；对将删除或改变身份的provider先持久作废额度绑定，再调用已有配置Put，成功后重新核对当前provider并清cache。作废失败则拒绝该身份修改；若作废已提交而随后配置Put失败，推理配置保持原值，额度需重新登录，返回明确固定警告/状态，不恢复旧Key。此保守失败语义写入测试和用户文档；名称/模型/目标组等无关修改不作废。所有配置写入口须通过包装器；外部ref内容轮换则在每次绑定读取重新校验摘要。
- [ ] **Step 5: 更新OpenAPI/DTO映射及重跑 Step 2。** 显式列六个auth操作、只含公开投影的schema、可空余额/exact/windows32及各侧timestamp；原quota路径保留。预期 PASS，再运行 `GOCACHE=/tmp/modelrouter-quota-go-cache go test -race ./internal/app ./internal/control ./tests/integration -run 'Test(QuotaAuth|OpenDesignQuotaIntegration)' -count=1`，预期无race。

### Task 6: Rust受限传输、官方链接打开及TS解码

**Files:** Create `apps/gui/src-tauri/src/quota_auth.rs`, `apps/gui/src/control/quota-auth-client.ts`; Modify `apps/gui/src-tauri/src/control.rs`, `control/tests.rs`, `main.rs`, `apps/gui/src/transport/tauri-fetch.ts`, `apps/gui/src/control/quota-client.ts`; Test `apps/gui/tests/quota-auth-client.test.ts`, `tauri-fetch.test.ts`, `quota.test.ts`。

**Interfaces:**
- Consumes任务5公开DTO/路径；Rust Route新增 `QuotaAuthGet{provider}`、`QuotaAuthStart{provider,config_revision}`、`QuotaAuthPoll{provider,attempt_id}`、`QuotaAuthConfirm{provider,attempt_id,config_revision}`、`QuotaAuthCancel{provider,attempt_id}`、`QuotaAuthRemove{provider,binding_revision}`，均deny_unknown_fields；禁止任意body/URL输入。
- Rust产生 `quota_auth_open(url: String) -> Result<(), Code>`，仅用户动作调用，debug/release handler都注册；独立纯验证函数用于测试，系统打开为可替换窄边界。URL规则与Go一致，macOS用 `/usr/bin/open` 单独URL参数、无shell；其他平台显式返回安全不可用状态。
- TS产生 `getQuotaAuth(options,provider,revision)`、`startQuotaAuth(options,provider,revision)`、`pollQuotaAuth(options,provider,revision,attemptID)`、`confirmQuotaAuth(options,provider,revision,attemptID)`、`cancelQuotaAuth(options,provider,revision,attemptID)`、`removeQuotaAuth(options,provider,revision,bindingRevision)`，options为现有 `FetchSnapshotOptions`，统一 `Promise<QuotaAuthState>`；类型精确对应Public AuthState。
- `decodeQuota(raw,provider,revision,bindingRevision?: string): QuotaReport`：OpenDesign必须匹配绑定版本；旧供应商调用签名兼容。unknown属性不保留；确切数值保持string，校验非负十进制，控制长度受64KiB响应界限约束。

- [ ] **Step 1: 写native/TS RED 测试。**
  ```text
  quota_auth_routes: each enum => exact method/path/body; slug/hex revision/attempt invalid, extra field/path/query rejected; body<=4096/response<=65536/timeout10s
  quota_auth_open_allowlist: official exact link accepted; foreign domain/subdomain/http/extra query/duplicate query/fragment/userinfo/port444/encoded path rejected; rejection never invokes OS opener
  quota_auth_ipc: only public DTO crosses channel; no URL/token/raw body forwarding API
  quota_auth_decoder: wrong provider/revision/status/URL, oversized/invalidUTF8/malformed JSON => fixed local error; unknown secrets not retained
  quota_decoder_opendesign: exact huge credits/tiny USD survive; 32 rows accepted/33 rejected; invalid binding rejected; old two-vendor fixtures still pass
  ```
- [ ] **Step 2: 运行** `cargo test quota_auth`（`apps/gui/src-tauri`）；`bun x vitest run tests/quota-auth-client.test.ts tests/tauri-fetch.test.ts tests/quota.test.ts --maxWorkers=1`（`apps/gui`）。预期 RED，新接口未定义或行为断言失败。
- [ ] **Step 3: 实现上述接口。** Rust从枚举构建JSON body并统一注入本地control认证，不接受WebView token。TS精确匹配tauri-control路径/方法/字段后构造枚举；所有响应有界流读取并验证公开字段，AuthError/HttpError继续使用现有类型。URL只从受验响应取得，但native仍独立检查。未知窗口ID采用任务4的有界ID规则，不扩大旧供应商的合法窗口集合；旧供应商balance仍要求非空number，不能因OpenDesign扩展而接受null钱包字段。
- [ ] **Step 4: 重跑 Step 2，预期 PASS。** 再在native运行 `cargo clippy -- -D warnings`、`cargo fmt --check`；不得新加crate或修改锁文件以绕过问题。

### Task 7: 提供商界面、生命周期和最终回归

**Files:** Create `apps/gui/src/composables/useOpenDesignAuth.ts`, `apps/gui/src/components/OpenDesignQuotaAuth.vue`, `apps/gui/tests/opendesign-quota.test.ts`; Modify `apps/gui/src/composables/useQuota.ts`, `components/ProviderQuota.vue`, `pages/Providers.vue`, `App.vue`, `apps/gui/README.md`, `docs/subscription-quotas.md`, `README.md`; Create `docs/evidence/2026-10-27-opendesign-quota-integration.md`（实施时填写实际结果）。

**Interfaces:**
- Consumes任务6客户端；产生 `useOpenDesignAuth(identity: Ref<QuotaIdentity>,fetch: FetchLike,openActivation: (url:string)=>Promise<void>)`，返回 `state, loading, failure, start, poll, confirm, cancel, remove, openActivation`；state只保存公开投影。
- `QuotaIdentity`增加可选 `bindingRevision?: string`；OpenDesign无当前bound版本时不查询额度，解绑/重新绑定立即失效。`ProviderQuota`接收 `baseURL: string` 识别官方OpenDesign，保留旧props并注入fetch/opener；Providers/App传递配置baseURL和native opener，测试全部注入，绝不默认连接真实Core。

- [ ] **Step 1: 写GUI RED 测试，使用假时钟/注入transport。**
  ```text
  login_confirm_quota_remove: 用户点击开始才创建设备；点击打开才开页；批准仅awaiting_binding；确认成功才显示bound和额度；移除清空且保留推理Key
  reauth_cancel_preserves_old: A已绑定，B登录取消后A仍显示；B晚到响应被丢弃
  binding_lost_response: Confirm响应丢失后GET状态恢复；不乐观成功、不自动再次确认
  lifecycle: provider/revision/epoch/binding改变、断线、卸载、目标组页切换 => abort+旧结果丢弃；页面发起attempt发送一次cancel，Core失败也由TTL回收
  auth_retry: Core401/403停止盲重试；供应商auth_required清空旧额度并提示重新登录；pending间隔符合服务端
  quota_presentation: huge exact credits不舍入、USD "0.00000001"独立显示；未知显示"未知"、零保留；未知时长/resetMode及每侧时间可见
  accessibility: 登录/打开/确认/取消/移除均可键盘操作，状态有aria-live；窄窗口文本不横向溢出；不因轮询抢焦点
  ```
- [ ] **Step 2: 运行** `bun x vitest run tests/opendesign-quota.test.ts tests/quota.test.ts --maxWorkers=1`（`apps/gui`）。预期 RED。
- [ ] **Step 3: 实现完整流程。** 每次操作捕获provider/revision/epoch/binding与ticket；auth/额度各自AbortController，清理后的cancel使用独立有界请求，不能复用已abort信号。渲染当前绑定标签与待确认标签，明确“登录后返回授权页批准”；首次确认显示控制Key权限较宽、账户归属需用户确认；移除确认明确“仅移除本地绑定，服务端授权未撤销”。窗口显示服务端时长/resetMode/重置时间，钱包始终USD独立行；部分失败逐侧提示更新时间。取消重新登录保留A；确认B提交后才切binding版本并刷新。
- [ ] **Step 4: 重跑 Step 2，预期 PASS，并更新用户/API说明。** 文档写清重新登录、固定工作区、本地移除、配置身份修改的保守失败语义及已知权限限制；研究成功不标作产品账号验收。
- [ ] **Step 5: 执行最终自动验证并记录真实结果。** 仓库根设置 `GOCACHE=/tmp/modelrouter-quota-go-cache`，native可使用 `CARGO_TARGET_DIR=/tmp/modelrouter-quota-cargo-target`；每项等待实际结束：
  - 根目录：`go run ./scripts/verify fast`、`go run ./scripts/verify integration`、`go run ./scripts/verify platform`。
  - 根目录：`go test -race ./internal/opendesign ./internal/quota ./internal/control ./internal/app -count=1`。
  - GUI目录：`bun run check`、`bun run build`。
  - native目录：`cargo test`、`cargo clippy -- -D warnings`、`cargo fmt --check`。
  - 根目录：`GOOS=windows GOARCH=amd64 go test -c ./internal/opendesign -o /tmp/modelrouter-opendesign-windows.test.exe`。这里只证明编译，Windows DACL运行验收标 `NOT_RUN`，除非实际在Windows执行。
  预期所有适用检查PASS；platform入口固有的native TUI包装NOT_RUN不转称通过。遇到失败修复所属任务后只重跑受影响检查及最终必要回归。
- [ ] **Step 6: 独立代码审阅与交付记录。** 按选定执行方式使用相应review流程，重点核对secret投影、目录同步提交点、配置删除/复用、取消晚到授权、401旧缓存和旧两家wire回归。修复实质问题后记录diff范围、命令结果、未运行门禁；不提交、安装或发布。正式账号产品验收留待用户在界面重新发起/批准，并另行记录，不能导入探测Key代替。

## 计划自查与执行边界

- 设计覆盖：流程/协议→1、3、7；私有存储→2；并发/生命周期→3、5、7；API/Rust/GUI→5–7；精度/身份/缓存→4、5；全部验收类别分配到各任务。
- 五项Review Focus均已安排具体断言；接口名称和依赖方向已对齐，未引入新依赖或冻结TUI修改。
- 实施时先逐任务RED再GREEN；产品代码尚未开始。历史OpenCode/CommandCode通过记录不能代替本轮回归。
- 推荐 **Subagent-driven**：七个任务跨Go持久化、登录竞态和Rust/WebView边界，逐任务独立审阅能在依赖扩散前发现问题。也可选择Native由本会话依序实现，再做一次独立整体验证审阅。
