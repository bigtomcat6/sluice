import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import call,patch
from scripts.release import build_macos,regression
from scripts.release.contract import ReleaseError
from scripts.release.regression import Evidence,_work_lock,clean_commit,darwin_device_width_supported

TOOLS=['go','rust','cargo','bun_root','bun_gui']
FAKE_GH='''#!/usr/bin/python3
import json
import os
from pathlib import Path
import sys
import time

config=json.loads(Path(os.environ['FAKE_GH_CONFIG']).read_text())
arguments=sys.argv[1:]
stdin=sys.stdin.read() if '--input' in arguments else ''
with Path(os.environ['FAKE_GH_TRACE']).open('a') as trace:
    trace.write(json.dumps({'args':arguments,'input':stdin})+'\\n')

def consume(key):
    entry=config.get(key)
    if not isinstance(entry,dict) or not entry.get('failures'):return
    entry['failures']-=1
    Path(os.environ['FAKE_GH_CONFIG']).write_text(json.dumps(config))
    if entry.get('sleep'):time.sleep(entry['sleep'])
    raise SystemExit(1)

if arguments[:2]==['api','user']:
    consume('identity')
    print(config.get('login','bigtomcat6'))
elif arguments[:2]==['api','--method']:
    consume('status_'+json.loads(stdin or '{}').get('state',''))
else:
    raise SystemExit(2)
'''


def legacy_key(tools,repo,args,cwd,env,context):
    """The committed single-command receipt identity used by origin/main."""
    binaries={str(path):'$'+name for name,path in tools.items()}
    command=[binaries.get(str(arg),str(arg)) for arg in args]
    settings={k:env[k] for k in ['CGO_ENABLED','GOMAXPROCS','GOFLAGS','GOTOOLCHAIN',
              'GOOS','GOARCH','LANG','LC_ALL','TZ'] if k in env}
    value={'context':context,'command':command,
           'cwd':str(cwd.relative_to(repo)),'environment':settings}
    return hashlib.sha256(json.dumps(value,sort_keys=True).encode()).hexdigest()


def write_rust_ffi_artifacts(repo):
    archive=repo/'build/rust-lib/darwin-arm64/libsluice_ffi.a'
    stamp=repo/'internal/decisions/ffi_archive_default_darwin_arm64.h'
    archive.parent.mkdir(parents=True,exist_ok=True)
    stamp.parent.mkdir(parents=True,exist_ok=True)
    archive.write_bytes(b'fixture rust archive\n')
    stamp.write_text('//go:build !sluice_ffi_alloc_counter\n\n'
                     '#define SLUICE_FFI_ARCHIVE_SHA256 "fixture"\n')


class Runner:
    def __init__(self,fail=None,repo=None):
        self.calls=[];self.fail=fail;self.repo=repo

    def __call__(self,args,**kwargs):
        self.calls.append([str(arg) for arg in args])
        if self.fail is not None and self.fail(args):
            if kwargs.get('stdout') is not None:
                kwargs['stdout'].write('error: fixture gate failure\n')
            raise subprocess.CalledProcessError(7,args)
        if self.repo is not None and any('build-ffi' in str(arg) for arg in args):
            write_rust_ffi_artifacts(self.repo)
        if kwargs.get('stdout') is not None:
            kwargs['stdout'].write('fixture gate output\n')
        return subprocess.CompletedProcess(args,0)


def make_evidence(repo,work,tools,sha='a'*40,check=None,force=()):
    return Evidence(repo,work,tools,{'commit':sha},check or (lambda:None),force)


def verify(evidence,tools,selected,runner,env=None):
    with patch.object(build_macos,'_run_logged',side_effect=runner):
        return build_macos.verify_release(
            evidence.repo,tools,evidence.work,
            {'ROUTER_COMMIT':evidence.target_sha,**(env or {})},
            selected=selected,evidence=evidence)


