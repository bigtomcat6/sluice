"""Task F RED/GREEN suite: pure Ed25519 via pinned PyNaCl.

RFC 8032 published test vectors only. Seeds below are public test vectors, not
production keys.
"""
from __future__ import annotations

import base64
import hashlib

import pytest

from haiv2 import cj2, crypto
from haiv2.errors import HAIError

# RFC 8032 section 7.1 published vectors (public test seeds).
RFC1_SEED = "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"
RFC1_PUB = "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
RFC1_SIG = (
    "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e06522490155"
    "5fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b"
)
RFC2_SEED = "4ccd089b28ff96da9db6c346ec114e0f5b8a319f35aba624da8cf6ed4fb8a6fb"
RFC2_PUB = "3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c"
RFC2_MSG = bytes.fromhex("72")
RFC2_SIG = (
    "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da"
    "085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00"
)
RFC3_SEED = "c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7"
RFC3_PUB = "fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025"
RFC3_MSG = bytes.fromhex("af82")
RFC3_SIG = (
    "6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac"
    "18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a"
)


def b64(raw: bytes) -> str:
    return base64.b64encode(raw).decode("ascii")


def test_rfc8032_vectors_verify():
    crypto.verify(b64(bytes.fromhex(RFC1_PUB)), b"", b64(bytes.fromhex(RFC1_SIG)))
    crypto.verify(b64(bytes.fromhex(RFC2_PUB)), RFC2_MSG, b64(bytes.fromhex(RFC2_SIG)))
    crypto.verify(b64(bytes.fromhex(RFC3_PUB)), RFC3_MSG, b64(bytes.fromhex(RFC3_SIG)))


def test_rfc8032_public_derivation_and_signing():
    assert crypto.public_from_seed(RFC1_SEED) == b64(bytes.fromhex(RFC1_PUB))
    assert crypto.public_from_seed(RFC3_SEED) == b64(bytes.fromhex(RFC3_PUB))
    signature = base64.b64decode(crypto.sign_with_seed(RFC2_SEED, RFC2_MSG))
    assert signature.hex() == RFC2_SIG


def test_domain_prefix():
    payload = {"a": 1}
    assert crypto.signed_message(payload) == b"T18_GO_SIGNED_PAYLOAD_V2\x00" + cj2.dumps(payload)


def test_sign_verify_roundtrip():
    message = b"hello"
    sig = crypto.sign_with_seed(RFC1_SEED, message)
    pub = crypto.public_from_seed(RFC1_SEED)
    crypto.verify(pub, message, sig)


def test_tampered_message_rejected():
    sig = crypto.sign_with_seed(RFC1_SEED, b"hello")
    pub = crypto.public_from_seed(RFC1_SEED)
    with pytest.raises(HAIError) as ei:
        crypto.verify(pub, b"hellp", sig)
    assert ei.value.code == "E_SIGNATURE"


def test_wrong_key_rejected():
    sig = crypto.sign_with_seed(RFC1_SEED, b"hello")
    with pytest.raises(HAIError):
        crypto.verify(crypto.public_from_seed(RFC2_SEED), b"hello", sig)


def test_noncanonical_base64_rejected():
    pub = b64(bytes.fromhex(RFC1_PUB))
    sig = b64(bytes.fromhex(RFC1_SIG))
    with pytest.raises(HAIError):
        crypto.verify(pub.replace("=", ""), b"", sig)
    with pytest.raises(HAIError):
        crypto.verify(pub, b"", sig.rstrip("="))


def test_malformed_signature_rejected():
    pub = crypto.public_from_seed(RFC1_SEED)
    with pytest.raises(HAIError):
        crypto.verify(pub, b"", b64(b"\x00" * 64))


def test_small_order_and_identity_rejected():
    identity = b"\x01" + b"\x00" * 31
    with pytest.raises(HAIError) as ei:
        crypto.verify(b64(identity), b"", b64(b"\x00" * 64))
    assert ei.value.code == "E_SIGNATURE"


