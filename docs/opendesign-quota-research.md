# OpenDesign 订阅额度与钱包查询研究

调研日期：2026-10-27（Australia/Sydney）。对象为 open-design.ai 的 OpenDesign Cloud / Vela，非同名设计项目。本报告研究额度读取，包含源码调研、无凭据探测，以及用户随后授权使用 OpenCode auth.json 中 opendesign 单项凭据的只读认证测试。未实现 OpenDesign 产品接入；后续经用户明确批准，已完成一次官方设备授权和控制面只读实测（见第11节）。未调用模型、未支付、未修改 OpenCode 凭据。

## 1. 结论

**可以借助控制 Key 或已登录的官方 Vela CLI 读取额度；当前证据不支持仅使用 Cloud API Keys 页的推理 Key 读取额度。** 这比“只能抓 Cookie”更可行，但认证权限和账号绑定仍是产品接入前提。

- 推理面为 `https://amr-link.open-design.ai/v1`，使用 `sk-amr-…`；控制面为 `https://amr-api.open-design.ai`，使用 `vela_ctrl_…`。二者不可互换。
- 三个公开项目都已实现控制面读取：工作区发现 → `billing/preflight` → 可选套餐汇总；DSH cost meter 还独立读取工作区钱包。请求不依赖 Cookie。
- 官方客户端已经使用 `vela billing preflight`，并实现显式工作区钱包、原子工作区快照及成员校验。它们是当前源码能力，不能代替已分发 CLI / 线上服务的版本验收。
- 官方 [#8674](https://github.com/nexu-io/open-design/issues/8674)（推理 API Key 只读额度能力）和 [#8870](https://github.com/nexu-io/open-design/issues/8870)（设备 Key 列举与撤销）在本次 GitHub 读取时均仍为 **open**。最新人工讨论分别停留在 10 月 20 日；没有从这些讨论取得“已上线”的确认。
- Sluice 宜先把 OpenDesign 标为需要额外账号授权的可选来源。控制 Key 的范围较广，且远端撤销尚无已核实契约；不应为了展示额度悄悄读取桌面配置或自动发起设备登录。

证据等级：官方源码/契约是“客户端怎么调用、怎么解析”的静态证据；社区 issue 中有第三方真实账号复现；社区自动测试主要是模拟 HTTP/子进程；本次没有真实账号运行验收。

## 2. 读取的版本与证据索引

本次通过 GitHub connector 读取文件、HEAD 和 issue；同时浏览官方额度规则。为便于复核，下列链接固定到本次提交。

| 来源 | 本次 HEAD / 指定版本 | 核心文件 |
| --- | --- | --- |
| 官方 nexu-io/open-design main | `325494e5a1e5858f7aa63bd71d7f326bdf911e7f`，提交日期 2026-10-27 | [Vela billing](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/apps/daemon/src/integrations/vela-billing.ts)、[计费契约](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/packages/contracts/src/api/collab.ts)、[规范](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/specs/current/coding-plan-client-billing.md) |
| magpie-community/plugins main | `cb776e2ebb72d612c583a47053e8085cf90f8f68`，2026-10-27；包版本 0.1.7 | [index.mjs](https://github.com/magpie-community/plugins/blob/cb776e2ebb72d612c583a47053e8085cf90f8f68/packages/opendesign/index.mjs)、[README](https://github.com/magpie-community/plugins/blob/cb776e2ebb72d612c583a47053e8085cf90f8f68/packages/opendesign/README.md) |
| Han-1413141/dsh-cost-meter master | `aa41d946c475b9e37ee11362e0e130df816d52b0`，2026-10-26；与任务指定版本一致 | [lib/opendesign.js](https://github.com/Han-1413141/dsh-cost-meter/blob/aa41d946c475b9e37ee11362e0e130df816d52b0/lib/opendesign.js)、[billing 文档](https://github.com/Han-1413141/dsh-cost-meter/blob/aa41d946c475b9e37ee11362e0e130df816d52b0/docs/opendesign-billing.md) |
| Luca4Don3/dsh-providers-live-models main | `ae4aebbb09ae2c0a053e61202580bc31796d9ced`，2026-10-24；与任务指定版本一致 | [auth](https://github.com/Luca4Don3/dsh-providers-live-models/blob/ae4aebbb09ae2c0a053e61202580bc31796d9ced/lib/opendesign/auth.js)、[http](https://github.com/Luca4Don3/dsh-providers-live-models/blob/ae4aebbb09ae2c0a053e61202580bc31796d9ced/lib/opendesign/http.js)、[quota](https://github.com/Luca4Don3/dsh-providers-live-models/blob/ae4aebbb09ae2c0a053e61202580bc31796d9ced/lib/opendesign/quota.js)、[vela](https://github.com/Luca4Don3/dsh-providers-live-models/blob/ae4aebbb09ae2c0a053e61202580bc31796d9ced/lib/opendesign/vela.js) |

工作区之前的 `diagnostics/subscription-quota-research-20261027.md` 作为线索读取；本报告重新核对了上述核心文件和 issue 状态。此前“优先考虑 CLI”的方向仍成立，但遗漏了多个项目已经采用的纯 Bearer preflight 路线与其真实账号来源。

## 3. 认证、设备登录与生命周期

### 3.1 Key 类型

| 凭据 | 用途 | 是否足以查询额度 |
| --- | --- | --- |
| Cloud API Keys 页生成的 `sk-amr-…` | 模型推理、模型目录；调用可能消耗额度 | 当前证据为否 |
| 设备授权返回的 `runtimeKey`，同为 `sk-amr-…` | 模型面 | 不能因此推导控制面权限 |
| 同次授权返回的 `controlKey`，`vela_ctrl_…` | 工作区、计费、钱包等控制面 | 社区实现与本次设备授权实测支持 |
| 浏览器会话 Cookie | Web console 会话 | 本路线不需要；本次未读取或复用 |

官方历史 [wallet handoff](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/specs/current/amr-wallet-balance-vela-handoff.md) 明确将控制 Key 与 runtime Key 分离；它讨论的是早期账号级钱包路由，不能把其 2026-06 的变更要求当作当前工作区端点的部署证明。

### 3.2 可复用的设备授权顺序（已完成一次复现，见第11节）

Magpie 与 Luca 实现使用以下社区观察到的 JSON 协议；它不是本次找到的正式 OAuth 标准契约：

1. 向控制面发起 `POST /api/v1/cli/device-authorizations`。JSON 请求体为 `{ cliVersion: "0.1.4", host: "<机器或客户端标识>", profile: "prod" }`。Magpie 使用实际 hostname；Luca 使用其客户端名称。headers 为 `Accept: application/json`、`Content-Type: application/json`，这一步没有已登录 Bearer。
2. 读取 `deviceId`、`deviceSecret`、`userCode`、`activationUrl`、`pollIntervalSeconds`、`expiresAt`。批准页位于 `https://open-design.ai/cloud/cli/activate`。deviceSecret 是秘密，不应放入 UI、日志或批准 URL。
3. 用户自行批准后，按服务返回间隔发送 `POST /api/v1/cli/device-authorizations/{urlencoded-deviceId}/token`，JSON 为 `{ deviceSecret: "…" }`。不提前把 2 秒社区默认值当作服务端恒定要求。
4. 成功读取顶层 `controlKey`、`runtimeKey`；社区还兼容 `user.controlKey` / `user.runtimeKey`。账号标识来自 `user.id` 或 `user.appUserId`，可选 email。
5. pending 继续等待；expired / canceled / denied / rejected、401/403/404 等终止；过期、取消或账号切换后的晚到批准不得覆盖当前凭据。

`cliVersion: "0.1.4"` 是这些插件发送的协议标识，**不是已核实的最低兼容版本**，也不是 Sluice 应假冒的版本。官方 daemon 的登录路径运行官方 `vela login`，自身解析 CLI 输出的批准链接与 code；版本、命令和环境应由实际 CLI 能力确认。

### 3.3 refresh 与 revoke

Magpie 把双 Key 存为宿主 oauth 记录，`refresh: ""`、`expires: 0`，注释称 Key 不过期。Luca 也没有 token refresh 网络流程，logout 只删除自己的宿主凭据记录。这里的 oauth 是宿主存储类型，不能据此认定服务实现了 refresh-token 协议。

官方 [当前登录实现](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/apps/daemon/src/integrations/vela.ts#L801) 的 `forgetVelaLogin` 删除本地 profile 的 controlKey、runtimeKey、user；[logout 路由](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/apps/daemon/src/routes/vela.ts#L1587) 还清缓存与配置中的运行凭据，没有远端 revoke 调用。此处“refresh”缓存/账号汇总不是 token refresh。

[#8870 的真实两设备报告](https://github.com/nexu-io/open-design/issues/8870) 称第二次授权不废弃第一次 Key；[贡献者确认](https://github.com/nexu-io/open-design/issues/8870#issuecomment-6280832129) 本地退出不能使已复制凭据失效。当前未核实远端撤销端点、TTL 或自动轮换承诺。因此不能向用户保证“退出即撤销”“永久有效”或“可随时自助撤销”；应分别标明删除本地凭据与远端撤销未知。

## 4. 无 Cookie 的 HTTP 读取顺序

以下是从三个项目拼合出的建议查询流程，包含来源差异，未将它描述成官方稳定公共 API。

### 4.1 发现并固定工作区

```http
GET https://amr-api.open-design.ai/api/v1/workspaces/current
Accept: application/json
Authorization: Bearer <controlKey>
```

Magpie / Luca 读 `activeWorkspaceId`，兼容 `workspaceId`，并可读 `personalMembershipTier`。DSH 文档还指出 `GET /api/v1/workspaces` 的 `items[].workspaceId` 可列出可用工作区。账号 `user.id` 不是 workspaceId。

active workspace 是可变默认值。Sluice 一旦让用户选择了工作区，应显式保存和发送该 ID；不能每次无提示地跟随另一个应用切换后的 active workspace。无官方权限证明前，不能从“个人 tier”推导团队成员的订阅或钱包归属。

### 4.2 读取窗口与钱包

```http
GET https://amr-api.open-design.ai/api/v1/workspaces/{workspaceId}/billing/preflight
Accept: application/json
Authorization: Bearer <controlKey>
x-vela-workspace-id: <workspaceId>

GET https://amr-api.open-design.ai/api/v1/workspaces/{workspaceId}/wallet/balance
Accept: application/json
Authorization: Bearer <controlKey>
x-vela-workspace-id: <workspaceId>
```

DSH 同时发送 URL 中 ID 和 `x-vela-workspace-id`，两项请求并行；没有 Cookie，没有 JSON body，不跟随 redirect。Magpie / Luca 的 preflight 只发 Bearer、Accept，Magpie 另有 `User-Agent: opencode-opendesign-auth/<包版本>`；所以 **x-vela-workspace-id 是否所有部署都强制必需尚未独立验证**，发送一致的显式工作区头是更可审查的做法。

DSH 以独立钱包成功响应为优先；失败时可用已校验 preflight 的 `balanceUsd` 作为明确标注来源的备用值。preflight 成功、钱包失败时仍保留窗口，反向亦然；不能把任何一侧 401 当作两侧都失败，更不能填零。

### 4.3 可选账号汇总

```http
GET https://amr-api.open-design.ai/api/v1/billing/summary
Accept: application/json
Authorization: Bearer <controlKey>
```

Magpie / Luca 用它补充 `membershipTier`、`subscriptionStatus`、`subscriptionCurrentPeriodEnd`、`subscriptionCancelAtPeriodEnd` 和余额。Magpie 注释说明不发送 timeZone，因为其读取字段不依赖该参数；这不是完整 summary schema 的承诺。

官方明确把 summary 视为 **账号级**，`workspaceId: null`；不能把请求中的工作区 ID 复制到账号汇总上来证明归属。summary 失败不应抹掉已核实的工作区窗口。账号钱包汇总不可直接顶替工作区钱包。

### 4.4 为何不用 coding-plan-usage

[DSH #313](https://github.com/Han-1413141/dsh-cost-meter/issues/313) 的 2026-10-18 报告：Windows 上的个人 Go / owner 账号，同一控制 Key 和工作区，`coding-plan-usage` 为 401，`wallet/balance`、`billing/preflight`、`billing/funding-check` 均为 200。用户修改插件后取得窗口和余额，并给出脱敏结果。这是第三方真实运行报告，非本次复现。

DSH 随后移除旧 usage 请求；它的文档将其描述为浏览器会话路线。可严格确认的是“该报告里的 Control Key 不被旧路由接受，替代端点可用”，不能把一个 401 单独当作所有部署上“必然需要 Cookie”的证明。

不要尝试通过更换 UA、复制浏览器 Cookie、绕过验证码来补救 401/403。认证错误、服务风控、工作区权限、端点差异要分别记录。

## 5. 返回字段、单位和作用域

当前官方 [WorkspaceBillingPreflight 契约](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/packages/contracts/src/api/collab.ts#L1037) 与 [解析器](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/apps/daemon/src/integrations/vela-billing.ts#L80) 要求：

| 层级 | 字段与含义 |
| --- | --- |
| preflight 身份/时间 | `schemaVersion: 1`、`workspaceId`、`workspaceMemberId`、`modelId`（可为 null）、`generatedAt` |
| preflight 资金提示 | 十进制字符串 `balanceUsd`；`funding` 为 coding_plan / wallet / gateway；`modelCovered` 为 boolean 或 null；可选 `fundingCheck` 为 available / insufficient / unknown |
| codingPlan | 自身的 `workspaceId`、`generatedAt`、`eligible`、可空 `tier`、`windows[]` |
| 每个窗口 | `policyId`、正整数 `durationSeconds`、`resetMode`、无符号整数字符串 `usedCredits` / `limitCredits` / `remainingCredits`，可空 `windowStart` / `resetsAt` |

工作区钱包契约另有 `billingScopeVersion: 2`、同一 workspaceId 和非空 workspaceMemberId、十进制字符串 balanceUsd、可空 expiresAt / updatedAt。preflight 内余额不能直接冒充满足 v2 钱包契约的完整响应。

解析要求：

- 先核对 URL / 配置中的 workspaceId；内外层显式 ID 冲突则拒绝。若钱包与 preflight 都提供成员 ID，必须一致。官方 daemon 还对目录已验证的成员身份核对，普通插件只看一个非空 memberId 不等价于完整授权证明。
- credits 保持十进制大整数字符串或 BigInt；不要先转 IEEE-754 浮点再计算大数比例。limit 必须大于零，remaining 必须合理；missing 与零分开。
- 窗口按 durationSeconds 识别：18000 为 5 小时、604800 为 7 天；不能按数组下标、剩余重置时间或 UI 顺序猜。未知时长照实显示。
- resetMode 区分 activity_triggered 与 anchored_recurring；resetsAt 为 null 时显示未知，不能用本地当前时间加时长伪造重置。
- eligible=false + 空窗口可表示没有生效的 Design Plan，仍可有钱包；不是认证失效，也不是无限额度。
- 同时生效的窗口分别展示，不相加。用尽一个窗口不自动证明所有请求都不能执行：模型覆盖、钱包、plan model credits、网关判断均可能影响实际准入。
- credits 不是 token、现金支付或固定请求次数。官方 summary 可提供正数 `creditsPerUsd`，缺失时不替 Sluice 猜汇率。Luca CLI 适配器有 10000 的 fallback；不宜照搬为服务端恒定事实。

官方 [当前额度说明](https://open-design.ai/model-credits/) 说明：Go 同时有 5 小时与 7 天 Design Plan 窗口；Plus / Pro / Max 的 Design Plan 只有 7 天窗口，另有按账期授予的 plan model credits。API 与应用共享额度。不要硬编码“所有用户两条窗口”或以订阅月价推导月度剩余额度。

## 6. 复用官方 CLI 的路径

官方当前主路径为：

```text
vela --version
vela billing preflight --workspace-id <id> [--model <model>] --format json
vela billing funding-check --workspace-id <id> [--model <model>] --format json
vela billing workspace-snapshot --workspace-id <id> --format json
vela billing workspace-balance --workspace-id <id> --format json
vela billing summary --format json
```

上面是能力检查/读取候选，不是本次已执行命令。preflight 为展示/恢复提示，funding-check 用于发送前提示；两者都不能预留配额。官方仅在明确“不支持 workspace-snapshot”错误时回退 workspace-balance，不把认证、网络或坏 JSON 当成旧版本。

更高层桥接为：

```text
GET /api/workspace/billing?scope=workspace&workspaceId=<id>&includePreflight=1
od workspace billing --workspace-type personal|team --workspace <id> [--model <id>] --json
```

这是本地已认证 daemon 流程，非可凭 sk-amr Key 调用的公共额度 API。官方当前还支持 snapshot revisions、可选 revisionClocks、workspaceRuntime freshness，以及 authoritativeWorkspaceRead；旧 CLI 缺能力时应保持 unavailable，不冒充零余额。

官方 [runVelaCommand](https://github.com/nexu-io/open-design/blob/325494e5a1e5858f7aa63bd71d7f326bdf911e7f/apps/daemon/src/integrations/vela-command.ts#L251) 复用登录/AMR 使用的二进制与环境解析；支持 VELA_BIN 和 app settings。计费调用设置 `VELA_INVOCATION_SOURCE=open-design`；显式范围可通过参数和 VELA_WORKSPACE_ID 传递。CLI 子进程应使用参数数组、限时、输出大小限制，解析 JSON 后只返回脱敏字段。

Luca 的发现顺序为 OPENDESIGN_VELA_PATH → 官方安装目录 → PATH，macOS 路径写为：

```text
/Applications/Open Design.app/Contents/Resources/open-design/bin/vela
```

Windows 为 LOCALAPPDATA/Programs/Open Design/resources/open-design/bin/vela.exe，Linux 为 ~/.local/share/open-design/bin/vela。这些是该社区版本的候选路径，不是本次本机安装检查或跨发行版保证。它用 `team-projects list` 发现 workspaceId，之后实际调用 **funding-check**；新接入应优先按官方明确工作区 + preflight 流程，不复制“找到任意 CLI 就自动切来源”的行为。

官方源码的登录文件默认为 ~/.amr/config.json，可由 AMR_HOME 改变；profiles 按环境选择，也可由 VELA_CONTROL_KEY 等环境覆盖。复用 CLI 可让 CLI 读取自己的会话，Sluice 无需导入 Key，但仍要验证二进制来源、环境、登录账号、明确工作区/成员和 provider 的关系。知道“本机 OpenDesign 已登录”不足以证明该额度属于用户当前填入的推理 Key。

本次没有读取上述真实文件，没有运行已登录 CLI，因此实际安装路径、版本和会话可用性均未知。

## 7. 三个项目的可借鉴处与证据局限

| 项目 | 可复用设计 | 不宜直接照搬 / 未证明 |
| --- | --- | --- |
| Magpie 0.1.7 | 双平面 Key 分离、设备批准、current→preflight→summary，API-Key 模式明确不支持额度，10 分钟 workspace 缓存 | 注释/README笼统说两个窗口和 Key 不过期；部分字段 Number 转换；没有 DSH 那样独立 v2 钱包/跨响应身份校验。其路由会按窗口耗尽挡住钱包消费，是其产品策略，非服务必需规则 |
| DSH cost meter | 显式 workspace、Bearer + workspace header、独立窗口/钱包并行与部分成功、BigInt、身份冲突拒绝、无 Cookie | 用户需另配控制 Key；不自动复用桌面 profile。源码存在不等于所有账号权限/部署可用。不同文档历史段落对窗口映射曾有修正，当前源码按 durationSeconds 为准 |
| DSH live models | 独立登录/凭据作用域、取消/代际保护、固定 origin、禁 redirect、响应限量、可选 CLI 来源 | auto 优先已安装 CLI 可能改变账号来源；normalizer 验证弱于官方严格契约；CLI 将空窗口当错误（不覆盖合法无套餐情况），汇率 fallback 不是官方恒定值。http.js 的 loopback/Origin 校验属于本地 UI 安全，并非上游认证契约 |

测试真实性：

- [Magpie index.test.mjs](https://github.com/magpie-community/plugins/blob/cb776e2ebb72d612c583a47053e8085cf90f8f68/packages/opendesign/index.test.mjs) 替换 globalThis.fetch，验证授权、窗口映射、401 等；“live catalog”测试名称不意味着真实网络测试。
- [Luca auth 测试](https://github.com/Luca4Don3/dsh-providers-live-models/blob/ae4aebbb09ae2c0a053e61202580bc31796d9ced/test/opendesign-auth.test.mjs)、[quota 测试](https://github.com/Luca4Don3/dsh-providers-live-models/blob/ae4aebbb09ae2c0a053e61202580bc31796d9ced/test/opendesign-quota.test.mjs) 使用 synthetic Key/注入 fetch；[vela 测试](https://github.com/Luca4Don3/dsh-providers-live-models/blob/ae4aebbb09ae2c0a053e61202580bc31796d9ced/test/opendesign-vela.test.mjs) 注入 exec，并非执行真实已登录 CLI。
- [DSH preflight 测试](https://github.com/Han-1413141/dsh-cost-meter/blob/aa41d946c475b9e37ee11362e0e130df816d52b0/test/opendesign-preflight.mjs) 明确禁止真实网络；文档也声明认证响应为模拟。#313 用户运行报告是额外证据，不能提升为维护者全平台验收。
- 官方规范列出 unit/route/component 覆盖、兼容旧 CLI、成员不匹配与窗口重置；本次只读了源文件，没有运行官方套件或验证远端 CI。

## 8. 可用性、风控和新进展判断

[#8674 的 10 月 20 日评论](https://github.com/nexu-io/open-design/issues/8674#issuecomment-6280787240) 再次报告设备授权 + current + preflight 可用；[贡献者回应](https://github.com/nexu-io/open-design/issues/8674#issuecomment-6280845012) 同意额度监控不应持有范围过宽的控制 Key，仍在等待 product/API direction。这证明存在替代路径，不能证明推理 Key 的只读 scope 已推出。

#8674 作者也报告服务器环境的 bot protection；与 DSH 个人机器成功报告并存。请求网络出口、地区、客户端环境可能影响结果，本次没有证据把它归为全局禁用，也没有验证任何绕过方式。无明确服务约定的限流数值；客户端应缓存、合并刷新、对429退避，并保留更新时间与失败原因。

本次先用 Python/网页工具尝试，遇到网络/本地 CA 链错误；随后改用 macOS 系统 curl，保留默认 TLS 校验、不跟随重定向且不带任何凭据，实际取得如下结果。完整有界响应见 [公开探测记录](evidence/2026-10-27-quota-public-probes.json)。

| 只读地址 | 本次 HTTP 状态 | 可证明范围 |
| --- | --- | --- |
| amr-api `/api/v1/workspaces/current` | 401 JSON `unauthenticated` | 控制面认证入口可达 |
| amr-api `/api/v1/billing/summary` | 401 JSON `unauthenticated` | 汇总认证入口可达 |
| amr-link `/v1/usage` | 404 | 本次无凭据 GET 未暴露该路由 |
| amr-link `/v1/me` | 404 | 本次无凭据 GET 未暴露该路由 |

这些结果不能证明控制 Key 的权限、真实额度查询成功或其他已认证路由不存在；#313 的成功 preflight/wallet 仍属于已标注的第三方运行证据。没有尝试创建授权或绕过认证。

当前官方源码相比先前报告补充了工作区快照、钱包 v2 和成员/模型校验细节；但不能把源码存在说成“最新安装包全部支持”。本次未找到最低 CLI 版本、设备 Key 安全生命周期的正式契约或已上线的 API-Key-only 使用量接口。上述是限定源码/issue 范围内的未发现，不是对整个服务的穷举证明。

## 9. 适合 Sluice 的接入建议

1. **第一版支持边界明确。** 只有推理 Key 时返回 unsupported / requires-account-auth，不发送“试试看”的控制面请求，不将额度未知作为0或耗尽；保留正常推理能力。
2. **选择来源。** 可选“官方 CLI 会话”或“独立控制面凭据 + 显式工作区”。CLI 模式避免在 Sluice 中另存控制 Key，但首次绑定必须显式确认来源账号/工作区；独立登录不能自动发生。暂不抓 Cookie。
3. **把身份作为缓存与结果的一部分。** 使用凭据指纹、来源类型、profile/环境、workspaceId、workspaceMemberId 组成内部范围；禁止只按 provider 名去重。仅有独立推理 Key 时仍缺少其与控制账号的可信绑定，不把两者默认关联。
4. **只展示已核实字段。** windows 使用原生 credits 与百分比，wallet 保留独立 USD 字符串；summary 标为账号级补充。原始响应和任何 Key 留在 Core/native 边界，不进 WebView、日志、snapshot 或错误文本。
5. **沿用已有额度刷新基础设施。** 查询在后台、可取消、限时、限量、固定HTTPS origin、禁止携带凭据跨域redirect。30–60秒刷新、singleflight和重置附近刷新可作为产品初值，非服务限额保证。认证失败/429/网络/无套餐/坏数据/成员冲突独立分类。
6. **先不要用于路由封锁。** preflight不预留配额，钱包零值不证明请求不能开始；coding_plan/wallet/gateway和模型覆盖只是提示。未来若做路由决策，需单独定义钱包消费偏好、过期数据与并发规则。
7. **真实验收再开放可用标志。** 用用户主动授权的脱敏成功响应验证个人Go、Plus/Pro/Max和团队成员；核对CLI版本、工作区切换、只读权限、401/403/429、无套餐、零钱包、旧CLI、Key失效。此报告不包含这些验收。

建议当前实现 OpenCode/CommandCode 时只为 OpenDesign保留明确 unsupported 原因与扩展点；本报告为后续可审查接入提供契约候选，不要求本轮扩大实现范围。

## 10. 用户现有 OpenCode API Key 的认证实测

2026-10-27 20:26 Australia/Sydney，按用户明确授权，只选择 OpenCode
`auth.json` 的 `opendesign` 条目。该条目为 `type: api`，仅含 type/key，
属于推理 Key；没有发现该条目内存在控制 Key。没有读取其他提供商凭据值到
输出，没有使用其他提供商做真实认证测试。

请求使用系统 curl，保留默认 TLS 验证、不跟随 redirect、GET only、单次15秒
及128 KiB正文上限。密钥经标准输入传入，不写到命令参数、环境变量、日志或
结果文件；只保存脱敏后的状态/结构和模型数量，不保存真实响应正文或账号ID。

| 请求 | 使用指定 Key | 对照 | 本次可确认 |
| --- | --- | --- | --- |
| amr-link `GET /v1/models` | 200，13个模型 | 无Key=401；无效测试Key=401 | 这把Key有效，并被模型目录接口接受 |
| amr-link `GET /v1/usage` | 404 | 此前无Key也是404 | 该地址未暴露可供这把Key读取的额度数据 |
| amr-link `GET /v1/me` | 404 | 此前无Key也是404 | 该地址未返回账号数据 |
| amr-api `GET /api/v1/workspaces/current` | 401，`unauthenticated` | 此前无Key也是401 | 该推理Key未通过控制面认证 |
| amr-api `GET /api/v1/billing/summary` | 401，`unauthenticated` | 此前无Key也是401 | 不能用它读取该账单汇总 |

因此，不能将本次失败归因于“保存的Key失效”，也不能将它显示成零额度或已
耗尽。当前证据支持推理Key与控制Key分离。工作区认证失败后没有猜测工作区ID
或尝试访问他人工作区；未调用 billing/preflight，也没有得到真实额度数值。

这不证明服务绝无其他已认证额度端点；它明确限定了当前Key与已研究接口的
行为。后续读取额度仍需用户授权的官方CLI登录态或独立设备授权所得控制Key，
并核对同一账号/工作区。脱敏完整记录留在工作区 diagnostics（0600），不放入
Git源文件。未创建新登录会话、未修改 auth.json、模型生成请求数为0。

## 11. 官方设备授权与控制面路径复现成功

2026-10-27 20:43 Australia/Sydney，在用户明确批准创建设备授权并在官方页面
完成批准后，按社区实现的顺序复现。没有安装第三方插件或 CLI，没有使用浏览器
Cookie，也没有改写 OpenCode auth.json。

1. `POST /api/v1/cli/device-authorizations` 返回201，取得官方 activationUrl、
   userCode、deviceSecret 和轮询间隔。测试设备名称为 Sluice quota probe。
2. 用户在官方页面批准；按返回间隔轮询本次 `/token` 路径，返回200和控制/推理
   两种Key。仅使用控制Key继续查询，未使用新推理Key调用模型。
3. `GET /api/v1/workspaces/current` 返回200，取得实际工作区和目录成员标识。
4. 对该工作区发 `GET /api/v1/workspaces/{id}/billing/preflight` 与
   `GET /api/v1/workspaces/{id}/wallet/balance`，均返回200；同时发送一致的
   `x-vela-workspace-id`。未猜测或枚举其他工作区。
5. `GET /api/v1/billing/summary` 返回200。preflight中的工作区与请求一致，
   工作区目录、preflight、钱包的成员标识三者一致。

实测响应包含可用的 Go Coding Plan、两个窗口、原生整数credits、resetMode与
resetsAt；钱包具有billingScopeVersion=2，摘要返回active订阅状态和明确汇率。
实际额度、余额、账号范围指纹只保存在工作区 diagnostics 的0600脱敏记录中，
不写进Git源文件。两次相邻读取的窗口用量有变化，说明外部用量在更新；本探测
自身的模型生成请求数为0。

本次两个窗口的 resetMode 都为 `anchored_recurring`。客户端应按实际返回的
mode和重置时间显示，不能按“5小时必从首次使用滚动”或固定星期推算。
未指定model的preflight返回modelCovered=null和funding提示，因此该提示不能
用于断言所有模型都将走钱包或保证后续请求准入。

这将控制Key路线从“源码/第三方报告可行”提升为“本次用户批准账户已实际通过”。
它不证明所有角色/套餐/地区都支持，也未验证Key远端撤销。新推理Key未被使用且
已从临时探测状态中移除；控制Key仅留在本地0600临时文件，未写入OpenCode或
Sluice正式配置。OpenDesign正式接入仍需独立的设备登录/控制凭据与工作区
绑定，现有推理Key字段不能兼作控制Key。

## 12. 仍未知与完成记录

仍未知：线上是否另有新私有端点；推理Key只读scope何时上线；设备Key实际TTL/refresh/revoke；工作区头在各部署是否必需；团队/成员/角色的完整权限矩阵；当前CLI最低兼容版本；Sluice机器安装/登录状态；不同出口的风控与服务限频；真实账号跨窗口/账期/自动充值的行为。

本次完成：四个仓库的指定/当前源码核验、HEAD漂移核对、两个官方issue与社区#313状态/讨论读取、相关测试真实性检查、官方额度规则浏览、无凭据GET实际响应及失败边界记录、用户指定API Key认证实测及无效Key对照、本文档编写。除用户指定的 OpenCode opendesign 条目外未使用其他真实凭据；第11节已执行用户明确批准的设备授权；未执行模型请求、付费请求、安装、提交或推送。
