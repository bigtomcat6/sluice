"""Pure safety boundaries; these tests never launch an App or product process."""
import json
import errno
import os
from pathlib import Path
import signal
import stat
import struct
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
from scripts.release import live_core_upgrade as live
from scripts.release.tests.fixed_descriptor_fakes import FixedFixture


class InitialSafetyTests(unittest.TestCase):
    def test_duplicate_directive_is_refused(self):
        with self.assertRaises(live.FixtureError):
            live.decode(b'{"entry":"paths_only","entry":"quit"}', {'entry'})

    def test_extra_directive_is_refused(self):
        with self.assertRaises(live.FixtureError):
            live.decode(b'{"entry":"paths_only","pid":42}', {'entry'})

    def test_unknown_service_is_not_a_policy_denial(self):
        self.assertFalse(live.containment_pass(
            {'bootstrap': [0, 0, 0], 'shm': 0, 'outside': 0, 'inside': 0},
            {'bootstrap': [1100, 1102, 1100], 'shm': 13, 'outside': 13, 'inside': 0}))

    def test_only_the_system_service_may_be_absent_from_the_parent(self):
        passing={'bootstrap': [1100, 1100, 1100], 'shm': 13, 'outside': 13, 'inside': 0}
        self.assertTrue(live.containment_pass({'bootstrap': [0, 1102, 0], 'shm': 0, 'outside': 0, 'inside': 0}, passing))
        for absent in ([1102, 0, 0], [0, 0, 1102], [0, 1100, 0]):
            self.assertFalse(live.containment_pass({'bootstrap': absent, 'shm': 0, 'outside': 0, 'inside': 0}, passing))
        # Reachable parent still demands denial, and an absent service must stay unreachable.
        self.assertFalse(live.containment_pass({'bootstrap': [0, 0, 0], 'shm': 0, 'outside': 0, 'inside': 0},
            dict(passing, bootstrap=[1100, 1102, 1100])))
        self.assertTrue(live.containment_pass({'bootstrap': [0, 1102, 0], 'shm': 0, 'outside': 0, 'inside': 0},
            dict(passing, bootstrap=[1100, 1102, 1100])))
        self.assertFalse(live.containment_pass({'bootstrap': [0, 1102, 0], 'shm': 0, 'outside': 0, 'inside': 0},
            dict(passing, bootstrap=[1100, 0, 1100])))

    def test_seatbelt_endpoints_are_localhost_ports(self):
        self.assertEqual(live.sandbox_defines({'writable_root': '/r', 'synthetic_shm': '/s',
            'data_endpoint': '127.0.0.1:1', 'control_endpoint': '127.0.0.1:2', 'fake_endpoint': '127.0.0.1:3'}),
            ['-D', 'WRITABLE_ROOT=/r', '-D', 'SYNTHETIC_SHM=/s', '-D', 'DATA_ENDPOINT=localhost:1',
             '-D', 'CONTROL_ENDPOINT=localhost:2', '-D', 'FAKE_ENDPOINT=localhost:3'])

    def test_started_without_original_identity_is_preserved(self):
        self.assertEqual(live.cleanup_decision({'started': True}, None, None), 'preserve')

    def test_reused_pid_is_never_signalled(self):
        original = {'pid': 42, 'birth': [10, 20]}
        current = {'pid': 42, 'birth': [11, 20]}
        self.assertEqual(live.cleanup_decision({'started': True}, original, current), 'preserve')

    def test_channel_loss_does_not_fabricate_gui_exit(self):
        observation = live.Notifications('a'*32, 'b'*32, 'c'*64)
        observation.eof()
        self.assertFalse(observation.exited)


def child(pid=42, birth=(10, 20)):
    return {'pid': pid, 'birth': list(birth), 'uid': os.getuid(), 'ppid': os.getpid(),
            'pgid': pid, 'executable': '/fixed/helper', 'raw_sha256': 'a'*64,
            'zombie': False, 'complete': True}


class Observer:
    def __init__(self):
        self.rows = {os.getpid(): child(os.getpid()), 42: child(), 43: child(43)}

    def observe(self, pid):
        return self.rows.get(pid)


class Handle:
    def __init__(self, pid=42, alive=False, fails=False, status=0):
        self.pid, self.alive, self.fails = pid, alive, fails
        self.signals = []
        self.waited = False
        self.status = status

    def wait(self, timeout):
        self.waited = True
        if self.fails:
            raise OSError('join_failure')
        if self.alive:
            raise subprocess.TimeoutExpired('fixed_helper', timeout)
        return self.status

    def send_signal(self, sig):
        self.signals.append(sig)
        self.alive = False


