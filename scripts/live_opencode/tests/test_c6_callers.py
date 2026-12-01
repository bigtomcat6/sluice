"""Component-only caller contracts. No Core, OpenCode, auth or global config."""
import http.client
import json
from pathlib import Path
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from scripts.live_opencode.contract import LiveError, Plan
from scripts.live_opencode.runner import fetch_snapshot, validate_ready, run_cli_stage
from scripts.live_opencode.switching import select_provider


class C6CallerTests(unittest.TestCase):
    def test_v3_snapshot_and_selection_wire_contract(self):
        requests=[]
        class Handler(BaseHTTPRequestHandler):
            def log_message(self,format,*args): pass
            def do_GET(self):
                requests.append((self.command,self.path,self.headers.get('Authorization'),None))
                self.respond({'api_version':3})
            def do_POST(self):
                body=json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                requests.append((self.command,self.path,self.headers.get('Authorization'),body))
                self.respond({'endpoint':'test','previous':'a','current':'b','generation':2})
            def respond(self,value):
                raw=json.dumps(value).encode()
                self.send_response(200);self.send_header('Content-Length',str(len(raw)));self.end_headers();self.wfile.write(raw)
        with ThreadingHTTPServer(('127.0.0.1',0),Handler) as server:
            thread=threading.Thread(target=server.serve_forever);thread.start()
            try:
                self.assertEqual(fetch_snapshot(server.server_port,'synthetic',time.monotonic()+5),{'api_version':3})
                self.assertTrue(select_provider(server.server_port,'synthetic','test','b',time.monotonic()+5)['ok'])
            finally: server.shutdown();thread.join()
        self.assertEqual(requests,[('GET','/api/v3/snapshot','Bearer synthetic',None),('POST','/api/v3/endpoints/test/selection','Bearer synthetic',{'provider':'b'})])

    def test_only_v3_ready_identity_and_initial_selection_are_accepted(self):
        plan=Plan({'package_identity':{'core':{'version':'v','commit':'c'}},'providers':[{'id':'a'}]})
        snapshot={'api_version':3,'core_build':{'version':'v','commit':'c'},'data_state':'ready','status':{'ready':True},'selections':[{'endpoint':'test','current':'a'}]}
        try: validate_ready(plan,snapshot)
        except LiveError as error: self.fail('valid v3 snapshot rejected: '+str(error))
        for change in ({'api_version':2},{'core_build':{'version':'other','commit':'c'}},{'data_state':'unavailable'},{'selections':[]}):
            with self.subTest(change=change), self.assertRaises(LiveError): validate_ready(plan,dict(snapshot,**change))

    def test_cli_command_has_explicit_isolated_config_and_route_model(self):
        from scripts.live_opencode.fixture import child_environment
        from scripts.live_opencode.evidence import EventCollector
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);env=child_environment(root)
            fixture=SimpleNamespace(opencode='/never-executed',workdir=root/'project',cli_env=env,stage_observations=[],diagnostic_stages=[],gateway=SimpleNamespace(events=[]))
            launched=[]
            class Child:
                def __init__(self,argv,cwd,environment,deadline,feed): launched.append((argv,cwd,dict(environment)))
                def start(self): return self
                def collect(self): return 0
                def stop(self,grace): return True
            with patch('scripts.live_opencode.runner.OwnedProcess',Child):
                self.assertEqual(run_cli_stage(Plan({'run_id':'synthetic'}),fixture,EventCollector('MR_x'),'prompt',time.monotonic()+5),0)
            argv,cwd,environment=launched[0]
            self.assertEqual(argv[argv.index('--model')+1],'sluice/test')
            self.assertEqual(argv[argv.index('--dir')+1],str(root/'project'))
            self.assertEqual(environment['OPENCODE_DISABLE_PROJECT_CONFIG'],'1')
            self.assertEqual(environment.get('OPENCODE_CONFIG'),str(root/'client-config/router-test.json'))

    def test_identity_probe_cannot_load_project_config_or_write_global_config(self):
        from scripts.live_opencode.plan import tool_identity
        with tempfile.TemporaryDirectory() as tmp, patch('scripts.live_opencode.fixture.LAB',Path(tmp),create=True):
            binary=Path(tmp)/'fake-executable';binary.write_bytes(b'not executed')
            def fake_run(argv,**kwargs):
                env=kwargs['env'];config=Path(env.get('OPENCODE_CONFIG','/missing-synthetic-config'))
                self.assertEqual(env.get('OPENCODE_DISABLE_PROJECT_CONFIG'),'1')
                self.assertIn('opencode-config',config.parts)
                self.assertEqual(json.loads(config.read_text()),{})
                self.assertEqual(kwargs.get('cwd'),env['HOME'])
                return SimpleNamespace(returncode=0,stdout=b'fake-version')
            with patch('scripts.live_opencode.plan.subprocess.run',side_effect=fake_run):
                self.assertEqual(tool_identity(binary,['--version'])['version_output'],'fake-version')

    def test_public_profiles_become_presets_with_explicit_model_mappings(self):
        from scripts.live_opencode.fixture import create_fixture
        providers=json.loads(Path('configs/live-opencode-profiles.json').read_text())
        plan=Plan({'providers':list(providers.values()),'case':{'max_output_tokens':1024,'marker':'synthetic'},'package_identity':{'core':{'path':'/fake'}},'opencode_identity':{'path':'/never-executed'}})
        with tempfile.TemporaryDirectory() as tmp, patch('scripts.live_opencode.fixture.LAB',Path(tmp),create=True):
            fixture=create_fixture(plan,{p['key_env']:'synthetic' for p in plan.providers})
            try:
                self.assertTrue((fixture.state/'router.json').is_file(),'schema-4 router library missing')
                library=json.loads((fixture.state/'router.json').read_text())
                self.assertEqual([p['preset'] for p in library['providers']],list(providers))
                self.assertTrue(all('base_url' not in p for p in library['providers']))
                self.assertEqual([p['models'] for p in library['providers']],[[{'model':'deepseek-v4.1-flash','upstream':p['model']}] for p in providers.values()])
            finally: self.assertTrue(fixture.close())
