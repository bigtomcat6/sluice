# macOS 26+ ARM64 DMG 发布设计

- 日期：2026-10-25（Australia/Sydney）
- 状态：用户已确认总体方案与本书面设计；[实施计划](../plans/2026-10-25-macos-arm64-dmg-release.md) 待审阅和选择执行方式，尚未开始产品实现。
- 源码基线：`main`，`e44edbb039cca2a7717a750522496e7219c9e621`。
- 目标仓库：本仓库；发布前的可见性由用户决定。
- 总体分工：轻量 Linux 编排环境做检查与编排，Xcode Cloud 构建、测试、签名、公证和打包，GitHub Releases 保存 DMG。

## 1. 用户目标与交付范围

用户希望在 macOS 26 及以上的 Apple Silicon Mac 上下载并安装 ModelRouter，也能下载新版 DMG 手动更新。首版交付 `ModelRouter.app`，内置同版 Go Core；使用者不需要安装 Go、Rust、Bun、Node 或另一个 `router` 二进制。

日常流程：在 GitHub Actions 手动输入版本号，启动一次发布构建；完成后下载草稿 Release 中的 DMG。首次安装将 App 拖入 Applications；更新时先退出 App 并停止 Core，再替换旧 App。配置、账号、令牌和历史数据保存在 App 外。

首次成功构建、干净安装和旧版本升级通过后，用户可将该草稿标记为 prerelease 或正式发布。首版工作流只产出草稿，不自动发布。私有仓库的 Release 下载仍需要有仓库访问权限的 GitHub 身份，不改变源码仓库可见性。

本次不包含自动更新服务、Tauri updater、Mac App Store/TestFlight 分发、Intel/Linux/Windows GUI 包，也不把当前使用旧 Control API 的 TUI 加入 DMG。不改提供商请求、路由策略或数据库 schema。

## 2. 当前证据与外部前提

以下为本会话只读检查结果，不代替实施时的重新核验：

| 项目 | 已观察到的状态 | 对设计的影响 |
| --- | --- | --- |
| 轻量编排环境 | Linux x86_64，资源有限 | 只做轻量编排；编译和完整测试放到 macOS |
| GitHub | 发布前 Actions 未启用，仓库级 secret/variable 未配置 | 上线前需要有序配置凭证和工作流，再启用 Actions |
| GUI | Tauri/Vue/Rust；只打包 `.app`；版本 `0.0.0`；最低系统 `14.0` | 新增独立发行配置、统一版本、最低系统和 DMG 产物 |
| Core | GUI 默认查找 `~/.local/bin/router`；已有 `router init` 创建私有 schema-4 配置与独立令牌 | 把 Core 放入 App；首次启动复用已有初始化语义 |
| Xcode | 当前机器有 Xcode 27.1 和 `notarytool`；未发现项目已有 `.xcodeproj` | 新增固定 Xcode 工程与共享 Scheme，先证明实际归档可用 |
| 签名身份 | 沙箱内查询曾返回 0；完整钥匙串查询确认有 1 个有效 Developer ID Application 身份，其 SHA-1 与 Apple API 公共证书完全一致 | 已匹配本机签名身份与 API 所属团队；尚未导出私钥或配置 Cloud 签名 |
| Apple 账号 | 用户确认有付费 Developer Program 会员，本项目尚未配置 Xcode Cloud | 需要一次性关联团队、App 记录和 GitHub 源码权限 |
| Apple API | 对应 `.p8` 已找到；Apps、Cloud products、Bundle IDs、Developer ID certificates 的只读 API 请求均返回 HTTP 200 | 已验证这些读取权限；尚未创建 App、标识、Cloud 产品或构建 |
| ModelRouter 的 Apple 记录 | `local.modelrouter.gui` 的 App 与 Bundle ID 查询均为空，Cloud 产品列表中没有 ModelRouter | 首次接入需要建立本项目记录，复用检查仍在写操作前重做 |
| Apple 证书记录 | API 返回 1 张 Developer ID Application 证书，到期时间为 `2027-02-01T22:12:15Z`，证书 Team 与本机身份一致 | 本机匹配身份已确认；Cloud 持有匹配私钥、实际签名和公证仍需分别验收 |

用户提供的 API 标识在部署时填入配置变量；私钥只通过受保护的密钥配置引用。本文及 Git 提交不包含真实私钥、JWT、`.p12` 内容或口令。

