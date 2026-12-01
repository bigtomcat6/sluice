# HARD_AUDIT Go V3 — isolated tooling, Tasks1–5

Authority: `docs/evidence/hard-audit-v3/operational-go-verifier-design.md`
and `implementation-plan.md` at approved baseline
`c2211774732d812a1cc5e2084057334807e41fda`. This independent nested module
uses Go1.24.5 and the standard library only. No root-product commands, external
Go modules, `go get`, tidy, automatic toolchain acquisition, provider requests,
production signing, or live state are part of this tooling.

**Semantic implementation, not operational readiness:** all 253 Python nodes
retain source-level loop/mutation dimensions. Current evidence completes 160
PORTED and 16 NOT_APPLICABLE rows; 77 remain BLOCKED. Task4 contributes 83
individually mapped, source-bound executed semantic predicates. The Go engine
evaluates five frozen profile fixtures and a 1379-row full-projection corpus;
20 stricter V3 predicates are explicitly `ADDED_CLOSED_PROVENANCE`, never hidden
as wire changes or unexplained oracle discrepancies. No CLI, sealer, launcher,
closure, native runtime or paid admission is supplied by Task4. Task5 adds the
bounded verifier CLI and ten complete report/transport predicate mappings only.

## Commands

Run only from this directory:

```sh
./ci/check.sh unit ./internal/testfixture -run '^TestFixtureIdentities$'
./ci/check.sh unit ./internal/testfixture -run '^TestFixtureIntegrity$'
./ci/check.sh unit ./internal/testfixture -run '^TestFixtureMutations$'
./ci/check.sh unit ./...
./ci/check.sh vet
./ci/check.sh unit ./internal/contract -run '^TestCJ2$'
./ci/check.sh unit ./internal/contract -run '^TestWire$'
./ci/check.sh fuzz  # FuzzCJ2, FuzzWire, FuzzBundle; 30s each, parallel1, serial
./ci/check.sh differential-contract  # 85 synthetic canonical/error/digest vectors
./ci/check.sh collect
/usr/bin/env -i PATH=/usr/bin:/bin /usr/bin/python3 -I reference/matrix.py # source-bound evidenced rows + remaining blockers
/usr/bin/env -i PATH=/usr/bin:/bin /usr/bin/python3 -I reference/reference_test.py
/usr/bin/env -i PATH=/usr/bin:/bin /usr/bin/python3 -I reference/task2_test.py
./ci/check.sh differential  # executes Go and compares complete semantic projections
./ci/check.sh unit ./internal/verify -run '^TestReportIdentity$'
./ci/check.sh unit ./cmd/haiv-verify -run '^TestCLITransport$'
./ci/check.sh build  # actual CGO0 verifier test binary only; seal/launch still BLOCKED
/usr/bin/env -i PATH=/usr/bin:/bin /usr/bin/python3 -I reference/task5_test.py
```

Dispatcher accepts only fixed verbs/packages/test selectors; no arbitrary
environment, shell evaluation, path, or flag. Go JSON events are retained
privately; zero executed assertions or skipped tests cannot pass. `race`,
`closure`, `repro`, `runtime darwin-arm64` / `linux-amd64`,
`packet`, and `validate` truthfully return their owning
`TASK_N_NOT_IMPLEMENTED` blocker until those tasks supply the implementation.

## Bootstrap and provenance boundary

Trusted Main/CI supplies private `dist/hard-audit-v3-private/task-1-bootstrap.json`
handles: `go_bin` (absolute, resolved regular Go driver), `go_sha256`, `goroot`,
`oracle_python` (isolated venv Python), `oracle_site` (its site-packages).
No inherited environment is searched. The current host driver matches the
design's observed Go1.24.5 darwin-arm64 SHA. This is **not** a full authenticated
toolchain release/selected-input closure: Task8 must provide that proof and
independent per-host acquisition pins. No Linux pin is inferred from Darwin.

