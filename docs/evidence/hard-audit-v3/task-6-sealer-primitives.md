# Task6 sealer primitive implementation evidence

This is implementation evidence under Main's explicit bounded Task6 no-follow
ruling, not a replacement design or operational admission. The ruling's SHA256
is `1364bbe161f192549db6dabf2b1c785d671b0a5f20f13a42714c2d5dd9da2110`.
The implementation resumes checkpoint `0b41c79cb0436bc0a4b1473a67135b1420c3ebc9`.

## Authorized correction and actual lane status

Go1.24.5 `os.Root.OpenFile` resolves confined symlinks even when O_NOFOLLOW is
passed. The retained characterization deliberately proves that behavior; Root
confinement must not be called no-symlink enforcement. Main expressly authorized
the narrow sealer-only native opener below. The previous design §6 flags/stat
permission **did not already authorize** these additional calls/imports.

| Lane | Primitive | Evidence / remaining gate |
| --- | --- | --- |
| darwin/arm64 | Fixed XNU openat463 through scheduler-aware Go1.24.5 `syscall.Syscall6` | Actual regular success, no-follow symlink errno, nonblocking FIFO/fstat, publication, failure cleanup and compiled CLI tests on observed `Darwin 25.3.0 arm64` |
| linux/amd64 | Go1.24.5 stdlib `syscall.Openat` | Sealer and test compilation succeeded; **native execution BLOCKED_NOT_EXECUTED_TASK10**, awaiting the native CI host lane |

Darwin filesystem syscall success is not native verifier containment, kernel
image provenance, whole compiler/source closure, reproducibility, human SOURCE
approval, signer authentication, paid readiness or proof about another host.
Neither Linux cross-compilation nor the presence of its syscall declaration is
a Linux runtime PASS. Existing Task4 crypto/calendar compatibility blocks stay
blocked, including GO_BOUNDARY operational eligibility.

## Private call boundary and import exception

Files under `tools/hard-audit-v3-go/internal/seal/`:

* `custody_unix.go`: `openDescriptor(dir *os.File, identity Identity, name string,
  kind openKind) (*os.File, error)` re-fstats the retained directory descriptor,
  compares Main-approved/created identity, validates the exact name/kind, and
  wraps only the native-returned descriptor with `os.NewFile`.
* `custody_darwin.go`: `nativeOpenAt(dir *os.File, name string, kind openKind)
  (int,error)` calls only literal `syscall.Syscall6(463,...)`. Arguments are held
  directory FD, NUL-terminated basename pointer, closed flags, uint32 mode,0,0.
  `unsafe.Pointer` occurs only in that immediate syscall argument conversion.
  `runtime.KeepAlive` preserves both the name buffer and the retained File.
  Nonzero typed Errno rejects; a non-int32 descriptor return fails closed.
* `custody_linux.go`: the same private signature uses `syscall.Openat`; File
  lifetime is retained with `runtime.KeepAlive` through the call.

The sealer-only direct exception is `syscall.Openat` on Linux and
`syscall.Syscall6`, `syscall.ByteSliceFromString`, `unsafe.Pointer` and
`runtime.KeepAlive` at this narrow Darwin lifetime/ABI boundary. `os.File.Fd`
is extracted only from held, identity-checked directories. This is not a
permission for arbitrary traps, arbitrary descriptors/flags, AT_FDCWD,
linkname, Root private-field extraction, custom assembly, cgo, external Go
modules, /proc-/dev-FD paths or pathname fallback. The verifier/core gets **no
exception** and cannot import seal. Test/build/source collectors remain outside
both operational graphs.

The private enum has only three kinds:

| Kind | Fixed flags | Mode / name set |
| --- | --- | --- |
| Source | O_RDONLY, O_NOFOLLOW, O_NONBLOCK, O_CLOEXEC |0; exact contract RoleTable basename only |
| Created directory | O_RDONLY, O_DIRECTORY, O_NOFOLLOW, O_NONBLOCK, O_CLOEXEC |0; internally generated `root-<64 lowerhex>` opened only after successful exclusive Mkdir and creation identity capture |
| Created file | O_RDWR, O_CREAT, O_EXCL, O_NOFOLLOW, O_NONBLOCK, O_CLOEXEC |0600; exact role basename, `manifest.json` or `bundle.cj2` within the newly created, authenticated directory |

The Linux stdlib wrapper adds its platform O_LARGEFILE flag. These are fixed
filesystem operations, not a configurable syscall framework. ENOSYS/ENOTSUP
becomes E_ARCHITECTURE_FAILURE; other failed opens reject without any fallback.
No role file is read until regular type, nlink1, current owner, exact0600 mode,
approved device/inode/size/mtime-ns/uid/mode/nlink and pre/post-open identity agree.

## Pinned ABI/source evidence

Readonly exact files from the authenticated Go1.24.5 toolchain, SHA256:

