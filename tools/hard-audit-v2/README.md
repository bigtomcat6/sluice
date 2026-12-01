# HARD_AUDIT V2 tooling (`haiv2`)

Isolated tooling for the approved `HARD_AUDIT_ISOLATION_INLINE_REVIEW_PACKET_V2`
tasks A–H. The package performs no provider, core, live, network, credential or
host-environment operations. All test material is synthetic; Ed25519 vectors use
published RFC 8032 seeds only.

## Modules

| Module | Task | Purpose |
| --- | --- | --- |
| `haiv2/cj2.py` | A | strict canonical JSON (CJ2) |
| `haiv2/wire.py` | B | single byte-bundle envelope, Base64, member digests |
| `haiv2/seal.py` | C | descriptor-relative sealed source admission |
| `haiv2/schema.py`, `haiv2/schemas_v2.py` | D | closed schema engine and documents |
| `haiv2/verifier.py`, `haiv2/runtime.py` | E | bytes/FD-only verifier, observed runtime pins |
| `haiv2/crypto.py` | F | pure Ed25519 over pinned PyNaCl |
| `haiv2/provider.py`, `haiv2/launcher.py`, `haiv2/synthetic_child.py` | H | provider frame, synthetic-only launcher skeleton |
| `haiv2/errors.py` | G | fixed content-free error codes |

## Running the suite

Use the dedicated private interpreter (ignored, not committed):

```
dist/hard-audit-v2-private/venv/bin/python -m pytest tests/hard-audit-v2 -q
```

No `PYTHONPATH` or environment is required; the tests add only this tooling
directory to `sys.path`.

## Security notes

- The verifier accepts immutable bytes or a pre-opened wire file descriptor
  only. It never accepts a path, directory, repository, glob or callback.
- Trust anchors (pins, pinned Ed25519 public key, external provider receipts,
  legacy receipt anchors) must come from trusted Main/human configuration.
- The native launcher is a skeleton and fails closed; descendant containment and
  persistence elimination are explicitly unproved.
- See `docs/evidence/hard-audit-v2/limitations.md` for the recorded blockers.
