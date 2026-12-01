# 本版实施交接：阶段 A + B 一次完成

> **2026-10-18 已被取代**：§3–§5（顺序、关卡、汇报）由 `../plans/2026-10-18-slim-dogfood-plan.md` 取代，以那份为准。本文其余内容仅作参考。

- 日期：2026-10-12
- 对象：实施 agent
- 输入文档（必须全部读完再动手）：
  1. `2026-10-12-tui-minimal-mouse-design.md`（阶段 A：TUI 简约化、鼠标、点击切换）
  2. `2026-10-12-provider-accounts-design.md`（阶段 B：内置目录、多账号、上限、opencode.json、单一切换模式、代价提示）
  3. 本文：把 A、B 合成一次实施时的规则、顺序、关卡和停止条件
- 版本：R1.2（2026-10-12：纳入用户确认的 thinker 四项裁决与 OpenRouter 账号精度契约；保留 R1.1 的 M0.5、包级 M1 关卡和同期测试迁移）。
- 审批状态：用户已审阅通过 R1.2；修订完成并校验后，M0、M0.5 已获执行批准，无需重复审批同一范围。执行权限限已有 feature 的独立 worktree、M0 冻结依赖安装及基线检查、M0.5 私有临时探针；M1 产品实现未获放行，M0/M0.5 执行后必须报告并停止等待 M1。真实用户文件/服务、付费请求、CI 修改、提交和打包均未授权。
- 用户指定执行前校订（仍为 R1.2，不新增 R1.3 scope）：统一四批资格预算和应用/SDK 重试观测，纠正旧写作阶段的审批措辞；其余设计与计划的 34 任务不变。本次 DOCUMENT/PLAN REVISION ONLY 只修订 H/B/P 并做只读文档校验，不运行 M0/M0.5、不创建 worktree；此委派边界不撤销上述后续执行批准。
- 优先级：本文 > B > A > 更早的设计文档。遇到文档没写清楚或互相矛盾的地方，停下来问，不要自行决定。

## 1. 工作区

- 基线提交：`main` 与现有 `feature/tui-provider-accounts` 均为 `343974fd2d7af24ea94b72ff52a15c9e5e888b1a`——origin/main 的 PR6（`9c135f4`，Bun isolated-linker 修复）已本地合并到 main，feature 已快进到该合并提交。指定修订完成并校验后，按已批准的 M0 为该已有分支创建独立 worktree，不重建或 checkout 分支；本次规划修订不创建。
- 运行基线来源：执行/运行基线以本文 H 的基线提交为准。B、A 两份设计文档中残留的旧基线 `bc36a451fe22492fbfacd79de52023f5de0cb121` 仅为写作时的设计溯源（past），不作为当前运行基线。
- 执行许可例外（2026-10-12 用户指令，仅元数据同步，不改 34 任务设计、24/64/180/20 分钟预算或四项裁决）：此前 hoisted 环境调整已由已合并的 PR6 覆盖；未来依赖安装只用 exact `bun install --frozen-lockfile`，不再使用 linker/hoisted 变通，umask 022。首个获批改动仅为 race-only 测试调整，作为 feature 分支第一个独立 commit，并作为“不允许跳过或删除现有测试”的唯一明文例外（对该禁令的例外仅此一处），精确限定为：`internal/app/race_on_test.go`（build tag `race`，`raceEnabled` const true）、`internal/app/race_off_test.go`（build tag `!race`，`raceEnabled` const false）、`internal/app/hot_snapshot_test.go`（仅在 `TestHotSnapshotHistoricalProviderBudget` 函数开头加 `if raceEnabled { t.Skip(...) }`，skip 文本注明 race 模式约 400–500ms、紧贴生产 500ms，普通模式约 10–15ms 且全部断言照常快速运行）。除这 3 个文件与这一处条件 skip 之外，不得删除、降级或跳过任何其它现有测试，生产 500ms 常量不变；该首个 feature commit 不得 stage 四份文档。M0.5 前置核实不依赖 repo 代码，可与 M0 并行或先跑；M0/M0.5 完成后报告并停在 M1 放行之前。
- 用户主工作区有未提交的 `.github/workflows/*` 改动和未跟踪的 `.agents/`。这些文件不要修改、提交或丢弃。
- H/B/A 与实施计划在主工作区是未跟踪文件，保护现有内容。未来把四份文档复制进 worktree 的同一路径并核验计划 Task 1 的原始 SHA256；是否提交由用户决定。A 保持 R1.0 历史正文，合并差异以 H/B 为准。
- 不要碰 `.integration-backups/`、`tools/hard-audit-*` 和 `llm-router-mvp-r1.zip`。

