# deepseek — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P194–196/H, MIT; copied notices none.
- Origin `https://api.deepseek.com`; C1 `/v1/chat/completions`, R1 `/v1/responses`, A1 `/anthropic/v1/messages`, all POST/no query. C1/R1 Bearer; A1 reference dual-header behavior is not a settled vendor auth choice.
- Exact saved model ID; P supplies no models. Golden C1(model=saved-id); preserve tool IDs and nullable usage. Existing Sluice DeepSeek preset must remain unchanged.
- P6.2 planner must inspect DeepSeek effort/model and Responses contracts, pin a real model golden, settle A1 header and HTTP1 evidence. Full-history state proposal only; family terminals still need per-source fixtures. Official-doc/issue checks and separate discovery/quota/pricing/limits NOT_RUN. No auth probing or retry.
