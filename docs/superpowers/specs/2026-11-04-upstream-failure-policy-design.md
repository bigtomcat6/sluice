# 上游失败分类、受控切换与分级冷却设计

- 日期：2026-11-04。
- 状态：**书面设计及 §11 已获用户批准（2026-11-04）；实施计划已获用户批准（2026-11-05）**。当前实现状态：`READY_FOR_PR_WITH_ACCEPTED_FAST_RISK` —— 源码与测试已实现、独立 code review PASS；提交 `74c804f9569b03d788c7a5f4fd42aab4917ea8d0` 上 `verify race`/`verify integration`、GUI/native 检查通过，但 `verify fast` 在同一提交先 exit 0、后 exit 1（仅未触动的 `internal/supervisor`），两次低负载重试窗口均超时未执行；用户于2026-11-06明示接受该未决风险以准备PR。PR/CI/合并仍待处理，未发布、未安装。本节仅更新状态元数据，上文书面设计与批准语义不变；真实命令、退出码与剩余阻塞见[证据文档](../../evidence/2026-11-04-upstream-failure-policy.md)。
- 本文只确定目标行为和验收边界，不是实施计划；实施授权以配套计划为准。提交、安装、修改用户配置或实时／付费请求仍须各自授权。
- ModelRouter 核验基线：`729a4fec261e819ac748af80c066dd77aac8c456`，隔离工作树 `failure-policy-design`。未使用并行协议转换工作树作为依据。
- Magpie 独立参考基线：`fbeed7e7f73d580f650a42c372ba3607e6544a16`。参考源码／测试不是当前 ModelRouter runtime，也不是任何供应商兼容性或实测通过证明。
- 本文有意提出修订现有 HTTP failover 白名单；当前 [AGENTS.md](../../../AGENTS.md)、README、API 和生产代码不随本文修改。配套[实施计划](../plans/2026-11-04-upstream-failure-policy.md)已获用户批准（2026-11-05）；设计文本本身不修改实现。
- 书面核验新增的兼容性发现见 §11：现有 capabilities 有严格版本／状态列表校验，不能把“不新增字段”误写成“不需要契约适配”。该节已包含在用户于 2026-11-04 的书面设计批准中。

## 1. 目标、取舍与非目标

目标是让显式 failover 能处理更多真正可由另一提供商承接的拒绝，让重复失败的候选得到有限避让，并向客户端说明安全、具体且不冒认原因的失败信息。单凭 HTTP 402 不断言余额不足；跨请求避让和当前请求重试是不同授权边界。

比较过的方案：

| 方案 | 收益与限制 | 结论 |
| --- | --- | --- |
| 仅可信语义允许新增 fallback | 误伤少；空正文、HTML、未知 402 仍可能反复终止请求 | 不作为完整策略 |
| 状态兜底、语义优先；分类／fallback／冷却分离 | 未知拒绝也有有限出路；范围和恢复由独立证据约束 | 采用，受本文硬门槛限制 |
| 完整迁移 Magpie 调度 | 涉及更多重试、账户池、transport／first-token／replan | 不采用 |

不新增自动探测、账户／pool 发现、第三层池调度、永久封禁、指数退避、新依赖或持久化账户健康状态。不改目标组规则、全局默认目标、public-model 等价声明、隐私处理、使用量口径或订阅额度查询流程。不导入并行协议转换工作，不承诺 GUI 新的细粒度冷却／半开可视化。

## 2. 当前行为与必要依据

以下是核验基线行为，不是本文目标已经实现：

