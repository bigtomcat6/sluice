# zhipu — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P218–228/H, MIT; notices copied none.
- Origin `https://open.bigmodel.cn`; paygo C1 `/api/paas/v4/chat/completions`, A1 `/api/anthropic/v1/messages`. Coding key uses C1 `/api/coding/paas/v4/chat/completions`, R1 `/api/v1/responses`; same A1 path. POST/no query; C1/R1 Bearer; A1 unresolved.
- KeyPlans=true: saved plan determines endpoint before sending. Golden coding C1(model=saved-id), assert never paygo fallback. P supplies no concrete model list/effort map.
- P6.2 needs actual model/effort/tools/usage and auth/HTTP1 docs plus family terminal cases; full-history stateless proposal only. Separate discovery/quota/prices/limits and official/issue checks NOT_RUN. zai is not the same account.
