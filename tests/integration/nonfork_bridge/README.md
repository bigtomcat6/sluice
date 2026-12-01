# Non-fork OpenCode bridge prototype

> **HISTORICAL / NARROW FIXTURE — NOT PRODUCT ACCEPTANCE.**
> This directory predates the shipped product resource. It uses a fake
> selection CAS, a narrow public-context adapter and a prototype provider. It
> must not be cited as current managed-product acceptance. The current
> full-Host/product entry is
> [`tests/integration/managed_switch`](../managed_switch/README.md).

这是已批准的**隔离 fake 原型**：只新增本目录，不 fork 或修改固定 OpenCode 2.2.5 源码，不修改
shipped plugin/UI/Core Go/contracts/current docs/旧 proof/deps，也不产品化。它验证「同一
OpenCode 进程内的 managed Responses provider + 真实 loopback bridge + 三订阅 method + 真实
Router strict API 分支」的最小闭环。

Profile 纯模块最初由 Profile owner 提供：`contract.ts`、`profiles.ts`、`portable.ts`、
`profile-fixtures.ts`、`profiles.test.ts`。本目录其余文件由 Core owner 提供。本轮 material
review fix 由单一 owner 集中处理跨文件接口/生命周期，因此同时改了两侧的 affinity、raw
history 校验和对应测试；仍然只通过稳定 public exports 接线，没有改固定 OpenCode 源码。

## 运行

```sh
OPENCODE_PROBE_ROOT=/path/to/read-only-probe \
  sh tests/integration/nonfork_bridge/run.sh
```

- `OPENCODE_PROBE_ROOT`（必需）：含 `node_modules/`、`probe/`、`probe-v3/`、
  `probe-v4/preload.ts` 和固定 OpenCode 2.2.5 源码的只读探针树。
- `NONFORK_BRIDGE_TMP`（可选）：run root 父目录，默认 `${TMPDIR:-/tmp}/opencode`。
- `ROUTER_BIN`（可选）：预构建 wrapper；否则 `run.sh` 用现有只读
  `tests/integration/strict_loop/routerwrapper` 构建真实 Go Router。

每次 run 新建一个 `mktemp` 目录并保存：

- `summary.json`：status、命令退出码/耗时、source identity、每个 scenario 的
  actual wire / resolver 标签 / bridge gate counts / public session events。
- `source-identity.json`：base commit、branch、probe 固定源码路径、本目录文件 SHA-256。
- `commands.tsv` + `profiles.log`/`unit.log`/`scenario.log`。
- `harness-report.json`：完整 trace（只含 synthetic body、connection/account 标签和
  secret-present/match 布尔；不写 capability、handle、access token 或真实凭据）。
- `router-live.log`、`router-state/`、cap/pending 文件均在该 run root 内。

## 真实执行 vs fixture

真实：

- 固定 OpenCode 2.2.5 的 `PluginModule.load`/`Host.load`、真实 `PluginHooks`、官方 Promise
  adapter、`SessionRunnerLLM`/`SessionExecution`/`SessionInbox`/SQLite/projector/tool loop。
- 真实 `Provider.Service.transform`/`Model.Service`/`ModelResolver` 注册链：managed provider
  由 plugin setup 通过公开 `ctx.provider.transform(editor.add(...))` 注册，transform 直接接到
  Core `Provider.Service.transform`；harness 不再旁路预装。provider 通过 `file://` 包由
  `Provider.loadPackage` 动态加载，`ModelResolver` 调用 `model(modelID, settings)`，不是 mock
  registry。
- plugin setup/cleanup 真正拥有本 scope 的 capability、bridge listener、provider
  registration、hooks 和 binding 生命周期；unload 用真实 plugin scope close，reload 用
  `PluginModule.load` + 新 scope/epoch。旧 URL、cap、handle 不能复活，关闭只影响本 scope。
- 真实 `ctx.session.get` 公开 session 数据用于 `SessionAffinity.get` 规则
  (`parentID ?? fork.sessionID ?? id`)；`session-id` 是 affinity，`thread-id`/
  `x-client-request-id` 仍是 session ID。真实 `Session.switchModel` 写入 managed model，并
  回读 `SessionStore`；默认 model 被显式设成 native trap，仍没有 fallback。
