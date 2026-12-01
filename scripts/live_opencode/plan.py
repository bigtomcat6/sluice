"""Planning reads public inputs and executable metadata, never credentials."""
from datetime import datetime, timezone
from pathlib import Path
import os
import stat
import subprocess
import tarfile
import tempfile
import uuid
from .contract import CASES, Plan, LiveError, canonical, digest, file_hash, strict_json, private_read, private_dir, atomic_json
from .fixture import child_environment,fixture_parent

# Package names written before and after the rename. Each name selects one
# complete archive/core identity; mixed identities are rejected below.
_PACKAGE_PRODUCTS=('sluice','local-llm-router')

def load_profiles(path):
    p=strict_json(Path(path).read_bytes())
    for k,v in p.items():
        if v['id']!=k or v['effort']!='low' or not v['base_url'].startswith('https://') or v['key_env'] not in ('OPENCODE','COMMANDCODE','DEEPSEEK'): raise LiveError('invalid_profile')
    return p

def tool_identity(path,argv):
    path=Path(path).absolute(); resolved=path.resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix='router-tool-identity-',dir=fixture_parent()) as tmp:
        root=Path(tmp)
        for directory in ('home','config','data','cache','xdg-state','tmp','client-config'): (root/directory).mkdir(mode=0o700)
        env=child_environment(root)
        atomic_json(env['OPENCODE_CONFIG'],{})
        raw=subprocess.run([str(path),*argv],capture_output=True,timeout=10,env=env,cwd=env['HOME'])
    if raw.returncode or len(raw.stdout)>4096: raise LiveError('tool_identity_unavailable')
    return {'path':str(path),'resolved_path':str(resolved),'sha256':file_hash(resolved),'version_output':raw.stdout.decode().strip()}

def capture_identity(package,opencode):
    original=Path(package).absolute(); root=original.resolve(strict=True)
    meta=strict_json((root/'manifest.json').read_bytes(),1024*1024)
    product=meta.get('product')
    if product not in _PACKAGE_PRODUCTS: raise LiveError('package_identity_mismatch')
    info_path=root.parent/'BUILD_INFO.json';info=strict_json(info_path.read_bytes())
    archive=root.parent/'archive.tar.gz'
    if meta.get('os')!='darwin' or meta.get('arch')!='arm64' or not meta.get('tested_native') or info.get('native_evidence_status')!='PASS': raise LiveError('package_not_native_verified')
    if file_hash(archive)!=info['archive_sha256'] or info['native_evidence']['archive_sha256_bound']!=info['archive_sha256']: raise LiveError('package_provenance_mismatch')
    if file_hash(root.parent/'source-manifest.json')!=info['source_manifest_sha256'] or file_hash(root.parent/info['native_evidence']['log'])!=info['native_evidence']['log_sha256']: raise LiveError('package_provenance_mismatch')
    actual={p.relative_to(root).as_posix():p for p in root.rglob('*') if not p.is_dir()}
    files={}
    with tarfile.open(archive,'r:gz') as t:
        for m in t:
            if m.isdir(): continue
            prefix=product+'-'+meta['version']+'-'+meta['os']+'-'+meta['arch']+'/'
            if not m.name.startswith(prefix): raise LiveError('package_inventory_mismatch')
            name=m.name[len(prefix):]
            if not m.isfile() or name not in actual or actual[name].is_symlink(): raise LiveError('package_inventory_mismatch')
            p=actual[name]
            import hashlib
            h=hashlib.sha256(t.extractfile(m).read()).hexdigest()
            if h!=file_hash(p) or p.stat().st_size!=m.size or stat.S_IMODE(p.stat().st_mode)!=m.mode: raise LiveError('package_inventory_mismatch')
            files[name]=h
    if set(files)!=set(actual): raise LiveError('package_inventory_mismatch')
    core=tool_identity(root/'router',['version'])
    if not core['version_output'].startswith(product+' '+meta['version']+' commit='+meta['commit']+' '): raise LiveError('core_build_mismatch')
    core.update(version=meta['version'],commit=meta['commit'])
    cli=tool_identity(opencode,['--version']);cli.update(version=cli['version_output'],commit=None)
    if cli['version']!='1.18.35': raise LiveError('unsupported_opencode_version')
    return {'root':str(root),'requested_path':str(original),'manifest_sha256':file_hash(root/'manifest.json'),'build_info_sha256':file_hash(info_path),'archive_sha256':info['archive_sha256'],'files_sha256':digest(files),'core':core,'tui_sha256':files['router-tui']},cli

