"""Shared fixtures for the hard-audit-v2 synthetic suite.

Everything here is synthetic. Seeds marked RFC are published test vectors, not
production keys. No live state, environment or provider material is touched.
"""
from __future__ import annotations

import base64
import hashlib
import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "..", "tools", "hard-audit-v2"))

from haiv2 import cj2, crypto, runtime, schemas_v2  # noqa: E402

PK44 = base64.b64encode(b"\x00" * 32).decode("ascii")
SIG88 = base64.b64encode(b"\x00" * 64).decode("ascii")

H64 = "aa" * 32
H64B = "bb" * 32
H64C = "cc" * 32
H64D = "d1" * 32
H64E = "e1" * 32
# Immutable historical ledger baseline digest: the historical-index member and
# the typed history anchor both carry this across every later attempt.
HISTORY_BASELINE = "b0" * 32
# Distinct per-attempt immediate-predecessor ledger digests (never the baseline).
_ATTEMPT_PRED_DIGEST = {1: "f1" * 32, 2: "f2" * 32, 3: "f3" * 32}
C40 = "dd" * 20
C40B = "ee" * 20
HEX32 = "11" * 16
AUDIT = "AUDIT-" + "22" * 16
AUTH = "user-message-2026-09-30-LIVE-T18-VALIDATION-C171"
AUTH_SYNTH = "SYNTHETIC_AUTH_V2"
UTC = "2026-10-03T00:00:00Z"
UTC20 = "2026-10-03T00:00:00Z"  # exactly 20 chars

# Trusted frozen boundary schedule (a Monday) and its prescribed windows.
BOUNDARY = "2026-10-05T00:00:00Z"
PRE_LOWER = "2026-10-04T23:58:00Z"
PRE_UPPER = "2026-10-04T23:58:01Z"
POST_LOWER = "2026-10-05T00:00:10Z"
POST_UPPER = "2026-10-05T00:00:11Z"
SESSION_CREATED = "2026-10-04T23:00:00Z"
RECORDED = "2026-10-04T23:00:00Z"
RUN_ID = "11" * 16
SOURCE_CLOCK_BINDING = H64D

# Published RFC 8032 test seed (public test vector, not a production key).
RFC3_SEED = "c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7"


def observed_runtime(**overrides):
    """A synthetic *observed* runtime anchor.

    The real host always reports ``PYTHON_CRYPTO_RUNTIME_CLOSURE_BLOCKED``; no
    supplied boolean/string can close it. Tests exercise the semantic engine via
    ``verifier.verify_semantics``; the operational path always refuses admission.
    """
    fields = dict(
        verifier_source_sha256=H64,
        script_sha256=H64,
        verifier_executable_sha256=H64,
        interpreter_sha256=H64,
        dependencies_manifest_sha256=H64,
        runtime_version="cpython-3.12.10",
        os_name="darwin",
        arch="arm64",
        closure_status=runtime.CLOSURE_BLOCKED,
    )
    fields.update(overrides)
    return runtime.ObservedRuntime(**fields)


def manifest(profile="INCIDENT", **overrides):
    names = list(schemas_v2.PROFILE_MEMBERS[profile])
    files = []
    for name in names:
        schema_id, purpose = schemas_v2.ROLE_TABLE[name]
        files.append(
            {
                "logical_name": name,
                "relative_path": name,
                "sha256": H64,
                "byte_size": 16,
                "media_type": "application/json",
                "schema_id": schema_id,
                "purpose": purpose,
                "sensitivity": "sanitized",
                "source_record_sha256": H64B,
                "candidate": C40,
                "package_sha256": H64C,
                "authorization_ref": AUTH,
            }
        )
    doc = {
        "manifest_version": 2,
        "audit_id": AUDIT,
        "created_at_utc": UTC,
        "candidate": C40,
        "package_sha256": H64C,
        "authorization_ref": AUTH,
        "profile": profile,
        "schema_id": "HAI_MANIFEST_V2",
        "closure_scheme": "EXTERNAL_CJ_BASE64_V2",
        "files": files,
        "total_files": len(files),
        "total_bytes": sum(f["byte_size"] for f in files),
    }
    doc.update(overrides)
    return doc


def identity(**overrides):
    doc = {
        "candidate": C40,
        "package_sha256": H64C,
        "authorization_ref": AUTH,
        "status": "C_UNCHANGED",
        "baseline_go": 5,
        "baseline_or": 7,
        "reserve_micro": 630784,
        "prior_index_sha256": H64,
    }
    doc.update(overrides)
    return doc


