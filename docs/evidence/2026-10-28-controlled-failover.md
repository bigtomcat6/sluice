# Controlled failover — final implementation evidence

后续最终独立审阅的4项修复及新鲜完整race证据见[最终审阅修复记录](2026-10-28-final-review-fixes.md)；该次复审结果单独记录。

Status: original batch implementation and required offline automatic gates PASS.
The formerly deferred Minor is now fixed; its earlier scoped verification is recorded in
[the follow-up evidence](2026-10-28-history-safe-integer-projection.md).
No native-window or real-provider acceptance.

Source: `model-router-magpie-compatibility`, branch
`feat/magpie-compatibility-corpus`, HEAD
`20ea514c6fef414a38afef0eda7ba871fc46d18e` plus uncommitted A–E working diff.
The original batch source manifest covers159 source/fixture files and was rechecked
with zero drift at that delivery; the follow-up has a separate source manifest. No commit, staging, push, merge, installation, default
GUI launch, user-state migration or release was performed.

Default requests remain single-dispatch. Explicit per-route policy permits at most
two attempts under one overall deadline, only for uncommitted HTTP429/502/503/504.
Cooling skips do not consume an attempt; all-cooling sends no request. Cancellation,
transport errors,200/SSE protocol errors, auth/local/store errors, config change and
drain never cause another dispatch. Each target uses its own credentials and
Prepare against the original validated body. No integrated privacy module exists
in this checkout; no protection was bypassed or cross-provider privacy claimed.

Global manual/target-group selection, admitted provider, active attempted provider
and successful effective provider remain distinct. Independent leases release
actual-provider counters exactly once; the logical request has one counter. A
synchronous terminal transaction uses newest-head CAS and start-time activity/TTL.
Late completion cannot move a newer binding. Successful backup becomes the hot
continuation provider; a new user turn starts from the global selection.

Terminal persistence failure after a complete reply preserves that reply, marks
telemetry degraded and blocks subsequent session admission until metadata is
confirmed. An uncommitted failure writes safe503. The existing bounded single writer
retries terminal metadata only; no request body/key/network replay is retained.
Provider removal is revalidated on retry. Recovery marks unfinished attempts
interrupted/unknown commit, without finish fabrication or replay. Existing
conservative interrupted-recovery MAX-activity behavior is retained.

Health is passive, bounded4096 entries/15minute buckets, held in memory only. Private
configuration and credential HMAC identities never enter DTO/log/disk. Credential
observations receive order before I/O and retain opaque claims through dispatch;
rotation, revocation and late old-key results cannot erase newer cooldown, including
other models. Local health GET performs no credential or network read. Unknown is
not unhealthy. GUI requires capabilities and explicit cost acknowledgement, saves
one config PUT, polls only an opened visible provider panel, and loads attempts lazily.

Provider consumption is attempts UNION legacy rows without attempts; logical parent
counts remain one. Reply usage is separate from accumulated attempt consumption.
Any unknown/partial attempt makes the accumulated total unknown. Snapshot arrays
remain bounded; private head ownership is validated by admission/finalization/startup
rather than unnecessarily scanned in the public six-field binding projection. Empty
attempt histories use a plain legacy aggregate selected in the same WAL transaction.

|Original batch gate (before the follow-up)|Result|
|---|---|
|verify fast|PASS, including284 frozen TUI tests|
|verify integration|PASS, including A compatibility corpus|
|verify race|PASS: isolated capacity92.216s; complete remaining internal11m51.724s; complete integration2m14.930s|
|verifier tests and selftest|PASS|
|GUI check / production build|PASS,912 tests|
|Rust tests / clippy -D warnings / fmt|PASS,142 tests|
|verify platform|PASS; optional native-tui-package NOT_RUN because owned artifact is absent|

Focused race also covers whitelist/no-third, transport/commit/SSE/cancel/config/drain,
shared deadline, original-body reprepare, cooling skip/all-cooling, unknown usage,
atomic rollback/exact retry, newer-head ownership, metadata pending admission,
removed-provider retry, no-double-count stats, and strict query/index bounds. Real
isolated Core tests cover manual/target-group selection, backup continuation TTL,
history/health, post-reply storage faults, metadata-only retry, and interrupted startup.

Fresh whole-diff review found0Critical,3Important,1Minor. Three Important findings
were fixed in one correction pass with regression RED→GREEN: safe503 for uncommitted
barrier failure; ordered old-key claims; invalid/duplicate OpenCode marker caution
while absent legacy marker stays compatible. Corrections were tested, not re-reviewed.

Previously deferred Minor — now resolved: nullable history-attempt values use the
same JS-safe projection as logical requests. Unsafe values become unknown without
rounding or losing the rest of the detail; storage stays exact. The follow-up tests
and remaining acceptance boundaries are linked above.

Capacity-gate disposition: a long instrumented app process twice exceeded the
unchanged500ms read budget. Isolated equivalent guarded reads and the unchanged
10000-row capacity case passed. Profiling attributed most read cost to bindings;
index/buffer experiments showed insufficient gain and were removed. `verify race`
now requires that unchanged case in a fresh race process and excludes exactly its
duplicate from the next full internal pass, then runs all integration. No test was
deleted or retried and no budget/count bound was relaxed. A RED→GREEN verifier
contract pins all three required steps. Accumulated race-runtime state is an
inference, not a proven allocator root cause or measured production improvement.

Upgrade: explicit policy saves router.json version3 (target_groups retained, even
empty); omission preserves an old policy, explicit false disables it. DB005 adds
strict attempt/head/outcome metadata without editing001–004. Old-binary rollback
needs a matching whole stopped-state backup of DB and router, not router alone.
No user state was upgraded here. Physical GUI/OpenCode, real credentials/paid calls,
actual billing, signing/notarization and package delivery remain NOT_RUN.

Raw local verification logs and source hashes are retained in
`.superpowers/sdd/2026-10-27-passive-health-controlled-failover/verification/` and its
adjacent final-source-sha256.json; the complete ruling ledger is adjacent progress.md.
