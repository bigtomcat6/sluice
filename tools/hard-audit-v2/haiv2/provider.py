"""Task H: provider isolation frame and proof verification.

The provider frame describes exactly two ordered states (Go then OR) and a
bounded set of proofs. Structural validation is closed; *authenticity* is only
ever checked against external approved authenticated receipts supplied by Main
and never against self-reported hashes or booleans.

An external binding is the *entire* approved fact tuple for a receipt
(provider, event, event_utc, authenticator, read_scope, incident_sha256,
process_ref). A bare receipt hash is never enough: the whole tuple must match
the proof, so a re-used or re-labelled receipt cannot authenticate a different
event.

State semantics are fail-closed:

* ``PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE`` requires at least one
  authenticated affirmative scope proof; an empty proof set is never a pass.
* ``PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT`` requires the complete
  authenticated replacement chain (revocation before creation, native
  ephemeral injection, old tree termination, no file/env persistence) in
  temporal order after the incident.
* unresolved OR states require ``OR_INACTIVE_ONLY`` evidence and an
  authenticated ``OR_INACTIVE``/``OR_ENV_UNSET`` proof.
* unresolved Go states are structurally representable but can never satisfy the
  GO_BOUNDARY paid gate (``require_go_gate=True``).

No current real key action is performed and no old process, environment or
credential store is ever inspected here.
"""
from __future__ import annotations

from typing import Any, Iterable

from . import schemas_v2
from .errors import E_PROVENANCE, HAIError
from .timeutil import parse_utc_ns

FRAME_SCHEMA_ID = "PROVIDER_PROVENANCE_V2"

UNRESOLVED_STATES = frozenset(
    {
        "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE",
        "PROVIDER_CREDENTIAL_ROTATION_REQUIRED",
    }
)
AFFIRMATIVE_STATES = frozenset(
    {
        "PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE",
        "PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT",
    }
)
REPLACEMENT_EVENTS = frozenset({"GO_KEY_CREATED", "FRESH_GO_PROCESS_CREATED"})
TERMINATION_EVENTS = frozenset({"OLD_AUDIT_TREE_TERMINATED"})
PROCESS_EVENTS = schemas_v2.PROCESS_EVENTS

# Mandatory authenticated replacement chain for a post-incident replacement.
# BOTH GO_KEY_CREATED and FRESH_GO_PROCESS_CREATED are required: a created key
# that was never used by a fresh process does not establish replacement.
REPLACEMENT_CHAIN = (
    "GO_KEY_REVOKED",
    "GO_KEY_CREATED",
    "FRESH_GO_PROCESS_CREATED",
    "NATIVE_EPHEMERAL_INJECTION",
    "OLD_AUDIT_TREE_TERMINATED",
    "NO_FILE_CREDENTIAL_STORAGE",
    "NO_PROCESS_ENV_READ",
)
OR_AFFIRMATIVE_EVENTS = frozenset({"OR_ENV_UNSET", "OR_INACTIVE"})
SCOPE_AFFIRMATIVE_EVENTS = frozenset(
    {"NO_FILE_CREDENTIAL_STORAGE", "NO_PROCESS_ENV_READ", "OR_INACTIVE", "OR_ENV_UNSET"}
)

_BINDING_KEYS = (
    "provider",
    "event",
    "event_utc",
    "authenticator",
    "read_scope",
    "incident_sha256",
    "process_ref",
)

# Minimum Go replacement runbook (fixed ordered codes; no free text).
GO_REPLACEMENT_RUNBOOK: tuple[str, ...] = (
    "REVOKE_OLD_GO_KEY",
    "CREATE_FRESH_GO_KEY",
    "FRESH_GO_PROCESS_CREATED",
    "NATIVE_EPHEMERAL_INJECTION",
    "OLD_AUDIT_TREE_TERMINATED",
    "NO_FILE_CREDENTIAL_STORAGE",
    "NO_PROCESS_ENV_READ",
    "OR_ENV_UNSET_OR_INACTIVE",
)


def validate_frame(document: dict[str, Any]) -> dict[str, Any]:
    """Closed structural validation plus referential integrity."""
    schemas_v2.validate(FRAME_SCHEMA_ID, document)
    receipt_hashes = {proof["receipt_sha256"] for proof in document["proofs"]}
    for state in document["states"]:
        for ref in state["proof_refs"]:
            if ref not in receipt_hashes:
                raise HAIError(E_PROVENANCE)
        if state["provider"] == "OPENROUTER" and state["state"] in UNRESOLVED_STATES:
            # An unresolved OR may only be carried as an inactive native-unset
            # observation, never as a claimed credential replacement.
            if state["evidence_scope"] != "OR_INACTIVE_ONLY":
                raise HAIError(E_PROVENANCE)
        if state["provider"] == "OPENCODE_GO" and state["state"] in UNRESOLVED_STATES:
            if state["evidence_scope"] not in ("GO_FILE_ENV_PROCESS", "GO_REPLACEMENT_CHAIN"):
                raise HAIError(E_PROVENANCE)
    return document


