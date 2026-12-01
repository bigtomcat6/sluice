"""Task D: closed HARD_AUDIT V2 document schemas.

Every document is a closed object: exact mandatory keys, no unknown keys at any
depth, no free text, ASCII byte bounds, integers that are never booleans, and
``null`` only where a field is explicitly nullable. Cross-field constraints
(the manifest profile member set, the fixed nine-case history mapping, the
source-clock symbol/class correspondence, incident containment consistency, the
provider frame ordering and the external-digest link) are enforced here.

Where the settled brief enumerates an exact set of string values, those values
are used verbatim. A small number of value sets are described in prose rather
than enumerated (for example the four Go/OR state labels and the truncated tail
of the Go request schema); those are implemented with clearly named constants
and the inference is recorded in the private implementation report, not hidden.
"""
from __future__ import annotations

from typing import Any, Callable

from . import cj2, schema as S
from .errors import ERROR_CODES, E_SCHEMA, HAIError

# --------------------------------------------------------------- role table ---
# logical_name -> (schema_id, purpose)
ROLE_TABLE: dict[str, tuple[str, str]] = {
    "approved-a.json": ("SYNTHETIC_A_V2", "SYNTHETIC_FIXTURE"),
    "approved-b.json": ("SYNTHETIC_B_V2", "SYNTHETIC_FIXTURE"),
    "candidate-identity.json": ("CANDIDATE_IDENTITY_V2", "CANDIDATE_IDENTITY"),
    "provider-provenance.json": ("PROVIDER_PROVENANCE_V2", "PROVIDER_PROVENANCE"),
    "historical-index.json": ("HISTORICAL_INDEX_V2", "PRIOR_SIGNATURE_INDEX"),
    "cumulative-ledger.json": ("CUMULATIVE_LEDGER_V2", "CUMULATIVE_LEDGER"),
    "go-boundary.json": ("GO_BOUNDARY_V2", "GO_BOUNDARY_OBSERVATION"),
    "incident-closure.json": ("INCIDENT_CLOSURE_V2", "INCIDENT_CLOSURE"),
    "signatures.json": ("ED25519_SIGNATURES_V2", "SIGNATURE_PROOFS"),
    "source-clock-provenance.json": ("SOURCE_CLOCK_PROVENANCE_V2", "SOURCE_CLOCK_PROVENANCE"),
}

PROFILE_MEMBERS: dict[str, tuple[str, ...]] = {
    "SYNTHETIC": ("approved-a.json", "approved-b.json"),
    "INCIDENT": (
        "candidate-identity.json",
        "provider-provenance.json",
        "historical-index.json",
        "incident-closure.json",
        "source-clock-provenance.json",
    ),
    "GO_BOUNDARY": (
        "candidate-identity.json",
        "provider-provenance.json",
        "historical-index.json",
        "incident-closure.json",
        "source-clock-provenance.json",
        "cumulative-ledger.json",
        "go-boundary.json",
        "signatures.json",
    ),
}

SYNTHETIC_SCHEMA = S.one_of(
    S.literal("SYNTHETIC_A_V2"),
    S.literal("SYNTHETIC_B_V2"),
)

# --------------------------------------------------------------- manifest ----
_MANIFEST_ENTRY = S.obj(
    {
        "logical_name": S.enum(*ROLE_TABLE.keys(), max_bytes=64),
        "relative_path": S.enum(*ROLE_TABLE.keys(), max_bytes=64),
        "sha256": S.HASH64,
        "byte_size": S.integer(2, 262144),
        "media_type": S.literal("application/json", max_bytes=32),
        "schema_id": S.enum(*sorted({v[0] for v in ROLE_TABLE.values()}), max_bytes=64),
        "purpose": S.enum(*sorted({v[1] for v in ROLE_TABLE.values()}), max_bytes=32),
        "sensitivity": S.literal("sanitized", max_bytes=16),
        "source_record_sha256": S.HASH64,
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "authorization_ref": S.AUTH,
    }
)


def _manifest_constraints(doc: dict[str, Any]) -> None:
    names = [entry["logical_name"] for entry in doc["files"]]
    if len(set(names)) != len(names):
        raise HAIError(E_SCHEMA)
    if doc["total_files"] != len(names):
        raise HAIError(E_SCHEMA)
    if doc["total_bytes"] != sum(entry["byte_size"] for entry in doc["files"]):
        raise HAIError(E_SCHEMA)
    expected = set(PROFILE_MEMBERS[doc["profile"]])
    if set(names) != expected:
        raise HAIError(E_SCHEMA)
    for entry in doc["files"]:
        if entry["relative_path"] != entry["logical_name"]:
            raise HAIError(E_SCHEMA)
        if "/" in entry["logical_name"] or "\\" in entry["logical_name"]:
            raise HAIError(E_SCHEMA)
        if (entry["schema_id"], entry["purpose"]) != ROLE_TABLE[entry["logical_name"]]:
            raise HAIError(E_SCHEMA)
        if entry["candidate"] != doc["candidate"]:
            raise HAIError(E_SCHEMA)
        if entry["package_sha256"] != doc["package_sha256"]:
            raise HAIError(E_SCHEMA)
        if entry["authorization_ref"] != doc["authorization_ref"]:
            raise HAIError(E_SCHEMA)


