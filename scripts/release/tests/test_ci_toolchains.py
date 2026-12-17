import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

from scripts.release.ci_toolchains import validate
from scripts.release.contract import ReleaseError


ROOT = Path(__file__).resolve().parents[3]
SPEC = json.loads((ROOT / 'scripts/release/toolchains.json').read_text())
LINUX = SPEC['ci_go']['linux-amd64']
DARWIN = SPEC['ci_go']['darwin-amd64']
MINIMUM = SPEC['ci_go']['minimum']


class CiToolchainsTests(unittest.TestCase):
    def fixture(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        (root / 'scripts/release').mkdir(parents=True)
        shutil.copyfile(ROOT / 'scripts/release/toolchains.json', root / 'scripts/release/toolchains.json')
        shutil.copyfile(ROOT / 'go.mod', root / 'go.mod')
        shutil.copytree(ROOT / '.github/workflows', root / '.github/workflows')
        return root

    def assert_rejected(self, root, code='ci_go_pin_mismatch'):
        with self.assertRaises(ReleaseError) as raised:
            validate(root)
        self.assertEqual(raised.exception.code, code)

    def test_real_repository_matches_the_release_manifest(self):
        self.assertEqual(len(validate(ROOT)), 6)

    def test_real_workflow_rejects_noninstalling_steps(self):
        for old, new in (
            ('        run: *install-go\n', '        run: |\n          echo "$GO_ARCHIVE"\n'),
            ('          tar -C "$RUNNER_TEMP" -xzf "$archive"\n', '          echo "$GO_ARCHIVE"\n'),
            ('        env: *go-toolchain\n        run: *install-go\n',
             '        env: *go-toolchain\n        run: echo "$GO_ARCHIVE"\n'
             '      - name: Run installer without pinned environment\n'
             '        shell: bash\n        run: *install-go\n'),
        ):
            with self.subTest(replaced=old):
                root = self.fixture()
                path = root / '.github/workflows/verify.yml'
                text = path.read_text()
                self.assertIn(old, text)
                path.write_text(text.replace(old, new, 1))
                self.assert_rejected(root)

    def test_real_workflows_reject_wrong_runner_os_or_arch(self):
        for path, old, new in (
            ('nightly.yml', 'ubuntu-24.04', 'macos-26'),
            ('nightly.yml', 'ubuntu-24.04', 'ubuntu-24.04-arm'),
            ('verify.yml', 'macos-15-intel', 'macos-26'),
        ):
            with self.subTest(workflow=path, runner=new):
                root = self.fixture()
                workflow = root / '.github/workflows' / path
                text = workflow.read_text()
                if path == 'nightly.yml':
                    start = text.index('  race:\n')
                else:
                    start = text.index('  darwin_amd64:\n')
                runner = '    runs-on: ' + old + '\n'
                self.assertIn(runner, text[start:])
                workflow.write_text(text[:start] + text[start:].replace(
                    runner, '    runs-on: ' + new + '\n', 1))
                self.assert_rejected(root)

    def test_release_only_version_drift_is_rejected(self):
        """Mutating only spec.go.version while keeping ci_go aligned must fail.

        The guard compares every primary workflow pin directly against the
        release go.version, not just against ci_go. A release-only bump that
        leaves ci_go untouched would otherwise pass.
        """
        root = self.fixture()
        spec = json.loads((root / 'scripts/release/toolchains.json').read_text())
        spec['go']['version'] = '1.28.0'
        (root / 'scripts/release/toolchains.json').write_text(json.dumps(spec))
        self.assert_rejected(root)

    def test_joint_ci_pin_drift_is_rejected(self):
        """Changing ci_go and every workflow pin together still fails when the
        release go.version stays at the original value. ci_go is per-platform
        archive metadata; the primary workflows must still match the release."""
        root = self.fixture()
        spec = json.loads((root / 'scripts/release/toolchains.json').read_text())
        spec['ci_go']['linux-amd64'] = {
            'version': '1.26.0',
            'archive': 'go1.26.0.linux-amd64.tar.gz',
            'sha256': '1' * 64,
        }
        spec['ci_go']['darwin-amd64'] = {
            'version': '1.26.0',
            'archive': 'go1.26.0.darwin-amd64.tar.gz',
            'sha256': '2' * 64,
        }
        (root / 'scripts/release/toolchains.json').write_text(json.dumps(spec))
        for path in [root / '.github/workflows/verify.yml',
                     root / '.github/workflows/warm-go-cache.yml',
                     root / '.github/workflows/nightly.yml']:
            text = path.read_text()
            text = text.replace(LINUX['archive'], 'go1.26.0.linux-amd64.tar.gz')
            text = text.replace('go' + LINUX['version'], 'go1.26.0')
            text = text.replace(LINUX['sha256'], '1' * 64)
            text = text.replace(DARWIN['archive'], 'go1.26.0.darwin-amd64.tar.gz')
            text = text.replace(DARWIN['sha256'], '2' * 64)
            path.write_text(text)
        self.assert_rejected(root)

    def test_missing_integration_installer_is_rejected(self):
        """integration must actually install the pinned Go toolchain. Removing
        the installer step while keeping the env block must fail."""
        root = self.fixture()
        path = root / '.github/workflows/verify.yml'
        text = path.read_text()
        # Drop only the integration job's installer run line.
        new_lines = []
        in_integration = False
        removed = False
        for line in text.splitlines(keepends=True):
            if line.startswith('  integration:'):
                in_integration = True
            elif in_integration and re.match(r'^  [A-Za-z0-9_-]+:\s*$', line):
                in_integration = False
            if in_integration and 'run: *install-go' in line and not removed:
                removed = True
                continue
            new_lines.append(line)
        self.assertTrue(removed, 'fixture did not contain the integration installer')
        path.write_text(''.join(new_lines))
        self.assert_rejected(root)

    def test_linux_nightly_cannot_use_darwin_archive(self):
        """A Linux job pinning the Darwin archive must fail even when the
        version and SHA-256 are internally consistent."""
        root = self.fixture()
        path = root / '.github/workflows/nightly.yml'
        text = path.read_text()
        text = text.replace(LINUX['archive'], DARWIN['archive'])
        text = text.replace(LINUX['sha256'], DARWIN['sha256'])
        path.write_text(text)
        self.assert_rejected(root)

    def test_moved_minimum_exception_is_rejected(self):
        """The go_minimum exception belongs in verify.yml only. Moving its pin
        to another workflow while removing it from verify must fail."""
        root = self.fixture()
        verify = root / '.github/workflows/verify.yml'
        text = verify.read_text()
        start = text.index('  go_minimum:\n')
        # Find the next top-level job boundary after go_minimum.
        rest = text[start:]
        lines = rest.splitlines(keepends=True)
        end_offset = len(lines[0])
        for line in lines[1:]:
            if re.match(r'^  [A-Za-z0-9_-]+:\s*$', line):
                break
            end_offset += len(line)
        verify.write_text(text[:start] + text[start + end_offset:])
        warm = root / '.github/workflows/warm-go-cache.yml'
        warm_text = warm.read_text()
        warm_text = warm_text.replace(LINUX['archive'], MINIMUM['archive'])
        warm_text = warm_text.replace(LINUX['sha256'], MINIMUM['sha256'])
        warm_text = warm_text.replace('go' + LINUX['version'], 'go' + MINIMUM['version'])
        warm.write_text(warm_text)
        self.assert_rejected(root)

    def test_extra_minimum_exception_is_rejected(self):
        """Adding a second go_minimum-style pin anywhere must fail."""
        root = self.fixture()
        path = root / '.github/workflows/verify.yml'
        text = path.read_text()
        job = text[text.index('  go_minimum:\n'):text.index('  darwin_amd64:\n')]
        path.write_text(text + '\n' + job.replace('  go_minimum:\n', '  go_minimum_copy:\n', 1))
        self.assert_rejected(root)

    def test_sha_drift_is_rejected(self):
        root = self.fixture()
        path = root / '.github/workflows/verify.yml'
        path.write_text(path.read_text().replace(LINUX['sha256'], '0' * 64))
        self.assert_rejected(root)

    def test_release_version_drift_is_rejected(self):
        root = self.fixture()
        path = root / '.github/workflows/warm-go-cache.yml'
        path.write_text(path.read_text().replace(
            'go' + LINUX['version'], 'go1.26.0'))
        self.assert_rejected(root)

    def test_minimum_check_cannot_be_removed(self):
        root = self.fixture()
        path = root / '.github/workflows/verify.yml'
        text = path.read_text()
        start = text.index('  go_minimum:')
        rest = text[start:]
        lines = rest.splitlines(keepends=True)
        end_offset = len(lines[0])
        for line in lines[1:]:
            if re.match(r'^  [A-Za-z0-9_-]+:\s*$', line):
                break
            end_offset += len(line)
        path.write_text(text[:start] + text[start + end_offset:])
        self.assert_rejected(root)

    def test_minimum_check_must_follow_go_mod(self):
        root = self.fixture()
        (root / 'go.mod').write_text('module sluice\n\ngo 1.26.0\n')
        self.assert_rejected(root)

    def test_minimum_exception_cannot_drift_with_go_mod(self):
        root = self.fixture()
        version = MINIMUM['version']
        for name in ('scripts/release/toolchains.json', '.github/workflows/verify.yml'):
            path = root / name
            path.write_text(path.read_text().replace(version, '1.26.0'))
        (root / 'go.mod').write_text('module sluice\n\ngo 1.26.0\n')
        self.assert_rejected(root)

    def test_partial_pin_is_rejected(self):
        root = self.fixture()
        path = root / '.github/workflows/warm-go-cache.yml'
        path.write_text(path.read_text() + '  warm:\n    env:\n      GO_VERSION: go1.27.1\n')
        self.assert_rejected(root)


def _classifier_script():
    workflow = (ROOT / '.github/workflows/verify.yml').read_text()
    marker = "classification=$(python3 - \"$changed\" <<'PY'\n"
    start = workflow.index(marker) + len(marker)
    body = []
    for line in workflow[start:].splitlines(keepends=True):
        if line.strip() == 'PY':
            break
        body.append(line)
    else:
        raise AssertionError('verify.yml changed-path classifier heredoc is not terminated')
    indent = min(len(line) - len(line.lstrip(' ')) for line in body if line.strip())
    return ''.join(line[indent:] if line.strip() else '\n' for line in body)


class ChangedPathSelectionTests(unittest.TestCase):
    """Run the actual verify.yml classifier used by the changes job."""

    def classify(self, paths):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        changed = Path(temporary.name) / 'changed'
        changed.write_bytes(b''.join(path.encode('utf-8') + b'\0' for path in paths))
        result = subprocess.run(
            [sys.executable, '-', str(changed)],
            input=_classifier_script(), text=True, capture_output=True,
        )
        if result.returncode:
            self.fail('changed-path classifier failed: ' + result.stderr)
        return result.stdout.strip()

    def test_crates_changes_run_both_and_other_roots_keep_their_track(self):
        for paths, want in (
            (('crates/sluice-protocol/src/lib.rs',), 'true true'),
            (('crates/sluice-ffi/Cargo.toml',), 'true true'),
            (('crates/sluice-protocol/stray.go',), 'true true'),
            (('Cargo.toml',), 'false true'),
            (('.cargo/config.toml',), 'false true'),
            (('internal/gateway/native_stream_rust_test.go',), 'true false'),
        ):
            with self.subTest(paths=paths):
                self.assertEqual(self.classify(paths), want)
