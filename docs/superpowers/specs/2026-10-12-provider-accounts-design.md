# 服务商与账号管理设计（参考 OpenCode）

- 版本：R1.2 · 2026-10-12（保留 R1.1 §13；纳入用户接受的 thinker 四项裁决，新增 §14 OpenRouter 账号精度，并同步正文与实施顺序）
- 状态：用户已审阅通过 R1.2，四项裁决及精度方向已确认，不再逐项审批 Issue-01–04；指定修订完成并校验后 M0、M0.5 已获执行批准，无需重复审批，执行后报告并等待 M1 明确放行。本次委派仅修订 H/B/P 文档并校验，全部运行验证仍 NOT_RUN；此边界不是撤销执行批准。偏离或真正新缺口先报告，不替用户改契约。
- 用户指定执行前校订（保留 R1.2）：同步四批资格预算、应用/SDK 重试观测和当前审批状态，其余契约不变；执行权限以 H 为准，M0 frozen 依赖安装与 M0.5 禁探针资产下载/安装（包括在线补齐）分别适用，M1/真实用户文件服务/付费/CI 修改/提交/打包未获授权。
- 阶段：本版本的**阶段 B**。阶段 A 是 `2026-10-12-tui-minimal-mouse-design.md`（TUI 简约化 + 点击切换）；合并实施以 H `2026-10-12-release-a-b-handoff.md` 为最高优先级，A 原文作为历史保留。
- 基线：`main` 分支（`bc36a45`）。
- 与旧文档的关系：
  - `2026-10-07-upstream-hot-switch-design.md`：D4"服务商清单写在 TOML"、§10.1 首次配置流程、§10.2 中 `provider list` / `integrate --print` 的离线行为，被本文取代。切换语义（按"轮"生效、§7.5 唯一切换函数、D6 不按错误自动切换）完全沿用。
  - README 中"no OpenCode file is written"被本文 §5 取代：仅在用户确认后改写 `opencode.json`，并先备份。
  - `internal/credentials` 中预留的 `managed_local` 凭据类型由本文实现。
  - 热切换设计 §6.3 中"续请求"的路由规则、D6"不做任何由出错触发的切换"的表述、§13 的 `router use --now`，被本文 §3.6 取代：只保留一种生效模式，不提供 `--now`。

## 1. 目标

像 OpenCode 的 `/connect` 一样使用 router：

1. 在 TUI 里选一家服务商 → 粘贴 key，或沿用 OpenCode 已保存的 key → 立即可用。不编辑 TOML，不重启 Core。
2. 同一家服务商可以添加多个账号，每个账号都是一个可切换的上游。
3. 模型上下文上限默认取服务商的默认值，也可以自定义（单位 10 万）；确认后写入 `opencode.json`（自动备份）。
4. 切换仍是点击 + 确认，按"轮"生效，不关闭、不重启下游。
5. 每个本地 OpenRouter 账号可设置默认 / FP8 / 自定义精度集合，所有入口共享该账号设置；其他模板不提供精度设置（§14）。

本版只支持 4 家服务商、1 个模型（用户确认）。

### 1.1 成功标准

从一台没有 router 配置的机器出发，全程不手动编辑任何文件：

`router init` → `router serve` → TUI 中连接 OpenCode Go（沿用 OpenCode 的 key）→ 写入 `opencode.json` → 重启 OpenCode，对话正常 → TUI 中添加两个 Command Code 账号 → 点击切换到第二个账号 → 下一条用户消息走新账号，当前轮不中断。

## 2. 关键决定

| # | 决定 | 来源 / 理由 |
|---|---|---|
| P1 | **内置静态目录**：服务商与模型编译进二进制，随版本更新，不联网拉取 | 对应 OpenCode 的 models.dev 目录；保持 router 离线、可复现，"同一模型"的认定每次发布时人工核实 |
| P2 | **服务商（目录模板）与账号（实例）分开**：账号 = 模板 + 账号 id + 凭据；账号是入口的上游，也是切换单位；同一模板可有多个账号 | 用户：需要同一家多个账号（如 commandcode / commandcode2）。等价于 OpenCode 里用同一 baseURL 再定义一个自定义 provider 的做法 |
| P3 | 账号 id 符合 `^[a-z0-9][a-z0-9._-]{0,63}$`；第一个账号默认取模板 id（`commandcode`），之后默认 `commandcode-2`、`-3`…，创建时可改；创建后不可改名；删除后不复用（§13.2） | 会话绑定、用量统计、当前选择都以账号 id 为键 |
| P4 | **key 存储**：Router 自己的 `<state-dir>/accounts.json`（0600，原子替换），格式仿照 OpenCode 的 auth.json；也可以选择"沿用 OpenCode 已保存的 key"，只存引用、不复制。Router 永不写 OpenCode 的 auth.json | 用户确认 |
| P5 | **Core 是唯一写入方**：TUI 与 CLI 都通过控制接口增删账号、更换 key、改上限、写 `opencode.json`；Core 未运行时，这些命令提示先执行 `router serve` | 账号变化要同步更新运行中的路由表；避免多进程并发写 |
| P6 | **账号增删即时生效**：Core 重新编译路由表并原子替换，不重启 | 满足"连接后立即可用" |
| P7 | **入口宣告的上限与账号无关**：默认上下文 = 目录中该模型在 4 家服务商默认上下文的最小值；输出上限同样取最小值 | 用户："默认选择提供商默认的上下文"。取最小值才能保证切到任何一家都不会超限；增删账号不改变宣告值，`opencode.json` 不必因此重写 |
| P8 | **自定义上下文**：整数 N（1–10），表示 N × 100,000 token；留空 = 默认；不得超过默认值；按入口保存在 SQLite，重启后保留；输出上限不变 | 用户："自定义输入框，单位为 100k" |
| P9 | **写入 `opencode.json`**：先预览，用户确认后备份再原子写入；只改 router 自己的 provider 段 | 用户确认 |
| P10 | **TOML 简化为 schema 3**：只保留 `[server]`、可选路径覆盖与 `[endpoints.*]`；删除 providers / models 段；本版不支持自定义服务商 | 服务商与账号来自目录和 accounts.json；入口仍按 agent 声明（见 §3.3） |
| P11 | **入口保留**：入口仍在 TOML 中声明，每个入口指定一个目录模型；上游自动等于"当前全部账号"；每个入口独立选择账号 | 保留现有"plan / code / review 各自一个入口、各自切换"的能力 |
| P12 | 保存 key 时**不**联网验证 | 与 OpenCode 一致；验证会产生费用，保留现有显式的 `router doctor --live` |
| P13 | **只有一种切换生效模式**：进行中的轮在原账号上跑完；如果原账号在这一轮里出错或无响应，这个会话立即跟随新选择（§3.6） | 用户：轮内留在原服务商能保住缓存，一般更省钱；同时要能救急。一种规则同时满足两者，就不需要两个按钮 |
| P14 | **切换前提示缓存代价**：确认时显示有多少活跃会话、约多少输入 token 将按缓存未命中计费；只显示 token 数，不估算金额（§3.7） | 用户确认。价格分高峰、低峰，且各家不同，金额估算容易误导 |
| P15 | 入口可选 `body`：inbound → 目录 provider/model → endpoint，按顶层键覆盖、嵌套整体替换；**用户批准的唯一精度例外**：最后按实际账号覆盖/移除 `provider.quantizations`，非 OpenRouter 移除顶层 `provider`（§14.4） | 保留费用/推理参数入口控制，但 lower-priority body 不得绕过账号精度或向其他模板泄漏 OpenRouter 专用对象 |
| P16 | accounts.json 增加 `type: "env"`（从环境变量读 key）；Core 未运行时，允许外部工具在私有状态目录里预置 accounts.json | 测试工具和 CI 可以不把 key 写到磁盘；Core 运行期间仍然只能通过控制接口修改（P5） |
| P17 | OpenRouter 精度按本地账号存储，默认不发 quantizations、FP8 发 `["fp8"]`、自定义为 12 枚举允许集合；不改模型/reasoning/limits，不隐式降级或重试 | 用户接受 thinker 精度方案；静态官方依据与边界见 §14 |