Fresh Go roots are exclusive 0700 children of the private parent; every ancestor
is checked for non-symlink directories, trusted ownership and no group/world
write. Constructed environment fixes `GOWORK=off`, `GOTOOLCHAIN=local`,
`GOENV=off`, `GOPROXY=off`, `GOSUMDB=off`, `CGO_ENABLED=0`, empty GOFLAGS and
GOEXPERIMENT, darwin/arm64/v8.0, controlled HOME/TMPDIR/GOCACHE/GOPATH and
`GOTRACEBACK=none`. Never use root Go or an inherited cache/temp root.

`reference/provenance.json` pins all 28 source inputs at
`818b01d01cd65ecb6dd4a530961bceba400d634e`: the design's source/test list plus
explicit import/collection dependencies `__init__`, `runtime`, `instrument`,
`launcher`, `synthetic_child`, and test `conftest`. Each new snapshot copies
only those exact Git blobs to the same relative paths. No glob, directory
discovery, historical checkout interpreter, ignored V2 dist/store, or live
artifact is accessed. The historical optional-store branch has no store in
these snapshots. Collection uses actual pytest `--collect-only`, explicit
eleven test paths, plugin autoload off, no cache plugin, and a newly created empty
snapshot config selected with `-c` (no ancestor configuration). `--assert=plain`
prevents pytest bytecode rewriting/loading. Both workers start with `-I -S`, then
explicitly insert the authenticated site; no implicit Site, `.pth` or startup
customizations execute. A shared import fence verifies each loaded snapshot or
wheel-listed source/native file against its exact mapping. Source-only loaders
compile authenticated bytes, never `.pyc`, even if a substituted cache exists.
Fresh snapshot inputs are checked before imports and again afterward; both
workers retain `oracle-loaded.json` with actual loaded paths and hashes.
Actual full node IDs/parameter suffixes, source hashes and family counts are
preserved privately in `task-1-collection.json` and snapshot collection logs.

Public oracle dependencies are **test-only** pinned wheels in a separate venv.
Versions and SHA256s are tracked in provenance; installed wheel-listed import
and native code bytes are checked against those exact artifacts before use.
No Python runtime observation authenticates a paid/operational Go result.
Interpreter/stdlib bootstrap metadata is not a complete CPython/native OS closure;
this change does not expand the paid trust boundary. Unlisted site modules cannot
be imported; test-only wheel paths are distinct from any implicit venv site.
Host-local Python/Go handles, build roots and raw logs remain private.

## Fixtures and adapters

`Case{Bundle, Registry, Observation, ExpectedProjection []byte}` is consumed by
Tasks2–4. `Synthetic()`, `Incident()`, `GoBoundary(attempt uint8)` return owned
copies. Attempts are exactly1..3; invalid attempts panic in this test helper.
Literal Go data and canonical `testdata/corpus.cj2` come from the pinned fresh
reference snapshot, independently byte/hash checked. They do not import a
production parser/verifier. JSON decoding in fixture helpers is test-only inspection.
The corpus contains two/five/eight exact roles, immutable nine-receipt history,
distinct per-attempt immediate predecessors, typed external Registry and
synthetic observations. Reference context strings are fixed public fixture
values, not evidence of any real RUN, process, credential or source approval.

`Mutate` accepts exactly `wire-trailing-lf`, `wire-bool-version`,
`registry-extra-key`, `observation-missing`; unknown dimensions panic. Each
changes one byte input dimension and clears the positive expected projection.
The unknown Registry key is `aaa_extra`, preserving canonical root-key order and
all other inputs; it isolates schema closure from canonical-byte rejection.
Later semantic tests must provide independent rejection expectations.

Signer seed is **published RFC8032 section7.1 TEST3**, never a real private key.
Go tests independently derive its public key and reproduce/verify every signature
with stdlib Ed25519 over the exact V2 domain. Synthetic signer/source/production
receipts explicitly identify public-vector test derivation; their full public
binding matches signer_provenance. `generation_api` is a V3 schema fixture
literal, **not evidence that GenerateKey ran or that a real producer was approved**.
No generator is added to any production graph.

