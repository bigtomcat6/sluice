# mimo-app — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Common constraints/license](INDEX.md).
Inspected [C packages/mimo/index.mjs](https://github.com/magpie-community/plugins/blob/39de03001d399ed878bf074d67f4bcb581e56624/packages/mimo/index.mjs) 1–40, route/base loader and 720–750. Root MIT/manifest inspected, copied code/fixtures/notices none; full-file/license audit incomplete.

- Auth source Xiaomi `https://account.xiaomi.com` ticket/long-poll→passToken→MiMo session cookies. Exact authorize/poll/STS/cookie domain/expiry fields still require function audit. No passwords/real cookies read; no anti-bot bypass.
- Data default SGP `https://mimo-server-sgp.xiaomimimo.com`; RU `https://mimo-server-ru.xiaomimimo.com`, IN `https://mimo-server-in.xiaomimimo.com`, separate authorized region. Source SDK base `/api/route` for Chat; candidate POST `/api/route/chat/completions` requires final call-path trace. Cookie injected Core-only, Authorization removed; X-Mimo-Source/client-version/source UA are not authorized impersonation profiles.
- Source exact static models `mimo-pro`, `mimo-flash`, advertised context 1M/output128K; golden app model=mimo-pro, unchanged. Source fallback maps to Token Plan `mimo-v2.6-pro` and reads tp key after membership_required — **prohibited here**. xiaomi API remains independently configured.
- P6.6 missing route-final-path/auth/effort/tool/stream terminal/usage and HTTP1 fixtures. C1-like body not proof whole C1 conformance. P5 cookie/token secrets, portable region state schema review. Official/issue checks, discovery/quota/prices/limits NOT_RUN. No planKey call, cross-region login or membership-denial resend.
