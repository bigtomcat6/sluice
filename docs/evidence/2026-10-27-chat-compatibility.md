# Chat Completions 兼容回归证据（A / Tasks 0–4，FINAL A）

日期：2026-10-27

范围：已批准的 A Task 0–4。本文记录当前源码的离线 fake 上游结果、九组矩阵、逐 case 来源/分类/结果和剩余边界；不实施 B–E，不改变本轮已通过审核的 gateway 行为。

状态：**FINAL A**。源码基线 `20ea514c6fef414a38afef0eda7ba871fc46d18e` 加下方未提交变更；没有真实供应商、真实凭据、真实用户状态或 GUI/native 验收。本文的 PASS 只来自第 4 节 4.1 实现期命令与 4.2 最终独立检查的实际记录，不从旧日志推断；两轮结果分别标注，不互相替代。

## 1. 来源、变更与边界

| 项目 | 值 |
| --- | --- |
| Worktree | `$HOME/Git/How/How/ModelRouter/model-router-magpie-compatibility` |
| Branch | `feat/magpie-compatibility-corpus` |
| Base / HEAD | `20ea514c6fef414a38afef0eda7ba871fc46d18e`，本轮未 commit |
| Magpie 参考 | `$HOME/Git/How/How/ModelRouter/3rd-magpie`，commit `4a33cf0a986e419b93d1bb10f161291faba4e134`，只读机制参考 |
| 设计/计划 | `model-router/docs/superpowers/specs/2026-10-27-gateway-compatibility-corpus-design.md` 与同名 plan；外部只读输入，未复制进本分支 |
| 版本命名空间 | 本轮没有新增 DB、router document、control API 或 package schema 版本；仍为 DB 003、schema-4 TOML、router doc v1/v2、control API v3 |

当前分支相对 base 的未提交源文件（`git status --short`）：

```text
 M README.md
 M internal/gateway/chat_shape.go
 M internal/gateway/relay.go
 M internal/gateway/tool_delta_test.go
 M scripts/verify/main.go
?? docs/evidence/2026-10-27-chat-compatibility.md
?? internal/app/compatibility_reasoning_test.go
?? internal/app/testdata/compatibility-reasoning-mapping.json
?? scripts/verify/main_test.go
?? tests/compatibility/chat_cases/ (19 JSON)
?? tests/compatibility/chat_cases_test.go
?? tests/compatibility/controlled_test.go
?? tests/compatibility/harness_test.go
?? tests/compatibility/oracle_test.go
?? tests/compatibility/transport_test.go
```

生产源码只有 `internal/gateway/chat_shape.go` 与 `internal/gateway/relay.go` 两处最小修复；其余为测试、fixture、验证入口和文档。没有新增兼容 profile、retry/fallback、工具结果补造、消息重排、choice 放宽或生产测试环境 hook。

## 2. 分类与失败点

| 分类 | 含义 |
| --- | --- |
| `supported_preserved` | 合法响应被接受，转发内容、顺序和原始字节保持不变。 |
| `supported_transformed` | 合法响应被接受，只按已配置 reasoning field 重写指定字段；非目标字段保留原始值。 |
| `rejected_before_commit` | 失败点尚未尝试提交上游最终 status/header 就被本地安全拒绝；`upstream_calls` 可为 0（入站校验）或 1（已收到上游响应但首帧前拒绝）。 |
| `failed_after_commit` | 失败点已经尝试提交上游最终 status/header，即使 writer 返回 0 字节或内容不可见；随后明确终止，不伪造成功/DONE、不重放。取消归入此类，`terminal_state=cancelled`。 |

分类只看失败点是否已尝试上游最终 status/header 提交，不由最终 `commit_state`、可见内容或已写字节反推。`internal/gateway/commit.go` 在 `WriteHeader` 前设置 `CommitState=yes`，本地安全错误经 `commitLocal` 也可能最终持久化 `yes`；`internal/gateway/relay_test.go::TestRelayWriteFailureAfterCommit` 的 0 字节失败仍是 `failed_after_commit`。fixture 仍严格只含 spec 的顶层和 `expect` 字段，没有新增 `upstream_commit_attempted`、`upstream_content_exposed` 或其他键；这些观测只存在于 test-only Outcome。

## 3. #14、#15 与 dmg worktree 来源

