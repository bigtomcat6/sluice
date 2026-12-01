# S1：OpenCode 2.2.5 插件钩子与上下文压缩核查

日期 2026-11-06。源码 `anomalyco/opencode` v2.2.5，commit `9bbb8ce18c80f099e0e448775f59d965ead40a21`（只读 clone）。C/A/P/S=`packages/{core,ai,plugin,schema}/src`；MR=C/session/model-request.ts、MT=C/session/model-transport.ts、CP=C/session/compaction.ts、OP=C/plugin/provider/openai.ts、OR=A/protocols/open-responses.ts、OA=A/protocols/openai-responses.ts。引用 `简称:行`。只读源码/测试；未安装依赖、未运行 OpenCode/GUI/Core、未发请求、未读凭据/数据库。

## 1. `model.request` 改 `Authorization` / `chatgpt-account-id`

**结论：部分能。** `chatgpt-account-id` 能；`Authorization` 不能可靠换，会被 provider auth 后写覆盖。
**依据。** 旧 provider 设 `originator`、`x-codex-beta-features: remote_compaction_v2`、`chatgpt-account-id`（OP:266-276）。链：① provider/route 头 → ② session 基础头 + `model.request` 替换 `request.http.headers`（MR:291-305,317-332）→ ③ 合并 route/request（A/route/transport/http.ts:53-62）→ ④ bearer auth 覆盖 `Authorization`（A/route/auth.ts:65-68；`apiKey` 映射 C/model-resolver.ts:383-403）→ ⑤ HTTP `http.request`（MR:337-364）/WS handshake（:368-392）。故 account-id 可在②盖①。
**影响。** 方式一：`model.request` 换 account-id 后，HTTP/WS 分别用 `http.request`/`experimental.ws.handshake` 再换 `Authorization`，同一轮账号。方式二：router 直接设 `Authorization`，无时序问题；需自实现 Responses/WS。

## 2. WS 模式：钩子、握手、重用与 fallback

**结论：** `model.request` 仍调用；握手不保留其 `Authorization`，要靠 `experimental.ws.handshake` 改最终 `url`/`headers`；失败/fallback 后行为不同。
**依据。** `model.request` 在 transport 绑定前（MR:318）；WS 仅在 `webSocket=session` 且 `transport=websocket` 时绑定（:368-392）。握手头来自 `jsonRequestParts`，auth 已执行（A/protocols/open-responses-channel.ts:152-161；A/route/transport/http.ts:53-62）；handshake 仅 `url`/`headers`（P/effect/session.ts:96-105）。affinity 变化会重连，否则复用；55 分钟轮换（MT:22,116-117,315-344）。
**fallback。** 已 fallback 时 MT:308 跳过 handshake；首次连接失败 :345-363 钉 HTTP。fallback HTTP 用 `prepared.http`（A/protocols/open-responses-channel.ts:179-205），头不继承 handshake；但 `http.request`/`http.response` 仍包住 fallback（MR:366-367）。方式一必须同时覆盖两个钩子、同一轮账号选择；额度采集也覆盖 fallback 的 `http.response`。
**影响。** 方式一：默认 WS，换 `Authorization` 改 handshake，affinity 变化会重连；失败转 HTTP 后须由 `http.request` 继续换认证；WS 钩子 experimental。方式二：router 自选 WS/HTTPS，不受影响。

## 3. 额度：`http.response` 与 `ws.receive`

**结论：** HTTP 可见完整响应头；WS 仅在活动 exchange 内、终结前可见文本帧（如 `codex.rate_limits`），空闲帧报错关连接；OpenCode 未消费/存储，真实通知时序未验证。
**依据。** `http.response` 带完整 `Response` 头（MR:355-362）；全仓未见 `x-codex-primary-*`/`secondary-*` 消费或过滤。`ws.receive` 在 driver 前拿文本帧（MR:385-389；MT:430-431），但仅当 exchange active：无 active 报 `idle-data` 并关 socket（:241-277），终结后帧按错误处理（:442-477）。`packages/ai/test/provider/openai-responses.test.ts:594-603` 是 `makeDirect`，非 session 空闲接收；parser 忽略未知事件（OR:419-424,1462-1533）。
**影响。** 方式一：HTTP/fallback 用 `http.response`，WS 用 `ws.receive` 解析活动帧并处理空闲断连。方式二：router 直接读上游头/帧，两路都要实现。

## 4. 三种认证/provider 下的上下文压缩

