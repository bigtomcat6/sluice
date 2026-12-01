"""Task E/runtime: measure the verifier runtime and report its closure honestly.

Two responsibilities are kept strictly separate:

* ``observe_runtime`` **measures** the actual artifacts from an explicit,
  approved list of paths/files and derives the dependency-manifest digest from
  those measured artifacts. It never copies a caller-supplied digest, never
  scans a directory/glob and never reads inherited environment.
* ``runtime_closure_status`` reports whether the crypto runtime closure is
  proved. **There is no operational CLOSED state.** A boolean or string supplied
  by a caller is not an enforced controlled boundary; closing the runtime
  requires an externally enforced boundary (fresh allowlisted environment, no
  user-site, no ``.pth`` execution, no network path, a measured native binding)
  that this tooling cannot construct or verify for itself. The status is
  therefore always the explicit ``PYTHON_CRYPTO_RUNTIME_CLOSURE_BLOCKED`` marker.

Semantic verification (schemas, digests, signatures, provider tuples, Go time
window) is testable in isolation through :func:`verifier.verify_semantics`, which
returns check results only and can never emit an operational PASS report.
"""
from __future__ import annotations

import hashlib
import importlib
import importlib.util
import os
import sys
from dataclasses import dataclass
from typing import Any, Iterable, Mapping

from . import cj2
from .errors import E_ARCHITECTURE_FAILURE, HAIError

VERIFIER_SOURCE_DOMAIN = b"HARD_AUDIT_VERIFIER_SOURCE_V2"
CLOSURE_BLOCKED = "PYTHON_CRYPTO_RUNTIME_CLOSURE_BLOCKED"

SOURCE_NAMES = ("HAI_NEGATIVE_TESTS", "HAI_SEAL_SOURCE", "HAI_VERIFIER_SOURCE")
DEPENDENCY_NAMES = ("CPYTHON", "PYTHON_STDLIB", "PYNACL", "LIBSODIUM", "CFFI", "PYCPARSER")

