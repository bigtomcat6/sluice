# System One native-only 设计

状态：范围及 D1–D4 已全部裁决（thinker `ses_e2cc83f0affekx0MvK1Hw5Ypyb`）；ready，无待批准设计决定。用户已选择本 item「先落地、长验证并行」。
基线：PR #75 已 squash 合并；当前 `feat/system-one-native-only` 基于 `bcb5ca60bcf7185308dfc37a6cad23ace5349295`。

## 目标与完成标准

- 显式原生客户端可经 Core 将标准 System One request 发给配置的 System One provider，并收到原生普通 JSON answers。
- `system-one` 是 decision 协议，不是第六个可双向转换的 conversation codec。
- 客户端 `model` 仍选 route；provider 的 saved public model / upstream name 决定实际发送型号。
- 配置、鉴权、隐私、持久化 attempt、取消、有界 relay、commit 与内容无关遥测均走现有边界。
- 离线真实 Core + fake HTTP 证明原生成功、跨 family 零发送拒绝、安全失败和真实 attempt/usage/model 事实。
- 原五协议的 25 对 × 4 场景（100 场景）保持通过，不扩大为 36 对 conversation 矩阵。

## 不触碰

- 不做 System One 与 Chat / Responses / Messages / Gemini / Ollama 互转，也不把 state 塞入 message IR。
- 不做 stream、Vercel / Vercel-eval / Cloudflare envelope、Ark beta header、自动决策路由、effort scoring、服务端工具、OAuth 或账户枚举。
- 不改既有 Chat raw 语义、五协议 continuation / TTL、health policy、生命周期协调器、DB migration 或 frozen TUI v2。
- 不运行 live / paid call、不读写真实用户状态、不安装、不发布、不 commit / push；保留并排除 `tart-ci-results/`。
- 不修改 `2026-11-12-multi-protocol-gateway` 历史 spec / plan。

## 证据与 provenance

- 当前 owning files：`internal/protocol/{protocol,convert,wirejson,usage}.go`；`internal/configured/{path,routing_graph}.go`；`internal/gateway/{native_request,native_selected,native_relay,relay}.go`。
- Admission / attempt：`internal/app/dispatch.go`、`internal/session/{identity,router,failover}.go`；基线所有 generation 请求都要求 session header，且 `Begin` 会写 turn binding；本扩展仅对 decision 放宽 header，见 D1。
- Privacy：`internal/privacy/{service,engine,native_paths}.go`；当前普通 response restore 面向 conversation Parts，不能冒充 decision restoration。
- 固定比较源：`github.com/bigtomcat6/model-router` 的 commit `52b8b4b3c2a40159547e4787de8442466c1c559b`，仅用 `git show` / `git grep` 读取，不使用其 dirty 文件。
- 已读取该提交的 `internal/protocol/systemone.go`、`systemone_test.go`、`wirejson.go`、`usage.go`、`protocol.go`、`docs/protocol-conversion.md`、`docs/providers/readiness/typesafe.md`、`THIRD_PARTY_NOTICES.md` 和 `LICENSE`。
- 比较源为 Apache-2.0 仓库；其 protocol 文档称只对照 Magpie `14f6d10de086a4d0b74d4a82d16fa1fa6a30f543`（MIT），未复制其 source；本次未独立核实这个上游声明。
- 当前 checkout 的 notices 已列 Magpie privacy 改编和 MIT 文本，但没有上述比较源的「protocol reference-only」段；不能把旧文件的声明当成当前已审计事实。
- 最小方案是在当前 strict JSON / raw writer 上按本文 wire facts 新写 native validator 和手写 synthetic fixtures，不移植旧 variant / confidence / likeliest 框架；这不是未经阅读参考代码的 clean-room 声明。
- 实施时在现有 `THIRD_PARTY_NOTICES.md` 追加准确的比较源、固定 commit、实际参考/复制范围；如改为复制或改编任何实现/测试，先核实该文件真实来源并按文件记录、保留所需版权及 license，不能沿用未核实的「未复制 Magpie」声明。

## 固定试行 wire profile

