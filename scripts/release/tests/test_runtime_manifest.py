"""Five pure package-boundary assertions; no native/build/process test entry."""
import copy
import hashlib
import json
from pathlib import Path
import struct
import unittest
from unittest.mock import patch
from scripts.release.contract import ReleaseError
from scripts.release import runtime_manifest as runtime
from scripts.release.smoke import smoke_live_core_upgrade
from scripts.release.tests import test_archive as archive_fixture
from scripts.release.runtime_manifest import _go_build_identity as inspect_go_identity


class RuntimeManifestTests(unittest.TestCase):
    def setUp(self):
        self.fixture=archive_fixture.ArchiveTests();self.fixture.setUp();self.addCleanup(self.fixture.doCleanups)
        self.app=self.fixture.app;self.identity=self.fixture.identity

    def test_write_read_uses_description_and_empty_pairing(self):
        expected=self.fixture.runtime_description(self.app)
        with patch.object(runtime,'_describe',return_value=expected) as describe:
            contract=runtime.write_runtime_contract(self.app,self.identity)
            self.assertEqual(runtime.inspect_runtime_contract(self.app),contract)
            self.assertEqual(describe.call_count,1)  # Inspection never executes Core.
        self.assertEqual(contract['capabilities'],expected['capabilities'])
        self.assertEqual(contract['formats'],expected['formats'])
        self.assertEqual(contract['pairing'],{'source_build_id':'','evidence':''})
        # App contracts intentionally contain no final signed-file digest/ID.
        self.assertFalse({'build','binary_sha256','build_id','auto_eligible'} & set(contract))

    def test_fixture_mismatch_missing_contract_and_invented_pair_fail_closed(self):
        original=(self.app/runtime.RESOURCE).read_bytes()
        describe=self.fixture.runtime_description(self.app)
        fixture=copy.deepcopy(describe);fixture['build_mode']='lifecyclefixture'
        (self.app/runtime.DESCRIPTION_RESOURCE).write_text(json.dumps(fixture))
        with self.assertRaisesRegex(ReleaseError,'runtime_fixture_forbidden'):
            runtime.inspect_runtime_contract(self.app)
        (self.app/runtime.DESCRIPTION_RESOURCE).write_text(json.dumps(describe))
        for change in [{'arch':'x86_64'}, {'capabilities':['activate']},
                       {'code_sha256':'c'*64}, {'pairing':{'source_build_id':'fake','evidence':'fixture-pass'}}]:
            contract=json.loads(original);contract.update(change)
            (self.app/runtime.RESOURCE).write_text(json.dumps(contract))
            with self.subTest(change=change),self.assertRaises(ReleaseError):
                runtime.inspect_runtime_contract(self.app)
        (self.app/runtime.RESOURCE).unlink()
        with self.assertRaises(ReleaseError):runtime.inspect_runtime_contract(self.app)
        (self.app/runtime.RESOURCE).write_bytes(original)
        for name in ['lifecycle-fixture-build.json','fixture-verifier']:
            path=self.app/'Contents/Resources'/name;path.write_bytes(b'fixture')
            with self.assertRaisesRegex(ReleaseError,'runtime_fixture_forbidden'):
                runtime.inspect_runtime_contract(self.app)
            path.unlink()
        gui=self.app/'Contents/MacOS/sluice-gui'
        gui.write_bytes(gui.read_bytes()+b'MRT12_GUI_FACTS_V1\0')
        with self.assertRaisesRegex(ReleaseError,'runtime_debug_probe_forbidden'):
            runtime.inspect_runtime_contract(self.app)

    def test_credential_key_pair_material_is_presence_only_and_v1_compatible(self):
        rows={name:{'count':1,'sha256':'1'*64} for name in ('request_records','session_bindings')}
        def data(files):
            return {'files':files,'schema_sha256':'e'*64,'migrations_sha256':'f'*64,
                    'migration_ledger_sha256':'a'*64,'all_rows_sha256':'5'*64,'rows':rows}
        v1={name:'d'*64 for name in runtime.PAIR_V1_FILES}
        runtime._pair_data(data(v1))  # Frozen v1 evidence without the new file validates.
        v2=dict(v1)
        for value in (None, 'present'):
            v2['state/credential-key']=value
            runtime._pair_data(data(v2))
        for value in (True, False, '', 'g'*64):
            v2['state/credential-key']=value
            with self.subTest(value=value),self.assertRaises(ReleaseError):
                runtime._pair_data(data(v2))
        v2['state/credential-key']='present'
        v2.pop('state/control-token')
        with self.assertRaises(ReleaseError):
            runtime._pair_data(data(v2))
        v1['state/control-token']=None
        with self.assertRaises(ReleaseError):
            runtime._pair_data(data(v1))

    def test_credential_key_pair_material_stays_private_and_presence_only(self):
        import tempfile
        from scripts.release.smoke import ProductionPairMeasurement
        with tempfile.TemporaryDirectory() as temporary:
            root=Path(temporary).resolve();prepared=root/'prepared';prepared.mkdir(mode=0o700)
            for name in runtime.PAIR_FILES:
                if name == 'state/credential-key':continue
                path=prepared/name;path.parent.mkdir(mode=0o700,exist_ok=True)
                path.write_bytes(b'fixture '+name.encode());path.chmod(0o600)
            def measurement():
                return ProductionPairMeasurement(root/'source',root/'target',prepared,root/'work')
            absent=measurement()
            files=absent._pair_files()
            self.assertIsNone(files['state/credential-key'])
            self.assertEqual(absent._pair_files(),files)
            key=b'synthetic credential key bytes'
            path=prepared/'state/credential-key';path.write_bytes(key);path.chmod(0o600)
            with self.assertRaisesRegex(ReleaseError,'production_pair_private_file_changed'):
                absent._pair_files()
            present=measurement()
            files=present._pair_files()
            self.assertEqual(files['state/credential-key'],'present')
            self.assertEqual(present._pair_files(),files)
            encoded=runtime._pair_encoded(files)
            self.assertNotIn(hashlib.sha256(key).hexdigest().encode(),encoded)
            self.assertNotIn(key,encoded)
            path.write_bytes(key+b'!')
            with self.assertRaisesRegex(ReleaseError,'production_pair_private_file_changed'):
                present._pair_files()

    def test_protected_admission_copy_is_removed_on_acceptance_and_failure(self):
        import hashlib
        import sys
        import tempfile
        from scripts.release.smoke import ProductionPairMeasurement
        secret='plaintext-admission-secret'
        with tempfile.TemporaryDirectory() as temporary:
            root=Path(temporary).resolve()
            prepared=root/'prepared';prepared.mkdir(mode=0o700)
            state=prepared/'state';state.mkdir(mode=0o700)
            (prepared/'config.toml').write_text('[server]\n');(prepared/'config.toml').chmod(0o600)
            (state/'router.json').write_text('{"key_protection":{"mode":"aes-256-gcm-v1","seal":"v1:fake"}}');(state/'router.json').chmod(0o600)
            (state/'credential-key').write_bytes(b'k'*32);(state/'credential-key').chmod(0o600)
            (state/'router.db').write_bytes(b'fake database');(state/'router.db').chmod(0o600)
            def measurement(name,fail):
                app=root/name/'Candidate.app';script=app/'Contents/MacOS/router';script.parent.mkdir(parents=True)
                script.write_text('#!'+sys.executable+'\n'+f'''
import json,sys
from pathlib import Path
state=Path(sys.argv[sys.argv.index('--state-dir')+1])
(state/'router.json').write_text(json.dumps({{'providers':[{{'auth':{{'type':'api','key':{secret!r}}}}}]}}))
(state/'credential-key').write_bytes(b'm'*32)
(state/'router.db').write_bytes(b'plaintext database')
'''+('raise SystemExit(3)\n' if fail else ''))
                script.chmod(0o755)
                work=root/name/'work';work.mkdir(mode=0o700)
                value=ProductionPairMeasurement(root/name/'source',app,prepared,work)
                value.apps=[root/name/'source',app]
                return value
            accepted=measurement('accepted',False)
            document=accepted._unprotect_router_copy(1)
            self.assertEqual(document['providers'][0]['auth']['key'],secret)
            self.assertEqual(list(accepted.work.iterdir()),[])
            with self.assertRaisesRegex(ReleaseError,'production_pair_external_credentials_forbidden') as rejected:
                accepted._admit_plaintext_router(document)
            self.assertEqual(str(rejected.exception),'production_pair_external_credentials_forbidden')
            self.assertNotIn(secret,str(rejected.exception))
            self.assertNotIn(hashlib.sha256(secret.encode()).hexdigest(),str(rejected.exception))
            self.assertEqual(list(accepted.work.iterdir()),[])
            failed=measurement('failed',True)
            with self.assertRaisesRegex(ReleaseError,'production_pair_protected_credentials_rejected') as error:
                failed._unprotect_router_copy(1)
            self.assertEqual(str(error.exception),'production_pair_protected_credentials_rejected')
            self.assertNotIn(secret,str(error.exception))
            self.assertEqual(list(failed.work.iterdir()),[])

    def test_measured_pair_requires_complete_bound_evidence(self):
        from scripts.release.smoke import _production_pair_ports
        config=b"schema_version = 4\n[server]\ndata_addr = '127.0.0.1:55936'\ncontrol_addr = \"127.0.0.1:55937\" # synthetic\n"
        self.assertEqual(_production_pair_ports(config),[55936,55937])
        for invalid in (config.replace(b'127.0.0.1:55936',b'0.0.0.0:55936'),
                        config+b"data_addr = '127.0.0.1:55938'\n",
                        config+b"unknown_addr = '127.0.0.1:55938'\n",
                        config.replace(b"'127.0.0.1:55936'",b"['127.0.0.1:55936']"),
                        config.replace(b'55937',b'65536')):
            with self.assertRaises(ReleaseError):_production_pair_ports(invalid)
        # Pure intake integrity, never evidence that the synthetic Apps ran.
        contract=runtime.inspect_runtime_contract(self.app)
        raw=hashlib.sha256(self.fixture.core().read_bytes()).hexdigest()
        def manifest(commit, binary):
            value={key:copy.deepcopy(contract[key]) for key in runtime.CONTRACT-{'version','commit','code_sha256'}}
            value.update(build={'version':contract['version'],'commit':commit,
                                'code_sha256':contract['code_sha256'] if commit == contract['commit'] else '9'*64,'binary_sha256':binary,
                                'build_id':commit+'-'+binary},auto_eligible=True)
            return value
        source=manifest('b'*40,'c'*64);target=manifest(contract['commit'],raw)
        data={'files':{name:'d'*64 for name in runtime.PAIR_FILES if name not in runtime.PAIR_PRESENCE_ONLY_FILES},
              'schema_sha256':'e'*64,'migrations_sha256':'f'*64,'all_rows_sha256':'5'*64,
              'migration_ledger_sha256':contract['formats']['migration_ledger_sha256'],
              'rows':{name:{'count':1,'sha256':'1'*64} for name in ('request_records','session_bindings')}}
        data['files']['state/credential-key']='present'
        evidence={'schema_version':1,'kind':'production_core_pair_v1','source':source,'target':target,
                  'source_verification':copy.deepcopy(self.fixture.info['verification']),
                  'target_verification':copy.deepcopy(self.fixture.info['verification']),
                  'data':data,'staging':[{'build':m['build'],'pid':200+i,'exit_code':0}
                                        for i,m in enumerate((source,target))],'executions':[]}
        evidence['source_verification']['commit']=source['build']['commit']
        for index,stage in enumerate((source,target,source)):
            identity={'pid':100+index,'started_at':123+index};operation=str(index+1)*32
            fingerprint='sha256:'+('6' if index == 1 else '2')*64
            receipt={'version':1,'operation_id':operation,'identity':identity,'build':stage['build'],
                     'launch_fingerprint':fingerprint,'mode':'manual_stop','clean':True}
            evidence['executions'].append({'build':stage['build'],'identity':identity,
                'launch_fingerprint':fingerprint,'snapshot_sha256':'3'*64,'history_count':1,
                'session_count':1,'operation_id':operation,'exit_code':0,'exit_receipt':receipt,'data':data})
        def install(value):
            payload=runtime._pair_encoded(value)
            paired=copy.deepcopy(contract)
            paired['pairing']={'source_build_id':value['source']['build']['build_id'],
                               'evidence':'sha256:'+hashlib.sha256(payload).hexdigest()}
            (self.app/runtime.PAIR_RESOURCE).write_bytes(payload)
            (self.app/runtime.RESOURCE).write_text(json.dumps(paired))
            return paired
        paired=install(evidence)
        self.assertEqual(runtime.inspect_runtime_contract(self.app),paired)
        changes=[lambda e:e['executions'].pop(),
                 lambda e:e['staging'][1].update(exit_code=1),
                 lambda e:e['executions'][1].update(exit_code=1),
                 lambda e:e['executions'][1]['exit_receipt'].update(mode='maintenance'),
                 lambda e:e['executions'][2]['identity'].update(pid=0),
                 lambda e:e['executions'][1]['data']['rows']['request_records'].update(count=0),
                 lambda e:e['source']['build'].update(commit='a'*40),
                 lambda e:e['target']['build'].update(binary_sha256='4'*64),
                 lambda e:e['source_verification'].update(source_clean=False),
                 lambda e:e.update(kind='lifecycle_fixture_pair')]
        # Break shared references before mutations, just as persisted JSON does.
        for change in changes:
            value=json.loads(runtime._pair_encoded(evidence));change(value);install(value)
            with self.assertRaises(ReleaseError):runtime.inspect_runtime_contract(self.app)
        install(evidence)
        (self.app/runtime.PAIR_RESOURCE).write_bytes(runtime._pair_encoded(evidence)+b' ')
        with self.assertRaises(ReleaseError):runtime.inspect_runtime_contract(self.app)
        (self.app/runtime.PAIR_RESOURCE).unlink()
        with self.assertRaises(ReleaseError):runtime.inspect_runtime_contract(self.app)

    def test_final_raw_digest_is_separate_and_signed_app_is_not_mutated(self):
        contract=runtime.write_runtime_contract(self.app,self.identity)
        core=self.fixture.core()
        core.write_bytes(core.read_bytes()+b'SYNTHETIC SIGNATURE BYTES')
        signed_raw=hashlib.sha256(core.read_bytes()).hexdigest()
        self.assertNotEqual(contract['code_sha256'],signed_raw)
        description=self.fixture.runtime_description(self.app)
        description['build'].update(code_sha256=contract['code_sha256'])
        # Model only the signature-normalization boundary; no codesign is run.
        with patch('scripts.release.build_macos.code_sha256',return_value=contract['code_sha256']), \
                patch.object(runtime,'_describe',return_value=description):
            self.assertEqual(runtime.inspect_runtime_contract(self.app),contract)
        signature=self.app/'Contents/_CodeSignature';signature.mkdir()
        before=(self.app/runtime.RESOURCE).read_bytes()
        with self.assertRaisesRegex(ReleaseError,'runtime_signed_app_immutable'):
            runtime.write_runtime_contract(self.app,self.identity)
        self.assertEqual((self.app/runtime.RESOURCE).read_bytes(),before)

    def test_unavailable_live_upgrade_preserves_first_migration_stop_gate(self):
        with patch('scripts.release.signing.command',side_effect=AssertionError('native command forbidden')):
            result=smoke_live_core_upgrade(self.app,self.app,self.fixture.root/'unused')
        self.assertEqual(result['status'],'NOT_RUN')
        self.assertIn(result['code'],('native_upgrade_paths_overlap','native_darwin_arm64_required'))
        self.assertTrue(result['first_migration_requires_normal_stop'])
        self.assertFalse((self.fixture.root/'unused').exists())

    def test_static_compiler_identity_rejects_fixture_tags_and_wrong_commit(self):
        def varstring(value):
            size=len(value);prefix=bytearray()
            while size>127:prefix.append((size & 127)|128);size >>= 7
            return bytes(prefix)+bytes([size])+value
        core=self.fixture.root/'compiler-fixture'
        for go_path,flag_module,tags,commit,trimpath,linker_flags,accepted in [
                ('sluice/cmd/sluice','sluice','',self.identity.commit,False,True,True),
                ('sluice/cmd/sluice','sluice','lifecyclefixture',self.identity.commit,False,True,False),
                ('sluice/cmd/sluice','sluice','verifier',self.identity.commit,False,True,False),
                ('sluice/cmd/sluice','sluice','','f'*40,False,True,False),
                ('sluice/cmd/sluice','sluice','',self.identity.commit,True,False,True),
                ('sluice/cmd/sluice','sluice','',self.identity.commit,False,False,False),
                ('sluice/cmd/sluice','sluice','lifecyclefixture',self.identity.commit,True,False,False),
                ('sluice/cmd/sluice','sluice','verifier',self.identity.commit,True,False,False),
                ('sluice/cmd/sluice','sluice','','f'*40,True,True,False),
                ('sluice/cmd/sluice','model-router','',self.identity.commit,False,True,False),
                ('sluice/cmd/other','sluice','',self.identity.commit,False,True,False),
                # Complete previous-generation identities remain readable and
                # are never mixed with the current Sluice command identity.
                ('model-router/cmd/model-router','model-router','',self.identity.commit,False,True,True),
                ('model-router/cmd/model-router','model-router','',self.identity.commit,True,False,True),
                ('model-router/cmd/router','model-router','',self.identity.commit,False,True,True),
                ('model-router/cmd/router','model-router','',self.identity.commit,True,False,True),
                ('local-llm-router/cmd/router','local-llm-router','',self.identity.commit,False,True,True),
                ('local-llm-router/cmd/router','local-llm-router','',self.identity.commit,True,False,True),
                ('local-llm-router/cmd/router','local-llm-router','','f'*40,False,True,False),
                ('local-llm-router/cmd/router','model-router','',self.identity.commit,False,True,False),
                ('model-router/cmd/model-router','local-llm-router','',self.identity.commit,False,True,False),
                ('model-router/cmd/router','local-llm-router','',self.identity.commit,False,True,False),
                ('model-router/cmd/other','model-router','',self.identity.commit,False,True,False)]:
            facts=('path\t'+go_path+'\n'
                   'build\t-buildmode=exe\nbuild\t-compiler=gc\nbuild\tGOOS=darwin\nbuild\tGOARCH=arm64\n'
                   'build\t-tags='+tags+'\n')
            if trimpath:facts+='build\t-trimpath=true\n'
            if linker_flags:
                facts+=('build\t-ldflags=-X '+flag_module+'/internal/app.Version='+self.identity.version+
                        ' -X '+flag_module+'/internal/app.Commit='+commit+'\n')
            facts=facts.encode()
            section=b'\xff Go buildinf:\x08\x02'+bytes(16)+varstring(b'go1.25.0')+varstring(b'A'*16+facts+b'B'*16)
            command=struct.pack('<II16sQQQQiiII',0x19,152,b'__DATA',0,0,0,0,0,0,1,0)
            command+=struct.pack('<16s16sQQIIIIIIII',b'__go_buildinfo',b'__DATA',0,len(section),184,0,0,0,0,0,0,0)
            core.write_bytes(struct.pack('<8I',0xfeedfacf,0x100000c,0,2,1,len(command),0,0)+command+section)
            with self.subTest(go_path=go_path,flag_module=flag_module,tags=tags,
                              commit=commit,trimpath=trimpath,linker_flags=linker_flags):
                if accepted:
                    self.assertEqual(inspect_go_identity(core,self.identity),flag_module)
                else:
                    with self.assertRaises(ReleaseError):inspect_go_identity(core,self.identity)
