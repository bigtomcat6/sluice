"""Task H RED/GREEN suite: provider frame proofs and controlled launcher."""
from __future__ import annotations

import subprocess

import pytest

from _fixtures import AUDIT, H64, H64B, UTC, provider, provider_go_gate, provider_proof, replacement_authority
from haiv2 import launcher, provider as prov
from haiv2.errors import HAIError


# --------------------------------------------------------------- provider ---
def test_validate_frame_happy():
    prov.validate_frame(provider())


def test_referential_integrity():
    doc = provider()
    doc["states"][0]["proof_refs"] = ["cc" * 32]
    with pytest.raises(HAIError) as ei:
        prov.validate_frame(doc)
    assert ei.value.code == "E_PROVENANCE"


def test_or_unresolved_requires_inactive_scope():
    doc = provider()
    doc["states"][1]["evidence_scope"] = "GO_FILE_ENV_PROCESS"
    with pytest.raises(HAIError):
        prov.validate_frame(doc)


def test_bare_receipt_hash_is_never_enough():
    doc, bindings = provider_go_gate()
    with pytest.raises(HAIError) as ei:
        prov.verify_frame(doc, [bindings[0]["receipt_sha256"]])
    assert ei.value.code == "E_PROVENANCE"


def test_verify_frame_rejects_untrusted_receipt():
    doc, _ = provider_go_gate()
    with pytest.raises(HAIError) as ei:
        prov.verify_frame(doc, ())
    assert ei.value.code == "E_PROVENANCE"


def test_verify_frame_happy_and_full_tuple_binding():
    doc, bindings = provider_go_gate()
    prov.verify_frame(doc, bindings, require_go_gate=True)
    # Re-labelling a receipt's event while keeping the frame self-consistent
    # must be rejected because the whole approved tuple is bound.
    tampered = [dict(binding) for binding in bindings]
    tampered[0]["event"] = "OR_INACTIVE"
    with pytest.raises(HAIError):
        prov.verify_frame(doc, tampered, require_go_gate=True)


def test_not_in_scope_with_empty_proofs_is_rejected():
    doc, _ = provider_go_gate()
    doc["states"][0]["proof_refs"] = []
    doc["proofs"] = doc["proofs"][1:]
    with pytest.raises(HAIError):
        prov.verify_frame(doc, (), require_go_gate=True)


def test_unresolved_go_cannot_satisfy_paid_gate():
    with pytest.raises(HAIError):
        prov.verify_frame(provider(), (), require_go_gate=True)


def test_go_not_in_scope_cannot_use_or_receipt():
    # Reviewer bypass: a Go state satisfied by an authenticated OR receipt. The
    # state proof filtering is provider-scoped, so this must be rejected.
    doc, bindings = provider_go_gate()
    or_receipt = doc["proofs"][1]["receipt_sha256"]
    doc["states"][0]["proof_refs"] = [or_receipt]
    with pytest.raises(HAIError):
        prov.verify_frame(doc, bindings, require_go_gate=True, incident_utc=UTC)


def test_provider_frame_incident_authority_is_external():
    # The frame's own incident_utc is not authority; it must match the external
    # approved context.
    doc, bindings = provider_go_gate()
    with pytest.raises(HAIError):
        prov.verify_frame(doc, bindings, require_go_gate=True, incident_utc="2020-01-01T00:00:00Z")


def test_replacement_requires_both_key_and_fresh_process():
    doc, bindings = _replacement_doc()
    authority = replacement_authority(doc)
    doc["proofs"] = [p for p in doc["proofs"] if p["event"] != "FRESH_GO_PROCESS_CREATED"]
    with pytest.raises(HAIError):
        prov.verify_frame(doc, bindings, require_go_gate=True, replacement_authority=authority)


def _replacement_doc():
    events = [
        ("GO_KEY_REVOKED", "2026-10-03T00:00:00Z"),
        ("GO_KEY_CREATED", "2026-10-03T00:00:01Z"),
        ("FRESH_GO_PROCESS_CREATED", "2026-10-03T00:00:02Z"),
        ("NATIVE_EPHEMERAL_INJECTION", "2026-10-03T00:00:03Z"),
        ("OLD_AUDIT_TREE_TERMINATED", "2026-10-03T00:00:04Z"),
        ("NO_FILE_CREDENTIAL_STORAGE", "2026-10-03T00:00:05Z"),
        ("NO_PROCESS_ENV_READ", "2026-10-03T00:00:06Z"),
    ]
    proofs = []
    receipts = []
    old_tree_events = {"GO_KEY_REVOKED", "OLD_AUDIT_TREE_TERMINATED"}
    for index, (event, when) in enumerate(events):
        receipt = format(index + 1, "02x") * 32
        receipts.append(receipt)
        if event in old_tree_events:
            process_ref = "d2" * 16  # the OLD auditor tree, not the fresh process
        elif event in prov.PROCESS_EVENTS:
            process_ref = "d1" * 16  # the fresh replacement process
        else:
            process_ref = None
        proofs.append(
            provider_proof(
                format(index + 1, "02x") * 16,
                "OPENCODE_GO",
                event,
                receipt,
                event_utc=when,
                process_ref=process_ref,
            )
        )
    or_receipt = "f1" * 32
    proofs.append(
        provider_proof(
            "f1" * 16,
            "OPENROUTER",
            "OR_INACTIVE",
            or_receipt,
            authenticator="AUTH_PROVIDER_ADMIN_V2",
        )
    )
    doc = {
        "audit_id": AUDIT,
        "incident_utc": "2026-10-02T00:00:00Z",
        "states": [
            {
                "provider": "OPENCODE_GO",
                "state": "PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT",
                "source_type": "ENV_ONLY",
                "proof_refs": receipts,
                "evidence_scope": "GO_REPLACEMENT_CHAIN",
            },
            {
                "provider": "OPENROUTER",
                "state": "PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE",
                "source_type": "ENV_ONLY",
                "proof_refs": [or_receipt],
                "evidence_scope": "OR_INACTIVE_ONLY",
            },
        ],
        "proofs": proofs,
    }
    return doc, tuple(dict(proof) for proof in proofs)