def history(**overrides):
    entries = []
    for ordinal, (case, target) in enumerate(schemas_v2.HISTORY_CASES, start=1):
        entries.append(
            {
                "ordinal": ordinal,
                "case": case,
                "target": target,
                "record_sha256": H64,
                "original_signature_receipt_sha256": H64B,
                "verification_receipt_sha256": H64C,
                "time_utc": UTC,
                "result": "PASS",
                "scheme": "LEGACY_HMAC_RECEIPT_ONLY",
            }
        )
    doc = {
        "candidate": C40,
        "package_sha256": H64C,
        "prior_ledger_sha256": HISTORY_BASELINE,
        "prior_pass_count": 9,
        "entries": entries,
    }
    doc.update(overrides)
    return doc


def legacy_anchors():
    """The nine ordered approved legacy receipt anchors (candidate/package bound)."""
    return tuple(
        {**entry, "candidate": C40, "package_sha256": H64C} for entry in history()["entries"]
    )


def sourceclock(**overrides):
    proofs = []
    for symbol, klass in schemas_v2._SYMBOL_CLASS:
        proofs.append(
            {
                "symbol": symbol,
                "blob_sha256": H64,
                "line_start": 1,
                "line_end": 2,
                "class": klass,
            }
        )
    doc = {
        "candidate": C40,
        "package_sha256": H64C,
        "human_source_review_binding": SOURCE_CLOCK_BINDING,
        "proofs": proofs,
    }
    doc.update(overrides)
    return doc


def incident(state="PENDING_HARD_AUDIT_ISOLATION", gate_state="PENDING", **overrides):
    gates = [{"gate": i, "state": gate_state, "proof": H64} for i in range(1, 9)]
    doc = {
        "audit_id": AUDIT,
        "incident_anchor": H64,
        "state": state,
        "gates": gates,
        "local_inventory_complete": True,
        "historical_scope_classified": True,
        "inventory": [H64],
        "go_state": "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE",
        "or_state": "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE",
        "or_policy": "INACTIVE_NATIVE_UNSET_ONLY",
    }
    doc.update(overrides)
    return doc


def ledger(**overrides):
    doc = {
        "audit_id": AUDIT,
        "authorization_ref": AUTH,
        "candidate": C40,
        "package_sha256": H64C,
        "run_id": RUN_ID,
        "recorded_at_utc": RECORDED,
        "case_id": "SAME_SESSION_BOUNDARY",
        "prior_ledger_sha256": H64,
        "nine_index_sha256": H64,
        "latest_pair_payload_sha256": H64B,
        "baseline_go": 5,
        "baseline_or": 7,
        "new_go": 2,
        "new_or": 0,
        "cumulative_go": 7,
        "cumulative_or": 7,
        "attempts": 1,
        "pair_post_counts": [2],
        "phase_chain": [H64B],
        "prior_pass_count": 9,
        "reserve_micro": 630784,
        "or_known_nano": 1922480,
        "or_known_count": 6,
        "or_unknown_count": 1,
        "actual_or": None,
        # A pair with two observed COMPLETE costs (zero) contributes two known
        # costs; the baseline five remain unknown. Never "known count 0".
        "go_known_count": 2,
        "go_unknown_count": 5,
        "go_known_nano": 0,
        "go_cost_state": "KNOWN_SUBTOTAL",
        "actual_go": None,
        "quota_units": "UNKNOWN",
    }
    doc.update(overrides)
    return doc


def ledger_predecessor(**overrides):
    """Typed immutable external ledger predecessor baseline (synthetic)."""
    doc = {
        "ledger_sha256": H64,
        "audit_id": AUDIT,
        "candidate": C40,
        "package_sha256": H64C,
        "run_id": RUN_ID,
        "cumulative_go": 5,
        "cumulative_or": 7,
        "attempts": 0,
        "known_count": 0,
        "known_nano": None,
        "pair_post_counts": [],
        "phase_chain": [],
    }
    doc.update(overrides)
    return doc


def ledger_phase_record(**overrides):
    """Typed externally approved appended ledger phase record (synthetic)."""
    doc = {
        "record_sha256": H64B,
        "phase": "PAIR_ATTEMPT",
        "audit_id": AUDIT,
        "candidate": C40,
        "package_sha256": H64C,
        "new_go": 2,
        "new_or": 0,
        "attempts": 1,
        "pair_post_counts": [2],
    }
    doc.update(overrides)
    return doc


