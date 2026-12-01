# zai — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P229–235/H, MIT; notices copied none.
- Origin `https://api.z.ai`; paygo POST C1 `/api/paas/v4/chat/completions`, A1 `/api/anthropic/v1/messages`; coding C1 `/api/coding/paas/v4/chat/completions`, R1 `/api/v1/responses`, same A1. No query; C1/R1 Bearer key; A1 header unresolved.
- Golden coding R1(model=saved-id), call_id `c1`; plan identity frozen. No P model list; no zcode or zhipu credential reuse.
- P6.2 missing model/effort/usage/tool fixtures, A1 authority, HTTP1 and official/issue checks. Full-history stateless candidate; server continuation separately reviewed. Discovery/quota/pricing/limits unverified; no plan/auth retry.