MANIFEST = S.obj(
    {
        "manifest_version": S.integer(2, 2),
        "audit_id": S.AUDIT_ID,
        "created_at_utc": S.UTC,
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "authorization_ref": S.AUTH,
        "profile": S.enum("SYNTHETIC", "INCIDENT", "GO_BOUNDARY", max_bytes=16),
        "schema_id": S.literal("HAI_MANIFEST_V2", max_bytes=32),
        "closure_scheme": S.literal("EXTERNAL_CJ_BASE64_V2", max_bytes=32),
        "files": S.arr(_MANIFEST_ENTRY, min_len=1, max_len=32),
        "total_files": S.integer(1, 32),
        "total_bytes": S.integer(2, 2097152),
    },
    # constraints run separately
)

# --------------------------------------------------------------- identity ----
IDENTITY = S.obj(
    {
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "authorization_ref": S.AUTH,
        "status": S.literal("C_UNCHANGED"),
        "baseline_go": S.integer(5, 5),
        "baseline_or": S.integer(7, 7),
        "reserve_micro": S.integer(630784, 630784),
        "prior_index_sha256": S.HASH64,
    }
)

# ---------------------------------------------------------------- history ----
# Fixed ordered case -> provider mapping (settled "nine PASS" baseline).
HISTORY_CASES: tuple[tuple[str, str], ...] = (
    ("GO_NEW_SESSION", "OPENCODE_GO"),
    ("OR_NEW_SESSION", "OPENROUTER"),
    ("OR_BOUNDARY", "OPENROUTER"),
    ("GO_TOOL", "OPENCODE_GO"),
    ("OR_TOOL", "OPENROUTER"),
    ("GO_CANCEL", "OPENCODE_GO"),
    ("OR_CANCEL", "OPENROUTER"),
    ("GO_TUI", "OPENCODE_GO"),
    ("OR_TUI", "OPENROUTER"),
)

_CASE_ENUM = S.enum(*[c for c, _ in HISTORY_CASES], max_bytes=32)
_TARGET_ENUM = S.enum("OPENCODE_GO", "OPENROUTER", max_bytes=16)

_HISTORY_ENTRY = S.obj(
    {
        "ordinal": S.integer(1, 9),
        "case": _CASE_ENUM,
        "target": _TARGET_ENUM,
        "record_sha256": S.HASH64,
        "original_signature_receipt_sha256": S.HASH64,
        "verification_receipt_sha256": S.HASH64,
        "time_utc": S.UTC,
        "result": S.literal("PASS"),
        "scheme": S.literal("LEGACY_HMAC_RECEIPT_ONLY"),
    }
)


def _history_constraints(doc: dict[str, Any]) -> None:
    entries = doc["entries"]
    if len(entries) != 9:
        raise HAIError(E_SCHEMA)
    for index, entry in enumerate(entries, start=1):
        if entry["ordinal"] != index:
            raise HAIError(E_SCHEMA)
        if (entry["case"], entry["target"]) != HISTORY_CASES[index - 1]:
            raise HAIError(E_SCHEMA)


HISTORY = S.obj(
    {
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "prior_ledger_sha256": S.HASH64,
        "prior_pass_count": S.integer(9, 9),
        "entries": S.arr(_HISTORY_ENTRY, min_len=9, max_len=9),
    }
)

# ------------------------------------------------------------- sourceclock ---
_SYMBOL_CLASS: tuple[tuple[str, str], ...] = (
    ("DISPATCH_RECEIPT", "DISPATCH_EVENT_TIME"),
    ("SESSION_BAND_AT_RECEIPT", "SESSION_BAND_FROM_RECEIPT"),
    ("STORE_STARTED_AT_MS", "STORE_EPOCH_MILLISECONDS"),
    ("CONTROL_RFC3339_SECONDS", "CONTROL_SECOND_INTERVAL"),
)

_SOURCE_PROOF = S.obj(
    {
        "symbol": S.enum(*[s for s, _ in _SYMBOL_CLASS], max_bytes=32),
        "blob_sha256": S.HASH64,
        "line_start": S.integer(1, 1000000),
        "line_end": S.integer(1, 1000000),
        "class": S.enum(*[c for _, c in _SYMBOL_CLASS], max_bytes=32),
    }
)


def _sourceclock_constraints(doc: dict[str, Any]) -> None:
    proofs = doc["proofs"]
    if len(proofs) != 4:
        raise HAIError(E_SCHEMA)
    for index, proof in enumerate(proofs):
        if proof["line_start"] > proof["line_end"]:
            raise HAIError(E_SCHEMA)
        if (proof["symbol"], proof["class"]) != _SYMBOL_CLASS[index]:
            raise HAIError(E_SCHEMA)


SOURCECLOCK = S.obj(
    {
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "human_source_review_binding": S.HASH64,
        "proofs": S.arr(_SOURCE_PROOF, min_len=4, max_len=4),
    }
)

# ----------------------------------------------- provider state vocabulary ---
# The four approved provider credential-provenance states. These are the single
# source of truth reused by the incident frame and the provider frame; no
# abbreviated or inferred synonyms are permitted.
PROVIDER_STATES = (
    "PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE",
    "PROVIDER_CREDENTIAL_ROTATION_REQUIRED",
    "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE",
    "PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT",
)

