# HARD_AUDIT V2 tooling — limitations and honest blockers

This tooling is an isolated implementation of Tasks A–H. It performs **zero**
provider, core, live, credential, network, Router-state or environment
operations. The blockers below are recorded, not relaxed.

## Security-runtime closure is not independently proved

- `runtime.runtime_closure_status()` **always** returns
  `PYTHON_CRYPTO_RUNTIME_CLOSURE_BLOCKED`. There is no operational CLOSED state:
  a boolean or string supplied by a caller is not an enforced controlled
  boundary, and this tooling cannot construct or verify one for itself. The
  operational verifier therefore always refuses admission
  (`E_ARCHITECTURE_FAILURE`); it never reports an operational PASS.
- Semantic verification is available separately as `verifier.verify_semantics`,
  which returns check results only (no report and no operational admission), so
  the crypto/schema/signature/provider/Go logic is still testable without a
  fabricated closure.
- `runtime.observe_runtime()` measures the actual source/script/interpreter/
  executable artifacts from explicit paths and **derives** the dependency-manifest
  digest from the measured dependency table (`CPYTHON`, `PYTHON_STDLIB`,
  `PYNACL`, `LIBSODIUM`, `CFFI`, `PYCPARSER`). It never copies a caller-supplied
  digest, and it refuses an interpreter that is not the executed
  `sys.executable`. The `PYNACL` closure is a fixed list of every executed
  `nacl.bindings` submodule (including the signing wrappers) plus the loaded
  `nacl._sodium` native extension; the `CFFI` closure includes the
  `_cffi_backend` native extension. The verifier source groups
  (`runtime.SOURCE_GROUP_FILES`) are fixed relative-basename lists (all tooling
  modules, `seal.py`, every test file); substituting, dropping or adding a file
  fails closed, and `runtime.verify_module_pins` compares measured native/module
  hashes against an external expected pin registry. A missing or mismatched
  observation fails closed (`E_VERIFIER_IDENTITY`, zeroed identity fields — the
  expected pins are never reported as if measured).
- Full pinned no-network/no-persistence/native-library closure remains
  **unproved** here and must be established separately (fresh allowlisted
  environment, isolated cwd, cleared `PYTHON*`/`DYLD*`/`LD*`, no plugins). Until
  then, no paid-readiness claim is made and the launcher stays fail-closed.

## Native controlled launcher is a skeleton

- `haiv2/launcher.py` is `SKELETON_HOST_GUARANTEES_UNPROVED`. It runs only the
  approved synthetic child protocol (`haiv2/synthetic_child.py`) with a fixed
  mode, no caller-supplied argv, mandatory isolated startup (`-I -S`), no shell
  and a fresh environment rebuilt from constants whose values are compared
  exactly (omitting or mutating `HOME`/`TMPDIR`/`PYTHONNOUSERSITE` fails). The
  private `home`/`tmp` directories are validated (owned by the effective user,
  mode `0700`, not symlinks). An isolated session group is used, but
  **descendant containment and persistence elimination are `UNPROVED`**.
- Success is never self-asserted from the requested mode: the child must exit
  zero **and** emit the exact approved marker; otherwise the receipt is
  `CHILD_PROTOCOL_FAILED`. The child fails closed (`exit 3`) if it sees any
  non-allowlisted environment key (documented macOS `__CF_USER_TEXT_ENCODING`
  excepted).
- `require_host_guarantees()` always fails closed. No real Go/OR child, core, or
  credential is ever launched. This must not be advertised as a production
  containment or descendant proof.

## External trust anchors are required and not self-proving

- Provider proofs are verified only against complete external approved fact
  tuples (provider/event/time/authenticator/scope/incident/process), filtered
  per provider so a Go state can never be satisfied by an OR receipt (and vice
  versa). The frame's incident time/anchor and audit id are compared against the
  external approved context, never read from the mutable frame. A
  `PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT` claim additionally requires a
  **separate typed external replacement authority** (approved subject
  relationship, persistence assessment, swap/policy flags, and *distinct*
  fresh-process and old-auditor-tree refs with key-lifecycle receipt digests);
  the actual old/new key values are never representable, the fresh process and
  the terminated old tree can never be the same ref, and a missing authority is
  `NOT_APPLICABLE`, never PASS.
- Legacy receipt anchors are nine ordered external tuples, not an unordered hash
  set. The Ed25519 proof verifies against a **full external public binding**
  (signer/scope/audit/run/case/candidate/package/boundary/creation/key/key
  digest) and cross-checks every applicable document, so a consistently mutated
  signer id or creation time is rejected.
- Incident containment requires a typed external approval: eight individually
  approved gate records (each validated closed with purpose
  `INCIDENT_CONTAINMENT_GATE` and an affirmative `PASS` state), distinct proofs
  (never one hash reused), purpose-checked inventory records, and an
  author-independent human receipt in the `INCIDENT_EVIDENCE` scope whose
  verdict is affirmative (`APPROVE`/`PASS`) with zero critical/important
  findings. A negative or inconclusive receipt, non-zero findings, or a wrong
  gate/inventory purpose is refused. An unresolved INCIDENT reports the paid gate
  as `NOT_APPLICABLE`, never PASS.
