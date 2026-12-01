# Native and renderer lifecycle contract

Task 10 implementation and scoped independent review completed 2026-10-30.
Automated validation covers the native/renderer seam; actual GUI lifecycle,
physical interaction and formal package acceptance remain separate later gates.

This carries the user-approved 2026-10-29 Task 10 addendum into a portable
contract. The original approved artifact is retained unchanged in the execution
ledger. Two incompatible adapter assumptions are explicitly corrected here:
zero/unknown activity still needs visible confirmation before the existing
confirmed-inflight wire flag, and schedule must carry the existing required
Core identity. These repairs preserve Go validation and wire schemas. The
observe-only boundary, captured App-source metadata and once-only startup owner
are clarified in section 7. Earlier Task 8 evidence describes its validated
source; it is not evidence for subsequent Task 10 code.

## 1. Narrow decision

Keep Go lifecycle/manager wire contracts unchanged. Add one strict, backward-compatible identified-action envelope at the existing Tauri command, and one versioned native observation extension to the existing `ManagerSnapshot`. Native verifies the **existing authenticated Core lifecycle endpoint**, against the registered live instance and the same manager observation, to produce a narrowly scoped compatibility proof. Do not derive a contract from a manifest-only lookup, `api_version`, version ordering, or a self-selected expected build.

The additional native work is necessary: at the freeze, `ManagerAction` has no request ID, `CoreManager::manager_action` generates one, and neither `ManagerSnapshot` nor `CoreStatus` carries a control contract. A TS-only adapter cannot meet the approved outcome. Conversely, Go already produces the missing protocol facts; changing strict Go IPC status would unnecessarily break old native decoders.

## 2. Operation ID ownership and boundary

### 2.1 Exact Tauri input agreement

Preserve every existing `ManagerAction` variant and its payload validation, including `ForceStop { target: ForceStopTarget }`. Change only the type of the existing `manager_action` command's `action` argument to accept exactly either:

* Legacy: the existing strict `ManagerAction` object, e.g. `{action:"set_auto_policy",expected_revision:"12",enabled:false}`.
* Identified: `{request_id:OperationId,command:ManagerAction}`; both keys required, no extra keys, no null values. `OperationId` retains its exact 32-lowercase-hex validation.

Example invoke arguments:

```json
{"action":{"request_id":"11111111111111111111111111111111","command":{"action":"force_stop","target":{"expected_revision":"9007199254740993","expected_core":{"pid":123,"started_at":1700000000000},"stop_operation_id":"22222222222222222222222222222222"}}}}
```

Use a strict two-shape input decoder, not flattening/optional unknown fields into the tagged union. A malformed identified object must never fall through to legacy generation. Reject extra `id`, `pid`, `signal`, `argv`, `path`, mixed envelope/action keys, missing/null ID, uppercase ID, and unknown variants before effects. Existing allowed `source_app`, configuration paths and candidate registration guards do not broaden.

Native signatures to introduce/retain:

* `CoreManager::manager_action(action: ManagerAction) -> Result<Reply, ManagerError>` remains the legacy/native convenience entry, allocating one native ID and delegating.
* `CoreManager::manager_action_with_id(action: ManagerAction, id: OperationId) -> Result<Reply, ManagerError>` is the single execution path. Identified Tauri input calls this directly. No random allocation may replace this ID.
* The Tauri command dispatches the strict input union to these entries. No new command or permission.
* Preserve `ManagerAction::into_request(self,id)` and `ForceStopTarget{expected_revision,expected_core,stop_operation_id}`. Do not put the new request ID into the confirmation target or change Go payloads.

All newly submitted action mutations preserve their supplied ID, not only force. In particular, add a supplied-ID entry for a **new** `handoff_and_restart` request in `manager/bootstrap.rs`, retaining its old generating wrapper for protected native callers. Its mutation request/digest/accepted receipt and successful outer Reply use that ID. Read-only result queries still have their own frame IDs. This is ID plumbing, not handoff redesign. **Approved B₀ origin precedence takes priority:** when invocation B learns an already accepted handoff or prerequisite operation A, later errors retain A as `ManagerError.request_id`; B must not overwrite A. A rejected recovery/result query may have frozen Reply ID Q while the outer error refers to A. Preserve that frozen Q reply and its typed current_status unchanged. Keep B solely in the renderer's local invocation closure; A's acceptance never means B was submitted/accepted. Further rules are in §2.3.

### 2.2 Renderer and protected native confirmations

New TS actions allocate `crypto.getRandomValues(new Uint8Array(16))`, encode lowercase hex once, freeze the request before invoke, and retain it while uncertain. No `Math.random`, UUID rewriting, native replacement, or retry with refreshed revision. The renderer requires `native_seam.version===1` from a current snapshot before using the identified seam; older producer means management diagnostics/legacy protected callbacks only, not silently sending id-less new actions.

Protected existing native/menu/quit/core_start/core_stop/core_manage/settings callers remain source/wire compatible and continue native-generated IDs when no renderer ID exists. They do not create a competing ID for a renderer-owned request. Existing bool-only force rejection remains: legacy `core_stop(force=true)` still requires the immutable `force_target`. New managed force goes only through the identified manager action, not `core_stop`.

Confirmation captures revision, identity, original manual-stop ID and displayed inflight count. Every modern stop/restart/update-now action shows an explicit confirmation, including zero activity; null remains unknown with an interruption warning, never a manufactured zero. The public numeric/null count is a UI freshness check, **not** a new wire field. Only acceptance of that captured confirmation permits `confirmed_inflight:true`, as required by the existing Go guard. A raw false/unconfirmed request is rejected; native never promotes it. Recheck count availability/value, revision, identity and generation before consuming consent. Changed facts require a new confirmation; cancel sends nothing. The manager remains final authority. Force consumes its confirmation on submission, before await. The force request ID differs from `stop_operation_id`; neither is a job ID.

