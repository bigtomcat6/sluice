# xiaomi — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P258–275/H; MIT, notices copied none.
- Default `https://token-plan-cn.xiaomimimo.com`; separate saved plan origins `https://token-plan-sgp.xiaomimimo.com`, `https://token-plan-ams.xiaomimimo.com`; paygo `https://api.xiaomimimo.com`. Each POST C1 `/v1/chat/completions`, R1 `/v1/responses`, A1 `/anthropic/v1/messages`. No query, C1/R1 Bearer; A1 header unresolved.
- `tp-` plan key/source comment is not a permission to infer account region from key. Golden CN C1(model=saved-id), assert no other origin receives it. No P model list/effort map. API remains independent of mimo-app cookies/membership.
- P6.2 model/tool/usage/terminal/HTTP1/auth evidence missing. Full-history stateless candidate; discovery/metadata scoped to chosen catalog, no $0-price inference. Official/issue checks and quota/pricing/limits unverified; no retry.
