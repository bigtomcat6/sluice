# ZCode CLI 桥接设计

日期：2026-11-04。状态：四段设计已由用户逐段确认；书面规格待用户审阅。产品代码未开始，第 0 步探针未运行，本机未安装 ZCode。

## 目标与已确认口径

在 OpenCode 里通过 ModelRouter 的链接，用上 ZCode 每晚的赠送额度（GLM-5.3-Flash，每天 3 亿 token，北京时间 23:00 到次日 09:00 可用）。

用户明确选择：

- **只用 ZCode 官方 CLI。** 不驱动 `app-server`，不用 magpie 插件。
- **做成独立侧车。** 放在 `tools/zcode-bridge/`，Bun/TypeScript。ModelRouter 不改代码，只加一个提供商和两个链接。
- **两个链接。** `zcode-ask` 用 ZCode 的 `plan` 模式，只读；`zcode-work` 用 `edit` 模式加命令白名单。
- **多轮讨论要命中缓存。**

成功标准：

- 在 OpenCode 里选这两个链接，都能多轮对话、流式输出、随时中断。
- 同一会话第二轮起，缓存读占输入的大头，router 用量页能看到。
- 不在时段内或额度用完时，router 自动回退到备用提供商。
- 你自己用 ZCode 桌面端不受影响。

已知代价（用户已接受）：OpenCode 在这两个链接上只是聊天前端。工具由 ZCode 自己执行，OpenCode 的工具、权限确认和撤销都不起作用。每天的额度仍需你在 ZCode App 里手动领取。

## 当前事实

ZCode 部分读自 `zai-org/ZCode`（Apache-2.0）`main` 分支的文档和源码，以及社区实测记录，全部未在本机实跑。

| 事实 | 依据 |
| --- | --- |
| 桌面端自带 CLI 运行时，路径是 `/Applications/ZCode.app/Contents/Resources/glm/zcode.cjs`；0.17 及以上需要 Node 24 | 社区项目 TechYan/zcode_mcp、q00/ouroboros 的 zcode 指南 |
| 无头参数：`--prompt`、`--cwd`、`--mode plan\|build\|edit\|yolo\|guarded`、`--resume`、`--disallowed-tools`、`--output-format text\|json\|stream-json`；没有 `--model` | `apps/zcode-cli/docs/usage/02-cli-reference.md` |
| `stream-json` 每行一个事件（例如 `model.streaming` 带 `text`），最后一行是 `type: "result"`，带 `sessionId`；结果行之后不再有事件 | 同上；`packages/cli/tests/output-format-stream-json.test.ts`、`prompt-command.ts` |
| 新会话从提供商配置的 `defaultModelSelection` 取模型，`--resume` 的会话沿用它保存的选择 | `apps/zcode-cli/docs/design/v2/tui-model-selection.md` |
| 个人提供商配置可以用 `ZCODE_PERSONAL_PROVIDER_CONFIG_FILE` 指定；CLI 与桌面端共用账号登录（`~/.zcode/v2/credentials.json`） | `usage/03-config.md`；gigio-skills 的 zcode-cli 实测记录 |
| 在 CLI 里另外执行 `zcode login`，会让桌面端的登录失效 | gigio-skills 实测记录 |
| 桌面端、远程服务和 CLI 都会自己查询 Start Plan 余额（`zcode.z.ai/api/v1/zcode-plan/billing/balance`，带 ZCode JWT 和 `X-Device-Mid`） | `docs/zai-start-plan-provider.md` |
| 运行配置按内置默认 → `~/.zcode/cli/config.json` → 项目配置（从根目录到工作目录的 `zcode.json`、`.zcode/config.json`）→ 环境变量 → 命令行参数叠加；用户配置路径写死，没有环境变量可以改 | `usage/03-config.md`；`packages/adapters/src/config/config-factory.ts`、`file-config.adapter.ts` |
| 凭据加密 key 和 home 目录、用户名绑定，改 HOME 会解不开登录 | TechYan/zcode_mcp 的 `decryptCredential`；magpie ZCode 插件 |
| yolo 和 guarded 在检查 `permission.disallowedTools` 和项目规则之前就放行 | `packages/core/src/permission/service.ts` 的 `checkPermission` |
| edit 模式下改文件免审批，其余有副作用的工具需要审批；无头运行没有审批端，需要审批的调用会失败 | `usage/05-permissions.md`；`service.ts` |
| plan 模式自带只读命令白名单，非只读命令判为 `mode.plan.nonReadOnly` 拒绝 | `packages/core/tests/bash-permission.test.ts` |
| 同步 `PreToolUse` Hook 能看到工具参数，可返回 allow、ask、deny；Hook 的 allow 能越过普通的审批，但越不过工具自带的强制确认（alwaysAsk） | `usage/09-hooks.md`；`service.ts` 注释 |
| 用户配置里的 Hook 不需要信任，项目配置里的 Hook 需要单独授权 | `usage/09-hooks.md` |
| 项目权限规则存在会话库里，由审批时的"始终允许"写入，不是可编辑的配置文件 | `packages/core/src/tool/executor/permission-rules-persistence.ts` |
| 每次无头调用都带着运行时的系统提示词和工具定义，实测回一个词约 10 万输入 token | gigio-skills 实测记录 |
| 同一账户并发请求会触发 1302 限流 | 同上 |
| 智谱按 `metadata.user_id`（设备 ID）选机器缓存；同账号用官方 ZCode，缓存读占输入 95%–98% | magpie-community/plugins#387 |
| 从本地库恢复会话时，技能列表和指令公告会原地刷新；内容不变，请求就一字节不差 | `packages/core/src/runtime/methods/context-refresh.ts` |
| 压缩上下文后缓存失效；空闲太久时 ZCode 会主动清理旧工具结果 | `apps/zcode-cli/docs/design/v2/compact/README.md` |
| 领取赠送额度前，官方版本会做安全校验；magpie 维护者拒绝做自动领取 | `docs/zai-start-plan-provider.md`；magpie-community/plugins#420 |
| ModelRouter 的提供商可配 `headers`，值里的 `{session}` 会被替换成该会话在这条链接下的 HMAC | `internal/configured/routing_graph.go`；`internal/upstream/assemble.go` |
| 回退只针对还没开始回复的 429/502/503/504，最多两次尝试，需要 v3 回退策略 | `AGENTS.md`；`internal/configured/failover.go` |
| 回退名单里的每个提供商都必须声明这条链接绑定的同一个模型 ID | `internal/credentials/router_failover.go` 的 `ValidFailoverPolicy` |
| 本机 OpenCode 2.2.5 的系统提示词里有 `Working directory:` 一行 | 本机二进制的字符串 |