class SyntheticTransportBoundary:
    """Plain anonymous test file; never a Mach lookup or POSIX shm operation."""
    def __init__(self): self.file=tempfile.TemporaryFile()
    def bootstrap(self): return [0,0,0]
    def shm_open(self,name,create): return os.dup(self.file.fileno())
    def shm_unlink(self,name): pass


class GuardianTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name).resolve()
        self.root = live.OwnedRoot(self.base/'owned', 'b'*32)
        self.addCleanup(self.close_handles)
        self.observer = Observer()
        self.guardian = live.Guardian(self.root, self.observer)
        self.fixed = FixedFixture(self.guardian)

    def close_handles(self):
        self.fixed.close()
        if not self.root.deleted:
            for fd in self.root.directories.values():
                os.close(fd)

    def prearm(self, pid=42, **kw):
        role=kw.pop('role','owned_helper')
        launch_only=kw.pop('launch_only',False)
        exec_chain=kw.pop('exec_chain',{'/fixed/helper':'a'*64,'/fixed/gui':'c'*64})
        executable,raw_hash=next(iter(exec_chain.items()))
        # Keep the real origin/intent owner; only process observations are fake.
        descriptor_role='bootstrap_describe' if role=='owned_helper' else role
        _,_,direct=self.fixed.bind({'role':descriptor_role,'executable':executable,
            'raw_sha256':raw_hash,'source_tree_sha256':self.fixed.source_sha256,
            'binding_sha256':self.fixed.binding_sha256,'operation_id':'','revision':0,'ordinal':1})
        launch = self.guardian.prearm(role, {'exec_chain':exec_chain,**direct})
        if launch_only:return launch
        handle = Handle(pid, **kw)
        self.guardian.register_started(launch, handle)
        return launch, handle

    def test_tracking_failure_remains_started_and_never_replays(self):
        launch = self.prearm(launch_only=True,exec_chain={'/fixed/helper':'a'*64})
        self.observer.rows[42] = None
        handle = Handle()
        with self.assertRaisesRegex(live.FixtureError, 'started_untracked'):
            self.guardian.register_started(launch, handle)
        self.assertTrue(launch.started)
        self.assertIs(launch.handle, handle)
        self.assertFalse(handle.waited)
        self.assertFalse(self.guardian.cleanup(remove_root=True)['pass'])
        self.assertTrue(self.root.path.exists())
        self.assertEqual(handle.signals, [])

    def test_pending_intent_and_parent_loss_before_registration_preserve_root(self):
        self.prearm(launch_only=True,exec_chain={'/fixed/helper':'a'*64})
        result = self.guardian.cleanup(remove_root=True)
        self.assertFalse(result['pass'])
        self.assertFalse(result['root_deleted'])

    def test_wrong_creator_edge_refuses_before_wait(self):
        self.observer.rows[42]['ppid'] += 1
        launch = self.prearm(launch_only=True,exec_chain={'/fixed/helper':'a'*64})
        handle = Handle()
        with self.assertRaises(live.FixtureError):
            self.guardian.register_started(launch, handle)
        self.assertFalse(handle.waited)
        self.assertTrue(launch.started)

    def test_one_cleanup_failure_does_not_suppress_other_owned_child(self):
        _, bad = self.prearm(fails=True)
        good_launch, good = self.prearm(43, alive=True)
        result = self.guardian.cleanup(remove_root=True)
        self.assertFalse(result['pass'])
        self.assertTrue(good_launch.resolved)
        self.assertEqual(good.signals, [signal.SIGTERM])
        self.assertEqual(bad.signals, [])
        self.assertTrue(self.root.path.exists())

    def test_reused_generation_never_receives_signal_or_root_deletion(self):
        _, handle = self.prearm(alive=True)
        self.observer.rows[42] = child(birth=(11, 20))
        self.assertFalse(self.guardian.cleanup(remove_root=True)['pass'])
        self.assertFalse(handle.waited)
        self.assertEqual(handle.signals, [])
        self.assertTrue(self.root.path.exists())

    def test_exec_transition_requires_original_birth_and_actual_observation(self):
        launch, _ = self.prearm()
        with self.assertRaises(live.FixtureError):
            self.guardian.observe_exec(launch, '/fixed/gui', 'c'*64)
        self.observer.rows[42] = dict(child(), executable='/fixed/gui', raw_sha256='c'*64)
        self.assertEqual(self.guardian.observe_exec(launch, '/fixed/gui', 'c'*64)['birth'], [10,20])
        self.assertEqual(launch.original['executable'], '/fixed/helper')

    def test_persisted_launch_plan_cannot_be_mutated_to_authorize_a_new_exec(self):
        launch, handle = self.prearm(alive=True)
        launch.plan['exec_chain']['/fixed/foreign'] = 'd'*64
        with self.assertRaisesRegex(live.FixtureError,'launch_intent_changed'):
            self.guardian.observe_exec(launch, '/fixed/foreign','d'*64)
        self.assertFalse(self.guardian.cleanup()['pass'])
        self.assertFalse(handle.waited)
        self.assertEqual(handle.signals,[])

    def test_no_launch_evidence_and_alive_listener_cannot_pass_cleanup(self):
        self.assertFalse(self.guardian.cleanup(remove_root=True)['pass'])
        self.prearm()
        class StuckListener:
            def close(self):
                pass
            def fileno(self):
                return 12
        self.guardian.listeners.append(StuckListener())
        self.assertFalse(self.guardian.cleanup(remove_root=True)['pass'])
        self.assertTrue(self.root.path.exists())

    def test_root_replacement_nonce_mutation_and_unknown_files_refuse_deletion(self):
        self.root.write('known', b'private')
        (self.root.path/'foreign').write_bytes(b'unknown')
        with self.assertRaises(live.FixtureError):
            self.root.remove(True)
        (self.root.path/'foreign').unlink()
        (self.root.path/'.owner.json').write_bytes(b'{}')
        with self.assertRaises(live.FixtureError):
            self.root.remove(True)

    def test_retained_root_rejects_different_directory_at_same_name(self):
        self.root.path.rename(self.root.path.with_name('original'))
        self.root.path.mkdir(mode=0o700)
        with self.assertRaises(live.FixtureError):
            self.root.revalidate()

    def test_root_constructor_refuses_ancestor_symlink_before_creating_any_file(self):
        target=self.base/'target';target.mkdir(mode=0o700)
        alias=self.base/'alias';alias.symlink_to(target,target_is_directory=True)
        with self.assertRaises(live.FixtureError):
            live.OwnedRoot(alias/'uncreated','c'*32)
        self.assertFalse((target/'uncreated').exists())

    def test_unknown_role_and_product_spawns_are_unsupported(self):
        with self.assertRaises(live.FixtureError):
            self.guardian.prearm('core', {})
        with self.assertRaisesRegex(live.FixtureError, 'native_entry_invalid'):
            self.guardian.launch_product(None, 'arbitrary_process')

    def test_different_guardian_refuses_before_inventory_outputs_or_launch(self):
        foreign=live.OwnedRoot(self.base/'foreign','d'*32)
        other=live.Guardian(foreign,self.observer)
        preflight=live.Preflight(self.root,self.root.path/'synthetic.app',self.root.path,
                                {},b'{}',{},{} )
        preflight.native_raw=b'{}';preflight.channel=object();preflight.controls=object()
        before=dict(self.root.files)
        try:
            with mock.patch.object(preflight,'verify_inventory',side_effect=live.FixtureError('inventory_reached')) as inventory:
                with self.assertRaisesRegex(live.FixtureError,'guardian_root_mismatch'):
                    preflight.launch_paths_only(other)
                self.assertFalse(inventory.called)
            self.assertEqual(self.root.files,before)
            self.assertEqual(other.launches,[])
            self.assertEqual(other.controls,[])
        finally:
            for fd in foreign.directories.values(): os.close(fd)

    def test_same_root_different_guardian_cannot_take_armed_controls(self):
        self.assertIs(self.fixed.root,self.root)
        self.assertTrue(os.path.samestat(os.fstat(self.root.directories['controls']),
            os.stat(self.root.path/'controls',follow_symlinks=False)))
        for name in ('trial','trial/home','trial/home/runtime','trial/home/runtime/native-gui'):
            self.root.mkdir(name)
        p={'schema_version':1,'nonce':self.root.nonce,'writable_root':str(self.root.path/'trial'),
           'control_root':str(self.root.path/'controls'),'synthetic_shm':'/mrt12'+self.root.nonce[:8],
           'data_endpoint':'127.0.0.1:29001','control_endpoint':'127.0.0.1:29002','fake_endpoint':'127.0.0.1:29003'}
        preflight=live.Preflight(self.root,self.root.path/'synthetic.app',self.root.path/'trial/home/runtime',
            {'gui_sha256':'a'*64,'source_tree_sha256':'b'*64},b'{}',p,{})
        boundary=SyntheticTransportBoundary()
        other=live.Guardian(self.root,self.observer)
        try:
            preflight.arm_controls(self.guardian,boundary)
            before=dict(self.root.files)
            with mock.patch.object(preflight,'verify_inventory',side_effect=live.FixtureError('inventory_reached')) as inventory:
                with self.assertRaisesRegex(live.FixtureError,'guardian_root_mismatch'):
                    preflight.launch_paths_only(other)
                self.assertFalse(inventory.called)
            self.assertEqual(self.root.files,before)
            self.assertEqual(other.launches,[])
            self.assertEqual(other.controls,[])
            self.assertIn(preflight.controls,self.guardian.controls)
            self.assertIn(preflight.channel,self.guardian.controls)
        finally:
            if preflight.channel is not None: preflight.channel.close()
            if preflight.controls is not None: preflight.controls.close()
            boundary.file.close()

    def test_nonzero_early_gui_exit_preserves_joined_evidence(self):
        launch,_=self.prearm(role='gui_paths_only',status=42)
        result=self.guardian.cleanup(remove_root=True)
        self.assertFalse(result['pass'])
        self.assertTrue(launch.resolved)
        self.assertEqual(launch.exit_status,42)
        self.assertTrue(self.root.path.exists())

    def test_zero_gui_exit_and_caller_status_cannot_replace_canonical_assessment(self):
        launch,_=self.prearm(role='gui_paths_only')
        launch.assessment='passed'  # an arbitrary caller field has no authority
        result=self.guardian.cleanup(remove_root=True)
        self.assertFalse(result['pass'])
        self.assertTrue(launch.resolved)
        self.assertTrue(self.root.path.exists())

    def test_complete_original_with_later_tracking_write_failure_stays_failed_after_join(self):
        launch=self.prearm(launch_only=True,exec_chain={'/fixed/helper':'a'*64})
        handle=Handle()
        with mock.patch.object(self.root,'write',side_effect=OSError('creation_record_io')):
            with self.assertRaisesRegex(live.FixtureError,'started_untracked'):
                self.guardian.register_started(launch,handle)
        result=self.guardian.cleanup(remove_root=True)
        self.assertFalse(result['pass'])
        self.assertTrue(launch.resolved)
        self.assertTrue(self.root.path.exists())

    def test_prearmed_child_file_requires_exact_descriptor_creation_facts(self):
        self.root.mkdir('trial')
        name='trial/containment-'+self.root.nonce+'.json'
        self.root.prearm_child_slot(name)
        fd=os.open(self.root.path/name,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600)
        try:
            meta=live.file_identity(os.fstat(fd))
            created={k:meta[k] for k in ('device','inode','uid','mode','nlink','size')}
            with self.assertRaises(live.FixtureError):
                self.root.accept_child_slot(name,dict(created,inode=created['inode']+1))
            self.root.accept_child_slot(name,created)
            self.assertIn(name,self.root.files)
        finally:
            os.close(fd)


