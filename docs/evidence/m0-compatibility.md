# M0 兼容性与打包探针结果（T01）

日期：2026-09-21 · 对应任务：T01 · 主平台：macOS 26.3.1 arm64

本文件是 T01 的证据摘要，不是产品能力声明。`tests/fixtures/wire/` 的 wire 样本仍全部为合成数据；除此之外，仅经用户明确授权的 OpenCode Go 真实上游调用发生过（证据见 `evidence/m0/live-upstream-probe.json`），OpenRouter 因无可安全使用的运行时凭据而未调用。
机器可读证据在 [`evidence/m0/`](../../evidence/m0/)：`opencode-local-probe.json`、`live-upstream-probe.json`、`opentui-packaging.json`、`commands.txt`。
完整 manifest 与 wire fixture 在 [`tests/fixtures/`](../../tests/fixtures/)。
校验器与测试在 [`tests/probe/manifest_test.go`](../../tests/probe/manifest_test.go) 与 [`tests/probe/live_closure_test.go`](../../tests/probe/live_closure_test.go)。

## R01. 结论摘要

| 探针 | 状态 | 含义 |
|---|---|---|
| 离线 manifest / fixture 完整性 | PASS | `go test ./tests/probe -count=1` 全绿；不完整或伪造 live 的 manifest 会被拒绝 |
| 真实 OpenCode → 本地合成上游 | PASS | OpenCode 1.18.31 实际发送的 session/辅助请求头已捕获并脱敏 |
| OpenCode Go 真实上游 wire | PASS | 授权真实调用确认 stream/usage/finish_reason、`reasoning_content` 别名、tool roundtrip 与取消；8 次推理 ≤ 10 次上限 |
| OpenRouter 真实上游 wire | NOT_RUN | 环境无安全运行时 OpenRouter 凭据；未猜测、复制或复用凭据，未发起任何调用 |
| `reasoning_details` 无损 live 往返 | NOT_RUN | 仅 OpenRouter 需要签名 details，而 OpenRouter 被阻断；离线保留不变量仍 PASS |
| macOS arm64 OpenTUI 打包启动 | PASS | 使用锁定版本编译出独立产物，在移除 bun/node 的 PATH 下装载 native 库并渲染 |
| Linux amd64 native 启动 | NOT_VERIFIED | M4/M5 发布 gate，非 M0 核心项；本次无原生 Linux runner，仅由 CI workflow 声明待跑 |
| Windows amd64 native 启动 | NOT_VERIFIED | M4/M5 发布 gate，非 M0 核心项；本次无原生 Windows runner，仅由 CI workflow 声明待跑 |

**结论（按 N1 N03.1 的四维状态分开陈述，不压缩成一个 DONE）：**

| 维度 | 状态 | 说明 |
|---|---|---|
| 实现 `T01.local` | `LOCAL_VERIFIED` | 离线 manifest/fixture 完整性、两个 profile 的合成 wire 契约、强类型证据 schema 与校验器回归均通过。这是 N04.2 允许离线链的本地前置，已具备。 |
| 真实上游证据 | OpenCode Go=`PASS`；OpenRouter wire=`NOT_RUN`；`reasoning_details` live=`NOT_RUN` | 已授权范围内 OpenCode Go 的 stream/usage/finish_reason、`reasoning_content` 别名、工具往返与取消已闭环；环境无安全 OpenRouter 运行时凭据，故两项保持 NOT_RUN，禁止以合成 fixture 冒充实测。 |
| 平台证据 | darwin/arm64=`PASS`；linux/amd64=`NOT_VERIFIED`；windows/amd64=`NOT_VERIFIED` | Linux/Windows 无原生 runner，属 M4/M5 发布 gate；cross compile 不算原生启动 PASS。 |
| 人工验收 | `PENDING_USER` | 用户真实试用与签收不属于本任务，不由子代理代签。 |

**M0 终态：`DONE_WITH_CONCERNS`（不能判为 `PASS`）。** 唯一阻止 M0 PASS 的是缺少安全的 OpenRouter 运行时凭据，使 OpenRouter 真实 wire 与 `reasoning_details` live 往返无法采集。

