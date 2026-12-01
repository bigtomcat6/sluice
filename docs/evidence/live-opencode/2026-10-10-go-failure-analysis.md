# OpenCode Go first-turn marker failure: bounded analysis

Date: 2026-10-10, Australia/Sydney. Source examined at `10af808`; no production
code or test verdict changed. No additional provider request was dispatched.

## What the original evidence establishes

The Go continuation case made one request and stopped before its second
invocation. Core completed the expected provider/model request, the gateway
observed a valid terminal streamed response, no CLI JSON error or execution
exception was reported, and cleanup succeeded. The retained marker assertion
was false. At 5.171 seconds and 35 reported output tokens, retained evidence does
not show a timeout or output-limit failure.

`cli_success=false` means both "all planned invocations ran" and "their exit
codes were zero" in the evaluator. Because one of two planned invocations never
ran, that boolean is not independent proof of a nonzero CLI exit. The report
omitted the individual exit codes and CLI event sequence, so those cannot be
reconstructed from this artifact.

This did not exercise second-turn memory or provider switching. The missing
second-turn assertion (`history_carried=false`) is a downstream consequence of
stopping, not demonstrated context loss. Cached tokens were known zero, but
cache usage is not an input to the first-stage marker predicate or route choice.

## Confirmed test-observer edge case

`parse_cli_event` checks the entire marker inside each completed `text` event
individually. `EventCollector` stores booleans but never assembles text across
completed text parts. Offline input using the same 35-character marker:

| Synthetic completed parts | Current CLI marker result | Joined text contains marker |
| --- | --- | --- |
| One complete marker | true | true |
| Marker split into two text parts | false | true |
| Underscore escaped as Markdown | false | false |
| One wrong marker character | false | false |

The first split row proves a possible false-negative in the observer. It does
not prove that the original Go response had this shape, because no original
text or event sequence was retained. Escaping or copying a character incorrectly
also remains possible; neither was observed in the retained original report.

The SSE observer already carries a short tail across content deltas; it detects
the synthetic split marker correctly. Its marker flag and the CLI part counts
were also omitted from the final report, losing the distinction between a
provider-output mismatch and a CLI-part observation mismatch.

OpenCode 1.18.35 [session processor](https://raw.githubusercontent.com/anomalyco/opencode/v1.18.35/packages/opencode/src/session/processor.ts)
accumulates ordinary text deltas in a text part, and its
[run command](https://raw.githubusercontent.com/anomalyco/opencode/v1.18.35/packages/opencode/src/cli/cmd/run.ts)
emits completed text parts as JSON events. Thus ordinary transport/SSE chunking
is already assembled by OpenCode; the observer edge case requires multiple
completed text parts. The current Router relay forwards validated raw SSE frames
in the unchanged path; its optional transformation remaps reasoning fields,
not marker characters. This static inspection is not a byte comparison of the
original live response.

## What is needed to distinguish the causes

One bounded diagnostic would reuse the failed first-turn prompt, keeping low,
2048 output-token cap and 180-second deadline, with a hard gateway cap of **one
request** and no second turn or higher test. In memory it would compare Router
content deltas with the CLI's completed text parts and record only equality /
marker booleans, lengths, event counts, exit code and edit positions. No raw model
output, reasoning, provider key or key hash would be persisted. It would be
separate diagnostic evidence, never a prerequisite PASS or retry of the consumed
plan. A successful new observation would not retroactively explain or erase the
old failed run.

That proposed request was rejected by automatic approval review: it considered
this new diagnostic purpose insufficiently covered by the earlier session-level
approval. No diagnostic script, authorization record or new call was created.
Explicit approval of this one-request diagnosis is required before retrying the
proposal. High-level tests remain stopped.

## Subsequent explicitly approved diagnostic

The user then explicitly approved this one-request diagnostic. Run
`442a5e20-8766-4499-854a-3186efd5a7c2` made exactly one Go request with the
original failed first-turn prompt and marker, low, a 2048-token cap and a
180-second deadline. It completed in 4.184 seconds with HTTP 200, finish reason
stop and CLI exit 0; all owned resources were cleaned.

The Router side contained 11 content deltas. CLI emitted one completed text part.
Both decoded texts were identical, 35 characters long, and matched the original
marker exactly; no edit positions were found. The diagnostic did not reproduce
the first-turn failure, and the multi-completed-part observer edge case was not
present in this observation. It confirmed a working first-turn path with these
inputs; it did not execute or validate the second turn.

The original failure remains unchanged and is not retrospectively attributed to
output formatting, copying, missing CLI events or split text parts. Its raw text
and event sequence were discarded, so the original exact cause remains unknown.
A persistent configuration incompatibility is not supported by the passing
smoke/stream and this successful same-prompt diagnostic. The plausible remaining
class is a transient first-turn output or observation mismatch. The independent
offline observer edge case remains a separate known defect, not a demonstrated
cause of the historical live failure.

No further diagnostic retry or higher test was started. This diagnostic is not
registered in the live prerequisite index and cannot replace the failed
continuation result. Only comparison booleans, lengths, counts, exit code and
cleanup facts were persisted; response and reasoning text were not saved. See
[diagnostic facts](2026-10-10-go-marker-diagnostic.json).
