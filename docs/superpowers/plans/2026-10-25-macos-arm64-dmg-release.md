# macOS ARM64 DMG Release Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 交付可在 macOS 26+ Apple Silicon Mac 上安装和手动更新的自包含 ModelRouter DMG，以及轻量发布编排 → Xcode Cloud → GitHub 草稿 Release 的手动构建链路。

**Architecture:** 固定 macOS Application target 归档真正的 Tauri GUI 和 Go Core；GUI 在运行时解析内置 Core，并兼容旧设置。Cloud post hook 独立完成 Developer ID 签名、App/DMG 公证及附件上传；轻量 Linux 编排环境只做发布请求、来源核对和最终结果对账。这些任务依赖同一份版本、源码和产物契约，作为一个计划顺序交付。

**Tech Stack:** 现有 Vue/TypeScript、Tauri/Rust、Go，新增 Python 标准库发行工具；系统 Xcode、OpenSSL、curl、codesign、security、notarytool、stapler、hdiutil；GitHub Actions。

**Spec:** [已确认设计](../specs/2026-10-25-macos-arm64-dmg-release-design.md)，原始提交 `56e53e4becd6cf2022b37a646e087c5c31279b04`；用户已确认书面设计，本实施计划待审阅并选择执行方式。

## Global Constraints

- 2026-10-26 的部署修复补充授权：Cloud Build 5 仍在原始 10,000 条/500ms race 门槛失败后，用户明确允许对 Store 快照读取做 profiling 与最小性能修复。仅增加 `internal/store/snapshot.go`、`internal/store/snapshot_binding_projection_test.go` 及部署证据到 Task 7 的文件范围；保留全部原测试、容量、500ms、同一只读事务、损坏数据拒绝和取消语义。必须通过完整本地 race 与新的精确源码 Cloud 构建；合入仍待具体 HEAD 授权。这不扩大到其它产品修复、schema、路由或生产数据。

- 2026-10-26 的 Core 关闭确认补充授权：Cloud Build 11 已确认关闭后的端口探测收到 `ECONNRESET(54)`，用户明确允许限定修复并继续 Cloud 验证。Task 7 增加 `apps/gui/src-tauri/src/paths.rs`、`services.rs` 的关闭探测修复及边界测试；只在已发出关闭后的确认阶段将该重置视为仍未确认关闭。保留启动前探测行为、其它错误、3 秒探测及 40 秒总预算，完成仍需端口明确拒绝连接、锁释放和身份文件移除/替换拒绝；不增加 HTTP 重试或放宽任何原测试。移除未解决根因的 HTTP 夹具等待，完整 Rust 与新的精确源码 Cloud 验证通过后，合入仍待具体 HEAD 授权。

- 最低系统 `26.0`；Rust `aarch64-apple-darwin`，Go `darwin/arm64`；不依赖 Rosetta。
- `CFBundleIdentifier=local.modelrouter.gui`，App 为 `ModelRouter.app`，主程序 `model-router-gui`，内置 Core 为 `Contents/MacOS/router`；沿用现有图标。
- 完整 release version 为严格 SemVer，不带 build metadata，拒绝 `0.0.0`；源码提交、发布标签、Cloud 构建、App/Core build info 和 manifest 必须一致。
- App 内不得保存账号、令牌、数据库、`.p8`、`.p12` 或真实凭证；保留既有用户 config/state 路径；不改 Core 数据 schema。
- 内置 Core 保存稳定的 `bundled` 选择，运行时解析路径；旧非空 `router_path` 保留为 `custom`；旧空路径/无设置文件选择 bundled。
- 根 Bun `1.3.14`、GUI Bun `1.4.2`，Go/Cargo/Bun 依赖遵守 lockfiles；工具链精确版本与完整性必须记录，不用 `latest`。
- 发布编排使用轻量环境，只做校验、调度和结果对账；不在编排环境编译或跑完整测试，不抢占其它项目。
- Cloud workflow 预算 90 分钟；编排总预算 120 分钟；只手动触发。
- 先真实 App Archive，再签名与公证，再上传草稿；要求明确 `Accepted`；禁止签名降级、移动标签、覆盖附件或自动正式发布。
- 只修改本计划列出的范围；保留现有三个 workflow 修改、生成权限文件删除、未跟踪 `.agents/`；测试使用独占临时 HOME、状态和 literal loopback。
- 本地/ad-hoc/自动化、Cloud 真跑、Developer ID/Gatekeeper、真实安装升级的证据分别记录；未执行项保持 `NOT_RUN`。

## Review Focus

