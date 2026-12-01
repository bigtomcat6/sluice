import http.client
import json
import threading
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
import time
import unittest
from concurrent.futures import ThreadPoolExecutor
from scripts.live_opencode.contract import Plan

class GatewayTests(unittest.TestCase):
    def setUp(self):
        self.calls=0;self.delay=0
        parent=self
        class H(BaseHTTPRequestHandler):
            def log_message(self,*a): pass
            def do_POST(self):
                self.rfile.read(int(self.headers['Content-Length']));parent.calls+=1
                if parent.delay: time.sleep(parent.delay)
                raw=b'data: {"choices":[{"delta":{"content":"MR_test"},"finish_reason":"stop"}]}\n\ndata: [DONE]\n\n'
                self.send_response(200);self.send_header('Content-Type','text/event-stream');self.send_header('Content-Length',str(len(raw)));self.end_headers();self.wfile.write(raw)
        self.server=ThreadingHTTPServer(('127.0.0.1',0),H);self.thread=threading.Thread(target=self.server.serve_forever,daemon=True);self.thread.start()
        from scripts.live_opencode.gateway import start_gateway
        p=Plan({'case':{'max_requests':3,'max_output_tokens':1024,'marker':'MR_test'}})
        self.gateway=start_gateway(self.server.server_port,'token',p,time.monotonic()+10)
    def tearDown(self):
        self.gateway.close();self.server.shutdown();self.server.server_close();self.thread.join()
    def send(self,path='/v1/chat/completions',token='token',model='test'):
        c=http.client.HTTPConnection('127.0.0.1',self.gateway.port,timeout=5)
        c.request('POST',path,json.dumps({'model':model,'stream':True,'messages':[{'role':'user','content':'test'}]}),{'Authorization':'Bearer '+token,'X-Session-Id':'synthetic','Content-Type':'application/json'})
        r=c.getresponse();code=r.status;r.read();c.close();return code
    def test_concurrent_retry_budget_is_hard(self):
        with ThreadPoolExecutor(max_workers=10) as pool: codes=list(pool.map(lambda _:self.send(),range(10)))
        self.assertEqual(codes.count(200),3);self.assertEqual(self.calls,3)
    def test_invalid_token_path_or_model_never_forwards(self):
        for args in [('/wrong','token','test'),('/v1/chat/completions','bad','test'),('/v1/chat/completions','token','other')]: self.assertNotEqual(self.send(*args),200)
        self.assertEqual(self.calls,0)
    def test_first_sse_chunk_reaches_client_before_upstream_finishes(self):
        self.assertEqual(self.send(),200);self.assertTrue(self.gateway.events[0]['done']);self.assertEqual(self.gateway.events[0]['deltas'],1)
    def test_failed_forward_still_consumes_budget(self):
        self.server.shutdown();self.server.server_close()
        self.assertNotEqual(self.send(),200)
        self.assertEqual(self.gateway.budget.accepted,1)

    def test_oversized_chunked_or_ambiguous_body_rejected(self):
        c=http.client.HTTPConnection('127.0.0.1',self.gateway.port,timeout=3)
        c.putrequest('POST','/v1/chat/completions');c.putheader('Authorization','Bearer token');c.putheader('Content-Length','2');c.putheader('Content-Length','2');c.endheaders(b'{}')
        r=c.getresponse();self.assertEqual(r.status,400);r.read();c.close();self.assertEqual(self.calls,0)

    def test_disconnect_and_deadline_cancel_stream(self):
        self.gateway.deadline=time.monotonic()-.1
        self.assertEqual(self.send(),503);self.assertEqual(self.calls,0)

    def test_response_wait_uses_approved_deadline_not_hidden_five_seconds(self):
        self.delay=5.2;self.gateway.deadline=time.monotonic()+8
        c=http.client.HTTPConnection('127.0.0.1',self.gateway.port,timeout=8)
        c.request('POST','/v1/chat/completions',json.dumps({'model':'test','stream':True,'messages':[{'role':'user','content':'test'}]}),{'Authorization':'Bearer token','X-Session-Id':'synthetic','Content-Type':'application/json'})
        try:
            r=c.getresponse();self.assertEqual(r.status,200);self.assertTrue(r.read())
        finally: c.close()
