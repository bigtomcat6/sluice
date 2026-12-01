# OpenCode JSONC configuration — final implementation evidence

Date: 2026-10-31. Branch: `feat/opencode-jsonc-config` at HEAD
`f962fdba3332ded8abb820a16e18f43614e15001`. Worktree:
`$HOME/Git/How/How/ModelRouter/model-router-opencode-jsonc-config`.
The working-tree feature delta remains uncommitted (42 `git status --porcelain`
entries at final validation; this documentation update is the only later
product-tree change). No commit, installation, release or runtime acceptance is
claimed.

Status: PASS on the applicable required automated checks (offline build, unit,
lint and format). Real runtime, native GUI and qualification acceptance remain
NOT_RUN as listed below.

This record covers the dated Task 7 regression/documentation stage and the final
corrective wave for three review findings plus required default clippy. The
corrective native sources were independently validated; earlier results are kept
as dated history, not rewritten. This update changes no source, test, manifest,
spec, plan or historical evidence. It does not replace the historical Task 1
qualification records.

## Source identity

The four native files changed by the final corrective wave match
`final-fix-report.md` and `final-fix-review-report.md`:

- `apps/gui/src-tauri/src/opencode.rs`
  `758a2d065e94a15b2542b988c162bd1c726d80aac2ac668ee7f7192adaf4d759`
- `apps/gui/src-tauri/src/opencode/document.rs`
  `6b5694dcef70789427da3450fbd38478d1be1ae05e7be550f8cea742ea321b02`
- `apps/gui/src-tauri/src/opencode/editor.rs`
  `869670ef04b1ae9d3c035f266f6f8fd8ab8695f5c954095c035639ec98857d9e`
- `apps/gui/src-tauri/src/opencode/undo.rs`
  `c1edcb67c4f9ec54d8305aef6455ce45d1bd1546e239e72e3e6b893d51b4ffd2`

The final tester hashed 305 product/manifest paths before and after validation:
305/305 identical. Its 36-file snapshot comparison found 32 SAME and 4 DIFF;
the four differences are exactly the native files above. GUI TypeScript/Vue
sources, tests, capabilities, `build.rs`, `Cargo.toml`/`Cargo.lock` and the docs
below were byte-identical to the independently tested state. The earlier Task 7
`editor.rs` hash
`46f1cfe189d7c9a0a21fd4b2549a6df6e3c18008bdd2d85edd131180963e43cb` and its
focused 62-test result describe that dated stage only, not the current source.

Current supporting docs are unchanged:

- `docs/opencode.md`: `77356f45258a48fee18eafdeece1529181920dde40163f8b035143e1d645bc11`.
- `README.md`: `46a3d1132a12d3d8b992156b8ed42327932c2b0fb550df89e06ff58a031f98d3`.
- `apps/gui/README.md`: `d59820ebab95e3cde99958568d1283b7177751b0659649416ba38e64e4ca84e1`.

The final corrective wave changed only the four native files; no Go, control API,
TUI, package manifest, dependency, migration or lockfile change. The working tree
remains uncommitted.

## Dated Task 7 scenario

The strengthened `opencode::editor::tests::round_trip_edit_write_readback_undo`
uses a real temporary filesystem and real parser/editor/journal paths. It selects
a mixed-case `opencode.JsOnC` path, edits a root and an explicit primary-Agent
model, previews without a private sentinel, saves only the selected file, and
preserves the V1 agent map, provider/secret bytes, subagent, other primary Agent,
comments and unknown bytes. It verifies the `0600` byte-for-byte backup and
private `0700`/`0600` journal bytes, then performs drift-checked field undo while
preserving an unrelated later field; no backup is created for the default file.
This passed in the dated 62-test focused run. The added coverage asserts existing
correct behavior; no behavioral RED is claimed for it.

## Corrective wave and review

The final review findings were addressed in the four native files, with no Go,
API, catalog or GUI source change:

- Legacy writer ACLs: reads and writes now reject inherited ACLs on the bound
  directory/target FDs and on newly created backup/temp FDs before sensitive I/O.
  Existing no-follow, ownership, mode, byte/stamp, backup and exclusive-publish
  checks remain.
- Legacy whole-provider replacement: `editor::merge_provider` now applies only
  approved generated leaves within the selected namespace (V1 `provider` or V2
  `providers`). Unknown provider/root members, custom headers, extra models and
  variants, comments and provider `name` are preserved; wrong-typed or ambiguous
  shapes fail closed.
- Inactive disk route: route declarations and context/output limits are compared
  with the authenticated live snapshot before and after the await; inactive or
  changed candidates reject.
- Default clippy: genuinely test-only `document.rs::Node::member_entry`,
  `undo.rs::Faults` and `undo::prepare_journal` are `#[cfg(test)]`; no allowances.

The scoped review accepted the per-field preservation and generated-value
provenance behavior, found all four items addressed, and reported no new material
issue. Its focused 65/65 result and temporary-reversion RED logs are implementer
evidence, not an additional independent PASS.

## Final required checks

GUI, working directory `apps/gui`:

```sh
bun run check
bun run build
```

- `bun run check`: **PASS**, rc 0, fresh in the initial independent tester's run:
  vue-tsc clean; **70 test files, 1265 tests, 0 failed**.
