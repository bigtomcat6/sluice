# Outbound identity

This document describes the boundary between an admitted request and the HTTP
request Core sends to a provider. It covers inference dispatch and every
auxiliary external client. It does not change routing, failover, privacy or
quota behavior, and it is not live-provider acceptance.

## Transport policy

Every external HTTP client goes through `outbound.Transport`. The transport is
the final guard, not a general header-forwarding path:

- it deletes every `X-ModelRouter-*` header in any spelling;
- it deletes every `User-Agent` spelling, then writes exactly one value;
- the only permitted nonblank value is the exact neutral inbound value
  `http-client/1.0`; a product name, version, mixed case or surrounding
  whitespace becomes the canonical blank;
- a blank is written as one empty `User-Agent` value, which stops net/http from
  adding its own `Go-http-client/1.1` default.

The inbound value is validated separately: exactly one value of 1–256 printable
ASCII bytes. A valid value that is not the exact neutral value is retained only
for internal observation and is blanked at vendor egress. An invalid, multiple
or absent value is treated as absent. `TestTransportUserAgentEgressPolicy` pins
the allowlist; `TestOutboundIdentityDispatchWire` checks the value at a real
loopback receiver after the production transport has serialized it.

## Inference allowlist

At the data edge Core accepts only the values it needs for admission and
routing. The important ones are:

- `Content-Type: application/json`;
- exactly one local data-token carrier: `Authorization: Bearer …` everywhere,
  `x-api-key` only for Anthropic Messages, and `x-goog-api-key` only for Gemini;
  duplicate, mixed or misplaced carriers fail closed;
- one optional session alias from the internal spellings `x-router-session`,
  `x-opencode-session`, `x-session-affinity` or `x-session-id`; its raw value is
  hashed to an installation-keyed HMAC and is never forwarded. The separate
  `x-opencode-session-id` is a logical client-session observation, not affinity
  or routing identity, and is not forwarded either;
- optional `X-ModelRouter-Client: opencode`, an observation marker that never
  changes authentication, session, routing or permission;
- an optional `anthropic-version: 2023-06-01` on the Messages entry, which is
  validated rather than copied to the target;
- a strict execution handle only on the strict path; it is local control input,
  never a vendor header.

Other client headers are not an egress allowlist. Cookies, `Origin`, `Referer`,
`Forwarded`, `Via`, `From`, `X-Forwarded-*`, `X-Real-IP`, `CF-Connecting-IP`,
`True-Client-IP`, `X-Client-IP`, RPC/tenant envelope headers and any other
ingress header stay local. Preparation builds a fresh target header map rather
than copying the ingress request, so those headers cannot ride along by
default. The neutral-or-blank `User-Agent` is the only inbound value that can
appear on the vendor wire.

## Resolver-owned target headers

For each frozen candidate, Core builds only:

- `Content-Type` and `Accept` from the target protocol and frozen stream mode;
- the protocol's authentication header and the resolved credential;
- fixed descriptor/preset compatibility headers, currently the Messages
  `anthropic-version: 2023-06-01`;
- recognized protocol compatibility options for the selected protocol/preset,
  where supported; no arbitrary header contributes.

The credential is resolved from the frozen account reference. A client-supplied
credential, cookie, beta flag, organization/workspace override or redirect
header is never reused as target material. No inbound header is copied, and no
arbitrary configured header is copied; the selected descriptor/preset owns the
target header set. `TestNativeTargetURLAndHeaders` and
`TestNativeTargetNoLeakOrRedirect` pin this separation.

## Configured headers, templates and storage

Private `router.json` v6/v7 has no provider `headers` member. Strict
router-document parsing rejects a user-supplied `headers` map as an unknown
field, so it is neither read nor saved and no saved-header egress path exists.

The compiled `configured.Route.Headers` and `catalog.Template.Headers` maps are
internal representations, not persisted user configuration. In production they
are populated only from the selected trusted catalog preset; a custom provider
leaves them empty. The OpenAI Chat finalizer applies an explicit name allowlist:
`x-wait-for-slot` is the one recognized entry; the only builtin source is
OpenScale's fixed `X-Wait-For-Slot: false`, applied only when that preset is the
selected Chat target. No user-supplied, custom-provider or test-only name
contributes. `User-Agent` stays under the transport policy above, and router
identity, reserved session spellings and `{session}`-derived values stay local.

`TestConfiguredSessionIdentityNeverReachesVendor` covers session spellings and
mixed literals; `TestTrustedConfiguredHeadersKeepLocalIdentityLocal` covers the
local credential, session, observation, RPC/tenant and forwarding categories.
The internal header validator still rejects router-managed names such as
`Authorization`, `Host`, `Content-Type`, `Content-Length`, `Accept`, connection
and framing headers for any compiled map.

## Body identity

