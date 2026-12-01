"""Independent routing and cache verdicts; no response bodies in reports."""
from dataclasses import asdict
from pathlib import Path
from .contract import atomic_json,digest

def compatibility_digest(plan):
    return digest({k:plan.data.get(k) for k in ('package_identity','opencode_identity','workflow_sha256','profiles_sha256','env_file')}|{'providers':plan.providers,'fixture_digest':plan.case.get('fixture_digest'),'effort':'low'})

def safe_usage(u):
    if not isinstance(u,dict): u={}
    return {k:(u.get(k) if type(u.get(k)) is int and 0<=u[k]<=2**53-1 else None) for k in ('prompt_tokens','cached_tokens','output_tokens')}

def evaluate(plan,evidence):
    case=plan.case['id'];events=evidence.gateway_events;s=evidence.core_snapshot
    rows=s.get('recent_requests',[]) if isinstance(s,dict) else []
    rows=sorted(rows,key=lambda r:r.get('started_at',''))
    expected=[plan.providers[0]['id']]*len(events)
    if case=='switch-context': expected=[plan.providers[0]['id'],plan.providers[1]['id'],plan.providers[0]['id']]
    elif case=='switch-stream': expected=[plan.providers[0]['id'],plan.providers[1]['id']]
    elif case=='switch-tools': expected=[plan.providers[0]['id'],plan.providers[0]['id'],plan.providers[1]['id']]
    models={p['id']:p['model'] for p in plan.providers}
    assertions={
        'cli_success':len(evidence.cli_exit_codes)==len(plan.case['prompts']) and all(x==0 for x in evidence.cli_exit_codes),
        'all_stages_passed':len(evidence.stage_results)==len(plan.case['prompts']) and all(x is True for x in evidence.stage_results),
        'marker_observed':any(e.get('marker') is True for e in evidence.cli_events),
        'cli_no_errors':not any(e.get('error') or e.get('tool_failed') for e in evidence.cli_events),
        'budget_respected':0<len(events)<=plan.case['max_requests'],
        'gateway_success':bool(events) and all(e.get('status')==200 and e.get('done') and not e.get('error') and e.get('finish_reason') in ('stop','tool_calls') for e in events),
        'core_complete':s.get('data_state')=='ready' and bool(rows) and len(rows)==len(events) and all(r.get('status')=='completed' for r in rows),
        'route_correct':len(rows)==len(expected) and all(r.get('endpoint')=='test' and r.get('provider')==provider and r.get('upstream_model')==models.get(provider) for r,provider in zip(rows,expected)),
        'session_stable':bool(rows) and len({r.get('session_hash') for r in rows})==1 and all(r.get('session_hash') for r in rows) and len({e.get('session_ref') for e in events})==1,
        'cleanup_success':evidence.cleanup.ok,
        'no_execution_failure':evidence.failure_code is None,
    }
    if case=='stream':
        assertions['stream_deltas']=len(events)==1 and events[0].get('deltas',0)>=2
        assertions['usage_observed']=len(rows)==1 and all(safe_usage(rows[0].get('usage'))[k] is not None for k in ('prompt_tokens','output_tokens'))
    if case in ('continuation','switch-context','switch-stream','switch-tools'):
        # switch-tools' second request carries a tool result; third carries history.
        assertions['history_carried']=len(events)>=2 and all(e.get('history_marker') or (case=='switch-tools' and 'tool' in e.get('roles',[]) and e.get('tool_result_marker')) for e in events[1:])
    if case in ('tools','switch-tools'):
        assertions['read_tool_observed']=any(e.get('read_completed') for e in evidence.cli_events)
        assertions['tool_followup_observed']=len(events)>=2 and any('tool' in e.get('roles',[]) and e.get('tool_result_marker') for e in events[1:])
    if case.startswith('switch-'):
        switches=evidence.switch_events
        assertions['selection_confirmed']=len(switches)==(2 if case=='switch-context' else 1) and all(x.get('ok') for x in switches)
        if case=='switch-tools': assertions['old_turn_retained']=len(rows)==3 and rows[1].get('turn')=='continuation' and rows[1].get('decision')=='turn_continuation'
    if all(assertions.values()): status='PASS'
    elif not events: status='NOT_RUN'
    elif not rows or s.get('data_state')!='ready' or len(rows)!=len(events): status='PARTIAL'
    else: status='FAIL'
    usage=[safe_usage(r.get('usage')) for r in rows]
    cache=[{'provider':r.get('provider') if r.get('provider') in models else 'unexpected','cache':('unknown' if u['cached_tokens'] is None else 'observed_hit' if u['cached_tokens']>0 else 'observed_miss'),'cached_tokens':u['cached_tokens'],'ttft_ms':r.get('ttft_ms') if type(r.get('ttft_ms')) in (int,float) else None,'duration_ms':r.get('duration_ms') if type(r.get('duration_ms')) in (int,float) else None} for r,u in zip(rows,usage)]
    switches=[{k:x.get(k) for k in ('trigger','previous','current','generation','detected_at','confirmed_at','ok')} for x in evidence.switch_events]
    cli_keys=('type','session_ref','stage','message_ref','part_ref','part_count','marker','individual_marker','read_completed','tool_failed','error')
    gateway_keys=('index','session_ref','roles','history_marker','tool_result_marker','stream','status','deltas','done','marker','tool_calls','finish_reason','usage','error','started_at','ttft_ms')
    return {'schema_version':1,'status':status,'run_id':plan.run_id,'plan_digest':plan.digest,'case':case,'provider_ids':[p['id'] for p in plan.providers],'assertions':assertions,'request_count':len(events),'usage':usage,'elapsed_seconds':evidence.elapsed_seconds,'identities':{'package':plan.package_identity,'opencode':plan.opencode_identity},'cleanup':asdict(evidence.cleanup),'evidence_origin':'live','compatibility_digest':compatibility_digest(plan),'prerequisite_refs':plan.prerequisite_refs,'switch_events':switches,'cache_observations':cache,'failure_code':evidence.failure_code,
        'cli_exit_codes':evidence.cli_exit_codes,'stage_results':evidence.stage_results,
        'cli_events':[{k:e[k] for k in cli_keys if k in e} for e in evidence.cli_events[:64]],'cli_event_count':len(evidence.cli_events),'cli_events_truncated':len(evidence.cli_events)>64,
        'gateway_events':[{k:e[k] for k in gateway_keys if k in e} for e in events],
        'stage_observations':getattr(evidence,'stage_observations',[]),'diagnostic_storage':getattr(evidence,'diagnostic_storage',{})}

def write_report(plan,report):
    path=Path(plan.report_dir)/'report.json';atomic_json(path,report)
    markdown=path.with_suffix('.md');markdown.write_text('# '+report['status']+'\n\nRun: '+plan.run_id+'\n\n'+ '\n'.join('- '+name+': '+str(ok) for name,ok in report['assertions'].items())+'\n');markdown.chmod(0o600)
    return path