Issuer ID、Key ID、Developer Team ID 是不同的标识，禁止互相替代或推导。App Store Connect `.p8` 是 API/公证认证材料，不能替代给 Mach-O 签名所需的 Developer ID Application 证书及其私钥。

## 3. 架构与信任边界

```mermaid
flowchart LR
    A[手动选择版本与源码提交] --> B[发布编排校验并创建草稿]
    B --> C[Xcode Cloud 原生 App 归档]
    C --> D[Developer ID 签名与公证]
    D --> E[DMG 验证并上传草稿]
    E --> F[发布编排核对构建与产物]
    F --> G[用户安装与升级验收]
    G --> H[用户发布 Release]
```

新工作流为 `.github/workflows/release-macos.yml`，只接受 `workflow_dispatch`。发布版本必须是没有构建元数据的严格 SemVer：`MAJOR.MINOR.PATCH` 或 `MAJOR.MINOR.PATCH-prerelease`；拒绝 `0.0.0`、空值、换行、路径分隔符和 shell 元字符。版本经解析后通过环境变量或结构化参数传递，不直接插入 shell 源码。

源码固定为执行发布工作流的提交；仅允许从受信任的默认分支运行该入口。校验通过后建立 `v<version>` 标签。标签已存在时必须指向同一提交，禁止移动、删除或覆盖。草稿 Release、Git 标签、Xcode Cloud `CI_COMMIT`、Core buildinfo、App build info、最终 manifest 必须指向同一提交。

Cloud 工作流只允许手动选择发布标签，不配置 push、PR 或定时构建，也不额外设置标签自动触发；这样一次 Actions 调度只对应一次 Cloud 构建。发布编排通过 App Store Connect API 选择该标签对应的 Git reference，启动指定 Cloud workflow，并记录返回的 build run ID。

API 创建构建请求如果结果未知，先查询并对账，不盲目重发。查询返回 401/403、标签尚未同步、源码不符、Cloud 失败/取消、超时或产物不齐时，保留草稿并使本次 Actions 失败。读取状态可有界退避重试；总编排预算 120 分钟，Cloud workflow 预算 90 分钟。超时不强制取消其它任务，也不把运行中的构建当成成功。

同一版本并发发布必须串行。Cloud 上传产物不会直接发布 Release；发布编排必须等待匹配的 Cloud run 最终成功，再校验 Release 附件。首次发行由用户完成安装/升级验收后，在 GitHub 界面发布草稿。

## 4. Xcode Cloud 接入和实际 App 归档

新增固定工程 `apps/gui/macos/ModelRouter.xcodeproj` 与共享 Scheme `ModelRouter`，包含一个真正的 macOS Application target。它的最终产品就是 Tauri 的 ModelRouter，不交付占位 App，也不把外部构建 target 的 Generic Archive 当作 Mac App Archive。

App target 的构建脚本调用既有 Vue/Rust 构建，生成 ARM64 Tauri App，同时生成同版 Go Core，装入 App，再把完整产品交给 Xcode 归档。Xcode 工程自身必须持续存在于仓库中，不能在 Cloud 启动后动态生成或重写工程。依赖 target 不得作为独立安装产品进入 archive。

第一个实现关卡是在本地隔离构建目录执行共享 Scheme 的 `xcodebuild archive`，证明产物是 macOS App Archive，且 `Products/Applications/ModelRouter.app` 包含真正 GUI、图标、资源和 Core。此关卡可使用临时 ad-hoc 签名验证结构；该证据不能升级为 Developer ID、公证或 Cloud 验收。如果桥接不能达到这一结果，停止后续远端配置，修订设计；不能换成占位工程后继续宣称已完成原生归档。

release 编译目标固定为 Rust `aarch64-apple-darwin`、Go `darwin/arm64`，最低系统 `26.0`。App 的 `LSMinimumSystemVersion`、Mach-O deployment target 和构建配置须相容；使用 macOS 26 或更高 SDK。只生成 ARM64，不引入 Rosetta 依赖。

构建使用提交中的 Go/Bun/Cargo lockfiles。根目录和 GUI 当前声明不同 Bun 版本，必须分别遵守，不能用一个全局 `latest` 替代。工具链下载版本、来源和完整性记录在发行构建清单；依赖安装保持 frozen/locked 语义。安装限定 Cloud 的临时构建环境，不要求 `sudo`。缓存不作为产物来源证明。