### 2.1 保留的不变量

- key 只存在于 `accounts.json` 或 OpenCode 的 auth.json，以及 Core 处理单个请求时的内存中。key 不进 SQLite、日志、快照、错误信息、控制接口响应，也不出现在 TUI 渲染中（输入框中显示的末 4 位除外）。必要例外全部列在 §13.5。
- 控制接口中携带 key 的请求体不得被记录，出错时也不回显。
- 一个账号的 key 只发往该账号所属模板的 `base_url`。
- 每个入站请求至多派发一次上游；不自动重试；不按错误自动切换（D6）。
- data / control 只监听 `127.0.0.1`；data token 与 control token 分离；校验 Host / Origin。

## 3. 目录、账号与入口

### 3.1 内置目录（本版）

模型：`deepseek-v4.1-flash`。

| 模板 id | 名称 | base_url | 上游模型 id | 默认上下文 / 输出 |
|---|---|---|---|---|
| `opencode-go` | OpenCode Go | `https://opencode.ai/zen/go/v1` | `deepseek-v4.1-flash` | 1,000,000 / 384,000 |
| `commandcode` | Command Code | `https://api.commandcode.ai/provider/v1` | `deepseek/deepseek-v4.1-flash` | 1,000,000 / 393,216 |
| `deepseek` | DeepSeek | `https://api.deepseek.com` | `deepseek-flash` | 1,000,000 / 384,000 |
| `openrouter` | OpenRouter | `https://openrouter.ai/api/v1` | `deepseek/deepseek-v4.1-flash` | 1,048,576 / 943,718 |

**宣告给 OpenCode 的默认上限：context 1,000,000 / output 384,000。**

数据来源（2026-10-12）：
- OpenCode 1.18.35 本地模型目录：opencode-go、openrouter；
- 项目 `configs/live-opencode-profiles.json` 与用户本机 `opencode.json`：commandcode；
- DeepSeek 官方定价页：`deepseek-flash` = DeepSeek-V4.1-Flash，上下文 1M，输出最多 384K。

每个模板还要带上现有 provider 结构里的差异开关（`headers` / `body` / `reasoning_field`，以及 opencode-go 的会话头 `x-opencode-session`），取值沿用 `configs/live-opencode-profiles.json` 与 live 测试结论。OpenRouter 的取值见 §10 待核实项，核实前在 TUI 中标记为"未验证"。

### 3.2 accounts.json

格式为带版本号的数组，完整定义见 §13.2：

```json
{
  "version": 1,
  "accounts": [
    { "id": "opencode-go",   "provider": "opencode-go", "type": "opencode", "ref": "opencode-go" },
    { "id": "commandcode",   "provider": "commandcode", "type": "opencode", "ref": "commandcode" },
    { "id": "commandcode-2", "provider": "commandcode", "type": "api", "key": "sk-..." }
  ],
  "retired": []
}
```

- `type: "api"`：key 由 Router 保存。
- `type: "opencode"`：读取 OpenCode auth.json 中 id 为 `ref`、`type` 为 `api` 的条目。每次请求都现读，不缓存（沿用 `resolveOpenCode`）。不做来源之间的回退。
- `type: "env"`：`{"provider": "commandcode", "type": "env", "env": "COMMANDCODE"}`，从 Core 进程的环境变量读取（沿用 `resolveEnv` 的变量名规则）。可以通过 CLI 的 `router auth login <模板> --env <变量名>` 创建，TUI 不提供这个选项。
- 写入方式：临时 write → file fsync → close → rename → directory fsync，权限 0600；rename 为逻辑提交点，前后失败语义见 §13.1；解析时拒绝重复键、未知字段和未知模板。
- version 仍为 1；OpenRouter 条目可带 `openrouter_quantizations` 非空规范数组，默认省略；其他模板携此字段（即使 null）拒绝。替换 auth 保留精度，完整默认/null/数组规则见 §14.2–3。
- 数组顺序就是创建顺序，也是判定"第一个账号"的依据。删除后 id 不复用（§13.2）。
- OpenCode auth.json 的路径：默认取 OpenCode 的数据目录（macOS / Linux 为 `$XDG_DATA_HOME/opencode/auth.json`，未设置时为 `~/.local/share/opencode/auth.json`），TOML 中的 `opencode_auth_file` 可以覆盖。

### 3.3 TOML schema 3

```toml
schema_version = 3

[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
# 可选：opencode_auth_file / opencode_config_file

[endpoints.main]
model = "deepseek-v4.1-flash"
# path_prefix 可选，默认 "/<入口 id>"
# body 可选（P15），例如：body = { reasoning_effort = "low" }
```

- `router init` 生成上面这份模板（一个入口 `main`）。用户可以按 agent 增加入口，例如 `plan` / `code` / `review`；修改入口需重启 Core，与现在一致。
- schema 2 配置在 `config check` / `serve` 时报错，提示改用新格式。不做自动迁移（沿用 D7）。

### 3.4 入口的上游与当前选择

- 入口的上游 = 当前全部账号（模板必须提供该入口的模型；本版 4 家都提供）。
- 第一次有账号时，每个入口的当前选择 = 第一个账号。启动时如果保存的选择已不存在（例如有人手改了 accounts.json），回到第一个账号，并在快照的 `reset_from` 中写明。
- 没有任何账号时：入口没有可用上游，模型请求返回 503，错误码 `no_account`，提示"未连接任何服务商账号"。
- 切到一个凭据不可用的账号：沿用现有逻辑，返回 422。

### 3.5 删除账号

以下情况拒绝删除（409 `account_in_use`），并说明原因：
- 它是任一入口的当前选择，且还有其他账号可以切过去（提示先切走）；
- 有会话正在用它跑完本轮；
- 有进行中的请求在用它。

它是唯一的账号时允许删除，删除后各入口进入"无选择"状态（§13.2）。

其余情况按 §13.1 的"预校验 → 提交 → 发布 → 选择对齐"执行。删除检查与路由决策、切换之间的互斥也见 §13.1。历史用量记录保留，按账号 id 显示。

### 3.6 切换在进行中会话上的生效规则（唯一模式）

**会话区分。** 预期 OpenCode 1.18.35 自定义 provider 请求带 `x-session-affinity` 与 `X-Session-Id`，同 session 相等/稳定，subagent 独立；M0.5 必须用真实 CLI 核实，文档不充当运行 PASS。router 对 ID 做 HMAC，按（会话，入口）分别维护绑定、锁和观测；并行会话互不影响。

**新一轮请求**（最后一条消息是 `user` 或 `system`）：沿用现有规则，发往当前选择。

**续请求**（最后一条消息是 `tool` 或 `assistant`）：

| 条件 | 发往 | `decision` |
|---|---|---|
| 绑定账号 = 当前选择 | 绑定账号 | `turn_continuation` |
| 绑定账号 ≠ 当前选择，且这个会话在绑定账号上的上一个请求没有失败 | 绑定账号（本轮跑完） | `turn_continuation` |
| 绑定账号 ≠ 当前选择，且这个会话在绑定账号上的上一个请求失败了 | 当前选择，更新绑定 | `follow_after_failure` |
| 绑定账号 ≠ 当前选择，且绑定账号的凭据当前不可用 | 当前选择，更新绑定 | `follow_after_failure` |
| 没有绑定，或绑定账号已不存在 | 当前选择 | `forced_switch`（沿用） |

