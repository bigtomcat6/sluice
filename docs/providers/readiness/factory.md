# factory — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Common constraints/license](INDEX.md).
Inspected [C packages/factory/index.mjs](https://github.com/magpie-community/plugins/blob/39de03001d399ed878bf074d67f4bcb581e56624/packages/factory/index.mjs) 1–58,886–914 and wrapper/auth paths. Root MIT/manifest inspected; imported `anthropic-tools.mjs` unread; copied code/fixtures/notices none, full license closure still internal work.

- WorkOS origin `https://api.workos.com/user_management`, device `/authorize/device`, authentication/refresh routine uses client `client_01HNM792M5G5G1A2THWPXKFMXB` (Droid production client). Public ID is not our registration/permission. Source also supports fk API key as Bearer. Exact WorkOS token path, organization/region claims and rotation fields require full audit.
- Data saved US `https://api.factory.ai` or EU `https://api.eu.factory.ai`; POST A1 `/api/llm/a/v1/messages`, R1 `/api/llm/o/v1/responses`, C1 `/api/llm/o/v1/chat/completions`, Google wrapper `/api/llm/g/v1/generate` with body model. Do not forward native Google model URL unchanged.
- Source per-model registry includes wire, `x-api-provider`, efforts/context/output. Exact concrete model fixture still needed; golden candidate registry model→its declared wire, not fallback among four protocols. `auto` excluded (client routing); high-cost explicit-opt-in models cannot be autoenabled.
- Source Droid identity/version headers and refusal-prompt rewriting are not permissions. Do not copy identity spoofing or rewrite refusal triggers. Wrapper tool-name correlation/stream termination and usage null require `anthropic-tools.mjs` plus per-family goldens; refresh only P5 independent store.
- P6.6 missing complete auth/registry/header/wrapper/body/terminal audit, HTTP1 and third-party use docs. Official/issue checks NOT_RUN; discovery/quota/pricing/limits unverified. No org/region/token retry; source rotation does not authorize shared-store writing.