# Fixed, explicit closure file lists (relative basenames only): no directory
# discovery, glob or plugin lookup. Every measured source group must supply
# exactly these basenames; three arbitrary supplied files are not a closure.
HAI_VERIFIER_SOURCE_FILES = (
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
HAI_SEAL_SOURCE_FILES = ("seal.py",)
HAI_NEGATIVE_TESTS_FILES = (
    "_fixtures.py",
    "conftest.py",
    "test_cj2.py",
    "test_crypto.py",
    "test_final_residuals.py",
    "test_isolation.py",
    "test_negative.py",
    "test_property.py",
    "test_provider.py",
    "test_schema.py",
    "test_seal.py",
    "test_verifier.py",
    "test_wire.py",
)
SOURCE_GROUP_FILES: tuple[tuple[str, tuple[str, ...]], ...] = (
    ("HAI_NEGATIVE_TESTS", HAI_NEGATIVE_TESTS_FILES),
    ("HAI_SEAL_SOURCE", HAI_SEAL_SOURCE_FILES),
    ("HAI_VERIFIER_SOURCE", HAI_VERIFIER_SOURCE_FILES),
)

# Native modules whose measured file hash is part of the executed closure.
NATIVE_MODULE_NAMES = ("nacl._sodium", "_cffi_backend")

# Fresh, allowlisted child environment values. Constructed from constants, never
# inherited from the host process.
FRESH_PATH = "/usr/bin:/bin"
FRESH_LANG = "C"
FRESH_LC_ALL = "C"

# libsodium build bundled inside each pinned PyNaCl wheel. PyNaCl hides the
# symbol, so the version is a fixed *mapping* keyed by the measured PyNaCl
# version; the artifact *hash* is still measured from the loaded extension. The
# mapping is not a separately observed native version and is labelled blocked.
LIBSODIUM_VERSION_MAPPING = "FIXED_MAPPING_NOT_OBSERVED_BLOCKED"
_LIBSODIUM_BY_PYNACL = {
    "1.6.2": "1.0.20",
    "1.6.1": "1.0.20",
    "1.5.0": "1.0.18",
}

# The exact, fixed PyNaCl module closure actually executed for Ed25519 (no
# discovery, no glob). Every `nacl.bindings` submodule that ships in the pinned
# wheel is measured, including the signing wrappers; the aggregate is one row.
PYNACL_MODULES = (
    "nacl",
    "nacl.bindings",
    "nacl.bindings.sodium_core",
    "nacl.bindings.crypto_aead",
    "nacl.bindings.crypto_box",
    "nacl.bindings.crypto_core",
    "nacl.bindings.crypto_generichash",
    "nacl.bindings.crypto_hash",
    "nacl.bindings.crypto_kx",
    "nacl.bindings.crypto_pwhash",
    "nacl.bindings.crypto_scalarmult",
    "nacl.bindings.crypto_secretbox",
    "nacl.bindings.crypto_secretstream",
    "nacl.bindings.crypto_shorthash",
    "nacl.bindings.crypto_sign",
    "nacl.bindings.randombytes",
    "nacl.bindings.utils",
    "nacl.encoding",
    "nacl.exceptions",
    "nacl.hash",
    "nacl.hashlib",
    "nacl.public",
    "nacl.secret",
    "nacl.signing",
    "nacl.utils",
    "nacl._sodium",
)

# The standard-library modules whose measured files form the PYTHON_STDLIB
# aggregate. Fixed ordered tuple; no discovery.
_STDLIB_MODULES = (
    "base64",
    "hashlib",
    "hmac",
    "secrets",
    "subprocess",
    "binascii",
    "datetime",
    "typing",
    "dataclasses",
    "re",
    "json",
)

# Exact public downloaded wheel lock (name -> SHA-256), measured from the private
# offline store. Every wheel needed for the tooling test runner and its full
# transitive pytest closure is pinned; verification is offline (no index access).
PUBLIC_WHEEL_LOCK: tuple[tuple[str, str], ...] = (
    ("pynacl-1.6.2-cp38-abi3-macosx_10_10_universal2.whl", "c949ea47e4206af7c8f604b8278093b674f7c79ed0d4719cc836902bf4517465"),
    ("cffi-2.1.1-cp312-cp312-macosx_11_0_arm64.whl", "f81b3b8f3d4e343550fa4baa0e479bba9f2d29ce9c2e9b51d1ce1718d7442fcf"),
    ("pycparser-2.23-py3-none-any.whl", "e5c6e8d3fbad53479cab09ac03729e0a9faf2bee3db8208a550daf5af81a5934"),
    ("pytest-8.3.5-py3-none-any.whl", "c69214aa47deac29fad6c2a4f590b9c4a9fdb16a403176fe154b79c0b4d4d820"),
    ("iniconfig-2.3.0-py3-none-any.whl", "f631c04d2c48c52b84d0d0549c99ff3859c98df65b3101406327ecc7d53fbf12"),
    ("packaging-26.3-py3-none-any.whl", "d7193f7c8e4e93f444fde0262bf90af30e16fa0ad0ad44cb553c87339b23cd1c"),
    ("pluggy-1.6.0-py3-none-any.whl", "e920276dd6813095e9377c0bc5566d94c932c33b27a3e3945d8389c374dd4746"),
)


@dataclass(frozen=True)
class ObservedRuntime:
    """Artifacts measured from explicit files; closure is never self-closed."""

    verifier_source_sha256: str
    script_sha256: str
    verifier_executable_sha256: str
    interpreter_sha256: str
    dependencies_manifest_sha256: str
    runtime_version: str
    os_name: str
    arch: str
    closure_status: str


def sha256_file(path: str) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(65536), b""):
            digest.update(chunk)
    return digest.hexdigest()


def module_path(name: str) -> str | None:
    spec = importlib.util.find_spec(name)
    if spec is None:
        return None
    return spec.origin


def module_sha256(name: str) -> str | None:
    path = module_path(name)
    if path is None or not os.path.isfile(path):
        return None
    return sha256_file(path)


def _imported_module_path(name: str) -> str:
    try:
        module = importlib.import_module(name)
    except Exception:
        raise HAIError(E_ARCHITECTURE_FAILURE) from None
    path = getattr(module, "__file__", None)
    if not path or not os.path.isfile(path):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    return path


def _stdlib_subset_digest() -> str:
    rows = []
    for name in _STDLIB_MODULES:
        path = module_path(name)
        if path is None or not os.path.isfile(path):
            raise HAIError(E_ARCHITECTURE_FAILURE)
        rows.append({"module": name, "sha256": sha256_file(path)})
    return hashlib.sha256(cj2.dumps({"stdlib_modules": rows})).hexdigest()


def _module_closure_digest(names: Iterable[str]) -> str:
    """Measure an explicit, fixed module closure (no discovery/recursion)."""
    rows = []
    for name in names:
        path = module_path(name)
        if path is None or not os.path.isfile(path):
            raise HAIError(E_ARCHITECTURE_FAILURE)
        rows.append({"module": name, "sha256": sha256_file(path)})
    return hashlib.sha256(cj2.dumps({"modules": rows})).hexdigest()


def module_closure_digest(names: Iterable[str]) -> str:
    """Public form of the fixed module-closure digest (no discovery)."""
    return _module_closure_digest(names)


