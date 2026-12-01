# 桌面 GUI（Tauri + Vue）设计与切片

- 日期：2026-10-18
- 对象：实施 agent（决策 agent 起草；范围由用户确认）
- 基线：`main` @ `2f4acc2`（已合入 feature/tui-provider-accounts 的全部切片 0–2）
- 工作方式沿用 `docs/superpowers/plans/2026-10-18-slim-dogfood-plan.md` §1：验收只看三条（先写会失败的测试、检查命令全绿、真实使用），审计流程保持冻结，切片结束汇报一次。

## 0. 依据（2026-10-18 在 main 上核实）

| 事实 | 位置 | 对 GUI 的影响 |
|---|---|---|
| 控制接口 v2 只有 3 个路由：`GET /api/v2/snapshot`、`GET /api/v2/events`（SSE，每帧一个完整快照）、`POST /api/v2/endpoints/{id}/selection`（body `{"provider":"<账号 id>"}`） | `api/control.openapi.yaml`、`internal/control/` | GUI 只用这 3 个，不改 Core |
| Origin 只接受 `http://<control_addr>`，没有 CORS；注释写明"不支持浏览器客户端" | `internal/control/auth.go` | WebView（`tauri://localhost`）不能直接请求，必须由 Rust 发 |
| SSE 订阅上限 4 | `internal/control/snapshot.go:30` | GUI 全程只占 1 个 |
| `control-token` 是 43 字节 base64url（解码 32 字节），无换行，按不跟随符号链接的方式读 | `internal/platform/paths.go` `ReadSecret` | Rust 照同样规则读 |
| CLI 取控制地址：读 config（≤1 MiB、UTF-8、TOML、`schema_version = 3`、`[server].control_addr` 必须是规范的 `127.0.0.1:<1024–65535>`） | `internal/app/use.go:24` `loadSelectionControlAddr` | Rust 照抄这套规则，不另设默认值 |
| macOS 默认路径：`~/Library/Application Support/LocalLLMRouter/config.toml` 与 `…/state` | `internal/platform/paths.go` `defaultPaths` | 同上 |
| `router serve` 前台运行；SIGINT/SIGTERM 后最多排空 30 秒；启动成功打印 `router serving data=… control=…`；同一 state 目录用 flock 实例锁，**锁文件不含 PID**，注释写明"不根据 PID 推断归属、不杀其他进程" | `cmd/router/main.go`、`internal/app/serve.go`、`internal/platform/lock_unix.go` | GUI 只能停止自己启动、仍持有句柄的子进程 |
| TUI 的 `api/*`、`state/connection.ts`、`state/store.ts`、`build-info.ts`、`display.ts` 是纯 TS，不依赖 OpenTUI；fetch 通过 `FetchLike` 注入 | `apps/tui/src/` | GUI 直接复用，不复制 |
| 切换确认状态机（confirm → submitting → waiting，等到更新的快照才算成功，5 秒超时，不重试）写在 `app.tsx` 组件里 | `apps/tui/src/app.tsx` 约 60–140、252–290 行 | 抽成纯模块，TUI 和 GUI 共用 |
| 本机：rustc 1.91.1、bun 1.4.2、node 25、Xcode 已装；没有 Tauri CLI | — | Tauri CLI 走 npm 包 `@tauri-apps/cli` |
| 用户的真实 Core 正在从终端运行（`~/.local/bin/router serve`，版本 `0.0.0-slim-dogfood`）；`router-lab/` 有独立测试 Core（control 18788） | — | 测试一律用 router-lab，不碰真实 Core |

## 1. 已定的决定