## 架构

```text
OpenCode ─(zcode-ask / zcode-work)→ ModelRouter ─→ 桥接 127.0.0.1:<端口>/v1 ─→ zcode CLI 子进程 ─→ zcode.z.ai
```

桥接分四块，每块可以单独测试：

1. **HTTP 层**
   - 提供 `POST /v1/chat/completions`（流式和非流式）、`GET /v1/models`、`GET /healthz`。
   - 只监听 127.0.0.1，要求 `Authorization: Bearer <本机 key>`。
   - 列出两个模型：`glm-5.3-flash@plan` 和 `glm-5.3-flash@edit`。模型名里的模式决定 `--mode`。
2. **会话表**：见下一节，存在 `~/.zcode-bridge/sessions.json`，写入时先写临时文件再改名。
3. **运行器**
   - 每轮起一个 CLI 子进程。
   - 全局排队，默认同时只跑一个（配置上限 3）；同一会话严格串行。
4. **事件翻译**：把 `stream-json` 的每一行转成 OpenAI 的 SSE 分片。

## 会话对应和缓存

**会话标识**：`x-session-id` 请求头加上模型名。router 按链接分别计算 HMAC，所以 ask 和 work 天然是两个会话。缺少请求头的请求返回 400。

**附带请求**：请求里没有 `tools` 字段的，由桥接自己应答，不启动 ZCode。

- 历史里没有助手消息：视为起标题请求，返回用户消息前 40 个字符作为标题。
- 历史里已有助手消息：视为上下文压缩请求，返回固定文字"上下文由 ZCode 会话自己管理"，并把它记为该会话的上一次回复。

**接续判断**：会话表为每个会话记下 `zcodeSessionId`、`cwd`、`lastReplyHash`、`profile`（模式、移除的工具、白名单版本）。