def build_signatures_doc(seed_hex, candidate="dd" * 20, payloads=None):
    pub = crypto.public_from_seed(seed_hex)
    payloads = payloads or {
        "cumulative-ledger.json": cj2.dumps({"ledger": 1}),
        "go-boundary.json": cj2.dumps({"go": 1}),
    }
    proofs = []
    for name in ("cumulative-ledger.json", "go-boundary.json"):
        payload = payloads[name]
        proofs.append(
            {
                "payload_name": name,
                "algorithm": "ED25519_PURE",
                "signer_id": "audit-run-" + "33" * 16,
                "scope": "Go",
                "audit_id": "AUDIT-" + "22" * 16,
                "run_id": "11" * 16,
                "case_id": "SAME_SESSION_BOUNDARY",
                "candidate": candidate,
                "package_sha256": "cc" * 32,
                "boundary_utc": "2026-10-03T00:00:00Z",
                "created_utc": "2026-10-03T00:00:00Z",
                "payload_sha256": hashlib.sha256(payload).hexdigest(),
                "public_key": pub,
                "signature": crypto.sign_with_seed(seed_hex, crypto.DOMAIN + b"\x00" + payload),
            }
        )
    return {
        "signer_id": "audit-run-" + "33" * 16,
        "scope": "Go",
        "audit_id": "AUDIT-" + "22" * 16,
        "run_id": "11" * 16,
        "case_id": "SAME_SESSION_BOUNDARY",
        "candidate": candidate,
        "package_sha256": "cc" * 32,
        "boundary_utc": "2026-10-03T00:00:00Z",
        "created_utc": "2026-10-03T00:00:00Z",
        "public_key": pub,
        "public_key_sha256": hashlib.sha256(base64.b64decode(pub)).hexdigest(),
        "proofs": proofs,
    }, payloads


def test_verify_proofs_happy():
    doc, payloads = build_signatures_doc(RFC3_SEED)
    crypto.verify_proofs(doc, payloads, doc["public_key"])


def test_verify_proofs_rejects_payload_change():
    doc, payloads = build_signatures_doc(RFC3_SEED)
    payloads = dict(payloads)
    payloads["go-boundary.json"] = cj2.dumps({"go": 2})
    with pytest.raises(HAIError):
        crypto.verify_proofs(doc, payloads, doc["public_key"])


def test_verify_proofs_rejects_context_change():
    doc, payloads = build_signatures_doc(RFC3_SEED)
    doc["candidate"] = "ff" * 20
    with pytest.raises(HAIError):
        crypto.verify_proofs(doc, payloads, doc["public_key"])


def test_verify_proofs_rejects_unpinned_key():
    doc, payloads = build_signatures_doc(RFC3_SEED)
    other = crypto.public_from_seed(RFC1_SEED)
    with pytest.raises(HAIError):
        crypto.verify_proofs(doc, payloads, other)


def test_verify_proofs_context_is_bound_to_related_documents():
    doc, payloads = build_signatures_doc(RFC3_SEED)
    context = {
        "audit_id": doc["audit_id"],
        "candidate": doc["candidate"],
        "package_sha256": doc["package_sha256"],
        "run_id": doc["run_id"],
        "case_id": doc["case_id"],
        "boundary_utc": doc["boundary_utc"],
    }
    crypto.verify_proofs(doc, payloads, doc["public_key"], context=context)
    bad = dict(context, candidate="ff" * 20)
    with pytest.raises(HAIError):
        crypto.verify_proofs(doc, payloads, doc["public_key"], context=bad)


def test_verify_proofs_full_external_binding_rejects_consistent_mutation():
    import copy

    doc, payloads = build_signatures_doc(RFC3_SEED)
    binding = {
        key: doc[key]
        for key in (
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
    }
    crypto.verify_proofs(doc, payloads, doc["public_key"], external_binding=binding)
    # A consistently mutated signer id / creation time (document AND proofs) is
    # rejected only because the full external binding is pinned.
    mutated = copy.deepcopy(doc)
    mutated["signer_id"] = "audit-run-" + "44" * 16
    mutated["created_utc"] = "2026-10-04T00:00:00Z"
    for proof in mutated["proofs"]:
        proof["signer_id"] = mutated["signer_id"]
        proof["created_utc"] = mutated["created_utc"]
    with pytest.raises(HAIError) as ei:
        crypto.verify_proofs(mutated, payloads, mutated["public_key"], external_binding=binding)
    assert ei.value.code == "E_SIGNATURE"


def test_verify_proofs_rejects_public_key_digest_substitution():
    doc, payloads = build_signatures_doc(RFC3_SEED)
    doc["public_key_sha256"] = "00" * 32
    with pytest.raises(HAIError):
        crypto.verify_proofs(doc, payloads, doc["public_key"])
    # Even a consistently renamed unsigned metadata field is rejected against
    # the external pinned digest.
    doc, payloads = build_signatures_doc(RFC3_SEED)
    with pytest.raises(HAIError):
        crypto.verify_proofs(doc, payloads, doc["public_key"], expected_public_key_sha256="00" * 32)
