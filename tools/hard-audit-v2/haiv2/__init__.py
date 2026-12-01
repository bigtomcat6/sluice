"""HARD_AUDIT V2 tooling package (HAIV-2.0.0).

This package implements the approved, isolated hard-audit tooling:

- strict CJ2 canonical JSON (Task A)
- single byte-bundle envelope and manifests (Task B)
- sealed admission of approved sources (Task C)
- closed document schemas (Task D)
- verifier identity and controlled execution (Task E)
- pure Ed25519 signatures over public RFC vectors (Task F)
- provider isolation framing and a controlled-launcher skeleton (Task H)

Nothing here reads live state, provider credentials, environment or other
worktrees. All test material is synthetic. Cryptographic vectors use published
RFC seeds and keys only.
"""
from __future__ import annotations

__version__ = "HAIV-2.0.0"

from . import errors  # noqa: F401

__all__ = ["__version__", "errors"]