**离线实现资格：** 依据 N1 N03.2/N03.3/N04.2，结构完整的合成 profile 加上本地 OpenCode session 身份证据已足以支撑 T02–T06 的离线实现与合成测试（`T01.local → T02 → … → T06`）；未测的真实上游只构成 `LIVE_PENDING`，不禁止相应离线代码，也不构成 M1 离线阻塞。保留的禁令：不得声称两个真实上游已兼容，不得声称 AC13 live 已完成，也不得把 Linux/Windows 原生 TUI 写成已通过。

## R02. 证据等级

- `synthetic`：手工编写的 wire fixture，只证明本地契约与解析，不代表上游行为。
- `local_real_opencode`：真实安装的 OpenCode 1.18.31 打到本地合成上游，捕获其真实请求结构与头部名。
- `public_catalog`：公开模型目录观察（本任务仅作背景，不写入 PASS）。
- `live`：经用户明确授权的真实上游调用。本次 **仅 OpenCode Go 发生**；OpenRouter 因无安全运行时凭据未发生。

manifest 现在的真实状态为 `fixture_origin=authorized_live`、`user_authorized_live=true`，并通过 `live_evidence` 指向强类型 live 证据。校验器强制：未授权时任何 `evidence_level=live` 的结果或 `live_upstream_status=PASS` 都会被拒绝；合成 fixture 不得冒充 live PASS；OpenRouter 未授权/无凭据时不得出现 live PASS。

## R03. 版本锁定

| 组件 | 锁定值 | 说明 |
|---|---|---|
| Go | `go1.24.5` | 主机已安装 |
| Bun | `1.3.14` | 与 OpenCode 1.18.31 内嵌 runtime 一致；`@opentui/core` 文档要求 ≥1.3.0 |
| 主机 Bun | `1.2.20` | **不能**构建 OpenTUI 0.5.11（见 R06），因此探针使用下载到临时目录的 1.3.14，不修改系统 |
| OpenTUI core / solid | `0.5.11` | `bun.lock` 固定 |
| solid-js | `1.9.15` | `bun.lock` 固定 |
| native 包 | `@opentui/core-darwin-arm64 0.5.11` | 内含 `libopentui.dylib` |
| OpenCode | `1.18.31` | 真实安装版本 |

## R04. 两个 wire profile

| Profile | 目标 | 上游模型 ID | Endpoint | 本地上游 session header | reasoning 规则 |
|---|---|---|---|---|---|
| `go-deepseek-v1` | `opencode-go` | `deepseek-v4.1-flash` | `https://opencode.ai/zen/go/v1/chat/completions` | `x-opencode-session` | `reasoning_content` 纯文本别名，保持与 `content` 分离，不要求签名 details |
| `openrouter-deepseek-v1` | `openrouter` | `deepseek/deepseek-v4.1-flash` | `https://openrouter.ai/api/v1/chat/completions` | 不自行新增（待 live 确认） | `reasoning` 文本映射到本地 `reasoning_content`；历史中的 `reasoning_details` 原样保留，不并入 `content` |

OpenRouter 请求 fixture 固化 Router 生成的 provider 约束块：单一 slug `deepinfra`、`allow_fallbacks=false`、`require_parameters=true`、`data_collection=deny`、`zdr=true`、`max_price`。该 slug/价格是用户可配置示例，本次未做 live 验证。

两个 profile 的五个 case（`stream`、`nonstream`、`reasoning`、`tool_roundtrip`、`cancel`）离线合成契约均为 PASS。其中 OpenCode Go 的 `stream`、`reasoning`、`tool_roundtrip`、`cancel` 已由授权 live wire 确认，`live_upstream_status=PASS`；Go `nonstream` 与 OpenRouter 全部 case 仍为 `live_upstream_status=NOT_RUN`。`evidence_level=synthetic` 只描述 case 绑定的合成 fixture，live 结论由 `evidence/m0/live-upstream-probe.json` 单独承载。

## R05. 真实 OpenCode 本地探针发现

