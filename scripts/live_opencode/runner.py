"""The real CLI always targets a private, freshly initialized packaged Core."""
import http.client
import os
from pathlib import Path
import sys
import time
from .contract import CleanupResult,Evidence,LiveError,private_read,strict_json,atomic_json
from .dotenv import read_selected_key
from .fixture import create_fixture,render_opencode_config
from .gateway import start_gateway
from .evidence import EventCollector
from .diagnostics import observe_stage,save_failure
from .processes import OwnedProcess

SANDBOX='(version 1) (allow default) (deny network*) (allow network-outbound (remote ip "localhost:*")) (allow network-inbound (local ip "localhost:*"))'

def fetch_snapshot(control_port,token,deadline):
    c=http.client.HTTPConnection('127.0.0.1',control_port,timeout=max(.1,min(2,deadline-time.monotonic())))
    try:
        c.request('GET','/api/v3/snapshot',headers={'Authorization':'Bearer '+token})
        r=c.getresponse()
        if r.status!=200: raise LiveError('control_unavailable')
        return strict_json(r.read(512*1024+1),512*1024)
    finally: c.close()

def validate_ready(plan,snapshot):
    core=plan.package_identity['core']
    if snapshot.get('api_version')!=3 or snapshot.get('core_build')!={'version':core['version'],'commit':core['commit']} or snapshot.get('data_state')!='ready' or snapshot.get('status',{}).get('ready') is not True: raise LiveError('core_identity_or_readiness_mismatch')
    if not any(s.get('endpoint')=='test' and s.get('current')==plan.providers[0]['id'] for s in snapshot.get('selections',[])): raise LiveError('initial_selection_mismatch')

def prove_sandbox(fixture,deadline):
    if sys.platform!='darwin' or not Path('/usr/bin/sandbox-exec').is_file(): raise LiveError('sandbox_unavailable')
    probe='import socket,errno,sys\ns=socket.socket()\ns.settimeout(.2)\ntry:\n s.connect(("192.0.2.1",9));sys.exit(2)\nexcept OSError as e:\n sys.exit(0 if e.errno==errno.EPERM else 3)\n'
    child=OwnedProcess(['/usr/bin/sandbox-exec','-p',SANDBOX,sys.executable,'-c',probe],fixture.workdir,fixture.cli_env,min(deadline,time.monotonic()+5)).start()
    try:
        if child.collect()!=0: raise LiveError('sandbox_denial_unproven')
    finally:
        if not child.stop(.1): raise LiveError('sandbox_probe_cleanup_failed')

def run_cli_stage(plan,fixture,collector,prompt,deadline):
    argv=['/usr/bin/sandbox-exec','-p',SANDBOX,fixture.opencode,'run','--pure','--format','json','--model','sluice/test','--variant','low','--agent','router-test','--title','Router test '+plan.run_id,'--dir',str(fixture.workdir)]
    if collector.session: argv+=['--session',collector.session]
    argv.append(prompt)
    code=None;before=len(fixture.gateway.events)
    child=OwnedProcess(argv,fixture.workdir,fixture.cli_env,deadline,collector.feed).start()
    try: code=child.collect();collector.finish();return code
    finally:
        try:
            reaped=child.stop(.5)
        finally:
            if code is None: code=getattr(getattr(child,'process',None),'returncode',None)
            observation,capture=observe_stage(collector,fixture.gateway.events[before:],code)
            fixture.stage_observations.append(observation);fixture.diagnostic_stages.append(capture)
        if not reaped: raise LiveError('cli_cleanup_failed')

def stage_ok(events,gateway_events):
    return bool(events) and any(e['marker'] for e in events) and not any(e['error'] or e['tool_failed'] for e in events) and bool(gateway_events) and all(e['status']==200 and e['done'] and not e['error'] and e['finish_reason'] not in ('length','content_filter') for e in gateway_events)

def validate_stage_records(plan,snapshot,events,expected):
    rows=sorted(snapshot.get('recent_requests',[]),key=lambda r:r.get('started_at',''))
    core=plan.package_identity['core'];models={p['id']:p['model'] for p in plan.providers}
    return (snapshot.get('data_state')=='ready' and snapshot.get('status',{}).get('ready') is True
        and snapshot.get('core_build')=={'version':core['version'],'commit':core['commit']}
        and bool(rows) and len(rows)==len(events)==len(expected)
        and all(r.get('status')=='completed' and r.get('endpoint')=='test' and r.get('provider')==provider and r.get('upstream_model')==models[provider] for r,provider in zip(rows,expected))
        and len({r.get('session_hash') for r in rows})==1 and all(r.get('session_hash') for r in rows)
        and len({e.get('session_ref') for e in events})==1 and all(e.get('session_ref') for e in events))

def execute_case(plan,fixture,gateway,deadline):
    collector=EventCollector(plan.case['marker']);codes=[]
    fixture.collector=collector;fixture.stage_results=[];fixture.cli_exit_codes=codes
    token=private_read(fixture.state/'control-token').decode().strip()
    for index,prompt in enumerate(plan.case['prompts']):
        if index: collector.begin_stage()
        before=len(collector.events);g_before=len(gateway.events)
        code=run_cli_stage(plan,fixture,collector,prompt,deadline);codes.append(code)
        ok=code==0 and stage_ok(collector.events[before:],gateway.events[g_before:])
        if ok:
            snapshot=terminal_snapshot(fixture,token,gateway,deadline)
            ok=validate_stage_records(plan,snapshot,gateway.events,[plan.providers[0]['id']]*len(gateway.events))
            if index: ok=ok and all(e.get('history_marker') for e in gateway.events[g_before:])
            if plan.case['allow_read']: ok=ok and any(e.get('read_completed') for e in collector.events)
        fixture.stage_results.append(bool(ok))
        if not ok: gateway.failed=True;break
    return codes

