# chatgpt-api — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Rules/license](INDEX.md), MIT, copied notices none.
Read [chatgpt_api.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/chatgpt_api.go#L1-L95) and targeted token/validation symbols.

- SIWC authorize `https://auth.openai.com/api/accounts/authorize`, token `https://auth.openai.com/api/accounts/oauth/token`, resource `https://api.openai.com/v1`. Public registration marker `dynamic_agent_client`; callback returns app-specific client ID alongside code, then that ID is used for code exchange/refresh/revoke. **Not Codex CLI's client.** Source loopback 127.0.0.1:1455; exact callback path and dynamic-registration conditions still need audit.
- Scopes `openid profile email offline_access resource.invoke chatgpt.tokens.use.direct`; source checks direct scope. `ext_agent_host_id` is stable machine binding. Need independent official SIWC registration permission, issuer/aud/nonce and token authenticity validation evidence, not generic JWT claim decoding.
- Data Bearer access token to R1 POST `https://api.openai.com/v1/responses`; own app instructions, no Codex backend/prompt substitution. Golden R1(model=saved-id), call_id `c1`, completed/failed/incomplete; actual allowed model list/effort and response usage still need source fixtures.
- P6.4 auth state needs clientID/hostID/subject/scope binding; access/refresh/ID tokens only P5, no public PortableState. Registration is observed dynamic, **not evidence that an external manually registered client is already missing**. Official-doc/issue checks NOT_RUN.
- Source claims usage shown on ChatGPT settings page, not a quota API contract. No scraping/login. HTTP1/model/tools/stream/usage/limits/pricing unverified; no retry or shared Codex credentials.