| 当前事实 | 源码／契约定位 |
| --- | --- |
| 默认单次；显式策略最多两次，HTTP 白名单仅 429/502/503/504 | [README](../../../README.md) 的 Passive health and controlled failover；[api/README.md](../../../api/README.md) 的 Controlled failover |
| `Retryable` 同时被当前请求资格和健康冷却消费；直接加入状态会同时引入冷却 | [tracker.go](../../../internal/health/tracker.go) `Retryable`、`Ticket.Finish`；[failover_dispatch.go](../../../internal/app/failover_dispatch.go) `canFallback` |
| 非 429 冷却固定 30 秒；429 的 Retry-After 限定 1–300 秒，默认 30 秒 | `tracker.go` `Cooldown` |
| 身份是四输入 candidate digest，另有三输入 credential digest，不是五元组 | `tracker.go` `Identity`，90–102 行 |
| provider 配置摘要来自 ProviderSpec JSON；存在配置、凭据读取顺序、旧 ticket 防护 | [health_observation.go](../../../internal/app/health_observation.go) `providerHealthConfig`；`tracker.go` `ReplaceProviders`、`ObserveIdentityAt`、`BeginObserved`、`ForgetProviderAt` |
| 401/403 当前记为 auth_error，但 guard 只跳过 cooling；首候选也过 guard | `Ticket.Finish`；`failover_dispatch.go` `candidateGuard` |
| 错误体读取上限为 64 KiB+1 探测字节，须实际 EOF 才能重发；当前只提取 usage | `failover_dispatch.go` `boundedErrorUsage`、`runFailover` |
| failover 终态仅用 safeMessage；映射缺失时变 generic，普通 relay 可输出清理／脱敏后的上游文案 | [dispatch.go](../../../internal/app/dispatch.go) `safeMessage`、`errorMessages`；[relay.go](../../../internal/gateway/relay.go) `clientErrorMessage`、`failUpstreamStatus` |
| 现有部分白名单测试的 expected 调用生产 Retryable，属于循环 oracle | [failover_dispatch_test.go](../../../internal/app/failover_dispatch_test.go) `TestFailoverHTTPWhitelistAndSecondFailureNoThird`，102–119 行 |
| capabilities 当前是精确 v1、max_attempts=2、四状态列表；GUI 同样写死校验 | [control/failover.go](../../../internal/control/failover.go) `serveFailover`；[failover-client.ts](../../../apps/gui/src/control/failover-client.ts) `decodeCapabilities`；[OpenAPI](../../../api/control.openapi.yaml) `FailoverCapabilities` |

现有 [受控 failover 历史证据](../../evidence/2026-10-28-controlled-failover.md) 只证明其命名版本；其 PASS 不适用于本文。[模型兼容路由设计](2026-10-31-model-compatible-routing-design.md) 与当前源码已移除旧 route provider allow-list，不能从更早的 [目标组设计](2026-10-26-target-groups-rule-routing-design.md) 恢复该限制。显式 failover 自己的候选列表仍独立存在。

## 3. 决策边界与内部信息流

逻辑职责分为：有界响应观察 → 错误语义分类 → 当前请求 fallback 资格、独立健康反馈、客户端安全说明三个出口。可复用现有 Core 模块，不要求新增服务、公共接口或通用规则引擎。

内部分类只保留有限类别、证据来源、适用 scope、冷却档位及恢复证明要求；不得保存原正文、任意 vendor prose、key、请求内容或私有 URL。内部 class 不是新的公开 error_code。使用量提取、response-model 观察与错误分类互不替代。

分类优先顺序：

1. 本地失败、取消、transport 等中性事件先截断；HTTP 408 必须是确实收到的上游状态，不能由本地 timeout 冒充。
2. 可信普通参数错误、context overflow、内容策略拒绝优先否决 fallback，且不惩罚上游；即使外围状态是 402 或 5xx 也如此。
3. 用已验证的供应商语义识别临时限流、服务故障、模型／端点／能力限制、凭据失效、账号停用或额度拒绝。
4. 无可信语义时按 §4 状态兜底，明确原因未知。

供应商规则须绑定实际已保存 provider 的可验证 vendor／协议适用条件，不以用户自取名称、相同 key、任意域名子串或响应自称的厂商作为身份依据。规则需同时有文档／可核对的源依据、离线 fixture、其他 vendor 不受影响的反例；合成 fixture 不能单独证明真实供应商语义。

结构化错误码优先于自由文本。限定 vendor、格式和语境的 documented 文案可作为规则证据，但通用 `insufficient_quota`、`credit`、`balance` 等词不足以扩大 scope。没有已验证规则的 vendor 不预装猜测性分类；未知 402 仍可走状态兜底和 C60。本文没有认定任何真实 vendor 的全局 scope 规则已完成验证；实现不得仅凭此矩阵为真实 provider 启用 A300，规则证据须独立满足上述准入条件。

## 4. 错误矩阵

表内“允许”仅表示具备候选资格，不等于必然第二次派发；仍须通过 §5 全部门槛。T30、R、C60、A300 定义见 §6。

