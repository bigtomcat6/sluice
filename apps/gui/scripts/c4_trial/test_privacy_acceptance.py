"""Synthetic adapter tests, not native acceptance."""
import importlib.util
from pathlib import Path
import unittest
import sys
sys.path.insert(0,str(Path(__file__).resolve().parents[4]))


class PrivacyAcceptanceTests(unittest.TestCase):
    def api(self):
        path = Path(__file__).with_name('privacy_acceptance.py')
        self.assertTrue(path.is_file(), 'adapter_missing')
        spec = importlib.util.spec_from_file_location('privacy_acceptance', path)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        return module

    def test_script_assumptions_cannot_create_native_pass(self):
        api = self.api()
        for payload in ({}, {'saved': True}, {'authority': 'python', 'complete': True}):
            with self.assertRaises(api.InvalidProbe):
                api.validate_probe(payload, 'a' * 32)

    def test_nonce_complete_closed_payload_and_cleanup_required(self):
        api = self.api()
        from scripts.privacy_trial import native
        manifest={'nonce':'a'*32,**{k:'a'*64 for k in ('source_sha256','host_sha256','gui_sha256','artifact_sha256')}}
        payload = {**manifest,'authority': 'mounted_vue_rust_debug', 'document':1,
                   'steps': list(api.STEPS),'rust':{k:1 for k in native.REQUIRED_RUST}, 'complete': True}
        self.assertTrue(api.validate_probe(payload, 'a' * 32,manifest), 'valid_probe')
        for change in ({'nonce': 'b' * 32}, {'original': 'sensitive'}, {'complete': False}):
            bad = dict(payload, **change)
            with self.assertRaises(api.InvalidProbe):
                api.validate_probe(bad, 'a' * 32,manifest)
        payload['steps']=payload['steps'][:-1]
        with self.assertRaises(api.InvalidProbe):
            api.validate_probe(payload, 'a' * 32,manifest)

    def test_adapter_uses_owned_process_and_finally_cleanup(self):
        api = self.api()
        events = []
        class FakeAdapter:
            def start(self): events.append('start')
            def receive(self): raise api.InvalidProbe()
            def close(self): events.append('close'); return True
        with self.assertRaises(api.InvalidProbe):
            api.exercise(FakeAdapter(), 'a' * 32)
        self.assertTrue(events == ['start', 'close'], 'cleanup_missing')

    def test_concrete_native_adapter_is_dormant_and_requires_owned_root(self):
        import sys
        sys.path.insert(0,str(Path(__file__).resolve().parents[4]))
        from scripts.privacy_trial import native
        self.assertTrue(callable(native.native_mode),'native_adapter_missing')
        with self.assertRaises(native.Unsafe):
            native.NativeAdapter(None,{},None)

    def test_native_receipt_requires_mounted_vue_and_joined_rust_current_run(self):
        import sys
        sys.path.insert(0,str(Path(__file__).resolve().parents[4]))
        from scripts.privacy_trial import native
        m={'nonce':'a'*32,**{k:'a'*64 for k in ('source_sha256','host_sha256','gui_sha256','artifact_sha256')}}
        receipt={**m,'authority':'mounted_vue_rust_debug','document':1,'steps':list(native.STEPS),'rust':{k:1 for k in native.REQUIRED_RUST},'complete':True}
        self.assertTrue(native.validate_receipt(receipt,m) is receipt,'native_valid')
        for change in ({'nonce':'b'*32},{'document':2},{'steps':list(native.STEPS[1:])},{'rust':{}},{'original':True},{'complete':False},{'authority':'python'}):
            with self.assertRaises(native.Unsafe):native.validate_receipt(dict(receipt,**change),m)
        for key in native.REQUIRED_RUST:
            facts=dict(receipt['rust']);del facts[key]
            with self.assertRaises(native.Unsafe):native.validate_receipt(dict(receipt,rust=facts),m)

    def test_native_build_supervisor_cleans_owned_children_on_success_and_failure(self):
        import os,sys,tempfile
        from scripts.privacy_trial import native,trial
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            with trial.claim(parent/'unit-native',parent=parent) as owned:
                adapter=native.NativeAdapter(owned,{},parent/'source')
                for code in (0,1):
                    command=(sys.executable,'-B','-c',f'import sys;sys.exit({code})')
                    if code:
                        with self.assertRaises(native.Unsafe):adapter._build(command,parent,owned.environment())
                    else:adapter._build(command,parent,owned.environment())
                self.assertTrue(not list(owned.root.iterdir()),'build_output_leaked')

    def test_concrete_builder_with_fake_compilers_uses_private_locked_cache_and_fixed_host(self):
        import os,json,tempfile,tomllib
        from unittest.mock import patch
        from scripts.privacy_trial import native,trial
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            source=parent/'source';source.mkdir(mode=0o700)
            for name in ('state','state/privacy','state/privacy/model-cache'):(source/name).mkdir(mode=0o700)
            artifact=source/'state/privacy/model-cache/pf-serve';artifact.write_bytes(b'fixture');artifact.chmod(0o700)
            files=trial.hash_files(source,[str(artifact.relative_to(source))]);receipt={'version':1,**files}
            (source/'artifacts.json').write_text(json.dumps(receipt));(source/'artifacts.json').chmod(0o600)
            tools=parent/'tools';cargo=tools/'rustup/toolchains/stable/bin/cargo';cargo.parent.mkdir(parents=True);cargo.write_bytes(b'fixture');cargo.with_name('rustc').write_bytes(b'fixture')
            registry=tools/'cargo/registry';index=registry/'index/index.crates.io-fixture';(index/'.cache/se/rd').mkdir(parents=True);(index/'.cache/se/rd/serde').write_bytes(b'fixture');index.chmod(0o755)
            (registry/'private-registry').mkdir();(registry/'private-registry/forbidden').write_bytes(b'fixture')
            commands=[]
            with trial.claim(parent/('native-'+'a'*32),parent=parent) as owned:
                for name in ('home','tmp','config','state','cache','go-cache','go-path'):owned.mkdir(name)
                adapter=native.NativeAdapter(owned,{'sha256':'a'*64},source)
                def fake_build(argv,cwd,env):
                    commands.append((tuple(argv),dict(env)))
                    if argv[0]=='go':(owned.root/'bin/native-core').write_bytes(b'fixture')
                    elif argv[1]=='build':
                        target=owned.root/'cargo-target/debug';target.mkdir(parents=True,mode=0o700);(target/'sluice-gui').write_bytes(b'fixture')
                real_import=trial.import_artifacts
                with patch.dict(os.environ,{'RUSTUP_HOME':str(tools/'rustup'),'CARGO_HOME':str(tools/'cargo')}),patch.object(native,'import_artifacts',side_effect=lambda s,o:real_import(s,o,parent=parent)),patch.object(adapter,'_build',side_effect=fake_build):
                    adapter.build()
                self.assertTrue(len(commands)==3 and commands[0][0][1:4]==('test','-c','./internal/app'),'native_fixed_build')
                self.assertTrue(all(e['CARGO_NET_OFFLINE']=='true' and e['HOME']==str(owned.root/'home') for _,e in commands),'native_build_env')
                self.assertTrue(not (owned.root/'cargo-home/registry/private-registry').exists(),'unrelated_cache_copied')
                self.assertTrue((owned.root/'cargo-home/registry/index/index.crates.io-fixture/config.json').stat().st_mode&0o777==0o600,'cache_not_private')
                self.assertTrue(not (owned.root/'container/application/state/control-token').exists(),'builder_started_core')
                self.assertTrue((owned.root/'state/privacy/model-cache/pf-serve').is_file() and (owned.root/'state/privacy/model-cache/pf-serve').read_bytes()==b'fixture','artifact_not_in_separate_staging')
                self.assertTrue(not list((owned.root/'container/application/state').iterdir()),'runtime_state_not_pristine_before_init')
                self.assertTrue(adapter.manifest['host_sha256']==trial.digest(b'fixture'),'host_digest_missing')

    def test_native_abnormal_supervisor_cleanup_does_not_reap_before_group_signal(self):
        import os,sys,tempfile,subprocess
        from unittest.mock import patch
        from scripts.privacy_trial import native,trial
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            with trial.claim(parent/'unit-native',parent=parent) as owned:
                adapter=native.NativeAdapter(owned,{},parent/'source');adapter.manifest={'nonce':'a'*32}
                child=subprocess.Popen((sys.executable,'-B','-c','import time;time.sleep(60)'),stdin=subprocess.PIPE,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,start_new_session=True)
                adapter.process=child
                with patch.object(native.time,'monotonic',side_effect=[0,100]):
                    self.assertFalse(adapter.close(),'abnormal_claimed_joined')
                self.assertTrue(child.returncode is not None and child.returncode<0,'owned_child_not_reaped')

    def test_native_build_group_cleanup_includes_owned_descendant(self):
        import os,sys,tempfile,subprocess,time
        from scripts.privacy_trial import native,trial
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            with trial.claim(parent/'unit-descendant',parent=parent) as owned:
                adapter=native.NativeAdapter(owned,{},parent/'source');path=owned.root/'pid'
                script="import os,subprocess,sys; p=subprocess.Popen([sys.executable,'-B','-c','import time;time.sleep(60)'],stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL); f=os.open(sys.argv[1],os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600);os.write(f,str(p.pid).encode());os.close(f)"
                adapter._build((sys.executable,'-B','-c',script,str(path)),parent,owned.environment())
                pid=int(path.read_text());released=False;end=time.monotonic()+3
                while time.monotonic()<end:
                    status=subprocess.run(('/bin/ps','-o','stat=','-p',str(pid)),stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,timeout=1).stdout.strip()
                    if not status or status.startswith(b'Z'):released=True;break
                    time.sleep(.01)
                self.assertTrue(released,'owned_descendant_live')


    def test_failed_stage_diagnostic_wakes_receiver_without_acceptance(self):
        import tempfile,os
        from scripts.privacy_trial import native,trial
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            with trial.claim(parent/('native-'+'a'*32),parent=parent) as owned:
                owned.write('native-diagnostic-preview-failed.json',{'authority':'diagnostic_only','stage':'preview','status':'failed'})
                adapter=native.NativeAdapter(owned,{'sha256':'b'*64},parent/'source')
                with self.assertRaises(trial.Unsafe) as failure:adapter.receive()
                self.assertTrue(str(failure.exception)=='native_probe_stage_failed','diagnostic_did_not_wake_receiver')
                self.assertTrue(not (owned.root/'native-probe.json').exists(),'diagnostic_fabricated_acceptance')

    def test_terminal_marker_race_rechecks_authoritative_receipt(self):
        import tempfile,os
        from unittest.mock import patch
        from scripts.privacy_trial import native,trial
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            with trial.claim(parent/('native-'+'a'*32),parent=parent) as owned:
                context={'nonce':'a'*32,**{k:'b'*64 for k in ('source_sha256','host_sha256','gui_sha256','artifact_sha256')}}
                receipt={'authority':'mounted_vue_rust_debug','document':1,'steps':list(native.STEPS),'rust':{k:1 for k in native.REQUIRED_RUST},'complete':True,**context}
                adapter=native.NativeAdapter(owned,{'sha256':'b'*64},parent/'source');adapter.manifest=context
                completed=native.completed
                def boundary(root,name):
                    result=completed(root,name)
                    if name=='native-probe-complete' and not result:
                        owned.write('native-probe.json',receipt)
                        (owned.root/'native-probe-complete').touch(mode=0o600)
                        (owned.root/'native-supervisor-joined-complete').touch(mode=0o600)
                    return result
                with patch.object(native,'completed',side_effect=boundary):
                    try:result=adapter.receive()
                    except trial.Unsafe:result=None
                self.assertTrue(result is not None and result['complete'] is True,'valid_receipt_lost_at_terminal_boundary')

    def test_aggregator_failure_retains_only_closed_code_and_cleanup_result(self):
        import tempfile,os,json
        from unittest.mock import patch
        from scripts.privacy_trial import native,trial
        for code in ('native_receipt_invalid','SYNTHETIC_PRIVATE_SENTINEL'):
            with tempfile.TemporaryDirectory() as directory:
                parent=Path(directory).resolve();os.chmod(parent,0o700)
                with trial.claim(parent/('native-'+'a'*32),parent=parent) as owned:
                    class Adapter:
                        close_failure=None
                        manifest={'nonce':'a'*32}
                        def __init__(self,*args):pass
                        def start(self):pass
                        def receive(self):raise trial.Unsafe(code)
                        def close(self):return True
                    with patch.object(native,'NativeAdapter',Adapter),self.assertRaises(trial.Unsafe):
                        native.native_mode(owned,{'sha256':'b'*64},parent/'source')
                    diagnostic=owned.root/'native-python-outcome.json'
                    self.assertTrue(diagnostic.is_file(),'fixed_aggregator_failure_missing')
                    raw=diagnostic.read_text();value=json.loads(raw)
                    self.assertTrue(value['phase']=='receive' and value['cleanup_verified'] is True,'aggregator_phase_or_cleanup_lost')
                    self.assertTrue(value['failure_code']==('native_receipt_invalid' if code=='native_receipt_invalid' else 'unsafe_other'),'unclosed_failure_code')
                    self.assertTrue('SYNTHETIC_PRIVATE_SENTINEL' not in raw and not value['receive_passed'],'private_or_false_receive_proof')

    def test_close_joins_owned_writer_and_checks_receipt_nonce(self):
        import tempfile,os,sys,subprocess
        from scripts.privacy_trial import native,trial
        for valid in (True,False):
            with tempfile.TemporaryDirectory() as directory:
                parent=Path(directory).resolve();os.chmod(parent,0o700)
                with trial.claim(parent/('native-'+'a'*32),parent=parent) as owned:
                    adapter=native.NativeAdapter(owned,{},parent/'source');adapter.manifest={'nonce':'a'*32}
                    script="import os,sys,json,threading;sys.stdin.buffer.read(1);raw=json.dumps({'nonce':sys.argv[2],'joined':True}).encode();fd=os.open(sys.argv[1]+'/native-supervisor-joined.json',os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600);os.write(fd,raw);os.fsync(fd);os.close(fd);fd=os.open(sys.argv[1]+'/native-supervisor-joined-complete',os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600);os.close(fd);threading.Event().wait()"
                    child=subprocess.Popen((sys.executable,'-B','-c',script,str(owned.root),('a' if valid else 'b')*32),stdin=subprocess.PIPE,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,start_new_session=True)
                    adapter.process=child
                    self.assertTrue(adapter.close() is valid,'cleanup_nonce_authority')
                    self.assertTrue(child.returncode is not None,'owned_writer_not_reaped')
                    if not valid:self.assertTrue(adapter.close_failure=='native_join_receipt_invalid','cleanup_failure_code_missing')

    def test_valid_probe_cannot_override_unverified_cleanup(self):
        import tempfile,os,json
        from unittest.mock import patch
        from scripts.privacy_trial import native,trial
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            with trial.claim(parent/('native-'+'a'*32),parent=parent) as owned:
                class Adapter:
                    close_failure='native_join_marker_missing'
                    manifest={'nonce':'a'*32}
                    def __init__(self,*args):pass
                    def start(self):pass
                    def receive(self):return {'complete':True}
                    def close(self):return False
                with patch.object(native,'NativeAdapter',Adapter),self.assertRaises(trial.Unsafe):native.native_mode(owned,{'sha256':'b'*64},parent/'source')
                value=json.loads((owned.root/'native-python-outcome.json').read_text())
                self.assertTrue(value['receive_passed'] and not value['cleanup_verified'] and value['cleanup_code']=='native_join_marker_missing','receipt_overrode_cleanup')

    @unittest.skipUnless(sys.platform=='darwin','Darwin zombie-only process-group behavior')
    def test_actual_unreaped_zombie_group_closes_without_permission_failure(self):
        import tempfile,os,subprocess,time
        from scripts.privacy_trial import native,trial
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            with trial.claim(parent/('native-'+'a'*32),parent=parent) as owned:
                adapter=native.NativeAdapter(owned,{},parent/'source');adapter.manifest={'nonce':'a'*32}
                owned.write('native-supervisor-joined.json',{'nonce':'a'*32,'joined':True});(owned.root/'native-supervisor-joined-complete').touch(mode=0o600)
                child=subprocess.Popen((sys.executable,'-B','-c','pass'),stdin=subprocess.PIPE,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,start_new_session=True)
                adapter.process=child
                try:
                    deadline=time.monotonic()+3;zombie=False
                    while time.monotonic()<deadline:
                        state=subprocess.run(('/bin/ps','-o','stat=','-p',str(child.pid)),stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,timeout=1).stdout.strip()
                        if state.startswith(b'Z'):zombie=True;break
                        time.sleep(.01)
                    self.assertTrue(zombie and child.returncode is None,'owned_leader_not_unreaped_zombie')
                    try:clean=adapter.close()
                    except PermissionError:clean=False
                    self.assertTrue(clean,'zombie_only_group_failed_after_verified_join')
                    self.assertTrue(child.returncode==0,'owned_zombie_not_reaped')
                finally:
                    child.wait(timeout=3)

    def test_zombie_group_inventory_rejects_unknown_live_foreign_and_malformed(self):
        import os
        from scripts.privacy_trial import native
        uid=os.getuid();leader=123
        self.assertTrue(native.zombie_only_group(f'123 123 {uid} Z\n124 123 {uid} Zs+\n'.encode(),leader,uid),'owned_zombie_inventory_rejected')
        bad=[b'',f'124 123 {uid} Z\n'.encode(),f'123 123 {uid} S\n'.encode(),f'123 123 {uid+1} Z\n'.encode(),f'123 124 {uid} Z\n'.encode(),f'123 123 {uid} Z\n123 123 {uid} Z\n'.encode(),b'pid pgid uid stat\n',f'123 123 {uid} Z?\n'.encode(),b'\xff',b'9'*65537]
        for raw in bad:self.assertFalse(native.zombie_only_group(raw,leader,uid),'unsafe_group_inventory_accepted')

    @unittest.skipUnless(sys.platform=='darwin','Darwin EPERM fallback')
    def test_eperm_unknown_group_inventory_does_not_reap_or_signal_again(self):
        import os,errno,subprocess
        from unittest.mock import patch
        from scripts.privacy_trial import native,trial
        child=subprocess.Popen((sys.executable,'-B','-c','import time;time.sleep(30)'),stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,start_new_session=True)
        try:
            for raw in (b'',f'{child.pid} {child.pid} {os.getuid()} S\n'.encode(),f'{child.pid} {child.pid} {os.getuid()+1} Z\n'.encode()):
                with patch.object(native.os,'killpg',side_effect=PermissionError(errno.EPERM,'not retained')),patch.object(native,'native_group_inventory',return_value=raw),self.assertRaises(trial.Unsafe):native.signal_native_group(child)
                self.assertTrue(child.returncode is None,'unproven_group_leader_reaped')
            with patch.object(native.os,'killpg',side_effect=PermissionError(errno.EPERM,'not retained')),patch.object(native,'native_group_inventory',side_effect=trial.Unsafe('native_group_inventory_unavailable')),self.assertRaises(trial.Unsafe):native.signal_native_group(child)
            self.assertTrue(child.returncode is None,'unknown_inventory_reaped_leader')
        finally:
            os.killpg(child.pid,9);child.wait(timeout=3)

    @unittest.skipUnless(sys.platform=='darwin','Darwin owned process-group fixture')
    def test_live_descendant_group_is_still_signaled_before_leader_reap(self):
        import os,subprocess,time,select
        from scripts.privacy_trial import native
        script="import subprocess,sys;subprocess.Popen([sys.executable,'-B','-c',\"import sys,time;sys.stdout.write('x');sys.stdout.flush();time.sleep(30)\"],stdin=subprocess.DEVNULL,stdout=sys.stdout,stderr=subprocess.DEVNULL)"
        child=subprocess.Popen((sys.executable,'-B','-c',script),stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,start_new_session=True)
        try:
            self.assertTrue(bool(select.select([child.stdout],[],[],3)[0]),'owned_descendant_not_started');self.assertTrue(os.read(child.stdout.fileno(),1)==b'x','owned_pipe_marker_missing')
            deadline=time.monotonic()+3;zombie=False
            while time.monotonic()<deadline:
                state=subprocess.run(('/bin/ps','-o','stat=','-p',str(child.pid)),stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,timeout=1).stdout.strip()
                if state.startswith(b'Z'):zombie=True;break
                time.sleep(.01)
            self.assertTrue(zombie and child.returncode is None,'leader_not_pinned')
            native.signal_native_group(child)
            self.assertTrue(bool(select.select([child.stdout],[],[],1)[0]) and os.read(child.stdout.fileno(),1)==b'','live_owned_descendant_not_terminated')
            self.assertTrue(child.returncode is None,'signal_helper_reaped_before_final_wait')
        finally:
            if child.returncode is None:
                try:native.signal_native_group(child)
                finally:child.wait(timeout=3)
            child.stdout.close()


if __name__ == '__main__':
    unittest.main()