Cancel allocates a new request ID but carries the captured `job.operation_id` in the existing cancel payload `operation_id`. It never substitutes a newly observed job. Schedule captures `expected_core`, revision, candidate and replacement from one detached observation; only `waiting_idle` supplies `replace_operation_id`. Absent/terminal history supplies null, creating a new reservation. The known optional native `expected_core:Identity` preserves old JSON decoding, while an identified schedule requires a valid identity before recovery or any effect and passes it unchanged through the existing Go request slot. An older unbound schedule remains `invalid_request`; it was never accepted by Go. Unmount/disconnect cancels local listeners/HTTP only, never supervisor work or automatic policy.

### 2.3 ACK, errors and reconciliation

Do not change Go `Reply`, `CommandAccepted`, `CommandReceipt` or `ManagerError` shapes:

* Reply remains `{v:1,id,result,error}`, exactly one of result/error non-null. Accepted remains `{kind:"accepted",operation_id,accepted_revision}`. A successful direct action reply for B must have `reply.id===accepted.operation_id===B`. A raw direct manager refusal of B must have `reply.id===B`. These direct-action checks are **not** blanket equality rules for a nested recovery query's frozen reply.
* `recent_commands[].id` identifies receipts; `job.operation_id` identifies jobs. `job.id` in parent-plan pseudocode is not a wire field.
* Manager refusal remains a typed reply; `revision_conflict` has `result:null` and typed `error.current_status`. Other wire errors must omit `current_status`. Existing native rejection uses `{code,current_status?,request_id?,frozen_reply?}`; do not add error wire fields. TS strictly validates all IDs and each reply/status shape. A frozen rejection must have result=null and a valid error; its code must agree with the native code mapping, and any mirrored outer current_status must equal its typed nested status. A valid recovery query rejection `{request_id:A,frozen_reply:{id:Q,result:null,error:{code:"revision_conflict",current_status:S},...},current_status:S,...}` is valid even when A, Q and local B all differ. Do not reject it for cross-ID inequality or treat S as a successful result/proof. Native already validates Q against the actual query; renderer cannot independently invent a Q-to-B equality requirement.
* Error ID precedence: a complete validated origin/prerequisite binding A learned by the existing native owner wins; preserve A across subsequent candidate validation, spawn, hello, result checking or query rejection failures. Preserve `frozen_reply` Q byte-for-byte and current_status; never rewrite either to A or B. If no learned origin exists, preserve existing typed request context (including a query ID); attach valid B only when no origin/request context must be preserved. Do not infer acceptance merely from any `request_id`. Local `{invocationId:B,error}` correlation is renderer memory only, not another wire field. No blanket wrapper may call `bind_operation_error(error,B)` over an already bound A.
* Malformed identified input is rejected before recovery/effects and cannot generate a fallback ID. A recovery binding is learned only after the complete binding passes its strict validation, not by extracting an operation_id-looking string. Malformed/incomplete binding before that point remains origin-ID-less at its decoder; an outer valid B may identify only its own failed invocation if there is no existing request context. Once A is learned, a later malformed candidate must retain A. No partial invalid A is echoed or queried. Malformed outer input without valid B has no B to attach.
* Renderer reconciliation distinguishes local invocation B, native originating operation A (if supplied), and frozen frame Q. On A-context failure, reconcile/display only A's evidence through existing native recovery handling or read-only status receipts; do not mark B accepted/completed, query Q as an accepted mutation, rebase B onto A, or submit/replay B. A-context errors are not success even if S contains newer facts. If only B is known and its ACK is lost/timeout/io/disconnect, retain B as uncertain and use read-only status lookup for B. Absence/eviction is not nonacceptance. In every case no automatic mutation replay follows recovery, reconnect, receipt lookup or revision conflict. Existing handoff/custom durable result queries remain their native owner; no new generic renderer IPC query. An undecodable error cannot authorize a retry or fabricate accepted origin context.
* Accepted is not completed; `core_force_sent` is not observed exit. A failed/io receipt alone cannot reopen force. Only fresh matching manager `manual_stop.force=eligible`, after terminal prior attempt and the manager's durable not-sent adjudication, permits a new full user confirmation/new ID. Pending/sent/unknown never does. Unknown ACK keeps the old confirmation consumed.

## 3. Compatibility proof authority

### 3.1 Existing facts and their limits

The actual Go type is `lifecycle.CoreLifecycle` (there is no symbol named `GoCoreLifecycle`). `internal/app/serve_lifecycle.go` computes `productionCoreActualIdentity`, binds the current PID/started_at and executable build, and emits `control_contract` via `lifecycleSurface.core()`. Official manifest adoption first uses `coreruntime.LoadCandidate` and `manifestMatchesActual`; manifest claims do not override implemented contract identities. The existing HTTP GET `/api/v3/core/lifecycle` exposes that projection within the authenticated control boundary.

`internal/supervisor/core_client.go` already strictly decodes those facts (`Lifecycle`, `validateLifecycleWire`, `coreFactsFrom`). Its snapshot-only fallback supplies identity/path/build observations, **not** a contract. Rust `services.rs` reads the private registered instance and verifies an authenticated snapshot; `paths::VerifiedTarget` contains identity/control/data addresses, **not** build or contract. `manager/bootstrap.rs::ManifestView` likewise does not expose a running-instance control proof. `ManagerStatus.core.state="verified"` alone cannot authorize older-build business decoding.

Therefore the minimum missing producer is a Rust read-only decoder/verifier for the already produced lifecycle response, plus a sanitized proof on `ManagerSnapshot`. No Go producer, manifest schema, IPC schema, API schema, TUI artifact, executable helper, permission or credential exposure is needed. Legacy Core lacking that endpoint has no positive contract proof; this does not erase its independently verified manual-management capability.

