# macOS DMG 安装与发行

Sluice 的发行目标是 macOS 26+、Apple Silicon（arm64）。DMG 包含同次构建的 Tauri GUI 和 Go Core，不需要另装 Go、Rust、Bun 或 Rosetta。更新方式仍是手动替换 App；没有自动下载更新器。独立 Core 迁移后，退出 GUI 不停止托管 Core。

实现、实际 Cloud 候选和（可选的）自用安装验证是三个独立阶段。晋升门槛为原 Cloud 候选完整成功、同一 SHA 的 macOS 独立回归及其受信任状态记录、同一 SHA 的 Linux race 全部成功；同一候选 run 在附件核验成功后自动等待并执行既有晋升校验，不再需要第二次 dispatch。全新安装与升级验证供本人或用户使用前自查，不是晋升门槛。未完成正式签名和公证前，本地 ad-hoc 包只作开发验证。

## 下载、首次安装

以下安装与升级步骤供本人或用户自行验证和使用，可跳过而不影响晋升；晋升门槛见[每次发行](#每次发行)。

1. 用具有本私有仓库访问权限的 GitHub 账号打开已晋升的正式 Release（`v0.1.x`）。候选试用期间只有私有草稿，草稿仅对具有相应权限的协作者可见；三项门槛成功后由同一次发行 run 自动晋升，不需要用户先安装验收。
2. 下载同一版本的 `Sluice-<version>-macos-arm64.dmg`、同名 `.sha256` 和 `release-manifest.json`。执行 `shasum -a 256 <DMG路径>`，与 sidecar 和 manifest 的 `dmg_sha256` 比较；核对版本、源码提交、Cloud run 和 Team。不要用去除 quarantine 或关闭 Gatekeeper 代替这些自查。
3. 打开 DMG，把 `Sluice.app` 拖入 Applications，然后从 Applications 启动。首次使用选择内置 Core；点击启动会在默认数据目录不存在时调用内置 Core 的 `init`，再启动服务。没有提供商账号时也应能显示空配置。
4. 如果系统要求相关辅助功能或自动化权限，按实际使用的功能授予。发行签名不替代系统权限授权。

内置 Core 从当前 App 校验并复制到私有 runtime 后运行，移动 App、路径包含空格或中文也不固化旧 App 路径。旧设置中非空 `router_path` 保留为自定义 Core，空路径采用内置 Core。切换来源不会删除自定义路径。自定义 Core 不会自动初始化；需提供完整且兼容的配置。

## 数据、升级和回退

GUI 设置通常位于 `~/Library/Application Support/local.sluice.gui/gui-settings.json`。默认 Core 配置为 `~/Library/Application Support/Sluice/config.toml`，状态为同目录 `state/`；设置中显式选择的 config/state 路径优先。数据库、令牌、账号引用和设置保存在 App 外部，不应复制进 App。备份目录含敏感资料，只保存在本人可读的私有位置。

替换 App 只更新程序本身，不迁移 `ModelRouter` 的目录或 OpenCode 配置：既有 `model-router`/`local-router` provider 条目及其中已有的 agent、默认模型和模型引用保持原样，不会由 GUI 改写。对应的一次性手动迁移脚本将来另行交付，不在本次替换中执行；这与既有 `LocalLLMRouter` 数据的兼容读取是两个不同范围。

1. 首次从旧版 App 内 Core 迁移时，在旧 App 中停止 Core，等待正常退出，再退出 GUI。核对旧 App 内的 GUI/Core 进程已结束；还连接着外部 Core 时，使用原有的身份核对、接管和停止流程。完成独立 runtime 迁移后，后续替换 App 只需退出 GUI，已托管 Core 可继续服务。
2. 在服务全部停止后备份旧 App、GUI 设置、实际 config/state 目录。数据库备份包括整个状态目录，不在运行时只复制主 SQLite 文件。记录原版本及备份位置。
3. 核验新 DMG 后替换 Applications 中的 App。重新启动，检查 GUI/Core 各自版本、Core 来源、自动启动选择、账号引用和历史记录。bundled 的有效运行路径应在私有 runtime；custom 原路径应保留。新 App 中的候选暂存不代表运行中的 Core 已升级。
4. 首次迁移仍要求旧 Core 正常停止；不能通过删除锁或覆盖数据库强行完成。后续自动空闲切换要求精确格式集合和真实 A/B 配对证据；当前包的配对为空，自动预约保持禁用，旧 Core 继续服务。持续忙碌会一直等待；合格切换期间短暂不可用，管理器崩溃后预约暂停至恢复，激活后不自动降级。

默认 runtime 在 `~/Library/Application Support/Sluice/runtime/`；`versions/.stage-*` 是会清理的暂存目录，发布后的 `versions/<build-id>/` 当前没有自动垃圾回收。manager journal 记录当前、上一个和待更新状态；保留的版本不只限于这三项，不要删除运行中或 journal 引用的版本。manager socket/lock/state 和日志也在此目录。GUI 的可选登录启动默认关闭，使用原有 `--hidden` 行为；独立 Core 没有新增系统登录项。

从 v0.1.18 升级时，当前 v0.1.22 候选的 Core 数据库由 schema 006 迁移到 015：007 新增用量日历及历史请求日期回填，008 新增上游响应模型观察列，009 新增路由置顶并把每个请求的尝试上限放宽到 4 次，010 让用量日历能归档最多 4 次尝试，011 新增分配组元数据，012 新增回答文本速度的可空字段，013 新增可选的 OpenCode client session 字段，014 新增按 UTC 半小时聚合的用量事实、单调来源修订、按视图保存的日缓存和 UTC meta 行，供 72 小时与 400 天用量视图读取，015 把记录的尝试上限放宽到 1041 并为超出旧第 4 次发送的证据新增有界溢出面，等待 wire 上限为 2082。从 v0.1.19（schema 010）升级到 v0.1.20 时执行 011、012、013 和 014；从 v0.1.21（schema 014）升级到 v0.1.22 时执行 015。Core 打开受支持的旧数据库时会执行事务迁移；数据库迁移版本与配置、路由文档、control API 和包版本分别管理。第 1—4 版 `router.json` 会在启动时先转换为第 5 版，再补充显式协议并转换为第 6 版；第 5 版直接转换为第 6 版，两种路径都先保留原文件的内容摘要备份。旧 Core 会拒绝迁移后的数据库，没有向下迁移机制。

回退必须先停止全部服务，再同时恢复匹配的旧 App、GUI 设置和升级前完整 config/state 备份；恢复备份会丢失备份后的记录。旧 GUI 也可能不认识新增的设置字段。不要把仅替换旧 App 描述为完整恢复。

损坏 JSON、部分初始化状态、不受支持或损坏的数据库、自定义路径缺文件会拒绝启动，不会清空。旧配置 schema 3 仍需停止 Core 后显式运行 `sluice migrate`，这与上述数据库自动迁移不同。先停止服务并备份原文件，再依据错误修复设置或使用对应迁移流程。缺失 bundled Core 或包外 symlink 应重新下载完整 App，不能用临时外部可执行文件替换来通过验收。自定义 Core 不可用时可在设置页修复或选择内置 Core。

## 维护者首次配置

必须先审查并按用户当时授权将实现合入默认分支，再部署。默认分支 workflow 是唯一发行入口，不以 feature 分支绕过。实际资源 ID、镜像 digest、Cloud/Xcode 版本和回滚快照写入验收记录；下表都是配置名称，不是 secret 值。

| 位置 | 配置 |
| --- | --- |
| Actions variables | `ASC_ISSUER_ID`, `ASC_KEY_ID`, `APPLE_DEVELOPER_TEAM_ID`, `XCODE_CLOUD_PRODUCT_ID`, `XCODE_CLOUD_WORKFLOW_ID` |
| Actions secret | `ASC_PRIVATE_KEY_P8` |
| Cloud variables | 上述五项，以及 `APPLE_SIGNING_IDENTITY`（已核验证书的 SHA-1 identity） |
| Cloud secrets | `ASC_PRIVATE_KEY_P8`, `APPLE_CERTIFICATE_P12_BASE64`, `APPLE_CERTIFICATE_PASSWORD`, `RELEASE_UPLOAD_TOKEN` |

API `.p8` 用于 Apple API 和公证认证，不能代替 Developer ID Application 的签名私钥。定向导出匹配团队/指纹的 Developer ID identity，配置受保护的 Cloud secret；不导出整个钥匙串。GitHub 上传 token 只授予目标仓库 contents 写权限，不放入仓库、命令行或原始日志。

在 Xcode 中关联目标团队、Bundle ID `local.sluice.gui` 和本仓库源码。工程为 `apps/gui/macos/Sluice.xcodeproj`，共享 Scheme `Sluice`。创建手动 Archive workflow，核验 product/workflow/repository 归属、ARM64 和具体 Xcode/macOS 版本；预算 90 分钟，不增加 push、PR、schedule 或自动 tag 触发。首次引导不是发行标签时，post hook 应跳过签名上传。Cloud 必须能加载 `ci_scripts/release` 资源，真实可用性需要 Cloud 构建证明。

发行工作流的 `Manual Start - Tag` 只匹配 `sluice-candidate/` 前缀；不配置正式 `v0.1.` 标签、push、branch 或 PR 自动触发。清除引导用的 `RELEASE_VERSION` 环境覆盖。版本从严格绑定版本、完整源码 SHA 和尝试编号的候选标签推导，正式标签不会启动第二次构建。Apple 在切换手动 branch 条件时可能清除原 tag 条件，必须保存后读回确认。保留四项 secret 引用和全部非秘密标识。

初始 Tauri 归档使用 ad-hoc overlay；包装器只在该子进程中规范化 `CI` 布尔值并移除分发凭证/签名身份。Cloud 的原始上下文与正式凭证仍供后置 hook 使用，不通过修改全局 `CI_XCODE_CLOUD` 或删除全局签名身份来解决 CLI 兼容问题。

当前专用上传 token 的创建有效期至 `2027-01-23`。到期前按同一仓库和 Contents 读写/Metadata 只读范围更新 `Sluice-Release` 的 `RELEASE_UPLOAD_TOKEN`，继续保持 Secret、Restrict Editing 和仅关联此工作流；不把值保存在本机明文、命令行或 Git。

本仓库的全部 GitHub Actions 都在 GitHub-hosted `ubuntu-24.04` 上运行，不再依赖或创建专用 runner profile；分发编排只做轻量校验、Cloud 调度、附件核对和晋升，macOS 构建、签名和公证由 Xcode Cloud 执行，macOS 回归由维护者在独立环境手动运行。旧 Sengi/专用 runner 的配置和运行记录只保留为历史归档，不再描述当前执行路径；旧 runner 上的本项目服务只在旧仓库完成归档后停止。

启用仓库 Actions 前快照权限和 workflow 状态，先在 workflow 层禁用三个旧 hosted workflow，再启用仓库与新的 `macOS DMG Release`。不要提交用户工作区已有的 workflow 注释修改。检查新入口 active、旧入口 disabled，并确认作业运行在 GitHub-hosted `ubuntu-24.04`。

## 每次发行

1. 确认默认分支已包含审查后的提交，工作区/远端来源一致；检查目标版本的 tag/Release 是否占用。
2. 在 Actions 的 `macOS DMG Release` 手动输入不带 `v` 的正式 `0.1.x` 版本；新尝试保持 `resume=false`、`promote=false`，`candidate_tag` 留空。`sha` 可选：留空等于本次 dispatch 的 main tip；非空必须是本次 dispatch 提交历史中的完整 40 位十六进制 commit（即其祖先），选旧提交时其后改动不进入本次发版。release helpers 仍从 dispatch 提交运行，候选标签与 Xcode Cloud 构建使用选中的提交。入口拒绝测试版后缀、其它版本系列、build metadata 和任意 shell 内容。候选标签为 `sluice-candidate/<version>/<完整SHA>-<Actions run id>-<run attempt>`（`完整SHA` 为选中的提交）；GUI/Core、manifest 和 plist marketing version 保持目标正式版本，bundle build 使用 Cloud build number。
3. 编排先检查该工作流没有活动 Cloud 构建，再创建绑定候选标签的私有草稿并手动启动一次 Cloud 构建；此时不创建正式 `v0.1.x`。Cloud 使用固定工具链构建归档，不执行回归套件；发行 hook 只接受候选引用，要求同一干净提交的归档来源证明，再接触 P12。回归测试由维护者在独立环境针对相同提交另行发起，不随 Cloud 构建或 GitHub 事件自动开始；nightly 已关闭 schedule，需要 Linux race 证据时由维护者手动 dispatch `nightly.yml`，候选不是当前 main tip 时要显式指定该 SHA；候选草稿标记为试用。
4. Cloud 执行嵌套代码→App 签名、App 公证/staple、DMG 签名与公证/staple，校验 Team、时间戳、hardened runtime、Gatekeeper、只读挂载中的 App/Core 与正常退出。卸载和私有材料清理成功后，才计算最终字节 hash、上传 DMG/sidecar，最后上传 manifest。Linux 下载附件重新核对来源/run/hash；总预算 120 分钟。
5. 编排等待整个 Cloud run 为 `SUCCEEDED`，再下载并核对来源/run/hash，保留候选草稿，并由 `release` job 输出本次候选标签及验证指纹。指纹绑定草稿/Release id、Cloud run id 和三个资产的 id、大小与字节 SHA-256 的规范化摘要；`auto-promote` 只接受与之完全一致的重建结果。保存 Actions URL、Cloud URL/run、candidate tag、commit、bundle build、DMG hash 和全部门槛状态。
6. 同一 workflow run 的 `auto-promote` job 以原 `candidate_tag` 和验证指纹恢复同一草稿，再次核对原 Cloud 完整成功、默认分支祖先、同一草稿的三项资产及其指纹完全匹配，然后等待同一 SHA 的 macOS 独立回归成功状态和同一 SHA 最新一条由 `github-actions[bot]` 发布、可追溯到本仓库 `nightly.yml` 运行的 `ci/linux-race` 成功状态。后两项都缺失或为 `pending` 时按上限等待；出现 `failure`、`error`、其他创建者或无法核实的证据时立即失败、不发布；两项门禁通过后，再按同一指纹复核最后一次预写附件并确认门禁仍为当前记录，才创建正式 `v0.1.x`，把原草稿关联到正式标签并公开为 Latest；不重建、不重新上传、不覆盖资产。发布后再下载核对一次相同的资产字节。带更新包的候选（manifest v2）在这两次核对中都会重新校验更新包签名：公钥取自候选提交的 `apps/gui/src-tauri/resources/updater-public-key.txt`，受信注释必须是本版本和本文件名，签名校验只用 Python 标准库（`scripts/release/minisign.py`），因此 Linux 发布机不需要固定的 macOS 工具链；App 自己的原生校验器已在 Cloud 打包时对同一份字节验过。`auto-promote` 的 Python 总预算为 330 分钟（job 上限 350 分钟），Cloud 复核、附件核对和门禁等待共用该预算，因此 Linux race 的 5 小时等待仍有余量；门禁在 Cloud 前后就绪都走同一条路径，先就绪则直接晋升，后就绪则在等待窗口内晋升。

晋升不需要先做全新安装或升级验收；需要自用时可按上文安装与升级步骤执行。三项一旦全部成功即自动晋升，不再等待额外的人工验收确认；任一门槛失败或等待超时后，工作流报告失败项并保留候选草稿，不自动创建新候选，也不自动重派 nightly 或回归，修正后由维护者手动发起新的候选或显式重跑对应门槛。

试用 manifest 的 `checks.unit_regression` 为 `false`，`regression` 明确标记回归在 Cloud 外执行；这不是测试通过的声明。Core 接受严格匹配的 `not_run / external / gates:[]` 构建标记，但仍核对签名、Team、来源、代码与二进制摘要。独立环境必须保存本文所列回归的证据，核对候选提交及工作区后，才可由 `bigtomcat6` 账户为该 commit 创建 `modelrouter/release-regression/v1` 的 GitHub commit status `success`。同一提交已通过的检查不重复；若验证后只做了局部修复，人工审查差异、补跑受影响的检查，并记录基线 SHA、原结果、目标 SHA 和补充结果，未受影响的结果可继续复用。新入口只自动复用同一提交，跨提交的复用必须有上述明确依据，不能伪称所有测试都在目标 SHA 重新执行。测试未完成、失败或身份无法核实时不得创建成功状态；如重跑，应先将同一 context 标记为 pending，失败时标记 failure。正式晋升会拒绝缺失、失败、其他账户或其他 commit 的证明。历史上 Cloud 已完成回归的候选继续按原证明验证。

同一提交还必须具备最新一条 `ci/linux-race` 状态为 `success`、创建者为 `github-actions[bot]`，且可追溯到本仓库的 Actions 运行：状态的目标 URL 必须正好是 `https://github.com/<owner>/<repo>/actions/runs/<id>`；晋升只提取其中的数字 run id，再通过同一仓库的 Actions API 核对 workflow 为 `.github/workflows/nightly.yml`（可带 `@refs/heads/main` 后缀）、`head_branch` 为 `main`、事件为 `schedule` 或 `workflow_dispatch`（`schedule` 仅用于识别历史状态；当前 workflow 已无 schedule，新证据一律由手动 dispatch 产生）。运行的 `head_sha` 必须等于候选提交；若不同，则只接受候选提交为 `head_sha` 祖先的单向比较（`candidate...head` 为 `ahead`，且比较的 base 与 merge base 都是候选提交）。核对运行后、第一次写入前会立即重新读取同一 SHA 的最新状态；只有仍是刚核实的同一条记录才继续，期间出现的更新状态（即使也是成功）都拒绝，不回退到旧成功。缺失、非成功、被较旧成功记录掩盖的失败、其他创建者、非规范或指向其它仓库/对象的 URL、无法读取的运行，以及其它仓库、分支、事件的运行，都会拒绝晋升并输出重跑命令；任何无法核实的结果同样拒绝。状态在运行尚未结束时即可发布，因此以状态本身为准，不要求该次运行已结束或结论为 `success`。macOS 回归门槛已不运行 Go race，race 覆盖由 Linux CI 对应同一提交的状态承担。不得手工补造成功状态。查最近成功 nightly 可执行 `gh run list --workflow nightly.yml --branch main --status success --limit 1 --json headSha,event`：当前手动 dispatch 的运行以 resolve 步骤日志中的 `Selected <sha>` 为准，`headSha` 只是本次 main 事件提交；历史 `schedule` 运行的 `headSha` 才是实际检查的提交（需要 run ID 时在 `--json` 中加入 `databaseId`）；需要发旧提交时，可用这里查到的实际检查提交作为新尝试的 `sha`。候选提交已有最新成功状态时晋升直接复用，不需要为发版另派 nightly；需要重跑时执行 `gh workflow run nightly.yml --ref main -f sha=<commit>`；晋升拒绝时也会打印同一命令。在取得来源、运行元数据与 SHA 都满足要求的成功状态前，不能给出端到端计时结论。记录耗时时，从 `race` job 日志读取 `go-race-internal` 和 `go-race-integration` 各自的耗时，并用 GitHub 记录的该 job 开始和完成时间（`started_at`、`completed_at`）计算总时长，不累加 step 耗时。`resolve` 只用于确认 SHA，不是测试阶段。本次迁移只在新的公开仓库用 GitHub-hosted runner 运行 race 并计时，不在旧私有仓重跑。

整个 workflow 的 Re-run all jobs（`GITHUB_RUN_ATTEMPT` 大于 1）会在创建草稿或 Cloud 构建前被拒绝为 `new_candidate_rerun_refused`，不会生成第二个候选。受支持的恢复是手动 resume/promote：Cloud 已完成时先 dispatch `resume=true`、`promote=false` 核对原候选，门禁就绪后再 `resume=true`、`promote=true` 晋升同一候选；只重跑失败的 job（不重跑 `release` job）可继续原 `auto-promote`，其构建指纹仍来自原 run。

如果自动晋升失败、被取消，或 Linux 编排中断而同一草稿已绑定 Cloud run，也可手动恢复：在默认分支选择 `resume=true`、`promote=false` 并填写原 `candidate_tag`，先核对原候选与原附件；门禁就绪后再选择 `resume=true`、`promote=true` 晋升同一候选。`sha` 必须留空，提交取自 draft journal，门禁不变。该模式只读取既有草稿、候选标签及 journal，要求产物源码仍在默认分支历史上，并继续核对原 run/附件；不会创建 tag、草稿或 Cloud 构建，也不重写已绑定 journal。缺失绑定、已发布 Release、移动后的标签、分叉源码、失败/取消的 Cloud 或不完整附件仍然失败。历史的正式标签草稿可留空 `candidate_tag` 进行只读恢复，但不能用新入口重建或晋升。当前 helper checkout（dispatch 提交）与产物历史源码（journal 选中的提交）分别记录。若原 workflow run 的 `auto-promote` 仍在等待，手动 dispatch 会被同名 concurrency 排队；需要提前恢复时先取消该 run，Cloud 已完成，候选草稿和附件不会回滚。取消 workflow 不等于取消 Cloud；两边状态分别核对。

晋升请求响应不明确时，先读回同一 Release 核对公开状态、正式标签和资产；不会第二次发布。如果公开后进程中断或最终下载检查失败，候选恢复入口会拒绝已发布 Release，应只读核验既有正式 Release 和原资产，不能重新晋升或改写已发布内容。

GitHub journal 更新显式保留已核验的 tag、source 和 draft 状态，并检查返回的 journal 与请求一致。附件上传使用二进制请求体及 `application/octet-stream`，同时以 `Accept: application/vnd.github+json` 请求上传结果；下载资产才使用二进制响应类型。见 [GitHub 资产 API](https://docs.github.com/en/rest/releases/assets#upload-a-release-asset)。

取消 Actions 不代表 Cloud 已取消；分别核对两边状态。创建响应未知时按持久草稿 journal 对账，不盲目再发启动请求。同一候选已有附件不得覆盖；部分上传或失败候选保留用于定位。确认原 Cloud 终态后，新尝试使用新的候选引用，继续使用同一未发布 marketing version；无需消耗下一个正式版本。不能移动正式 tag 或更新已发布 Release 附件来掩盖来源冲突；不清理历史失败标签或草稿。

### 等待与自动继续

执行发行的会话等外部结果时不结束本轮，也不等人回来说"继续"：每个等待点用后台 shell 蹲守，等待期间先做不依赖它的事（Cloud 候选、Linux race 和 macOS 回归可同时进行），结果出来后自行判断并继续下一步。macOS 回归由维护者在独立环境手动运行，Linux race 由维护者按需手动 dispatch `nightly.yml` 产生（schedule 已关闭）；两者任一成功都会由同一 workflow run 的 `auto-promote` job 自动读取，三项到齐后自动晋升，不需要第二次 dispatch。所在环境不会因后台命令结束而唤醒会话时，用前台命令分段等待，直到后台命令退出。

| 等待点 | 蹲守方式 | 上限 | 结束后 |
| --- | --- | --- | --- |
| `macOS DMG Release` run（新尝试或恢复） | 触发前记下 UTC 时间，用 `gh run list --workflow release-macos.yml --event workflow_dispatch --limit 5 --json databaseId,createdAt` 取在此之后创建的 run，不复用旧 run；再运行 `gh run watch <id> --exit-status --interval 30` | 新尝试 8 小时（候选 job 130 分钟 + 自动晋升 job 350 分钟）；手动恢复 30 分钟 | 成功：确认正式 Release 和原资产，汇报；失败：读日志并汇报原因（含 `release_proof_mismatch` / `promotion_gate_failed` / `promotion_gates_wait` / `release_deadline_exceeded`） |
| 同一 SHA 的 `ci/linux-race` | 每 60 秒运行 `gh api repos/{owner}/{repo}/commits/<sha>/statuses --jq 'map(select(.context=="ci/linux-race"))[0].state'`，直到 `success`、`failure` 或 `error` | 5 小时（含 hosted runner 排队） | `success`：自动晋升 job 会核验；其它结果：汇报并等待人工处理 |
| 同一 SHA 的 macOS 独立回归 | 后台运行回归入口（使用 Tart 时为驱动 guest 的命令），等它退出 | 90 分钟 | 通过：由主机加 `--record-status` 记录受信任状态；失败：汇报失败的门槛 |

- 等 `ci/linux-race` 状态本身，不等 nightly run 结束：race 结束即写状态，之后的 report job 可能还要排队等 hosted runner。
- Cloud 候选、macOS 回归和 Linux race 三项成功后无需用户验收确认：`auto-promote` job 自动按原 `candidate_tag` 和 `resume=true`、`promote=true` 晋升；全新安装与升级仅供自用自查，不是晋升条件。
- 缺少或 `pending` 的门禁状态会在自动晋升 job 的总预算内重试；`failure`、`error`、其他创建者或无法核实的证据立即失败并保留候选。任一门槛失败或超过上限时报告后停下；不自动创建新候选，也不自动重派回归或 nightly（nightly 自身会对丢失 runner 重试一次）。
- 完整 Re-run all jobs 会被拒绝为 `new_candidate_rerun_refused`，不产生第二个候选；需要恢复时按上文手动 resume/promote，或只重跑失败的 job。自动晋升还会比对 `release` job 输出的验证指纹，重建的草稿/run/资产 id/字节不一致时拒绝发布。
- 需要提前手动恢复时，先取消仍在等待的 run 以释放 concurrency，再按上文恢复步骤 dispatch；不会回滚已完成的 Cloud 候选或附件。

## 验证与恢复部署

本地回归命令为 Python `python3 -m unittest discover -s scripts/release/tests -v`、Rust `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml`；GUI 在 `apps/gui` 执行 `bun x vue-tsc --noEmit`、`bun x vitest run --maxWorkers=1 --testTimeout=20000`、`bun run build`；根目录执行 `GOENV=off GOFLAGS=-mod=readonly go run ./scripts/verify fast|integration|platform`，每个模式分别运行；这两个变量避免用户 Go 环境配置意外启用 race，也可只使用已固定的 Python 回归入口。使用工具链清单中的版本及显式根 `ROUTER_BUN`，发行工具支持 Xcode 系统 Python 3.9。构建还固定 Node `24.6.0`（官方 ARM64 归档与 SHA-256），供 `vue-tsc` 等带 Node shebang 的 CLI 使用；依赖安装始终使用上述 Bun，Node 不会进入发行 App。

### 本地结果复用（试用）

Cloud 只构建、签名、公证和运行发行包最小 smoke；不重复本地单元或集成测试。macOS 回归门槛为 `gui-types`、`gui-build`、`rust-tests`、`gui-tests`、`release-python`、`go-fast`、`go-integration`、`go-platform`，不包含 race。历史归档内嵌的 `passed` 证明仍按原九项（含 `go-race`）校验，仅用于旧归档完整性兼容，不是当前执行清单。
本地使用真实登录账号 HOME 下的短路径，例如：

```sh
# 按 UID 查询账号记录，路径含空格时也不会被截断。
real_home="$(/usr/bin/python3 -c 'import os, pwd; print(pwd.getpwuid(os.getuid()).pw_dir)')" || exit 1
[ -n "$real_home" ] || exit 1
work="$real_home/mr-work"
umask 077
mkdir -p -m 700 "$work"
python3 -m scripts.release.regression --work "$work"
```

仍优先在 Tart 的隔离 macOS ARM64 环境执行。`$work` 必须在源码外，为当前账号独占的
持久目录，入口会拒绝不属于当前 euid 或带 group/world 权限的目录；路径上也不能有
符号链接或 group/world 可写的祖先，更新器夹具会拒绝这类父目录（`/private/tmp` 是
1777，不能使用）。work 路径要短，以满足 Unix socket 的 104 字节上限。入口启动后只把
测试子进程的 HOME/TMPDIR 指向 `$work/home`、`$work/tmp`，不会改变上面已由 shell
展开的真实 HOME。Tart 的 work、临时目录和工具缓存必须位于 VM 本地磁盘，不能放在共享
artifacts 挂载中；`--tools-dir` 可以复用独立的 VM 本地工具缓存，不必位于 `$work` 下；
它不在 work/更新器父目录检查范围内，但仍应只由当前账号持有。检查结束后再复制证据、
日志及所需缓存到 artifacts，
下一次继续时先恢复到本地 work；依赖 Git 历史的夹具必须保留 Git 元数据。
离线工具输入应先移出源码；入口要求整个 Git 工作区干净，包括未跟踪的源码文件。
并发任务各自使用独立的 `--work` 目录和锁；中断只终止本任务启动的子进程组并释放本任务
的锁，不会清理其他任务的目录或进程。

每项成功后立即保存日志摘要及对应提交、工具链、系统、运行器和命令身份。再次执行
同一入口会复用同一提交内匹配的成功项，只补跑缺失或失败项。可用 `--gate` 指定补跑
上述 macOS 门槛之一，`--rerun` 强制重新验证所选项。独立 gate 失败不阻止收集其他 gate
的结果，最终汇总并非零退出；源码或工具环境改变、日志损坏及未完成结果均不能复用。
部分成功只记录 `partial`，不会被当成完整回归通过；强制重跑失败会撤销旧的成功记录。
不得根据历史终端输出手工补造成功记录；结果复用面向同一提交，不自动推断跨提交的测试
覆盖。

在已有 GitHub 登录的验证环境中，完整本地结果通过后可加 `--record-status`，自动记录
同一提交的回归状态，供现有晋升入口读取。它只记录验证状态，不创建发布；状态上传
失败不等于发布成功。本地通过且状态已记录后，恢复候选或正式晋升都不再跑完整回归，
直接复用同一候选包。此功能不启用新的 hosted workflow，也不创建发布；晋升使用同一 workflow run 的自动路径，手动 resume/promote 仍作为恢复入口。
Tart guest 不接收个人 GitHub 凭据；使用 Tart 时，由主机核对取回的结果并按原有方式记录状态。`--record-status` 只写 `modelrouter/release-regression/v1`，不会写入 `ci/linux-race`，因此本地记录不能替代 Linux race 证明。

独立回归保持原测试覆盖：Rust 加 `-- --test-threads=1`，Go 门槛沿用环境默认并行度，不额外设置 `GOMAXPROCS`。原始测试与 10,000 条容量保持；生产快照读取上限为 1s（SQLite busy timeout 仍为 500ms）。

升级 fixture 只使用标记过的合成数据库副本，按 v0.1.18 冻结的 001—006 SQL 及校验和创建 schema 006，验证候选 Core 迁移到 015、全部原有记录列、设置字节/custom/auto 保留及中文移动路径。新增诊断列不被误判为历史记录变化，原 fixture 的字节保持不变；迁移阶段中断回滚由 Go Store 测试覆盖。它不运行原生 GUI，不等同于实际安装或升级；不对真实用户数据运行它。

构建阶段只对刚构建的 Core 执行正常 `supervise describe`，在 App 外壳签名前写入
`core-runtime-contract.json` 和冻结的 `core-runtime-description.json`。前者严格匹配
Go 的 AppRuntimeContract；后者保留签名前描述，里面的 raw digest 不是最终签名文件
digest。归档/签名前后检查静态 Go 构建事实、实际代码摘要、架构和资源一致性。
Go 在 `-trimpath=true` 时可省略 `-ldflags`；此时不能声称静态观察到 linker
version/commit，身份继续由实际 build describe、冻结资源、代码摘要和签名检查
验证。未满足该 trimpath 条件的缺失字段仍拒绝；存在的 linker 身份仍精确匹配。不执行
待检查包内 Core；签名 Team 继续由既有签名检查负责，已签 App 不注入资源。fixture
tag、verifier、debug probe 或不匹配/缺失资源拒绝正式打包。Stage 从最终复制的签名文件
计算 raw digest/build ID，不能用代码摘要代替。

没有真实历史 A/B 兼容证据时配对固定为空。Stage 的 `auto_eligible` 表示正式来源，
它本身不能证明可预约；真正兼容性检查还要求目标配对匹配实际来源 build ID。
同源 fixture、布尔值或虚构提交不能补齐正式配对。`smoke_live_core_upgrade` 已接入
canonical 私有 debug/tag 流程：独立根中实际 A→B→A 数据读取通过并完成清理后，
在新根中运行 GUI 退出、私有 App 替换、重连和 manager 切换。它只接受同源不同版本
的 CGO1 fixture 产物及显式合成 seed；缺少输入在副作用前返回具体 NOT_RUN，运行失败
返回 FAILED。资源格式与调用命令见[私有原生入口](../scripts/release/NATIVE_UPGRADE.md)。
旧 `smoke_upgrade` 的锁检查与正常停止前提保留。入口源码已实现，当前未执行这条原生
流程；不能据此宣称真实覆盖/切换、正式签名配对、签名/公证或系统登录验收通过。

部署回滚按首次配置快照恢复本仓库 Actions 权限/workflow 状态；本仓库不再新增或依赖 runner profile。旧专用 runner 上的本项目服务只在旧仓库完成归档后停止；停止旧 loop 不证明槽为空，继续只读检查占槽容器和错误。不强制终止其它任务。停用本项目 Cloud workflow/撤回专用上传凭证需按实际资源记录执行；不删除其它项目资源、不回滚已发布字节、不删除失败现场。

参考：[Xcode Cloud 设置](https://developer.apple.com/documentation/xcode/setting-up-your-project-to-use-xcode-cloud)、[Cloud 环境变量](https://developer.apple.com/documentation/xcode/environment-variable-reference)、[自定义公证流程](https://developer.apple.com/documentation/security/customizing-the-notarization-workflow)。

### Privacy-container release regression fixtures

The upgrade Python tests build `scripts/release/tests/testhost`, which calls the
production CLI composition through `RunWithPrivacyContainer` with a synthetic
private HOME capability. This fixture is never bundled and does not establish
shipping executable acceptance. The signed mounted DMG smoke first runs the
shipped Core's production `supervise bootstrap --source-app` against the mounted
App with an exclusive private HOME/runtime. It binds the prepared candidate's
layout, source version/commit, signed binary hash and manifest before executing
that private copy. New manifests require `checks.core_prepared=true`; direct
bundled execution alone cannot satisfy package acceptance. Configuration and
state use an exclusive `release-smoke-*` directory
below the OS account's `Library/Application Support/Sluice`. It validates
ancestors and private application-directory permissions, keeps a separate private
HOME for instance state, and removes only its owned temporary directory.

`scripts/smoke/package-smoke.sh` uses the same account container for its privacy
state and stays `SMOKE_NOT_RUN` (exit 77) unless the run is demonstrably
disposable. The marker is only an opt-in record, never evidence: before every
write the embedded guard re-checks the live source. It accepts a one-time Tart
guest (`TART_CI=1` plus read-only `kern.hv_vmm_present=1` evidence) with a
task-minted `ROUTER_SMOKE_SOURCE_IDENTITY`, or a controlled workflow whose
`RUNNER_ENVIRONMENT` is exactly `github-hosted` with `GITHUB_ACTIONS=true` and a
`RUNNER_OS` matching the actual macOS/Linux host. A developer's own Mac, a
self-hosted runner and any persistent real account are refused before the
account container is touched.

A github-hosted workflow must therefore run
`scripts/smoke/package-smoke.sh --preflight-optin` once and export
`ROUTER_SMOKE_PRIVACY_VM_OPTIN=1` with the same identity to every later smoke
step. (The old `release.yml` did this; no workflow runs the smoke today, and
`TestWorkflowsPreparePrivacyOptInBeforeUnixSmoke` checks any workflow that adds
it.)
That preflight creates the application directory as mode 0700 and a mode 0600
`.package-smoke-vm-optin.json` bound to the source, guest, actual account and
home; it shares the same embedded helper as the smoke and refuses an existing
container that is not exactly private, an existing marker, or a source that is
not disposable. For a later real archive smoke inside a one-time Tart guest,
run the preflight in the guest first and then the archive:

```sh
export ROUTER_SMOKE_PRIVACY_VM_OPTIN=1
export ROUTER_SMOKE_SOURCE_IDENTITY="tart-guest:<task>-<sha>-<attempt>"
scripts/smoke/package-smoke.sh --preflight-optin
scripts/smoke/package-smoke.sh <archive.tar.gz> <expected-version>
```

The helper never uses `$HOME` for this container, never modifies an existing
container, and removes only its own unique child.

The v0.1.17 signed package exposed a gap in the earlier direct-Core smoke:
`Contents/CodeResources` had mode `0664`, which passed signature/notarization
checks but was correctly refused by production staging. After stapling, the
release hook now removes group/world write permission from that regular ticket
through a nofollow descriptor, then validates the ticket again. Go source
permission and provenance checks remain unchanged. Manager-reported preparation
failures retain the fixed staging code instead of reducing it to `protocol`. This smoke
proves preparation and execution of the prepared Core; it does not claim visible
GUI interaction or a real-user installation/upgrade.