## 2. A 与 B 合并时的取舍

一起实施时，跳过 A 中只在"先 A 后 B"顺序下才需要的过渡形态：

| A 原文 | 合并后的做法 |
|---|---|
| §4.4"配置"页 | 不做。直接做 B §8.1 的"服务商"页，地址和路径放在该页底部 |
| 页面与按键 1–4 | 概览 / 会话 / 请求 / 服务商 |
| §5.2 对接 v2 `POST /api/v2/.../selection`，请求体 `{provider}` | 直接对接 v3，请求体 `{account}` |
| §5.1 一行确认条 | 用 B §8.4 的两行确认条，带 §3.7 代价提示，只有一个确认按钮 |
| §5.3 错误文案表 | 按 v3 的状态码重写，覆盖 B §6 中切换接口的全部返回 |
| 概览中"上游行" | 就是账号行；末尾加 `+ 连接服务商` |
| §1.1 / §6.3"Go 代码零改动" | 作废 |
| §6.2 与 B9 两处文档修订 | 合成一次修订 |

## 3. 顺序与关卡

每个里程碑结束时，关卡命令必须全部通过才能进入下一个；不允许跳过或删除现有测试来让关卡通过（唯一已批准例外见 §1「执行许可例外」）。

**M0 基线**
- 运行 `bun install --frozen-lockfile`、`go run ./scripts/verify fast`、`go run ./scripts/verify integration`、`go run ./scripts/verify race`，以及根目录 TypeScript 检查（`bunx tsc --noEmit -p tsconfig.json`；如果仓库另有约定命令，以约定为准）。
- 依赖安装授权仅为上述 M0 `bun install --frozen-lockfile`，不新增 Node/Bun/OpenCode/SDK/adapter 安装功能；M0.5 禁探针资产下载/安装（包括在线补齐）的约束不取消这项 M0 授权。
- 记录各项的通过数，作为基线。基线本身就失败时，先报告，不要修。

**M0.5 前置核实（零费用，必须在 M1 之前完成）**
- 已授权工具范围：修订校验后可执行 M0.5，允许在私有临时目录写一次性 preflight 脚本，复用现有安全 helper；不修改产品或仓库测试、不下载/安装探针资产（包括在线补齐）、不绕过 packaging/native identity、不读用户 data。M0 的 frozen 依赖安装另按上项，不在探针中补装。首选真实 OpenCode 1.18.35 custom provider 直连自有 local fault stub，不需要 Core binary。
- 记录 CLI resolved path/version/SHA256、probe SHA256/参数；直连证据不冒称 Core 或 packaged qualification。旧 Core 会把上游 5xx 映成 502，fake upstream 504 经旧 Core 不是 CLI 收到 504 的证据；新 Router 闭环在 M6。
- 目的：确认 B §3.6 的前提成立。
- 核实以下三点：
  - (a) fake 429/504 各测持续失败、两次失败后成功，以及工具续请求重试；记录次数/相对 monotonic 间隔、roles/last role，两会话头的存在、相等及重试内稳定性；跨 session 不串；
  - (b) 工具续请求的安全角色形状，以及会话头 `x-session-affinity` / `X-Session-Id` 的短时比较（只保留 presence/equality/stability，不保留原值）；
  - (c) 先核对公开 `GoUsageLimitError` envelope，再实测 custom provider 路径是否识别/重试；名字字符串或 SDK 源码不是 CLI 实测。
