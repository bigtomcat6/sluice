# 精简计划：先自用，再按反馈迭代

- 日期：2026-10-18
- 对象：实施 agent（由决策 agent 起草，用户已决定继续做 ModelRouter 并砍掉审计流程）
- 取代：`2026-10-12-release-a-b-handoff.md` 的 §3–§5（顺序、关卡、汇报），以及 `2026-10-12-tui-provider-accounts-implementation-plan.md` 中 Task 14–34 的排期。
- A、B 两份规格（`2026-10-12-tui-minimal-mouse-design.md`、`2026-10-12-provider-accounts-design.md`）降为**参考资料**：做到相关功能时查阅，不再逐条验收。
- Task 1–13（M0、M0.5、M1）已完成的代码全部保留。

## 0. 现状（2026-10-18 核实）

- 分支 `feature/tui-provider-accounts` @ `263dfa7`。`go build ./...` 通过，`go test ./internal/... ./cmd/...` 全部通过。
- 在临时目录实测（假 key，没有发出任何上游请求）：
  - `router init` 生成 schema 3 模板；
  - 手写 `<state>/accounts.json`（3 个 `type: "env"` 账号）后，`router serve` 正常启动；
  - `router use commandcode-2` 生效，重启 Core 后选择仍保留；
  - `router integrate opencode --print` 输出可直接粘贴的片段；
  - `router doctor` 能逐个账号报告凭据是否可用；
  - 日志里没有出现 key。
- 还没做的：控制接口仍是 v2；TUI 只读；没有 `auth` 命令（加账号只能手改 accounts.json）；**从来没有在真实 OpenCode 加真实服务商上跑过**。
- 已知小问题：
  - `router use` 返回后大约 1 秒内，`router status` 仍显示旧账号；
  - `router help` 的文案还是旧语义：`use <PROVIDER>`、"list TOML providers"、`doctor --live [--provider ID]`。

结论：今天就能自用。缺的是真实跑一次，以及让日常使用顺手。

## 1. 新的工作方式

### 1.1 不变的底线

- key 不进日志、SQLite、快照、控制接口响应和命令行参数。
- router 自身不重试；当前选择只由用户改变（D6）。
- 只监听 127.0.0.1；data token 与 control token 分开。
- 永不写 OpenCode 的 `auth.json`。

### 1.2 去掉的流程

- `tools/hard-audit-v2`、`tools/hard-audit-v3-go`、`tools/verify_docs.py`、`evidence/` 回执、文档 sha256 钉住、`install-local-test` skill 的 provenance 流程：**冻结**。不运行，不维护，不为它们写新代码。先不删，以后单独清理。
- 里程碑之间"停下等用户放行"：改为每个切片结束时汇报一次，汇报完直接进入下一个切片。只有 §1.5 列出的情况才停下。
- M0.5、M6 式的资格预算（四批、每批 64 次、20 分钟……）：取消，改用真实使用验证。
- "不得删除或跳过任何现有测试"：改为"不为了让测试变绿而删测试"。测试钉住的如果是已作废的旧契约，可以删，但要在提交信息里写明原因。

### 1.3 每个改动的验收（只有这三条）

1. 修 bug 或加行为时，先写一个在改动前会失败的测试，亲眼看到 FAIL 再动手改。
2. `go run ./scripts/verify fast`（已包含 bun 测试）通过，`bunx tsc --noEmit -p tsconfig.json` 0 诊断。改到锁、goroutine 或计时器时，再加跑 `go run ./scripts/verify race`。
3. 切片结束时，在真实 OpenCode 上实际用一次：用户自己用，或由实施 agent 在 §1.4 的额度内操作。

汇报只写三件事：跑了什么命令、结果是什么、哪些没跑。

### 1.4 提交与费用（待用户确认，见 §4）

- 实施 agent 可以在 `feature/tui-provider-accounts` 上直接 commit。每个切片 1–3 个提交，提交信息写明跑了什么。push、合并 main、发布仍然要问用户。
- 真实费用用常设额度，取代逐项授权：只用 `deepseek-v4.1-flash`，只发短消息，累计不超过 **¥10**。超出就停下问用户。

