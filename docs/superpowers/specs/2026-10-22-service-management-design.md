# C8：在 GUI 里管理全部服务（单实例 Core、控制任意 Core、服务页、侧栏状态灯、一键接入 OpenCode）

- 日期：2026-10-22
- 对象：实施 agent（决策 agent 起草；方向来自用户："能不能傻瓜式的操作，在 GUI 中可以管理包括所有服务的事情，比如重启 Core、查看所有服务的状态"，以及"Core 只能启动一个，而且无论用什么方式启动的 Core 都应该能够在 GUI 中控制"）
- 基线：`main` @ `61213e7`（C1–C7 已合并）。先把 `feature/gui` 快进到 `main`，继续在 `feature/gui` 上 commit，不 push、不合并 main。
- 工作方式、检查命令、底线和汇报沿用主规格 `2026-10-19-config-management-design.md`（下称"主规格"）§6、§8 和其中的"测试规矩"。
- **测试规矩（这一片特别要注意）**：
  - 用户真实的 Core 现在由 `/Applications/ModelRouter.app` 启动并在运行。实施 agent **不得**停止、重启、连接或发请求给它，也不得读写 `~/Library/Application Support/LocalLLMRouter/` 和 `~/Library/Application Support/local.modelrouter.gui/`。所有 Core 测试只用 router-lab 或 c4-trial。
  - **不改任何 OpenCode 配置**：真实的 `~/.config/opencode/opencode.json`、`opencode.jsonc` 一律不读不写（只有用户自己运行的 GUI 会按 §7.1 读它们，供服务页和侧栏状态灯用）。写入功能只对 debug 构建里 `MODELROUTER_OPENCODE_CONFIG_DIR` 指向的测试目录测试。
  - 永不打开、不打印 `~/.local/share/opencode/auth.json`。

## 0. 现在的情况

- Core 防重复只靠两样：同一个状态目录上的进程锁（`platform.AcquireLock(stateDir)`），以及端口被占。换一个 `--state-dir` 和端口就能再起一个。
- GUI 只能停自己启动的 Core（`apps/gui/src-tauri/src/core.rs` 的 `Owned`）。用别的方式启动的 Core（终端里 `router serve`、`nohup`），GUI 只能看，没有停止按钮，也没有重启。控制接口里没有停止 Core 的入口。
- 没有重启按钮；没有"登录时打开"；"运行状态"页只有今日用量；看不到 OpenCode 有没有接上；看不到 Core 日志（GUI 启动的 Core 日志写在 GUI 自己的日志目录，其他方式启动的没有固定位置）。
- 接入 OpenCode 只能复制片段自己贴。用户 10-22 实际接入时，`local-router` 被别的修改冲掉过一次，当时没有任何地方能看出来。

## 1. 已定的决定