- 资格预算（M0.5/M6 共用）：provider requests=0、费用=0；按 **429 / 504 / 工具形状 / 用量超限** 分四个独立批次。**每个子场景最多 24 次实际入站 local chat POST；每批最多 64 次、20 分钟；每子场景总 deadline 180 秒**，涵盖初次请求、两层重试、工具续请求及等待，不是每 attempt 的 timeout。四批各有自己的 64 次/20 分钟，不能共享或挪用余额，也不能将每批 64 次解释为每场景 64 次。
- 各子场景的所属批次、次数上限和 monotonic 总 deadline，以及批次上限，均须开跑前锁定（budget immutable）；预算耗尽后不得再发请求，未完成或超限即停止并报告 NOT_PASS，不得运行后调高或为凑 PASS 重分批/重置预算。不删除原场景、不放宽 PASS、不增加真实 calls。
- 重试观测：本机 OpenCode 应用层重试上限为 5；尚未找到关闭底层 SDK retry 的设置，不能排除两层叠加。分别记录应用层重试计数、SDK 层可见重试计数，以及 stub（M6 含 Core）观测的实际总入站次数/间隔；不能归因的分层计数明确说明不可观测，不凭总数反推。应用层 5 次不等于 wire 总数至多 6，不能仅因叠加后总数超过 6 就断言程序 bug；仍按锁定预算与原资格行为判定，缺必要证据停止。
- 仅自有 literal loopback，无代理/redirect；clean HOME/XDG 禁 update/models/project config/plugins/MCP/LSP。OpenCode 与 stub 均 network-deny，并证明拒绝不是 timeout；后来 Core 参与也须 sandbox。key 不进 argv/CLI env；只保留角色/计数/相对时间/头布尔值或临时 HMAC，不保留 messages/tool args/output/reasoning/raw IDs/token。工具只读临时 marker；缺离线 adapter 资产停止；只清理自有进程组/端口/安全临时文件，cleanup 失败停止且不是 PASS。
- 任何一项结果与 B §3.6 的假设不符，先报告，不要进入 M1。
- 指定修订完成并校验后，M0/M0.5 已获执行批准，不再索取同一范围审批；完成也必须报告并等待用户明确放行 M1，不自动开始产品实现。

**M1 Core 数据层**（B1–B3；B §13.1–13.3、§13.6、§14）
- 内置目录（模板冻结并写明证据来源）、`routertest` 测试注入、schema 3（含入口 `body`，P15）、`router init` 新模板；
- accounts.json（§13.2 格式，含 `retired`）的三种类型与凭据解析；
- 运行时视图与两把锁、统一变更步骤、崩溃恢复；删除规则、无账号行为；
- 整个附加迁移 `002` 前移到 M1：入口设置 + request_records decision CHECK 兼容重建；保留 001 字节/checksum、全部旧记录/NULL/主键/四请求索引，其他旧表不变。状态目录独占锁、私有副本 preflight、版本化 DDL/行/surface、账本已知数+1读取、事务验证及失败回滚，完整规则见 B §13.6。M1 一次冻结完整 002 DDL/checksum，M2 不改迁移。
- 账号精度规范化/私有文件、无 secret metadata/View/冻结 Route、实际绑定账号的请求最后覆盖与 mutation 锁语义（B §14）；不加 SQLite 精度列、不改变模型/reasoning/上限。
- §3.6 的续请求规则，以及 §13.3 的请求序号与无响应中断。
- **同步迁移**：配置测试、`configs/example*.toml`、`router init` 测试，以及 `scripts/live_opencode/fixture.py` 的 TOML 和 accounts.json 生成（连同它的单元测试）。
- **关卡**：
  - 受影响包的测试与 race 测试全部通过：`internal/config`、`internal/configured`、`internal/credentials`、`internal/session`、`internal/store`，以及新增的包；
  - B §11.2 中对应的 Go 测试已新增；
  - `python3 -m unittest discover -s scripts/live_opencode/tests -p 'test_*.py' -v` 通过。
- **允许暂时失败**：`internal/app`、`internal/control`、`tests/integration` 和 TUI，如果只是因为 API v3 还没迁移而失败，暂时允许。必须在汇报中逐个列出失败的测试及原因，并在 M2 中迁移，不能删除。

