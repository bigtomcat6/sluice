# Rate Cloud preset (unverified)

Shipped catalog ID `ratecloud`, display name `Rate Cloud`. The preset is
`Verified: false`: it was compiled from the official pages on 2026-11-27
without a live key or authenticated probe.

## Wire contract

- OpenAI-compatible base: `https://llm.rate-cloud.com/v1` with
  `Authorization: Bearer`. Chat Completions, Responses and `GET /models` are
  documented at <https://rate-cloud.com/en/docs>; slot, RPM and expansion
  terms are on <https://rate-cloud.com/en/how-it-works> and
  <https://rate-cloud.com/en/offer>.
- Exact model ID for the router's public model: `deepseek-v4.1-flash`
  (listed verbatim in the official model table; do not add the `ratecloud/`
  client prefix on the direct API).
- The preset keeps the common DeepSeek `reasoning_content` field. The pages
  mention changing `reasoning_effort` as a separate setting but do not
  enumerate its accepted values or document the DeepSeek `thinking` object, so
  the reasoning wire behavior stays unverified until a live run.
- The docs do not publish a per-model context or output ceiling. The preset
  advertises the catalog's conservative declared minimum, 1,000,000 context /
  65,536 output. Saved model declarations still control the actual route
  budget; do not treat the preset advertisement as a provider-measured limit.

## Limits and slots

Rate Cloud sells slots, not tokens. One standard subscription is four
concurrent requests; a Full model package gives one slot per model. All keys
on the account share the model's slots, and extra keys do not add capacity.

- Set the model-scope concurrency equal to the purchased slot count
  (Rate Cloud: subscriptions x 4; Full model: one per model). Production trial
  data on 2026-11-26 showed an immediate HTTP 429 when local concurrency
  exceeded the slots; with local concurrency equal to the slots, 708 attempts
  produced no slot-full 429.
- Set the provider-scope request rate to the account RPM: 20 by default, 25
  after the first qualifying paid purchase or renewal, plus any purchased
  RPM upgrade. All models, keys and connections share it.
- The capacity limits are saved configuration and apply to later turns after a
  save; they are not read from the preset.
- Expand by adding subscriptions or an RPM upgrade on the same account. The
  terms prohibit using multiple accounts to bypass the shared RPM limit.
- The exact error code/type returned on slot exhaustion is undocumented; the
  measured message is localized, so the router does not match it. A generic
  429 remains fallback-eligible under the existing policy.

## Remaining live checks

Authenticated `GET /models`, one short Chat completion, reasoning replay, the
slot-exhaustion response headers/body, subscription-expiry behavior, and
whether multiple keys really share slots. These require the user's key and a
paid/trial account; they are NOT_RUN for this change.
