# Manual OpenCode workflow verification

Date: 2026-10-10, Australia/Sydney. User confirmed the revised design/plan;
Native implementation uses `feature/manual-opencode-tests`, based on main
`3fa18f82740ad1da3410a93b282d4f2f6d30b457`. Production Go/TUI and the delivered
macOS archive are unchanged. No merge, push, installation or real model call.

- Full Python offline suite: **49 passed**, including approval consumption,
  dotenv/parser bounds, hard concurrent budget, prerequisite changes and latest
  failures, secret-free reports, process custody, and the review regressions.
- Actual OpenCode CLI **1.18.35** + packaged Core + independent stdlib loopback
  API: **17 passed** (eight A/B basic cases, then three advanced cases for each
  of observed-hit, observed-miss, unknown usage). Every wire model/low assertion,
  stage assertion, route/usage observation and cleanup result passed.
- CLI ran with fresh HOME/XDG/config/DB, no provider keys, and macOS loopback-only
  network sandbox. The denial probe verified a non-loopback socket is rejected.
- Tests never read real `.env`, auth/config/cache or use real provider APIs.
  Synthetic results cannot satisfy the public live prerequisite index.
- Python compilation and `git diff --check`: PASS. Focused unchanged Go baseline
  (session binding, tool-continuation switch, cache normalization): PASS. No full
  Go/TUI or race rerun, because production sources are unchanged.

The first candidate review at `374104a` found four Important issues, no Critical
or Minor findings. Each was reproduced before its fix: final-stage failure could
reuse an earlier marker, missing cache blocked a healthy stream, malformed JSON
could silently stop a reader, and incomplete Core checks allowed another stage.
The final suite now requires every stage to pass, validates Core model/endpoint/
session/readiness before advancing, handles malformed roots as explicit failures,
and treats cached usage separately. An additional delayed-response regression
proved the hidden five-second timeout wrong (502); the gateway now uses the
approved remaining deadline (200), retaining its socket for cancellation.

Integration failures before GREEN are retained as history: archive prefix parsing,
version query with nonexistent HOME, sandbox address syntax, and fixture paths
relative to `/` in a non-Git OpenCode project. No provider fallback or dependency
installation was used to repair them. Exact read permissions cover only the
single synthetic fixture file in the CLI's path forms.

Execution decisions: the desktop worktree tool could not resolve the non-Git
outer cwd, so the branch uses a manual sibling worktree in the authorized workspace
and is not app-managed. Existing installed dependencies and package were reused;
missing offline assets would have blocked qualification rather than installed.

The reviewer declined to judge real-provider compatibility, billing and account
credentials; these remain **NOT_RUN** and require per-run human confirmation.
Fresh synthetic native qualification was rerun after the fixes. This is bounded
workflow evidence, not vendor availability or monetary-cost assurance.

See [machine-readable evidence](2026-10-10-offline-validation.json) and
[operator instructions](../../live-opencode-tests.md).