| # | 决定 | 来源 |
|---|---|---|
| G-D1 | Tauri 2 + Vue 3 + Vite + TypeScript，代码放 `apps/gui/`（Rust 在 `apps/gui/src-tauri/`） | 用户 |
| G-D2 | GUI **可以启动和停止 Core**：只管自己启动的子进程；外部启动的 Core 只连接、不停止 | 用户；停止范围由 §0 的锁设计决定 |
| G-D3 | 菜单栏图标放在本版第二个切片（G2） | 用户 |
| G-D4 | 只做 macOS arm64 本机构建：不签名、不公证、不自动更新、不接 CI | 用户 |
| G-D5 | Rust 是唯一的控制接口客户端，只放行 §0 的 3 个路由；control token 只在 Rust 里读、只在发请求时用，不进 WebView、日志、设置文件和错误信息 | 决策方：Origin 限制决定了只能这样，顺带把令牌挡在 JS 之外 |
| G-D6 | WebView 复用 TUI 的连接控制器和解码器，Rust 只做字节管道：不在 Rust 里解析快照 | 决策方：这部分逻辑在 TUI 里已有约 1,900 行测试，重写会分叉 |
| G-D7 | Go 代码零改动；控制接口仍是 v2 | 决策方 |
| G-D8 | TUI 保留；GUI 与 TUI 可以同时连同一个 Core | 决策方 |
| G-D9 | 界面中文；id、模型名、`ctx`/`out` 等技术标识保持原样。不用 UI 组件库，不用路由库、状态库 | 沿用 TUI 规格 T9；最小依赖 |
| G-D10 | 在 `feature/gui` 分支（从 main `2f4acc2` 切出，worktree 目录 `ModelRouter/model-router-gui`）上直接 commit；不 push、不合并 main。main 工作区里 `.github/workflows/*` 的未提交改动是用户的，不要提交、不要还原 | 沿用 D2 |

## 2. 架构

```
Vue 视图 ── composables ── TUI 的 connection.ts / decode.ts / events.ts（原样复用）
                                   │ FetchLike
                         transport/tauri-fetch.ts（适配器）
                                   │ invoke + Channel
Rust: control.rs（3 路由，注入令牌）  core.rs（子进程）  settings.rs  tray.rs(G2)
                                   │ HTTP，127.0.0.1
                                 Core
```

### 2.1 复用与共享

- `apps/gui` 用路径别名（如 `@tui` → `../tui/src`）导入 TUI 模块，**不复制**。Vite 需要 `server.fs.allow` 放行该目录。
- 新增 `apps/tui/src/state/selection-flow.ts`：把 `app.tsx` 里的 `PendingSelection`、"能否打开确认"、`inspectSelection` 的判定和三段提示文案抽成纯函数。TUI 改为调用它，**行为和文案不变**，现有 TUI 测试一个不改、全部通过。GUI 用同一个模块。
- 版本配对与 TUI 相同：构建时用 `scripts/build-tui-options.ts` 的 `releaseDefines(ROUTER_VERSION, ROUTER_COMMIT)` 生成 Vite `define`；没有设置时是 dev 构建，`checkCoreBuild` 返回 `unverified`，界面显示"版本未校验"。
- 显示控制面字符串时先过 `display.ts` 的 `sanitize`，并且只用 Vue 文本插值，禁止 `v-html`。
- `apps/gui` 有自己的 `package.json`、`bun.lock`、`tsconfig.json`，并放一个 `bunfig.toml`，确保根目录的 `@opentui/solid/preload` 不会作用到 GUI。根 `tsconfig.json` 不改。

### 2.2 Rust 控制传输（`control.rs`）

- 命令 `control_open(route, channel) -> id` 和 `control_cancel(id)`。`route` 只有三种：`snapshot`、`events`、`select { endpoint, account }`。`endpoint`、`account` 按 `^[a-z0-9][a-z0-9._-]{0,63}$` 校验；POST body 由 Rust 用 serde 生成。
- Channel 事件：`head {status}` → 若干 `chunk {base64}` → `end`；任何时刻都可能是 `error {code}`。错误码只用安全短码：`settings_invalid`、`config_unreadable`、`config_invalid`、`token_missing`、`token_invalid`、`connect_failed`、`timeout`、`too_large`、`redirect_refused`、`io`。
- 每次 `control_open` 都重新解析控制地址、重新读令牌（这样 `router init` 或重启 Core 后不用重启 GUI）。令牌读法同 §0：拒绝符号链接和非普通文件，长度必须正好 43，base64url 解码后必须是 32 字节。
- reqwest 设置：`no_proxy()`、`redirect(Policy::none())`、`default-features = false`（不需要 TLS）、连接超时 3 秒；snapshot 和 select 总超时 10 秒；events 不设总超时。snapshot 响应超过 512 KiB 时中止并报 `too_large`，select 响应上限 64 KiB。请求头只有 `Authorization`、`Accept`，POST 再加 `Content-Type`；**不发 Origin**；Host 由 URL 自然生成为 `127.0.0.1:<port>`。
- 持有令牌的结构体要自定义 `Debug`，不能打印出令牌。Rust 不记录请求体和响应体。

### 2.3 TS 适配器（`transport/tauri-fetch.ts`）

