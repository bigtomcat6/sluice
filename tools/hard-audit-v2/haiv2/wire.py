"""Task B: the single HARD_AUDIT V2 byte-bundle envelope.

There is exactly one wire form::

    WIRE = CJ2(envelope)
    envelope = {
      "format": "HARD_AUDIT_BYTE_BUNDLE",
      "version": 2,
      "manifest": {...closed manifest schema...},
      "members": [{"logical_name": <ascii>, "data_base64": <canonical>}, ...]
    }

Member payloads are canonical padded RFC4648 Base64 of closed CJ2 documents.
Member names are ASCII, sorted and unique, and must equal the manifest file set
exactly (one member per manifest entry). No digest is stored in the envelope:
the manifest digest and the root digest are external, non-cyclic values.

Bounds (settled values): body (Base64 of one member) 349528, decoded member
262144, member count 32, decoded total 2097152, manifest 65536, wire 3145728.
"""
from __future__ import annotations

import base64
import binascii
import hashlib
from typing import Any, Iterable

from . import cj2
from .errors import E_BOUNDS, E_CANONICAL, E_DIGEST, E_SCHEMA, HAIError

FORMAT = "HARD_AUDIT_BYTE_BUNDLE"
VERSION = 2
ROOT_DOMAIN = b"HARD_AUDIT_BYTE_BUNDLE_V2"

BODY_MAX = 349528
MEMBER_DECODED_MAX = 262144
MEMBER_COUNT_MAX = 32
DECODED_TOTAL_MAX = 2097152
MANIFEST_MAX = 65536
WIRE_MAX = 3145728

_ENVELOPE_KEYS = frozenset({"format", "version", "manifest", "members"})
_MEMBER_KEYS = frozenset({"logical_name", "data_base64"})
_CYCLIC_KEYS = frozenset({"manifest_sha256", "input_sha256", "root_sha256"})
_B64_ALPHABET = frozenset("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=")


def _ascii(value: str) -> bool:
    try:
        value.encode("ascii", "strict")
    except (UnicodeEncodeError, AttributeError):
        return False
    return True


# ------------------------------------------------------------------ base64 ---
def b64_encode(raw: bytes) -> str:
    if not isinstance(raw, bytes):
        raise HAIError(E_CANONICAL)
    if len(raw) > MEMBER_DECODED_MAX:
        raise HAIError(E_BOUNDS)
    return base64.b64encode(raw).decode("ascii")


def b64_decode(text: str) -> bytes:
    if not isinstance(text, str) or not _ascii(text):
        raise HAIError(E_CANONICAL)
    if len(text) > BODY_MAX:
        raise HAIError(E_BOUNDS)
    if len(text) % 4 != 0 or any(ch not in _B64_ALPHABET for ch in text):
        raise HAIError(E_CANONICAL)
    try:
        raw = base64.b64decode(text, validate=True)
    except (binascii.Error, ValueError):
        raise HAIError(E_CANONICAL) from None
    if len(raw) > MEMBER_DECODED_MAX:
        raise HAIError(E_BOUNDS)
    # Strict canonical: re-encode must reproduce the exact input.
    if base64.b64encode(raw).decode("ascii") != text:
        raise HAIError(E_CANONICAL)
    return raw


# ----------------------------------------------------------------- envelope ---
def _member_names(manifest: dict[str, Any]) -> list[str]:
    files = manifest.get("files")
    if not isinstance(files, list) or not files:
        raise HAIError(E_SCHEMA)
    names: list[str] = []
    for entry in files:
        if not isinstance(entry, dict):
            raise HAIError(E_SCHEMA)
        name = entry.get("logical_name")
        if not isinstance(name, str) or not _ascii(name):
            raise HAIError(E_SCHEMA)
        names.append(name)
    if len(set(names)) != len(names):
        raise HAIError(E_SCHEMA)
    return names


def _reject_cyclic(node: Any) -> None:
    if isinstance(node, dict):
        for key, value in node.items():
            if key in _CYCLIC_KEYS:
                raise HAIError(E_SCHEMA)
            _reject_cyclic(value)
    elif isinstance(node, list):
        for item in node:
            _reject_cyclic(item)