- The report digest binds the report but is not producer authentication; Main
  must compare the actual process exit code and identity out of band.

## Go observation semantics use synthetic anchors until real proofs exist

- The COMPLETE Go conditions (two distinct IDs sharing core/hash, generation 1,
  false-new then true-reuse, committed successes, prescribed pre/post windows
  relative to the frozen boundary, 24h TTL, clock authority) are implemented and
  compared as real UTC instants. They require a trusted external boundary clock
  (`trusted_boundary_utc`) and source-clock binding; without those the check
  fails closed (`E_TIME_PRECISION`).
- The actual external Go receipts/time anchors remain **pending**. Tests exercise
  the full logic with clearly synthetic anchors; no real anchor is asserted.
- Ledger continuity (RUN fields, a typed externally approved **immutable history
  anchor** kept separate from the immediate predecessor, exact approved
  append-only phase records, the previous pair-count prefix preserved unchanged,
  nine-index link to identity/history, unconditional pair sum, latest pair
  payload hash, cumulative count, attempts match) is enforced against the Go
  document, and the known-cost subtotal is reconciled with the actual observed
  request costs (a pair of observed COMPLETE zero costs cannot be recorded as
  "known count 0"). Attempts 2/3 are exercised as full GO_BOUNDARY profiles
  against the same immutable history anchor rather than a mutated pointer.
- The COMPLETE Go request interval state/source classification must be explicitly
  `VALID`; the admission and dispatch second-intervals are independent, the
  completion must be strictly after admission/dispatch, and the full typed
  source-clock authority (all four blob/line/class proofs plus candidate/package
  and the human review binding) and a mandatory frozen calendar/band schedule are
  required.

## Provider/incident state vocabulary is fully enumerated

- The incident GoState4/ORState4 slots reuse the full four approved provider
  credential-provenance states; abbreviated/inferred labels are rejected.
- Provider proofs bind the entire external fact tuple (provider, event, time,
  authenticator, scope, incident, process) and a replacement claim requires BOTH
  `GO_KEY_CREATED` and `FRESH_GO_PROCESS_CREATED` plus the complete authenticated
  chain in exact UTC order with an `ENV_ONLY` source. The incident-containment
  claim requires the typed external approval (eight distinct gate records,
  inventory records, human receipt).
- These are structural/external-anchor rules; the actual human approvals remain
  **pending** and the current states remain `PROVENANCE_INCONCLUSIVE`.

## Source sealing caveats

- Immutability is digest-bound, not a proof about the root directory.
- Source-race detection is `fstat`-identity based (device, inode, size, mtime,
  owner, mode, nlink) plus double-read digest agreement. An adversary able to
  restore mtime and rewrite bytes between reads within the same inode is not
  fully defeated by this alone; the sealed bytes are still bound to the digest
  observed.
- The opener captures and authenticates every ancestor's identity, refuses
  symlinked/foreign/group- or other-writable ancestors, and requires
  Main-supplied expected component metadata (a mere capture of current metadata
  is not authentication). `run_seal` accepts only authenticated `HeldRoot`
  descriptors and approved per-source identities; raw integer descriptors are
  refused. Each `HeldRoot` is bound to its descriptor lifetime and captured
  identity: `verify_live` re-fstats the actual descriptor before each use, so a
  closed root or a descriptor number reused by a foreign file is refused. A
  source whose pre-open identity differs from the approved
  dev/ino/size/mtime/mode is rejected before content is read.
- All inputs (member set, roles, template fields) are fully validated and
  deep-frozen before any destination I/O. Each created object's inode identity is
  registered the instant its descriptor is opened (before any write), root
  creation is inside the operation guard, and cleanup unlinks only
  identity-matched objects, else quarantines (`E_CLEANUP_CUSTODY`). The derived
  manifest and durable wire are written and fsynced last, and both the
  destination directory and its parent are fsynced.
- The tested seal -> verify -> packet -> report phase is interposed with actual
  `os.open`/`os.read`/`builtins.open`/`io.open` hooks and fatal scan/network
  blocking. Authorisation is an exact `(root identity, basename, operation,
  created identity)` tuple: absolute paths, traversal, prefix look-alikes,
  foreign roots and pre-opened/reused descriptor numbers are refused before any
  content is read, and returned file objects are read-guarded. This is
  instrumentation over the controlled tooling flow, **not an OS sandbox**; it
  makes no claim to cover arbitrary pre-existing Python IO in the same process
  (`instrument.INSTRUMENTATION_SCOPE`).

## What was deliberately not done

- No merge, tag, release, publish, deploy, PR or push.
- No reads of other worktrees, original dist history, Router state, provider
  credentials or inherited environment.
- No real Ed25519 key generation; RFC 8032 published seeds are used for test
  vectors only and are labelled as such.

## Pending human gates

- Independent reproduction of the no-network/no-persistence runtime closure
  (the runtime is permanently `PYTHON_CRYPTO_RUNTIME_CLOSURE_BLOCKED` here; an
  operational PASS is unreachable without a separately enforced boundary).
- Independent SOURCE review and independent test run (Main).
- Incident remains `PENDING_HARD_AUDIT_ISOLATION`; provider states remain
  `INCONCLUSIVE`. No closure or paid-readiness is claimed.