- **"失败"的范围**：上游返回 408 / 429 / 5xx、连接失败、上游超时，以及下面的"切换后无响应中断"。以下情况**不算**失败：400 一类的请求错误（换服务商也会同样出错）、客户端主动取消。
- **只看本会话**：判断依据是同一会话、同一入口的请求结果，记录在内存中的运行时观测里（扩展 `RuntimeObservation`），Core 重启后清零。清零后最坏的情况是在旧账号上多失败一次。一个会话失败不会让其他会话迁移。重叠请求、迟到结果怎么处理，见 §13.3。
- **切换后无响应中断**：一个请求发往的账号已经不是当前选择，而且下游尚未提交（`CommitState == no`）时，满 30 秒 router 就中断它，返回 504 `upstream_timeout`，并记为失败。计时起点、多次切换时怎么处理、迟到的续请求怎么处理，都见 §13.3。下游已经提交的请求不受影响，照常收完。账号一直是当前选择时，不启用这个中断，现有超时不变。
- **与 OpenCode 的配合（待资格实测）**：本机 OpenCode 应用层对 408 / 409 / 429 / ≥500 的重试上限为 5，无 `retry-after` 时应用层间隔对照约 2、4、8、16、30 秒；尚未找到关闭底层 SDK retry 的设置，不能排除两层叠加，应用层 5 次不意味着 wire 总入站至多 6。M0.5 用真实 custom provider 直连 stub 核实 429/504 的持续失败、两次失败后成功及工具续请求，按 §13.6 四批锁定预算，分别记录应用层重试、SDK 层可见重试及实际总入站次数/间隔；不可归因的分层计数如实说明，不仅因总数超过 6 就判程序 bug，不放宽原资格行为/PASS。重试是新的入站请求，Router 不重试；M6 才证明新 Router 救回本轮。公开 `GoUsageLimitError` envelope 必须核对并实测自定义路径识别，不以名字/SDK源码当 CLI PASS；可能不重试时新用户消息仍跟当前选择。旧 Core 把 fake 5xx 映成 502，不能据此证明 CLI 重试了 504。
- **账号精度不按轮冻结**：本表选出的实际账号提供该次请求的精度，不从入口当前选择偷取；决策冻结 Route/精度/View revision/final body，活动网络请求不变。精度发布后下一次入站（含 tools/retry）读取该实际账号的新精度，不改变本表的绑定/selection generation/30秒计时（§14.4）。
- **不变量**：router 自身不重试；每个入站请求至多派发一次上游；当前选择只由用户（以后加上日历）改变。错误不会改变选择，只决定一个已经被用户切走的会话，什么时候提前跟过去。
- **成本说明（写进帮助浮层）**：缓存跟着会话的前缀走，不跟着轮次走。会话第一次在新账号上请求时，整段历史按缓存未命中计费。本轮留在原账号，避免的是"轮中途"多付一次这笔钱。

### 3.7 切换代价提示

- **活跃会话**：在该入口上、最近 60 分钟内有请求、且绑定账号不是目标账号的会话。窗口长度是常量，不做成配置。
- **每个会话的估算值**：该会话在该入口上最近一个已完成、且 `prompt_tokens` 已知的请求的 `prompt_tokens`。没有已知用量的会话单独计数，不当作 0。
- **计算位置**：Core 从 SQLite 的请求记录中计算（快照里只有最近 50 条请求，不够用）。快照中每个入口新增 `active_by_account`：按账号给出 `sessions`、`prompt_tokens`（已知部分之和）、`usage_unknown_sessions`。TUI 和 CLI 对目标账号 t 汇总"所有 a ≠ t 的账号"，得到提示数字。
- **文案**：
  - 有活跃会话：`约 3 个活跃会话、120 万输入 token 将按缓存未命中计费`；
  - 有用量未知的会话时追加：`（另有 1 个会话用量未知）`；
  - 没有活跃会话：`当前没有活跃会话，不产生额外缓存成本`。
  - token 数 ≥ 1 万时以"万"为单位，保留一位小数。
- **定位**：这是估算值。会话可能不再发请求，下一次请求的 prompt 也会略大于上一次。只用于切换前给出量级，不参与路由，不写入记录。

## 4. 上下文上限

- 默认值见 §3.1。自定义值 N 的取值范围是 1–10，写入的 context 为 N × 100,000；输出上限保持默认值。
- 效果说明（写进帮助浮层）：在未设置 `compaction.reserved` 时，OpenCode 1.18.35 会在"已用 token ≥ context − min(输出上限, 32,000)"时自动压缩。例如 N = 3 时，约在 268,000 token 时压缩。
- 修改上限后，快照中该入口标记为"OpenCode 配置待同步"，直到下一次成功写入 `opencode.json`。

## 5. 写入 opencode.json

- 目标文件：默认是 OpenCode 的全局配置 `~/.config/opencode/opencode.json`，TOML 中的 `opencode_config_file` 可以覆盖。
- **预览**：Core 读取目标文件，计算每个入口的 provider 段 `local-router-<入口 id>` 将要写成什么。provider 段内容沿用现有 `integrate --print`：`npm` 为 `@ai-sdk/openai-compatible`，`baseURL`，`apiKey` 为 `{file:<data-token 绝对路径>}`，模型 `router`，`limit` 取宣告值。预览结果包括：`preview_id`、动作（新建 / 更新 / 无变化）、改动前后的 router 段（已脱敏）、警告。
- **写入**：请求只带 `preview_id`。Core 重新计算，不一致返回 409 `preview_stale`，要求重新预览。一致时：
  1. 复制原文件为 `opencode.json.router-bak-<UTC 时间戳>`（权限 0600）；
  2. 只替换或新增当前各入口对应的 `local-router-<入口 id>` 键，其余内容与键顺序保持不变；
  3. rename 前再比对一次 sha，然后原子写入，保留原文件权限；
  4. 返回备份路径。
- **拒绝写入**（退回显示可复制的配置片段）：符号链接或非普通文件、含注释或尾随逗号（JSONC）、重复键、无法解析、`provider` 不是对象。
- 文件不存在、管理范围、并发、脱敏、备份权限的完整规则，见 §13.4。
- 同一目录下同时存在 `opencode.json` 与 `opencode.jsonc` 时，在预览中给出警告（合并规则见 §10）。
- 不修改 agent 的 `model` 字段。由用户自己把 agent 指向 `local-router-<入口>/router`，文档中给出示例。
- 写入成功后提示：`已写入，备份：<路径>。重启 OpenCode 后生效`（若核实 OpenCode 会热加载配置，再改文案）。

## 6. 控制接口（API 3）

本文对快照与切换接口有不兼容修改，控制接口版本升到 3，Core / CLI / TUI 同时升级。所有接口沿用现有约束：control token、Host / Origin 校验、严格 JSON（拒绝重复键和尾随内容）、请求体 ≤ 4 KiB、不跟随重定向、不重试、不记录请求体。

