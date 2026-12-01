# commandcode — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P532–536/H; MIT, copied notices none.
- Origin `https://api.commandcode.ai`; POST C1 `/provider/v1/chat/completions`, R1 `/provider/v1/responses`, A1 `/provider/v1/messages`; C1/R1 Bearer key, A1 auth unresolved; no query.
- P says Claude models Messages-only, others Chat/Responses per model list. Golden non-Claude C1(model=saved-id); reject Claude-to-Chat selection before send once list schema settled. API is independent of commandcode-plan; old preset unchanged.
- P6.2 missing list schema/real model/effort/tool/usage/terminal/HTTP1 and auth docs. Full-history stateless proposal. Official `https://commandcode.ai/docs/provider`/issue checks NOT_RUN; quota/prices/limits unverified. No package/plan retry.