| Normalized toolchain source | SHA256 |
| --- | --- |
| `src/syscall/asm_darwin_arm64.s` | `20a0a3d681ae7801810665cb26b34d762cf82fae21e1883c5a24c7d2b2958e16` |
| `src/syscall/syscall_darwin.go` | `130394283452b0c65e77ecdd45284a6387f652b0d9472cfca9f46b338041c33d` |
| `src/syscall/syscall_linux.go` | `5c9203f37a0df83ee8b20a30ec18a4fd60f9301b0fc6d3117ea009c124ae361d` |
| `src/syscall/syscall.go` | `9fef7ad972eae0c33251f87c8f04e12a975bb1a24d26718b3f7ff96c4e20b594` |
| `src/syscall/zerrors_darwin_arm64.go` | `d296cc49298b2853df991bafbc1aa759fca110866af4e4e513e22df8a616ecc1` |
| `src/syscall/zerrors_linux_amd64.go` | `3d5649e43b3243513cd9535793df55880a1bb057bcdda1eda8ec95ba3a2c6b2c` |
| `src/runtime/mfinal.go` | `3d6558c74ccf9c2fb562add1febde82e91d84c05977c194a30b272fa2eb76fdf` |

`asm_darwin_arm64.s:52–75` supplies Syscall6's actual entersyscall, R16 trap,
R0–R5 arguments, SVC0x80, carry/Errno and exitsyscall behavior.
`syscall_darwin.go:20–23` declares the uintptr/Errno interface;
`syscall_linux.go:287–291` supplies Openat's stdlib wrapper. The XNU trap463
constant is the Main-authorized ABI choice, confirmed by actual current-host
regular-file and negative no-follow behavior; these source hashes alone would
not establish host ABI support. The code has no user-supplied trap argument.

The three Root sources and their exact hashes are retained in private
`task-6-platform.json`; the actual per-graph metadata is also retained. These
seven ABI/lifetime sources are a **specific boundary evidence subset**, not a
complete GOROOT/compiler/stdlib/assembly/native closure claim (Task8).

## Custody, data and failure behavior

`OpenApprovedRoot` accepts absolute exact prefixes and independent Main pins,
retains ancestor handles and Root, checks no-follow directory opens, owner and
non-writable ancestry, and revalidates live identity. A private owner pointer
rejects a borrowed struct copy; closed/reused/stale/renamed roots reject. Root
metadata is not the source of its own authority. Trusted root0 ancestors require
Main pins. Same-UID malicious controller/root compromise remains outside the
threat model; bootstrap is not claimed atomic against that excluded actor.

`Seal` freezes value-only approvals/template before destination I/O, validates
exact profile roles/types/count/source bounds, performs bounded double reads
and SHA/complete identity comparison, and invokes the **actual complete**
contract `ValidateDocument`, `ValidateTemplate`, CJ2 and wire APIs. Only bounded
allowlisted member bytes are checked against the four pinned credential patterns.
Source-record SHA remains a separately approved nonsecret record; it is not
silently replaced by the copied-body SHA. Gregorian/signature/provider/paid
semantic admission remains in the separate verifier, not the sealer.

Publication creates a random256-bit root exclusively0700, records its identity
before opening/writing, creates independent O_EXCL0600/nlink1 members, rereads
copies, derives the exact V2 manifest, writes/fsyncs manifest then wire last,
then fsyncs destination and parent directories. Final owned-file identities are
rechecked before success. Once-captured creation identity is distinct from the
post-write observation; it is never double-registered to repair cleanup.

Cleanup removes only identity-matching registered objects via held capabilities.
Privacy admission and cleanup custody are separate: an immediately observed
own creation/permission failure can clean its known inode, but a foreign swap,
unknown object, changed captured identity or lost FD custody quarantines as
E_CLEANUP_CUSTODY. Unknown objects are never recursively removed. A descriptor
release failure also yields quarantine, not an admitted receipt.

Bounded user-pause closeout corrects the two release findings at base
`26f6507b58b4688e673a8b8e746b0ebb496e37cc`: HeldRoot.Close and publication.release
now check each retained File/Root against its captured object identity immediately
before Close, invalidate each operational pointer once, and retain a stable
E_CLEANUP_CUSTODY result on repeated failed release. Known-owned handles still
close normally, including unlinked cleanup objects; uncertain or foreign handles
are never closed. Cleanup propagates its deferred release failure. Bootstrap
failure also checks release rather than silently discarding its error.

The small mutex-protected quarantine retains only uncertain File/Root wrapper
references, not source contents or whole publication scopes. Go1.24.5 installs
finalizers on private inner objects (`src/os/file_unix.go:243` and
`src/os/root_unix.go:55`); dropping the public wrapper without closing is NOT
safe after numeric FD reuse. Strong process-lifetime references prevent those
finalizers; no unsafe Root extraction, finalizer manipulation or new syscall
is used. Each failed scope contributes at most its retained handles, and repeat
release contributes none. A caller that ignores repeated independent custody
failures can accumulate quarantined references; the operational CLI terminates
on the first failure. This is deliberate fail-closed retention, not normal-path
leakage or a general recovery facility. Concurrent hostile descriptor mutation
between identity check and Close remains within the excluded same-UID/root
compromise model, not an atomic-close identity claim.