| 项目 | 结论 |
| --- | --- |
| #14 nullable tool delta / committed SSE failure | merge `1030dbb1aa7fcc8b2cc13062de621b4f734d66f9`；内容等价 `af18152`；已含于 base，未重复搬补丁 |
| #15 tool-only first token / missing metrics | merge `3245941a8c29da53232062067e2b325c00e9e97b`；内容等价 `9f2a21c`；已含于 base，未重复搬补丁 |
| 实际 dmg worktree | `$HOME/Git/How/How/ModelRouter/model-router-dmg-release`，HEAD **`9f2a21c`**；包含 #14，相关路径与 #15 提交内容等价 |
| 旧 `origin/feature/macos-dmg-release` ref | tip `9ed671e`；落后且不含 #14/#15；不是本轮的 dmg worktree 证据 |

本轮没有从 dmg worktree 或旧 ref 复制源码、二进制或补丁。

## 4. 验证入口与实际结果

`scripts/verify` 的 `integration` 入口按顺序运行既有 `go test ./tests/integration -count=1` 和新增 `go test ./tests/compatibility -count=1`。`fast` 保持原范围，不运行 compatibility corpus，也不发外网。

本节区分两轮独立记录：4.1 是实现/任务期（Task 0–4）在本 checkout 上跑的定向命令；4.2 是评审与独立最终测试者（whole-change review 与 fresh final checks）在同一未提交源码上跑的最终门禁。两轮日志都在本 checkout 内可查，4.2 不复用 4.1 的结果。

### 4.1 实现/任务期记录（prior Task 4 run）

| 命令（仓库根目录） | 退出码 | 实际结果 |
| --- | ---: | --- |
| `go test ./scripts/verify -count=1`（先写测试） | 1 | 预期红：integration 缺 `go-compatibility`；证据仍是 Task 0 旧状态 |
| `go test ./tests/compatibility -count=1 -v` | 0 | 19/19 fixture PASS；Go 控制的 stream error、cancel、oversize、invalid input、usage、route freeze 全部 PASS；0 skip |
| `go test ./internal/app -run '^TestCompatibilityReasoningMapping$' -count=1 -v` | 0 | `supported_transformed` mapping case PASS；真实 handler/Relay/store，loopback fake upstream |
| `go test ./internal/gateway ./internal/upstream -count=1` | 0 | 两个包 PASS；保留 identity、slow-writer、idle/total 等 owner 回归 |
| `go run ./scripts/verify integration` | 0 | `go-integration` PASS 57.375s；`go-compatibility` PASS 3.694s；`verify: entry=integration OK` |
| `go test ./scripts/verify -count=1`（实现后） | 0 | verifier 契约、`fast` 范围、19 个 fixture 与证据逐 case 行 PASS |

所有命令使用离线环境：`GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOFLAGS=-mod=readonly`，测试自身使用临时 HOME/config/state、合成 token 和 loopback fake。`go version` 为 `go1.27.1 darwin/arm64`，`go.mod` 仍声明 `go 1.25.0`；这不是 Go 1.25 全矩阵。

4.1 期间 `go run ./scripts/verify fast` 与 `go run ./scripts/verify race` 未由实现者运行；它们属于其后的最终门禁，结果见 4.2。4.1 的 integration 数值不得当作 4.2 的结果。

### 4.2 最终独立检查记录（final gate）

在同一源码与同一未提交变更上，whole-change review（`ses_e81bbae0affe6kANgfpdAZMCDz`）结论为 No material findings、Spec PASS、Quality PASS；独立最终测试者（`ses_e81bb7254ffeqGC01sAvdEzxLh`）在专用离线环境重新运行下列命令，报告源码文件与哈希在前后完全不变（未 stage、未 commit）。日志位于 `.superpowers/sdd/2026-10-27-gateway-compatibility-corpus/final-validation-logs/`，报告为同级 `final-validation-report.md`。

