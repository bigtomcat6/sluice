# Subscription quotas

In **AI 服务 → 提供商**, select a saved provider to see its subscription quota.
The page loads on selection and refreshes every 60 seconds while connected and
mounted. **刷新额度** asks for a fresh read; the Core enforces a five-second
minimum between vendor queries. OpenCode Go, CommandCode, ClinePass, Zro,
AMD Radeon Cloud and Mistral use the provider's existing credential reference
and need no second key. OpenDesign reads use its own quota-account binding,
described below; it never replaces the inference key.

| Provider base URL | Display |
| --- | --- |
| `https://opencode.ai/zen/go/v1` | Five-hour, weekly and monthly used percentages, limit state and reset times |
| `https://api.commandcode.ai/provider/v1` | Five-hour/weekly native credit windows, remaining monthly/purchased/free credits, optional plan and billing-period end |
| `https://api.cline.bot/api/v1` | ClinePass five-hour, weekly and monthly used percentages and reset times |
| `https://zro.moonmath.ai/v1` | Zro daily free remaining percentage plus paid plan and purchased pack unit amounts (USD only) |
| `https://developer.amd.com.cn/radeon/api/v1` | AMD Radeon Cloud daily points spend window plus a separate optional model breakdown whose period is vendor-defined |
| `https://api.mistral.ai/v1` | Both monthly budgets: the key's own Vibe (`chat`) or Studio (`api`) budget plus the other budget when positive and display-only, in the vendor's native currency, optional pay-as-you-go state, reset time and optional Free/Pro/Student/Team plan |
| `https://amr-link.open-design.ai/v1` | Bound OpenDesign workspace windows plus an independent USD wallet |

A trailing slash and explicit HTTPS port 443 are accepted. Other origins or
paths are unsupported, including unverified aliases and OpenCode Console's
separate pay-as-you-go balance. Recognition uses the configured URL rather than
the user-assigned provider ID or name. Missing fields stay unknown: a missing
counter is never a zero, and an unavailable monthly total produces no invented
monthly usage meter in the upstream report. For a confirmed CommandCode plan,
the AI Services list and provider detail share a local monthly estimate based on
70 credits and the actual remaining monthly balance. Estimated percentages are
marked as approximate; a missing balance or one above that baseline has no
percentage meter. The list shows the estimated remaining percentage instead of
the raw monthly credits and leaves an uncomputable or missing balance explicit;
the detail shows the monthly balance alongside that estimate, while purchased and
free credits remain separate. Credits are not converted into
USD. At zero OpenCode usage, the reset countdown is omitted rather than treating
an unstarted window as an active deadline. ClinePass reports 404 or `data: null`
when the account has no ClinePass subscription and 401/403 when the key is
rejected; those states are displayed as no subscription or authentication
required, never as 0% remaining. Its percentages are clamped to 0–100, and a
present reset time is preserved even at zero usage.

Zro reads `GET https://zro.moonmath.ai/api/cli/status` with the saved inference
key. The daily free allowance is a percent window (`free`): a finite 0–100 value
maps to the remaining percent, while a missing or explicit null percent stays
unknown and keeps its real reset time. A paid `plan` contributes its safe plan ID
and a `plan` unit window; usage packs contribute a separate `purchased` balance.
The report has no currency field, so paid amounts are projected only when
`billing.currency` is USD (matched case-insensitively). Other currencies are
omitted rather than guessed, and key/account identifiers, the combined total and
30-day activity are never exposed. Malformed rows are dropped or keep the usable
remainder as `partial`; an account with no usable row is unavailable, never zero.

AMD Radeon Cloud reads `GET https://developer.amd.com.cn/radeon/api/v1/usage`
with the saved inference key. Only the two documented inference base paths
(`/radeon/api/v1` and `/radeon/v1`) select this reader; the vendor usage path is
fixed. The documented `daily_cost_used_usd`, `daily_cost_limit_usd` and
`daily_cost_remaining_usd` values form one `daily` window in `pts` — despite the
upstream `_usd` field names they are vendor points, not USD. A positive cap also
yields remaining and a 0–100 used percentage; a zero cap leaves limit, remaining
and percentage unknown instead of claiming an exhausted allowance.
`daily_reset_at` is kept when it is a valid RFC3339 time and stays null
otherwise; an unreadable reset or `by_model` list makes the report `partial`
rather than inventing a deadline or silently publishing partial rows.