Cloud 自定义入口为工程同级 `ci_scripts/ci_post_xcodebuild.sh`；它只在预期的 macOS archive action、正确 workflow、正确标签及 `CI_XCODEBUILD_EXIT_CODE=0` 时进入分发流程。构建脚本和 post 脚本各自准备自己需要的工具和输入，不假设一个自定义 hook 新建的文件会传到另一个 hook。post 脚本所需 helper 放在 `ci_scripts` 内；源码引用按 Apple 的脚本资源规则提供。

post 脚本从本次 `CI_ARCHIVE_PATH` 读取实际 App，验证内容和来源后复制到自己独占的临时目录，再执行下一节的分发签名和 DMG 打包。Cloud 自带的 archive 签名与最终 Developer ID 分发签名分开核验；不依赖 Cloud 的 Notarize post-action 来处理自定义 DMG。

首次 Cloud 关联按 Apple 要求在 Xcode 完成：确认开发团队和 `local.modelrouter.gui` App 记录，授权 GitHub 仓库，创建手动 Archive workflow。已经存在的记录必须复用，禁止为了接入而改 bundle identifier。Cloud 关联、权限和实际归档都通过后，才登记产品/workflow ID 到部署变量。

## 5. 完整 App 与首次启动

App 保持 `CFBundleIdentifier=local.modelrouter.gui` 和既有图标，内置 Core 放在 `Contents/MacOS/router`。GUI 主程序、Core、App 版本信息必须一致。Core 不从网络下载，也不写入全局 `~/.local/bin`。

内置 Core 使用稳定的 `bundled` 选择，在每次启动时按当前 App 位置解析实际路径，不把某次安装的绝对路径固化到设置中。用户手动指定的二进制保留为 `custom` 选择。旧设置中非空的 `router_path` 迁移为 custom，空值或没有设置文件时选择 bundled；保留原有 config/state 路径及 `auto_start_core` 值。损坏的旧设置不能被静默重置。

设置页清楚显示“内置 Core”与“自定义路径”，并能显示实际解析到的内置路径。支持 App 路径中的空格和中文。选择 bundled 后，即使主机存在旧 `~/.local/bin/router`，也使用当前 App 内的同版 Core；开发态可以保留显式的外部 Core 工作流。

干净安装第一次点击“启动 Core”时，在既有操作预留与锁语义下，先调用内置 Core 的 `router init`，再执行 `serve`。仅对默认路径、尚未初始化的新安装自动初始化。部分存在、旧 schema、自定义路径、运行中的外部 Core 或锁冲突都走明确检查/现有管理流程，不能以自动 init 覆盖或接管。

默认 Core 配置和状态继续位于 `~/Library/Application Support/LocalLLMRouter/`；GUI 设置继续使用现有标识对应的 app config 目录。令牌、账号和数据库都不进入 App bundle 或 DMG。第一次安装可以在没有任何提供商账号时启动空配置；首次路由仍由用户连接账号。OpenCode 保持独立可选集成，沿用预览/确认流程。

本节新增的设置选择必须向后兼容既有 JSON，且有独立临时 HOME 测试。实现不对用户真实配置、账号或数据库做开发测试。

## 6. 签名、公证与 DMG

最终分发采用显式 Developer ID Application 签名，使用专用 `.p12` 证书及私钥，在 Cloud 临时 keychain 中导入。证书 Team ID、预期 Developer Team ID 和 App 签名必须相符。临时 keychain 和私钥文件在成功、失败和取消路径都清理；不得输出私钥、口令或 JWT，不使用 shell tracing。

这条分发路径需要 `.p12`，即使 Cloud 已经有用于 native archive 的自动签名。用户提供的 `.p8` 只用于 API/公证认证。缺少 `.p12`、其口令、Team ID、对应权限或有效证书时，签名阶段明确失败，不降级为 ad-hoc 或无签名分发。

签名按内部 Mach-O、嵌套代码、App 外壳的顺序进行，使用 hardened runtime 和安全时间戳。只保留实际需要的 entitlements；发行版不得携带 `get-task-allow`、调试探针或开发 CSP。不能通过一次 `codesign --deep` 掩盖遗漏的嵌套签名；`--deep --strict` 用于最终验证。

固定顺序：