def terminal_snapshot(fixture,token,gateway,deadline):
    while time.monotonic()<deadline:
        s=fetch_snapshot(fixture.control_port,token,deadline)
        rows=s.get('recent_requests',[])
        if len(rows)==len(gateway.events) and all(x.get('status') in ('completed','failed','cancelled','interrupted') for x in rows): return s
        time.sleep(.05)
    raise LiveError('terminal_evidence_deadline')

def run_authorized(plan,authorization,*,private_test_fixture=None):
    if authorization.run_id!=plan.run_id or authorization.plan_digest!=plan.digest: raise LiveError('invalid_authorization')
    if private_test_fixture is None and private_read(Path(plan.report_dir)/'consumed').decode().strip()!=plan.digest: raise LiveError('invalid_authorization')
    started=time.monotonic();deadline=started+plan.case['timeout_seconds']
    fixture=private_test_fixture;core=None;gateway=None;codes=[];snap={};failure=None;cleanup=CleanupResult();secrets=[]
    try:
        if fixture is None:
            keys={p['key_env']:read_selected_key(plan.env_file,p['key_env']) for p in plan.providers}
            secrets.extend(keys.values())
            fixture=create_fixture(plan,keys)
        fixture.stage_observations=[];fixture.diagnostic_stages=[]
        args=[fixture.router,'--config',str(fixture.config),'--state-dir',str(fixture.state)]
        for command in (['init'],['config','check']):
            p=OwnedProcess(args+command,fixture.root,fixture.router_env,min(deadline,time.monotonic()+10)).start()
            try:
                if p.collect()!=0: raise LiveError('router_initialization_failed')
            finally:
                if not p.stop(.1): raise LiveError('startup_cleanup_failed')
        data_token=private_read(fixture.state/'data-token').decode().strip();control_token=private_read(fixture.state/'control-token').decode().strip()
        secrets.extend((data_token,control_token))
        fixture.release_ports();core=OwnedProcess(args+['serve'],fixture.root,fixture.router_env,deadline).start()
        ready_end=min(deadline,time.monotonic()+10)
        while True:
            if core.process.poll() is not None or core.error: raise LiveError('router_startup_failed')
            try:
                snap=fetch_snapshot(fixture.control_port,control_token,ready_end);validate_ready(plan,snap);break
            except (OSError,http.client.HTTPException,LiveError):
                if time.monotonic()>=ready_end: raise LiveError('router_readiness_failed')
                time.sleep(.05)
        prove_sandbox(fixture,deadline)
        gateway=start_gateway(fixture.data_port,data_token,plan,deadline)
        fixture.gateway=gateway
        atomic_json(fixture.cli_env['OPENCODE_CONFIG'],render_opencode_config(plan,gateway.port,fixture.state/'data-token',fixture.workdir))
        if plan.case['id'].startswith('switch-'):
            from .switching import execute_switch_case
            codes=execute_switch_case(plan,fixture,gateway,deadline)
        else: codes=execute_case(plan,fixture,gateway,deadline)
        snap=terminal_snapshot(fixture,control_token,gateway,deadline)
    except KeyboardInterrupt: failure='cancelled'
    except LiveError as error: failure=str(error)
    except (OSError,http.client.HTTPException,ValueError,KeyError,TypeError): failure='execution_failed'
    finally:
        # Stop admitting requests before draining the owned Core.
        if gateway: gateway.failed=True
        if core: cleanup.owned_processes_reaped=core.stop(30)
        if gateway: cleanup.ok=gateway.close()
        if fixture: cleanup.private_fixture_removed=fixture.close()
        cleanup.ok=cleanup.ok and cleanup.owned_processes_reaped and cleanup.private_fixture_removed
        if not cleanup.ok: cleanup.failure_codes=('cleanup_failed',)
    collector=getattr(fixture,'collector',None) if fixture else None
    observations=getattr(fixture,'stage_observations',[]) if fixture else []
    # Actual return codes survive an exception that prevents execute_case returning.
    actual_codes=[o['exit_code'] for o in observations if o['exit_code'] is not None] or (getattr(fixture,'cli_exit_codes',codes) if fixture else codes)
    evidence=Evidence(actual_codes,collector.events if collector else [],gateway.events if gateway else [],snap,gateway.switch_events if gateway else [],[e['history_marker'] for e in gateway.events[1:]] if gateway else [],failure,round(time.monotonic()-started,3),cleanup,getattr(fixture,'stage_results',[]) if fixture else [],observations)
    if plan.data.get('diagnostics',{}).get('scope')=='synthetic-marker-final-answer':
        try:
            from .report import evaluate
            from .retention import cleanup_diagnostics
            path=save_failure(plan,getattr(fixture,'diagnostic_stages',[]),secrets) if evaluate(plan,evidence)['status']!='PASS' else None
            evidence.diagnostic_storage={'saved':path is not None,'retention':cleanup_diagnostics(Path(plan.report_dir).parent,apply=True)}
        except (LiveError,OSError,ValueError,KeyError,TypeError): evidence.diagnostic_storage={'saved':False,'failure_code':'diagnostic_storage_failed'}
    # Final answer text is not part of Evidence or the permanent structured report.
    if collector: collector.parts.clear()
    if fixture: fixture.diagnostic_stages=[]
    if gateway:
        for event in gateway.events: event.pop('response_text',None);event.pop('response_text_truncated',None)
    return evidence
