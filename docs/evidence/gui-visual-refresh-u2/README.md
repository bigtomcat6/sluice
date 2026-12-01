# GUI 视觉整理 U2 实施与验收

日期：2026-10-28（Australia/Sydney）。本记录保留 U2 交付验收点的结果；U1、U2 随后均已获用户确认，并授权通过 PR squash 合并。完成范围为 §4、§5，§6 未实施。

## 工作树与范围

- Base SHA：`20ea514c6fef414a38afef0eda7ba871fc46d18e`。
- 分支：`feat/gui-visual-refresh`。
- 工作树：`$HOME/Git/How/How/ModelRouter/model-router-gui-visual-refresh`。
- 规格只读来源：`$HOME/Git/How/How/ModelRouter/model-router/docs/superpowers/specs/2026-10-28-gui-visual-refresh-design.md`。没有复制规格或示意页。
- U2 交付验收时，改动尚未暂存、提交、push、开 PR 或合并；后续集成状态以 Git 和 PR 为准。U1 既有改动保留。
- 没有修改 Go、Rust、control API、依赖清单或锁文件。没有运行或安装原生应用，没有连接、启动或停止真实 Core，没有读写真实 OpenCode 配置。

## 实现

1. 靛蓝令牌覆盖浅色、深色、跟随系统；增加 `--accent-line`。主按钮、焦点、选中导航和页签共用强调色；中性操作结果、说明提示改用 `--subtle`，原有成功、警告、危险色保留。
2. `BrandLogo` 统一模型/服务图标。模型沿用现有品牌映射，服务优先 preset，preset 缺失才按精确主机名匹配，未知时回退首字母；单色素材在深色反色，彩色素材保留颜色。服务列表仅替换原有首字母位置，布局未重做。
3. 新增分组列表/行、大数字、分段控件、路由标签与状态标签；公共样式集中于 `foundation.css`。现有请求筛选和状态标签采用公共实现，其他页面新增统计及结构改版留给 U3。
4. 删除顶部页头。其原有控件和诊断放入服务页 Core 区，沿用原处理函数和禁用条件。横幅在主内容顶部，按钮进入服务页并滚动、聚焦 Core 标题。
5. 侧栏宽 184px，按日常/资源/记录/接入分组；设置位于底部服务状态按钮上方。图标来自只读示意源码；≤700px 只显示图标，三盏灯、原因和颜色规则保留，文字改为状态句。
6. 截图复查后，为现有请求表增加列最小宽度和容器内横向滚动，避免 760px 下中文句子逐字竖排；未改变表格结构、筛选、数据或请求行为。

## 页头迁移验收

全部位于 `[data-service-core]`，新增 `tests/u2-shell.test.ts` 共 19 项测试，逐项覆盖以下信息和入口。

| 原页头能力 | 验收 |
| --- | --- |
| 连接阶段 | 服务页 Core 摘要显示原阶段 |
| Core 版本 | Core 摘要保留版本 |
| 版本校验 | 保留已校验/未校验显示逻辑 |
| 快照时间 | 摘要继续来自原快照时间 |
| 重新连接 | 原 controller 断开后重连，保留单连接模型 |
| 断开 | 原 controller 断开，释放订阅 |
| 启动 | 仅原允许条件下调用启动；缺少路径仍禁用 |
| 迁移 | 保留明确确认、两个备份文件说明；不自动启动 |
| 停止 | 保留 30 秒排空确认；确认前不发送操作 |
| 重启 | 保留实例身份和在途请求数确认 |
| 强制结束 | 保留 35 秒门槛和明确确认 |
| 查看日志 | 入口迁入 Core，沿用跳转设置页查看日志的行为 |
| 测试 Core | Core 区继续显示测试标记 |
| 遥测降级 | Core 区保留诊断，主内容横幅提供入口 |
| 不接受新请求 | Core 区保留诊断 |
| 本地记录不可用 | Core 区保留原数据状态信息 |
| 连接失败/路径提示/Core 操作消息 | Core 区显示原提示；没有丢失错误说明 |
| 横幅焦点 | 实际 DOM 焦点落在 Core 标题 |
| 编辑与对话框保护 | 侧栏、横幅和背景的 inert/禁用条件保留 |

旧测试/开发探针改为先进入服务页操作。C5 的快照更新观察改为主内容上的快照序号投影，不再依赖已删除的页头；没有额外连接或轮询。需要通过服务页重新连接的成功通知测试，明确断言导航会清除成功通知，迟到快照不能复活旧通知；连接代次和操作归属测试继续保留。