The optional `by_model` array carries at most 64 vendor-reported model rows.
Although it is attached to the `daily` window on the wire, its reporting period
is independent: AMD does not document it, so it may differ from the daily
allowance and is never assumed to be daily, 30 days or any fixed range. Each row
has a nonblank vendor model ID (at most 128 UTF-8 bytes, no control characters),
nonnegative JavaScript-safe `requests` and `total_tokens`, and a nonnegative
`cost` in points. An omitted `by_model` means the breakdown is unknown; an empty
array means the vendor reported no model rows. A malformed or oversized
breakdown is dropped as a whole, never truncated or zero-filled.

Mistral reads three fixed HTTPS endpoints with the saved inference key. It
first asks `GET https://console.mistral.ai/api/vibe/whoami`; only `chat` or
`api` key kinds continue. A `chat` key spends `vibe_budget` and an `api` key
spends `api_budget` from `GET https://api.mistral.ai/v1/billing/budget`;
`GET https://api.mistral.ai/v1/billing/subscription` is called only after a
positive selected budget. The key's own budget is the only hard-stop candidate
and is `monthly-vibe` or `monthly-studio` in `currency`: `limit` is the initial
budget, `used` is the observed spend (kept above the limit when the vendor
reports over-budget use), `remaining` is floored at zero, `used_percent` is
clamped to 0–100, and `resets_at` is the vendor's reset. The optional uppercase
three-letter `currency` and optional `payg_enabled` are passed through without
conversion; no balance is invented.

When the other budget also exists with a positive initial budget, the reader
retains it after the key's own as a second `monthly-vibe`/`monthly-studio`
window with `informational: true`. Its amount, percentage, currency and reset
are read the same way. Its effective PAYG state is its own `payg_enabled` when
present, otherwise the subscription's `vibe_payg_enabled` for Vibe or
`payg_enabled` for Studio. This key does not spend that budget, so the window
never sets `limited` and exhaustion, account freeze and quota sampling all skip
it. A missing, null, zero or malformed other budget, or a computed amount that
is not finite, drops only that display window; the key's own budget and the
report status are unchanged.

The quota GET and refresh POST responses keep the key's own window in `windows`
and expose the informational window once in the optional top-level
`informational_window`, omitted when absent. That wire shape keeps an older GUI
that caps Mistral at one window decoding the report. Internally the reader keeps
both windows; the control projection never mutates the cached observation.

An identified unsupported key kind or a missing/non-positive selected budget is
`no_subscription`; a missing or malformed key kind or selected budget is
`invalid_response`. A subscription read failure keeps the fresh budgets as
`partial` with no plan. The subscription maps only FREE/INDIVIDUAL/EDU/TEAM to
Free/Pro/Student/Team; other plan names are omitted. Each budget's own
`payg_enabled` wins, including false; otherwise Vibe uses `vibe_payg_enabled`
and Studio uses `payg_enabled`. Mistral report windows do not claim a hard stop
from numeric exhaustion unless that effective PAYG state is explicitly false,
and the key's own window keeps `limited` unknown otherwise. A whoami or budget
401/403 clears older data. These fixed requests bypass environment proxy
settings, carry no router identity, follow no redirects and never expose vendor
error prose.

The report distinguishes ready, partial, stale, unsupported, authentication
required, no subscription and unavailable. Besides `plan`, `windows` and
`balances`, the control report carries a nullable `exhaustion` object
(`windows` plus `resets_at`); it is derived on read, never stored, and is null
whenever no badge applies. A failed transient read can retain
the last successful data and its timestamp. Changed/revoked credentials cannot
reuse old data; provider/configuration/Core identity changes invalidate GUI
results. Multiple keys may share account/workspace allowance, so the page does
not add their balances together. A quota report is never itself a routing
decision: it does not select a route or block a request. Only a real, complete,
uncommitted upstream rejection may freeze that one account-wide identity for a
bounded period: an HTTP 402, or a finite quota-exhaustion classification such as
`insufficient_quota` even on an HTTP 429, takes the legacy 402 / `FailureQuota`
path described under Account-wide quota freeze below. A bare ordinary 429
freezes only when a fresh quota read confirms exhaustion; until then it remains
an ordinary rate limit and keeps its normal health cooldown.