1. App 被移动或中文/空格路径、内置 Core 被替换为指向包外的 symlink：重新解析 bundled 路径，拒绝越界，不改变 custom 选择（Task 2）。
2. init 前后出现外部 Core、锁冲突、部分存在/旧 schema：不覆盖用户文件，不在初始化失败后启动 serve，不破坏原有停止/接管确认（Task 3）。
3. 取消、公证超时、签名坏和清理失败：不上传成功产物、不误删外部目录或卸载其它卷、不复用错误 ticket（Task 4）。
4. Cloud 创建响应丢失、附件上传一半、重跑版本冲突：先对账、不重复启动、不覆盖旧附件，run/source/hash 任一不符即失败（Task 5）。
5. prerelease 版本、Cloud hook 缺少标签/失败归档、低版本 SDK：保留完整发行身份，同时满足 Apple plist 格式；非发行上下文不接触签名或上传凭证（Tasks 1、5）。

## 文件与交付约定

- `scripts/release/contract.py`：`ReleaseIdentity`、`ReleaseError`、版本/来源校验。
- `scripts/release/build_macos.py`、`archive.py`、`toolchains.json`：真正 App 构建、归档验收及工具链清单。
- `apps/gui/macos/ModelRouter.xcodeproj/`、`Release.xcconfig`：固定 Application target、共享 Scheme；不使用动态工程生成器。
- `apps/gui/src-tauri/src/core/binary.rs`、`core/bootstrap.rs`：内置二进制与首次初始化边界；设置、现有 core/services 只接入这些职责。
- `scripts/release/signing.py`、`dmg.py`、`smoke.py`：签名、公证、最终 DMG 和隔离 smoke。
- `scripts/release/http.py`、`apple.py`、`github.py`、`orchestrate.py`、`cloud_post.py`：API 认证/传输、草稿与 Cloud 状态机。
- `apps/gui/macos/ci_scripts/ci_post_xcodebuild.sh` 与同目录 `release` symlink：薄入口及发行 helpers；symlink 指向仓库 `scripts/release`，在 Cloud 中核验资源可用性。
- `.github/workflows/release-macos.yml`：单一手动发布入口。
- `docs/macos-release.md`：凭证配置、操作、升级与回滚。

仓库内 Python 入口支持 `python3 -m scripts.release.<module>`；模块内部使用相对 imports，Cloud 的独立资源目录入口见 Task 5。发行 API 客户端以构造参数注入 HTTP transport 与 monotonic clock；单测不连接 GitHub/Apple。实际发行凭证通过环境/私有文件引用读取，禁止 token 进入命令行参数或错误输出。下文完整 GUI 回归统一指在 `apps/gui` 用 GUI Bun 执行 `bun x vue-tsc --noEmit`、`bun x vitest run --maxWorkers=1 --testTimeout=20000`、`bun run build`；根验证统一使用根 Bun 的显式 `ROUTER_BUN`。

## Task 1: 版本契约与真正的 Xcode App Archive

**Files:** Create `scripts/release/{__init__.py,contract.py,build_macos.py,archive.py,toolchains.json}`、`scripts/release/tests/{__init__.py,test_contract.py,test_archive.py}`、`apps/gui/macos/ModelRouter.xcodeproj/project.pbxproj`、`apps/gui/macos/ModelRouter.xcodeproj/xcshareddata/xcschemes/ModelRouter.xcscheme`、`apps/gui/macos/Release.xcconfig`；Modify `.gitignore`。

**Interfaces:** `ReleaseIdentity(version: str, commit: str)` 为 frozen dataclass，提供 `tag: str`、`marketing_version: str`；`parse_identity(version: str, commit: str) -> ReleaseIdentity` 抛出 `ReleaseError(code: str)`。`build_macos.ensure_toolchains(manifest: Path, work: Path) -> dict[str, Path]` 只在独占工具目录准备并验证精确工具版本；`build_app(repo: Path, identity: ReleaseIdentity, output: Path, build_number: str) -> Path` 使用它产出 App；`inspect_archive(archive: Path, identity: ReleaseIdentity) -> dict` 产出含 `app_path,bundle_id,executable,version,commit,minimum_system_version,architectures` 的报告。

- [ ] **Step 1: 准备隔离执行环境。** 按 using-git-worktrees 技能核验/创建从 `56e53e4` 之后已批准文档提交出发的 worktree；记录原工作区 status/hash，不复制 `.env`、真实 HOME、密钥或 `.agents/`。建立本计划 ledger，读取 spec/plan 后再执行后续步骤。记录已有工具与依赖可用性；工具准备及基线运行放在 Step 4，在修改产品构建前完成。Expected: 源码与既有用户修改的身份已记录；不在 main 开始实现。
- [ ] **Step 2: 写契约和归档行为的失败测试。** `test_contract.py` 覆盖非法 SemVer/commit、shell 字符和 prerelease；`test_archive.py` 构造 plist/目录 fixture，拒绝 Generic Archive、缺 Core、版本/提交错、低版本声明和包外 symlink。核心断言：

```python
identity = parse_identity("0.1.0-beta.1", "a" * 40)
assert identity.tag == "v0.1.0-beta.1"
assert identity.marketing_version == "0.1.0"
with self.assertRaisesRegex(ReleaseError, "archive_not_macos_app"):
    inspect_archive(generic_archive, identity)
```

