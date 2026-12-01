# GUI 视觉整理 U1 实施记录

日期：2026-10-28（Australia/Sydney）。本记录保留 U1 交付验收点的结果；用户随后已确认 U1，U2 结果见 `gui-visual-refresh-u2/README.md`。

## 来源与基线

- 规格只读来源：`$HOME/Git/How/How/ModelRouter/model-router/docs/superpowers/specs/2026-10-28-gui-visual-refresh-design.md`，本工作树没有复制规格或示意页。
- 开工时已执行 `git fetch origin main`。
- Base SHA：`20ea514c6fef414a38afef0eda7ba871fc46d18e`。
- 分支：`feat/gui-visual-refresh`。
- 工作树：`$HOME/Git/How/How/ModelRouter/model-router-gui-visual-refresh`。
- 原生 worktree 工具在工作区父目录返回“Not a git repository”，因此通过 Git 创建此独立工作树。
- U1 交付验收时，所有改动尚未提交、push、开 PR 或合并；后续集成状态以 Git 和 PR 为准。

## U1 结果

- 实时路由和决策说明统一使用“当前目标 / 上一个目标”；使用服务的路由列表标题改为“使用它的路由”。源码 grep 验收覆盖旧用词。
- 请求列表复用决策文案，状态、提交状态和用量状态通过纯显示函数输出中文。错误映射集中于 `control/display.ts`，覆盖 50 个已知请求错误码。
- 测试从本工作树的 Go gateway、session、dispatcher、data edge 源码枚举已知错误码，逐个检查真实请求行有中文文案、没有退回“其他错误”。
- 未知决策显示“路由决策未知”，未知错误显示“其他错误”；解码结果和原值保留。请求详情、实时路由会话详情里的请求末行用 `small code` 展示 `request_id / decision / error_code / upstream_status`。
- 凭据状态统一为“还没检查 / 本机可读取 / 读不到凭据”；说明和悬停提示注明最近一次本地观察，不将其视为上游认证成功。
- 表头统一为“服务 / 用量完整 / 用量未知”；手动接入入口及对话框的无障碍名称改为“接入 OpenCode”，保留手动合并配置的事实说明。
- C3/C4/C5 开发探针及相关旧测试仅同步文案定位和预期；没有执行原生探针。

## 实际检查

检查与构建工作目录均为本工作树的 `apps/gui`。测试进程使用：

```sh
HOME=/private/tmp/modelrouter-u1.RY1FlL/home
XDG_CONFIG_HOME=/private/tmp/modelrouter-u1.RY1FlL/home/.config
XDG_DATA_HOME=/private/tmp/modelrouter-u1.RY1FlL/home/.local/share
```

| 检查 | 结果 |
| --- | --- |
| `bun --version` | 1.4.2 |
| `bun install --frozen-lockfile` | 通过，依赖和锁文件无改动 |
| 未改动基线的 `bun run check` | 885/887；C5 delayed_mount 超时，delayed_native 未观察到保存 |
| 未改动基线单独复跑 `bun x vitest run tests/c5-probe.test.ts --maxWorkers=1` | 36/36 通过；不据此声称消除了偶发失败 |
| U1 新增验收测试首次运行 | 6 个预期失败，覆盖旧错误码、旧文案和诊断显示位置 |
| U1 定向测试（6 个文件） | 初次 139/140；剩余断言仍期待直接展示未知决策码，随后按规格更新 |
| U1 中途完整检查 | 888/893；5 个旧断言仍期待直接展示请求错误码或未知决策码，随后补充详情原码断言 |
| 最终 `bun run check` | 通过：Vue 类型检查、44 文件、894/894 测试 |
| 最终 `bun run build` | 通过：Vue 类型检查、Vite 99 个模块 |
| `git diff --check` | 通过 |

最终日志：`/private/tmp/modelrouter-u1.RY1FlL/u1-check.log`、`/private/tmp/modelrouter-u1.RY1FlL/u1-build.log`。
基线日志：`/private/tmp/modelrouter-u1.RY1FlL/baseline-check.log`、`/private/tmp/modelrouter-u1.RY1FlL/baseline-c5-retry.log`。
迭代时发现的 Vue 回调空值类型错误已修正；最终检查覆盖修正后的源码。

## 修改文件

以下路径相对本工作树根目录。

| 文件 | 改动 |
| --- | --- |
| `apps/gui/src/control/display.ts` | 集中错误、状态、凭据及诊断行显示函数 |
| `apps/gui/src/livepure.ts` | 目标用词、中文结果、凭据提示、未知决策显示 |
| `apps/gui/src/routepure.ts` | 凭据警告的本地观察限定 |
| `apps/gui/src/App.vue` | 使用记录表头、接入对话框名称 |
| `apps/gui/src/pages/Requests.vue` | 中文请求行、详情末尾原始诊断字段 |
| `apps/gui/src/pages/LiveRouting.vue` | 目标用词、会话详情原始诊断字段 |
| `apps/gui/src/pages/Providers.vue` | 凭据显示、解释和路由标题 |
| `apps/gui/src/pages/Services.vue` | 复用凭据显示及观察提示 |
| `apps/gui/src/pages/Routes.vue` | 接入入口名称 |
| `apps/gui/src/pages/Applications.vue` | 接入入口名称 |
| `apps/gui/src/pages/Overview.vue` | 表头 |
| `apps/gui/src/pages/Sessions.vue` | 表头 |
| `apps/gui/src/components/ConfigEditor.vue` | 接入片段说明用词 |
| `apps/gui/src/components/RouteRow.vue` | 凭据标签用词 |
| `apps/gui/src/composables/useRouteDraft.ts` | 凭据观察说明 |
| `apps/gui/src/composables/useServices.ts` | 状态灯复用集中说明，颜色判定未变 |
| `apps/gui/src/dev/c3-probe.js` | 同步入口定位文案 |
| `apps/gui/src/dev/c4-probe.js` | 同步目标用词断言 |
| `apps/gui/src/dev/c5-probe.js` | 同步入口和对话框定位文案 |
| `apps/gui/tests/u1-display.test.ts` | 新增错误码覆盖、未知码详情、凭据、grep 验收 |
| `apps/gui/tests/control/c4-decision.test.ts` | 保留未知决策的 REST/SSE 原值，摘要与诊断分别断言 |
| `apps/gui/tests/live-routing.test.ts` | 同步文案，新增会话详情诊断覆盖 |
| `apps/gui/tests/livepure.test.ts` | 同步目标与凭据文案 |
| `apps/gui/tests/c3-forms.test.ts` | 同步接入入口名称 |
| `apps/gui/tests/c8-services.test.ts` | 同步观察说明，保留状态灯规则覆盖 |
| `apps/gui/tests/pages.test.ts` | 断言中文请求结果及展开后的原码 |
| `docs/evidence/2026-10-28-gui-visual-refresh-u1.md` | 本记录 |

## 截图、范围与差异

- 截图：本轮未生成。规格要求的页面、主题、宽度截图属于 U2。
- 与 U1 规格不一致之处：无已知偏差。预设目录原有的“已验证”属于目录兼容性标记，并非凭据状态，本轮保留。
- U2 和 U3 尚未实施；没有修改主题、CSS、logo、外壳布局、导航或 inert 逻辑。
- 没有新增依赖，没有修改 control API、Rust、Go 或任何 OpenCode 配置文件；没有启动、连接或停止真实 Core。自动化交互使用 fake transport / IPC 和合成数据。
- 构建产物仅为前端静态文件；没有运行或安装原生应用，没有进行人工视觉验收。