def gate(result,name):
    return next(item for item in result['gates'] if item['name']==name)


class RegressionTests(unittest.TestCase):
    def setUp(self):
        self.temporary=tempfile.TemporaryDirectory()
        self.root=Path(self.temporary.name)
        self.repo=self.root/'repo';self.repo.mkdir()
        self.work=self.root/'work';self.work.mkdir()
        self.tools={name:self.root/name for name in TOOLS}
        write_rust_ffi_artifacts(self.repo)

    def tearDown(self):
        self.temporary.cleanup()

    def test_resume_reuses_completed_gates_and_only_runs_the_missing_ones(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        runner=Runner()
        partial=verify(evidence,self.tools,['gui-types'],runner)
        self.assertEqual(partial['status'],'partial')
        self.assertEqual(len(runner.calls),1)
        complete=verify(evidence,self.tools,None,runner)
        self.assertEqual(complete['status'],'passed')
        self.assertEqual(len(complete['gates']),9)
        self.assertEqual(gate(complete,'rust-ffi')['exit'],0)
        self.assertEqual(gate(complete,'rust-ffi')['log'],'rust-ffi.log')
        self.assertEqual(gate(complete,'gui-types')['source'],'reused')
        self.assertEqual(gate(complete,'gui-types')['log'],'gui-types.log')
        # Eight gates, rust-ffi, and Rust's Go module download.
        self.assertEqual(len(runner.calls),10)
        verify(evidence,self.tools,None,runner)
        self.assertEqual(len(runner.calls),10)

    def test_failed_rust_ffi_then_gui_only_resume_is_not_complete(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        failing=Runner(lambda args:any('build-ffi' in str(arg) for arg in args))
        with self.assertRaisesRegex(ReleaseError,'release_regression_failed'):
            verify(evidence,self.tools,None,failing)
        self.assertFalse((self.work/'rust-ffi.json').exists())
        resume=Runner()
        result=verify(evidence,self.tools,['gui-types','gui-build'],resume)
        self.assertEqual(result['status'],'partial')
        self.assertEqual([item['name'] for item in result['gates']],
                         build_macos.MACOS_REGRESSION_GATES)
        self.assertNotIn('rust-ffi',[item['name'] for item in result['gates']])

    def test_rust_ffi_failure_is_first_class_and_cannot_pass(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        runner=Runner(lambda args:any('build-ffi' in str(arg) for arg in args))
        stdout=io.StringIO()
        with contextlib.redirect_stdout(stdout),self.assertRaisesRegex(ReleaseError,'release_regression_failed'):
            verify(evidence,self.tools,None,runner)
        summary=next(line for line in stdout.getvalue().splitlines()
                     if line.startswith('release_regression_summary '))
        record=json.loads(summary.split(' ',1)[1])
        self.assertEqual(record['status'],'failed')
        self.assertEqual(gate(record,'rust-ffi')['exit'],7)
        self.assertIn('rust-ffi',[item['name'] for item in record['gates']])
        self.assertFalse((self.work/'rust-ffi.json').exists())
        self.assertFalse((self.work/'verification.json').exists())
        self.assertIn('fixture gate failure',(self.work/'rust-ffi.log').read_text())

    def test_non_go_selection_reports_partial_without_claiming_rust_ffi(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        result=verify(evidence,self.tools,['gui-types'],Runner())
        self.assertEqual(result['status'],'partial')
        self.assertEqual([item['name'] for item in result['gates']],['gui-types'])

    def test_legacy_archive_gate_list_stays_separate_from_execution(self):
        env={**os.environ,'GIT_CONFIG_NOSYSTEM':'1','GIT_CONFIG_GLOBAL':os.devnull}
        def git(*args):
            return subprocess.run(['git',*args],cwd=self.repo,env=env,check=True,
                                  stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        shutil.rmtree(self.repo/'build')
        shutil.rmtree(self.repo/'internal')
        git('init');(self.repo/'test.txt').write_text('baseline');git('add','test.txt')
        git('-c','user.name=Fixture','-c','user.email=fixture@example.invalid',
            'commit','-m','fixture')
        commit=clean_commit(self.repo);self.assertEqual(len(commit),40)
        (self.repo/'extra_test.py').write_text('changed')
        with self.assertRaisesRegex(ReleaseError,'checkout_dirty'):clean_commit(self.repo)
        (self.repo/'extra_test.py').unlink();(self.repo/'test.txt').write_text('changed')
        with self.assertRaisesRegex(ReleaseError,'checkout_dirty'):clean_commit(self.repo)
        self.assertIn('go-race',build_macos.REGRESSION_GATES)
        self.assertNotIn('go-race',build_macos.MACOS_REGRESSION_GATES)
        self.assertEqual(len(build_macos.MACOS_REGRESSION_GATES),8)

    def test_device_width_guard(self):
        # st_dev within the signed 32-bit range that the fixed-descriptor facts expect
        self.assertTrue(darwin_device_width_supported(0))
        self.assertTrue(darwin_device_width_supported(-1))
        self.assertTrue(darwin_device_width_supported(2**31-1))
        # outside the signed 32-bit range (e.g. CPython 3.12 sign-extended value)
        self.assertFalse(darwin_device_width_supported(2**32))
        self.assertFalse(darwin_device_width_supported(-2**31-1))

    def test_changed_identity_or_log_requires_a_new_run(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        def verify_gui():return verify(evidence,self.tools,['gui-types'],runner)
        runner=Runner()
        verify_gui();self.assertEqual(len(runner.calls),1)
        with (self.work/'gui-types.log').open('a') as stream:stream.write('changed\n')
        verify_gui();self.assertEqual(len(runner.calls),2)
        evidence.context={'commit':'b'*40}
        verify_gui();self.assertEqual(len(runner.calls),3)

    def test_failed_forced_rerun_invalidates_the_previous_pass(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        verify(evidence,self.tools,None,Runner())
        self.assertEqual(json.loads((self.work/'verification.json').read_text())['status'],'passed')
        evidence.force={'gui-types'}
        runner=Runner(lambda args:'vue-tsc' in args)
        with self.assertRaisesRegex(ReleaseError,'release_regression_failed'):
            verify(evidence,self.tools,['gui-types'],runner)
        self.assertFalse((self.work/'verification.json').exists())
        self.assertFalse((self.work/'gui-types.json').exists())

    def test_gate_failure_continues_and_only_retries_the_failed_gate(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        runner=Runner(lambda args:'vue-tsc' in args)
        with self.assertRaisesRegex(ReleaseError,'release_regression_failed'):
            verify(evidence,self.tools,['gui-types','gui-build','release-python'],runner)
        self.assertEqual(len(runner.calls),3)
        self.assertFalse((self.work/'gui-types.json').exists())
        self.assertTrue((self.work/'gui-build.json').exists())
        self.assertTrue((self.work/'release-python.json').exists())
        self.assertFalse((self.work/'verification.json').exists())

        retry=Runner()
        result=verify(evidence,self.tools,['gui-types','gui-build','release-python'],retry)
        self.assertEqual(result['status'],'partial')
        self.assertEqual(len(retry.calls),1)
        self.assertIn('vue-tsc',retry.calls[0])
        self.assertEqual(gate(result,'gui-types')['source'],'executed')
        self.assertEqual(gate(result,'gui-build')['source'],'reused')
        self.assertEqual(gate(result,'release-python')['source'],'reused')

    def test_source_change_during_a_gate_never_creates_a_receipt(self):
        state={'count':0}
        def check():
            state['count']+=1
            if state['count']>=2:raise ReleaseError('regression_source_changed')
        evidence=make_evidence(self.repo,self.work,self.tools,check=check)
        with self.assertRaisesRegex(ReleaseError,'regression_source_changed'):
            verify(evidence,self.tools,['gui-types'],Runner())
        self.assertFalse((self.work/'gui-types.json').exists())
        self.assertFalse((self.work/'verification.json').exists())

    def test_interrupt_terminates_only_this_process_group_and_releases_the_lock(self):
        class Interrupted:
            pid=43210
            def wait(self,timeout=None):raise KeyboardInterrupt
            def poll(self):return None
        with patch.object(build_macos.subprocess,'Popen',return_value=Interrupted()), \
             patch.object(build_macos.os,'killpg') as killpg:
            with self.assertRaises(KeyboardInterrupt):
                build_macos._run_logged(['fixture'],stdout=io.StringIO())
            self.assertEqual(killpg.call_args_list,
                             [call(43210,signal.SIGTERM),call(43210,signal.SIGKILL)])

        with _work_lock(self.work):pass
        with self.assertRaisesRegex(ReleaseError,'regression_already_running'):
            with _work_lock(self.work):
                with _work_lock(self.work):pass
        with self.assertRaises(KeyboardInterrupt):
            with _work_lock(self.work):raise KeyboardInterrupt
        with _work_lock(self.work):pass

        evidence=make_evidence(self.repo,self.work,self.tools)
        def interrupted(*args,**kwargs):raise KeyboardInterrupt
        with self.assertRaises(KeyboardInterrupt):
            verify(evidence,self.tools,['gui-types'],interrupted)
        self.assertFalse((self.work/'gui-types.json').exists())
        self.assertFalse((self.work/'verification.json').exists())

    def test_interrupt_also_kills_a_same_group_descendant_that_ignores_term(self):
        import sys
        leader=(
            'import subprocess,sys,time\n'
            'child=subprocess.Popen([sys.executable,"-c",'
            '"import signal,time;signal.signal(signal.SIGTERM,signal.SIG_IGN);'
            'print(\\"ready\\",flush=True);time.sleep(60)"],'
            'stdout=subprocess.PIPE,text=True)\n'
            'assert child.stdout.readline().strip()=="ready"\n'
            'print(child.pid,flush=True)\n'
            'time.sleep(60)\n')
        process=subprocess.Popen([sys.executable,'-c',leader],stdout=subprocess.PIPE,
                                 text=True,start_new_session=True)
        grandchild=None
        try:
            grandchild=int(process.stdout.readline())
            build_macos._terminate(process)
            deadline=time.monotonic()+5
            while time.monotonic()<deadline:
                state=subprocess.run(['ps','-o','stat=','-p',str(grandchild)],
                                     capture_output=True,text=True).stdout.strip()
                if not state or state.startswith('Z'):break
                time.sleep(0.02)
            # A zombie is already terminated; a sleeping process would survive.
            self.assertTrue(not state or state.startswith('Z'),state)
        finally:
            if process.poll() is None:
                try:os.killpg(process.pid,signal.SIGKILL)
                except ProcessLookupError:pass
                process.wait()
            process.stdout.close()
            if grandchild is not None:
                try:os.kill(grandchild,signal.SIGKILL)
                except ProcessLookupError:pass

    def test_origin_main_single_command_receipt_still_matches_the_nested_plan(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        cwd=self.repo/'apps/gui';cwd.mkdir(parents=True)
        command=[str(self.tools['bun_gui']),'x','vue-tsc','--noEmit']
        context={'commit':'a'*40};env={'CGO_ENABLED':'1'}
        legacy=legacy_key(self.tools,self.repo,command,cwd,env,context)
        self.assertEqual(evidence.key([command],cwd,env),legacy)
        log=self.work/'gui-types.log';log.write_text('fixture gate output\n')
        (self.work/'gui-types.json').write_text(json.dumps({
            'exit':0,'context':context,'key':legacy,
            'log_sha256':build_macos.sha256(log)}))
        self.assertTrue(evidence.reuse('gui-types',[command],cwd,env))

    def test_tool_directory_move_preserves_single_and_multi_command_receipts(self):
        first={name:self.root/'first'/name for name in TOOLS}
        moved={name:self.root/'second'/name for name in TOOLS}
        original=make_evidence(self.repo,self.work,first)
        gui=self.repo/'apps/gui';gui.mkdir(parents=True)
        env={'CGO_ENABLED':'1'}
        recorded={
            'gui-types':(gui,[[str(first['bun_gui']),'x','vue-tsc','--noEmit']]),
            'rust-tests':(self.repo,[[str(first['go']),'mod','download'],
                                     [str(first['cargo']),'test','--locked','--manifest-path',
                                      'apps/gui/src-tauri/Cargo.toml','--','--test-threads=1']]),
        }
        for name,(cwd,commands) in recorded.items():
            (self.work/(name+'.log')).write_text('fixture gate output\n')
            original.record(name,commands,cwd,env)
        migrated=make_evidence(self.repo,self.work,moved)
        reused={
            'gui-types':(gui,[[str(moved['bun_gui']),'x','vue-tsc','--noEmit']]),
            'rust-tests':(self.repo,[[str(moved['go']),'mod','download'],
                                     [str(moved['cargo']),'test','--locked','--manifest-path',
                                      'apps/gui/src-tauri/Cargo.toml','--','--test-threads=1']]),
        }
        for name,(cwd,commands) in reused.items():
            self.assertTrue(migrated.reuse(name,commands,cwd,env),name)
        runner=Runner()
        result=verify(migrated,moved,['gui-types','rust-tests'],runner,env=env)
        self.assertEqual(runner.calls,[])
        self.assertEqual({gate(result,'gui-types')['source'],
                          gate(result,'rust-tests')['source']},{'reused'})

    def test_clean_worktree_linked_gate_resume_rebuilds_rust_ffi(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        verify(evidence,self.tools,None,Runner())
        (self.work/'go-fast.json').unlink()
        (self.work/'go-fast.log').unlink()
        clean=self.root/'clean';clean.mkdir()
        clean_evidence=make_evidence(clean,self.work,self.tools)
        runner=Runner(repo=clean)
        result=verify(clean_evidence,self.tools,['go-fast'],runner)
        self.assertEqual(result['status'],'passed')
        self.assertEqual(gate(result,'rust-ffi')['source'],'executed')
        self.assertEqual(gate(result,'go-fast')['source'],'executed')
        self.assertTrue(any('build-ffi' in arg for call in runner.calls for arg in call))
        self.assertTrue((clean/'build/rust-lib/darwin-arm64/libsluice_ffi.a').exists())
        self.assertTrue((clean/'internal/decisions/ffi_archive_default_darwin_arm64.h').exists())

    def test_changed_cgo_header_invalidates_a_reused_rust_ffi_receipt(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        verify(evidence,self.tools,None,Runner())
        header=self.repo/'internal/decisions/ffi_archive_default_darwin_arm64.h'
        header.write_text(header.read_text()+'\n// changed\n')
        (self.work/'go-fast.json').unlink()
        (self.work/'go-fast.log').unlink()
        runner=Runner()
        result=verify(evidence,self.tools,['go-fast'],runner)
        self.assertEqual(result['status'],'passed')
        self.assertEqual(gate(result,'rust-ffi')['source'],'executed')
        self.assertTrue(any('build-ffi' in arg for call in runner.calls for arg in call))

    def test_clean_worktree_gui_resume_cannot_reuse_a_rust_ffi_receipt_without_artifacts(self):
        evidence=make_evidence(self.repo,self.work,self.tools)
        verify(evidence,self.tools,None,Runner())
        clean=self.root/'clean-gui';clean.mkdir()
        clean_evidence=make_evidence(clean,self.work,self.tools)
        result=verify(clean_evidence,self.tools,['gui-types'],Runner())
        self.assertEqual(result['status'],'partial')
        self.assertNotIn('rust-ffi',[item['name'] for item in result['gates']])
        self.assertEqual([item['name'] for item in result['gates']],
                         build_macos.MACOS_REGRESSION_GATES)

    def test_untracked_or_modified_tests_cannot_reuse_a_clean_commit(self):
        env={**os.environ,'GIT_CONFIG_NOSYSTEM':'1','GIT_CONFIG_GLOBAL':os.devnull}
        def git(*args):
            return subprocess.run(['git',*args],cwd=self.repo,env=env,check=True,
                                  stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        shutil.rmtree(self.repo/'build')
        shutil.rmtree(self.repo/'internal')
        git('init');(self.repo/'test.txt').write_text('baseline');git('add','test.txt')
        git('-c','user.name=Fixture','-c','user.email=fixture@example.invalid',
            'commit','-m','fixture')
        commit=clean_commit(self.repo);self.assertEqual(len(commit),40)
        (self.repo/'extra_test.py').write_text('changed')
        with self.assertRaisesRegex(ReleaseError,'checkout_dirty'):clean_commit(self.repo)
        (self.repo/'extra_test.py').unlink();(self.repo/'test.txt').write_text('changed')
        with self.assertRaisesRegex(ReleaseError,'checkout_dirty'):clean_commit(self.repo)


@unittest.skipUnless(sys.platform=='darwin' and platform.machine()=='arm64'
                     and darwin_device_width_supported(os.stat(os.devnull).st_dev),
                     'the regression entrypoint requires macOS arm64 and a supported Python')
class StatusUploadTests(unittest.TestCase):
    """Entrypoint behavior when gh identity or status writes fail.

    These run the real main() and build_macos.verify_release over a committed
    fixture repository. Only the toolchain probe and gate processes are replaced,
    so the second invocation proves it reused the first invocation's receipts.
    """

    def setUp(self):
        self.temporary=tempfile.TemporaryDirectory()
        self.root=Path(self.temporary.name)
        self.repo=self.root/'repo';self.repo.mkdir()
        self.work=self.root/'work';self.work.mkdir(mode=0o700)
        self.tools={name:self.root/'tools'/name for name in [*TOOLS,'node']}
        for path in self.tools.values():
            path.parent.mkdir(parents=True,exist_ok=True)
            path.write_text('#!/bin/sh\nexit 0\n');path.chmod(0o755)
        (self.repo/'scripts/release').mkdir(parents=True)
        (self.repo/'scripts/release/toolchains.json').write_text('{}')
        write_rust_ffi_artifacts(self.repo)
        self.git('init');self.git('add','.')
        self.git('-c','user.name=Fixture','-c','user.email=fixture@example.invalid',
                 'commit','-m','fixture')
        self.bin=self.root/'bin';self.bin.mkdir()
        self.gh=self.bin/'gh';self.gh.write_text(FAKE_GH);self.gh.chmod(0o755)
        self.config=self.root/'gh.json';self.trace=self.root/'gh-trace.jsonl'
        self.configure()
        self.runner=Runner(repo=self.repo)

    def tearDown(self):
        self.temporary.cleanup()

    def git(self,*args):
        return subprocess.run(['git',*args],cwd=self.repo,check=True,
                              stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,
                              env={**os.environ,'GIT_CONFIG_NOSYSTEM':'1',
                                   'GIT_CONFIG_GLOBAL':os.devnull})

    def configure(self,**state):
        self.config.write_text(json.dumps({'login':'bigtomcat6',**state}))

    def events(self):
        if not self.trace.exists():return []
        return [json.loads(line) for line in self.trace.read_text().splitlines()]

    def status_payloads(self):
        return [json.loads(event['input']) for event in self.events()
                if event['args'][:2]==['api','--method']]

    def invoke_main(self):
        output=io.StringIO();error=None
        argv=['regression','--repo',str(self.repo),'--work',str(self.work),'--record-status']
        environment={'PATH':str(self.bin)+os.pathsep+os.environ.get('PATH',''),
                     'FAKE_GH_CONFIG':str(self.config),'FAKE_GH_TRACE':str(self.trace)}
        with patch.object(regression,'_terminate_on_signals'), \
             patch.object(build_macos,'ensure_toolchains',return_value=self.tools), \
             patch.object(build_macos,'_run_logged',side_effect=self.runner), \
             patch.dict(os.environ,environment),patch.object(sys,'argv',argv), \
             contextlib.redirect_stdout(output):
            try:regression.main()
            except BaseException as caught:error=caught
        return output.getvalue(),error

    def retry_timing(self):
        return patch.multiple(regression,GH_RETRY_TIMEOUT_SECONDS=1,
                              GH_RETRY_BACKOFF_SECONDS=(0,0))

    def test_transient_success_upload_is_retried(self):
        self.configure(status_success={'failures':1,'sleep':3})
        with self.retry_timing():
            output,error=self.invoke_main()
        self.assertIsNone(error)
        self.assertEqual([payload['state'] for payload in self.status_payloads()],
                         ['pending','success','success'])
        self.assertIn('"status": "passed"',output)
        self.assertTrue((self.work/'verification.json').exists())

    def test_persistent_success_upload_never_writes_failure_and_rerun_records_success(self):
        self.configure(status_success={'failures':99})
        with self.retry_timing():
            output,error=self.invoke_main()
        self.assertIsInstance(error,SystemExit)
        self.assertEqual(error.code,1)
        self.assertIn('regression_status_record_failed',output)
        payloads=self.status_payloads()
        self.assertEqual([payload['state'] for payload in payloads],
                         ['pending','success','success','success'])
        self.assertTrue([call for call in self.runner.calls if 'install' not in call])
        self.assertTrue((self.work/'verification.json').exists())

        self.runner.calls.clear();self.configure()
        with self.retry_timing():
            output,error=self.invoke_main()
        self.assertIsNone(error)
        self.assertEqual([call for call in self.runner.calls if 'install' not in call],[])
        payloads=self.status_payloads()
        self.assertNotIn('failure',[payload['state'] for payload in payloads])
        self.assertEqual([payload['state'] for payload in payloads[-2:]],['pending','success'])
        result=json.loads([line for line in output.splitlines()
                           if line.startswith('{"status"')][-1])
        self.assertEqual(result['status'],'passed')
        self.assertTrue(all(item['source']=='reused' for item in result['gates']))

    def test_regression_failure_records_failure_status(self):
        self.runner=Runner(lambda args:'vue-tsc' in args,repo=self.repo)
        with self.retry_timing():
            output,error=self.invoke_main()
        self.assertIsInstance(error,ReleaseError)
        self.assertEqual(error.code,'release_regression_failed')
        self.assertEqual([payload['state'] for payload in self.status_payloads()],
                         ['pending','failure'])

    def test_identity_timeout_is_retried_before_recording(self):
        self.configure(identity={'failures':1,'sleep':3})
        with self.retry_timing():
            output,error=self.invoke_main()
        self.assertIsNone(error)
        identity=[event for event in self.events() if event['args'][:2]==['api','user']]
        self.assertEqual(len(identity),2)
        self.assertEqual([payload['state'] for payload in self.status_payloads()],
                         ['pending','success'])

    def test_regression_interruption_records_failure_status(self):
        def interrupt(args,**kwargs):
            if 'install' in args:return subprocess.CompletedProcess(args,0)
            raise KeyboardInterrupt
        self.runner=interrupt
        with self.retry_timing():
            output,error=self.invoke_main()
        self.assertIsInstance(error,KeyboardInterrupt)
        self.assertEqual([payload['state'] for payload in self.status_payloads()],
                         ['pending','failure'])


if __name__=='__main__':unittest.main()