PROVIDER_EVENTS = (
    "GO_KEY_REVOKED",
    "GO_KEY_CREATED",
    "FRESH_GO_PROCESS_CREATED",
    "NATIVE_EPHEMERAL_INJECTION",
    "OLD_AUDIT_TREE_TERMINATED",
    "NO_FILE_CREDENTIAL_STORAGE",
    "NO_PROCESS_ENV_READ",
    "OR_ENV_UNSET",
    "OR_INACTIVE",
)

PROVIDER_AUTHENTICATORS = (
    "AUTH_PROVIDER_ADMIN_V2",
    "AUTH_NATIVE_LAUNCHER_V2",
    "AUTH_PROCESS_SUPERVISOR_V2",
    "AUTH_OWNER_INVENTORY_V2",
)

PROVIDER_SCOPES = (
    "REVOCATION_STATUS_ONLY",
    "NATIVE_ENV_METADATA_ONLY",
    "PROCESS_TREE_METADATA_ONLY",
    "FILE_PROVENANCE_METADATA_ONLY",
)

PROCESS_EVENTS = frozenset(
    {
        "GO_KEY_REVOKED",
        "GO_KEY_CREATED",
        "FRESH_GO_PROCESS_CREATED",
        "NATIVE_EPHEMERAL_INJECTION",
        "OLD_AUDIT_TREE_TERMINATED",
    }
)

# Incident slots GoState4/ORState4 reuse the full four approved states.
GO_STATE4 = S.enum(*PROVIDER_STATES, max_bytes=64)
OR_STATE4 = S.enum(*PROVIDER_STATES, max_bytes=64)

# --------------------------------------------------------------- incident ----

_GATE = S.obj(
    {
        "gate": S.integer(1, 8),
        "state": S.enum("PASS", "PENDING", "REJECT", max_bytes=8),
        "proof": S.HASH64,
    }
)


def _incident_constraints(doc: dict[str, Any]) -> None:
    gates = doc["gates"]
    if len(gates) != 8:
        raise HAIError(E_SCHEMA)
    for index, gate in enumerate(gates, start=1):
        if gate["gate"] != index:
            raise HAIError(E_SCHEMA)
    if doc["state"] == "AUDIT_SCOPE_INCIDENT_CONTAINED":
        # Containment is unrepresentable with incomplete gates/proofs.
        if any(gate["state"] != "PASS" for gate in gates):
            raise HAIError(E_SCHEMA)
        if not doc["local_inventory_complete"] or not doc["historical_scope_classified"]:
            raise HAIError(E_SCHEMA)


INCIDENT = S.obj(
    {
        "audit_id": S.AUDIT_ID,
        "incident_anchor": S.HASH64,
        "state": S.enum("PENDING_HARD_AUDIT_ISOLATION", "AUDIT_SCOPE_INCIDENT_CONTAINED", max_bytes=64),
        "gates": S.arr(_GATE, min_len=8, max_len=8),
        "local_inventory_complete": S.boolean(),
        "historical_scope_classified": S.boolean(),
        "inventory": S.arr(S.HASH64, min_len=1, max_len=16),
        "go_state": GO_STATE4,
        "or_state": OR_STATE4,
        "or_policy": S.literal("INACTIVE_NATIVE_UNSET_ONLY", max_bytes=32),
    }
)

# ---------------------------------------- incident containment approvals -----
# Typed external (Main/human held) containment approval records. These are never
# on the wire: they are separate trusted inputs, closed and content-free. A frame
# can only be contained when every gate and inventory ref is backed by a record
# whose purpose and affirmative state are exactly these values.
_GATE_APPROVAL = S.obj(
    {
        "gate": S.integer(1, 8),
        "state": S.enum("PASS", "PENDING", "REJECT", max_bytes=8),
        "proof": S.HASH64,
        "purpose": S.literal("INCIDENT_CONTAINMENT_GATE", max_bytes=32),
        "audit_id": S.AUDIT_ID,
        "incident_anchor": S.HASH64,
    }
)

_INVENTORY_APPROVAL = S.obj(
    {
        "inventory_ref": S.HASH64,
        "purpose": S.literal("INCIDENT_CONTAINMENT_INVENTORY", max_bytes=32),
        "audit_id": S.AUDIT_ID,
        "incident_anchor": S.HASH64,
    }
)

