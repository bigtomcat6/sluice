"""Task D RED/GREEN suite: closed schemas and validation primitives.

Covers every implemented document schema, plus negative cases: unknown keys,
free-text keys, bool-as-int, null in a non-nullable slot, ASCII/byte bounds,
regex/enum violations, calendar/leap-second UTC, Base64 canonicality and the
cross-field constraints.
"""
from __future__ import annotations

import copy

import pytest

from _fixtures import (
    AUDIT,
    AUTH,
    C40,
    H64,
    HEX32,
    PK44,
    SIG88,
    UTC,
    UTC20,
    go,
    history,
    human_receipt,
    identity,
    incident,
    ledger,
    manifest,
    provider,
    report,
    signatures,
    sourceclock,
)
from haiv2 import schema as S
from haiv2 import schemas_v2 as SV
from haiv2.errors import HAIError


def ok(schema_id, doc):
    return SV.validate(schema_id, doc)


def bad(schema_id, doc, code="E_SCHEMA"):
    with pytest.raises(HAIError) as ei:
        SV.validate(schema_id, doc)
    assert ei.value.code == code


# ------------------------------------------------------------- primitives ---
def test_int_rejects_bool():
    with pytest.raises(HAIError):
        S.integer(0, 10)(True)
    with pytest.raises(HAIError):
        S.integer(0, 10)(False)


def test_int_range():
    assert S.integer(0, 10)(10) == 10
    for bad_value in (-1, 11, 10.0, "10"):
        with pytest.raises(HAIError):
            S.integer(0, 10)(bad_value)


def test_string_ascii_byte_bound():
    S.string(max_bytes=3)("abc")
    with pytest.raises(HAIError):
        S.string(max_bytes=2)("abc")
    with pytest.raises(HAIError):
        S.string(max_bytes=4)("é")  # non-ascii


def test_regex_and_enum():
    S.HASH64(H64)
    with pytest.raises(HAIError):
        S.HASH64("AA" * 32)
    with pytest.raises(HAIError):
        S.HASH64(H64 + "0")
    S.enum("A", "B")("A")
    with pytest.raises(HAIError):
        S.enum("A", "B")("C")


def test_null_and_nullable():
    S.null()(None)
    with pytest.raises(HAIError):
        S.null()(0)
    assert S.nullable(S.HASH64)(None) is None
    assert S.nullable(S.HASH64)(H64) == H64
    with pytest.raises(HAIError):
        S.nullable(S.HASH64)(0)


def test_utc_calendar_and_leap_second():
    S.UTC(UTC)
    S.UTC("2026-10-03T00:00:00.123456789Z")
    S.UTC20(UTC20)
    for bad_value in (
        "2026-02-30T00:00:00Z",  # impossible calendar day
        "2026-10-03T23:59:60Z",  # leap second
        "2026-10-03T00:00:00+00:00",  # offset not allowed
        "2026-10-03T00:00:00",  # missing Z
        "2026-10-03 00:00:00Z",  # space
    ):
        with pytest.raises(HAIError):
            S.UTC(bad_value)


def test_auth_exact_reference():
    S.AUTH(AUTH)
    S.AUTH("SYNTHETIC_AUTH_V2")
    with pytest.raises(HAIError):
        S.AUTH("SYNTHETIC")


def test_version_and_cost_and_reqid():
    S.VERSION("2.0.0")
    S.VERSION("1.2.3.4rc1")
    with pytest.raises(HAIError):
        S.VERSION("v2")
    S.COST(0)
    S.COST(1000000000)
    with pytest.raises(HAIError):
        S.COST(1000000001)
    S.REQID(HEX32)
    S.REQID("12345678-1234-1234-1234-123456789abc")
    with pytest.raises(HAIError):
        S.REQID("rawsession")


def test_b64_fixed_canonical():
    S.PK(PK44)
    S.SIG(SIG88)
    with pytest.raises(HAIError):
        S.PK("A" * 44)  # decodes to 33 bytes
    with pytest.raises(HAIError):
        S.PK(PK44[:-1])  # non-canonical / bad padding
    with pytest.raises(HAIError):
        S.PK(PK44.replace("=", ""))  # unpadded


# --------------------------------------------------------------- documents ---
def test_manifest_valid_all_profiles():
    for profile in ("SYNTHETIC", "INCIDENT", "GO_BOUNDARY"):
        ok("HAI_MANIFEST_V2", manifest(profile))