A separate display-only exhaustion projection marks a provider row as
**额度已耗尽** when the current report is `ready` or `partial` and a
vendor-owned window is exhausted: the vendor marks it limited, or its positive
limit has no remaining units. A manual AMD Radeon display cap replaces only the
window's displayed limit, remainder and percentage; its numbers never raise the
badge, but a vendor stop observed on the same read is preserved rather than
erased by that replacement. Informational display-only windows and windows whose
reset time has already passed are also ignored, so a local cap, an unspent
budget or a stale deadline cannot raise the badge. Zro is exempt while a plan
window still has quota or a purchased pack is positive; OpenDesign is exempt
while its wallet is positive.
Mistral numeric exhaustion raises the badge only when its window says
`payg_enabled: false`; an enabled or unknown PAYG state never turns over-budget
spend into a hard-stop badge.
CommandCode remains exhausted when its weekly window is limited even if monthly,
purchased or free balances remain. A CommandCode plan whose monthly, purchased
and free balances are all known and at or below zero also projects an exhausted
`monthly` window at the plan's reset, even when the weekly window is not
limited. That reset stays unknown when the plan carries none. A plan reset that
has already passed disqualifies that monthly window, matching the window-reset
guard. A positive purchased or free balance, a missing plan, or an unknown
balance keeps that monthly window out; an unknown balance is never treated as
zero. The projection lists the exhausted window IDs and carries the latest
reset among them, or no reset when any exhausted window has no known deadline.
The badge is derived from the existing 60-second report and adds no polling,
settings, routing, cooldown or request-blocking behavior of its own; only the
separate real-rejection gate above can block a send. The GUI list applies the
same rule: a local-capped window with no positive local remainder is neither
usable allowance nor vendor exhaustion for ordering and group counts, while any
positive local remainder may still order the row even when its displayed
percentage rounds to zero. The badge for that window comes only from the current
projection above: a known reset that has already passed, or an explicit null, is
not exhausted.

The provider list badge and its group **N 个已耗尽** count additionally use the
Core's confirmed active runtime quota freeze: the additive
`snapshot.providers[].quota_frozen_until` horizon is present only while one
confirmed account-wide freeze is still held for this exact
provider/origin/credential identity. A hard entry is a real rejection-derived
freeze for its whole lifetime; an observed-429 entry counts only after a report
confirmed it. That covers an explicit quota error on a provider with no quota reader,
where no report or exhaustion projection can exist. The field is computed by
Core without resolving or publishing a credential digest: a changed provider or
origin, or a different published managed-key digest, stops matching on the next
publication. A rotated env/file/opencode value behind the same reference is
another account for dispatch, and the freeze's own scheduled read drops that
stale entry. The freeze entry's deletion after a successful recovery probe also
clears the field. The field never
rewrites any reported window, percentage, balance or plan, and it adds no extra
request: it rides the existing one-second snapshot refresh.

The Core performs billing GETs only, with fixed vendor origins, no redirects,
128 KiB upstream body limits, an eight-second upstream deadline, bounded
concurrency and a 256-entry in-memory cache. Queue wait and the per-vendor
not-before interval are outside that deadline. Provider keys and vendor error
prose never cross into the WebView. Querying a quota is separate from paid model
generation. The control endpoint and native/GUI responses are bounded at 64 KiB.

Queries are serialized per vendor account: the scope is `ReadRequest.Vendor` from
the saved base URL, not the provider entry, so separate provider entries for one
vendor share a single query at a time. A single Core owns that queue; a second
Core or another client does not share it. Independent vendors still run
concurrently up to the global four-query bound. Automatic polling, live routing
reads and **刷新额度** follow the same rule. The next query starts no earlier
than a uniformly randomized 300–1000 ms interval after the previous query
actually completes, including a failure or timeout, so the vendor never sees
back-to-back requests; this interval and any queue wait are outside the
eight-second upstream deadline. A waiting query holds no global provider slot,
and starting it never delays the previous result. An unsent background read
belongs to no caller, so it may wait across several eight-second slot windows
before a slot frees; the send that finally starts takes a fresh eight-second
deadline instead of an inherited expired one. A vendor 429 adds no special queue
pause; it remains an ordinary failed observation.