def test_replacement_chain_complete_passes():
    doc, bindings = _replacement_doc()
    prov.verify_frame(
        doc,
        bindings,
        require_go_gate=True,
        incident_utc=doc["incident_utc"],
        replacement_authority=replacement_authority(doc),
    )


def test_replacement_chain_requires_termination():
    doc, bindings = _replacement_doc()
    authority = replacement_authority(doc)
    doc["proofs"] = [p for p in doc["proofs"] if p["event"] != "OLD_AUDIT_TREE_TERMINATED"]
    with pytest.raises(HAIError):
        prov.verify_frame(doc, bindings, require_go_gate=True, replacement_authority=authority)


def test_replacement_chain_requires_creation_after_revocation():
    doc, bindings = _replacement_doc()
    authority = replacement_authority(doc)
    for proof in doc["proofs"]:
        if proof["event"] == "GO_KEY_CREATED":
            proof["event_utc"] = "2026-10-01T00:00:00Z"
    with pytest.raises(HAIError):
        prov.verify_frame(doc, bindings, require_go_gate=True, replacement_authority=authority)


def test_replacement_requires_typed_external_authority():
    # A replacement claim without the separate typed authority is never green,
    # even though the frame is structurally self-consistent.
    doc, bindings = _replacement_doc()
    with pytest.raises(HAIError) as ei:
        prov.verify_frame(doc, bindings, require_go_gate=True, incident_utc=doc["incident_utc"])
    assert ei.value.code == "E_PROVENANCE"


def test_replacement_missing_incident_time_is_rejected():
    doc, bindings = _replacement_doc()
    authority = replacement_authority(doc)
    with pytest.raises(HAIError):
        prov.verify_frame(doc, bindings, require_go_gate=True, replacement_authority=authority)


def test_replacement_policy_flags_cannot_be_self_asserted():
    doc, bindings = _replacement_doc()
    for key, value in (("swap_assessed", False), ("native_policy_persisted", True)):
        authority = replacement_authority(doc)
        authority[key] = value
        with pytest.raises(HAIError) as ei:
            prov.verify_frame(
                doc,
                bindings,
                require_go_gate=True,
                incident_utc=doc["incident_utc"],
                replacement_authority=authority,
            )
        assert ei.value.code in ("E_PROVENANCE", "E_SCHEMA")


def test_replacement_process_ref_must_match_approved_process():
    doc, bindings = _replacement_doc()
    authority = replacement_authority(doc)
    authority["process_ref"] = "ab" * 16
    with pytest.raises(HAIError):
        prov.verify_frame(
            doc,
            bindings,
            require_go_gate=True,
            incident_utc=doc["incident_utc"],
            replacement_authority=authority,
        )


def test_replacement_incident_authority_is_mandatory():
    doc, bindings = _replacement_doc()
    authority = replacement_authority(doc)
    authority["incident_utc"] = "2026-10-01T00:00:00Z"
    with pytest.raises(HAIError):
        prov.verify_frame(
            doc,
            bindings,
            require_go_gate=True,
            incident_utc=doc["incident_utc"],
            replacement_authority=authority,
        )


# -------------------------------------------------------------- launcher ----
def test_build_plan_rejects_arbitrary_argv(tmp_path):
    with pytest.raises(HAIError):
        launcher.build_synthetic_plan(str(tmp_path), mode="LIVE")


def test_build_plan_rejects_bad_or_policy(tmp_path):
    with pytest.raises(HAIError):
        launcher.build_synthetic_plan(str(tmp_path), or_policy="LIVE")


def test_plan_argv_is_fixed_by_mode(tmp_path):
    plan = launcher.build_synthetic_plan(str(tmp_path), mode="SMOKE")
    assert plan["argv"][1:3] == ["-I", "-S"]
    assert plan["argv"][3] == launcher.CHILD_MODULE
    mutated = dict(plan)
    mutated["argv"] = ["/bin/sh", "-c", "echo hi"]
    with pytest.raises(HAIError):
        launcher.launch(mutated)