### 3.2 Native verification procedure

For a proof-bearing observation:

0. At native entry, **before gate admission or scheduling**, set one monotonic absolute deadline `D=Instant::now()+3s`. Try-acquire the proof-only admission gate without waiting; a busy gate returns no proof immediately (or diagnostic-only status via its independent path using this same D, never a fresh fallback budget), never queues a second proof worker or joins a stale observation. Renderer renewal remains coalesced. At most one proof worker exists; executor scheduling delay consumes D, and a worker starting after D performs no I/O. An outer deadline guard ends the caller's wait at D even if local file/scheduler work is stalled. A noninterruptible worker keeps the admission permit until it unwinds, preventing accumulated replacement workers, and cannot publish after expiry. This is bounded task lifetime/gating, not a new service/state machine.
1. Read manager status through an **observe-only deadline-aware** path `CoreManager::observe_status_until(deadline: Instant) -> Result<ManagerStatus, ManagerError>`, passing D unchanged, not recovery/bootstrap. Require a connected verified live identity/build. Capture its revision, full Build and launch target. Proof acquisition/status observation must not start a manager or Core, configure a target, register an executable, migrate, handoff, or read a Rust journal.
2. Capture the registered-instance file and held instance lock through the existing private-file/loopback readers in `services.rs`; correlate PID/started_at and state directory with the manager/selected target. Obtain config/control target using existing verified target/discovery facts, not renderer paths. Reuse the read-only parts of discovery, not its adoption/settings mutation. A missing or inconsistent registration yields no proof. Debug isolated test paths retain their existing explicit isolation gates; do not bypass provenance for production.
3. Perform exactly one bounded authenticated GET to fixed `/api/v3/core/lifecycle` on that native-captured loopback target. No redirects, proxy, query/body, renderer URL, or generic transport route. Credentials remain native and are dropped/redacted as today. Use the existing native HTTP client safety settings and private token reader; the current native read-only service GET authenticates with Authorization and checks returned identity, not identity headers. Bind this lifecycle GET by its captured target and strict returned identity plus the post-read checks below. Cap response at 64 KiB, reject oversized declared/streamed bodies, and set HTTP's absolute end to `min(D,HTTP-start+1s)` for headers AND full streamed body; never give each chunk a new timeout. Exhausted remaining budget means do not open HTTP. Do not change Go IPC's independent 64-KiB frame/3-second mutation ACK deadline.
4. Strictly decode the full frozen `CoreLifecycle` response. Every top-level field is presence-required. Required **non-null**: `protocol`, `identity`, `build`, `formats`, `control_contract`, `launch_fingerprint`, `phase`, `ready`, `active_requests`, `active_mutations`, `pending_completions`, `idle_ms`, `capabilities`. Required **nullable**: `operation_id`, `activated_operation_id`; each accepts JSON null, or a canonical 32-lowercase-hex OperationID string only when non-null. Missing either is invalid; empty string, wrong type, uppercase/invalid-length non-null ID is invalid. Do not equate an omitted field with null or apply blanket non-null validation. This is the actual embedded `GateView` pointer/JSON shape and `validateLifecycleWire` RawMessage-presence rule. An ordinary stable running Core with **both fields null is valid**. Also enforce duplicate/unknown-field rejection, protocol 1, positive bounded identity, full Build/FormatSet and nested required fields, nonnegative counters, supported phase/capabilities and ControlContract using the existing Go DTO/validator rules and existing Rust validators. Never select plausible strings from a permissive Value; no new dependencies.
5. Require lifecycle identity and full Build equal the captured manager facts; require supported literal contract pair `{snapshot:"snapshot-v3-configured-v1",configuration:"configuration-v3-v1"}`. Re-read registration/lock, selected target and manager status via `observe_status_until(D)` after the GET. IPC2 receives the **same D**, not a fresh 3 seconds. Any identity/build/target/revision change or read failure discards the proof. Check D before/after local validation/reads and immediately before publication; an expired result cannot update the proof cache or emit a proof-bearing event, even if its I/O eventually succeeds. No automatic retry/retarget. Publish a coherent no-proof diagnostic result on instability/expiry when available, otherwise cached state marked disconnected/unknown; never present cached facts as fresh force authority.

Minimum deadline plumbing in existing owners: add `ManagerClient::status_until(&self, id: OperationId, deadline: Instant) -> Result<Reply, Code>` in `manager/client.rs`, constructing only `Request::status(id)`. Reuse its existing absolute-deadline connect/write/read internals via a private shared deadline entry; ordinary `call(&Request)` keeps its existing per-call 3-second budget and all mutation ACK semantics. The status-only accessor does not permit a shortened/extended renderer-supplied mutation timeout. It checks remaining time before encoding/connect, each read/write iteration, after decode and before returning (including immediate-progress loops), enforcing `min(D,call-entry+existing-timeout)`. `observe_status_until` retains ordinary status decoding/error semantics and never calls recovery. IPC1, HTTP, IPC2, local verification and gate/scheduling time share D; their worst-case timeouts are not summed. Deadline/failed admission produces no queued retry.

Force submission and plain manager/manual diagnostics **never acquire or await the proof gate**, a proof worker, or its HTTP completion. Keep their existing observe-only status/typed manager paths and mutation budgets independent; no shared settings/core lock is held during proof I/O. Short observation-sequence publication synchronization is separate from the proof admission permit. Thus stalled proof cannot withhold fresh manager manual-stop/force diagnostics; diagnostic-only observations can publish with compatibility=null. A blocked local OS file call cannot be forcibly canceled, but it cannot block the caller past D, create replacement-worker backlog, hold diagnostic locks, or publish late authority.

