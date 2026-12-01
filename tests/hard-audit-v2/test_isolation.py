"""Task G: synthetic isolation, dependency and secret scans.

Scans are limited to an explicit tracked tooling list (no recursive glob). No
host directory, live artifact, credential store or environment is inspected.
"""
from __future__ import annotations

import os
import re
import stat
from pathlib import Path

import pytest

from _fixtures import H64, observed_runtime, synthetic_bundle
from haiv2 import cj2, runtime, seal, verifier, wire
from haiv2.errors import HAIError

ROOT = Path(__file__).resolve().parents[2]
HAIV2 = ROOT / "tools" / "hard-audit-v2" / "haiv2"

# Explicit tracked tooling list. Adding a new module requires updating this list
# and the verifier source aggregate; there is no recursive discovery.
TOOL_MODULES = (
    "__init__.py",
    "cj2.py",
    "crypto.py",
    "errors.py",
    "instrument.py",
    "launcher.py",
    "provider.py",
    "runtime.py",
    "schema.py",
    "schemas_v2.py",
    "seal.py",
    "synthetic_child.py",
    "timeutil.py",
    "verifier.py",
    "wire.py",
)
TOOL_FILES = tuple(HAIV2 / name for name in TOOL_MODULES)
# The approved synthetic child protocol legitimately inspects its own (freshly
# constructed) environment; it never reads the host environment.
ENV_SCAN_EXEMPT = {"synthetic_child.py"}

DECOY = b"DECOY_SECRET_MARKER_2f8c"


def auth_root(path):
    expected = seal.capture_root_components(str(path))
    return seal.open_approved_root_checked(str(path), expected)


def identity_of(path):
    st = os.stat(path)
    return (st.st_dev, st.st_ino, st.st_size, st.st_mtime_ns, stat.S_IMODE(st.st_mode))



def test_tooling_list_is_nonempty_and_scoped():
    assert TOOL_FILES
    for path in TOOL_FILES:
        assert path.is_file()
        assert "tools/hard-audit-v2" in path.as_posix()


def test_no_network_imports_in_tooling():
    forbidden = ("import requests", "import urllib.request", "import socket", "import http.client", "import httpx")
    for path in TOOL_FILES:
        text = path.read_text(encoding="utf-8")
        for token in forbidden:
            assert token not in text, (path.name, token)


def test_no_environment_or_host_scanning_outside_construction():
    for path in TOOL_FILES:
        if path.name in ENV_SCAN_EXEMPT:
            continue
        text = path.read_text(encoding="utf-8")
        assert "os.environ" not in text, path.name
        assert "os.getenv" not in text, path.name
        assert "glob.glob" not in text, path.name
        assert "os.walk" not in text, path.name
        assert "rglob" not in text, path.name


def test_no_realistic_secret_shape_in_tooling():
    pattern = re.compile(r"sk-[A-Za-z0-9]{20,}")
    for path in TOOL_FILES:
        assert pattern.search(path.read_text(encoding="utf-8")) is None, path.name


def test_bundle_and_report_are_marker_free_and_content_free():
    env, _ = synthetic_bundle()
    raw = wire.canonical_wire(env)
    assert DECOY not in raw
    expected = verifier.ExpectedRegistry(
        verifier_source_sha256=H64,
        script_sha256=H64,
        verifier_executable_sha256=H64,
        interpreter_sha256=H64,
        dependencies_manifest_sha256=H64,
        manifest_sha256=wire.manifest_sha256(env["manifest"]),
        input_sha256=wire.root_sha256(env),
        runtime_version="cpython-3.12.10",
        os_name="darwin",
        arch="arm64",
    )
    report = verifier.verify_bytes(raw, expected, observed_runtime())
    report_bytes = cj2.dumps(report)
    assert DECOY not in report_bytes
    assert b"fixture" not in report_bytes
    assert b"approved-a" not in report_bytes


def test_dependency_allowlist_is_exact_and_closed():
    assert runtime.DEPENDENCY_NAMES == (
        "CPYTHON",
        "PYTHON_STDLIB",
        "PYNACL",
        "LIBSODIUM",
        "CFFI",
        "PYCPARSER",
    )
    with pytest.raises(HAIError):
        runtime.dependencies_manifest({"CPYTHON": {"version": "3", "sha256": "aa"}})
    full = {name: {"version": "1.0.0", "sha256": "aa" * 32} for name in runtime.DEPENDENCY_NAMES}
    manifest = runtime.dependencies_manifest(full)
    assert b"CPYTHON" in manifest


def test_source_names_exact():
    assert runtime.SOURCE_NAMES == ("HAI_NEGATIVE_TESTS", "HAI_SEAL_SOURCE", "HAI_VERIFIER_SOURCE")