- `bun run build`: **PASS**, rc 0, same initial independent run: **180 modules**;
  only the pre-existing >500 kB main-chunk warning (525.66 kB).

The final tester's 36-file comparison after the four native corrections was
32 SAME / 4 DIFF, with the four differences exactly those native files. GUI
sources were therefore byte-identical, and the GUI results above are explicitly
carried forward, **not rerun** in the final native run.

Rust, working directory `apps/gui/src-tauri`:

```sh
cargo test --offline --locked
cargo clippy --offline --locked -- -D warnings
cargo fmt --check
```

- `cargo test --offline --locked`: **PASS**, rc 0: **220 passed, 0 failed,
  0 ignored, 0 filtered out** in 30.19 s (217 prior + 3 new regressions). The
  test compile reused a matching Cargo fingerprint; the 220 tests themselves
  were executed.
- `cargo clippy --offline --locked -- -D warnings`: **PASS**, rc 0, no `--tests`
  and no allowances. This was a normal Cargo fingerprint cache hit (2.63 s) on
  sources matching the reported hashes; no clean-target lint execution is claimed.
- `cargo fmt --check`: **PASS**, rc 0, empty output.

Repository root:

```sh
git diff --check
```

- **PASS**, rc 0. A 305-file changed-product whitespace scan found 0 findings.
- Changed-document link/path check: **PASS**, 4 local links, 0 missing, from the
  initial independent tester's run on docs unchanged by the native correction.

## Historical records (dated, superseded)

- Task 7 focused
  `cargo test --offline --locked opencode -- --test-threads=1`: **PASS**,
  62 passed, 155 filtered, at the pre-fix stage.
- Initial independent final-validation run (`final-independent-test-report.md`):
  GUI 70 files/1265 tests and build PASS; full native `cargo test` **217/217
  PASS**; required default `cargo clippy --offline --locked -- -D warnings`
  **FAIL**, rc 101, with three introduced default-bin dead-code items
  (`document.rs::member_entry`, `undo.rs::Faults`, `undo.rs::prepare_journal`).
  Those items were then put behind `#[cfg(test)]`, resolving the failure; it is
  retained here as history, not erased.
- Historical strict `cargo clippy --tests` run: **FAIL**, rc 101, with two
  unchanged baseline lints (`src/core/bootstrap.rs:255`
  `suspicious_open_options`, `src/privacy_probe.rs:1712` `unused_io_amount`).
  It is distinct from the required default invocation; not rerun or fixed in
  this scope.

## Status

| Item | Result |
| --- | --- |
| Final GUI typecheck + Vitest (70 files, 1265 tests) | PASS — carried forward on byte-identical GUI sources; not rerun |
| Final GUI production build (180 modules) | PASS — same carry-forward; existing chunk warning |
| Final full native `cargo test` (220/220) | PASS |
| Final default `cargo clippy ... -D warnings` | PASS — matching fingerprint; no clean-target claim |
| Final `cargo fmt --check` | PASS |
| `git diff --check` / whitespace / changed-doc links | PASS |
| Real six OpenCode V2 qualification cases | NOT_RUN |
| Real OpenCode runtime load, model selection and auth | NOT_RUN |
| Live Core route sync | NOT_RUN |
| Physical Cocoa picker / Tauri AppHandle / native GUI | NOT_RUN |
| Reboot/boot-time observation | SKIP (explicitly skipped by the user) |
| Installation, commit, release, signing/notarization or user acceptance | NOT_RUN |

## Records

Results above are summarized from `final-fix-report.md`,
`final-fix-review-report.md`, `final-fix-independent-test-report.md` and the
initial `final-independent-test-report.md` under
`.superpowers/sdd/2026-10-30-opencode-jsonc-config/`. Logs and hashes are under a
private `0700` base with `0600` files; the public results above do not depend on
access to those private paths.

## Limitations

- The GUI 1265-test/build result is carried forward from the initial independent
  tester's run on byte-identical GUI sources; it was not executed in the final
  native run.
- Cargo test compilation and clippy used matching fingerprints. The 220 tests were
  executed; no clean-target lint execution is claimed.
- Tests use synthetic fixtures and real filesystem/parser/journal code, but not a
  real Cocoa `NSOpenPanel`/`NSSavePanel`, a Tauri `AppHandle` IPC invocation, a
  native GUI launch, or a running OpenCode process.
- They do not prove OpenCode reloads the selected file, applies a same-session
  model selection, resolves OAuth/auth storage, or makes a target provider
  available. No same-session model-precedence guarantee is claimed.
- The check-to-rename interval remains a residual external-editor race, not an
  absolute CAS. The backup contains the approved original bytes, not edits made
  after the final check.
- Project/discovered/managed configuration precedence and real OpenCode
  availability remain unverified. The editor writes only an explicitly selected
  file.
- Real six-case V2 qualification, live Core route sync, physical native picker,
  AppHandle/native GUI, auth, installation, commit, release, signing/notarization
  and user acceptance remain NOT_RUN; reboot remains SKIP. This document does not
  promote them.
- No old qualification/recovery tooling, foreign-process inspection or cleanup
  was performed for this record.