| # | 决定 | 来源 |
|---|---|---|
| C8-D1 | **一个用户同一时间只有一个 Core**。`router serve` 启动时，除了原来的状态目录锁，再取一把**位置固定、与命令行参数无关**的用户级锁（§2.1）。拿不到就退出，告诉用户已有的 Core 在哪 | 用户 |
| C8-D2 | 测试用 Core（router-lab、c4-trial、Go 集成测试）是唯一例外：必须显式设置 `ROUTER_TEST_INSTANCE=1`，且状态目录、配置文件都不能是默认位置。界面和 `router status` 里明确标"测试 Core" | 决策方：底线要求测试只用隔离 Core，它们必须能和用户的正式 Core 同时跑 |
| C8-D3 | **任何方式启动的 Core，GUI 都能停止和重启**。控制接口加 `POST /api/v3/core/shutdown`（要控制 token），效果和收到 SIGTERM 一样：停止接新请求，等进行中的请求最多 30 秒，然后退出。命令行加 `router stop`，走同一个接口 | 用户 |
| C8-D4 | **重启** = 停止 + 由 GUI 启动一个新的。所以重启之后的 Core 一定是 GUI 启动的（之后 GUI 退出时会照现在的规则询问） | 决策方：GUI 没法替别的进程在原来的终端里重新启动 |
| C8-D5 | 有进行中的请求时，停止和重启要确认，写明"进行中的 N 个请求最多再等 30 秒，之后会被中断"；没有进行中的请求时直接执行 | 决策方 |
| C8-D6 | **登录时打开 ModelRouter**：设置页加开关，默认关。用官方 `tauri-plugin-autostart`（macOS 用 LaunchAgent 方式，不需要签名）。登录时打开不弹窗口，只在菜单栏出现；是否同时启动 Core 仍由现有的"打开 GUI 时自动启动 Core"决定 | 决策方：LaunchAgent 对未签名的本机构建可用 |
| C8-D7 | **新增独立的"服务"页**（§6）：Core、数据面、提供商、OpenCode 接入、日志，一页看全。**导航菜单里不加"服务"项**，唯一入口是侧栏左下角的状态灯区域（D11）。原来的"运行状态"页保留，内容不变（今日用量等） | 用户："把服务部分作为一个单独的页面"；"不用'服务'这个菜单，直接点击左下角那个地方就可以进入服务页面" |
| C8-D11 | **侧栏底部常驻状态灯**（§5.1）：左侧菜单栏最下面，底部对齐，几盏灯加简短文字，一眼看出服务好不好；整块是一个按钮，点它进入"服务"页，在服务页时它显示为选中 | 用户："软件左下角（左侧菜单栏的底部对齐）可以看到简单状态显示（比如状态灯）" |
| C8-D12 | **登录时打开不是必须项**：开关默认关，GUI 和 Core 不依赖它；不开的话，手动打开 GUI 即可（"打开 GUI 时自动启动 Core"照常起作用） | 用户："这个不应该是个必须项" |
| C8-D8 | **Core 自己写日志文件** `<state>/logs/core.log`（0600，5 MB 轮换，保留 3 份），内容和现在的标准错误输出一致（本来就不含密钥）。GUI 通过新接口 `GET /api/v3/core/logs?tail=N`（N ≤ 500，要控制 token）读，所以任何方式启动的 Core 都能看日志 | 决策方：日志位置跟着 Core 走，才能做到"无论怎么启动都能看" |
| C8-D9 | **一键接入 OpenCode**：服务页的 OpenCode 卡片上有"写入 OpenCode 配置"。只改全局 `opencode.json` 里 `provider.local-router` 这一项，先备份、先给用户看改动、用户确认后才写（§7）。**不改任何 agent**，不碰 `opencode.jsonc`，不碰 `auth.json` | 用户（傻瓜式）；底线（每次改 opencode.json 前先备份） |
| C8-D10 | 菜单栏菜单加"重启 Core"；停止、重启都走和窗口里同一套确认 | 决策方 |

## 2. Core（Go）

### 2.1 用户级单实例锁
- 锁文件位置固定：macOS `~/Library/Application Support/LocalLLMRouter/instance.lock`（Linux `$XDG_STATE_HOME/local-llm-router/instance.lock`，Windows `%LOCALAPPDATA%` 下对应位置），**不受 `--config`、`--state-dir` 影响**。复用 `platform.AcquireLock` 的实现（非阻塞独占锁），只是目录固定。
- 拿到锁后在锁文件旁写 `instance.json`（0600）：`pid`、`started_at`、`version`、`commit`、`control_addr`、`data_addr`、`state_dir`、`test: false`。这些都不是密钥。Core 正常退出时删除；异常退出留下的旧文件以锁为准（锁没人持有就视为没有 Core）。
- 拿不到锁：退出码 `ExitUnavailable`，输出固定一句"已有一个 Core 在运行（pid <pid>，控制地址 <addr>）；用 GUI 或 `router stop` 管理它"。读不到 `instance.json` 时省略括号部分。
- `ROUTER_TEST_INSTANCE=1`：跳过用户级锁，但要求 `--config` 和 `--state-dir` 都显式给出，且都不在默认目录之下，否则拒绝启动。测试 Core 的快照里 `core.test = true`。router-lab、c4-trial 的启动脚本和 Go 集成测试的 Core 启动处统一加上这个变量。
- `router migrate`、`router init` 也要先取用户级锁（Core 在跑时不能迁移），测试实例同样例外。

