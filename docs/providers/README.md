# Provider research notes

These notes come from the parked provider hot-update effort (2026-10-31 to
2026-11-04, branch `feat/magpie-compatibility-corpus`). They are reference
material for adapting individual providers, not a statement of support.

- `readiness/`: one note per entry of the 78-entry source capability inventory
  (`sluice provider capabilities`), compiled from Magpie source and public docs.
- `contracts/`: draft offline protocol notes written for the parked worker
  design. Links to its P3/P5/P6 specs point at the parked branch.

Nothing here was verified against a live account. Recheck the upstream before
relying on a note.

## Shipped docs-only presets

Three catalog presets were added from official pages without a live key:
`ratecloud` (Rate Cloud), `openscale` (OpenScale) and `openkodo` (OpenKodo).
Their setup and limit notes are [ratecloud.md](ratecloud.md),
[openscale.md](openscale.md) and [openkodo.md](openkodo.md). All are marked
`Verified: false` in the catalog until a live request confirms the wire
behavior, including the OpenScale slot-busy path and OpenKodo's streamed
reasoning and plan-error shapes.
