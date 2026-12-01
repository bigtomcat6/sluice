# Configured endpoints: migration and recovery boundary

Task15 exercises synthetic installations only. It does not authorize a live
upgrade, restore, provider probe, release, or installation into a user's state.

## What the upgrade preserves

The new binary opens fresh, authored 001, or authored 002 databases and advances
them to 003. Migrations 001/002 are not changed. The 003 change appends nullable
identity columns; it does not infer Endpoint/Offering IDs from legacy target,
model, or session keys. Historical row values, old physical columns, migration
checksums/timestamps, and retained registry provenance remain unchanged.

Store-level comparisons run **before interrupted-request recovery**. Recovery
may legitimately change an inflight request to interrupted; that is not an
identity backfill or an upstream replay.

Fresh V2 has five empty legacy-shadow tables and no bootstrap marker. This is
`not_imported`, not corruption. Reopening V2 neither seeds legacy rows nor
persists the current configured graph. Switching to V1 seeds the original
2/2/1/2/1 graph only if all five tables are empty. An existing completed import
is retained exactly, including its private source fingerprint and timestamps.
V1 drift never overwrites it; V2 reports `not_applicable` with a null comparison
time, not a guessed match.

Changing V1/V2 mode is not a reset or a database downgrade. The same raw session
ID has separate identities in the two modes. Returning to unchanged V2 finds
its original frozen binding, while removed/changed declarations remain request
conflicts rather than a reason to rewrite history.

## Failure phases are different

- Malformed schema, checksum, partial configured identity, or a mismatched
  canonical JSON/fingerprint is rejected by the store's read-only preflight.
  The source DB and sidecar hashes remain unchanged.
- Migration 003 SQL/ledger/surface errors and cancellation at commit roll back
  that migration to the original 002 surface, rows, and ledger. Failed migration
  does not activate WAL early. This is a per-migration transaction, not an
  automatic undo of earlier successful migrations.
- Retained-shadow marker/domain/reference errors are rejected after successful
  store open but before recovery and either listener. SQLite may change journal
  headers during that successful open. Task15 checks all historical physical
  table values/ledger and no auto-repair, rather than claiming byte equality
  across this later semantic-validation phase. A broken foreign key is rejected
  earlier by the schema/integrity guard.
- Start/rebind identity and request writes remain one transaction. The owning
  tests inject real request INSERT/CHECK faults and use controlled times for
  expiry; no 24-hour sleep is used.

## Old binary and explicit restoration

The preserved T0 binary is from source
`d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`, SHA-256
`d4300150f2e074b1319d8d6468353abc75461d57fcfca421669745cfd80ca8fc`.
It supports schema 002, not 003. Its actual `serve` on 003 exits **3** with
`store_schema_too_new`, opens no listener, and leaves DB/sidecar hashes unchanged.
Exit 3 is the expected successful denial oracle; the enclosing Go test exits 0.
The binary is consumed unchanged, not rebuilt from today's sources.

Restoration is a separately authorized operator action:

1. Before upgrading, fully stop the owning Core and obtain a consistent private
   copy of the original DB, any required sidecars, configuration, and associated
   installation state. Preserve that installation's data/control tokens and
   session HMAC key; do not substitute another installation's keys. Keep
   referenced credential files private and consistent with their configuration.
2. Preserve the upgraded installation separately; do not restore over a running
   Core. Confirm the exact binary and backup version before proceeding.
3. Restore the **original** backup into an explicitly selected private state
   directory and use a corresponding explicit configuration path. Maintain
   private permissions and canonical path semantics. Verify startup, auth,
   original records, and reopen before adopting the restored installation.
4. Accept that records created after the backup are absent. Restoration cannot
   recover those newer requests from the older database.

Task15 proves this with an original 002 produced by the actual old binary, a
fully stopped independent copy including its own secrets/state, an upgrade of
that original to 003, one new local synthetic request, and two old-binary
serve/reopen cycles of the copied 002. The restored copy contains zero of those
post-backup requests; the upgraded original retains the one new request.
No ledger guessing, table deletion, down migration, or automatic restore exists.

## Reproduce the offline checks

From this worktree, source the approved scope's `tools/env.sh`, then run:

```sh
go test ./internal/store ./tests/integration \
  -run '^TestConfigured(Upgrade|OldBinary|ModeSwitch|PartialIdentity)' -count=1
```

Missing or mismatched `OLD_ROUTER` fails the drill with a NOT_RUN prerequisite
diagnostic; it is not silently skipped. The private Task15 receipt runner also
runs owning Go, CGO0, race, root Go, verify-fast/Bun, root TypeScript, vet, and
permission oracles, recording actual argv/exit/log hashes in a new scope folder.

Native API1 artifact validation remains Task16 work. Paid/live providers, real
user data, native Windows/PowerShell runtime, and release validation are not
claimed. The baseline 0500 directory-permission oracle skips on this host;
traversal-denial coverage is a distinct positive test, not a replacement PASS.