### 2.2 控制接口（v3，向后兼容地新增）
- 快照加 `core` 对象：`pid`、`started_at`（UTC 毫秒）、`version`、`commit`、`test`、`state`（`running` / `draining`）。
- `POST /api/v3/core/shutdown`：要控制 token，无请求体。返回 `202 {"state":"draining","inflight":N}` 后开始和 SIGTERM 相同的排空流程；重复调用返回同样结果。SSE 订阅者收到一条 `core_draining` 事件后断开。
- `GET /api/v3/core/logs?tail=N`：要控制 token，默认 200，上限 500。返回最近 N 行（每行原样，超过 4 KB 的截断）。日志文件读不到时返回空数组和 `available: false`，不报错。
- 两个新接口都只在控制地址上，数据地址上不存在。

### 2.3 命令行
- `router stop`：调用 shutdown 接口，等 Core 退出（控制地址连不上且用户级锁释放），最多 40 秒；输出"已停止"或"超时，Core 仍在运行"。没有 Core 时输出"没有在运行的 Core"，退出码 0。
- `router status` 第一行加 `core: pid=… version=… started=…`，测试实例加 `(test)`。

### 2.4 日志文件
- `router serve` 启动后，日志同时写标准错误（不变）和 `<state>/logs/core.log`。目录 0700、文件 0600。5 MB 轮换为 `core.log.1`…`core.log.3`。写文件失败不影响服务，只在标准错误报一次固定警告。

## 3. GUI：控制任意 Core（Rust + Vue）

- GUI 连上 Core 后，用快照里的 `core.pid` 和自己的 `Owned` 子进程比对，得出"本 GUI 启动"或"其他方式启动"。界面上两种都有**停止**和**重启**按钮（删掉现在"外部启动：请在启动它的终端按 Ctrl+C"的说法）。
- 停止：本 GUI 启动的走现有 `Owned` 流程；其他方式启动的调 shutdown 接口，然后等控制地址断开且 `instance.json` 消失（最多 40 秒），期间按钮显示"正在停止…"。超时提示"Core 没有在 40 秒内退出"，不强杀其他进程。
- 重启：先按上面停止，确认停下后用 `router_path` 启动新的（成为本 GUI 启动）。`router_path` 为空时重启按钮不可用，提示去设置页填写。
- 启动：先检查用户级锁（Rust 侧用同样的非阻塞锁尝试并立即释放，或读 `instance.json` 并探测控制地址）。已经有 Core 时不再启动，直接连接它。
- 测试 Core：界面顶部标"测试 Core"。
- 菜单栏菜单加"重启 Core"。

## 4. GUI：登录时打开

- 设置页加开关"登录时打开 ModelRouter"，默认关。打开/关闭调用 `tauri-plugin-autostart`，以插件返回的实际状态为准显示。
- 由登录启动时带参数 `--hidden`：不显示窗口，只出现菜单栏图标；其余照常（含"打开 GUI 时自动启动 Core"）。
- 设置文件不新增字段（开关状态以系统里的 LaunchAgent 为准）。
- 这是可选项（C8-D12）：任何界面、提示、文档都不要求用户打开它，也不在首次运行时弹出引导。

## 5. 导航和侧栏状态灯

- 侧栏导航项不变：路由、实时路由、提供商、模型、运行状态、设置。**不加"服务"菜单项**；"服务"页只从左下角状态灯区域进入（§5.1）。"运行状态"保留原样。

### 5.1 侧栏底部状态灯
- 位置：左侧菜单栏最下面，**底部对齐**，和上面的导航项之间留空；窗口变矮时状态灯始终贴底可见，导航项在上方滚动。
- 内容：三盏灯，每盏一个小圆点加两到四个字的标签，竖排：
  | 灯 | 绿 | 黄 | 红 | 灰 |
  |---|---|---|---|---|
  | **Core** | 运行中且已连接 | 正在启动 / 正在停止 / 测试 Core | 连不上或已停止 | 还没检查 |
  | **提供商** | 每条路由的当前目标凭据都本地可读 | 有路由的当前目标凭据未检查，或有非当前目标不可用 | 有路由的当前目标凭据不可用，或有路由没有目标 | Core 没连上 |
  | **OpenCode** | 已接入，地址、token 写法、路由都一致 | 已接入但缺路由、多路由或地址不一致 | 读不懂配置文件 | 没有接入，或还没检查 |