class ChannelTests(unittest.TestCase):
    def test_fragmented_header_and_lost_notification_are_diagnostic_only(self):
        obs = live.Notifications('a'*32, 'b'*32, 'c'*64)
        header = b'MRT12:'+b'a'*32+b':'+b'b'*32+b':'+b'c'*64+b'\n'
        obs.feed(header[:17]); obs.feed(header[17:]+b'Q0R1E1'); obs.eof()
        self.assertTrue(obs.authenticated)
        self.assertTrue(obs.lost)
        self.assertFalse(obs.exited)
        self.assertEqual(obs.events, set(b'QRE'))

    def test_wrong_root_nonce_hash_and_malformed_or_duplicate_events_refuse(self):
        for value in (b'MRT12:'+b'd'*32+b':'+b'b'*32+b':'+b'c'*64+b'\n', b'wrong'):
            with self.assertRaises(live.FixtureError):
                live.Notifications('a'*32, 'b'*32, 'c'*64).feed(value)
        for suffix in (b'Q8', b'Z0', b'Q0Q0'):
            obs = live.Notifications('a'*32, 'b'*32, 'c'*64)
            with self.assertRaises(live.FixtureError):
                obs.feed(obs.header+suffix)


def macho(body, go=True):
    header = bytearray(32)
    struct.pack_into('<IIIIIIII', header, 0, 0xfeedfacf, 0x100000c, 0, 2, 1, 152, 0, 0)
    segment = bytearray(152)
    struct.pack_into('<II', segment, 0, 0x19, 152)
    struct.pack_into('<I', segment, 64, 1)
    segment[72:88] = b'__go_buildinfo\0\0' if go else b'__mrt12facts\0\0\0\0'
    if not go:
        segment[8:24] = b'__DATA_CONST\0\0\0\0'
        segment[88:104] = b'__DATA_CONST\0\0\0\0'
    struct.pack_into('<QI', segment, 112, len(body), 184)
    return bytes(header+segment)+body


