"""Task E RED/GREEN suite: controlled verifier, full profiles, observed identity.

Semantic checks are exercised through ``verify_semantics`` (check results only).
The operational path always refuses admission on this host because the crypto
runtime closure is blocked; no caller-supplied boolean/string can change that.
"""
from __future__ import annotations

import copy
import hashlib
import os

import pytest

from _fixtures import (
    H64,
    go_boundary_bundle,
    incident_bundle,
    observed_runtime,
    synthetic_bundle,
)
from haiv2 import cj2, runtime, schemas_v2, verifier, wire
from haiv2.errors import HAIError

PINS = dict(
    verifier_source_sha256=H64,
    script_sha256=H64,
    verifier_executable_sha256=H64,
    interpreter_sha256=H64,
    dependencies_manifest_sha256=H64,
    runtime_version="cpython-3.12.10",
    os_name="darwin",
    arch="arm64",
)

OBSERVED = observed_runtime()


def expected_for(envelope, extras=None, **overrides):
    values = dict(
        PINS,
        manifest_sha256=wire.manifest_sha256(envelope["manifest"]),
        input_sha256=wire.root_sha256(envelope),
    )
    if extras:
        values.update(extras)
    values.update(overrides)
    return verifier.ExpectedRegistry(**values)


def sem(env_or_raw, expected):
    raw = env_or_raw if isinstance(env_or_raw, bytes) else wire.canonical_wire(env_or_raw)
    return verifier.verify_semantics(raw, expected)


def test_semantic_synthetic_report():
    env, _ = synthetic_bundle()
    result = sem(env, expected_for(env))
    assert result["error_codes"] == []
    checks = result["checks"]
    assert checks["CANONICAL_WIRE"] == "PASS"
    assert checks["EXACT_MEMBERS"] == "PASS"
    assert checks["SCHEMAS"] == "PASS"
    assert checks["ARTIFACT_PINS"] == "PASS"
    assert checks["NEW_GO_ED25519"] == "NOT_APPLICABLE"
    assert checks["PRIOR_RECEIPTS"] == "NOT_APPLICABLE"
    assert checks["PROVIDER_GO_GATE"] == "NOT_APPLICABLE"
    assert checks["TIME_BOUNDARY"] == "NOT_APPLICABLE"


def test_operational_path_never_passes_even_with_observed_identity():
    env, _ = synthetic_bundle()
    report = verifier.verify_bytes(wire.canonical_wire(env), expected_for(env), OBSERVED)
    assert report["result"] == "REJECT"
    assert report["exit_code"] == 2
    assert "E_ARCHITECTURE_FAILURE" in report["error_codes"]
    schemas_v2.validate("HAI_VERIFIER_REPORT_V2", report)


# --------------------------------------------------------- runtime identity ---
def test_missing_observed_identity_rejects_and_does_not_report_expected():
    env, _ = synthetic_bundle()
    report = verifier.verify_bytes(wire.canonical_wire(env), expected_for(env))
    assert report["result"] == "REJECT"
    assert "E_VERIFIER_IDENTITY" in report["error_codes"]
    # A missing observation must not present the expected pins as measured.
    assert report["verifier_source_sha256"] == "0" * 64
    assert report["script_sha256"] == "0" * 64


def test_observed_identity_mismatch_rejects():
    env, _ = synthetic_bundle()
    observed = observed_runtime(script_sha256="00" * 32)
    report = verifier.verify_bytes(wire.canonical_wire(env), expected_for(env), observed)
    assert report["result"] == "REJECT"
    assert "E_VERIFIER_IDENTITY" in report["error_codes"]


def test_runtime_closure_is_always_blocked_without_enforced_boundary():
    # There is no boolean/string caller input that can close the runtime.
    assert runtime.runtime_closure_status() == runtime.CLOSURE_BLOCKED
    env, _ = synthetic_bundle()
    observed = observed_runtime()
    report = verifier.verify_bytes(wire.canonical_wire(env), expected_for(env), observed)
    assert report["result"] == "REJECT"
    assert "E_ARCHITECTURE_FAILURE" in report["error_codes"]


