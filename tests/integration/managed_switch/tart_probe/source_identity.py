#!/usr/bin/env python3
"""Deterministic source identity for the staged Tart fixture.

The digest covers every file the Tart client transfers: tracked files plus
non-ignored untracked files. Generated staging/output trees are excluded so the
host build and the guest checkout compute the same value.
"""

import hashlib
import json
import os
from pathlib import Path
import subprocess

GENERATED_PARTS = {
    ".build",
    ".git",
    ".venv",
    "__pycache__",
    "node_modules",
    "target",
    "tart-ci-results",
    "DerivedData",
}
GENERATED_NAMES = {".tart-ci-source.json", ".DS_Store"}


def sha_file(path):
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def source_files(root):
    root = Path(root).resolve()
    names = subprocess.check_output(
        ["git", "-C", str(root), "ls-files", "--cached", "--others",
         "--exclude-standard", "-z"]
    ).decode().split("\0")
    files = {}
    for name in sorted(item for item in names if item):
        parts = Path(name).parts
        if any(part in GENERATED_PARTS for part in parts) or Path(name).name in GENERATED_NAMES:
            continue
        path = root / name
        if path.is_symlink():
            files[name] = "symlink:" + os.readlink(path)
        elif path.is_file():
            files[name] = sha_file(path)
    return files


def source_digest(root):
    files = source_files(root)
    raw = json.dumps(files, sort_keys=True, separators=(",", ":")).encode()
    return hashlib.sha256(raw).hexdigest(), len(files)


def tree_digest(root):
    """Digest every file (and symlink target) below a resource directory.

    Used for the exact product resource tree: the source resource, the built
    unsigned `.app` copy Tauri actually ships, and the guest's private copy must
    all produce the same value. Names and complete bytes are covered; the value
    never contains file contents.
    """
    root = Path(root).resolve()
    files = {}
    for path in sorted(root.rglob("*")):
        rel = path.relative_to(root).as_posix()
        if path.is_symlink():
            files[rel] = "symlink:" + os.readlink(path)
        elif path.is_file():
            files[rel] = sha_file(path)
    raw = json.dumps(files, sort_keys=True, separators=(",", ":")).encode()
    return hashlib.sha256(raw).hexdigest(), len(files)
