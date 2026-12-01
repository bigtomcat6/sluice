"""Prune only owned, completed diagnostic artifacts, retaining verdicts and gates."""
import os
from pathlib import Path
import stat
import time
import uuid
from .contract import LiveError,private_dir,private_read,strict_json

def cleanup_diagnostics(root,*,apply=False,now=None,max_age_seconds=7*86400,max_bytes=50*1024*1024):
    root=private_dir(root);now=time.time() if now is None else now
    candidates=[];skipped=0
    for run in root.iterdir():
        try:
            if str(uuid.UUID(run.name))!=run.name: continue
        except ValueError: continue
        try:
            s=run.lstat()
            if not stat.S_ISDIR(s.st_mode) or s.st_uid!=os.getuid() or stat.S_IMODE(s.st_mode)!=0o700: continue
            temporary=run/'failure-text.json.tmp'
            if temporary.exists() or temporary.is_symlink():
                try:
                    raw=private_read(temporary)
                    if now-temporary.lstat().st_mtime>86400: candidates.append((0,temporary,len(raw)))
                except (LiveError,OSError): skipped+=1
            path=run/'failure-text.json'
            if not path.exists() and not path.is_symlink(): continue
            raw=private_read(path);value=strict_json(raw)
            created=value.get('created_at')
            if value.get('kind')!='modelrouter-failure-text' or value.get('schema_version')!=1 or value.get('run_id')!=run.name or type(created) not in (int,float) or not 0<=created<=now: raise LiveError('invalid_diagnostic')
            candidates.append((created,path,len(raw)))
        except (ValueError,LiveError,OSError,AttributeError): skipped+=1
    candidates.sort();remaining=sum(size for _,_,size in candidates);selected=[]
    for created,path,size in candidates:
        if path.name=='failure-text.json.tmp' or now-created>max_age_seconds or remaining>max_bytes:
            selected.append((path,size));remaining-=size
    removed=0
    if apply:
        for path,_ in selected:
            # Unlink only this leaf. Never traverse or remove the run directory.
            path.unlink();removed+=1
    return {'preview':not apply,'selected_count':len(selected),'removed_count':removed,'selected_bytes':sum(size for _,size in selected),'remaining_bytes':remaining,'skipped_count':skipped,'run_ids':[p.parent.name for p,_ in selected]}
