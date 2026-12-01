# Manual OpenCode Live Tests Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 macOS 上提供每次人工确认后才执行的真实 OpenCode CLI → ModelRouter 测试，基础成功后才允许提供商切换、上下文连续性与缓存观测高阶测试，并限制请求、隔离密钥和清理进程。

**Architecture:** Python 标准库工具先生成不可复用的测试计划，再通过终端确认启动专用 Router 与 OpenCode。仅监听 loopback 的预算网关位于 CLI 和 Router 之间，对每次请求计数并观测流；Router 继续直连获批供应商的 HTTPS API。结果结合 CLI JSON、网关结构观测和现有 API-2 快照，不修改生产 Router。

**Tech Stack:** Python 3.12+ 标准库（本机 3.12.10），macOS `sandbox-exec`，已交付的 Router/Core + TUI 包，OpenCode CLI 1.18.35；Python unittest，无新增 pip/npm/Go 依赖。

**Spec:** [设计文档](../specs/2026-10-10-manual-opencode-live-tests-design.md)

**Status:** 用户确认后采用推荐的 Native 方式实现。离线套件 49 项通过；真实 CLI + 本地合成 API 的 17 个场景通过。独立审阅的四项 Important 已由回归测试复现并修复。用户随后明确批准本会话聊天授权方式，真实基础测试完成 10 PASS、1 FAIL；高阶未开始，详见 live-validation 记录。

2026-10-10 范围更新：按用户要求加入提供商切换、上下文连续性和缓存观测，并要求基础失败时高阶不开始；Task 6 为该增量，原离线 qualification 顺延为 Task 7。此前基础用例的生产 Go 测试通过，不等于本工作流已经实现。

## Global Constraints

- 优先 macOS；Windows 原生测试暂时搁置。
- 三家均使用 DeepSeek V4.1 Flash，思考程度固定为用户指定的 `low`。不改为关闭思考，也不依赖供应商默认值。
- 私有密钥文件为 `$HOME/Git/How/How/ModelRouter/.env`，变量名是 `OPENCODE`、`COMMANDCODE`、`DEEPSEEK`，保留这些名称。
- 建立本地手动入口；不加入默认测试、CI、定时任务或自动重试。
- 设计获批、实现获批和某一次真实测试获批是不同阶段。前两个阶段不授权付费调用。
- 每个场景单独生成计划、确认并执行，默认不一键运行三家全部场景。
- 一次确认仅覆盖该计划中列出的场景及预算；计划、二进制、配置或 fixture 改变时，必须重新准备并确认。
- 不提供 `--yes`、长期允许环境变量或继承上次确认的功能；代理不得替用户输入确认编号，也不得构造伪造的终端输入。
- 不在计划、错误、日志、报告、命令行参数或模型提示中输出 key；也不记录 key 的哈希。
- 不修改真实 `opencode.json`、auth 文件、Router 服务、数据库或用户项目文件。
- 缺少 usage 时保留 unknown；不把未知缓存 token 写成 0，不推断缓存命中，也不自动估计费用。
- 基础测试必须成功才开始高阶测试；参与切换的两家 provider 各自 smoke、stream、continuation、tools 均为真实 PASS，清理成功，版本/配置身份匹配。
- 不发布、不推送、不合并主分支，也不替换既有已交付包。

## Review Focus

- `dist/current` 或 OpenCode 的符号链接在准备后被替换：执行前比较解析路径、文件身份和内容哈希，变化时拒绝；Task 1/2 的 `test_identity_change_requires_new_plan` 固定此行为。
- 恶意、损坏或过宽权限的 dotenv：安全打开普通文件，严格解析、拒绝重复/插值，不泄露出错行；Task 2 的 `test_dotenv_never_executes_or_echoes_values` 固定此行为。
- 并发请求、重试或辅助模型请求超过预算：原子计数，超额请求零转发，失败也消耗已占用额度；Task 3 的 `test_concurrent_retry_budget_is_hard` 固定此行为。
- 用户取消、下游断开或上游一直不结束：停止本次资源，终端/报告返回且不误杀他人进程；Task 4 的 `test_timeout_reaps_only_owned_group` 固定此行为。
- CLI exit 0 但 Core 记录未完成、错误或 unavailable：不标为 PASS，不将未知 usage 补零；Task 5 的 `test_zero_exit_without_terminal_core_evidence_is_not_pass` 固定此行为。

