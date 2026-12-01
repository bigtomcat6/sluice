# Target-group browser repro — 2026-10-26

The run below is the historical `d9a4812` evidence. The corrected-source rerun on
`56fdc1f6c452d382d0e3feef89a8ab35ae38604c` is recorded at the end of this note.

The retained script and its raw outputs live in the ignored task evidence
directory:

- Script: `.superpowers/sdd/2026-10-26-target-groups-rule-routing/task-9-evidence/target-group-browser.mjs`
  (SHA-256 `83d1171dc545fa7052820e106bd0fa243d07cda89e4e39f0e5b8adaabc93f71a`)
- Raw JSON: `.superpowers/sdd/2026-10-26-target-groups-rule-routing/task-9-evidence/browser-matrix.json`
  (SHA-256 `f88b7833547bbc92e269cc3dc199d9bb1832b59257b3aaf163da6f8dfe8219bc`)
- Screenshots: `shared-*.png`, `failure-*.png`, `failure-preview-*.png` in the
  same directory.

The script mounts only `apps/gui/tests/workspace-preview.html` through the owned
Vite fixture server. It uses fake control/core transports and never reads user
settings, a real Core, credentials, or a provider.

## Exact invocation actually executed

The local Playwright package was copied from the local Bun cache to
`/tmp/mr-pw2/node_modules` (version 1.64.0) so the retained script could import
it without adding a repository dependency. The Vite server was started first in
`apps/gui` with `bun run dev` (127.0.0.1:14210).

```sh
cd /tmp/mr-pw2 && \
PLAYWRIGHT_MODULE=/tmp/mr-pw2/node_modules/playwright/index.mjs \
OUT_DIR=$HOME/Git/How/How/ModelRouter/model-router-target-groups/.superpowers/sdd/2026-10-26-target-groups-rule-routing/task-9-evidence \
node $HOME/Git/How/How/ModelRouter/model-router-target-groups/.superpowers/sdd/2026-10-26-target-groups-rule-routing/task-9-evidence/target-group-browser.mjs
```

The script launches `/Applications/Google Chrome.app/Contents/MacOS/Google Chrome`
headless by default. Both the Vite server and browser were stopped after the
run.

## Observed results

| Viewport | Scheme | Shared references | Impact heading | Failure state | Actual/desired mismatch | Preview calls | Preview status | Preview error | Shared overflow | Failure overflow | Page/console errors |
| --- | --- | --- | --- | --- | --- | ---: | ---: | --- | --- | --- | --- |
| 1024×900 | dark | deepseek, review | yes | error | yes | 1 | 503 | yes | no | no | 0 |
| 736×900 | light | deepseek, review | yes | error | yes | 1 | 503 | yes | no | no | 0 |
| 375×812 | light | deepseek, review | yes | error | yes | 1 | 503 | yes | no | no | 0 |
| 320×800 | light | deepseek, review | yes | error | yes | 1 | 503 | yes | no | no | 0 |

The fixture's shared document has route IDs `deepseek` and `review`; `build` is
not present (`references.build == false`). Each failure page had exactly one
preview interaction after filling the date/time fields, the fixture returned
503, the editor rendered the preview failure text, and no page/console error
was reported. `scrollWidth == innerWidth` on both the shared and failure pages at
every viewport.

This is browser simulation evidence, not native WKWebView, physical keyboard/IME,
OS reduced-motion or installed-application acceptance.

## Corrected-source rerun (2026-10-27)

The same retained script and fake fixtures were rerun on the exact product commit
`56fdc1f6c452d382d0e3feef89a8ab35ae38604c` after the five final-review fixes.
The deterministic output again has SHA-256
`f88b7833547bbc92e269cc3dc199d9bb1832b59257b3aaf163da6f8dfe8219bc`, but the new
run's local evidence is
`final-verification-corrected-browser-evidence/browser-matrix.json` with logs
`12-browser-vite.log` and `13-browser-repro.log`. A supplemental cross-midnight
layout probe at 1024×900, 375×812 and 320×800 produced
`cross-midnight-layout.json` (SHA-256
`bc4e2954294a424cabef1d59f065e64c96d09ed869ea9585a94d9c94b772515a`): the
same-local-date note/summary, no `次日`, no horizontal overflow and no page or
console errors. The setup/selector harness failures and the corrected run are
disclosed in
[`2026-10-26-validation.md`](2026-10-26-validation.md). This remains browser
simulation, not native WKWebView, physical keyboard/IME, OS reduced-motion or
installed-application acceptance.