def test_wheel_lock_verifies_offline_and_rejects_substitution(tmp_path):
    import hashlib

    # Build a synthetic store containing exactly the locked wheel names.
    for name, digest in runtime.PUBLIC_WHEEL_LOCK:
        (tmp_path / name).write_bytes(b"wheel:" + name.encode() + b":" + digest.encode())
    # Real lock digests do not match synthetic bytes -> rejected.
    with pytest.raises(HAIError):
        runtime.verify_wheel_lock(str(tmp_path))
    # If the real private offline store exists, the lock must reproduce exactly.
    store = ROOT / "dist" / "hard-audit-v2-private" / "downloads"
    if store.is_dir():
        assert runtime.verify_wheel_lock(str(store)) is True
        # A substituted wheel byte is detected against the same lock.
        probe = tmp_path / "real-copy"
        probe.mkdir()
        for name, _ in runtime.PUBLIC_WHEEL_LOCK:
            (probe / name).write_bytes((store / name).read_bytes())
        target = runtime.PUBLIC_WHEEL_LOCK[0][0]
        (probe / target).write_bytes((store / target).read_bytes() + b"x")
        with pytest.raises(HAIError):
            runtime.verify_wheel_lock(str(probe))


def test_pynacl_closure_includes_executed_native_extension():
    # The exact executed module closure is explicit and includes the native
    # libsodium extension (no directory discovery).
    assert "nacl._sodium" in runtime.PYNACL_MODULES
    assert "nacl.bindings" in runtime.PYNACL_MODULES
    assert runtime.LIBSODIUM_VERSION_MAPPING.startswith("FIXED_MAPPING")
    rows = runtime.observe_dependencies()
    names = [row["name"] for row in rows]
    assert names == list(runtime.DEPENDENCY_NAMES)
    for row in rows:
        assert len(row["sha256"]) == 64


def _synthetic_source_groups(tmp_path):
    """One file per fixed closure basename, grouped (no directory discovery)."""
    groups = {}
    for group, names in runtime.SOURCE_GROUP_FILES:
        directory = tmp_path / group
        directory.mkdir()
        groups[group] = [str(directory / name) for name in names]
        for path in groups[group]:
            with open(path, "wb") as handle:
                handle.write(b"# synthetic\n")
    return groups


def test_observe_runtime_rejects_foreign_executable(tmp_path):
    import sys

    source_paths = _synthetic_source_groups(tmp_path)
    script = tmp_path / "script.py"
    script.write_bytes(b"print('x')\n")
    with pytest.raises(HAIError):
        runtime.observe_runtime(
            source_paths=source_paths,
            script_path=str(script),
            executable_path=str(tmp_path / "foreign-python"),
            interpreter_path=sys.executable,
        )


def test_observe_runtime_derives_dependency_digest_and_stays_blocked(tmp_path):
    import sys

    source_paths = _synthetic_source_groups(tmp_path)
    script = tmp_path / "script.py"
    script.write_bytes(b"print('x')\n")
    observed = runtime.observe_runtime(
        source_paths=source_paths,
        script_path=str(script),
        executable_path=sys.executable,
        interpreter_path=sys.executable,
    )
    assert observed.runtime_version.startswith("cpython-")
    assert observed.closure_status == runtime.CLOSURE_BLOCKED
    # The dependency digest is derived from measured artifacts, never copied.
    assert observed.dependencies_manifest_sha256 == runtime.dependencies_manifest_sha256()
    # No caller input can close the runtime.
    assert runtime.runtime_closure_status() == runtime.CLOSURE_BLOCKED


def test_observe_runtime_rejects_foreign_interpreter(tmp_path):
    import sys

    source_paths = _synthetic_source_groups(tmp_path)
    script = tmp_path / "script.py"
    script.write_bytes(b"print('x')\n")
    executable = tmp_path / "exe"
    executable.write_bytes(b"bin")
    with pytest.raises(HAIError):
        runtime.observe_runtime(
            source_paths=source_paths,
            script_path=str(script),
            executable_path=str(executable),
            interpreter_path=str(tmp_path / "other-python"),
        )


