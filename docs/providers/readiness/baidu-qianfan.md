# baidu-qianfan — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules](INDEX.md), P276–295/H; MIT, notices copied none.

- Origin `https://qianfan.baidubce.com`. Personal plan POST C1 `/v2/tokenplan/personal/chat/completions`, R1 `/v2/tokenplan/personal/responses`, A1 `/anthropic/tokenplan/personal/v1/messages`; enterprise substitutes `team`; paygo C1 `/v2/chat/completions`, R1 `/v2/responses`, A1 `/anthropic/v1/messages`. No query.
- H's reference C1/R1 auth is **Bearer key**, not a demonstrated cloud signature. A1 dual-header default unresolved. Each plan has its own key; no fallback spending paygo.
- Static plan models include `qianfan-code-latest`, `deepseek-v4.1-flash`, `glm-5.3`; golden personal C1(model=qianfan-code-latest). P says plan lists absent, paygo GET `/v2/models`; source lists union of plan models, so per-plan membership still needs verification.
- P6.3 owner: official `https://cloud.baidu.com/doc/qianfan/s/Dmrabu8b6` auth/schema/model proof, token/signature mode decision, effort/tool/usage/terminal/HTTP1 cases. No signing algorithm inferred from name. Stateless full-history candidate; official/issue fetch NOT_RUN. Discovery/quota/pricing/limits unverified; no retry.