This proves provenance within the existing local authenticated Core trust boundary, not a new cryptographic attestation against a malicious same-UID process. A bare manifest, current App build, private filename, v3 snapshot, SemVer comparison or HTTP success is insufficient. Business-contract proof neither establishes automatic-update data pairing nor grants Child/force ownership. Custom/external cores may prove their implemented contract only if the same registered/authenticated/manager checks succeed; otherwise retain diagnostics/manual management only.

### 3.3 Minimal native output extension

Keep `{connected,status,core,code}` exactly as today. Add one mandatory field on the new producer:

```ts
native_seam: {
  version: 1
  epoch: string                 // native-process random 32-lowercase-hex ID
  sequence: string              // canonical decimal u64 observation counter
  compatibility: null | {
    kind: "verified_contract"
    identity: { pid: number; started_at: number }
    build: { version: string; commit: string }
    control_contract: {
      snapshot: "snapshot-v3-configured-v1"
      configuration: "configuration-v3-v1"
    }
  }
}
```

Only native creates this extension; renderer input never supplies it. Null means no fresh proof, not compatible. Full Build stays in `status.core.build` and is compared natively; no duplicate digest/path/token fields are needed in the proof. Proof identity/version/commit must also match that status on TS decode. Do not add fields to Go `ManagerStatus` or `CoreStatus`. Old **exact** four-field ManagerSnapshot is decoded as seam unavailable, not upgraded with defaults. Unknown extension versions/shapes and extra unknown fields fail closed.

`epoch/sequence` order observation delivery independently of manager revision (read-only force/proof facts can change without a revision). Allocate sequence at coherent publication using a short CoreManager-owned synchronization boundary, separate from the nonwaiting proof-only admission gate in §3.2; no settings mutex or diagnostic lock spans I/O. Sequence orders completed coherent observations and cannot wrap; overflow fails closed. A proof finishing after a newer diagnostic/target observation must pass the existing revision/identity/generation checks before publication, not overwrite newer facts merely by taking a newer sequence. Native process restart changes epoch. This is ephemeral delivery/verification metadata, not a second lifecycle state machine or persisted journal. The existing monitor emits `manager-state` wrappers, including observation heartbeats even when status revision is unchanged. Keep `core-state`'s existing compatibility projection and event semantics.

## 4. Freshness, strict TS decoding and REST/SSE

### 4.1 Ordering and bounded proof lease

Freshness is not a timestamp guessed from a manager revision. Use the native observation order plus a conservative renderer-local monotonic lease:

* Subscribe to `manager-state` before initial `manager_status`. `decodeManagerSnapshot(unknown)` decodes the wrapper and extension; `decodeManagerStatus(unknown)` decodes only its inner status (and typed conflict status). `ManagedCoreDeps.listen` receives a decoded **ManagerSnapshot**, correcting the brief's bare-status shorthand.
* Only an explicitly awaited `manager_status` response can **grant/renew** compatibility. Record `performance.now()` before invoke; its proof expires 3000 ms after that request began, not after delayed delivery. A response taking 3000 ms or longer cannot grant. No wall-clock comparison. Native's aggregate D starts before admission/scheduling and bounds caller waiting as specified in §3.2; Tauri delivery delay cannot extend either deadline. Expired/late work cannot grant or renew.
* Event wrappers may update coherent diagnostics and revoke proof immediately; events alone cannot renew a lease. The existing 500-ms native monitor's events drive coalesced read-only refresh: at most one status refresh in flight and no more than one renewal start per second. Native proof admission does not queue concurrent refreshes. No second poll loop, business SSE, or idle scheduler. The lease-expiry timer only revokes compatibility; it never sends a manager mutation or starts a Core. If events cease, the lease expires. Manager/force diagnostics bypass proof admission entirely, not merely after a proof timeout.
* Reject older observation sequence and lower manager revision using decimal-string/BigInt comparisons, never Number. The status query may arrive after a newer event: discard it rather than extend a lease from old evidence. A new native epoch first invalidates old confirmation/proof, then requires a new explicit status response; events from a retired epoch cannot reestablish it. Wrapper disconnected, null proof, changed target, changed identity/full Build/contract, invalid wire data or explicit disconnect revokes immediately. Cached disconnected status is display-only.
* A higher revision with otherwise identical verified identity/build/target/contract may renew the same business connection; it does not force reconnect on every poll. Identity/build/target/contract change, native epoch change, loss/expiry of proof or manager disconnect invalidates the policy and increments connection generation. Old async REST completions and SSE callbacks cannot publish into the new generation. Reacquisition requires a fresh connection attempt; no mutation replay.

This adds only ephemeral sequence/lease state, not authority over Core lifecycle. Repeated slow or racing observations can safely leave business pages unavailable; the positive path must still be tested with stable older Core facts.

### 4.2 Policy and decoder APIs

Keep `checkCoreBuild` unchanged for strict same-build consumers. Add:

```ts
type CoreCompatibilityPolicy =
  | { kind: "same_build"; expected: CoreBuild }
  | { kind: "verified_contract"; identity: {pid:number;started_at:number};
      build: CoreBuild; control_contract: SupportedControlContract }

checkCoreCompatibility(actual: CoreBuild, identity: CoreIdentity,
  policy: CoreCompatibilityPolicy): "match" | "compatible" | "unverified"
```

The pure checker checks bindings/literal contract, not freshness by itself. Only the managed controller's current leased policy getter can supply a usable `verified_contract`; never take that policy from snapshot JSON or a stored renderer object. Same-build invokes the unchanged strict check with the independently compiled GUI expected build. Verified-contract returns `compatible` only for exact proof/actual/identity version+commit and PID+started_at matches and supported pair; mismatches return unverified, and admission converts that to the existing compatibility failure path. Development/unverified strict behavior is not silently strengthened into compatibility.

