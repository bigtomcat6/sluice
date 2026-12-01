"""Task E: the controlled verifier.

The verifier accepts only immutable wire bytes or a pre-opened wire file
descriptor. It never accepts a path, directory, repository, glob, pattern or
callback. It emits a closed, content-free report: fixed status codes, hashes and
enums only, never values, source paths, payloads or locals.

Two entry points are deliberately separate:

* :func:`verify_semantics` runs the semantic checks (canonical wire, schemas,
  digests, signatures, provider tuples, Go time window, ledger continuity) and
  returns *check results only*. It can never emit a report with an operational
  PASS.
* :func:`verify_bytes` / :func:`verify_fd` are the **operational** admission
  path. They require a measured runtime whose closure is enforced by an external
  controlled boundary. This host cannot prove that closure, so the operational
  path always refuses admission (``E_ARCHITECTURE_FAILURE``); it never trusts a
  caller-supplied boolean/string and never turns an observed identity into a
  CLOSED state.

Trust anchors (external expected registry, the full pinned Ed25519 public
binding, external approved provider fact tuples, ordered legacy receipt anchors,
typed incident-containment approval and the trusted frozen boundary clock) come
from trusted Main/human configuration. The report cannot supply its own pins.

The report digest binds the report but is not proof of producer authentication.
"""
from __future__ import annotations

import datetime as _dt
import hashlib
import os
from dataclasses import dataclass, field
from typing import Any

from . import cj2, crypto, provider as provider_mod, runtime as runtime_mod, schemas_v2, wire
from .errors import (
    E_ARCHITECTURE_FAILURE,
    E_HARNESS,
    E_PROVENANCE,
    E_REVIEW_PENDING,
    E_SIGNATURE,
    E_TIME_PRECISION,
    HAIError,
)
from .timeutil import NS_PER_SECOND, parse_utc_ns, utc_weekday

VERIFIER_VERSION = "HAIV-2.0.0"
EXECUTION = "CPYTHON_SCRIPT"
REPORT_DOMAIN = b"HARD_AUDIT_VERIFIER_REPORT_V2"
REJECTED_INPUT_DOMAIN = b"HARD_AUDIT_REJECTED_INPUT_V2"

CHECKS = (
    "CANONICAL_WIRE",
    "EXACT_MEMBERS",
    "SCHEMAS",
    "ARTIFACT_PINS",
    "NEW_GO_ED25519",
    "PRIOR_RECEIPTS",
    "PROVIDER_GO_GATE",
    "TIME_BOUNDARY",
)

_IDENTITY_FIELDS = (
    "verifier_source_sha256",
    "script_sha256",
    "verifier_executable_sha256",
    "interpreter_sha256",
    "dependencies_manifest_sha256",
    "runtime_version",
    "os_name",
    "arch",
)

_RESULT_EXIT = {"PASS": 0, "REJECT": 2, "ENGINE_ERROR": 3}

# External request-receipt tuples bind BOTH the signed Go RUN context (so a
# relabelled run cannot be anchored by an unchanged tuple) and the per-request
# facts. Changing every submitted document consistently is not an external
# anchor; only the externally approved tuple is.
_REQUEST_RUN_KEYS = (
    "audit_id",
    "authorization_ref",
    "candidate",
    "package_sha256",
    "run_id",
    "recorded_at_utc",
    "case_id",
)

