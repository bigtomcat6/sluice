"""Private package/Core probes; upgrade input must be an explicit synthetic fixture."""
from contextlib import ExitStack, closing
import fcntl
import json
import os
import pwd
from pathlib import Path
import re
import shutil
import signal
import socket
import sqlite3
import stat
import subprocess
import tempfile
import time
from urllib.parse import quote
import urllib.error
import urllib.request
from .contract import ReleaseError,parse_identity
from . import runtime_manifest,signing
from .build_macos import sha256


def _free_port():
    with socket.socket() as listener:
        listener.bind(('127.0.0.1',0));return listener.getsockname()[1]


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self,request,*args,**kwargs):raise ReleaseError('smoke_redirect_refused')


def _get(port,path,token=None):
    request=urllib.request.Request(f'http://127.0.0.1:{port}{path}')
    if token:request.add_header('Authorization','Bearer '+token)
    opener=urllib.request.build_opener(urllib.request.ProxyHandler({}),_NoRedirect())
    with opener.open(request,timeout=1) as response:
        data=response.read(512*1024+1)
        if len(data)>512*1024 or response.status!=200:raise ReleaseError('smoke_response_invalid')
        if response.url!=request.full_url:raise ReleaseError('smoke_redirect_refused')
        return data


def _exercise(core,identity,home,root,config,state,*,initialize):
    (root/'tmp').mkdir(exist_ok=True,mode=0o700)
    env={'HOME':str(home),'PATH':'/usr/bin:/bin:/usr/sbin:/sbin','TMPDIR':str(root/'tmp'),'LANG':'en_US.UTF-8'}
    args=[str(core),'--config',str(config),'--state-dir',str(state)]
    process=None
    try:
        version=signing.command([core,'version'],env=env,cwd=root,timeout=15).stdout.decode()
        if identity.version not in version or ('commit='+identity.commit) not in version:raise ReleaseError('smoke_identity_mismatch')
        if initialize:signing.command([*args,'init'],env=env,cwd=root,timeout=15)
        text=config.read_text();data_port=_free_port();control_port=_free_port()
        while control_port==data_port:control_port=_free_port()
        for name,port in [('data_addr',data_port),('control_addr',control_port)]:
            pattern=r'''(?m)^(\s*'''+name+r'''\s*=\s*["'])127\.0\.0\.1:[0-9]+(["']\s*)$'''
            text,count=re.subn(pattern,lambda m:m[1]+f'127.0.0.1:{port}'+m[2],text)
            if count!=1:raise ReleaseError('smoke_config_not_literal_loopback')
        config.write_text(text)
        if state.stat().st_mode & 0o077:raise ReleaseError('smoke_state_not_private')
        for path in [config,state/'data-token',state/'control-token',state/'session-hmac-key']:
            if path.is_symlink() or path.stat().st_mode & 0o077 or path.stat().st_uid!=os.geteuid():raise ReleaseError('smoke_state_not_private')
        token=(state/'control-token').read_text()
        if not re.fullmatch('[A-Za-z0-9_-]{43}',token):raise ReleaseError('smoke_token_invalid')
        process=subprocess.Popen([*args,'serve'],env=env,cwd=root,stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,start_new_session=True)
        end=time.monotonic()+15;snapshot=None
        while time.monotonic()<end:
            if process.poll() is not None:raise ReleaseError('smoke_core_exited_early')
            try:
                _get(data_port,'/healthz');snapshot=json.loads(_get(control_port,'/api/v3/snapshot',token));break
            except (urllib.error.URLError,TimeoutError,OSError):time.sleep(.05)
        if not isinstance(snapshot,dict):raise ReleaseError('smoke_start_timeout')
        info=snapshot.get('core',{})
        if info.get('pid')!=process.pid or info.get('version')!=identity.version or info.get('commit')!=identity.commit:raise ReleaseError('smoke_identity_mismatch')
        process.send_signal(signal.SIGTERM)
        if process.wait(timeout=35)!=0:raise ReleaseError('smoke_exit_failed')
    except subprocess.TimeoutExpired:raise ReleaseError('smoke_timeout') from None
    finally:
        if process is not None and process.poll() is None:
            process.terminate()
            try:process.wait(timeout=3)
            except subprocess.TimeoutExpired:process.kill();process.wait(timeout=3)
    return {'health':True,'snapshot':True,'normal_exit':True,'private_state':True,'developer_tools_on_path':False}