def signatures(**overrides):
    proofs = []
    for name in ("cumulative-ledger.json", "go-boundary.json"):
        proofs.append(
            {
                "payload_name": name,
                "algorithm": "ED25519_PURE",
                "signer_id": "audit-run-" + "33" * 16,
                "scope": "Go",
                "audit_id": AUDIT,
                "run_id": HEX32,
                "case_id": "SAME_SESSION_BOUNDARY",
                "candidate": C40,
                "package_sha256": H64C,
                "boundary_utc": UTC20,
                "created_utc": UTC,
                "payload_sha256": H64,
                "public_key": PK44,
                "signature": SIG88,
            }
        )
    doc = {
        "signer_id": "audit-run-" + "33" * 16,
        "scope": "Go",
        "audit_id": AUDIT,
        "run_id": HEX32,
        "case_id": "SAME_SESSION_BOUNDARY",
        "candidate": C40,
        "package_sha256": H64C,
        "boundary_utc": UTC20,
        "created_utc": UTC,
        "public_key": PK44,
        "public_key_sha256": H64,
        "proofs": proofs,
    }
    doc.update(overrides)
    return doc


def provider(**overrides):
    doc = {
        "audit_id": AUDIT,
        "incident_utc": UTC,
        "states": [
            {
                "provider": "OPENCODE_GO",
                "state": "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE",
                "source_type": "UNKNOWN",
                "proof_refs": [],
                "evidence_scope": "GO_FILE_ENV_PROCESS",
            },
            {
                "provider": "OPENROUTER",
                "state": "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE",
                "source_type": "UNKNOWN",
                "proof_refs": [],
                "evidence_scope": "OR_INACTIVE_ONLY",
            },
        ],
        "proofs": [],
    }
    doc.update(overrides)
    return doc


def provider_proof(proof_id, provider, event, receipt, *, event_utc=UTC, authenticator="AUTH_OWNER_INVENTORY_V2", read_scope="FILE_PROVENANCE_METADATA_ONLY", incident_sha256=H64, process_ref=None):
    return {
        "proof_id": proof_id,
        "provider": provider,
        "event": event,
        "event_utc": event_utc,
        "receipt_sha256": receipt,
        "authenticator": authenticator,
        "read_scope": read_scope,
        "incident_sha256": incident_sha256,
        "process_ref": process_ref,
    }


def replacement_authority(doc, bindings=None):
    """Typed external provider replacement authority (synthetic).

    Derived only from receipt digests and the approved relationship codes; the
    actual old/new key VALUES are never represented. The fresh process and the
    old auditor tree are distinct opaque refs, bound to the correct role events.
    """
    by_event = {proof["event"]: proof for proof in doc["proofs"]}
    return {
        "audit_id": doc["audit_id"],
        "incident_utc": doc["incident_utc"],
        "incident_sha256": H64,
        "process_ref": by_event["FRESH_GO_PROCESS_CREATED"]["process_ref"],
        "old_auditor_tree_ref": by_event["OLD_AUDIT_TREE_TERMINATED"]["process_ref"],
        "key_revoked_receipt_sha256": by_event["GO_KEY_REVOKED"]["receipt_sha256"],
        "key_created_receipt_sha256": by_event["GO_KEY_CREATED"]["receipt_sha256"],
        "subject_relationship": "SUCCESSOR_FRESH_PROCESS_OF_CREATED_KEY",
        "persistence_assessment": "NO_FILE_CREDENTIAL_PERSISTENCE",
        "swap_assessed": True,
        "native_policy_persisted": False,
    }


def provider_go_gate():
    """An affirmative authenticated provider frame plus its external bindings."""
    r1 = "a1" * 32
    r2 = "a2" * 32
    proofs = [
        provider_proof("b1" * 16, "OPENCODE_GO", "NO_FILE_CREDENTIAL_STORAGE", r1),
        provider_proof(
            "b2" * 16,
            "OPENROUTER",
            "OR_INACTIVE",
            r2,
            authenticator="AUTH_PROVIDER_ADMIN_V2",
        ),
    ]
    doc = {
        "audit_id": AUDIT,
        "incident_utc": UTC,
        "states": [
            {
                "provider": "OPENCODE_GO",
                "state": "PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE",
                "source_type": "ENV_ONLY",
                "proof_refs": [r1],
                "evidence_scope": "GO_FILE_ENV_PROCESS",
            },
            {
                "provider": "OPENROUTER",
                "state": "PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE",
                "source_type": "ENV_ONLY",
                "proof_refs": [r2],
                "evidence_scope": "OR_INACTIVE_ONLY",
            },
        ],
        "proofs": proofs,
    }
    bindings = tuple(dict(proof) for proof in proofs)
    return doc, bindings


