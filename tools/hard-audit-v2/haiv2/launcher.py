"""Task H: native controlled-launcher skeleton (clearly unproved).

This is a *skeleton*, not a production containment mechanism. It demonstrates
the approved shape: a **fixed** synthetic child program (no caller-supplied
argv, launched with ``-I -S`` isolated startup), a strictly allowlisted fresh
environment reconstructed from constants whose values are re-derived and
compared exactly, validated private directories, and a content-free child
receipt. It **fails closed** wherever a real host guarantee (credential absence,
descendant containment, persistence elimination) has not been independently
proved.

The launcher never accepts arbitrary argv, shells, real tokens or inherited
environment. Only the approved synthetic child protocol below can be executed.
A mode name alone is never treated as success: the child must exit zero *and*
emit the exact approved marker for the mode. No real provider/core child is ever
launched and no real credential is accepted.
"""
from __future__ import annotations

import hashlib
import os
import stat
import subprocess
import sys
from typing import Any

from . import runtime
from .errors import E_ARCHITECTURE_FAILURE, E_HARNESS, HAIError

LAUNCHER_STATUS = "SKELETON_HOST_GUARANTEES_UNPROVED"
PROCESS_TREE_MODEL = "NEW_SESSION_GROUPS"
DESCENDANT_CONTAINMENT = "UNPROVED"
PERSISTENCE_ELIMINATION = "UNPROVED"

# Exact synthetic child program. No other executable or argv is accepted.
CHILD_MODULE = os.path.join(os.path.dirname(__file__), "synthetic_child.py")
SYNTHETIC_MODES = ("SMOKE", "OLD_TREE_TERMINATION")
# Isolated startup is mandatory before any child Python code runs.
ISOLATED_FLAGS = ("-I", "-S")

# Exact allowlist of synthetic child environment keys. Nothing else is passed;
# the child environment is constructed fresh, never inherited.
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

# Child receipt codes (fixed, content-free).
RECEIPT_CHILD_EXITED = "CHILD_EXITED"
RECEIPT_CHILD_TIMEOUT = "CHILD_TIMEOUT"
RECEIPT_CHILD_PROTOCOL_FAILED = "CHILD_PROTOCOL_FAILED"
RECEIPT_TREE_UNPROVED = "TREE_UNPROVED"
RECEIPT_PERSISTENCE_UNPROVED = "PERSISTENCE_UNPROVED"
RECEIPT_OLD_TREE_TERMINATED = "OLD_AUDIT_TREE_TERMINATION_SYNTHETIC"

_OR_POLICIES = frozenset({"NATIVE_UNSET", "OR_INACTIVE_ONLY"})

# Exact approved child success marker per mode.
_EXPECTED_STDOUT = {
    "SMOKE": b"SYNTHETIC_CHILD_SMOKE_OK",
    "OLD_TREE_TERMINATION": b"OLD_AUDIT_TREE_TERMINATION_SYNTHETIC",
}


def _approved_child_argv(mode: str) -> list[str]:
    return [sys.executable, *ISOLATED_FLAGS, CHILD_MODULE, mode]


def _expected_env(base_dir: str, mode: str, or_policy: str) -> dict[str, str]:
    home = os.path.join(base_dir, "home")
    tmpdir = os.path.join(base_dir, "tmp")
    env = runtime.build_fresh_env(home=home, tmpdir=tmpdir)
    env["SYNTHETIC_GO_MODE"] = mode
    env["SYNTHETIC_OR_POLICY"] = or_policy
    return {key: env[key] for key in sorted(env)}


def _validate_private_dir(path: str) -> None:
    if os.path.islink(path) or not os.path.isdir(path):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    st = os.stat(path, follow_symlinks=False)
    if stat.S_IMODE(st.st_mode) != 0o700 or st.st_uid != os.geteuid():
        raise HAIError(E_ARCHITECTURE_FAILURE)


