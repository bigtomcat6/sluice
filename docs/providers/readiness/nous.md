# nous — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P476–486/H; MIT, copied notices none.
- Origin `https://inference-api.nousresearch.com`; POST C1 `/v1/chat/completions`, Portal key Bearer, JSON/no query. P deliberately does not advertise general Messages: `/v1/messages` only serves anthropic/* according to source comment.
- Models are `vendor/model` IDs from `/v1/models` per P; no specific static ID. Golden C1(model=vendor/model) is synthetic; do not strip prefix. Full-history stateless candidate.
- P6.2 missing official model/auth/effort/tool/usage/terminal/HTTP1 fixtures. No assumption all Hermes models share reasoning. Official/issue checks and actual discovery/quota/prices/limits NOT_RUN. No protocol retry.
