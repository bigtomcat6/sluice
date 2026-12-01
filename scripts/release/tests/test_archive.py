import hashlib
import json
import plistlib
from pathlib import Path
import struct
import subprocess
import sys
import shutil
import tempfile
import unittest
from unittest.mock import patch
from scripts.release.contract import ReleaseError, parse_identity
from scripts.release.archive import inspect_archive
from scripts.release import runtime_manifest
from scripts.release.build_macos import code_sha256, sha256


class ArchiveTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.archive = self.root / 'Sluice.xcarchive'
        self.app = self.archive / 'Products/Applications/Sluice.app'
        (self.app/'Contents/MacOS').mkdir(parents=True)
        (self.app/'Contents/Resources').mkdir()
        self.identity = parse_identity('0.1.0-beta.1', 'a'*40)
        self.core_name = 'sluice'
        self.plist = dict(CFBundleIdentifier='local.sluice.gui',
                          CFBundleExecutable='sluice-gui', CFBundlePackageType='APPL',
                          CFBundleShortVersionString='0.1.0', CFBundleVersion='1',
                          LSMinimumSystemVersion='26.0', CFBundleIconFile='icon.icns')
        self.write_plist()
        with (self.archive/'Info.plist').open('wb') as f:
            plistlib.dump({'ApplicationProperties':{'ApplicationPath':'Applications/Sluice.app'}}, f)
        # Minimal ARM64 Mach-O with LC_BUILD_VERSION: macOS minimum 26.0.
        macho = struct.pack('<8I', 0xfeedfacf, 0x100000c, 0, 2, 1, 24, 0, 0)
        macho += struct.pack('<6I', 0x32, 24, 1, 26<<16, 26<<16, 0)
        for name in ['sluice-gui', self.core_name]:
            p = self.app/'Contents/MacOS'/name
            p.write_bytes(macho)
            p.chmod(0o755)
        (self.app/'Contents/Resources/icon.icns').write_bytes(b'icns')
        self.info = dict(version='0.1.0-beta.1', commit='a'*40, binary_digest_kind='unsigned_macho_sha256', verification={'status':'passed','commit':'a'*40,'source_clean':True,'gates':[{'name':name,'exit':0} for name in ['gui-types','gui-build','rust-tests','gui-tests','release-python','go-fast','go-integration','go-race','go-platform']]},
                         binaries={name: hashlib.sha256(macho).hexdigest() for name in ['sluice-gui', self.core_name]})
        # This minimal Mach-O is a parser fixture, never an executable Core.
        description=patch.object(runtime_manifest,'_describe',side_effect=self.runtime_description)
        description.start();self.addCleanup(description.stop)
        compiler=patch.object(runtime_manifest,'_go_build_identity',return_value='sluice')
        compiler.start();self.addCleanup(compiler.stop)
        self.write_info()

    def write_plist(self):
        with (self.app/'Contents/Info.plist').open('wb') as f:
            plistlib.dump(self.plist, f)

    def write_info(self):
        (self.app/'Contents/Resources/release-build.json').write_text(json.dumps(self.info))
        description=self.runtime_description(self.app)
        contract={key:description[key] for key in runtime_manifest.DESCRIPTION-{'build_mode','build'}}
        contract.update(schema_version=1,version=self.info['version'],commit=self.info['commit'],
                        code_sha256=self.info['binaries'][self.core_name],pairing={'source_build_id':'','evidence':''})
        (self.app/runtime_manifest.RESOURCE).write_text(json.dumps(contract))
        (self.app/runtime_manifest.DESCRIPTION_RESOURCE).write_text(json.dumps(description))

    def core(self):
        return self.app/'Contents/MacOS'/self.core_name

    def runtime_description(self, app):
        core=self.core();raw=sha256(core)
        return {'build_mode':'production',
                'build':{'version':self.info['version'],'commit':self.info['commit'],
                         'code_sha256':code_sha256(core),'binary_sha256':raw,'build_id':self.info['commit']+'-'+raw},
                'os':'darwin','arch':'arm64','min_system':'26.0','manager_ipc':{'major':1,'minor':0},
                'capabilities':['idle_stop','activate','force_stop','manager_owned_custom_v1',
                                'manager_handoff_claim_v1','manager_operation_result_v1'],
                'control_contract':{'snapshot':'snapshot-v3-configured-v1','configuration':'configuration-v3-v1'},
                'formats':{'config_toml':'toml-v4','router_json':'router-json-v1',
                           'credentials':'accounts-v1+router-auth-v1','session_binding':'configured-session-bindings-v1',
                           'migration_ledger_sha256':'b'*64}}

    def test_external_regression_proof_is_explicit_and_bound_to_commit(self):
        from scripts.release.archive import require_verification
        proof={'status':'not_run','scope':'external','commit':self.identity.commit,'source_clean':True,'gates':[]}
        self.assertIs(require_verification({'verification':proof},self.identity),False)
        for changed in [{'scope':'cloud'},{'commit':'b'*40},{'source_clean':False},{'gates':[{'name':'go-race','exit':0}]}]:
            with self.subTest(changed=changed),self.assertRaises(ReleaseError):
                require_verification({'verification':{**proof,**changed}},self.identity)

    def test_accepts_real_app_layout_and_reports_full_version(self):
        report = inspect_archive(self.archive, self.identity)
        self.assertEqual(report['version'], '0.1.0-beta.1')
        self.assertEqual(report['architectures'], ['arm64'])
        self.assertEqual(report['minimum_system_version'], '26.0')

    def test_rejects_previous_generation_identity_and_core_names(self):
        # The new release archive accepts only the Sluice bundle/Core identity.
        # Previous-generation bytes remain readable by the runtime inspector,
        # not as a new release artifact.
        legacy = self.app/'Contents/MacOS/router'
        self.core().rename(legacy)
        self.info['binaries']['router'] = self.info['binaries'].pop('sluice')
        self.core_name = 'router'
        self.write_info()
        with self.assertRaisesRegex(ReleaseError,'binary_hash_mismatch'):
            inspect_archive(self.archive,self.identity)
        # A new Sluice Core plus a legacy Core name is still ambiguous.
        shutil.copy2(legacy,self.app/'Contents/MacOS/sluice')
        self.info['binaries']['sluice']=self.info['binaries']['router']
        self.write_info()
        with self.assertRaisesRegex(ReleaseError,'runtime_bundle_path_invalid'):
            inspect_archive(self.archive,self.identity)
        # The previous ModelRouter bundle/executable identity is not accepted.
        self.core().unlink()
        self.plist['CFBundleIdentifier']='local.modelrouter.gui'
        self.plist['CFBundleExecutable']='model-router-gui'
        self.write_plist()
        with self.assertRaisesRegex(ReleaseError,'app_identity_mismatch'):
            inspect_archive(self.archive,self.identity)

    def test_production_guard_pair_is_required_and_partial_rejected(self):
        from scripts.release import guard_ort
        import struct
        macho = struct.pack('<8I', 0xfeedfacf, 0x100000c, 0, 2, 1, 24, 0, 0)
        macho += struct.pack('<6I', 0x32, 24, 1, 26 << 16, 26 << 16, 0)
        dylib = struct.pack('<8I', 0xfeedfacf, 0x100000c, 0, 6, 1, 24, 0, 0)
        dylib += struct.pack('<6I', 0x32, 24, 1, 26 << 16, 26 << 16, 0)
        helper = self.app/'Contents/MacOS'/guard_ort.HELPER_NAME
        helper.write_bytes(macho);helper.chmod(0o755)
        runtime = self.app/'Contents/MacOS'/guard_ort.DYLIB_NAME
        runtime.write_bytes(dylib);runtime.chmod(0o644)
        guard_ort.write_app_resource(self.app, guard_ort.Artifacts(
            helper=helper, dylib=runtime,
            helper_code_sha256=code_sha256(helper), dylib_code_sha256=code_sha256(runtime),
            helper_size=helper.stat().st_size, dylib_size=runtime.stat().st_size))
        with patch.object(guard_ort, '_verify_signature'):
            self.assertEqual(inspect_archive(self.archive, self.identity, require_guard=True)['version'], '0.1.0-beta.1')
            (self.app/'Contents/Resources'/guard_ort.RESOURCE_NAME).unlink()
            with self.assertRaisesRegex(ReleaseError, 'guard_ort_app_invalid'):
                inspect_archive(self.archive, self.identity, require_guard=True)
            runtime.unlink()
            with self.assertRaisesRegex(ReleaseError, 'guard_ort_app_invalid'):
                inspect_archive(self.archive, self.identity, require_guard=True)

    def test_rejects_generic_archive(self):
        (self.archive/'Info.plist').write_bytes(plistlib.dumps({}))
        with self.assertRaisesRegex(ReleaseError, 'archive_not_macos_app'):
            inspect_archive(self.archive, self.identity)

    def test_rejects_missing_core(self):
        self.core().unlink()
        with self.assertRaises(ReleaseError):
            inspect_archive(self.archive, self.identity)

    def test_rejects_wrong_source_or_version(self):
        for field, value in [('commit', 'b'*40), ('version', '0.1.0')]:
            before = self.info[field]
            self.info[field] = value
            self.write_info()
            with self.assertRaises(ReleaseError):
                inspect_archive(self.archive, self.identity)
            self.info[field] = before

    def test_rejects_unsupported_minimum_and_non_arm_binary(self):
        self.plist['LSMinimumSystemVersion'] = '14.0'
        self.write_plist()
        with self.assertRaises(ReleaseError):
            inspect_archive(self.archive, self.identity)
        self.plist['LSMinimumSystemVersion'] = '26.0'
        self.write_plist()
        self.core().write_bytes(b'not a MachO')
        with self.assertRaises(ReleaseError):
            inspect_archive(self.archive, self.identity)

    def test_rejects_binary_replacement_even_with_same_architecture(self):
        with self.core().open('ab') as f:
            f.write(b'changed')
        with self.assertRaisesRegex(ReleaseError, 'binary_hash_mismatch'):
            inspect_archive(self.archive, self.identity)

    def test_rejects_escaping_symlink(self):
        core = self.core()
        other = self.root/'outside'
        core.rename(other)
        core.symlink_to(other)
        with self.assertRaisesRegex(ReleaseError, 'bundle_path_escape'):
            inspect_archive(self.archive, self.identity)

    @unittest.skipUnless(sys.platform == 'darwin', 'requires the native macOS codesign tool')
    def test_resigning_without_code_change_keeps_archive_valid(self):
        source=self.root/'fixture.c'
        source.write_text('int main(void) { return 0; }\n')
        fixture=self.root/'fixture'
        subprocess.run(['xcrun','clang','-target','arm64-apple-macos26.0',str(source),'-o',str(fixture)],check=True,capture_output=True)
        subprocess.run(['/usr/bin/codesign','--remove-signature',str(fixture)],check=True,capture_output=True)
        unsigned=bytearray(fixture.read_bytes())
        offset=32
        for _ in range(struct.unpack_from('<I',unsigned,16)[0]):
            command,length=struct.unpack_from('<2I',unsigned,offset)
            if command == 0x19 and unsigned[offset+8:offset+24].rstrip(b'\0') == b'__LINKEDIT':
                struct.pack_into('<Q',unsigned,offset+32,0)
            offset+=length
        expected=hashlib.sha256(unsigned).hexdigest()
        for name in [self.core_name,'sluice-gui']:
            shutil.copy2(fixture,self.app/'Contents/MacOS'/name)
            self.info['binaries'][name]=expected
        for name in [self.core_name,'sluice-gui']:
            path=self.app/'Contents/MacOS'/name
            signed=subprocess.run(['/usr/bin/codesign','--force','--sign','-','--options','runtime',str(path)],capture_output=True)
            self.assertEqual(signed.returncode,0,signed.stderr.decode())
        self.write_info()
        self.assertNotEqual(hashlib.sha256(self.core().read_bytes()).hexdigest(),expected)
        self.assertEqual(inspect_archive(self.archive,self.identity)['version'],'0.1.0-beta.1')

    def test_rejects_embedded_private_containers_and_runtime_state(self):
        for name in ['AuthKey.p8','DeveloperID.p12','private.keychain-db','router.db','control-token','credential-key','gui-settings.json']:
            path=self.app/'Contents/Resources'/name;path.write_bytes(b'PUBLIC FIXTURE')
            with self.subTest(name=name),self.assertRaisesRegex(ReleaseError,'forbidden_bundle_material'):
                inspect_archive(self.archive,self.identity)
            path.unlink()
