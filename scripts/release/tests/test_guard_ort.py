import json
from pathlib import Path
import struct
import tempfile
import unittest
from unittest.mock import patch

from scripts.release import guard_ort
from scripts.release.build_macos import code_sha256
from scripts.release.contract import ReleaseError


def macho(filetype):
    header = struct.pack('<8I', 0xfeedfacf, 0x100000c, 0, filetype, 1, 24, 0, 0)
    return header + struct.pack('<6I', 0x32, 24, 1, 26 << 16, 26 << 16, 0)


class GuardOrtTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)

    def fixture(self):
        app = self.root/'Sluice.app'
        (app/'Contents/MacOS').mkdir(parents=True)
        (app/'Contents/Resources').mkdir()
        helper = app/'Contents/MacOS'/guard_ort.HELPER_NAME
        dylib = app/'Contents/MacOS'/guard_ort.DYLIB_NAME
        helper.write_bytes(macho(2)); helper.chmod(0o755)
        dylib.write_bytes(macho(6)); dylib.chmod(0o644)
        artifacts = guard_ort.Artifacts(
            helper=helper, dylib=dylib,
            helper_code_sha256=code_sha256(helper),
            dylib_code_sha256=code_sha256(dylib),
            helper_size=helper.stat().st_size, dylib_size=dylib.stat().st_size)
        guard_ort.write_app_resource(app, artifacts)
        return app, artifacts

    def test_dylib_member_must_be_mh_dylib(self):
        path = self.root/'member'
        path.write_bytes(macho(6))
        guard_ort._arm64_macho(path, executable=False, filetype=guard_ort._MH_DYLIB)
        with self.assertRaisesRegex(ReleaseError, 'guard_ort_artifact_invalid'):
            guard_ort._arm64_macho(path, executable=False, filetype=guard_ort._MH_EXECUTE)

    def test_pins_source_has_no_build_tag_and_overlay_never_edits_tree(self):
        app, artifacts = self.fixture()
        source = self.root/'repo'
        package = source/'internal/privacy/pii/guardort'
        package.mkdir(parents=True)
        (package/'pins_absent.go').write_text('package guardort\n')
        before = (package/'pins_absent.go').read_bytes()
        overlay = guard_ort.write_overlay(source, self.root/'work', artifacts)
        document = json.loads(overlay.read_text())
        key = str((package/'pins_absent.go').resolve())
        generated = Path(document['Replace'][key])
        self.assertTrue(generated.is_file())
        self.assertNotIn('go:build', generated.read_text())
        self.assertEqual((package/'pins_absent.go').read_bytes(), before)
        guard_ort.remove_overlay(self.root/'work')
        self.assertFalse(generated.exists())

    def test_resource_round_trip_and_partial_app_rejected(self):
        app, artifacts = self.fixture()
        document = guard_ort.read_app_resource(app)
        self.assertEqual(document['target'], 'darwin-arm64')
        self.assertEqual(document['helper']['size'], artifacts.helper_size)
        guard_ort.verify_app(app, verify_signatures=False)
        (app/'Contents/MacOS'/guard_ort.DYLIB_NAME).unlink()
        with self.assertRaisesRegex(ReleaseError, 'guard_ort_app_invalid'):
            guard_ort.verify_app(app, require=True, verify_signatures=False)

    def test_verify_app_requires_resource_and_both_members_in_production(self):
        app, _ = self.fixture()
        (app/'Contents/Resources'/guard_ort.RESOURCE_NAME).unlink()
        with self.assertRaisesRegex(ReleaseError, 'guard_ort_app_invalid'):
            guard_ort.verify_app(app, require=True, verify_signatures=False)
        with self.assertRaisesRegex(ReleaseError, 'guard_ort_app_invalid'):
            guard_ort.verify_app(app, require=False, verify_signatures=False)
        (app/'Contents/MacOS'/guard_ort.HELPER_NAME).unlink()
        (app/'Contents/MacOS'/guard_ort.DYLIB_NAME).unlink()
        self.assertIsNone(guard_ort.verify_app(app, require=False, verify_signatures=False))

    def test_mismatched_cached_package_is_rejected_and_preserved(self):
        archive = self.root/guard_ort.ORT_PACKAGE
        archive.write_bytes(b'not the pinned package')
        before = archive.read_bytes()
        with self.assertRaisesRegex(ReleaseError, 'guard_ort_package_mismatch'):
            guard_ort.extract_runtime(archive, self.root/'out')
        self.assertEqual(archive.read_bytes(), before)

    def test_build_secret_test_does_not_download(self):
        # A unit-test fixture never reaches the network: prepare is replaced,
        # and the archive verifier only reads local bytes.
        with patch.object(guard_ort.subprocess, 'run') as run:
            with self.assertRaisesRegex(ReleaseError, 'guard_ort_package_mismatch'):
                guard_ort.extract_runtime(self.root/'missing', self.root/'out')
            run.assert_not_called()


if __name__ == '__main__':
    unittest.main()