def synthetic_inputs(version='0.1.0-fixture', commit='a'*40, source_manifest=b'{"synthetic":true}\n', cgo=None):
    source = live.digest(source_manifest)
    flags = '-X sluice/internal/app.Version='+version+' -X sluice/internal/app.Commit='+commit+' -X sluice/internal/coreruntime.fixtureSourceSHA256='+source
    module = ('path\tsluice/cmd/sluice\nbuild\t-tags=lifecyclefixture\nbuild\tvcs.revision='+commit+'\nbuild\tvcs.modified=true\nbuild\t-ldflags='+json.dumps(flags)+'\n').encode()
    if cgo is not None:
        module += ('build\tCGO_ENABLED='+cgo+'\n').encode()
    def string(value):
        length, out = len(value), bytearray()
        while length >= 128:
            out.append((length & 127)|128); length >>= 7
        return bytes(out)+bytes([length])+value
    framed = b'0123456789abcdef'+module+b'fedcba9876543210'
    router = macho(b'\xff Go buildinf:\x08\x02'+b'\0'*16+string(b'go1.synthetic')+string(framed))
    stamp=b'MRT12_GUI_FACTS_V1\0'+version.encode()+b'\0'+commit.encode()+b'\0'+source.encode()+b'\0'
    gui = macho(stamp+b'\0'*(512-len(stamp)), False)
    return gui, router, source_manifest


