# xai — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules/families](INDEX.md), P197–199/H, MIT; copied notices none.
- Origin `https://api.x.ai`; C1 `/v1/chat/completions`, R1 `/v1/responses`, A1 `/v1/messages`, POST/no query. C1/R1 Bearer API key; A1 header choice not settled by H's dual-header default.
- Exact saved model ID, no models declared in P. Golden R1(model=saved-id), call_id `c1`, failed/incomplete not success. This API must remain independent of grok subscription/CLI credentials.
- P6.2 missing: per-model family/effort/tool/usage fixtures, A1 vendor auth, HTTP1 eligibility, official-doc and issue checks. Stateless full-history proposal; Responses continuation needs schema review. Discovery/quota/prices/limits unverified, no retry.