# ----------------------------------------------------------------- ledger ----
_LEDGER = S.obj(
    {
        # Shared RUN fields (audit_id/auth/candidate/package/run_id/recorded/case).
        "audit_id": S.AUDIT_ID,
        "authorization_ref": S.AUTH,
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "run_id": S.HEX32,
        "recorded_at_utc": S.UTC,
        "case_id": S.literal("SAME_SESSION_BOUNDARY", max_bytes=32),
        # The predecessor ledger digest is mandatory external continuity; a
        # missing predecessor is a reset and is never representable as null.
        "prior_ledger_sha256": S.HASH64,
        "nine_index_sha256": S.HASH64,
        "latest_pair_payload_sha256": S.HASH64,
        "baseline_go": S.integer(5, 5),
        "baseline_or": S.integer(7, 7),
        "new_go": S.integer(0, 6),
        "new_or": S.integer(0, 0),
        "cumulative_go": S.integer(5, 11),
        "cumulative_or": S.integer(7, 7),
        "attempts": S.integer(0, 3),
        "pair_post_counts": S.arr(S.integer(1, 2), min_len=0, max_len=3),
        "phase_chain": S.arr(S.HASH64, min_len=0, max_len=32),
        "prior_pass_count": S.integer(9, 9),
        "reserve_micro": S.integer(630784, 630784),
        "or_known_nano": S.integer(1922480, 1922480),
        "or_known_count": S.integer(6, 6),
        "or_unknown_count": S.integer(1, 1),
        "actual_or": S.null(),
        "go_known_count": S.integer(0, 6),
        "go_unknown_count": S.integer(5, 11),
        "go_known_nano": S.nullable(S.COST),
        "go_cost_state": S.enum("NO_KNOWN_COST", "KNOWN_SUBTOTAL", max_bytes=32),
        "actual_go": S.null(),
        "quota_units": S.enum("TOKEN_COUNTS", "UNKNOWN", max_bytes=16),
    }
)


def _ledger_constraints(doc: dict[str, Any]) -> None:
    if len(doc["pair_post_counts"]) != doc["attempts"]:
        raise HAIError(E_SCHEMA)
    # The pair post-count sum must equal new_go + new_or unconditionally: a
    # zero-attempt ledger must still sum to zero, never silently skip.
    if sum(doc["pair_post_counts"]) != doc["new_go"] + doc["new_or"]:
        raise HAIError(E_SCHEMA)
    if doc["cumulative_go"] != 5 + doc["new_go"]:
        raise HAIError(E_SCHEMA)
    if doc["cumulative_or"] != 7:
        raise HAIError(E_SCHEMA)
    if doc["go_known_count"] + doc["go_unknown_count"] != doc["cumulative_go"]:
        raise HAIError(E_SCHEMA)
    if doc["go_known_count"] == 0:
        if doc["go_known_nano"] is not None or doc["go_cost_state"] != "NO_KNOWN_COST":
            raise HAIError(E_SCHEMA)
    else:
        if doc["go_known_nano"] is None or doc["go_cost_state"] != "KNOWN_SUBTOTAL":
            raise HAIError(E_SCHEMA)


# ------------------------------------------------- ledger continuity records -
# Typed external (Main held) predecessor baseline and append records. The
# predecessor is the immutable historical baseline; the append records are the
# individually approved suffix transitions. Neither is on the wire.
_LEDGER_PREDECESSOR = S.obj(
    {
        "ledger_sha256": S.HASH64,
        "audit_id": S.AUDIT_ID,
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "run_id": S.HEX32,
        "cumulative_go": S.integer(5, 11),
        "cumulative_or": S.integer(7, 7),
        "attempts": S.integer(0, 3),
        "known_count": S.integer(0, 11),
        "known_nano": S.nullable(S.COST),
        "pair_post_counts": S.arr(S.integer(1, 2), min_len=0, max_len=3),
        "phase_chain": S.arr(S.HASH64, min_len=0, max_len=32),
    }
)


def _ledger_predecessor_constraints(doc: dict[str, Any]) -> None:
    if len(doc["pair_post_counts"]) != doc["attempts"]:
        raise HAIError(E_SCHEMA)
    if doc["known_count"] == 0 and doc["known_nano"] is not None:
        raise HAIError(E_SCHEMA)
    if doc["known_count"] != 0 and doc["known_nano"] is None:
        raise HAIError(E_SCHEMA)


_LEDGER_PHASE_RECORD = S.obj(
    {
        "record_sha256": S.HASH64,
        "phase": S.literal("PAIR_ATTEMPT", max_bytes=32),
        "audit_id": S.AUDIT_ID,
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "new_go": S.integer(0, 6),
        "new_or": S.integer(0, 0),
        "attempts": S.integer(0, 3),
        "pair_post_counts": S.arr(S.integer(1, 2), min_len=0, max_len=3),
    }
)


def _ledger_phase_constraints(doc: dict[str, Any]) -> None:
    if len(doc["pair_post_counts"]) != doc["attempts"]:
        raise HAIError(E_SCHEMA)
    if sum(doc["pair_post_counts"]) != doc["new_go"] + doc["new_or"]:
        raise HAIError(E_SCHEMA)


# --------------------------------------------------------------- signature ---
_PAYLOAD_NAMES = ("cumulative-ledger.json", "go-boundary.json")  # ASCII sorted

_SIGNATURE_PROOF = S.obj(
    {
        "payload_name": S.enum(*_PAYLOAD_NAMES, max_bytes=32),
        "algorithm": S.literal("ED25519_PURE", max_bytes=16),
        "signer_id": S.SIGNER_ID,
        "scope": S.literal("Go", max_bytes=16),
        "audit_id": S.AUDIT_ID,
        "run_id": S.HEX32,
        "case_id": S.literal("SAME_SESSION_BOUNDARY", max_bytes=32),
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "boundary_utc": S.UTC20,
        "created_utc": S.UTC,
        "payload_sha256": S.HASH64,
        "public_key": S.PK,
        "signature": S.SIG,
    }
)