---

## File Structure and Shared Data

全部新增 Python 文件位于 `scripts/live_opencode/`；`scripts` 可使用 Python namespace package，不为其他脚本添加导入副作用。

| 文件 | 职责 |
| --- | --- |
| `__init__.py`, `__main__.py` | 无副作用导入；只暴露 `plan` 和 `run` 两个入口 |
| `contract.py` | dataclass、固定预算和结构校验 |
| `plan.py` | profile、工具身份、fixture/提示词及计划摘要 |
| `approval.py` | 真实 TTY 确认、独占消费标记 |
| `dotenv.py` | 有界安全密钥读取，不执行 dotenv |
| `fixture.py` | 临时私有目录、Router/OpenCode 配置与子进程环境 |
| `gateway.py` | 固定 loopback 转发、请求预算、SSE 观测与取消 |
| `processes.py` | 专属进程组、deadline、停止与回收 |
| `runner.py` | 初始化、readiness、场景执行、Core 快照和退出清理 |
| `evidence.py` | 有界 CLI/SSE JSON 结构解析与脱敏 |
| `report.py` | 场景断言、PASS/FAIL/PARTIAL/NOT_RUN、原子报告 |
| `prerequisites.py` | 私有证据索引、最近基础结果、版本匹配和高阶门槛 |
| `switching.py` | 本次 Core 的控制切换、SSE 触发和高阶场景阶段执行 |
| `tests/test_*.py` | 自动化离线回归；不调用真实供应商 |
| `tests/synthetic_cli.py` | 显式运行的真实 CLI + 打包 Router + 模拟上游检查 |
| `configs/live-opencode-profiles.json` | 三家无密钥 profile 与容量来源 |
| `tests/fixtures/live-opencode/marker.txt` | 无密钥的工具测试模板；执行时加当次随机标记 |
| `docs/live-opencode-tests.md` | 命令、授权规则、报告含义和清理操作 |

共享类型统一在 `contract.py` 定义，后续任务不得各自重定义：

- `ProviderSpec(id, key_env, base_url, model, context_limit, output_limit, effort, session_header, sources)`，effort 只能为 `low`。
- `CaseSpec(id, max_requests, max_output_tokens, timeout_seconds, prompts, fixture_digest, allow_read, stages)`；基础场景 stages 为空，高阶按 StageSpec 列表执行。
- `ToolIdentity(path, resolved_path, sha256, version, commit)`；OpenCode 的 commit 可为 null，但 version 必须为 `1.18.35`。
- `PackageIdentity(root, manifest_sha256, build_info_sha256, archive_sha256, files_sha256, core, tui_sha256)`；core 为 `ToolIdentity`，其余摘要绑定整个实际包及原生验证身份。
- `Plan(schema_version, run_id, created_at, providers, case, package_identity, opencode_identity, env_file, profiles_sha256, workflow_sha256, report_dir, prerequisite_refs, digest)`，schema_version=1；providers 为基础场景的一家或高阶的有序 A/B 两家，prerequisite_refs 为基础场景空列表或高阶绑定的前置报告。
- `PrerequisiteRef(run_id, report_path, report_sha256, compatibility_digest)`；`GateResult(ok, blockers, refs)`。兼容摘要绑定包/CLI/workflow/profile/low/场景模板及 dotenv 绝对路径，不包含 key。
- `StageSpec(id, provider_id, prompt, switch_trigger)` 定义每阶段顺序；`SwitchEvent(trigger, previous, current, generation, detected_at, confirmed_at, ok)` 只包含安全结构。
- `Authorization(run_id, plan_digest)`，只由确认模块生成；测试可在进程内 mock 确认模块，不暴露公共绕过参数。
- `Evidence(cli_exit_codes, cli_events, gateway_events, core_snapshot, switch_events, history_assertions, failure_code, elapsed_seconds, cleanup, stage_results)`，只保留可安全输出的结构字段；每个计划阶段必须独立通过。
- `CleanupResult(ok, owned_processes_reaped, private_fixture_removed, failure_codes)`。
- `Report(status, run_id, plan_digest, assertions, request_count, usage, elapsed_seconds, identities, cleanup, evidence_origin, compatibility_digest, prerequisite_refs, switch_events, cache_observations)`。缓存观测为 observed_hit / observed_miss / unknown，独立于路由判定。