- [ ] **Step 3: 运行 RED。** Run: `python3 -m unittest scripts.release.tests.test_contract scripts.release.tests.test_archive -v`。Expected: 因缺少契约/检查器而失败；fixture 本身无解析错误。
- [ ] **Step 4: 固定工具并取得基线。** 工具链清单精确固定 Go `1.27.1`、Rust/Cargo `1.91.1`、根/GUI Bun `1.3.14`/`1.4.2`；从各官方版本清单取得实际下载 URL/hash 后写入，缺完整性证据就停止下载，不写假 hash。安装只落本次工具目录；分别用固定 Bun 执行根/GUI 的 `bun install --frozen-lockfile`，Cargo 使用 `--locked`。运行 GUI 的 `bun x vue-tsc --noEmit`、`bun x vitest run --maxWorkers=1 --testTimeout=20000`、`bun run build` 和根 `go run ./scripts/verify fast`、`integration`、`race`、`platform`，显式给根验证器 `ROUTER_BUN` 指向根 Bun。Expected: 退出码和基线失败单列；不删除/跳过测试或修无关产品问题，也不把失败写成通过。
- [ ] **Step 5: 实现契约和固定工程。** 构建脚本在自己的构建目录生成 Tauri release overlay、plist 和 build info；使用已有 `internal/app.Version/Commit/BuildDate` Go ldflags，`CGO_ENABLED=0`。Native target 的产品类型为 `com.apple.product-type.application`，不编译占位 main；构建阶段生成真正 `model-router-gui` 与 Core，并声明依赖/输出，交由 Xcode 处理完整 App 和 archive。`INFOPLIST_FILE` 使用该阶段生成的 derived plist，避免两条规则同时写 App plist。`CFBundleShortVersionString=marketing_version`，完整 SemVer 保留在 GUI defines/Core/build info；`CFBundleVersion` 使用已验证的正整数 build number。支持 `build_macos` CLI 的 `--repo,--version,--commit,--output,--build-number`，archive CLI 参数见下一步；所有参数透过进程 argv 而非拼接 shell。基础 Tauri 配置版本不变，不向 DMG 加 TUI；添加密钥/keychain/本地发行配置忽略规则。
- [ ] **Step 6: 验证 GREEN 与真实归档。** 重跑 Step 3，再在本次独占 `RUN_ROOT` 中执行 `xcodebuild archive -project apps/gui/macos/ModelRouter.xcodeproj -scheme ModelRouter -configuration Release -destination 'generic/platform=macOS' -archivePath "$RUN_ROOT/ModelRouter.xcarchive" -derivedDataPath "$RUN_ROOT/DerivedData" CODE_SIGN_IDENTITY=- CODE_SIGNING_ALLOWED=YES RELEASE_VERSION=0.1.0-beta.1 RELEASE_COMMIT="$RELEASE_COMMIT" RELEASE_BUILD_NUMBER=1`，其中 `RELEASE_COMMIT` 为该次源码 HEAD。随后 `python3 -m scripts.release.archive --archive "$RUN_ROOT/ModelRouter.xcarchive" --version 0.1.0-beta.1 --commit "$RELEASE_COMMIT" --out "$RUN_ROOT/archive-report.json"`。Expected: 真正 macOS App Archive，主程序/Core 为 ARM64，最低系统 26.0，图标/资源/身份齐全，检查器返回 0；记录该结构探针是否含未提交输入及输入 hash，不能当成发行来源证据。构建生成物只落独占目录；处理 `build.rs` 生成权限文件时只恢复本任务已知生成物，不改用户主工作区。
- [ ] **Step 7: 提交本任务明确文件。** 运行 `git diff --check`，按本任务文件逐个 add，提交 `build: archive the real ARM64 app through Xcode`。Expected: 提交只含本任务范围。若真实归档仍为 Generic Archive 或需要占位 App，停在此技术关卡，不能开始远端接入。

## Task 2: 内置 Core 路径、旧设置与设置页

**Files:** Create `apps/gui/src-tauri/src/core/binary.rs`、`apps/gui/tests/bundled-core.test.ts`；Modify `apps/gui/src-tauri/src/{settings.rs,main.rs,core.rs,services.rs,paths.rs,opencode.rs,c3_probe.rs,c4_trial.rs}`、`apps/gui/src-tauri/src/core/{tools.rs,tests.rs}`、`apps/gui/src-tauri/src/control/tests.rs`、`apps/gui/src/{App.vue,transport/settings.ts,composables/useCore.ts,pages/Settings.vue}`、`apps/gui/tests/{pages.test.ts,core.test.ts,c8-services.test.ts,fake-core.ts}`。

**Interfaces:** 新增 serde/TS 枚举 `RouterSource = bundled | custom`。`Settings.router_source` 持久化选择；缺该字段时由旧 `router_path` 推导。`binary::resolve(source: RouterSource, custom: &str, executable: &Path) -> Result<PathBuf, Code>`；`SettingsStore::runtime_settings()` 返回已解析可执行路径，所有 start/restart/migrate/integrate 调用共用。`settings_inspect` 增加 `router_source,effective_router_path,router_available`；`settings_get` 不把解析后的路径写回 bundled 配置。