# The full external request-receipt fact tuple compared by the verifier.
# Run-context keys are supplied from the signed Go RUN document; per-request
# keys from the request document.
RUN_BINDING_KEYS = (
    "audit_id",
    "authorization_ref",
    "candidate",
    "package_sha256",
    "run_id",
    "recorded_at_utc",
    "case_id",
)

REQUEST_ANCHOR_KEYS = (
    "post_index",
    "request_id",
    "core_uuid",
    "session_pseudo",
    "generation",
    "target",
    "session_existed",
    "decision",
    "receipt_state",
    "missing_flags",
    "router_admission_utc",
    "precision",
    "router_interval",
    "dispatch_interval",
    "dispatch_utc",
    "source",
    "kind",
    "state",
    "current_band",
    "source_receipt_sha256",
    "status",
    "commit",
    "error",
    "completion_utc",
    "actual_post",
    "retry_count",
    "fallback_count",
    "app_dispatch_count",
    "source_upper",
    "semantic_lower",
    "usage",
    "cost",
    "quota",
)


def request_receipt(go_doc, request_doc):
    receipt = {key: go_doc[key] for key in RUN_BINDING_KEYS}
    receipt.update({key: request_doc[key] for key in REQUEST_ANCHOR_KEYS})
    return receipt


def request_receipts(go_doc):
    return tuple(request_receipt(go_doc, request) for request in go_doc["requests"])


SIGNATURE_BINDING_KEYS = (
    "signer_id",
    "scope",
    "audit_id",
    "run_id",
    "case_id",
    "candidate",
    "package_sha256",
    "boundary_utc",
    "created_utc",
    "public_key",
    "public_key_sha256",
)


def signature_binding(signatures_doc):
    return {key: signatures_doc[key] for key in SIGNATURE_BINDING_KEYS}


def incident_approval(gate_proofs, inventory_ref=H64, incident_anchor=H64):
    """Typed synthetic external containment approval (8 distinct gate records)."""
    from haiv2 import verifier

    gate_records = tuple(
        {
            "gate": index,
            "state": "PASS",
            "proof": proof,
            "purpose": "INCIDENT_CONTAINMENT_GATE",
            "audit_id": AUDIT,
            "incident_anchor": incident_anchor,
        }
        for index, proof in enumerate(gate_proofs, start=1)
    )
    inventory_records = (
        {
            "inventory_ref": inventory_ref,
            "purpose": "INCIDENT_CONTAINMENT_INVENTORY",
            "audit_id": AUDIT,
            "incident_anchor": incident_anchor,
        },
    )
    receipt = human_receipt(
        input_sha256=incident_anchor,
        approval_scope="INCIDENT_EVIDENCE",
        independence="AUTHOR_INDEPENDENT",
        verdict="PASS",
    )
    return verifier.IncidentApproval(
        gate_records=gate_records,
        inventory_records=inventory_records,
        human_receipt=receipt,
    )


def report(**overrides):
    checks = [{"check": name, "result": "PASS"} for name in schemas_v2.REPORT_CHECKS]
    doc = {
        "schema_id": "HAI_VERIFIER_REPORT_V2",
        "verifier_source_sha256": H64,
        "script_sha256": H64,
        "verifier_executable_sha256": H64,
        "interpreter_sha256": H64,
        "dependencies_manifest_sha256": H64,
        "verifier_version": "HAIV-2.0.0",
        "execution_kind": "CPYTHON_SCRIPT",
        "runtime_version": "cpython-3.12.10",
        "platform_os": "darwin",
        "platform_arch": "arm64",
        "manifest_sha256": H64,
        "manifest_state": "VALID",
        "input_digest": H64,
        "report_sha256": H64,
        "exit_code": 0,
        "result": "PASS",
        "checks": checks,
        "error_codes": [],
    }
    doc.update(overrides)
    return doc


