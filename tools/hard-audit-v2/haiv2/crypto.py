"""Task F: pure Ed25519 (RFC 8032) over pinned PyNaCl/libsodium.

Only the documented PyNaCl API is used: ``VerifyKey.verify(message, signature)``
for verification and ``SigningKey(seed)`` for synthesising *public RFC test
vectors only*. ``SigningKey.generate`` is never called for production material,
and no real provider key is read, hashed, signed or rotated here.

The signed message is exactly::

    b"T18_GO_SIGNED_PAYLOAD_V2" + b"\\x00" + CJ2(payload)

Verification rejects non-canonical Base64, non-canonical or small-order public
points, non-canonical ``S`` scalars, malformed signatures, and any change to the
payload, candidate, package, boundary, public key or context.
"""
from __future__ import annotations

import base64
import hashlib
from typing import Any

import nacl.bindings as _bindings
from nacl.exceptions import BadSignatureError
from nacl.signing import SigningKey, VerifyKey

from . import cj2, schemas_v2
from .errors import E_SIGNATURE, HAIError

DOMAIN = b"T18_GO_SIGNED_PAYLOAD_V2"
PUBLIC_BINDING_SCHEMA = "ED25519_SIGNATURES_V2"
SIGNER_PREFIX = "audit-run-"
SCOPE = "Go"
ALGORITHM = "ED25519_PURE"
PAYLOAD_NAMES = ("cumulative-ledger.json", "go-boundary.json")

# The Ed25519 group order L = 2**252 + 27742317777372353535851937790883648493.
_GROUP_ORDER = 2**252 + 27742317777372353535851937790883648493


# ------------------------------------------------------------ public API ----
def signed_message(payload: dict[str, Any]) -> bytes:
    """ASCII domain + one NUL + canonical JSON of the payload."""
    return DOMAIN + b"\x00" + cj2.dumps(payload)


def _decode_key(text: str) -> bytes:
    if not isinstance(text, str):
        raise HAIError(E_SIGNATURE)
    try:
        raw = base64.b64decode(text, validate=True)
    except Exception:
        raise HAIError(E_SIGNATURE) from None
    if len(raw) != 32:
        raise HAIError(E_SIGNATURE)
    if base64.b64encode(raw).decode("ascii") != text:
        raise HAIError(E_SIGNATURE)
    return raw


def _decode_signature(text: str) -> bytes:
    if not isinstance(text, str):
        raise HAIError(E_SIGNATURE)
    try:
        raw = base64.b64decode(text, validate=True)
    except Exception:
        raise HAIError(E_SIGNATURE) from None
    if len(raw) != 64:
        raise HAIError(E_SIGNATURE)
    if base64.b64encode(raw).decode("ascii") != text:
        raise HAIError(E_SIGNATURE)
    return raw


def _reject_noncanonical_scalar(signature: bytes) -> None:
    scalar = int.from_bytes(signature[32:], "little")
    if scalar >= _GROUP_ORDER:
        raise HAIError(E_SIGNATURE)


def verify(public_key_b64: str, message: bytes, signature_b64: str) -> None:
    """Verify ``message`` under an externally pinned public key.

    Raises ``HAIError(E_SIGNATURE)`` on any failure. Returns ``None`` on
    success; callers never receive a boolean that could be mis-read.
    """
    public = _decode_key(public_key_b64)
    signature = _decode_signature(signature_b64)
    _reject_noncanonical_scalar(signature)
    # Reject non-canonical and small-order (e.g. identity) public points.
    if not _bindings.crypto_core_ed25519_is_valid_point(public):
        raise HAIError(E_SIGNATURE)
    try:
        VerifyKey(public).verify(message, signature)
    except (BadSignatureError, ValueError):
        raise HAIError(E_SIGNATURE) from None


# --------------------------------------- test-vector helpers (RFC only) -----
def public_from_seed(seed_hex: str) -> str:
    """Derive the public key for a *published RFC* seed (test vectors only)."""
    seed = bytes.fromhex(seed_hex)
    if len(seed) != 32:
        raise HAIError(E_SIGNATURE)
    return base64.b64encode(bytes(SigningKey(seed).verify_key)).decode("ascii")


def sign_with_seed(seed_hex: str, message: bytes) -> str:
    """Sign with a *published RFC* seed (test vectors only, never production)."""
    seed = bytes.fromhex(seed_hex)
    if len(seed) != 32:
        raise HAIError(E_SIGNATURE)
    return base64.b64encode(SigningKey(seed).sign(message).signature).decode("ascii")


# ---------------------------------------------------- document verification ---
_BINDING_CONTEXT_KEYS = (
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


def verify_proofs(
    document: dict[str, Any],
    payloads: dict[str, bytes],
    pinned_public_key_b64: str,
    *,
    expected_public_key_sha256: str | None = None,
    context: dict[str, Any] | None = None,
    external_binding: dict[str, Any] | None = None,
) -> None:
    """Verify a signatures document against an externally pinned key.

    ``pinned_public_key_b64`` comes from trusted Main/human configuration, never
    from the report. ``payloads`` maps the two approved member names to their
    decoded canonical bytes.

    ``context`` binds the unsigned document/key metadata to the manifest and the
    related signed documents (audit/run/case/candidate/package/boundary). Both a
    consistent unsigned-metadata mutation and a public-key substitution are
    rejected: the document key digest and every context field must match the
    external pin.
    """
    schemas_v2.validate(PUBLIC_BINDING_SCHEMA, document)
    if document["public_key"] != pinned_public_key_b64:
        raise HAIError(E_SIGNATURE)
    key_digest = hashlib.sha256(_decode_key(document["public_key"])).hexdigest()
    if document["public_key_sha256"] != key_digest:
        raise HAIError(E_SIGNATURE)
    if expected_public_key_sha256 is not None and key_digest != expected_public_key_sha256:
        raise HAIError(E_SIGNATURE)
    if external_binding is not None:
        # FULL external public binding: the whole unsigned metadata tuple
        # (signer, scope, run/candidate/package/boundary/creation, key+digest)
        # must match the approved external anchor, so a consistently mutated
        # signer id / creation time is rejected.
        for key in _BINDING_CONTEXT_KEYS:
            if key not in external_binding:
                raise HAIError(E_SIGNATURE)
            if document[key] != external_binding[key]:
                raise HAIError(E_SIGNATURE)
    if context is not None:
        for key, value in context.items():
            if document.get(key) != value:
                raise HAIError(E_SIGNATURE)
    if len(document["proofs"]) != 2:
        raise HAIError(E_SIGNATURE)

    for proof in document["proofs"]:
        name = proof["payload_name"]
        if name not in PAYLOAD_NAMES or name not in payloads:
            raise HAIError(E_SIGNATURE)
        payload_bytes = payloads[name]
        digest = hashlib.sha256(payload_bytes).hexdigest()
        if proof["payload_sha256"] != digest:
            raise HAIError(E_SIGNATURE)
        # Context must be internally consistent and bound to the public key.
        for key in (
            "audit_id",
            "run_id",
            "case_id",
            "candidate",
            "package_sha256",
            "boundary_utc",
            "created_utc",
            "public_key",
        ):
            if proof[key] != document[key]:
                raise HAIError(E_SIGNATURE)
        verify(pinned_public_key_b64, DOMAIN + b"\x00" + payload_bytes, proof["signature"])
