# Instance image input — OpenCode wire capture

Date: 2026-11-24 (Australia/Sydney). Checkout: `model-router-instance-images`
(branch `feat/instance-images`, Draft PR #208).

No provider request was made. A synthetic loopback fake
(`127.0.0.1:18927`) recorded OpenCode's Chat Completions bodies with
`OPENCODE_CONFIG` pointing at the lab config and
`OPENCODE_DISABLE_PROJECT_CONFIG=1`; the only image was a generated solid-colour
PNG. The capture contained no user data, credentials or provider traffic.

## Observed shapes

- The first turn that asked to read an image contained only text plus the normal
  tool list. The fake replied with one `read` tool call.
- The tool-continuation request had these messages, in order:
  1. system prompt,
  2. user text ("read the local image …"),
  3. assistant message with `tool_calls`,
  4. `role: "tool"` with text content only ("Image read successfully"),
  5. a separate `role: "user"` message whose content is exactly the image
     `image_url` data URL.
- OpenCode therefore already puts a `read` image in a user message *after* the
  tool result, not inside the tool message.

## Consequence for the implementation

- `protocol.InspectRequestMediaWithin` sees that image in the allowed user slot;
  no media conversion is needed for this OpenCode version.
- `protocol.NormalizeChatToolImagesWithin` remains as a safety net for clients
  that do put `image_url` parts inside a Chat tool message: it moves the exact
  raw parts into one following user message (adding a short note only when the
  tool text would otherwise be empty) and never drops them.
- A direct chat attachment was not captured in this run. It is expected to
  arrive as a user-message part, which is the shape the gateway already admits
  and the dispatch tests cover.
