"""Synthetic, offline tests for the mechanical rename tool."""

from __future__ import annotations

import contextlib
import hashlib
import io
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from typing import Dict, Optional, Tuple

from scripts.rename import rename


def _git(root: Path, *args: str) -> str:
    proc = subprocess.run(
        ["git", "-C", str(root), *args],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=False,
    )
    if proc.returncode != 0:
        raise AssertionError(
            "git %s failed: %s" % (" ".join(args), proc.stderr.decode("utf-8", "replace"))
        )
    return proc.stdout.decode("utf-8", "replace")


def _init(files: Dict[str, object]) -> Path:
    root = Path(tempfile.mkdtemp(prefix="sluice-rename-test-"))
    _git(root, "init", "-q")
    _git(root, "config", "user.email", "fixture@example.invalid")
    _git(root, "config", "user.name", "Fixture")
    for rel, value in files.items():
        path = root / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(value, bytes):
            path.write_bytes(value)
        else:
            path.write_text(str(value), encoding="utf-8")
    _git(root, "add", "-A")
    _git(root, "commit", "-qm", "test(fixture): baseline")
    return root


def _commit_file(root: Path, rel: str, value: object) -> None:
    path = root / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    if isinstance(value, bytes):
        path.write_bytes(value)
    else:
        path.write_text(str(value), encoding="utf-8")
    _git(root, "add", "--", rel)
    _git(root, "commit", "-qm", "test(fixture): extra")


def _run(root: Path) -> Tuple[int, str]:
    buffer = io.StringIO()
    with contextlib.redirect_stdout(buffer):
        code = rename.run(root)
    return code, buffer.getvalue()


def _snapshot(root: Path) -> Dict[str, Tuple[int, str]]:
    result: Dict[str, Tuple[int, str]] = {}
    for directory, dirnames, filenames in os.walk(str(root)):
        dirnames[:] = sorted(name for name in dirnames if name != ".git")
        for name in sorted(filenames):
            path = Path(directory) / name
            rel = str(path.relative_to(root))
            if path.is_symlink():
                result[rel] = (0, "symlink:" + os.readlink(str(path)))
                continue
            stat_result = path.stat()
            digest = hashlib.sha256(path.read_bytes()).hexdigest()
            result[rel] = (stat_result.st_mode & 0o777, digest)
    return result


def _baseline_files() -> Dict[str, object]:
    return {
        "go.mod": "module model-router\n\ngo 1.21\n",
        "cmd/model-router/main.go": (
            "package main\n"
            'import "model-router/internal/app"\n'
            'const name = "ModelRouter"\n'
            'const wire = "X-ModelRouter-Client"\n'
            'const legacyWire = "x-modelrouter-bridge-auth"\n'
            'const key = "model-router:target-group-templates:v1"\n'
            'const aad = "model-router/router/key-protection/aes-256-gcm-v1"\n'
            'const hmac = "modelrouter/privacy-cache/v1"\n'
            'const artifact = "model-router/guard-ort/artifact/v1"\n'
        ),
        "docs/guide.md": (
            "# ModelRouter / Model Router\n"
            "model-router modelrouter model_router MODEL_ROUTER\n"
            "mr-candidate bigtomcat6/model-router\n"
            "identifier local.modelrouter.gui\n"
            "https://github.com/bigtomcat6/model-router/actions/runs/123\n"
        ),
        "apps/gui/macos/ModelRouter.xcodeproj/project.pbxproj": "PRODUCT_NAME = ModelRouter\n",
        "apps/gui/macos/ModelRouter.xcodeproj/xcshareddata/xcschemes/ModelRouter.xcscheme": (
            "BuildableName = ModelRouter.app\n"
        ),
        "apps/gui/macos/Release.xcconfig": (
            "PRODUCT_NAME = ModelRouter\n"
            "PRODUCT_BUNDLE_IDENTIFIER = local.modelrouter.gui\n"
        ),
        "apps/gui/src-tauri/tauri.conf.json": (
            '{"productName":"ModelRouter","identifier":"local.modelrouter.gui"}\n'
        ),
        "internal/platform/app_names.go": (
            'package platform\nconst AppDirNameDarwin = "ModelRouter"\n'
            'const GUISettingsDirName = "local.modelrouter.gui"\n'
        ),
        "docs/evidence/note.md": "model-router-gui ModelRouter model-router\n",
        "internal/app/rename_migration.go": (
            "package app\n"
            'import "model-router/internal/platform"\n'
            'const oldName = "ModelRouter"\n'
            'const legacyCommand = "model-router/cmd/model-router"\n'
            'const gui = "model-router-gui"\n'
            'const ldflags = "-X model-router/internal/app.Version=x"\n'
        ),
        "apps/gui/src-tauri/src/update/keychain.rs": (
            'const SERVICE: &str = "local.modelrouter.gui";\n'
            'const ACCOUNT: &str = "private-release-reader";\n'
        ),
        "assets/icon.png": b"\x89PNG\r\n\x1a\n\x00ModelRouter model-router",
        "node_modules/pkg/index.js": "module.exports = 'ModelRouter';\n",
        "docs/crlf.md": b"\xef\xbb\xbfModelRouter\r\nmodel-router\r\n",
    }


