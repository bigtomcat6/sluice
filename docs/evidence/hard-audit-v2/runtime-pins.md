# HARD_AUDIT V2 runtime pins (private venv evidence)

Measured inside the dedicated private runtime
`dist/hard-audit-v2-private/venv` (ignored, not committed). No absolute user
paths are recorded here.

| Item | Value |
| --- | --- |
| Python version | 3.12.10 |
| Platform | darwin / arm64 |
| Execution mode | CPYTHON_SCRIPT |
| Runtime closure status | `PYTHON_CRYPTO_RUNTIME_CLOSURE_BLOCKED` (permanent: no caller-supplied boolean/string is an enforced boundary; an import alone is never `CLOSED`) |

The verifier consumes an **observed** runtime identity measured separately by
Main (`runtime.observe_runtime`) and compares it against the external approved
registry. The byte verifier never receives filesystem paths or callbacks. The
dependency-manifest digest is **derived** from the measured dependency rows
(`observe_dependencies`), never copied from a caller argument; the observed
interpreter and the verifier executable must both be the executed
`sys.executable`, and the PyNaCl row covers a fixed executed module closure
(all `nacl.bindings` submodules including the signing wrappers, plus
`nacl.signing`, `nacl.hash` and the loaded `nacl._sodium` native extension)
rather than the package `__init__` alone. The `CFFI` row likewise measures the
`_cffi_backend` native extension. The verifier source groups
(`runtime.SOURCE_GROUP_FILES`) are fixed relative-basename lists (all tooling
modules, `seal.py`, and every test file); three arbitrary supplied files are not
accepted as a closure. `runtime.verify_module_pins` compares measured
native/module hashes against an external expected pin registry and fails closed.
Because the closure is permanently blocked, the operational verifier always
refuses admission; the semantic checks are exercised through
`verifier.verify_semantics`. See `dependency-lock.md` for the public dependency
and offline wheel lock.

Installed wheels (downloaded from public PyPI, hashes pinned at install time):

| Package | Version |
| --- | --- |
| PyNaCl | 1.6.2 |
| cffi | 2.1.1 |
| pycparser | 2.23 |
| pytest | 8.3.5 |
| iniconfig | 2.3.0 |
| packaging | 26.3 |
| pluggy | 1.6.0 |

The exact wheel SHA-256 lock and the measured artifact digests are in
`dependency-lock.md`, which is refreshed from the current tracked code and is the
single source of truth. Earlier revisions of this file carried source-aggregate
hashes for `seal.py`/`verifier.py`/the test files; those were transient
measurements of earlier bytes and are **superseded** (historical only), not
current claims.

## Limitations of this measurement

- `PYTHON_STDLIB` is represented by an aggregate over the standard-library
  modules the tooling directly imports, not a full stdlib tree hash. A complete
  standard-library closure belongs to the later packet-assembly task (I/J).
- `LIBSODIUM`'s *version* is a fixed PyNaCl→libsodium mapping
  (`FIXED_MAPPING_NOT_OBSERVED_BLOCKED`); the loaded native extension **hash** is
  measured. A separately observed native version remains blocked and unclaimed.
- The runtime is permanently `PYTHON_CRYPTO_RUNTIME_CLOSURE_BLOCKED`: import
  success is not an independent proof that no network, user-site `.pth`
  execution, or persistence path exists. Those remain explicitly blocked until
  separately proved by an externally enforced boundary.
- No native/C launcher helper was compiled; the launcher is a Python stdlib
  skeleton only, with descendant containment / persistence elimination
  `UNPROVED`.
