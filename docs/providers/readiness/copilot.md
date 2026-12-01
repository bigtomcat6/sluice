# copilot — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Rules/license](INDEX.md), MIT, copied notices none.
Read [copilot_signin.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/copilot_signin.go#L1-L110), [account.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/account.go#L1260-L1305).

- Auth POST form `https://github.com/login/device/code` with client_id and scope=read:user; POST `/login/oauth/access_token` with device_code and grant_type. Source client `Iv1.b507a08c87ecfe98` belongs to Copilot editors, not an approved registration for this app. Persist poll interval/expiry/slow_down under P5; never auto-launch editor/CLI.
- GitHub token trades at `https://api.github.com/copilot_internal/v2/token`; response contains token, expires_at, endpoints.api. A server-provided endpoint is not automatically allowlisted: account-bound host must be reviewed/authorized before Core uses it.
- Data default `https://api.githubcopilot.com`; source registers Chat, Responses, Messages, but model-by-model protocol selection is unresolved. M sends VSCode identity headers and X-GitHub-Api-Version `2026-01-09`; do not impersonate or infer third-party permission from literals.
- Candidate golden C1(model=saved-id) at `/chat/completions`, separate R1/A1 fixtures only after exact path/family evidence. Need actual model discovery schema/effort/tool correlation/usage and stream terminal for each exposed model. No generic OpenAI evidence substitution.
- P6.4 auth registration/scope and data-plane profile both remain internal research; HTTP1, limits/quota/pricing and official/issue checks NOT_RUN. Auth tokens P5-only, no store sharing; no retry after token/model refusal or origin switching.
