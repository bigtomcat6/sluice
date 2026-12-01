# Model-compatible Routing Implementation Plan

> **For agentic workers:** Execute inline in this chat using executing-plans and
> TDD. Do not commit, install, publish or touch live state. User supplied the
> implementation scope and requested end-to-end execution.

**Goal:** Replace route provider allow-lists with saved-model compatibility.
**Architecture:** Version-4 private config drops membership authority; immutable
graph compilation derives compatible upstreams; groups and failover retain their
own independent policies. Existing session TTL and ownership guards remain.
**Tech Stack:** Existing Go, Vue/TypeScript, Rust transport and locked tools.
**Spec:** ../specs/2026-10-31-model-compatible-routing-design.md

## Global Constraints

- Offline fixtures and synthetic credentials; no live-state changes or replay.
- Preserve revision/epoch/CAS guards and request/attempt freezing.
- Keep failover explicit with existing maximum two attempts and error whitelist.
- No new dependencies, database migration, or frozen-TUI modifications.

## Review Focus

- Old sparse lists must not reappear as authority in any selection path.
- Old-model continuations must not dispatch incompatible current-model backups.
- Removing providers/models must still invalidate durable pairs safely.
- Disabled failover and model edits must have coherent validation.
- Legacy client fields and drafts must not recreate or silently enforce lists.

## Tasks

1. [x] Add failing config/compiler tests; implement version-4 reads/writes,
   compatibility-derived upstreams and group/current-model failover validation.
   Owners: credentials/router*, app/router_view.go, configured/{routing_graph,
   target_groups,failover}. Run owning Go packages.
2. [x] Add failing session/dispatcher tests; remove selection membership guards,
   retain valid durable pairs, filter backups by actual frozen model. Owners:
   session/{configuration,target_group_selection,router,failover}. Run session,
   app and integration packages including race-sensitive regressions.
3. [x] Add failing GUI and control contract tests; remove editable route lists,
   make choices model-compatible, omit legacy fields on PUT, update OpenAPI and
   generated consumer schema. Owners: control/configuration, app config GET,
   GUI config-client, routepure, RouteRow, useRouteDraft, targetgroups/draft,
   FailoverEditor. Run GUI check/build and native contract checks as applicable.
4. [x] Add end-to-end regression from sparse legacy config through upgrade,
   selection, group, failover, continuation and provider removal. Update current
   README/API/GUI docs. Run verify fast/integration/race/platform and GUI gates;
   review full diff for stale membership checks and unrelated changes.

Implementation and verification evidence: ../../evidence/2026-10-31-model-compatible-routing.md

All planned implementation and checks executed. Full fast/integration/race entries
are not green because of baseline privacy initialization failures; exact scope
and baseline reproduction are recorded in the evidence file.
