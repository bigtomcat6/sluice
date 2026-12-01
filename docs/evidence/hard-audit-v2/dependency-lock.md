# HARD_AUDIT V2 public dependency lock

Exact public dependency set for the isolated tooling. No user paths, secrets,
live material or provider artifacts are recorded. The offline wheel artifacts
live in the private, ignored store; hashes below are measured from the installed
runtime and are non-secret build digests.

## Direct/transitive packages

| Package | Version | Role |
| --- | --- | --- |
| PyNaCl | 1.6.2 | pure Ed25519 binding (test vectors only; no production key) |
| cffi | 2.1.1 | transitive dependency of PyNaCl |
| pycparser | 2.23 | transitive dependency of cffi |
| pytest | 8.3.5 | test runner only (not imported by tooling) |
| iniconfig | 2.3.0 | transitive pytest dependency |
| packaging | 26.3 | transitive pytest dependency |
| pluggy | 1.6.0 | transitive pytest dependency |

No other packages are required. There are no plugins, no `.pth` injection and no
user-site dependency. The measured `dependencies_manifest_sha256` below is
derived from these artifacts, not asserted as a literal.

## Offline downloaded wheel lock (name -> SHA-256)

Every wheel needed for the tooling test runner and its complete transitive
closure is pinned by exact filename and SHA-256. `runtime.verify_wheel_lock`
opens only these explicit names (no glob/scan) and is offline (no index access).

| Wheel | SHA-256 |
| --- | --- |
| `pynacl-1.6.2-cp38-abi3-macosx_10_10_universal2.whl` | `c949ea47e4206af7c8f604b8278093b674f7c79ed0d4719cc836902bf4517465` |
| `cffi-2.1.1-cp312-cp312-macosx_11_0_arm64.whl` | `f81b3b8f3d4e343550fa4baa0e479bba9f2d29ce9c2e9b51d1ce1718d7442fcf` |
| `pycparser-2.23-py3-none-any.whl` | `e5c6e8d3fbad53479cab09ac03729e0a9faf2bee3db8208a550daf5af81a5934` |
| `pytest-8.3.5-py3-none-any.whl` | `c69214aa47deac29fad6c2a4f590b9c4a9fdb16a403176fe154b79c0b4d4d820` |
| `iniconfig-2.3.0-py3-none-any.whl` | `f631c04d2c48c52b84d0d0549c99ff3859c98df65b3101406327ecc7d53fbf12` |
| `packaging-26.3-py3-none-any.whl` | `d7193f7c8e4e93f444fde0262bf90af30e16fa0ad0ad44cb553c87339b23cd1c` |
| `pluggy-1.6.0-py3-none-any.whl` | `e920276dd6813095e9377c0bc5566d94c932c33b27a3e3945d8389c374dd4746` |

## Measured artifacts (explicit files; no host scan)

| Artifact | Version | SHA-256 |
| --- | --- | --- |
| CPYTHON (executed interpreter realpath) | 3.12.10 | `d62b49cd383b2e0404e4278672cb29d2673e862757e2fc642a18648ba6ce9dde` |
| PYTHON_STDLIB (fixed subset: base64, hashlib, hmac, secrets, subprocess, binascii, datetime, typing, dataclasses, re, json) | 3.12.10 | `ed3c9fafe07667fe7155a7990d78b3b6786329b1d138af94b708e4652e2962d0` |
| PYNACL (fixed executed module closure: all `nacl.bindings` submodules incl. `nacl.bindings.crypto_sign`, plus `nacl.signing`/`nacl.hash`/`nacl._sodium`) | 1.6.2 | `c83a923bb284a77325e977cbbd6ccec0cffdc9d26a2ecf9f4751c2e55e407a8a` |
| LIBSODIUM (`nacl/_sodium` loaded native extension) | 1.0.20 | `49032c357199dde6ae341319e558ce3ed9daa80f5ac83972aa9a63158b0b5371` |
| CFFI (fixed closure: `cffi` + `_cffi_backend` native extension) | 2.1.1 | `945337120dc1c1a73c1f9f0900d86e518f2e007cd1db0fccad645da227d30279` |
| PYCPARSER (`pycparser/__init__.py`) | 2.23 | `150165e57bb15d98981eb06e37510494dd423a547c93868249d1bb87b6bbccbc` |

Derived `dependencies_manifest_sha256`:
`ca17e7e2cf0ea95c43001cf8c444407202912778d7922a7b5c4e5c9fae6e8b66`.

## Limitations

- LIBSODIUM's *version* is a fixed PyNaCl→libsodium mapping
  (`FIXED_MAPPING_NOT_OBSERVED_BLOCKED`): the wheel hides the symbol. The loaded
  native extension **hash** is measured; a separately observed native version is
  still blocked and not claimed.
- PYTHON_STDLIB is a fixed crypto-adjacent subset, not a full stdlib tree hash;
  a complete closure belongs to packet assembly (Tasks I/J).