def _signature_constraints(doc: dict[str, Any]) -> None:
    proofs = doc["proofs"]
    if len(proofs) != 2:
        raise HAIError(E_SCHEMA)
    names = [proof["payload_name"] for proof in proofs]
    if names != sorted(names) or len(set(names)) != 2:
        raise HAIError(E_SCHEMA)
    for proof in proofs:
        for key, value in doc.items():
            if key in ("proofs",):
                continue
            if key in proof and proof[key] != value:
                raise HAIError(E_SCHEMA)


SIGNATURES = S.obj(
    {
        "signer_id": S.SIGNER_ID,
        "scope": S.literal("Go", max_bytes=16),
        "audit_id": S.AUDIT_ID,
        "run_id": S.HEX32,
        "case_id": S.literal("SAME_SESSION_BOUNDARY", max_bytes=32),
        "candidate": S.C40,
        "package_sha256": S.HASH64,
        "boundary_utc": S.UTC20,
        "created_utc": S.UTC,
        "public_key": S.PK,
        "public_key_sha256": S.HASH64,
        "proofs": S.arr(_SIGNATURE_PROOF, min_len=2, max_len=2),
    }
)

# --------------------------------------------------------------- provider ----
_PROVIDER_PROOF = S.obj(
    {
        "proof_id": S.HEX32,
        "provider": _TARGET_ENUM,
        "event": S.enum(*PROVIDER_EVENTS, max_bytes=32),
        "event_utc": S.UTC,
        "receipt_sha256": S.HASH64,
        "authenticator": S.enum(*PROVIDER_AUTHENTICATORS, max_bytes=32),
        "read_scope": S.enum(*PROVIDER_SCOPES, max_bytes=32),
        "incident_sha256": S.HASH64,
        "process_ref": S.nullable(S.HEX32),
    }
)


def _provider_proof_constraints(doc: dict[str, Any]) -> None:
    if doc["event"] in PROCESS_EVENTS and doc["process_ref"] is None:
        raise HAIError(E_SCHEMA)
    if doc["event"] not in PROCESS_EVENTS and doc["process_ref"] is not None:
        raise HAIError(E_SCHEMA)


_PROVIDER_PROOF = S.validated(_PROVIDER_PROOF, _provider_proof_constraints)


_PROVIDER_STATE = S.obj(
    {
        "provider": _TARGET_ENUM,
        "state": S.enum(*PROVIDER_STATES, max_bytes=64),
        "source_type": S.enum("ENV_ONLY", "FILE", "MIXED", "UNKNOWN", max_bytes=16),
        "proof_refs": S.arr(S.HASH64, min_len=0, max_len=32),
        "evidence_scope": S.enum(
            "GO_FILE_ENV_PROCESS",
            "GO_REPLACEMENT_CHAIN",
            "OR_INACTIVE_ONLY",
            "UNKNOWN",
            max_bytes=32,
        ),
    }
)


def _provider_frame_constraints(doc: dict[str, Any]) -> None:
    states = doc["states"]
    if len(states) != 2:
        raise HAIError(E_SCHEMA)
    if [state["provider"] for state in states] != ["OPENCODE_GO", "OPENROUTER"]:
        raise HAIError(E_SCHEMA)
    for state in states:
        refs = state["proof_refs"]
        if len(set(refs)) != len(refs):
            raise HAIError(E_SCHEMA)
    # The Go paid gate may be first or last only: it cannot sit between OR
    # states once the frame is this small, so ordering is explicit.
    go_index = [i for i, s in enumerate(states) if s["provider"] == "OPENCODE_GO"]
    if go_index[0] not in (0, 1):
        raise HAIError(E_SCHEMA)


PROVIDER = S.obj(
    {
        "audit_id": S.AUDIT_ID,
        "incident_utc": S.UTC,
        "states": S.arr(_PROVIDER_STATE, min_len=2, max_len=2),
        "proofs": S.arr(_PROVIDER_PROOF, min_len=0, max_len=32),
    }
)

# ----------------------------------------- provider replacement authority -----
# A separate typed external record (never embedded in the V2 frame) that binds
# the replacement to an independently approved subject relationship and
# persistence assessment. Old/new key VALUES are never representable here; only
# receipt digests and the approved relationship codes are.
REPLACEMENT_SUBJECT_RELATIONS = ("SUCCESSOR_FRESH_PROCESS_OF_CREATED_KEY",)
REPLACEMENT_PERSISTENCE = ("NO_FILE_CREDENTIAL_PERSISTENCE",)

_REPLACEMENT_AUTHORITY = S.obj(
    {
        "audit_id": S.AUDIT_ID,
        "incident_utc": S.UTC,
        "incident_sha256": S.HASH64,
        # The fresh replacement process and the terminated OLD auditor tree are
        # distinct opaque refs; a single process ref cannot stand for both.
        "process_ref": S.HEX32,
        "old_auditor_tree_ref": S.HEX32,
        "key_revoked_receipt_sha256": S.HASH64,
        "key_created_receipt_sha256": S.HASH64,
        "subject_relationship": S.enum(*REPLACEMENT_SUBJECT_RELATIONS, max_bytes=64),
        "persistence_assessment": S.enum(*REPLACEMENT_PERSISTENCE, max_bytes=64),
        "swap_assessed": S.boolean(),
        "native_policy_persisted": S.boolean(),
    }
)

