# Slice 1 最终交付（待用户验收，不是发布）

> 状态时点说明：本文是验证时的未提交候选记录；用户后续已授权提交并合并到 main，具体 SHA 以 Git 历史/集成回执为准。本次任务仅提交功能分支，合并由下一独立任务执行；push/PR/release 未授权。下文未提交/待授权及“本轮”措辞保留原验证时点，不表示提交后的当前状态。

**AUTHORIZED_EXECUTED_READONLY_REVIEWED**：T0–T8 与最终修复全 scope 完成；独立 **SPEC PASS / QUALITY PASS / READY**，独立 tester 的真实 post-fix **25 commands 全 exit 0**。本轮仅整理文档与证据，不写产品代码、不跑产品测试、不重 build/package、不操作真实 state。

## 当前身份与交付范围

- Worktree：`$HOME/Git/How/How/ModelRouter/model-router-registry-readonly`
- Branch：`feature/registry-readonly-slice-1`
- HEAD：`990f20a443da3a0f30b69d739aa122fa3bfd11ee`
- **Dirty、未提交、index 空**；源代码实际包含未提交实现，不能把 HEAD 冒称为已提交的实现身份。主仓库未改；scratch 是未提交证据，保留不清理。
- 文档描述与源码实现**仅 Slice 1**，不是完整 modular MVP、Slice 2 或 release。

已交付五类 shadow metadata（Provider / Credential metadata / Model / Offering / Endpoint）、additive SQLite 002、原子且幂等的一次导入、有限 drift 状态、脱敏且 bounded 的 control snapshot、同发行版只读 CLI 和五屏 TUI。最终五表 enabled 读取仅接受实际 INTEGER 0/1；损坏在启动监听前安全拒绝，运行期只令 snapshot unavailable/stale，不自动停 Core、不加 admission latch。

V1 仍使用启动时 TOML、原峰谷 schedule、durable session pinning；每请求最多一次 selected upstream dispatch，无 retry/fallback。Registry 不驱动流量、不自动重导入、不写回 TOML，无 hot reload、管理 API、add/edit/delete/switch 或 manual write/selection。

## 独立验收与真实结果

- Reviewer `ses_ef7425d07ffeqvsoNYQe5JygK4`：最终五表 strict enabled P2 **ADDRESSED**，无新 material，**SPEC PASS / QUALITY PASS / READY**。这是 controller/user 提供的独立结论，本次落为摘要；原 reviewer 未另落报告，不虚构原始文件。
- Tester `ses_ef7425cfcffeoFfD3CkH64B6Lk`：UTC `2026-10-04T21:33:55Z`–`21:37:42Z`，真实 post-fix 25 commands 全 0，无产品失败/timeout；不是 pre-fix PASS 替代。完整命令、cwd、时间、exit、raw log SHA 在私有 `final-validation-after-fix-report.md/json`、`final-validation-after-fix-receipts.jsonl`。

| 验证组（已由独立 tester 运行，本次不重跑） | 实际结果 |
|---|---|
| 五表 corruption、startup/runtime、registry/store regression | PASS；20 enabled cases，静态安全错误、无 partial data、字节保留、live Core traffic/lifecycle 不变 |
| `go run ./scripts/verify fast` / `integration` / `race` / `platform` | 全 exit0；fast Bun222/0 |
| `go test ./... -count=1`、`go vet ./...`、CGO0 store、control | 全 exit0 |
| `./node_modules/.bin/tsc --noEmit --project tsconfig.json`、contract zero-diff、scope | 全 exit0；无 update flag/契约重写 |
| `bun test --preload @opentui/solid/preload apps scripts` | 225 pass / 0 fail，1550 assertions |
| Current archive verify/reverify、absolute-path ActualPackageSmoke、独立真实 shell smoke | 全 exit0；后者实际执行新包，stripped PATH/private HOME，native/control identity PASS |
| 新包 human/JSON inspection、fresh 与有效 drift | 18 fresh + 18 drift commands 全0；TOML 和五表 metadata 均未改 |
| 新包 fresh/V1→002/reopen、marker 幂等、old-binary refusal/restore、TUI mismatch | PASS；拒绝 expected exit3/1、无 listeners/bytes writes 或 events/retry；完整停机恢复原 V1 后旧程序可启动 |
| 源码/归档 identity、external sidecar、OS permission probe、`git diff --check` | PASS；本轮 docs-only 前后 invariance 另附 receipt |

**保留限制**：原 `0500 TestPermissionDeniedDoesNotModifyFile` SKIP；实际 UID/owner501，0500 create EACCES、0000 read/create EACCES，0000 traversal denial PASS **不替代**未运行的0500 query/write oracle。Optional generic platform discovery 无 legacy `dist/router-tui`，NOT_RUN；显式新包 macOS native 验证独立通过。Linux/Windows native、live/paid/audit、release publication、Slice 2、可选 BLOB/REAL 扩展/general SQL type audit NOT_RUN。编译 TUI 从 repo cwd 的既有 Bun preload 问题未修复；真实 package private cwd 测试通过，不宣称前者已解决。历史失败与 tester 的 scratch runner 生成/缩进错误全部保留，后者发生在产品命令之前，不能抹掉或归为产品失败。

## 当前本机归档（不改 bytes）

绝对路径：
`$HOME/Git/How/How/ModelRouter/model-router-registry-readonly/dist/slice-1-checks/native-package.j2qbwsdw/registry-readonly.native-tested.tar.gz`

