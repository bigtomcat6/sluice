"""Task B RED/GREEN suite: single HARD_AUDIT byte-bundle envelope.

WIRE = CJ2(envelope); envelope = format/version/manifest/members. Members are
exact logical_name/data_base64 pairs with canonical padded RFC4648 Base64.
No live state, environment or provider material is touched.
"""
from __future__ import annotations

import base64
import hashlib
import os
import sys

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "..", "tools", "hard-audit-v2"))

from haiv2 import cj2, wire  # noqa: E402
from haiv2.errors import HAIError  # noqa: E402

H = "aa" * 32


def manifest_for(names):
    return {
        "schema_id": "HAI_MANIFEST_V2",
        "files": [{"logical_name": n} for n in names],
    }


def pair(name, value):
    return name, cj2.dumps(value)


# ------------------------------------------------------------------ base64 ---
def test_base64_canonical_round_trip():
    for raw in (b"", b"a", b"ab", b"abc", b"\x00\xff" * 10):
        enc = wire.b64_encode(raw)
        assert isinstance(enc, str)
        assert wire.b64_decode(enc) == raw
        assert "@" not in enc and "-" not in enc and "_" not in enc


def test_base64_rejects_noncanonical():
    for bad in ("QQ", "QQ==\n", "Q Q==", "QQ+=", "QQ-_", "Q==="):
        with pytest.raises(HAIError) as ei:
            wire.b64_decode(bad)
        assert ei.value.code in ("E_CANONICAL", "E_BOUNDS"), bad


def test_base64_rejects_non_ascii_and_over_body():
    with pytest.raises(HAIError):
        wire.b64_decode("é")
    huge = "A" * (wire.BODY_MAX + 4)
    with pytest.raises(HAIError) as ei:
        wire.b64_decode(huge)
    assert ei.value.code == "E_BOUNDS"


# ----------------------------------------------------------------- envelope ---
def test_build_and_parse_round_trip():
    names = ["approved-a.json", "candidate-identity.json"]
    env = wire.build_envelope(manifest_for(names), [pair(n, {"n": n}) for n in names])
    blob = wire.canonical_wire(env)
    assert wire.parse_wire(blob) == env
    assert blob.startswith(b'{"format":"HARD_AUDIT_BYTE_BUNDLE","manifest":')


def test_members_sorted_unique():
    names = ["b.json", "a.json"]
    env = wire.build_envelope(manifest_for(names), [pair("b.json", 1), pair("a.json", 2)])
    got = [m["logical_name"] for m in env["members"]]
    assert got == ["a.json", "b.json"]
    # Duplicate member name is rejected on parse (and cannot be built).
    env2 = dict(env)
    env2["members"] = [dict(m) for m in env["members"]]
    env2["members"].append(dict(env2["members"][0]))
    with pytest.raises(HAIError) as ei:
        wire.parse_wire(cj2.dumps(env2))
    assert ei.value.code == "E_SCHEMA"


def test_member_set_must_equal_manifest_exactly():
    # Missing manifest member.
    with pytest.raises(HAIError) as ei:
        wire.build_envelope(manifest_for(["a.json", "b.json"]), [pair("a.json", 1)])
    assert ei.value.code == "E_SCHEMA"
    # Third member not in manifest.
    with pytest.raises(HAIError) as ei:
        wire.build_envelope(manifest_for(["a.json"]), [pair("a.json", 1), pair("c.json", 2)])
    assert ei.value.code == "E_SCHEMA"


def test_member_decoded_must_be_closed_cj2():
    env = {
        "format": "HARD_AUDIT_BYTE_BUNDLE",
        "version": 2,
        "manifest": manifest_for(["a.json"]),
        "members": [{"logical_name": "a.json", "data_base64": base64.b64encode(b"{not json").decode()}],
    }
    with pytest.raises(HAIError) as ei:
        wire.parse_wire(cj2.dumps(env))
    assert ei.value.code == "E_CANONICAL"


def test_member_decoded_over_bound_rejected():
    with pytest.raises(HAIError) as ei:
        wire.build_envelope(
            manifest_for(["a.json"]),
            [("a.json", b"x" * (wire.MEMBER_DECODED_MAX + 1))],
        )
    assert ei.value.code == "E_BOUNDS"


def test_count_and_total_bounds():
    with pytest.raises(HAIError) as ei:
        wire.build_envelope(manifest_for(["a.json"]), [])
    assert ei.value.code == "E_SCHEMA"