A caller still waiting when the five-second wait cap is reached receives the
normal unavailable report with `error_code: queued` and no plan, windows or
balances; `status` stays `unavailable`, so the wire type does not change. That
cap is a single budget shared with admission and the closing identity/binding
check, so a caller whose remaining budget cannot finish that check receives
`error_code: timeout` with no data rather than a `queued` claim it could not
verify. The read keeps running and is coalesced in the background, so a later
read joins it or returns the cached result. The GUI retries with a `GET` after
about three seconds and keeps the previous data for the same
provider/configuration/Core identity on screen; it does not send an extra
refresh `POST` for a queued answer. A waiting read can instead return an existing
credential error when its credential no longer resolves, and unsent work that
became obsolete is dropped without an upstream request or a not-before delay.

## Account-wide quota freeze

A real, complete, uncommitted upstream quota rejection takes the legacy
immediate HTTP 402 / `FailureQuota` path: an HTTP 402, a non-2xx body classified
as finite quota exhaustion (for example `insufficient_quota`), including when it
arrives as a 429, or a complete protocol error envelope with the same finite
classification (for a Responses HTTP 200 stream error) when nothing was
delivered downstream yet. A bare 429 with no finite quota classification is
handled separately below. An ordinary rate limit, a local capacity wait, a
failover skip or an otherwise idle quota report never freezes anything by
itself.

A bare upstream inference 429 whose classification is an ordinary rate limit or
unrecognized is not that finite evidence. An eligible 429 requires such a
complete, uncommitted rejection and a vendor with a quota reader. It never
enters the legacy 402 path or its no-reset ladder, never freezes the account by
itself, and does not block that request: the send keeps the ordinary
rate-limit failure and failover result, and later sends keep the ordinary
health cooldown until a completed read confirms the freeze. It marks that
account as suspected and starts one fresh, asynchronous quota read through the
existing serialized vendor queue and read fence. Concurrent 429s for one account
coalesce into that single read, and that account's 429-triggered reads are
limited to at most one per five minutes, a fixed interval. A read proven to
have started at or before the denial fence cannot explain the denial. One
fresh successor may replace it if the account and configuration are still
current. Concurrent confirmations join that successor. A queued read that has
not reached the vendor is still reused. A read started after the denial
consumes the spacing even if a later configuration revision for the same
account invalidates its result. The legacy path above is unchanged: it freezes
at once without waiting for a report or adding the 429 allowance, and keeps its
own scheduled rechecks and no-reset ladder.

An exact structured quota or billing exhaustion marker (`insufficient_quota`,
`insufficient_balance`, `insufficient_credits`, `billing_error`,
`billing_hard_limit_reached`) in a complete 402/429 error unit is different
evidence: it arms the legacy hard path at once, independently of any report
percentage. `quota_exceeded` stays out because it may mean a per-request or
per-minute quota, and an ordinary ambiguous 429 must first explain itself
through a report. The marker never changes the ordinary `Failure` class,
fallback eligibility, health penalty or client message; prose and generic
`RESOURCE_EXHAUSTED` never qualify, and every other status, transport, local,
client and authentication failure is untouched. A hard entry created by that
marker (never by a 402 or a finite quota class) keeps its established ladder
and scheduled rechecks; its next `ready`/`partial` report can explain the
denial with the same strictly-below two-point allowance below, so a known reset
extends the horizon instead of waiting another ladder rung.