- 真实 loopback HTTP bridge（`Bun.serve` 127.0.0.1:0）和真实 Go Router data/control
  listeners、pairing、selection CAS、strict claim/release、strict data edge。
- `@opencode/ai/protocols/openai-responses` 是固定 `packages/ai/package.json` 的公开
  export，按正常 provider package 路径加载；没有 harness alias。
- Profile owner 的 `validatePortableHistory` 在 canonical history lowering 前调用；
  `buildProfile`/`mapRequest` 在 bridge gate 之后调用；未知/不可无损解释字段 fail closed，
  不静默剥离。portable 检查先验证原始对象结构，再跑真实 `Message` Schema decode，避免
  constructor 先把 `phase`/`stateRefs` 等 excess property 吞掉；tool arguments/result 内的
  任意 JSON key 不按关键字扫描。
- late API claim 跨 close：claim 的 AbortSignal 与请求 race；close 后到达的已知 receipt
  一定 release，且不写 binding、不发 strict data。claim 结果不确定时 seal，不回当前选择
  重领。cleanup release 使用新请求，不复用已 abort 的 signal。

Fixture：

- 选择权威是仅含 non-secret metadata 的文件 CAS（`fake-selection.ts`），不代表 Core 产品
  schema，也不声称 GUI→Core 订阅产品闭环。
- `FixtureResolver` 只替换公开 `Integration.connection.resolve` 的返回值，仍由真实
  Integration service 持有定义/连接；记录 input connection、method、synthetic generation、
  `refreshCount: 0`。这不是 real OAuth refresh PASS。
- 三方法 backend/header/model policy 由 Profile owner 按固定源码实现；loopback fake
  upstream 只代替真实 api.openai.com/chatgpt.com 网络。
- 所有 credential、account、prompt、tool 输出、Router key/token 均为合成值；env-i +
  私有 HOME/XDG/TMP/DB/project，网络仅本次 run 自建 loopback。`probe-v4/preload.ts` 拒绝
  非 loopback fetch。
- 非 proof path 的 `AISDK`、`Npm`、`Image`、`Plugin.awaitActivation`、instruction discovery
  和 `SessionModelTransport` 用 inert/fail-fast stub：managed 路径是 `file://` provider
  package + HTTP Responses，不会调用它们；若被调用会显式失败，不会静默换路。WebSocket
  路径未实现，provider 只构造 HTTP route。
- harness 的 public host 是**窄 public-context adapter**：`provider.transform` 直接调用真实
  Core `Provider.Service.transform`，`session.hook` 调用真实 `PluginHooks`，`session.get`
  读取真实 `SessionStore`；未用的 domain 是 inert/fail-fast。它不是完整
  `PluginHost.make`（不 boot 全部 Core server services），但没有 mock Provider registry，
  也没有用 fixture 注入 expected registration。
- late-claim 单测的 control/data 端点是本次 run 自建的 loopback HTTP server；它验证真实
  fetch/signal/release 时序，不是真实 Core 并发压测。

## 架构接线

- 固定 `modelrouter-managed/modelresponses`；activation `enabled`，不设 canonical openai，
  不关联 native OpenAI integration/sourceConnection。provider settings 只含 loopback
  baseURL、cap file 路径、非 secret scope 和 `include: []`；cap 内容在包内读取，不写入
  settings。
- plugin setup 顺序：创建本 scope capability 文件 → 启动真实 `Bun.serve` bridge →
  通过公开 `ctx.provider.transform(editor.add(...))` 注册 managed provider → 安装
  `prompt`/`context` hooks。任一步失败都 rollback 本 scope 的 listener/registration/hooks。
  `disable_hooks` 仍创建 bridge/provider，但 mandatory gate 保持 false；请求在 binding
  缺失时 fail closed。
- cleanup 顺序：disable hooks → seal 本 scope turn identities → 停 hooks → 关闭 bridge
  gate、seal/revoke bindings、abort inflight、停 listener → dispose provider registration。
  同一 runtime reload 使用新 epoch；旧 turn record 保持 sealed，旧 handle 不在新 bridge，
  旧 URL 已关闭。新 root 正常读新 pending 并创建新 binding。
