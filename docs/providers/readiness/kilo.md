# kilo — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P524–531/H; MIT, copied notices none.
- Origin `https://api.kilo.ai`; POST C1 `/api/openrouter/chat/completions`, Bearer Kilo key when supplied, JSON/no query. P NoKey=true describes free models marked isFree/`:free`, not all models.
- Golden keyed C1(model=saved-id); preserve exact model. `internal/provider/kilo.go` and client-header behavior need read; no client impersonation or conversion from 403 to anonymous retry.
- P6.2 missing free-model public-access proof, model/effort/tools/usage/terminal/HTTP1/auth fixtures. Stateless full-history proposed. Official `https://kilo.ai/docs/gateway`/issue checks NOT_RUN; discovery/quota/pricing/limits unverified.