### 1.5 必须停下问用户的情况（只剩这些）

- 超出费用额度。
- 第一次改用户真实的 `~/.config/opencode/opencode.json`。之后每次修改前都要先备份。
- push、合并 main、打标签、发布。
- 删除或重建用户的 state 目录、数据库。
- 想改 §1.1 的底线。

另外两条操作要求：

- agent 不打开、不打印 `~/.local/share/opencode/auth.json`。账号只通过 router 的 `type: "opencode"` 引用它，可用性用 `router doctor` 检查。
- 目录中的 base_url 都是真实地址，所以自动化测试一律使用 fake 上游和临时 HOME。

### 1.6 LESSONS.md

在仓库根目录新建 `LESSONS.md`。自用中每发现一个问题，记一条，格式为：现象 → 原因 → 以后的规则。同一类问题出现 3 次，就升级为 README 里的开发约定。只记已经发生的问题，不写预测性的规则。

### 1.7 以后的规格写法

每个切片的说明不超过一页，只写四部分：目标、不做、验收、风险。不钉 sha256，需要改就直接改。

## 2. 切片

### 切片 0：装上，真实跑通（半天，不写新功能）

1. **安装**：`go build -o ~/.local/bin/router ./cmd/router`。TUI 用仓库现有的构建脚本编出本机可执行文件；30 分钟内搞不定就先跳过，CLI 已经够用。不走 `install-local-test` 流程。
2. **配置**：用默认路径执行 `router init`。在 state 目录手写 `accounts.json`：
   - 已在 OpenCode 里保存过 key 的服务商用 `type: "opencode"` 加 `ref`（opencode-go、commandcode、commandcode2……）；
   - DeepSeek、OpenRouter 有 key 的话也加上；
   - 文件权限设为 0600；
   - ref 的名字由用户告诉 agent。
3. **检查**：`router doctor`，所有账号的凭据都应显示可用。
4. **接入 OpenCode**：先备份 `opencode.json`，经用户同意后，把 `router integrate opencode --print` 输出的片段合进去，再把要用的 agent（或默认 model）指向 `local-router-main/router`。
5. **真实冒烟**（在额度内）：
   - 每个账号各一次短对话：先 `router use <账号>`，再在 OpenCode 里问一句；
   - 一次带工具调用的任务；
   - 任务进行中执行 `router use` 换账号，确认当前轮留在原账号，下一轮走新账号（用 `router status` 和请求记录核对）。
6. 发现的问题记进 `LESSONS.md` 或问题清单，**不当场扩展设计**。

**验收**：用户用 router 正常干活一整天。

### 切片 1：修自用中发现的问题（1–2 天）

- 先修切片 0 发现的问题，按对日常使用的影响排序。
- 修 §0 的两个小问题：
  - `use` 返回后，`status` 必须立刻显示新选择：要么 `use` 等快照更新后再返回，要么 `status` 直接读当前选择；
  - `help` 文案改为账号语义。
- 按需：如果手改 accounts.json 确实麻烦，做一个离线的 `router auth add <模板> [--id <账号>] (--opencode <ref> | --env <变量> | --key-stdin)`。
  - 只在 Core 未运行时可用：用实例锁判断，Core 在运行就拒绝并提示先停掉；
  - 复用 M1 已有的原子写入和校验代码；
  - 不接受以命令行参数传入的 key。

### 切片 2：TUI 点击切换（2–3 天，最初想要的体验）

在现有只读 TUI 上做最小改动，**不做 A 规格的整体重排**。

- 概览页每个入口下列出全部账号，当前账号高亮。
- 用鼠标点另一个账号，或用方向键选中后按 Enter，底部出现一行确认：
  `切换 main：A → B？进行中的轮在原账号跑完  [Enter 确认] [Esc 取消]`
- 确认后调用现有 v2 selection 接口（请求体的 `provider` 字段填账号 id），等快照更新后再显示结果，不做乐观更新。
- `ROUTER_TUI_MOUSE=0` 时关闭鼠标。
- **不做**：服务商页、连接对话框、粘贴 key、上下文上限、写 opencode.json、切换代价提示、OpenRouter 精度、API v3。
- **验收**：bun 测试覆盖"键盘和鼠标产生同一个切换动作"；用户在真实终端里点一次切换。