def verify_module_pins(pins: Mapping[str, str] | Iterable[tuple[str, str]]) -> bool:
    """Compare the measured native/module closure against external expected pins.

    ``pins`` is the externally held expected registry (name -> SHA-256); it is
    never sourced from the report. A missing or mismatched pin fails closed.
    """
    expected = dict(pins)
    if set(expected) != set(NATIVE_MODULE_NAMES):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    for name in NATIVE_MODULE_NAMES:
        measured = module_sha256(name)
        if measured is None or not os.path.isfile(module_path(name) or ""):
            raise HAIError(E_ARCHITECTURE_FAILURE)
        if expected[name] != measured:
            raise HAIError(E_ARCHITECTURE_FAILURE)
    return True


def _normalise_source_groups(source_paths: Any) -> dict[str, tuple[str, ...]]:
    """Enforce the fixed per-group basename list (no arbitrary supplied files)."""
    if not isinstance(source_paths, dict) or set(source_paths) != set(SOURCE_NAMES):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    fixed = dict(SOURCE_GROUP_FILES)
    groups: dict[str, tuple[str, ...]] = {}
    for name in SOURCE_NAMES:
        value = source_paths[name]
        paths = (value,) if isinstance(value, str) else tuple(value)
        if not paths or len(set(paths)) != len(paths):
            raise HAIError(E_ARCHITECTURE_FAILURE)
        basenames = sorted(os.path.basename(path) for path in paths)
        if basenames != sorted(fixed[name]):
            raise HAIError(E_ARCHITECTURE_FAILURE)
        groups[name] = paths
    return groups


def _source_group_digest(group: str, paths: Iterable[str]) -> str:
    rows = []
    for path in sorted(paths):
        if not os.path.isfile(path):
            raise HAIError(E_ARCHITECTURE_FAILURE)
        rows.append({"name": os.path.basename(path), "sha256": sha256_file(path)})
    return hashlib.sha256(cj2.dumps({"group": group, "files": rows})).hexdigest()


def verify_wheel_lock(wheel_dir: str) -> bool:
    """Offline verification of the exact public wheel lock.

    Only the explicitly named wheel files are opened (no glob/scan) and each must
    match its pinned SHA-256, so a substituted or missing artifact fails closed.
    """
    if not isinstance(wheel_dir, str) or not os.path.isdir(wheel_dir):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    for name, digest in PUBLIC_WHEEL_LOCK:
        path = os.path.join(wheel_dir, name)
        if not os.path.isfile(path):
            raise HAIError(E_ARCHITECTURE_FAILURE)
        if sha256_file(path) != digest:
            raise HAIError(E_ARCHITECTURE_FAILURE)
    return True


def observe_dependencies() -> list[dict[str, str]]:
    """Measure the actual dependency artifacts (version + sha256).

    The digest is *derived* from these measured rows; it is never an argument
    copied from the caller. The PyNaCl row covers the explicit executed module
    closure; the libsodium row is the loaded native extension.
    """
    import cffi  # noqa: PLC0415
    import nacl  # noqa: PLC0415
    import pycparser  # noqa: PLC0415

    interpreter = os.path.realpath(sys.executable)
    sodium_path = module_path("nacl._sodium")
    if sodium_path is None or not os.path.isfile(sodium_path):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    sodium_version = _LIBSODIUM_BY_PYNACL.get(nacl.__version__)
    if sodium_version is None:
        raise HAIError(E_ARCHITECTURE_FAILURE)
    rows = [
        {"name": "CPYTHON", "version": "%d.%d.%d" % sys.version_info[:3], "sha256": sha256_file(interpreter)},
        {"name": "PYTHON_STDLIB", "version": "%d.%d.%d" % sys.version_info[:3], "sha256": _stdlib_subset_digest()},
        {"name": "PYNACL", "version": nacl.__version__, "sha256": _module_closure_digest(PYNACL_MODULES)},
        {"name": "LIBSODIUM", "version": sodium_version, "sha256": sha256_file(sodium_path)},
        {"name": "CFFI", "version": cffi.__version__, "sha256": _module_closure_digest(("cffi", "_cffi_backend"))},
        {"name": "PYCPARSER", "version": pycparser.__version__, "sha256": sha256_file(_imported_module_path("pycparser"))},
    ]
    if tuple(row["name"] for row in rows) != DEPENDENCY_NAMES:
        raise HAIError(E_ARCHITECTURE_FAILURE)
    return rows


def dependencies_manifest(entries: dict[str, dict[str, str]]) -> bytes:
    """Canonical dependency manifest: fixed ordered names, version + hash."""
    if set(entries) != set(DEPENDENCY_NAMES):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    ordered = [
        {"name": name, "version": entries[name]["version"], "sha256": entries[name]["sha256"]}
        for name in DEPENDENCY_NAMES
    ]
    return cj2.dumps({"dependencies": ordered})