class BuilderTests(unittest.TestCase):
    def test_release_consumer_imports_canonical_builder_and_guardian(self):
        import importlib
        module=importlib.import_module('scripts.release.live_core_upgrade')
        self.assertIs(module.build_preflight,live.build_preflight)
        self.assertIs(module.Guardian,live.Guardian)

    def test_static_mode_exact_stamps_missing_duplicate_and_quoted_flags(self):
        gui, router, _ = synthetic_inputs()
        facts = live.compiled_identity(gui, router)
        self.assertEqual(facts['version'], '0.1.0-fixture')
        for bad in (gui+b'MRT12_GUI_FACTS_V1\0', gui.replace(b'a'*40, b'b'*40), gui.replace(b'MRT12_GUI_FACTS_V1', b'MRT12_GUI_FACTS_V2')):
            with self.assertRaises(live.FixtureError):
                live.compiled_identity(bad, router)
        for bad in (router.replace(b'lifecyclefixture', b'lifecyclefalsity'), router.replace(b'vcs.modified=true', b'vcs.modified=fals')):
            with self.assertRaises(live.FixtureError):
                live.compiled_identity(gui, bad)

    def test_canonical_builder_binds_synthetic_inventory_and_unchanged_go_marker(self):
        self._canonical_builder_case(False)

    def test_failed_canonical_assessment_preserves_evidence_after_join(self):
        self._canonical_builder_case(True)

    def _canonical_builder_case(self, failed_first):
        with tempfile.TemporaryDirectory() as temp:
            base = Path(temp).resolve(); gui, router, source = synthetic_inputs()
            for name, raw in (('gui',gui), ('router',router)):
                (base/name).write_bytes(raw)
            contract = {'schema_version':1,'version':'0.1.0-fixture','commit':'a'*40,
                'code_sha256':live.digest(router),'os':'darwin','arch':'arm64','min_system':'26.0',
                'manager_ipc':{'major':1,'minor':0},'capabilities':['activate'],
                'control_contract':{'snapshot':'snapshot-v3-configured-v1','configuration':'configuration-v3-v1'},
                'formats':{'config_toml':'config-toml-v4','router_json':'router-json-v1','credentials':'credentials-v1','session_binding':'session-v1','migration_ledger_sha256':'d'*64},
                'pairing':{'source_build_id':'','evidence':''}}
            (base/'contract').write_bytes(live.encoded(contract))
            endpoints = {'data_endpoint':'127.0.0.1:29001','control_endpoint':'127.0.0.1:29002','fake_endpoint':'127.0.0.1:29003'}
            result = live.build_preflight(base/'preflight', base/'gui', base/'router', base/'contract', endpoints, source)
            try:
                self.assertIn('原生 生命周期 ', result.app.name)
                self.assertEqual(len(json.loads(result.binding_raw)), 12)
                self.assertNotIn('parent_controls_sha256', json.loads(result.binding_raw))
                source_info=json.loads((result.app/'Contents/Resources/lifecycle-fixture-build.json').read_bytes())
                self.assertEqual(len(source_info),15)
                self.assertEqual(source_info['pairing_sha256'],'')
                self.assertTrue(source_info['source_dirty'])
                self.assertIsNone(result.native_raw)
                # Exercise the canonical receipt consumer with a synthetic OS
                # identity boundary. This is NOT actual native custody evidence.
                root=result.root; rel=str(result.runtime.relative_to(root.path))
                observer=Observer(); gui_name=str(result.app/'Contents/MacOS/sluice-gui')
                observer.rows[42]=dict(child(),executable=gui_name,raw_sha256=result.facts['gui_sha256'])
                guardian=live.Guardian(root,observer)
                boundary=SyntheticTransportBoundary()
                result.arm_controls(guardian,boundary)
                unit_fixed=FixedFixture(guardian,result.runtime)
                _,_,direct=unit_fixed.bind({'role':'gui_paths_only','executable':gui_name,
                    'raw_sha256':result.facts['gui_sha256'],
                    'source_tree_sha256':result.facts['source_tree_sha256'],
                    'binding_sha256':live.digest(result.binding_raw),'operation_id':'','revision':0,'ordinal':1})
                launch=guardian.prearm('gui_paths_only',{'exec_chain':{gui_name:result.facts['gui_sha256']},
                    'native_sha256':live.digest(result.native_raw),**direct})
                guardian.register_started(launch,Handle()); guardian.observe_exec(launch,gui_name,result.facts['gui_sha256'])
                guardian.cleanup()  # join first, scenario admission is still pending
                self.assertTrue(launch.resolved)
                slot='trial/containment-'+root.nonce+'.json'; root.prearm_child_slot(slot)
                fd=os.open(root.path/slot,os.O_CREAT|os.O_EXCL|os.O_WRONLY|os.O_NOFOLLOW,0o600)
                meta=live.file_identity(os.fstat(fd));os.close(fd)
                created={k:meta[k] for k in ('device','inode','uid','mode','nlink','size')}
                def outcome(kind,code,created=None): return {'kind':kind,'code':code,'release_error':None,'created':created}
                value={'bootstrap':[outcome('denied',1100) for _ in range(3)],'shm':outcome('denied',13),
                    'outside':outcome('denied',1),'inside':outcome('allowed',0,created),'parent_positive':True,'pass':True,'scope':'synthetic boundary'}
                event={'schema_version':1,'test':True,'build_mode':live.MODE,'nonce':root.nonce,
                    'gui_instance':result.instance,'pid':42,'sequence':1,'exit_observation_lost':0,'wall_ms':1,'monotonic_elapsed_ms':1,
                    'binding_sha256':live.digest(result.binding_raw),'native_sha256':live.digest(result.native_raw),
                    'requested_child_policy_sha256':live.digest(live.POLICY),
                    'requested_child_policy_parameters_sha256':live.digest(live.encoded(result.parameters)),
                    'registry':None,'registry_is_live_proof':False,'kind':'containment_controls','value':value}
                events=rel+'/native-events.jsonl';root.write(events,b'')
                def write_event():
                    parent_fd,leaf=root.parts(events)
                    fd=os.open(leaf,os.O_WRONLY|os.O_NOFOLLOW,dir_fd=parent_fd)
                    outputs=live.OwnedOutputs(root,{events:fd})
                    os.ftruncate(fd,0);os.write(fd,live.encoded(event));outputs.close()
                if failed_first:
                    value['bootstrap'][0]['code']=1102;write_event()
                    with self.assertRaises(live.FixtureError): result.assess_containment(launch)
                    self.assertNotIn(slot,root.files)
                    value['bootstrap'][0]['code']=1100;write_event()
                    # A later apparently good packet cannot erase prior failure.
                    with self.assertRaises(live.FixtureError): result.assess_containment(launch)
                    self.assertFalse(guardian.cleanup(remove_root=True)['pass'])
                    self.assertTrue(root.path.exists())
                    (result.app/'Contents/MacOS/sluice').write_bytes(b'changed')
                    with self.assertRaises(live.FixtureError): result.verify_inventory()
                else:
                    write_event()
                    self.assertTrue(result.assess_containment(launch)['pass'])
                    self.assertIn(slot,root.files)
                    self.assertTrue(guardian.cleanup(remove_root=True)['pass'])
                    self.assertTrue(root.deleted)
            finally:
                if 'unit_fixed' in locals(): unit_fixed.close()
                if result.channel is not None: result.channel.close()
                if result.controls is not None: result.controls.close()
                if 'boundary' in locals(): boundary.file.close()
                if not result.root.deleted:
                    for fd in result.root.directories.values(): os.close(fd)

    def test_parameter_extra_noncanonical_duplicate_endpoint_and_wrong_nonce_refuse(self):
        p={'schema_version':1,'nonce':'a'*32,'writable_root':'/private/fixture/trial',
           'control_root':'/private/fixture/controls','synthetic_shm':'/mrt12aaaaaaaa',
           'data_endpoint':'127.0.0.1:29001','control_endpoint':'127.0.0.1:29002','fake_endpoint':'127.0.0.1:29003'}
        self.assertEqual(live.validate_parameters(p)['schema_version'],1)
        for change in ({'extra':1},{'nonce':'b'*32},{'writable_root':'/private/fixture/../trial'},
                       {'fake_endpoint':'127.0.0.1:29001'},{'data_endpoint':'localhost:29001'}, {'schema_version':True}):
            with self.assertRaises(live.FixtureError): live.validate_parameters(dict(p,**change))

    def test_signed_router_refuses_before_normalization_temp_or_spawn_and_preserves_bytes(self):
        with tempfile.TemporaryDirectory() as temp:
            base=Path(temp).resolve();gui,router,source=synthetic_inputs()
            header=bytearray(router[:184]);struct.pack_into('<II',header,16,2,168)
            struct.pack_into('<I',header,152,200)
            signed=bytes(header)+struct.pack('<IIII',0x1d,16,len(router)+16,8)+router[184:]+b'SIGNDATA'
            (base/'gui').write_bytes(gui);(base/'router').write_bytes(signed)
            contract={'schema_version':1,'version':'0.1.0-fixture','commit':'a'*40,
                'code_sha256':live.digest(router),'os':'darwin','arch':'arm64','min_system':'26.0',
                'manager_ipc':{'major':1,'minor':0},'capabilities':['activate'],
                'control_contract':{'snapshot':'snapshot-v3-configured-v1','configuration':'configuration-v3-v1'},
                'formats':{'config_toml':'config-toml-v4','router_json':'router-json-v1','credentials':'credentials-v1','session_binding':'session-v1','migration_ledger_sha256':'d'*64},
                'pairing':{'source_build_id':'','evidence':''}}
            (base/'contract').write_bytes(live.encoded(contract))
            endpoints={'data_endpoint':'127.0.0.1:29001','control_endpoint':'127.0.0.1:29002','fake_endpoint':'127.0.0.1:29003'}
            with mock.patch('scripts.release.build_macos.code_sha256',side_effect=AssertionError('unowned inspector reached')) as inspector:
                with mock.patch('scripts.release.build_macos.tempfile.TemporaryDirectory',side_effect=AssertionError('ambient copy reached')):
                    with self.assertRaisesRegex(live.FixtureError,'signed_inspection_unsupported'):
                        live.build_preflight(base/'never-created',base/'gui',base/'router',base/'contract',endpoints,source)
            self.assertFalse(inspector.called)
            self.assertFalse((base/'never-created').exists())
            self.assertEqual((base/'router').read_bytes(),signed)


