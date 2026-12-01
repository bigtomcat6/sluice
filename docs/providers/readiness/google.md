# google — draft-notimplemented

Status: INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md); P171–174, H; MIT, copied notices none.

- **Actual preset is C1**, origin `https://generativelanguage.googleapis.com`, POST `/v1beta/openai/chat/completions`, Bearer Gemini API key, JSON, no query. Native G1 uses a distinct path and `x-goog-api-key`; do not interchange profiles.
- Official `https://ai.google.dev/gemini-api/docs/openai` fetched 2026-10-31 confirms this wire, streaming, function tools and example `gemini-3.8-flash`.
- Proposed golden C1(model=gemini-3.8-flash), `reasoning_effort=low`. Docs map minimal/low/medium/high to 2.5 budgets 1024/1024/8192/24576; Argon minimal maps low; cannot combine effort with explicit thinking config. Do not apply these maps to every model. Preserve thought-signature extensions in tools; exact fields require follow-up thought-signatures source.
- Full-history state only; C1 terminals/usage require fixture confirmation. HTTP1, exact signature/tool correlation and API error cases remain P6.2 internal research. Discovery/quota/prices/limits unverified; issue check NOT_RUN; no retry.