def dependencies_manifest_sha256() -> str:
    rows = observe_dependencies()
    manifest = dependencies_manifest({row["name"]: {"version": row["version"], "sha256": row["sha256"]} for row in rows})
    return hashlib.sha256(manifest).hexdigest()


def verifier_source_sha256(dependencies_manifest_sha: str, sources: Iterable[tuple[str, str]]) -> str:
    """SHA256(domain + NUL + CJ2({deps, fixed ordered source hashes}))"""
    ordered = sorted(sources)
    if [name for name, _ in ordered] != sorted(SOURCE_NAMES):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    payload = {
        "dependencies_manifest_sha256": dependencies_manifest_sha,
        "sources": [{"name": name, "sha256": digest} for name, digest in ordered],
    }
    return hashlib.sha256(VERIFIER_SOURCE_DOMAIN + b"\x00" + cj2.dumps(payload)).hexdigest()


def observe_runtime(
    *,
    source_paths: dict[str, Any],
    script_path: str,
    executable_path: str,
    interpreter_path: str,
) -> ObservedRuntime:
    """Measure the actual artifacts from explicit paths (no scanning).

    ``interpreter_path`` must resolve to the *executed* interpreter
    (``sys.executable``); otherwise the observation is rejected. The
    dependency-manifest digest is derived from the measured artifacts, never
    supplied by the caller.
    """
    if set(source_paths) != set(SOURCE_NAMES):
        raise HAIError(E_ARCHITECTURE_FAILURE)
    groups = _normalise_source_groups(source_paths)
    sources = [(name, _source_group_digest(name, groups[name])) for name in SOURCE_NAMES]
    real_interpreter = os.path.realpath(sys.executable)
    # The executed interpreter and the script executable must both be the actual
    # running interpreter; a caller-supplied foreign binary is refused.
    if os.path.realpath(interpreter_path) != real_interpreter:
        raise HAIError(E_ARCHITECTURE_FAILURE)
    if os.path.realpath(executable_path) != real_interpreter:
        raise HAIError(E_ARCHITECTURE_FAILURE)
    interpreter_digest = sha256_file(real_interpreter)
    dep_digest = dependencies_manifest_sha256()
    observed_source = verifier_source_sha256(dep_digest, sources)
    return ObservedRuntime(
        verifier_source_sha256=observed_source,
        script_sha256=sha256_file(script_path),
        verifier_executable_sha256=interpreter_digest,
        interpreter_sha256=interpreter_digest,
        dependencies_manifest_sha256=dep_digest,
        runtime_version="cpython-%d.%d.%d" % sys.version_info[:3],
        os_name=platform_os(),
        arch=platform_arch(),
        closure_status=CLOSURE_BLOCKED,
    )


def platform_os() -> str:
    if sys.platform == "darwin":
        return "darwin"
    if sys.platform.startswith("linux"):
        return "linux"
    if sys.platform.startswith("win"):
        return "windows"
    raise HAIError(E_ARCHITECTURE_FAILURE)


def platform_arch() -> str:
    machine = os.uname().machine if hasattr(os, "uname") else ""
    if machine in ("arm64", "aarch64"):
        return "arm64"
    if machine in ("x86_64", "amd64"):
        return "amd64"
    raise HAIError(E_ARCHITECTURE_FAILURE)


def build_fresh_env(*, home: str, tmpdir: str) -> dict[str, str]:
    """Construct a fresh allowlisted environment from constants only."""
    return {
        "PATH": FRESH_PATH,
        "HOME": home,
        "TMPDIR": tmpdir,
        "LANG": FRESH_LANG,
        "LC_ALL": FRESH_LC_ALL,
        "PYTHONNOUSERSITE": "1",
        "PYTHONHASHSEED": "0",
    }


def runtime_closure_status() -> str:
    """Always blocked: no caller-supplied boolean/string is a boundary proof."""
    return CLOSURE_BLOCKED


def current_interpreter_sha256() -> str:
    return sha256_file(os.path.realpath(sys.executable))


# --------------------------------------------------------------------------
# Fixed dependency/artifact lock (no user paths; versions only).
# Offline wheel artifacts live in the private, ignored store. This lock records
# the exact public package versions and transitive names the tooling expects;
# hashes are recorded during packet assembly from the measured store.
# --------------------------------------------------------------------------
PUBLIC_DEPENDENCY_LOCK: tuple[tuple[str, str], ...] = (
    ("PyNaCl", "1.6.2"),
    ("cffi", "2.1.1"),
    ("pycparser", "2.23"),
    ("pytest", "8.3.5"),
)