Command Code has one verified request-shaped denial that is not a machine
quota code: the public report `CommandCodeAI/command-code#1081` shows HTTP 400
with exactly `BAD_REQUEST`, `invalid_request_error` and the insufficient-credits
message while the billing endpoints still report balances. That exact body is
recognized only on the official `https://api.commandcode.ai/provider/v1`
inference base. It never changes the ordinary Failure class, health penalty or
client message and never enters the hard path: the rejected candidate keeps a
neutral failure and the client-visible terminal status, code and text stay
unchanged. Before any downstream data frame the request may still move to the
next ordinary frozen candidate within its attempt budget; a frozen account's
remaining candidates are skipped by the account gate while other accounts and
providers continue. The denial is an eligible ambiguous failure only for the
repeated low-quota tier. One
such denial creates a new consecutive-failure streak and can never confirm a
fresh entry with the one-point allowance; the second consecutive eligible
failure may confirm the same strictly-below two-point report. The same 400 with
another message or code, any other provider or base, a generic 400, another
status, prose and every other client-shaped rejection never counts.

For confirmation, the eligible-429 judgment uses the shared projection with a
one-point allowance the badge never applies: the report must be `ready` or
`partial`, name at least one exhausted window, and carry a known reset. A
vendor-owned positive limit whose remaining is at most 1% of it, or a
`used_percent` at or above 99, also counts as exhausted there. The badge itself
keeps the strict rule, so a report that does not raise a badge can still confirm
an eligible 429. A second, wider tier uses the same exemptions and a strictly
below two-point allowance: after two consecutive eligible failures (ordinary
429s or the verified Command Code 400 denial) for one account inside the
five-minute read-spacing interval, a fresh report whose
applicable window is strictly below 2% remaining (or whose `used_percent` is
strictly above 98) confirms the same frozen entry, with no extra vendor read.
Exactly 2% remaining never qualifies, a low percentage alone never freezes
anything, a verified business success clears the consecutive-failure chain, and
the wider evaluator keeps judging scheduled rechecks for that entry so a
still-nearly-empty report cannot turn into an early probe. The existing
exemptions are unchanged: a manual AMD Radeon display cap never satisfies the
numeric branch, Mistral counts numeric exhaustion only with `payg_enabled:
false`, an informational display-only budget never counts, a Zro plan or
purchased pack with quota left exempts, and an OpenDesign positive wallet
exempts. The CommandCode monthly rule above applies to the badge and to both
freeze paths. The strict badge still needs the three balances to be known and
empty, and the one-failure tier keeps that same empty-balance rule. The repeated-failure tier
additionally compares a positive monthly balance with the monthly credit
allowance of the exact plan id CommandCode reports (`individual-go`,
`individual-pro`, `individual-pro-v1`, `individual-goat`, `individual-max`,
`individual-ultra`, `teams-pro`, with or without the verified `-monthly`
cadence suffix). Matching is an exact base-id comparison, never a prefix or a
substring; an unknown or zero-credit plan keeps only the strict empty rule, a
positive or unknown purchased/free balance still exempts, and a plan reset
already in the past disqualifies the monthly window. The seventy-credit
provisional list/detail estimate never selects a Core denominator; the GUI uses
the same verified allowance when the exact plan id is known and keeps that
baseline only as a display estimate for an unknown plan. A confirmed judgment
uses exactly the same frozen entry and
state as a 402: the reason lists the exhausted window IDs, the horizon is
reset + 30 seconds, never more than 35 days after confirmation, the account is
rechecked every fifteen minutes, and recovery still needs one real probe.

For the eligible-429 path, every other result creates no 429 freeze and extends
none: a report that is not exhausted, has no known reset, is unsupported, needs
authentication, has no subscription, failed, is stale or queued. Those outcomes
never enter the 5, 15, 30 then 60 minute ladder and trigger no extra read. An
inconclusive result creates no 429 freeze and extends none: the account keeps
any existing confirmed horizon. A fresh scheduled recheck that is `ready` or
`partial` with no exhausted window is healthy evidence and permits the ordinary
single recovery probe early. Without that evidence, the confirmed reset +
30 seconds (at most 35 days after confirmation) permits the same single probe.
An inconclusive scheduled read supplies no such healthy evidence and neither
creates nor extends a 429 freeze: it leaves the confirmed horizon in place.
A probe that itself receives an ordinary 429 is not a success: the
account stays frozen at the same confirmed horizon, without a ladder rung, and
that denial may start another read subject to the same once-per-five-minutes
limit. A report that confirms exhaustion again re-enters the same confirmed
judgment; it never counts as recovery. An inconclusive probe never claims
recovery.