def test_supplied_closure_string_cannot_open_runtime():
    env, _ = synthetic_bundle()
    # Even a matching observation carrying a forged "CLOSED" string is refused:
    # no supplied string is an enforced boundary.
    observed = observed_runtime(closure_status="CLOSED")
    report = verifier.verify_bytes(wire.canonical_wire(env), expected_for(env), observed)
    assert report["result"] == "REJECT"
    assert "E_ARCHITECTURE_FAILURE" in report["error_codes"]


# --------------------------------------------------------------- manifest ----
def test_manifest_profile_downgrade_rejected():
    env, member_bytes = synthetic_bundle()
    manifest = copy.deepcopy(env["manifest"])
    manifest["profile"] = "INCIDENT"
    tampered = wire.build_envelope(manifest, list(member_bytes.items()))
    result = sem(tampered, expected_for(tampered))
    assert "E_SCHEMA" in result["error_codes"]


def test_pin_mismatch_rejects():
    env, _ = synthetic_bundle()
    result = sem(env, expected_for(env, manifest_sha256="00" * 32))
    assert "E_DIGEST" in result["error_codes"]


def test_tampered_member_rejects_via_manifest_binding():
    env, member_bytes = synthetic_bundle()
    tampered_members = dict(member_bytes)
    tampered_members["approved-a.json"] = b'{"fixture":"b"}'
    tampered = wire.build_envelope(env["manifest"], list(tampered_members.items()))
    result = sem(tampered, expected_for(tampered, input_sha256=H64, manifest_sha256=H64))
    assert "E_DIGEST" in result["error_codes"]


def test_invalid_canonical_uses_raw_rejected_digest():
    expected = verifier.ExpectedRegistry(**PINS, manifest_sha256=H64, input_sha256=H64)
    raw = b'{"format": "x"}'
    result = verifier.verify_semantics(raw, expected)
    assert result["manifest_state"] == "INVALID"
    assert result["manifest_sha256"] is None
    assert result["checks"]["CANONICAL_WIRE"] == "REJECT"
    assert result["input_digest"] == hashlib.sha256(
        verifier.REJECTED_INPUT_DOMAIN + b"\x00" + raw
    ).hexdigest()


def test_deterministic_reports_same_input_same_hash():
    env, _ = synthetic_bundle()
    raw = wire.canonical_wire(env)
    one = verifier.verify_bytes(raw, expected_for(env), OBSERVED)
    two = verifier.verify_bytes(raw, expected_for(env), OBSERVED)
    assert one == two
    assert one["report_sha256"] == two["report_sha256"]


def test_report_hash_preimage():
    env, _ = synthetic_bundle()
    report = verifier.verify_bytes(wire.canonical_wire(env), expected_for(env), OBSERVED)
    body = {k: v for k, v in report.items() if k != "report_sha256"}
    assert report["report_sha256"] == hashlib.sha256(
        verifier.REPORT_DOMAIN + b"\x00" + cj2.dumps(body)
    ).hexdigest()


def test_verify_fd_accepts_only_fd(tmp_path):
    env, _ = synthetic_bundle()
    raw = wire.canonical_wire(env)
    path = tmp_path / "wire.bin"
    path.write_bytes(raw)
    fd = os.open(str(path), os.O_RDONLY)
    try:
        report = verifier.verify_fd(fd, expected_for(env), observed=OBSERVED)
        assert report["result"] == "REJECT"
        assert "E_ARCHITECTURE_FAILURE" in report["error_codes"]
    finally:
        os.close(fd)
    with pytest.raises(HAIError):
        verifier.verify_fd(str(path), expected_for(env), observed=OBSERVED)


def test_oversize_fd_is_byte_equivalent_and_binds_entire_stream(tmp_path):
    expected = verifier.ExpectedRegistry(**PINS, manifest_sha256=H64, input_sha256=H64)
    raw = b"x" * (wire.WIRE_MAX + 5000)
    path = tmp_path / "oversize.bin"
    path.write_bytes(raw)
    fd = os.open(str(path), os.O_RDONLY)
    try:
        report = verifier.verify_fd(fd, expected, observed=OBSERVED, max_bytes=wire.WIRE_MAX + 1)
    finally:
        os.close(fd)
    reference = verifier.verify_bytes(raw, expected, OBSERVED)
    assert report == reference
    assert report["input_digest"] == verifier._rejected_input_sha256(raw)
    assert report["input_digest"] != verifier._rejected_input_sha256(raw[: wire.WIRE_MAX + 1])