def _prepare_core(app:Path,identity,home:Path,root:Path)->Path:
    core_name=runtime_manifest._core_name(app)
    source=app/'Contents/MacOS'/core_name
    env={'HOME':str(home),'PATH':'/usr/bin:/bin:/usr/sbin:/sbin','TMPDIR':str(root),'LANG':'en_US.UTF-8'}
    try:
        response=signing.command([source,'supervise','bootstrap','--source-app',app],env=env,cwd=root,timeout=60,max_output=64*1024)
    except ReleaseError as error:
        diagnostic={'event':'smoke_prepare','status':'failed','reason':error.code}
        if isinstance(error,signing.CommandFailed):
            # Keep this allowlist aligned with coreruntime's stable StageError
            # vocabulary; arbitrary child output must never reach Cloud logs.
            codes={'runtime_unsupported','source_invalid','source_changed','signature_invalid',
                   'bundle_mismatch','team_mismatch','release_manifest_invalid','app_contract_invalid',
                   'code_digest_mismatch','binary_digest_mismatch','runtime_io','runtime_version_exists',
                   'candidate_invalid','settings_invalid'}
            # Accept the pre-rename and current Core diagnostic prefixes so an
            # existing App stays inspectable during the transition.
            match=re.fullmatch(rb'(?:sluice|model-router|router): runtime staging failed: ([a-z_]+)\s*',error.stderr)
            reason=match[1].decode() if match and match[1].decode() in codes else 'bootstrap_rejected'
            platform_codes={'platform_unsupported','platform_runtime_invalid','state_secret_missing',
                            'platform_unsafe_path','platform_insecure_permissions','platform_file_exists',
                            'platform_locked','platform_file_too_large'}
            platform_match=re.match(rb'(?:sluice|model-router|router): ([a-z_]+)(?:: |\s*$)',error.stderr)
            if platform_match and platform_match[1].decode() in platform_codes:
                reason=platform_match[1].decode()
            diagnostic.update(exit=error.returncode,reason=reason)
        print(json.dumps(diagnostic),flush=True)
        raise ReleaseError('smoke_prepare_failed') from None
    try:
        candidate=json.loads(response.stdout)
        digest=sha256(source);candidate_id=identity.commit+'-'+digest
        container={'sluice':'Sluice','model-router':'ModelRouter'}.get(core_name,'LocalLLMRouter')
        version=home/'Library/Application Support'/container/'runtime/versions'/candidate_id
        core=version/core_name;manifest=version/'runtime-manifest.json'
        if candidate['candidate_id']!=candidate_id or Path(candidate['path'])!=core or Path(candidate['manifest_path'])!=manifest:
            raise ValueError()
        current=home
        for part in version.relative_to(home).parts:
            current=current/part;info=current.lstat()
            if not stat.S_ISDIR(info.st_mode) or info.st_mode & 0o022:raise ValueError()
        for path,limit in [(core,1024*1024*1024),(manifest,64*1024)]:
            info=path.lstat()
            if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or not 0<info.st_size<=limit:raise ValueError()
        build=candidate['build']
        contract_path=app/'Contents/Resources/core-runtime-contract.json'
        if contract_path.stat().st_size>256*1024:raise ValueError()
        contract=json.loads(contract_path.read_bytes())
        expected={'version':identity.version,'commit':identity.commit,'build_id':candidate_id,
                  'binary_sha256':digest,'code_sha256':contract['code_sha256']}
        if (any(build.get(k)!=v for k,v in expected.items()) or contract['version']!=identity.version
                or contract['commit']!=identity.commit or candidate.get('auto_eligible') is not True
                or json.loads(manifest.read_bytes()).get('build')!=build or sha256(core)!=digest):raise ValueError()
        return core
    except (ValueError,KeyError,TypeError,AttributeError,OSError):
        raise ReleaseError('smoke_prepared_candidate_invalid') from None


def smoke_app(app:Path,identity,work:Path,*,host_container=False)->dict:
    work.mkdir(parents=True,exist_ok=True,mode=0o700)
    parent=work
    if host_container:
        # The shipping Core trusts the OS account container, never a HOME override.
        # Keep only this run's disposable state below its application directory.
        parent=Path(pwd.getpwuid(os.geteuid()).pw_dir)/'Library/Application Support/Sluice'
        current=Path('/')
        for part in parent.parts[1:]:
            current=current/part
            if current==parent and not current.exists():current.mkdir(mode=0o700)
            if current.is_symlink() or not current.is_dir():raise ReleaseError('smoke_container_invalid')
        if parent.stat().st_uid!=os.geteuid() or parent.stat().st_mode & 0o077:
            raise ReleaseError('smoke_container_not_private')
    with tempfile.TemporaryDirectory(prefix='release-smoke-',dir=parent) as temporary:
        root=Path(temporary).resolve();home=root/'home';home.mkdir(mode=0o700)
        core=_prepare_core(app,identity,home,root)
        return {'core_prepared':True,**_exercise(core,identity,home,root,root/'config.toml',root/'state',initialize=True)}


def _records(path:Path,columns=None):
    if path.stat().st_size>32*1024*1024:raise ReleaseError('upgrade_fixture_too_large')
    with closing(sqlite3.connect('file:'+quote(str(path),safe='/')+'?mode=ro',uri=True)) as database:
        # Compare every original column while allowing migrations to add columns.
        projection=','.join('"'+column.replace('"','""')+'"' for column in columns) if columns else '*'
        cursor=database.execute('SELECT '+projection+' FROM request_records ORDER BY request_id LIMIT 65')
        columns=tuple(column[0] for column in cursor.description);rows=cursor.fetchall()
        version=database.execute('SELECT MAX(version) FROM schema_migrations').fetchone()[0]
    if len(rows)>64:raise ReleaseError('upgrade_fixture_too_large')
    return columns,rows,version


def _upgrade_router_document(raw):
    try:
        document=json.loads(raw)
        if not isinstance(document,dict):raise ValueError()
        return document
    except (ValueError,UnicodeError):
        raise ReleaseError('upgrade_settings_or_credentials_changed') from None