**结论：** OpenCode 默认本地触发摘要（仍调用模型）；旧订阅只发 `remote_compaction_v2` 头，未看到压缩接口调用，服务端行为未证实；正常 step 的压缩项不持久化为检查点，显式 native 另行处理。
**三类路径。**
- **旧 ChatGPT 订阅：** 只加 `remote_compaction_v2`，不设 `compaction`（OP:266-276）；默认本地摘要（CP:305,321-323）；显式 native 才走原生，默认不调压缩接口。
- **OpenAI API Key：** 共用核心；Responses route 有 `/responses/compact` 与 `compaction_trigger`（OA:366-369,283；A/protocols/utils/responses-compaction.ts:109），仅显式 native 用（CP:305,321-322）。
- **OpenAI 兼容（router）：** Chat Completions（A/protocols/openai-compatible-chat.ts:14-20），无 `compact`；配 native 被拒（C/model-resolver.ts:210-221）。API Key 改走 router 后同样只能本地摘要（直连仍可选 native），阈值按声明的 `limit.context/input`；未声明上限则只等溢出恢复。
**正常流。** parser 将 compaction item 转 `LLMEvent.compaction`（OR:1245-1261）；step 转 publisher（C/session/runner/step.ts:107-121），publisher switch（C/session/runner/publish-llm-event.ts:435-590）无 compaction 分支，故未持久化为压缩检查点；显式 native 在 `compactNatively` 另存 `native.messages`（CP:553-574）。
**阈值与配置。** `W=input&&context?min(input,context):input||context`；`W<=0` 无自动触发（CP:1135-1138,1157-1158）。默认 `B=max(floor(W*.15), W>=32000?16000:0)`（:130,136,1139-1142）；`buffer` 百分比取 `round(W*p/100)`，token 仅 `<W` 采纳，否则默认。`prompt>=W-B` 触发（:423-432）。仅 input/context 均未知才无阈值；仅 context 未知用 input。溢出恢复需 auto 且无可见输出（:296-297；C/session/runner/step.ts:155-166）。默认 `auto:true`/`keep:15000`/`precompute:false`（:263）；配置 `compaction.auto`/`compaction.keep.tokens`/`compaction.buffer`（S/config/compaction.ts:16-23），旧名 `compaction.reserved`/`compaction.preserve_recent_tokens` 迁移。`experimental.background_compaction` 在 auto、非 native、ceiling 85% 且实测 `>=64k` 时预生成（CP:155-157；C/config/plugin/compaction.ts:16）。
**影响。** 方式一：订阅仍直发，保留 `remote_compaction_v2`；换账号不改摘要。方式二：router 发 Chat，OpenCode 只能摘要；要原生压缩需 router 自实现。

## 附带事项

- **钩子频率：** 每 request 一次，非每会话；`primary`/`compaction`/`title`/`generate` 各自触发（MR:226,318,427-430）。WS handshake 每轮前一次（钉 HTTP 后跳过），`send`/`receive` 每帧一次（MT:309-313,370-389,430-431）。
- **await 本地请求：** 能；回调 `Promise<void>|void`（P/promise/registration.ts:10-19），adapter 用 `Effect.promise` 等待（P/promise/adapter.ts:623-625），可 await `127.0.0.1`；无单独超时，应自加并捕获；session hook 失败通道 `never`（C/plugin/hooks.ts:21-29），未捕获拒绝会破坏该轮。
- **旧方式 transport：** 仅 `http`/`websocket`（S/provider.ts:46-47），默认 websocket（OP:266）。同 base `chatgpt.com/backend-api/codex/responses`：HTTP JSON（application/json、zstd），头含 `authorization`、`chatgpt-account-id`、`originator`、`x-codex-beta-features`、`session-id`，无 `openai-beta`；WS `wss`，不含 body 头，加 `openai-beta: responses_websockets=2026-02-06`（OA:24,358-362），发 `response.create` 帧；自定义 `baseURL` 按配置，`model.request` 只把 `api.openai.com` origin 改回 codex（OP:311-312）。
- **刷新插件：** 本仓库 `53eaebb` 的 `apps/gui/src-tauri/resources/opencode-refresh-plugin/server.js` 仅 60 秒 tick 调 `integration.get`/`connection.resolve`（:8-31），`setup` 只装定时器（:45-59），不注册这些钩子；并发刷新走 `connection.resolve` 锁（C/integration.ts:743-776）。

## 方式一是否可行

部分可行：账号头、两路认证钩子、额度读取、await router 均有路径。卡点：`model.request` 不能可靠换 `Authorization`；WS 失败转 HTTP 后 handshake 跳过，需两套钩子同账号；WS experimental；`remote_compaction_v2` 服务端未证实、正常压缩项不落检查点；额度帧仅活动 exchange。只记录，不替用户选择。

## 实际检查与未验证

**实际：** 校验 commit/tag；只读源码/测试；查 `53eaebb` 的 `server.js`；`grep` 确认 `x-codex-*` 无消费、`codex.rate_limits` 仅测试。未安装/启动/请求/读凭据/改配置。
**未验证：** `remote_compaction_v2` 服务端压缩；后端接受 `/responses/compact` 或 `compaction_trigger`；真实头/帧时序；插件运行时；端到端。
