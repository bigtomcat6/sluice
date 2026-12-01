"""Exercise existing Core selection API at observed, reproducible boundaries."""
import http.client
import json
import time
from .contract import LiveError,private_read,strict_json
from .evidence import EventCollector
from .runner import run_cli_stage,stage_ok,terminal_snapshot,validate_stage_records

def select_provider(control_port,token,endpoint,provider,deadline):
    detected=time.time();c=None
    try:
        left=min(5,deadline-time.monotonic())
        if left<=0: raise LiveError('switch_deadline')
        c=http.client.HTTPConnection('127.0.0.1',control_port,timeout=left)
        c.request('POST','/api/v3/endpoints/'+endpoint+'/selection',json.dumps({'provider':provider}),{'Authorization':'Bearer '+token,'Content-Type':'application/json'})
        r=c.getresponse();v=strict_json(r.read(4097),4096)
        if r.status!=200 or v.get('current')!=provider or v.get('endpoint')!=endpoint or type(v.get('generation')) is not int: raise LiveError('switch_failed')
        return {'trigger':'between_turns','previous':v['previous'],'current':v['current'],'generation':v['generation'],'detected_at':detected,'confirmed_at':time.time(),'ok':True}
    except (OSError,http.client.HTTPException,KeyError,TypeError,ValueError): raise LiveError('switch_failed') from None
    finally:
        if c: c.close()

def execute_switch_case(plan,fixture,gateway,deadline):
    collector=EventCollector(plan.case['marker']);fixture.collector=collector;fixture.stage_results=[];codes=[];fixture.cli_exit_codes=codes
    a,b=plan.providers;case=plan.case['id'];token=private_read(fixture.state/'control-token').decode().strip()
    if case in ('switch-stream','switch-tools'):
        trigger='text' if case=='switch-stream' else 'tool'
        def switch():
            e=select_provider(fixture.control_port,token,'test',b['id'],deadline);e['trigger']=trigger;return e
        gateway.arm_switch_trigger(trigger,switch)
    for index,prompt in enumerate(plan.case['prompts']):
        if index: collector.begin_stage()
        before=len(collector.events);g_before=len(gateway.events)
        code=run_cli_stage(plan,fixture,collector,prompt,deadline);codes.append(code)
        ok=code==0 and stage_ok(collector.events[before:],gateway.events[g_before:])
        if ok:
            snapshot=terminal_snapshot(fixture,token,gateway,deadline)
            wanted=([a['id'],b['id'],a['id']] if case=='switch-context' else [a['id'],b['id']] if case=='switch-stream' else [a['id'],a['id'],b['id']])[:len(gateway.events)]
            ok=validate_stage_records(plan,snapshot,gateway.events,wanted)
            if index: ok=ok and all(e.get('history_marker') for e in gateway.events[g_before:])
            if index==0 and case=='switch-tools':
                ok=ok and any(e.get('read_completed') for e in collector.events) and len(gateway.events)==2
                rows=sorted(snapshot.get('recent_requests',[]),key=lambda r:r.get('started_at',''))
                ok=ok and len(rows)==2 and rows[1].get('turn')=='continuation' and rows[1].get('decision')=='turn_continuation'
            if case!='switch-context' and index==0: ok=ok and len(gateway.switch_events)==1
        fixture.stage_results.append(bool(ok))
        if not ok: gateway.failed=True;break
        if case=='switch-context' and index<2:
            gateway.switch_events.append(select_provider(fixture.control_port,token,'test',b['id'] if index==0 else a['id'],deadline))
        elif index==0 and len(gateway.switch_events)!=1: gateway.failed=True;break
    return codes