| 检查 | 命令（仓库根目录） | 退出码 | 实际结果 | 日志 |
| --- | --- | ---: | --- | --- |
| 1 verifier | `go test ./scripts/verify -count=1` | 0 | `ok local-llm-router/scripts/verify 0.014s` | `final2-01-go-test-scripts-verify.log` |
| 2 fast | `go run ./scripts/verify fast` | 0 | `PASS go-internal`（14 包，1m20.795s，1 包 `[no test files]`）+ `PASS bun-tui`（284 pass / 0 fail，13 文件，25966 expect）；`verify: entry=fast OK` | `final2-02-verify-fast.log` |
| 3 integration | `go run ./scripts/verify integration` | 0 | `PASS go-integration (42.936s)`；`PASS go-compatibility (2.874s)`；两步均 PASS；`verify: entry=integration OK` | `final2-03-verify-integration.log` |
| 4 focused race | `go test -race ./internal/gateway ./tests/compatibility -count=1` | 0 | 两包 PASS（14.006s / 15.684s），无 race 报告 | `final2-04-race-gateway-compatibility.log` |
| 5 app mapping | `go test ./internal/app -run '^TestCompatibilityReasoningMapping$' -count=1 -v` | 0 | `--- PASS: TestCompatibilityReasoningMapping (0.02s)` | `final2-05-app-mapping.log` |
| 6 diff hygiene | `git diff --check` | 0 | 无空白/空行错误（最终测试者执行两次） | 报告 §4 |
| 7 format | `gofmt -l`（仅 11 个 touched/new Go 文件） | 0 | 输出为空；未做全仓格式化 | 报告 §4 |

支持性（非门禁）运行：`final2-06-test-lists.log` 列出 130 个 `Test…` 与 1 个 `Fuzz…` 符号；`final2-07-counts-v.log` 为 117 `=== RUN` / 117 `--- PASS`（18 个顶层断言）、0 个失败、0 SKIP（其中出现的 `FAIL_result` 只是“应拒绝 FAIL 结果”的子测试名，不是失败）。`TestChatCases` 覆盖 19/19 fixture。`final2-state-after.txt`、`final2-loghashes.txt` 与 `run2-runner.sh` 记录哈希、环境与 runner；日志内的 `env:` 行显示 `env -i`、临时 HOME/TMPDIR/GOTMPDIR、`GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOFLAGS=-mod=readonly GOENV=off`，仅复用 tools 缓存。

4.1 与 4.2 的区别：4.1 是逐任务实现期检查（含先红后绿的定向运行，以及当次 `go test ./tests/compatibility -v`、gateway/upstream、app mapping）；4.2 是最终门禁在评审后对同一源码重跑的 fresh fast/integration/verifier/focused-race/mapping。两者互为独立记录，4.2 不把 4.1 的退出码或耗时改写为自己的数值。

以下仍是明确的 NOT_RUN：完整 `go run ./scripts/verify race`（最终门禁只跑了上面第 4 条的 focused race，不是 `race` 入口）；GUI `bun run check`/`build`、Rust `cargo test`/`clippy`/`fmt`（未改 `apps/gui` 或 `apps/gui/src-tauri`）；`platform` 入口与 native TUI 打包；`live`/真实 Core/真实供应商/服务/安装/发布；Go 1.25 全矩阵（仅安装 `go1.27.1`）。这些不由 4.2 的 PASS 覆盖，也不得由本轮 integration 或 focused race 反推。

## 5. 九组矩阵与逐 case 证据

每行依次为 case/test、分类、来源/参考、当前预期与结果。结果来自第 4 节实际命令：fixture/controlled 的逐 case 运行属于 4.1，最终门禁在 4.2 对同一源码重跑了 corpus 与相关包；两处都通过，没有把 4.1 数值写成 4.2 的结果。

### M1 — SSE 帧、顺序与终止

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `role-empty-usage-done` | `supported_preserved` | Task-1 fixture；Magpie `translate_stream_test.go` role/usage 机制 | PASS：role-only、空 delta、usage-only、`[DONE]` 顺序和原始 usage 保持；1 次本地 fake 调用 |
| `crlf-multiline-data` | `supported_preserved` | Task-1 fixture；Magpie `translate_stream_test.go` 帧处理机制 | PASS：CRLF、多行 `data` 原始帧和内容保持；1 次调用；无伪造 DONE |