- 连接控制器的 `baseUrl` 用固定的哨兵值（如 `tauri-control://core`）；适配器只接受三种 URL 和方法的组合，其余一律拒绝。传入的请求头全部忽略，令牌由 Rust 注入；控制器的 `token` 参数传占位串。
- select 时把 JS 传入的 body 解析回来，必须正好是 `{"provider": "<slug>"}`，再把 `account` 交给 Rust。
- 收到 `head` 时用 `ReadableStream` 拼出 `HttpResponse`；`AbortSignal` 和 `body.cancel()` 都会调用 `control_cancel`。在 `head` 之前收到 `error` 就 reject，在 `head` 之后收到就让流报错。
- 适配器在响应式状态里记下最近一次 Rust 错误码。控制器会把这类错误都显示成 `core_unreachable`，所以界面要据此区分"配置或令牌有问题"和"Core 没启动"。

### 2.4 Core 子进程（`core.rs`）

- **启动**：先做预检：`router_path` 是绝对路径、是普通文件、有可执行位；GUI 当前连不上 Core（连得上就拒绝，提示"Core 已在运行"）；GUI 没有持有正在运行的子进程。然后执行 `<router_path> [--config X] [--state-dir Y] serve`，全局参数放在命令前，用户没覆盖的不传。
  - stdin 为 null；stdout 和 stderr 追加到 `<app_log_dir>/core.log`，**不用管道**；每次启动前先写一行分隔线，文件超过 5 MiB 就轮转为 `core.log.1`（只保留一代）。
  - 用 `process_group(0)` 放进新进程组；继承 GUI 的环境变量，不 source 任何 shell 配置。
  - 启动后让连接控制器 `disconnect()` 再 `start()`，把退避重置成 1 秒。
- **监视**：子进程句柄放在 `Mutex` 里，后台线程每 250 ms `try_wait` 一次；退出后发出 `core-state {kind: "exited", code|signal}` 事件。子进程被回收之前 PID 不可能被复用，所以信号只在 `try_wait() == None` 且持有锁时发送。
- **停止**：先在界面确认（"停止 Core？进行中的请求最多等 30 秒；OpenCode 在此期间会连不上 router"），然后发 SIGTERM。35 秒后仍未退出，才显示"强制结束"按钮，用户点了才发 SIGKILL（提示：进行中的请求会被中断，重启后记为 interrupted）。
- **归属规则**：只有 GUI 持有句柄的子进程才能停止。外部启动的 Core 界面写"外部启动：请在启动它的终端按 Ctrl+C"，不提供停止。**不根据 PID、端口或锁文件去找进程。**
- **退出 GUI**：
  - 不持有子进程：直接退出，Core 不受影响。
  - 持有子进程：弹窗"退出会停止由 GUI 启动的 Core　[停止 Core 并退出] [取消]"，等子进程退出后再退出。
  - 拦截不到的退出路径（例如 Dock 菜单里的"退出"）：在 `RunEvent::Exit` 里对子进程补发一次 SIGTERM，不等待。Core 会自己排空后退出，不会留下孤儿进程。
  - GUI 崩溃时 Core 会继续运行，下次打开 GUI 时显示为"外部启动"。这是已知限制，写进 README。
- 自定义应用菜单的"退出 ModelRouter"（⌘Q），走上面的同一个流程。关闭窗口只是隐藏窗口，点 Dock 图标重新显示。
- 界面上 Core 的状态由 Rust 的子进程状态和连接状态合成：

| 子进程 | 连接 | 显示 |
|---|---|---|
| 运行中 | 已连接 | 运行中（GUI 启动）[停止] |
| 运行中 | 未连接，启动不到 15 秒 | 启动中… |
| 运行中 | 未连接，启动已满 15 秒 | 已启动但连不上控制接口 [查看日志] [停止] |
| 停止中 | — | 停止中，等待进行中的请求…（满 35 秒后出现 [强制结束]） |
| 无，或已退出 | 已连接 | 运行中（外部启动） |
| 无，或已退出 | 未连接 | 未运行（上次退出码 N）[启动] [查看日志] |

- 日志：命令 `core_log_tail(n ≤ 200)` 读 `core.log` 的末尾。只对 GUI 启动的 Core 有意义；外部 Core 的日志在它自己的终端里。

### 2.5 GUI 设置（`settings.rs`）

- 文件：`<app_config_dir>/gui-settings.json`，权限 0600，先写临时文件再 rename。字段只有三个：
  - `router_path`：默认值是 `~/.local/bin/router`（文件存在时），否则为空；为空时"启动"按钮不可用，并提示去设置页填写。
  - `config_path`：null 表示用 Core 的默认路径。
  - `state_dir`：null 表示用 Core 的默认路径。