- [ ] **Step 1: 写失败测试并运行 RED。** Rust 覆盖 legacy 非空→custom、空/缺文件→bundled、损坏 JSON 不重置、bundle 搬家、空格/CJK、包外 Core symlink 与非可执行 Core。GUI 覆盖选择 bundled 时无需输入路径即可启动、custom 空路径不可启动、保存保留 config/state/auto-start。Run: `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml bundled`；GUI 在 `apps/gui` 执行 `bun x vitest run tests/bundled-core.test.ts --maxWorkers=1 --testTimeout=20000`。Expected: 新行为断言失败，既有错误不是失败依据。

```rust
assert_eq!(decode_legacy(nonempty_path).router_source, RouterSource::Custom);
assert_eq!(decode_legacy(empty_path).router_source, RouterSource::Bundled);
assert_eq!(binary::resolve(RouterSource::Bundled, "", &moved_exe)?, moved_core);
assert_eq!(binary::resolve(RouterSource::Bundled, "", &escaping_exe), Err(Code::SettingsInvalid));
```

  `decode_legacy(raw: &str) -> Settings` 只作为本测试模块的 serde helper；fixture 路径使用 `tempfile`，不依赖安装目录。
- [ ] **Step 2: 实现并接通所有调用者。** main 从当前 App executable 注入 resolver 上下文；保持现有 `SettingsStore::new` 测试兼容入口，新增 `with_executable(PathBuf)` 构造配置。custom 路径继续适用现有校验；bundled canonical Core 必须位于当前 App 的 `Contents/MacOS`。旧 JSON 非空 custom 不静默迁到 bundled；未写设置时不因 `.local/bin/router` 存在而改变 bundle 默认值。同步 serde literal、TS 严格 decoder、Core 重启预检、工具调用和 probe fixture，保持原身份/锁/确认断言。`useCore` 从 inspection 的 `router_available` 判定可启动性，保存前不把 effective 路径写回；同步 App.vue 的不可启动提示和 fake inspection。缺 bundled 文件应显示不可用但仍允许读取/修复设置，不能在 `settings_get` 阶段阻断设置页。
- [ ] **Step 3: 运行 GREEN。** Run: `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml` 与完整 GUI 回归。Expected: 新旧测试全部通过，bundled 模式不固化绝对路径，损坏设置仍可通过既有手动修复流程处理；无新增 provider/API 行为。
- [ ] **Step 4: 提交。** 检查 diff 后仅提交本任务实际变动文件，message `feat: use the bundled Core with compatible settings`。Expected: 用户外部设置和现有生命周期约束均未被测试改写。

## Task 3: 干净安装的首次初始化与启动

**Files:** Create `apps/gui/src-tauri/src/core/bootstrap.rs`；Modify `apps/gui/src-tauri/src/{core.rs,services.rs}`、`apps/gui/src-tauri/src/core/{tools.rs,tests.rs}`；必要 GUI 断言放在 `apps/gui/tests/bundled-core.test.ts`。

**Interfaces:** `bootstrap::classify(config: &Path, state: &Path, custom_paths: bool) -> Result<BootstrapDecision, Code>`，枚举只有 `Fresh`、`Existing`、`NeedsRepair`。`CoreManager::prepare_start_reserved(&self, store: &SettingsStore) -> Result<Settings, Code>` 在已持有操作预留时解析/检查路径，只对 Fresh 调用 `router init`；`start_reserved` 继续拥有最终进程启动与 child 状态写入。Init 命令的输出上限和 10 秒预算复用现有 tools runner，清理本次 child/process group，不接管其它 PID。

- [ ] **Step 1: 写行为失败测试并运行 RED。** 用临时目录、合成工具可执行文件和命令记录覆盖 Fresh 的 `init → serve` 顺序；Existing 只 serve；部分存在、schema-3、自定义路径、外部锁和 init 非零/超时均不得继续 serve。Run: `cargo test --locked --manifest-path apps/gui/src-tauri/Cargo.toml bootstrap`。Expected: 缺少 bootstrap 行为而失败。

```rust
assert_eq!(fresh.commands(), vec!["init", "serve"]);
assert_eq!(existing.commands(), vec!["serve"]);
assert_eq!(init_failed.serve_count(), 0);
assert_eq!(partial.file_hashes_after(), partial.file_hashes_before());
```

  `commands/serve_count/file_hashes_*` 是新 `BootstrapLab` fixture 的观察方法；同时添加 `foreign_core_appears_before_init_is_not_overwritten_or_started`，实际运行内置 Core 的 init 锁检查，断言非零、原文件 hash 不变且 serve 次数为 0。