**M2 控制面**（B4–B6；B §13.4–13.6、§14.3–14.4）
- 控制接口 v3、快照、probe 接口。改 `api/control.openapi.yaml` 后，用 `go test ./internal/control -update-schema` 重新生成 `apps/tui/src/api/schema.d.ts`，不手改。
- 使用 M1 已冻结的 `002` 实现入口设置行为，不新增 `003`、不改 checksum。
- API3 精度 create/PUT、optional/null DTO 与生成类型；DELETE 成功唯一为 HTTP200 `{"warnings":[]}`（有警告时填数组，无 account 字段）。create201、replace-auth200、precision200 均含安全 account 与 warnings；固定顺序为目录 sync warning 后选择持久化 warning（B §13.1）。
- **上下文上限（B5）**。动手前先做前置核实：在合成环境中确认 OpenCode 接受 N = 1 的配置（context 100,000、output 384,000），并确认压缩触发的时机。必须使用开启自动压缩的配置：现有 fixture 关闭了自动压缩、启用了额外的 reasoning 配置，不能作为证据。
- **opencode.json 预览与写入（B6，§13.4）**。动手前先做前置核实：用最终生成的配置片段，在合成环境中确认三件事：工具与 reasoning 能力正常；`opencode.json` 与 `opencode.jsonc` 的合并行为；改配置后是否需要重启 OpenCode。
- **同步迁移**：
  - `scripts/live_opencode` 的 runner / switching 从 API 2 改为 API 3；
  - TUI 的解码与类型做最小适配，让现有 TUI 能编译并通过测试；
  - M1 中暂时失败的 `internal/app`、`internal/control`、`tests/integration` 测试全部迁移，不能删除。
- **关卡**：`verify fast`、`verify integration`、`verify race` 全部通过；TypeScript 0 诊断；python 单测通过。

**M3 CLI**（B7；B §13.5、§14.5）
- 命令：`router auth login / list / logout / precision`（login 的 `--precision` 原子创建；list 显示精度）、`router use`（带代价提示）、`router limit`、`router integrate opencode --print / --write`、`router provider list`；
- `router doctor --live --account` 改为调用 Core 的 probe 接口；离线 `doctor` 不再解析凭据；任何命令都不接受以命令行参数传入的 key；
- 帮助文本要与行为一致。
- mutation 成功含 warning 仍 exit0，warning 到 stderr；响应解码失败/超时为结果未知，不自动重试或要求重发已提交 mutation。
- 关卡：`verify fast`、`verify integration`。

**M4 TUI**（A 全部 + B8，一次对接 v3；B §13.7、§14.5）
- A §6.1 的结构：结构化行 `Row[]`、`routeKey` / `routeMouse` 产出同一套 Action、选中用稳定 key、自绘滚动、`ROUTER_TUI_MOUSE=0`；
- B §8 的服务商页；连接对话框：用 `usePaste`；key 长度 ≥ 12 时只显示末 4 位，否则全部遮罩；表单获得焦点时全局快捷键失效；关闭或异常退出时释放引用；
- 上限输入；opencode.json 预览浮层，同步状态使用 `file_in_sync` 等命名对应的文案；
- 切换状态机与两行确认条，代价统计不可用时显示"代价未知"；帮助浮层；
- 80×24 下优先保证所有入口的当前账号可见。
- OpenRouter 账号展开 `[精度]`，连接/编辑表单默认/FP8/自定义，其他模板隐藏；键鼠同 Action/focus guard/mouse=0 均可用，一次提交，等快照不乐观；提示影响此账号所有入口、下次请求起、后端/缓存可能改变，仍标未验证。成功 warning 表示已完成但有警告。
- 关卡：`verify fast`（含 bun 测试）、TypeScript 0 诊断；`testRender` + `mockMouse` 覆盖 A §7.1 和 B §11.2 中的 TUI 条目。

**M5 文档与合成全流程**
- README、quickstart、旧设计文档中的修订说明（A §6.2、B §11.1 B9）；`configs/live-opencode-profiles.json` 按 B §3.1 补充或修正四家服务商。
- 用 `routertest` 测试构建，跑 `docs/live-opencode-tests.md` 中的合成 OpenCode 测试：真实 OpenCode CLI + 本地合成上游，零费用。
- 关卡：python 单测通过，合成 OpenCode 测试通过。