隔离方式：独立 `XDG_*` 目录、合成 API key、本地 `127.0.0.1` 合成上游；未读取任何真实 auth 文件，未调用付费上游。证据为 [`evidence/m0/opencode-local-probe.json`](../../evidence/m0/opencode-local-probe.json)（`schema_version=3`），由按位置/类型/取值枚举校验的强类型 schema 检查；命令只保留结构化 argv（binary/subcommand/model_ref/format/thinking），不保留 prompt 文本。

只保存**结构性结果**：头部名、布尔与计数；不保存头部值、session 值、prompt/completion 或工具参数。每次上游交换均记录到 HTTP 200、`text/event-stream`、3 个 SSE data event 且发送了 `[DONE]`。

| 结构性观察 | built-in `opencode-go` | 自定义 OpenAI-compatible provider |
|---|---|---|
| session 头名 | `x-opencode-session`（单值，`session_headers_equal=null`） | `x-session-affinity` + `x-session-id`，`session_headers_equal=true`（仅相等布尔，不含值） |
| 其他注入头 | `x-opencode-client`、`x-opencode-project`、`x-opencode-request` | 无 |
| 默认 | `stream=true`，主请求带 tools | 同样 |
| 辅助请求 | 会话标题请求 `reasoning_effort=low`、`temperature=0.5`、`max_tokens=32000`、无 tools | 无 |
| 客户端 reasoning 分类 | `--thinking` 运行：`reasoning_part_present=true`、`content_part_present=true`、`reasoning_merged_into_content=false`；普通运行未产生 reasoning part | 普通运行只有 text part |

**关键含义（AC07）**：Router 会以自定义 provider 身份被 OpenCode 访问，因此必须同时接受 `x-session-affinity` 与 `x-session-id`，不能只依赖 `x-opencode-session`；缺失/冲突仍需按架构 A08.1 拒绝。

**明确不声称（NOT_RUN 或 inferred）**：

- 本地合成上游的 `reasoning_content` 被客户端分成独立 part，仅此而已；此外 OpenCode Go 官方 endpoint 的真实 wire 已单独确认（见 R10），OpenRouter 真实 wire 与 `reasoning_details` 无损往返仍未验证（NOT_RUN）。
- R05 本地探针中的 built-in `opencode-go` 使用了本地 `baseURL` 覆盖；真实 OpenCode 打官方 endpoint 的行为已在 R10 的 live 路径中确认。
- session 相等布尔来自当次运行的原始头值比较，值本身不进入证据文件。

## R06. OpenTUI 打包

- 主机 Bun 1.2.20 构建 **FAIL**：`@opentui/solid/bun-plugin` 抛出 `TypeError: _debug is not a function`（`@babel/traverse`），且非主机 native 包无法解析。
- 锁定 Bun 1.3.14 构建 **PASS**：`bun run scripts/build-probe.ts` 生成独立 Mach-O arm64 产物，native `libopentui.dylib` 已内嵌。
- 启动 **PASS**：`env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin … ./dist/probe-tui`（PATH 中已无 bun/node）成功渲染最小 Solid/OpenTUI 画面，并报告 `native_library_loaded=true`。
- **只有 compile 不算通过**；本轮结论来自实际启动编译产物。
- Linux/Windows 为 **NOT_VERIFIED**（M4/M5 发布 gate，非 M0 核心项），由 `.github/workflows/probe.yml` 在原生 runner 上补测；在该 workflow 真正跑绿前，不得把这两格写成 PASS。

## R07. NOT_RUN 与后续 gate

- OpenRouter 真实上游 wire：无安全运行时凭据，未调用（M0 阻塞项）
- 签名 `reasoning_details` 无损历史往返：依赖 OpenRouter，保持 NOT_RUN（M0 阻塞项）
- 真实终端人工抽检（80×24、缩放、退出恢复）：M4/M5 发布 gate
- Linux amd64 / Windows amd64 原生启动：**NOT_VERIFIED**，属 M4/M5 发布 gate，不是 M0 核心项或 M1 阻塞项