所有公开 JSON 用递归重复键拒绝器解析；不接受 NaN/Infinity。计划最多 64 KiB、profile 最多 64 KiB、dotenv 最多 64 KiB、请求体最多 1 MiB、响应累计最多 8 MiB、CLI stdout/stderr 合计最多 8 MiB、Core 快照最多 512 KiB、JSON 深度最多 64。大小/深度越界均停止并返回内容无关的错误码，不打印原始数据。

## Task 1: Offline plan, profiles and identities

**Files:** Create `contract.py`, `plan.py`, `__init__.py`, `__main__.py`, `tests/test_plan.py`, `configs/live-opencode-profiles.json`, `tests/fixtures/live-opencode/marker.txt`; Modify `.gitignore`.

**Interfaces:**
- Produces `load_profiles(path: Path) -> dict[str, ProviderSpec]`.
- Produces `capture_identity(package: Path, opencode: Path) -> tuple[PackageIdentity, ToolIdentity]` and `verify_identity(plan: Plan) -> None`.
- Produces `create_plan(repo: Path, provider_id: str, case_id: str, package: Path, opencode: Path, env_file: Path, *, target_provider_id: str | None = None) -> Plan` and `load_plan(path: Path) -> Plan`.
- Produces `workflow_digest(repo: Path) -> str` and `write_plan(plan: Plan) -> Path`.

- [ ] **Step 1: Write failing plan tests.** `test_plan_does_not_read_env_or_start_network` uses an unreadable sentinel dotenv and network/process-start traps; `test_provider_wire_ids_and_low` asserts the three exact IDs/URLs/key variables from the spec; `test_case_budgets` asserts smoke/stream=(1,1024,120), continuation=(2,2048,180), tools=(3,4096,180), switch-context=(3,2048,240), switch-stream=(2,2048,240), switch-tools=(3,4096,240); `test_identity_change_requires_new_plan` replaces a symlink target/byte and expects refusal; `test_duplicate_or_oversized_plan_rejected` injects nested duplicate keys, NaN and >64 KiB JSON.
- [ ] **Step 2: Run RED.** `python3 -m unittest discover -s scripts/live_opencode/tests -p test_plan.py -v`; expected missing implementation failure, not a skipped test.
- [ ] **Step 3: Implement the interfaces.** Canonical sorted UTF-8 JSON with digest excluded from its own digest; UUID run IDs; private exclusive report directory. Default paths resolve repo-relative outer `.env` and `../dist/current`, with explicit path flags supported. Resolve executable identities, validate the package's actual file set/checksums and BUILD_INFO native evidence before using it; read-only `router version` and `opencode --version` may inspect tools, but never read keys or call providers. Bind workflow Python source files/profile/template hashes. No capacity discovery or auth reads.
- [ ] **Step 4: Run GREEN and the CLI dry plan against synthetic tool identities.** Assert no network calls, dotenv opens or service launches; unknown provider/case and unsupported versions exit 2.
- [ ] **Step 5: Make a focused local commit on the execution branch.** `feat: add offline OpenCode test planning`; include the necessary `.gitignore` entries (`.env`, `.router-live-tests/`, local profile overrides, `__pycache__/`) and only Task 1 files. Do not add private inputs or change `main`.

## Task 2: One-time confirmation and secret isolation

**Files:** Create `approval.py`, `dotenv.py`, `fixture.py`, `tests/test_approval.py`, `tests/test_fixture.py`.

**Interfaces:**
- Consumes Task 1 `Plan`, `verify_identity` and digests.
- Produces `confirm_once(plan: Plan) -> Authorization` using `/dev/tty` and `O_CREAT|O_EXCL` consumption marker.
- Produces `read_selected_key(path: Path, env_name: str) -> str` and `create_fixture(plan: Plan, keys: dict[str,str]) -> RunFixture`.
- `RunFixture` carries private paths, exact Router/OpenCode argv and separately allowlisted child environments; it supports `close() -> bool`.
- Produces `render_router_config(plan: Plan, data_port: int, control_port: int, state: Path) -> str` and `render_opencode_config(plan: Plan, gateway_port: int, token_file: Path, fixture_dir: Path) -> dict`.

