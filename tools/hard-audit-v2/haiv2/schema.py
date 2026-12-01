"""Task D primitives: a small closed-schema validator.

Design rules taken directly from the settled brief:

* every object has exact mandatory keys and rejects unknown keys at any depth
* every string carries an ASCII byte bound and optionally a regex or enum
* every integer is an exact ``int`` (never ``bool``) with an explicit range
* ``null`` appears only where a schema explicitly wraps a field as nullable
* no free text is representable: closed objects plus a forbidden-key scan

Validators raise ``HAIError(E_SCHEMA)`` on any deviation.
"""
from __future__ import annotations

import base64
import binascii
import datetime as _dt
import re
from typing import Any, Callable, NoReturn

from .errors import E_SCHEMA, HAIError

Validator = Callable[[Any], Any]

# Free-text field names forbidden at any depth, even if a schema were wrong.
FORBIDDEN_KEYS = frozenset(
    {
        "notes",
        "note",
        "details",
        "detail",
        "description",
        "raw_message",
        "error_message",
        "message",
        "comment",
        "comments",
        "free_text",
        "freetext",
        "text",
        "reason",
    }
)

_AUTH_LIVE = "user-message-2026-09-30-LIVE-T18-VALIDATION-C171"
_AUTH_SYNTH = "SYNTHETIC_AUTH_V2"

_UTC_RE = re.compile(r"\A([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(\.[0-9]{1,9})?Z\Z")


def _fail() -> NoReturn:
    raise HAIError(E_SCHEMA)


def _ascii_bytes(value: str) -> bytes:
    try:
        return value.encode("ascii", "strict")
    except (UnicodeEncodeError, AttributeError):
        _fail()


# ---------------------------------------------------------------- strings ---
def string(*, min_bytes: int = 0, max_bytes: int = 64, pattern: str | None = None, ascii_only: bool = True) -> Validator:
    compiled = re.compile(pattern) if pattern is not None else None

    def check(value: Any) -> str:
        if not isinstance(value, str):
            _fail()
        raw = _ascii_bytes(value) if ascii_only else value.encode("utf-8")
        if len(raw) < min_bytes or len(raw) > max_bytes:
            _fail()
        if compiled is not None and compiled.fullmatch(value) is None:
            _fail()
        return value

    return check


def enum(*values: str, max_bytes: int | None = None) -> Validator:
    allowed = frozenset(values)
    limit = max_bytes if max_bytes is not None else max([64] + [len(v.encode("ascii", "ignore")) for v in values])

    def check(value: Any) -> str:
        if not isinstance(value, str):
            _fail()
        raw = _ascii_bytes(value)
        if len(raw) > limit or value not in allowed:
            _fail()
        return value

    return check


def literal(expected: str, *, max_bytes: int | None = None) -> Validator:
    limit = max_bytes if max_bytes is not None else len(expected.encode("ascii"))
    return enum(expected, max_bytes=limit)


# ------------------------------------------------------------------ numbers ---
def integer(lo: int, hi: int) -> Validator:
    def check(value: Any) -> int:
        if isinstance(value, bool) or not isinstance(value, int):
            _fail()
        if value < lo or value > hi:
            _fail()
        return value

    return check


def boolean() -> Validator:
    def check(value: Any) -> bool:
        if not isinstance(value, bool):
            _fail()
        return value

    return check


def null() -> Validator:
    def check(value: Any) -> None:
        if value is not None:
            _fail()
        return None

    return check


def nullable(inner: Validator) -> Validator:
    def check(value: Any) -> Any:
        if value is None:
            return None
        return inner(value)

    return check


def one_of(*validators: Validator) -> Validator:
    def check(value: Any) -> Any:
        for validator in validators:
            try:
                return validator(value)
            except HAIError:
                continue
        _fail()

    return check


# ---------------------------------------------------------------- compound ---
def obj(fields: dict[str, Validator]) -> Validator:
    expected = frozenset(fields)

    def check(value: Any) -> dict[str, Any]:
        if not isinstance(value, dict) or frozenset(value) != expected:
            _fail()
        for name, validator in fields.items():
            validator(value[name])
        return value

    return check


