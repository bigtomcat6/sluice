# Authorized real-provider baseline

Date: 2026-10-10, Australia/Sydney. The user explicitly approved replacing
per-run terminal confirmation with chat authorization for this conversation.
Each run still had its own immutable plan, authorization receipt, exclusive
consumed marker and fixed budget. This did not add a permanent public bypass:
`python3 -m scripts.live_opencode run` still requires its normal TTY confirmation.

Actual path: OpenCode CLI 1.18.35 → private budget gateway → delivered packaged
Router → real HTTPS provider. All three profiles requested DeepSeek V4.1 Flash
with explicit low; internal vendor thinking behavior was not inferred from text.
Only the participating key entered the Core environment. No key values or key
hashes were logged; no user project files were read or modified.

| Provider | smoke | stream | continuation | tools |
| --- | --- | --- | --- | --- |
| CommandCode | PASS | PASS | PASS | PASS |
| DeepSeek | PASS | PASS | PASS | PASS |
| OpenCode Go | PASS | PASS | FAIL | NOT_RUN |

Eleven basic scenarios executed: ten PASS and one FAIL, **15 actual requests**.
Reported usage totals: 5,991 prompt tokens, 1,664 cached tokens (subset of prompt),
673 output tokens. These are usage observations, not monetary estimates.
Every run reported successful cleanup of its owned processes and private fixture.

CommandCode's tools followup reported 768 cached tokens; DeepSeek's tools followup
reported 896. The other executed requests reported zero cached tokens. These tiny
runs do not establish cache sharing or a future hit-rate guarantee.

OpenCode Go continuation stopped at its first invocation: the CLI did not satisfy
this plan's marker assertion. The Core completed one request on the expected
provider/model with known usage and a successful streamed response; no CLI error
or cleanup failure was reported. The second invocation never started, so this
result does not establish whether Go can preserve context in the second turn.
Raw responses were not retained by the approved workflow; the marker mismatch
cannot be attributed to a particular output-format or vendor issue from the
retained evidence alone. The failed plan was consumed and was not retried.

The ordered batch stopped after that basic failure. OpenCode Go tools,
CommandCode/DeepSeek A → B → A, mid-stream switching and tool-turn switching
were **NOT_RUN**, with no higher-stage provider request. CommandCode and DeepSeek
have each met their individual basic prerequisites, but this batch did not enter
higher tests after a preceding basic failure. Synthetic higher-stage results
remain separate from these real results.

See [structured results](2026-10-10-live-validation.json). The private per-run
plans, authorization receipts and reports remain under the ignored
`.router-live-tests/<run-id>/` directory. Source functionality, main, delivered
package, global OpenCode configuration and provider keys were unchanged.
