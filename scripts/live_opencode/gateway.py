"""Fixed loopback proxy with atomic total-call budget and bounded relay."""
import hmac
import http.client
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
import json
import threading
import time
from .contract import LiveError,strict_json
from .evidence import SSECollector,session_ref

class Budget:
    def __init__(self,max_requests): self.maximum=max_requests;self.accepted=0;self.rejected=0;self.lock=threading.Lock()
    def reserve(self):
        with self.lock:
            if self.accepted>=self.maximum: self.rejected+=1;return False
            self.accepted+=1;return True

class Gateway:
    def __init__(self,router_port,token,plan,deadline):
        self.router_port=router_port;self.token=token;self.plan=plan;self.deadline=deadline
        self.budget=Budget(plan.case['max_requests']);self.events=[];self.lock=threading.Lock();self.connections=set();self.sockets=set();self.trigger=None;self.switch_events=[];self.failed=False
        owner=self
        class Handler(BaseHTTPRequestHandler):
            protocol_version='HTTP/1.1'
            def log_message(self,*args): pass
            def setup(self):
                super().setup();self.connection.settimeout(max(.1,min(5,owner.deadline-time.monotonic())))
            def do_POST(self): owner.handle(self)
            def do_GET(self): owner.handle(self)
        self.server=ThreadingHTTPServer(('127.0.0.1',0),Handler);self.server.daemon_threads=True
        self.port=self.server.server_port
        self.thread=threading.Thread(target=self.server.serve_forever,kwargs={'poll_interval':.05},daemon=True);self.thread.start()
    def arm_switch_trigger(self,kind,callback):
        with self.lock:
            if self.trigger: raise LiveError('switch_trigger_already_armed')
            self.trigger=(kind,callback)
    def reject(self,h,status):
        h.send_response(status);h.send_header('Content-Length','0');h.send_header('Connection','close');h.end_headers();h.close_connection=True
    def handle(self,h):
        conn=None;read_socket=None;event=None;response_started=False
        try:
            if self.failed or time.monotonic()>=self.deadline: return self.reject(h,503)
            if len(h.headers.get_all('Authorization',[]))!=1 or not hmac.compare_digest(h.headers.get('Authorization',''),'Bearer '+self.token): return self.reject(h,401)
            models=h.command=='GET' and h.path=='/v1/models'
            if not models and (h.command!='POST' or h.path!='/v1/chat/completions'): return self.reject(h,404)
            body=None;headers={'Authorization':'Bearer '+self.token,'Content-Type':'application/json'}
            if not models:
                lengths=h.headers.get_all('Content-Length',[])
                if h.headers.get_all('Transfer-Encoding') or len(lengths)!=1 or not lengths[0].isascii() or not lengths[0].isdigit(): return self.reject(h,400)
                size=int(lengths[0])
                if not 0<size<=1024*1024: return self.reject(h,413)
                body=h.rfile.read(size)
                if len(body)!=size: return self.reject(h,400)
                v=strict_json(body,1024*1024)
                if not isinstance(v,dict) or v.get('model')!='test' or not isinstance(v.get('messages'),list): return self.reject(h,400)
                ids=[]
                for name in ('X-Router-Session','X-Opencode-Session','X-Session-Affinity','X-Session-Id'):
                    values=h.headers.get_all(name,[])
                    if len(values)>1: return self.reject(h,400)
                    if values: ids.append(values[0]);headers[name]=values[0]
                if not ids or len(set(ids))!=1: return self.reject(h,400)
                if not self.budget.reserve(): self.failed=True;return self.reject(h,429)
                messages=v['messages'];marker=self.plan.case['marker']
                roles=[m.get('role') for m in messages if isinstance(m,dict)]
                # Assertions are retained, not prompts, IDs or tool results.
                history=json.dumps(messages[:-1],ensure_ascii=False)
                event={'index':self.budget.accepted,'session_ref':session_ref(ids[0]),'roles':roles,'history_marker':marker in history,'tool_result_marker':any(m.get('role')=='tool' and marker in str(m.get('content','')) for m in messages if isinstance(m,dict)),'stream':v.get('stream') is True,'status':None,'deltas':0,'done':False,'marker':False,'tool_calls':False,'finish_reason':None,'usage':None,'error':False,'started_at':time.time(),'ttft_ms':None}
                with self.lock: self.events.append(event)
            conn=http.client.HTTPConnection('127.0.0.1',self.router_port,timeout=max(.1,self.deadline-time.monotonic()))
            with self.lock: self.connections.add(conn)
            conn.request(h.command,h.path,body,headers)
            read_socket=conn.sock
            with self.lock: self.sockets.add(read_socket)
            r=conn.getresponse()
            if event: event['status']=r.status
            if r.status!=200: self.failed=True;return self.reject(h,r.status if 400<=r.status<600 else 502)
            response_started=True
            h.send_response(200);h.send_header('Content-Type',r.getheader('Content-Type','application/json'));h.send_header('Connection','close');h.end_headers();h.close_connection=True
            collector=SSECollector(self.plan.case['marker']);total=0
            if event: event.update(response_text='',response_text_truncated=False)
            while True:
                left=self.deadline-time.monotonic()
                if left<=0: raise LiveError('response_deadline')
                if read_socket: read_socket.settimeout(left)
                block=r.read1(16384)
                if not block: break
                total+=len(block)
                if total>8*1024*1024: raise LiveError('response_limit')
                if event and event['stream']:
                    observations=collector.feed(block)
                    event['response_text']=collector.content;event['response_text_truncated']=collector.content_truncated
                    for observation in observations:
                        event['deltas']+=observation.get('delta',0);event['done']|=observation.get('done',False);event['marker']|=observation.get('marker',False);event['tool_calls']|=observation.get('tool_calls',False)
                        if observation.get('delta') and event['ttft_ms'] is None: event['ttft_ms']=round((time.time()-event['started_at'])*1000,3)
                        if observation.get('usage'): event['usage']=observation['usage']
                        if observation.get('finish_reason'): event['finish_reason']=observation['finish_reason']
                        trigger=None
                        with self.lock:
                            if self.trigger and ((self.trigger[0]=='text' and observation.get('delta')) or (self.trigger[0]=='tool' and observation.get('finish_reason')=='tool_calls')): trigger=self.trigger;self.trigger=None
                        if trigger:
                            change=trigger[1]();self.switch_events.append(change)
                            if not change['ok']: raise LiveError('switch_failed')
                h.wfile.write(block);h.wfile.flush()
            if event:
                if collector.pending.strip(): raise LiveError('incomplete_sse')
                event['elapsed_ms']=round((time.time()-event['started_at'])*1000,3)
                if event['stream'] and not event['done']: raise LiveError('incomplete_sse')
        except (OSError,ValueError,TypeError,KeyError,http.client.HTTPException,LiveError):
            self.failed=True
            if event: event['error']=True
            if not response_started:
                try: self.reject(h,502)
                except OSError: pass
            h.close_connection=True
        finally:
            if conn:
                with self.lock:
                    self.connections.discard(conn);self.sockets.discard(read_socket)
                conn.close()
                if read_socket: read_socket.close()
    def close(self):
        self.failed=True;self.server.shutdown();self.server.server_close();self.thread.join(2)
        with self.lock:
            for s in list(self.sockets):
                if s:
                    try: s.shutdown(2)
                    except OSError: pass
                    s.close()
            for c in list(self.connections): c.close()
        end=time.monotonic()+2
        while self.connections and time.monotonic()<end: time.sleep(.01)
        return not self.connections and not self.thread.is_alive()

def start_gateway(router_port,token,plan,deadline): return Gateway(router_port,token,plan,deadline)