| 接口 | 用途 | 主要响应 |
|---|---|---|
| `GET /api/v3/snapshot`、`/api/v3/events` | 新增 `catalog`、安全 `accounts`（含 OpenRouter 专属 optional/null 精度，§14.3）、入口 model/limits/opencode_sync/active_by_account（§3.7）。不含任何 key 片段 | 同现有 |
| `POST /api/v3/accounts` | `{id, provider, auth: {type: "api", key} \| {type: "opencode", ref} \| {type: "env", env}}`；可选顶层 `openrouter_quantizations`（§14.3） | 201 `{account, warnings}` / 400 / 409（id 已存在或已退休）/ 422（ref 不存在/非 api；env 缺失/非法 key） |
| `PUT /api/v3/accounts/{id}/auth` | 更换凭据，保留精度 | 200 `{account, warnings}` / 400 / 404 / 422 |
| `PUT /api/v3/accounts/{id}/precision` | 必含 `{quantizations: 非空数组 \| null}`，仅 OpenRouter，线上只保存不 probe（§14.3） | 200 `{account, warnings}` / 400 / 404 |
| `DELETE /api/v3/accounts/{id}` | 删除账号（规则见 §3.5） | **200** `{"warnings":[]}`（有警告填数组，绝不带已删 account）/ 404 / 409 |
| `GET /api/v3/opencode/auth` | 列出 OpenCode auth.json 中的条目，只返回 id 与 type | 200；文件不存在时返回空列表 |
| `POST /api/v3/endpoints/{id}/selection` | 切换；请求体字段改名为 `account` | 同现有 |
| `PUT /api/v3/endpoints/{id}/context-limit` | `{hundred_k: 1..10 \| null}` | 200 / 400 / 404 |
| `GET /api/v3/opencode/config/preview` | 预览（见 §5、§13.4），返回 `preview_id` | 200 / 422（无法解析或拒绝写入的文件） |
| `POST /api/v3/opencode/config/apply` | `{preview_id}` | 200 `{backup_path \| null}` / 409 `preview_stale` / 422 |
| `POST /api/v3/accounts/{id}/probe` | 付费探测（§13.5）；同一账号同时只允许一个 | 200 `{state, error_code, http_status, duration_ms}` / 404 / 409（已有探测在进行） |

key 的本地校验：非空，长度 ≤ 1024，只允许可打印 ASCII 且不含空白（粘贴时去掉首尾空白和换行后再校验）。

账号 mutation 的 warnings 必须存在，正常为 `[]`；提交前存储失败返回 503，提交后成功/warning 规则见 §13.1。不提供 DELETE 204 兼容或 warning header。精度不升级到 API4。

## 7. CLI

所有命令都通过运行中 Core 的控制接口执行，与 `router use` 一致。命令设计对照 `opencode auth login / list / logout`。

- `router auth login`：交互式模板/id/无回显 key 或 OpenCode ref；OpenRouter 可选精度。非交互形式：`router auth login <模板> [--id <账号>] [--precision <default|fp8|comma-list>] (--key-stdin | --opencode <ref> | --env <变量名>)`。精度与凭据一次原子 create，非 OpenRouter 使用 --precision 拒绝。
- `router auth list`：列出账号、模板、凭据类型、是否可用及 OpenRouter 精度，不显示 key。
- `router auth logout <账号>`：删除账号。
- `router auth precision <账号> <default|fp8|comma-list>`：调用 precision PUT，同 §14.1 语法。
- `router use <账号> [--endpoint <入口>]`：执行前打印 §3.7 的代价提示（取自当前快照）。不额外询问确认，保持现有的脚本行为。
- `router limit <入口> <1-10 | default>`。
- `router integrate opencode --print`（只打印）或 `--write`：显示预览后询问 y/N；`--yes` 跳过询问。
- `router provider list`：列出内置目录（离线）。`router endpoint list`：列出 TOML 中的入口（离线）。
- `router doctor --live --account <账号>`：调用 Core 的 probe 接口（§13.5）；CLI 进程不再读取凭据。离线的 `router doctor` 不再解析任何凭据。
- 任何命令都不接受以命令行参数传入的 key，只有 `--key-stdin`。
- 账号 mutation 成功即 exit0；warning 打到 stderr，不污染机器 stdout。超时/网络/成功响应解码失败为结果未知，不自动重试，也不要求用户重发已提交 mutation。

## 8. TUI（在阶段 A 基础上的改动）

- 第 4 页"配置"改为**"服务商"**。监听地址、配置文件路径等移到该页底部一行。
- 概览页的入口块列出该入口的账号（即上游），末尾加一行可点击的 `+ 连接服务商`。

### 8.1 服务商页

```
  服务商                                                     [+ 添加账号]
  OpenCode Go    opencode-go      可用 · 沿用 OpenCode (opencode-go)
  Command Code   commandcode      可用 · 沿用 OpenCode (commandcode)
                 commandcode-2    可用 · Router 保存
  DeepSeek       —                未连接                          [连接]
  OpenRouter     —                未连接 · 未验证                 [连接]

  入口 main   deepseek-v4.1-flash
    上下文上限   默认 1,000,000      自定义 [ 3 ] × 10 万 = 300,000
    输出上限     384,000
    OpenCode    待同步                                [写入 opencode.json]

  Core 127.0.0.1:8788 · 数据 127.0.0.1:8787 · ~/.config/router/config.toml
```

- 点击账号行：展开 `[更换 key] [删除]`；OpenRouter 另有 `[精度]`，其他模板隐藏。删除确认/409原因沿用；历史用量保留。
- `[连接]` 和 `[+ 添加账号]` 打开连接对话框。

### 8.2 连接对话框

```
  连接 Command Code
  账号 id      [commandcode-2           ]
  (•) 粘贴 API key        [••••••••••••a1b2]
  ( ) 沿用 OpenCode 的 key [commandcode2 ▾]
                                     [保存]  [取消]
```

- 粘贴使用 OpenTUI 的 `usePaste`，也允许直接键入。key 掩码按 §13.7：≥12 显示末4位，否则全部遮罩。
- OpenRouter 连接表单增加默认 / FP8 / 自定义（ASCII comma-list）精度；现有账号 `[精度]` 编辑同语法（§14.5），其他模板隐藏。空自定义/非法输入不提交、不悄悄恢复默认。
- "沿用 OpenCode"的下拉列表来自 `GET /api/v3/opencode/auth`，只列出 `type = api` 的条目；没有条目时该选项置灰。
- Enter 保存，Esc 取消。对话框关闭时，无论保存与否，都释放 key 缓冲区引用；JS 字符串不声称主动清零（§13.5）。
- 错误按 §6 的状态码显示中文原因，不回显 key。
- 成功含 warning 显示“已完成但有警告”；当前账号/精度等快照，不乐观。响应未知只提示查看快照/status，不自动重试。

### 8.3 上限输入与写入 opencode.json

- 自定义框只接受 1–10 或留空。提交后调用 `context-limit` 接口，结果以快照为准。
- 点击 `[写入 opencode.json]` 后打开预览浮层：显示目标路径、动作、改动前后的 router 段以及警告，按钮为 `[确认写入] [取消]`。确认后调用 apply，显示备份路径，并提示重启 OpenCode。

### 8.4 阶段 A 中需要随之调整的地方

- 切换请求体字段改为 `account`，路径改为 `/api/v3/...`。
- 切换确认条改为两行，打开期间正文少显示一行：
  ```
  切换 main：commandcode → deepseek？进行中的轮在原账号跑完，出错时立即跟随
  约 3 个活跃会话、120 万输入 token 将按缓存未命中计费          [确认 Enter]  [取消 Esc]
  ```
  只有这一个确认按钮，不提供"立即生效"。代价数字随快照实时更新。
- 阶段 A 的"Go 代码零改动"只约束阶段 A 本身。

## 9. 不做