The frozen identity is provider + upstream origin + credential digest, so every
model and route of that account is gated, while another provider or a rotated
key is unaffected. No new request is sent to a frozen account except the single
recovery probe; a request already on the wire finishes normally, and the
following turn simply fails over to a healthy provider or terminates when strict
selection allows no move. A send frozen at the last pre-send gate has provably
not started: it is recorded as an unsent attempt. Ordinary failover continues
to the next frozen candidate while its send budget and durable row ceiling allow,
without charging a send for the settled unsent row. When no candidate remains,
the selected real upstream failure and its retry hint take precedence; if
nothing was sent, the request reports the local freeze and its hint. Bindings are
never moved. A 429 that arrived but whose
read has not yet confirmed it creates no frozen entry and imposes no new block;
an existing freeze keeps its own gate.

While frozen, the Core performs one quota read per account (coalesced across
concurrent rejections) and then rechecks every fifteen minutes. That scheduled
read is not a control caller: it waits through the vendor queue for the shared
read's validated completion or manager shutdown. The vendor send still has its
own timeout, and control callers still have a five-second budget. A `queued`
answer carries no quota evidence; only the scheduled recheck can act on a
completed report, not a frontend poll. A known vendor
reset sets the horizon to reset + 30 seconds, extended when a later read reports
a different reset, and clamped at 35 days; that bound is fixed for one reset and
does not move on identical later reads. A report is ordered by when its vendor
read actually started, after the account queue: one that started after the newest
denial is fresh even if it was admitted earlier, while one that reached the
vendor before newer denial evidence describes the account before that rejection
and never releases the freeze, shortens the new deadline or admits a probe.
Without a usable reset the horizon follows a 5, 15, 30 then 60 minute ladder,
with the exhausted windows recorded as the reason. That no-reset ladder belongs
to the legacy 402 path; an eligible-429 confirmation always starts from a
known reset and never begins on that ladder. Recovery still ends only with
exactly one real probe. The legacy path needs authoritative evidence (a
`ready`/`partial` report with no exhausted window, or an unsupported report once
the horizon has expired) before that probe. An eligible-429 freeze also admits
an early probe when a fresh scheduled recheck is `ready` or `partial` with no
exhausted window; its confirmed reset + 30 seconds (capped at 35 days) is the
fallback horizon that permits the same probe. A merely inconclusive read
supplies no such healthy evidence and neither creates nor extends a 429 freeze.
Only a real success clears the freeze, a quota denial re-enters judgment, and
an inconclusive probe keeps the account frozen without claiming recovery.
Unusable reports retain the freeze. A confirmed eligible-429 freeze consumes no
ladder rung: a repeat 429 on its probe is never recovery, leaves the account
frozen, and may start another read under the same once-per-five-minutes limit.
An identical later confirming report keeps the same reset and its fixed 35-day
bound; a changed reset extends the horizon within that bound.

## OpenDesign login and local binding

OpenDesign quota is a separate account login, not the inference key. Select the
provider whose configured base URL is exactly the official
`https://amr-link.open-design.ai/v1` (a trailing slash and explicit `:443` are
accepted) and choose **登录 OpenDesign 查询额度**. The Core then creates one
device request and the page shows the user code, the server expiry and
**登录后返回授权页批准** — signing in is not the same as approving the device.
The activation page opens only from the **打开授权页** click, through the single
native `quota_auth_open` command; it is never opened by polling or a state
change.

After approval, the page shows the account and workspace the Core read from the
device grant. **确认绑定额度账户** is the only action that persists a binding.
The confirmation states that the control key has broader permissions than a
read-only quota view, and that the inference key's account ownership cannot be
verified by the server; the user must confirm both belong to the same account.
The bound workspace is fixed at confirmation and is not followed when another
application changes its active workspace; switching workspaces requires a new
login/rebinding.