- 控制地址不存进设置，每次连接时按 §0 从 config 解析。设置页把解析出的地址、令牌状态（正常 / 缺失 / 无效）显示为只读。
- 持有运行中的子进程时，不能修改 `config_path` 和 `state_dir`，提示先停止 Core。
- 连 router-lab 的设置：`router_path = …/router-lab/lab-router`，`config_path = …/router-lab/core/config.toml`，`state_dir = …/router-lab/core/state`。

### 2.6 页面（G1）

左侧导航：概览 / 会话 / 请求 / 配置 / 设置。顶栏显示：连接状态（连接中、已连接、数据陈旧、重连中、已断开、需要认证、版本不兼容）、常驻警告（遥测降级、不接受新请求、本地记录不可用）、Core 版本、快照时间 `HH:MM:SS`、版本校验标记，以及 Core 状态和按钮（§2.4）。

- **概览**：每个入口一张卡片，标题是 `id  path_prefix/v1  ctx … · out …`；每个账号一行：● 当前 / ○ 其他、账号 id、上游模型、"当前""默认"标签，`finishing_sessions` 大于 0 时显示"N 个会话正在跑完本轮"；`reset_from` 不为空时显示警告。下面是今日用量表（UTC）：账号、请求、错误、缓存命中、完整、未知，注明"未知不等于 0"。
- **切换**：点击非当前账号，打开确认框"切换 main：A → B？进行中的轮在原账号跑完　[确认] [取消]"。确认后显示"正在提交切换，等待快照确认…"；"当前"标记只随快照变化。失败或超时的文案与 TUI 相同，不自动重试。未连接、数据陈旧、版本不兼容或已有切换在进行时，账号行不可点，并说明原因。键盘：方向键选中，Enter 打开或确认，Esc 取消。
- **会话**：会话（12 位 hash）、账号、入口、进行中、最近活动；只在已加载的列表里搜索；显示"已加载 N / 共 M"，被截断时注明。
- **请求**：时间、会话、入口、账号、决策、状态（有 `error_code` 时显示它）、首字、耗时、tokens（缓存 / 提示 / 输出，未知显示 `?`）；点击一行展开明细，同一时间只展开一行。
- **配置**：config 路径、数据和控制地址、revision 前 12 位；每个服务商的 id、名称、凭据来源**类型**和模型的 `ctx`/`out`；末尾写"修改配置后需重启 Core 生效"。
- **设置**：§2.5 的三个字段，加上 Core 日志的末尾。

快照对象已被深冻结，用 `shallowRef` 保存，不要套 `reactive`。窗口最小 900×600，跟随系统浅色或深色。

### 2.7 安全面

- Tauri capabilities 只开自定义命令和 G2 所需的托盘权限；**不装** `plugin-http`、`plugin-shell`、`plugin-fs`、`plugin-dialog`。子进程用 Rust 的 `std::process`。
- CSP：`default-src 'self'`，`connect-src` 只允许 IPC；不加载任何远程资源，字体用系统字体。
- GUI 不读 `data-token`、`session-hmac-key`、`accounts.json`、`router.db` 和 OpenCode 的 `auth.json`。
- 不变量照旧：key 不进日志；router 不重试；当前选择只由用户改变（D6），菜单栏切换同样要先确认；只连 127.0.0.1。

## 3. 切片

### G0：骨架与验证（半天）

- **目标**：`apps/gui` 能用 `bun run tauri dev` 打开一个空窗口，`bun run check` 和 `cargo test` 能跑。逐项验证下面的风险，结论记进本节末尾（一行一条），出乎意料的记进 `LESSONS.md`。
  1. 在 `apps/gui` 里运行 bun、vite、vitest，不受根目录 bunfig 的 preload 影响。
  2. WKWebView 支持 `JSON.parse` reviver 的 `context.source`（`client.ts` 用它保留 int64 的 `generation`）和 `String.prototype.isWellFormed`。不支持时的退路：只对 select 路由，由 Rust 把 `generation` 转成字符串后再交给 JS；`client.ts` 的 reviver 只处理 number，遇到字符串会原样放过。
  3. 哪些退出路径能拦截：⌘Q（自定义菜单项）、Dock 菜单"退出"、关闭窗口。
  4. 窗口的 `backgroundThrottling` 能否设为 disabled（G2 要用）。
