"""Task A RED/GREEN suite: strict CJ2 canonical JSON.

Run from the worktree root with the private interpreter, e.g.::

    dist/hard-audit-v2-private/venv/bin/python -m pytest \
        tests/hard-audit-v2/test_cj2.py -q

These tests are the specification of the accepted canonical form. They do not
read live state or environment.
"""
from __future__ import annotations

import os
import sys

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "..", "tools", "hard-audit-v2"))

from haiv2 import cj2  # noqa: E402
from haiv2.errors import HAIError  # noqa: E402


def dump(value, **kw):
    return cj2.dumps(value, **kw)


def load(data: bytes, **kw):
    return cj2.loads(data, **kw)


# ---------------------------------------------------------------- encoder ---
def test_encodes_scalars_canonically():
    assert dump(None) == b"null"
    assert dump(True) == b"true"
    assert dump(False) == b"false"
    assert dump(0) == b"0"
    assert dump(42) == b"42"
    assert dump((1 << 53) - 1) == b"9007199254740991"


def test_sorts_object_keys_ascii():
    assert dump({"b": 1, "a": 2}) == b'{"a":2,"b":1}'
    # ASCII byte order: uppercase before lowercase.
    assert dump({"a": 1, "A": 2, "_": 3}) == b'{"A":2,"_":3,"a":1}'


def test_no_whitespace_and_fixed_array_order():
    assert dump([1, 2, 3]) == b"[1,2,3]"
    assert dump({"x": [True, None, 7]}) == b'{"x":[true,null,7]}'


def test_slash_is_not_escaped():
    assert dump("a/b") == b'"a/b"'
    assert dump({"p": "a/b"}) == b'{"p":"a/b"}'


def test_minimal_escaping():
    assert dump('"') == b'"\\""'
    assert dump("\\") == b'"\\\\"'
    assert dump("\n\t\r\b\f") == b'"\\n\\t\\r\\b\\f"'
    assert dump("\x00\x1f") == b'"\\u0000\\u001f"'
    # Non-ASCII is emitted raw (minimal), not \\u-escaped.
    assert dump("é") == '"é"'.encode("utf-8")


def test_rejects_out_of_range_int():
    with pytest.raises(HAIError) as ei:
        dump(1 << 53)
    assert ei.value.code == "E_BOUNDS"


def test_rejects_negative_and_float():
    for bad in (-1, 1.0, float("nan"), float("inf")):
        with pytest.raises(HAIError) as ei:
            dump(bad)
        assert ei.value.code == "E_CANONICAL", bad


def test_rejects_non_string_keys_and_unknown_types():
    with pytest.raises(HAIError):
        dump({1: "x"})
    with pytest.raises(HAIError):
        dump(object())


def test_rejects_depth_over_bound():
    nested = 0
    for _ in range(cj2.MAX_DEPTH + 1):
        nested = [nested]
    with pytest.raises(HAIError) as ei:
        dump(nested)
    assert ei.value.code == "E_BOUNDS"


def test_rejects_oversize_string():
    with pytest.raises(HAIError) as ei:
        dump("a" * (cj2.MAX_STRING_BYTES + 1))
    assert ei.value.code == "E_BOUNDS"


# ---------------------------------------------------------------- decoder ---
def test_round_trip_valid():
    for value in (
        None,
        True,
        False,
        0,
        (1 << 53) - 1,
        "a/b\n",
        {"b": [1, {"c": []}], "a": "é"},
    ):
        assert load(dump(value)) == value


def test_rejects_duplicate_keys_before_canonicalization():
    with pytest.raises(HAIError) as ei:
        load(b'{"a":1,"a":2}')
    assert ei.value.code == "E_CANONICAL"


def test_rejects_object_order_not_sorted():
    with pytest.raises(HAIError) as ei:
        load(b'{"b":1,"a":2}')
    assert ei.value.code == "E_CANONICAL"


def test_rejects_whitespace():
    for raw in (b'{"a": 1}', b'{ "a":1}', b'[1, 2]', b'{"a":1}\n', b'\t{"a":1}'):
        with pytest.raises(HAIError) as ei:
            load(raw)
        assert ei.value.code == "E_CANONICAL", raw


def test_rejects_trailing_bytes_and_lf():
    for raw in (b"1 2", b"{}x", b"null\n", b"[]\n"):
        with pytest.raises(HAIError):
            load(raw)


def test_rejects_bom():
    with pytest.raises(HAIError) as ei:
        load(b"\xef\xbb\xbf{}")
    assert ei.value.code == "E_CANONICAL"


def test_bool_is_valid_json_but_not_an_integer():
    # bool is valid JSON; the decoded value must stay a bool and must never
    # alias the integer 1/0. Integer slots are enforced by the schema layer.
    assert load(b"true") is True
    assert load(b"false") is False
    assert type(load(b"true")) is bool
    assert type(load(b"true")) is not int
    # The canonical bytes for a bool are exactly true/false, never 1/0.
    assert dump(load(b"true")) == b"true"
    assert dump(load(b"false")) == b"false"


def test_rejects_canonical_int_violations():
    for raw in (b"-1", b"+1", b"01", b"1.0", b"1e3", b"NaN", b"Infinity", b"0x1"):
        with pytest.raises(HAIError) as ei:
            load(raw)
        assert ei.value.code in ("E_CANONICAL", "E_BOUNDS"), raw


def test_rejects_overflowing_int():
    with pytest.raises(HAIError) as ei:
        load(b"9007199254740992")  # 2^53
    assert ei.value.code == "E_BOUNDS"


def test_rejects_input_over_bound_before_parse():
    big = b"[" + b"0," * (cj2.MAX_INPUT_BYTES // 2) + b"0]"
    with pytest.raises(HAIError) as ei:
        load(big)
    assert ei.value.code == "E_BOUNDS"


def test_rejects_depth_over_bound_in_input():
    raw = b"[" * (cj2.MAX_DEPTH + 1) + b"]" * (cj2.MAX_DEPTH + 1)
    with pytest.raises(HAIError) as ei:
        load(raw)
    assert ei.value.code == "E_BOUNDS"


def test_reencoding_equality_required():
    # A non-minimal escape must be rejected because re-encoding differs.
    for raw in (b'"\\u0041"', b'"\\/"', b'"\\u00e9"'):
        with pytest.raises(HAIError) as ei:
            load(raw)
        assert ei.value.code == "E_CANONICAL", raw


def test_invalid_utf8_rejected():
    with pytest.raises(HAIError):
        load(b'"\xff"')


def test_loads_requires_bytes():
    with pytest.raises(HAIError):
        load("{}")  # type: ignore[arg-type]


def test_lone_surrogate_rejected():
    with pytest.raises(HAIError):
        load(b'"\\ud800"')
