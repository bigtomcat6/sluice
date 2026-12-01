"""Literal dotenv subset: assignments, optional matching quotes, no expansion."""
import re
from .contract import LiveError, private_read

def read_selected_key(path,env_name):
    try: text=private_read(path).decode('utf-8')
    except UnicodeError: raise LiveError('invalid_dotenv') from None
    values={}
    for line in text.splitlines():
        line=line.strip()
        if not line or line.startswith('#'): continue
        match=re.fullmatch(r'([A-Z_][A-Z_0-9]*)\s*=\s*(.*)',line)
        if not match: raise LiveError('invalid_dotenv')
        name,value=match.groups()
        if name in values or any(x in value for x in ('$','`','\\')): raise LiveError('invalid_dotenv')
        if value[:1] in ('"',"'"):
            if len(value)<2 or value[-1]!=value[0] or value[0] in value[1:-1]: raise LiveError('invalid_dotenv')
            value=value[1:-1]
        elif any(c.isspace() or c in "'\"#" for c in value): raise LiveError('invalid_dotenv')
        if any(ord(c)<33 or ord(c)>126 for c in value): raise LiveError('invalid_dotenv')
        values[name]=value
    if env_name not in ('OPENCODE','COMMANDCODE','DEEPSEEK') or not values.get(env_name): raise LiveError('selected_key_missing')
    return values[env_name]
