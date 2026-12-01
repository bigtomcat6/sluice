# TUI 简约化与鼠标交互设计

- 版本：R1.0 · 2026-10-12
- 状态：方向已由用户确认（允许点击切换并二次确认；界面统一中文）。本文是交给实施 agent 的规格，实施中如需偏离，先回到决策方确认。
- 基线：`main` 分支（`bc36a45`）上的 `apps/tui`。
- 阶段：本版本的**阶段 A**。阶段 B 为 `2026-10-12-provider-accounts-design.md`（服务商与账号管理），在本文完成后进行。阶段 B 会做三处改动：把第 4 页"配置"改为"服务商"，把切换请求体字段改为 `account`，并把控制接口升级到 v3。本文中"Go 代码零改动"只约束阶段 A。
- 与旧文档的关系：
  - `2026-10-07-upstream-hot-switch-design.md` §1 不做清单中的"在 TUI 中切换"、§9.3"只读显示，不加切换按键"被本文取代；§13 的"TUI 切换键"由本文实现。其余内容不变，切换语义（按"轮"生效、§7.5 唯一切换函数）完全沿用。
  - `2026-09-20-llm-router-mvp-scope.md` R15（三视图）与"鼠标可作为可选增强，不成为必需操作"：前者被本文的四页结构取代，后者继续有效。

## 1. 目标

1. 界面简约：一眼看到"每个入口现在走哪个上游、今天用得怎么样"，其余信息按需展开。
2. 鼠标可用：切页、滚动、选中、展开、切换上游都能点；键盘仍能完成全部操作。
3. 在 TUI 里点击就能切换上游，带二次确认，调用的是与 `router use` 完全相同的控制接口。

### 1.1 成功标准

- 80×24 终端里，概览页首屏不滚动即可看到所有入口的当前上游（≤ 3 个入口、每个 ≤ 4 个上游的常见配置）。
- 所有可点击项都有等价按键；关闭鼠标（`ROUTER_TUI_MOUSE=0`）后功能不缺失。
- 点击切换：一次点击打开确认、一次确认发出请求；界面上的"当前"标记只随快照变化，不做乐观更新。
- Go 代码零改动；Bun 测试、根 TypeScript 检查全部通过。

## 2. 关键决定

| # | 决定 | 理由 |
|---|---|---|
| T1 | 页面从 5 个合并为 4 个：概览 / 会话 / 请求 / 配置 | 原 Settings/Providers/Models 三页内容重叠；请求明细从概览拆出，概览只留"当前状态" |
| T2 | 鼠标只是另一个输入源：`routeMouse` 与 `routeKey` 产出同一套 Action，所有状态变化只经过 `applyAction` | 单一权威、纯函数可离线测试，键盘与鼠标行为不会分叉 |
| T3 | 页面投影从 `string[]` 改为结构化行 `Row[]` | 渲染层需要知道哪一行可点击、点了是什么、用什么色调 |
| T4 | 选中状态用稳定 key（会话 hash、请求 id、`endpoint/provider`），与滚动偏移分开存 | 快照每次刷新顺序可能变化；滚轮只滚视口，不改选中 |
| T5 | 不引入 `<scrollbox>`，沿用自绘偏移，在正文上挂 `onMouseScroll` | 保住现有窄屏逻辑与测试，改动面最小 |
| T6 | 点击切换走已有的 `POST /api/v2/endpoints/{id}/selection`，TUI 复用已持有的 control token | Core 零改动；与 `router use`、以后的高低峰定时切换共用 §7.5 唯一切换函数 |
| T7 | 不做乐观更新：确认后只显示"切换中"，"当前"标记等快照（SSE）带回真实结果再变 | Core 是唯一事实来源；网络失败时结果可能未知，不能先画成成功 |
| T8 | 结果提示停留到下一次输入为止，不加计时器自动消失 | 不新增 app 级定时器（现在只有 Ctrl+C 一个） |
| T9 | 界面文案统一中文；服务商/入口 id、模型名、`ctx`/`out` 等技术标识保持原样 | 用户确认 |
| T10 | 默认开启鼠标；`ROUTER_TUI_MOUSE=0` 关闭 | OpenTUI 0.5.11 的 `useMouse` 默认就是 `true`（现状已在捕获鼠标却没用上）；给需要原生复制或不支持鼠标的终端留退路 |
| T11 | 正文里的说明性免责文字全部移到 `?` 帮助浮层 | 简约；信息不丢 |

