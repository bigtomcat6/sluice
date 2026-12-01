# anthropic — draft-notimplemented

Status: **READY_FOR_OFFLINE, narrow upstream wire-codec scopes, independent review
pending**; remaining scopes INTERNAL_RESEARCH_REQUIRED; implementation/conformance
and live availability **NOT_RUN**. No capability is promoted to supported; not
full-ID readiness. [INDEX](INDEX.md) remains historical aggregate accounting;
this follow-up supersedes only this dossier's initial wire/HTTP1 research gaps.

[Anthropic Messages offline v1](../contracts/anthropic-messages-offline-v1.md)
contains exact grammar/state machine, per-ID profile, source URLs/revisions and
observation timestamp, literal SYNTHETIC request/nonstream/SSE/two-turn tools and
thinking examples, usage unknown/zero and error/truncation/cancel/no-retry oracles.
Official public docs and pinned SDK source were cross-checked; no API call,
account access, installation, community execution or copied vendor traffic.

- `https://api.anthropic.com`, POST `/v1/messages`, no query. Core injects saved
  `x-api-key` and version `2023-06-01`; no dual-header fallback. Base profile is
  workspace-bound API key; workspace selection needs a separate reviewed profile.
- Exact saved upstream model string. Synthetic fixture model is not a catalog
  assertion; no real available model needs inventing to design offline fixtures.
- READY_FOR_OFFLINE: finite JSON/nonstream and SSE codec, auto/none custom tools,
  two-turn IDs, thinking/signature/redacted preservation, manual-budget wire-only
  fixture, nullable usage, exact model and Core key/version binding. Full history
  needs no PortableState. Total input includes cache reads/writes only if known.
- HTTP1 codec eligibility settled by standard JSON/SSE docs plus pinned official
  SDK v0.49.0/HTTPX defaults. This is not a live HTTP1 probe. P3's serial sealed
  upload/streamed response suffices; no h2/proxy/retry escape hatch.

## Precise remaining gates

- **request_protocol/streaming/tools/reasoning integration:** existing ingress and
  assembly are Chat-shaped. Client-to-Messages/reverse mapping, especially signed
  thinking round trips, remains a P6.2 planning gate. No new native Messages
  ingress or dropped thoughts authorized by this upstream-only contract.
- **reasoning/model policy:** real-model budget/adaptive/effort/display/forced-tool
  compatibility and limits blocked. Response preservation is ready independently.
  Unsettled submodes fail before egress rather than disappear silently.
- **extended request modes:** multimodal/citations/cache controls/server tools,
  prefill, beta/region/tier/sampling policies not settled by this subset.
- **authentication/refresh:** base API-key codec only; workspace selection,
  OAuth/subscription modes and lifecycle/refresh unverified.
- **model_discovery/model_metadata/quota/balance/checkin/pricing/promotions:** no
  independently settled contracts or API validation; remain unverified. Reading
  cache usage docs does not establish pricing/account entitlement.
- **availability/authorized_live:** NOT_RUN; account permission, applicable terms,
  workspace/model entitlement and cost consent are distinct execution gates.

Original M/P163–167 MIT provenance retained. Official SDK Apache-2.0 license
inspected; no copied source/notices introduced. Public issue search not repeated;
no issue-absence claim. Next owner: parent independent reviewer, then scoped
P6.2 implementers only after acceptance and P2–P5 prerequisites. No approved
plan/spec, INDEX, other dossier, production, test or fixture source edited here.
