from pathlib import Path
import tempfile
import json
import tomllib
import unittest
from unittest.mock import patch
from scripts.live_opencode.contract import Plan,LiveError

class FixtureTests(unittest.TestCase):
    def test_schema4_fixture_library_and_env_scope(self):
        from scripts.live_opencode.fixture import create_fixture
        providers=[{'id':'commandcode','key_env':'COMMANDCODE','model':'deepseek/deepseek-v4.1-flash','base_url':'http://127.0.0.1:19001/v1','context_limit':1000000,'output_limit':384000,'session_header':None}, {'id':'deepseek','key_env':'DEEPSEEK','model':'deepseek-flash','base_url':'http://[::1]:19002/v1','context_limit':1048576,'output_limit':393216,'session_header':None}]
        plan=Plan({'providers':providers,'case':{'max_output_tokens':1024,'marker':'synthetic'},'package_identity':{'core':{'path':'/private/fake-router'}},'opencode_identity':{'path':'/private/fake-opencode'}})
        with tempfile.TemporaryDirectory() as tmp, patch('scripts.live_opencode.fixture.LAB',Path(tmp),create=True):
            fixture=create_fixture(plan,{'COMMANDCODE':'TASK6_COMMAND_SENTINEL','DEEPSEEK':'TASK6_DEEPSEEK_SENTINEL'})
            self.check_fixture(fixture,providers)

    def check_fixture(self,fixture,providers):
        try:
            cfg=tomllib.loads(fixture.config.read_text())
            self.assertEqual(cfg['schema_version'],4)
            self.assertEqual(set(cfg),{'schema_version','server'})
            library=fixture.state/'router.json'
            self.assertEqual(json.loads(library.read_text()),{'version':1,'models':[{'id':'deepseek-v4.1-flash','context_limit':1000000,'output_limit':384000}],
                'providers':[{'id':p['id'],'preset':None,'base_url':p['base_url'],'auth':{'type':'env','env':p['key_env']},'models':[{'model':'deepseek-v4.1-flash','upstream':p['model']}]} for p in providers],
                'links':[{'id':'test','models':['deepseek-v4.1-flash'],'model':'deepseek-v4.1-flash','providers':['commandcode','deepseek'],'body':{'reasoning_effort':'low','max_tokens':1024}}],'retired':{'providers':[]}})
            self.assertEqual(library.stat().st_mode & 0o777,0o600)
            self.assertFalse((fixture.state/'accounts.json').exists())
            self.assertEqual(fixture.root.stat().st_mode & 0o777,0o700)
            self.assertEqual(fixture.config.stat().st_mode & 0o777,0o600)
            self.assertNotIn('ROUTER_TEST_CATALOG',fixture.router_env)
            self.assertNotIn('ROUTER_TEST_CATALOG',fixture.cli_env)
            for env,key in {'COMMANDCODE':'TASK6_COMMAND_SENTINEL','DEEPSEEK':'TASK6_DEEPSEEK_SENTINEL'}.items():
                self.assertEqual(fixture.router_env[env],key)
                self.assertNotIn(env,fixture.cli_env)
                self.assertNotIn(key,fixture.config.read_text()+library.read_text())
            self.assertTrue(all(str(fixture.root) in fixture.cli_env[k] for k in ('HOME','XDG_CONFIG_HOME','XDG_DATA_HOME','XDG_STATE_HOME')))
            self.assertEqual(fixture.cli_env['OPENCODE_DISABLE_PROJECT_CONFIG'],'1')
            conf=Path(fixture.cli_env['OPENCODE_CONFIG'])
            self.assertTrue(conf.is_relative_to(fixture.root))
            self.assertIn('opencode-config',conf.parts)
            self.assertNotEqual(conf.name,'opencode.json')
        finally:
            self.assertTrue(fixture.close())
        self.assertFalse(fixture.root.exists())
    def test_dotenv_never_executes_or_echoes_values(self):
        from scripts.live_opencode.dotenv import read_selected_key
        with tempfile.TemporaryDirectory() as tmp:
            p=Path(tmp)/'env'
            for value in ['OPENCODE=$(touch bad)','OPENCODE=`bad`','OPENCODE=${BAD}','OPENCODE=SECRET\nOPENCODE=OTHER','OPENCODE="bad', 'OPENCODE=bad secret']:
                p.write_text(value);p.chmod(0o600)
                with self.assertRaises(LiveError) as cm: read_selected_key(p,'OPENCODE')
                self.assertNotIn('SECRET',str(cm.exception))
            p.write_text('OPENCODE=\nCOMMANDCODE="literal-key"\nDEEPSEEK=\n')
            self.assertEqual(read_selected_key(p,'COMMANDCODE'),'literal-key')

    def test_dotenv_symlink_permissions_and_size_rejected(self):
        from scripts.live_opencode.dotenv import read_selected_key
        with tempfile.TemporaryDirectory() as tmp:
            p=Path(tmp)/'env';p.write_text('OPENCODE=x');p.chmod(0o644)
            with self.assertRaises(LiveError): read_selected_key(p,'OPENCODE')
            p.chmod(0o600);link=Path(tmp)/'link';link.symlink_to(p)
            with self.assertRaises(LiveError): read_selected_key(link,'OPENCODE')
            p.write_bytes(b'a'*65537)
            with self.assertRaises(LiveError): read_selected_key(p,'OPENCODE')

    def test_cli_env_excludes_provider_keys(self):
        from scripts.live_opencode.fixture import child_environment,render_router_config,render_opencode_config
        with tempfile.TemporaryDirectory() as tmp:
            env=child_environment(Path(tmp))
            self.assertTrue(all(k not in env for k in ('OPENCODE','COMMANDCODE','DEEPSEEK')))
            p=Plan({'providers':[{'id':'a','key_env':'OPENCODE','model':'flash','base_url':'https://example.invalid/v1','context_limit':10000,'session_header':None}], 'case':{'max_output_tokens':1024,'allow_read':False}})
            c=render_router_config(p,12345,12346,Path(tmp))
            self.assertEqual(set(tomllib.loads(c)),{'schema_version','server'})
            op=render_opencode_config(p,12347,Path(tmp)/'token',Path(tmp))
            self.assertEqual(op['provider']['sluice']['models']['test']['limit'],{'context':1000000,'output':384000})
            self.assertEqual(op['enabled_providers'],['sluice'])
            self.assertEqual(op['provider']['sluice']['options']['baseURL'],'http://127.0.0.1:12347/v1')
            self.assertNotIn('id',op['provider']['sluice']['models']['test'])
            self.assertEqual(op['model'],'sluice/test')
            self.assertEqual(op['permission']['*'],'deny')
    def test_read_permission_uses_cli_relative_fixture_path(self):
        from scripts.live_opencode.fixture import render_opencode_config
        p=Plan({'providers':[{'context_limit':10000}],'case':{'allow_read':True,'max_output_tokens':1024}})
        c=render_opencode_config(p,12345,Path('/tmp/token'),Path('/tmp/fixture'))
        self.assertEqual(c['permission']['read']['marker.txt'],'allow');self.assertEqual(c['permission']['read']['*'],'deny')