### 2.1 保留的不变量

- TUI 退出、崩溃不影响 Core；TUI 不启动/停止 Core，不读数据库与凭据文件。
- 令牌、凭据值、URL 中的令牌永远不显示、不写日志；所有来自控制面的字符串显示前都经过 `sanitize`。
- 切换请求：每次确认至多发一次；不自动重试、不跟随重定向；有超时上限。
- 页面"当前上游"只来自快照。
- Core/CLI/TUI 同一发行版配套；版本不兼容时禁止切换。

## 3. 布局

固定四段：顶栏 1 行 · 标签栏 1 行 · 正文（可滚动）· 底栏 1 行。分隔线可选，若加，每条占 1 行并计入正文高度。

```
 ModelRouter  ● 已连接                                      0.1.0 · 12:03:41
  概览   会话   请求   配置                                          ↻    ✕
 ──────────────────────────────────────────────────────────────────────────
  code   /code/v1                                        ctx 128k · out 8k
    ● deepseek        deepseek-chat         当前
    ○ siliconflow     deepseek-ai/V3        默认   2 个会话正在跑完本轮
    ○ volcengine      deepseek-v3

  plan   /plan/v1                                         ctx 64k · out 8k
    ● opencode-go     glm-4.6               当前 · 默认

  今日用量 (UTC)          请求    错误    缓存命中    未知用量
    deepseek               128       2      91.2%           3
    siliconflow             14       0        N/A           0
 ──────────────────────────────────────────────────────────────────────────
  进行中 0 · 会话 12                                点击或 1-4 切换 · ? 帮助
```

### 3.1 顶栏

- 左：`ModelRouter` + 连接状态。状态文字：连接中 / 已连接 / 数据陈旧 / 重连中 / 已断开 / 需要认证 / 版本不兼容。颜色沿用 `statusColor`（绿/黄/红），文字始终存在。
- 状态后紧跟必须可见的警告（不随正文滚动、窄屏时优先保留，时间戳先被截掉）：`遥测降级`、`不接受新请求`（`ready=false`）、`本地记录不可用`（`data_state=unavailable`）。
- 版本不兼容时整行显示：`版本不兼容：请使用同一发行版的 CLI / TUI / Core`。
- 右：Core 版本号 · 快照时间 `HH:MM:SS`（本地时区，取 `generated_at`）。不做每秒刷新的"n 秒前"。

### 3.2 标签栏

- 四个标签可点击；当前页反色或加底色，单色终端下用 `[概览]` 形式区分。
- 右侧 `↻`（刷新）、`✕`（退出）可点击，等价于 `r` / `q`。

### 3.3 底栏

按优先级显示其中一种：
1. 切换确认条（见 §5）；
2. 切换中 / 切换结果提示（停留到下一次输入）；
3. Ctrl+C 二次确认提示：`再按一次 Ctrl+C 强制退出 TUI（Core 继续运行）`；
4. 默认：左侧 `进行中 N · 会话 N`，右侧当前页的简短按键提示与 `? 帮助`。

### 3.4 窄屏

保留现有 80×24 下限提示（改为中文：`终端较小（WxH），建议 80×24`）。宽度不足时：表格先隐藏次要列（上游模型名、进行中），再截断；入口块的 `ctx/out` 换到下一行。

## 4. 页面

