# huaweicloud — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules](INDEX.md), P343–355/H; MIT, notices copied none.

- Origin `https://api.modelarts-maas.com`; plan POST C1 `/plan/v2/chat/completions`, A1 `/plan/anthropic/v1/messages`; paygo C1 `/openai/v1/chat/completions`, A1 `/anthropic/v1/messages`. No query, no Responses in P. Reference uses MaaS key/Bearer for C1, not demonstrated HMAC; A1 auth unresolved.
- Plan region source says 西南-贵阳一/personal account. Golden C1(model=glm-5.3), also P static `glm-5.1`, `kimi-k2.6`, `deepseek-v4.1-flash`, `deepseek-v4-flash`. No license to move key to paygo when quota ends.
- P6.3 missing official auth/region/model/effort/tool/usage/terminal/HTTP1 evidence; pointer `https://support.huaweicloud.com/Token-plan-maas/tokenplan-maas-0001.html`, fetch/issue NOT_RUN. Full-history stateless candidate; discovery/quota/pricing/limits unverified. No signing invention/retry.