def test_seal_instrumentation_records_exact_source_opens(tmp_path):
    root = tmp_path / "root"
    root.mkdir(mode=0o700)
    (root / "approved-a.json").write_bytes(cj2.dumps({"fixture": "a"}))
    (root / "approved-b.json").write_bytes(cj2.dumps({"fixture": "b"}))
    (root / "decoy-secret-marker.txt").write_bytes(DECOY)
    src = auth_root(root)
    parent = auth_root(tmp_path)
    identities = {
        "approved-a.json": identity_of(root / "approved-a.json"),
        "approved-b.json": identity_of(root / "approved-b.json"),
    }
    audit: list[str] = []
    try:
        result = seal.run_seal(
            parent,
            src,
            [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
            {
                "audit_id": "AUDIT-" + "22" * 16,
                "created_at_utc": "2026-10-03T00:00:00Z",
                "candidate": "dd" * 20,
                "package_sha256": "cc" * 32,
                "authorization_ref": "SYNTHETIC_AUTH_V2",
                "profile": "SYNTHETIC",
            },
            audit=audit,
            source_identities=identities,
        )
    finally:
        parent.close()
        src.close()
    # Exactly the allowlisted sources were opened; no scan/glob/decoy.
    assert audit == ["approved-a.json", "approved-b.json"]
    assert DECOY not in result["wire"]
    assert b"DECOY" not in cj2.dumps(result["manifest"])
    assert (root / "decoy-secret-marker.txt").exists()


def test_run_seal_rejects_unauthenticated_raw_roots(tmp_path):
    root = tmp_path / "root"
    root.mkdir(mode=0o700)
    (root / "approved-a.json").write_bytes(cj2.dumps({"fixture": "a"}))
    (root / "approved-b.json").write_bytes(cj2.dumps({"fixture": "b"}))
    # Raw/una authenticated descriptors are refused outright.
    src_fd = seal.open_approved_root(str(root))
    parent_fd = seal.open_approved_root(str(tmp_path))
    try:
        with pytest.raises(HAIError):
            seal.run_seal(
                parent_fd,
                src_fd,
                [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
                {
                    "audit_id": "AUDIT-" + "22" * 16,
                    "created_at_utc": "2026-10-03T00:00:00Z",
                    "candidate": "dd" * 20,
                    "package_sha256": "cc" * 32,
                    "authorization_ref": "SYNTHETIC_AUTH_V2",
                    "profile": "SYNTHETIC",
                },
            )
    finally:
        os.close(parent_fd)
        os.close(src_fd)


def test_phase_operation_interposition_same_ab_flow_marker_free(tmp_path):
    from haiv2 import instrument

    root = tmp_path / "root"
    root.mkdir(mode=0o700)
    (root / "approved-a.json").write_bytes(cj2.dumps({"fixture": "a"}))
    (root / "approved-b.json").write_bytes(cj2.dumps({"fixture": "b"}))
    decoy = root / "decoy-secret-marker.txt"
    decoy.write_bytes(DECOY)

    # Fixture setup and roots are established OUTSIDE the tested phase.
    src = auth_root(root)
    parent = auth_root(tmp_path)
    identities = {
        "approved-a.json": identity_of(root / "approved-a.json"),
        "approved-b.json": identity_of(root / "approved-b.json"),
    }
    audit: list[str] = []
    guard = instrument.PhaseGuard(
        allowed_names=frozenset({"approved-a.json", "approved-b.json"}),
        allowed_fds={src.fd, parent.fd},
        source_roots={src.fd},
    )
    try:
        with guard:
            result = seal.run_seal(
                parent,
                src,
                [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
                {
                    "audit_id": "AUDIT-" + "22" * 16,
                    "created_at_utc": "2026-10-03T00:00:00Z",
                    "candidate": "dd" * 20,
                    "package_sha256": "cc" * 32,
                    "authorization_ref": "SYNTHETIC_AUTH_V2",
                    "profile": "SYNTHETIC",
                },
                audit=audit,
                source_identities=identities,
            )
            envelope = wire.parse_wire(result["wire"])
            expected = verifier.ExpectedRegistry(
                verifier_source_sha256=H64,
                script_sha256=H64,
                verifier_executable_sha256=H64,
                interpreter_sha256=H64,
                dependencies_manifest_sha256=H64,
                manifest_sha256=wire.manifest_sha256(envelope["manifest"]),
                input_sha256=wire.root_sha256(envelope),
                runtime_version="cpython-3.12.10",
                os_name="darwin",
                arch="arm64",
            )
            semantic = verifier.verify_semantics(wire.canonical_wire(envelope), expected)
            report = verifier.verify_bytes(wire.canonical_wire(envelope), expected, observed_runtime())
            packet = cj2.dumps({"manifest": result["manifest"], "checks": semantic["checks"], "report": report})
            assert DECOY not in result["wire"]
            assert DECOY not in packet
            assert b"DECOY" not in cj2.dumps(result["manifest"])
            assert b"fixture" not in cj2.dumps(report)
            # A deliberately injected decoy open/read must be rejected before any
            # content is read (never hashed or decoded).
            with pytest.raises(HAIError):
                guard.attempt_decoy_read(str(decoy))
            with pytest.raises(HAIError):
                guard.attempt_decoy_fileobject_read(str(decoy))
        assert guard.rejected
    finally:
        parent.close()
        src.close()
    assert audit == ["approved-a.json", "approved-b.json"]
    # Only the approved names and the created destination objects were opened.
    assert set(name for name in guard.opened if not name.startswith(("root-", "m-", "manifest-", "wire-"))) == {
        "approved-a.json",
        "approved-b.json",
    }
    assert decoy.exists()
