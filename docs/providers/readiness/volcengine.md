# volcengine — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules](INDEX.md), P125–154,356–380/H; MIT, notices copied none.

- Origin `https://ark.cn-beijing.volces.com`; coding POST C1 `/api/coding/v3/chat/completions`, R1 `/api/coding/v3/responses`, A1 `/api/coding/v1/messages`; agent plan `/api/plan/v3/{chat/completions,responses}`, A1 `/api/plan/v1/messages`; paygo C1/R1 `/api/v3/{chat/completions,responses}`. No query; **do not append another v1 to C1/R1**. A1 exact assembly must be corroborated against official Messages path before fixture approval.
- Reference H C1/R1 Bearer plan key, A1 auth unsettled; not proof that every Volcengine service uses key rather than signature. Golden coding C1(model=ark-code-latest). Static source plan models from arkPlanModels, not general `/models`; Coding general list isn't plan eligibility, Agent 404 according to P, paygo list only.
- P6.3 missing official `https://www.volcengine.com/docs/82379/1925114` path/auth/model/effort/tool/usage/terminal/HTTP1 verification; official/issue checks NOT_RUN. Full-history stateless candidate. Discovery/quota/pricing/limits unverified. Never silently bill paygo or retry another plan.
- Follow-up symbol search locates **separate quota signing** M `internal/provider/volcengine_usage.go:193` (`volcSign` with AK/SK/region/query/body). Inference key mode does not authorize this capability; function/official scope/goldens remain unread internal P6.3 work, not proof no signing source exists.