1. 验证 archive App、架构、最低系统、版本和 Core buildinfo；运行本地隔离的包级 smoke。
2. 给 Core、其它实际嵌套代码和 App 签名；验证 identity、Team ID、hardened runtime、时间戳和严格签名。
3. 将 App 提交公证，要求返回明确的 `Accepted`，随后 staple 并验证 App ticket。
4. 创建只含 App 和 Applications 快捷方式的 DMG，再使用同一 Developer ID identity 签名。
5. 提交最终 DMG 公证，要求明确 `Accepted`，staple 并验证 ticket。
6. 只读挂载最终 DMG，验证挂载后的 App/Core 签名、版本和隔离 smoke，完成 App 与 DMG 的 Gatekeeper 检查；卸载后计算最终 SHA-256。

公证结果未知或失败时保留 submission ID 与脱敏诊断，不重新签名后复用旧 ticket，也不把上传成功当成 Accepted。最终 staple 后不再改 DMG/App 的内容。清理只涉及本次独占目录、挂载点及临时 keychain；无法清理要报告，不强制卸载未知挂载点。

产物命名：`ModelRouter-<version>-macos-arm64.dmg`、同名 `.sha256`、`release-manifest.json`。App 内基本 build info 记录版本、源码提交和工具链；外部 manifest 另外记录最终 DMG hash、Cloud run ID、签名 Team ID、公证 submission ID 与通过的验证项，避免把 DMG 自身 hash 嵌回 DMG 造成循环。

## 7. Actions 上线

发布前配置仓库 Actions 变量/secret，并只启用新发布入口；凭证值不写入仓库，具体配置名见 §8。启用前快照仓库权限和既有工作流启用状态，回滚时恢复此前状态。

## 8. 凭证和配置归属

| 配置 | 使用位置 | 语义 |
| --- | --- | --- |
| `ASC_ISSUER_ID`、`ASC_KEY_ID` | Actions 与 Cloud 配置变量 | 用户提供的 API 标识；不是签名 Team ID |
| `ASC_PRIVATE_KEY_P8` | Actions 与 Cloud secret | 对应 `.p8` 的受保护值；只在临时私有文件/进程内使用 |
| `APPLE_DEVELOPER_TEAM_ID` | Cloud 配置变量、验证器 | 经 Apple 团队/证书核验的签名团队 |
| `APPLE_CERTIFICATE_P12_BASE64`、`APPLE_CERTIFICATE_PASSWORD` | Cloud secret | Developer ID Application 证书与私钥、导入口令 |
| `APPLE_SIGNING_IDENTITY` | Cloud 配置变量 | 经证书核验的 Developer ID Application identity |
| `XCODE_CLOUD_PRODUCT_ID`、`XCODE_CLOUD_WORKFLOW_ID` | Actions 配置变量 | 首次关联成功后读取并核验的实际资源 ID |
| `RELEASE_UPLOAD_TOKEN` | Cloud secret | 仅对目标仓库有 contents 写权限，用于草稿附件上传 |
| Actions `GITHUB_TOKEN` | Actions job | 最小化 job 权限，用于本仓库草稿、标签和附件核验 |

仓库不保存任何真实密钥文件、证书、token 或本机 Downloads 路径。实施时加入针对 `.p8`、`.p12`、临时 keychain 和本地签名配置的忽略/泄漏检查。Cloud secret 限制编辑与读取权限，只向受信任发布 workflow 提供，不提供给 PR 或任意分支。

上传附件不使用无条件覆盖。若同名草稿/标签/附件已经存在，先核对 source、run ID 和最终 hash；完全匹配可识别为已完成步骤，不匹配则失败并保留现场。已发布 Release 不允许由重跑更新附件。重跑也不自动删除失败构建的草稿、标签或附件。

## 9. 安装、升级与验收

升级先停止 Core，正常退出 App，并确认不再有从旧 App bundle 运行的 GUI/Core，再替换 App。App 启动时若仍连接其它 Core，沿用身份验证、接管确认和停止语义，不自动替换外部进程。

本次不改变 Core 数据 schema，也不承诺任意历史/未来版本间都能降级。用户升级说明包括备份旧 App 与私有数据、退出顺序和恢复限制。未来如果升级包含数据迁移，必须单独证明兼容性与备份恢复，不能仅回退 App 就宣称恢复成功。

必须分别记录以下证据，任一未运行项保持 `NOT_RUN`：