- [ ] **Step 2: 实现首次启动。** 在 core_start 的现有 blocking 边界内接入 prepare；重启已初始化实例不重复 init。对 Fresh 使用同一有效 Core 路径及显式 config/state 参数；调用既有 `router init`，不另造配置/令牌。原子创建、权限、全局实例锁/状态锁由 Core 继续裁决；GUI preflight 不能替代 CLI 锁。失败不清空旧设置，不自动 migrate，不启动 serve。
- [ ] **Step 3: 运行 GREEN 与竞态回归。** Run: 完整 Rust tests、`go test ./internal/app ./internal/platform`、完整 GUI 回归。Expected: bootstrap、已有 migrate/integrate、外部 Core 身份核对、停止/退出/35 秒强制终止门槛均通过；基线失败不能改写为已通过。
- [ ] **Step 4: 提交。** message `feat: initialize a fresh bundled Core before startup`，仅提交本任务实现与测试。

## Task 4: Developer ID、公证、最终 DMG 与隔离 smoke

**Files:** Create `scripts/release/{signing.py,dmg.py,smoke.py}`、`scripts/release/tests/{test_signing.py,test_dmg.py,test_smoke.py}`；Extend `archive.py` 对最终 App 的复用检查。

**Interfaces:** `SigningConfig(identity: str, team_id: str, certificate_ref: str, password_ref: str, notary_key_ref: str, issuer_id: str, key_id: str)` 只传引用，不序列化 secret。`sign_app(app: Path, config: SigningConfig) -> dict`；`notarize_and_staple(path: Path, config: SigningConfig, deadline: float) -> dict`；`build_dmg(app: Path, out: Path) -> Path`；`smoke_app(app: Path, identity: ReleaseIdentity, work: Path) -> dict`；`release_dmg(archive: Path, identity: ReleaseIdentity, config: SigningConfig, out: Path, deadline: float) -> dict` 返回最终文件/hash、公证 ID、签名 Team 和验证项。

- [ ] **Step 1: 写失败测试并运行 RED。** 用假的 command runner/clock 覆盖签名顺序、错误 Team/过期/无时间戳、notary 非 Accepted、超时/取消、损坏嵌套代码、清理失败与最终 hash 计算时机。`test_smoke` 用本地合成 Core 启停验证是否实际检查 API 和退出，而非只看命令调用。Run: `python3 -m unittest scripts.release.tests.test_signing scripts.release.tests.test_dmg scripts.release.tests.test_smoke -v`。Expected: 缺实现导致断言失败。

```python
self.assertEqual(result["notarization_status"], "Accepted")
self.assertEqual(uploaded_paths_after_timeout, [])
self.assertEqual(foreign_mounts_after_cancel, foreign_mounts_before)
self.assertEqual(manifest["dmg_sha256"], sha256(final_stapled_dmg))
```

  单独实现 `test_cancel_after_notary_submit_cleans_only_owned_paths` 与 `test_cleanup_failure_prevents_ready_manifest`；fixtures 的同级外部目录和挂载记录必须保留。
- [ ] **Step 2: 实现完整流水线。** 只在独占目录复制 archive App；临时 keychain 导入匹配 `.p12`，内部代码→App，hardened runtime/安全时间戳；先 App 公证/staple，再 DMG 创建/签名/公证/staple，最后只读挂载检查并 smoke。App 公证用 ZIP 容器；不向 appending 的旧 keychain 或已签名旧产物写入。所有验证失败、输出截断、信号和清理失败都不生成 ready manifest。不将账户材料或 stdout 原文写入报告；只保留稳定错误码、submission ID 和必要脱敏诊断。
- [ ] **Step 3: 验证 GREEN 与本机包级行为。** 重跑 Step 1；用 Task 1 的本地 archive 跑隔离 App/Core smoke。Expected: 临时 HOME 下 init/serve/本地 health、带鉴权 v3 snapshot、正常 stop 与退出完成，fixture 权限正确，真实 HOME 未改；最终包测试移除开发工具 PATH，但保留实际系统工具。此时无 Cloud `.p12` 配置可先验证结构/ad-hoc smoke；实际 Developer ID/App/DMG 公证门槛留到 Task 7，不能把该未运行项标 PASS。
- [ ] **Step 4: 提交。** message `feat: sign notarize and verify the final DMG`；记录此时真实签名/公证运行状态，不能只凭模拟单测声称可分发。

## Task 5: Cloud、GitHub 草稿与 Linux 编排

**Files:** Create `scripts/release/{http.py,apple.py,github.py,orchestrate.py,cloud_post.py}`、`scripts/release/tests/{test_http.py,test_apple.py,test_github.py,test_orchestrate.py,test_cloud_post.py}`、`apps/gui/macos/ci_scripts/{ci_post_xcodebuild.sh,release}`、`.github/workflows/release-macos.yml`。

