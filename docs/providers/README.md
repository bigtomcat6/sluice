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

Two catalog presets were added from official pages without a live key:
`ratecloud` (Rate Cloud) and `openscale` (OpenScale). Their setup and limit
notes are [ratecloud.md](ratecloud.md) and [openscale.md](openscale.md). Both
are marked `Verified: false` in the catalog until a live request confirms the
wire behavior, including the OpenScale slot-busy path.