def build_synthetic_plan(base_dir: str, *, mode: str = "SMOKE", or_policy: str = "NATIVE_UNSET") -> dict[str, Any]:
    """Build the single approved synthetic launch plan.

    The caller can choose only a fixed mode and OR policy. The executable, the
    argv shape and the whole environment are constructed here from constants;
    there is no path for arbitrary argv/token/env injection.
    """
    if not isinstance(base_dir, str) or not os.path.isabs(base_dir) or not os.path.isdir(base_dir) or os.path.islink(base_dir):
        raise HAIError(E_HARNESS)
    if mode not in SYNTHETIC_MODES:
        raise HAIError(E_ARCHITECTURE_FAILURE)
    if or_policy not in _OR_POLICIES:
        raise HAIError(E_ARCHITECTURE_FAILURE)
    home = os.path.join(base_dir, "home")
    tmpdir = os.path.join(base_dir, "tmp")
    for directory in (home, tmpdir):
        if os.path.lexists(directory):
            if os.path.islink(directory) or not os.path.isdir(directory):
                raise HAIError(E_ARCHITECTURE_FAILURE)
        else:
            os.mkdir(directory, 0o700)
        _validate_private_dir(directory)
    return {
        "argv": _approved_child_argv(mode),
        "env": _expected_env(base_dir, mode, or_policy),
        "base_dir": base_dir,
        "shell": False,
        "new_session": True,
        "mode": mode,
        "or_policy": or_policy,
        "status": LAUNCHER_STATUS,
    }


def require_host_guarantees() -> None:
    """Fail closed: real host guarantees are not available in this skeleton."""
    raise HAIError(E_ARCHITECTURE_FAILURE)


def _validate_plan(plan: Any) -> dict[str, Any]:
    if not isinstance(plan, dict) or plan.get("shell") is not False or plan.get("status") != LAUNCHER_STATUS:
        raise HAIError(E_HARNESS)
    mode = plan.get("mode")
    or_policy = plan.get("or_policy")
    base_dir = plan.get("base_dir")
    argv = plan.get("argv")
    env = plan.get("env")
    if mode not in SYNTHETIC_MODES or or_policy not in _OR_POLICIES:
        raise HAIError(E_ARCHITECTURE_FAILURE)
    if not isinstance(base_dir, str) or not os.path.isdir(base_dir) or os.path.islink(base_dir):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    # The argv is fully determined by the mode; a mutated plan cannot widen it.
    if argv != _approved_child_argv(mode):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    if not isinstance(env, dict):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    # Values are re-derived and compared exactly: omitting or mutating HOME/TMP/
    # PYTHONNOUSERSITE (or any other key) is refused, not just unknown keys.
    if env != _expected_env(base_dir, mode, or_policy):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    _validate_private_dir(os.path.join(base_dir, "home"))
    _validate_private_dir(os.path.join(base_dir, "tmp"))
    return plan


def launch(plan: dict[str, Any], *, timeout: float = 10.0) -> dict[str, Any]:
    """Run the approved synthetic child and return a content-free receipt."""
    _validate_plan(plan)
    child_env = {key: value for key, value in plan["env"].items() if key in ALLOWED_ENV_KEYS}
    workdir = child_env["TMPDIR"]
    try:
        completed = subprocess.run(
            plan["argv"],
            env=child_env,
            cwd=workdir,
            shell=False,
            capture_output=True,
            timeout=timeout,
            check=False,
            start_new_session=True,
        )
    except subprocess.TimeoutExpired:
        return {
            "code": RECEIPT_CHILD_TIMEOUT,
            "tree": RECEIPT_TREE_UNPROVED,
            "persistence": RECEIPT_PERSISTENCE_UNPROVED,
        }
    expected = _EXPECTED_STDOUT[plan["mode"]]
    succeeded = completed.returncode == 0 and completed.stdout == expected
    receipt = {
        "code": RECEIPT_CHILD_EXITED if succeeded else RECEIPT_CHILD_PROTOCOL_FAILED,
        "returncode": completed.returncode,
        "stdout_sha256": hashlib.sha256(completed.stdout).hexdigest(),
        "stderr_sha256": hashlib.sha256(completed.stderr).hexdigest(),
        "tree": RECEIPT_TREE_UNPROVED,
        "persistence": RECEIPT_PERSISTENCE_UNPROVED,
    }
    # A requested mode never self-asserts success: the actual approved protocol
    # receipt (exit zero + exact marker) is required.
    if succeeded and plan["mode"] == "OLD_TREE_TERMINATION":
        receipt["old_tree"] = RECEIPT_OLD_TREE_TERMINATED
    return receipt
