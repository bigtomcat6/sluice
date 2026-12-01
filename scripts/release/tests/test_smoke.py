import json
from pathlib import Path
import sys
import tempfile
import unittest
from scripts.release.contract import parse_identity,ReleaseError
from scripts.release.smoke import smoke_app


class SmokeTests(unittest.TestCase):
    def fixture(self,root,bad=False,preparation='valid',prepared_only=True,core_name='sluice'):
        app=root/'Moved 中文 App.app';macos=app/'Contents/MacOS';macos.mkdir(parents=True)
        container='Sluice' if core_name=='sluice' else 'LocalLLMRouter'
        script=macos/core_name
        script.write_text('#!'+sys.executable+'\n'+r'''
import argparse,json,os,re,signal,sys,threading,time
import hashlib,shutil
from pathlib import Path
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
from socketserver import TCPServer
if sys.argv[1:3]==['supervise','bootstrap']:
 source=Path(sys.argv[sys.argv.index('--source-app')+1])/('Contents/MacOS/'+CORE_NAME)
 if PREPARATION_MODE=='refused':sys.exit(3)
 raw=source.read_bytes();digest=hashlib.sha256(raw).hexdigest();candidate_id='a'*40+'-'+digest
 build={'version':'0.1.0','commit':'a'*40,'binary_sha256':digest,'code_sha256':'c'*64,'build_id':candidate_id}
 if PREPARATION_MODE=='wrong-build':build['commit']='b'*40
 versions=Path(os.environ['HOME'])/'Library/Application Support'/CONTAINER/'runtime/versions'
 stage=versions/candidate_id;stage.mkdir(parents=True,mode=0o700)
 target=stage/CORE_NAME;target.write_bytes(raw);target.chmod(0o700)
 manifest=stage/'runtime-manifest.json';manifest.write_text(json.dumps({'build':build}));manifest.chmod(0o600)
 if PREPARATION_MODE=='wrong-hash':target.write_bytes(raw+b'\n# changed')
 if PREPARATION_MODE=='outside':target=source
 if PREPARATION_MODE=='symlink':target.unlink();target.symlink_to(source)
 if PREPARATION_MODE=='bad-manifest':manifest.write_text('{}')
 print(json.dumps({'candidate_id':candidate_id,'path':str(target),'manifest_path':str(manifest),'build':build,'auto_eligible':True}));sys.exit(0)
p=argparse.ArgumentParser();p.add_argument('--config');p.add_argument('--state-dir');p.add_argument('command');a=p.parse_args()
if a.command=='version':print('sluice 0.1.0 commit='+'a'*40+' built=fixture');sys.exit(0)
config=Path(a.config);state=Path(a.state_dir)
if a.command=='init':
 state.mkdir(parents=True,mode=0o700);config.parent.mkdir(parents=True,exist_ok=True)
 config.write_text('schema_version=4\n[server]\ndata_addr="127.0.0.1:8787"\ncontrol_addr="127.0.0.1:8788"\n');config.chmod(0o600)
 for name in ['data-token','control-token','session-hmac-key']:
  f=state/name;f.write_text(('a' if name=='control-token' else 'b')*(32 if name=='session-hmac-key' else 43));f.chmod(0o600)
 sys.exit(0)
if PREPARED_ONLY and Path(__file__).parent.parent.name!='versions':sys.exit(3)
ports=re.findall(r'127\.0\.0\.1:(\d+)',config.read_text())
class Handler(BaseHTTPRequestHandler):
 def do_GET(self):
  if self.path=='/healthz':body=b'ok'
  elif self.path=='/api/v3/snapshot' and self.headers.get('Authorization')=='Bearer '+'a'*43:
   body=json.dumps({'schema_version':3,'core':{'pid':os.getpid(),'version':VERSION,'commit':'a'*40}}).encode()
  else:self.send_response(401);self.end_headers();return
  self.send_response(200);self.send_header('Content-Length',str(len(body)));self.end_headers();self.wfile.write(body)
 def log_message(self,*args):pass
VERSION=BAD_VERSION
class LoopbackServer(ThreadingHTTPServer):
 def server_bind(self):
  TCPServer.server_bind(self)
  self.server_name='localhost';self.server_port=self.server_address[1]
servers=[LoopbackServer(('127.0.0.1',int(port)),Handler) for port in ports]
for server in servers:threading.Thread(target=server.serve_forever,daemon=True).start()
signal.signal(signal.SIGTERM,lambda *_:sys.exit(0))
while True:time.sleep(.05)
'''.replace('CORE_NAME',repr(core_name)).replace('CONTAINER',repr(container)).replace('BAD_VERSION',repr('WRONG' if bad else '0.1.0')).replace('PREPARATION_MODE',repr(preparation)).replace('PREPARED_ONLY',repr(prepared_only)))
        script.chmod(0o755)
        resources=app/'Contents/Resources';resources.mkdir()
        (resources/'core-runtime-contract.json').write_text(json.dumps({'version':'0.1.0','commit':'a'*40,'code_sha256':'c'*64}))
        return app

    def test_smoke_checks_authenticated_api_identity_health_and_normal_exit(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);app=self.fixture(root)
            report=smoke_app(app,parse_identity('0.1.0','a'*40),root/'work')
            for field in ['core_prepared','health','snapshot','normal_exit','private_state']:
                self.assertTrue(report[field],field)
            self.assertFalse((root/'work/home').exists())

    def test_legacy_core_name_and_container_remain_inspectable(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);app=self.fixture(root,core_name='router')
            report=smoke_app(app,parse_identity('0.1.0','a'*40),root/'work')
            self.assertTrue(report['core_prepared'])
            self.assertTrue(report['normal_exit'])

    def test_preparation_refusal_blocks_smoke_and_preserves_source(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);app=self.fixture(root,preparation='refused')
            source=app/'Contents/MacOS/sluice';before=source.read_bytes()
            with self.assertRaisesRegex(ReleaseError,'smoke_prepare_failed'):
                smoke_app(app,parse_identity('0.1.0','a'*40),root/'work')
            self.assertEqual(source.read_bytes(),before)
            self.assertEqual(list((root/'work').iterdir()),[])

    def test_unbound_prepared_candidate_is_never_executed(self):
        for mode in ['wrong-build','wrong-hash','outside','symlink','bad-manifest']:
            with self.subTest(mode=mode),tempfile.TemporaryDirectory() as tmp:
                root=Path(tmp);app=self.fixture(root,preparation=mode)
                source=app/'Contents/MacOS/sluice';before=source.read_bytes()
                with self.assertRaisesRegex(ReleaseError,'smoke_prepared_candidate_invalid'):
                    smoke_app(app,parse_identity('0.1.0','a'*40),root/'work')
                self.assertEqual(source.read_bytes(),before)
                self.assertEqual(list((root/'work').iterdir()),[])

    def test_preparation_reports_only_finite_staging_codes(self):
        from contextlib import redirect_stdout
        import io
        for raw,reason in [('sluice: runtime staging failed: source_invalid\n','source_invalid'),
                           ('router: runtime staging failed: source_invalid\n','source_invalid'),
                           ('sluice: platform_insecure_permissions: /private/secret\n','platform_insecure_permissions'),
                           ('router: platform_insecure_permissions: /private/secret\n','platform_insecure_permissions'),
                           ('router: runtime staging failed: private_secret\n','bootstrap_rejected'),
                           ('private credential and /private/path\n','bootstrap_rejected')]:
            with self.subTest(reason=reason),tempfile.TemporaryDirectory() as tmp:
                root=Path(tmp);app=self.fixture(root,preparation='refused')
                script=app/'Contents/MacOS/sluice'
                refusal="if 'refused'=='refused':sys.exit(3)"
                self.assertIn(refusal,script.read_text())
                script.write_text(script.read_text().replace(refusal,
                    "if 'refused'=='refused':sys.stderr.write("+repr(raw)+");sys.exit(3)"))
                output=io.StringIO()
                with redirect_stdout(output),self.assertRaisesRegex(ReleaseError,'smoke_prepare_failed'):
                    smoke_app(app,parse_identity('0.1.0','a'*40),root/'work')
                self.assertEqual(json.loads(output.getvalue()),
                    {'event':'smoke_prepare','status':'failed','exit':3,'reason':reason})
                self.assertNotIn('private_secret',output.getvalue())
                self.assertNotIn('/private/path',output.getvalue())

    def test_smoke_rejects_a_running_server_with_the_wrong_source_identity(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);app=self.fixture(root,True)
            with self.assertRaisesRegex(ReleaseError,'smoke_identity_mismatch'):
                smoke_app(app,parse_identity('0.1.0','a'*40),root/'work')

    def test_synthetic_loopback_fixture_does_not_require_reverse_dns(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);app=self.fixture(root)
            script=app/'Contents/MacOS/sluice'
            text=script.read_text().replace('ports=re.findall',
                "import socket\ndef dns_unavailable(*args):raise RuntimeError('reverse DNS unavailable')\nsocket.getfqdn=dns_unavailable\nports=re.findall")
            script.write_text(text)
            report=smoke_app(app,parse_identity('0.1.0','a'*40),root/'work')
            self.assertTrue(report['snapshot'])
            self.assertTrue(report['normal_exit'])

    def test_host_container_uses_exclusive_state_and_preserves_existing_data(self):
        from types import SimpleNamespace
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp).resolve();home=root/'account'
            parent=home/'Library/Application Support/Sluice'
            parent.mkdir(parents=True,mode=0o700)
            sentinel=parent/'existing';sentinel.write_bytes(b'preserved')
            app=self.fixture(root)
            with patch('scripts.release.smoke.pwd.getpwuid',return_value=SimpleNamespace(pw_dir=str(home))):
                report=smoke_app(app,parse_identity('0.1.0','a'*40),root/'work',host_container=True)
            self.assertTrue(report['normal_exit'])
            self.assertEqual(list(parent.iterdir()),[sentinel])
            self.assertEqual(sentinel.read_bytes(),b'preserved')

    def test_host_container_rejects_symlink_without_touching_target(self):
        from types import SimpleNamespace
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp).resolve();home=root/'account';home.mkdir()
            target=root/'target';target.mkdir();(home/'Library').symlink_to(target)
            with patch('scripts.release.smoke.pwd.getpwuid',return_value=SimpleNamespace(pw_dir=str(home))):
                with self.assertRaisesRegex(ReleaseError,'smoke_container_invalid'):
                    smoke_app(root/'unused',parse_identity('0.1.0','a'*40),root/'work',host_container=True)
            self.assertEqual(list(target.iterdir()),[])

    def test_redirect_is_refused_before_forwarding_the_bearer(self):
        import threading
        from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
        from scripts.release.smoke import _get
        received=[]
        class Destination(BaseHTTPRequestHandler):
            def do_GET(self):
                received.append(self.headers.get('Authorization'));self.send_response(200);self.end_headers();self.wfile.write(b'ok')
            def log_message(self,*args):pass
        destination=ThreadingHTTPServer(('127.0.0.1',0),Destination)
        class Redirect(BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(302);self.send_header('Location',f'http://127.0.0.1:{destination.server_port}/moved');self.end_headers()
            def log_message(self,*args):pass
        origin=ThreadingHTTPServer(('127.0.0.1',0),Redirect)
        for server in [destination,origin]:
            threading.Thread(target=server.serve_forever,daemon=True).start()
            self.addCleanup(server.server_close);self.addCleanup(server.shutdown)
        with self.assertRaisesRegex(ReleaseError,'smoke_redirect_refused'):
            _get(origin.server_port,'/api/v3/snapshot','public-fixture-token')
        self.assertEqual(received,[])