下列是已核实的参考行为，不是当前 TypeSafe / Jev HTTP 兼容资格。

| 位置 | 已核实事实 / 本次支持边界 |
| --- | --- |
| Endpoint | 原生 `POST {base}/systemone`，Bearer；文档 base 示例 `https://api.typesafe.ai/v1`，不是默认地址或自动探测目标 |
| Request | `{model,state,questions}`；非空 model string；state 必须为 object，允许为空及任意严格 JSON 子值；questions 为非空 name → question object |
| Question | 必需非空 type string；instructions 可省略，非 null 时须为 string；criteria 非 null 时须为 object 或 array |
| `choice` | criteria 必须为至少两个成员的 object；参考未验证每个 description 的 JSON 类型 |
| `score` | criteria 必须为 array；参考未要求非空、固定层数或元素类型 |
| `noul` | 参考未要求 criteria；非 null criteria 仍受 object / array 形状检查 |
| Response | answers 必需为非空 name → answer object；model 可省略；单个 answer 至少有非空 choice string、score number、noul number 之一；type 可省略，非 null 时须为 string |
| Numbers | score / noul / confidence 若存在且非 null须为有限数；probabilities 是 option → 有限数的 object，每值在 `[0,1]`；参考未强制概率和、confidence/noul 的 `[0,1]` 或 answer 与 request 的逐项对应 |
| Usage | 顶层 usage 的 input_tokens / output_tokens；非负 int64；缺失/null 保持 unknown；没有 cache counter 证据 |
| Error | 参考把非 null 顶层 error 当失败；没有已验证的实际厂商 error code/type 词表或真实 HTTP fixture |

- 本次 request 只接受顶层 `model/state/questions`、question 的 `type/instructions/criteria` 及三种已列 type；其他 request 字段或类型在发送前报 unsupported，不继承参考允许未知扩展透传的行为。
- 顶层 `stream` 即使为 false/null 也明确拒绝；不接收 stream endpoint 或 query 开关。
- state 内的业务字段不受协议字段白名单限制；不能因同名 `model`、`signature` 等键猜测协议语义。
- response 以参考的原生 answers 最小形状验证，未知附加成员原样保留；不补 type、confidence、model、answer、finish reason 或 usage。
- response model 的缺失/无效和 usage 的缺失/无效只影响 observation，不让有效 answers 失败；这是当前 Core 的 telemetry 合同，刻意不照搬旧 codec 的 fatal invalid-usage 行为。
- 数字及未改动值保持原始 JSON token；禁止经 `map[string]any` / float64 再编码 body。

## 最小数据链路

1. 精确本地入口为 `POST /v1/systemone`，不加 `/systemone` alias；沿用 raw URI、method、Content-Type、Host / Origin、并发与 data Bearer 验证。
2. `protocol.All()` 包含六个描述；新增明确 conversation / decision family。所有 conversation conversion/stream factory 仍不注册 System One；conversation-only fixtures 按 family 取原五个，不能删除原有矩阵格。
3. `ValidateNativeRequest` 验证 profile、route ID，冻结 `Stream=false`；不从 state 推断 session、turn 或工具结果。Session 方案见 D1。
4. 在 admission 冻结实际起点、public model 和 dedup plan 后，在 `StartTurn` 和任何网络发送前检查按 frozen public model 过滤后的全部候选（不只前 N，也不扫描全 provider）的 family；只要任一候选与入站 family 不同，就以 400 `unsupported_feature` 终止整个请求，零 upstream sends。
5. 不因不兼容候选另选 primary、跳过候选或修改 plan；普通 conversation 的五种协议互转继续有效。混排配置不新增一个静态路由 authority，也不改变用户 pin/schedule。
6. `ValidateSelectedRequest` 对 SystemOne→SystemOne 走独立 raw validation / assembly；源或目标只有一边是 System One 必须拒绝，包括直接 helper/relay 调用。
7. 先应用现有 provider → model → endpoint overlays，再强制写 frozen wire model、严格验证有效 profile；不注入 Chat `stream`、max_tokens、thinking、precision 或 reasoning 字段。
8. 不默默丢弃配置的非 follow thinking 等不可表示语义；在发送前拒绝。System One 无已验证 token-limit 参数：配置中的模型 limits 保留，但不声称能强制厂商生成 token 数或估算 state token；可表达的非法请求参数照常拒绝。
9. 每个实际 target 的 privacy preparation、credential resolution、最终 body validation 和 frozen-stream 屏障保持原顺序；D3 不得用未经支持的默认 walker 裸发。
10. Upstream 仅 saved canonical base + `/systemone`，只注入该 provider 的 Bearer；不继承入站 data token、native/vendor beta header 或 Chat template。沿用 outbound transport 的 User-Agent 和 `X-ModelRouter-*` 隔离。
11. `Relay` 保留现有 watcher / timeout / body-close / commit gate；在普通模式分派到专用 raw System One relay，不经过 conversation response IR。
12. 成功响应须是 application/json；完整 bounded read、strict JSON、answers validation 后才单次 commit/write；首版无 masking/restore，非 nil restorer 防御性拒绝。HTTP 200 error envelope、plain text、SSE、畸形/超限/truncated JSON 都本地失败，不 fallback、不伪造成功。