def workflow_digest(repo):
    paths=sorted((Path(repo)/'scripts/live_opencode').glob('*.py'))
    paths += [Path(repo)/'tests/fixtures/live-opencode/marker.txt']
    return digest({str(p.relative_to(repo)):file_hash(p) for p in paths})

def verify_identity(plan):
    package,cli=capture_identity(Path(plan.package_path),Path(plan.opencode_path))
    if package!=plan.package_identity or cli!=plan.opencode_identity: raise LiveError('identity_changed')
    if workflow_digest(Path(plan.repo))!=plan.workflow_sha256 or file_hash(Path(plan.repo)/'configs/live-opencode-profiles.json')!=plan.profiles_sha256: raise LiveError('workflow_changed')

def create_plan(repo,provider_id,case_id,package,opencode,env_file,*,target_provider_id=None):
    repo=Path(repo).resolve(); profiles=load_profiles(repo/'configs/live-opencode-profiles.json')
    if case_id not in CASES or provider_id not in profiles: raise LiveError('unknown_provider_or_case')
    advanced=case_id.startswith('switch-')
    if advanced and (not target_provider_id or target_provider_id==provider_id or target_provider_id not in profiles): raise LiveError('invalid_target_provider')
    if not advanced and target_provider_id: raise LiveError('unexpected_target_provider')
    identity,cli=capture_identity(package,opencode)
    run_id=str(uuid.uuid4());marker='MR_'+run_id.replace('-','')
    cap,out,timeout=CASES[case_id]
    count=3 if case_id=='switch-context' else 2 if case_id in ('continuation','switch-stream','switch-tools') else 1
    first=('Read only marker.txt using the read tool, then output the exact marker in that file. Do not use any other tool.' if case_id in ('tools','switch-tools') else 'Reply with exactly '+marker+'.')
    prompts=[first]+['Reply with exactly the MR_ marker from the previous turn; do not call tools.']*(count-1)
    data={'schema_version':1,'repo':str(repo),'run_id':run_id,'created_at':datetime.now(timezone.utc).isoformat(),'providers':[profiles[provider_id]]+([profiles[target_provider_id]] if advanced else []),'case':{'id':case_id,'max_requests':cap,'max_output_tokens':out,'timeout_seconds':timeout,'prompts':prompts,'marker':marker,'fixture_digest':file_hash(repo/'tests/fixtures/live-opencode/marker.txt'),'allow_read':case_id in ('tools','switch-tools')},'package_identity':identity,'opencode_identity':cli,'package_path':str(Path(package).absolute()),'opencode_path':str(Path(opencode).absolute()),'env_file':str(Path(env_file).absolute()),'profiles_sha256':file_hash(repo/'configs/live-opencode-profiles.json'),'workflow_sha256':workflow_digest(repo),'report_dir':str(repo/'.router-live-tests'/run_id),'prerequisite_refs':[]}
    if advanced:
        from .prerequisites import check_prerequisites
        gate=check_prerequisites(Plan(data),repo/'.router-live-tests')
        if not gate.ok: raise LiveError('prerequisite_failed:'+','.join(gate.blockers))
        data['prerequisite_refs']=gate.refs
    data['diagnostics']={'scope':'synthetic-marker-final-answer','failure_only':True,'max_file_bytes':65536,'retention_days':7,'total_max_bytes':50*1024*1024}
    data['digest']=digest(data)
    return Plan(data)

def write_plan(plan):
    root=private_dir(Path(plan.report_dir).parent);run=Path(plan.report_dir)
    run.mkdir(mode=0o700)
    path=run/'plan.json';atomic_json(path,plan.data);return path

def load_plan(path):
    d=strict_json(private_read(path))
    try:
        stored=d.pop('digest'); expected=digest(d);d['digest']=stored
        if stored!=expected or d['schema_version']!=1 or str(uuid.UUID(d['run_id']))!=d['run_id']: raise ValueError()
        if tuple(d['case'][k] for k in ('max_requests','max_output_tokens','timeout_seconds'))!=CASES[d['case']['id']]: raise ValueError()
        if Path(path).absolute()!=Path(d['report_dir'])/'plan.json' or Path(d['report_dir'])!=Path(d['repo'])/'.router-live-tests'/d['run_id']: raise ValueError()
        return Plan(d)
    except (KeyError,ValueError,TypeError): raise LiveError('invalid_plan') from None