**Interfaces:** `HttpResponse(status: int, headers: dict[str,str], body: bytes)`；`CurlTransport.request(method: str, url: str, *, headers: dict[str,str], body: bytes | None = None, upload_path: Path | None = None, download_path: Path | None = None) -> HttpResponse`，文件上传/下载均流式，互斥输入须校验。`AppleClient(transport: CurlTransport, issuer_id: str, key_id: str, key_ref: Path, product_id: str, repository: str, clock: Callable[[],float])` 提供 `resolve_reference(canonical_name: str, expected_commit: str) -> str`、`start_build(workflow_id: str, reference_id: str) -> str`、`list_builds(workflow_id: str) -> list[dict]`、`read_build(run_id: str) -> dict`。`GitHubClient(transport: CurlTransport, repository: str, token_ref: str)` 提供 `ensure_draft(identity: ReleaseIdentity) -> int`、`upload_asset(release_id: int, path: Path) -> dict`、`verify_assets(release_id: int, identity: ReleaseIdentity, run_id: str, work: Path) -> dict`。`orchestrate.run(identity: ReleaseIdentity, apple: AppleClient, github: GitHubClient, clock: Callable[[],float], deadline: float, work: Path) -> dict`；`CloudDeps(signing: SigningConfig, github: GitHubClient, clock: Callable[[],float], work: Path)`；`cloud_post.run(env: Mapping[str,str], deps: CloudDeps) -> dict` 消费 Tasks 1/4，返回 `skipped` 或经过验收的 ready manifest。

- [ ] **Step 1: 写失败测试并运行 RED。** 覆盖错误/不同 SHA 标签、非默认分支、API 401/403/429、创建响应丢失、同版本并发、Cloud 失败/取消/超时、部分上传/附件冲突、错误 source/run/hash、旧发布不可改。hook 覆盖不是 macOS/archive/指定 workflow、缺标签、CI 归档失败，均不触及签名和上传。Run: `python3 -m unittest scripts.release.tests.test_http scripts.release.tests.test_apple scripts.release.tests.test_github scripts.release.tests.test_orchestrate scripts.release.tests.test_cloud_post -v`。Expected: 缺实现导致失败，所有网络都是 fake transport 或本地自有 fault server。

```python
self.assertEqual(start_posts_after_unknown_response, 1)
self.assertEqual(asset_overwrites_after_partial_upload, [])
self.assertEqual(result["cloud_run_id"], started_run_id)
self.assertEqual((non_release.sign_calls, non_release.upload_calls), (0, 0))
```

- [ ] **Step 2: 实现认证、状态机与 ready manifest。** `.p8` 只在本进程/私有临时文件处理；ES256 签名用 OpenSSL，DER→JOSE 转换要有独立 fixture；JWT 期限不超过 5 分钟并按需更新。curl 使用 `-q` 禁用用户 curlrc，认证配置通过 stdin，保留可信 TLS 与 Cloud proxy 支持；不向跨域重定向转发 Authorization，不输出临时下载 URL。JSON 响应限制大小，DMG 流式落独占文件并 hash，保持 512 MiB 编排内存预算。Cloud 构建使用已核验产品/仓库中 canonical `refs/tags/v<version>` 对应的 SCM reference；匹配 source commit 和返回 run ID。创建前记录现有 run IDs、reference、source 与时间窗口；响应未知时只接受窗口内唯一新增匹配 run，否则失败，禁止第二次 POST。附件上传先核验草稿/标签/请求 identity；冲突不覆盖。ready manifest 至少含 `schema_version=1,version,marketing_version,commit,cloud_run_id,dmg_filename,dmg_sha256,team_id,app_notarization_id,dmg_notarization_id,checks`。
- [ ] **Step 3: 接入 hook 与 Actions。** hook 切换到自己的 `ci_scripts` 目录，再 exec `python3 -m release.cloud_post`；遵守可执行/shebang/资源 symlink 要求，不在 hook 间传临时文件。Cloud 模块在无仓库 checkout 的 `ci_scripts` fixture 中也必须可加载。Actions 只接受 version，固定当前默认分支提交；使用给定 labels、`timeout-minutes: 120`、按版本 concurrency 且不取消运行中的任务；输入只经 env/结构化参数。仅 job 授予 contents 写权限，只生成 draft；actions 引用固定已从官方仓库核验的 commit。Cloud hook 用现有 `CI_COMMIT/CI_BUILD_ID/CI_WORKFLOW_ID/CI_GIT_REF/CI_TAG`；手动 tag 场景允许从 canonical `CI_GIT_REF` 读取标签，但不得退回 branch HEAD。
- [ ] **Step 4: 验证 GREEN。** 重跑 Step 1；补 `test_hook_without_repository_files_can_load_helpers`、`test_final_hash_streaming_does_not_buffer_dmg` 和 `test_redirect_never_forwards_bearer_to_asset_host`。Run: `python3 -m unittest discover -s scripts/release/tests -v` 与 `bash -n apps/gui/macos/ci_scripts/ci_post_xcodebuild.sh`；有 actionlint 则执行，没有则用本地已可用 YAML 解析器核验 dispatch-only、labels、permissions、concurrency 和禁止 hosted runs-on。Expected: 全部通过；没有外部构建、上传或 Release 写入。
- [ ] **Step 5: 提交。** message `ci: orchestrate the manual macOS release through Xcode Cloud`，仅提交上述文件。

