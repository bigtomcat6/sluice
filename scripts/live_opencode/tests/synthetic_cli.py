"""Explicit offline qualification: actual CLI + packaged Core + local fake API.

Never reads dotenv or global auth/config/cache. No public live approval bypass.
"""
import argparse
import copy
import json
from pathlib import Path
import tempfile
import threading
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
from unittest.mock import patch
from scripts.live_opencode.contract import Plan,Authorization,digest
from scripts.live_opencode.plan import create_plan,capture_identity
from scripts.live_opencode.fixture import create_fixture
from scripts.live_opencode.runner import run_authorized
from scripts.live_opencode.report import evaluate

class FakeAPI:
    def __init__(self):
        self.plan=None;self.calls=[];self.tool=False;self.workdir=None;self.label="a";self.cache=0;self.wrong_marker=False
        owner=self
        class H(BaseHTTPRequestHandler):
            protocol_version='HTTP/1.1'
            def log_message(self,*a): pass
            def do_POST(self):
                body=json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                marker=owner.plan.case['marker'];messages=body['messages']
                owner.calls.append({'model':body['model'],'effort':body.get('reasoning_effort'),'history_marker':marker in json.dumps(messages[:-1]),'tool_result':any(x['role']=='tool' and marker in str(x.get('content','')) for x in messages),'tool_error_flags':{name:any(x['role']=='tool' and name.lower() in str(x.get('content','')).lower() for x in messages) for name in ('permission','rejected','external','not found','validation','filePath')}})
                toolcase=owner.plan.case['id'] in ('tools','switch-tools')
                first=toolcase and not owner.tool and owner.label=='a'
                if first:
                    owner.tool=True
                    delta={'tool_calls':[{'index':0,'id':'synthetic-read','type':'function','function':{'name':'read','arguments':json.dumps({'filePath':str(owner.workdir/'marker.txt')})}}]}
                    finish='tool_calls'
                else: delta={'content':'WRONG_MARKER' if owner.wrong_marker else marker,'reasoning_content':'SYNTHETIC_REASONING_DO_NOT_SAVE'};finish='stop'
                chunks=[{'choices':[{'index':0,'delta':{'role':'assistant'},'finish_reason':None}]}, {'choices':[{'index':0,'delta':delta,'finish_reason':None}]}, {'choices':[{'index':0,'delta':{'content':'\n'} if not first else {},'finish_reason':None}]},{'choices':[{'index':0,'delta':{},'finish_reason':finish}]}, {'choices':[],'usage':{'prompt_tokens':100,'completion_tokens':10,'prompt_tokens_details':{'cached_tokens':owner.cache}}}]
                raw=b''.join(b'data: '+json.dumps(v).encode()+b'\n\n' for v in chunks)+b'data: [DONE]\n\n'
                self.send_response(200);self.send_header('Content-Type','text/event-stream');self.send_header('Content-Length',str(len(raw)));self.end_headers();self.wfile.write(raw);self.wfile.flush()
        self.server=ThreadingHTTPServer(('127.0.0.1',0),H);self.thread=threading.Thread(target=self.server.serve_forever,daemon=True);self.thread.start()
    def close(self): self.server.shutdown();self.server.server_close();self.thread.join()

def main():
    parser=argparse.ArgumentParser();parser.add_argument('--package',type=Path,required=True);parser.add_argument('--opencode',type=Path,required=True);args=parser.parse_args()
    repo=Path(__file__).resolve().parents[3]
    identities=capture_identity(args.package,args.opencode)
    results=[]
    with tempfile.TemporaryDirectory(prefix='router-synthetic-') as tmp:
        sequence=[(provider,case,0) for provider in ('commandcode','deepseek') for case in ('smoke','stream','continuation','tools')]
        sequence += [('commandcode',case,cache) for case in ('switch-context','switch-stream','switch-tools') for cache in (0,25,None)]
        sequence += [('commandcode','smoke','diagnostic-failure')]
        basic_passes=0
        for provider,case,cache in sequence:
            advanced=case.startswith('switch-')
            if advanced and basic_passes!=8:
                print('advanced NOT_RUN: prerequisite_failed',flush=True);return 4
            fake_a,fake_b=FakeAPI(),FakeAPI();fake_b.label='b'
            try:
                from scripts.live_opencode.prerequisites import GateResult
                with patch('scripts.live_opencode.plan.capture_identity',return_value=identities),patch('scripts.live_opencode.prerequisites.check_prerequisites',return_value=GateResult(True,[],[])):
                    base=create_plan(repo,provider,case,args.package,args.opencode,Path(tmp)/'never-read.env',target_provider_id='deepseek' if advanced else None)
                data=copy.deepcopy(base.data)
                run=Path(tmp)/base.run_id;run.mkdir(mode=0o700);data['report_dir']=str(run)
                for p,fake in zip(data['providers'],(fake_a,fake_b)):
                    p['base_url']=f'http://127.0.0.1:{fake.server.server_port}/v1'
                data['digest']=digest({k:v for k,v in data.items() if k!='digest'});plan=Plan(data)
                fixture=create_fixture(plan,{p['key_env']:'synthetic-key' for p in plan.providers})
                for fake in (fake_a,fake_b): fake.plan=plan;fake.workdir=fixture.workdir;fake.cache=0 if cache=='diagnostic-failure' else cache;fake.wrong_marker=cache=='diagnostic-failure'
                evidence=run_authorized(plan,Authorization(plan.run_id,plan.digest),private_test_fixture=fixture)
                report=evaluate(plan,evidence);report['evidence_origin']='synthetic'
                if cache=='diagnostic-failure':
                    from scripts.live_opencode.diagnostics import replay
                    artifact=run/'failure-text.json'
                    ok=report['status']=='FAIL' and evidence.cleanup.ok and len(fake_a.calls)==1 and evidence.diagnostic_storage.get('saved') and artifact.is_file() and b'SYNTHETIC_REASONING_DO_NOT_SAVE' not in artifact.read_bytes() and replay(artifact)['stages'][0]['cli_assembled_marker'] is False
                    print(json.dumps({'diagnostic_failure_capture':'PASS' if ok else 'FAIL','request_count':len(fake_a.calls),'cleanup':evidence.cleanup.ok}),flush=True)
                    return 0 if ok else 4
                pairs=list(zip(plan.providers,(fake_a,fake_b)))
                wire_ok=all(c['effort']=='low' and c['model']==p['model'] for p,fake in pairs for c in fake.calls) and bool(fake_a.calls)
                print(json.dumps({'provider':provider,'case':case,'cache_mode':cache,'status':report['status'],'assertions':report['assertions'],'calls':[len(fake.calls) for p,fake in pairs],'wire_ok':wire_ok,'failure_code':report['failure_code'],'cli_exit_codes':evidence.cli_exit_codes}),flush=True)
                results.append(report['status']=='PASS' and wire_ok)
                if not results[-1]:
                    print('later scenarios NOT_RUN: prerequisite_failed',flush=True);return 4
                if not advanced: basic_passes+=1
            finally: fake_a.close();fake_b.close()
    return 0
if __name__=='__main__': raise SystemExit(main())