# --------------------------------------------------------------------- Go ----
# RUN fields shared by Go and ledger-derived run documents.
RUN_FIELDS: dict[str, S.Validator] = {
    "audit_id": S.AUDIT_ID,
    "authorization_ref": S.AUTH,
    "candidate": S.C40,
    "package_sha256": S.HASH64,
    "run_id": S.HEX32,
    "recorded_at_utc": S.UTC,
    "case_id": S.literal("SAME_SESSION_BOUNDARY", max_bytes=32),
}

_MISSING_FLAGS = S.enum(
    "CORE_EPOCH",
    "SESSION_HMAC",
    "GENERATION",
    "SESSION_EXISTED",
    "TARGET",
    "DECISION_REASON",
    "ROUTER_ADMISSION",
    "DISPATCH_UTC",
    "CURRENT_BAND",
    "SOURCE_RECEIPT",
    "UTC_COMPLETE",
    "RETRY_COUNT",
    "FALLBACK_COUNT",
    "APP_DISPATCH_COUNT",
    max_bytes=32,
)

_INTERVAL = S.obj({"lower": S.nullable(S.UTC20), "upper": S.nullable(S.UTC20)})

_USAGE = S.obj(
    {
        "state": S.enum("COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN", max_bytes=16),
        "prompt_tokens": S.nullable(S.integer(0, 262144)),
        "completion_tokens": S.nullable(S.integer(0, 32768)),
        "total_tokens": S.nullable(S.integer(0, 294912)),
        "cache_tokens": S.nullable(S.integer(0, 262144)),
    }
)

_COST_BLOCK = S.obj(
    {
        "state": S.enum("COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN", max_bytes=16),
        "cost_nano": S.nullable(S.COST),
        # observed is an exact BOOL, never null: it must state whether a cost was
        # observed. A null flag is not representable.
        "observed": S.boolean(),
    }
)

_QUOTA = S.obj(
    {
        "state": S.enum("COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN", max_bytes=16),
        "quota_units": S.nullable(S.integer(0, 294912)),
        "units": S.enum("TOKEN_COUNTS", "UNKNOWN", max_bytes=16),
        "observed": S.boolean(),
    }
)

REQUEST = S.obj(
    {
        "post_index": S.integer(1, 2),
        "request_id": S.REQID,
        "core_uuid": S.nullable(S.UUID36),
        "session_pseudo": S.nullable(S.HASH64),
        "generation": S.nullable(S.integer(0, 2147483647)),
        "target": S.one_of(S.literal("OPENCODE_GO", max_bytes=16), S.literal("UNKNOWN", max_bytes=16)),
        "session_existed": S.nullable(S.boolean()),
        "decision": S.enum("NEW_SESSION", "BINDING_REUSE", "UNKNOWN", max_bytes=16),
        "receipt_state": S.enum("COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN", max_bytes=8),
        "missing_flags": S.arr(_MISSING_FLAGS, min_len=0, max_len=16),
        "router_admission_utc": S.nullable(S.UTC20),
        "precision": S.enum("RFC3339_SECONDS", max_bytes=32),
        "router_interval": _INTERVAL,
        # The dispatch second-interval is an independent derived source; it is
        # never forced equal to the router admission/admission interval.
        "dispatch_interval": _INTERVAL,
        "source": S.enum("CONTROL_RFC3339_SECONDS", "DISPATCH_RECEIPT", max_bytes=32),
        "kind": S.literal("DERIVED_SECOND_INTERVAL", max_bytes=32),
        "state": S.enum("VALID", "MISSING", "INVALID", max_bytes=8),
        "dispatch_utc": S.nullable(S.UTC20),
        "current_band": S.enum("PEAK", "OFF_PEAK", "UNKNOWN", max_bytes=8),
        "source_receipt_sha256": S.nullable(S.HASH64),
        "status": S.enum("COMPLETED", "FAILED", "CANCELLED", "UNKNOWN", max_bytes=16),
        "commit": S.enum("YES", "NO", "UNKNOWN", max_bytes=8),
        "error": S.nullable(S.enum(*ERROR_CODES, max_bytes=32)),
        # Completion carries full 20..30 char UTC (fractional seconds allowed).
        "completion_utc": S.nullable(S.UTC),
        "actual_post": S.integer(0, 1),
        "retry_count": S.nullable(S.integer(0, 1)),
        "fallback_count": S.nullable(S.integer(0, 1)),
        "app_dispatch_count": S.nullable(S.integer(0, 1)),
        "source_upper": S.nullable(S.integer(0, 1)),
        "semantic_lower": S.nullable(S.integer(0, 1)),
        "usage": _USAGE,
        "cost": _COST_BLOCK,
        "quota": _QUOTA,
        "wire_ack": S.null(),
        "independent_wire_count": S.null(),
    }
)


_USAGE_KEYS = ("prompt_tokens", "completion_tokens", "total_tokens", "cache_tokens")