class RenameTests(unittest.TestCase):
    def test_legacy_fixture_changes_only_safe_bytes_and_paths(self) -> None:
        root = _init(_baseline_files())
        (root / "notes.txt").write_text("ModelRouter model-router\n", encoding="utf-8")
        self.assertIn("module model-router", (root / "go.mod").read_text())
        self.assertTrue((root / "cmd/model-router/main.go").exists())
        self.assertTrue((root / "apps/gui/macos/ModelRouter.xcodeproj").exists())

        code, output = _run(root)
        self.assertEqual(code, 0, output)

        self.assertEqual((root / "go.mod").read_text(), "module sluice\n\ngo 1.21\n")
        main = (root / "cmd/sluice/main.go").read_text()
        self.assertIn('import "sluice/internal/app"', main)
        self.assertIn('const name = "Sluice"', main)
        self.assertIn('const wire = "X-ModelRouter-Client"', main)
        self.assertIn('const legacyWire = "x-modelrouter-bridge-auth"', main)
        self.assertIn('const key = "model-router:target-group-templates:v1"', main)
        self.assertIn('const aad = "model-router/router/key-protection/aes-256-gcm-v1"', main)
        self.assertIn('const hmac = "modelrouter/privacy-cache/v1"', main)
        self.assertIn('const artifact = "model-router/guard-ort/artifact/v1"', main)

        guide = (root / "docs/guide.md").read_text()
        self.assertIn("# Sluice / Sluice", guide)
        self.assertIn("sluice sluice sluice SLUICE", guide)
        self.assertIn("sluice-candidate bigtomcat6/sluice", guide)
        self.assertIn("identifier local.modelrouter.gui", guide)
        self.assertIn(
            "https://github.com/bigtomcat6/model-router/actions/runs/123", guide
        )

        self.assertTrue((root / "apps/gui/macos/Sluice.xcodeproj/project.pbxproj").exists())
        self.assertTrue(
            (root / "apps/gui/macos/Sluice.xcodeproj/xcshareddata/xcschemes/Sluice.xcscheme").exists()
        )
        self.assertFalse((root / "apps/gui/macos/ModelRouter.xcodeproj").exists())
        self.assertFalse((root / "cmd/model-router").exists())

        self.assertEqual(
            (root / "apps/gui/src-tauri/tauri.conf.json").read_text(),
            '{"productName":"Sluice","identifier":"local.sluice.gui"}\n',
        )
        self.assertIn(
            "PRODUCT_BUNDLE_IDENTIFIER = local.sluice.gui",
            (root / "apps/gui/macos/Release.xcconfig").read_text(),
        )

        # Semantic compatibility files are untouched, not silently half-renamed.
        self.assertIn("AppDirNameDarwin = \"ModelRouter\"",
                      (root / "internal/platform/app_names.go").read_text())
        self.assertIn("local.modelrouter.gui",
                      (root / "apps/gui/src-tauri/src/update/keychain.rs").read_text())
        migration = (root / "internal/app/rename_migration.go").read_text()
        self.assertIn('import "sluice/internal/platform"', migration)
        self.assertIn('const oldName = "ModelRouter"', migration)
        self.assertIn('const legacyCommand = "model-router/cmd/model-router"', migration)
        self.assertIn('const gui = "sluice-gui"', migration)
        self.assertIn('"-X sluice/internal/app.Version=x"', migration)
        self.assertEqual(
            (root / "docs/evidence/note.md").read_text(),
            "model-router-gui ModelRouter model-router\n",
        )

        # Tracked binary and node_modules bytes do not move.
        self.assertEqual((root / "assets/icon.png").read_bytes(),
                         _baseline_files()["assets/icon.png"])
        self.assertEqual((root / "node_modules/pkg/index.js").read_text(),
                         "module.exports = 'ModelRouter';\n")
        # Untracked files are not touched.
        self.assertEqual((root / "notes.txt").read_text(), "ModelRouter model-router\n")

        crlf = (root / "docs/crlf.md").read_bytes()
        self.assertTrue(crlf.startswith(b"\xef\xbb\xbfSluice\r\nsluice\r\n"))

    def test_clean_run_twice_is_a_noop_and_does_not_stage(self) -> None:
        root = _init(_baseline_files())
        commits_before = _git(root, "rev-list", "--count", "HEAD").strip()
        index_before = _git(root, "diff", "--cached", "--name-only")

        code, output = _run(root)
        self.assertEqual(code, 0, output)
        first = _snapshot(root)
        self.assertEqual(_git(root, "rev-list", "--count", "HEAD").strip(), commits_before)
        self.assertEqual(_git(root, "diff", "--cached", "--name-only"), index_before)

        code, output = _run(root)
        self.assertEqual(code, 0, output)
        self.assertEqual(_snapshot(root), first)
        self.assertEqual(_git(root, "rev-list", "--count", "HEAD").strip(), commits_before)
        self.assertEqual(_git(root, "diff", "--cached", "--name-only"), index_before)

    def test_extra_tracked_file_on_a_new_branch_is_seen(self) -> None:
        root = _init({"docs/base.md": "base\n"})
        _git(root, "checkout", "-qb", "feature/extra")
        _commit_file(
            root,
            "feature/ModelRouter notes.md",
            "ModelRouter\nmodel-router\nX-ModelRouter-Client\n",
        )
        (root / "feature/untracked.md").write_text("ModelRouter\n", encoding="utf-8")

        code, output = _run(root)
        self.assertEqual(code, 0, output)
        self.assertTrue((root / "feature/Sluice notes.md").exists())
        self.assertEqual(
            (root / "feature/Sluice notes.md").read_text(),
            "Sluice\nsluice\nX-ModelRouter-Client\n",
        )
        self.assertEqual((root / "feature/untracked.md").read_text(), "ModelRouter\n")

    def test_old_and_new_paths_coexist_without_overwrite(self) -> None:
        root = _init(
            {
                "cmd/model-router/main.go": "old\n",
                "cmd/sluice/main.go": "new\n",
            }
        )
        code, output = _run(root)
        self.assertEqual(code, rename.EXIT_CONFLICT, output)
        self.assertEqual((root / "cmd/model-router/main.go").read_text(), "old\n")
        self.assertEqual((root / "cmd/sluice/main.go").read_text(), "new\n")
        self.assertIn("destination is already tracked", output)

    def test_untracked_destination_is_not_overwritten(self) -> None:
        root = _init({"cmd/model-router/main.go": "old\n"})
        destination = root / "cmd/sluice/main.go"
        destination.parent.mkdir(parents=True, exist_ok=True)
        destination.write_text("untracked\n", encoding="utf-8")
        code, output = _run(root)
        self.assertEqual(code, rename.EXIT_CONFLICT, output)
        self.assertEqual((root / "cmd/model-router/main.go").read_text(), "old\n")
        self.assertEqual(destination.read_text(), "untracked\n")

    def test_case_collision_is_detected_before_writing(self) -> None:
        root = _init(
            {
                "docs/ModelRouter": "old\n",
                "docs/Sluice": "new\n",
            }
        )
        code, output = _run(root)
        self.assertEqual(code, rename.EXIT_CONFLICT, output)
        self.assertEqual((root / "docs/ModelRouter").read_text(), "old\n")
        self.assertEqual((root / "docs/Sluice").read_text(), "new\n")

    def test_case_only_destination_collision_is_detected(self) -> None:
        root = _init(
            {
                "docs/Sluice": "existing\n",
                "docs/modelrouter": "would collide on a case-insensitive fs\n",
            }
        )
        code, output = _run(root)
        self.assertEqual(code, rename.EXIT_CONFLICT, output)
        self.assertEqual((root / "docs/Sluice").read_text(), "existing\n")
        self.assertEqual(
            (root / "docs/modelrouter").read_text(),
            "would collide on a case-insensitive fs\n",
        )

    def test_unrecognized_schema_literal_fails_closed(self) -> None:
        root = _init(
            {
                "cmd/model-router/main.go": "package main // ModelRouter\n",
                "internal/app/crypto.go": 'package app\nconst domain = "model-router/custom/v1"\n',
            }
        )
        code, output = _run(root)
        self.assertEqual(code, rename.EXIT_RISK, output)
        self.assertIn("internal/app/crypto.go:2", output)
        # Fail closed means no file was moved or rewritten, even safe ones.
        self.assertEqual((root / "cmd/model-router/main.go").read_text(),
                         "package main // ModelRouter\n")
        self.assertTrue((root / "cmd/model-router/main.go").exists())

    def test_already_renamed_tree_is_a_noop(self) -> None:
        root = _init(
            {
                "cmd/sluice/main.go": "package main // Sluice\n",
                "docs/readme.md": "Sluice uses sluice.\n",
            }
        )
        before = _snapshot(root)
        code, output = _run(root)
        self.assertEqual(code, 0, output)
        self.assertEqual(_snapshot(root), before)

    def test_outside_a_git_worktree_is_rejected(self) -> None:
        directory = Path(tempfile.mkdtemp(prefix="sluice-rename-outside-"))
        with self.assertRaises(rename.RenameError) as caught:
            rename.find_repo_root(directory)
        self.assertEqual(caught.exception.code, rename.EXIT_USAGE)

    def test_subdirectory_invocation_resolves_the_root(self) -> None:
        root = _init({"cmd/model-router/main.go": "// ModelRouter\n"})
        subdir = root / "docs"
        subdir.mkdir()
        buffer = io.StringIO()
        with contextlib.redirect_stdout(buffer):
            code = rename.run(subdir)
        self.assertEqual(code, 0)
        self.assertTrue((root / "cmd/sluice/main.go").exists())
        self.assertIn("Sluice", (root / "cmd/sluice/main.go").read_text())

    def test_third_party_notices_attribution_stays_exact(self) -> None:
        text = (
            "# Third-party notices\n\n"
            "## ModelRouter System One protocol reference\n\n"
            "Reference repository: `github.com/bigtomcat6/model-router`\n\n"
            "Reference commit: `52b8b4b3c2a40159547e4787de8442466c1c559b`\n"
        )
        root = _init({"THIRD_PARTY_NOTICES.md": text})
        code, output = _run(root)
        self.assertEqual(code, 0, output)
        self.assertEqual((root / "THIRD_PARTY_NOTICES.md").read_text(), text)
        self.assertIn("protected THIRD_PARTY_NOTICES.md", output)

    def test_no_dry_run_flag(self) -> None:
        self.assertEqual(rename.cli(["--dry-run"]), rename.EXIT_USAGE)


if __name__ == "__main__":
    unittest.main()
