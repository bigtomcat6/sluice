# workbuddy-ai — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Common rules/license](INDEX.md).
Inspected [C packages/workbuddy/index.mjs](https://github.com/magpie-community/plugins/blob/39de03001d399ed878bf074d67f4bcb581e56624/packages/workbuddy/index.mjs) intl SITES 88–109 and native/comment/auth symbols. Root MIT/manifest read, copied code/fixtures/notices none; full audit incomplete.

- **International** technical origin `https://www.workbuddy.ai`, public authID `workbuddy-desktop-ai`, platform workbuddy-ai. Browser token poll `/v2/plugin/auth/token?state=...`, refresh `/v2/plugin/auth/token/refresh` candidate; API key separate. No permission implied by matching CN code or same uid; enterprise binding requires explicit tenant authorization.
- Source says intl `/v1/messages`, `/v2/messages`, `/v1/messages?beta=true` are unavailable (dated source observation, not our live probe); **do not inherit CN native Messages**. Chat base `api(site)=endpoint+/v2` with OpenAI-compatible SDK suffix implies candidate POST `/v2/chat/completions`; final config/header fixture still internal research. Bearer auth source.
- Golden candidate saved intl Chat model `kimi-k3` from inspected static array, validate intl origin and no CN fallback; exact AI_MODELS/effort/config eligibility needs full extraction. Source marks GLM images unreliable despite config; not universal multimodal support. SSE/gzip/terminal/tool/usage cases remain missing.
- Free-window source mentions deepseek-v4.1-flash/-sg, not every model/plan free. Quota/pricing/checkin are separate unverified capabilities. Portable conversation/signature schema and P5 refresh fencing need fixtures; no desktop decrypt/store writes or channel bypass.
- P6.6 owner: complete independent auth/tenant/models/path/HTTP1 docs and golden; official/issue checks NOT_RUN. No retries, tenant/region switch or anti-abuse prompt rewrite.
