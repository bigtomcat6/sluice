import json
from pathlib import Path
import tempfile
import unittest

from scripts.release.ci_toolchains import validate
from scripts.release.contract import ReleaseError


ROOT = Path(__file__).resolve().parents[3]
SPEC = json.loads((ROOT/'scripts/release/toolchains.json').read_text())
LINUX = SPEC['ci_go']['linux-amd64']
DARWIN = SPEC['ci_go']['darwin-amd64']
MINIMUM = SPEC['ci_go']['minimum']


def pin(archive, sha, version):
    return ('      GO_ARCHIVE: %s\n'
            '      GO_ARCHIVE_SHA256: %s\n'
            '      GO_VERSION: %s\n') % (archive, sha, version)


class CiToolchainsTests(unittest.TestCase):
    def fixture(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        (root/'scripts/release').mkdir(parents=True)
        (root/'.github/workflows').mkdir(parents=True)
        (root/'scripts/release/toolchains.json').write_text(json.dumps(SPEC))
        (root/'go.mod').write_text('module sluice\n\ngo 1.25.0\n')
        (root/'.github/workflows/verify.yml').write_text(
            'name: verify\n'
            'jobs:\n'
            '  fast:\n'
            '    runs-on: ubuntu-24.04\n'
            '    env:\n'
            + pin(LINUX['archive'], LINUX['sha256'], 'go'+LINUX['version'])
            + '  darwin_amd64:\n'
            '    runs-on: macos-15-intel\n'
            '    env:\n'
            + pin(DARWIN['archive'], DARWIN['sha256'], 'go'+DARWIN['version'])
            + '  go_minimum:\n'
            '    runs-on: ubuntu-24.04\n'
            '    env:\n'
            + pin(MINIMUM['archive'], MINIMUM['sha256'], 'go'+MINIMUM['version']))
        (root/'.github/workflows/warm-go-cache.yml').write_text(
            'name: warm-go-cache\n'
            'jobs:\n'
            '  warm-go:\n'
            '    runs-on: ubuntu-24.04\n'
            '    env:\n'
            + pin(LINUX['archive'], LINUX['sha256'], 'go'+LINUX['version']))
        return root

    def assert_rejected(self, root, code='ci_go_pin_mismatch'):
        with self.assertRaises(ReleaseError) as raised:
            validate(root)
        self.assertEqual(raised.exception.code, code)

    def test_real_repository_matches_the_release_manifest(self):
        validate(ROOT)

    def test_correct_fixture_passes(self):
        self.assertEqual(len(validate(self.fixture())), 4)

    def test_sha_drift_is_rejected(self):
        root = self.fixture()
        path = root/'.github/workflows/verify.yml'
        path.write_text(path.read_text().replace(LINUX['sha256'], '0'*64))
        self.assert_rejected(root)

    def test_release_version_drift_is_rejected(self):
        root = self.fixture()
        path = root/'.github/workflows/warm-go-cache.yml'
        path.write_text(path.read_text().replace(
            'go'+LINUX['version'], 'go1.26.0'))
        self.assert_rejected(root)

    def test_minimum_check_cannot_be_removed(self):
        root = self.fixture()
        path = root/'.github/workflows/verify.yml'
        text = path.read_text()
        start = text.index('  go_minimum:')
        path.write_text(text[:start])
        self.assert_rejected(root)

    def test_minimum_check_must_follow_go_mod(self):
        root = self.fixture()
        (root/'go.mod').write_text('module sluice\n\ngo 1.26.0\n')
        self.assert_rejected(root)

    def test_partial_pin_is_rejected(self):
        root = self.fixture()
        path = root/'.github/workflows/warm-go-cache.yml'
        path.write_text(path.read_text() + 'warm:\n  env:\n      GO_VERSION: go1.27.1\n')
        self.assert_rejected(root)