`ConnectionDeps` adds `compatibilityPolicy?: () => CoreCompatibilityPolicy | null`; absent getter preserves existing strict expectedBuild behavior. A configured getter returning null means business admission unavailable, **not** fallback to permissive development policy. Add an optional policy parameter to `decodeSnapshot(raw, expectedBuild=CORE_BUILD, policy?)` so existing two-argument callers remain strict. Decode and validate the complete snapshot including `core` before using verified policy; require `core` in that mode and cross-check its version/commit against `core_build`. Never use actual build as expectedBuild to get past early validation.

Thread the getter and frozen generation through `fetchSnapshot`, `streamSnapshots`, connection controller and `useConnection`. Check current lease/generation immediately before decoding/publishing the REST response and **every** SSE snapshot, not just when the stream opens. Preserve complete schema/epoch/sequence/capability validation, stream framing limits and existing connection retry semantics. Renewal with unchanged proof bindings does not churn SSE. Policy invalidation aborts the stream and blocks business writes/selection/config access until compatibility is reestablished; compatibility is not a new transport URL or credential channel.

Manager conflict replies may update inner status under ordering guards but cannot mint/renew a compatibility proof because they lack native observation verification. Manager freshness and Core HTTP freshness are distinct: Core HTTP failure does not erase an independently fresh eligible manager force binding; manager disconnect always invalidates a renderer force confirmation. Never require a business compatibility proof to invoke an independently verified legacy manual diagnostic path. No proof/read failure initiates `core_start` or authority recovery.

## 5. Bounded implementation sequence

1. **Native identified seam and correlation tests.** `apps/gui/src-tauri/src/manager/{mod,tests}.rs`, `core.rs`, `core/tests.rs`, and only the supplied-ID handoff entry/call sites in `manager/bootstrap.rs`. Keep old JSON/call signatures and B₀ `recovery.rs` origin-binding behavior. Test local B→learned A precedence and frozen query Q preservation across every post-binding failure, plus malformed-before-learning versus malformed-after-learning cases, before implementing the envelope. No new error wire fields or Go changes.
2. **Native proof projection, strict nullable decoder and total deadline.** In existing `services.rs`/`control.rs` read-only HTTP/private registration owners and `manager/mod.rs`/`core.rs`, add the full lifecycle decoder with required-nullable operation fields, fixed GET, snapshot extension and nonqueued proof admission. Explicit additional scope: `manager/client.rs` status-only absolute-deadline accessor/shared existing I/O internals and `core.rs::observe_status_until`; propagate D to both IPC reads and remaining HTTP body budget. Keep ordinary mutation call/3-second ACK and diagnostic/force paths outside the proof gate. Reuse `paths.rs`/`settings.rs` readers; touch only for narrow observe-only access if needed. Tests in existing `services.rs`, `control/tests.rs`, `manager/tests.rs`, `core/tests.rs`: actual both-null stable producer, nullable-negative cases, deterministic each-phase stall/total-bound/no-backlog/no-late-publication/diagnostic-bypass cases. No standalone helper/service/module hierarchy, new IPC methods, journal, manifest edit or permissions.
3. **Task 10 strict TS adapter/controller.** Create the already planned `src/transport/manager.ts`, `src/composables/useManagedCore.ts`, `tests/{manager-wire,managed-core}.test.ts`; adapt `useCore.ts`, `safe-code.ts` and existing core/settings fixtures. Use exact DTOs/shared fixtures, local invocation B versus existing typed origin A/frozen Q context, including valid query rejection current_status. Test strict within-frame checks without false cross-ID equality, no implied B acceptance, read-only reconciliation/no B submission or replay. Do not redesign service-page UI.
4. **Existing business connection consumer.** Modify planned `control/api/{decode,client,events}.ts`, `control/state/connection.ts`, `useConnection.ts`, `tests/control/{v3,api,connection}.test.ts`, `tests/fake-core.ts`. Add pure policy, bounded freshness and generation invalidation; older-build positive REST/SSE coverage must originate in valid stable lifecycle facts with both operation fields null. Test missing/bad non-null fields and expired/late proof cannot admit either consumer. No frozen TUI/API artifact changes.
5. **Focused independent validation/review after implementation.** Run relevant native tests offline/locked then GUI focused tests/check; resolve material findings before any completion claim. Record required tests separately from package/runtime acceptance. Later Tasks 11–13 consume the corrected wrapper/ID/policy contract and must validate retained old-Core UI connectivity; their UI/packaging designs do not change here.

## 6. Acceptance matrix