所有页面正文是 `Row[]`。可选中行用 `▌` 或底色标出选中项。

### 4.1 概览（1）

- 每个入口一块：标题行 `入口 id  path_prefix/v1  ctx … · out …`（数值 ≥1000 用 `k` 表示）。
- 每个上游一行：标记（当前 `●` / 其他 `○`）、服务商 id、上游模型名（暗色）、标签 `当前` / `默认`。
- `finishing_sessions[provider] > 0` 时，在该服务商行尾显示 `N 个会话正在跑完本轮`。
- `reset_from` 非空时，在入口标题下显示：`保存的选择 X 已不在配置中，已回到默认 Y`（警告色）。
- 非当前上游行是**可选中、可激活**的；当前上游行可选中但激活无动作。
- 今日用量表：服务商 / 请求 / 错误 / 缓存命中 / 未知用量；`usage_today_utc` 为空时显示 `今日用量：不可用`。
- 无快照：`等待 Core 快照…（启动 Core：router serve）`。

### 4.2 会话（2）

- 顶部：`已加载 12 / 共 40` + 可点击的搜索框 `搜索：____`（`/` 聚焦）。截断时注明 `仅显示最近 N 条`。
- 表格：会话（12 位 hash）/ 服务商 / 入口 / 进行中 / 最近活动。
- 选中行的详情固定在正文底部 2 行：创建时间、最近活动、绑定 `入口 → 服务商`。
- 搜索规则沿用现有实现（只在已加载列表里过滤）。

### 4.3 请求（3）

- 表格：时间（`started_at` 的 `HH:MM:SS`）/ 会话 / 入口 / 服务商 / 状态（有 `error_code` 时显示它）/ 首字 / 耗时。
- 激活某行时在其下方展开 2–3 行明细：请求 id 短 hash、轮次与决策、generation、上游模型与 HTTP 状态、tokens `缓存 / 提示 / 输出`（未知显示 `?`）。同一时间只展开一行。

### 4.4 配置（4）

- 配置文件路径；控制 / 数据地址；revision 前 12 位。
- 每个服务商：id、名称、api 类型、凭据来源类型；其下列出模型与 `ctx/out`。
- 末行：`修改配置后需重启 Core 生效`。

### 4.5 帮助浮层（`?`）

覆盖正文，任意键、Esc 或点击关闭。内容：按键表；鼠标说明（开启鼠标时原生选中复制需按住 Shift，iTerm2 为 Option；`ROUTER_TUI_MOUSE=0` 可关闭鼠标）；以及从正文移来的说明——用量为本地保留记录汇总、未知用量不等于 0、凭据只显示来源类型、切换从下一轮用户消息起生效、配置修改需重启。

## 5. 点击切换上游

### 5.1 交互流程

1. 在概览页**点击**一个非当前上游行，或用 ↑↓ 选中后按 **Enter** → 底栏变为确认条：
   `切换 code：deepseek → siliconflow？下一轮起生效   [确认 Enter]  [取消 Esc]`
   确认条里的"当前"实时取自快照。
2. **点击 [确认]** 或按 **Enter** → 发请求，底栏显示 `切换中…`，期间忽略新的切换操作。
3. 收到响应后显示结果（见 5.3）；"当前"标记等下一次快照到达后才变化。

以下情况取消确认（不发请求）：Esc、点击 [取消]、切换页面、点击正文其他行；快照显示目标已成为当前上游，或入口/服务商已不存在。

以下情况禁止打开确认，并在底栏说明原因：未连接或数据陈旧（`未连接，无法切换`）、无快照、版本不兼容。

### 5.2 请求

- `POST {controlUrl}/api/v2/endpoints/{encodeURIComponent(endpoint)}/selection`，body `{"provider":"<id>"}`。
- 头：`Authorization: Bearer <control token>`、`Content-Type: application/json`、`Accept: application/json`。不发 `Origin`。
- `redirect: "error"`，超时 10 秒（`AbortSignal`），不重试。
- 200 响应按 `SelectionResult` 严格解码（复用 `api/decode.ts` 的风格），失败视为"结果未知"。