- 自定义服务商或自定义模型；联网目录；OAuth 登录（例如 OpenCode 中 openai 的 oauth 条目）。
- 保存 key 时自动验证；账号改名；修改 OpenCode 的 auth.json；修改 `opencode.json` 中 agent 的 `model` 字段。
- 高低峰自动切换（下一版本，见 §12）。
- Windows / Linux 上 OpenCode 的路径差异：本版只保证 macOS，其他平台标记为 NOT_RUN。

## 10. 待核实（实施前或实施中完成，结论写回本文）

1. OpenCode 1.18.35 是否会热加载 `opencode.json`（决定提示文案）；全局目录中 `opencode.json` 与 `opencode.jsonc` 并存时的合并规则。
2. OpenRouter：`reasoning_details` 回传格式（README 中仍是 NOT_RUN 遗留项）；是否需要在请求体里固定后端服务商以保住缓存命中。核实前 TUI 标记为"未验证"。
3. 4 家服务商的 `headers` / `body` / `reasoning_field` 取值，以现有 live 测试结论为准，逐家确认。
4. OpenCode 1.18.35 遇到 `GoUsageLimitError` 时是否自动重试；router 返回的 504 是否按可重试错误处理（AI SDK 的规则是 ≥500 可重试，用合成测试确认）。
5. Command Code 多账号使用同一个 `base_url`。用户本机 `opencode.json` 中 commandcode 与 commandcode2 均为 `https://api.commandcode.ai/provider/v1`，已一致。
6. OpenRouter 精度官方静态契约见 §14.1（此前规格写作阶段仅查公开文档）；真实模型可用精度/无匹配错误、筛选/failover/backend/cache/reasoning 均 **NOT_RUN**，需每项独立授权。M6 的 local fake 不升级这些结论。

## 11. 实施顺序与测试

### 11.1 顺序

1. **B1** 内置目录（含模板冻结与 `routertest` 测试注入，§13.6）+ schema 3 配置解析 + `router init` 新模板；
2. **B2** accounts.json（§13.2 格式）读写、`managed_local` / `opencode` / `env` 引用解析；
3. **B3 / M1** 先完成并冻结整个 `002`（§13.6），再做单 View/两锁（§13.1）、mutation/删除/无账号、失败跟随/中断（§13.3）与精度冻结/最终组装（§14）；
4. **B4 / M2** API3/快照（含 active_by_account、probe、精度 PUT 与 exact DELETE）；
5. **B5 / M2** 复用 M1 冻结的 `002` 实现上限存储/宣告与同步行为，不改 checksum；
6. **B6** `opencode.json` 预览与写入；
7. **B7** CLI；
8. **B8** TUI 服务商页与对话框；
9. **B9** README / quickstart / 旧设计文档的修订说明。

### 11.2 自动化测试

**Go：**
- accounts.json：0600 权限、原子替换、重复键 / 未知字段 / 未知模板一律拒绝。
- 用一个哨兵 key 跑完整流程（创建、请求、出错、快照、日志），断言该 key 不出现在 SQLite、日志、快照或任何响应中。
- 并发：路由表替换与进行中的请求并发执行时 `go test -race` 通过；进行中的请求用的是旧路由表，且能正常完成。
- 删除规则的三种 409 情况；无账号时返回 503。
- 上限的边界值（0、1、10、11、null）。
- §13.1：临时 write/file fsync/close/rename 前或自身失败均未提交；rename 后 directory fsync 失败仍 publish/align 成功，warning 顺序/去重/正常[]；选择对齐失败无选择、下次 mutation/start 重试。客户端取消不跳过已 commit 收尾；进程 crash 重读文件；断电不冒称旧/新二选一。删除与新请求/切换竞态不删正在使用者。
- §13.2：数组顺序决定第一个账号；已退休 id 返回 409；删除唯一账号后进入无选择状态。
- §13.3：迟到的旧结果不覆盖新结果；A → B → A 撤销计时；A → B → C 不重置计时；迟到的续请求同样受中断约束；下游已提交的请求不被中断。
- §13.4：`preview_stale` 的各种触发方式（文件、上限、入口变化）；新建文件的权限与 `backup_path: null`；符号链接、重复键、JSONC 拒绝写入；未管理的 `local-router-*` 键保持不动；"改动前"内容已脱敏；备份文件权限 0600。
- §13.6：001 hash/全部旧记录含NULL/主键/四请求索引保留，版本化 DDL/行/surface及账本尾未知检查；未知/checksum preflight 拒绝 DB/sidecar 字节权限不变；合法002每阶段故障逻辑回滚、不收流量，RecoverInterrupted另测；旧binary拒2、无 downmigration。产品构建注入无效，测试构建非回环模板移除。
- §3.6：表中每一行都要覆盖；"不算失败"（400、客户端取消）不触发跟随；同入口两个并行会话只有失败者跟随；救急只作用于切换后CommitState=no的旧账号请求，已提交header也不能中断。未切换时上游失败走既有safe relay（4xx保status、5xx映502及安全限长info），不跟随，不声称原body字节透传。
- §3.7：60 分钟窗口的边界；已绑定目标账号的会话不计入；用量未知的会话单独计数；同一会话只取最近一个已知用量；多个入口互不串算；快照大小仍在 512 KiB 预算内。
- 用合成上游跑 OpenCode 1.18.35：工具循环中旧账号返回 429 → 切换 → OpenCode 的重试落到新账号，这一轮完成。
- `opencode.json` 写入：用 golden 文件验证其余内容与键顺序不变；JSONC 拒绝写入；sha256 不一致返回 409；生成备份文件；保留原权限。
- §14：规范化/null/[]/混合类型/重复值与重复键/未知枚举；非 OpenRouter 在线400/离线字段拒绝；多账号独立/多入口共享/replace-auth保留/retired不动；活动请求旧冻结、新tools/retry生效、旧绑定实际精度、preview stale而file sync不变；inbound/template/body绕不过、default删除/非OpenRouter strip；fake无匹配不retry/降级/改选择；API3生成类型/DTO optional-null一致、512KiB/key无泄漏。
- mutation wire：create201/auth200/precision200安全 account+warnings；DELETE仅200精确 warnings对象，无account/204/header兼容；CLI exit0/stderr、客户端 unknown 不重试。

**TUI：**
- 连接对话框键盘与鼠标；粘贴掩码按§13.7（≥12才显示末4位）；关闭/异常退出后不再持有key引用。
- 各错误码对应的中文文案。
- 服务商页投影在 80 列与 120 列下的输出。
- OpenRouter精度显示/连接/编辑：Tab/Shift+Tab/箭头/键入粘贴/Enter/Esc、键鼠同Action、focus guard/mouse=0、一次提交且等snapshot；非OpenRouter隐藏、未验证标记保留，非法自定义不恢复默认。

### 11.3 真实费用验证（每项需用户单独授权）

- 4 家服务商各做一次 smoke 测试。
- OpenRouter 的 reasoning 回传、真实模型精度/无匹配/筛选/failover/backend/cache验证；各项均需单独授权，静态文档/local fake不代替live结果。
- 同一会话跨服务商切换：至少覆盖 commandcode → deepseek 与 commandcode → openrouter；外加同一模板两个账号之间的切换。
- 写入 opencode.json 并重启 OpenCode 后，确认新上限生效，并在接近上限时触发压缩。

## 12. 下一版本（本版不做）

**按 DeepSeek 高低峰自动切换。** 官方时段（2026-10-12 核实）：

- 高峰：UTC 周一至周五 01:00–04:00、06:00–10:00，即北京时间 09:00–12:00、14:00–18:00；
- 中国法定节假日与周末全天为低峰；
- 低峰价格是高峰的一半。

可能的用法：低峰时走 DeepSeek 官方账号，高峰时走订阅制账号（opencode-go / commandcode）。实现方式是按时间调用 §7.5 的唯一切换函数，切换单位是本文定义的账号。