Before the final body is sent, Core removes the standalone client identity
members `prompt_cache_key`, `safety_identifier` and `user`, the direct
`metadata.user_id` member, and the reserved Mistral Vibe metadata names
described below. Other sibling metadata, nested lookalikes and the prompt
remain unchanged. The removal runs after conversion and configured overlays, so
a converted or stored field cannot reintroduce them. Outside the approved
Mistral Vibe exception below, Core does not add a router tag or a
provider-specific body tag. `TestVendorIdentityFieldsAreStrippedFromFinalBody`
and `TestConfiguredOverlaysCannotReAddVendorIdentity` cover the final body;
`TestOutboundIdentityDispatchWire` repeats the check at the loopback vendor
receiver.
Auxiliary clients do not construct inference bodies, but they use the same
outbound transport.

## Explicitly approved Mistral Vibe credential exception

The only explicitly approved provider-specific body-identity exception is the
Mistral Vibe attribution recorded in #4 `d37a2e7`. It is limited to the
canonical Mistral Chat target (`https://api.mistral.ai/v1` with OpenAI Chat)
and to a key the Mistral quota reader verifies as a Vibe (`chat`) key. It is
never a general identity profile and never authorizes metadata for another key
kind, base URL, protocol or provider.

| Metadata value | Reason |
| --- | --- |
| `"version":"3.2.0"` | The Vibe client version recorded from upstream `mistral-vibe` commit `4f1f29be` (`pyproject.toml`). It changes only with a newer published client. |
| `"call_source":"vibe_code"` | Vibe's call-source marker, used to attribute the request to Vibe rather than the Studio API side. |
| `"host_kind":"local"` | Vibe's local-host execution kind. |
| `"call_type":"main_call"` | The final message role is `user`, Vibe's first main-call turn. |
| `"call_type":"secondary_call"` | Every other tail: a tool result, an assistant prefill or no messages. A compaction that ends in a user message is approximated as `main_call` because Core cannot distinguish it. |

The four member names `version`, `call_type`, `call_source` and `host_kind` are
reserved for this exception. Before the final body is sent, Core removes every
direct occurrence of them from the top-level `metadata` object, including
client-injected and configured values, so a non-Vibe send cannot carry Vibe
metadata even when the client forges the quartet. Other direct members are
preserved, subject only to the ordinary identity removal of `metadata.user_id`.
Nested lookalikes are ordinary client metadata and are not reserved-name
matches.

For a key the Mistral quota reader verifies as a Vibe (`chat`) key, Core writes
exactly one canonical value for each reserved member in Vibe's serialized order
(`version`, `call_type`, `call_source`, `host_kind`). A client or configured
duplicate is replaced, not repeated, and legitimate siblings from an object
`metadata` value keep their raw bytes; a non-object configured `metadata` value
is replaced by the generated object because it has no siblings to preserve. The
four generated members are recognized by preparation provenance and skip
ordinary scanning; identical literals anywhere else are ordinary text and
remain subject to privacy rules. The generated object does not authorize ingress
credentials, session or RPC metadata, or any other provider field.

The approved purpose is Vibe-quota attribution: a `chat` key spends the Vibe
monthly budget, while an `api`/Studio key spends the API budget. The exception
does not bypass generic privacy or identity handling.

No attribution is generated for an `api` or unknown key, a non-canonical base,
or another protocol. No other provider-specific metadata exception exists.
Outside that generated case, every final body keeps client or configured
metadata except the direct `metadata.user_id` member and the reserved Vibe
names, and is otherwise preserved.

The `TestMistralVibeAttribution*` and `TestMistralReservedMetadata*` cases cover
value order, call type, key kind, base, configured metadata, reserved-member
scrubbing, byte preservation and the body bound. `TestMistralChatVibeAttributionPrivacyScopes`,
`TestInstanceMistralVibeAttributionPrivacy` and
`TestDoctorProbeAddsMistralVibeAttribution` cover ordinary, instance and
standalone-doctor dispatch. `TestOutboundIdentityDispatchWire` checks the exact
member counts and sibling preservation at a real loopback receiver for a
verified Vibe key and for non-Vibe keys that inject the quartet. A failed
key-kind lookup leaves the body without attribution.

## Client inventory and evidence

`TestOutboundClientInventory` registers every non-test HTTP client construction
under `internal` and `cmd`. Each external client must wrap with
`outbound.Transport` and have its own `*_identity_wire_test.go` scene that
captures the serialized request at a loopback receiver with
`outboundtest.CaptureWire` and asserts it with `outboundtest.AssertVendorWire`.
The scenes cover inference dispatch, the doctor probe, model catalog,
image-capability refresh, quota reads, the OpenDesign control plane and privacy
artifact fetch. Loopback control, supervisor and stop clients are registered as
local and are not vendor clients.
`TestOutboundClientInventoryRejectsUncapturedNewClient` proves a new
construction cannot silently skip review.

All behavior above is established by source and offline tests with synthetic
keys and loopback receivers. The Vibe exception uses a fake local key-kind
lookup; no live Mistral request, real Vibe key or real quota or billing effect
was tested or is claimed here. The commit references are provenance, not a
claim that a real service was tested.