**M0 终态为 DONE_WITH_CONCERNS。** 唯一阻止 M0 PASS 的是缺少安全的 OpenRouter 运行时凭据，使 OpenRouter 真实 wire 与 `reasoning_details` live 往返无法采集。该外部 live 门槛只阻塞“宣称两个真实上游兼容”和 AC13 live 完成，不阻塞 N04.2 的离线链：T02–T06 可在冻结的合成契约与本地 OpenCode session 证据上继续实现与合成测试，其各自的 live 列保持 NOT_RUN/LIVE_PENDING。Linux/Windows 原生 TUI 属 M4/M5 发布 gate，在原生 runner 实际跑绿前保持 NOT_VERIFIED，但不应据此把 M0 判为未完成，也不构成 M1 离线阻塞。**不得以合成 fixture 通过代替授权的真实上游 wire，也不得把本文件读作两 provider live 兼容或 AC13 已通过。**

## R08. 安全与脱敏

- 未提交任何 prompt/completion、工具参数、原始 session ID 或凭据。
- `evidence/m0/opencode-local-probe.json` 只保留头部名、结构字段与计数；授权、session 值、正文全部丢弃。
- `evidence/m0/live-upstream-probe.json`（`schema_version=3`）由强类型 schema 校验：仅保存端点的 path/method/Content-Type、session 头**名**、usage 位置、finish_reason、reasoning 别名、工具/取消布尔与计数、错误包状态码；不含任何头值、session 值、正文或工具参数。
- live 调用通过临时 XDG 目录内指向真实 auth 的**符号链接**完成，凭据仅由客户端运行时在内存使用；relay 与探针脚本从不读取、打印或写盘 key 值，临时目录随后删除。
- fixture 内的 `authorization`/`x-opencode-session` 值使用 `<redacted-secret>`/`<session-hmac>` 占位。
- 离线测试包含一个粗略 secret 标记扫描；它不是完整敏感扫描，完整扫描属于 T16。

## R09. 下游任务消费点

- T05：读取 `tests/fixtures/wire/` 的 golden payload 与 header allowlist。
- T06：读取 stream / cancel fixture（注意其中取消语义是合成契约；OpenCode Go 的真实取消已观察，但 relay 级取消回归仍在 T06）。
- T10：读取 usage 字段（`prompt_tokens_details.cached_tokens` 等）作为归一化输入。
- T17：读取本文件 R03 的版本锁定与 R06 的平台状态。

## R10. 授权 live 上游观察（OpenCode Go）

机器可读证据：`evidence/m0/live-upstream-probe.json`（强类型、`schema_version=3`）。调用通过“OpenCode 客户端/临时探针 → 本机临时 relay → 真实上游”完成；relay 透传凭据但不落盘。

| 观察项 | 结果 |
|---|---|
| endpoint / method | `POST /zen/go/v1/chat/completions` |
| 请求 Content-Type | `application/json`，`stream=true` |
| 流式 Content-Type | `text/event-stream`，发送 `[DONE]` |
| session 头 | `x-opencode-session`（仅记录头名） |
| usage 位置 | 最终内容 chunk（与 `finish_reason` 同块），提供方附加 `cost` 字段 |
| finish_reason | `stop`（流式） |
| reasoning 别名 | `reasoning_content`，与 `content` 分离 |
| 错误包 | 未知模型 → HTTP 401 `text/plain;charset=UTF-8`（最小观察） |
| 工具往返 | 首轮 `finish_reason=tool_calls`，调用 `add`，13 个参数分片重组为 `a=2,b=3`；续轮请求携带同一 call id 与结果；末轮 `finish_reason=stop` 且包含 5 |
| 取消 | 首个流式事件后取消：下游取消、请求上下文取消、上游 body 关闭、重试 0、派发 1、无挂起；随后请求成功 |
| 请求计数 | 尝试 11 次，其中 8 次推理（≤10 上限），3 次被拒；OpenRouter 0 次 |

OpenRouter：环境仅在 auth store 中提供 OpenCode Go 与一个无关的 OpenAI oauth，且 `OPENROUTER_API_KEY` 未设置；因不存在安全的运行时来源，按授权要求未调用、未猜测、未复用凭据，相关 gate 记为 NOT_RUN/BLOCKED。