def test_plan_environment_values_are_fixed(tmp_path):
    plan = launcher.build_synthetic_plan(str(tmp_path), mode="SMOKE")
    # Mutating an existing mandatory value (not adding an unknown key) must fail.
    for key, value in (
        ("HOME", "/tmp/evil"),
        ("TMPDIR", "/tmp/evil"),
        ("PYTHONNOUSERSITE", "0"),
    ):
        mutated = dict(plan)
        mutated["env"] = dict(plan["env"])
        mutated["env"][key] = value
        with pytest.raises(HAIError):
            launcher.launch(mutated)
    omitted = dict(plan)
    omitted["env"] = {k: v for k, v in plan["env"].items() if k != "PYTHONNOUSERSITE"}
    with pytest.raises(HAIError):
        launcher.launch(omitted)


def test_plan_rejects_symlinked_private_dir(tmp_path):
    import os

    plan = launcher.build_synthetic_plan(str(tmp_path), mode="SMOKE")
    os.rmdir(tmp_path / "home")
    os.symlink(str(tmp_path / "tmp"), str(tmp_path / "home"))
    with pytest.raises(HAIError):
        launcher.launch(plan)


def test_require_host_guarantees_fails_closed():
    with pytest.raises(HAIError) as ei:
        launcher.require_host_guarantees()
    assert ei.value.code == "E_ARCHITECTURE_FAILURE"


def test_launch_synthetic_child_receipt(tmp_path):
    plan = launcher.build_synthetic_plan(str(tmp_path), mode="SMOKE")
    receipt = launcher.launch(plan)
    assert receipt["code"] == "CHILD_EXITED"
    assert receipt["returncode"] == 0
    assert receipt["tree"] == launcher.RECEIPT_TREE_UNPROVED
    assert receipt["persistence"] == launcher.RECEIPT_PERSISTENCE_UNPROVED


def test_launch_old_tree_termination_receipt(tmp_path):
    plan = launcher.build_synthetic_plan(str(tmp_path), mode="OLD_TREE_TERMINATION")
    receipt = launcher.launch(plan)
    assert receipt["returncode"] == 0
    assert receipt["old_tree"] == launcher.RECEIPT_OLD_TREE_TERMINATED


def test_child_environment_is_fresh_and_allowlisted(tmp_path):
    plan = launcher.build_synthetic_plan(str(tmp_path), mode="SMOKE")
    # The approved child itself fails closed if it sees any non-allowlisted key.
    assert set(plan["env"]) <= launcher.ALLOWED_ENV_KEYS
    assert launcher.launch(plan)["returncode"] == 0


def test_child_fails_closed_on_injected_real_key(tmp_path, monkeypatch):
    real_run = subprocess.run

    def tampered_run(argv, **kwargs):
        env = dict(kwargs["env"])
        env["OPENROUTER_API_KEY"] = "should-not-pass"
        return real_run(argv, **{**kwargs, "env": env})

    plan = launcher.build_synthetic_plan(str(tmp_path), mode="SMOKE")
    monkeypatch.setattr(launcher.subprocess, "run", tampered_run)
    # The approved child detects a non-allowlisted key and fails closed.
    assert launcher.launch(plan)["returncode"] == 3


def test_launch_timeout_is_fixed_code(tmp_path, monkeypatch):
    def boom(*args, **kwargs):
        raise subprocess.TimeoutExpired(cmd=args[0], timeout=1)

    monkeypatch.setattr(launcher.subprocess, "run", boom)
    plan = launcher.build_synthetic_plan(str(tmp_path), mode="SMOKE")
    receipt = launcher.launch(plan)
    assert receipt["code"] == "CHILD_TIMEOUT"


def test_old_tree_receipt_requires_actual_child_success(tmp_path, monkeypatch):
    class Completed:
        returncode = 0
        stdout = b"WRONG_MARKER"
        stderr = b""

    monkeypatch.setattr(launcher.subprocess, "run", lambda *a, **k: Completed())
    plan = launcher.build_synthetic_plan(str(tmp_path), mode="OLD_TREE_TERMINATION")
    receipt = launcher.launch(plan)
    assert receipt["code"] == launcher.RECEIPT_CHILD_PROTOCOL_FAILED
    assert "old_tree" not in receipt


def test_failed_child_is_not_reported_as_success(tmp_path, monkeypatch):
    class Completed:
        returncode = 1
        stdout = launcher._EXPECTED_STDOUT["SMOKE"]
        stderr = b""

    monkeypatch.setattr(launcher.subprocess, "run", lambda *a, **k: Completed())
    plan = launcher.build_synthetic_plan(str(tmp_path), mode="SMOKE")
    assert launcher.launch(plan)["code"] == launcher.RECEIPT_CHILD_PROTOCOL_FAILED


def test_skeleton_status_is_unproved():
    assert launcher.LAUNCHER_STATUS == "SKELETON_HOST_GUARANTEES_UNPROVED"
    assert launcher.DESCENDANT_CONTAINMENT == "UNPROVED"
    assert launcher.PERSISTENCE_ELIMINATION == "UNPROVED"