### M2 — 工具 delta 组装与 identity

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `nonstream-arguments-precision` | `supported_preserved` | Task-1 fixture；Magpie `translate_stream_test.go` arguments 机制 | PASS：`9007199254740993`、Unicode、`\u`/`\n`/`\"`/`\\` 原始 token 保持；1 次调用 |
| `stream-arguments-unicode-split` | `supported_preserved` | Task-1 fixture；Magpie `translate_stream_test.go` 分片机制 | PASS：Unicode 与转义跨分片，逐帧 token 和拼接结果精确；1 次调用 |
| `tool-arguments-only` | `supported_preserved` | Task-2 fixture；Magpie `translate_stream_test.go` 参数续传 | PASS：首帧 identity，后续仅 arguments；原始字节保持；1 次调用 |
| `tool-without-function-delta` | `supported_preserved` | Task-2 fixture；Magpie `translate_stream_test.go` 省略片段 | PASS：整个 `function` 省略不中断，参数按 index 拼接；1 次调用 |
| `interleaved-tools` | `supported_preserved` | Task-2 fixture；Magpie `translate_stream_test.go` 并行 id 机制 | PASS：index 0/1 交错，按 index 独立拼接；1 次调用 |
| `repeated-same-id` | `supported_preserved` | Task-2 fixture；Magpie `translate_stream_test.go` 重复 id 机制 | PASS：重复相同 id/name 和 null 续传不被当作新调用；1 次调用 |
| `conflicting-id-first-frame` | `rejected_before_commit` | Task-2 fixture；Magpie identity 机制对照，不采纳其容忍政策 | PASS：预期协议冲突；本地 502、1 次 fake 调用、`failed`/`yes`、无 DONE |
| `conflicting-id-after-prefix` | `failed_after_commit` | Task-2 fixture；Magpie identity 机制对照 | PASS：预期已提交后失败；HTTP 200、仅合法前缀、`failed`/`yes`、无 DONE |
| `conflicting-name-after-prefix` | `failed_after_commit` | Task-2 fixture；Magpie identity 机制对照 | PASS：预期已提交后失败；name 冲突同样安全终止；无 DONE |

### M3 — 单 choice 与严格 index

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `reject-request-n-greater-than-one` | `rejected_before_commit` | Task-2 fixture；Magpie 宽松 index 对照，明确不采纳 | PASS：预期拒绝；HTTP 400、0 次上游调用、无 durable row、`unsupported_parameter` |
| `reject-response-index-one` | `rejected_before_commit` | Task-2 fixture；Magpie `KeepsOnlyChoiceIndexedOne` 对照，不采纳 | PASS：预期拒绝；首帧前本地 502、1 次调用、`failed`/`yes`；不选择 index 1 |
| `reject-response-string-index` | `rejected_before_commit` | Task-2 fixture；Magpie `AcceptsStringChoiceIndex` 对照，不采纳 | PASS：预期拒绝；字符串 index 本地 502、1 次调用、`failed`/`yes` |
| `reject-response-multiple-choices` | `rejected_before_commit` | Task-2 fixture；Magpie first-choice 对照，不采纳 | PASS：预期拒绝；多 choices 本地 502、1 次调用；不随便选第一项 |

### M4 — reasoning 原样、映射与扩展

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `reasoning-raw-extension` | `supported_preserved` | Task-2 fixture；Magpie `chat_inbound_reasoning_test.go` 机制 | PASS：`reasoning_content`、details、signature、大整数和未知扩展逐 token 保持 |
| `unknown-extension-precision` | `supported_preserved` | Task-2 fixture；无 Magpie 直接对应 | PASS：顶层/delta 扩展、`\u` 拼写和大整数保持；1 次调用 |
| `reasoning-mapping` | `supported_transformed` | Task-2 `internal/app/testdata` fixture 与 `TestCompatibilityReasoningMapping`；Magpie mapping 机制 | PASS：只把配置字段改名为 `reasoning_content`，details/扩展原值保留；真实 handler/Relay/store；无生产环境 hook |
| `reasoning-collision-owner` | `rejected_before_commit` | Task-0/3 基线；无 Magpie 直接对应；gateway owner tests | PASS：预期拒绝；collision 走既有安全错误路径；不猜测优先级 |