def human_receipt(**overrides):
    doc = {
        "reviewer_id": HEX32,
        "input_sha256": H64,
        "approval_scope": "TOOL_SOURCE",
        "independence": "AUTHOR_INDEPENDENT",
        "verdict": "INCONCLUSIVE",
        "critical": 0,
        "important": 0,
        "decision_utc": UTC,
        "findings": [],
    }
    doc.update(overrides)
    return doc


UUID = "12345678-1234-1234-1234-123456789abc"


def request(**overrides):
    doc = {
        "post_index": 1,
        "request_id": HEX32,
        "core_uuid": UUID,
        "session_pseudo": H64,
        "generation": 1,
        "target": "OPENCODE_GO",
        "session_existed": False,
        "decision": "NEW_SESSION",
        "receipt_state": "COMPLETE",
        "missing_flags": [],
        "router_admission_utc": PRE_LOWER,
        "precision": "RFC3339_SECONDS",
        "router_interval": {"lower": PRE_LOWER, "upper": PRE_UPPER},
        "dispatch_interval": {"lower": PRE_LOWER, "upper": PRE_UPPER},
        "source": "DISPATCH_RECEIPT",
        "kind": "DERIVED_SECOND_INTERVAL",
        "state": "VALID",
        "dispatch_utc": PRE_LOWER,
        "current_band": "PEAK",
        "source_receipt_sha256": H64,
        "status": "COMPLETED",
        "commit": "YES",
        "error": None,
        "completion_utc": PRE_UPPER,
        "actual_post": 1,
        "retry_count": 0,
        "fallback_count": 0,
        "app_dispatch_count": 1,
        "source_upper": 1,
        "semantic_lower": 1,
        "usage": {
            "state": "COMPLETE",
            "prompt_tokens": 0,
            "completion_tokens": 0,
            "total_tokens": 0,
            "cache_tokens": 0,
        },
        "cost": {"state": "COMPLETE", "cost_nano": 0, "observed": True},
        "quota": {"state": "UNKNOWN", "quota_units": None, "units": "UNKNOWN", "observed": False},
        "wire_ack": None,
        "independent_wire_count": None,
    }
    doc.update(overrides)
    return doc


def request_post(**overrides):
    doc = request(
        post_index=2,
        request_id="22" * 16,
        session_existed=True,
        decision="BINDING_REUSE",
        router_admission_utc=POST_LOWER,
        router_interval={"lower": POST_LOWER, "upper": POST_UPPER},
        dispatch_interval={"lower": POST_LOWER, "upper": POST_UPPER},
        dispatch_utc=POST_LOWER,
        completion_utc=POST_UPPER,
    )
    doc.update(overrides)
    return doc


def go(**overrides):
    doc = {
        "audit_id": AUDIT,
        "authorization_ref": AUTH,
        "candidate": C40,
        "package_sha256": H64C,
        "run_id": RUN_ID,
        "recorded_at_utc": RECORDED,
        "case_id": "SAME_SESSION_BOUNDARY",
        "target": "OPENCODE_GO",
        "boundary_utc": BOUNDARY,
        "core_epoch": UUID,
        "session_hmac": H64,
        "session_created_utc": SESSION_CREATED,
        "ttl_seconds": 86400,
        "pair_attempt": 1,
        "provider_post_count": 2,
        "cumulative_go": 7,
        "requests": [request(), request_post()],
        "observation": "COMPLETE",
    }
    doc.update(overrides)
    return doc


def manifest_for_members(profile, member_bytes):
    """Build a manifest whose entries match the actual member bytes."""
    names = list(schemas_v2.PROFILE_MEMBERS[profile])
    files = []
    for name in names:
        schema_id, purpose = schemas_v2.ROLE_TABLE[name]
        data = member_bytes[name]
        files.append(
            {
                "logical_name": name,
                "relative_path": name,
                "sha256": hashlib.sha256(data).hexdigest(),
                "byte_size": len(data),
                "media_type": "application/json",
                "schema_id": schema_id,
                "purpose": purpose,
                "sensitivity": "sanitized",
                "source_record_sha256": H64B,
                "candidate": C40,
                "package_sha256": H64C,
                "authorization_ref": AUTH,
            }
        )
    return {
        "manifest_version": 2,
        "audit_id": AUDIT,
        "created_at_utc": UTC,
        "candidate": C40,
        "package_sha256": H64C,
        "authorization_ref": AUTH,
        "profile": profile,
        "schema_id": "HAI_MANIFEST_V2",
        "closure_scheme": "EXTERNAL_CJ_BASE64_V2",
        "files": files,
        "total_files": len(files),
        "total_bytes": sum(f["byte_size"] for f in files),
    }