## 素材

来源、许可归属和指纹详见 `apps/gui/src/assets/brands/README.md`。

- `opencode.svg`、`commandcode.svg`、`openrouter.svg` 均来自固定的 `@lobehub/icons-static-svg 1.95.1`，沿用已有完整 MIT LICENSE，没有使用 Magpie 回退。
- `opendesign.svg` 来自获准下载的官网地址，825 字节；重新计算 SHA-256 为 `1257306170d14488e993cb1f97b86aad8840a3f866f1978e0fd24b9a3c7832d8`，与规格一致。
- 图片全部本地打包，运行时不联网取图。浏览器验证中没有向预览站点之外发出页面请求。

## 检查与结果

所有 GUI 检查在本工作树 `apps/gui` 中运行，测试和浏览器均使用新建临时 HOME：

```text
HOME=/private/tmp/modelrouter-u2.o5J3Ob/home
XDG_CONFIG_HOME=/private/tmp/modelrouter-u2.o5J3Ob/home/.config
XDG_DATA_HOME=/private/tmp/modelrouter-u2.o5J3Ob/home/.local/share
```

| 检查 | 最终结果 |
| --- | --- |
| `bun run check` | Vue 类型检查通过；47 文件，961/961 测试通过 |
| `bun run build` | 通过；Vite 117 个模块 |
| `git diff --check` | 通过 |
| Go/Rust/API/依赖/锁文件差异检查 | 无改动 |
| OpenDesign SHA-256 | 与指定指纹一致 |
| 浏览器身份、有效内容、框架错误覆盖层 | 通过 |
| 页面控制台与图片加载 | console/pageerror 监听无错误；本地图像全部加载。补充 window error 审计复现下述基线已有警告 |
| 页面横向溢出 | 1280/760/640 均无；请求表在自身容器内滚动 |
| 浅/深/系统外观 | 通过；系统深色只反转单色 logo |
| 实际交互 | 导航键盘激活、请求筛选、键盘展开/收起、横幅聚焦、编辑 inert 均通过 |
| 独立只读审查 | 未发现 U2 Critical/Important 问题 |

浏览器：Chrome `156.0.8078.48`，既有缓存 Playwright `1.58.1`。Browser 插件不可用，现有 CLI 缓存缺少可执行入口，因此用既有 Playwright 库驱动独立临时浏览器配置。预览入口为 `tests/workspace-preview.html`，全部控制传输及 IPC 使用假数据；页面请求限定于本机 Vite。截图使用浏览器的减少动态效果选项以保持稳定，没有修改系统偏好。

最终日志：`/private/tmp/modelrouter-u2.o5J3Ob/u2-check.log`、`u2-build.log`、`browser-check.log`。自动浏览器结果另存于本目录 [browser-checks.json](browser-checks.json)，整体结论保留基线已有的 ResizeObserver 警告。

### 基线 ResizeObserver 警告

清理 Vite 日志时发现 `ResizeObserver loop completed with undelivered notifications.`；普通 console/pageerror 监听没有记录该浏览器 window error，因此补加原生 window error 与观察器回调诊断。

在已挂载的实时路由页上按 1280 → 760 → 1280 → 640 → 1280 改变窗口宽度，当前源码复现 4 次警告；另从原始 base SHA 导出 GUI 到临时目录，用相同假数据、依赖和浏览器步骤同样复现 4 次。所有工作树保持不变。

最后回调均来自 `.live-stage` 的宽度观察器：更新响应式宽度后，宽窄布局切换改变同一被观察元素的高度；下一次同宽回调收敛。`useLiveRouting.ts` 与 base SHA 字节一致，相关布局和观察器处理未被 U2 修改。没有屏蔽警告或修改该既有逻辑；截图与交互验证通过，仍将此项作为已知限制保留。完整对照及尺寸记录见 [resize-observer-baseline.json](resize-observer-baseline.json)。

并行改动未收敛时运行的检查曾因旧页头定位失败，相关测试/探针已逐项适配。一次中途完整检查中 C5 `held_document` 超过原有 5 秒门槛，单独复跑通过；没有放宽超时或删除断言，最终完整检查通过。初次浏览器/本机服务器启动受沙箱限制，获准使用仅本机的隔离预览后完成；没有因此使用真实 Core。

### 对比度

