# pipellm — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P566–572/H; MIT, copied notices none.
- Origin `https://api.pipellm.ai`; POST C1 `/openai/v1/chat/completions`, R1 `/v1/responses`, A1 `/v1/messages`; no query, C1/R1 Bearer; A1 auth unresolved.
- P says Chat is converter for all models, Responses GPT-only, Messages Claude-only; model list `type_target` selects family. Golden C1(model=saved-id), do not send every model to R1. No concrete P list.
- P6.2 missing type_target schema, real model/effort/tool/usage/terminal/HTTP1/auth docs. Full-history stateless candidate; continuation separate. Official/issue checks, discovery/quota/prices/limits NOT_RUN. No route retry.