The adapter compares only `{checks,error_codes,manifest_state,manifest_sha256,
input_digest}` from Python `verify_semantics`, never `verify_bytes`. It projects
only reviewed helper extras: provider `proof_id`; fixed PASS/legacy scheme
after checks; lossless clock combination; deprecated loose ledger facts after
consistency checks. Typed projected fixtures are then independently fed back
through the Python semantic oracle and compared with original fixture authority.
Affected corpus rows are `CLOSED_EXTERNAL_FIXTURE_PROJECTION`. Unknown V3
authority extras are refused by this adapter, never silently stripped.
The operational Registry constructor instead closes every raw field and owns
typed authority snapshots; it never strips helper extras or imports this adapter.

Go comparison contract: construct Registry from the independently pinned
literal Registry bytes and Observation; evaluate Bundle; compare `Project(report)`
with literal ExpectedProjection **and** execute independent Go expected predicates.
Do not filter semantic errors by name or compare CPython report hashes/identity.
All fixtures/oracles/collectors are test-only and must remain unreachable from
the three future production binary graphs. Current live facts and pending
SOURCE/native/incident/provider/paid gates are unchanged.

`reference/matrix.py` regenerates the initial matrix solely from actual collected
IDs and fixed-SHA, hash-verified Git blobs. It retains every call (including
`ok`/`bad`), mutation/setup, rejection and loop, plus reachable local helper
definitions and module-level dimensions. Remaining planned Go IDs are semantic
owners, not proof of execution. Task2 rows instead require exact executed IDs
from `testdata/task-2-coverage.json`, the bound source hashes and compiler-negative
proof; regeneration refuses stale evidence. All 4534 source statements are retained.

Task3/4 use separate source-bound executed-evidence files. Task4 mappings require
actual Go JSON pass IDs and whole-corpus differential, not a family label or
successful compilation. Later transport/report-admission and native/closure rows
remain BLOCKED even though the core can encode a report.

## Task4 pure value API

`VerifyBundle([]byte, Registry) Report`, `ParseUTC(string) (Instant, Code)`,
`CompareInstant`, `EncodeReport` and `Project` are deterministic value APIs.
Verification has no direct OS/path/environment/network/process/random/clock,
reader or caller-callback interface. Typed external RUN/request, signer/source,
provider/incident, legacy, clock and ledger authorities are compared in full.
Integer seconds+nanos preserves Gregorian years 1..9999 and fractional digits
1..9; unknown costs stay null and observed zero costs count as known.

The V3 report has exactly **25 normative keys**, eight ordered checks, fixed
content-free codes and V2-domain SHA; scope is always `SEMANTIC_ONLY`.
Observation-only failure rejects the serialized report but preserves the same
semantic projection, digests and trusted Registry. Identity fields are honest
nullable observations, never filled from expected build pins. Typed Observation
alone cannot prove raw presence of integer CGO0; Task5's CLI validates all ten
raw keys/types before conversion. A private JSON-ignored invalid marker can only
remove identity eligibility, including invalid-present empty observations.

`TestDifferentialProjection` is a test-only Go projection runner, not an
operational CLI. Its compact mutation corpus preserves literal oracle-derived
artifact pins and expected projections. Differential compares Python
`verify_semantics` with actually executed Go, never Python admission.

### Task4 compatibility status: PARTIAL_COMPATIBILITY_BLOCKED

- `BLOCKED_GO_ED25519_REFERENCE_COMPATIBILITY`: an equation-valid canonical
  identity-R signature (`r=0`, `S=H(R,A,M)*a mod L`) for the published RFC8032
  TEST3 key and exact domain/canonical Go payload is accepted by Go1.24.5 stdlib,
  rejected by the frozen V2 PyNaCl/libsodium backend. The full approved fixture
  binding and test-labelled signer provenance are unchanged. A `bytes.Equal`
  guard rejects this known public R encoding before stdlib Verify, preventing
  that composite PASS; **it does not restore library compatibility** or close
  arbitrary prohibited-signature acceptance coverage. The corpus explicitly
  labels `KNOWN_PUBLIC_ENCODING_REJECTION_STDLIB_MISMATCH` and retains the actual
  raw-stdlib observation rather than hiding it behind wrapper agreement.