Actual current-host tests cover all36 fail-once read/open/random/mkdir/write/
fsync stages, including root-open, late manifest/wire/fsync, final directory and
parent fsync. Added real RED→GREEN tests cover own private-mode creation cleanup
and a foreign member swap at the last parent-sync boundary. Original sources
are unchanged; copied members and manifest/wire are private independent inodes.
Double reads detect the tested between-read mutation even with restored mtime;
they are not proof against an excluded actor restoring all metadata and bytes
across every observation.

## Closed controller and content-free receipt

`haiv-seal` reads only a finite Main-supplied CJ2 snapshot from fixed fd4, capped
at65536 bytes; fd0/fd3, argv contents and environment cannot supply authority.
Any arguments reject before file I/O. No current metadata is auto-approved.
Paths occur only in that private trusted bootstrap input, never the emitted
receipt or tracked fixtures. A manually forged controller is not external Main
authentication or operational admission.

Exact control keys: `schema_id=HAI_GO_SEAL_CONTROL_V3`, `parent`, `source`,
`approved`, `template`. Each root has exactly `path,ancestors`; each ancestor
exactly `path,identity`. Each identity has exactly
`device,inode,size,mtime_ns,uid,mode,nlink`. Every field is required and typed.
`mtime_ns` is a canonical signed decimal **string**, because contemporary epoch
nanoseconds exceed CJ2's unsigned integer maximum; parse/format equality and
int64 bounds reject unknown/overflow/nonminimal encodings. Other fields use
CJ2 uint (uid/mode additionally uint32 bounded). Ancestors<=64, paths<=4096 bytes,
approved<=32. Missing/null/unknown/boolean-as-integer fields never fill defaults.

Each approval has exactly
`logical_name,schema_id,identity,source_record_sha256`. Template has exactly
`audit_id,created_at_utc,candidate,package_sha256,authorization_ref,profile`.
Those correspond to the settled APIs and existing closed contract, not a new
wire format or permission to discover sources.

The emitted CJ2 receipt has exactly
`schema_id=HAI_GO_SEAL_RECEIPT_V3,logical_root,status=SEALED,manifest_sha256,
input_digest,wire_sha256,wire_bytes`. It is content-free, no LF, and contains no
physical paths/exception text. Manifest SHA and V2 input-domain digest are exact
canonical hashes; SHA/size of the durable wire is separate. The receipt is a
custody/storage result, **not** verifier authority, native containment or paid
admission. A failed stdout transport yields E_HARNESS/no accepted complete
receipt; it does not reclassify already durable publication as missing input.

The CLI checks both approved-root releases BEFORE its first success-receipt
write, including checking the parent if source bootstrap fails. Root release
failure returns exit3/E_CLEANUP_CUSTODY with no success receipt; already valid
durable publication is left intact. Receipt transport failure remains separately
exit3/E_HARNESS, also without arbitrary deletion. New regressions force actual
owned FD replacement and fstat the foreign FD after release/repeat release/GC,
force cleanup-boundary release errors, check normal owned handle closure, and
exercise actual CLI custody failure with durable files preserved.

## Current synthetic evidence and review scope

All five public fixture profiles actually seal to the independently pinned
literal wire bytes (not an output synthesized without publication). Raw SHA256:

| Profile | Canonical wire SHA256 |
| --- | --- |
| SYNTHETIC | `2b9c1c800a857de624234e8c1f742786d58003e3ecb77e05a0b5fac3157e973e` |
| INCIDENT | `b4f9382630e739b19b9989ce3b4fa2e05928a55679115b66ae46e56daf2c7508` |
| GO_BOUNDARY attempt1 | `f86ce9c0f425b4f536d9feb2e9480145bf9972544443319368a9a690cc56d4b7` |
| GO_BOUNDARY attempt2 | `4cd595041729d72d86ca59b1361dbaa85110fbc8ff6aa1b8b22397b98fe800e8` |
| GO_BOUNDARY attempt3 | `70f1a9c7eed66fc8daf6d689e01f18b778e47d0b395f244c09e2da4455769043` |

Real source open/read interposition identifies the held source root and A/B
operations, with outside/same-basename decoys unread. This is controlled-flow
evidence, never an OS sandbox. Python's general monkeypatch/file-object guard
mechanics are separately classified NOT_APPLICABLE with concrete Go FD/name/
creation replacement assertions, not silently called a Go PhaseGuard.

Source-bound matrix receipts map29 completed Task6 predicates and10 explicit
mechanic replacements, retain all253 original nodes/all4534 source statements,
and leave38 remaining nodes BLOCKED. Native Linux, Task4 technical compatibility,
Task7–10/closure/human/paid gates are not promoted by this mapping.

Whole nested unit/vet, byte85 and semantic1379 differential, collection253,
reference32/metadata5/Task5four/Task6two and actual compiled fd4 controller tests
have run on the current host. Seal library97, seal CLI98 and verifier100 actual
package graphs stay separate: no seal→verify or verify→seal/testfixture edge.
Fresh fixed-SHA review/validation is recorded in the private Task6 report; no
complete closure/repro/native admission or independent source-review PASS is
claimed. No Provider requests, live keys/Core/state, environment scans, ignored
historical V2 or foreign work are part of this evidence.
