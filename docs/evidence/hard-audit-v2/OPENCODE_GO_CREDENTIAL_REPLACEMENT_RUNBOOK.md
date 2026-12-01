# OpenCode Go credential replacement runbook (content-free)

Status of this document: **PREPARATION ONLY — no account action performed, no
credential read, created, revoked or injected, no process terminated.** Every
provider credential-provenance state below remains **INCONCLUSIVE**. The incident
remains `PENDING_HARD_AUDIT_ISOLATION`.

This is a human runbook. Nothing in this repository is automated to touch an
account, a credential store, a provider, a process tree or the environment. It is
content-free: it carries **no credential value, key identifier, key length, key
hash, digest of key material, raw request/response, session, environment dump or
host path**. It also gives **no instruction to start Router Core or to issue any
Provider request now**.

See also the recorded limits in [limitations.md](limitations.md),
[runtime-pins.md](runtime-pins.md) and [dependency-lock.md](dependency-lock.md).

## 1. Frozen baseline to preserve (unchanged)

These non-secret identity and baseline references must not be altered by the
replacement work.

| Item | Value | Meaning |
| --- | --- | --- |
| Candidate `C` | `171e34b1cd49f8283fa02cdad44920bd5b050926` | frozen product candidate identity |
| Tooling base `D` | `dd58ffe0d6d685fdbaa0cc40b267c488174cd2c7` | frozen tooling base |
| Package | `c0d1b1216ce8956662f667551051b277949709b617a9fa041d2b9be54a9b7791` | frozen package digest |
| Live ledger | Go 5 / OR 7 | historical PASS baseline (unchanged) |
| Reservation | `microUSD 630784` | OpenRouter baseline reservation (unchanged) |
| Incident | `PENDING_HARD_AUDIT_ISOLATION` | not contained, not closed |
| Provider states | `PROVENANCE_INCONCLUSIVE` | old/new/OR all unresolved |

## 2. Actual current status (no action performed)

- No old Go credential has been revoked.
- No post-incident Go credential has been created or injected.
- No old auditor process or descendant has been terminated.
- No OpenRouter state has been changed; OR is treated as inactive/native-unset
  only as an unverified assumption, never as a proved fact.
- Runtime isolation remains `PYTHON_CRYPTO_RUNTIME_CLOSURE_BLOCKED`; it is not
  `CLOSED`.
- The native launcher remains `SKELETON_HOST_GUARANTEES_UNPROVED`.
- Provider, Core and live request count for this preparation: **0**.

The actions in section 3 are **required human steps**; none has been executed.

## 3. Minimum user-safe actions (account-owner / human only)

### A. Revoke the old OpenCode Go credential

- Actor: an account-only human with administrative authority over the OpenCode
  Go account.
- Method: the provider account UI/API only. The old credential value must never
  be pasted into this repository, a document, a ticket, a chat, a harness, a test
  fixture, a shell command or an environment variable.
- Do not print, echo, hash, measure, or record the credential value, its length,
  or any key identifier.
- Record only a content-free revocation receipt: provider, event class, UTC time,
  authenticator class, read scope `REVOCATION_STATUS_ONLY`, incident anchor.
- Expected proof event: `GO_KEY_REVOKED`, tied to the old auditor tree reference.

### B. Create the post-incident OpenCode Go credential

- Actor: the same account-only human.
- Method: the provider account UI/API only.
- The new credential is delivered to the native launcher **only at run time**,
  through a freshly built child-process environment.
- It must never be written to a file, shell history, log, configuration, crash
  dump or environment dump.
- Record only a content-free creation receipt: `GO_KEY_CREATED` and
  `FRESH_GO_PROCESS_CREATED`, tied to the **distinct fresh-process reference**.
- Do not compare old and new values, do not store either, and do not compute any
  digest of key material.

### C. Terminate the old auditor tree and all descendants

- Actor: a human operator with host process authority.
- Terminate the old auditor tree and every descendant; no surviving child.
- Proof must be authoritative and content-free: read scope
  `PROCESS_TREE_METADATA_ONLY`, authenticator `AUTH_PROCESS_SUPERVISOR_V2`, event
  `OLD_AUDIT_TREE_TERMINATED`, with an old-auditor-tree reference that is
  **distinct** from the fresh-process reference.
- No command lines, no environment, no process memory, no raw output.

### D. New native fresh process: environment-only, no persistence

- The new process is created fresh with an allowlisted environment; credential
  injection is environment-only (`ENV_ONLY`), event
  `NATIVE_EPHEMERAL_INJECTION`.
- No file, configuration, history, log, environment-dump or crash persistence;
  event `NO_FILE_CREDENTIAL_STORAGE` and `NO_PROCESS_ENV_READ`.