- [ ] **Step 1: Write failing approval/fixture tests.** `test_no_tty_or_wrong_id_has_zero_side_effects` asserts no key read, service spawn, dispatch or consumption; `test_plan_consumed_once_under_concurrency` admits exactly one consumer; `test_identity_change_requires_new_plan` rechecks at confirmation; `test_dotenv_never_executes_or_echoes_values` covers `$(...)`, backticks, `${...}`, duplicates, invalid quotes, UTF-8 failure and error-line sentinels; `test_dotenv_symlink_permissions_and_size_rejected` covers nonregular files, symlinks, group/world permissions and >64 KiB; `test_cli_env_excludes_provider_keys` asserts all three absent while Router receives only plan.providers; a basic run receives exactly one key, an advanced run exactly the listed A/B keys.
- [ ] **Step 2: Run RED.** `python3 -m unittest discover -s scripts/live_opencode/tests -p 'test_*fixture.py' -v` and `python3 -m unittest discover -s scripts/live_opencode/tests -p test_approval.py -v`.
- [ ] **Step 3: Implement safe confirmation and secret loading.** Confirm final plan ID only after digest/identity checks. Atomically consume before key reads; subsequent failure consumes the plan. Open dotenv with no-follow and fstat regular/current-owner/mode 0400-or-0600 checks; reject insertion/expansion syntax, parse literal assignment and single/double quotes, tolerate blank unselected keys. Do not record secret hashes. Router TOML uses only `{env:<selected variable>}` and only the planned providers/models (one basic provider or advanced A/B), `body.reasoning_effort="low"`, explicit output cap, and Go `x-opencode-session="{session}"` header.
- [ ] **Step 4: Implement isolated client configuration and GREEN.** OpenCode gets only local Router model with `variants.low.reasoningEffort="low"`, `interleaved.field="reasoning_content"`, local Router small_model, explicit agent, title/share/update/compaction disabled, no MCP/LSP/plugins, and fixture-only read permission in tools and switch-tools cases. CLI environment uses isolated HOME/XDG/config/DB and model-fetch/project-config/update disabling flags. Validate generated Router TOML via `router config check` using synthetic credentials only. Templates/configs/tokens are mode 0600, directories 0700; no user files altered.
- [ ] **Step 5: Make a focused local commit.** `feat: require one-time confirmation and isolate test credentials`.

## Task 3: Atomic request budget and streaming gateway

**Files:** Create `gateway.py`, `evidence.py`, `tests/test_gateway.py`, `tests/test_evidence.py`.

**Interfaces:**
- Produces `Budget(max_requests: int)` with `reserve() -> bool` and accepted/rejected counters under one lock.
- Produces `start_gateway(router_port: int, token: str, plan: Plan, deadline: float) -> Gateway`; `Gateway` has `port`, `events`, `close() -> bool`.
- Produces `parse_cli_event(line: bytes, marker: str) -> dict | None`, `observe_sse(data: bytes) -> list[dict]`, and bounded stateful `EventCollector`.
- Gateway events carry counter index, hashed session reference, user/tool role summary, stream flag, HTTP status, stream/delta counts, finish reason and known usage; not full text, tool args, auth headers or response errors.