| Area | Required implementation evidence |
|---|---|
| Original ID / B₀ precedence | Direct new mutation B retains B in Request/Reply/Accepted; force/cancel keep distinct targets. Invocation B learns accepted/prerequisite A: candidate/spawn/hello/result/query-rejection failures retain request_id=A, frozen query reply Q/current_status unchanged, and local correlation B separate. No B mutation/acceptance inference/rebase/replay. Fresh handoff B uses B, not a substitute. Legacy native operations retain their own IDs. |
| Strict backward compatibility | Exact legacy action fixtures still deserialize; malformed identified envelope cannot fall back; old four-field wrapper gives unavailable seam/proof; unknown version/keys/null/IDs fail closed. No extra Tauri command/permission. |
| Lost ACK | Accepted on server with dropped response leads only to original receipt lookup, including invoke rejection without a usable native error body. Evicted/missing receipt remains unknown. No mutation retry on reconnect/mount/timer. |
| Errors | Shared revision-conflict fixtures preserve result=null/current_status/large revisions. Accept valid outer A/frozen Q/local B query-rejection context and reconcile A, not Q or B. Reject bad ID syntax, direct reply B mismatch, inconsistent code/status mirrors or result/error union, NOT legitimate A≠Q≠B. Before complete recovery binding no A is learned; later malformed candidate preserves learned A. Invalid input has no effects/fallback. Known force codes remain typed; no new error wire fields. |
| Force/cancel | Immutable captured revision/identity/stop ID; double click consumes confirmation once; no auto force at 35/40 seconds; failed/io alone never unlocks; fresh eligible enables only new explicit confirmation/new ID; cancel never follows replacement job. |
| Real producer facts | Native fake loopback lifecycle response from an older version/different commit with matching registered instance/manager full Build and supported contract yields proof. Use the actual stable-running producer shape with operation_id=null AND activated_operation_id=null. Capture request proves fixed path/authentication/no redirects/no spawn/settings write. |
| Provenance / nullable negatives | Registration/lock/path mismatch, unsafe file/symlink, token error, redirect, oversized/truncated/duplicate/unknown/missing lifecycle fields, unsupported contract, changed identity/build/target/revision, timeout or missing endpoint => null proof. Individually omit each nullable operation field; individually supply wrong type/empty/uppercase/noncanonical non-null ID: reject. Explicit null in either/both is valid, not missing. Manifest-only/v3-only/version-only never qualifies. |
| Positive business compatibility | GUI expected build differs from proven old Core; full REST snapshot and SSE snapshots decode/publish compatible using valid both-null lifecycle proof. Both still reject malformed business data and missing/bad non-null operation proof inputs. Test cannot copy actual into expectedBuild. |
| Aggregate deadline / independent diagnostics | Deterministically stall proof admission, IPC1 connect/write/read, HTTP headers/body, and IPC2 separately; also consume budget across phases. D starts before admission/scheduling; busy admission does not wait/queue, all phases share remaining budget, caller ends by D (test scheduler tolerance explicit), expired queued executor work performs no I/O, no late proof/event/cache write or auto retry. Concurrent refresh storm creates at most one proof worker, not backlog. While proof stalled, direct manager diagnostics and explicit matching force reach their own manager paths without waiting on proof; no timer/mutation from proof failure. Mutation ACK still has its ordinary 3-second budget. |
| Freshness/generation | Delayed query beyond 3 seconds, old event/query after newer observation, native epoch change, manager disconnect, missing heartbeat, policy expiry, full Build or instance change revoke; in-flight REST and SSE cannot publish. Unchanged proof renewal does not reopen stream every second. Clock jump cannot extend lease. |
| Read-only/no regression | Status/proof/lease expiry never starts Core/manager, recovers authority, submits actions or changes configuration; existing explicit native start/recovery still works. Core HTTP offline + fresh manager force facts keeps permitted manual diagnostics, but manager offline cannot authorize force. No config/TUI wire changes, no secrets in DTO/log/error. |

## 7. Integration clarifications

Status, proof acquisition, public state snapshots, monitor ticks, integration
observation and settings reads observe only. They do not recover or start a
manager or Core. Explicit startup/actions, migration, settings mutation and an
accepted operation's existing progress owner retain their protected recovery.
Settings mutation prepares that explicit owner before observing its frozen
revision, without rebasing. Proof selection reads the existing guarded atomic
settings file without holding a shared settings mutex across I/O. After a
manager crash, read-only diagnostics can remain unavailable until an explicit
owner performs recovery. This supersedes the earlier monitor-recovery behavior.

An awaited observation delivered at or after its request-start plus 3000 ms is
display-only: it cannot grant either business proof or action/force freshness.
An older fresh flag cannot authorize newly delivered stale facts. Independently
fresh native events can carry diagnostic facts, but never renew the business
lease. Core HTTP failure alone does not revoke fresh manager force authority.
Lifecycle SSE suspension is separate from explicit user Disconnect; resume
requires authoritative running facts and a fresh business proof, and explicit
Disconnect takes precedence. Retained older-build labels render without a strict
build-check exception when the policy expires; strict wire/admission validation
continues unchanged.

The current App source comes only from the native runtime's already captured
App ancestor, exposed as nullable `settings_inspect.app_source` through existing
owners. Missing or non-UTF8 metadata is null. This read adds no filesystem,
status, recovery, signing or build query and no command/permission. The renderer
never guesses an App path from its version or a prepared candidate. Existing
native staging guards remain authoritative.

App remains the single startup-opt-in owner. Loaded persisted
`auto_start_core:true`, usable router settings and the fresh accepted INITIAL
awaited manager observation (`connected:true`, Core state exactly `absent`)
permit the existing protected start once. Keep this first settled outcome apart
from event/query display state; settings arriving later do not replace it.
Running, unverified, unknown, disconnected, malformed, rejected, superseded or
late initial outcomes consume the decision without starting. If the original
absence fact is stale or changed when settings become usable, do not start.
Consume before awaiting the action. Later crash, expiry, events, renewal,
settings save, reconnect or a failed start cannot reopen the decision. Missing
proof and business HTTP failure never trigger this owner. Explicit legacy
adapter behavior remains separate.

## 8. Core service UI and ordinary GUI exit

Task 11 retains one App-owned managed controller and business connection. The
header Core button and existing Services entry use the same guarded navigation
and post-render Core-heading focus. Visiting diagnostics never remounts that
controller or mutates a manager job or policy. Modal, unfinished edit and GUI
save guards remain; HTTP offline or incompatible business data does not prevent
entry to diagnostic/manual-management surfaces. Exactly five Services articles
remain, with Core management and the former header diagnostics in the first.

Display runtime Core, independently compiled App, prepared candidate, current
job and recent receipt separately. Preparation is not pair authorization. A
configured launch target is not process-startup or Child-ownership proof; absent
an explicit authoritative origin, show it as unknown consistently. Cached build,
address and configuration values are marked retained rather than live. Idle
waiting keeps the old Core serving; only server facts can describe idle state,
and missing continuous-idle duration remains unknown. No local timer grants
update or force permission. All confirmations, immutable targets, IDs, proof
leases and force retry rules in earlier sections continue unchanged.

