# bedrock — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules](INDEX.md), P418–440,658–675/H, M MIT; notices copied none.

- **Reference path is API-key compatible, not SigV4 Converse.** `https://bedrock-runtime.<saved-region>.amazonaws.com`: POST C1 `/openai/v1/chat/completions`, R1 `/openai/v1/responses`, A1 `/anthropic/v1/messages`. H uses Bearer key for C1/R1, x-api-key for A1. No query.
- P default region us-east-1, enumerated regional choices. Static examples `global.anthropic.claude-haiku-4-5-20251001-v1:0`, `openai.gpt-oss-120b-1:0`; source says runtime has no models list. Golden C1(model=openai.gpt-oss-120b-1:0), region us-east-1; no geographic profile substitution. Effort and tools still model-specific.
- Official [API keys](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html) fetched: Bearer keys, short term ≤12h, long-term region scoped, IAM `bedrock:CallWithBearerToken`; official Converse example POST `/model/us.anthropic.claude-sonnet-4-6/converse`. This does not corroborate every compatible endpoint or H's A1 header.
- Approved P6 additionally requires SigV4/ConverseStream: exact canonical service/region/body vector, eventstream lengths/CRC/exceptions and tool/usage conversion still missing. **Keep this target; do not replace it with Chat-only support.** Parent must settle subcontracts, not infer a signing implementation from P.
- P6.3 owner: source/document compatible routes plus SigV4/eventstream goldens, no auto key generation/metadata calls. Family terminal/usage and HTTP1 need offline cases; full-history state candidate only. Combined public issue search found no results (INDEX); quota/prices/vendor limits unverified; no auth/route retry.
