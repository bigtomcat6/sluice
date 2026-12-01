#!/usr/bin/env python3
"""Build the unsigned app, Native/Core binaries and stage the official archive.

The Tart guest has no Go/Rust/Bun toolchain, so this host-side step builds from
the current checkout and stages only artifacts whose source identity is recorded
in `.build/manifest.json`. The guest verifies the commit, tracked-tree digest,
the exact resource tree copied out of the unsigned `.app`, archive SHA-256 and
binary SHA-256 before running anything.
"""

import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import tempfile

from source_identity import source_digest, tree_digest
from official_asset import ASSET, VERSION, ZIP_SHA

URL = "https://github.com/anomalyco/opencode/releases/download/v%s/%s" % (VERSION, ASSET)
ROOT = Path(__file__).resolve().parents[4]
STAGE = Path(__file__).resolve().parent / ".build"
# The resource tree Tauri ships as ModelRouter.app/Contents/Resources/resources/
# opencode-managed-switch comes from this directory plus the generated bundle.
RESOURCE = ROOT / "apps/gui/src-tauri/resources/opencode-managed-switch"
APP = ROOT / "apps/gui/src-tauri/target/release/bundle/macos/ModelRouter.app"
APP_RESOURCE = APP / "Contents/Resources/resources/opencode-managed-switch"
# A host build must not be influenced by Node/Bun overlay imports or a caller's
# OpenCode configuration. TMPDIR is ordinary scratch space, so the caller's
# value (or the platform default) is accepted only as its resolved physical path.
UNSET_ENV = ("NODE_PATH", "NODE_OPTIONS", "BUN_INSTALL", "BUN_BE_BUN",
             "OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR", "MODELROUTER_OPENCODE_CONFIG_DIR",
             "MODELROUTER_MANAGED_RESOURCE_DIR", "GUI_MANAGED_PROBE")


def physical_tmpdir():
    """Resolve the caller/platform temp root; never pass a symlink spelling."""
    raw = tempfile.gettempdir()
    tmp = Path(os.path.realpath(raw))
    if not tmp.is_dir() or tmp.is_symlink() or not os.access(tmp, os.W_OK):
        raise SystemExit("physical TMPDIR is unavailable")
    return tmp


def build_env():
    env = {key: value for key, value in os.environ.items() if key not in UNSET_ENV}
    env["TMPDIR"] = str(physical_tmpdir())
    return env


def run(argv, cwd=None, env=None):
    print("+", " ".join(str(item) for item in argv))
    subprocess.run([str(item) for item in argv], cwd=str(cwd) if cwd else None, env=env, check=True)


def git(*args):
    return subprocess.check_output(["git", "-C", str(ROOT), *args]).decode().strip()


def sha_file(path):
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def verify_build_source(commit, identity):
    if git("rev-parse", "HEAD") != commit or source_digest(ROOT) != identity:
        raise SystemExit("source changed during staging; no manifest published")


def verify_app_resource():
    """Require the unsigned host bundle to carry the exact reviewed resource.

    The candidate's Tauri `beforeBuildCommand` regenerates and `--verify`s the
    2.4.2 provider companion before the frontend build. This comparison is the
    independent byte check of what was actually copied into the `.app`, not a
    restatement of the source pins.
    """
    if not APP.is_dir() or not APP_RESOURCE.is_dir():
        raise SystemExit("unsigned ModelRouter.app resource tree is missing; build it on the host")
    source_tree, source_count = tree_digest(RESOURCE)
    app_tree, app_count = tree_digest(APP_RESOURCE)
    if (app_tree, app_count) != (source_tree, source_count):
        raise SystemExit("unsigned app resource bytes differ from the reviewed source resource")
    # The provider package loads these exact files; each must be present in the
    # app copy and byte-equal, not merely have the same tree digest algorithm.
    for name in ("package.json", "index.mjs", "managed-provider.mjs", "provider-entry.mjs",
                 "managed-provider-ai.mjs", "managed-provider-ai.json",
                 "managed-provider-ai.LICENSE.txt"):
        source_file, app_file = RESOURCE / name, APP_RESOURCE / name
        if not app_file.is_file() or sha_file(source_file) != sha_file(app_file):
            raise SystemExit("unsigned app resource file differs: " + name)
    return source_tree, source_count