# Per-request external fact tuple compared against the Go request facts.
_REQUEST_ANCHOR_KEYS = (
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

# Prescribed pre/post windows relative to the frozen boundary.
PRE_MIN_BEFORE = 150
PRE_MAX_BEFORE = 90
PRE_GAP_BEFORE = 60
DURABLE_BEFORE = 30
POST_MIN_AFTER = 5
POST_MAX_AFTER = 15


@dataclass(frozen=True)
class IncidentApproval:
    """Typed external incident-containment approval.

    Each of the eight containment gates must be anchored to an individually
    approved record (no single repeated proof hash), inventory references must be
    anchored to approved records, and an author-independent human receipt in the
    ``INCIDENT_EVIDENCE`` scope must bind the incident anchor.
    """

    gate_records: tuple[dict[str, Any], ...]
    inventory_records: tuple[dict[str, Any], ...]
    human_receipt: dict[str, Any]


@dataclass(frozen=True)
class ExpectedRegistry:
    """Trusted Main/human anchors. Never sourced from the report itself."""

    verifier_source_sha256: str
    script_sha256: str
    verifier_executable_sha256: str
    interpreter_sha256: str
    dependencies_manifest_sha256: str
    manifest_sha256: str
    input_sha256: str
    runtime_version: str
    os_name: str
    arch: str
    # FULL external public binding (signer/scope/audit/run/case/C/pkg/boundary/
    # created/public/hash). None fails closed.
    signature_binding: dict[str, Any] | None = None
    # Full approved provider fact tuples (not bare hashes).
    provider_bindings: tuple[dict[str, Any], ...] = field(default_factory=tuple)
    incident_utc: str | None = None
    incident_sha256: str | None = None
    # Ordered nine legacy receipt anchors keyed by ordinal.
    legacy_anchors: tuple[dict[str, Any], ...] = field(default_factory=tuple)
    # Typed external containment approval (replaces bool + unscoped hash sets).
    incident_approval: IncidentApproval | None = None
    # Trusted clock schedule for the GO boundary; absence fails closed.
    trusted_boundary_utc: str | None = None
    trusted_boundary_weekday: int | None = None
    trusted_band: str | None = None
    trusted_source_clock_binding: str | None = None
    # Exact external request-receipt fact tuples.
    request_receipts: tuple[dict[str, Any], ...] = field(default_factory=tuple)
    # External ledger continuity anchors.
    ledger_predecessor_sha256: str | None = None
    ledger_phase_chain: tuple[str, ...] = field(default_factory=tuple)
    ledger_nine_index_sha256: str | None = None
    ledger_baseline_known_count: int = 0
    ledger_baseline_known_nano: int = 0
    # Typed, closed external continuity records (never on the wire). Absence is
    # fail-closed: a hash/prefix alone is not real count continuity.
    ledger_predecessor: dict[str, Any] | None = None
    # Immutable historical baseline anchor, separate from the immediate
    # predecessor so a prior pair-count prefix can never be rewritten/reordered.
    ledger_history_anchor: dict[str, Any] | None = None
    ledger_phase_records: tuple[dict[str, Any], ...] = field(default_factory=tuple)
    # Full typed source-clock authority (all four proofs, candidate/package and
    # human review binding). A bare binding string is not authority.
    source_clock_authority: dict[str, Any] | None = None
    # Separate typed provider replacement authority (subject relationship and
    # persistence assessment). Never embedded in the V2 frame.
    replacement_authority: dict[str, Any] | None = None


def _rejected_input_sha256(raw: bytes) -> str:
    return hashlib.sha256(REJECTED_INPUT_DOMAIN + b"\x00" + raw).hexdigest()


def _report_sha256(report: dict[str, Any]) -> str:
    body = {key: value for key, value in report.items() if key != "report_sha256"}
    return hashlib.sha256(REPORT_DOMAIN + b"\x00" + cj2.dumps(body)).hexdigest()


def _missing_identity() -> runtime_mod.ObservedRuntime:
    """Identity placeholder when Main supplied no observation.

    The hash fields are zeroed (the expected pins are **not** reported as if
    measured) while platform facts are the locally measured ones. Closure is the
    explicit blocked marker, so this placeholder can never admit.
    """
    return runtime_mod.ObservedRuntime(
        verifier_source_sha256="0" * 64,
        script_sha256="0" * 64,
        verifier_executable_sha256="0" * 64,
        interpreter_sha256="0" * 64,
        dependencies_manifest_sha256="0" * 64,
        runtime_version="cpython-0.0.0",
        os_name=runtime_mod.platform_os(),
        arch=runtime_mod.platform_arch(),
        closure_status=runtime_mod.CLOSURE_BLOCKED,
    )


def _admission(expected: ExpectedRegistry, observed: runtime_mod.ObservedRuntime | None) -> list[str]:
    """Operational admission verdict. Never succeeds on this host.

    There is no caller-supplied boolean/string that can close the runtime, so the
    operational path always refuses admission and reports the identity error
    and/or the blocked-closure architecture failure.
    """
    if observed is None:
        return ["E_VERIFIER_IDENTITY"]
    for name in _IDENTITY_FIELDS:
        if getattr(observed, name) != getattr(expected, name):
            return ["E_VERIFIER_IDENTITY"]
    # A measured observation still cannot close the runtime without an external
    # enforced controlled boundary, which this tooling cannot construct.
    return [E_ARCHITECTURE_FAILURE]


def _base_report(
    identity: runtime_mod.ObservedRuntime,
    *,
    manifest_state: str,
    input_digest: str,
    manifest_sha: str | None,
) -> dict[str, Any]:
    checks = [{"check": name, "result": "NOT_APPLICABLE"} for name in CHECKS]
    return {
        "schema_id": "HAI_VERIFIER_REPORT_V2",
        "verifier_source_sha256": identity.verifier_source_sha256,
        "script_sha256": identity.script_sha256,
        "verifier_executable_sha256": identity.verifier_executable_sha256,
        "interpreter_sha256": identity.interpreter_sha256,
        "dependencies_manifest_sha256": identity.dependencies_manifest_sha256,
        "verifier_version": VERIFIER_VERSION,
        "execution_kind": EXECUTION,
        "runtime_version": identity.runtime_version,
        "platform_os": identity.os_name,
        "platform_arch": identity.arch,
        "manifest_sha256": manifest_sha,
        "manifest_state": manifest_state,
        "input_digest": input_digest,
        "report_sha256": "0" * 64,
        "exit_code": 0,
        "result": "PASS",
        "checks": checks,
        "error_codes": [],
    }


def _set_all(report: dict[str, Any], result: str) -> None:
    for entry in report["checks"]:
        entry["result"] = result


def _finalize(report: dict[str, Any], result: str, failed: list[str]) -> dict[str, Any]:
    report["result"] = result
    report["exit_code"] = _RESULT_EXIT[result]
    report["error_codes"] = sorted(set(failed))
    report["report_sha256"] = _report_sha256(report)
    schemas_v2.validate("HAI_VERIFIER_REPORT_V2", report)
    return report


def _documents(members: dict[str, bytes]) -> dict[str, dict[str, Any]]:
    return {name: cj2.loads(raw) for name, raw in members.items()}


def _check_artifact_pins(
    manifest: dict[str, Any],
    members: dict[str, bytes],
    manifest_sha: str,
    input_digest: str,
    expected: ExpectedRegistry,
) -> bool:
    try:
        wire.validate_bindings(manifest, members)
    except HAIError:
        return False
    return manifest_sha == expected.manifest_sha256 and input_digest == expected.input_sha256


def _check_signatures(
    docs: dict[str, dict[str, Any]],
    members: dict[str, bytes],
    manifest: dict[str, Any],
    expected: ExpectedRegistry,
) -> None:
    binding = expected.signature_binding
    if binding is None:
        raise HAIError(E_SIGNATURE)
    go = docs["go-boundary.json"]
    signature = docs["signatures.json"]
    payloads = {name: members[name] for name in crypto.PAYLOAD_NAMES if name in members}
    context = {
        "audit_id": manifest["audit_id"],
        "candidate": manifest["candidate"],
        "package_sha256": manifest["package_sha256"],
        "run_id": go["run_id"],
        "case_id": go["case_id"],
        "boundary_utc": go["boundary_utc"],
    }
    crypto.verify_proofs(
        signature,
        payloads,
        binding["public_key"],
        expected_public_key_sha256=binding["public_key_sha256"],
        context=context,
        external_binding=binding,
    )
    # Cross-document binding: the signed metadata must match every applicable
    # document, not only the manifest.
    for key, value in (
        ("audit_id", manifest["audit_id"]),
        ("candidate", manifest["candidate"]),
        ("package_sha256", manifest["package_sha256"]),
    ):
        if signature[key] != value:
            raise HAIError(E_SIGNATURE)
    if signature["run_id"] != go["run_id"] or signature["boundary_utc"] != go["boundary_utc"]:
        raise HAIError(E_SIGNATURE)
    for name in ("candidate-identity.json", "source-clock-provenance.json"):
        other = docs.get(name)
        if other is not None:
            if other["candidate"] != signature["candidate"] or other["package_sha256"] != signature["package_sha256"]:
                raise HAIError(E_SIGNATURE)
    provider_doc = docs.get("provider-provenance.json")
    if provider_doc is not None and provider_doc["audit_id"] != signature["audit_id"]:
        raise HAIError(E_SIGNATURE)


_LEGACY_ENTRY_KEYS = (
    "case",
    "target",
    "record_sha256",
    "original_signature_receipt_sha256",
    "verification_receipt_sha256",
    "time_utc",
)


def _check_prior_receipts(
    docs: dict[str, dict[str, Any]],
    manifest: dict[str, Any],
    expected: ExpectedRegistry,
) -> None:
    history = docs["historical-index.json"]
    if history["candidate"] != manifest["candidate"] or history["package_sha256"] != manifest["package_sha256"]:
        raise HAIError(E_PROVENANCE)
    anchors = {anchor["ordinal"]: anchor for anchor in expected.legacy_anchors}
    if len(anchors) != 9:
        raise HAIError(E_PROVENANCE)
    for entry in history["entries"]:
        anchor = anchors.get(entry["ordinal"])
        if anchor is None:
            raise HAIError(E_PROVENANCE)
        for key in _LEGACY_ENTRY_KEYS:
            if entry[key] != anchor[key]:
                raise HAIError(E_PROVENANCE)
        if anchor.get("candidate") != history["candidate"] or anchor.get("package_sha256") != history["package_sha256"]:
            raise HAIError(E_PROVENANCE)


def _check_incident(
    docs: dict[str, dict[str, Any]],
    manifest: dict[str, Any],
    expected: ExpectedRegistry,
    provider_doc: dict[str, Any] | None,
    *,
    profile: str,
) -> None:
    incident = docs.get("incident-closure.json")
    if incident is None:
        if profile == "GO_BOUNDARY":
            raise HAIError(E_REVIEW_PENDING)
        return
    if incident["audit_id"] != manifest["audit_id"]:
        raise HAIError(E_PROVENANCE)
    if provider_doc is not None:
        if incident["go_state"] != provider_doc["states"][0]["state"]:
            raise HAIError(E_PROVENANCE)
        if incident["or_state"] != provider_doc["states"][1]["state"]:
            raise HAIError(E_PROVENANCE)
    if incident["state"] == "AUDIT_SCOPE_INCIDENT_CONTAINED":
        approval = expected.incident_approval
        if approval is None or expected.incident_sha256 is None:
            raise HAIError(E_REVIEW_PENDING)
        if incident["incident_anchor"] != expected.incident_sha256:
            raise HAIError(E_PROVENANCE)
        records = {record["gate"]: record for record in approval.gate_records}
        if len(records) != 8:
            raise HAIError(E_PROVENANCE)
        proofs: set[str] = set()
        for gate in incident["gates"]:
            record = records.get(gate["gate"])
            if record is None:
                raise HAIError(E_PROVENANCE)
            # Each gate record is a closed typed external approval; its owner,
            # purpose and affirmative verdict are mandatory, never inferred.
            schemas_v2.validate("HAI_GATE_APPROVAL_V2", record)
            if record["state"] != "PASS" or record["purpose"] != "INCIDENT_CONTAINMENT_GATE":
                raise HAIError(E_PROVENANCE)
            if gate["state"] != "PASS" or gate["proof"] != record["proof"]:
                raise HAIError(E_PROVENANCE)
            if record["audit_id"] != incident["audit_id"] or record["incident_anchor"] != incident["incident_anchor"]:
                raise HAIError(E_PROVENANCE)
            proofs.add(gate["proof"])
        # Never one hash reused for all eight gates.
        if len(proofs) != 8:
            raise HAIError(E_PROVENANCE)
        inventory_records = {record["inventory_ref"]: record for record in approval.inventory_records}
        for ref in incident["inventory"]:
            record = inventory_records.get(ref)
            if record is None:
                raise HAIError(E_PROVENANCE)
            schemas_v2.validate("HAI_INVENTORY_APPROVAL_V2", record)
            if record["purpose"] != "INCIDENT_CONTAINMENT_INVENTORY":
                raise HAIError(E_PROVENANCE)
            if record["audit_id"] != incident["audit_id"] or record["incident_anchor"] != incident["incident_anchor"]:
                raise HAIError(E_PROVENANCE)
        schemas_v2.validate("HAI_HUMAN_RECEIPT_V2", approval.human_receipt)
        receipt = approval.human_receipt
        if receipt["approval_scope"] != "INCIDENT_EVIDENCE" or receipt["independence"] != "AUTHOR_INDEPENDENT":
            raise HAIError(E_REVIEW_PENDING)
        # Exact negative human verdicts/counts: only an affirmative, finding-free
        # independent human receipt may support containment.
        if receipt["verdict"] not in ("APPROVE", "PASS"):
            raise HAIError(E_REVIEW_PENDING)
        if receipt["critical"] != 0 or receipt["important"] != 0:
            raise HAIError(E_REVIEW_PENDING)
        if receipt["input_sha256"] != incident["incident_anchor"]:
            raise HAIError(E_PROVENANCE)
    elif profile == "GO_BOUNDARY":
        # The paid gate cannot be restored while the incident is still pending.
        raise HAIError(E_REVIEW_PENDING)


def _check_common_context(docs: dict[str, dict[str, Any]], manifest: dict[str, Any]) -> None:
    """Validate the RUN/identity context shared by every profile document.

    This runs before any provider/signature/go-specific proof selection and does
    not rely on the Go signature path. A document from the manifest's own package
    that disagrees with the manifest context is a substitution and is rejected.
    """
    shared = ("audit_id", "authorization_ref", "candidate", "package_sha256")
    per_document = {
        "candidate-identity.json": ("candidate", "package_sha256", "authorization_ref"),
        "provider-provenance.json": ("audit_id",),
        "historical-index.json": ("candidate", "package_sha256"),
        "source-clock-provenance.json": ("candidate", "package_sha256"),
        "incident-closure.json": ("audit_id",),
        "cumulative-ledger.json": shared,
        "go-boundary.json": shared,
        "signatures.json": shared,
    }
    for name, keys in per_document.items():
        document = docs.get(name)
        if document is None:
            continue
        for key in keys:
            if key in document and document[key] != manifest[key]:
                raise HAIError(E_PROVENANCE)


def _check_provider_gate(
    docs: dict[str, dict[str, Any]],
    manifest: dict[str, Any],
    expected: ExpectedRegistry,
    *,
    profile: str,
) -> str:
    provider_doc = docs["provider-provenance.json"]
    has_replacement = any(
        state["state"] == "PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT" for state in provider_doc["states"]
    )
    if has_replacement and expected.replacement_authority is None:
        # A replacement claim without the separate typed external authority is
        # structurally representable but unauthenticated. It is never green.
        provider_mod.validate_frame(provider_doc)
        _check_incident(docs, manifest, expected, provider_doc, profile=profile)
        return "NOT_APPLICABLE"
    provider_mod.verify_frame(
        provider_doc,
        expected.provider_bindings,
        require_go_gate=(profile == "GO_BOUNDARY"),
        incident_utc=expected.incident_utc,
        incident_sha256=expected.incident_sha256,
        audit_id=manifest["audit_id"],
        replacement_authority=expected.replacement_authority,
    )
    _check_incident(docs, manifest, expected, provider_doc, profile=profile)
    # An unresolved INCIDENT frame is structurally valid but must never report a
    # green paid gate; the check is NOT_APPLICABLE (pending), never PASS.
    if provider_mod.frame_state(provider_doc) == "UNRESOLVED" and profile != "GO_BOUNDARY":
        return "NOT_APPLICABLE"
    return "PASS"


def _check_ledger_continuity(
    go: dict[str, Any],
    ledger: dict[str, Any],
    manifest: dict[str, Any],
    docs: dict[str, dict[str, Any]],
    expected: ExpectedRegistry,
) -> None:
    for key in (
        "audit_id",
        "authorization_ref",
        "candidate",
        "package_sha256",
        "run_id",
        "recorded_at_utc",
        "case_id",
    ):
        if ledger[key] != go[key]:
            raise HAIError(E_PROVENANCE)
    if ledger["latest_pair_payload_sha256"] != hashlib.sha256(cj2.dumps(go)).hexdigest():
        raise HAIError(E_PROVENANCE)
    if ledger["cumulative_go"] != go["cumulative_go"]:
        raise HAIError(E_PROVENANCE)
    if ledger["attempts"] != go["pair_attempt"]:
        raise HAIError(E_PROVENANCE)
    if ledger["attempts"] > 0 and ledger["pair_post_counts"][-1] != go["provider_post_count"]:
        raise HAIError(E_PROVENANCE)
    if expected.ledger_nine_index_sha256 is None or ledger["nine_index_sha256"] != expected.ledger_nine_index_sha256:
        raise HAIError(E_PROVENANCE)
    identity = docs.get("candidate-identity.json")
    if identity is not None and ledger["nine_index_sha256"] != identity["prior_index_sha256"]:
        raise HAIError(E_PROVENANCE)
    # Typed external predecessor: a bare hash/prefix is not real count
    # continuity. The predecessor is the immutable historical baseline; the
    # append records are the individually approved suffix transitions.
    pred = expected.ledger_predecessor
    if pred is None:
        raise HAIError(E_PROVENANCE)
    schemas_v2.validate("HAI_LEDGER_PREDECESSOR_V2", pred)
    if pred["ledger_sha256"] != ledger["prior_ledger_sha256"]:
        raise HAIError(E_PROVENANCE)
    if expected.ledger_predecessor_sha256 is not None and pred["ledger_sha256"] != expected.ledger_predecessor_sha256:
        raise HAIError(E_PROVENANCE)
    for key in ("audit_id", "candidate", "package_sha256"):
        if pred[key] != ledger[key]:
            raise HAIError(E_PROVENANCE)
    if pred["cumulative_go"] > ledger["cumulative_go"] or pred["cumulative_or"] != ledger["cumulative_or"]:
        raise HAIError(E_PROVENANCE)
    if pred["attempts"] > ledger["attempts"]:
        raise HAIError(E_PROVENANCE)

    # The immutable historical baseline anchor is separate from the immediate
    # predecessor. The predecessor must extend it exactly, and the ledger must
    # preserve the anchor's prior pair-count prefix unchanged (no rewrite or
    # reorder of already-recorded attempts).
    anchor = expected.ledger_history_anchor
    if anchor is None:
        raise HAIError(E_PROVENANCE)
    schemas_v2.validate("HAI_LEDGER_PREDECESSOR_V2", anchor)
    # The submitted historical index is the immutable *baseline*: its prior
    # ledger digest must equal the separate history anchor, never the immediate
    # predecessor. Equating history with the current predecessor would let a
    # later attempt rewrite the baseline.
    history = docs.get("historical-index.json")
    if history is not None and history["prior_ledger_sha256"] != anchor["ledger_sha256"]:
        raise HAIError(E_PROVENANCE)
    for key in ("audit_id", "candidate", "package_sha256"):
        if anchor[key] != ledger[key]:
            raise HAIError(E_PROVENANCE)
    if anchor["attempts"] > pred["attempts"] or anchor["cumulative_go"] > pred["cumulative_go"]:
        raise HAIError(E_PROVENANCE)
    if list(pred["pair_post_counts"])[: anchor["attempts"]] != list(anchor["pair_post_counts"]):
        raise HAIError(E_PROVENANCE)
    if list(pred["phase_chain"])[: len(anchor["phase_chain"])] != list(anchor["phase_chain"]):
        raise HAIError(E_PROVENANCE)
    if list(ledger["pair_post_counts"])[: pred["attempts"]] != list(pred["pair_post_counts"]):
        raise HAIError(E_PROVENANCE)
    if list(ledger["pair_post_counts"])[: anchor["attempts"]] != list(anchor["pair_post_counts"]):
        raise HAIError(E_PROVENANCE)
    if list(ledger["phase_chain"])[: len(anchor["phase_chain"])] != list(anchor["phase_chain"]):
        raise HAIError(E_PROVENANCE)

    append = expected.ledger_phase_records
    for record in append:
        schemas_v2.validate("HAI_LEDGER_PHASE_RECORD_V2", record)
        for key in ("audit_id", "candidate", "package_sha256"):
            if record[key] != ledger[key]:
                raise HAIError(E_PROVENANCE)
    # The phase chain extends the historical baseline by exactly the approved
    # suffix records: an empty baseline is not a free chain.
    expected_chain = tuple(pred["phase_chain"]) + tuple(record["record_sha256"] for record in append)
    if tuple(ledger["phase_chain"]) != expected_chain:
        raise HAIError(E_PROVENANCE)
    if expected.ledger_phase_chain and expected_chain[: len(expected.ledger_phase_chain)] != tuple(expected.ledger_phase_chain):
        raise HAIError(E_PROVENANCE)
    # Count continuity: the appended attempt deltas must reconcile exactly.
    delta_new_go = ledger["new_go"] - (pred["cumulative_go"] - ledger["baseline_go"])
    delta_attempts = ledger["attempts"] - pred["attempts"]
    if delta_new_go < 0 or delta_attempts < 0:
        raise HAIError(E_PROVENANCE)
    if sum(record["new_go"] for record in append) != delta_new_go:
        raise HAIError(E_PROVENANCE)
    if sum(record["attempts"] for record in append) != delta_attempts:
        raise HAIError(E_PROVENANCE)
    appended_counts: list[int] = []
    for record in append:
        appended_counts.extend(record["pair_post_counts"])
    if appended_counts != list(ledger["pair_post_counts"])[pred["attempts"]:]:
        raise HAIError(E_PROVENANCE)

    # Known-cost reconciliation against the actual observed request costs, using
    # the immutable typed predecessor count as the baseline (never a caller
    # float/loose integer).
    observed_costs = [request for request in go["requests"] if request["cost"]["observed"] is True]
    base_known_count = pred["known_count"]
    base_known_nano = pred["known_nano"] or 0
    known_count = base_known_count + len(observed_costs)
    known_nano = base_known_nano + sum(request["cost"]["cost_nano"] for request in observed_costs)
    if ledger["go_known_count"] != known_count:
        raise HAIError(E_PROVENANCE)
    if known_count == 0:
        if ledger["go_known_nano"] is not None:
            raise HAIError(E_PROVENANCE)
    elif ledger["go_known_nano"] != known_nano:
        raise HAIError(E_PROVENANCE)


def _valid_interval(interval: dict[str, Any]) -> tuple[int, int]:
    if interval["lower"] is None or interval["upper"] is None:
        raise HAIError(E_TIME_PRECISION)
    lower = parse_utc_ns(interval["lower"])
    upper = parse_utc_ns(interval["upper"])
    if upper - lower != NS_PER_SECOND:
        raise HAIError(E_TIME_PRECISION)
    return lower, upper


def _request_times(request: dict[str, Any]) -> tuple[int, int, int, int, int]:
    """Return (admission, admission_upper, dispatch, dispatch_upper, completion).

    The admission and dispatch intervals are **independent derived sources**: the
    observed instant must fall inside *its own* interval, and neither interval is
    forced equal to the other. Returning both upper bounds separately prevents
    the dispatch upper bound being silently substituted for the admission upper
    bound (which would let an out-of-window admission pass).
    """
    if request["precision"] != "RFC3339_SECONDS":
        raise HAIError(E_TIME_PRECISION)
    if request["state"] != "VALID":
        raise HAIError(E_TIME_PRECISION)
    if request["router_admission_utc"] is None or request["dispatch_utc"] is None or request["completion_utc"] is None:
        raise HAIError(E_TIME_PRECISION)
    admission = parse_utc_ns(request["router_admission_utc"])
    dispatch = parse_utc_ns(request["dispatch_utc"])
    completion = parse_utc_ns(request["completion_utc"])
    admission_lower, admission_upper = _valid_interval(request["router_interval"])
    dispatch_lower, dispatch_upper = _valid_interval(request["dispatch_interval"])
    if not (admission_lower <= admission < admission_upper):
        raise HAIError(E_TIME_PRECISION)
    if not (dispatch_lower <= dispatch < dispatch_upper):
        raise HAIError(E_TIME_PRECISION)
    # Completion must be strictly *after* the observed admission/dispatch, not
    # merely not-before: equality does not establish an after fact.
    if completion <= admission or completion <= dispatch:
        raise HAIError(E_TIME_PRECISION)
    return admission, admission_upper, dispatch, dispatch_upper, completion


def _check_go_complete(go: dict[str, Any], expected: ExpectedRegistry, boundary_ns: int) -> None:
    if go["observation"] != "COMPLETE":
        raise HAIError(E_TIME_PRECISION)
    requests = go["requests"]
    if len(requests) != 2:
        raise HAIError(E_TIME_PRECISION)
    if requests[0]["request_id"] == requests[1]["request_id"]:
        raise HAIError(E_TIME_PRECISION)
    if go["core_epoch"] is None or go["session_hmac"] is None or go["session_created_utc"] is None:
        raise HAIError(E_TIME_PRECISION)
    by_post = {request["post_index"]: request for request in requests}
    if set(by_post) != {1, 2}:
        raise HAIError(E_TIME_PRECISION)
    pre, post = by_post[1], by_post[2]
    if pre["session_existed"] is not False or pre["decision"] != "NEW_SESSION":
        raise HAIError(E_TIME_PRECISION)
    if post["session_existed"] is not True or post["decision"] != "BINDING_REUSE":
        raise HAIError(E_TIME_PRECISION)
    if go["provider_post_count"] != len(requests):
        raise HAIError(E_PROVENANCE)

    receipts = {receipt["request_id"]: receipt for receipt in expected.request_receipts}
    if len(receipts) != 2:
        raise HAIError(E_PROVENANCE)

    for request in (pre, post):
        anchor = receipts.get(request["request_id"])
        if anchor is None:
            raise HAIError(E_PROVENANCE)
        # The external tuple must bind the signed Go RUN context: a tuple that
        # omits or disagrees with any run field is not an anchor for this run.
        for key in _REQUEST_RUN_KEYS:
            if key not in anchor or go[key] != anchor[key]:
                raise HAIError(E_PROVENANCE)
        # Exact external request-receipt tuple; a missing/null/UNKNOWN fact is
        # never converted into a PASS constant.
        for key in _REQUEST_ANCHOR_KEYS:
            if key not in anchor or request[key] != anchor[key]:
                raise HAIError(E_PROVENANCE)
        if request["core_uuid"] != go["core_epoch"] or request["session_pseudo"] != go["session_hmac"]:
            raise HAIError(E_TIME_PRECISION)
        # The request interval state/source classification must be explicitly
        # VALID; a COMPLETE receipt with INVALID/MISSING intervals is never a
        # pass even when the external anchor repeats the same invalid value.
        if request["state"] != "VALID":
            raise HAIError(E_TIME_PRECISION)
        if request["source"] not in ("CONTROL_RFC3339_SECONDS", "DISPATCH_RECEIPT"):
            raise HAIError(E_TIME_PRECISION)
        if request["kind"] != "DERIVED_SECOND_INTERVAL":
            raise HAIError(E_TIME_PRECISION)
        if request["generation"] != 1 or request["target"] != "OPENCODE_GO":
            raise HAIError(E_TIME_PRECISION)
        if request["status"] != "COMPLETED" or request["commit"] != "YES" or request["error"] is not None:
            raise HAIError(E_TIME_PRECISION)
        if request["completion_utc"] is None or request["receipt_state"] != "COMPLETE" or request["missing_flags"]:
            raise HAIError(E_TIME_PRECISION)
        if (
            request["actual_post"] != 1
            or request["app_dispatch_count"] != 1
            or request["source_upper"] != 1
            or request["semantic_lower"] != 1
        ):
            raise HAIError(E_TIME_PRECISION)
        if request["retry_count"] != 0 or request["fallback_count"] != 0:
            raise HAIError(E_TIME_PRECISION)
        if request["usage"]["state"] != "COMPLETE":
            raise HAIError(E_TIME_PRECISION)
        if request["current_band"] not in ("PEAK", "OFF_PEAK") or request["source_receipt_sha256"] is None:
            raise HAIError(E_TIME_PRECISION)

    pre_admission, pre_admission_upper, pre_dispatch, pre_dispatch_upper, pre_completion = _request_times(pre)
    post_admission, post_admission_upper, post_dispatch, post_dispatch_upper, post_completion = _request_times(post)

    if pre_admission_upper > boundary_ns - PRE_GAP_BEFORE * NS_PER_SECOND:
        raise HAIError(E_TIME_PRECISION)
    if pre_admission < boundary_ns - PRE_MIN_BEFORE * NS_PER_SECOND or pre_admission_upper > boundary_ns - PRE_MAX_BEFORE * NS_PER_SECOND:
        raise HAIError(E_TIME_PRECISION)
    if pre_completion > boundary_ns - DURABLE_BEFORE * NS_PER_SECOND:
        raise HAIError(E_TIME_PRECISION)
    if post_admission < boundary_ns + POST_MIN_AFTER * NS_PER_SECOND or post_admission_upper > boundary_ns + POST_MAX_AFTER * NS_PER_SECOND:
        raise HAIError(E_TIME_PRECISION)

    session_created = parse_utc_ns(go["session_created_utc"])
    ttl = go["ttl_seconds"] * NS_PER_SECOND
    if session_created > pre_admission:
        raise HAIError(E_TIME_PRECISION)
    if boundary_ns > session_created + ttl:
        raise HAIError(E_TIME_PRECISION)
    # The session TTL must survive through the post completion.
    if post_completion > session_created + ttl:
        raise HAIError(E_TIME_PRECISION)
    # A calendar/frozen schedule band is mandatory: an absent band authority is
    # not a reason to skip the band check.
    if expected.trusted_band is None:
        raise HAIError(E_TIME_PRECISION)
    for request in (pre, post):
        if request["current_band"] != expected.trusted_band:
            raise HAIError(E_TIME_PRECISION)


def _check_go_boundary(
    docs: dict[str, dict[str, Any]],
    manifest: dict[str, Any],
    expected: ExpectedRegistry,
) -> None:
    go = docs["go-boundary.json"]
    for key in ("audit_id", "authorization_ref", "candidate", "package_sha256"):
        if go[key] != manifest[key]:
            raise HAIError(E_PROVENANCE)
    if expected.trusted_boundary_utc is None or go["boundary_utc"] != expected.trusted_boundary_utc:
        raise HAIError(E_TIME_PRECISION)
    # A frozen weekday/calendar schedule must be checked, not skipped.
    if expected.trusted_boundary_weekday is None or utc_weekday(go["boundary_utc"]) != expected.trusted_boundary_weekday:
        raise HAIError(E_TIME_PRECISION)
    source_clock = docs.get("source-clock-provenance.json")
    authority = expected.source_clock_authority
    # Full typed source-clock authority is mandatory: a bare human-review binding
    # string does not pin the four blob/line/class proofs.
    if source_clock is None or authority is None:
        raise HAIError(E_TIME_PRECISION)
    schemas_v2.validate("HAI_SOURCE_CLOCK_AUTHORITY_V2", authority)
    if source_clock != authority:
        raise HAIError(E_PROVENANCE)
    if expected.trusted_source_clock_binding is not None and source_clock["human_source_review_binding"] != expected.trusted_source_clock_binding:
        raise HAIError(E_TIME_PRECISION)
    if source_clock["candidate"] != manifest["candidate"] or source_clock["package_sha256"] != manifest["package_sha256"]:
        raise HAIError(E_PROVENANCE)
    if "cumulative-ledger.json" in docs:
        _check_ledger_continuity(go, docs["cumulative-ledger.json"], manifest, docs, expected)
    _check_go_complete(go, expected, parse_utc_ns(go["boundary_utc"]))


# ------------------------------------------------------------------ public ---
def _evaluate(raw: bytes, expected: ExpectedRegistry, identity: runtime_mod.ObservedRuntime) -> tuple[dict[str, Any], list[str]]:
    """Run semantic checks. Raises HAIError only for an unparseable wire."""
    envelope = wire.parse_wire(raw)
    manifest = envelope["manifest"]
    manifest_sha = wire.manifest_sha256(manifest)
    input_digest = wire.root_sha256(envelope)
    report = _base_report(identity, manifest_state="VALID", input_digest=input_digest, manifest_sha=manifest_sha)
    checks = {entry["check"]: entry for entry in report["checks"]}
    failed: list[str] = []

    members = wire.decoded_members(envelope)
    docs = _documents(members)
    checks["CANONICAL_WIRE"]["result"] = "PASS"
    checks["EXACT_MEMBERS"]["result"] = "PASS"

    # Closed manifest (profile/roles) is validated before profile selection.
    try:
        schemas_v2.validate("HAI_MANIFEST_V2", manifest)
    except HAIError:
        checks["SCHEMAS"]["result"] = "REJECT"
        return report, ["E_SCHEMA"]
    profile = manifest["profile"]

    schema_by_name = {entry["logical_name"]: entry["schema_id"] for entry in manifest["files"]}
    try:
        for name, document in docs.items():
            schemas_v2.validate(schema_by_name[name], document)
        checks["SCHEMAS"]["result"] = "PASS"
    except (HAIError, KeyError):
        checks["SCHEMAS"]["result"] = "REJECT"
        failed.append("E_SCHEMA")
    schema_ok = checks["SCHEMAS"]["result"] == "PASS"

    if _check_artifact_pins(manifest, members, manifest_sha, input_digest, expected):
        checks["ARTIFACT_PINS"]["result"] = "PASS"
    else:
        checks["ARTIFACT_PINS"]["result"] = "REJECT"
        failed.append("E_DIGEST")

    # Dependent document checks run only when every document matched its closed
    # schema. A malformed role document must never reach a semantic helper that
    # would raise a raw TypeError/KeyError and leak a non-fixed error.
    if schema_ok:
        try:
            _check_common_context(docs, manifest)
        except HAIError as exc:
            failed.append(exc.code)
        except (KeyError, TypeError, ValueError, AttributeError):
            failed.append("E_PROVENANCE")
        except Exception:
            failed.append("E_ENGINE_ERROR")

    if profile == "GO_BOUNDARY" and schema_ok:
        try:
            _check_signatures(docs, members, manifest, expected)
            checks["NEW_GO_ED25519"]["result"] = "PASS"
        except HAIError as exc:
            checks["NEW_GO_ED25519"]["result"] = "REJECT"
            failed.append(exc.code)
        except (KeyError, TypeError, ValueError, AttributeError):
            checks["NEW_GO_ED25519"]["result"] = "REJECT"
            failed.append("E_SIGNATURE")
        except Exception:
            checks["NEW_GO_ED25519"]["result"] = "REJECT"
            failed.append("E_ENGINE_ERROR")

    if "historical-index.json" in docs and schema_ok:
        try:
            _check_prior_receipts(docs, manifest, expected)
            checks["PRIOR_RECEIPTS"]["result"] = "PASS"
        except HAIError as exc:
            checks["PRIOR_RECEIPTS"]["result"] = "REJECT"
            failed.append(exc.code)
        except (KeyError, TypeError, ValueError, AttributeError):
            checks["PRIOR_RECEIPTS"]["result"] = "REJECT"
            failed.append("E_PROVENANCE")
        except Exception:
            checks["PRIOR_RECEIPTS"]["result"] = "REJECT"
            failed.append("E_ENGINE_ERROR")

    if "provider-provenance.json" in docs and schema_ok:
        try:
            checks["PROVIDER_GO_GATE"]["result"] = _check_provider_gate(docs, manifest, expected, profile=profile)
        except HAIError as exc:
            checks["PROVIDER_GO_GATE"]["result"] = "REJECT"
            failed.append(exc.code)
        except (KeyError, TypeError, ValueError, AttributeError):
            checks["PROVIDER_GO_GATE"]["result"] = "REJECT"
            failed.append("E_PROVENANCE")
        except Exception:
            checks["PROVIDER_GO_GATE"]["result"] = "REJECT"
            failed.append("E_ENGINE_ERROR")

    if "go-boundary.json" in docs and schema_ok:
        try:
            _check_go_boundary(docs, manifest, expected)
            checks["TIME_BOUNDARY"]["result"] = "PASS"
        except HAIError as exc:
            checks["TIME_BOUNDARY"]["result"] = "REJECT"
            failed.append(exc.code)
        except (KeyError, TypeError, ValueError, AttributeError):
            checks["TIME_BOUNDARY"]["result"] = "REJECT"
            failed.append("E_TIME_PRECISION")
        except Exception:
            checks["TIME_BOUNDARY"]["result"] = "REJECT"
            failed.append("E_ENGINE_ERROR")

    return report, failed


def verify_semantics(raw: bytes, expected: ExpectedRegistry) -> dict[str, Any]:
    """Semantic verification only; never emits an operational PASS report.

    Returns check results and error codes for tests and for explicit semantic
    review. The operational admission decision belongs exclusively to
    :func:`verify_bytes` / :func:`verify_fd`.
    """
    if not isinstance(raw, bytes):
        raise HAIError(E_HARNESS)
    identity = _missing_identity()
    try:
        report, failed = _evaluate(raw, expected, identity)
    except HAIError as exc:
        return {
            "checks": {name: "REJECT" for name in CHECKS},
            "error_codes": [exc.code],
            "manifest_state": "INVALID",
            "input_digest": _rejected_input_sha256(raw),
            "manifest_sha256": None,
        }
    except Exception:
        # An unexpected exception is a fixed engine error, never a raw message or
        # a leaked semantic helper traceback.
        return {
            "checks": {name: "REJECT" for name in CHECKS},
            "error_codes": ["E_ENGINE_ERROR"],
            "manifest_state": "INVALID",
            "input_digest": _rejected_input_sha256(raw),
            "manifest_sha256": None,
        }
    return {
        "checks": {entry["check"]: entry["result"] for entry in report["checks"]},
        "error_codes": sorted(set(failed)),
        "manifest_state": report["manifest_state"],
        "input_digest": report["input_digest"],
        "manifest_sha256": report["manifest_sha256"],
    }


def verify_bytes(
    raw: bytes,
    expected: ExpectedRegistry,
    observed: runtime_mod.ObservedRuntime | None = None,
) -> dict[str, Any]:
    """Operational admission: verifies bytes but always refuses to admit here.

    The operational path cannot close the runtime on this host, so it reports the
    admission failure and never returns a PASS. Use :func:`verify_semantics` for
    the underlying check results.
    """
    if not isinstance(raw, bytes):
        raise HAIError(E_HARNESS)
    identity = observed if observed is not None else _missing_identity()
    admission = _admission(expected, observed)
    try:
        report, failed = _evaluate(raw, expected, identity)
    except HAIError as exc:
        report = _base_report(identity, manifest_state="INVALID", input_digest=_rejected_input_sha256(raw), manifest_sha=None)
        if admission:
            _set_all(report, "NOT_APPLICABLE")
            return _finalize(report, "REJECT", admission)
        code = exc.code if exc.code in ("E_CANONICAL", "E_BOUNDS") else "E_CANONICAL"
        report["checks"][0]["result"] = "REJECT"
        return _finalize(report, "REJECT", [code])
    except Exception:
        report = _base_report(identity, manifest_state="INVALID", input_digest=_rejected_input_sha256(raw), manifest_sha=None)
        _set_all(report, "NOT_APPLICABLE")
        return _finalize(report, "ENGINE_ERROR", ["E_ENGINE_ERROR"])
    if admission:
        _set_all(report, "NOT_APPLICABLE")
        return _finalize(report, "REJECT", admission)
    result = "REJECT" if failed else "PASS"
    return _finalize(report, result, failed)


def verify_fd(
    fd: int,
    expected: ExpectedRegistry,
    *,
    observed: runtime_mod.ObservedRuntime | None = None,
    max_bytes: int = wire.WIRE_MAX + 1,
) -> dict[str, Any]:
    """Verify a pre-opened wire file descriptor. No path is ever accepted.

    The whole descriptor is streamed and hashed with bounded memory. Byte and FD
    inputs are transport-equivalent: the same input produces the same report
    (including identity/admission errors) through either entry point.
    """
    if isinstance(fd, bool) or not isinstance(fd, int):
        raise HAIError(E_HARNESS)
    identity = observed if observed is not None else _missing_identity()
    admission = _admission(expected, observed)
    retained = bytearray()
    digest = hashlib.sha256(REJECTED_INPUT_DOMAIN + b"\x00")
    over = False
    while True:
        chunk = os.read(fd, 65536)
        if not chunk:
            break
        digest.update(chunk)
        if not over:
            if len(retained) + len(chunk) <= max_bytes:
                retained.extend(chunk)
            else:
                over = True
    if over:
        report = _base_report(identity, manifest_state="INVALID", input_digest=digest.hexdigest(), manifest_sha=None)
        _set_all(report, "NOT_APPLICABLE")
        if not admission:
            report["checks"][0]["result"] = "REJECT"
        return _finalize(report, "REJECT", admission if admission else ["E_BOUNDS"])
    # Non-over inputs go through the exact same path as verify_bytes so the two
    # transports are equivalent, including identity/admission errors.
    return verify_bytes(bytes(retained), expected, observed)


def runtime_closure() -> str:
    return runtime_mod.runtime_closure_status()


# Legacy helper retained for test callers that parsed a datetime boundary.
def _parse_utc(value: str) -> _dt.datetime:
    try:
        return _dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except (ValueError, AttributeError):
        raise HAIError(E_TIME_PRECISION) from None
