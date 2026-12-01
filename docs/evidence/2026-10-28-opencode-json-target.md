# OpenCode JSON destination selection — local validation

Source: `feat/opencode-config-file`, rebased onto main
`36d738b8690fed83bf5a6c715b854d9b41be96ba` (GUI refresh #19).
Initial implementation and full native scenario run used base `20ea514c`.

## Resulting behavior

- macOS native file chooser selects an existing or new JSON file. The chooser
  does not write it. Returning to the global default is explicit.
- File selection is owned by Rust for the current app session. Checks and
  previews follow it; switching targets invalidates old preview IDs.
- Confirmation displays the complete destination using reversible escapes for
  control/invisible characters and literal backslashes.
- Only the selected version's local-router entry is changed. Existing bytes and
  permissions outside that entry are retained, with a verified private backup
  alongside the selected file. The original global configuration is not edited
  when another destination is selected.
- Existing file/directory identity and concurrent-edit checks remain. New files
  are created exclusively and privately. Non-JSON destinations are rejected.
- Custom file matches are distinguished from proof of OpenCode loading that
  file; no activation edits are made to another configuration or to agents.

## Checks executed

| Check | Result |
| --- | --- |
| Baseline GUI types and suite | PASS, 887 tests |
| Baseline native Rust suite | PASS, 135 tests |
| New file destination / JSON-only regressions before implementation | Expected failures observed |
| Preview destination mismatch regression before correction | Expected failure observed |
| Special filename component/confirmation regressions before correction | Five expected failures observed |
| Final GUI types and complete suite (`bun run check`) | PASS, 973 tests / 48 files after rebase (899 / 44 before it) |
| Final frontend production build (`bun run build`) | PASS |
| Complete native Rust suite (`cargo test --locked --offline`) | PASS, 141 tests |
| Native clippy (`-- -D warnings`, debug configuration) | PASS |
| Release configuration (`cargo check --release --locked --offline`) | PASS, with existing unused-import/Fixture-field warnings in unchanged `autostart.rs` |
| Changed Rust files' formatting and `git diff --check` | PASS |
| Independent read-only review and path-display fix re-review | No remaining actionable findings |

The release check's generated removal of `c4_probe.toml` was restored exactly
from HEAD; it is not part of the feature diff.

## Limits

Native AppKit sheet interaction was exercised with CUA in an owned C4 trial:
`c3-runtime.c4_trial_721719604f92498eaa0567b1296d7762`. The exact built GUI was
wrapped in private App bundle metadata for window discovery; source, native path
precheck, process ownership and Seatbelt fake-upstream isolation stayed intact.
The initial raw-binary run could not be bound by CUA and was stopped cleanly.

Passed scenarios: chooser cancel; new name receives `.json`; choosing alone and
cancelling preview create no file; v2 new-file confirmation writes only the
selected destination with mode 0600; selecting existing JSON (including the
system Replace prompt) does not write; an edit after preview refuses publication
without backup/overwrite; fresh preview writes successfully with an exact 0600
backup, preserving original bytes/agent/unrelated fields; restoring default
only switches destination; v1 default preview can be cancelled. Base-file bytes
remained identical throughout. Custom-file status explicitly leaves OpenCode
loading unconfirmed. The trial stopped with children dead, ports free and its
owned runtime removed.

Screenshots and independent file-hash/mode proof are retained locally under
`diagnostics/native-json-20ee4e8032/` in the workspace, outside source control.
Full offline C4 tool tests pass (58 tests). An initial run lacked the historical
C8 output directory, now fixed by a per-test private fixture; sandboxed process
checks and a run while the manual trial occupied its ports were not passes.
The final unsandboxed run after trial cleanup passes.

No actual user OpenCode configuration was changed, no real provider was called,
and no app was installed or release published during this validation. The selection is
not persisted across app restarts. Existing-file publication retains the prior
final-check-plus-rename behavior, not an atomic compare-and-swap against arbitrary
external editors.

## Mainline integration recheck

After rebasing onto GUI refresh #19, the only textual conflict (display helper
imports) retains both changes. Independent static re-review found no actionable
issues. Full GUI types/suite pass with 973 tests / 48 files; production frontend
and native GUI build pass. Native run `c3-runtime.c4_trial_f4b8f7214a4f4777a1045967b83be5c2`
reverified the updated shell, v2 choice, native path selection, full-path
confirmation and successful 0600 file-reference JSON write with the global base
unchanged. Chooser/preview still created no file before confirmation. Screenshot,
hash proof and clean-stop receipt are retained beside the first run's evidence.
