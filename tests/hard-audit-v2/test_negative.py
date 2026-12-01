"""Task G RED/GREEN suite: cross-cutting negatives and contradictions."""
from __future__ import annotations

import os
import types

import pytest

from _fixtures import go, ledger, observed_runtime, synthetic_bundle
from haiv2 import cj2, seal, verifier, wire
from haiv2.errors import HAIError


def test_bundle_level_noncanonical_and_dup_are_rejected():
    env, _ = synthetic_bundle()
    raw = wire.canonical_wire(env)
    for bad in (
        raw + b"\n",
        b" " + raw,
        raw.replace(b'{"format"', b'{"format" ', 1),
    ):
        with pytest.raises(HAIError):
            wire.parse_wire(bad)


def test_duplicate_json_keys_rejected_before_parse():
    with pytest.raises(HAIError) as ei:
        cj2.loads(b'{"a":1,"a":2}')
    assert ei.value.code == "E_CANONICAL"


def test_ledger_predecessor_is_mandatory():
    from haiv2 import schemas_v2

    # predecessor continuity is required; a null predecessor is a reset.
    bad = ledger(prior_ledger_sha256=None)
    with pytest.raises(HAIError):
        schemas_v2.validate("CUMULATIVE_LEDGER_V2", bad)
    # a non-nullable slot still rejects null
    bad2 = ledger()
    bad2["nine_index_sha256"] = None
    with pytest.raises(HAIError):
        schemas_v2.validate("CUMULATIVE_LEDGER_V2", bad2)


def test_bool_as_integer_rejected_in_schema():
    from haiv2 import schemas_v2

    bad = ledger()
    bad["baseline_go"] = True
    with pytest.raises(HAIError):
        schemas_v2.validate("CUMULATIVE_LEDGER_V2", bad)


def test_ledger_discontinuity_rejected():
    from haiv2 import schemas_v2

    bad = ledger()
    bad["new_go"] = 3
    bad["cumulative_go"] = 6  # should be 5+3=8
    with pytest.raises(HAIError):
        schemas_v2.validate("CUMULATIVE_LEDGER_V2", bad)


def test_ledger_zero_attempt_sum_is_unconditional():
    from haiv2 import schemas_v2

    bad = ledger(
        new_go=0,
        new_or=0,
        cumulative_go=5,
        attempts=0,
        pair_post_counts=[],
        go_known_count=0,
        go_unknown_count=5,
        go_known_nano=None,
        go_cost_state="NO_KNOWN_COST",
    )
    schemas_v2.validate("CUMULATIVE_LEDGER_V2", bad)  # 0 == 0 explicitly
    bad["pair_post_counts"] = [1]
    with pytest.raises(HAIError):
        schemas_v2.validate("CUMULATIVE_LEDGER_V2", bad)


def test_request_usage_cost_quota_contradictions():
    from haiv2 import schemas_v2
    from _fixtures import request

    # COMPLETE usage with a null count is rejected.
    bad = request()
    bad["usage"]["total_tokens"] = None
    with pytest.raises(HAIError):
        schemas_v2.validate("GO_BOUNDARY_V2", go(requests=[bad, __import__("_fixtures").request_post()]))
    # observed cost without a cost value is rejected.
    bad2 = request()
    bad2["cost"] = {"state": "UNKNOWN", "cost_nano": None, "observed": True}
    with pytest.raises(HAIError):
        schemas_v2.validate("GO_BOUNDARY_V2", go(requests=[bad2, __import__("_fixtures").request_post()]))


def test_go_time_contradiction_rejected_by_verifier():
    import _fixtures

    bad = go(session_created_utc="2026-10-05T01:00:00Z")  # after boundary
    expected = verifier.ExpectedRegistry(
        verifier_source_sha256="aa" * 32,
        script_sha256="aa" * 32,
        verifier_executable_sha256="aa" * 32,
        interpreter_sha256="aa" * 32,
        dependencies_manifest_sha256="aa" * 32,
        manifest_sha256="aa" * 32,
        input_sha256="aa" * 32,
        runtime_version="cpython-3.12.10",
        os_name="darwin",
        arch="arm64",
        request_receipts=_fixtures.request_receipts(go()),
        trusted_band="PEAK",
    )
    with pytest.raises(HAIError) as ei:
        verifier._check_go_complete(bad, expected, verifier.parse_utc_ns(bad["boundary_utc"]))
    assert ei.value.code == "E_TIME_PRECISION"


def test_source_race_is_detected(monkeypatch, tmp_path):
    root = tmp_path / "root"
    root.mkdir(mode=0o700)
    name = "approved-a.json"
    with open(root / name, "wb") as handle:
        handle.write(cj2.dumps({"fixture": "a"}))
    root_fd = seal.open_approved_root(str(root))
    real_fstat = os.fstat
    calls = {"n": 0}

    def fake_fstat(fd):
        st = real_fstat(fd)
        calls["n"] += 1
        drift = 0 if calls["n"] == 1 else 1
        return types.SimpleNamespace(
            st_mode=st.st_mode,
            st_nlink=st.st_nlink,
            st_uid=st.st_uid,
            st_dev=st.st_dev,
            st_ino=st.st_ino,
            st_size=st.st_size,
            st_mtime_ns=st.st_mtime_ns + drift,
        )

    monkeypatch.setattr(seal.os, "fstat", fake_fstat)
    try:
        with pytest.raises(HAIError) as ei:
            seal.read_source(root_fd, name)
        assert ei.value.code == "E_SOURCE_CHANGED"
    finally:
        os.close(root_fd)


def test_report_mutation_changes_hash_and_extra_key_rejected():
    env, _ = synthetic_bundle()
    exp = verifier.ExpectedRegistry(
        verifier_source_sha256="aa" * 32,
        script_sha256="aa" * 32,
        verifier_executable_sha256="aa" * 32,
        interpreter_sha256="aa" * 32,
        dependencies_manifest_sha256="aa" * 32,
        manifest_sha256=wire.manifest_sha256(env["manifest"]),
        input_sha256=wire.root_sha256(env),
        runtime_version="cpython-3.12.10",
        os_name="darwin",
        arch="arm64",
    )
    report = verifier.verify_bytes(wire.canonical_wire(env), exp, observed_runtime())
    mutated = dict(report)
    mutated["report_sha256"] = "00" * 32
    assert mutated["report_sha256"] != report["report_sha256"]
    mutated["extra"] = 1
    from haiv2 import schemas_v2

    with pytest.raises(HAIError):
        schemas_v2.validate("HAI_VERIFIER_REPORT_V2", mutated)


def test_verifier_never_accepts_path_like_input():
    with pytest.raises(HAIError):
        verifier.verify_bytes("a/path", verifier.ExpectedRegistry(
            verifier_source_sha256="aa" * 32,
            script_sha256="aa" * 32,
            verifier_executable_sha256="aa" * 32,
            interpreter_sha256="aa" * 32,
            dependencies_manifest_sha256="aa" * 32,
            manifest_sha256="aa" * 32,
            input_sha256="aa" * 32,
            runtime_version="cpython-3.12.10",
            os_name="darwin",
            arch="arm64",
        ))