### 切片 3 及以后：候选池，按自用反馈排序，不预先排期

| 候选 | 什么时候做 | 原出处 |
|---|---|---|
| DeepSeek 高低峰自动切换 | 每天手动切两次觉得烦时。这是 MVP 最初的核心诉求（MVP S02.1） | B §12 |
| TUI 里加账号、粘贴 key（需要控制接口的写入能力） | 加账号变得频繁时 | B §6–§8 |
| 写 opencode.json（预览加备份） | 入口变多、需要反复修改时 | B §5 |
| 切换代价提示（活跃会话数和 token 数） | 切换后账单出乎意料时 | B §3.7 |
| 自定义上下文上限 | 想让 OpenCode 更早压缩上下文时 | B §4 |
| OpenRouter 精度 | 真正在用 OpenRouter，并且遇到后端质量问题时 | B §14 |
| `doctor --live` 改由 Core 发起探测 | 需要时 | B §13.5 |
| 合成 OpenCode 回归测试 | 同一个协议 bug 出现第二次时 | Task 32 |

## 3. 原 34 任务的去向

| 原任务 | 去向 |
|---|---|
| 1–13（M0、M0.5、M1） | 已完成，保留 |
| 14–21（M2：API3、上限、成本聚合、opencode.json） | 移入候选池 |
| 22–24（M3：CLI） | 移入候选池；help 文案修正并入切片 1 |
| 25–30（M4：TUI） | 由切片 2 的最小点击切换代替，其余移入候选池 |
| 31（文档） | 每个切片顺手更新 README 中相关的几行 |
| 32–34（合成全流程、M6、M7） | 取消，由真实自用代替 |

## 4. 需要用户拍板

- **D1 费用额度**：已定（2026-10-18），累计不超过 ¥10，超出就停下。
- **D2 提交权限**：已定（2026-10-18），可以在 `feature/tui-provider-accounts` 上直接 commit。不 push，不合并 main。
- **D3 优先级**：未定。切片 2 之后，DeepSeek 高低峰自动切换是否排第一。
- **D4 合并 main 的时机**：已定（2026-10-18），切片 0–2 完成、隔离环境实测通过后，用户决定把 feature 分支合并进本地 main。合并时还没有完整自用一天，这一项继续观察。

## 5. 切片 0 的实际安排（2026-10-18 用户确认）

- 只把 OpenCode 的 `general` agent 改为 `local-router-main/router`。`fallback-worker`、默认 model 和其他 agent 都不动。
- `commandcode`、`commandcode2` 的额度已经用完：
  - 可以登记进 accounts.json，`router doctor` 的离线检查也可以照常跑；
  - 但在用户另行通知之前，不选它们，不用它们发请求，不对它们跑 `doctor --live`。
- 唯一可用的账号是 `opencode-go`，起始选择必须是它。
- 一个可用账号无法验证真实切换，因此切片 0 第 5 步中"进行中换账号"这一项暂记 NOT_RUN，原因写"只有一个可用账号"。等 commandcode 额度恢复或接入 DeepSeek key 后再补。
- 2026-10-18 实测结果（安装版本 68c314f）：
  - 真实冒烟通过：OpenCode → router → opencode-go 的短对话和带工具调用的任务都成功，续请求判为 `turn_continuation`，日志里没有 key。`general` 和 `explore` 已指向 `local-router-main/router`。
  - 隔离环境 `router-lab`（不在本仓库）用两个账号引用同一把 opencode-go key，T1–T5 共 37 个请求全部成功：进行中切换时这一轮留在原账号、下一轮 `follow_selection`、并发会话互不干扰、重启 Core 后保留选择。
  - 切换或重启后首轮缓存不命中：直连对照显示原因在上游 opencode-go，与 router 无关。
  - 还没做：两把不同 key 之间的真实切换，以及 DeepSeek 官方 API 的缓存实测。