- **不做**：任何页面和业务逻辑。
- **验收**：上面 4 条都有结论，并完成一个提交。

#### G0 实测结论（2026-10-18，macOS 26.3.1 arm64）

1. **通过：preload 隔离。** GUI 独立 `package.json` / `bun.lock` / `bunfig.toml` / `tsconfig.json`；Bun 的已加载模块对照为根目录 OpenTUI 3 个、GUI 0 个；GUI 的 Vite dev/build、`vue-tsc --noEmit && vitest run` 均通过。根 bunfig、锁文件和 tsconfig 未改。
2. **通过：真实 WKWebView JS 能力。** `tauri dev` 窗口内的 dev-only 探针经 IPC 回传 `context.source=true`、int64 `9223372036854775807` 精确保留、`isWellFormed=true`、孤立代理拒绝/完整代理对接受均为 true；不需要启用退路。Vitest/Node 只验证探针本身，不用作 WKWebView 证据。
3. **部分验证，有明确限制：退出路径。** 原生 `NSMenu.performKeyEquivalent` 的合成 Cmd+Q 命中自定义退出回调，探针可留在进程内；`WebviewWindow.close()` 实际触发 `CloseRequested`，阻止后窗口隐藏且句柄仍可用；run-loop 延后的 `NSApplication.terminate` 只观察到 `RunEvent::Exit`、没有 `ExitRequested`，符合需 Exit 兜底的原生退出路径。**未实际点击 Dock Quit、未物理按 Cmd+Q/点击红色关闭按钮，不能声称这些用户入口已实测通过**；Dock Quit 的实际可拦截性仍待人工验证（DONE_WITH_CONCERNS）。
4. **通过：disabled 设置已落到真实 WKWebView。** `backgroundThrottling: "disabled"` 被接受，原生读取 `WKPreferences.inactiveSchedulingPolicy=2`（`WKInactiveSchedulingPolicy::None`）；Wry 0.57.0 类型/实现确认映射，支持 macOS 14+。这不代表已完成 G2 的隐藏 10 分钟更新测试。

本轮仅 G0，无 Core 访问、Go 改动、G1 页面/业务或 G2 托盘；必要探针仅 debug 且需双端显式启用。G0 已经独立审查，自动检查通过；四项结论已记录，实际 Dock/物理按键及红色关闭按钮入口留待人工验证。

### G1：窗口版，与 TUI 对等，加上 Core 启停（3–4 天）

- **目标**：§2.1–§2.7 的全部内容。建议的顺序（每步 1–3 个提交）：
  1. 抽出 `selection-flow.ts`，TUI 改为调用它，现有测试全过；
  2. Rust 的 settings、路径、令牌、控制地址和 `control.rs`，带单元测试；
  3. 适配器、`useConnection`、`useSelection` 和五个页面；
  4. `core.rs`、Core 状态区、退出流程、日志末尾；
  5. `bun run tauri build --bundles app` 产出 `.app`，README 加一节 GUI 用法和已知限制。
- **不做**：§4 候选池里的任何一项。
- **自动化测试**（每项先看到 FAIL 再实现）：
  - TS：适配器只放行 3 种路由，其余拒绝；select 的 body 必须正好是 `{provider}`；取消时会调用 `control_cancel`；`chunk` 按顺序拼成流；`head` 前后的 `error` 分别走 reject 和流报错。点击账号和键盘 Enter 产生同一个动作，一次确认只 POST 一次；5 秒超时有提示且不重试；"当前"标记只随快照变化；连接陈旧或断开时不能打开确认。概览能从夹具（`apps/tui/src/state/test-fixtures.ts`）正确渲染当前、默认、finishing 和 `reset_from`。
  - Rust：令牌读取（缺失、符号链接、长度不对、base64url 无效、正常）；控制地址解析，用例与 Go 的 `loadSelectionControlAddr` 对齐（schema 不是 3、没有 `[server]`、非回环、端口小于 1024、`127.0.0.1:08788` 这类非规范写法）；对本地假 HTTP 服务：带了 Authorization、没有 Origin、Host 正确、不跟随 3xx、超过 512 KiB 时中止；子进程用一个"收到 TERM 就退出"的 sh 脚本代替 router：启动、停止、退出码、持有子进程时拒绝再启动、不持有时拒绝停止、日志写入与 5 MiB 轮转；设置的原子写入和路径校验。