| HTTP／可信语义 | 当前请求 fallback | 健康 scope 与档位 |
| --- | --- | --- |
| 401 | 允许 | 证实全 provider 凭据失效才 A300；其他／未知为 candidate C60 |
| 402 | 允许 | 模型／pool／范围不明及未知均 candidate C60；证实适用于全部模型的账户拒绝才 A300；可信临时限流可归 R |
| 403 | 允许，可信请求／内容策略拒绝除外 | 明确全账号停用才 A300；模型权限、区域限制、未知为 candidate C60 |
| 404 | 允许 | 模型／端点不可用或未知均 candidate C60；不判整个账户失效 |
| 408 | 允许 | 默认 candidate T30 |
| 429 | 允许 | 默认临时限流 R；可信额度耗尽改归 C60 或严格满足范围证据的 A300 |
| 500–599，包含未单独命名的 5xx | 允许 | 默认 candidate T30；可信语义可覆盖 |
| 400/422：可信额度、限流、模型未服务、提供商端点／能力限制等 | 允许 | 按对应类别；通常 C60／R，满足严格全局范围证据才 A300 |
| 400/422：普通参数错误或未知原因 | 不允许 | 不惩罚 |
| 任意状态：可信 context overflow、普通请求错误、内容策略拒绝 | 不允许 | 中性，不改罚状态 |
| HTTP 200 内 error envelope／显式流错误 | 不因语义识别新增 fallback | 可验证的上游故障独立按其 class/scope 记账；不把 200 当健康成功 |
| 其他状态、未知协议错误、无法可靠归因的响应异常 | 不新增 fallback | 不推导账户故障；未知协议类不新增冷却惩罚 |

已知请求不适用某 provider，只有其他已授权候选可在不改 public-model、不裁剪／改写原请求意图的条件下承接，才属于“能力限制可换候选”。不能把用户缺字段、无效参数或内容拒绝包装成供应商能力故障。

空正文、HTML、畸形 JSON、重复 key、非法 UTF-8、自由文本、带 prompt 回显的消息不用于扩大 scope。完整且限内的此类 HTTP 错误可按状态兜底；不把正文中的任意词语当证据，也不向客户端反射正文。未知 401/402/403/404 分别保留状态特征作为有限内部类别，不能把两个不同未知状态合并凑 C60 阈值。

## 5. 派发、响应读取与提交硬门槛

- 未显式启用 failover 的请求保持现有单目标、单次派发；可被动记账，但不因新健康策略默认改路或新增默认熔断。
- 显式启用时，首候选与后备均限于准入时冻结的候选集合：当前 admitted provider，加已配置的有序候选，去重并按实际冻结 public-model 过滤。显式配置列表仍至多三个 provider；admitted provider 优先并入后，冻结集合至多四个，不提升两次派发上限。不能因为其他已保存 provider 支持模型就自行扩集合。
- 每逻辑请求最多两次、不同 provider；沿用现有 attempt lease、实际凭据、原始已验证请求、逐目标 Prepare／隐私处理及持久化屏障。局部准备失败不得绕路再发；skip 不增加派发次数。
- 仅完整非 2xx HTTP 拒绝可按矩阵进入另一派发。未 commit、未取消、未超时、非 draining、冻结 authority 仍有效、前次终态已持久化、下一次 StartAttempt 已持久化等条件均须再次检查。
- commit 以现有 CommitGate 的状态／提交尝试定义为准，包含零字节 write 或只写 headers 后的提交；绝不能替换成“还没有语义 token”。transport、取消、local failure、已 commit、HTTP 200 协议／envelope 失败、恢复流程均不新增派发。
- 错误体最多 **65,536 字节（64 KiB）**；额外读取第 **65,537** 字节只为识别超限。恰好 65,536 字节且真实 EOF 可处理；超限、截断、读取错误、只有 LimitReader 人造 EOF 均不得重发。中断读取或本地资源边界失败不进入新语义惩罚路径，不以读到的前缀推导 credential 故障。
- 在上述限内缓冲中一次完成严格解析、usage 提取和内部分类；原始错误字节随请求处理释放，不进入 DTO、日志或重试持久化。成功非流响应复用当前 relay 已有的有界完整验证，不新增第二份完整缓存；成功 stream 按现有单事件界限处理，绝不为了分类读取完整流。
- HTTP 200 内的已识别 error envelope 或已验证 SSE error 事件，其错误语义提取也至多处理 64 KiB，不递归搜索普通模型输出／工具参数中的 error 字样。超出分类界限则保留原协议失败出口和未知原因，不截取前缀扩大处罚；这不改变成功响应／SSE 事件本身的既有大小契约，也不赋予 HTTP 200 重发资格。

恢复不重放网络；attempt 元数据失败的重试仍只是元数据重试。[session/failover.go](../../../internal/session/failover.go) 的 `freezeFailover`、`BeginAttempt`、`FinishAttempt`、`FinalizeFailover` 和 newest-head CAS 所有权边界保持。