def smoke_upgrade(old_fixture:Path,candidate_app:Path,work:Path)->dict:
    """Probe a synthetic copy with the candidate Core; this does not run GUI installation.

    Settings bytes and custom choice are retained; runtime resolution is separately
    covered by Rust tests. Only the candidate bundled Core exercises the copied DB.
    """
    source=old_fixture.resolve();marker=source/'.release-upgrade-fixture'
    if not marker.is_file() or marker.is_symlink():raise ReleaseError('upgrade_fixture_required')
    try:layout=json.loads(marker.read_bytes())
    except ValueError:raise ReleaseError('upgrade_fixture_required') from None
    def member(name):
        value=layout.get(name)
        if not isinstance(value,str) or Path(value).is_absolute():raise ReleaseError('upgrade_fixture_path_invalid')
        path=(source/value).resolve()
        if not path.is_relative_to(source):raise ReleaseError('upgrade_fixture_path_invalid')
        return path
    home,settings_path,config,state=[member(k) for k in ['home','settings','config','state']]
    if settings_path.stat().st_size>65536:raise ReleaseError('upgrade_settings_invalid')
    raw=settings_path.read_bytes()
    try:
        settings=json.loads(raw)
        if not isinstance(settings,dict) or not isinstance(settings['router_path'],str) or type(settings.get('auto_start_core',False)) is not bool:raise ValueError()
        if settings.get('router_source') not in [None,'bundled','custom']:raise ValueError()
        if set(settings)-{'router_path','router_source','config_path','state_dir','auto_start_core'}:raise ValueError()
    except (ValueError,KeyError,TypeError):raise ReleaseError('upgrade_settings_invalid') from None
    size=0
    for path in source.rglob('*'):
        if path.is_symlink():raise ReleaseError('upgrade_fixture_symlink_forbidden')
        if path.is_file():size+=path.stat().st_size
        if size>128*1024*1024:raise ReleaseError('upgrade_fixture_too_large')
    if work.resolve().is_relative_to(source) or work.resolve().is_relative_to(candidate_app.resolve()):
        raise ReleaseError('upgrade_workdir_invalid')
    work.mkdir(parents=True,exist_ok=True,mode=0o700)
    with ExitStack() as locks:
        # A pre-rename fixture keeps its old default container and Core name.
        # ModelRouter is the immediately previous generation and is inspected
        # only to prove that no old Core is still running; a new App writes
        # Sluice.
        lock=next((path for path in [state.parent/'instance.lock',home/'Library/Application Support/LocalLLMRouter/instance.lock',home/'Library/Application Support/ModelRouter/instance.lock',home/'Library/Application Support/Sluice/instance.lock'] if path.is_file()),state.parent/'instance.lock')
        for path in [lock,state/'lock']:
            if not path.is_file():raise ReleaseError('upgrade_fixture_lock_missing')
            descriptor=os.open(path,os.O_RDWR|os.O_NOFOLLOW)
            file=locks.enter_context(os.fdopen(descriptor,'r+b'))
            try:fcntl.flock(file,fcntl.LOCK_EX|fcntl.LOCK_NB)
            except BlockingIOError:raise ReleaseError('upgrade_core_running') from None
        credentials=(state/'router.json').read_bytes()
        credential_key=(state/'credential-key').read_bytes() if os.path.lexists(state/'credential-key') else None
        with tempfile.TemporaryDirectory(prefix='upgrade-',dir=work) as temporary:
            root=Path(temporary);copy=root/'installation';shutil.copytree(source,copy)
            moved=root/'升级 Candidate 中文.app';shutil.copytree(candidate_app,moved,symlinks=True)
            core=moved/'Contents/MacOS'/runtime_manifest._core_name(moved)
            if not core.resolve().is_relative_to(moved.resolve()):raise ReleaseError('bundle_path_escape')
            build=json.loads((moved/'Contents/Resources/release-build.json').read_bytes())
            identity=parse_identity(build['version'],build['commit'])
            copied_home=copy/home.relative_to(source);copied_config=copy/config.relative_to(source);copied_state=copy/state.relative_to(source)
            columns,before,schema_before=_records(copied_state/'router.db')
            _exercise(core,identity,copied_home,root,copied_config,copied_state,initialize=False)
            _,after,schema_after=_records(copied_state/'router.db',columns)
            if after!=before:raise ReleaseError('upgrade_records_changed')
            copied_raw=(copy/settings_path.relative_to(source)).read_bytes()
            copied_router=(copied_state/'router.json').read_bytes()
            copied_key=(copied_state/'credential-key').read_bytes() if os.path.lexists(copied_state/'credential-key') else None
            key_protection_applied=False
            if copied_router != credentials:
                before_document=_upgrade_router_document(credentials)
                after_document=_upgrade_router_document(copied_router)
                if before_document.get('key_protection') is not None:
                    raise ReleaseError('upgrade_settings_or_credentials_changed')
                if not _protected_router_transition(before_document,after_document):
                    raise ReleaseError('upgrade_settings_or_credentials_changed')
                # Restore the disposable copy through the candidate Core so the
                # sealed credentials are actually proven to round-trip; the
                # original fixture and published evidence never see plaintext.
                env={'HOME':str(copied_home),'TMPDIR':str(root/'tmp'),'PATH':'/usr/bin:/bin:/usr/sbin:/sbin',
                     'LANG':'en_US.UTF-8'}
                try:
                    signing.command([core,'--config',str(copied_config),'--state-dir',str(copied_state),
                                     'keys','unprotect','--confirm'],env=env,cwd=root,timeout=30,
                                    max_output=64*1024)
                except ReleaseError:
                    raise ReleaseError('upgrade_key_protection_invalid') from None
                copied_router=(copied_state/'router.json').read_bytes()
                if _upgrade_router_document(copied_router) != before_document:
                    raise ReleaseError('upgrade_settings_or_credentials_changed')
                key_protection_applied=True
            if copied_raw!=raw:raise ReleaseError('upgrade_settings_or_credentials_changed')
            if credential_key is not None:
                if copied_key != credential_key:
                    raise ReleaseError('upgrade_settings_or_credentials_changed')
            elif copied_key is not None:
                if (not key_protection_applied or len(copied_key) != 32
                        or (copied_state/'credential-key').is_symlink()
                        or (copied_state/'credential-key').stat().st_mode & 0o077):
                    raise ReleaseError('upgrade_settings_or_credentials_changed')
    return {'settings_preserved':True,'custom_path_preserved':True,'records_preserved':True,'bundled_path_relocated':True,'auto_start_preserved':True,'key_protection_applied':key_protection_applied,'database_schema_before':schema_before,'database_schema_after':schema_after,'synthetic_fixture':True,'native_gui_installation':'NOT_RUN'}


def smoke_live_core_upgrade(old_app:Path,candidate_app:Path,work:Path)->dict:
    """Run the canonical same-source debug/tag fixture native upgrade recipe.

    Both Apps require native-upgrade-input.json/source.json resources; A also
    supplies the explicit synthetic seed. Work must be a new exclusive root.
    Production signed Apps are not fixture inputs. Legacy first migration still
    requires smoke_upgrade's normal-stop gate.
    """
    from .live_core_upgrade import run_live_core_upgrade
    result=run_live_core_upgrade(old_app,candidate_app,work)
    result['first_migration_requires_normal_stop']=True
    return result


# Original owners survive every failure. A PID in a report cannot replace a
# Popen or authorize cleanup; the calling native interpreter must be retained.
_retained_production_pairs = []


