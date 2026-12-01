# azure — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules](INDEX.md); [azure.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/azure.go), P458–467/H; MIT, notices copied none.

- Saved resource origin, e.g. `https://test-resource.openai.azure.com`; source also recognizes cognitiveservices.azure.com and services.ai.azure.com resource suffixes. Do not grant arbitrary suffix destinations without saved origin authorization.
- **GA v1 reference** POST C1 `/openai/v1/chat/completions`, R1 `/openai/v1/responses`; model in body is deployment name; no request api-version query. H injects api-key. Entra Bearer is different scoped auth, not an API-key header substitution.
- Official [switching endpoints](https://learn.microsoft.com/en-us/azure/foundry-classic/openai/how-to/switching-endpoints) fetched (revision in INDEX) corroborates v1 and deployment-name semantics; page example Entra scope `https://ai.azure.com/.default`. It uses OpenAI SDK API-key argument, so literal wire-header compatibility still needs precise REST doc cross-check.
- Golden C1(model=deployment-test), no query and exact saved host. Classic `/openai/deployments/<deployment>/...?api-version=...` target in P6 remains separate and unimplemented, not silently normalized away. Source discovery tries `/openai/deployments?api-version=2022-12-01` then `/openai/v1/models`; do not port automatic fallback.
- P6.3 missing classic version/encoding golden, Entra scope/authority, v1 exact auth/effort/tool/usage/terminal/HTTP1 cases. Full-history stateless candidate; discovery failure must not mistake catalog IDs for deployments. Combined issue search no results; quota/pricing/limits unverified; no retry.