## 6. 分级冷却、计数与时间边界

### 6.1 默认档位

| 档位 | 触发 | 时长／范围 |
| --- | --- | --- |
| T30 | 一次有效临时 HTTP 服务故障 | candidate，30 秒 |
| R | 一次有效临时限流 | 默认 candidate；确证全模型限流范围才 credential。Retry-After 1–300 秒，默认 30 秒 |
| C60 | 同 scope、同 class 最近 60 秒内累计两次有效失败 | candidate，60 秒；第一次只记录 |
| A300 | 严格证实全凭据／账号或全模型适用的拒绝，同 scope/class 最近 60 秒累计两次有效失败 | credential，300 秒；第一次只记录 |

R 复用现有 `Cooldown` 的有界解析语义：恰好一个 Retry-After 值、去除首尾空白后至多 128 字节；非负整数秒或合法 HTTP-date；未来不足一秒向上取整，零／过去时间钳到 1 秒，上限 300 秒，缺失、多值、格式无效或超限默认 30 秒。A300/C60 不从自由正文猜测月度结算日或长封禁；不导入 Magpie 的长时间 vendor rest 规则。

### 6.2 计数与续罚

- 计时采用 Core 可注入、单调前进的观察时钟；`t` 是有效终态反馈被接受的时刻，不是请求开始、上游 Date 或正文时间。HTTP-date 仅在解析 R 时换算为有界持续时间。
- “最近 60 秒”为闭区间 **[t−60 秒, t]**；两次相差恰好 60 秒计入，超过 60 秒不计。不是相邻请求或全局连续失败的要求。
- 同一 terminal ticket 对一个确定的 scope/class 最多贡献一次；一次拒绝选择其证据支持的一个惩罚 scope，不同时在 candidate 与 credential 重复凑同类阈值。重复 Finish、首语义输出通知、metadata retry 均不重复计数。不同 ticket 在同一时刻的有效结果仍是两次。
- 未触发阈值时只保留有界近期计数；过期的第一次失败不能帮助之后凑阈值。不同 class 独立计数，不合并、不互相清除。class 来自有限内部集合，不用任意上游字符串建 key。
- 首次达到阈值时，以当前接受时刻加档位时长产生截止时间。已有处罚只可保持或延长，不能被较短新处罚覆盖。多个 class／两级 scope 的有效截止时间取最大值。
- 冷却有效条件为 **now < until**；恰好到期变 unknown。到期保留该 class 已达到阈值的恢复标记：后续真实恢复尝试若仍为同 scope/class，有效一次失败即可续同档冷却，无须重新凑两次；不同 class 依自己的规则处理，不凭旧类立即处罚。
- 覆盖该 scope/class 的有效成功清除其计数、处罚和恢复标记。身份失效、容量淘汰、Core 重启也丢弃相应被动状态。15 分钟统计窗口不冒充健康成功，不自动把未证明恢复的类别标 healthy。
- cancel、local、transport、下游写失败、请求参数／内容策略／context 拒绝均为中性：不计、不重置、不增加处罚；只清理自己持有的资源。健康统计与是否惩罚分开，不靠 errors 总数代替本计数。

## 7. 范围、身份与恢复证明

candidate 身份沿用 HMAC(config, provider, model, key)；credential 身份沿用 HMAC(config, provider, key)。其中 config 是 ProviderSpec 摘要，key 是实际解析内容的 HMAC 输入，不是对外标识。不同 provider 即使 key 相同也不合并；同 provider 不同凭据隔离；修改 provider 配置或实际凭据内容得到新身份。

全 provider 范围是高证据门槛，而不是“401/402 看起来像账号错误”：

- A300 仅用于 vendor 规则确证的全 provider 凭据失效、账号停用，以及明确适用于全部模型的拒绝。R 扩到 credential 也必须满足同样的全模型范围证明。
- `insufficient_quota`、余额／credit 文案不独立证明范围。某些额度只约束一个模型或 Standard/Core 等 pool；缺少可靠 pool 元数据时优先降为 candidate，不建立第三层账户／pool 发现，不先封整个 credential 再异步查询缩小范围。
- 每条 scope 扩大规则必须同时定义对应的恢复证据。不能只设计“怎么扩大处罚”，不设计“什么成功能解除它”。

成功恢复按证据覆盖范围处理：