def synthetic_bundle():
    """A complete SYNTHETIC profile envelope with exact member bytes."""
    from haiv2 import wire

    member_bytes = {
        "approved-a.json": cj2.dumps({"fixture": "a"}),
        "approved-b.json": cj2.dumps({"fixture": "b"}),
    }
    manifest = manifest_for_members("SYNTHETIC", member_bytes)
    envelope = wire.build_envelope(manifest, list(member_bytes.items()))
    return envelope, member_bytes


def incident_bundle():
    """A structurally valid INCIDENT profile envelope (pending, unresolved)."""
    from haiv2 import wire

    member_bytes = {
        "candidate-identity.json": cj2.dumps(identity()),
        "provider-provenance.json": cj2.dumps(provider()),
        "historical-index.json": cj2.dumps(history()),
        "incident-closure.json": cj2.dumps(incident()),
        "source-clock-provenance.json": cj2.dumps(sourceclock()),
    }
    manifest = manifest_for_members("INCIDENT", member_bytes)
    envelope = wire.build_envelope(manifest, list(member_bytes.items()))
    return envelope, member_bytes


def incident_contained(gate_proofs):
    """A contained incident document whose eight gates use distinct proofs."""
    doc = incident(
        state="AUDIT_SCOPE_INCIDENT_CONTAINED",
        gate_state="PASS",
        go_state="PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE",
        or_state="PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE",
    )
    doc["gates"] = [
        {"gate": index, "state": "PASS", "proof": proof}
        for index, proof in enumerate(gate_proofs, start=1)
    ]
    return doc


_ATTEMPT_COUNTS = {1: (2,), 2: (1, 2), 3: (1, 2, 2)}
_ATTEMPT_RECORD_SHA = {1: H64B, 2: H64C, 3: H64E}


def _attempt_continuity(attempt):
    """Typed external ledger continuity for a synthetic attempt 1/2/3.

    The *immutable history anchor* pins the original 0-attempt baseline and never
    changes between attempts; the *immediate predecessor* and the single
    appended phase record carry the approved suffix transition.
    """
    counts = _ATTEMPT_COUNTS[attempt]
    shas = [_ATTEMPT_RECORD_SHA[i] for i in range(1, attempt + 1)]
    records = tuple(
        ledger_phase_record(
            record_sha256=shas[i - 1], new_go=counts[i - 1], attempts=1, pair_post_counts=[counts[i - 1]]
        )
        for i in range(1, attempt + 1)
    )
    pred_digest = _ATTEMPT_PRED_DIGEST[attempt]
    if attempt == 1:
        pred = ledger_predecessor(ledger_sha256=pred_digest)
    else:
        prev = counts[: attempt - 1]
        pred = ledger_predecessor(
            ledger_sha256=pred_digest,
            attempts=attempt - 1,
            cumulative_go=5 + sum(prev),
            pair_post_counts=list(prev),
            known_count=sum(prev),
            known_nano=0,
            phase_chain=shas[: attempt - 1],
        )
    anchor = ledger_predecessor(
        ledger_sha256=HISTORY_BASELINE,
        attempts=0,
        cumulative_go=5,
        pair_post_counts=[],
        known_count=0,
        known_nano=None,
        phase_chain=[],
    )
    return pred, records, shas, sum(counts), anchor