- `BLOCKED_CALENDAR_BAND_TRANSITION_COMPATIBILITY`: the complete authenticated,
  re-signed Sunday 2026-10-04 pre OFF_PEAK / Monday 2026-10-05 post PEAK case has
  matching request receipts, source/calendar proofs, payload hashes and UTC
  windows. Frozen Go and V2 both reject only TIME_BOUNDARY with E_TIME_PRECISION:
  both requests must equal the one authority band. No post-only reinterpretation,
  authority field, schema or wire change has been made.

`internal/contract` exposes typed `CompatibilityStatus`, the two fixed blocker
constants, `CompatibilityBlockers(profile) [2]CompatibilityStatus` (owned copy),
and `OperationalCompatibilityEligible(profile) bool`. Future launchers must
refuse GO_BOUNDARY operational admission using this pure metadata **without
importing verify**. Eligibility only removes these technical blockers, never
supplies native/source/human/paid approval; unknown profiles fail closed.
SYNTHETIC semantic/native-positive work and independent Tasks5–10 remain available.
No launcher or operational admission path is implemented by this fix.

## Task5 bounded CLI and closed V3 report

`cmd/haiv-verify` accepts no arguments and reads only fixed fd4 control, fd3
Registry, then fd0 bundle. fd3/4 are closed after bounded copying. No paths,
environment, source lookup, execution, network or logging API is used. Exact
canonical control top-level keys and Registry digest/types establish authority
independently of observation validation. Valid Registry plus absent/invalid/
mismatched observation still evaluates the identical semantic path. Malformed
non-CJ2 control (including floats) cannot establish that digest and instead
produces the no-Registry diagnostic after complete bundle EOF.

Stdin retains at most3145729 bytes and hashes the entire stream in65536-byte
chunks. Completed oversize input uses `RejectOversize(Digest, Registry)`, with
exact byte-API projection/hash equivalence even for missing identity. Completed
authority failure uses `RejectTransportFailure(Digest, Code)` with nullable
identity/Registry, MISSING manifest and all-NOT_APPLICABLE checks. Incomplete
reads/actual descriptor read errors yield no report, fixed `E_HARNESS` stderr and exit3;
unending streams require the future parent's single10-second deadline.

### Pinned Unix runtime stdin clarification (Task5)