def _validate_envelope(env: Any, max_wire: int | None) -> dict[str, Any]:
    if not isinstance(env, dict) or frozenset(env.keys()) != _ENVELOPE_KEYS:
        raise HAIError(E_SCHEMA)
    if env["format"] != FORMAT or env["version"] != VERSION:
        raise HAIError(E_SCHEMA)
    manifest = env["manifest"]
    if not isinstance(manifest, dict):
        raise HAIError(E_SCHEMA)
    _reject_cyclic(manifest)
    manifest_names = _member_names(manifest)
    if len(cj2.dumps(manifest)) > MANIFEST_MAX:
        raise HAIError(E_BOUNDS)

    members = env["members"]
    if not isinstance(members, list):
        raise HAIError(E_SCHEMA)
    if not (1 <= len(members) <= MEMBER_COUNT_MAX):
        raise HAIError(E_SCHEMA)

    seen: set[str] = set()
    names: list[str] = []
    total = 0
    for member in members:
        if not isinstance(member, dict) or frozenset(member.keys()) != _MEMBER_KEYS:
            raise HAIError(E_SCHEMA)
        name = member["logical_name"]
        if not isinstance(name, str) or not _ascii(name) or name in seen:
            raise HAIError(E_SCHEMA)
        seen.add(name)
        names.append(name)
        raw = b64_decode(member["data_base64"])
        total += len(raw)
        if total > DECODED_TOTAL_MAX:
            raise HAIError(E_BOUNDS)
        try:
            cj2.loads(raw)
        except HAIError as exc:
            # Members must be closed canonical JSON documents.
            if exc.code == E_BOUNDS:
                raise
            raise HAIError(E_CANONICAL) from None

    if names != sorted(names):
        raise HAIError(E_SCHEMA)
    if set(names) != set(manifest_names):
        raise HAIError(E_SCHEMA)

    if max_wire is not None:
        blob = cj2.dumps(env, max_string_bytes=BODY_MAX)
        if len(blob) > max_wire:
            raise HAIError(E_BOUNDS)
    return env


def build_envelope(manifest: dict[str, Any], members: Iterable[tuple[str, bytes]]) -> dict[str, Any]:
    """Build the validated envelope from a manifest and (name, raw) pairs."""
    if not isinstance(manifest, dict):
        raise HAIError(E_SCHEMA)
    _reject_cyclic(manifest)
    manifest_names = set(_member_names(manifest))

    encoded: dict[str, str] = {}
    for name, raw in members:
        if not isinstance(name, str) or name in encoded:
            raise HAIError(E_SCHEMA)
        encoded[name] = b64_encode(raw)
    if set(encoded) != manifest_names or len(encoded) != len(manifest_names):
        raise HAIError(E_SCHEMA)

    env = {
        "format": FORMAT,
        "version": VERSION,
        "manifest": manifest,
        "members": [
            {"logical_name": name, "data_base64": encoded[name]} for name in sorted(encoded)
        ],
    }
    return _validate_envelope(env, WIRE_MAX)


def canonical_wire(envelope: dict[str, Any]) -> bytes:
    _validate_envelope(envelope, WIRE_MAX)
    return cj2.dumps(envelope, max_string_bytes=BODY_MAX)


def parse_wire(data: bytes, *, max_wire: int = WIRE_MAX) -> dict[str, Any]:
    if not isinstance(data, bytes):
        raise HAIError(E_CANONICAL)
    if len(data) > max_wire:
        raise HAIError(E_BOUNDS)
    # The wire parser must honour its own wire bound (WIRE_MAX), not the much
    # smaller standalone-document bound, otherwise a legal large envelope is
    # rejected before the envelope validator can run.
    env = cj2.loads(data, max_bytes=max_wire, max_string_bytes=BODY_MAX)
    return _validate_envelope(env, max_wire)


def manifest_sha256(manifest: dict[str, Any]) -> str:
    return hashlib.sha256(cj2.dumps(manifest)).hexdigest()


def root_sha256(envelope: dict[str, Any]) -> str:
    return hashlib.sha256(
        ROOT_DOMAIN + b"\x00" + cj2.dumps(envelope, max_string_bytes=BODY_MAX)
    ).hexdigest()


def validate_bindings(manifest: dict[str, Any], members: dict[str, bytes]) -> None:
    """Require every manifest entry to bind its exact member bytes.

    This is the anti-arbitrary-manifest check: a manifest whose entry digest or
    size does not match the sealed member bytes is rejected before publication.
    """
    for entry in manifest["files"]:
        data = members.get(entry["logical_name"])
        if data is None:
            raise HAIError(E_DIGEST)
        if len(data) != entry["byte_size"] or hashlib.sha256(data).hexdigest() != entry["sha256"]:
            raise HAIError(E_DIGEST)


def decoded_members(envelope: dict[str, Any]) -> dict[str, bytes]:
    """Return ``{logical_name: raw bytes}`` for a validated envelope."""
    _validate_envelope(envelope, WIRE_MAX)
    return {m["logical_name"]: b64_decode(m["data_base64"]) for m in envelope["members"]}