- context hook 每 step 把本次 `options.managedBinding = {handle, epoch}` 放进 request
  providerOptions；managed provider 的 route headers 回调把它变成 bridge-only header。
  不依赖 `http.request` hook 修改请求。builder 不会把 `managedBinding` 当 wire 参数。
- bridge 只接受 `POST /v1/responses`，顺序检查 closing/cap/scope/epoch/hook ready/
  binding/session/wire primary，之后才 resolver 或 claim 或 upstream。
- 订阅：bridge 把 wire body 的 `model` 从 managed model 重写为**冻结 target 的 model**，
  再交给 `mapRequest`；`mapRequest` 仍要求 body.model == frozen target.model。canonical
  URL 只允许 `https://api.openai.com/v1/...` 或
  `https://chatgpt.com/backend-api/codex/...` 映射到本次 loopback fake host，不能由选择
  注入任意 URL。
- API：bridge 用真实 scope capability 调真实 Core claim，比较 receipt 的
  endpoint/provider/model/config_revision 与冻结 expected target（不是 latest pending）。
  不一致即 release + seal，零推理外发；release 失败也 seal，不换 target 重试。一致时用
  strict handle 调真实 data edge；OpenCode wire body 原样转发，Core 执行真实 strict
  provider/credential snapshot/claim。
- `prompt` hook 只登记公开 messageID；`context` 只从真实已登记 human messages 找根，
  synthetic 永不成为根。第一次实际 context 才读 pending 并冻结；同 root 的 tool
  continuation/retry 复用同一 binding，新 root 才读下一 revision。每 request key 只存在
  本次 event options，不使用 runtime default/session-last-binding 槽。
- `context` 同时通过真实 `ctx.session.get` 取公开 session 信息，按固定
  `SessionAffinity.get` 规则得到 `affinity`；binding/TurnRecord/SessionIdentity 都携带
  这个值。`msg_*` human root 只用于 history root，不是 `session-id`。
- bridge 在 body read、resolver 返回、claim 返回、strict forward 前都重新检查
  closing/listener/binding/expiry/hooks/session；任何异步边界后失效都不发新 data。
- API claim 使用 signal race；close 后 receipt 晚到通过 `onLateClaim` release，绝不赋给
  `binding.apiHandle` 或调用 strict。receipt mismatch 仍 release + seal；claim 失败/不确定
  也 seal，不重领。
- portable history 先检查原始 message/part/providerMetadata 结构，再 decode；原始对象里的
  `phase`、`stateRefs`、`native`、cache/metadata 等 excess/state 字段 fail closed，且不修改
  输入。
- reload/close 顺序：先关闭 gate/revoke/seal 本 scope binding，再 abort 本 bridge
  inflight，再停 listener；不触碰其他 scope。无法恢复 same identity 的旧 root 在
  bridge epoch 变化后拒绝，不读取新 pending。

## 验证矩阵（本次实测）

`run.sh` 实测：`profiles` 24 pass、`unit` 13 pass、`scenario` 4 pass（15 scenarios），
exit 0，约 3s；`trap_loads=0`。scenario 的 actual wire：

