import os
import io
import json
import signal
import subprocess
from contextlib import redirect_stderr,redirect_stdout
from pathlib import Path
import sys
import tempfile
import time
import unittest
from unittest.mock import patch
from scripts.release.contract import ReleaseError
from scripts.release import signing
from scripts.release.tests.fakes import FakeCommands
from scripts.release.tests import test_archive


class SigningTests(unittest.TestCase):
    def setUp(self):
        self.fixture=test_archive.ArchiveTests();self.fixture.setUp();self.addCleanup(self.fixture.doCleanups)
        for suffix in ['p12','p8']:
            p=self.fixture.root/('fixture.'+suffix);p.write_bytes(b'PUBLIC TEST FIXTURE');p.chmod(0o600)
        self.fake=FakeCommands();self.patch=patch.object(signing,'command',self.fake);self.patch.start();self.addCleanup(self.patch.stop)
        self.environment=patch.dict(os.environ,{'TEST_P12_PASSWORD':'fixture-only-unique-password'});self.environment.start();self.addCleanup(self.environment.stop)
        add_guard_fixture(self.fixture.app)
        self.config=signing.SigningConfig('A'*40,'TESTTEAM01',str(self.fixture.root/'fixture.p12'),'TEST_P12_PASSWORD',str(self.fixture.root/'fixture.p8'),'00000000-0000-0000-0000-000000000000','TESTKEY001')

    def test_nested_code_signed_before_app_with_password_only_on_stdin(self):
        result=signing.sign_app(self.fixture.app,self.config)
        self.assertEqual(result['team_id'],'TESTTEAM01')
        signed=[a[-1] for a,_ in self.fake.calls if a[0]=='/usr/bin/codesign' and '--force' in a]
        self.assertLess(signed.index(str(self.fixture.core().resolve())),signed.index(str(self.fixture.app)))
        self.assertTrue(any(b'fixture-only-unique-password' in data for _,data in self.fake.calls if data))
        self.assertTrue(all('fixture-only-unique-password' not in ' '.join(a) for a,_ in self.fake.calls))
        self.assertTrue(any('delete-keychain' in a for a,_ in self.fake.calls))

    def test_signing_keychain_is_on_the_user_search_list_and_restored(self):
        # codesign finds a signing identity only in a keychain on the calling
        # user's search list; --keychain alone is not enough. macOS 26
        # create-keychain does not add the new keychain to that list.
        original=list(self.fake.search_list)
        signing.sign_app(self.fixture.app,self.config)
        # The fake's delete-keychain now correctly clears the entry; keychain
        # should be None after cleanup.
        self.assertIsNone(self.fake.keychain)
        self.assertTrue(self.fake.search_states)
        # The temporary keychain was present during signing; after cleanup the
        # search list is fully restored to the original order.
        self.assertEqual(self.fake.search_list,original)
        # Verify each recorded pre-signing state placed the temp keychain first
        # and preserved every original entry verbatim, in order.
        for target,state in self.fake.search_states:
            self.assertTrue(state[0].endswith('/signing.keychain-db'),state)
            self.assertTrue(state[0].startswith(str(self.fixture.app.parent.resolve())+'/release-keychain-'),state)
            self.assertEqual(state[1:],original,state)

    def test_signing_preserves_paths_that_look_like_two_records_and_duplicates(self):
        # The first path prints as two apparently valid security CLI records.
        original=['/fixture/left"\n    "/fixture/right.keychain-db',
                  '/fixture/back\\slash.keychain-db','/fixture/with space.keychain-db',
                  '/fixture/back\\slash.keychain-db']
        self.fake.search_list=list(original)
        signing.sign_app(self.fixture.app,self.config)
        self.assertEqual(self.fake.search_list,original)
        self.assertTrue(self.fake.search_states)
        for target,state in self.fake.search_states:
            self.assertTrue(state[0].endswith('/signing.keychain-db'),state)
            self.assertTrue(state[0].startswith(str(self.fixture.app.parent.resolve())+'/release-keychain-'),state)
            self.assertEqual(state[1:],original,target)

    def test_signing_refuses_when_the_keychain_cannot_join_the_search_list(self):
        self.fake.ignore_search_list_update=True
        with self.assertRaisesRegex(ReleaseError,'keychain_search_list_unverified'):
            signing.sign_app(self.fixture.app,self.config)
        self.assertFalse(any(a[0]=='/usr/bin/codesign' and '--force' in a for a,_ in self.fake.calls))
        self.assertTrue(any('delete-keychain' in a for a,_ in self.fake.calls))
        self.assertEqual(self.fake.search_list,['/fixture/login.keychain-db'])

    def test_failed_search_list_removal_still_deletes_and_keeps_original_error(self):
        errors=io.StringIO();cleanup=[]
        def commands(args,**kwargs):
            if Path(args[0]).name=='keychain-search-list' and args[1]=='remove':
                cleanup.append('remove')
                raise signing.CommandFailed(1,b'PRIVATE PATH')
            if args[1]=='delete-keychain':cleanup.append('delete')
            return self.fake(args,**kwargs)
        with patch.object(signing,'command',side_effect=commands),redirect_stderr(errors):
            with self.assertRaisesRegex(ReleaseError,'fixture_signing_failed'):
                with signing.temporary_identity(self.config,self.fixture.app.parent):
                    raise ReleaseError('fixture_signing_failed')
        self.assertEqual(cleanup,['remove','delete'])
        self.assertEqual(json.loads(errors.getvalue()),{'status':'failed','cleanup_code':'keychain_cleanup_failed'})

    def test_cleanup_uses_current_search_list_and_helpers_receive_no_credentials(self):
        def commands(args,**kwargs):
            if args[0]=='/usr/bin/xcrun' or Path(args[0]).name=='keychain-search-list':
                self.assertNotIn('TEST_P12_PASSWORD',kwargs['env'])
                self.assertNotIn('ASC_PRIVATE_KEY_P8',kwargs['env'])
                self.assertNotIn('GITHUB_TOKEN',kwargs['env'])
                self.assertIsNone(kwargs.get('input'))
            return self.fake(args,**kwargs)
        with patch.dict(os.environ,{'ASC_PRIVATE_KEY_P8':'synthetic','GITHUB_TOKEN':'synthetic'}), \
                patch.object(signing,'command',side_effect=commands):
            with signing.temporary_identity(self.config,self.fixture.app.parent):
                self.fake.search_list.append('/fixture/added-during-signing.keychain-db')
        self.assertEqual(self.fake.search_list,['/fixture/login.keychain-db','/fixture/added-during-signing.keychain-db'])

    def test_config_password_never_requires_ambient_environment(self):
        config=signing.SigningConfig('A'*40,'TESTTEAM01',self.config.certificate_ref,
                                     'UNUSED_PASSWORD_REFERENCE',self.config.notary_key_ref,
                                     self.config.issuer_id,self.config.key_id,
                                     password='fixture-only-unique-password')
        with patch.dict(os.environ,{},clear=True):
            signing.sign_app(self.fixture.app,config)
            self.assertNotIn('UNUSED_PASSWORD_REFERENCE',os.environ)
        self.assertTrue(any(b'fixture-only-unique-password' in data for _,data in self.fake.calls if data))
        self.assertTrue(all('fixture-only-unique-password' not in ' '.join(a) for a,_ in self.fake.calls))

    def test_measured_pair_signs_only_outer_and_preserves_core(self):
        # Isolate signing policy; this mock is not formal measurement evidence.
        from scripts.release.build_macos import sha256
        from scripts.release.runtime_manifest import inspect_runtime_contract
        app=self.fixture.app;core=self.fixture.core();before=sha256(core)
        contract=inspect_runtime_contract(app)
        contract['pairing']={'source_build_id':'b'*40+'-'+'c'*64,'evidence':'sha256:'+'d'*64}
        with patch('scripts.release.runtime_manifest.inspect_runtime_contract',return_value=contract):
            signing.sign_app(app,self.config)
        signed=[a[-1] for a,_ in self.fake.calls if a[0]=='/usr/bin/codesign' and '--force' in a]
        self.assertEqual(signed,[str(app)])
        self.assertEqual(sha256(core),before)
        self.assertTrue(any('--verify' in a and str(core.resolve()) in a for a,_ in self.fake.calls))

    def test_wrong_team_missing_timestamp_expiry_and_corrupt_nested_code_fail(self):
        for field,value in [('team','OTHERTEAM1'),('timestamp',False),('expired',True),('corrupt',True)]:
            with self.subTest(field=field):
                before=getattr(self.fake,field);setattr(self.fake,field,value)
                with self.assertRaises(ReleaseError):signing.sign_app(self.fixture.app,self.config)
                setattr(self.fake,field,before)

    def test_notary_requires_accepted_and_staples_only_after_acceptance(self):
        result=signing.notarize_and_staple(self.fixture.app,self.config,time.monotonic()+30)
        self.assertEqual(result['notarization_status'],'Accepted')
        self.fake.calls.clear();self.fake.status='Invalid'
        with self.assertRaises(ReleaseError):signing.notarize_and_staple(self.fixture.app,self.config,time.monotonic()+30)
        self.assertFalse(any('staple' in a for a,_ in self.fake.calls))

    def test_app_staple_ticket_is_readonly_to_group_without_changing_bytes(self):
        nested=self.fixture.core();before=nested.read_bytes()
        signing.notarize_and_staple(self.fixture.app,self.config,time.monotonic()+30)
        ticket=self.fixture.app/'Contents/CodeResources'
        self.assertEqual(ticket.stat().st_mode & 0o777,0o644)
        self.assertEqual(ticket.read_bytes(),b'PUBLIC NOTARIZATION TICKET')
        self.assertEqual(nested.read_bytes(),before)

    def test_staple_rejects_missing_symlink_and_special_ticket_without_touching_outside(self):
        outside=self.fixture.root/'outside';outside.write_bytes(b'PRESERVE');outside.chmod(0o664)
        for kind in ['missing','symlink','fifo']:
            with self.subTest(kind=kind):
                ticket=self.fixture.app/'Contents/CodeResources'
                ticket.unlink(missing_ok=True)
                def commands(args,**kwargs):
                    result=self.fake(args,**kwargs)
                    if 'stapler' in args and 'staple' in args:
                        ticket.unlink()
                        if kind=='symlink':ticket.symlink_to(outside)
                        if kind=='fifo':os.mkfifo(ticket)
                    return result
                with patch.object(signing,'command',side_effect=commands):
                    with self.assertRaisesRegex(ReleaseError,'notary_ticket_invalid'):
                        signing.notarize_and_staple(self.fixture.app,self.config,time.monotonic()+30)
                self.assertEqual(outside.read_bytes(),b'PRESERVE')
                self.assertEqual(outside.stat().st_mode & 0o777,0o664)

    def test_notary_timeout_never_staples(self):
        self.fake.status='In Progress'
        ticks=iter([0,1,2,3,4,5,6,7,8,9,10])
        with patch.object(signing,'clock',lambda:next(ticks)),patch.object(signing,'sleep',lambda _:None):
            with self.assertRaisesRegex(ReleaseError,'deadline_exceeded'):
                signing.notarize_and_staple(self.fixture.app,self.config,4)
        self.assertEqual(self.fake.submissions,1)
        self.assertFalse(any('staple' in a for a,_ in self.fake.calls))

    def test_failed_notary_retains_source_hash_submission_and_status_events(self):
        for failure in ['rejected','timeout','cancelled','staple']:
            with self.subTest(failure=failure):
                self.fake.status='Invalid' if failure=='rejected' else 'Accepted'
                self.fake.cancel=failure=='cancelled';output=io.StringIO()
                def commands(args,**kwargs):
                    if failure=='timeout' and 'info' in args:raise ReleaseError('command_timeout')
                    if failure=='staple' and 'stapler' in args:raise ReleaseError('command_failed')
                    return self.fake(args,**kwargs)
                with patch.object(signing,'command',side_effect=commands),redirect_stdout(output):
                    with self.assertRaises((ReleaseError,KeyboardInterrupt)):
                        signing.notarize_and_staple(self.fixture.app,self.config,time.monotonic()+30,identity=self.fixture.identity)
                events=[json.loads(line) for line in output.getvalue().splitlines()]
                self.assertEqual([e['phase'] for e in events],['submitted','failed'])
                self.assertEqual(events[0]['submission_id'],events[1]['submission_id'])
                self.assertRegex(events[0]['artifact_sha256'],'^[0-9a-f]{64}$')
                self.assertEqual(events[0]['version'],self.fixture.identity.version)
                self.assertEqual(events[0]['commit'],self.fixture.identity.commit)
                self.assertEqual(events[1]['status'],'Accepted' if failure=='staple' else ('Invalid' if failure=='rejected' else 'Submitted'))


