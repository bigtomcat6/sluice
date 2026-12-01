# macOS OpenCode CLI 人工确认测试工作流

日期：2026-10-10（Australia/Sydney）

状态：Native 实现及离线验证完成；用户另行明确批准本会话以聊天授权替代逐次 TTY 确认。第一批真实基础测试 10 PASS、1 FAIL；高阶因基础失败未开始。公共 run 入口仍保留 TTY 确认。

审批记录：用户在听取设计重点后回复“没问题，请你继续接下来的流程”。本条确认设计及其默认选项，允许进入实现计划阶段，不作为任何一次真实测试的确认。

范围补充：用户随后明确批准设计，并要求将已实现的提供商切换、跨提供商上下文延续和缓存观测加入测试；基础测试不成功时，高阶测试不得开始。本次范围补充随后已实现并完成离线验证；真实调用仍未获逐次确认。

## 1. 目标与已知约束

用户希望通过真实 OpenCode CLI 调用当前 ModelRouter，自动执行选定的测试并形成可核对的结果；每次执行必须先由人工确认。

- 优先 macOS；Windows 原生测试暂时搁置。
- 本机 OpenCode CLI 已核对为 1.18.35。
- 最近交付的 Router/Core 与 TUI 来自本地主分支 `3fa18f82740ad1da3410a93b282d4f2f6d30b457`。测试计划绑定实际二进制哈希，不仅绑定这个提交号。
- 三家均使用 DeepSeek V4.1 Flash，思考程度固定为用户指定的 `low`。不改为关闭思考，也不依赖供应商默认值。
- 私有密钥文件为 `$HOME/Git/How/How/ModelRouter/.env`，变量名是 `OPENCODE`、`COMMANDCODE`、`DEEPSEEK`，保留这些名称。
- 建立本地手动入口；不加入默认测试、CI、定时任务或自动重试。
- 设计获批、实现获批和某一次真实测试获批是不同阶段。前两个阶段不授权付费调用。

## 2. 供应商配置与证据

| 配置 ID | 密钥变量 | API base URL | 上游模型 ID | 默认 effort |
| --- | --- | --- | --- | --- |
| opencode-go | OPENCODE | https://opencode.ai/zen/go/v1 | deepseek-v4.1-flash | low |
| commandcode | COMMANDCODE | https://api.commandcode.ai/provider/v1 | deepseek/deepseek-v4.1-flash | low |
| deepseek | DEEPSEEK | https://api.deepseek.com | deepseek-flash | low |

三者都通过 OpenAI-compatible Chat Completions 接入。不同上游 ID 是服务商命名映射；不宣称三家部署、行为或缓存完全相同。

证据：