- 请求里最后一条助手消息的哈希等于 `lastReplyHash`：属于接着聊。只把最后一条用户消息作为 `--prompt`，加 `--resume <zcodeSessionId>`。
- 请求里没有助手消息，且没有会话记录：新开会话，只发最后一条用户消息。
- 其他情况（撤销、重新生成、分叉、白天由备用提供商回复过）：新开 ZCode 会话。把 OpenCode 历史里的用户和助手文字按顺序整理成一段文字，放在新消息前面一起发出。整理后的长度上限可配置（默认 6 万字符），超出时保留最近的部分。这时缓存会失效一次。
- 回复结束后，用桥接实际发出的全部 `content` 文字更新 `lastReplyHash`。中断时也一样，只算已经发出的部分。

**工作目录**：从系统提示词里 `Working directory:` 那一行取，必须是存在的绝对路径，否则返回 400。会话的 `cwd` 一旦定下就不变，变了就新开会话。

**为缓存定的规则**

- 同一会话的 `--mode`、`--cwd`、`--disallowed-tools` 保持不变。
- `profile` 变了（比如改了白名单）就新开会话，不在旧会话上混用。
- 只把新消息交给 ZCode，历史由 ZCode 自己从本地库重建。

**用量**：先从结果行里取 token 用量；取不到，就以只读方式查 `~/.zcode/cli/db/db.sqlite` 的 `model_usage` 表，按这一轮的会话和时间汇总。结果填进 OpenAI 响应的 `usage`：`prompt_tokens`、`completion_tokens`、`prompt_tokens_details.cached_tokens`。取不到的字段留空，不填 0。

## 流式输出、中断、出错和回退

**什么时候算开始回复**：桥接先不发响应头，等到第一个能证明模型已经应答的事件（文本或工具调用），才发 200 并开始输出。之前出的错都用状态码返回，这样 router 才能回退。

**启动前检查**

- 不在可用时段：返回 429，带 `Retry-After`。时段默认北京时间 23:00 到次日 09:00，可配置。
- 10 分钟内收到过"额度用完"：返回 429。
- 账户正在因风控暂停：返回 503。

**开始回复前出错的映射**

| 原因 | 状态码 | 附带处理 |
| --- | --- | --- |
| 额度用完、没有可用额度、1302 限流 | 429 | 记下时间，10 分钟内直接返回 429 |
| 风控 3012、IP 被拦 | 503 | 暂停这个账户 1 小时 |
| 没登录、登录过期 | 502 | 错误信息提示去 ZCode App 重新登录 |
| 找不到 CLI、运行时不可用、进程异常退出 | 502 | 无 |

具体怎么识别这些错误，以第 0 步录到的真实事件为准。

**开始回复后出错**：把错误写成一段文字附在 `content` 末尾，然后正常结束这次回复。

**内容怎么分**：ZCode 的正文进 `content`，读文件、改文件、跑命令的过程进 `reasoning_content`，每个工具一行简短说明。

**中断**

- 客户端一断开，桥接给子进程发 SIGINT，5 秒后还没退出就发 SIGKILL。
- 单轮最长 30 分钟，可配置，到时同样处理。

**回退**：两个链接都在 router 里配 v3 回退策略。

- router 现有规则要求回退名单里的提供商声明同一个模型 ID。所以两个公开模型 ID（例如 `zcode-ask`、`zcode-work`）都要在桥接和备用提供商里各声明一次：
  - 桥接里映射到 `glm-5.3-flash@plan` 和 `glm-5.3-flash@edit`。
  - 备用提供商里映射到它自己的模型。
- 备用提供商由用户选定，例如 GLM Coding Plan 的 `https://open.bigmodel.cn/api/coding/paas/v4`。

## 权限

**zcode-ask**：`--mode plan`。依靠 ZCode 自带的只读命令白名单，不加额外规则。

**zcode-work**：`--mode edit` 加一条 `PreToolUse` Hook。

- **Hook 写在哪里**：写在 `~/.zcode/cli/config.json`，匹配 Bash 工具。
- **只在桥接进程里生效**：桥接给子进程设 `ZCODE_BRIDGE_RUN=1`；Hook 脚本没看到它就不输出任何决定，直接退出 0，所以桌面端和你自己跑的 CLI 不受影响。
- **白名单**：在 `~/.zcode-bridge/allow.json`，每条是命令开头的几个词，例如 `["go","test"]`、`["git","status"]`、`["git","diff"]`、`["bun","test"]`。
  - 命令里出现 `;`、`|`、`&`、`>`、`<`、`$`、反引号或换行，一律拒绝。
  - 匹配白名单的返回 allow，其他返回 deny，拒绝原因里列出允许的命令。
  - 脚本自己捕获所有异常（包括读不到白名单），一律输出 deny 并写日志。脚本崩溃或超时时 ZCode 怎么处理，由第 0 步确认。