## Task 6: 聚合回归、安装升级说明与审查交付

**Files:** Create `docs/macos-release.md`、`scripts/release/tests/test_upgrade.py`；Extend `scripts/release/smoke.py` 的升级 fixture；只有必要运行修复才修改前面已列出的产品/脚本文件。

**Interfaces:** `smoke_upgrade(old_fixture: Path, candidate_app: Path, work: Path) -> dict` 在独占数据副本中返回 `settings_preserved,custom_path_preserved,records_preserved,bundled_path_relocated,auto_start_preserved`；不读取真实用户数据库。证据表按 `LOCAL_ARCHIVE,UNIT_REGRESSION,PACKAGE_SMOKE,DEVELOPER_ID,NOTARIZATION,CLOUD_RUN,CLEAN_INSTALL,MANUAL_UPGRADE` 分开记录状态、源码、命令、时间和产物 hash。

- [ ] **Step 1: 写升级失败测试并运行 RED。** fixture 使用旧 JSON、自定义 Core 和合成数据库记录；测试替换/移动 App、保留 custom 路径、保留 auto-start、设置损坏不可被重置、旧 Core 未退出时拒绝认为升级已完成。Run: `python3 -m unittest scripts.release.tests.test_upgrade -v`。Expected: 缺少升级观察流程而失败。

```python
self.assertTrue(report["records_preserved"])
self.assertTrue(report["custom_path_preserved"])
self.assertTrue(report["bundled_path_relocated"])
self.assertEqual(old_private_file_hashes, after_refused_upgrade_hashes)
```

- [ ] **Step 2: 实现最小升级 fixture 与操作说明。** fixture 只构造当前 schema 合成记录，不提供生产数据库迁移功能。说明首次准备、Actions 输入版本、私有 Release 下载、停止 Core→退出→替换 App、凭证与历史记录保留、备份和不能任意降级、故障诊断及精确回滚。记录 Task 7 所需配置名与实际资源核验方式，不写真实 secret 或本机私钥路径。
- [ ] **Step 3: 聚合验证。** Run: release Python 全部单测；完整 Rust tests；完整 GUI 回归；根 `go run ./scripts/verify fast`、`integration`、`race`、`platform`。再执行真实 App Archive 和包级 smoke。Expected: 每条命令完整结束，失败/未运行如实记录；不把 GUI 组件或 ad-hoc 检查写成 Gatekeeper/Cloud/干净机器成功。
- [ ] **Step 4: 提交并提供审查结果。** message `docs: document and verify DMG installation and upgrades`。按用户选择的执行方式完成独立全分支 review；修复实质问题后形成精确变更范围、测试证据和可合入的 PR。PR 创建后调用 attach_artifact。未获当时明确授权时，不直接合入共享默认分支；先把完整可审查结果交给用户。正式 Release 仍由用户在安装验收后发布。

## Task 7: 受控配置 Cloud 与首次草稿

**Files:** Update `docs/macos-release.md`；外部修改只限本仓库 Actions 配置、本项目 Apple 记录/Cloud workflow 和 Cloud secret；真实凭证不入 Git。

**Interfaces:** 部署前核验 spec §8 的全部配置名；HTTP 读取成功不等于写权限或编排环境管理权限。实际发布必须运行已审查且已按用户授权合入默认分支的 Task 5 workflow；未合入前本任务依赖不满足，不以 feature 分支或其它仓库绕过默认分支约束。

- [ ] **Step 1: 只读预检与快照。** 重验 API 身份、目标 App/Bundle ID、Cloud 产品/SCM 连接、Developer Team、证书 fingerprint/有效期及本机匹配私钥；已存在记录复用。保存 Actions 仓库权限、三个旧 workflow 状态和发布编排环境工具/资源状态的非 secret 快照。Expected: 所有目标、权限与资源被确定，未知项明确阻止其依赖的写操作；凭证值不输出。
- [ ] **Step 2: 配置 Apple 项目。** 在 Xcode 关联本项目团队、必要 App/Bundle ID 和 GitHub 源码，建立固定 Scheme 的 Archive workflow。初次引导可仅证明 archive，发行 hook 在不是目标发布 workflow/标签时跳过分发；最终发行 workflow 设置手动 tag、90 分钟、具体已核验 Xcode/macOS 版本，不配 push/PR/schedule/tag 自动触发。定向导出已核验 Developer ID identity 到本次私有 `.p12`，通过受保护渠道配置 Cloud 的签名/API/上传 secret；若系统钥匙串弹出人类授权，等待实际授权，不绕过。登记实际 product/workflow ID 后删除本次临时密钥材料。Expected: source/团队/证书一致，Cloud 可读项目；引导构建不冒称 DMG 已成功。
- [ ] **Step 3: 准备轻量发布编排环境。** 核验编排环境的 Python/curl/OpenSSL、最小资源限制和对本仓库的访问权限；不记录主机名、编排环境名称或凭证。Expected: 编排环境具备所需工具和最小权限，不承接编译或完整测试。
- [ ] **Step 4: 有序启用 Actions。** 配置 spec §8 的仓库变量/secret；让三个旧 hosted workflow 在 workflow 级别 disabled，再启用仓库和新发布入口。只登记需要的 Actions 权限，不放宽其它项目政策。Expected: 仓库 enabled，新工作流 active 且旧三者 disabled，生产工作区原有注释修改未提交或改写。回滚恢复快照权限/workflow 状态；新增编排服务正常 stop 即停止接新任务，不 force，不把停止服务等同于资源已释放。
- [ ] **Step 5: 首次真实构建。** 先检查远端 tags/Releases，再确定一个未占用、用户认可的发行版本；手动 dispatch 新工作流。观察实际 Actions job、Cloud run/source，等待完成；读取并下载草稿 DMG、sidecar 和 manifest，重算 hash。Expected: Task 4 的 Developer ID、两次 Accepted/ticket、最终挂载检查、Cloud 成功与草稿附件完整均有同次来源证据；否则草稿保留，明确失败原因，禁止正式发布、移动标签或覆盖旧附件。
- [ ] **Step 6: 写入部署事实并提交记录。** 只记录资源标识、发布编排环境版本、验证命令/结果、证据链接与回滚步骤；不提交 key、证书容器、token、JWT 或原始日志。Expected: `CLOUD_RUN/DEVELOPER_ID/NOTARIZATION` 仅在真实步骤成功时标 PASS。