def test_crash_yields_engine_error_not_success(monkeypatch):
    env, _ = synthetic_bundle()

    def boom(members):
        raise RuntimeError("boom")

    monkeypatch.setattr(verifier, "_documents", boom)
    report = verifier.verify_bytes(wire.canonical_wire(env), expected_for(env), OBSERVED)
    assert report["result"] == "ENGINE_ERROR"
    assert report["exit_code"] == 3
    assert report["error_codes"] == ["E_ENGINE_ERROR"]


def test_no_values_or_extra_keys_in_report():
    env, _ = synthetic_bundle()
    report = verifier.verify_bytes(wire.canonical_wire(env), expected_for(env), OBSERVED)
    expected_keys = {
        "schema_id",
        "verifier_source_sha256",
        "script_sha256",
        "verifier_executable_sha256",
        "interpreter_sha256",
        "dependencies_manifest_sha256",
        "verifier_version",
        "execution_kind",
        "runtime_version",
        "platform_os",
        "platform_arch",
        "manifest_sha256",
        "manifest_state",
        "input_digest",
        "report_sha256",
        "exit_code",
        "result",
        "checks",
        "error_codes",
    }
    assert set(report) == expected_keys


# ------------------------------------------------------------ full profiles ---
def test_full_incident_profile_pending_gate_not_green():
    from _fixtures import legacy_anchors

    env, _ = incident_bundle()
    extras = {"legacy_anchors": legacy_anchors()}
    result = sem(env, expected_for(env, extras))
    assert result["error_codes"] == []
    assert result["checks"]["SCHEMAS"] == "PASS"
    assert result["checks"]["PRIOR_RECEIPTS"] == "PASS"
    # An unresolved INCIDENT must never report a green paid gate.
    assert result["checks"]["PROVIDER_GO_GATE"] == "NOT_APPLICABLE"


def test_prior_receipts_require_ordered_tuple_not_hash_set():
    from _fixtures import legacy_anchors

    env, _ = incident_bundle()
    anchors = [dict(anchor) for anchor in legacy_anchors()]
    anchors[0]["case"], anchors[3]["case"] = anchors[3]["case"], anchors[0]["case"]
    result = sem(env, expected_for(env, {"legacy_anchors": tuple(anchors)}))
    assert "E_PROVENANCE" in result["error_codes"]


def test_full_go_boundary_profile_passes_semantics():
    env, _, extras = go_boundary_bundle()
    result = sem(env, expected_for(env, extras))
    assert result["error_codes"] == []
    checks = result["checks"]
    assert checks["NEW_GO_ED25519"] == "PASS"
    assert checks["PRIOR_RECEIPTS"] == "PASS"
    assert checks["PROVIDER_GO_GATE"] == "PASS"
    assert checks["TIME_BOUNDARY"] == "PASS"


def test_go_boundary_missing_external_anchors_fail_closed():
    env, _, extras = go_boundary_bundle()
    weak = {
        key: value
        for key, value in extras.items()
        if key
        not in {
            "signature_binding",
            "provider_bindings",
            "legacy_anchors",
            "incident_approval",
            "incident_sha256",
            "trusted_source_clock_binding",
            "source_clock_authority",
            "request_receipts",
            "ledger_predecessor",
            "ledger_phase_records",
            "ledger_predecessor_sha256",
            "ledger_nine_index_sha256",
        }
    }
    result = sem(env, expected_for(env, weak))
    assert result["error_codes"]


def test_go_boundary_unpinned_incident_rejects():
    env, _, extras = go_boundary_bundle()
    weak = dict(extras)
    weak["incident_approval"] = None
    weak["incident_sha256"] = None
    result = sem(env, expected_for(env, weak))
    assert "E_REVIEW_PENDING" in result["error_codes"]


def test_go_boundary_untrusted_boundary_rejects():
    env, _, extras = go_boundary_bundle()
    weak = dict(extras)
    weak["trusted_boundary_utc"] = "2026-10-06T00:00:00Z"
    result = sem(env, expected_for(env, weak))
    assert "E_TIME_PRECISION" in result["error_codes"]


