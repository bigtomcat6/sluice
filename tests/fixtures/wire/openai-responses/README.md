# OpenAI Responses official-style wire fixtures

Synthetic requests/responses shaped after the public official documentation read
on 2026-11-22:

- <https://developers.openai.com/api/docs/guides/migrate-to-responses>
- <https://developers.openai.com/api/docs/guides/function-calling>
- <https://developers.openai.com/api/docs/guides/reasoning>

No request was sent to OpenAI and no captured account traffic is included. IDs,
text, tool arguments and encrypted content are synthetic sentinels.

| File | Covered shape |
| --- | --- |
| `text-response.json` | completed text response with an empty reasoning summary and `phase:"final_answer"` |
| `function-response.json` | reasoning summary + encrypted content, two parallel function calls, `async:false`, direct caller, `phase:"commentary"` |
| `reasoning-response.json` | summary text + encrypted content, `input_transformations`, `phase:"commentary"` |
| `stream-response.sse` | typed SSE with reasoning, message phase, function arguments and a completed snapshot |
| `builtin-tool-response.json` | hosted `web_search_call`; must stay rejected |

The official stream examples omit some deltas that the gateway contract requires
to be complete. `stream-response.sse` therefore supplements the missing
`response.output_item.added` / `response.content_part.added` frames and the final
`response.output_item.done` items so the stream is a complete local state machine;
those frames are not copied vendor traffic.