- [ ] **Step 1: Write failing loopback tests.** `test_concurrent_retry_budget_is_hard` sends ten concurrent requests to a budget of three and asserts exactly three forwards; `test_failed_forward_still_consumes_budget`; `test_invalid_token_path_or_model_never_forwards`; `test_first_sse_chunk_reaches_client_before_upstream_finishes`; `test_disconnect_and_deadline_cancel_stream`; `test_oversized_chunked_or_ambiguous_body_rejected`; `test_evidence_discards_secret_error_and_reasoning_text` preserves structure/own marker flags but excludes planted secret strings.
- [ ] **Step 2: Run RED.** `python3 -m unittest discover -s scripts/live_opencode/tests -p test_gateway.py -v` and corresponding `test_evidence.py`; network fixtures are literal loopback only.
- [ ] **Step 3: Implement the gateway.** Bind `127.0.0.1:0`, use fixed upstream `127.0.0.1:<router_port>`, exact `/test/v1/chat/completions` and models paths, reject absolute URLs/query/extra paths, transfer-encoding and ambiguous content-length. Validate auth/body/model=`router` before reservation; token comparison constant-time. Preserve agreeing legal session aliases, stream bytes with prompt flushing, strip hop-by-hop headers, no redirect/retry behavior. Never expose control routes or arbitrary targets. Hard deadline and response-size overflow close forwarding.
- [ ] **Step 4: Implement bounded parsers and GREEN.** Parse incremental SSE independent of TCP chunking, including usage-only frames and `[DONE]`; unknown fields discarded. Count nonempty text deltas separately from socket chunks. CLI session IDs may be retained in memory for continuation but reports contain only approved safe structure. Invalid/oversized input returns fixed error codes.
- [ ] **Step 5: Make a focused local commit.** `feat: enforce live-test request budgets and observe streaming`.

## Task 4: Owned process lifecycle and OpenCode scenario runner

**Files:** Create `processes.py`, `runner.py`, `tests/test_processes.py`, `tests/test_runner.py`.

**Interfaces:**
- Consumes `Authorization`, `RunFixture`, `Gateway`, `EventCollector` and validated `Plan`.
- Produces `OwnedProcess(argv: list[str], cwd: Path, env: dict[str,str], deadline: float)` with `start()`, bounded `collect()`, and `stop(grace_seconds: float) -> bool`.
- Produces `run_authorized(plan: Plan, authorization: Authorization, *, private_test_fixture: RunFixture | None = None) -> Evidence`; test fixture injection is an in-process test seam, not a public live CLI flag.
- Produces `fetch_snapshot(control_port: int, token: str, deadline: float) -> dict` and `execute_case(plan: Plan, fixture: RunFixture, gateway: Gateway, deadline: float) -> list[int]`.

- [ ] **Step 1: Write failing owned-process tests.** `test_timeout_reaps_only_owned_group` creates an owned parent/grandchild plus unrelated sentinel; `test_startup_failure_before_cli_has_zero_dispatch`; `test_core_identity_or_auth_mismatch_never_launches_cli`; `test_cli_output_limit_stops_process`; `test_router_gets_30_second_drain_then_owned_kill`; `test_continuation_reuses_cli_session`; `test_signal_cleanup_preserves_report_and_user_state`; no shell commands read real env/auth.
- [ ] **Step 2: Run RED.** `python3 -m unittest discover -s scripts/live_opencode/tests -p test_processes.py -v` and corresponding `test_runner.py`.
- [ ] **Step 3: Implement owned lifecycle and readiness.** Use `subprocess.Popen(..., start_new_session=True)` with argv arrays/no shell, monotonic total deadline, bounded stdout/stderr collection, SIGTERM and owned PGID-only escalation, reap and group-absence checks. Reserve distinct allowed ports 1024–65535 for Router; release just before launch and treat bind races as failure. Require the owned Core's authenticated API-2 snapshot with matching `core_build`, `ready=true` and selected provider/endpoint before CLI launch; never attach to an existing Core based only on `/healthz`.
- [ ] **Step 4: Implement scenario execution and GREEN.** Run `opencode run --pure --format json --model local-router-test/router --variant low --agent router-test --dir <fixture>` with explicit title; continuation second invocation uses the first CLI session via `--session`. All prompts/markers come from the approved plan. Tools only read the one synthetic file. Wrap CLI in macOS `sandbox-exec` allowing loopback network only; Router retains actual HTTPS access. Prove sandbox denial with an offline non-loopback connection oracle, not a real provider probe; missing/ineffective sandbox is an explicit failure. Cleanup always closes gateway, stops owned CLI, drains/stops Router, and removes private fixture.
- [ ] **Step 5: Make a focused local commit.** `feat: run isolated OpenCode scenarios with bounded cleanup`.

## Task 5: Corroborated reports and public run entry

**Files:** Create `report.py`, `tests/test_report.py`; Modify `__main__.py` to wire approved run.