Task 11 adds one argument-free `gui_quit` Tauri command, distinct from manager
actions. It directly delegates to the existing native ordinary Quit owner
`request_exit`: cancel GUI-owned control/SSE, clear GUI-local state and exit the
GUI. It submits no Core stop, manager mutation, reservation cancellation or
automatic-policy change, and never waits for a Core or manager operation. Both
native handler/build command lists register only this narrow command; its
existing generated app-command permission is scoped to the main window. No
generic process/window/filesystem grant or stop-and-quit flag overload is added.
This Task 11 addition does not broaden the identified Task 10 action seam.

Ordinary GUI exit has its own GUI-local modal/edit/save guard and in-flight
ordinary-exit coalescing. Stopping or hung Core, unknown manager, manager/Core
busy state, pending update or force outcome cannot block it after the local
modal is dismissed. Explicit stop-Core-and-quit retains its separate protected
confirmation and lifecycle guards. A missing/failed ordinary route fails visibly
and never falls back to stopping Core. Mount/unmount/disconnect/GUI exit cannot
replay, rebase or cancel supervisor work.

Historical debug probes that require a GUI-owned Core or ordinary Quit stopping
Core retain their old scenario assertions; their legacy DI unit tests do not
prove current native lifecycle acceptance. The isolated Task 12 lifecycle probe
owns current native GUI-exit/crash/bundle-replacement acceptance. Browser QA uses
the real App/components with explicit synthetic transport boundaries and cannot
substitute for that native or formal signed-package gate.

## 9. Go admission and isolated process observation

### First managed source and directional compatibility

An official first managed source A may run without an incoming pairing record.
Scheduling B still requires the existing trusted runtime class, capabilities,
format sets and exact directional `Compatible(A,B)` proof. An empty incoming
pair on A is not an additional prerequisite for that B-proven transaction.
The previous-runtime record binds the actual transaction A BuildID. Do not copy
A's predecessor identifier into this new transaction or amend signed A bytes
to add a later pair. Class eligibility and one exact A→B pair remain distinct;
neither means arbitrary versions or downgrade targets are eligible.

### Explicit restart freezes actual source and target

Before accepting manual `restart_now`, freeze an immutable verified plan for
actual source A and selected target B. Preserve cheap admission, duplicate
operation/digest/revision precedence and retained-ACK lookup before expensive
out-of-lock proof. A different target's selection does not bypass existing
compatibility checks. The plan binds actual source runtime facts, verified
candidate metadata and bytes, exact source/target manifest bytes and hashes,
configuration digest and retained state-directory identity/mode. Recheck the
same plan at acceptance, before stop, after exit and before the exact bound
launch; do not rebase, retarget or replay it after a changed proof.
This plan is memory-only. A later manager cannot reconstruct or resume it from
the journal after the original manager is lost.

Actual runtime Build and candidate metadata remain separate authorities. In
particular, StageCustom metadata can honestly use Version=`custom` while that
same executable reports its embedded runtime version. A verified same-byte
custom restart uses the existing candidate/byte mapping and separately freezes
the full actual runtime Build, formats and configuration fingerprint. It never
rewrites the lifecycle producer or staging metadata to manufacture equality.
Official full-Build matching and different-byte compatibility remain strict.

Partial legacy/external version/commit facts alone do not establish source-byte
identity for a restart, even if version, commit and journal candidate match.
Return the typed refusal before stopping that Core; clients must not translate
it into fallback Stop+Start. A separately explicit normal migration retains its
existing path. Ordinary Stop and diagnostics retain their independent paths. No new
OS executable authority is inferred. Once an accepted force request has aborted
a restart continuation, even a proven not-sent force result cannot revive it.
Existing acceptance/deadline and durable-operation fences remain. The one-restore
fence belongs to automatic preactivation recovery; an accepted manual proof
failure terminalizes the original operation without automatic rollback.

### Observation-only explicit Test runtime

The existing validated explicit Test runtime may use fixed private observer
objects under its retained root. They contain bounded nonce/device/inode/uid/
mode bindings and direct parent/child creation facts from the shared Start and
successor owners. A successful launch remains `started` if observation fails;
tracking completeness is separate. A pending or failed record is not evidence
that no child was created. Complete source receipts must reach the actual
lookup/cleanup importer, preserve their known ancestor chain and be checked
against current full identity before any approved own-process signal.

Only in the activated observation window, retain creation custody of that exact
new child until its capture attempt completes, deferring Wait4/Release. Use
immutable creation values without sharing the host's mutable process wrapper.
All observation I/O remains outside memory locks; status/Observe cannot wait
on that I/O. Release custody on every success, error or panic path. Normal
mode with nil test hooks has no such delay. A later reparented self snapshot
cannot rewrite the original birth parent or create cleanup authority.

This branch is observation only. It adds no trust bypass, automatic eligibility,
arbitrary PID/executable/signal command, fault controller or production recovery
policy. `Test=false` performs no observer I/O; normal binaries leave the
test-binary-only after-Start callback nil. Known executable-path hashes and decoded kernel names correlate
the prearmed direct launch; they are not independent mapped-image authority or
a guarantee against hostile same-UID replacement.

Tracking errors, oversized/unreadable diagnostics, partial receipts or missing
ancestor edges fail the fixture and preserve its evidence/root. Continue safe
teardown of other independently proven owned children; no prefix discovery,
guessed PID cleanup or root deletion substitutes for missing evidence. In the
live-Core handoff fixture, before intentional parent loss the test checks the
live parent's clean diagnostics and exact source Core creation receipt. Kernel birth timestamps and
product UTC lifecycle timestamps remain distinct. A future tagged/debug guardian
ACK and fixture trust are separate Task 12 owners; ordinary Test observation
does not supply those capabilities or constitute native GUI acceptance.