### M5 — 入站校验与零派发

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `admission-duplicate-key` | `rejected_before_commit` | Task-1 fixture；无 Magpie 直接对应 | PASS：预期拒绝；HTTP 400、0 次调用、无 durable row、`duplicate_field` |
| `duplicate-field` | `rejected_before_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期拒绝；HTTP 400、0 次调用、无 durable row |
| `invalid-utf8` | `rejected_before_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期拒绝；HTTP 400、0 次调用、安全 code、无 row |
| `orphan-tool-history` | `rejected_before_commit` | Task-3 controlled driver；Magpie `chat_tool_pairing_test.go` 配对机制对照，不补造 | PASS：预期拒绝；HTTP 400、0 次调用、无 row |
| `unsupported-content-part` | `rejected_before_commit` | Task-3 controlled driver；Magpie 消息形状机制对照，不补造 | PASS：预期拒绝；HTTP 400、0 次调用、无 row |
| `http-content-type` | `rejected_before_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期拒绝；HTTP 415、0 次调用、无 row |
| `request-body-too-large` | `rejected_before_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期拒绝；HTTP 413、0 次调用、无 row |

### M6 — 上游错误、截断与提交边界

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `failed-after-prefix` | `failed_after_commit` | Task-1 fixture；Magpie `stream_error_shape_test.go` 机制 | PASS：预期截断失败；HTTP 200、仅前缀、`failed`/`yes`、`stream_failed`、无 DONE |
| `json-200-error-envelope` | `rejected_before_commit` | Task-3 controlled driver；Magpie 错误形状机制 | PASS：预期拒绝；HTTP 200 envelope 变本地 502、1 次调用、无 payload 泄漏、`failed`/`yes` |
| `sse-error-before-commit` | `rejected_before_commit` | Task-3 controlled driver；Magpie 错误形状机制 | PASS：预期拒绝；首帧前本地 502、无 payload 泄漏、`stream_failed`、无 DONE |
| `sse-error-after-prefix` | `failed_after_commit` | Task-3 controlled driver；Magpie 错误形状机制 | PASS：预期已提交后失败；200 仅前缀、typed abort、`failed`/`yes`、无 DONE |
| `truncated-before-commit` | `rejected_before_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期拒绝；本地 502、clean transport、`failed`/`no`、无 DONE |
| `truncated-after-prefix` | `failed_after_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期已提交后失败；200 仅前缀、typed abort、`failed`/`yes`、`stream_truncated` |
| `committed-sse-abort-real-core` | `failed_after_commit` | Task-1 real-Core regression `TestCommittedSSEAbortKeepsDurableOutcome` | PASS：预期已提交后断线；部分前缀、私有 payload 不转发、`failed`/`yes`、无 DONE |

### M7 — usage 缺失、合法零与非法计数

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `usage-missing-all-null` | `supported_preserved` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：响应成功、`missing`，prompt/cached/output 均为 NULL，不写 0 |
| `usage-literal-zero-complete` | `supported_preserved` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：`complete`，三个计数均为已知 0，不误判 missing |
| `usage-invalid-all-null` | `supported_preserved` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：响应成功、`invalid`，三个计数均为 NULL，不被其他字段掩盖 |