def test_go_boundary_wrong_weekday_rejects():
    env, _, extras = go_boundary_bundle()
    weak = dict(extras)
    weak["trusted_boundary_weekday"] = 3
    result = sem(env, expected_for(env, weak))
    assert "E_TIME_PRECISION" in result["error_codes"]


def test_go_boundary_provider_substitution_rejects():
    env, _, extras = go_boundary_bundle()
    from _fixtures import provider_go_gate

    doc, _ = provider_go_gate()
    doc["proofs"][0]["event"] = "GO_KEY_REVOKED"
    weak = dict(extras)
    weak["provider_bindings"] = tuple(dict(proof) for proof in doc["proofs"])
    result = sem(env, expected_for(env, weak))
    assert result["error_codes"]


def test_go_boundary_incident_repeated_gate_hash_rejected():
    # Reviewer bypass: one hash reused for all eight containment gates.
    gate_proofs = tuple([H64] * 8)
    env, _, extras = go_boundary_bundle(gate_proofs=gate_proofs)
    result = sem(env, expected_for(env, extras))
    assert "E_PROVENANCE" in result["error_codes"]


# ----------------------------------------------- Go request facts/anchors ----
def _go_expected(receipts):
    return verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        request_receipts=tuple(receipts),
        trusted_band="PEAK",
    )


def test_null_source_receipt_rejected_even_if_anchored():
    import _fixtures

    bad = copy.deepcopy(_fixtures.go())
    bad["requests"][0]["source_receipt_sha256"] = None
    exp = _go_expected(_fixtures.request_receipts(bad))
    with pytest.raises(HAIError) as ei:
        verifier._check_go_complete(bad, exp, verifier.parse_utc_ns(bad["boundary_utc"]))
    assert ei.value.code == "E_TIME_PRECISION"


def test_unknown_band_rejected_even_if_anchored():
    import _fixtures

    bad = copy.deepcopy(_fixtures.go())
    bad["requests"][0]["current_band"] = "UNKNOWN"
    exp = _go_expected(_fixtures.request_receipts(bad))
    with pytest.raises(HAIError) as ei:
        verifier._check_go_complete(bad, exp, verifier.parse_utc_ns(bad["boundary_utc"]))
    assert ei.value.code in ("E_TIME_PRECISION", "E_SCHEMA")


def test_admission_and_dispatch_are_independent_sources():
    import _fixtures

    doc = copy.deepcopy(_fixtures.go())
    doc["requests"][0]["dispatch_utc"] = "2026-10-04T23:57:59Z"
    doc["requests"][0]["dispatch_interval"] = {"lower": "2026-10-04T23:57:59Z", "upper": "2026-10-04T23:58:00Z"}
    exp = _go_expected(_fixtures.request_receipts(doc))
    verifier._check_go_complete(doc, exp, verifier.parse_utc_ns(doc["boundary_utc"]))


def test_dispatch_outside_its_interval_rejected():
    import _fixtures

    doc = copy.deepcopy(_fixtures.go())
    doc["requests"][0]["dispatch_utc"] = "2026-10-04T23:57:00Z"  # outside dispatch interval
    exp = _go_expected(_fixtures.request_receipts(doc))
    with pytest.raises(HAIError):
        verifier._check_go_complete(doc, exp, verifier.parse_utc_ns(doc["boundary_utc"]))


def test_completion_cannot_precede_admission():
    import _fixtures

    doc = copy.deepcopy(_fixtures.go())
    doc["requests"][0]["completion_utc"] = "2026-10-04T23:57:00Z"  # before admission
    exp = _go_expected(_fixtures.request_receipts(doc))
    with pytest.raises(HAIError) as ei:
        verifier._check_go_complete(doc, exp, verifier.parse_utc_ns(doc["boundary_utc"]))
    assert ei.value.code == "E_TIME_PRECISION"


