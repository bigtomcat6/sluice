"""All state is ephemeral; client environment never includes provider keys."""
from dataclasses import dataclass
import json
import os
from pathlib import Path
import shutil
import socket
import tempfile
from urllib.parse import urlsplit
from .contract import LiveError,atomic_json,private_dir

LAB=Path(__file__).resolve().parents[3]/'router-lab'

def fixture_parent():
    return private_dir(LAB/'opencode-config')

def child_environment(root):
    root=Path(root)
    return {'PATH':'/usr/bin:/bin:/usr/sbin:/sbin','HOME':str(root/'home'),'XDG_CONFIG_HOME':str(root/'config'),'XDG_DATA_HOME':str(root/'data'),'XDG_CACHE_HOME':str(root/'cache'),'XDG_STATE_HOME':str(root/'xdg-state'),'TMPDIR':str(root/'tmp'),'NO_PROXY':'*','TERM':'dumb','OPENCODE_DB':str(root/'data/opencode.db'),'OPENCODE_CONFIG':str(root/'client-config/router-test.json'),'OPENCODE_CONFIG_DIR':str(root/'client-config'),'OPENCODE_DISABLE_AUTOUPDATE':'1','OPENCODE_DISABLE_AUTOCOMPACT':'1','OPENCODE_DISABLE_MODELS_FETCH':'1','OPENCODE_DISABLE_PROJECT_CONFIG':'1','OPENCODE_DISABLE_LSP_DOWNLOAD':'1'}

def q(text): return json.dumps(str(text))
def render_router_config(plan,data_port,control_port,state):
    lines=['schema_version = 4','[server]',f'data_addr = "127.0.0.1:{data_port}"',f'control_addr = "127.0.0.1:{control_port}"']
    return '\n'.join(lines)+'\n'

def render_opencode_config(plan,gateway_port,token_file,fixture_dir):
    permission={'*':'deny'}
    if plan.case['allow_read']: permission['read']={'*':'deny','marker.txt':'allow',str(Path(fixture_dir)/'marker.txt'):'allow',str(Path(fixture_dir)/'marker.txt').lstrip('/'):'allow'}
    return {'$schema':'https://opencode.ai/config.json','enabled_providers':['sluice'],'model':'sluice/test','small_model':'sluice/test','share':'disabled','snapshot':False,'compaction':{'auto':False,'prune':False},'mcp':{},'lsp':False,'plugin':[], 'permission':permission,
            'agent':{**{name:{'model':'sluice/test'} for name in ('general','explore','build','plan')},'router-test':{'model':'sluice/test','mode':'primary','permission':permission,'temperature':0,'prompt':'Follow the user request literally. Use only permitted tools. Do not run shell commands or delegate.'}},
            'provider':{'sluice':{'npm':'@ai-sdk/openai-compatible','options':{'baseURL':f'http://127.0.0.1:{gateway_port}/v1','apiKey':'{file:'+str(token_file)+'}'},'models':{'test':{'name':'test','limit':{'context':1000000,'output':384000},'reasoning':True,'interleaved':{'field':'reasoning_content'},'variants':{'low':{'reasoningEffort':'low'}}}}}}}

@dataclass
class RunFixture:
    root: Path
    workdir: Path
    state: Path
    config: Path
    router_env: dict
    cli_env: dict
    router: str
    opencode: str
    data_port: int
    control_port: int
    reservations: list
    def release_ports(self):
        for s in self.reservations: s.close()
        self.reservations.clear()
    def close(self):
        self.release_ports()
        try: shutil.rmtree(self.root);return not self.root.exists()
        except OSError: return False

def create_fixture(plan,keys):
    root=Path(tempfile.mkdtemp(prefix='router-opencode-',dir=fixture_parent())).resolve();root.chmod(0o700)
    socks=[]
    try:
        for d in ('home','config','data','cache','xdg-state','tmp','fixture','state','client-config'): (root/d).mkdir(mode=0o700)
        for _ in range(2):
            s=socket.socket();s.bind(('127.0.0.1',0));socks.append(s)
        ports=[s.getsockname()[1] for s in socks]
        if any(x<1024 for x in ports): raise LiveError('invalid_local_port')
        config=root/'router.toml';config.write_text(render_router_config(plan,*ports,root/'state'));config.chmod(0o600)
        (root/'fixture/marker.txt').write_text(plan.case['marker']+'\n');(root/'fixture/marker.txt').chmod(0o600)
        env=child_environment(root)
        router_env={k:v for k,v in env.items() if not k.startswith('OPENCODE_')}
        selected={p['key_env'] for p in plan.providers}
        if set(keys)!=selected: raise LiveError('wrong_provider_key_scope')
        if any(p['id'] not in {'opencode-go','commandcode','deepseek','openrouter'} for p in plan.providers): raise LiveError('unknown_provider_template')
        local=[]
        for p in plan.providers:
            url=urlsplit(p['base_url'])
            local.append(url.scheme=='http' and url.hostname in {'127.0.0.1','::1'} and not url.username and not url.password and not url.query and not url.fragment)
        if any(local):
            if not all(local): raise LiveError('mixed_test_catalog_scope')
        model='deepseek-v4.1-flash'
        atomic_json(root/'state/router.json',{'version':1,
            'models':[{'id':model,'context_limit':min(p['context_limit'] for p in plan.providers),'output_limit':min(p['output_limit'] for p in plan.providers)}],
            'providers':[{'id':p['id'],**({'preset':None,'base_url':p['base_url']} if is_local else {'preset':p['id']}),'auth':{'type':'env','env':p['key_env']},'models':[{'model':model,'upstream':p['model']}]} for p,is_local in zip(plan.providers,local)],
            'links':[{'id':'test','models':[model],'model':model,'providers':[p['id'] for p in plan.providers],'body':{'reasoning_effort':'low','max_tokens':plan.case['max_output_tokens']}}],
            'retired':{'providers':[]}})
        router_env.update(keys)
        router_env['ROUTER_TEST_INSTANCE']='1'
        return RunFixture(root,root/'fixture',root/'state',config,router_env,env,plan.package_identity['core']['path'],plan.opencode_identity['path'],*ports,socks)
    except BaseException:
        for s in socks: s.close()
        shutil.rmtree(root);raise
