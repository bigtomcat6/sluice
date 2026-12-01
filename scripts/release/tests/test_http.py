import hashlib
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch
from scripts.release.contract import ReleaseError
from scripts.release.http import CurlTransport,MAX_REDIRECT_BYTES
from scripts.release.signing import CommandFailed


class HttpTests(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();self.addCleanup(self.temp.cleanup);self.work=Path(self.temp.name)
        self.received=[];self.target='';lab=self
        class Handler(BaseHTTPRequestHandler):
            def _send_chunked(self,total,block_byte=b'Z'):
                # Lazy body: a client that aborts at its byte cap stops the send.
                self.send_response(200);self.send_header('Transfer-Encoding','chunked');self.end_headers()
                try:
                    for _ in range(total//65536):
                        self.wfile.write(b'10000\r\n'+block_byte*65536+b'\r\n')
                    self.wfile.write(b'0\r\n\r\n')
                except (BrokenPipeError,ConnectionResetError):pass
            def do_GET(self):
                lab.received.append((self.path,self.headers.get('Authorization'),self.headers.get('X-Curlrc')))
                if self.path.split('?',1)[0]=='/slow':
                    time.sleep(.8);self.send_response(200);self.end_headers()
                    try:self.wfile.write(b'late')
                    except BrokenPipeError:pass
                    return
                if self.path=='/redirect':self.send_response(302);self.send_header('Location',lab.target);self.end_headers();return
                if self.path=='/redirect-large':
                    # A redirect body is not the final payload: it may exceed
                    # the caller's pinned asset size without failing the hop.
                    body=b'R'*4096
                    self.send_response(302);self.send_header('Location',lab.target);self.send_header('Content-Length',str(len(body)));self.end_headers()
                    try:self.wfile.write(body)
                    except (BrokenPipeError,ConnectionResetError):pass
                    return
                if self.path=='/redirect-oversize':
                    # The final body exceeds the pin and then stalls, so the
                    # exact-cap abort happens while curl is still running.
                    self.send_response(302);self.send_header('Location',lab.drip);self.end_headers();return
                if self.path=='/redirect-huge':
                    # No length: curl's --max-filesize cannot see this body, so
                    # the transport's own redirect cap must abort it.
                    body=b'H'*(MAX_REDIRECT_BYTES+1)
                    self.send_response(302);self.send_header('Location',lab.target);self.send_header('Transfer-Encoding','chunked');self.end_headers()
                    try:self.wfile.write(('%x'%len(body)).encode()+b'\r\n'+body+b'\r\n0\r\n\r\n')
                    except (BrokenPipeError,ConnectionResetError):pass
                    return
                if self.path=='/chunked':self._send_chunked(64*1024*1024);return
                if self.path=='/drip':
                    # One byte over the cap, then no further traffic or EOF.
                    self.send_response(200);self.send_header('Transfer-Encoding','chunked');self.end_headers()
                    try:self.wfile.write(b'1001\r\n'+b'D'*4097+b'\r\n');time.sleep(4)
                    except (BrokenPipeError,ConnectionResetError):pass
                    return
                if self.path=='/exact':
                    body=b'E'*4096
                    self.send_response(200);self.send_header('Transfer-Encoding','chunked');self.end_headers()
                    self.wfile.write(b'1000\r\n'+body+b'\r\n0\r\n\r\n')
                    return
                if self.path=='/large':
                    self.send_response(200);self.send_header('Content-Length',str(8*1024*1024));self.end_headers()
                    try:
                        for _ in range(128):self.wfile.write(b'Z'*65536)
                    except (BrokenPipeError,ConnectionResetError):pass
                    return
                self.send_response(200);self.end_headers();self.wfile.write(b'ok')
            def log_message(self,*args):pass
        self.servers=[]
        for _ in range(2):
            server=ThreadingHTTPServer(('127.0.0.1',0),Handler);self.servers.append(server)
            threading.Thread(target=server.serve_forever,daemon=True).start();self.addCleanup(server.server_close);self.addCleanup(server.shutdown)
        self.base=f'http://127.0.0.1:{self.servers[0].server_port}'
        self.target=f'http://127.0.0.1:{self.servers[1].server_port}/destination'
        self.drip=f'http://127.0.0.1:{self.servers[1].server_port}/drip'
        self.transport=CurlTransport(self.work,allow_http_loopback=True)

    def _fake_curl(self,calls):
        def run(args,*,input=None,timeout=60,max_output=262144,env=None,cwd=None):
            calls.append(args)
            Path(args[args.index('--dump-header')+1]).write_bytes(b'HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n')
            Path(args[args.index('--output')+1]).write_bytes(b'ok')
            return subprocess.CompletedProcess(args,0,b'200',b'')
        return run

    def test_redirect_never_forwards_bearer_to_asset_host(self):
        response=self.transport.request('GET',self.base+'/redirect',headers={'Authorization':'Bearer public-fixture'})
        self.assertEqual(response.body,b'ok')
        self.assertEqual(self.received,[('/redirect','Bearer public-fixture',None),('/destination',None,None)])

    def test_pinned_redirect_body_is_capped_separately_from_the_final_payload(self):
        # A redirect body may exceed the tiny pinned checksum size, but the
        # final payload must still fit the exact pin.
        self.assertEqual(self.transport.request('GET',self.base+'/redirect-large',headers={},max_bytes=2).body,b'ok')
        destination=self.work/'redirected.dmg'
        response=self.transport.request('GET',self.base+'/redirect-large',headers={},download_path=destination,max_bytes=2)
        self.assertEqual((response.status,response.body,destination.read_bytes()),(200,b'',b'ok'))
        oversized=self.work/'oversized.dmg';start=time.monotonic()
        with self.assertRaisesRegex(ReleaseError,'http_response_too_large'):
            self.transport.request('GET',self.base+'/redirect-oversize',headers={},download_path=oversized,max_bytes=4096)
        self.assertLess(time.monotonic()-start,3);self.assertFalse(oversized.exists())
        with self.assertRaisesRegex(ReleaseError,'http_response_too_large'):
            self.transport.request('GET',self.base+'/redirect-huge',headers={},max_bytes=2)

    def test_final_hash_streaming_does_not_buffer_dmg(self):
        destination=self.work/'large.dmg';original=Path.read_bytes
        def read(path):
            if path.suffix=='.dmg':raise AssertionError('buffered DMG')
            return original(path)
        with patch.object(Path,'read_bytes',read):
            response=self.transport.request('GET',self.base+'/large',headers={},download_path=destination)
        self.assertEqual(response.body,b'');self.assertEqual(destination.stat().st_size,8*1024*1024)
        with destination.open('rb') as stream:
            digest=hashlib.sha256()
            for block in iter(lambda:stream.read(65536),b''):digest.update(block)
        self.assertEqual(digest.hexdigest(),hashlib.sha256(b'Z'*(8*1024*1024)).hexdigest())

    def test_mutually_exclusive_input_and_injected_header_fail_before_request(self):
        for args in [{'body':b'{}','upload_path':self.work/'file'}, {'headers':{'Authorization':'Bearer x\nX-Injected: yes'}}]:
            with self.assertRaises(ReleaseError):self.transport.request('POST',self.base,**({'headers':{}}|args))
        self.assertEqual(self.received,[])

    def test_user_curlrc_is_disabled(self):
        import os
        (self.work/'.curlrc').write_text('header = "X-Curlrc: forbidden"\n')
        with patch.dict(os.environ,{'HOME':str(self.work),'CURL_HOME':str(self.work)}):self.transport.request('GET',self.base,headers={})
        self.assertIsNone(self.received[0][2])

    def test_loopback_fault_tests_bypass_the_cloud_proxy(self):
        import os
        with patch.dict(os.environ,{'http_proxy':'http://127.0.0.1:9','HTTP_PROXY':'http://127.0.0.1:9','NO_PROXY':'','no_proxy':''}):
            self.assertEqual(self.transport.request('GET',self.base,headers={}).status,200)

    def test_remaining_budget_bounds_actual_http_and_removes_partial_download(self):
        self.transport.set_deadline(time.monotonic,time.monotonic()+.2)
        target=self.work/'late.dmg';start=time.monotonic()
        with self.assertRaises(ReleaseError):self.transport.request('GET',self.base+'/slow',headers={},download_path=target)
        self.assertLess(time.monotonic()-start,.7);self.assertFalse(target.exists())
        count=len(self.received)
        with self.assertRaisesRegex(ReleaseError,'http_deadline_exceeded'):self.transport.request('GET',self.base,headers={})
        self.assertEqual(len(self.received),count)

    def test_per_request_limit_bounds_streamed_and_buffered_bytes_without_content_length(self):
        bounded=self.work/'bounded.dmg'
        with self.assertRaisesRegex(ReleaseError,'http_response_too_large'):
            self.transport.request('GET',self.base+'/chunked',headers={},download_path=bounded,max_bytes=65536)
        self.assertFalse(bounded.exists())
        with self.assertRaisesRegex(ReleaseError,'http_response_too_large'):
            self.transport.request('GET',self.base+'/chunked',headers={},max_bytes=65536)
        exact=self.work/'exact.dmg'
        response=self.transport.request('GET',self.base+'/exact',headers={},download_path=exact,max_bytes=4096)
        self.assertEqual((response.status,exact.stat().st_size,exact.read_bytes()),(200,4096,b'E'*4096))
        self.assertEqual(self.transport.request('GET',self.base+'/exact',headers={},max_bytes=4096).body,b'E'*4096)

    def test_absent_content_length_is_aborted_during_transfer(self):
        # /drip never finishes its chunked body. A post-transfer size check
        # would block until the server closes after 4s.
        destination=self.work/'drip.dmg';start=time.monotonic()
        with self.assertRaisesRegex(ReleaseError,'http_response_too_large'):
            self.transport.request('GET',self.base+'/drip',headers={},download_path=destination,max_bytes=4096)
        self.assertLess(time.monotonic()-start,3)
        self.assertFalse(destination.exists())
        with self.assertRaisesRegex(ReleaseError,'http_response_too_large'):
            self.transport.request('GET',self.base+'/drip',headers={},max_bytes=4096)

    def test_invalid_per_request_limits_fail_before_transport(self):
        count=len(self.received);destination=self.work/'invalid.dmg'
        cases=[({'download_path':destination},value) for value in [0,-1,True,1.5,1024*1024*1024+1]]
        cases+=[({},value) for value in [0,-1,True,1.5,2*1024*1024+1]]
        for kwargs,value in cases:
            with self.subTest(value=value,kwargs=kwargs),self.assertRaisesRegex(ReleaseError,'http_limit_invalid'):
                self.transport.request('GET',self.base,headers={},max_bytes=value,**kwargs)
        self.assertEqual(len(self.received),count);self.assertFalse(destination.exists())

    def test_pinned_chunked_transfers_work_when_curl_lacks_in_transfer_abort(self):
        popen=subprocess.Popen;children=[];calls=[]
        def legacy_curl(args,**kwargs):
            calls.append(args)
            if args[1]=='--version':
                return popen([sys.executable,'-c','print("curl 7.88.1 (fixture)")'],**kwargs)
            # Run real curl against loopback, disabling its modern in-transfer
            # feature to model pre-8.4 curl on these lengthless responses.
            index=args.index('--max-filesize')
            child=popen(args[:index]+args[index+2:],**kwargs);children.append(child)
            return child
        target=self.work/'old.dmg'
        with patch.object(subprocess,'Popen',side_effect=legacy_curl):
            self.assertEqual(self.transport.request('GET',self.base,headers={}).body,b'ok')
            self.assertEqual(self.transport.request('GET',self.base+'/exact',headers={},max_bytes=4096).body,b'E'*4096)
            start=time.monotonic()
            with self.assertRaisesRegex(ReleaseError,'http_response_too_large'):
                self.transport.request('GET',self.base+'/drip',headers={},download_path=target,max_bytes=4096)
            self.assertLess(time.monotonic()-start,3)
        self.assertTrue(all(child.returncode is not None for child in children))
        self.assertFalse(any('--version' in call for call in calls))
        self.assertFalse(target.exists())

    def test_defaults_keep_unrelated_callers(self):
        calls=[];fake=self._fake_curl(calls)
        with patch('scripts.release.http.command',side_effect=fake):
            self.assertEqual(self.transport.request('POST',self.base,headers={},body=b'{}').body,b'ok')
            self.transport.request('GET',self.base,headers={},download_path=self.work/'default.dmg')
        self.assertEqual([call[call.index('--max-filesize')+1] for call in calls if '--max-filesize' in call],
                         ['2097152','1073741824'])

    def test_size_abort_is_reported_only_for_a_pinned_request(self):
        with self.assertRaisesRegex(ReleaseError,'http_response_too_large'):
            self.transport.request('GET',self.base+'/large',headers={},download_path=self.work/'pinned',max_bytes=4096)
        def run(args,*,input=None,timeout=60,max_output=262144,env=None,cwd=None):
            raise CommandFailed(63,b'curl: (63) Maximum file size exceeded')
        with patch('scripts.release.http.command',side_effect=run):
            with self.assertRaisesRegex(ReleaseError,'http_transport_error'):
                self.transport.request('GET',self.base,headers={})
        self.assertFalse((self.work/'pinned').exists())

    def test_pinned_redirect_and_timeout_do_not_disclose_credentials_or_signed_url(self):
        self.target+='?signature=synthetic-url-fixture'
        popen=subprocess.Popen;calls=[];children=[]
        def launch(args,**kwargs):
            calls.append(args);child=popen(args,**kwargs);children.append(child)
            return child
        target=self.work/'timeout.dmg'
        headers={'Authorization':'Bearer synthetic-auth-fixture'}
        with patch.object(subprocess,'Popen',side_effect=launch):
            self.assertEqual(self.transport.request('GET',self.base+'/redirect',headers=headers,max_bytes=2).body,b'ok')
            self.transport.set_deadline(time.monotonic,time.monotonic()+.2)
            start=time.monotonic()
            with self.assertRaises(ReleaseError) as caught:
                self.transport.request('GET',self.base+'/slow?signature=synthetic-url-fixture',
                                       headers=headers,download_path=target,max_bytes=2)
            self.assertLess(time.monotonic()-start,.7)
        self.assertEqual(str(caught.exception),'http_transport_error')
        self.assertEqual(self.received[:2],[('/redirect','Bearer synthetic-auth-fixture',None),
                                          ('/destination?signature=synthetic-url-fixture',None,None)])
        self.assertTrue(all(child.returncode is not None for child in children))
        self.assertFalse(target.exists())
        self.assertNotIn('synthetic-auth-fixture',str(calls));self.assertNotIn('synthetic-url-fixture',str(calls))

    def test_transport_errors_do_not_echo_url_or_credentials(self):
        def run(args,*,input=None,timeout=60,max_output=262144,env=None,cwd=None):
            raise CommandFailed(1,b'curl: https://example.invalid/ Authorization: Bearer public-fixture')
        with patch('scripts.release.http.command',side_effect=run):
            with self.assertRaises(ReleaseError) as caught:
                self.transport.request('GET',self.base+'/private',headers={'Authorization':'Bearer public-fixture'})
        self.assertEqual(caught.exception.code,'http_transport_error')
        self.assertEqual(str(caught.exception),'http_transport_error')