**Interfaces:**
- Consumes Task 4 `Evidence` and immutable `Plan`.
- Produces `evaluate(plan: Plan, evidence: Evidence) -> Report`, `write_report(plan: Plan, report: Report) -> Path`, and `main(argv: list[str] | None = None) -> int`.
- Exit codes: 0=PASS, 2=invalid input/confirmation refused, 3=NOT_RUN or local startup/cleanup unavailable, 4=FAIL/PARTIAL after confirmed execution. Report status remains the primary semantic result.

- [ ] **Step 1: Write failing report tests.** `test_zero_exit_without_terminal_core_evidence_is_not_pass`; `test_wrong_provider_model_or_extra_request_fails`; `test_length_finish_or_budget_rejection_cannot_pass`; `test_missing_usage_is_unknown_not_zero`; `test_tools_requires_observed_call_and_followup`; `test_stream_requires_deltas_before_done`; `test_cleanup_failure_downgrades_success`; `test_no_report_field_contains_secret_response_error_or_reasoning` plants sentinels across every input class.
- [ ] **Step 2: Run RED.** `python3 -m unittest discover -s scripts/live_opencode/tests -p test_report.py -v`.
- [ ] **Step 3: Implement precise oracles.** Require own marker match, successful bounded CLI exits, matching gateway request count and terminal Core records. Router does not expose request IDs in response headers: correlate the complete tiny run in its exclusive fresh state by exact counts, endpoint/provider/model, expected sessions and run time; do not invent per-request linkage. Poll the bounded cached snapshot until accepted requests are terminal within the original deadline. unavailable/missing evidence is PARTIAL, completed Core failures are FAIL; tool/continuation require their own structures. Smoke may use missing usage without fabricating it; stream can only PASS its usage assertion when the required usage is observed. Never infer backend internal effort or cache hit from text.
- [ ] **Step 4: Implement public run orchestration and GREEN.** Load/verify plan, display final summary, call `confirm_once`, load only planned provider keys, call runner, evaluate, atomically write only redacted JSON/Markdown with 0600 permissions. Keep raw output/secret-free error codes in memory only; no raw-log flag in first version. Failed startup after consumption still produces NOT_RUN with cleanup facts. Refused/unconfirmed runs cannot create a PASS report or start resources.
- [ ] **Step 5: Make a focused local commit.** `feat: report corroborated OpenCode test results`.

## Task 6: Prerequisite gates and advanced switching scenarios

**Files:** Create `prerequisites.py`, `switching.py`, `tests/test_prerequisites.py`, `tests/test_switching.py`; Modify `contract.py`, `plan.py`, `fixture.py`, `gateway.py`, `runner.py`, `report.py`, `__main__.py` and their existing tests.

**Interfaces:**
- Produces `check_prerequisites(plan: Plan, results_root: Path) -> GateResult` and `verify_prerequisite_refs(plan: Plan, results_root: Path) -> None`.
- Produces `register_started(plan: Plan, results_root: Path) -> None` and `register_finished(plan: Plan, report_path: Path, results_root: Path) -> None`; private atomic evidence index records consumed runs even when interrupted before reporting.
- Produces `select_provider(control_port: int, token: str, endpoint: str, provider: str, deadline: float) -> SwitchEvent` and `execute_switch_case(plan: Plan, fixture: RunFixture, gateway: Gateway, deadline: float) -> Evidence`.
- Extends `Gateway` with `arm_switch_trigger(kind: str, callback: Callable[[], SwitchEvent]) -> None`; the one-shot callback detects a text delta or tool_calls finish, awaits bounded selection acknowledgement before releasing the triggering SSE frame, and appends a SwitchEvent. A callback error closes forwarding; no additional CLI stage starts. No change to response content or production Router.
- Uses the existing `/api/v2/endpoints/test/selection` POST with only `provider`, this run's private control token, loopback destination and 5-second maximum wait within the total deadline. Client never receives control token or a control proxy route.