def _request_constraints(doc: dict[str, Any]) -> None:
    flags = doc["missing_flags"]
    if list(flags) != sorted(flags) or len(set(flags)) != len(flags):
        raise HAIError(E_SCHEMA)
    if doc["receipt_state"] == "COMPLETE":
        if flags:
            raise HAIError(E_SCHEMA)

    usage = doc["usage"]
    prompts = usage["prompt_tokens"]
    completions = usage["completion_tokens"]
    totals = usage["total_tokens"]
    cache = usage["cache_tokens"]
    if usage["state"] == "COMPLETE":
        # COMPLETE requires every integer count and exact sum/cache bounds.
        if any(value is None for value in (prompts, completions, totals, cache)):
            raise HAIError(E_SCHEMA)
        if totals != prompts + completions:
            raise HAIError(E_SCHEMA)
        if cache > prompts:
            raise HAIError(E_SCHEMA)
    elif usage["state"] in ("MISSING", "UNKNOWN", "INVALID"):
        # A missing/unknown block cannot carry fabricated nonzero counts.
        if any(value is not None for value in (prompts, completions, totals, cache)):
            raise HAIError(E_SCHEMA)

    cost = doc["cost"]
    if cost["cost_nano"] is None:
        if cost["observed"] is not False:
            raise HAIError(E_SCHEMA)
        if cost["state"] in ("COMPLETE", "PARTIAL"):
            raise HAIError(E_SCHEMA)
    else:
        if cost["observed"] is not True:
            raise HAIError(E_SCHEMA)
        if cost["state"] not in ("COMPLETE", "PARTIAL"):
            raise HAIError(E_SCHEMA)

    quota = doc["quota"]
    if quota["quota_units"] is None:
        if quota["observed"] is not False:
            raise HAIError(E_SCHEMA)
        if quota["units"] != "UNKNOWN":
            raise HAIError(E_SCHEMA)
        if quota["state"] in ("COMPLETE", "PARTIAL"):
            raise HAIError(E_SCHEMA)
    else:
        if quota["observed"] is not True or quota["state"] not in ("COMPLETE", "PARTIAL"):
            raise HAIError(E_SCHEMA)
        if quota["units"] != "TOKEN_COUNTS":
            raise HAIError(E_SCHEMA)


REQUEST = S.validated(REQUEST, _request_constraints)


GO = S.obj(
    {
        **RUN_FIELDS,
        "target": S.literal("OPENCODE_GO", max_bytes=16),
        "boundary_utc": S.UTC20,
        "core_epoch": S.nullable(S.UUID36),
        "session_hmac": S.nullable(S.HASH64),
        "session_created_utc": S.nullable(S.UTC),
        "ttl_seconds": S.integer(86400, 86400),
        "pair_attempt": S.integer(1, 3),
        "provider_post_count": S.integer(1, 2),
        "cumulative_go": S.integer(6, 11),
        "requests": S.arr(REQUEST, min_len=1, max_len=2),
        "observation": S.enum("COMPLETE", "INCOMPLETE", "PRODUCT_FAILURE", max_bytes=32),
    }
)

# ------------------------------------------------------------------ report ---
REPORT_CHECKS = (
    "CANONICAL_WIRE",
    "EXACT_MEMBERS",
    "SCHEMAS",
    "ARTIFACT_PINS",
    "NEW_GO_ED25519",
    "PRIOR_RECEIPTS",
    "PROVIDER_GO_GATE",
    "TIME_BOUNDARY",
)

_REPORT_CHECK = S.obj(
    {
        "check": S.enum(*REPORT_CHECKS, max_bytes=32),
        "result": S.enum("PASS", "REJECT", "NOT_APPLICABLE", max_bytes=16),
    }
)


def _report_constraints(doc: dict[str, Any]) -> None:
    checks = doc["checks"]
    if len(checks) != 8:
        raise HAIError(E_SCHEMA)
    if tuple(check["check"] for check in checks) != REPORT_CHECKS:
        raise HAIError(E_SCHEMA)
    codes = doc["error_codes"]
    if list(codes) != sorted(codes) or len(set(codes)) != len(codes):
        raise HAIError(E_SCHEMA)
    expected_exit = {"PASS": 0, "REJECT": 2, "ENGINE_ERROR": 3}[doc["result"]]
    if doc["exit_code"] != expected_exit:
        raise HAIError(E_SCHEMA)
    if len(cj2.dumps(doc)) > 65536:
        raise HAIError(E_SCHEMA)


REPORT = S.obj(
    {
        "schema_id": S.literal("HAI_VERIFIER_REPORT_V2", max_bytes=32),
        "verifier_source_sha256": S.HASH64,
        "script_sha256": S.HASH64,
        "verifier_executable_sha256": S.HASH64,
        "interpreter_sha256": S.HASH64,
        "dependencies_manifest_sha256": S.HASH64,
        # Explicit V2 field names (not renamed): verifier_version/execution_kind/
        # platform_os/platform_arch/manifest_state/input_digest.
        "verifier_version": S.literal("HAIV-2.0.0", max_bytes=32),
        "execution_kind": S.literal("CPYTHON_SCRIPT", max_bytes=32),
        "runtime_version": S.string(min_bytes=6, max_bytes=40, pattern=r"cpython-[0-9]+\.[0-9]+\.[0-9]+"),
        "platform_os": S.enum("darwin", "linux", "windows", max_bytes=8),
        "platform_arch": S.enum("arm64", "amd64", max_bytes=8),
        "manifest_sha256": S.nullable(S.HASH64),
        "manifest_state": S.enum("VALID", "MISSING", "INVALID", max_bytes=8),
        "input_digest": S.HASH64,
        "report_sha256": S.HASH64,
        "exit_code": S.one_of(S.integer(0, 0), S.integer(2, 2), S.integer(3, 3)),
        "result": S.enum("PASS", "REJECT", "ENGINE_ERROR", max_bytes=16),
        "checks": S.arr(_REPORT_CHECK, min_len=8, max_len=8),
        "error_codes": S.arr(S.enum(*ERROR_CODES, max_bytes=32), min_len=0, max_len=32),
    }
)