- **安装**：由 `zcode-bridge install-hook` 写入，必须用户显式执行。它先显示改动、备份原文件，再合并写入，不碰其他字段；`uninstall-hook` 按同样方式移除。
- **每次运行都加**：`--disallowed-tools "AskUserQuestion EnterPlanMode ExitPlanMode Agent"`。是否同时移除 WebFetch、WebSearch，在第 0 步看到工具清单后决定。
- **建议**：work 链接在 git worktree 里使用。

## 启动和配置

**目录**：`~/.zcode-bridge/`，目录权限 0700，文件权限 0600。

| 文件 | 内容 |
| --- | --- |
| `config.json` | 端口、可用时段、并发上限、单轮超时、历史整理长度上限、ZCode.app 路径、运行时选择 |
| `key` | 本机 key，首次启动时生成 |
| `allow.json` | 命令白名单 |
| `provider_config.json` | 桥接专用的个人提供商配置，只含 `defaultModelSelection`，指向第 0 步确认的赠送额度提供商和 `GLM-5.3-Flash` |
| `sessions.json` | 会话表 |
| `logs/` | 不记录提示词和回复正文 |

**运行时选择**：优先用 `ZCode.app/Contents/MacOS/ZCode` 加 `ELECTRON_RUN_AS_NODE=1` 运行 `zcode.cjs`；不行再找系统里 24 及以上的 Node。

**子进程环境变量**

- `ZCODE_BUILTIN_PROVIDER_CONFIG_FILE`：指向 `ZCode.app/Contents/Resources/config/provider/zcode-builtin.json`。
- `ZCODE_PERSONAL_PROVIDER_CONFIG_FILE`：指向 `~/.zcode-bridge/provider_config.json`。
- `ZCODE_BRIDGE_RUN=1`。
- 透传 `HTTPS_PROXY` 和 `HTTP_PROXY`。

**禁止的操作**：桥接不执行 `zcode login`，不修改 `~/.zcode/v2/` 下的任何文件。

**启动方式**：`bun tools/zcode-bridge/src/main.ts`。启动时先跑 `zcode doctor --json`，失败就拒绝启动并给出原因。另附 launchd 配置示例，不自动安装。

**router 配置**（通过现有配置流程完成，不改 Core）

- 提供商：openai-compatible，地址 `http://127.0.0.1:<端口>/v1`，key 填本机 key，`headers` 加 `{"x-session-id": "{session}"}`，思考字段设为 `reasoning_content`。
- 模型：`zcode-ask` 对应 `glm-5.3-flash@plan`，`zcode-work` 对应 `glm-5.3-flash@edit`。
- 链接：`zcode-ask`、`zcode-work`，各自开启回退，名单是桥接加备用提供商。

## 第 0 步探针（实施前必做）

前提：用户装好 ZCode，自己登录，在 App 里领取当天额度。探针在可用时段内运行。用一次性目录做工作目录，不碰用户项目。

1. 用 App 自带运行时（`ELECTRON_RUN_AS_NODE=1`）能不能跑 `zcode.cjs --version` 和 `doctor --json`；不行再试 Node 24。
2. 赠送额度挂在哪个提供商下（start-plan 还是闲时套餐），提供商 ID 怎么写。`defaultModelSelection` 指向它时，新会话能不能用上，`--resume` 能不能沿用。
3. 录下 `stream-json` 的原始输出，各存一份：
   - 正常文本回复；
   - 带工具调用的回复；
   - 额度用完或不在时段；
   - 登录失效。

   确认文本是增量还是全量、工具事件的字段、错误长什么样、结果行有没有用量。
4. 同一会话 `--resume` 跑 3 轮，对照 App 里额度的变化和 `model_usage` 表，确认扣的是赠送额度，并算出每轮缓存读占输入的比例。
5. Hook：能不能读到 `ZCODE_BRIDGE_RUN`；在 edit 模式下返回 allow 能不能越过审批；返回 deny 能不能拦住；脚本崩溃或超时时，这次调用是放行还是拒绝。
6. 发 SIGINT 后，CLI 多久退出、结果行长什么样；这个会话能不能继续 `--resume`。
7. 用 `OPENCODE_CONFIG` 指向 `router-lab/opencode-config/` 下的测试配置，录下 OpenCode 发给 router 的起标题、压缩请求和中断后的下一轮请求，确认前面那几条判断规则成立。不修改任何 opencode.json。
8. 桌面端会不会读 `~/.zcode/cli/config.json` 里的 Hook。即使会读，标记也能保证它什么都不做，这一步只做记录。

