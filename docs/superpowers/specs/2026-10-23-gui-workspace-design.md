# GUI workspace redesign

Approved by the user through the interactive workspace design and the explicit instruction to implement it on 2026-10-23.

## Outcome

A warm, restrained desktop workspace for people who use AI tools without understanding API/configuration details. Keep the existing route pipeline and live routing visualization, including all editing, selection, thinking, stash, apply, focus, overlays, and confirmation behavior.

## Integration

- Reuse `useConnection`, `useConfiguration`, `useRouteDraft`, `useCore`, and `useServices`. No demo data or simulated actions in product code.
- Keep internal page identifiers, add an application-connection page. Display simpler navigation labels and a compact connection header. Technical diagnostics and lifecycle controls remain available through a disclosure and service status.
- AI services: selectable real provider list/details, credential availability from the snapshot, existing create/edit/delete form and revision checks. Never equate locally readable credentials with verified upstream health.
- Models: real configured models, search/provider filter, existing editing and deletion reference guards.
- Application connection: actual OpenCode inspection, explicit preview then confirmed write via existing IPC, manual-fragment fallback. Never write during navigation or checking.
- Usage: retained requests with search/status filters, details and actual UTC usage. Preserve truncation and unknown-versus-zero semantics. Keep live routing separately accessible.
- Settings: appearance and density persist as local UI preferences, distinct from native four-field Core settings. Preserve autostart, path locks, diagnostic inspection and logs.
- Theme tokens style both new pages and existing pipeline. Preserve main pill geometry and existing operations. Subsequent approved selector and spotlight changes are described below.

## Verification

Exercise real component-to-transport boundaries in existing tests, plus tests for new search/filter, preference persistence and application-page wiring. Run GUI typecheck, all GUI tests and production build. Inspect the production frontend visually with an isolated browser fixture; fixture evidence is not native runtime acceptance. Never modify the user's live credentials/configuration to test the design.

## Approved selector refinement

Keep main cards at their original positions and sizes. Search, current card and alternatives form one visual list; alternatives exclude the current selection by ID and support wrapped text and full details. A rounded gray dashed outline encloses the entire editing area, including review controls and any expanded selector. The spotlight opening moves from the group to the open selector, with reduced-motion support. Existing stash, apply, keyboard navigation, thinking and detail operations remain available. Visible live-target wording is temporarily hidden.