Re-login keeps working state: while account B is pending, the confirmed
account A remains visible and its quota remains usable. Only a committed B
confirmation replaces A's `binding_revision`; a canceled or failed B login
leaves A untouched, and late responses for B are discarded. The confirmed
binding is tracked separately from the transient status, so a failed start,
poll or decode (network error, 429, 503, unreadable response) keeps A's binding
and quota readable instead of blanking the panel; only an authoritative Core
answer (a new binding revision, no binding, or an unsupported provider),
removal or an identity change replaces it. Leaving the page, changing the
provider, configuration revision, Core epoch or binding, disconnecting, or
switching to the target-group tab aborts the old read and invalidates its
result. A pending attempt created by this page is canceled once through an
independent, ten-second-bounded request; an unreachable Core lets the
server-side TTL reclaim it. A control 401/403 is authoritative: a direct
confirmation/cancel/removal 401/403 clears the binding, stops retries and asks
for re-authentication without a further recovery read, and a 401/403 on the
recovery read produces the same fatal stop instead of surfacing the earlier
network error. That recovery read runs on the current operation's tracked abort
signal, so it is cancelled with the page operation. A recovery read 404 takes the
existing fatal unsupported-provider path and clears the stale binding and quota.
An upstream `auth_required` clears the old quota and asks for a new login. A
workspace-wide 403 is the same authoritative answer: the Core reports a safe
`auth_required` with error code `forbidden`, the GUI clears the old windows and
wallet (no other side is used as a fallback) and stops the automatic refresh until
a new login/binding is confirmed.

**移除本地绑定** deletes only the local Sluice binding and stops quota
reads. It does **not** revoke the server-side authorization and does not delete
or change the inference key. The confirmation says so before the DELETE. A lost
confirmation/cancel/removal response is recovered with one authoritative
`GET quota-auth`. That read is authoritative about which account is bound, so an
empty binding or `auth_required` clears the stale binding and its quota at once
and a newer binding revision is projected; but nothing is shown as a successful
action until the read proves the effect, the original failure message stays
otherwise, and the operation is never repeated automatically.

Reads require a current bound revision. Without one the GUI issues no quota
request at all; unbinding or rebinding immediately invalidates the previous
report. Exact server credits are displayed verbatim (an integer larger than
JavaScript's safe range is never rounded), the wallet is always its own USD row
with the server's exact decimal (for example `0.00000001`), and unknown values
stay unknown while a real zero stays `0`. The numeric projection is exact only up
to 2^53-1; a larger count — including exactly 2^53 — is shown from its exact string
and its numeric field stays unknown. The exact strings themselves have no
per-field character cap: the shared 64 KiB control response bound is the limit.
Each window shows the server duration, `resetMode`, reset time and its own
`updated_at`; the wallet carries its own timestamp, so a partial failure names the
affected side instead of hiding it.

Known conservative semantics and limits:

- Configuration deletion, or a change to the declared base URL/credential
  source or content, invalidates the binding before the configuration write. A
  failed invalidation rejects the change; if the invalidation committed but the
  write then failed, the quota account must authorize again and the old control
  key is never restored. If the private binding document itself is unreadable or
  has unsafe permissions, that feature stays disabled: unrelated name/model/
  target-group edits and inference keep working, but a delete or identity change
  that would need to retire a stored binding is refused with
  `quota_invalidation_failed`, and the file is never repaired for you.
- The control key's server-side scope is wider than quota reads. Sluice
  limits its own request set; it does not claim the key became read-only.
- There is no remote revoke contract in this release, so local removal is not
  proof that server access ended, and a new device login is the only supported
  way to change the bound account/workspace.
- No automatic model routing, top-up, purchase, team management or remote
  credential rotation is added.

## Verification scope

Automated verification covers synthetic reader/cache, control, running-Core,
native transport, GUI flow/lifecycle and presentation tests, using injected
transports and a recorder in place of the real system opener. Public
unauthenticated probes establish route behavior only; see the public probe
evidence (not included in this repository).

The separately authorized 2026-10-29 real OpenDesign trial used the production
Go client and native GUI to complete fresh-device approval, explicit binding,
quota/wallet queries, Core and GUI restart recovery, local removal and restart
after removal. It made zero model requests. Early transient Start timeouts remain
recorded; successful retry is not a guarantee of future network availability.
See the native acceptance record and implementation history (not included in this
repository). OpenCode Go and CommandCode real-account acceptance remains untested.

The earlier [OpenDesign investigation](opendesign-quota-research.md) records the
community/official contract comparison that motivated this scoped integration;
its probe findings are not product acceptance.