- 用户现有 `$HOME/.config/opencode/opencode.json` 中的 `commandcode` 与 `commandcode2` 都配置了上述 CommandCode 地址和模型，`variants.low.reasoningEffort` 为 `low`。本次只提取配置元数据，没有复制任何凭据。
- 同目录 `opencode.jsonc` 当前只有 `$schema`，没有额外 provider 配置。
- [CommandCode 模型目录](https://commandcode.ai/docs/reference/cli/models)列出 `deepseek/deepseek-v4.1-flash`。
- [OpenCode Go 文档](https://docs.opencode.ai/docs/go/)列出对应模型、Chat Completions 地址及稳定会话头要求。
- [DeepSeek 模型元数据文档](https://api-docs.deepseek.com/api/list-models/)将 `deepseek-flash` 标为 DeepSeek-V4.1-Flash，支持 `low`、`high`、`max`。
- [DeepSeek Chat Completions 文档](https://api-docs.deepseek.com/api/create-chat-completion/)明确 `reasoning_effort=low` 启用思考，默认 effort 为 `high`，因此必须显式覆盖。
- 本地缓存模型目录也提供上述 OpenCode Go / DeepSeek 官方映射；缓存只作辅助，不作真实可用性证明。

获批默认入口：`OPENCODE` 按此前讨论的 OpenCode Go 处理。OpenCode Zen 是另一个入口 `https://opencode.ai/zen/v1`；不能在 Go 失败后自动切到 Zen。若用户以后选择 Zen，应更新 profile 并重新生成测试计划。

模型容量与测试预算分别管理。现有 CommandCode 配置声明 context=1000000、output=393216；OpenCode 本地目录声明 context=1000000、output=384000；DeepSeek 文档声明 context=1048576、output=393216。容量元数据记录来源，测试只使用远小于这些上限的显式预算。

## 3. 方案选择与文件布局

推荐 Python 标准库编排器：便于严格解析 dotenv、控制子进程、生成 JSON 计划和报告，无须增加运行依赖。Shell 包装器可以更短，但授权状态、SSE 转发和异常清理容易分散，因此不作为主要实现。

拟新增：

- `scripts/live_opencode/`：编排器、计划校验、确认入口、请求预算网关、结果判定及离线测试。
- `configs/live-opencode-profiles.json`：上述公开映射、模型容量、effort、测试预算；不保存 key。
- `tests/fixtures/live-opencode/`：公开、微小、可复制的测试文件。
- `docs/live-opencode-tests.md`：使用说明及“每次确认”的操作规则。
- `.gitignore`：忽略 `.env`、私有运行结果目录及本地覆盖配置；不忽略公开模板。

拟提供命令：

```sh
python3 -m scripts.live_opencode plan --provider commandcode --case smoke
python3 -m scripts.live_opencode run --plan /absolute/path/to/plan.json
```

计划和报告保存在项目内独立的、被 Git 忽略的 `.router-live-tests/<run-id>/`。真实执行所需的临时配置、令牌、OpenCode HOME/XDG 状态和 fixture 在单独的私有临时目录创建，并在退出时清理。

## 4. 人工确认与计划绑定

获批默认方式为终端人工确认；一次具体测试仍须用户输入当次 run ID 才能执行。

`plan` 不读取 API key，不启动服务或 OpenCode，不访问供应商。它生成可审阅的 JSON 和终端摘要，包含：

- run ID、创建时间、计划摘要及工作流版本；
- Router 二进制和配套包的身份、OpenCode 可执行文件哈希与版本；
- provider、真实 URL、上游模型 ID、`low`、密钥变量名和 dotenv 路径；
- 场景、全部提示词、fixture 内容摘要、工具权限、预期行为；
- 最大 Chat Completions 请求数、每请求输出预算、总执行超时；
- 会传给模型的内容范围、报告位置、结果判定规则。

`run` 在触发任何模型请求前重新检查这些非敏感输入，显示最终计划，要求在真实终端输入当次 run ID；不提供 `--yes`、长期允许环境变量或继承上次确认的功能。无终端、输入不符、输入结束、取消或已使用的计划均拒绝执行。

一次确认仅覆盖该计划中列出的场景及预算；通过独占创建执行标记阻止同一计划重复运行或并发消费。预算耗尽、失败、超时或部分执行后都不能复用。计划、二进制、配置或 fixture 改变时，必须重新准备并确认。

TTY 检查不能从技术上识别人类身份，因此工作流操作规则同时要求：代理不得替用户输入确认编号，也不得构造伪造的终端输入。用户若选择聊天确认，需要另行明确一次性批准记录的生成和消费方式；本草案不同时开放一个可以绕开终端确认的入口。

## 5. 密钥与运行隔离

- dotenv 仅由启动器读取，不使用 `source`、shell `eval`、命令替换或环境插值。
- 只接受明确支持的普通赋值与引号语法；重复变量、非法格式、非普通文件或权限过宽应给出不含内容的错误。
- 文件上限 64 KiB。所选 provider 的值必须非空；未选 provider 可为空。
- 不在计划、错误、日志、报告、命令行参数或模型提示中输出 key；也不记录 key 的哈希。
- 只给 Router 子进程传入本次获批 provider 所需的 key；切换场景只传入计划列出的两家 key。OpenCode 环境不包含三家的 key，只能取得临时 Router 数据令牌。
- OpenCode 使用独立 HOME/XDG/config/DB 和专用 fixture 工作目录；禁用全局及项目配置继承、外部插件、MCP、模型目录刷新、更新、分享和自动压缩。
- 仅启用本地 Router provider，明确指定 `local-router-test/router` 和 `low`，不让 OpenCode选择另一个 small model 或默认模型。
- 默认禁止写文件、任意 shell、webfetch 和子代理。工具场景只放行读取专门复制的 fixture。
- 不修改真实 `opencode.json`、auth 文件、Router 服务、数据库或用户项目文件。
- 标题、摘要、压缩等辅助模型请求必须禁用或在观测中计入同一预算；若当前 CLI 仍产生额外请求，报告必须显式反映，不忽略它们。

Router 模型配置显式覆盖 `body.reasoning_effort="low"`，客户端也配置 `variants.low.reasoningEffort="low"`。配置、请求与报告区分“请求了 low”和“供应商实际执行了何种内部思考”；不能仅从响应文本推断后者。

OpenCode → Router 与 Router → 供应商的会话头分别处理。Go provider 显式配置 `headers={x-opencode-session="{session}"}`，由 Router 使用其已有的稳定会话 HMAC 填充；不能假定入站 OpenCode 头会自动原样转发给上游。测试沿用 Router 的真实 User-Agent，不伪装客户端身份。

## 6. 请求预算与实际数据路径

执行链：真实 OpenCode CLI → 本地预算网关 → 实际打包 Router → 获批供应商 HTTPS API。

网关属于测试工具，只监听 loopback，只转发本次 Router 的固定路径；不改变生产 Router。它在转发前原子计数 Chat Completions 请求，超过上限拒绝转发，因此 OpenCode 内部重试、工具续请求或辅助请求都计入同一预算。

网关验证数据令牌、请求体上限及本次模型选择；保留 OpenCode 实际会话头，并透传 SSE，不缓冲到最后才交给客户端。响应流设置明确的读取字节上限、取消和超时。网关不能通过传入 URL 变成任意代理。

Router 仍直接访问真实 HTTPS 上游，不把其生产上游传输替换成模拟转发器。工具不自动运行 `doctor --live`；连通性本身通过获批的 OpenCode 场景检查。

Router 模型重写、body 覆盖和每请求单次 dispatch 是已有行为。预算网关对进入 Router 的请求数作硬限制；不能保证取消会使已发出的请求免于计费，也不将 token 预算冒称美元费用上限。

## 7. 首批场景与结果判定

每个场景单独生成计划、确认并执行，默认不一键运行三家全部场景。

| 场景 | 核心检查 | 初始最大请求数 | 每请求最大输出 tokens | 总超时 |
| --- | --- | --- | --- | --- |
| smoke | 真实 CLI 经 Router 返回要求的微小标记；Router 记录选定 provider/model | 1 | 1024 | 120 秒 |
| stream | 客户端收到分步输出，流正常结束；Router 成功完成并记录已知 usage | 1 | 1024 | 120 秒 |
| continuation | 同一个 OpenCode 会话第二次 run 能使用前一轮的随机标记；会话绑定稳定 | 2 | 2048 | 180 秒 |
| tools | OpenCode 读取唯一 fixture 并回答其中的随机标记；真实工具调用和续请求均被观测 | 3 | 4096 | 180 秒 |

输出预算是测试上限，不是模型能力上限；若上限导致 `finish_reason=length`，应按失败或部分结果报告，不偷偷扩容重跑。

### 7.1 基础测试门槛

基础场景为上表的 smoke、stream、continuation、tools。高阶计划必须列出两家不同的 provider A/B；两家各自的四项基础场景均有本工作流生成的真实 PASS 报告，且清理成功，才允许开始高阶执行。只测试参与的两家，不要求第三家也通过。

前置报告必须匹配当前 Router 包、OpenCode、工作流摘要、provider profile、low、基础场景/fixture 模板和 dotenv 的绝对路径；报告不保存 key 或 key 哈希。相同匹配范围内每个基础场景取最近一次已开始执行的结果，FAIL、PARTIAL、NOT_RUN、缺失或损坏的结果都阻断，不能挑旧 PASS 绕过新失败。取消于确认前不覆盖既有结果。不同源码版本、synthetic 结果、手工填写的 PASS 或其他工具报告不能充当前置证据。本地报告是同一用户控制的证据，不能声称它可防止拥有本地写权限的人伪造；操作规则禁止代理或用户绕过门槛修改结果。

基础证据索引按私有运行目录登记已消费计划的开始、完成和报告摘要；无终态、进行中或清理失败的基础运行阻断高阶。执行计划绑定八份前置报告的 run ID 与摘要；`run` 在确认前和启动前再次核对。基础证据变化或出现较新的失败，必须重新生成计划。准备阶段不足时输出缺失清单，不读取密钥、不请求人工确认、不启动资源；运行阶段门槛失效则标记 NOT_RUN / prerequisite_failed，并保持零 dispatch。确认后失效仍消耗该次计划。

门槛通过只表示可以准备并人工确认高阶计划，不自动触发下一场景。每次高阶测试继续单独确认；一项高阶测试失败或部分完成时，其依赖的后续场景保持 NOT_RUN。

### 7.2 提供商切换与上下文高阶场景

| 场景 | 操作与检查 | 最大请求数 | 每请求最大输出 tokens | 总超时 |
| --- | --- | --- | --- | --- |
| switch-context | 同一个 OpenCode 会话按 A → B → A 完成三轮；后两轮使用前轮随机标记，核对历史确实被携带和实际 provider 顺序 | 3 | 2048 | 240 秒 |
| switch-stream | A 返回首个非空文本 delta 后切到 B；A 的流正常结束，下一用户轮次发给 B，历史标记仍可使用 | 2 | 2048 | 240 秒 |
| switch-tools | A 产生工具调用后、工具续请求前切到 B；工具结果仍交给 A，下一用户轮次才发给 B | 3 | 4096 | 240 秒 |

三者均要求八项基础 PASS；switch-stream 和 switch-tools 还要求同一有序 provider 对 A/B、同一身份范围下最近一次 switch-context 为真实 PASS。任一中途阶段失败、超时、切换失败、工具未使用或证据缺失时，立即停止后续 CLI invocation 和控制切换，保留实际已发生的调用及清理证据。不得为凑 PASS 自动重试或扩大预算。

切换通过本次专用 Core 的既有控制 API 执行，不改全局服务、不重启 Router/OpenCode、不重新创建会话。计划列出确切 provider、URL、模型、方向、全部提示词、切换触发条件和预算。参与上游均配置 low；基础配置仅包含一家，高阶配置仅包含 A/B。CLI 只看见同一个 local-router-test/router。

流/工具触发由网关检测实际 SSE 事件后通知编排器，暂缓向 CLI 释放该触发事件，控制切换确认成功后再继续传递；只改变事件交付时机，不改写内容。控制等待最多 5 秒，计入总 deadline；失败时不继续续请求。触发是首个非空文本 delta 或 finish_reason=tool_calls，每场景只执行计划列出的切换。报告记录检测/控制确认/请求时间顺序；不能用睡眠猜测切换时机。完成阶段后，核对同一个 CLI session、Core session_hash、实际请求顺序和终态，不用模型自称记住作为唯一证据。历史检查在内存中比较消息角色、随机标记和工具 ID，报告只存断言布尔值及数量。

### 7.3 缓存作为独立观测

上述高阶场景逐请求记录 provider、prompt_tokens、cached_tokens、TTFT 和总耗时。cached_tokens>0 标为 observed_hit，已知 0 标为 observed_miss，缺失为 unknown；没有数据不补零，不用速度或回答内容反推缓存。跨提供商缓存共享、切回必命中以及“切换后只有第一轮未命中”均不作为 PASS 条件。缓存状态和路由/上下文断言分别输出。

不新增为了追求缓存命中而自动重复的真实调用，也不作单次耗时的因果或费用结论。离线模拟以命中/未命中/未知三种 usage 重复相同切换序列，验证路由结果不受它们影响；synthetic 可证明工作流判定正确，真实观测才能说明服务商当次实际表现。

判定基于 CLI JSON 事件、网关的脱敏结构观测和 Router API-2 状态/请求记录共同进行。OpenCode exit 0、模型自称完成、doctor 成功或只看到一段文本都不能单独判为 PASS。

缺少 usage 时保留 unknown；不把未知缓存 token 写成 0，不推断缓存命中，也不自动估计费用。真实模型没有按提示使用工具时，tools 场景不能冒称工具协议通过。

DeepSeek 官方 thinking 模式不支持强制 `tool_choice=required` 或指定工具；tools 场景通过提示和实际观测判断，不通过关闭思考或改 effort 来绕过。

## 8. 进程生命周期与报告

- 启动前检查临时目录、包身份和端口；端口冲突时失败，不接管未知的既有服务。
- 先建立本次专用配置/令牌，再启动 Router；必须证明本次 Core 健康且 build identity 相符才调用 OpenCode。
- 只记录和管理本次启动的进程及其进程组；不按进程名广泛结束其他 OpenCode 或 Router。
- 失败、Ctrl+C、超时及正常完成都停止本次 CLI、预算网关和 Router；Router 先 SIGTERM，最多等待其既有 30 秒 drain，再对本次进程执行有界回收。
- 若回收不完整，报告标为清理失败，列出脱敏的本次资源标识；不声称环境已干净，也不开启下一次运行。
- 结果采用 PASS / FAIL / PARTIAL / NOT_RUN，记录实际请求数、耗时、已知 usage、证据来源、断言及清理结果。
- 默认为结构化脱敏报告；不长期保存完整响应、思考内容或请求体。需要原始诊断日志时须在计划中明确，并只存于私有、被忽略的目录。
- 独立短测试记录不能冒称整个项目的正式真实验收完成。

## 9. 实现验证和审批边界

实现阶段先完成离线测试：dotenv 无执行性、密钥不传给 CLI、未确认零 dispatch、计划不可复用/篡改、预算包括重试、流式取消、并发预算、超时回收、报告不泄露 key，以及 OpenCode 真实 CLI 对本地模拟 Router 的接入。另验证基础失败/部分/未运行/进行中/清理失败阻断高阶且零 dispatch、旧 PASS 不能掩盖新失败、证据变化需要重做计划，以及 A/B/A、流中切换和工具续请求的实际序列。离线 qualification 自身也先跑基础；失败时不执行其高阶部分。

本地模拟接入验证不使用真实 key、不访问真实供应商，并要单独标记 synthetic；它能核对当前 CLI 的配置、会话头、variant 和辅助请求行为，不能证明真实供应商可用。

文档审阅后，按照项目开发流程制定实现计划并选择执行方式。实现和离线检查完成后，另向用户展示具体的首轮真实测试计划，只有该次确认才允许调用选定供应商。

实现未替换用户 `.env`、未读取真实 auth、未改变现有交付包。离线验证启动过本次专用 Core 和真实 OpenCode CLI，但上游全部是本地合成 API，该离线阶段没有真实供应商请求。离线结果见 `docs/evidence/live-opencode/2026-10-10-offline-validation.json`；随后另行授权的真实结果见 `docs/evidence/live-opencode/2026-10-10-live-validation.md`。