class OwnedHelperTests(unittest.TestCase):
    @unittest.skipUnless(os.environ.get('NATIVE_PROOF_EVIDENCE_DIR'), 'requires prearmed private outer harness')
    def test_direct_fixed_helper_is_captured_before_wait_and_normally_joined(self):
        """Actual tiny Python helper, no product/framework/helper-role process."""
        evidence=Path(os.environ['NATIVE_PROOF_EVIDENCE_DIR'])
        evidence.mkdir(parents=True,mode=0o700)
        root=live.OwnedRoot(Path(os.environ['TMPDIR'])/('guardian-helper-'+os.urandom(8).hex()),os.urandom(16).hex())
        guardian=live.Guardian(root)
        interpreter=os.path.realpath(sys.executable)
        argv=[interpreter,'-I','-S','-c','import os; os.read(0, 1)']
        env={'HOME':str(root.path),'TMPDIR':str(root.path),'PATH':'/usr/bin:/bin','GIT_OPTIONAL_LOCKS':'0'}
        read_fd,write_fd=os.pipe()
        null_fd=os.open('/dev/null',os.O_WRONLY|os.O_CLOEXEC)
        plan={'argv':argv,'env':env,'exec_chain':{interpreter:live.digest(live.read_artifact(interpreter))},
              'stdin':live.file_identity(os.fstat(read_fd)),'stdout':live.file_identity(os.fstat(null_fd)),
              'stderr':live.file_identity(os.fstat(null_fd)), 'parent_control_fd':write_fd}
        launch=guardian.prearm('owned_helper',plan)
        handle=None
        try:
            handle=subprocess.Popen(argv,env=env,cwd=root.path,stdin=read_fd,stdout=null_fd,stderr=null_fd,
                                    close_fds=True,start_new_session=True)
            guardian.register_started(launch,handle)  # BEFORE poll/wait/stdout read
            original=launch.original
            rich={'intent':launch.plan,'launch_id':launch.launch_id,'original':original,
                  'root':root.original,'nonce':root.nonce,'capture_before_poll_wait':True}
            (evidence/'original-helper.json').write_bytes(live.encoded(rich))
            owners=Path(os.environ['SUPERVISOR_TEST_OWNERSHIP_DIR'])
            record={'PID':original['pid'],'PPID':original['ppid'],'PGID':original['pgid'],'UID':original['uid'],
                    'Start':str(original['birth'][0])+'.'+str(original['birth'][1]).zfill(6),
                    'SHA256':original['raw_sha256'],'Executable':original['executable'],
                    'Role':'fixed-owned-helper','Root':{'Path':str(root.path),**root.original,'nonce':root.nonce},
                    'Creator':os.getpid(),'LaunchID':launch.launch_id}
            (owners/('created-helper-'+str(handle.pid)+'.json')).write_bytes(live.encoded(record))
            handle.normal_stop=lambda: os.write(write_fd,b'Q')  # fixed direct owned pipe
            result=guardian.cleanup(remove_root=True)
            (evidence/'helper-cleanup.json').write_bytes(live.encoded(result))
            self.assertTrue(result['pass'],result)
            self.assertTrue(result['root_deleted'])
            self.assertEqual(launch.exit_status,0)
        finally:
            # Fixed normal stop/join remains available after capture failure;
            # never signals or deletes an incomplete/unproven generation.
            if handle is not None and not launch.resolved:
                try: os.write(write_fd,b'Q')
                except OSError: pass
                handle.wait(timeout=2)
            for fd in (read_fd,write_fd,null_fd): os.close(fd)


