"""Version-bound local evidence. No old PASS may mask a newer failure."""
from contextlib import contextmanager
from dataclasses import dataclass
import fcntl
import os
from pathlib import Path
import time
import uuid
from .contract import BASIC,LiveError,Plan,atomic_json,canonical,digest,file_hash,private_dir,private_read,strict_json
from .plan import load_plan
from .report import compatibility_digest

@dataclass
class GateResult:
    ok: bool
    blockers: list
    refs: list

def index(root):
    p=Path(root)/'index.json'
    return strict_json(private_read(p,1024*1024),1024*1024) if p.exists() else []

@contextmanager
def locked(root):
    root=private_dir(root)
    fd=os.open(root/'index.lock',os.O_WRONLY|os.O_CREAT|os.O_NOFOLLOW,0o600)
    try:
        fcntl.flock(fd,fcntl.LOCK_EX);yield
    finally: fcntl.flock(fd,fcntl.LOCK_UN);os.close(fd)

def validated_report(entry,root):
    try:
        run_id=entry['run_id']
        if str(uuid.UUID(run_id))!=run_id: raise LiveError('invalid_evidence')
        run=private_dir(Path(root)/run_id)
        p=load_plan(run/'plan.json')
        if private_read(run/'consumed').decode().strip()!=p.digest: raise LiveError('invalid_evidence')
        raw=private_read(run/'report.json');r=strict_json(raw)
        if file_hash(run/'report.json')!=entry['report_sha256'] or r['run_id']!=run_id or r['plan_digest']!=p.digest or r['compatibility_digest']!=compatibility_digest(p) or r['compatibility_digest']!=entry['compatibility_digest'] or r['provider_ids']!=entry['provider_ids'] or r['case']!=entry['case'] or r['evidence_origin']!='live' or not isinstance(r['assertions'],dict): raise LiveError('invalid_evidence')
        required={'all_stages_passed','cli_success','marker_observed','cli_no_errors','budget_respected','gateway_success','core_complete','route_correct','session_stable','cleanup_success','no_execution_failure'}
        if r['case']=='stream': required|={'stream_deltas','usage_observed'}
        if r['case']=='continuation': required|={'history_carried'}
        if r['case']=='tools': required|={'read_tool_observed','tool_followup_observed'}
        if r['case']=='switch-context': required|={'history_carried','selection_confirmed'}
        if not required<=r['assertions'].keys() or not all(v is True for v in r['assertions'].values()): raise LiveError('invalid_evidence')
        return r
    except (LiveError,OSError,KeyError,TypeError,ValueError): raise LiveError('invalid_evidence') from None

def check_prerequisites(plan,results_root):
    if not plan.case['id'].startswith('switch-'): return GateResult(True,[],[])
    try: entries=index(results_root)
    except LiveError: return GateResult(False,['evidence_index_invalid'],[])
    if not isinstance(entries,list): return GateResult(False,['evidence_index_invalid'],[])
    requirements=[]
    for provider in plan.providers:
        compat=compatibility_digest(Plan(plan.data|{'providers':[provider]}))
        requirements.extend(([provider['id']],case,compat) for case in BASIC)
    if plan.case['id']!='switch-context': requirements.append(([p['id'] for p in plan.providers],'switch-context',compatibility_digest(plan)))
    blockers=[];refs=[]
    for ids,case,compat in requirements:
        label='+'.join(ids)+'/'+case
        try:
            matches=[x for x in entries if x['provider_ids']==ids and x['case']==case and x['compatibility_digest']==compat]
            entry=max(matches,key=lambda x:x['started_at']) if matches else None
            if not entry or entry['state']!='finished': raise LiveError('prerequisite_failed')
            report=validated_report(entry,results_root)
            if report['status']!='PASS' or report['cleanup']['ok'] is not True: raise LiveError('prerequisite_failed')
            refs.append({'run_id':entry['run_id'],'report_path':str(Path(results_root)/entry['run_id']/'report.json'),'report_sha256':entry['report_sha256'],'compatibility_digest':compat})
        except (LiveError,KeyError,TypeError,ValueError): blockers.append(label)
    return GateResult(not blockers,blockers,refs)

def verify_prerequisite_refs(plan,results_root):
    gate=check_prerequisites(plan,results_root)
    if not gate.ok or gate.refs!=plan.prerequisite_refs: raise LiveError('prerequisite_failed')

def register_started(plan,results_root):
    with locked(results_root):
        verify_prerequisite_refs(plan,results_root)
        rows=index(results_root)
        if any(x.get('run_id')==plan.run_id for x in rows): raise LiveError('run_already_registered')
        rows.append({'run_id':plan.run_id,'provider_ids':[p['id'] for p in plan.providers],'case':plan.case['id'],'compatibility_digest':compatibility_digest(plan),'started_at':time.time_ns(),'state':'started','report_sha256':None})
        atomic_json(Path(results_root)/'index.json',rows)

def register_finished(plan,report_path,results_root):
    with locked(results_root):
        rows=index(results_root)
        for row in rows:
            if row['run_id']==plan.run_id: row.update(state='finished',report_sha256=file_hash(report_path))
        atomic_json(Path(results_root)/'index.json',rows)