| 外观 | 强调文字 / 面板 | 主按钮文字 / 强调底 |
| --- | --- | --- |
| 浅色 | 6.29:1 | 6.29:1 |
| 深色 | 7.01:1 | 8.29:1 |
| 跟随系统浅色/深色 | 与对应显式外观一致 | 与对应显式外观一致 |

### 截图

以下 16 张是要求的四页 × 两种外观 × 两种宽度，均为最终源码的完整页面截图。

| 页面 | 浅色 1280 | 深色 1280 | 浅色 760 | 深色 760 |
| --- | --- | --- | --- | --- |
| 路由流水线 | [PNG](routes-light-1280.png) | [PNG](routes-dark-1280.png) | [PNG](routes-light-760.png) | [PNG](routes-dark-760.png) |
| 实时路由 | [PNG](live-light-1280.png) | [PNG](live-dark-1280.png) | [PNG](live-light-760.png) | [PNG](live-dark-760.png) |
| 使用记录 | [PNG](usage-light-1280.png) | [PNG](usage-dark-1280.png) | [PNG](usage-light-760.png) | [PNG](usage-dark-760.png) |
| AI 服务 | [PNG](providers-light-1280.png) | [PNG](providers-dark-1280.png) | [PNG](providers-light-760.png) | [PNG](providers-dark-760.png) |

补充：[系统浅色](providers-system-light-1280.png)、[系统深色](providers-system-dark-1280.png)、[640px 图标侧栏](live-system-dark-640.png)、[横幅入口与 Core 焦点](core-warning-system-dark-1280.png)。

## U2 修改文件

目录相对本工作树根目录；右栏文件相对对应目录。本表只列 U2 新增或继续修改的文件。此前已接受的 U1 改动在同一分支集成。

| 目录 | 文件 |
| --- | --- |
| `apps/gui/src/` | `App.vue`、`workspace.css`、`workspace-theme.css`、`route-pipeline.css`、`foundation.css` |
| `apps/gui/src/targetgroups/` | `target-groups.css` |
| `apps/gui/src/control/` | `display.ts` |
| `apps/gui/src/components/` | `BrandLogo.vue`、`RoutePill.vue`、`RouteRow.vue`、`GroupList.vue`、`GroupRow.vue`、`StatMetric.vue`、`SegmentedControl.vue`、`RouteTag.vue`、`StatusTag.vue`、`NavigationIcon.vue` |
| `apps/gui/src/assets/brands/` | `README.md`、`opencode.svg`、`commandcode.svg`、`openrouter.svg`、`opendesign.svg` |
| `apps/gui/src/pages/` | `Services.vue`、`Providers.vue`、`Applications.vue`、`Requests.vue`、`Overview.vue` |
| `apps/gui/src/dev/` | `c3-probe.js`、`c5-probe.js`、`c8-probe.js`、`g1-probe.js`、`g2-probe.js`；仅调整定位和导航，没有运行原生探针 |
| `apps/gui/tests/` | 新增 `u2-shell.test.ts`、`u2-foundation.test.ts`、`brand-logo.test.ts` |
| `apps/gui/tests/` | 适配 `bundled-core.test.ts`、`core.test.ts`、`tray.test.ts`、`c3-forms.test.ts`、`c8-services.test.ts`、`c8-probe.test.ts`、`live-routing.test.ts`、`pages.test.ts`、`workspace.test.ts` |
| `apps/gui/tests/` | `workspace-preview.ts`：增加演示品牌主机名、凭据观察和 `core-warning` 假数据入口 |
| `docs/evidence/gui-visual-refresh-u2/` | 本 README、`browser-checks.json`、`resize-observer-baseline.json` 和上列 20 张 PNG |

## 规格边界与剩余事项

- U2 无已知规格偏差。
- 实时路由的分段筛选、使用记录新时间范围/大数字/图表，以及各页结构改版按用户要求留在 §6；`StatMetric`、`RouteTag` 已提供，未提前填入新的页面布局。
- 服务页原有另外四张卡片保留，没有提前进行 §6.5 的三组重排。
- 独立审查记录一项继承自基线的轻微焦点限制：成功停止、强制结束或迁移后，如果原按钮已被条件渲染移除，旧的焦点恢复逻辑可能落到文档 body。U2 没有修改该逻辑；取消及现存控件的焦点恢复、对话框和编辑 inert 均已覆盖。
- 实时路由跨宽窄断点的 ResizeObserver 警告已在 base SHA 对照复现，见上文；本轮没有扩展到该已有测量逻辑的修复。
- 本轮浏览器证据属于隔离 Web 预览；没有进行原生安装或人工物理输入验收。