def _production_pair_ports(raw):
    """Read only the fixed synthetic schema-4 seed, not arbitrary TOML.

    Python 3.9 has no tomllib. Accept only schema_version and one literal
    [server] with its two known addresses; the actual Core still parses and
    validates the complete configuration before readiness can be accepted.
    """
    if not isinstance(raw, bytes) or not 0 < len(raw) <= 1024*1024:
        raise ReleaseError('production_pair_config_invalid')
    try:text=raw.decode('utf-8').replace('\r\n','\n')
    except UnicodeError:raise ReleaseError('production_pair_config_invalid') from None
    if re.search(r'[\x00-\x08\x0b-\x1f\x7f]',text):
        raise ReleaseError('production_pair_config_invalid')
    schema=False;server=False;ports={}
    for line in text.split('\n'):
        line=line.strip(' \t')
        if not line or line.startswith('#'):continue
        if not server:
            if not schema and re.fullmatch(r'schema_version[ \t]*=[ \t]*4[ \t]*(?:#.*)?',line):
                schema=True;continue
            if schema and re.fullmatch(r'\[server\][ \t]*(?:#.*)?',line):
                server=True;continue
            raise ReleaseError('production_pair_config_invalid')
        match=re.fullmatch(r"(data_addr|control_addr)[ \t]*=[ \t]*(['\"])127\.0\.0\.1:([1-9][0-9]{0,4})\2[ \t]*(?:#.*)?",line)
        if not match or match[1] in ports or not 0 < int(match[3]) < 65536:
            raise ReleaseError('production_pair_loopback_required')
        ports[match[1]]=int(match[3])
    if set(ports) != {'data_addr','control_addr'} or ports['data_addr'] == ports['control_addr']:
        raise ReleaseError('production_pair_loopback_required')
    return [ports['data_addr'],ports['control_addr']]


def _protected_router_shape(document):
    """Return providers for the fixed protected spelling, else None."""
    marker=document.get('key_protection') if isinstance(document,dict) else None
    if (not isinstance(marker,dict) or set(marker) != {'mode','seal'}
            or marker.get('mode') != 'aes-256-gcm-v1'
            or not isinstance(marker.get('seal'),str)
            or re.fullmatch(r'v1:[A-Za-z0-9_-]+',marker['seal']) is None):
        return None
    providers=document.get('providers')
    if not isinstance(providers,list) or not providers:return None
    for provider in providers:
        auth=provider.get('auth') if isinstance(provider,dict) else None
        if not isinstance(auth,dict):return None
        if auth.get('type') == 'api':
            if (set(auth) != {'type','key_enc'} or not isinstance(auth.get('key_enc'),str)
                    or re.fullmatch(r'v1:[A-Za-z0-9_-]+',auth['key_enc']) is None):
                return None
    return providers


def _protected_router_transition(before, after):
    """Admit exactly one plaintext-to-protected conversion of the same document."""
    if not isinstance(before,dict) or before.get('key_protection') is not None:
        return False
    providers=_protected_router_shape(after)
    old_providers=before.get('providers')
    if providers is None or not isinstance(old_providers,list) or len(old_providers) != len(providers):
        return False
    for old,new in zip(old_providers,providers):
        if not isinstance(old,dict):
            return False
        if {k:v for k,v in old.items() if k != 'auth'} != {k:v for k,v in new.items() if k != 'auth'}:
            return False
        auth=old.get('auth')
        if isinstance(auth,dict) and auth.get('type') == 'api':
            if not isinstance(auth.get('key'),str) or not auth['key']:
                return False
        elif auth != new.get('auth'):
            return False
    old_rest={k:v for k,v in before.items() if k not in ('providers','key_protection')}
    new_rest={k:v for k,v in after.items() if k not in ('providers','key_protection')}
    return old_rest == new_rest


def _only_protection_files_changed(before, after):
    if set(before) != set(after):return False
    for name in before:
        if name in ('state/router.json','state/credential-key'):continue
        if before[name] != after[name]:return False
    old,new=before['state/credential-key'],after['state/credential-key']
    return old == new or (old is None and new == 'present')