SHA-256：`bf283fd6f74b34bcbdd8bdac8f794c18da38ba481756ebe75233f4dcf697274f`

版本 `0.1.0-registry-readonly`，darwin/arm64；实际 macOS 26.3.1 (Build 25D2128) native verified，manifest **maturity NOT_RUN / tested_native true**，没有 release PASS manifest。Core/TUI/live snapshot/version/inventory 同身份已实测。旧 pre-fix `native-package.5e946b17` 和旧 tester report 仅历史，绝不把它们给当前包算 PASS。

## 同发行版 CLI 示例（仅供用户选择执行）

以下语法核对自 `docs/quickstart.md`；使用上面包解出的同一 `router`/Core，配合同包 TUI。**本轮未执行这些命令、未碰真实 state**。`init`/`serve` 有状态副作用，不能当纯 inspection；模板须先按 quickstart 完成有效配置。隔离目录可用全局 `--config PATH --state-dir PATH`，必须放命令前。

```sh
router init
router config check
router serve
# 另一终端、同配置/state 与同发行版 CLI：
router status
router status --json
router provider list
router provider show --json legacy-opencode-go
router model list --json
router model show deepseek-v4.1-flash
router offering list --provider legacy-opencode-go --model deepseek-v4.1-flash
router endpoint show --json default
```

Inspection flags 在 positional ID 之前；CLI 只读现有 Core snapshot，不离线打开 DB、也不读 upstream credentials。`default` 明示 `legacy_schedule / active_offering_id=null / route_generation="1"`；credentials `unknown/not_checked` 不是已验证可用。有效配置改变后重启才观察 drift，仍保留峰谷路由，不代表手动选路或自动同步。

**升级前必须先完全停止 Core，备份一致可恢复的 V1 DB/sidecars 与相关 local state/config。旧 binary 不能直接打开 002**（`store_schema_too_new`）。若要回旧版本，需另获恢复授权、完全停机后恢复原 V1 一致备份；会丢失备份之后 metadata。不能删 registry/ledger、改 checksum 或猜写历史实现 downgrade。

## 代为作出的决定及可逆代价

按 `progress.md` 每条 Ruling 的出现顺序完整列出（两条安装授权覆盖分别保留）：

1. 在 SDD workspace 局部安装 Bun1.3.14 并执行 frozen lockfile install：用户明确授权局部下载/安装覆盖计划的 pre-authorization 禁装文字。代价：额外 git-ignored tool/node_modules 副本，无 tracked/lock/global 变动；可删除局部副本逆转，但本轮不清理证据。
2. T0 将 Global Constraints line18 与 RED gate 的“不自动下载/安装”视为被本次明确授权覆盖，设计/scope 不变。若判断错是权限违规；局部目录可删恢复，但不能消除已经发生的违规。
3. 只更新复制 spec/plan 的 Status/authorization records，不改设计。若错，副本会超出两处授权记录而偏离源文档；可恢复记录文本，不改变产品实现。
4. 为恢复 required root typecheck，窄范围更新兼容 Bun types，依赖更新已获授权；不 suppression、不弱化 config。代价：development types/lock churn，可逆转，不影响 runtime routing。
5. 匹配 Bun1.3.14 types 暴露 build-probe 的任意 string target 后，允许最小 typed target validation/narrowing 与可运行负输入测试。代价：历史可传但官方不支持的 target 更早失败；官方 targets 必须保留，可经复核调整 helper。
6. 两个 client 的 build identity 使用既有256-byte non-control public-text budget，令 bounded 规则具体化，不加依赖。代价：未来特别长 identity 需经审阅调整 bound，可逆。
7. 扩展既有 actual native startup test 而非 render.test.tsx，直接观察 emitSelftest，避免 test-only production API。代价：可能仍需补 renderer coverage；测试选型可逆，当前 native 证据不因此无效。
8. Release identity 无法安全编码为 Go ldflags 时拒绝 whitespace 与两种 quote，不注入选项、不静默 normalization。代价：少见 release labels 需另审 linker transport；可修改 transport，不能假装这些输入当前受支持。

## 过程脚注与后续授权

真实 TDD 不等于“每个测试首次 RED”：T1 中断恢复区分 inherited RED 与 fresh mutant validation；T4 部分 capacity/copy 测试是实现后 characterization；T5 补充 command/selftest mutation RED，native startup 替代 renderer 的偏离见上；T8 已实现行为为 characterization，新的 native identity gate、旧 navigation oracle 修正以及最终 enabled P2 有真实 RED→GREEN。原始失败、初期 fixture/scratch 错误、partial/中断 aggregate 和后续完整 GREEN 均保留，独立 tester 未倒改源码伪造 RED。详见各 task report 与 `progress.md` 历史段。

用户下一步仅决定验收及是否授权 **commit/merge/PR**（push 同样需明确授权）；未获授权不 stage/commit、不自动合并、不强行 release。Slice 2 的设计/计划/实施需另授权。此处报告完成不等于已获用户验收。

Controller 证据位于 `.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/`：`final-acceptance-report.md`、`docs-only-handoff.diff`、`docs-only-handoff-receipt.json`、before/after snapshots、`latest-document-checksums.json`。源码/runtime/build-source 前后同字节，归档 SHA 不变；hash manifest 不包含自身，历史 raw receipts 不改。