- 每盏灯的悬停提示给一句原因，例如"Core 运行中 · 本 GUI 启动 · 已运行 3 小时"、"OpenCode 缺少路由 build"。
- 颜色不是唯一信息：标签旁同时显示状态词的首字或图形（如"✓ / ! / ×"），读屏读出完整原因（`role="status"`，变化时不打断朗读）。
- **整个状态灯区域是一个按钮，是进入"服务"页的唯一入口**：顶部一行小字"服务 ›"，下面三盏灯；可键盘聚焦，可访问名称是"服务："加三盏灯的完整原因。当前在"服务"页时，这个按钮显示为选中（和导航项选中同样的底色、`aria-current="page"`），导航项都不选中。
- 数据来源：Core、提供商来自现有快照和 SSE，不新增轮询；OpenCode 用 §7.1 的检查结果，在打开 GUI、进入"服务"页、路由增删、写入完成、窗口重新可见时重新检查（最多每 30 秒一次）。
- 窄窗口（侧栏收起成图标时）只显示三个圆点，悬停提示不变。

## 6. 服务页

从上到下五张卡片。所有文字用中文，所有来自外部的字符串过 `sanitize`。

1. **Core**：状态（运行中 / 正在停止 / 已停止 / 连不上）、谁启动的、版本和提交前 7 位、PID、已运行时长、数据地址、控制地址、配置版本前 12 位。按钮：启动 / 停止 / 重启（按状态可用）。
2. **数据面**：GUI 每 30 秒（窗口可见时）请求一次 `GET http://<data_addr>/healthz`，显示"正常 / 异常 / 连不上"和最近一次检查时间。不带 token、不发模型请求。
3. **提供商**：每个提供商一行：名称、凭据状态（来自快照，"本地可读 / 不可用 / 未检查"）、今日请求和错误数、是否是某条路由的当前目标。
4. **OpenCode 接入**（只读检查，见 §7.1）：显示检查结果和"写入 OpenCode 配置"按钮。
5. **日志**：最近 200 行（§2.2），等宽字体，可折叠，"刷新"按钮；不自动轮询。

今日用量留在"运行状态"页，不搬。

## 7. OpenCode 接入

### 7.1 只读检查
- 只读全局配置目录 `~/.config/opencode/` 下的 `opencode.json` 和 `opencode.jsonc`（debug 构建可用 `MODELROUTER_OPENCODE_CONFIG_DIR` 指到别处）。不读 `auth.json`，不读项目目录里的配置，不解析也不显示任何密钥值。
- 用支持注释和尾逗号的解析器读取两个文件，按 OpenCode 的规则合并（后者覆盖前者）后检查：
  - 有没有 `provider.local-router`；
  - `options.baseURL` 是否等于 `http://<当前 data_addr>/v1`；
  - `options.apiKey` 是否等于 `{file:<当前状态目录>/data-token}`（只比对这个固定写法，不读 token 文件）；
  - `models` 的键和当前路由名是否一致：缺哪些、多哪些；
  - 哪些 agent 的 `model` 是 `local-router/<名>`（只列 agent 名和路由名）。
- 显示成一句结论加明细，例如"已接入，2 个 agent 在用"、"缺少路由 build、plan"、"没有接入"、"地址和当前 Core 不一致"。解析失败显示"读不懂这个文件"，不报具体内容。
- 文件不存在、目录不存在都按"没有接入"处理。

### 7.2 写入（用户点按钮才做）
- 生成内容与 `router integrate opencode --print` 完全一致（GUI 调 `router_path integrate opencode --print`，带与 Core 相同的 `--config`/`--state-dir`）。
- 只写 `opencode.json`。它不存在时新建（0600，只含 `$schema` 和 `provider.local-router`）。它含注释、尾逗号等不是严格 JSON 的写法时**拒绝写入**，提示"请复制片段手动粘贴"。
- 写之前弹窗显示将要变动的行（只有 `local-router` 这一块的增删），用户点"写入"才继续。
- 写入步骤：
  1. 备份为同目录 `opencode.json.modelrouter-<UTC 时间>.bak`（0600），逐字节比对成功才继续；
  2. 只替换或插入 `provider.local-router` 这一项的文本，文件其余字节不变（不重新格式化整个文件）；
  3. 写入前再解析一遍：除 `provider.local-router` 外的内容必须和原文件完全相同，否则放弃并保留原文件；
  4. 在同目录写临时文件后原子替换，保持原权限；
  5. 写完重新跑 §7.1 的检查并显示结果，提示"重启 OpenCode 后生效"。
