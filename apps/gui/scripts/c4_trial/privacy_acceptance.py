"""Native probe authority boundary. No import of the historical fixed-LAB trial.

Adapters own the Popen handle and obtain receipts only from their debug Vue/Rust
probe. Synthetic adapters exercise this protocol but never establish P21.
"""

from scripts.privacy_trial.native import NativeAdapter, STEPS, validate_receipt
from scripts.privacy_trial.trial import Unsafe


class InvalidProbe(Exception):
    pass


def validate_probe(payload, nonce, manifest=None):
    if not isinstance(manifest,dict) or manifest.get('nonce') != nonce:
        raise InvalidProbe('probe_context_required')
    try:
        validate_receipt(payload,manifest)
    except Unsafe:
        raise InvalidProbe('probe_invalid') from None
    return True


def exercise(adapter, nonce):
    try:
        adapter.start()
        receipt = adapter.receive()
        validate_probe(receipt, nonce, getattr(adapter,'manifest',None))
    finally:
        if adapter.close() is not True:
            raise InvalidProbe('cleanup_unverified')
    return receipt
