"""Portable verification of a prehashed minisign box, for release promotion.

Promotion runs on the Linux release runner, which cannot run the pinned
macOS toolchain that builds the App's native verifier. This module re-proves
the downloaded updater bytes there with the standard library only. It mirrors
the checks `minisign-verify` 0.2.5 makes for the App's streaming verifier
(`apps/gui/src-tauri/src/update/signature.rs`): only the prehashed `ED`
algorithm, the signature's key id must be the trusted key's, the Ed25519
signature over BLAKE2b-512(archive) and the global signature over
signature || trusted comment must both verify, S < L, and the trusted key is
neither the identity nor all zero. The packaging hook still runs the App's
own native verifier on the same bytes before they are uploaded.

Every failure raises `ReleaseError`; nothing here echoes key, signature or
comment material.
"""
import base64
import hashlib
from .contract import ReleaseError

SIGNATURE_LIMIT = 4096
KEY_LIMIT = 1024
ARTIFACT_LIMIT = 1024*1024*1024
CHUNK = 64*1024
UNTRUSTED = 'untrusted comment: '
TRUSTED = 'trusted comment: '
PIN_INVALID = 'updater_pin_invalid'
FAILED = 'updater_verification_failed'

# RFC 8032 edwards25519.
P = 2**255-19
L = 2**252+27742317777372353535851937790883648493
D = -121665*pow(121666,P-2,P)%P
SQRT_M1 = pow(2,(P-1)//4,P)
NEUTRAL = (0,1,1,0)


def _recover_x(y, sign):
    if y >= P:return None
    x2 = (y*y-1)*pow(D*y*y+1,P-2,P)%P
    if x2 == 0:
        return None if sign else 0
    x = pow(x2,(P+3)//8,P)
    if (x*x-x2)%P:x = x*SQRT_M1%P
    if (x*x-x2)%P:return None
    if (x&1) != sign:x = P-x
    return x


def _decode_point(raw):
    """Strict RFC 8032 decoding: a non-canonical y or a non-point is refused."""
    if len(raw) != 32:return None
    y = int.from_bytes(raw,'little')
    sign = y >> 255
    y &= (1 << 255)-1
    x = _recover_x(y,sign)
    if x is None:return None
    return (x,y,1,x*y%P)


def _encode_point(point):
    inverse = pow(point[2],P-2,P)
    x,y = point[0]*inverse%P,point[1]*inverse%P
    return (y | ((x & 1) << 255)).to_bytes(32,'little')


def _add(p, q):
    a = (p[1]-p[0])*(q[1]-q[0])%P
    b = (p[1]+p[0])*(q[1]+q[0])%P
    c = 2*p[3]*q[3]*D%P
    d = 2*p[2]*q[2]%P
    e,f,g,h = b-a,d-c,d+c,b+a
    return (e*f%P,g*h%P,f*g%P,e*h%P)


def _multiply(scalar, point):
    result = NEUTRAL
    while scalar:
        if scalar & 1:result = _add(result,point)
        point = _add(point,point)
        scalar >>= 1
    return result


_BASE_Y = 4*pow(5,P-2,P)%P
_BASE_X = _recover_x(_BASE_Y,0)
BASE = (_BASE_X,_BASE_Y,1,_BASE_X*_BASE_Y%P)


def _is_identity(public_key):
    # minisign-verify ignores the sign bit here as well.
    return public_key[0] == 1 and not any(public_key[1:31]) and not public_key[31] & 0x7f


def verify_ed25519(public_key: bytes, message: bytes, signature: bytes) -> bool:
    """Cofactorless Ed25519 verification, comparing the encoding of R exactly."""
    if len(public_key) != 32 or len(signature) != 64:return False
    s = int.from_bytes(signature[32:],'little')
    if s >= L or _is_identity(public_key) or not any(public_key):return False
    a = _decode_point(public_key)
    if a is None:return False
    h = int.from_bytes(hashlib.sha512(signature[:32]+public_key+message).digest(),'little')%L
    negated = ((P-a[0])%P,a[1],a[2],(P-a[3])%P)
    return _encode_point(_add(_multiply(s,BASE),_multiply(h,negated))) == signature[:32]


def _lines(encoded: bytes, limit: int, count: int, code: str):
    """Standard base64 of an ASCII box of exactly `count` non-empty lines."""
    if not encoded or len(encoded) > limit:raise ReleaseError(code)
    try:
        text = base64.b64decode(encoded,validate=True).decode('ascii')
    except (ValueError,UnicodeError):
        raise ReleaseError(code) from None
    body = text[:-1] if text.endswith('\n') else text
    if not body or body.endswith('\n'):raise ReleaseError(code)
    lines = body.split('\n')
    if len(lines) != count:raise ReleaseError(code)
    for line in lines:
        if not line or any((ord(c) < 0x20 and c != '\t') or ord(c) == 0x7f for c in line):
            raise ReleaseError(code)
    return lines


def _comment(line, prefix):
    return line.startswith(prefix) and len(line) > len(prefix)


def _binary(line, length, code):
    try:
        raw = base64.b64decode(line.encode('ascii'),validate=True)
    except (ValueError,UnicodeError):
        raise ReleaseError(code) from None
    if len(raw) != length:raise ReleaseError(code)
    return raw


def trusted_key(encoded: bytes):
    """Decode the checked-in standard base64 public key box into (id, key)."""
    lines = _lines(encoded,KEY_LIMIT,2,PIN_INVALID)
    if '\t' in lines[0] or not _comment(lines[0],UNTRUSTED):raise ReleaseError(PIN_INVALID)
    raw = _binary(lines[1],42,PIN_INVALID)
    if raw[:2] not in (b'Ed',b'ED'):raise ReleaseError(PIN_INVALID)
    return raw[2:10],raw[10:]


def _signature(encoded: bytes):
    lines = _lines(encoded,SIGNATURE_LIMIT,4,FAILED)
    if (any('\t' in lines[index] for index in (0,1,3))
            or not _comment(lines[0],UNTRUSTED) or not _comment(lines[2],TRUSTED)):
        raise ReleaseError(FAILED)
    box = _binary(lines[1],74,FAILED)
    # Only the prehashed form tauri-cli emits; a legacy `Ed` box is refused.
    if box[:2] != b'ED':raise ReleaseError(FAILED)
    return box[2:10],box[10:],lines[2][len(TRUSTED):].encode('ascii'),_binary(lines[3],64,FAILED)


def verify_prehashed(encoded_key: bytes, encoded_signature: bytes, archive) -> str:
    """Verify an open binary archive stream; return the signed trusted comment."""
    key_id,public_key = trusted_key(encoded_key)
    signature_key_id,signature,comment,global_signature = _signature(encoded_signature)
    if signature_key_id != key_id:raise ReleaseError(FAILED)
    hasher = hashlib.blake2b(digest_size=64)
    length = 0
    while True:
        chunk = archive.read(CHUNK)
        if not chunk:break
        length += len(chunk)
        if length > ARTIFACT_LIMIT:raise ReleaseError(FAILED)
        hasher.update(chunk)
    if (not verify_ed25519(public_key,hasher.digest(),signature)
            or not verify_ed25519(public_key,signature+comment,global_signature)):
        raise ReleaseError(FAILED)
    return comment.decode('ascii')
