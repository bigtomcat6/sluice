"""No noninteractive approval path. Agents must never supply the TTY answer."""
import os
from pathlib import Path
from .contract import Authorization,LiveError,private_dir
from .plan import verify_identity

def summary(plan):
    c=plan.case
    return {'run_id':plan.run_id,'providers':[{'id':p['id'],'url':p['base_url'],'model':p['model'],'effort':'low','key_env':p['key_env']} for p in plan.providers], 'case':c,'prerequisite_refs':plan.data.get('prerequisite_refs',[]),'env_file':plan.data.get('env_file'),'diagnostics':plan.data.get('diagnostics',{}),'digest':plan.digest}

def tty_answer(message):
    try:
        with open('/dev/tty','r+',encoding='utf-8') as f:
            if not os.isatty(f.fileno()): raise LiveError('no_tty')
            f.write(message); f.flush()
            return f.readline(256).strip()
    except OSError: raise LiveError('no_tty') from None

def confirm_once(plan):
    verify_identity(plan)
    private_dir(Path(plan.report_dir))
    if (Path(plan.report_dir)/'consumed').exists(): raise LiveError('plan_already_consumed')
    import json
    message=json.dumps(summary(plan),ensure_ascii=False,indent=2)+'\nReal provider calls may be billed. Human only: type run ID to execute, anything else cancels:\n'
    if tty_answer(message)!=plan.run_id: raise LiveError('confirmation_refused')
    verify_identity(plan)
    try:
        fd=os.open(Path(plan.report_dir)/'consumed',os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600)
        with os.fdopen(fd,'w') as f: f.write(plan.digest+'\n'); f.flush(); os.fsync(f.fileno())
    except FileExistsError: raise LiveError('plan_already_consumed') from None
    return Authorization(plan.run_id,plan.digest)