- [ ] **Step 1: Write failing prerequisite tests.** `test_any_basic_failure_blocks_advanced_before_key_confirmation_or_spawn` parameterizes both A/B × four basic cases × FAIL/PARTIAL/NOT_RUN/missing; spies assert no key read, confirmation, service/CLI starts, switch POST or dispatch. `test_latest_failure_overrides_old_pass`; `test_pending_or_cleanup_failed_run_blocks`; `test_synthetic_manual_or_foreign_identity_report_not_eligible`; `test_all_eight_matching_basic_passes_allow_prepare_only`; `test_third_provider_not_required`; `test_prerequisite_change_between_plan_confirmation_and_start_blocks`; `test_switch_stream_and_tools_require_matching_ordered_pair_context_pass`; recursive malformed reports and symlink paths are rejected without raw content. Match package/CLI/workflow/profile/low/template/env path exactly. Basic prerequisites are evaluated from the same compatibility group; there is no '--force' bypass.
- [ ] **Step 2: Run RED.** `python3 -m unittest discover -s scripts/live_opencode/tests -p test_prerequisites.py -v` and `python3 -m unittest discover -s scripts/live_opencode/tests -p test_switching.py -v`; include in-process synthetic successful/failed confirmation seams only.
- [ ] **Step 3: Implement evidence gates.** Plan of an advanced case uses `--provider A --target-provider B`, rejects identical/unknown providers, verifies eligible local generated reports and binds their run IDs/content hashes. Missing prerequisites produce a safe blocker list, no runnable advanced plan and exit 3. At run entry verify before confirmation; after one-time consumption verify again and register started under the same index lock before reading keys/spawning. Changed refs/newer non-PASS result rejects or produces NOT_RUN/prerequisite_failed if already consumed. Index lock serializes evidence publication/check/start; pending entries block. Read only owner-controlled regular reports inside private results_root; validate bound plans, digest, all required assertions, origin live and cleanup. Unconfirmed cancellation does not create a started entry. Local file permissions/digests protect accidental changes, not a malicious owner with write access. No secret hash or user `.env` contents are used as prerequisite identity.
- [ ] **Step 4: Write failing switching and cache tests.** `test_same_session_a_b_a_carries_history` observes provider sequence A/B/A, same session and prior random markers in outgoing history; reports retain only boolean assertions. `test_stream_trigger_switch_keeps_old_response_then_new_turn_b` checks old stream DONE and request order. `test_tool_trigger_switch_keeps_tool_followup_on_a` checks A/A/B, real read invocation/result, old tool ID and new user turn. `test_failed_phase_never_starts_later_cli_or_switch` parameterizes CLI failure, marker/history failure, malformed stream, missing tool, control failure and timeout. `test_hit_miss_unknown_never_changes_switch_oracle` runs each sequence with positive/zero/absent cached counters and asserts identical route verdict, accurate independent cache observation. `test_only_two_planned_keys_reach_router`; `test_trigger_wait_is_bounded_and_fails_closed`; `test_budget_counts_auxiliary_requests_across_all_stages` uses total caps 3/2/3. No fixed sleeps or expected cache hit required.
- [ ] **Step 5: Implement advanced execution and GREEN.** Build only A/B into the private Router config, endpoint minimum limits across both, initial A, both explicit low. Use the same CLI session and fixture across stages, existing control API, and gateway one-shot trigger. switch-context waits for terminal successful stage evidence before B then A selection; switch-stream switches after detecting first text delta; switch-tools switches on tool_calls before delivery to CLI so the old-bound continuation is observed. Check each completed stage before proceeding; fail/partial stops later dispatches and returns actual evidence. Stage failure that occurs during a single CLI tool loop immediately closes forwarding to prevent later requests. Cases share one total budget/deadline; no retry/fallback/new session. Evaluate routing using complete exclusive Core records, expected provider sequence, unchanged Core session and actual CLI history assertions. Record per-request cached_tokens status and timings independently; cache missing/zero cannot fail correct routing. Re-run Task 1–5 tests to catch interface extensions, plus the new prerequisite/switching suites; update report registration on every exit.
- [ ] **Step 6: Make a focused local commit.** `feat: gate provider-switch tests on successful basic evidence`; include only public code/tests. Do not run real provider scenarios or consume actual human approvals.

## Task 7: Actual CLI offline qualification, operator docs and final review

**Files:** Create `tests/synthetic_cli.py`, `docs/live-opencode-tests.md`; update approved spec/plan status only with actual evidence.