## Response / error / observation

- Request 8 MiB、普通 response（恢复后同样）32 MiB、错误完整 body 64 KiB；沿用现有 depth / Unicode / duplicate-key 检查和取消/读写超时，不增加 HTTP client。
- 有效 answers（包括 score=0 / noul=0）是 business output，不要求生成普通文本；完整 downstream write 成功后才有 semantic timing / BusinessSuccess / candidate recovery。
- 短写、断连、取消、timeout、privacy failure 或 metadata barrier 失败均不得有成功事实；cleanup / finalization 仍由现有 owner 完成，不网络 replay。
- 返回原生 `model` 保留实际上游声明，不重写成 route/public model；观察与本 attempt 发送名比较，不宣称验证真实权重。
- `usage.input_tokens` → prompt，`output_tokens` → output；cache/reasoning 未知，不填 0；负值、分数、溢出等使 usage observation invalid，不改原 answers body 或伪造 token。
- Router 自有错误固定为 JSON `{"error":{"code":"<safe code>","message":"<fixed safe message>"}}`；这是本地错误合同，不冒充已验证的厂商 error schema。
- 不透传厂商错误正文、header 或 prose；新协议不复用 Chat 文本匹配或别家 error code 词表。
- 非 2xx 只使用现有有限 HTTP status 分类；普通 400/422 不 fallback。HTTP 200 顶层 error 只作为 representation failure，不把正文数字提升成 HTTP status 或 health/fallback 证据。
- History / attempt / privacy journal summary 使用现有无正文投影；state、questions、answers、凭据和原始 session 不进入全局日志、snapshot 或 DB telemetry。专门认证的 privacy detail 仍遵守现有实例内有界保留合同，不新添正文出口；blocked/disabled/exempt 不制造 mapping/capture 或可读外发正文。

## Control / GUI 兼容

- provider.protocol 是唯一可写 authority，新增 canonical `system-one`；snapshot 只读 api 同名。未知、alias、缺失仍 fail closed。
- 保持 router document v6、control v3、server TOML v4、现 SQLite schema；format identity 单独见 D4，不因此自动新增迁移。
- 非 Chat 的 preset:null / explicit base、拒绝 Chat-only provider 字段、catalog unsupported + 零 discovery sends 直接复用。
- OpenAPI、Go DTO validation、GUI schema / decoder / config client 同步扩展；Rust 当前是有界固定 config GET/PUT 字节传输，测试其保真和敏感字段边界，不凭空新增 Rust config DTO。
- GUI 选项和详情标明「System One · 原生 decision · 非流式 · 不与对话协议互转」，显示 base/path 示例，不自动改 base/model/key 草稿；等待 matching snapshot/revision 才标生效。
- GUI / README 明确「System One 尚不支持 masking」及 enabled 非豁免请求会被阻断；不自动关闭策略或声称已保护。Header 可省略，但 headerless 每请求占共享 binding 配额，见 D1 试行资源限制。
- 旧五协议 Core 对 System One PUT 严格 400，不能部分保存；新 GUI 不把 router_version:6 当成其已支持 System One 的证明，保存失败不乐观生效、不自动重试。不为试行新增 capability endpoint。
- 旧 GUI 读到未知 api/protocol 保持现有安全拒绝；新 GUI 仍能读只含五协议的现有 v6。Rust 不把 control token / saved key 送进 WebView。
- 新 enum 配置不能承诺直接降级旧 Core；旧五协议 v6 document 不改写，空 verified pairings 和新旧 format identity mismatch 均维持拒绝自动切换。