def test_manifest_unknown_and_free_text_rejected():
    doc = manifest()
    doc["extra"] = 1
    bad("HAI_MANIFEST_V2", doc)
    doc = manifest()
    doc["files"][0]["description"] = "x"
    bad("HAI_MANIFEST_V2", doc)


def test_manifest_cross_field():
    doc = manifest()
    doc["total_files"] = 9
    bad("HAI_MANIFEST_V2", doc)
    doc = manifest()
    doc["total_bytes"] = 99999
    bad("HAI_MANIFEST_V2", doc)
    doc = manifest()
    doc["files"][0]["relative_path"] = "other.json"
    bad("HAI_MANIFEST_V2", doc)
    doc = manifest()
    doc["files"][0]["sha256"] = doc["files"][1]["sha256"]
    ok("HAI_MANIFEST_V2", doc)  # duplicate content hashes are allowed
    doc = manifest()
    doc["files"][0]["schema_id"] = "WRONG"
    bad("HAI_MANIFEST_V2", doc)
    # A SYNTHETIC profile with an incident member set is rejected.
    doc = manifest()
    doc["profile"] = "SYNTHETIC"
    bad("HAI_MANIFEST_V2", doc)


def test_identity():
    ok("CANDIDATE_IDENTITY_V2", identity())
    bad("CANDIDATE_IDENTITY_V2", identity(status="C_CHANGED"))
    bad("CANDIDATE_IDENTITY_V2", identity(reserve_micro=0))


def test_history():
    ok("HISTORICAL_INDEX_V2", history())
    doc = history()
    doc["entries"][0]["target"] = "OPENROUTER"
    bad("HISTORICAL_INDEX_V2", doc)
    doc = history()
    doc["entries"][3]["ordinal"] = 8
    bad("HISTORICAL_INDEX_V2", doc)
    doc = history()
    doc["entries"] = doc["entries"][:8]
    bad("HISTORICAL_INDEX_V2", doc)


def test_sourceclock():
    ok("SOURCE_CLOCK_PROVENANCE_V2", sourceclock())
    doc = sourceclock()
    doc["proofs"][0]["class"] = "STORE_EPOCH_MILLISECONDS"
    bad("SOURCE_CLOCK_PROVENANCE_V2", doc)
    doc = sourceclock()
    doc["proofs"][0]["line_start"] = 5
    doc["proofs"][0]["line_end"] = 4
    bad("SOURCE_CLOCK_PROVENANCE_V2", doc)


def test_incident_containment_consistency():
    ok("INCIDENT_CLOSURE_V2", incident())
    # Contained with a pending gate is rejected.
    bad("INCIDENT_CLOSURE_V2", incident(state="AUDIT_SCOPE_INCIDENT_CONTAINED", gate_state="PENDING"))
    # Contained with all gates PASS is representable.
    ok("INCIDENT_CLOSURE_V2", incident(state="AUDIT_SCOPE_INCIDENT_CONTAINED", gate_state="PASS"))


def test_ledger():
    ok("CUMULATIVE_LEDGER_V2", ledger())
    doc = ledger()
    doc["cumulative_go"] = 6
    bad("CUMULATIVE_LEDGER_V2", doc)
    doc = ledger()
    doc["go_known_count"] = 1  # 1 + 5 != 5
    bad("CUMULATIVE_LEDGER_V2", doc)
    doc = ledger()
    doc["attempts"] = 2
    doc["pair_post_counts"] = [1]
    bad("CUMULATIVE_LEDGER_V2", doc)


def test_signatures():
    ok("ED25519_SIGNATURES_V2", signatures())
    doc = signatures()
    doc["proofs"] = list(reversed(doc["proofs"]))
    bad("ED25519_SIGNATURES_V2", doc)
    doc = signatures()
    doc["proofs"][1]["candidate"] = "ff" * 20
    bad("ED25519_SIGNATURES_V2", doc)
    doc = signatures()
    doc["proofs"][0]["signature"] = "A" * 88
    bad("ED25519_SIGNATURES_V2", doc)


def test_provider():
    ok("PROVIDER_PROVENANCE_V2", provider())
    doc = provider()
    doc["states"] = list(reversed(doc["states"]))
    bad("PROVIDER_PROVENANCE_V2", doc)
    doc = provider()
    doc["states"][0]["proof_refs"] = [H64, H64]
    bad("PROVIDER_PROVENANCE_V2", doc)


