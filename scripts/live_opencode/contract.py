"""Small, bounded contracts shared by the manual test workflow."""
from dataclasses import dataclass,field
import hashlib
import json
import os
from pathlib import Path
import stat

CASES = {'smoke':(1,1024,120),'stream':(1,1024,120),'continuation':(2,2048,180),'tools':(3,4096,180),
         'switch-context':(3,2048,240),'switch-stream':(2,2048,240),'switch-tools':(3,4096,240)}
BASIC = tuple(list(CASES)[:4])
class LiveError(Exception):
    """Only fixed codes may be printed; never interpolate untrusted data."""

@dataclass(frozen=True)
class Plan:
    data: dict
    def __getattr__(self,name):
        try: return self.data[name]
        except KeyError: raise AttributeError(name) from None

@dataclass(frozen=True)
class Authorization:
    run_id: str
    plan_digest: str

@dataclass
class CleanupResult:
    ok: bool = True
    owned_processes_reaped: bool = True
    private_fixture_removed: bool = True
    failure_codes: tuple = ()

@dataclass
class Evidence:
    cli_exit_codes: list
    cli_events: list
    gateway_events: list
    core_snapshot: dict
    switch_events: list
    history_assertions: list
    failure_code: str | None
    elapsed_seconds: float
    cleanup: CleanupResult
    stage_results: list = field(default_factory=list)
    stage_observations: list = field(default_factory=list)
    diagnostic_storage: dict = field(default_factory=dict)

def canonical(value):
    return json.dumps(value,ensure_ascii=False,sort_keys=True,separators=(',',':'),allow_nan=False).encode()

def digest(value): return hashlib.sha256(canonical(value)).hexdigest()
def file_hash(path):
    h=hashlib.sha256()
    with open(path,'rb') as f:
        for block in iter(lambda:f.read(1024*1024),b''): h.update(block)
    return h.hexdigest()

def strict_json(raw,limit=65536):
    def pairs(items):
        d={}
        for k,v in items:
            if k in d: raise ValueError()
            d[k]=v
        return d
    def constant(_): raise ValueError()
    try:
        if len(raw)>limit: raise ValueError()
        v=json.loads(raw.decode('utf-8'),object_pairs_hook=pairs,parse_constant=constant)
        stack=[(v,0)]
        while stack:
            x,n=stack.pop()
            if isinstance(x,(list,dict)):
                if n>=64: raise ValueError()
                stack.extend((c,n+1) for c in (x.values() if isinstance(x,dict) else x))
        return v
    except (ValueError,UnicodeError,RecursionError): raise LiveError('invalid_json') from None

def private_read(path,limit=65536):
    try:
        fd=os.open(path,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK)
        with os.fdopen(fd,'rb') as f:
            s=os.fstat(f.fileno())
            if not stat.S_ISREG(s.st_mode) or s.st_uid!=os.getuid() or stat.S_IMODE(s.st_mode) not in (0o400,0o600): raise LiveError('unsafe_private_file')
            raw=f.read(limit+1)
        if len(raw)>limit: raise LiveError('private_file_too_large')
        return raw
    except OSError: raise LiveError('private_file_unavailable') from None

def private_dir(path):
    path=Path(path)
    if path.exists():
        s=path.lstat()
        if not stat.S_ISDIR(s.st_mode) or s.st_uid!=os.getuid() or stat.S_IMODE(s.st_mode)!=0o700: raise LiveError('unsafe_private_directory')
    else: path.mkdir(mode=0o700)
    return path

def atomic_json(path,value):
    path=Path(path); tmp=path.with_name(path.name+'.tmp')
    fd=os.open(tmp,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600)
    try:
        with os.fdopen(fd,'wb') as f: f.write(canonical(value)+b'\n'); f.flush(); os.fsync(f.fileno())
        os.replace(tmp,path)
    finally:
        if tmp.exists(): tmp.unlink()