- **Swap assessment is NOT YET PROVEN.** Do not claim that memory or swap is free
  of credential residue. This is an open, fail-closed item and must stay
  unresolved until independently assessed.

### E. OpenRouter: inactive / native unset

- The OpenRouter credential must remain inactive; event `OR_INACTIVE`.
- The native OpenRouter environment must be unset; event `OR_ENV_UNSET`.
- OpenRouter is allowed unresolved **only if** it is inactive and native-unset.
  Otherwise it remains `PROVENANCE_INCONCLUSIVE`.

Accepted proof vocabulary (fixed labels only): event classes
`GO_KEY_REVOKED`, `GO_KEY_CREATED`, `FRESH_GO_PROCESS_CREATED`,
`NATIVE_EPHEMERAL_INJECTION`, `OLD_AUDIT_TREE_TERMINATED`,
`NO_FILE_CREDENTIAL_STORAGE`, `NO_PROCESS_ENV_READ`, `OR_ENV_UNSET`,
`OR_INACTIVE`; authenticators `AUTH_PROVIDER_ADMIN_V2`,
`AUTH_NATIVE_LAUNCHER_V2`, `AUTH_PROCESS_SUPERVISOR_V2`,
`AUTH_OWNER_INVENTORY_V2`; read scopes `REVOCATION_STATUS_ONLY`,
`NATIVE_ENV_METADATA_ONLY`, `PROCESS_TREE_METADATA_ONLY`,
`FILE_PROVENANCE_METADATA_ONLY`.

## 4. Evidence contract (content-free)

- Each proof must be a typed **external approved** record produced by the party
  that performed the action, not a self-hash, not a boolean and not a value read
  from the mutable document under review.
- The temporal replacement chain requires, in order, revocation of the old Go
  credential, creation of the new post-incident Go credential, a fresh child
  process, environment-only injection, no file/log/environment/config/crash
  persistence, a separate swap assessment, and termination of the old auditor
  tree **with all descendants**.
- Old auditor tree and fresh process must be two distinct process references; the
  same reference for both is refused.
- Missing or partial authority yields `INCONCLUSIVE`, never PASS.

## 5. What must NOT be done now

- Do not start Router Core.
- Do not issue any Provider request.
- Do not inject a credential into any paid path.
- Do not write a credential to disk, config, log, history or an environment dump.
- Do not read an inherited environment, a credential store, another worktree, or
  live/historical evidence.
- Do not perform any account action from this repository; account actions are
  manual and human-owned.

## 6. Code validators vs unavailable authoritative metadata

The repository tooling contains **code validators** that enforce structure and
fail closed. They are not the same thing as the **actual authoritative metadata**
needed to close the incident, which is currently unavailable.

| Code validators (implemented, fail-closed) | Unavailable authoritative metadata (human/external only) |
| --- | --- |
| Closed schema, exact event/authenticator/scope enums | Real provider revocation and creation receipts |
| Distinct old-auditor-tree vs fresh-process references | Real process-tree termination receipt (all descendants) |
| Temporal ordering and minimum replacement chain | A separate, proved swap assessment |
| `INCONCLUSIVE` when the replacement authority is missing | Incident containment approvals (all gates) |
| Exact request-interval and source-clock checks | Independent SOURCE review of the exact commit |
| Ed25519 verification against an external public binding | Independent test run |
| Runtime/native gates that always fail closed | Independently reproduced runtime closure (no network/persistence/user-site) |
| Module/native pin comparison against an external registry | Proved native launcher host guarantees; observed native library version |
| — | Main-supplied external anchors and module pin registry |
| — | Actual human gate verdicts |

A code PASS on synthetic fixtures is a test result, **not** an actual provider or
incident proof. The code can refuse a bad claim; it cannot supply or authenticate
a missing real one.

## 7. Human approval gates required before any inject/paid step

All of the following are mandatory and currently pending:

1. Incident containment approval: typed external approval, every gate PASS, all
   inventory records present, author-independent human receipt, zero
   critical/important findings.
2. Independent SOURCE review of the exact reviewed commit.
3. Independent test run of the exact reviewed commit.
4. Runtime closure independently reproduced: fresh allowlisted environment,
   isolated cwd, cleared `PYTHON*`/`DYLD*`/`LD*`, no user-site, no plugin, no
   network, no persistence.
5. Native launcher host guarantees proved: descendant containment, persistence
   elimination, and the swap assessment from section 3.D.
6. Main-supplied external anchors, pinned public key and module pin registry.

Only after every gate above is satisfied may an inject/paid step be considered.
Until then: **no inject, no paid call.**

## 8. Explicit non-claims

- This document does not assert source approval.
- This document does not assert incident closure or containment.
- This document does not assert the runtime is `CLOSED`.
- This document does not assert paid readiness.
- This document performs no account action.