def arr(item: Validator, *, min_len: int = 0, max_len: int | None = None) -> Validator:
    def check(value: Any) -> list[Any]:
        if not isinstance(value, list):
            _fail()
        if len(value) < min_len or (max_len is not None and len(value) > max_len):
            _fail()
        for element in value:
            item(element)
        return value

    return check


# ------------------------------------------------------------ common forms ---
HASH64 = string(min_bytes=64, max_bytes=64, pattern=r"[0-9a-f]{64}")
C40 = string(min_bytes=40, max_bytes=40, pattern=r"[0-9a-f]{40}")
HEX32 = string(min_bytes=32, max_bytes=32, pattern=r"[0-9a-f]{32}")
UUID36 = string(
    min_bytes=36,
    max_bytes=36,
    pattern=r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
)
REQID = one_of(HEX32, UUID36)
AUDIT_ID = string(min_bytes=38, max_bytes=38, pattern=r"AUDIT-[0-9a-f]{32}")


def _utc_base(value: str) -> None:
    match = _UTC_RE.fullmatch(value)
    if match is None:
        _fail()
    year, month, day, hour, minute, second = (int(match.group(i)) for i in range(1, 7))
    if second > 59:  # no leap second
        _fail()
    if hour > 23 or minute > 59:
        _fail()
    try:
        _dt.date(year, month, day)
    except ValueError:
        _fail()
    # No offset is representable: the pattern requires the literal Z suffix.


def utc() -> Validator:
    def check(value: Any) -> str:
        if not isinstance(value, str) or not (20 <= len(value) <= 30):
            _fail()
        _ascii_bytes(value)
        _utc_base(value)
        return value

    return check


def utc20() -> Validator:
    def check(value: Any) -> str:
        if not isinstance(value, str) or len(value) != 20:
            _fail()
        _ascii_bytes(value)
        _utc_base(value)
        return value

    return check


UTC = utc()
UTC20 = utc20()

AUTH = one_of(
    string(min_bytes=len(_AUTH_LIVE), max_bytes=96, pattern=re.escape(_AUTH_LIVE)),
    string(min_bytes=len(_AUTH_SYNTH), max_bytes=96, pattern=re.escape(_AUTH_SYNTH)),
)

VERSION = string(min_bytes=3, max_bytes=32, pattern=r"[0-9]{1,3}(\.[0-9]{1,3}){1,3}([a-z]{1,4}[0-9]{1,3})?")

COST = integer(0, 1000000000)


def b64_fixed(nbytes: int) -> Validator:
    def check(value: Any) -> str:
        if not isinstance(value, str):
            _fail()
        _ascii_bytes(value)
        if len(value) > 4 * ((nbytes + 2) // 3):
            _fail()
        try:
            raw = base64.b64decode(value, validate=True)
        except (binascii.Error, ValueError):
            _fail()
        if len(raw) != nbytes:
            _fail()
        if base64.b64encode(raw).decode("ascii") != value:
            _fail()
        return value

    return check


PK = b64_fixed(32)  # canonical Base64 decoding to 32 bytes
SIG = b64_fixed(64)  # canonical Base64 decoding to 64 bytes

SIGNER_ID = string(min_bytes=42, max_bytes=42, pattern=r"audit-run-[0-9a-f]{32}")


# ----------------------------------------------------------- document root ---
def _scan_forbidden(value: Any) -> None:
    if isinstance(value, dict):
        for key, child in value.items():
            if key in FORBIDDEN_KEYS:
                _fail()
            _scan_forbidden(child)
    elif isinstance(value, list):
        for child in value:
            _scan_forbidden(child)


def validate_document(schema: Validator, value: Any, *, constraints: Callable[[Any], None] | None = None) -> Any:
    if not isinstance(value, dict):
        _fail()
    _scan_forbidden(value)
    schema(value)
    if constraints is not None:
        constraints(value)
    return value


def validated(inner: Validator, constraints: Callable[[Any], None]) -> Validator:
    """Return a validator that runs ``inner`` then ``constraints``."""

    def check(value: Any) -> Any:
        inner(value)
        constraints(value)
        return value

    return check