def go_boundary_bundle(gate_proofs=None, attempt=1, run_id=RUN_ID):
    """A complete, internally consistent GO_BOUNDARY profile envelope.

    All trust anchors are *synthetic* (RFC seed + synthetic external bindings):
    the real external proofs/approvals remain pending. ``attempt`` selects the
    synthetic pair attempt (1..3) with full typed ledger continuity. ``run_id``
    relabels the whole submitted RUN context for replay negatives.
    """
    from haiv2 import wire

    counts = _ATTEMPT_COUNTS[attempt]
    pred, records, shas, new_go_total, anchor = _attempt_continuity(attempt)
    known = sum(counts[: attempt - 1])
    go_doc = go(run_id=run_id, pair_attempt=attempt, cumulative_go=5 + new_go_total)
    go_bytes = cj2.dumps(go_doc)
    ledger_doc = ledger(
        run_id=run_id,
        prior_ledger_sha256=pred["ledger_sha256"],
        attempts=attempt,
        pair_post_counts=list(counts),
        new_go=new_go_total,
        cumulative_go=5 + new_go_total,
        latest_pair_payload_sha256=hashlib.sha256(go_bytes).hexdigest(),
        phase_chain=list(shas),
        go_known_count=known + 2,
        go_unknown_count=(5 + new_go_total) - (known + 2),
        go_known_nano=0,
        go_cost_state="KNOWN_SUBTOTAL",
    )
    ledger_bytes = cj2.dumps(ledger_doc)

    public = crypto.public_from_seed(RFC3_SEED)
    public_raw = base64.b64decode(public)
    created = UTC
    proofs = []
    for name, payload in (
        ("cumulative-ledger.json", ledger_bytes),
        ("go-boundary.json", go_bytes),
    ):
        proofs.append(
            {
                "payload_name": name,
                "algorithm": "ED25519_PURE",
                "signer_id": "audit-run-" + "33" * 16,
                "scope": "Go",
                "audit_id": AUDIT,
                "run_id": run_id,
                "case_id": "SAME_SESSION_BOUNDARY",
                "candidate": C40,
                "package_sha256": H64C,
                "boundary_utc": BOUNDARY,
                "created_utc": created,
                "payload_sha256": hashlib.sha256(payload).hexdigest(),
                "public_key": public,
                "signature": crypto.sign_with_seed(RFC3_SEED, crypto.DOMAIN + b"\x00" + payload),
            }
        )
    signatures_doc = {
        "signer_id": "audit-run-" + "33" * 16,
        "scope": "Go",
        "audit_id": AUDIT,
        "run_id": run_id,
        "case_id": "SAME_SESSION_BOUNDARY",
        "candidate": C40,
        "package_sha256": H64C,
        "boundary_utc": BOUNDARY,
        "created_utc": created,
        "public_key": public,
        "public_key_sha256": hashlib.sha256(public_raw).hexdigest(),
        "proofs": proofs,
    }

    if gate_proofs is None:
        gate_proofs = tuple(format(index, "02x") * 32 for index in range(1, 9))
    provider_doc, bindings = provider_go_gate()
    incident_doc = incident_contained(gate_proofs)
    member_bytes = {
        "candidate-identity.json": cj2.dumps(identity()),
        "provider-provenance.json": cj2.dumps(provider_doc),
        "historical-index.json": cj2.dumps(history()),
        "incident-closure.json": cj2.dumps(incident_doc),
        "source-clock-provenance.json": cj2.dumps(sourceclock()),
        "cumulative-ledger.json": ledger_bytes,
        "go-boundary.json": go_bytes,
        "signatures.json": cj2.dumps(signatures_doc),
    }
    manifest = manifest_for_members("GO_BOUNDARY", member_bytes)
    envelope = wire.build_envelope(manifest, list(member_bytes.items()))
    extras = {
        "signature_binding": signature_binding(signatures_doc),
        "provider_bindings": bindings,
        "incident_utc": UTC,
        "incident_sha256": H64,
        "legacy_anchors": legacy_anchors(),
        "incident_approval": incident_approval(gate_proofs),
        "trusted_boundary_utc": BOUNDARY,
        "trusted_boundary_weekday": 0,
        "trusted_band": "PEAK",
        "trusted_source_clock_binding": SOURCE_CLOCK_BINDING,
        # Full typed source-clock authority (all four proofs + context).
        "source_clock_authority": sourceclock(),
        "request_receipts": request_receipts(go_doc),
        # Typed external ledger continuity: an immutable history anchor separate
        # from the immediate predecessor, plus the approved suffix record.
        "ledger_predecessor": pred,
        "ledger_history_anchor": anchor,
        "ledger_phase_records": (records[-1],),
        "ledger_predecessor_sha256": pred["ledger_sha256"],
        "ledger_phase_chain": tuple(shas),
        "ledger_nine_index_sha256": H64,
        "ledger_baseline_known_count": 0,
        "ledger_baseline_known_nano": 0,
    }
    return envelope, member_bytes, extras


def go_boundary_attempt_bundle(attempt):
    """Full GO_BOUNDARY (8 members) for synthetic pair attempt 2 or 3."""
    return go_boundary_bundle(attempt=attempt)