设计时要考虑缓存成本：缓存跟着会话前缀走，下一轮切过去同样要多付一次全量未命中。以 DeepSeek 价格估算，未命中价约为缓存命中价的 50 倍，所以定时切换时，"已有会话留在原账号、只让新会话走新账号"（会话级粘滞）可能更省钱。是否采用由下一版决定。

动工前需要：
- 再次核实时段；
- 确定节假日日历的数据来源；
- 定义手动切换与日历之间的优先级。

## 13. 实施契约补充（R1.1 基础，R1.2 纳入已裁决变更）

本节补齐实施审阅缺口，R1.2 四项变更已获用户确认。正文相关位置同步；如仍有冲突，§13/§14 的专项契约覆盖正文，H 始终优先。不重开旧四 Issue，新缺口单列。

### 13.1 运行时视图与账号变更

**运行时视图。** 把"路由表 + 账号列表 + 修订号"合成一个不可变的运行时视图，用一个原子指针发布。会话路由器、请求派发、快照生产者都从这个指针读取，不再各自持有 `*configured.Graph`。源码现状是三处分别持有：`session.Router`、`serve` 的派发器、`SnapshotProducer`。

**两把锁。**
- **变更锁（互斥锁）**：账号创建、更换凭据、删除、精度修改、切换、上限修改，全部串行执行。
- **视图读写锁**：
  - 每个请求的路由决策在读锁内完成，包括读取视图与当前选择、读取绑定、决定账号、登记进行中计数。网络请求不持锁。
  - 删除账号在写锁内完成"检查 + 提交 + 发布"。
  - 这样删除检查不会和新请求、切换发生竞争。

**统一步骤**（创建、更换凭据、删除、精度修改都一样）：
1. **预校验**：在内存中构造候选账号列表，并编译出候选视图。失败时返回 4xx / 500，什么都不变。
2. **提交**：临时 write → file fsync → close → rename → directory fsync。**rename 成功是逻辑提交点。** 临时 write/file fsync/close/rename 前或 rename 自身失败：503，旧 accounts 文件/View/选择不变。rename 后 directory fsync 失败：不能报“未改变”，仍完成第3、4步并返回成功，增加 `accounts_directory_sync_failed`；不回滚已提交文件。
3. **发布**：原子替换运行时视图。这是纯内存操作，不会失败。
4. **选择对齐**：对每个入口，如果当前选择不在新视图中，就改选第一个账号；没有账号时置为"无选择"。沿用"先写 SQLite、再改内存"。
   - 这一步失败**不回滚**第 2、3 步。响应仍为成功，增加 `selection_not_persisted`。
   - 该入口暂时处于"无选择"状态，下一次变更和下次启动时会重试。

**收尾与响应。** warnings 固定顺序：`accounts_directory_sync_failed` 在前，`selection_not_persisted` 在后，各至多一次，正常 `[]`。rename 已成功后，客户端取消不能跳过 publish/align：使用 Core 自有有界收尾上下文，复用既有选择路径的5秒边界（`internal/app/use.go` 的选择deadline、`internal/store/sqlite.go` 的busyTimeout=5000ms），不另选新时长；所有入口共享一次收尾deadline，不逐入口重新计时，未完成对齐的入口置无选择并给selection warning。无后台重试，只有下次 mutation/start 重试选择对齐。create201/auth200/precision200 返回 `{account, warnings}`；DELETE 唯一成功200只返回 `{"warnings":[]}`（警告时填数组）。客户端成功提示已完成/warning，不能提示重发 mutation；解码失败/超时未知，不重试。

**崩溃恢复。**
- **进程崩溃**：重启重读 accounts.json，不依赖未发布的内存；rename 前/后按可见文件恢复。
- **断电**：directory fsync 未成功时不能保证一定是旧/新二选一；首次创建可能 missing，retired 也可能丢失。不能声称逻辑提交等于断电持久提交；坏文件拒启动，不从 SQLite 猜 key/重建凭据。
- 启动时从 accounts.json 编译视图，再按 §3.4 对齐各入口的选择：保存的选择已失效时，回到第一个账号，并写入 `reset_from`。
- accounts.json 无法解析、含未知模板或重复 id 时，拒绝启动并报字段级错误，不修改文件。

### 13.2 账号生命周期

**accounts.json 改为带版本号的数组**（取代 §3.2 原来的对象格式）：
```json
{
  "version": 1,
  "accounts": [
    { "id": "opencode-go", "provider": "opencode-go", "type": "opencode", "ref": "opencode-go" },
    { "id": "commandcode-2", "provider": "commandcode", "type": "api", "key": "sk-..." }
  ],
  "retired": ["deepseek"]
}
```
- 数组顺序就是创建顺序，"第一个账号"就是数组的第一个元素。离线预置的文件同样按数组顺序。
- **已删除的账号 id 不再复用**：删除后 id 进入 `retired`；用已退休的 id 创建账号，返回 409 `account_id_retired`。要换 key，用"更换凭据"接口。生成默认 id 时，跳过已使用和已退休的 id。
- **删除最后一个账号**：允许，前提是没有进行中的请求，也没有正在跑完本轮的会话。删除后各入口进入"无选择"状态，行为同 §3.4 的无账号情况。账号多于一个时，删除某个入口的当前账号仍返回 409，需要先切走。

### 13.3 失败跟随与无响应中断的并发语义

**判断"上一个请求失败"：**
- **请求序号**：路由决策时，给每个（会话，入口）的请求分配一个递增序号，存在内存中。
- **"上一个请求失败"**：指该会话已完成的请求里，序号最大的那一个的结果。请求完成时，只有当它的序号大于已记录结果的序号，才更新记录。这样，晚到的旧请求结果不会覆盖新结果。
- **结果记录带账号**：记录格式为 `{account, failed, seq}`。跟随的条件是"记录里的账号等于绑定账号，且 `failed` 为真"。所以绑定已经移到新账号之后，旧账号上迟到的失败不起作用。

**无响应中断。**计时起点是"账号成为非当前选择的时刻"，而不是"切换操作发生的时刻"：
- **适用的请求**：请求 R 发往账号 X，且下游尚未提交。"尚未提交"指 `CommitState == no`，即 router 还没开始写下游的状态和响应头；它不等于"正文还没输出"。
- **计时与中断**：如果 X 不是该入口的当前选择，计时起点 = max(R 的开始时间, X 最近一次变为非当前的时刻)。满 30 秒就中断请求，返回 504 `upstream_timeout`（细分原因 `stalled_after_switch`），并记为 X 上的一次失败。
- **A → B → A**：A 重新成为当前选择，A 上请求的计时撤销。
- **A → B → C**：A 一直是非当前选择，计时不重置。
- **切换后才到达的续请求**：按粘滞规则仍发往旧账号的续请求同样受这条规则约束，计时起点是它自己的开始时间。
- **下游已提交**：一旦下游提交，就不再中断，交给现有的空闲超时和总时长超时处理。

### 13.4 opencode.json 预览与写入

**预览 id。**
- 预览返回 `preview_id`。它是以下内容的哈希：目标文件的规范路径、文件的 sha256（或"不存在"）、将要写入的 router 段完整内容、Core 视图修订号，以及各入口的宣告上限。
- apply 只接收 `preview_id`。Core 在 apply 时重新计算一遍，不一致就返回 409 `preview_stale`。
- 所以写入的一定是用户预览过的内容：上限、入口、文件或 View revision 变化（含精度变更）使旧 preview stale。精度不改变生成片段或宣告 limits，单独改精度不使 file_in_sync 变成 file_out_of_sync（§14.4）。

