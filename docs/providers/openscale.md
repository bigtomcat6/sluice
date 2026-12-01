# OpenScale preset (unverified)

Shipped catalog ID `openscale`, display name `OpenScale`. The preset is
`Verified: false`: it was compiled from the official pages on 2026-11-27
without a live key or authenticated probe.

## Wire contract

- OpenAI Chat Completions base: `https://api.openscale.so/v1` with
  `Authorization: Bearer`; the Responses API uses the same base. Anthropic
  Messages use `/anthropic/v1/messages` and are not part of this preset.
  Sources: <https://openscale.so/docs>, <https://openscale.so/setup.md> and
  <https://openscale.so/docs/models>.
- Exact wire model for the router's public model:
  `deepseek/deepseek-v4.1-flash` (the catalog's public alias does not match
  this provider).
- Documented limits for that model: 1,048,568 context / 384,000 output. A
  `max_tokens` above the output limit is refused with `400
  max_tokens_exceeded`.
- Reasoning arrives in `reasoning_content` and is billed as output. The Chat
  docs document `reasoning` and `reasoning_effort`; the model catalog lists
  reasoning efforts `none`, `low`, `high` and `max`. Reasoning is on by
  default. The preset keeps the common DeepSeek wire shape; the exact accepted
  thinking fields remain unverified until a live run.
- The preset sends `X-Wait-For-Slot: false`. On a plan key this makes a request
  whose plan slots are all busy return `429 plan_slots_busy` with
  `Retry-After` immediately instead of waiting on OpenScale. Pay-as-you-go
  keys ignore the header.

## Limits and slots

OpenScale applies limits per account (shared by its keys) and per model
(pinned versions share a budget; fast mode is a separate model).

- Set the model-scope concurrency equal to the plan's simultaneously running
  agents: Lite 1, Plus 2, Pro 4, Crew 8, Fleet 16, plus purchased slots where
  available.
- The documented per-model budgets are 100 requests/minute and 10,000,000
  tokens/minute (prompt, cached prompt and completion combined). Set them at
  the provider or model scope as needed; they are saved configuration, not
  preset behavior.
- The plan covers the plan key and the plan model
  `deepseek/deepseek-v4.1-flash`. A plan key calling another model gets
  `400 model_not_in_plan`; `:fast` and `service_tier: priority` are outside
  the plan and billed to balance.
- `402 insufficient_credits`, `402 key_spend_limit_reached`,
  `402 plan_payment_failed` and `403 plan_ended` use the existing
  account/quota and health paths. This change does not add a dedicated
  `plan_slots_busy` classifier; the immediate 429 currently follows the
  ordinary rate-limit/failover path. Treat the dedicated slot-busy handling as
  remaining work before relying on this preset at full concurrency.
- Expand by upgrading the plan or buying slots, not by adding accounts: the
  terms restrict resale/shared keys.

## Remaining live checks

Authenticated `GET /models`, one short Chat completion, reasoning replay, the
exact `plan_slots_busy` 429 body and `Retry-After` value, plan-slot behavior
with `X-Wait-For-Slot: false`, and the 402/403 quota paths. These require a
paid OpenScale key and are NOT_RUN for this change.