**Interfaces:**
- Reuses the same fixture/gateway/runner/oracles with local synthetic backend and synthetic key injected through private test seams. Does not add a public confirmation bypass or real-provider override.
- Explicit command: `python3 -m scripts.live_opencode.tests.synthetic_cli --package ../dist/current --opencode /opt/homebrew/bin/opencode`.

- [ ] **Step 1: Write the synthetic qualification assertions before running.** Run synthetic smoke/stream/continuation/tools for both local A/B first; if any is not PASS, mark advanced NOT_RUN without starting it. Then qualify A/B/A history, mid-stream switch and old-provider tool followup with hit/miss/unknown usage, plus actual CLI wire model/effort/session aliases, tool calls and history, JSON event parsing, disabled or budgeted auxiliary requests, exact-case caps, selection and Core record evidence, cancelled streams, and sandboxed CLI non-loopback denial. A fake caller cannot substitute for this check.
- [ ] **Step 2: Run RED then repair only observed integration issues.** The simulator is a tiny stdlib loopback server with sentinel replies and real SSE/tool frames, served to the actual packaged Router. No real `.env`, auth, provider DNS or network. All failures retained. If CLI needs unbundled adapter assets, stop and report the missing dependency; no automatic install/download or use of real user cache/auth.
- [ ] **Step 3: Run the complete offline suite and actual CLI qualification once GREEN.** `python3 -m unittest discover -s scripts/live_opencode/tests -p 'test_*.py' -v`; run the explicit synthetic command above; `git diff --check`; compile new Python files to a temporary pycache location. Recheck no `.env`/private reports are tracked and no CI/default verifier references the live entry. Do not rerun expensive unrelated Go race suites because production Go/TUI sources are unchanged.
- [ ] **Step 4: Write operator docs and inspect a real offline plan only.** Show basic and two-provider advanced commands, prerequisite blockers, independent per-run confirmation, exact budgets, dotenv literal syntax, terminal confirmation, inability of agents to type approval, refusal/replan behavior, report categories and cleanup failures. Generate an offline smoke plan with current package identities; leave it unexecuted. Check exported plan/report contain no key values or hashes. Preserve the old delivered package and all existing user configuration.
- [ ] **Step 5: Request the selected execution workflow's independent final review.** Review specifically authorization consumption, gateway budget races, secret boundaries, process custody, parser limits, real CLI evidence and scope. Address findings and rerun only impacted checks. Record PASS/FAIL/NOT_RUN honestly; no whole-project live acceptance claim.
- [ ] **Step 6: Make the final focused local commit and hand off.** `docs: document manually confirmed OpenCode router tests`; deliver commands, offline results and limitations. Do not merge/push/rebuild/install automatically. Separately present an exact first real smoke plan to the user; wait for that run's manual confirmation.

## Self-review and execution handoff

设计 §1–2 映射到 Task 1；§3–4 映射到 Task 1/2/5；§5 映射到 Task 2/4；§6 映射到 Task 3；§7 映射到 Task 4/5；§8 映射到 Task 4/5；§7.1–7.3 的门槛/高阶/缓存独立判定映射到 Task 6；§9 映射到 Task 7。五项 Review Focus 都有指定的拥有任务及回归测试。所有跨任务接口在本文统一定义，没有未定义的审批绕过接口。

执行开始时使用 worktree 技能检查并复用合适的隔离 checkout，或按其规则创建新 checkout；保留当前主分支、私有 `.env`、既有工作树和包。已批准 spec 和本计划需要复制或提交到执行分支，不能丢失设计上下文。实施任务的本地提交只涉及公开源码/文档；不自动合并或推送。

推荐 **Native**：由当前代理在本会话顺序完成七个相互依赖的任务，最后由独立审阅者检查整体。理由是计划的授权、网关、进程和报告接口联系紧密，单一实现者便于保持一致，又能通过最终独立审阅核对关键边界。

另一选择为 **Subagent-driven**：每个任务由新代理实现并分别审阅后再进入下一任务，最后做整体审阅。上下文和审阅次数更多。

用户已回复“确认”，按此前推荐的 Native 方式执行。实现位于 feature/manual-opencode-tests；未合并/推送，现有主分支和交付包未改变。实际测试与审阅记录见 `docs/evidence/live-opencode/2026-10-10-offline-validation.json`。本文保留原步骤作为实施清单，实际完成与验证以证据记录为准。
