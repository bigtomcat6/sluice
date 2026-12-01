"""Fixed content-free error codes for HARD_AUDIT V2 tooling.

No free text, notes, details, raw messages, source paths or payload values are
ever carried by these errors. An error is only its approved fixed code.
"""
from __future__ import annotations

# Approved fixed error-code vocabulary (requirements Task G).
ERROR_CODES: tuple[str, ...] = (
    "E_SCHEMA",
    "E_CANONICAL",
    "E_DIGEST",
    "E_BOUNDS",
    "E_LINK",
    "E_SOURCE_CHANGED",
    "E_CREDENTIAL_PATTERN",
    "E_SIGNATURE",
    "E_VERIFIER_IDENTITY",
    "E_PROVENANCE",
    "E_TIME_PRECISION",
    "E_REVIEW_PENDING",
    "E_ARCHITECTURE_FAILURE",
    "E_PRODUCT",
    "E_WINDOW_MISSED",
    "E_ENGINE_ERROR",
    "E_CANDIDATE_INVALIDATED",
    "E_CLEANUP_CUSTODY",
    "E_UPSTREAM_TRANSIENT",
    "E_UPSTREAM_AUTH",
    "E_HARNESS",
    "E_CANCELLED",
    "E_UNKNOWN",
)

_CODE_SET = frozenset(ERROR_CODES)

# Short symbolic aliases used internally; every one maps to an approved code.
E_SCHEMA = "E_SCHEMA"
E_CANONICAL = "E_CANONICAL"
E_DIGEST = "E_DIGEST"
E_BOUNDS = "E_BOUNDS"
E_LINK = "E_LINK"
E_SOURCE_CHANGED = "E_SOURCE_CHANGED"
E_CREDENTIAL_PATTERN = "E_CREDENTIAL_PATTERN"
E_SIGNATURE = "E_SIGNATURE"
E_VERIFIER_IDENTITY = "E_VERIFIER_IDENTITY"
E_PROVENANCE = "E_PROVENANCE"
E_TIME_PRECISION = "E_TIME_PRECISION"
E_REVIEW_PENDING = "E_REVIEW_PENDING"
E_ARCHITECTURE_FAILURE = "E_ARCHITECTURE_FAILURE"
E_PRODUCT = "E_PRODUCT"
E_WINDOW_MISSED = "E_WINDOW_MISSED"
E_ENGINE_ERROR = "E_ENGINE_ERROR"
E_CANDIDATE_INVALIDATED = "E_CANDIDATE_INVALIDATED"
E_CLEANUP_CUSTODY = "E_CLEANUP_CUSTODY"
E_UPSTREAM_TRANSIENT = "E_UPSTREAM_TRANSIENT"
E_UPSTREAM_AUTH = "E_UPSTREAM_AUTH"
E_HARNESS = "E_HARNESS"
E_CANCELLED = "E_CANCELLED"
E_UNKNOWN = "E_UNKNOWN"


class HAIError(Exception):
    """A failure carrying exactly one approved fixed code.

    ``code`` is always a member of :data:`ERROR_CODES`. The exception never
    carries free text, values or paths: ``str(err)`` is only the code.
    """

    __slots__ = ("code",)

    def __init__(self, code: str) -> None:
        if code not in _CODE_SET:
            code = E_UNKNOWN
        self.code = code
        super().__init__(code)

    def __str__(self) -> str:  # pragma: no cover - trivial
        return self.code

    def __repr__(self) -> str:  # pragma: no cover - trivial
        return f"HAIError({self.code!r})"


def fail(code: str) -> "HAIError":
    """Return (not raise) an :class:`HAIError` for ``raise fail(...)`` style."""
    return HAIError(code)
