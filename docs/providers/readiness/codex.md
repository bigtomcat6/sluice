# codex — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Rules/license](INDEX.md), M MIT, copied notices none.
Sources: [account.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/account.go#L979-L995), [signin.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/signin.go).

- Auth observed GET `https://auth.openai.com/oauth/authorize`, POST `/oauth/token`; PKCE code verifier; literal source client `app_EMoamEEZ73f0CkXaXp7hrann` is **Codex CLI's client, not permission to impersonate**. Source scope `openid profile email offline_access api.connectors.read api.connectors.invoke`. Refresh JSON includes client_id, grant_type=refresh_token, refresh_token; exact independently permitted registration/callback/token validation still required.
- Data origin `https://chatgpt.com`; R1 POST `/backend-api/codex/responses`; account claim `chatgpt_account_id` matters independently of model API key. No query candidate, auth Bearer/session/header exact profile still needs codex_request.go review. Source HTTP1 test exists (`codex_http1_test.go`), not run/read fully here.
- Golden proposal R1(model=saved-id), function call `call_id=c1` plus result, completed versus incomplete; actual model list/effort/body-required fields and account header need fixture evidence. Do not copy Codex system prompt/client identity to bypass eligibility.
- P6.4 needs BOTH auth and data-plane goldens, model discovery, stream/usage semantics and portable continuation schema. No official-store read/write; refresh only P5 with fencing. Official-doc/issue checks, quota/pricing/limits NOT_RUN. No retry, account substitution or silent HTTP2.