def test_ledger_known_cost_must_match_observed_requests():
    import _fixtures

    go_doc = _fixtures.go()
    ledger_doc = _fixtures.ledger(
        latest_pair_payload_sha256=hashlib.sha256(cj2.dumps(go_doc)).hexdigest(),
        go_known_count=0,
        go_unknown_count=7,
        go_known_nano=None,
        go_cost_state="NO_KNOWN_COST",
    )
    docs = {
        "candidate-identity.json": _fixtures.identity(),
        "historical-index.json": _fixtures.history(),
    }
    exp = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        ledger_predecessor=_fixtures.ledger_predecessor(),
        ledger_phase_records=(_fixtures.ledger_phase_record(),),
        ledger_predecessor_sha256=H64,
        ledger_phase_chain=("bb" * 32,),
        ledger_nine_index_sha256=H64,
    )
    with pytest.raises(HAIError) as ei:
        verifier._check_ledger_continuity(go_doc, ledger_doc, {}, docs, exp)
    assert ei.value.code == "E_PROVENANCE"


def test_ledger_predecessor_anchor_required():
    import _fixtures

    go_doc = _fixtures.go()
    ledger_doc = _fixtures.ledger(latest_pair_payload_sha256=hashlib.sha256(cj2.dumps(go_doc)).hexdigest())
    docs = {
        "candidate-identity.json": _fixtures.identity(),
        "historical-index.json": _fixtures.history(),
    }
    exp = verifier.ExpectedRegistry(**PINS, manifest_sha256=H64, input_sha256=H64)
    with pytest.raises(HAIError):
        verifier._check_ledger_continuity(go_doc, ledger_doc, {}, docs, exp)


def test_fd_and_bytes_identity_error_reports_are_equivalent(tmp_path):
    env, _ = synthetic_bundle()
    raw = wire.canonical_wire(env)
    path = tmp_path / "wire.bin"
    path.write_bytes(raw)
    expected = expected_for(env)
    observed = observed_runtime(script_sha256="00" * 32)
    fd = os.open(str(path), os.O_RDONLY)
    try:
        report = verifier.verify_fd(fd, expected, observed=observed)
    finally:
        os.close(fd)
    assert report == verifier.verify_bytes(raw, expected, observed)


# --------------------------------------------- round-3 exploit regressions ---
def test_incident_negative_human_verdict_rejected():
    import dataclasses

    env, _, extras = go_boundary_bundle()
    approval = extras["incident_approval"]
    for verdict in ("FAIL", "INCONCLUSIVE", "REQUEST_CHANGES"):
        receipt = dict(approval.human_receipt)
        receipt["verdict"] = verdict
        weak = dict(extras)
        weak["incident_approval"] = dataclasses.replace(approval, human_receipt=receipt)
        result = sem(env, expected_for(env, weak))
        assert "E_REVIEW_PENDING" in result["error_codes"], verdict


def test_incident_human_findings_nonzero_rejected():
    import dataclasses

    env, _, extras = go_boundary_bundle()
    approval = extras["incident_approval"]
    for key in ("critical", "important"):
        receipt = dict(approval.human_receipt)
        receipt[key] = 1
        weak = dict(extras)
        weak["incident_approval"] = dataclasses.replace(approval, human_receipt=receipt)
        result = sem(env, expected_for(env, weak))
        assert "E_REVIEW_PENDING" in result["error_codes"], key


def test_incident_gate_record_purpose_and_state_enforced():
    import dataclasses

    env, _, extras = go_boundary_bundle()
    approval = extras["incident_approval"]
    for key, value in (("purpose", "WRONG"), ("state", "REJECT")):
        records = [dict(record) for record in approval.gate_records]
        records[0][key] = value
        weak = dict(extras)
        weak["incident_approval"] = dataclasses.replace(approval, gate_records=tuple(records))
        result = sem(env, expected_for(env, weak))
        assert result["error_codes"], key


def test_incident_inventory_purpose_enforced():
    import dataclasses

    env, _, extras = go_boundary_bundle()
    approval = extras["incident_approval"]
    records = [dict(record) for record in approval.inventory_records]
    records[0]["purpose"] = "WRONG"
    weak = dict(extras)
    weak["incident_approval"] = dataclasses.replace(approval, inventory_records=tuple(records))
    result = sem(env, expected_for(env, weak))
    assert result["error_codes"]


def test_incident_wrong_scope_is_review_pending():
    import dataclasses

    env, _, extras = go_boundary_bundle()
    approval = extras["incident_approval"]
    receipt = dict(approval.human_receipt)
    receipt["approval_scope"] = "TOOL_SOURCE"
    weak = dict(extras)
    weak["incident_approval"] = dataclasses.replace(approval, human_receipt=receipt)
    result = sem(env, expected_for(env, weak))
    assert "E_REVIEW_PENDING" in result["error_codes"]