| 成功证据 | 可以清除 | 不能清除 |
| --- | --- | --- |
| 同一 candidate 的最终有效业务成功 | 该成功确实覆盖的普通可用性／模型故障及对应计数 | 其他 candidate，或未证实属于相同约束的 pool／配额故障 |
| 同一 credential 的真实认证业务成功，且已验证 vendor 规则认定足以推翻全局认证失效／停用 | 对应 credential 认证／停用类别 | 不相关的额度／pool 类别 |
| vendor 已验证的同范围配额恢复证据，来自被动真实请求 | 该明确范围的配额类别 | 另一个模型／pool，或仅凭“某模型还能成功”推测的全局余额 |
| 没有对应恢复证明的成功 | 它实际覆盖的类别；其余保持原处罚直至到期 | 不可万能清零 credential 状态 |

没有可验证全局恢复规则时，不提前解除全局配额处罚；等有界冷却到期，再由真实请求观察。绝不为补足证明发起后台请求或把现有订阅额度轮询暗接成健康权威。

## 8. 成功证据与单飞恢复

### 8.1 业务成功而不是 HTTP 成功

非流式最终成功要求：完整读取且通过现有协议／形状验证，有有效业务结果，无 error envelope，无读写／转换／取消失败。仅 HTTP 200、headers、usage 或空元数据不证明恢复；本设计不因此重新定义这些响应的客户端兼容行为，只是不拿它们清健康处罚。

流式首个语义输出以已有 relay 验证规则为基础：有效正文、配置允许的 reasoning、有效工具函数名称／参数内容；role/start、空 delta、工具 ID/type、usage、keepalive 不算。须经过形状／工具身份验证及必要隐私恢复，并成功写出与 flush；仅在内存中看到一个字段不够。依据为 `relay.go` 的 `hasSemanticOutput`、`toolSemanticOutput`、`markSemantic`，不是另发探测请求。

首语义输出只释放恢复独占，不清计数、不直接标 healthy；正常协议终止、具有业务结果且整个 relay 无故障才产生最终成功证据。语义前 error、只有 start/usage 后终止、200 error envelope 均不证明恢复。语义后发生显式上游错误仍形成独立健康反馈；可信 class 依矩阵处罚，无法归因／transport 等依中性规则处理。已 commit 的 stream 只按原失败出口结束，不补第二份正文、不伪造 DONE、不重放。

### 8.2 恢复占位与并发

冷却到期不自动发请求。在显式 failover 的候选选择内，由下一条真实请求尝试取得恢复占位。只对存在恢复标记的 scope 限制单飞；新的 unknown 身份不因缺历史而被判坏，普通健康流量不变成全局串行。

- candidate／credential 两级适用限制原子检查；任一仍冷却或恢复占位已被其他 ticket 持有，就跳过该候选。不能先独立读两级再分别加锁而放出重复恢复请求。
- 恢复占位绑定 ticket owner 与 generation；取得占位后，若 credential/config 复核、持久化、Prepare、隐私处理或派发前检查失败，必须释放自己的占位。
- 首语义输出可释放占位，使长流不长期独占；此后状态仍是待最终证明的 unknown，下一条真实请求可以继续参与恢复。较晚终态必须经过 §9 顺序栅栏，不得让较老失败覆盖较新成功。
- 所有终止路径，包括取消、超时、读取／写入失败及提前返回，清理自己的占位。被抛弃的健康反馈仍须资源清理；旧 owner 不能释放新 owner 的占位。重复释放无副作用。
- 沿用当前请求总截止时间和 relay idle/write 生命周期（见 [limits.go](../../../internal/gateway/limits.go)），不增加提前失效后放出第二个仍与旧请求重叠的探测计时器。无语义输出但不断 keepalive 也不能无限占位，最终受总截止时间约束。
- 普通非 failover 请求不新增健康 gate；其被动结果可提供符合范围的证据，但不能清理其他 ticket 的恢复占位。因此单飞承诺针对显式 failover 的恢复调度，不声称让所有非 failover 网络请求也全局串行。

恢复占位忙沿用现有 `cooling_skip` 持久化机制，不增加 skip reason 枚举；`retry_at_ms` 可为 null，表示没有可证明的释放时刻。对客户端的 1 秒 Retry-After 只是本地稍后重试建议，不是 vendor reset 或新增后台 probe。

## 9. 顺序、配置 fencing 与资源预算

保留当前 providerconfig fence、credential-observation order、opaque claim 和 ticket sequence。凭据读取前分配观察序号，旧读取晚到不得重新激活旧 key；删除、撤销、轮换或 ProviderSpec 变化使旧 claim 的健康更新失效。