## Task 8: 干净安装与实际手动升级验收

**Files:** Update `docs/macos-release.md`；仅在确有产品缺陷时修改其所属文件，修复需对应回归测试。

**Interfaces:** 消费 Task 7 同一份最终 DMG SHA-256、Cloud run ID 和 release manifest；安装目标是实际 macOS 26 Apple Silicon 干净用户/机器。不能用 Cloud headless Core smoke 或本机开发环境替代完整 GUI 安装。

- [ ] **Step 1: 浏览器下载安装。** 在目标环境通过有权限的 GitHub 身份下载草稿 DMG，保留正常 quarantine；验证 hash，再拖入 Applications。Expected: Gatekeeper 正常接受，App 可见启动，未安装开发工具也能通过 GUI 启动内置 Core；无账号时可正常打开空配置，令牌/config/state 权限正确。
- [ ] **Step 2: 实际升级。** 在隔离验收数据中保留旧 JSON、自定义 Core、合成账号引用和历史记录；先退出/停 Core，再替换 App，测试 App 移动和路径中的空格/CJK。Expected: 数据与 auto-start 选择保留，bundled 解析新位置，custom 不变；旧 Core 未退出不能被当成新版本已运行。
- [ ] **Step 3: 完成证据交付。** 分别记录实际 OS build、原/新 App 版本、来源和 hash；无法取得 macOS 26 干净环境或实际升级证据时，明确保持 `CLEAN_INSTALL/MANUAL_UPGRADE=NOT_RUN` 并交付已有草稿供用户验收，不能宣称所有安装要求已满足。用户验收后自行发布草稿，记录发布链接；不自动改变仓库可见性。

## 计划自检与执行交接

| 设计覆盖 | 所属任务 |
| --- | --- |
| §1、§9 自包含安装、手动更新、私有下载和独立证据 | Tasks 2、3、6、8 |
| §3 同源版本、手动触发、预算、幂等与失败保留 | Tasks 1、5、7 |
| §4 固定工程、真正 archive、Cloud hook/资源 | Tasks 1、5、7 |
| §5 旧设置、内置路径、首次 init、原有生命周期 | Tasks 2、3、6 |
| §6 签名、公证、ticket、最终字节和清理 | Tasks 4、7、8 |
| §7、§8 编排环境、凭证归属、有序启用和回滚 | Tasks 5、7 |
| §10 修改范围、工作区保护和提交 | 每个任务，Tasks 1、6 的前后核对 |

Review Focus 五项均已落到所属任务的行为测试；精确接口只在生产者定义，后续任务按 Interfaces 使用。计划正文只提供必要的接口、断言和命令，不包含待填代码或预先编造的 hash、Cloud ID、版本号和测试通过数。

本计划尚未执行，所有步骤未勾选。推荐 Native：我在本会话顺序实施，使用 ledger 保留每个任务的事实，最后由独立 reviewer 检查全分支；这些任务共享较多状态和接口，逐项转交实现者的收益有限。也可选择 Subagent-driven，为每项实现配置独立审查。用户审阅计划并选择方式后才开始 Task 1；期间不为等待批准创建编排环境、配置 Cloud、导出证书、启用 Actions 或构建发行包。

版本 plist 规则依据 [Apple CFBundleShortVersionString](https://developer.apple.com/documentation/bundleresources/information-property-list/cfbundleshortversionstring)；Cloud 上下文依据 [Apple Environment variable reference](https://developer.apple.com/documentation/xcode/environment-variable-reference)。其余官方依据见 spec §11。