### 5.3 结果文案

| 情况 | 底栏提示（色调） |
|---|---|
| 200，`changed=true` | `已切换 code → siliconflow`；若 `finishing_sessions` 合计 > 0，追加 `· N 个会话跑完本轮后跟随`（正常） |
| 200，`changed=false` | `code 已经是 siliconflow，无变化`（正常） |
| 400 | `切换失败：该服务商不在此入口的上游中`（错误） |
| 401 / 403 | `切换失败：控制令牌无效或无权限`（错误） |
| 404 | `切换失败：入口不存在（配置可能已变更）`（错误） |
| 422 | `切换失败：凭据不可用` + 服务端安全说明（经 `sanitize` 并截断）（错误） |
| 503 | `切换失败：存储不可用，选择未生效`（错误） |
| 413 / 415 / 500 / 其他状态 | `切换失败（HTTP N）`（错误） |
| 网络错误、超时、200 解码失败 | `结果未知：请稍后查看概览或运行 router status`（警告） |

## 6. 实施约束（给实施 agent）

### 6.1 文件与结构

- `keymap.ts`：`Screen` 改为 `"overview" | "sessions" | "requests" | "config"`；`KeyAction` 改为带负载的标签联合，例如 `{ type: "screen", screen }`、`{ type: "select_move", delta }`、`{ type: "scroll_by", delta }`、`{ type: "select", key }`、`{ type: "activate" }`、`{ type: "open_switch", endpoint, provider }`、`{ type: "confirm" }`、`{ type: "cancel" }`、`{ type: "help_toggle" }`，并保留 quit / interrupt / refresh / search / text 相关动作。新增纯函数 `routeMouse(target: HitTarget, event: "down" | "scroll", direction?)`，返回同一 Action 类型。
- 按键：`1`–`4` 切页；`Tab` / `Shift+Tab` 循环；↑↓ 移动选中；`PgUp` / `PgDn` 翻页；`Enter` 激活；`/` 搜索（会话页）；`?` 帮助；`Esc` 依次关闭帮助、确认条、搜索；`r` 刷新；`q` 退出；Ctrl+C 两段式不变。确认条打开时 `Enter` = 确认，其余可打印键忽略。
- `screens/*.tsx`：每页导出纯函数 `projectX(input) → { rows: Row[]; ... }`，`Row = { key: string; text: string; tone?: "normal" | "dim" | "accent" | "warn" | "error"; target?: HitTarget; selectable?: boolean }`。删除 `settings.tsx`、`providers.tsx`、`models.tsx`，新增 `requests.tsx`、`config.tsx`。
- 渲染层：每个可见行一个 `<text>`，有 `target` 的挂 `onMouseDown`；标签栏用一行 `<box flexDirection="row">` 加多个 `<text>`；正文容器挂 `onMouseScroll`（每格滚 3 行）。命中判定交给 OpenTUI 的逐元素事件，不自己算坐标。
- 新增 `api/selection.ts`：`selectProvider({ fetch, baseUrl, token, endpoint, provider, signal })`，返回 `{ kind: "ok", result } | { kind: "http_error", status, message? } | { kind: "unknown" }`。
- `AppSource` 增加 `selectProvider(endpoint, provider): Promise<SwitchOutcome>`；`controllerSource` 用与快照连接相同的 baseUrl/token 实现；`syntheticSource` 固定返回 `{ kind: "unknown" }`，不发网络请求。
- App 内切换状态机：`idle → confirming{endpoint, provider} → pending → notice{text, tone}`；`notice` 在下一次输入时清除。
- `main()` 与 selftest 的 `createCliRenderer` 都传 `useMouse: process.env.ROUTER_TUI_MOUSE !== "0"`。
- 数字格式、时间格式、表格列宽等工具放在 `display.ts`，保持纯函数。
- 显示用的状态标记要保证只靠文字和颜色也能读懂：`●` `○` `↻` `✕` `▌` 属于 East Asian Ambiguous 宽度，在 CJK 宽度设置下可能占 2 格。`displayWidth` 统一按 1 格计；对齐不能依赖这些符号后面的列。