- **检查命令**：
  - 根目录：`go run ./scripts/verify fast`，`bunx tsc --noEmit -p tsconfig.json`；
  - `apps/gui`：`bun run check`（`vue-tsc --noEmit` 加 `vitest run`）；
  - `apps/gui/src-tauri`：`cargo test`，`cargo clippy -- -D warnings`。
- **真实使用**（不发上游请求，费用为 ¥0）：
  - 实施 agent：在 router-lab 设置下从 GUI 启动测试 Core → 概览出现 `go-a`、`go-b` → 用 `lab-router use go-b` 从终端切换，GUI 在约 2 秒内更新 → 从 GUI 停止 → `core.log` 里有排空和退出记录，18788 端口已释放。
  - 用户：把设置切回默认路径，连上终端里正在运行的真实 Core，确认显示"运行中（外部启动）"且没有停止按钮；在 router-lab 上点一次 GUI 切换并确认。
- **风险**：
  - 共享的 TUI 模块一改，GUI 可能悄悄坏掉。规则：改动 `apps/tui/src/api` 或 `apps/tui/src/state` 时，也要跑 `apps/gui` 的检查。
  - 从 Finder 打开的 GUI 没有终端里 export 的环境变量，所以 GUI 启动的 Core 读不到 `type: "env"` 账号的 key。在界面和 README 里说明：改用 file 或 opencode 引用，或者从终端启动 Core。用户现在的账号都是 opencode 类型，不受影响。
  - `router serve` 启动时如果 state 目录已被另一个 Core 锁住，会非 0 退出；GUI 把退出码和日志末尾显示出来即可，不做别的处理。

### G2：菜单栏（1–2 天）

- **目标**：
  - 菜单栏图标旁显示第一个入口的当前账号（截断到 20 个字符），未连接时显示"—"。
  - 原生菜单：连接和 Core 状态；每个入口下列出账号，当前账号打勾；启动或停止 Core；打开主窗口；退出。
  - WebView 仍是唯一的控制接口客户端。每接受一个快照、连接阶段变化或 Core 状态变化时，调用 `tray_update(model)`。Rust 校验 slug 和数量上限（最多 16 个入口，每个最多 32 个账号），模型没变就不重建菜单。
  - 在菜单里点非当前账号：显示并聚焦主窗口，打开同一个确认框；**绝不跳过确认**。在菜单里点"停止 Core"也走同一个确认框。
  - 主窗口设置 `backgroundThrottling: disabled`。
  - 设置页新增"打开 GUI 时自动启动 Core"，默认关。打开后，等第一次连接结果是"连不上"时才启动，避免和外部 Core 抢。
- **不做**：开机自启、通知、菜单栏里的用量统计。
- **验收**：
  - TS 测试：托盘发来的选择事件和点击账号行产生同一个动作；`tray_update` 的模型由快照投影得到。
  - Rust 测试：模型校验和上限；模型相同时不重建菜单。
  - 真实使用：主窗口隐藏 10 分钟后，用 `lab-router use` 切换，菜单栏文字在约 2 秒内更新；在菜单栏点一次切换并确认。
- **风险**：窗口隐藏后 App Nap 或 WebKit 节流可能让更新变慢。先用 `backgroundThrottling` 解决；不够的话停下来回报决策方，不要自行改成 Rust 轮询。

## 4. 候选池（本版不做，按自用反馈排序）

| 候选 | 什么时候做 |
|---|---|
| 在 GUI 里加账号、粘贴 key | 与 TUI 候选相同，需要控制接口写入能力（B §6–§8） |
| 显示 `integrate opencode --print` 的结果并提供复制按钮；写 opencode.json | 入口变多时 |
| 在 GUI 里运行 `doctor`（离线）和 `init` | 启动失败的情况多了时 |
| 通过控制接口关停 Core（这样外部启动的 Core 也能停） | 需要停外部 Core 时；要改 Go |
| 按 HTTP 状态码细分切换失败文案（A §5.3） | TUI 和 GUI 一起改 |
| 开机自启、单实例保护 | 菜单栏用顺手之后 |
| DeepSeek 高低峰自动切换 | 下一版，走 `2026-10-07-upstream-hot-switch-design.md` §7.5 的唯一切换函数；GUI 不预留占位代码 |
| Windows / Linux、签名、公证、CI | 有人需要时 |

## 5. 汇报

每个切片结束汇报一次，只写三件事：跑了什么命令、结果是什么、哪些没跑。遇到 slim 计划 §1.5 列出的情况，或者想偏离本文的 G-D1–G-D10，先停下来问。
