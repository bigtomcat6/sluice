# bedrock-mantle — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Sources/rules](INDEX.md); P441–457,678–686/H and [provider.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/provider.go#L1800-L1875); MIT, notices copied none.

- Origin `https://bedrock-mantle.<saved-region>.api.aws`. Open models C1 `/v1/chat/completions`, R1 `/v1/responses`; closed GPT/xai source model branch uses `/openai/v1/chat/completions` or `/openai/v1/responses`. A1 `/anthropic/v1/messages`. POST/no query. Reference Bearer C1/R1, x-api-key A1.
- In-region models only per P: example `openai.gpt-oss-120b` (different from runtime `...-1:0`), `anthropic.claude-sonnet-5`; GET `/v1/models` source claim. Golden C1(model=openai.gpt-oss-120b) on `/v1`, reject guessed `global.` rewriting. M `MantleBase(other=true)` alternate-route learning must not become a resend.
- Official [API keys](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html) confirms distinct `bedrock-mantle:CallWithBearerToken` permission, not same authority as runtime. Key scope follows region; permission to access one endpoint does not imply all models.
- P6.3 still needs exact compatible route documentation/model classification, effort/tools/usage/terminal, HTTP1 and signature scope if signed mode retained. No guessed `bedrock` service signing. Full-history state candidate; discovery wire and quotas/prices/limits not verified. Combined issue search no results, no auth/route/region retry. Approved target remains incomplete.
