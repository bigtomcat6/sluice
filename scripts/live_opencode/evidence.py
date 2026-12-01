"""Keep structure and marker assertions, discard model and tool text."""
import hashlib
from .contract import LiveError,strict_json

def session_ref(value): return hashlib.sha256(value.encode()).hexdigest() if isinstance(value,str) else None

def usage(value):
    if not isinstance(value,dict): return None
    result={}
    for source,target in [('prompt_tokens','prompt_tokens'),('completion_tokens','output_tokens')]:
        v=value.get(source);result[target]=v if type(v) is int and 0<=v<=2**53-1 else None
    d=value.get('prompt_tokens_details');v=d.get('cached_tokens') if isinstance(d,dict) else None
    if v is None: v=value.get('prompt_cache_hit_tokens')
    result['cached_tokens']=v if type(v) is int and 0<=v<=2**53-1 else None
    return result

def parse_cli_event(line,marker):
    v=strict_json(line,1024*1024)
    if not isinstance(v,dict): raise LiveError('invalid_cli_event')
    kind=v.get('type');part=v.get('part') or {}
    if not isinstance(part,dict): raise LiveError('invalid_cli_event')
    state=part.get('state') or {}
    if not isinstance(state,dict): state={}
    return {'type':kind if kind in ('text','tool_use','step_start','step_finish','error','reasoning') else 'other','session_ref':session_ref(v.get('sessionID')),'marker':marker in part.get('text','') if isinstance(part.get('text',''),str) and kind=='text' else False,'read_completed':kind=='tool_use' and part.get('tool')=='read' and state.get('status')=='completed','tool_failed':kind=='tool_use' and state.get('status')=='error','error':kind=='error'}

class EventCollector:
    def __init__(self,marker):
        self.marker=marker;self.events=[];self.session=None;self.pending=b'';self.total=0;self.stage=-1
        self.begin_stage()
    def begin_stage(self):
        self.stage+=1;self.parts={};self.text_truncated=False;self.stage_start=len(self.events)
    def text_snapshot(self):
        messages={}
        for (message,part),value in self.parts.items():
            row=messages.setdefault(message,{'message_ref':message,'text':'','part_count':0,'individual_marker':False})
            row['text']+=value['text'];row['part_count']+=1;row['individual_marker']|=value['marker']
        for row in messages.values(): row['assembled_marker']=row['individual_marker'] or self.marker in row['text']
        return {'stage':self.stage,'messages':list(messages.values()),'truncated':self.text_truncated}
    def feed(self,data):
        self.total+=len(data)
        if self.total>8*1024*1024: raise LiveError('cli_output_limit')
        self.pending+=data
        while b'\n' in self.pending:
            line,self.pending=self.pending.split(b'\n',1)
            if not line.strip(): continue
            v=strict_json(line,1024*1024)
            if not isinstance(v,dict): raise LiveError('invalid_cli_event')
            sid=v.get('sessionID')
            if isinstance(sid,str):
                if self.session and sid!=self.session: raise LiveError('cli_session_changed')
                self.session=sid
            event=parse_cli_event(line,self.marker);event['stage']=self.stage
            part=v.get('part') or {}
            if event['type']=='text' and isinstance(part.get('text'),str):
                # Missing IDs cannot prove two parts belong to one message.
                message=session_ref(part.get('messageID')) or 'unidentified-'+str(len(self.events))
                pid=session_ref(part.get('id')) or 'unidentified-'+str(len(self.events))
                event.update(message_ref=message,part_ref=pid)
                key=(message,pid);timing=part.get('time');end=timing.get('end') if isinstance(timing,dict) else None
                if type(end) in (int,float) and end>=0:
                    previous=self.parts.get(key,{}).get('text','')
                    left=max(0,32768-sum(len(x['text'].encode()) for x in self.parts.values())+len(previous.encode()))
                    raw=part['text'].encode();text=raw[:left].decode('utf-8',errors='ignore')
                    self.text_truncated|=len(raw)>left
                    self.parts[key]={'text':text,'marker':event['marker']}
                else: self.parts.pop(key,None)
                event['marker']=False
            self.events.append(event)
    def finish(self):
        if self.pending.strip(): self.feed(b'\n')
        # Only latest snapshots of each completed part participate in the oracle.
        for e in self.events[self.stage_start:]:
            if e['type'] in ('text','text_summary'): e['marker']=False
        for row in self.text_snapshot()['messages']:
            self.events.append({'type':'text_summary','stage':self.stage,'message_ref':row['message_ref'],'part_count':row['part_count'],'marker':row['assembled_marker'],'individual_marker':row['individual_marker'],'error':False,'tool_failed':False,'read_completed':False})

class SSECollector:
    def __init__(self,marker=''): self.pending=b'';self.marker=marker;self.tail='';self.total=0;self.content='';self.content_truncated=False
    def feed(self,data):
        self.total+=len(data)
        if self.total>8*1024*1024: raise LiveError('response_limit')
        self.pending+=data
        result=[]
        while True:
            self.pending=self.pending.replace(b'\r\n',b'\n')
            if b'\n\n' not in self.pending: break
            frame,self.pending=self.pending.split(b'\n\n',1)
            lines=[x[5:].lstrip() for x in frame.split(b'\n') if x.startswith(b'data:')]
            if not lines: continue
            raw=b'\n'.join(lines)
            if raw==b'[DONE]': result.append({'done':True});continue
            v=strict_json(raw,1024*1024)
            if not isinstance(v,dict): raise LiveError('invalid_sse')
            choices=v.get('choices',[])
            if not isinstance(choices,list): raise LiveError('invalid_sse')
            text='';finish=None;tools=False
            for c in choices:
                if not isinstance(c,dict): raise LiveError('invalid_sse')
                delta=c.get('delta') or {}
                if not isinstance(delta,dict): raise LiveError('invalid_sse')
                content=delta.get('content')
                if isinstance(content,str): text+=content
                if delta.get('tool_calls'): tools=True
                f=c.get('finish_reason')
                if f in ('stop','length','tool_calls','content_filter'): finish=f
            combined=self.tail+text
            raw=text.encode();left=max(0,32768-len(self.content.encode()))
            self.content+=raw[:left].decode('utf-8',errors='ignore');self.content_truncated|=len(raw)>left
            result.append({'delta':int(bool(text)),'marker':bool(self.marker and self.marker in combined),'finish_reason':finish,'tool_calls':tools,'usage':usage(v.get('usage'))})
            self.tail=combined[-max(len(self.marker)-1,0):] if self.marker else ''
        return result

def observe_sse(data): return SSECollector().feed(data)