结果写进 `evidence/zcode-bridge-probe/`，去掉账号信息、提示词正文和凭据。和本规格不符的地方，先改规格再实施。

**已定的备选方案**：如果第 5 条显示 Hook 的 allow 越不过审批，work 链接改用 `--mode yolo` 加同一个 Hook，并改为"默认全部拒绝"：白名单之外的 Bash 一律 deny，并另外移除其他有副作用的工具。

## 测试

**离线测试**（`bun test`，不联网，不需要 ZCode）

- 用一个假的 `zcode` 脚本回放第 0 步录到的事件。
- 覆盖：
  - SSE 翻译和 `reasoning_content` 拆分；
  - 开始回复前的状态码映射；
  - 开始回复后把错误写进正文；
  - 接续判断的各种情况；
  - 附带请求；
  - 排队和同会话串行；
  - SIGINT 后再 SIGKILL；
  - 单轮超时；
  - 会话表在重启和写到一半中断后的恢复；
  - 用量字段取不到时留空。
- Hook 脚本单独测试：没有标记时不做决定；白名单命中时放行；带特殊字符时拒绝；读白名单失败时拒绝。

**集成测试**：起本地 Core、桥接和假 CLI，验证：

- `x-session-id` 能替换成 HMAC 并到达桥接；
- 两条链接得到不同的会话；
- 返回 429 时 router 回退到备用提供商；
- 已经开始回复后不会回退。

**夜间验收**：用户在场，在可用时段内用测试配置的 OpenCode：

- ask 和 work 两个链接各聊 3 轮；
- 在 router 用量页确认第二轮起缓存读占比；
- work 链接里各试一次白名单内和白名单外的命令；
- 中途中断一次再继续；
- 白天确认能回退到备用提供商。

## 实施顺序

1. 第 0 步探针，并按结果修订本规格。
2. 事件翻译和运行器，配离线测试。
3. 会话表和接续判断。
4. HTTP 层、附带请求、状态码映射和排队。
5. Hook 脚本，以及 `install-hook`、`uninstall-hook`。
6. 集成测试和 router 配置说明。
7. 夜间验收。

## 风险（用户已选择接受）

- **违反条款**：官方说这份额度只限 ZCode 桌面端使用，从外部驱动 CLI 不是官方用法。请求由官方运行时生成，但用量异常仍可能触发 3012 风控，解封只能找 ZCode 客服，同一账号的付费套餐也会受影响。
- **接口会变**：ZCode 的 CLI 参数和 `stream-json` 格式没有稳定承诺，ZCode 一升级就要重跑第 0 步的录制。
- **Hook 不是沙箱**：白名单命令本身也可能被利用，比如测试脚本里写了别的东西。work 链接应在 git worktree 里使用。
- **改动 OpenCode 看不到**：ZCode 改的文件不进 OpenCode 的快照和撤销。
- **成本**：每轮固定有约 10 万 token 的提示词。第一轮和缓存失效后的那一轮按全价计算；赠送额度怎么折算缓存读，目前不清楚。

## 不做

- 自动领取额度。
- 驱动 `app-server`，或模仿 ZCode 客户端直接请求 zcode.z.ai。
- 把 OpenCode 的工具交给 ZCode 执行，或把 ZCode 的工具调用转成 OpenAI `tool_calls`。
- 修改 ModelRouter 的 Core、控制 API 或 GUI；在 GUI 里管理桥接。
- 多账号轮换。
- 支持 macOS 以外的平台。

## 参考

- [zai-org/ZCode](https://github.com/zai-org/ZCode)：`apps/zcode-cli/docs/usage/`（02、03、05、09、13）、`docs/zai-start-plan-provider.md`、`packages/core/src/permission/service.ts`、`packages/core/src/runtime/methods/context-refresh.ts`
- [gigio-skills zcode-cli 实测记录](https://github.com/gigio1023/gigio-skills/blob/main/skills/additional/zcode-cli/references/cli-contract.md)
- [TechYan/zcode_mcp](https://github.com/TechYan/zcode_mcp)
- [magpie-community/plugins#387](https://github.com/magpie-community/plugins/issues/387)、[#400](https://github.com/magpie-community/plugins/issues/400)、[#420](https://github.com/magpie-community/plugins/issues/420)