## 10. Compiled Go fixture provenance (Task 12 Stage 1)

`supervise describe` adds the fixed `build_mode` value `production` or
`lifecyclefixture`. This pure introspection works without a runtime instance;
it does not read settings/tokens or start a service. Build mode is a compiled
branch, and executable inspection reads actual Go build information from the
same opened bytes used for verification. A version label, sidecar, environment
flag, Test bit or ordinary-shaped Build cannot confer fixture trust.

The fixture verifier exists only in the lifecyclefixture/Darwin branch. It
requires the existing explicit Test route and validated private trial/HOME/
runtime/config/state bindings, nonce, owner/modes and root device/inode. Source
and snapshot metadata bind actual router, GUI and contract hashes plus compiler-recorded
version/commit/dirty/source-input facts. Unsupported tagged platforms fail
closed. Ordinary compiled stubs do no fixture root/environment/marker I/O;
normal candidate-byte inspection remains part of verification.

A distinct strict fixture runtime envelope carries test/mode/source bindings
and the unchanged strict inner Manifest. Production Build, Manifest,
AppRuntimeContract, release metadata and lifecycle IPC/control schemas gain no
fixture fields. Bootstrap, manager construction/default prepare, publication,
reuse/cache, Core identity adoption, manual restart and handoff share the same
authority. Manual and handoff hashes cover the entire actual raw envelope,
including its outer proof. Invalid tagged Core identity cannot silently become
a custom Build; missing/mismatched runtime context cannot fall through to
ordinary HOME or default runtime effects.

Ordinary staging/custom/loading/verification/cache paths reject positive
fixture executable bytes even after sidecar/envelope removal. Rewriting the
executable changes bytes and is outside this guarantee. New default production
Stage requires known production mode alongside existing release/signature
proof. Genuine pre-existing unknown-mode private cache/manual authority may
retain its existing exact-byte class/proof; Load/Verify do not mint new class
eligibility. Unknown custom bytes remain nonautomatic. Partial legacy snapshot
restart refusal from §9 is unchanged. New formal packages require their later
actual production-mode inspection.

Fixture class is not Developer ID signing or formal release/pair verification.
A fixture pair additionally needs the digest-bound same-root receipt for the
exact source/target/seed. The future builder must prove actual bidirectional
synthetic-data readability before enabling that pair; Stage 1's receipt/schema
tests do not supply it. Go fixture trust is separate from observation/custody,
a future guardian ACK, native debug guards and native GUI acceptance. No new
PID/exec/signal/fault API or lifecycle retry/restore policy is added.

## 11. Guarded native fixture source (Task 12 Stage 2)

This section describes reviewed debug-only source and compiled/pure-unit checks.
It is not evidence that an App, paths-only entry or WebView has run.

The fixture guard precedes Tauri Builder/plugins, ordinary paths, settings,
tokens/control and window construction. Its strict per-GUI native object uses
a fixed nonce namespace separate from Go's unchanged marker. Private paths,
owner/modes/inode, App/current GUI/bundled Go bytes, compiler/source facts and
requested policy/parameter hashes are retained and rechecked. Exact unique
compiler assignments and actual bounded Go build information replace version
labels or substring proof. A requested fixture identifier without context
cannot fall through to ordinary defaults.

The same context reaches actual shared/default runtime discovery, settings,
CorePaths, test-registry and manager command owners. The registry must say
test=true and match the private paths/identity. Full retained Build and
authenticated bounded manager/native HTTP proof, followed by registry
revalidation, supply live facts; registry version alone does not. The ordinary
three-second native proof budget remains. Fixture helper/manager execution
currently refuses until Stage 3 supplies original creation custody.

Private HOME/TMP/XDG/OpenCode configuration and controlled tool resolution
precede automatic services. The real autostart plugin is omitted in this
fixture route; autostart uses memory. Tauri's supported directory override is
installed before Builder and actual resolver readbacks are retained. These
paths are metadata, not proof of CFPreferences routing or daemon enforcement.

The first window source is hidden about:blank, incognito and supplies no WK
configuration. Actual nonpersistent-store, restoration and frame-autosave
checks must succeed before settings/control composition and compiled App
navigation. Injection is one-shot and excludes inert/foreign pages. The
closed JS bridge uses existing component controls and bounded readonly waits;
it does not replay mutations or accept arbitrary endpoints, paths, processes,
FDs or code. No actual AppKit/WK check has run in this stage.

Quit observation uses a startup-validated retained write-only/nonblocking FIFO
with CLOEXEC and per-FD NoSigpipe. Fixed callbacks use only atomics and one
preencoded bounded event/loss-mask write, with no root/file/hash I/O, logging,
retry, wait or ACK. Full/closed-channel loss is diagnostic. A channel/header
does not establish creator ownership or actual GUI exit; later execution
needs original process creation and independent exit evidence. Ordinary
gui_quit keeps its existing owner and permission.

Release cfg, command/script registration and effective ACL exclude this probe.
Only exact known stale generated probe permissions are cleaned; unrelated
content refuses cleanup. Static source/artifact checks support that exclusion,
not general runtime/security proof. Normal production and C4 grammar remain.

Requested policy/parameter hashes, paths and pipe correlation do not prove
effective Cocoa containment or guardian authority. The fixed bootstrap/shm/
file enforcement self-check remains unimplemented. Its bounded source/review,
exact policy and original creation protocol must be assessed before any
actual paths-only/App operation can claim enforcement. Guardian ACK, native
quit/replacement/stream/idle/fault matrix, real A/B data pairing and formal
packages remain separate stages.