def test_exact_keys_rejected_on_member_and_envelope():
    bad_member = {
        "format": "HARD_AUDIT_BYTE_BUNDLE",
        "version": 2,
        "manifest": manifest_for(["a.json"]),
        "members": [{"logical_name": "a.json", "data_base64": "MQ==", "extra": 1}],
    }
    with pytest.raises(HAIError) as ei:
        wire.parse_wire(cj2.dumps(bad_member))
    assert ei.value.code == "E_SCHEMA"

    bad_env = {"format": "HARD_AUDIT_BYTE_BUNDLE", "version": 2, "manifest": manifest_for(["a.json"]), "members": [], "x": 1}
    with pytest.raises(HAIError) as ei:
        wire.parse_wire(cj2.dumps(bad_env))
    assert ei.value.code == "E_SCHEMA"


def test_format_and_version_fixed():
    env = wire.build_envelope(manifest_for(["a.json"]), [pair("a.json", 1)])
    for key, value in (("format", "OTHER"), ("version", 1)):
        bad = dict(env)
        bad[key] = value
        with pytest.raises(HAIError) as ei:
            wire.parse_wire(cj2.dumps(bad))
        assert ei.value.code == "E_SCHEMA"


# ------------------------------------------------------------------ digests ---
def test_manifest_sha256_is_sha256_of_cj2_manifest():
    manifest = manifest_for(["a.json"])
    assert wire.manifest_sha256(manifest) == hashlib.sha256(cj2.dumps(manifest)).hexdigest()


def test_root_digest_domain_separated_from_manifest():
    env = wire.build_envelope(manifest_for(["a.json"]), [pair("a.json", 1)])
    root = wire.root_sha256(env)
    assert root != wire.manifest_sha256(env["manifest"])
    preimage = b"HARD_AUDIT_BYTE_BUNDLE_V2\x00" + cj2.dumps(env)
    assert root == hashlib.sha256(preimage).hexdigest()


def test_cyclic_digest_fields_forbidden():
    manifest = manifest_for(["a.json"])
    manifest["input_sha256"] = H
    with pytest.raises(HAIError) as ei:
        wire.build_envelope(manifest, [pair("a.json", 1)])
    assert ei.value.code == "E_SCHEMA"


def test_wire_over_bound_rejected():
    # Build a legal envelope, then assert parse enforces WIRE_MAX on raw bytes.
    env = wire.build_envelope(manifest_for(["a.json"]), [pair("a.json", 1)])
    with pytest.raises(HAIError) as ei:
        wire.parse_wire(cj2.dumps(env), max_wire=10)
    assert ei.value.code == "E_BOUNDS"


def test_parse_requires_canonical_bytes():
    env = wire.build_envelope(manifest_for(["a.json"]), [pair("a.json", 1)])
    noncanonical = cj2.dumps(env)[:-1] + b" "
    with pytest.raises(HAIError):
        wire.parse_wire(noncanonical)


def test_validate_bindings_rejects_arbitrary_manifest_bytes():
    data = b"1"
    manifest = {
        "files": [
            {
                "logical_name": "a.json",
                "sha256": "00" * 32,
                "byte_size": len(data),
            }
        ]
    }
    with pytest.raises(HAIError) as ei:
        wire.validate_bindings(manifest, {"a.json": data})
    assert ei.value.code == "E_DIGEST"
    # A matching binding is accepted.
    import hashlib

    manifest["files"][0]["sha256"] = hashlib.sha256(data).hexdigest()
    wire.validate_bindings(manifest, {"a.json": data})


def test_large_wire_parses_beyond_standalone_document_bound():
    # An envelope may exceed the standalone CJ2 input bound (2097152) while
    # staying within WIRE_MAX (3145728); each member is still <= 262144.
    names = [f"m{index}.json" for index in range(8)]
    members = [(name, cj2.dumps({"d": "x" * 250000})) for name in names]
    env = wire.build_envelope(manifest_for(names), members)
    raw = wire.canonical_wire(env)
    assert len(raw) > cj2.MAX_INPUT_BYTES
    assert len(raw) <= wire.WIRE_MAX
    # The standalone-document bound rejects it ...
    with pytest.raises(HAIError) as ei:
        cj2.loads(raw)
    assert ei.value.code == "E_BOUNDS"
    # ... but the wire parser honours its own explicit bound.
    assert wire.parse_wire(raw) == env


def test_base64_body_bound_allows_wire_max_member():
    # BODY_MAX (349528) is the Base64 limit; decoded members stay <= 262144.
    raw = b"a" * wire.MEMBER_DECODED_MAX
    encoded = wire.b64_encode(raw)
    assert len(encoded) <= wire.BODY_MAX
    assert wire.b64_decode(encoded) == raw
    with pytest.raises(HAIError) as ei:
        wire.b64_encode(b"a" * (wire.MEMBER_DECODED_MAX + 1))
    assert ei.value.code == "E_BOUNDS"
