"""Bounded final-answer evidence for synthetic marker fixtures; offline replay only."""
from pathlib import Path
import time
from .contract import LiveError,atomic_json,canonical,private_read,strict_json

def clip(text,maximum):
    return text.encode()[:maximum].decode('utf-8',errors='ignore')

def compare(stage):
    messages=stage['messages'];responses=stage['responses'];marker=stage['marker']
    cli=messages[-1]['text'] if messages else ''
    router=responses[-1]['text'] if responses else ''
    complete=bool(messages and responses) and not stage['truncated']
    positions=[i for i,(a,b) in enumerate(zip(router,cli)) if a!=b][:64]
    return {'stage':stage['stage'],'exit_code':stage['exit_code'],
        'cli_text_parts':sum(m['part_count'] for m in messages),'cli_messages':len(messages),
        'request_indices':[r['index'] for r in responses],
        'cli_individual_marker':any(m['individual_marker'] for m in messages),
        'cli_assembled_marker':any(m['assembled_marker'] for m in messages),
        'router_marker':any(r['marker'] for r in responses),
        'router_cli_equal':router==cli if complete else None,
        'router_chars':len(router),'cli_chars':len(cli),'capture_truncated':stage['truncated'],
        'mismatch_positions':positions if complete else [],'length_difference':len(cli)-len(router) if complete else None}

def observe_stage(collector,events,code):
    snap=collector.text_snapshot()
    capture={'stage':snap['stage'],'exit_code':code,'marker':collector.marker,'messages':snap['messages'],
        'responses':[{'index':e['index'],'text':e.get('response_text',''),'marker':bool(e.get('marker')),'truncated':bool(e.get('response_text_truncated'))} for e in events],
        'truncated':snap['truncated'] or any(e.get('response_text_truncated') for e in events)}
    return compare(capture),capture

def save_failure(plan,stages,secrets):
    if plan.data.get('diagnostics',{}).get('scope')!='synthetic-marker-final-answer': return None
    # Construct an allowlisted copy, never dump CLI events, HTTP envelopes or reasoning.
    def redact(text):
        for secret in sorted(set(s for s in secrets if s),key=len,reverse=True): text=text.replace(secret,'[REDACTED]')
        return text
    copied=[]
    for s in stages:
        copied.append({'stage':s['stage'],'exit_code':s['exit_code'],'marker':s['marker'],'truncated':s['truncated'],
            'messages':[{'message_ref':m['message_ref'],'text':redact(m['text']),'part_count':m['part_count'],'individual_marker':m['individual_marker'],'assembled_marker':m['assembled_marker']} for m in s['messages']],
            'responses':[{'index':r['index'],'text':redact(r['text']),'marker':r['marker'],'truncated':r['truncated']} for r in s['responses']]})
    artifact={'schema_version':1,'kind':'modelrouter-failure-text','run_id':plan.run_id,'created_at':time.time(),'scope':'synthetic-marker-final-answer','stages':copied}
    # JSON escaping and metadata count toward the per-run 64 KiB bound.
    allowance=32768
    while len(canonical(artifact))+1>65536:
        allowance//=2
        if allowance<16: raise LiveError('diagnostic_metadata_limit')
        for s in copied:
            for row in s['messages']+s['responses']:
                before=row['text'];row['text']=clip(before,allowance)
                if row['text']!=before: s['truncated']=True
    path=Path(plan.report_dir)/'failure-text.json';atomic_json(path,artifact);return path

def replay(path):
    value=strict_json(private_read(path))
    if value.get('kind')!='modelrouter-failure-text' or value.get('schema_version')!=1 or value.get('scope')!='synthetic-marker-final-answer': raise LiveError('invalid_diagnostic')
    # No package, runner, credentials, subprocess or network code is imported here.
    stages=[]
    for s in value['stages']:
        for m in s['messages']:
            # Per-part booleans reflect the original observer; assembly is rechecked.
            m['assembled_marker']=s['marker'] in m['text'] or m['individual_marker']
        stages.append(compare(s))
    return {'run_id':value['run_id'],'offline':True,'stages':stages}
