import fcntl
from contextlib import closing
import hashlib
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import tempfile
import time
import unittest
from scripts.release import runtime_manifest
from scripts.release.contract import ReleaseError,parse_identity
from scripts.release.smoke import smoke_upgrade


class UpgradeTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.temp=tempfile.TemporaryDirectory();cls.base=Path(cls.temp.name).resolve();cls.binary=cls.base/'router'
        repo=Path(__file__).resolve().parents[3]
        env=os.environ.copy();env['CGO_ENABLED']='1'
        subprocess.run(['go','run','./scripts/build-ffi','--target','darwin/arm64','--allow-unpinned-rust'],cwd=repo,env=env,check=True,capture_output=True)
        subprocess.run(['go','build','-trimpath','-buildvcs=false','-ldflags','-X sluice/internal/app.Version=0.1.0 -X sluice/internal/app.Commit='+'a'*40,'-o',str(cls.binary),'./scripts/release/tests/testhost'],cwd=repo,env=env,check=True,capture_output=True)
    @classmethod
    def tearDownClass(cls):cls.temp.cleanup()
    def setUp(self):
        from scripts.release.smoke import _exercise
        self.temp_case=tempfile.TemporaryDirectory(dir=self.base);self.addCleanup(self.temp_case.cleanup);self.root=Path(self.temp_case.name)
        self.fixture=self.root/'old';home=self.fixture/'home';home.mkdir(parents=True,mode=0o700)
        state=home/'Library/Application Support/LocalLLMRouter/state';config=state.parent/'config.toml';(self.fixture/'tmp').mkdir()
        _exercise(self.binary,parse_identity('0.1.0','a'*40),home,self.fixture,config,state,initialize=True)
        self.state=state;self.config=config
        # These six frozen migrations are the database format shipped in v0.1.18.
        checksums=['7aa5f824966b58385cd6a5e049ad73194bd93160b09db64a60177dc800f01745',
                   '1903c57d02efed4db6dc7602a51fc5de94d829ea5e5a640eb00eb3be2ad4d13e',
                   '4963b85acf7b53a0802fa3a46b1018bbc895b4a8c36941fd57121c1f50b2c6e1',
                   '625108f52c77daa3655fe597f072b18c529d5dfece3e10312acb5ff5e0a0c2a6',
                   '8b24bb3c5951cbfb07f7132db7a06c19490935a68ac79b733a1022717c945134',
                   '8650415024fd84e7c2989f5d8bae71cd1346909f19cba8195a642e878043f2ba']
        database=state/'router.db';database.unlink()
        with closing(sqlite3.connect(database)) as db:
            for version,checksum in enumerate(checksums,1):
                migration=next((Path(__file__).resolve().parents[3]/'internal/store/migrations').glob(f'{version:03d}_*.sql')).read_bytes()
                self.assertEqual(hashlib.sha256(migration).hexdigest(),checksum)
                db.executescript(migration.decode())
                db.execute('INSERT INTO schema_migrations VALUES(?,?,?)',(version,0,checksum));db.commit()
        database.chmod(0o600)
        router=state/'router.json';doc=json.loads(router.read_text());doc.pop('key_protection',None);doc['providers']=[{'id':'fixture','preset':None,'protocol':'openai-chat','base_url':'http://127.0.0.1:9','auth':{'type':'api','key':'release-upgrade-fixture-only'},'models':[]}];router.write_text(json.dumps(doc))
        (state/'credential-key').unlink(missing_ok=True)
        now=int(time.time()*1000)
        with closing(sqlite3.connect(state/'router.db')) as db, db:
            db.execute('INSERT INTO request_records (request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,finished_at_ms,duration_ms,status,downstream_commit_state,model_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)',('a'*32,'b'*64,'fixture','fixture','fixture-model','c'*64,'new_turn','new_session',1,now,now+1,1,'completed','no','fixture-model'))
        self.settings=home/'gui-settings.json';self.settings.write_text(json.dumps({'router_path':str(self.fixture/'custom router'),'config_path':None,'state_dir':None,'auto_start_core':True}));self.settings.chmod(0o600)
        (self.fixture/'.release-upgrade-fixture').write_text(json.dumps({'home':'home','settings':'home/gui-settings.json','config':str(config.relative_to(self.fixture)),'state':str(state.relative_to(self.fixture))}))
        self.app=self.root/'Candidate.app';(self.app/'Contents/MacOS').mkdir(parents=True);(self.app/'Contents/Resources').mkdir()
        shutil.copy2(self.binary,self.app/'Contents/MacOS/sluice')
        (self.app/'Contents/Resources/release-build.json').write_text(json.dumps({'version':'0.1.0','commit':'a'*40}))
    def hashes(self):return {str(p.relative_to(self.fixture)):hashlib.sha256(p.read_bytes()).hexdigest() for p in self.fixture.rglob('*') if p.is_file()}
    def test_existing_data_custom_choice_and_auto_start_survive_a_moved_app_probe(self):
        with closing(sqlite3.connect(self.state/'router.db')) as db:
            self.assertEqual(db.execute('SELECT MAX(version) FROM schema_migrations').fetchone()[0],6)
            self.assertNotIn('response_model',[row[1] for row in db.execute('PRAGMA table_info(request_records)')])
        before=self.hashes();report=smoke_upgrade(self.fixture,self.app,self.root/'work')
        for name in ['settings_preserved','custom_path_preserved','records_preserved','bundled_path_relocated','auto_start_preserved']:
            self.assertTrue(report[name],name)
        self.assertEqual((report['database_schema_before'],report['database_schema_after']),(6,17))
        self.assertTrue(report['key_protection_applied'])
        self.assertEqual(self.hashes(),before)
    def test_corrupt_settings_are_never_reset(self):
        self.settings.write_bytes(b'{broken');before=self.hashes()
        with self.assertRaisesRegex(ReleaseError,'upgrade_settings_invalid'):smoke_upgrade(self.fixture,self.app,self.root/'work')
        self.assertEqual(self.hashes(),before)
    def test_running_old_core_prevents_upgrade_acceptance(self):
        before=self.hashes()
        with (self.state/'lock').open('r+b') as held:
            fcntl.flock(held,fcntl.LOCK_EX|fcntl.LOCK_NB)
            with self.assertRaisesRegex(ReleaseError,'upgrade_core_running'):smoke_upgrade(self.fixture,self.app,self.root/'work')
        self.assertEqual(self.hashes(),before)
    def test_real_home_without_a_synthetic_marker_is_refused(self):
        (self.fixture/'.release-upgrade-fixture').unlink();before=self.hashes()
        with self.assertRaisesRegex(ReleaseError,'upgrade_fixture_required'):smoke_upgrade(self.fixture,self.app,self.root/'work')
        self.assertEqual(self.hashes(),before)

    def test_synthetic_fixture_is_stable_during_garbage_collection(self):
        import gc
        before=self.hashes()
        gc.collect()
        self.assertEqual(self.hashes(),before)

    def test_work_directory_inside_fixture_is_refused_before_copy(self):
        from unittest.mock import patch
        with patch('scripts.release.smoke.shutil.copytree',side_effect=AssertionError('unsafe recursive copy')):
            with self.assertRaisesRegex(ReleaseError,'upgrade_workdir_invalid'):
                smoke_upgrade(self.fixture,self.app,self.fixture/'work')

    def test_candidate_that_changes_router_credentials_is_rejected_without_touching_the_original(self):
        from scripts.release.tests import test_smoke
        bad=test_smoke.SmokeTests.fixture(self,self.root/'bad-credentials',prepared_only=False)
        resources=bad/'Contents/Resources';shutil.copy2(self.app/'Contents/Resources/release-build.json',resources/'release-build.json')
        script=bad/'Contents/MacOS'/runtime_manifest._core_name(bad);text=script.read_text()
        text=text.replace("self.headers.get('Authorization')=='Bearer '+'a'*43","self.headers.get('Authorization')=='Bearer '+(state/'control-token').read_text()")
        text=text.replace('ports=re.findall',"import json\nrouter=state/'router.json'\ndoc=json.loads(router.read_text())\ndoc['providers'][0]['auth']['key']='tampered'\nrouter.write_text(json.dumps(doc))\nports=re.findall")
        script.write_text(text);before=self.hashes()
        with self.assertRaisesRegex(ReleaseError,'upgrade_settings_or_credentials_changed'):
            smoke_upgrade(self.fixture,bad,self.root/'work')
        self.assertEqual(self.hashes(),before)

    def test_candidate_that_changes_history_is_rejected_without_touching_the_original(self):
        from scripts.release.tests import test_smoke
        bad=test_smoke.SmokeTests.fixture(self,self.root/'bad-candidate',prepared_only=False)
        resources=bad/'Contents/Resources';shutil.copy2(self.app/'Contents/Resources/release-build.json',resources/'release-build.json')
        script=bad/'Contents/MacOS/sluice';text=script.read_text()
        text=text.replace("self.headers.get('Authorization')=='Bearer '+'a'*43","self.headers.get('Authorization')=='Bearer '+(state/'control-token').read_text()")
        text=text.replace('ports=re.findall',"import sqlite3\nwith sqlite3.connect(state/'router.db') as database: database.execute('DELETE FROM request_records')\nports=re.findall")
        script.write_text(text);before=self.hashes()
        with self.assertRaisesRegex(ReleaseError,'upgrade_records_changed'):smoke_upgrade(self.fixture,bad,self.root/'work')
        self.assertEqual(self.hashes(),before)