def test_go():
    ok("GO_BOUNDARY_V2", go())
    doc = go()
    doc["requests"][0]["actual_post"] = 2
    bad("GO_BOUNDARY_V2", doc)
    doc = go()
    doc["requests"][0]["receipt_state"] = "COMPLETE"
    doc["requests"][0]["missing_flags"] = ["CORE_EPOCH"]
    bad("GO_BOUNDARY_V2", doc)
    doc = go()
    doc["ttl_seconds"] = 3600
    bad("GO_BOUNDARY_V2", doc)


def test_report():
    ok("HAI_VERIFIER_REPORT_V2", report())
    doc = report(result="REJECT", exit_code=2)
    doc["checks"] = [{"check": name, "result": "REJECT"} for name in SV.REPORT_CHECKS]
    ok("HAI_VERIFIER_REPORT_V2", doc)
    bad("HAI_VERIFIER_REPORT_V2", report(exit_code=1))
    doc = report()
    doc["checks"] = list(reversed(doc["checks"]))
    bad("HAI_VERIFIER_REPORT_V2", doc)
    doc = report()
    doc["error_codes"] = ["E_SCHEMA", "E_SCHEMA"]
    bad("HAI_VERIFIER_REPORT_V2", doc)


def test_human_receipt():
    ok("HAI_HUMAN_RECEIPT_V2", human_receipt())
    bad("HAI_HUMAN_RECEIPT_V2", human_receipt(independence="SELF"))
    bad("HAI_HUMAN_RECEIPT_V2", human_receipt(verdict="OK"))


def test_incident_uses_full_four_provider_states_only():
    # The abbreviated/inferred labels are not representable anywhere.
    ok("INCIDENT_CLOSURE_V2", incident())
    for abbreviation in ("INCONCLUSIVE", "CONTAINED", "REPLACED", "NOT_RUN", "INACTIVE", "REQUIRED"):
        bad("INCIDENT_CLOSURE_V2", incident(go_state=abbreviation))
        bad("INCIDENT_CLOSURE_V2", incident(or_state=abbreviation))
    ok("INCIDENT_CLOSURE_V2", incident(go_state="PROVIDER_CREDENTIAL_ROTATION_REQUIRED"))


def test_report_uses_explicit_v2_field_names():
    ok("HAI_VERIFIER_REPORT_V2", report())
    # Renamed-contract keys must not be accepted.
    for legacy in ("version", "execution", "os", "arch", "state", "input_sha256"):
        doc = report()
        doc[legacy] = "x"
        bad("HAI_VERIFIER_REPORT_V2", doc)


def test_human_receipt_findings_are_integer_counts():
    ok("HAI_HUMAN_RECEIPT_V2", human_receipt(critical=2, important=5))
    bad("HAI_HUMAN_RECEIPT_V2", human_receipt(critical=["E_SCHEMA"]))
    bad("HAI_HUMAN_RECEIPT_V2", human_receipt(important=33))


def test_cost_and_quota_observed_flags_must_be_exact_bool():
    from _fixtures import request, request_post

    doc = request()
    doc["cost"] = {"state": "MISSING", "cost_nano": None, "observed": None}
    bad("GO_BOUNDARY_V2", go(requests=[doc, request_post()]))
    doc2 = request()
    doc2["quota"] = {"state": "MISSING", "quota_units": None, "units": "UNKNOWN", "observed": None}
    bad("GO_BOUNDARY_V2", go(requests=[doc2, request_post()]))


def test_ledger_has_run_fields():
    doc = ledger()
    for field in ("run_id", "recorded_at_utc", "case_id"):
        assert field in doc
        broken = ledger()
        del broken[field]
        bad("CUMULATIVE_LEDGER_V2", broken)


def test_unknown_schema_id():
    bad("NOPE", {})


def test_no_free_text_anywhere():
    # Free-text keys are rejected at any depth, even nested.
    doc = manifest()
    doc["files"][0]["source_record_sha256"] = H64
    doc["files"][0]["raw_message"] = "secret"
    bad("HAI_MANIFEST_V2", doc)
    doc = identity()
    doc["notes"] = "x"
    bad("CANDIDATE_IDENTITY_V2", doc)