| scenario | actual wire (server/account) | resolver (account/generation) | bridge |
| --- | --- | --- | --- |
| token-sharing reverse/forward | openai/a, openai/a, openai/b | a/1, a/2, b/1 | 3 request, 3 upstream, 0 reject |
| browser reverse/forward | chatgpt/a, chatgpt/a, chatgpt/b | a/1, a/2, b/1 | 3 request, 3 upstream, 0 reject |
| headless reverse/forward | chatgpt/a, chatgpt/a, chatgpt/b | a/1, a/2, b/1 | 3 request, 3 upstream, 0 reject |
| api→subscription | router-a, router-a, chatgpt/b | b/1 | 1 claim, 3 upstream, 0 reject |
| subscription→api | chatgpt/a, chatgpt/a, router-b | a/1, a/2 | 1 claim, 3 upstream, 0 reject |
| missing plugin | — | — | 0 request, 0 resolver/upstream, `provider.no-route`, trap 0 |
| hooks disabled after reload | openai/a（成功轮） | a/1 | 1 request, 1 `missing_binding`, 0 new upstream |
| unload after success | chatgpt/a（成功轮） | a/1 | 1 old request, 0 new request/upstream, `provider.no-route` |
| reload + old binding replay | chatgpt/a（成功轮） + chatgpt/a（新 root） | a/1, a/1 | 3 new-bridge requests: 1 scope_mismatch + 1 unknown_binding + 1 new root; 1 new upstream; old URL unreachable |
| bridge gone | — | — | 0 request, 0 resolver/upstream |
| missing managed model registry | — | — | 0 request, 0 resolver/upstream, trap 0 |
| Core receipt mismatch | — | — | 1 claim, release, 0 inference send |

订阅 wire 的 `session-id` 是公开 session affinity（root 场景为 `ses_*`），不是 `msg_*`
human root；`thread-id`/`x-client-request-id`（token-sharing）仍是 `ses_*` session ID。
`reload` 的旧 URL replay 记录为 unreachable；新 URL 用旧 scope 得 401 `scope_mismatch`，
用新 scope + 旧 handle 得 409 `unknown_binding`，均 0 新 upstream。旧 binding 不会因为
同 runtime reload 而复活。

订阅场景的 trace 还记录 `pending.select`：reverse 顺序下 U2 的 prompt 已登记后，pending 从
revision 0/A 切到 revision 1/B；随后 U1 continuation 的 resolver 仍是 A 且 generation 从 1
变为 2，直到新 root 的 `turn.freeze` 才使用 B。这个 generation 是合成计数，不是真实 OAuth
refresh。

`unit` 覆盖：文件 CAS/stale revision/secret metadata 拒绝；cap/scope/session/binding/wire
失败在 resolver/upstream 前拒绝；bad method/bad credential profile 零 upstream；两 Location
隔离且 close A 不影响 B；reload 后 stale epoch/handle 拒绝；API receipt mismatch/release
failure seal；context root/synthetic/sealed-old-root 不读新 pending；cap 文件私有模式；
public parent/fork/session affinity 规则；late claim 跨 close 的 release/zero-strict 竞态。
`profiles` 新增不经过 `Message` constructor 的 raw object negative 对照，以及 tool
arguments/result 任意 JSON key 正向对照。

## 未证明 / 边界

- 不证明真实 OAuth refresh；`refreshCount=0`，resolver generation 是合成计数。
- 不证明 GUI→Core 订阅选择产品闭环；fake pending source 不是 Core schema。
- Core claim 没有 expected-selection-revision 字段，原型没有伪造该字段；只核对 claim
  receipt 与冻结 expected 的 provider/model/endpoint/configRevision。
- 不证明安装版 OpenCode loader、桌面/CLI UX、真实账号/配额/网络、真实 cancellation/retry
  策略、跨进程持久化或重启恢复。
- 不证明完整 `PluginHost.make` server boot：harness 使用窄 public-context adapter，只把
  `provider.transform`/`session.hook`/`session.get` 接到真实 Core service；未用 domain
  仍是 inert/fail-fast。managed provider registration 本身没有 mock，也没有 harness
  pre-install。
- `missing-plugin`/`unload` 现在在 model resolution 阶段明确 `provider.no-route`，因为
  provider registration 已真正随 plugin scope 移除；它们不再到达旧 bridge 的
  `missing_binding`。`hooks-disabled` 仍创建 bridge/provider，但 mandatory gate 关闭，
  因而得到 `missing_binding`。
- API target 的 endpoint/model 固定为 `modelresponses`；这是当前 managed model 与 Router
  公开 model 相同的原型约束，不是产品 schema 扩展。
- 真实 canonical history 若出现 profile 不支持的 phase/encrypted reasoning/native 等字段，
  本实现按设计拒绝；本次合成场景没有用剥离语义内容来换取绿。`receipt-mismatch` 场景日志中
  的 provider ERROR 是预期的 fail-closed 记录。