- 写入前文件的修改时间和读取时不同（被别人改过），放弃并提示重新检查。
- 不改 agent。`opencode.jsonc` 里也有 `provider.local-router` 时，提示"opencode.jsonc 里还有一份，会覆盖 opencode.json"，不替用户处理。

## 8. 验收

- **Go 测试**：
  - 用户级锁：第二个 `router serve`（不同状态目录、不同端口）被拒绝，提示含 pid 和控制地址；`ROUTER_TEST_INSTANCE=1` 加非默认路径可以并存；`ROUTER_TEST_INSTANCE=1` 加默认路径被拒绝；`migrate`、`init` 在 Core 运行时被拒绝。测试里的"默认目录"用替换后的 home，不碰真实目录。
  - shutdown：返回 202 后不再接新请求，进行中的请求能跑完，超过 30 秒的被中断；重复调用安全；没有控制 token 返回 401；数据地址上不存在。
  - logs：tail 上下限、截断、文件缺失返回 `available:false`、轮换。
  - `router stop` 三种结果。
- **GUI 测试（Vitest / Rust）**：停止和重启对两种来源的 Core 都可用；有进行中请求时出确认；重启时 `router_path` 为空不可用；已有 Core 时启动按钮变成连接；OpenCode 检查的各种结论（用测试目录里的样例文件，含 jsonc）；写入的备份、只改一项、拒绝非严格 JSON、修改时间变化时放弃；菜单栏有"重启 Core"；导航项里没有"服务"、状态灯区域是进入"服务"页的唯一入口且在服务页时显示选中、"运行状态"页保留原内容；侧栏底部状态灯：三盏灯在各种状态下的颜色、标记和悬停原因（按 §5.1 的表逐格一条用例），贴底对齐、窗口变矮仍可见、侧栏收起时只剩圆点、点击打开"服务"页、读屏文字完整、不新增轮询。
- **检查命令**：`go run ./scripts/verify fast`、`race`、`integration`；GUI `bun run check`、`bun run build`；Rust `cargo test`、`clippy -D warnings`、`fmt --check`。
- **真实使用（只用 c4-trial）**：
  1. 用终端以测试实例方式启动一个 Core，GUI 连上后显示"其他方式启动"，在 GUI 里点停止，确认进程退出；
  2. 再从 GUI 启动，点重启，确认 PID 变化且变成"本 GUI 启动"；
  3. 同时再起第二个非测试 Core（指向 c4-trial 的替换 home）应被拒绝；
  4. 在测试 OpenCode 目录上做一次"写入 OpenCode 配置"，核对备份和改动只有 `local-router`；
  5. 登录时打开：只验证开关能调用插件并读回状态，**不在用户的系统里真正注册登录项**（用插件的测试替身），真正注册留给用户自己点。

## 9. 不做

| 候选 | 什么时候做 |
|---|---|
| 在 GUI 里给 OpenCode 的 agent 选路由 | 用户想把多个 agent 迁到 local-router 时 |
| 检查走 local-router 的 agent 有没有开 MCP 工具、提示可能和 DeepSeek 不兼容（10-22 的 REA 事件） | 再遇到同类问题时 |
| 不开 GUI 也能开机启动 Core（独立 LaunchAgent） | 用户提出时 |
| 强制结束卡住的其他进程 Core | 不做：只用 shutdown 接口，超时只提示 |
| 签名、公证、自动更新、Windows/Linux 的 GUI | 发布时 |

## 10. 汇报

按主规格 §8：提交号、改了哪些地方、测试数量、检查命令结果、c4-trial 实测的每一步结果和截图、没验证的项目。特别写明：没有碰用户真实的 Core、状态目录、GUI 设置和 OpenCode 配置。