### 6.2 文档同步

- README：把 "No … TUI writes" / "TUI stays read-only" 改为 TUI 可在确认后切换上游；补充 `ROUTER_TUI_MOUSE=0`。
- `2026-10-07-upstream-hot-switch-design.md`：在 §1、§9.3、§13 对应位置加一句"已由 2026-10-12 TUI 设计实现"，不改动其余内容。

### 6.3 不做

- 悬停高亮、拖拽、右键菜单、OpenTUI 内置选区与 OSC52 复制。
- 编辑配置、重启 Core、`router use --now` 语义、一次切换多个入口、按会话切换。
- 高低峰自动切换（下一版本，见 §8），本版不写任何占位代码。
- 主题/配色设置。
- 任何 Go 代码改动。

## 7. 测试与验收

### 7.1 自动化测试（`bun test`）

- `routeKey` / `routeMouse`：每个页面、搜索聚焦、帮助打开、确认条打开等上下文下的完整映射表。
- 投影：四个页面分别在 120 列、80 列、窄于 80 列下的行内容；中文与 CJK 服务商名的对齐（`pad` / `clip`）；无快照、数据陈旧、`data_state=unavailable`、`reset_from`、`finishing_sessions`、截断等情况。
- 选中：快照刷新后按 key 保持选中；选中项消失时回退到最近的行；滚轮不改变选中。
- `selection.ts`：用假 fetch 覆盖 §5.3 每一行（含超时与解码失败），并断言请求的 method / path / headers / body、`redirect: "error"`、只调用一次。
- 切换状态机：点击 → 确认 → 成功；`changed=false`；每类错误；Esc / 切页 / 点击别处取消；未连接、陈旧、不兼容时禁止；确认后在新快照到达前"当前"标记不变。
- 真实渲染（`testRender` + `mockMouse`）：点击标签切页、滚轮滚动正文、点击会话行显示详情、点击非当前上游 → 点击 [确认] → 断言 `selectProvider` 被调用一次。
- `ROUTER_TUI_MOUSE=0` 时 `createCliRenderer` 收到 `useMouse: false`。
- 现有 Ctrl+C、shutdown、selftest、cursor-lease、Windows cursor 测试保持通过（按新页面结构迁移，不删除覆盖面）。

### 7.2 验收

- `bun test` 全部通过；根目录 TypeScript 检查 0 诊断；`go test ./internal/...` 结果与改动前一致（应无 Go 改动）。
- 手动（macOS，由用户执行）：在 Terminal.app 与 iTerm2 中连上真实 `router serve`，点标签、滚轮、点会话、点击切换并确认，再用 `router status` 核对结果；`ROUTER_TUI_MOUSE=0` 下键盘完成同样操作。
- Windows / Linux 的鼠标行为：本版标记为 NOT_RUN，不作为本版阻塞项。

## 8. 下一版本（本版不做，仅记录）

**按 DeepSeek 高低峰自动切换上游。** 作为"按时间调用 §7.5 唯一切换函数"的触发器实现，不另写切换逻辑。设计时需要：

- 先核实 DeepSeek 当前公布的高低峰时段与价格政策，不凭印象写死；
- 决定时段配置放在 TOML（重启生效）还是运行时设置；
- 定义手动切换（`router use` / TUI 点击）与日历的优先级和覆盖时长；
- 在 TUI 概览的入口块里显示"自动切换计划 / 下次切换时间"，并保留手动覆盖入口。