| 验收 | 通过条件 |
| --- | --- |
| 本地工程归档 | 固定工程和共享 Scheme 产出真正 Mac App Archive，GUI/Core/资源齐全 |
| 自动化回归 | 受影响 Rust、GUI 与 Core 初始化/迁移测试通过；既有 fast/integration/race 及适用 macOS platform 检查通过 |
| 编排异常 | 错误版本、不同提交的旧标签、重复启动、API 结果未知、401/403、Cloud 失败/超时、缺附件、hash/source/run ID 不符均禁止通过 |
| 签名异常 | 缺证书、错误 Team、过期身份、嵌套签名坏、无时间戳、非 Accepted 公证、无效 ticket 均禁止上传成功标记 |
| 最终包 smoke | 对最终挂载字节验证 ARM64、最低系统、版本、Core 启停/本地控制 API；使用独占临时 HOME、状态和 loopback，不访问真实提供商 |
| 干净机器安装 | 实际 macOS 26 Apple Silicon 环境，通过浏览器下载到带 quarantine 的 DMG，拖拽安装，正常通过 Gatekeeper，GUI 可见且内置 Core 可启动；不安装开发工具 |
| 手动升级 | 旧设置、账号及合成历史记录保留，bundled 路径随 App 替换/移动更新，自定义 Core 路径不丢失；既有自动启动选择保留 |
| Cloud 闭环 | 实际 Cloud run 成功、最终 manifest 与该 run/source/hash 一致，草稿附件下载后 hash 一致 |
| 发布结果 | 用户验收后发布草稿；目标 Mac 可从有权限的账号下载安装，版本/来源和记录一致 |

CI smoke、静态检查和本地 ad-hoc 归档分别只能证明各自覆盖的范围，不能代替 Cloud 真跑、Developer ID 信任、带 quarantine 的干净机器安装或手动升级。支持目标为 macOS 26+ ARM64，验收记录列出实际测试的 OS build，不承诺所有未来系统版本已经验证。

## 10. 预计改动位置与实施边界

| 范围 | 责任 |
| --- | --- |
| `apps/gui/macos/` | 固定工程、共享 Scheme、发行构建配置与 Cloud hook |
| `scripts/release/` | 版本/来源校验、archive 内容核验、签名、公证、DMG smoke、manifest 与 Cloud API 编排 |
| `apps/gui/src-tauri/` | release 配置、内置 Core 解析、设置兼容和首次启动初始化 |
| GUI settings/transport/tests | bundled/custom 选择与后端类型同步、升级行为验证 |
| `.github/workflows/release-macos.yml` | 单一手动发布入口 |
| `.gitignore` 与发行说明 | 私钥忽略、安装/升级步骤、凭证配置与回滚说明 |
| 发布编排环境的部署记录 | 选定版本、资源、凭证引用、状态/日志和精确回滚 |

实施保留当前工作区已有的三个 workflow 修改、生成权限文件删除及未跟踪 `.agents/`。只提交本次新增/修改的明确范围。真实账号、生产配置、用户数据库均不作为测试 fixture。

书面设计通过后再写实施计划；实施计划需把本地真实归档作为第一个技术关卡，随后安排 App 自包含、分发脚本、编排和受控上线。文档审阅不等于已经创建 Cloud 产品、导入证书、启用 Actions、创建/启动编排环境、推送标签或发布软件。

## 11. 官方依据

- [Setting up your project to use Xcode Cloud](https://developer.apple.com/documentation/xcode/setting-up-your-project-to-use-xcode-cloud)：持续存在的工程、共享 Scheme、归档动作、账号与源码关联要求。
- [Writing custom build scripts](https://developer.apple.com/documentation/xcode/writing-custom-build-scripts)：hook 执行时机、资源位置、无 sudo、临时文件与自定义附件的限制。
- [Environment variable reference](https://developer.apple.com/documentation/xcode/environment-variable-reference)：`CI_COMMIT`、`CI_ARCHIVE_PATH`、`CI_XCODEBUILD_EXIT_CODE`、build run 标识等。
- [Resolving common notarization issues](https://developer.apple.com/documentation/security/resolving-common-notarization-issues)：Application target、Generic Archive 和嵌套依赖要求。
- [Customizing the notarization workflow](https://developer.apple.com/documentation/security/customizing-the-notarization-workflow)：自定义分发容器、公证和 ticket 流程。
- [Start a build](https://developer.apple.com/documentation/appstoreconnectapi/post-v1-cibuildruns) 与 [Git References](https://developer.apple.com/documentation/appstoreconnectapi/git-references)：Cloud API 构建编排与标签身份。
- [Tauri macOS Code Signing](https://v2.tauri.app/distribute/sign/macos/)：Developer ID、CI 证书和 App Store Connect 公证认证。
