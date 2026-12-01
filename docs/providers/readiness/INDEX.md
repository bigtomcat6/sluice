# P6 source research — draft-notimplemented

Observed 2026-10-31. This is a **partial research pass**, not an approved child
implementation specification. No provider was contacted, credentials read,
community code executed, dependency installed, or production file changed.
All availability/live results are **NOT_RUN**. Parent review remains mandatory.
The task's execution approval does not waive P6's per-source planning gate.

## Provenance and scope

- **M**: [Magpie tree](https://github.com/yetone/magpie/tree/fbeed7e7f73d580f650a42c372ba3607e6544a16), local HEAD verified.
  [LICENSE](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/LICENSE)
  read: MIT, Copyright (c) 2026 yetone.
- **P**: [presets.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/presets.go).
  Each dossier's P line range identifies the actual entry, not a brand inference.
- **H**: [AuthHeaders](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/test.go#L513-L545).
  Chat/Responses use Bearer key; Azure uses api-key; native Google uses
  x-goog-api-key; Anthropic's own host uses x-api-key. Third-party Messages
  defaults to **both** key headers in M. This is source behavior, not proof that
  either header is independently accepted by every vendor.
  [Probe path construction](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/test.go#L190-L210)
  corroborates the Chat suffix and Messages `/v1/messages` suffix used below;
  these are pinned reference requests, not live vendor verification.
- **C**: [community tree](https://github.com/magpie-community/plugins/tree/39de03001d399ed878bf074d67f4bcb581e56624).
  All eleven `packages/<directory>/index.mjs` and package.json files were fetched
  at this exact revision to approved temporary scratch, not into this checkout.
  Targeted source inspections are not whole-file audits.
  [root LICENSE](https://github.com/magpie-community/plugins/blob/39de03001d399ed878bf074d67f4bcb581e56624/LICENSE)
  and [Qoder additional LICENSE](https://github.com/magpie-community/plugins/blob/39de03001d399ed878bf074d67f4bcb581e56624/packages/qoder/LICENSE-CLIProxyAPI)
  were fetched. Manifest MIT is not a file-license audit. Exact copied
  algorithms/fixtures/notices: **none**. No license notices are yet installed.
  The fixed GitHub recursive tree was also read (`truncated=false`); among the
  eleven target directories it identifies Qoder's additional license and local
  imports Cursor `native-session.mjs`, Factory `anthropic-tools.mjs`, ZCode
  `prompt.mjs`. These imported files remain unread, explicitly blocking a
  full source-closure audit. Root MIT says Copyright (c) 2026 magpie-community
  contributors; additional Qoder notice spelling is preserved in its dossier.
- Inventory is the exact P1
  [expected-inventory.json](../../../internal/providercapability/testdata/expected-inventory.json),
  not a fresh scrape of current vendor names. Counts remain 32/16/6/5/6/13.
- Unless explicitly recorded in a dossier, official-doc and public-issue checks
  are **NOT_RUN**, not negative search results. Research was bounded and source
  first; missing checks remain internal tasks. No claim of 78 completed audits.

## Readiness accounting

Full-source READY_FOR_OFFLINE: **0**. Sources with remaining internal research:
**78**. Confirmed Core-v1 unavailable path: **1 (Cursor overlapping exchange)**,
overlapping the research set, not a seventy-ninth entry. No vendor denial or
missing registration has been established by this pass. All 78 require account
owner authorization before real operations; this is an execution prerequisite,
not a claim that public research is externally blocked. Official-store modes
remain prohibited without coordination evidence. No adapter tests were run.

This is not an all-unverified placeholder inventory: P/H settle precise default
origins, paths and reference auth for the 40 ordinary entries; the cloud notes
identify material differences from the initial family assumptions; decision
notes identify actual System One envelopes. Nevertheless HTTP1 eligibility,
model-specific effort/tool/usage cases, legal auth scope and reviewed goldens are
not all settled. A complete dossier must resolve these before implementation.

### Per-ID matrix

Every linked row has status INTERNAL_RESEARCH_REQUIRED; this groups the same
status without hiding IDs. The final column identifies researched facts, not
supported capability counts. All 1326 P1 capability cells remain unchanged.

| Scope | Exact dossiers | Evidence advanced / special gate |
| --- | --- | --- |
| Ordinary API 1–8 | [anthropic](anthropic.md), [openai](openai.md), [google](google.md), [deepseek](deepseek.md), [xai](xai.md), [moonshot](moonshot.md), [moonshot-cn](moonshot-cn.md), [kimi-code](kimi-code.md) | P/H endpoint/auth; Google official C1/effort docs; OpenAI doc fetch 403 |
| Ordinary API 9–16 | [kimi-code-cn](kimi-code-cn.md), [zhipu](zhipu.md), [zai](zai.md), [minimax](minimax.md), [minimax-cn](minimax-cn.md), [stepfun](stepfun.md), [stepfun-cn](stepfun-cn.md), [xiaomi](xiaomi.md) | Exact regional/plan paths; no account/plan reuse |
| Ordinary API 17–24 | [qwen](qwen.md), [qwen-cn](qwen-cn.md), [qwen-token-plan](qwen-token-plan.md), [bailian-token-plan](bailian-token-plan.md), [mistral](mistral.md), [groq](groq.md), [ollama-cloud](ollama-cloud.md), [nous](nous.md) | Static plan models versus discovery; hosted-only identity |
| Relay 1–8 | [openrouter](openrouter.md), [opencode-go](opencode-go.md), [clinepass](clinepass.md), [opencode-zen](opencode-zen.md), [kilo](kilo.md), [commandcode](commandcode.md), [together](together.md), [fireworks](fireworks.md) | Protocol/model filtering; no client-identity bypass or inherited free entitlement |
| Relay 9–16 | [siliconflow](siliconflow.md), [nvidia](nvidia.md), [modelscope](modelscope.md), [aihubmix](aihubmix.md), [pipellm](pipellm.md), [302ai](302ai.md), [cherryin](cherryin.md), [yylx](yylx.md) | Exact paths, regions and family restrictions |
| Cloud 8 | [google-vertex](google-vertex.md), [bedrock](bedrock.md), [bedrock-mantle](bedrock-mantle.md), [azure](azure.md), [baidu-qianfan](baidu-qianfan.md), [tencent-cloud](tencent-cloud.md), [huaweicloud](huaweicloud.md), [volcengine](volcengine.md) | JWT source; key-mode versus signing distinctions; Azure v1 official corroboration |
| Native 6 | [claude](claude.md), [codex](codex.md), [copilot](copilot.md), [chatgpt-api](chatgpt-api.md), [gemini](gemini.md), [antigravity](antigravity.md) | Both auth/data-plane observations; Claude current source requires CLI mediation; SIWC dynamic registration is distinct |
| Decision 5 | [typesafe](typesafe.md), [vercel-jev](vercel-jev.md), [cloudflare-jev](cloudflare-jev.md), [bailian-decision](bailian-decision.md), [qwen-decision](qwen-decision.md) | Actual System One/Cloudflare envelopes; candidate+effort mapping not yet settled |
| Partner 6 | [kimi](kimi.md), [apikeyfan](apikeyfan.md), [wandapi](wandapi.md), [corecode](corecode.md), [sidrune](sidrune.md), [fastai](fastai.md) | Snapshot technical origins distinguished from referral URLs, independent documentation/consent still missing |
| Subscription 1–6 | [commandcode-plan](commandcode-plan.md), [cursor](cursor.md), [devin](devin.md), [factory](factory.md), [grok](grok.md), [kiro](kiro.md) | Fixed index implementations inspected; Cursor unavailable Core v1; Grok CLI/store mode unavailable |
| Subscription 7–13 | [mimo-app](mimo-app.md), [qoder](qoder.md), [qoder-cn](qoder-cn.md), [workbuddy](workbuddy.md), [workbuddy-ai](workbuddy-ai.md), [zcode](zcode.md), [zed](zed.md) | Exact regions; prohibited fallback branches identified; COSY and RSA callback need UNAPPROVED capability review |

## Common candidate family contracts

These are **offline test requirements from the approved P6 specification**, not
evidence that every source has passed them. A dossier identifies which subset
the pinned source advertises. No family inheritance grants supported status.

- **C1 Chat**: POST `<chat-base>/chat/completions`, JSON content-type, no query
  unless explicitly stated. Model equals saved upstream ID verbatim; do not
  prefix the canonical provider ID. Nonstream `choices[].message`; streaming
  SSE `choices[].delta`, tool-call correlation by index and id, arguments
  accumulated without parsing partial JSON. Preserve `tool_call_id` results.
  Require valid completion/terminal semantics; EOF is not manufactured `[DONE]`.
  Usage input/output/cache remains nullable when absent, not zero.
- **R1 Responses**: POST `<responses-base>/responses`; preserve output item IDs,
  `call_id` and `function_call_output`; completed/failed/incomplete are distinct.
  Reject duplicated terminal and unfinished tool arguments. No conversion of a
  failed response to success. Exact reasoning mapping is model-specific.
- **A1 Messages**: POST `<anthropic-base>/v1/messages`, version `2023-06-01` in
  M's probe; tool_use id must match tool_result tool_use_id. Preserve thinking
  signatures. Stream content-block ordering and `message_stop` matter. Each
  third-party auth-header choice needs its own evidence; do not transplant M's
  [RetryOneAuth](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/authheader.go#L35-L73)
  (401 then alternate-header resends).
- **G1 Google**: generateContent/streamGenerateContent with encoded model path,
  typed `alt=sse`, contents/parts/functionCall/functionResponse and
  usageMetadata. Safety termination is not empty success. Google API-key and
  Code Assist OAuth are different protocols and identities.

For all families: P3 alone sends; secrets/signing remain Core-only; typed query,
sealed body, one serial exchange, fresh HTTP/1 transport, no HTTP2/proxy or
overlapping-egress escape hatch. Unknown HTTP1 support remains research-required.
No adapter retry on 401/403/transport, no plan/region/model/org substitution.
Normal complete 429/502/503/504 handling belongs only to existing explicit Core
failover policy. Early final with incomplete upload remains transport_interrupted
even if diagnostic HTTP status is 429. No provider body in public errors.

The following synthetic golden **notation** avoids inventing available models:
`C1(model=X)` means exactly `{"model":"X","messages":[{"role":"user","content":"ping"}],"stream":false}`
at that dossier's POST endpoint, followed by a separate streaming and two-turn
tool case. `X=saved-id` is a synthetic saved model identifier, **not a vendor
model catalog assertion**. Every dossier still needing a real model fixture
says so. `R1(model=X)` uses `input:"ping"`; `A1(model=X)` also requires
`max_tokens:16`. These are proposed goldens, not executed fixtures or copied
vendor traffic. Unsupported model/effort combinations must fail before egress.

Stateless API proposals need no portable conversation state for ordinary full
history requests. Server continuation IDs, auth flows, rotating tokens, signed
thoughts and subscription task IDs require separately versioned schema review;
no secrets in PortableState. Vendor request/context limits are **unknown** unless
explicitly sourced; Core/P3 limits still apply. Discovery/metadata, pricing,
promotions, quota, balance and checkin are separate capabilities: static models
are not discovery, advertised promotions are not eligibility, and no quota API
means neither zero balance nor unlimited use. These cells remain research-required
unless a dossier states a narrower fact.

## Consequential findings for parent review

1. **Bedrock is not uniformly SigV4 in the pinned source.** P418–457 deliberately
   implements API-key compatible endpoints; official AWS API-key documentation
   confirms bearer auth, region scoping, and separate Mantle permission. Keep the
   approved SigV4/Converse target, but do not mislabel M as its implementation.
2. **Azure pinned source uses GA v1**, body model=deployment, no request api-version;
   classic deployment-path/API-version and Entra modes are separate contracts.
   Official Microsoft documentation corroborates the v1/deployment distinction.
3. **Four Chinese clouds have key/plan endpoints in P**, not evidence for generic
   cloud HMAC signing. No new signing algorithm should be invented from the name.
4. **Google preset advertises OpenAI compatibility**, not just native G1.
5. **Third-party Messages auto-auth fallback, Mantle route fallback, free-model
   client impersonation and subscription resends must not be transplanted.**
6. Cursor overlap remains UNAVAILABLE_CONTRACT/Core v1. No architecture change is
   proposed here. Any future new IPC/crypto/permissions proposal is UNAPPROVED
   until independently planned/reviewed; other Core implementation continues.

## Public cross-checks actually performed

- Azure: fetched `https://learn.microsoft.com/en-us/azure/ai-foundry/openai/how-to/switching-endpoints`;
  canonical redirect `https://learn.microsoft.com/en-us/azure/foundry-classic/openai/how-to/switching-endpoints`,
  page identifies git commit `777f84fbedeb0995f4fdea6c65bee2f2a4af1657`.
- Bedrock/Mantle: fetched `https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html`.
  No SDK examples were executed. Documentation is mutable; observed date above.
- Google: fetched `https://ai.google.dev/gemini-api/docs/openai`.
- OpenAI: `https://platform.openai.com/docs/api-reference/chat/create` returned
  **403** to read-only fetch. No authenticated retry or bypass attempted.
- One combined public issue search `site:github.com/yetone/magpie/issues Azure bedrock mantle api-key`
  returned no search results. This is not proof of absence of issues. Other
  per-item issue checks remain NOT_RUN; do not repeat indefinitely.

Next owner: P6 planner finishes each explicitly missing source fact and fixture,
then independent reviewer accepts or rejects the child contract. Tester later
records offline evidence; authorized live validation remains separate.

## Document validation (not product acceptance)

Checked exact 78 filenames against P1 expected-inventory.json, no extras or
missing IDs; category counts 32/16/6/5/6/13. Checked UTF-8, trailing newlines,
trailing whitespace, local relative links and draft/live status presence.
No production tests/builds/auth/API calls were run. Source checks were targeted,
not exhaustive. Independent child review is **not performed** in this subtask;
nested planner dispatch was unavailable due to the session depth limit. Parent
must review the research, especially incomplete golden examples, before handing
any P6 adapter item to an implementer. This does not block approved P2–P5 work.