def add_guard_fixture(app):
    import struct
    from scripts.release import guard_ort
    from scripts.release.build_macos import code_sha256
    macho = struct.pack('<8I', 0xfeedfacf, 0x100000c, 0, 2, 1, 24, 0, 0)
    macho += struct.pack('<6I', 0x32, 24, 1, 26<<16, 26<<16, 0)
    dylib_macho = struct.pack('<8I', 0xfeedfacf, 0x100000c, 0, 6, 1, 24, 0, 0)
    dylib_macho += struct.pack('<6I', 0x32, 24, 1, 26<<16, 26<<16, 0)
    helper = Path(app)/'Contents/MacOS'/guard_ort.HELPER_NAME
    helper.write_bytes(macho);helper.chmod(0o755)
    dylib = Path(app)/'Contents/MacOS'/guard_ort.DYLIB_NAME
    dylib.write_bytes(dylib_macho);dylib.chmod(0o644)
    guard_ort.write_app_resource(Path(app), guard_ort.Artifacts(
        helper=helper, dylib=dylib,
        helper_code_sha256=code_sha256(helper), dylib_code_sha256=code_sha256(dylib),
        helper_size=helper.stat().st_size, dylib_size=dylib.stat().st_size))


class CommandTests(unittest.TestCase):
    def test_security_stdin_round_trips_native_parser_and_bounds_the_entire_line(self):
        for value in ['PUBLIC\\PATH',"PUBLIC'QUOTE",'PUBLIC"QUOTE','PUBLIC SPACE','PUBLIC 中文']:
            with self.subTest(value=value):
                result=subprocess.run(['/usr/bin/security','-i'],input=signing._security_input(['help',value]),capture_output=True,timeout=10)
                self.assertIn(('no such command: '+value+'\n').encode(),result.stderr)
        for parts in [['import','-P','\\'*2100],['help','中文'*1500],['help','injected\nhelp'],['help']*33]:
            with self.assertRaisesRegex(ReleaseError,'security_input_invalid_or_too_large'):signing._security_input(parts)

    def test_timeout_and_cancellation_stop_owned_descendants_even_after_leader_exit(self):
        import selectors
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            for mode in ['live-leader','exited-leader','cancelled']:
                with self.subTest(mode=mode):
                    marker=root/(mode+'.marker');pidfile=root/(mode+'.pid');probe=root/(mode+'.probe')
                    child=('import os,time\nfrom pathlib import Path\n'
                           'ready=Path('+repr(str(pidfile))+');probe=Path('+repr(str(probe))+')\n'
                           'ready.write_text(str(os.getpid()))\ndeadline=time.monotonic()+15\n'
                           'while time.monotonic()<deadline:\n'
                           ' try:action=probe.read_text()\n'
                           ' except FileNotFoundError:action=""\n'
                           ' if action=="release":break\n'
                           ' if action=="probe":\n'
                           '  Path('+repr(str(marker))+').write_text("SURVIVED");break\n'
                           ' time.sleep(.01)\n')
                    leader='import subprocess,sys,time;subprocess.Popen([sys.executable,"-c",'+repr(child)+']);'+('sys.exit(0)' if mode=='exited-leader' else 'time.sleep(10)')
                    selector=selectors.DefaultSelector();original=selector.select
                    def select(timeout):
                        if mode=='cancelled' and pidfile.exists():raise KeyboardInterrupt()
                        return original(timeout)
                    try:
                        with patch.object(selector,'select',side_effect=select),patch.object(signing.selectors,'DefaultSelector',return_value=selector):
                            # Conservative exited-leader failure does not establish group cleanup.
                            expected=(self.assertRaises(KeyboardInterrupt) if mode=='cancelled'
                                      else self.assertRaisesRegex(ReleaseError,'^(?:command_timeout|command_cleanup_failed)$' if mode=='exited-leader' else '^command_timeout$'))
                            with expected:
                                signing.command([sys.executable,'-c',leader],timeout=3)
                        self.assertTrue(pidfile.exists())
                        probe.write_text('probe')
                        time.sleep(.8);self.assertFalse(marker.exists())
                    finally:
                        probe.write_text('release')
    def test_command_output_is_bounded_and_failure_diagnostics_do_not_escape(self):
        with self.assertRaisesRegex(ReleaseError,'command_output_too_large'):
            signing.command([sys.executable,'-c',"print('x'*8192)"],max_output=1024)
        with self.assertRaisesRegex(ReleaseError,'command_failed') as error:
            signing.command([sys.executable,'-c',"import sys; print('PRIVATE'); sys.exit(7)"])
        self.assertNotIn('PRIVATE',str(error.exception))

    def test_command_timeout_terminates_its_owned_child(self):
        with self.assertRaisesRegex(ReleaseError,'command_timeout'):
            signing.command([sys.executable,'-c','import time;time.sleep(5)'],timeout=0.05)