def test_provider_replacement_without_authority_is_not_applicable():
    import _fixtures
    import test_provider

    doc, bindings = test_provider._replacement_doc()
    manifest = {
        "audit_id": doc["audit_id"],
        "candidate": _fixtures.C40,
        "package_sha256": _fixtures.H64C,
        "authorization_ref": _fixtures.AUTH,
    }
    expected = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        provider_bindings=bindings,
        incident_utc=doc["incident_utc"],
        incident_sha256=H64,
    )
    result = verifier._check_provider_gate(
        {"provider-provenance.json": doc}, manifest, expected, profile="INCIDENT"
    )
    assert result == "NOT_APPLICABLE"


def test_admission_window_uses_admission_interval_not_dispatch_upper():
    import _fixtures

    doc = copy.deepcopy(_fixtures.go())
    pre = doc["requests"][0]
    pre["router_admission_utc"] = "2026-10-04T23:58:50Z"  # T-70: too close to boundary
    pre["router_interval"] = {"lower": "2026-10-04T23:58:50Z", "upper": "2026-10-04T23:58:51Z"}
    pre["dispatch_utc"] = "2026-10-04T23:58:00Z"  # T-120: dispatch inside its own window
    pre["dispatch_interval"] = {"lower": "2026-10-04T23:58:00Z", "upper": "2026-10-04T23:58:01Z"}
    pre["completion_utc"] = "2026-10-04T23:58:52Z"
    exp = _go_expected(_fixtures.request_receipts(doc))
    with pytest.raises(HAIError) as ei:
        verifier._check_go_complete(doc, exp, verifier.parse_utc_ns(doc["boundary_utc"]))
    assert ei.value.code == "E_TIME_PRECISION"


def test_completion_equal_to_admission_is_not_after():
    import _fixtures

    doc = copy.deepcopy(_fixtures.go())
    pre = doc["requests"][0]
    pre["completion_utc"] = pre["router_admission_utc"]
    exp = _go_expected(_fixtures.request_receipts(doc))
    with pytest.raises(HAIError) as ei:
        verifier._check_go_complete(doc, exp, verifier.parse_utc_ns(doc["boundary_utc"]))
    assert ei.value.code == "E_TIME_PRECISION"


def test_complete_request_invalid_interval_state_rejected():
    import _fixtures

    doc = copy.deepcopy(_fixtures.go())
    doc["requests"][0]["state"] = "INVALID"
    exp = _go_expected(_fixtures.request_receipts(doc))
    with pytest.raises(HAIError) as ei:
        verifier._check_go_complete(doc, exp, verifier.parse_utc_ns(doc["boundary_utc"]))
    assert ei.value.code == "E_TIME_PRECISION"


def test_source_clock_authority_is_full_not_hash_only():
    env, _, extras = go_boundary_bundle()
    auth = copy.deepcopy(extras["source_clock_authority"])
    auth["proofs"][0]["blob_sha256"] = "00" * 32
    weak = dict(extras)
    weak["source_clock_authority"] = auth
    result = sem(env, expected_for(env, weak))
    assert "E_PROVENANCE" in result["error_codes"]


def test_band_authority_is_mandatory():
    env, _, extras = go_boundary_bundle()
    weak = dict(extras)
    weak["trusted_band"] = None
    result = sem(env, expected_for(env, weak))
    assert "E_TIME_PRECISION" in result["error_codes"]