def main():
    if platform.machine() != "arm64" or platform.system() != "Darwin":
        raise SystemExit("build_stage requires an arm64 macOS host")
    env = build_env()
    if STAGE.exists():
        shutil.rmtree(STAGE)
    (STAGE / "bin").mkdir(parents=True)
    commit = git("rev-parse", "HEAD")
    dirty = bool(git("status", "--porcelain=v1", "-uall"))
    tree_sha, file_count = source_digest(ROOT)
    cache = ROOT / "tart-ci-results" / "managed-switch-assets"
    cache.mkdir(parents=True, exist_ok=True)
    archive = cache / ASSET

    # Build first; the resource check reads the new bundle, and the source
    # digest is verified again after the build before any manifest is published.
    env.setdefault("GOFLAGS", "-trimpath")
    run(["go", "build", "-trimpath", "-o", STAGE / "bin/router", "./cmd/model-router"], cwd=ROOT, env=env)
    env["CARGO_TARGET_DIR"] = str(ROOT / "apps/gui/src-tauri/target")
    gui = ROOT / "apps/gui"
    # `bun install` in the worktree is required; it is not part of this fixture
    # and must not silently fall back to the main worktree's node_modules.
    if not (gui / "node_modules").is_dir():
        run(["bun", "install", "--frozen-lockfile"], cwd=gui, env=env)
    run(["bun", "run", "tauri", "build", "--bundles", "app", "--no-sign"], cwd=gui, env=env)
    resource_tree, resource_count = verify_app_resource()
    app_binary = APP / "Contents/MacOS/sluice-gui"
    if not app_binary.is_file():
        raise SystemExit("unsigned ModelRouter.app executable is missing")

    # The acceptance probe entry is compiled only in debug builds, so the GUI
    # binary staged for the guest is a debug build; the resource bytes above
    # come from the actual unsigned `.app` that Tauri would ship.
    env["CARGO_TARGET_DIR"] = str(ROOT / "apps/gui/src-tauri/target")
    run(["cargo", "build", "--bin", "sluice-gui"], cwd=ROOT / "apps/gui/src-tauri", env=env)

    if not archive.exists() or sha_file(archive) != ZIP_SHA:
        run(["/usr/bin/curl", "-fL", "--retry", "3", "--connect-timeout", "20", "--max-time", "600",
             "-sS", "-o", archive, URL], env=env)
    if sha_file(archive) != ZIP_SHA:
        raise SystemExit("official OpenCode archive digest mismatch")
    shutil.copy2(archive, STAGE / ASSET)

    shutil.copy2(ROOT / "apps/gui/src-tauri/target/debug/sluice-gui", STAGE / "bin/sluice-gui")
    # The guest exercises the actual resource bytes copied into the unsigned
    # `.app`, not a source-tree copy.
    shutil.copytree(APP_RESOURCE, STAGE / "resource", symlinks=True)

    manifest = {
        "schema_version": 1,
        "commit": commit,
        "dirty": dirty,
        "source_tree_sha256": tree_sha,
        "source_file_count": file_count,
        "resource": {
            "source": "apps/gui/src-tauri/resources/opencode-managed-switch",
            "app_source": "ModelRouter.app/Contents/Resources/resources/opencode-managed-switch",
            "tree_sha256": resource_tree,
            "file_count": resource_count,
        },
        "app": {
            "bundle": "apps/gui/src-tauri/target/release/bundle/macos/ModelRouter.app",
            "binary_sha256": sha_file(app_binary),
            "binary_bytes": app_binary.stat().st_size,
        },
        "opencode": {"version": VERSION, "asset": ASSET, "sha256": ZIP_SHA},
        "binaries": {
            "router": {"sha256": sha_file(STAGE / "bin/router"),
                       "bytes": (STAGE / "bin/router").stat().st_size},
            "sluice-gui": {"sha256": sha_file(STAGE / "bin/sluice-gui"),
                                 "bytes": (STAGE / "bin/sluice-gui").stat().st_size},
        },
        "host": {
            "machine": platform.machine(),
            "platform": platform.system(),
            "go": subprocess.check_output(["go", "version"], env=env).decode().strip(),
            "rustc": subprocess.check_output(["rustc", "--version"], env=env).decode().strip(),
            "tmpdir": env["TMPDIR"],
            "overlay_env_unset": True,
        },
    }
    verify_build_source(commit, (tree_sha, file_count))
    pending = STAGE / "manifest.tmp"
    pending.write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n")
    pending.replace(STAGE / "manifest.json")
    print("staged", STAGE)
    print("commit", commit, "dirty", dirty, "tree", tree_sha, "resource", resource_tree)


if __name__ == "__main__":
    sys.exit(main())