**文件不存在时：**动作为"新建"。父目录不存在时以 0700 权限创建；新文件权限为 0600；不产生备份，响应中 `backup_path: null`。

**拒绝写入**（返回 422，并退回显示可复制的配置片段）的情况：
- 符号链接或非普通文件（用 lstat 判断，不跟随链接）；
- 含注释或尾随逗号；
- 任何层级出现重复 JSON 键（复用严格 JSON 解析）；
- `provider` 不是对象。

**管理范围：**只管理当前配置中各入口对应的 `local-router-<入口 id>` 键。其他以 `local-router-` 开头的键不修改、不删除，在预览中列为警告。

**并发：**
- apply 在 Core 内串行执行。
- rename 之前再读一次文件并比对 sha，不一致就放弃，返回 409。
- 仍有毫秒级的残余窗口。OpenCode 不遵守文件锁，所以不做加锁；这一点作为已知限制写进文档。

**脱敏：**预览中"改动前"的 router 段里，凡是键名匹配 `key|token|secret|authorization|password`（不区分大小写）的字符串值，一律显示为 `<已隐藏>`。预览不返回 router 段以外的任何内容。

**备份：**备份文件名为 `opencode.json.router-bak-<UTC 时间戳>`，权限固定为 0600，因为原文件可能含有其他服务商的密钥。主文件写入后保留原来的权限。

### 13.5 CLI 与凭据边界

**`--env <变量名>`：**
- 在 Core 进程的环境变量中检查该变量。变量不存在或不是合法 key 时，返回 422，拒绝创建。
- 离线预置的 env 账号，如果启动时变量缺失：Core 照常启动，该账号显示"凭据不可用"，不能被选择。

**`doctor --live` 改由 Core 执行：**
- 新增 `POST /api/v3/accounts/{id}/probe`：显式触发、会产生费用；同一账号同一时间只允许一个探测。
- Core 自己解析 key，发一个极小的请求，只返回安全结果：状态、错误码、HTTP 状态、耗时。
- `router doctor --live --account <账号>` 调用这个接口。
- 离线的 `router doctor` 只检查路径、权限、配置，以及 accounts.json 的结构与权限，**不再解析任何凭据**。凭据是否可用以 Core 快照为准。
- 本版 TUI 不提供探测按钮。

**key 不允许出现在命令行参数中**（会被 `ps` 看到），只提供 `--key-stdin`。

**§2.1 中"key 只存在于……"的必要例外**，全部列在这里：
1. TUI 连接对话框打开期间的输入缓冲。对话框关闭、程序退出或异常退出时释放引用；JS 字符串无法主动清零，只保证不再持有引用。
2. CLI 进程从读取 stdin 到发出请求之间的内存。
3. 回环 HTTP 请求体在传输中的数据，以及 Core 写入文件之前处理该请求时的内存。
4. `env` 类型：key 位于 Core 进程的环境变量中，由用户的 shell 提供，router 不保存。
5. `opencode` 类型：key 位于 OpenCode 的 auth.json 中，由 OpenCode 管理。

除此之外，key 不得进入日志、SQLite、快照、响应、错误信息和报告。

### 13.6 零费用测试入口与升级

**测试专用的目录注入：**
- 只在 `routertest` 构建标签下编译一个目录覆盖入口，通过环境变量 `ROUTER_TEST_CATALOG=<文件>` 指定。
- 测试构建中，所有模板的 `base_url` 都必须是 `127.0.0.1` 或 `[::1]`；没有被覆盖的模板直接移除。这样合成测试不可能访问公网。
- 产品构建不包含这段代码，设置这个环境变量也无效。
- 测试构建的版本标识带 `test_build=true`，打包和发布脚本拒绝测试构建。
- Go 进程内的测试直接在代码里注入目录，不需要构建标签。

**数据库升级：**
- **已裁决的狭窄例外**：保留 `001_initial.sql` 字节/checksum，只新增一次附加 `002`，同时建立入口设置（自定义上限/文件同步状态）及重建 `request_records` 以扩展 decision CHECK 接受 `follow_after_failure`。保留全部旧记录、NULL、原主键及四请求索引（finished_at、started_at、session_endpoint、provider_started）；其余旧表/索引不变。禁止003、删库、writable_schema、ignore/REPLACE或关闭约束；普通事务兼容表重建不是删库重建。
- 整个002在M1实现并一次冻结完整DDL/checksum；M2只实现设置行为。`provider_id` 仍按账号id解释，历史不重命名/删除；失效选择走正常启动对齐。
- Core持状态目录独占锁，先在私有副本 preflight 识别冻结版本1或新版本2，严格校验对应 authored DDL、列/索引/surface、行类型/值；设置表也有独立版本化校验。账本连续/checksum一致；有界读取已知迁移数+1（本版3行）以识别1/2后的未知尾行，不沿用LIMIT2漏检。
- 同一002事务完成DDL/记录逐列拷贝/索引/账本/最终校验，失败rollback且不接受流量；提交成功才可开启正常池/恢复流程。未知schema/checksum在原文件可写打开前拒绝，原DB与wal/shm/journal字节/权限不变；合法迁移运行失败只保证逻辑数据/schema/账本回滚，不承诺所有sidecar字节不变。
- 正常 `RecoverInterrupted` 是成功升级后的inflight恢复，单独测试/报告，不能用其改写掩盖拷贝丢记录。旧binary拒绝版本2，无自动downmigration。真实用户DB操作仍须授权，开发只用fake/temp state。

**M0.5 一次性 preflight 工具（修订校验后已获执行批准）：**真实OpenCode1.18.35 custom provider优先直连local fault stub，无Core/产品包依赖，不修改repo测试/产品、不绕过native identity、不下载/安装探针资产（包括在线补齐）或读用户data。H M0的`bun install --frozen-lockfile`另获批准，不因此新增安装功能或允许探针补装。CLI path/version/SHA、probe SHA/参数绑定证据；现有gateway已有roles/started_at，但非200与预算故障会锁死，且CLI/Core sandbox不同，不能直接作故障资格证据。429/504持续失败、两次失败后成功、tool continuation retries及双头/跨session、公开GoUsageLimitError envelope识别均实测；只记录安全角色/计数/相对monotonic时间/头presence-equality-stability布尔值或临时HMAC。

**M0.5/M6 资格预算与重试观测：**provider requests=0/费用0；按 **429 / 504 / 工具形状 / 用量超限** 分四个独立批次，**每子场景最多24次实际入站local chat POST，每批最多64次、20分钟，每子场景总deadline180秒**。初次请求、应用重试、SDK重试、工具续请求和等待都计入所属场景；180秒不是每attempt timeout。四批不共享64次总预算、不能挪用余额，每批64次不是每场景64次。各子场景所属批次/次数上限/monotonic总deadline及批次上限均开跑前锁定（budget immutable），预算耗尽后不得再发请求，未完成或超限即停止NOT_PASS，不得运行后调高、重置或重分批凑PASS；原验证行为/判据不删不放宽，不增加真实calls。应用层上限5且SDK retry尚无关闭设置，分别记录应用层重试、SDK层可见重试及stub（M6含Core）的实际总入站次数/间隔；不可归因者说明不可观测，不反推或以wire超过6直接断言程序bug，缺必要证据仍停止。

**隔离/隐私/清理不变：**clean HOME/XDG禁update/models/project/plugins/MCP/LSP；OpenCode和stub（以后Core也一样）network-deny证明非timeout，仅owned literal loopback、无代理/redirect。key不进argv/CLI env，工具只读临时marker；缺offline adapter资产或清理owned进程组/端口/安全临时文件失败停止NOT_PASS，不留messages/tool args/output/reasoning/raw IDs/token。M0/M0.5执行后报告并等待M1放行；本次文档修订不运行探针。