def test_ledger_attempt_two_and_three_keep_historical_baseline():
    import _fixtures
    from _fixtures import ledger_phase_record, ledger_predecessor

    anchor = ledger_predecessor(
        ledger_sha256="b0" * 32,
        attempts=0,
        cumulative_go=5,
        pair_post_counts=[],
        known_count=0,
        known_nano=None,
        phase_chain=[],
    )
    # Real run documents, never an empty placeholder.
    docs = {
        "candidate-identity.json": _fixtures.identity(),
        "historical-index.json": _fixtures.history(),
    }
    manifest = _fixtures.manifest()

    go_doc = _fixtures.go(pair_attempt=2, cumulative_go=8)
    ledger_doc = _fixtures.ledger(
        attempts=2,
        pair_post_counts=[1, 2],
        new_go=3,
        cumulative_go=8,
        latest_pair_payload_sha256=hashlib.sha256(cj2.dumps(go_doc)).hexdigest(),
        phase_chain=[_fixtures.H64B, _fixtures.H64C],
        go_known_count=3,
        go_unknown_count=5,
    )
    exp = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        ledger_predecessor=ledger_predecessor(
            attempts=1, cumulative_go=6, pair_post_counts=[1], known_count=1, known_nano=0, phase_chain=[_fixtures.H64B]
        ),
        ledger_history_anchor=anchor,
        ledger_phase_records=(
            ledger_phase_record(record_sha256=_fixtures.H64C, new_go=2, attempts=1, pair_post_counts=[2]),
        ),
        ledger_nine_index_sha256=H64,
    )
    verifier._check_ledger_continuity(go_doc, ledger_doc, manifest, docs, exp)

    go3 = _fixtures.go(pair_attempt=3, cumulative_go=10)
    ledger3 = _fixtures.ledger(
        attempts=3,
        pair_post_counts=[1, 2, 2],
        new_go=5,
        cumulative_go=10,
        latest_pair_payload_sha256=hashlib.sha256(cj2.dumps(go3)).hexdigest(),
        phase_chain=[_fixtures.H64B, _fixtures.H64C, _fixtures.H64E],
        go_known_count=5,
        go_unknown_count=5,
    )
    exp3 = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        ledger_predecessor=ledger_predecessor(
            attempts=2,
            cumulative_go=8,
            pair_post_counts=[1, 2],
            known_count=3,
            known_nano=0,
            phase_chain=[_fixtures.H64B, _fixtures.H64C],
        ),
        ledger_history_anchor=anchor,
        ledger_phase_records=(
            ledger_phase_record(record_sha256=_fixtures.H64E, new_go=2, attempts=1, pair_post_counts=[2]),
        ),
        ledger_nine_index_sha256=H64,
    )
    verifier._check_ledger_continuity(go3, ledger3, manifest, docs, exp3)


def test_ledger_free_chain_and_bad_predecessor_rejected():
    import _fixtures
    from _fixtures import ledger_predecessor

    go_doc = _fixtures.go()
    ledger_doc = _fixtures.ledger(latest_pair_payload_sha256=hashlib.sha256(cj2.dumps(go_doc)).hexdigest())
    bad_hash = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        ledger_predecessor=ledger_predecessor(ledger_sha256="ab" * 32),
        ledger_phase_records=(),
        ledger_nine_index_sha256=H64,
    )
    with pytest.raises(HAIError):
        verifier._check_ledger_continuity(go_doc, ledger_doc, {}, {}, bad_hash)
    free_chain = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        ledger_predecessor=ledger_predecessor(phase_chain=[]),
        ledger_phase_records=(),
        ledger_nine_index_sha256=H64,
    )
    with pytest.raises(HAIError):
        verifier._check_ledger_continuity(go_doc, ledger_doc, {}, {}, free_chain)


def test_malformed_role_document_is_schema_reject_not_engine_leak():
    import _fixtures

    env, member_bytes, extras = go_boundary_bundle()
    bad = dict(member_bytes)
    bad["go-boundary.json"] = cj2.dumps([1, 2, 3])
    manifest = _fixtures.manifest_for_members("GO_BOUNDARY", bad)
    tampered = wire.build_envelope(manifest, list(bad.items()))
    result = sem(tampered, expected_for(tampered, extras))
    assert result["error_codes"] == ["E_SCHEMA"]


def test_common_context_identity_substitution_rejected_for_incident():
    import _fixtures

    env, member_bytes = incident_bundle()
    bad = dict(member_bytes)
    identity_doc = copy.deepcopy(_fixtures.identity())
    identity_doc["candidate"] = _fixtures.C40B
    bad["candidate-identity.json"] = cj2.dumps(identity_doc)
    manifest = _fixtures.manifest_for_members("INCIDENT", bad)
    tampered = wire.build_envelope(manifest, list(bad.items()))
    expected = expected_for(tampered, {"legacy_anchors": _fixtures.legacy_anchors()})
    result = sem(tampered, expected)
    assert "E_PROVENANCE" in result["error_codes"]