class CoreControlReceiptTests(unittest.TestCase):
    HASH='a'*64
    def rows(self):
        def proved(pid,seam=True):
            return {'kind':'renderer_observed','value':{'registry_identity':{'pid':pid,'started_at':pid},
                'core_build':{'binary_sha256':self.HASH},'snapshot':{'native_seam':{'compatibility':{} if seam else None}}}}
        stopped={'kind':'core_stopped','value':{'snapshot':{'status':{'core':{'identity':None},'manual_stop':None}}}}
        menu=lambda item:{'kind':'menu_action','value':{'item':item}}
        return [{'kind':'containment_controls','value':{}},{'kind':'native_store','value':{}},
            dict(proved(1),kind='renderer_mounted'),stopped,proved(2),proved(3),menu('restart'),proved(4),
            menu('stop'),stopped,menu('start'),proved(5)]
    def test_every_step_is_reported_in_order(self):
        steps=live.core_control_steps(self.rows(),self.HASH)
        self.assertEqual([s['step'] for s in steps],['mounted','card_stop','card_start','card_restart','menu_restart',
            'menu_restart_result','menu_stop','menu_stop_result','menu_start','menu_start_result'])
        self.assertTrue(all(s['result']=='PASS' for s in steps))
        self.assertEqual([s['identity']['pid'] for s in steps if 'identity' in s],[1,2,3,4,5])
    def test_reopened_dialog_counts_clicks_without_hiding_them(self):
        rows=self.rows();rows.insert(6,dict(rows[6]))
        step=next(s for s in live.core_control_steps(rows,self.HASH) if s['step']=='menu_restart')
        self.assertEqual(step['menu_clicks'],2)
    def test_refused_receipts(self):
        def damaged(change):
            rows=self.rows();change(rows);return rows
        cases={'missing':lambda r:r.pop(5),'extra':lambda r:r.append(r[5]),'order':lambda r:r.__setitem__(6,r[8]),
            'same_core':lambda r:r.__setitem__(5,r[4]),'other_build':lambda r:r[5]['value']['core_build'].update(binary_sha256='b'*64),
            'no_proof':lambda r:r[5]['value']['snapshot']['native_seam'].update(compatibility=None),
            'still_running':lambda r:r.__setitem__(3,{'kind':'core_stopped','value':{'snapshot':{'status':{'core':{'identity':{'pid':1}},'manual_stop':None}}}}),
            'stop_pending':lambda r:r.__setitem__(3,{'kind':'core_stopped','value':{'snapshot':{'status':{'core':{'identity':None},'manual_stop':{}}}}})}
        for name,change in cases.items():
            with self.subTest(name),self.assertRaises(live.FixtureError):
                live.core_control_steps(damaged(change),self.HASH)


class ReplyDeliveredTests(unittest.TestCase):
    def serve(self,code):
        protocol=mock.Mock(aborted=False,abort_code=None,root=None);protocol.dispatch.return_value=({},None)
        server=live.GuardianServer.__new__(live.GuardianServer);server.protocol=protocol
        connection=mock.Mock();connection.shutdown.side_effect=OSError(code,'x')
        with mock.patch.object(live.GuardianServer,'peer',return_value={}),mock.patch.object(live,'receive_frame',return_value=(b'{}',[])),mock.patch.object(live,'send_frame'):
            server.serve_one(connection)
        return protocol
    def test_client_that_already_closed_after_the_reply_is_not_an_abort(self):
        self.assertFalse(self.serve(errno.ENOTCONN).aborted)
    def test_other_shutdown_failures_still_abort(self):
        self.assertTrue(self.serve(errno.EIO).aborted)


if __name__ == '__main__':
    unittest.main()
