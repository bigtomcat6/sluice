# UNIX_HOSTILE_TMPDIR_HARDENING — deferred task record

Status: **DEFERRED — NOT FIXED.** This is a known, scoped residual, not a closed
vulnerability. D24 does not change it, and nothing here may be read as a fix.

## Scope

On Unix, `platform.NewPreflightWorkspace`
(`internal/platform/preflight_unix.go`) copies SQLite preflight bytes into
`os.MkdirTemp("", "router-preflight-")`, i.e. under `os.TempDir()`. It is
intended for and works with the two supported cases:

- a private per-user temp directory (owned by the user, not writable by others), or
- normal trusted-owner sticky system temp (e.g. `/tmp`, mode `1777`, owned by root).

It does **not** defend against a hostile custom `TMPDIR` / `TMP` / `TEMP` whose
ancestor path is attacker-replaceable or writable (symlink, rename or hardlink
substitution of an ancestor). This is stated in `docs/quickstart.md` §1 and in
the source comment.

## Source / provenance

- `internal/platform/preflight_unix.go` — comment: "Hostile custom TMPDIR
  ancestor/path hardening is deferred; Windows uses a separate handle-bound
  implementation."
- `docs/quickstart.md` §1 — committed at `555d3c4` ("docs: state Unix preflight
  temp boundary").
- D24 plan global constraint: keep the explicit Unix residual and preserve
  `CGO_ENABLED=0`; do not write a deferred boundary as fixed.
- The Windows equivalent (`internal/platform/preflight_windows.go`) already pins
  each ancestor with no-share-delete handles and rejects reparse points, unknown
  ACE forms and dangerous grants. That behavior must **not** be relaxed.

## Required before any "hardened" claim

- A bounded design/change that makes Unix preflight ancestry safe against a
  hostile custom temp root, without changing `CGO_ENABLED=0`, the supported
  normal per-user / sticky system temp behavior, or the Windows controls.
- RED → minimal fix → GREEN tests on the supported native Unix toolchain.
- Independent review.
- If it touches product/test/build inputs, it forces a new candidate C, fresh
  verification and a new package matrix (D24 R5).

## Explicit non-goals for D24

- Do not fix the Unix residual in D24.
- Do not weaken the Windows ancestor/reparse/DACL rules "for tests".
- Do not reclassify this as a Windows issue or as resolved.

## Tracking

- Applies to: Unix (darwin/linux) preflight temp handling.
- Not a release blocker by itself while documented as deferred and never claimed
  fixed.
- Owner: the remediation round after D24.