candidate 与 credential 各自有顺序保护，且只作用于本次证据有资格改变的 scope/class：该类别最近接受的终态序号比本 ticket 新，则忽略本次罚状态更新；同 ticket 重复终态幂等。较旧失败不能覆盖较新有效成功，candidate 成功不能顺带推进 credential quota 的恢复栅栏，不相关类别的反馈也不能推进该类别的栅栏。相同 ticket 的首语义通知和 terminal 结果有阶段顺序；前者不推进终态健康序号、不冒充成功反馈，后者最多被应用一次。旧反馈被拒绝不妨碍保留既有 attempt 事实，也不妨碍释放其自身资源。

总健康预算仍为 **4096 个共享槽位**，candidate 与 credential 身份共用，不是各 4096。每个身份槽只容纳有限 class 集合、每类至多两次近期失败所需信息、期限／恢复标记和至多一个 scope 恢复 owner；计数和占位包含在该预算内，不另建无界表。credential 级状态不额外生成模型统计行、不重复累计派发／用量。现有 provider/config 辅助索引随当前配置清理，不能保留无界历史身份。

优先回收无活跃恢复 owner 的最旧条目；淘汰后为 unknown，旧 claim 不能重新写回。活跃恢复 owner 不可因淘汰失去互斥保护。若无法安全保留需要的恢复状态，显式 failover 不绕过 gate 发恢复请求，而以现有本地失败出口安全结束（503、既有 `internal_error`、固定资源不可用说明）；不扩预算或新增 error_code。默认单次路径不因被动观测预算不足而额外拒发，观测丢失保持未知。请求已持有的短期引用仍受现有最大并发／deadline 约束，不形成另一个历史容器。

所有健康计数、冷却、恢复标记与 owner 仅驻内存；重启清空。durable attempt/skip 仍用于审计和现有恢复处理，不重建冷却、不恢复 owner、不据此重放请求。

## 10. 路由终态、安全信息与公开边界

### 10.1 路由和错误优先级

时钟目标组仍只决定 desired selection；不得因健康记录改写组规则、default target 或全局选择。避让只消费 §5 冻结的显式候选。成功备用的 effective provider 仍须经现有完成持久化与 newest-head CAS 才能成为续接绑定；本设计不改 TTL 起点、边界或旧模型续接过滤。

零派发且全部候选冷却／恢复占位忙时，返回现有 503 与 `failover_all_cooling`，安全 message 可表述为授权候选暂不可用。纯冷却时 Retry-After 为各候选有效截止时间中最早者减当前时间、向上取整并钳到 1–300 秒；含占位忙则以 1 秒作为该候选的建议等待值。没有网络请求。

已经发生真实 HTTP 失败后，后续 skip 不覆盖最后真实失败的 status/class/安全说明；第二次实际尝试失败则使用第二次终态。此规则不压过取消、配置失效、drain 或 durable barrier 失败的现有安全出口；这些本地失败不伪装成新的上游拒绝，也不触发更多派发。

### 10.2 客户端与诊断

普通 relay 与 failover 共用安全说明规则；固定说明可按内部 class 和真实 HTTP 状态具体化，例如“上游返回 HTTP 402，具体原因未确认”或“上游所请求资源不可用，请检查模型或端点配置”。不自动断言余额、不暴露私有 URL，也不代用户修改端点。

保留稳定 `error_code`、现有响应结构和 HTTP 映射：401/403 沿用 `upstream_auth_failed` 大类，429 为 `upstream_rate_limited`，其他通常 4xx 为 `upstream_rejected`，上游 5xx 对下游仍为 502／`upstream_unavailable`。保留既有 context overflow 特定映射；不把内部健康 class 偷渡成新公开 code。真实状态仍由已有 `upstream_status` 记录，而非把上游 500 假称为 502。200 内错误仍走现有协议／stream 错误出口。

只输出本地固定模板及明确许可的非敏感值；默认不转发上游自由文本，不输出 key、headers、prompt、模型输出回显、私有 URL、配置内容或身份 digest。现有 UTF-8／控制符清理、最终 redaction、**2,048 字节** UTF-8 安全边界仍是纵深防护，不是任意错误正文可以公开的证明。持久化、日志和格式化错误对象不能夹带原始正文或捕获凭据的闭包。

不新增 control API／DB 字段或健康状态枚举：内部冷却投影到现有 cooling/retry_at，恢复待证投影 unknown，不公开 half-open owner、class、pool 或计数。GUI 可能仍显示现有大类；本设计不声称完成细粒度诊断界面。将来任何新可公开字段须单独审批并覆盖 Go–Rust–GUI，不能用 ErrorCode 拼接绕过枚举。