**测试随契约同步迁移。**哪个里程碑改了契约，就在同一个里程碑里迁移受影响的测试、示例和工具，不能留到最后：
- **M1 改配置**：同时迁移配置测试、`configs/example*.toml`、`router init` 测试，以及 `fixture.py` 的 TOML 生成。
- **M2 改控制接口**：同时迁移 `scripts/live_opencode` 中使用 API 2 的部分，以及 TUI 的解码和类型。TUI 这里只做最小适配，让现有 TUI 能编译并通过测试；完整改造放在 M4。

### 13.7 纳入计划与验收的细节

- **"OpenCode 已同步"只表示文件内容一致。**状态命名为 `file_in_sync` / `file_out_of_sync` / `never_written`。TUI 文案为"文件已同步（重启 OpenCode 后生效）"，不声称运行中的 OpenCode 已经加载。
- **快照预算：**账号增加后，快照仍须在 512 KiB 预算以内。`active_by_account` 统计失败时标记为不可用，TUI 显示"代价未知"，不能显示成"没有额外成本"。
- **key 掩码：**长度 ≥ 12 时显示末 4 位，否则全部遮罩。
- **表单焦点：**表单或对话框获得焦点时，按键优先交给表单，`q` / `r` / `1`–`4` / `?` 等全局快捷键不生效；Esc 先关闭表单。
- **80×24：**优先保证所有入口的当前账号可见，用量表可以滚动。
- **模板冻结：**四家模板的 `headers` / `body` / `reasoning_field` 在 M1 冻结为代码常量，并在注释或文档中写明证据来源。OpenRouter 保持"未验证"标记，直到 §11.3 的真实验证通过。

## 14. OpenRouter 账号精度（R1.2，用户已接受 thinker 方案）

### 14.1 官方语义与输入规范

- 静态依据（2026-10-12 公开文档核对，无key/推理请求）：[provider selection / quantization](https://openrouter.ai/docs/guides/routing/provider-selection#quantization)、[Chat API / Quantization enum](https://openrouter.ai/docs/api/api-reference/chat/create-a-chat-completion)。请求字段是 **`provider.quantizations`**；`fp8` 包括 `mxfp8`，多值是 OR 允许集合，不是优先级顺序。
- 本版固定12枚举及规范排列顺序：`int4,int8,fp4,mxfp4,nvfp4,fp6,fp8,mxfp8,fp16,bf16,fp32,unknown`。不在线拉枚举；`unknown`本身合法，但不是any/default。
- **默认**不发送quantizations（不是`"default"`、null或[] wire）；**FP8**发送`["fp8"]`；**自定义**单值或ASCII逗号列表，trim各项、lowercase、去重并按以上顺序规范化。拒空输入/空项/尾逗号/未知值/通配符/JSON文本；错误不能悄悄变默认。`default`只作为CLI显式恢复默认的整项，不能混入集合。API数组同样规范化字符串/重复值，重复JSON键另按严格JSON拒绝。

### 14.2 范围与私有存储

- 每个**本地OpenRouter账号**独立设置，使用该账号的所有入口共享；不是入口/global/matrix。相同key建多个实例不保证OpenRouter后端/cache隔离；不改变模型/reasoning/limits。
- accounts.json仍version1：可选扁平`openrouter_quantizations`；非默认必须为非空规范数组，默认省略（磁盘null/[]非法）。其他provider出现该字段即离线解析拒绝，不能忽略null。账号数组/retired/原子文件/凭据边界沿§13；replace-auth保留精度，precision mutation不修改retired。不加SQLite精度column。
- 无secret AccountMetadata/View/冻结Route携规范值并深拷贝；secret仍只在原凭据边界，精度不是key摘要。

### 14.3 API3 wire 与 DTO

- OpenRouter `AccountDTO` **必有** `openrouter_quantizations: null | 非空规范数组`，null表示默认；非OpenRouter **省略该字段**，不提供可编辑设置。OpenAPI总体字段optional+nullable，Go编码区分“省略”与“显式null”，生成TS/严格decoder按provider验证，不能把所有response字段一律required或用slice omitempty吞掉OpenRouter默认null。
- create可选顶层`openrouter_quantizations`：OpenRouter省略/null为默认，非空数组规范化；非OpenRouter携该字段即400（包括explicit null）。auth PUT不接受精度字段且保留旧值。
- `PUT /api/v3/accounts/{id}/precision`只接受必含`quantizations`的单字段对象：null恢复默认，非空字符串数组按§14.1规范化；省略、[]、错误类型/混合类型、未知枚举、重复JSON键、未知字段均400；id不存在404、非OpenRouter400。200返回safe account+warnings，复用§13.1原子commit/publish；线上只保存，不probe、不联网验证、不API4。

### 14.4 最终请求与并发

- P15一般顶层overlay顺序不变；**明确批准的例外**：inbound → template provider/model → endpoint body之后，按决策实际账号最后应用精度。OpenRouter有效顶层`provider`必须object或absent，否则dispatch前拒绝（0 upstream）；保留other members，非默认覆盖quantizations，默认删除所有lower-priority quantizations，删后空object省略。非OpenRouter最终移除整个OpenRouter专用顶层provider对象，防共享body泄漏，不改变其它顶层字段/reasoning。
- continuation仍绑定旧账号而current已是新账号时，取**旧实际账号在当前View中的精度**。decision读锁内冻结Route/precision/View revision/final body；已发网络请求用旧冻结值。MutationMu与DecisionRW协调commit/publish，发布后下一次请求（含tools/retry）用新设置；不保存整轮old precision history、不改绑定/selection generation、不触发或重置stall timer。
- precision发布改变View revision，按§13.4使旧preview_id stale；不改变opencode片段内容、file同步状态或limits，不需要为精度同步改opencode文件。
- 精度是硬筛选：Router不静默降级到default/别的精度、不重试、不自动改选择。已有“用户先切走后失败会话跟随”的§3.6不变，不能把普通无匹配当作新自动切换功能。不强制`allow_fallbacks=false`或`require_parameters=true`，不新增fallback UI；OpenRouter默认allow_fallbacks=true仍在满足精度的候选中工作（官方契约，非live结果）。
- 错误沿现有safe relay：4xx保status并只给安全限长client info；上游503按现映502，upstream_status仍记录503；不声称body字节透传或所有status不变。真实模型无匹配/筛选/后端failover/cache/reasoning均NOT_RUN，官方文档不是live PASS。

### 14.5 客户端与验收归属

- TUI账号展开`[精度]`及OpenRouter连接表单默认/FP8/自定义；非OpenRouter隐藏。Tab/Shift+Tab/箭头/输入粘贴/Enter/Esc、键鼠同Action、focus guard与mouse=0均覆盖。提示：`影响此账号的所有入口，下次请求起生效；可能改变后端与缓存命中`；未验证标记保留，一次提交、等snapshot不乐观，warning/unknown沿§6–8。
- CLI `router auth precision <id> <default|fp8|comma-list>`、`auth list`显示精度、`auth login --precision`一次原子create；不提供key argv，不自动probe/retry。
- 自动化覆盖详见§11.2：M1归规范化/文件/View/实际Route与final body，M2归API3/生成DTO/preview/预算，M3归CLI，M4归表单键鼠/focus/一次提交，M6归真实CLI+新Router的local fake精度闭环，M7归安全/全回归。测试与文档自检不等于真实OpenRouter资格通过。