## 已裁决的四项合同

以下为确定要求，不保留备选分支，也不再请求批准。

| ID | 确定行为 | 边界 / 影响 |
| --- | --- | --- |
| D1：decision identity | Session header 可选；完全无 header 时生成随机 request nonce，有合法 header 时使用其关联值。独立 HMAC domain `local-llm-router/v1/decision-endpoint-session`，依次 length-prefix route ID、source（`request` / `header`）、value；一次生成并冻结至所有 admission 重入/attempt 结束。 | 同 alias 重复即使同值拒绝；跨 alias 同值接受、异值拒绝；空/逗号/非法值拒绝而非降为 headerless。state 不参与 identity，client marker 仅 observation；原五协议 HMAC 不改。`new_turn` 仅独立请求记账，不凭旧 binding/TTL 选目标，不提供 conversation continuation；保留容量/finalization/cleanup。Headerless 每请求占现有共享 10000 binding / 14 天保留配额；满时安全拒绝，不为它驱逐 chat，明确此试行资源限制并测试。 |
| D2：显式 native 请求的重试 | 复用 route.attempts 的 N（1–4）和既有完整 HTTP rejection 才 fallback 的合同；检查上述全部实际冻结候选。 | N 是 distinct real sends；cooling skip、N=1 绕 health gate、all-cooling 原规则不变。普通 400/422、200 error、cancel、transport/read failure、commit 后都不 next；不新增 incompatible/privacy skip。旧自动 decision/scoring 的 consent/noRetry 不适用于本次显式 native 请求。 |
| D3：privacy 初版 | Policy unavailable 保持原 error；enabled 且实际 target 不符合现有 `providerExempt` 时 400 `privacy_blocked`，该 target 零发送，终止请求而非跳到豁免 provider；off / 原合格本地 exemption 正常 raw native。 | Guard 在 mapping lease/walker 前；所有 Prepared 关闭，无 capture/mapping，非 nil restorer 防御性拒绝。后一个 target 被 block 不抹除此前实际 send 事实；测试真实 Service 的 policy 状态、错 provider/地址、后 target block 及无正文泄露。首版不实现 criteria/state 字符串扫描或答案恢复，不自动关策略、不伪保护。 |
| D4：format identity | Router JSON 数字仍 v6，format identity 改为 `router-json-v6+system-one-v1`；只同步 owner、current fixture 和 contract chain。 | 新旧 identity 不得误判 SameFormat；control v3、TOML、SQLite、session-binding identity、空 pairings 不变；无真实迁移，不改 coordinator，不改写旧五协议 v6；不能承诺新 enum 配置直接降级旧 Core。 |

## 假设、验收与试行边界

- D1–D4 已全部 settled；无新增 contract 缺口时 controller 可立即分配 implementer。
- 本地 `/v1/systemone` 是 Router 的标准 v1 入口选择，非新 vendor wire 变体；upstream path 始终只追加 `/systemone`。
- 当前真实型号名、Bearer 权限、当前供应商对 criteria 元素/answer type 的要求及实际错误形状均待独立试行，不阻止 native 基础实现落地。
- synthetic fixture 不得被标成 Jev/vendor 实测资格；paid/live trial 需要另有授权，本任务不执行。
- 目标检查见配套 plan；本次文档任务未运行产品检查。
- 本 item 已选择「先落地、长验证并行」：定向闭环/安全检查通过即交付 trial source；约一小时完整并发验证独立继续，不作长等待前置、不再询问。不因此授权 commit/push/install/live。