# ---------------------------------------------------------- human receipt ----
HUMAN_RECEIPT = S.obj(
    {
        "reviewer_id": S.HEX32,
        "input_sha256": S.HASH64,
        "approval_scope": S.enum("ARCHITECTURE", "TOOL_SOURCE", "INCIDENT_EVIDENCE", "GO_EVIDENCE", max_bytes=32),
        "independence": S.literal("AUTHOR_INDEPENDENT", max_bytes=32),
        "verdict": S.enum("APPROVE", "REQUEST_CHANGES", "PASS", "INCONCLUSIVE", "FAIL", max_bytes=16),
        # V2: finding counts are bounded integers, not arrays of codes.
        "critical": S.integer(0, 32),
        "important": S.integer(0, 32),
        "decision_utc": S.UTC,
        "findings": S.arr(S.enum(*ERROR_CODES, max_bytes=32), min_len=0, max_len=32),
    }
)

# ------------------------------------------------------------- dispatcher ----
SYNTHETIC_A = S.obj({"fixture": S.literal("a", max_bytes=1)})
SYNTHETIC_B = S.obj({"fixture": S.literal("b", max_bytes=1)})

_DOCUMENTS: dict[str, tuple[S.Validator, Callable[[Any], None] | None]] = {
    "SYNTHETIC_A_V2": (SYNTHETIC_A, None),
    "SYNTHETIC_B_V2": (SYNTHETIC_B, None),
    "HAI_MANIFEST_V2": (MANIFEST, _manifest_constraints),
    "CANDIDATE_IDENTITY_V2": (IDENTITY, None),
    "HISTORICAL_INDEX_V2": (HISTORY, _history_constraints),
    "SOURCE_CLOCK_PROVENANCE_V2": (SOURCECLOCK, _sourceclock_constraints),
    "INCIDENT_CLOSURE_V2": (INCIDENT, _incident_constraints),
    "CUMULATIVE_LEDGER_V2": (_LEDGER, _ledger_constraints),
    "GO_BOUNDARY_V2": (GO, None),
    "ED25519_SIGNATURES_V2": (SIGNATURES, _signature_constraints),
    "PROVIDER_PROVENANCE_V2": (PROVIDER, _provider_frame_constraints),
    "HAI_VERIFIER_REPORT_V2": (REPORT, _report_constraints),
    "HAI_HUMAN_RECEIPT_V2": (HUMAN_RECEIPT, None),
    # Typed external (trusted Main) records, never on the wire.
    "HAI_GATE_APPROVAL_V2": (_GATE_APPROVAL, None),
    "HAI_INVENTORY_APPROVAL_V2": (_INVENTORY_APPROVAL, None),
    "HAI_SOURCE_CLOCK_AUTHORITY_V2": (SOURCECLOCK, _sourceclock_constraints),
    "HAI_LEDGER_PREDECESSOR_V2": (_LEDGER_PREDECESSOR, _ledger_predecessor_constraints),
    "HAI_LEDGER_PHASE_RECORD_V2": (_LEDGER_PHASE_RECORD, _ledger_phase_constraints),
    "HAI_PROVIDER_REPLACEMENT_AUTHORITY_V2": (_REPLACEMENT_AUTHORITY, None),
}

# Role payload schemas are the documents they carry.
ROLE_SCHEMA_IDS = frozenset(ROLE_TABLE[name][0] for name in ROLE_TABLE)

_MANIFEST_TEMPLATE_KEYS = (
    "audit_id",
    "created_at_utc",
    "candidate",
    "package_sha256",
    "authorization_ref",
    "profile",
)
_PROFILE_LITERAL = S.enum("SYNTHETIC", "INCIDENT", "GO_BOUNDARY", max_bytes=16)


def validate_manifest_template(template: Any) -> dict[str, Any]:
    """Full closed validation of a seal manifest template before any I/O.

    The template is a small closed object; every field is checked against its
    exact wire validator so an invalid or widened template fails before a single
    destination object is created.
    """
    if not isinstance(template, dict) or set(template) != set(_MANIFEST_TEMPLATE_KEYS):
        raise HAIError(E_SCHEMA)
    S.AUDIT_ID(template["audit_id"])
    S.UTC(template["created_at_utc"])
    S.C40(template["candidate"])
    S.HASH64(template["package_sha256"])
    S.AUTH(template["authorization_ref"])
    _PROFILE_LITERAL(template["profile"])
    return template


def validate(schema_id: str, doc: Any) -> Any:
    """Validate ``doc`` against the closed schema named by ``schema_id``."""
    entry = _DOCUMENTS.get(schema_id)
    if entry is None:
        raise HAIError(E_SCHEMA)
    validator, constraints = entry
    return S.validate_document(validator, doc, constraints=constraints)
