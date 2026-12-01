"""Peer/kernel boundaries are injected; no product or native actor is started."""
import json
import os
from pathlib import Path
import tempfile
import unittest
from scripts.release import live_core_upgrade as live
from scripts.release.tests.test_live_core_upgrade import Observer,child,synthetic_inputs
from scripts.release.tests.fixed_descriptor_fakes import FixedFixture


class ProtocolTests(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();self.addCleanup(self.temp.cleanup)
        self.base=Path(self.temp.name).resolve()
        self.root=live.OwnedRoot(self.base/'owned','a'*32)
        self.observer=Observer();self.guardian=live.Guardian(self.root,self.observer)
        self.fixed=FixedFixture(self.guardian)
        self.protocol=live.GuardianProtocol(self.guardian)
        self.peer=self.observer.rows[os.getpid()]
        self.addCleanup(self.close_handles)
    def close_handles(self):
        self.fixed.close()
        for fd in self.root.directories.values():os.close(fd)
    def frame(self,kind,body,launch_id='0'*32,sender=None):
        return live.encoded({'schema_version':1,'kind':kind,'nonce':self.root.nonce,
            'sender':sender or self.root.nonce,'launch_id':launch_id,'body':body})
    def prepare(self):
        gui,router,manifest=synthetic_inputs(cgo="1")
        self.root.write('gui',gui,executable=True);self.root.write('router',router,executable=True)
        self.protocol=live.GuardianProtocol(self.guardian,self.fixed.binding_sha256,live.digest(manifest))
        self.protocol.configure_runtime(self.fixed.runtime,self.root.path/'controls/guardian.sock')
        self.protocol.register_artifact(self.root.path/'gui',self.root.path/'router')
        plan={'role':'core','executable':str(self.root.path/'router'),'raw_sha256':live.digest(router),
            'source_tree_sha256':live.digest(manifest),'binding_sha256':self.fixed.binding_sha256,
            'argv_sha256':'c'*64,'env_sha256':'d'*64,'policy_sha256':'e'*64,
            'operation_id':'f'*32,'revision':2,'ordinal':1}
        identifier,plan,_=self.fixed.bind(plan)
        allocated=self.protocol.handle(self.frame('prearm',plan,identifier),self.peer)
        self.assertEqual(allocated['status'],'allocated')
        launch_id=allocated['launch_id']
        current=dict(child(),executable=plan['executable'],raw_sha256=plan['raw_sha256'])
        self.observer.rows[42]=current
        claimed={key:current[key] for key in self.protocol.IDENTITY}
        entry=self.fixed.entry(plan,launch_id,current)
        return launch_id,plan,current,claimed,entry
    def test_original_creator_and_child_entry_both_required_before_ack(self):
        launch_id,plan,current,claimed,entry=self.prepare()
        response=self.protocol.handle(self.frame('register_started',{'child':claimed},launch_id),self.peer)
        self.assertEqual(response['status'],'pending')
        self.assertFalse(self.protocol.actors[launch_id]['acked'])
        response=self.protocol.handle(self.frame('child_entry',entry,launch_id,launch_id),current)
        self.assertEqual(response['status'],'ack')
        self.assertTrue(self.protocol.actors[launch_id]['acked'])
        self.assertTrue(self.protocol.unresolved())  # ACK isn't process exit

    def test_creator_join_requires_original_ack_and_independent_absence(self):
        launch_id,plan,current,claimed,entry=self.prepare()
        self.protocol.handle(self.frame('register_started',{'child':claimed},launch_id),self.peer)
        self.protocol.handle(self.frame('child_entry',entry,launch_id,launch_id),current)
        original=dict(self.protocol.actors[launch_id]['child'])
        self.observer.rows[42]=None
        response=self.protocol.handle(self.frame('creator_joined',{
            'child':claimed,'exit_code':0,'wait_kind':'creator_wait4'},launch_id),self.peer)
        self.assertEqual(response['status'],'joined')
        self.assertEqual(self.protocol.actors[launch_id]['child'],original)
        self.assertFalse(self.protocol.unresolved())
        with self.assertRaisesRegex(live.FixtureError,'fixture_join_binding'):
            self.protocol.handle(self.frame('creator_joined',{
                'child':claimed,'exit_code':0,'wait_kind':'creator_wait4'},launch_id),self.peer)

    def test_creator_join_cannot_turn_a_live_generation_into_exit(self):
        launch_id,plan,current,claimed,entry=self.prepare()
        self.protocol.handle(self.frame('register_started',{'child':claimed},launch_id),self.peer)
        self.protocol.handle(self.frame('child_entry',entry,launch_id,launch_id),current)
        with self.assertRaisesRegex(live.FixtureError,'fixture_join_generation_present'):
            self.protocol.handle(self.frame('creator_joined',{
                'child':claimed,'exit_code':0,'wait_kind':'creator_wait4'},launch_id),self.peer)
        self.assertFalse(self.protocol.actors[launch_id].get('exited',False))

    def test_missing_native_inputs_have_no_launch_or_work_root(self):
        import sqlite3
        from types import SimpleNamespace
        from unittest import mock
        from scripts.release.smoke import smoke_live_core_upgrade
        work=self.base/'new-native-root'
        with mock.patch.object(live.subprocess,'Popen',side_effect=AssertionError('unexpected process')):
            result=smoke_live_core_upgrade(self.base/'A.app',self.base/'B.app',work)
        self.assertEqual(result['status'],'NOT_RUN')
        self.assertFalse(work.exists())

        # Real SQLite inputs, with matching seed hashes and otherwise admitted
        # synthetic compiler facts. Only malformed prerequisites call the smoke
        # entry; the valid case stops at read-only admission, never native run.
        apps=[self.base/name for name in ('A.app','B.app')]
        for index,app in enumerate(apps):
            gui,router,source=synthetic_inputs(version='0.1.'+str(index)+'-fixture',cgo='1')
            (app/'Contents/MacOS').mkdir(parents=True)
            (app/'Contents/Resources').mkdir()
            (app/'Contents/MacOS/sluice-gui').write_bytes(gui)
            (app/'Contents/MacOS/sluice').write_bytes(router)
            (app/live.SOURCE_INPUT).write_bytes(source)
        seed_root=apps[0]/'Contents/Resources/native-upgrade-seed'
        (seed_root/'state').mkdir(parents=True)
        protected_router={'version':6,'models':[{'id':'fake-small','context_limit':50000,'output_limit':2048}],
            'providers':[{'id':'fake-a','name':'Fake A','preset':None,'base_url':'http://127.0.0.1:9/v1',
                'auth':{'type':'api','key_enc':'v1:'+'a'*43},'cache_ttl_seconds':300,
                'models':[{'model':'fake-small'}]}],
            'links':[],'retired':{'providers':[]},
            'key_protection':{'mode':'aes-256-gcm-v1','seal':'v1:'+'b'*43}}
        seed={'config.toml':b'@DATA_ENDPOINT@ @CONTROL_ENDPOINT@',
            'state/router.json':live.encoded(protected_router),'state/data-token':b'a'*43,
            'state/control-token':b'b'*43,'state/session-hmac-key':b'c'*32,
            'state/credential-key':b'd'*32}
        for name,raw in seed.items():(seed_root/name).write_bytes(raw)
        database=seed_root/'state/router.db'
        connection=sqlite3.connect(database)
        connection.execute('CREATE TABLE request_records (id INTEGER)')
        connection.execute('CREATE TABLE session_bindings (id INTEGER)')
        connection.commit();connection.close()
        empty=database.read_bytes()
        connection=sqlite3.connect(database)
        connection.execute('INSERT INTO request_records VALUES (1)')
        connection.execute('INSERT INTO session_bindings VALUES (1)')
        connection.commit();connection.close()
        valid=database.read_bytes()
        def bind(raw):
            database.write_bytes(raw)
            seed['state/router.db']=raw
            seed_hash=live.digest(live.encoded({name:live.digest(value) for name,value in seed.items()}))
            marker={'schema_version':1,'kind':'native_upgrade_fixture_input','test':True,
                'source_sha256':live.digest(source),'seed_sha256':seed_hash}
            for app in apps:(app/live.UPGRADE_INPUT).write_bytes(live.encoded(marker))
        with mock.patch.object(live.os,'uname',return_value=SimpleNamespace(sysname='Darwin',machine='arm64')), \
                mock.patch.object(live.subprocess,'Popen',side_effect=AssertionError('unexpected process')), \
                mock.patch.object(live,'OwnedRoot',side_effect=AssertionError('unexpected work root')):
            for raw,code in ((b'not a SQLite database','native_fixture_seed_database_invalid'),
                    (empty,'native_fixture_seed_database_rows')):
                bind(raw)
                result=smoke_live_core_upgrade(*apps,work)
                self.assertEqual((result['status'],result['code']),('NOT_RUN',code))
                self.assertFalse(work.exists())
            bind(valid)
            before={str(p.relative_to(seed_root)):p.read_bytes() for p in seed_root.rglob('*') if p.is_file()}
            admitted=live.upgrade_inputs(*apps,work)[1]
            self.assertEqual(admitted['state/router.db'],valid)
            self.assertEqual(admitted['state/credential-key'],b'd'*32)
            after={str(p.relative_to(seed_root)):p.read_bytes() for p in seed_root.rglob('*') if p.is_file()}
            self.assertEqual(after,before)
            for suffix in ('-wal','-shm','-journal'):
                sidecar=Path(str(database)+suffix);sidecar.write_bytes(b'present')
                result=smoke_live_core_upgrade(*apps,work)
                self.assertEqual((result['status'],result['code']),('NOT_RUN','native_fixture_seed_database_not_closed'))
                sidecar.unlink()
            self.assertFalse(work.exists())
            plaintext=json.loads(live.encoded(protected_router))
            plaintext.pop('key_protection')
            plaintext['providers'][0]['auth']={'type':'api','key':'synthetic'}
            for name,raw,code in (
                    ('state/router.json',live.encoded(plaintext),'native_fixture_seed_router'),
                    ('state/credential-key',b'd'*31,'native_fixture_seed_credential_key')):
                seed[name]=raw;(seed_root/name).write_bytes(raw);bind(valid)
                result=smoke_live_core_upgrade(*apps,work)
                self.assertEqual((result['status'],result['code']),('NOT_RUN',code))
                self.assertFalse(work.exists())
            (seed_root/'state/router.json').write_bytes(live.encoded(protected_router))
            (seed_root/'state/credential-key').write_bytes(b'd'*32)
            seed['state/router.json']=live.encoded(protected_router);seed['state/credential-key']=b'd'*32
            (seed_root/'state/credential-key').unlink()
            seed.pop('state/credential-key');bind(valid)
            result=smoke_live_core_upgrade(*apps,work)
            self.assertEqual((result['status'],result['code']),('NOT_RUN','native_fixture_input_missing'))
            self.assertFalse(work.exists())
    def test_parent_loss_before_entry_is_not_reconstructed_from_child(self):
        launch_id,plan,current,claimed,entry=self.prepare()
        self.protocol.handle(self.frame('register_started',{'child':claimed},launch_id),self.peer)
        self.observer.rows[os.getpid()]=None
        with self.assertRaisesRegex(live.FixtureError,'fixture_original_edge_lost'):
            self.protocol.handle(self.frame('child_entry',entry,launch_id,launch_id),current)
        self.assertFalse(self.protocol.actors[launch_id]['acked'])
        self.assertTrue(self.protocol.unresolved())
    def test_started_intent_key_cannot_be_allocated_again(self):
        launch_id,plan,*_=self.prepare()
        with self.assertRaisesRegex(live.FixtureError,'fixture_launch_key_already_reserved'):
            identifier,replay,_=self.fixed.bind(plan)
            self.protocol.handle(self.frame('prearm',replay,identifier),self.peer)
    def test_unknown_creator_and_wrong_nonce_never_ack(self):
        for peer,nonce in [(dict(self.peer,birth=[2,3]),self.root.nonce),(self.peer,'b'*32)]:
            raw=self.frame('prearm',{})
            if nonce!=self.root.nonce:raw=raw.replace(self.root.nonce.encode(),nonce.encode())
            with self.assertRaises(live.FixtureError):self.protocol.handle(raw,peer)
    def test_remote_inspector_role_cannot_use_direct_guardian_exception(self):
        with self.assertRaises(live.FixtureError):
            self.protocol.handle(self.frame('prearm',{'role':'code_inspector'}),self.peer)
    def test_child_entry_without_original_live_parent_edge_never_ack(self):
        with self.assertRaises(live.FixtureError):
            self.protocol.handle(self.frame('child_entry',{},'b'*32),child())
    def test_duplicate_extra_and_oversized_directives_refuse(self):
        for raw in [b'{"kind":"child_entry","kind":"register_started"}',
                    self.frame('prearm',{}).replace(b'"schema_version":1',b'"extra":1,"schema_version":1'),
                    b'x'*65537]:
            with self.assertRaises(live.FixtureError):self.protocol.handle(raw,self.peer)

    def test_inspector_descriptor_requires_admitted_peer_and_registered_exact_raw(self):
        launch_id,plan,current,claimed,entry=self.prepare()
        self.protocol.handle(self.frame('register_started',{'child':claimed},launch_id),self.peer)
        self.protocol.handle(self.frame('child_entry',entry,launch_id,launch_id),current)
        router=(self.root.path/'router').read_bytes()
        self.root.write('snapshot',router)
        fd=os.open(self.root.path/'snapshot',os.O_RDONLY|os.O_CLOEXEC)
        try:
            request=self.frame('inspect',{'size':len(router),'raw_sha256':'e'*64},launch_id,launch_id)
            with self.assertRaisesRegex(live.FixtureError,'fixture_inspector_unknown_raw'):
                self.protocol.dispatch(request,current,[fd])
            self.assertEqual(self.guardian.launches,[]) # no tool boundary entered
        finally:os.close(fd)
    def test_child_exact_environment_cannot_differ_from_prearm(self):
        launch_id,plan,current,claimed,entry=self.prepare()
        self.protocol.handle(self.frame('register_started',{'child':claimed},launch_id),self.peer)
        entry['env_sha256']='e'*64
        with self.assertRaisesRegex(live.FixtureError,'fixture_child_entry_identity'):
            self.protocol.handle(self.frame('child_entry',entry,launch_id,launch_id),current)
        self.assertFalse(self.protocol.actors[launch_id]['acked'])

    def replacement_creator(self,plan):
        sender='2'*32
        peer=dict(child(),pid=43,birth=[90,20],executable=plan['executable'],raw_sha256=plan['raw_sha256'])
        self.observer.rows[43]=peer
        self.protocol.actors[sender]={'launch_id':sender,'role':'manager','child':peer,'acked':True,'failed':False}
        return sender,peer
    def test_replacement_creator_cannot_reallocate_same_semantic_work(self):
        _,plan,*_=self.prepare();sender,peer=self.replacement_creator(plan)
        with self.assertRaisesRegex(live.FixtureError,'fixture_launch_key_already_reserved'):
            identifier,replay,_=self.fixed.bind(plan)
            self.protocol.handle(self.frame('prearm',replay,identifier,sender=sender),peer)
    def test_new_operation_and_valid_restore_remain_distinct(self):
        _,plan,*_=self.prepare();sender,peer=self.replacement_creator(plan)
        new=dict(plan,operation_id='e'*32)
        identifier,new,_=self.fixed.bind(new)
        self.assertEqual(self.protocol.handle(self.frame('prearm',new,identifier,sender=sender),peer)['status'],'allocated')
        restore=dict(plan,ordinal=2)
        identifier,restore,_=self.fixed.bind(restore)
        self.assertEqual(self.protocol.handle(self.frame('prearm',restore,identifier,sender=sender),peer)['status'],'allocated')
    def test_effect_roles_require_stable_operation_and_closed_ordinal(self):
        _,plan,*_=self.prepare()
        for role in ('core','successor'):
            with self.subTest(role=role):
                with self.assertRaises(live.FixtureError):
                    self.protocol._plan(dict(plan,role=role,operation_id=''))
        with self.assertRaises(live.FixtureError):self.protocol._plan(dict(plan,ordinal=3))


if __name__=='__main__':unittest.main()