def _binding_map(external_bindings: Iterable[Any]) -> dict[str, dict[str, Any]]:
    """Build receipt -> full approved tuple, rejecting bare hashes."""
    bindings: dict[str, dict[str, Any]] = {}
    for binding in external_bindings:
        if not isinstance(binding, dict):
            raise HAIError(E_PROVENANCE)
        if any(key not in binding for key in _BINDING_KEYS):
            raise HAIError(E_PROVENANCE)
        receipt = binding.get("receipt_sha256")
        if not isinstance(receipt, str) or receipt in bindings:
            raise HAIError(E_PROVENANCE)
        bindings[receipt] = binding
    return bindings


def _authenticate_proofs(document: dict[str, Any], bindings: dict[str, dict[str, Any]]) -> None:
    for proof in document["proofs"]:
        binding = bindings.get(proof["receipt_sha256"])
        if binding is None:
            raise HAIError(E_PROVENANCE)
        for key in _BINDING_KEYS:
            if binding[key] != proof[key]:
                raise HAIError(E_PROVENANCE)


def _state_proofs(state: dict[str, Any], proofs: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Proofs for a state: scoped to the *same provider* and to the state refs.

    Filtering on the receipt digest alone would let a Go state be satisfied by an
    authenticated OR receipt (and vice versa); the provider/incident association
    is part of the binding, so it is re-applied here.
    """
    refs = set(state["proof_refs"])
    return [
        proof
        for proof in proofs
        if proof["provider"] == state["provider"] and proof["receipt_sha256"] in refs
    ]


def _check_replacement_chain(
    state: dict[str, Any],
    state_proofs: list[dict[str, Any]],
    incident_utc: str | None,
    authority: dict[str, Any] | None,
    audit_id: str,
) -> None:
    if state["source_type"] != "ENV_ONLY":
        # Replacement is only established with an ENV_ONLY source.
        raise HAIError(E_PROVENANCE)
    # The incident instant and the separate typed authority are mandatory: a
    # replacement claim cannot be green without independently approved incident
    # context, subject relationship and persistence assessment.
    if incident_utc is None or authority is None:
        raise HAIError(E_PROVENANCE)
    schemas_v2.validate("HAI_PROVIDER_REPLACEMENT_AUTHORITY_V2", authority)
    if authority["audit_id"] != audit_id:
        raise HAIError(E_PROVENANCE)
    if authority["incident_utc"] != incident_utc:
        raise HAIError(E_PROVENANCE)
    if authority["subject_relationship"] not in schemas_v2.REPLACEMENT_SUBJECT_RELATIONS:
        raise HAIError(E_PROVENANCE)
    if authority["persistence_assessment"] not in schemas_v2.REPLACEMENT_PERSISTENCE:
        raise HAIError(E_PROVENANCE)
    # Policy flags are proven from the typed record, never self-asserted in the
    # frame or read from an arbitrary unvalidated dict.
    if authority["swap_assessed"] is not True:
        raise HAIError(E_PROVENANCE)
    if authority["native_policy_persisted"] is not False:
        raise HAIError(E_PROVENANCE)
    for proof in state_proofs:
        if proof["incident_sha256"] != authority["incident_sha256"]:
            raise HAIError(E_PROVENANCE)

    events = [proof["event"] for proof in state_proofs]
    for required in REPLACEMENT_CHAIN:
        if required not in events:
            raise HAIError(E_PROVENANCE)

    # Exact UTC chronology, integer nanoseconds (never truncated datetimes).
    def when(event: str) -> int:
        return min(parse_utc_ns(p["event_utc"]) for p in state_proofs if p["event"] == event)

    revoked = when("GO_KEY_REVOKED")
    created = when("GO_KEY_CREATED")
    fresh = when("FRESH_GO_PROCESS_CREATED")
    injected = when("NATIVE_EPHEMERAL_INJECTION")
    terminated = when("OLD_AUDIT_TREE_TERMINATED")
    incident = parse_utc_ns(incident_utc)
    if revoked <= incident or created <= incident:
        raise HAIError(E_PROVENANCE)
    if not (revoked < created < fresh and fresh <= injected <= terminated):
        raise HAIError(E_PROVENANCE)

    # Coherent role-bound process chain: the freshly created process, the
    # ephemeral injection and the created key all reference the one approved
    # fresh process; the revoked key and the terminated old auditor tree
    # reference the *old* auditor tree. Equating old and fresh is refused.
    def pref(event: str) -> frozenset[str]:
        return frozenset(p["process_ref"] for p in state_proofs if p["event"] == event)

    fresh_ref = authority["process_ref"]
    old_ref = authority["old_auditor_tree_ref"]
    if old_ref == fresh_ref:
        raise HAIError(E_PROVENANCE)
    if {fresh_ref} != pref("FRESH_GO_PROCESS_CREATED"):
        raise HAIError(E_PROVENANCE)
    if {fresh_ref} != pref("NATIVE_EPHEMERAL_INJECTION"):
        raise HAIError(E_PROVENANCE)
    if {fresh_ref} != pref("GO_KEY_CREATED"):
        raise HAIError(E_PROVENANCE)
    if {old_ref} != pref("OLD_AUDIT_TREE_TERMINATED"):
        raise HAIError(E_PROVENANCE)
    if {old_ref} != pref("GO_KEY_REVOKED"):
        raise HAIError(E_PROVENANCE)
    # Receipts bind the key lifecycle to its role process; the actual old/new
    # key VALUES are never representable or compared.
    revoked_receipts = {p["receipt_sha256"] for p in state_proofs if p["event"] == "GO_KEY_REVOKED"}
    created_receipts = {p["receipt_sha256"] for p in state_proofs if p["event"] == "GO_KEY_CREATED"}
    if authority["key_revoked_receipt_sha256"] not in revoked_receipts:
        raise HAIError(E_PROVENANCE)
    if authority["key_created_receipt_sha256"] not in created_receipts:
        raise HAIError(E_PROVENANCE)


def frame_state(document: dict[str, Any]) -> str:
    """Return ``UNRESOLVED`` if any state is unresolved, else ``AFFIRMATIVE``."""
    if any(state["state"] in UNRESOLVED_STATES for state in document["states"]):
        return "UNRESOLVED"
    return "AFFIRMATIVE"


def verify_frame(
    document: dict[str, Any],
    external_bindings: Iterable[Any],
    *,
    require_go_gate: bool = False,
    incident_utc: str | None = None,
    incident_sha256: str | None = None,
    audit_id: str | None = None,
    replacement_authority: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Authenticate frame proofs against full external approved bindings.

    ``external_bindings`` is a trusted collection (held by Main) of approved
    fact tuples. A self-consistent frame, a bare receipt hash, or an empty
    proof set can never satisfy the gate. The frame's incident time/anchor and
    audit id are compared against the external approved context, never trusted
    from the mutable frame document.
    """
    validate_frame(document)
    if audit_id is not None and document["audit_id"] != audit_id:
        raise HAIError(E_PROVENANCE)
    if incident_utc is not None and document["incident_utc"] != incident_utc:
        raise HAIError(E_PROVENANCE)
    if incident_sha256 is not None:
        for proof in document["proofs"]:
            if proof["incident_sha256"] != incident_sha256:
                raise HAIError(E_PROVENANCE)
    bindings = _binding_map(external_bindings)
    _authenticate_proofs(document, bindings)

    proofs = document["proofs"]
    for state in document["states"]:
        state_proofs = _state_proofs(state, proofs)
        provider = state["provider"]
        name = state["state"]

        if name == "PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT":
            _check_replacement_chain(
                state,
                state_proofs,
                incident_utc,
                replacement_authority,
                audit_id if audit_id is not None else document["audit_id"],
            )
        elif name == "PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE":
            # Affirmative authenticated scope proof required; empty is not a pass.
            if not state_proofs:
                raise HAIError(E_PROVENANCE)
            if not any(p["event"] in SCOPE_AFFIRMATIVE_EVENTS for p in state_proofs):
                raise HAIError(E_PROVENANCE)
            if provider == "OPENCODE_GO" and not any(
                p["read_scope"] in ("FILE_PROVENANCE_METADATA_ONLY", "PROCESS_TREE_METADATA_ONLY")
                for p in state_proofs
            ):
                raise HAIError(E_PROVENANCE)
        elif provider == "OPENROUTER" and name in UNRESOLVED_STATES:
            if require_go_gate and not any(p["event"] in OR_AFFIRMATIVE_EVENTS for p in state_proofs):
                raise HAIError(E_PROVENANCE)
        elif provider == "OPENCODE_GO" and name in UNRESOLVED_STATES:
            if require_go_gate:
                raise HAIError(E_PROVENANCE)

    if require_go_gate:
        go = document["states"][0]
        if go["provider"] != "OPENCODE_GO" or go["state"] not in AFFIRMATIVE_STATES:
            raise HAIError(E_PROVENANCE)
        if not go["proof_refs"]:
            raise HAIError(E_PROVENANCE)
    return document