class ProductionPairMeasurement:
    """One fixed production Stage + A/B/A path, using preprepared synthetic data.

    Construction does not execute anything. Call measure() once, retain this
    object/interpreter, then freeze(destination) before signing the new outer App.
    Failure never writes an eligible receipt and never signals an unknown Core.
    """
    def __init__(self, source_app: Path, target_app: Path, prepared: Path, work: Path):
        self.apps=[Path(source_app), Path(target_app)]
        self.prepared=Path(prepared);self.work=Path(work)
        self.children=[];self.receipt=None;self._raw=None;self._attempted=False
        self._complete=False;self._lock=None;self.stages=[];self.proofs=[]
        self._private_digests={};self._plaintext_router=None

    def _private(self, path, *, directory=False, limit=1024*1024):
        import stat
        path=Path(path)
        info=path.lstat()
        if (path.is_symlink() or info.st_uid != os.geteuid() or info.st_mode & 0o077
                or not (stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode))
                or (not directory and (info.st_nlink != 1 or info.st_size > limit))):
            raise ReleaseError('production_pair_path_not_private')
        return path

    def _state(self, *, accept_key_creation=False):
        path=self.prepared/'state/lock'
        descriptor=os.open(path,os.O_RDWR|os.O_CREAT|os.O_NOFOLLOW,0o600)
        try:
            self._private(path)
            try:fcntl.flock(descriptor,fcntl.LOCK_EX|fcntl.LOCK_NB)
            except BlockingIOError:raise ReleaseError('production_pair_state_is_running') from None
            return self._closed_state(accept_key_creation=accept_key_creation)
        finally:
            os.close(descriptor)

    def _admit_provider_hosts(self, router):
        providers=router.get('providers') if isinstance(router,dict) else None
        if not isinstance(providers,list) or not providers:
            raise ReleaseError('production_pair_synthetic_provider_required')
        for provider in providers:
            if (not isinstance(provider,dict) or not isinstance(provider.get('base_url'),str)
                    or re.fullmatch(r'http://127\.0\.0\.1:[1-9][0-9]{0,4}/v1',provider['base_url']) is None):
                raise ReleaseError('production_pair_external_credentials_forbidden')
        return providers

    def _admit_plaintext_router(self, router):
        for provider in self._admit_provider_hosts(router):
            if provider.get('auth') != {'type':'api','key':'release-production-pair-only'}:
                raise ReleaseError('production_pair_external_credentials_forbidden')

    def _admit_protected_router(self, router):
        self._admit_provider_hosts(router)
        if _protected_router_shape(router) is None:
            raise ReleaseError('production_pair_external_credentials_forbidden')

    def _unprotect_router_copy(self, app_index):
        """Use the verified target Core to prove a protected baseline is synthetic.

        Only a disposable copy is converted; the prepared baseline is never
        rewritten. The plaintext result stays inside a private temporary
        directory that is removed on success and on every failure.
        """
        from . import runtime_manifest as runtime
        try:
            with tempfile.TemporaryDirectory(prefix='pair-admission-',dir=self.work) as temporary:
                root=Path(temporary)
                state=root/'state';state.mkdir(mode=0o700)
                home=root/'home';home.mkdir(mode=0o700)
                tmp=root/'tmp';tmp.mkdir(mode=0o700)
                for name,limit in (('state/router.json',1024*1024),('state/credential-key',1024*1024),
                                   ('state/router.db',32*1024*1024)):
                    source=self.prepared/name
                    self._private(source,limit=limit)
                    destination=root/name
                    shutil.copyfile(source,destination);destination.chmod(0o600)
                env={'HOME':str(home),'TMPDIR':str(tmp),'PATH':'/usr/bin:/bin:/usr/sbin:/sbin',
                     'LANG':'en_US.UTF-8'}
                try:
                    signing.command([self.apps[app_index]/'Contents/MacOS/router','--config',
                                     str(self.prepared/'config.toml'),'--state-dir',str(state),
                                     'keys','unprotect','--confirm'],env=env,cwd=root,timeout=30,
                                    max_output=64*1024)
                except ReleaseError:
                    raise ReleaseError('production_pair_protected_credentials_rejected') from None
                raw=self._private(state/'router.json').read_bytes()
        except OSError:
            raise ReleaseError('production_pair_admission_cleanup_failed') from None
        return runtime._decode(raw)

    def _presence_only(self, name, path, sha256, *, accept_key_creation=False):
        """Record presence and keep byte stability private; publish no digest."""
        digest=sha256(self._private(path)) if os.path.lexists(path) else None
        if name not in self._private_digests:
            self._private_digests[name]=digest
        elif self._private_digests[name] != digest and not (
                accept_key_creation and self._private_digests[name] is None and digest is not None):
            raise ReleaseError('production_pair_private_file_changed')
        else:
            self._private_digests[name]=digest
        return None if digest is None else 'present'

    def _pair_files(self, *, accept_key_creation=False):
        from .runtime_manifest import PAIR_FILES, PAIR_OPTIONAL_FILES, PAIR_PRESENCE_ONLY_FILES
        from .build_macos import sha256
        files={}
        for name in PAIR_FILES:
            path=self.prepared/name
            if name in PAIR_PRESENCE_ONLY_FILES:
                files[name]=self._presence_only(name,path,sha256,accept_key_creation=accept_key_creation)
            else:
                files[name]=None if name in PAIR_OPTIONAL_FILES and not os.path.lexists(path) else sha256(self._private(path))
        return files

    def _closed_state(self, *, accept_key_creation=False):
        from .runtime_manifest import _pair_encoded
        from .build_macos import sha256
        import hashlib
        files=self._pair_files(accept_key_creation=accept_key_creation)
        database=self._private(self.prepared/'state/router.db',limit=32*1024*1024)
        # Original exit closes the Core. Empty WAL shells/stale SHM can remain
        # after SQLite close; admit no WAL frames or rollback journal content.
        for suffix in ('-wal', '-shm', '-journal'):
            sidecar=Path(str(database)+suffix)
            if sidecar.exists():
                self._private(sidecar,limit=1024*1024)
                if suffix != '-shm' and sidecar.stat().st_size:
                    raise ReleaseError('production_pair_database_not_closed')
        raw=sha256(database)
        with closing(sqlite3.connect(database.as_uri()+'?mode=ro&immutable=1',uri=True)) as db:
            deadline=time.monotonic()+3
            db.set_progress_handler(lambda:int(time.monotonic()>deadline),1000)
            db.execute('PRAGMA trusted_schema=OFF');db.execute('PRAGMA query_only=ON')
            if db.execute('PRAGMA integrity_check(1)').fetchall() != [('ok',)]:
                raise ReleaseError('production_pair_database_invalid')
            schema=db.execute('SELECT type,name,tbl_name,sql FROM sqlite_master ORDER BY type,name').fetchall()
            schema += [('user_version',db.execute('PRAGMA user_version').fetchone()[0]),
                       ('application_id',db.execute('PRAGMA application_id').fetchone()[0])]
            migrations=db.execute('SELECT version,applied_at_ms,checksum FROM schema_migrations ORDER BY version LIMIT 65').fetchall()
            if not 0 < len(migrations) <= 64:raise ReleaseError('production_pair_migrations_invalid')
            ledger=''.join(str(v)+':'+checksum+'\n' for v,_,checksum in migrations).encode()
            rows={}
            for table,order in [('request_records','request_id'), ('session_bindings','session_hash,endpoint_id')]:
                values=db.execute('SELECT * FROM '+table+' ORDER BY '+order+' LIMIT 65').fetchall()
                if not 0 < len(values) <= 64:raise ReleaseError('production_pair_nonempty_data_required')
                rows[table]={'count':len(values),'sha256':hashlib.sha256(repr(values).encode()).hexdigest()}
            all_rows={}
            for table in ('schema_migrations','endpoint_selection','session_bindings','request_records',
                          'endpoint_settings','request_decisions','request_attempts'):
                values=db.execute('SELECT * FROM '+table+' LIMIT 65').fetchall()
                if len(values)>64:raise ReleaseError('production_pair_seed_too_large')
                all_rows[table]=sorted(repr(row) for row in values)
            if db.execute("SELECT 1 FROM request_records WHERE status='inflight' OR failover_state='attempting' LIMIT 1").fetchone():
                raise ReleaseError('production_pair_unfinished_data')
        if sha256(database) != raw:raise ReleaseError('production_pair_database_changed')
        for suffix in ('-wal', '-journal'):
            sidecar=Path(str(database)+suffix)
            if sidecar.exists() and (sidecar.is_symlink() or sidecar.stat().st_size):
                raise ReleaseError('production_pair_database_changed')
        return {'files':files, 'schema_sha256':hashlib.sha256(_pair_encoded(schema)).hexdigest(),
                'migrations_sha256':hashlib.sha256(_pair_encoded(migrations)).hexdigest(),
                'migration_ledger_sha256':hashlib.sha256(ledger).hexdigest(),
                'all_rows_sha256':hashlib.sha256(_pair_encoded(all_rows)).hexdigest(), 'rows':rows}

    def _launch(self, argv, env, *, output=None):
        process=subprocess.Popen([str(a) for a in argv], env=env, cwd=self.work,
            stdin=subprocess.DEVNULL, stdout=output if output is not None else subprocess.DEVNULL,
            stderr=subprocess.DEVNULL, start_new_session=True)
        owner={'process':process,'exit_code':None};self.children.append(owner)
        return owner

    def _wait(self, owner, timeout):
        # Only this exact handle's original wait establishes the exit record.
        try:code=owner['process'].wait(timeout=timeout)
        except subprocess.TimeoutExpired:raise ReleaseError('production_pair_original_wait_unresolved') from None
        owner['exit_code']=code
        if code != 0:raise ReleaseError('production_pair_exit_failed')
        return code

    def _stage(self, app, index):
        from . import runtime_manifest as runtime
        from .build_macos import sha256, code_sha256
        root=self.work/('stage-'+str(index));root.mkdir(mode=0o700)
        home=root/'home';home.mkdir(mode=0o700);tmp=root/'tmp';tmp.mkdir(mode=0o700)
        env={'HOME':str(home),'TMPDIR':str(tmp),'PATH':'/usr/bin:/bin:/usr/sbin:/sbin','LANG':'en_US.UTF-8'}
        core_name=runtime._core_name(app)
        output=root/'bootstrap.json'
        with output.open('xb') as stream:
            output.chmod(0o600)
            owner=self._launch([app/'Contents/MacOS'/core_name,'supervise','bootstrap','--source-app',app],env,output=stream)
            self._wait(owner,30)
        candidate=runtime._decode(self._private(output,limit=65536).read_bytes())
        runtime._object(candidate, {'candidate_id','path','manifest_path','build','formats','auto_eligible'})
        core=Path(candidate['path']);manifest_path=Path(candidate['manifest_path'])
        container={'sluice':'Sluice','model-router':'ModelRouter'}.get(core_name,'LocalLLMRouter')
        expected=home/'Library/Application Support'/container/'runtime/versions'/candidate['build']['build_id']
        if (core != expected/core_name or manifest_path != expected/'runtime-manifest.json'
                or core.resolve(strict=True) != core or manifest_path.resolve(strict=True) != manifest_path):
            raise ReleaseError('production_pair_stage_path_invalid')
        # Match coreruntime maxMachOBytes/maxRuntimeFileSize; metadata keeps its 1 MiB bound.
        self._private(core,limit=512 << 20);self._private(manifest_path)
        manifest=runtime._decode(manifest_path.read_bytes());contract=runtime._pair_manifest(manifest)
        if (contract != runtime.inspect_runtime_contract(app) or candidate['build'] != manifest['build']
                or candidate['formats'] != manifest['formats'] or candidate['auto_eligible'] is not True
                or manifest['build']['binary_sha256'] != sha256(core)
                or sha256(core) != sha256(app/'Contents/MacOS'/core_name)
                or manifest['build']['code_sha256'] != code_sha256(core)):
            raise ReleaseError('production_pair_stage_identity_mismatch')
        return {'core':core,'owner':owner,'manifest_path':manifest_path,'manifest_raw':manifest_path.read_bytes(),
                'manifest':manifest,'environment':env}

    def _http(self, port, path, token, *, identity=None, operation=None):
        from .runtime_manifest import _decode
        request=urllib.request.Request(f'http://127.0.0.1:{port}{path}',method='POST' if operation else 'GET')
        request.add_header('Authorization','Bearer '+token)
        if identity:request.add_header('X-ModelRouter-Core-Identity',str(identity['pid'])+':'+str(identity['started_at']))
        if operation:request.add_header('X-ModelRouter-Operation-ID',operation)
        opener=urllib.request.build_opener(urllib.request.ProxyHandler({}),_NoRedirect())
        with opener.open(request,timeout=2) as response:
            raw=response.read(512*1024+1)
            if (response.status != (202 if operation else 200) or response.url != request.full_url
                    or len(raw)>512*1024 or response.headers.get_content_type() != 'application/json'):
                raise ReleaseError('production_pair_http_invalid')
        return _decode(raw), raw

    def _only_protection_changed(self, before, after):
        if self._plaintext_router is None:return False
        if any(after[key] != before[key] for key in before if key != 'files'):return False
        if not _only_protection_files_changed(before['files'],after['files']):return False
        from . import runtime_manifest as runtime
        try:current=runtime._decode(self._private(self.prepared/'state/router.json').read_bytes())
        except ReleaseError:return False
        return _protected_router_transition(self._plaintext_router,current)

    def _exercise_stage(self, stage, port, token, before, *, allow_protection=False):
        import hashlib
        import secrets
        from .runtime_manifest import _decode
        from .build_macos import sha256
        core=stage['core'];manifest=stage['manifest'];build=manifest['build']
        if sha256(core) != build['binary_sha256'] or stage['manifest_path'].read_bytes() != stage['manifest_raw']:
            raise ReleaseError('production_pair_stage_changed')
        owner=self._launch([core,'--config',self.prepared/'config.toml','--state-dir',self.prepared/'state','serve'],stage['environment'])
        deadline=time.monotonic()+20
        while True:
            if owner['process'].returncode is not None:raise ReleaseError('production_pair_core_exited')
            try:
                live,_=self._http(port,'/api/v3/core/lifecycle',token)
                snapshot,raw=self._http(port,'/api/v3/snapshot',token)
            except (urllib.error.URLError,TimeoutError,OSError):
                if time.monotonic()>=deadline:raise ReleaseError('production_pair_readiness_timeout') from None
                time.sleep(.05);continue
            identity=live.get('identity',{})
            info=snapshot.get('core',{})
            if (identity.get('pid') != owner['process'].pid or type(identity.get('started_at')) is not int
                    or identity['started_at'] <= 0 or live.get('build') != build
                    or live.get('formats') != manifest['formats'] or live.get('control_contract') != manifest['control_contract']
                    or live.get('protocol') != 1 or info.get('pid') != identity['pid']
                    or info.get('started_at') != identity['started_at'] or info.get('version') != build['version']
                    or info.get('commit') != build['commit'] or info.get('test') is not False
                    or snapshot.get('core_build') != {'version':build['version'],'commit':build['commit']}):
                raise ReleaseError('production_pair_live_identity_mismatch')
            # Bind the authoritative startup fingerprint to the exact shared data paths.
            values=['local-llm-router-core-lifecycle-v1',build['binary_sha256'],build['version'],build['commit']]
            values += [manifest['formats'][k] for k in ('config_toml','router_json','credentials','session_binding','migration_ledger_sha256')]
            values += [str(self.prepared/'config.toml'),str(self.prepared/'state')]
            fingerprint='sha256:'+hashlib.sha256(b''.join(v.encode()+b'\0' for v in values)).hexdigest()
            if live.get('launch_fingerprint') != fingerprint:raise ReleaseError('production_pair_launch_mismatch')
            if (live.get('ready') is True and snapshot.get('data_state') == 'ready'
                    and snapshot.get('status',{}).get('ready') is True
                    and snapshot.get('recent_requests') and snapshot.get('sessions')):break
            if time.monotonic()>=deadline:raise ReleaseError('production_pair_projection_timeout')
            time.sleep(.05)
        operation=secrets.token_hex(16)
        result,_=self._http(port,'/api/v3/core/shutdown',token,identity=identity,operation=operation)
        if result != {'state':'draining','inflight':0}:raise ReleaseError('production_pair_shutdown_unconfirmed')
        code=self._wait(owner,40)
        receipt=_decode(self._private(self.prepared/'state/maintenance'/(operation+'.json'),limit=65536).read_bytes())
        after=self._state(accept_key_creation=allow_protection)
        if (after != before and not (allow_protection and self._only_protection_changed(before,after))) \
                or sha256(core) != build['binary_sha256'] or stage['manifest_path'].read_bytes() != stage['manifest_raw']:
            raise ReleaseError('production_pair_data_or_stage_changed')
        return {'build':build,'identity':identity,'launch_fingerprint':fingerprint,
                'snapshot_sha256':hashlib.sha256(raw).hexdigest(),'history_count':len(snapshot['recent_requests']),
                'session_count':len(snapshot['sessions']),'operation_id':operation,'exit_code':code,
                'exit_receipt':receipt,'data':after}

    def measure(self):
        import hashlib
        from types import SimpleNamespace
        from .archive import inspect_app, require_verification
        from . import runtime_manifest as runtime
        if self._attempted:raise ReleaseError('production_pair_single_use')
        self._attempted=True
        if any(any(c['exit_code'] is None for c in p.children) for p in _retained_production_pairs):
            raise ReleaseError('production_pair_original_owner_unresolved')
        _retained_production_pairs.append(self)
        if os.uname().sysname != 'Darwin' or os.uname().machine != 'arm64':
            raise ReleaseError('production_pair_darwin_arm64_required')
        self.apps=[p.resolve(strict=True) for p in self.apps]
        if self.prepared.is_symlink():raise ReleaseError('production_pair_path_not_private')
        self.prepared=self.prepared.resolve(strict=True)
        account=Path(pwd.getpwuid(os.geteuid()).pw_dir)
        container=account/'Library/Application Support/Sluice'
        if (not self.prepared.is_relative_to(container) or self.prepared in (container,container/'state')
                or self.prepared.is_relative_to(container/'state')):
            raise ReleaseError('production_pair_exclusive_container_required')
        current=account
        for part in self.prepared.relative_to(account).parts:
            current=current/part
            if current.is_symlink() or not current.is_dir():raise ReleaseError('production_pair_container_invalid')
        self._private(self.prepared,directory=True);self._private(self.prepared/'state',directory=True)
        marker=self._private(self.prepared/'.release-production-pair')
        if runtime._decode(marker.read_bytes()) != {'schema_version':1,'kind':'exclusive_synthetic_pair_state'}:
            raise ReleaseError('production_pair_synthetic_state_required')
        # Explicit fixed credential/content admission, no ambient auth references.
        router=runtime._decode(self._private(self.prepared/'state/router.json').read_bytes())
        if router.get('key_protection') is None:
            self._admit_plaintext_router(router)
            self._plaintext_router=router
        else:
            self._admit_protected_router(router)
        privacy=runtime._decode(self._private(self.prepared/'state/privacy.json').read_bytes())
        if privacy.get('settings',{}).get('model_enabled') is not False:
            raise ReleaseError('production_pair_model_must_be_disabled')
        ports=_production_pair_ports(self._private(self.prepared/'config.toml').read_bytes())
        self.work=self.work.absolute()
        if (self.work.exists() or self.work.resolve() != self.work
                or any(self.work.is_relative_to(p) or p.is_relative_to(self.work) for p in [*self.apps,self.prepared])):
            raise ReleaseError('production_pair_work_must_be_fresh')
        self._lock=os.open(self.prepared/'.production-pair-owner',os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600)
        fcntl.flock(self._lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        self.work.mkdir(mode=0o700)
        contracts=[]
        for app in self.apps:
            contract=runtime.inspect_runtime_contract(app)
            if contract['pairing'] != {'source_build_id':'','evidence':''}:raise ReleaseError('production_pair_measurement_not_empty')
            identity=parse_identity(contract['version'],contract['commit'])
            report=inspect_app(app,identity);require_verification(report,identity)
            # Same fixed Team as production Stage; no signing credentials needed.
            signing.verify_signature(app,SimpleNamespace(team_id='XD63JV858G'),app=True)
            signing.verify_signature(app/'Contents/MacOS'/runtime_manifest._core_name(app),SimpleNamespace(team_id='XD63JV858G'))
            self.proofs.append(report['verification']);contracts.append(contract)
        if self._plaintext_router is None:
            self._admit_plaintext_router(self._unprotect_router_copy(1))
        before=self._state()
        if (contracts[0]['commit'] == contracts[1]['commit']
                or contracts[0]['code_sha256'] == contracts[1]['code_sha256']):
            raise ReleaseError('production_pair_different_commits_and_builds_required')
        for key in ('formats','control_contract','manager_ipc'):
            if contracts[0][key] != contracts[1][key]:raise ReleaseError('production_pair_format_mismatch')
        if before['migration_ledger_sha256'] != contracts[0]['formats']['migration_ledger_sha256']:
            raise ReleaseError('production_pair_migration_required')
        self.stages=[self._stage(app,index) for index,app in enumerate(self.apps)]
        token=self._private(self.prepared/'state/control-token').read_text()
        if re.fullmatch('[A-Za-z0-9_-]{43}',token) is None:raise ReleaseError('production_pair_token_invalid')
        first=self._exercise_stage(self.stages[0],ports[1],token,before,
                                  allow_protection=self._plaintext_router is not None)
        baseline=first['data']
        executions=[first,*(self._exercise_stage(stage,ports[1],token,baseline)
                            for stage in (self.stages[1],self.stages[0]))]
        evidence={'schema_version':1,'kind':'production_core_pair_v1','source':self.stages[0]['manifest'],
                  'target':self.stages[1]['manifest'],'source_verification':self.proofs[0],
                  'target_verification':self.proofs[1],'data':baseline,
                  'staging':[{'build':stage['manifest']['build'],'pid':stage['owner']['process'].pid,
                              'exit_code':stage['owner']['exit_code']} for stage in self.stages],
                  'executions':executions}
        raw=runtime._pair_encoded(evidence)
        contract=dict(contracts[1],pairing={'source_build_id':evidence['source']['build']['build_id'],
                                          'evidence':'sha256:'+hashlib.sha256(raw).hexdigest()})
        runtime._validate_pair_evidence(contract,evidence,evidence['target']['build']['binary_sha256'])
        receipt=self.work/'production-pair-evidence.json'
        with receipt.open('xb') as stream:stream.write(raw);stream.flush();os.fsync(stream.fileno())
        receipt.chmod(0o600)
        self.receipt=receipt;self._raw=raw;self._complete=True
        return {'source_build_id':evidence['source']['build']['build_id'],
                'target_build_id':evidence['target']['build']['build_id'],
                'evidence_sha256':hashlib.sha256(raw).hexdigest(),'receipt':str(receipt)}

    def freeze(self, destination: Path):
        """Copy B into a new unsigned outer App, freeze evidence, preserve Core.

        No persisted JSON import: live successful ownership and unchanged receipt,
        manifests, data and exact signed B bytes remain prerequisites.
        """
        import hashlib
        from . import runtime_manifest as runtime
        from .build_macos import sha256
        if (not self._complete or self._raw is None or self.receipt.read_bytes() != self._raw
                or any(c['exit_code'] != 0 for c in self.children)):
            raise ReleaseError('production_pair_live_measurement_required')
        evidence=runtime._decode(self._raw)
        if self._state() != evidence['data']:raise ReleaseError('production_pair_data_changed')
        for stage in self.stages:
            if (sha256(stage['core']) != stage['manifest']['build']['binary_sha256']
                    or stage['manifest_path'].read_bytes() != stage['manifest_raw']):
                raise ReleaseError('production_pair_stage_changed')
        from types import SimpleNamespace
        from .archive import inspect_app, require_verification
        source=self.apps[1];contract=runtime.inspect_runtime_contract(source)
        identity=parse_identity(contract['version'],contract['commit'])
        report=inspect_app(source,identity);require_verification(report,identity)
        if report['verification'] != evidence['target_verification']:
            raise ReleaseError('production_pair_target_changed')
        signing.verify_signature(source,SimpleNamespace(team_id='XD63JV858G'),app=True)
        measured=evidence['target']['build']['binary_sha256']
        if sha256(source/'Contents/MacOS'/runtime_manifest._core_name(source)) != measured:raise ReleaseError('production_pair_target_changed')
        destination=Path(destination).absolute()
        if (destination.exists() or destination.resolve() != destination
                or any(destination.is_relative_to(p) or p.is_relative_to(destination) for p in [*self.apps,self.prepared,self.work])):
            raise ReleaseError('production_pair_destination_must_be_fresh')
        shutil.copytree(source,destination,symlinks=True)
        # Remove only the fresh copy's outer resource seal. Keep the signed GUI
        # executable (for its entitlements) and every nested file byte intact.
        # Final sign_app replaces that GUI/outer signature, never the Core's.
        for name in ('Contents/_CodeSignature','Contents/CodeResources'):
            path=destination/name
            if path.is_symlink():path.unlink()
            elif path.is_dir():shutil.rmtree(path)
            elif path.exists():path.unlink()
        contract['pairing']={'source_build_id':evidence['source']['build']['build_id'],
                             'evidence':'sha256:'+hashlib.sha256(self._raw).hexdigest()}
        (destination/runtime.PAIR_RESOURCE).write_bytes(self._raw)
        (destination/runtime.RESOURCE).write_text(json.dumps(contract,sort_keys=True,indent=2)+'\n')
        if sha256(destination/'Contents/MacOS'/runtime_manifest._core_name(destination)) != measured:raise ReleaseError('production_pair_target_changed')
        runtime.inspect_runtime_contract(destination)
        return destination
