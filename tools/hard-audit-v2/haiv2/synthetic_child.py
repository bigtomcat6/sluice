"""Approved synthetic child protocol (standard library only).

This program is the *only* executable the controlled launcher may run. It is a
fixed protocol, not a general-purpose command runner:

* it accepts exactly one argument, chosen from a fixed mode set;
* any other argument shape exits with a fixed code (``2``);
* it fails closed (exit ``3``) if its environment contains any key outside the
  exact synthetic allowlist, so an inherited/real environment is detected rather
  than used;
* it never reads files, never dumps environment values, and emits only a fixed
  content-free receipt marker.

No product dependency is used. It is not a production containment mechanism.
"""
from __future__ import annotations

import os
import sys

ALLOWED_ENV_KEYS = frozenset(
    {
        "PATH",
        "HOME",
        "LANG",
        "LC_ALL",
        "TMPDIR",
        "PYTHONNOUSERSITE",
        "PYTHONHASHSEED",
        "SYNTHETIC_GO_MODE",
        "SYNTHETIC_OR_POLICY",
    }
)
# Keys injected by the platform for every spawned process (macOS CoreFoundation);
# they are not inherited from the launcher's host process and carry no secret.
PLATFORM_INJECTED_KEYS = frozenset({"__CF_USER_TEXT_ENCODING"})

MODES = ("SMOKE", "OLD_TREE_TERMINATION")
EXIT_BAD_ARGV = 2
EXIT_ENV_NOT_FRESH = 3
RECEIPT_SMOKE = "SYNTHETIC_CHILD_SMOKE_OK"
RECEIPT_OLD_TREE = "OLD_AUDIT_TREE_TERMINATION_SYNTHETIC"


def main(argv: list[str]) -> int:
    if len(argv) != 2 or argv[1] not in MODES:
        return EXIT_BAD_ARGV
    if set(os.environ) - ALLOWED_ENV_KEYS - PLATFORM_INJECTED_KEYS:
        # A non-allowlisted environment key means the launch was not fresh.
        return EXIT_ENV_NOT_FRESH
    if argv[1] == "OLD_TREE_TERMINATION":
        sys.stdout.write(RECEIPT_OLD_TREE)
    else:
        sys.stdout.write(RECEIPT_SMOKE)
    return 0


if __name__ == "__main__":  # pragma: no cover - executed as a child process
    sys.exit(main(sys.argv))
