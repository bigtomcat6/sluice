# claude — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Rules/license](INDEX.md), M MIT, copied notices none.
Read [signin.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/signin.go#L340-L345), [account.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/account.go#L356-L360), google.go risk warning.

## Auth and data plane are BOTH gated
- Actual current M login delegates to `claude auth login`; `account.go` explicitly says Magpie **never directly requests** claudeBase with a Claude sign-in. The pinned source is therefore not evidence for a standalone OAuth+direct-Messages adapter. Do not execute the CLI or read Keychain/store.
- Observed test authorize origin `https://claude.com/cai/oauth/authorize`; pasted callback `https://platform.claude.com/oauth/code/callback`. Exact independently authorized client registration, token endpoint, scopes, PKCE/refresh and expiry require further public source/docs research; no fabricated generic OAuth.
- Data-plane candidate is A1 at `https://api.anthropic.com/v1/messages`, but credential/header/client identity and CLI mediation are unresolved. No model list/effort mapping settled. Golden requirement A1(model=saved-id), tool_use/result `t1`, signed thinking and message_stop; **not an executable source contract yet**.
- P6.4 planner must inspect claude_signin.go and gateway Claude bridge, then official independent-use terms/protocol. CLI bridge is outside approved P3; if it proves necessary, stop this path and present UNAPPROVED permission/architecture proposal, not hidden subprocess capability.
- Auth tokens P5-only; portable thinking/history schema still needs review. HTTP1/errors/tools/usage/quota/discovery/pricing/limits unverified; official/issue checks NOT_RUN. No retry, client impersonation or shared-store refresh. No external vendor denial established.
