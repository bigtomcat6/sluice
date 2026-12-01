# OpenCode Go and CommandCode subscription quotas

User-authorized scope: implement the two quota readers and GUI display following
the research proposal accepted in chat; independently investigate OpenDesign.

Go Core owns credentials, outbound requests and a bounded in-memory cache.
Dedicated authenticated control endpoints keep quota I/O outside routing and
snapshot generation: GET `/api/v3/providers/{id}/quota` (60-second cache), POST
`/api/v3/providers/{id}/quota/refresh` (manual refresh, minimum 5 seconds).
Responses include the captured config revision; a changed configuration rejects
an in-flight result. Rust allowlists these exact routes and never reveals tokens.
The frozen v2 TUI, database and configuration schemas remain unchanged.

The response contains provider, vendor, config_revision, status, checked_at,
updated_at (nullable last successful read), error_code (optional fixed code),
plan (nullable), windows and balances (always arrays). Each window has id, unit,
used/limit/remaining/used_percent (nullable), limited (nullable) and resets_at
(nullable). Each balance has id, unit, remaining. Plan contains id and nullable
resets_at. Units are percent or credits, never inferred dollars.

OpenCode reads only the fixed HTTPS official Go usage endpoint with Bearer auth,
parsing rolling, weekly and monthly windows. CommandCode reads fixed HTTPS
credits and subscriptions endpoints, retaining balances even when no subscription
exists. Missing totals remain unknown; no static plan price mapping is used.
Query failures use fixed safe codes; 401, 403, malformed replies, timeouts and
rate limits are distinct. Network failures can retain previous data with stale
status and its timestamp; auth/entitlement changes cannot present old data as live.
Responses and duration are bounded; redirects are disabled; configured lookalike
domains never receive a quota query. Cache identity includes credential content
so a rotated key cannot inherit a prior key's quota. Coalescing concurrent reads
and throttling manual refresh prevent overlapping polls.

The AI Services provider detail loads quota on selection and every 60 seconds
while mounted and connected. It supports manual refresh, meters, native credits,
reset timestamps, loading/unavailable/no-subscription/unsupported/stale states.
Provider changes, config revisions, Core epochs and disconnection cancel or
invalidate older results. Data is per provider and never summed across keys:
multiple keys may share account/workspace allowance. Quotas do not alter routing.

Tests use synthetic keys and isolated fake HTTP transports. Cover parsing,
missing vs zero, credits with no plan, partial failures, resource bounds,
redirection, credential rotation, cache/coalescing, control authentication and
strict route matching, config changes, native routing, GUI cancellation and
rendering. Real account acceptance and installation are separate from offline
implementation verification. OpenDesign research must distinguish source
evidence, unauthenticated probes and authenticated runtime acceptance.