Go1.24.5 `runtime.checkfds` in [`src/runtime/fds_unix.go:9–45`](https://github.com/golang/go/blob/go1.24.5/src/runtime/fds_unix.go#L9-L45)
checks only fd0..2 (`i < 3`): `fcntl(F_GETFD)` returning EBADF causes
`open("/dev/null", O_RDWR)` to fill the missing descriptor. `runtime.schedinit`
calls it at [`src/runtime/proc.go:853`](https://github.com/golang/go/blob/go1.24.5/src/runtime/proc.go#L853),
before application initialization/main. The pinned local sources were inspected
read-only; no GOROOT patch, production Stat/syscall or new filesystem authority
is added. If runtime repair is denied, it can throw before main; the CLI does
not promise to catch fatal startup failures.

Consequently, pre-runtime closed fd0 and a genuine empty pipe reaching EOF are
indistinguishable through this approved stdio-only CLI. Both produce canonical
empty-input **REJECT/2**, `E_CANONICAL`, and the full rejected-domain SHA of the
actual empty bytes, never PASS. That digest/report is **not delivery proof or
operational admission**. A genuine post-start Reader EBADF/other non-EOF error
still yields `E_HARNESS`/3 with no report or complete digest. Missing fd3/4 are
not repaired by checkfds and likewise yield3/no report. Completed nonempty
malformed stdin instead binds its full actual bytes, not an invented empty history.

Existing Task7 trusted-parent obligations remain: establish fd0 managed-pipe
identity, custody and lifetime, prove delivery of the intended submission and
refuse an empty bundle for admission. A child report alone cannot establish
that the intended submission arrived. This is runtime clarification/regression
coverage, not a production behavior fix or a new launcher design. Actual CGO0
child tests close fd0 via a test-only shell exec wrapper before Go startup,
compare genuine empty EOF byte-for-byte, check nonempty malformed full hashes,
and retain actual missing3/4 tests; a real write-only pipe read exercises the
post-start EBADF CLI seam separately. These remain synthetic tests, not native
containment, delivery/custody or complete runtime/toolchain closure proofs.

`ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", Value)` closes all25 keys and
validates enums/types/nulls, ordered checks, unique sorted errors, result/exit/
identity/manifest consistency and the full V2-domain report SHA excluding only
`report_sha256`. `EncodeReport` uses the same validator. This checks value/hash
consistency, **not expected pins, executed-object custody or OS evidence**;
independent launcher comparison remains Task7. A forged fd3/4 semantic PASS is
not operational admission. Tests actually compile the CGO0 candidate, pass
ExtraFiles3/4, compare all five profile reports with independent hashes/OS
exits, exercise raw observation fields, full-stream bounds, bounded64MiB input,
read failure and deadline/no-receipt behavior. They are outside-containment
synthetic tests, never native runtime or complete compiler/toolchain closure.

Task3/4 shared-source receipts are freshly revalidated against the full suite;
Task5 evidence additionally authenticates its actual Go event stream and refuses
stale source, missing/skipped/failed assertions. Original source statements and
both Task4 technical blockers remain intact. Fatal runtime/crash and composite
FD/native-admission coverage rows remain BLOCKED rather than promoted by unit
recovery or a successful test build. Tasks6–10/source/human/paid gates remain.

Three conservative coverage rows (identity/small-order, unknown-band, full Go
profile acceptance) are BLOCKED with actual executed proof owners; existing
fixture and negative successes are retained but not called complete compatibility.
Lifecycle chronology uses unique full authenticated events and exact authority
revoked/created receipts, not earliest-event selection. Duplicate-event stricter
comparisons retain the frozen reference projection as explicit addendum cases.
The receipt producer invalidates stale PASS and requires exact full-projection
cardinality, per-row passed Go event IDs, matching projections and no skips.

## Task2 byte contract

`internal/contract` is pure standard-library code: owned private tagged `Value`
with checked/copying accessors, prebounded lexical scan plus duplicate-aware
Decoder.Token/UseNumber parsing, explicit minimal CJ2 encoder, one strict V2
bundle format, closed manifest/profile/role table and exact member byte bindings.
Generic Unicode remains CJ2; full role payload schemas and semantics are Tasks3/4.
ParseBundle success is **not** role-schema, external-authority or paid admission.
No partial-manifest/non-role operational fallback exists. Manifest file array
order is preserved, members are sorted on a private encode slice. Wire/member/
manifest limits are fixed internally, independent of exported caller limit presets.

Digest helpers hash exact bytes with V2 domains, not normalized submissions;
ManifestDigest hashes an encodable Value, not proof of schema validity. An
unencodable Value yields zero and requires separate validation. RejectedDigest
hashes the full supplied raw byte slice, including bytes beyond the wire cap.

`reference/contract.py` regenerates exactly 85 test-only vectors in a fresh
authenticated snapshot (46 CJ2,15 Base64,24 wire;21 positive/64 negative). Wire
oracle composes the pinned wire helper with closed MANIFEST and byte-binding
validators, not Python operational admission or full Task3 payload semantics.
The Go test independently checks codes, encoded-output SHA and all V2 digest
domains. Fuzz acceptance also matches an independent test-only stdlib encoder.
