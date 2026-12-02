import hashlib
import json
from pathlib import Path
import time
import unittest
from unittest.mock import patch
from scripts.release import dmg, signing
from scripts.release.contract import ReleaseError
from scripts.release.tests import test_signing as signing_tests


class DmgTests(unittest.TestCase):
    setUp=signing_tests.SigningTests.setUp
    def test_missing_preparation_proof_never_publishes_ready_package(self):
        out=self.fixture.root/'missing-proof';out.mkdir()
        with patch.object(dmg,'smoke_app',return_value={'health':True,'snapshot':True,'normal_exit':True}):
            with self.assertRaisesRegex(ReleaseError,'smoke_checks_incomplete'):
                dmg.release_dmg(self.fixture.archive,self.fixture.identity,self.config,out,time.monotonic()+60)
        self.assertFalse((out/'package-report.json').exists())
        self.assertEqual(list(out.glob('*.dmg')),[])

    def test_final_hash_is_of_stapled_bytes_after_successful_detach(self):
        out=self.fixture.root/'release';out.mkdir()
        with patch.object(dmg,'smoke_app',return_value={'core_prepared':True,'health':True,'snapshot':True,'normal_exit':True}):
            result=dmg.release_dmg(self.fixture.archive,self.fixture.identity,self.config,out,time.monotonic()+60)
        path=Path(result['dmg_path'])
        self.assertTrue(path.read_bytes().endswith(b'-stapled'))
        self.assertEqual(result['dmg_sha256'],hashlib.sha256(path.read_bytes()).hexdigest())
        self.assertEqual(self.fake.submissions,2)
        self.assertEqual(json.loads((out/'package-report.json').read_text())['dmg_sha256'],result['dmg_sha256'])
        self.assertTrue(any('detach' in a for a,_ in self.fake.calls))

    def test_cancel_after_notary_submit_cleans_only_owned_paths(self):
        foreign=self.fixture.root/'foreign-volume';foreign.mkdir();(foreign/'keep').write_text('untouched')
        out=self.fixture.root/'cancelled';out.mkdir();self.fake.cancel=True
        with self.assertRaises(KeyboardInterrupt):dmg.release_dmg(self.fixture.archive,self.fixture.identity,self.config,out,time.monotonic()+60)
        self.assertEqual((foreign/'keep').read_text(),'untouched')
        self.assertFalse((out/'package-report.json').exists())
        self.assertEqual(list(out.glob('*.dmg')),[])
        self.assertTrue(any('delete-keychain' in a for a,_ in self.fake.calls))
        self.assertFalse(any(str(foreign) in a for a,_ in self.fake.calls))

    def test_cleanup_failure_prevents_ready_manifest(self):
        out=self.fixture.root/'unclean';out.mkdir();self.fake.detach_failure=True
        with patch.object(dmg,'smoke_app',return_value={'core_prepared':True,'health':True,'snapshot':True,'normal_exit':True}):
            with self.assertRaisesRegex(ReleaseError,'mount_cleanup_failed'):
                dmg.release_dmg(self.fixture.archive,self.fixture.identity,self.config,out,time.monotonic()+60)
        self.assertFalse((out/'package-report.json').exists())

    def test_existing_dmg_is_never_overwritten(self):
        path=self.fixture.root/'old.dmg';path.write_bytes(b'OLD')
        with self.assertRaises(ReleaseError):dmg.build_dmg(self.fixture.app,path)
        self.assertEqual(path.read_bytes(),b'OLD')

    def test_smoke_false_defers_candidate_execution_and_package_checks(self):
        out=self.fixture.root/'deferred-smoke';out.mkdir()
        with patch.object(dmg,'smoke_app',side_effect=AssertionError('candidate executed')):
            result=dmg.release_dmg(self.fixture.archive,self.fixture.identity,self.config,out,time.monotonic()+60,smoke=False)
        self.assertNotIn('core_prepared',result['checks'])
        self.assertNotIn('health',result['checks'])
        self.assertTrue(all(result['checks'][name] is True for name in
                            ['developer_id','app_notarization','dmg_notarization','gatekeeper',
                             'readonly_mount','mount_detached']))
        self.assertEqual(json.loads((out/'package-report.json').read_text())['dmg_sha256'],
                         result['dmg_sha256'])

    def test_prepare_precedes_signature_and_updater_uses_the_mounted_final_app(self):
        out=self.fixture.root/'hooks';out.mkdir();events=[]
        description={'filename':'Sluice-0.1.0-beta.1-macos-arm64.app.tar.gz',
                     'sha256':'a'*64,'size':1,
                     'signature_filename':'Sluice-0.1.0-beta.1-macos-arm64.app.tar.gz.sig',
                     'signature_sha256':'b'*64}
        def prepare(app):
            self.assertEqual(app.parent.name[:len('release-package-')],'release-package-')
            self.assertEqual(app.name,'Sluice.app')
            self.assertFalse(any('--force' in args and args[-1]==str(app) for args,_ in self.fake.calls))
            events.append('prepare')
        def updater(app,identity,out_dir,*,same_as):
            self.assertEqual(app.parent.name[:len('release-package-')],'release-package-')
            self.assertEqual(Path(same_as).name,'Sluice.app')
            self.assertEqual(Path(same_as).parent.name[:len('release-mount-')],'release-mount-')
            self.assertTrue(Path(same_as).is_dir())
            attached=len([args for args,_ in self.fake.calls if args[0]=='/usr/bin/hdiutil' and 'attach' in args])
            self.assertEqual(attached,1)
            events.append('updater')
            self.assertFalse(any('detach' in args for args,_ in self.fake.calls))
            return description
        with patch.object(dmg,'smoke_app',return_value={'core_prepared':True,'health':True,'snapshot':True,'normal_exit':True}):
            result=dmg.release_dmg(self.fixture.archive,self.fixture.identity,self.config,out,time.monotonic()+60,prepare=prepare,updater=updater)
        self.assertEqual(events,['prepare','updater'])
        self.assertEqual(result['updater'],description)
        self.assertEqual(json.loads((out/'package-report.json').read_text())['updater'],description)
        self.assertTrue(any('detach' in args for args,_ in self.fake.calls))

    def test_updater_failure_never_publishes_a_ready_package(self):
        out=self.fixture.root/'updater-failed';out.mkdir()
        def updater(*args,**kwargs):raise ReleaseError('updater_failed')
        with patch.object(dmg,'smoke_app',return_value={'core_prepared':True,'health':True,'snapshot':True,'normal_exit':True}):
            with self.assertRaisesRegex(ReleaseError,'updater_failed'):
                dmg.release_dmg(self.fixture.archive,self.fixture.identity,self.config,out,time.monotonic()+60,updater=updater)
        self.assertFalse((out/'package-report.json').exists())
        self.assertEqual(list(out.glob('*.dmg')),[])
        self.assertTrue(any('detach' in args for args,_ in self.fake.calls))

    def test_prepare_failure_prevents_signing_and_notarization(self):
        out=self.fixture.root/'prepare-failed';out.mkdir()
        def prepare(app):raise ReleaseError('prepare_failed')
        with self.assertRaisesRegex(ReleaseError,'prepare_failed'):
            dmg.release_dmg(self.fixture.archive,self.fixture.identity,self.config,out,time.monotonic()+60,prepare=prepare)
        self.assertEqual(self.fake.submissions,0)
        self.assertFalse((out/'package-report.json').exists())
        self.assertEqual(list(out.glob('*.dmg')),[])
