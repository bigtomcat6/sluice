# GUI Workspace Implementation Plan

> Execute in this session against the user's approved design. User explicitly requested implementation; no additional design approval is needed. Preserve unrelated local workflow edits. The user subsequently authorized creating a PR and squash merging it.

**Goal:** Apply the approved workspace design to the production GUI using existing real operations.

**Architecture:** Preserve the existing transport, stores, pipeline and live routing components. Add a dedicated application page, display preferences, and shared theme; reshape library pages around current configuration data.

**Tech Stack:** Existing Vue 3, TypeScript, Tauri, Vitest. No new runtime dependencies.

**Spec:** `docs/superpowers/specs/2026-10-23-gui-workspace-design.md`

## Global constraints

- Preserve pipeline logic and all safety/interlock behavior.
- No simulated records, connections, prices or success actions in production.
- Keep existing IPC schemas, credential masking, revision checks and confirmation boundaries.
- Preserve unrelated user changes; commit only the approved GUI scope.

## Review focus

- Offline/stale state must not advertise usable credentials or permit writes.
- Provider/model removal or external updates must not leave a stale detail selection.
- Filtering must not report retained history as complete or unknown values as zero.
- Appearance storage failure must not prevent startup or write native settings.
- Application preparation must never write until explicit confirmation.

## Tasks

- [x] Add failing component tests for library filtering, real application preview and appearance persistence.
- [x] Add `composables/useAppearance.ts`, `pages/Applications.vue`; wire them in `App.vue` without replacing connection/store ownership.
- [x] Redesign `Providers.vue`, `Models.vue`, `Requests.vue`, `Services.vue`, `Settings.vue`; preserve existing mutation handlers.
- [x] Extract shared CSS to `workspace.css`; map pipeline colors only, retain pipeline components and composables unchanged.
- [x] Run `bun run check` and `bun run build` in `apps/gui`; update only navigation assertions that intentionally changed.
- [x] Inspect actual Vue pages using isolated fixtures, review diff for demo content and changes to protected pipeline behavior, record verification bounds.

## Verification — 2026-10-23

- `apps/gui`: `bun run check` passed (34 files, 769 tests); `bun run build` passed.
- Added seven behavior tests for service/model filtering, stale state, request filters, OpenCode preview/confirmation, appearance persistence and unavailable storage.
- Existing C3–C8 workflows still execute against the mounted production App. Navigation selectors now use stable page identifiers; provider workflows explicitly select the service before editing. Snapshot timing checks read the relocated diagnostic summary. No interlock or confirmation assertion was removed.
- Reviewed production Vue components in the in-app browser using `tests/workspace-preview.html`: pipeline, live routing, AI services, model search, application preview, activity filtering, settings/dark appearance and service status. Provider edit and OpenCode preview modals retain the existing modal boundary.
- Checked a 600×800 viewport; fixed extra navigation-row stretching. Model page width equals viewport width. Returned the browser to its default viewport.
- Pipeline components, `Routes.vue`, `route-pipeline.css`, `useRouteDraft.ts`, and `LiveRouting.vue` have no changes. Shared theme maps existing color tokens only.
- The browser harness is isolated under `tests/`, uses fixture transports, rejects writes, and is not imported or emitted by the production build. Native REST/IPC implementations and production startup remain in use by the actual application.
- Bounds: browser screenshots use isolated fixtures; native application installation and real OpenCode file writes were not performed. This is frontend regression/build evidence, not renewed native OS acceptance.
- Existing workflow comments and untracked user skill files were preserved. No commit or push.

## Subsequent approved pipeline refinements and delivery

- Preserve each main pill's position and size while opening a selector. Put search above the pill, alternatives below (or above when viewport space requires), and wrap them in one neutral selection surface.
- Exclude the selected model/target by ID from alternatives and search. Use matching pill styling, wrap long alternative names and expose complete details. Hide the visible live-target badge pending a later status design decision.
- Use a gray rounded dashed outline around the complete editing area: review controls, model and target, search and expanded alternatives. The outline follows list bounds without resizing or moving main pills.
- Animate only the spotlight aperture between the editing group and open selector; support reduced motion, interruption, resize, scroll and cleanup.
- Include the approved raster application icon and macOS icon exports.
- Native arm64 app was rebuilt and installed. Native checks confirmed Core reconnect, whole-area outline, target list appearance, and preservation of the user's pre-existing stash without applying its changes.
- Browser fixture checks confirmed identical coordinates and dimensions for all six main pills before and after selection opens. Native screenshots and prior application backups remain local under the outer workspace's dist directory.
- The earlier verification section records the initial workspace milestone; later pipeline changes are covered by the final PR validation results.

## Final PR validation

- GUI TypeScript check passed.
- All 35 GUI test files passed: 776/776 tests, with `--maxWorkers=1 --testTimeout=20000`. The extended timeout accommodates delayed probe cases without changing their assertions.
- `bun run build` passed for the final frontend sources.
- `git diff --cached --check` passed.
- GitHub Actions was disabled at repository level when checked; local validation is not GitHub CI evidence.