**M6 剩余零费用核实**（结论写回 B §10，标注日期）
用新构建做端到端复核：
- 工具循环中旧账号返回 429 → 切换 → OpenCode 的重试落到新账号，这一轮完成；
- 无响应中断（`stalled_after_switch`）返回的 504 被 OpenCode 重试；
- M0.5 和 M2 前置核实中没有覆盖到的其他项。
- OpenRouter 仅本地 fake 验证账号独立/跨入口共享、绑定实际精度、活动请求冻结/新 tools-retry 生效、最终覆盖/default 删除/非 OpenRouter strip、无匹配不降级/不 Router retry、preview stale 但文件同步不变；真实后端/筛选/failover/cache/reasoning 仍 NOT_RUN。不把官方文档当 live PASS。
- 资格运行沿 M0.5：429 / 504 / 工具形状 / 用量超限四个独立批次，各批最多 64 次实际入站 local chat POST、20 分钟，每子场景最多 24 次、总 deadline 180 秒；开跑前锁定，不共享/挪用批次余额，不在运行后调高。原复核项不删，按类别分配既有子场景，不把复合 case 当单一批次或为了凑四批增加场景。沿用隔离/隐私/清理、零 provider requests/零费用，并分别报告应用层/SDK 层可见重试和实际总入站次数。

结论和文档假设不一致时（例如 504 不会被重试），**先报告，不要自行改设计**。

**M7 收尾**
- `verify fast`、`verify integration`、`verify race` 全部通过；TypeScript 0 诊断；
- 输出最终报告（见 §5）。
- 对照 B §14 全契约、迁移回滚/升级风险、成功 warnings 与 exact DELETE wire；所有 material review finding 关闭后才可完成实施。

## 4. 必须停下来问用户

- 任何会发往真实服务商的请求，包括 B §11.3、OpenRouter 验证和 `doctor --live`。每一项都要单独获得授权。
- 读写用户真实的 `~/.config/opencode/opencode.json` 或 `~/.local/share/opencode/auth.json`。测试一律使用临时目录和假文件。
- 操作真实用户数据库/状态目录，升级也需授权；开发只用 fake/temp state。版本2不能由旧 binary 使用，无自动 downmigration；不得以删库恢复旧版。
- 提交、推送、合并、打标签、发布或打包分发。
- 修改 `.github/workflows/`。只有现有 CI 因文件布局变化而失效时才需要考虑，而且要先报告。
- 任何偏离三份文档的实现，包括"更好的做法"。
- 需要删除、降级或跳过任何现有测试（§1「执行许可例外」已明确批准的 3 文件 race-only 条件 skip 除外）。

## 5. 汇报格式

**每个里程碑结束时：**
- 做了什么（按文档条目编号）；
- 关卡命令及其通过数，并和基线对比；
- 偏离、未决问题和风险。
- 已裁决四项不再逐项索取批准；真正新缺口单列并停止相关任务，不代替用户改契约。文档自检不记作实现任务 PASS。

**最终报告：**
- 逐条对照 A §7、B §11/§14 的验收项，标明 PASS / NOT_RUN / FAIL；
- M6 的核实结论；
- 仍需用户授权的真实费用测试清单；
- 平台上的 NOT_RUN 项（Windows / Linux）。
- accounts mutation：rename 前/自身失败未提交；rename 后目录 fsync 失败仍成功发布/对齐，`accounts_directory_sync_failed` 先于 `selection_not_persisted`，不重复、正常 `[]`。Core 在客户端取消后仍完成自己的有界收尾，无后台重试；断电持久性未保证，首次创建可 missing/retired 可丢，不能承诺总是旧/新二选一。
- 数据库：未知 schema/checksum preflight 拒绝时原 DB/sidecar 字节和权限不变；合法迁移运行失败保证逻辑数据/schema/账本回滚，不承诺所有 sidecar 字节不变；正常 RecoverInterrupted 单独说明。
- 精度：静态官方来源与本地合成证据分别标注；真实无匹配模型/后端可用性、筛选/failover/cache/reasoning 未授权均 NOT_RUN。

## 6. 安全底线

- 测试中出现的 key 一律是哨兵值。不要打印环境变量，不要在日志、报告或提交中写入任何真实凭据。
- 遵守 B §2.1 的全部不变量。重点：key 不进 SQLite、日志、快照和响应；router 自身不重试；当前选择只由用户改变。