## 11. 书面核验新增：capabilities 兼容修订提案

**本节原为书面核验新增审阅事项，现已随全文获用户批准（2026-11-04）；实施计划已获用户批准（2026-11-05），IMPLEMENTING。**现有 `/api/v3/failover/capabilities` 固定 `version=1`、`max_attempts=2`、`retryable_statuses=[429,502,503,504]`；OpenAPI 数组上限为 4，GUI 要求完全相等。扩大运行策略但继续谎报旧 capabilities，或只改单侧列表使 GUI 失效，都不可接受。

推荐沿用既有三个字段，不加新字段／endpoint：

- 将该功能能力版本升级为 **2**，不是 control API v2；control API 路径仍 v3，max_attempts 仍 2。
- v2 的 retryable_statuses 表示“在本版本语义和安全门槛满足时可能换候选的 HTTP 状态集合”，不是无条件重试保证。精确集合为升序唯一的 **400、401、402、403、404、408、422、429，以及 500–599**，共 108 项；400/422 的语义前提和所有状态的请求错误否决规则由 v2 契约定义。
- 保持 4 KiB capability 响应上限及现有 Rust allowlisted GET 路径；更新既有 OpenAPI 数组约束、Go 产出、GUI 解码／确认说明并核验 Rust 透传边界。新 GUI 分别识别精确 v1 与 v2；未知版本／错误集合 fail closed，不把能力缺失解释成允许启用。
- 旧 GUI 对 v2 拒绝该能力操作是安全不兼容，不是透明兼容；已有数据面不会靠 GUI 解码决定是否派发。升级后的 Core 对已有显式 enabled 策略应用新矩阵，disabled／缺失策略仍不重试；这是需在后续发布／安装说明中明示的行为升级，不修改用户配置文件来偷偷启用。
- 不借这次必要的能力握手适配增加分级冷却／半开 GUI 展示或新的持久化策略版本。

用户已明确批准包含本节的完整书面设计；实施计划也已于 2026-11-05 获用户批准并开始执行。实施阶段不能悄悄保留虚假的 v1 宣告。本文不修改现有 API、AGENTS 或 GUI 文件；提交、安装及真实配置变更仍须另行授权。

## 12. Magpie 参考与不迁移的差异

以下链接均固定到独立参考 SHA `fbeed7e7f73d580f650a42c372ba3607e6544a16`，本次只读核对，不复制源码：

