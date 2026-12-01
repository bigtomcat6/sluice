# tencent-cloud — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules](INDEX.md), P296–342/H; MIT, notices copied none.

- Plan origin `https://api.lkeap.cloud.tencent.com`: POST C1 `/plan/v3/chat/completions`, A1 `/plan/anthropic/v1/messages`; no plan Responses advertised. Bearer C1 key; A1 exact header unresolved. Not evidence for TC3 signing.
- Paygo CN `https://tokenhub.tencentmaas.com`, intl `https://tokenhub-intl.tencentmaas.com`: C1 `/v1/chat/completions`, R1 `/v1/responses`, A1 `/v1/messages`. Enterprise same respective hosts with C1/R1 `/plan/v3/{chat/completions,responses}`, A1 `/plan/anthropic/v1/messages`. All POST/no query; save plan/account/region before dispatch.
- Golden plan C1(model=tc-code-latest), from static P list. Enterprise list includes `auto`; no inferred identity across tiers. Source says paygo `/v1/models`; Responses conversion may be server-side.
- P6.3 missing actual auth/effort/tool/usage/terminal/HTTP1 and per-plan model fixtures. Official pointers `https://cloud.tencent.com/document/product/1823/130060` and 130078/130659, fetch/issue NOT_RUN. Full-history stateless candidate. Quota/pricing/limits unverified; no region/plan retry.
- Follow-up symbol search locates **separate quota signing** in M `internal/provider/tencent_usage.go:334` (`tc3Sign`). Its presence must not be confused with inference Bearer auth. P6.3 planner must read that function and its permissions/goldens before declaring quota or any TC3 profile ready; not read in this pass.