### M8 — 取消、慢下游与资源边界

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `cancel-after-commit` | `failed_after_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期取消；上游 context 关闭、仅前缀、`cancelled`/`yes`、1 次调用、无 DONE |
| `event-too-large-before-commit` | `rejected_before_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期拒绝；1 MiB 事件边界、本地 502、`failed`/`no`、无泄漏 |
| `event-too-large-after-prefix` | `failed_after_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期已提交后失败；200 仅前缀、typed abort、`failed`/`yes`、无泄漏 |
| `nonstream-body-too-large-before-commit` | `rejected_before_commit` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：预期拒绝；32 MiB body 边界、本地 502、`failed`/`no`、不缓存大字符串 |
| `slow-downstream-writer-owner` | `failed_after_commit` | Task-0/3 基线；真实 owner `internal/gateway/relay_test.go::TestRelaySlowDownstreamWriteDoesNotHang` | PASS：预期在既有 write deadline 终止；保留为 gateway owner 回归，不重复 30 秒 full-stack 场景 |
| `idle-bounds-owner` | `failed_after_commit` | Task-0/3 基线；真实 owner `internal/gateway/relay_test.go::TestRelayIdleAndTotalBounds/idle` | PASS：预期已提交后 idle 超时终止；首帧后 `CodeUpstreamTimeout`，保留为 gateway owner 回归 |
| `total-bounds-owner` | `rejected_before_commit` | Task-0/3 基线；真实 owner `internal/gateway/relay_test.go::TestRelayIdleAndTotalBounds/total` | PASS：预期拒绝；无首帧，`CodeUpstreamTimeout` 且 commit=no，保留为 gateway owner 回归 |

### M9 — 请求冻结路由

| Case/test | 分类 | 来源/参考 | 当前预期与结果 |
| --- | --- | --- | --- |
| `route-frozen-across-switch` | `supported_preserved` | Task-3 controlled driver；无 Magpie 直接对应 | PASS：控制切换成功到 generation 2；旧流仍为 `compat`/wire A/generation 1；第二 provider 0 次调用 |
| `hot-switch-integration-suite` | `supported_preserved` | Task-0 基线；Task-4 `go run ./scripts/verify integration` | PASS：既有 frozen begin/switch/no-replay integration suite 随本轮 integration 实际通过 |

## 6. G1–G10 关闭情况

| Gap | 关闭证据 |
| --- | --- |
| G1 完整流序列 | `role-empty-usage-done` 与 `crlf-multiline-data` fixture PASS |
| G2 省略整个 `function` | `tool-without-function-delta` PASS |
| G3 重复同一 id/index | `repeated-same-id` PASS |
| G4 identity 冲突 | gateway identity guard + 3 个 fixture；红后绿，首帧和已提交后均安全失败 |
| G5 字符串 choice index | `reject-response-string-index` PASS；不选择任何 choice |
| G6 非流式 HTTP 200 error envelope | `json-200-error-envelope` controlled case PASS |
| G7 工具历史/入站零派发 | `admission-duplicate-key` + `TestChatInvalidInputNoDispatch` 6 个子测试；0 次调用、无 row |
| G8 usage 端到端 | missing/NULL、literal-zero/complete、invalid/NULL 三个 controlled case PASS |
| G9 取消/边界独立 driver | cancel、event、body、slow-writer owner 证据 PASS；调用数在 stop/join 后采样 |
| G10 冻结路由 | `route-frozen-across-switch` 与既有 integration suite PASS |

没有未关闭的 A 范围内产品缺陷。预期拒绝、已提交后失败和本地安全错误均按失败点记录，没有被记成产品故障。

## 7. 明确未覆盖/剩余限制

- 没有真实供应商或 live 请求；没有证明任何供应商完整兼容、真实 cache/reasoning 或限流行为。
- 没有 full HTTP/2 语义矩阵；committed abort 只接受本 corpus 覆盖的 HTTP/1.1 typed truncation。
- slow writer、idle/total 仍由 gateway owner 测试证明；没有在 compatibility 层复制 30 秒生产 write deadline。
- `reasoning-mapping` 因 schema-4 custom provider 不暴露 `reasoning_field`，只在 `internal/app` 用既有内部注入测试；generic corpus 不包含该 case。`fast` 的完整 `./internal/...` 覆盖它，`integration` 覆盖 19 个 generic fixture。
- route freeze 用例只证明在流中切换后旧请求仍完成于旧 provider/model/generation；没有发送切换后的第二个请求。
- 没有 native/GUI/Rust/physical UI/package/release 验收；没有 B–E，也没有新的 DB/router/control/package 版本。
- 当前 Go 为 1.27.1，`go.mod` 为 1.25.0；没有声明 Go 1.25 全矩阵。
- `go run ./scripts/verify fast` 与 focused race 已在最终门禁实际通过（第 4.2 节，日志 `final2-02`、`final2-04`）；**完整 `go run ./scripts/verify race` 入口仍未运行**，不得把 focused race 或 `fast` 结果替代它。
- `platform`、native TUI 打包、GUI/Rust 检查、`live`/真实供应商与 Go 1.25 全矩阵仍未运行，理由见第 4.2 节末尾与上方边界；本轮不据此声明对应验收。

## 8. 文档与链接检查

本文引用的 `tests/compatibility`、`internal/app/testdata`、`internal/gateway`、`internal/app`、`scripts/verify` 路径和第 4 节日志均在本 checkout 实际存在。第 4.2 节的最终门禁日志与报告位于被 `.superpowers/sdd/.gitignore` 忽略的 SDD 目录（`.superpowers/sdd/2026-10-27-gateway-compatibility-corpus/`），随 worktree 保留但不进入源码变更。README 的 `docs/evidence/2026-10-27-chat-compatibility.md` 相对链接指向本文。没有引用不存在的 plan/spec 相对路径；外部 spec/plan 只记录绝对来源，未复制。