- [fallback.go：retryable](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/gateway/fallback.go#L1480-L1513)：先排 overflow，再按状态／语义决定候选资格；不是所有 4xx 都重试。
- [routing.go：failure / failureOf](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/gateway/routing.go#L394-L504)：故障类别独立，且有 vendor 覆写。其未知 402 默认 credit、通用词匹配等启发式不直接移植。
- [fallback_test.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/gateway/fallback_test.go#L49-L115)：`TestFallbackWhenOutOfQuota` 含 402 备用成功；`TestFallbackRestsTheFailedProvider` 的跨请求休眠样例使用 429；普通 400 不切换，最后 fallback 错误可到客户端。
- [rest_retry_test.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/gateway/rest_retry_test.go#L95-L175)：`TestRetryAfterALimitIsAsked` 含 402 首拒后再询问；`TestHeldLimitAskedAgainInAMinute` 覆盖二次拒绝后保持与约一分钟自然重问。本文有自己的 C60/A300 数值，不声称两者时序完全相同。
- [factory_pool_rest_test.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/gateway/factory_pool_rest_test.go#L25-L195)：真实测试名为 `TestFactoryStandardOutLeavesCore`、`TestPaymentRequiredReadByItsWords`。Standard/Core 的 pool 证据提示不能扩大误伤；该参考在窗口未知时也有先扩大后缩小的路径，本文明确不采用，未知范围直接降为 candidate。
- [relay_status.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/gateway/relay_status.go#L13-L80)：start/usage 不等于业务输出，已开始的流错误终止；其具体 stream／非流缓冲和错误透传方式不作为本文实现模板。
- [LESSONS.md](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/LESSONS.md#L131-L164)：先区分账户、模型、请求内容；端点错误不能只改标签；vendor 规则不全局泛化。
- [Magpie AGENTS.md](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/AGENTS.md)：多项 built-in 已 retired，由独立插件处理请求及错误。本次未核验那些插件仓库，不能声称已对照其具体 HTTP 映射。

不移植 transport／first-token／replan 额外派发、跨模型／多账户轮转、额外主动额度读取、长 rest、裸错误正文透传。[THIRD_PARTY_NOTICES.md](../../../THIRD_PARTY_NOTICES.md) 现有隐私模块来源仍为 `4a33cf0a986e419b93d1bb10f161291faba4e134`，不被本设计参考 SHA 覆盖。将来若复制新源码，须为实际复制部分单独记录正确来源及许可。

## 13. 验收要求与证据边界

以下为未来离线验收标准，不是实施任务列表，也不是已经通过的测试。全部使用 fake credentials、隔离 HOME/config/state、可控时钟、局部假上游；不得连接用户 Core、真实供应商或通过付费探测验证恢复。

| 验收组 | 必须证明的行为 |
| --- | --- |
| 固定矩阵 oracle | 每行显式写定 class、证据级别、scope、档位／时长、fallback、dispatch count；覆盖 500/501/529/599，不用生产 predicate 生成 expected |
| 402 主线 | unknown 402 首次允许显式备用且不扩大账户；第二次有效同类失败后 C60；冷却中首候选被跳过；到期真实恢复；禁用 failover 始终单次 |
| 语义优先与未知 | 可信 overflow／参数／内容拒绝覆盖 4xx/5xx；400/422 已知 provider 故障与未知参数错误分开；HTML、空、畸形、重复 key、非法 UTF-8、prompt 回显不能扩大 scope |
| 时间与计数 | 59.999 秒、恰好 60 秒、60 秒以上；同刻不同 ticket；不同 class 交错；重复 Finish；中性事件不清罚；到期恰好 unknown、同类恢复失败续罚、短罚不覆盖长罚 |
| Retry-After | 缺失、多值、过长、非法、0、负值、过去／未来 HTTP-date、整数溢出、1/300 边界；默认与向上取整固定 oracle |
| scope／pool | 同 key 不同 provider 隔离；同 provider 不同 model 的 C60 隔离；只有已证实全局范围才 A300／credential R；Factory 式一池失败不封另一池；一个模型成功不能清另一池额度 |
| 身份与乱序 | 改 ProviderSpec、换实际 key、撤销／删除、旧 credential read 晚回、旧 claim、candidate／credential 各自旧 ticket 晚回；不能覆盖新成功或复活旧罚状态 |
| 恢复并发 | 同范围最多一个尚未到首语义输出的恢复 owner；跨模型竞争 credential owner；只 start/usage/keepalive 不释放为成功；首语义后可释放但终态失败仍反馈；旧 owner 不能解新锁；取消／超时／barrier 失败均清自己的占位 |
| 成功证据 | 非流合法业务结果与 200 error envelope 分开；流语义前故障、纯元数据终止、首语义后的错误、正常协议终止；privacy 缓冲与失败 write/flush 不伪造首语义输出 |
| 硬派发边界 | max2／不同 provider／同 public-model；零字节 commit、只 headers、cancel、transport、local、drain、config 变化、durable barrier 失败都不能新增 dispatch；无恢复重放 |
| 读取边界 | 65,535／65,536／65,537 字节、真实 EOF、截断、尾部读取错误、人造 EOF；不缓存整条成功 stream、不复制第二份非流完整 body |
| 终态与持久化 | 首候选 cold skip、全 cold 零网络及 Retry-After、busy skip 的 null retry_at；真实失败不被后续 skip 覆盖；第二次真实失败为最终原因；本地安全出口优先级保持 |
| 容量与清理 | candidate＋credential 共用 4096；计数／owner 不越预算；满载淘汰、不淘汰活跃互斥所有权、旧引用不可复活；重启清空冷却且不重放 |
| 隐私与兼容 | client message 具体且未知明确，现有 code／5xx→502／upstream_status 保持；无 key/header/prompt/URL/原正文泄漏；GUI 只承诺已有大类；§11 批准后验证精确 v1/v2 握手及旧 GUI 安全拒绝 |

本次只有设计文档编辑和只读引用核验。当前 PATH 未定位到 Go；先前 Magpie 离线测试尝试在执行 `go env` 前失败，不能引用为 PASS。本次生产测试、构建、race、运行态／原生／供应商验收均 **NOT_RUN**，未安装、未提交、未发实时／付费请求。

书面设计及 §11 已获用户批准（2026-11-04）；配套实施计划已获用户批准（2026-11-05），当前为 **IMPLEMENTING**。两份文档须配对携带；提交、推送、安装、用户配置变更及实时／付费请求仍须各自授权。
