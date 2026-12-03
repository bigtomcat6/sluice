"""Developer ID signing and explicit Accepted notarization. Secrets use references."""
from contextlib import contextmanager
from dataclasses import dataclass
import json
import os
from pathlib import Path
import plistlib
import re
import secrets
import selectors
import signal
import stat
import shutil
import subprocess
import sys
import tempfile
import time
from .contract import ReleaseError
from .build_macos import sha256

clock=time.monotonic
sleep=time.sleep


def _terminate_owned_group(process):
    # Popen created this session/group. The leader may have exited while a
    # descendant still owns a pipe or is writing a package we must clean up.
    try:os.killpg(process.pid,signal.SIGKILL)
    except ProcessLookupError:pass
    process.wait(timeout=5)
    deadline=time.monotonic()+5
    while True:
        try:os.killpg(process.pid,0)
        except ProcessLookupError:return
        if time.monotonic()>=deadline:raise ReleaseError('command_cleanup_failed')
        time.sleep(.01)


class CommandFailed(ReleaseError):
    """Keep bounded diagnostics available without putting them in exceptions."""
    def __init__(self,returncode,stderr):
        super().__init__('command_failed')
        self.returncode=returncode;self.stderr=stderr


def command(args, *, input=None, timeout=60, max_output=262144, env=None, cwd=None):
    """Bounded system command. Never include raw command output in exceptions."""
    if timeout<=0:raise ReleaseError('command_timeout')
    if input is not None and len(input)>65536:raise ReleaseError('command_input_too_large')
    process=None
    try:
        process=subprocess.Popen([str(a) for a in args],stdin=subprocess.PIPE if input else subprocess.DEVNULL,
                                 stdout=subprocess.PIPE,stderr=subprocess.PIPE,start_new_session=True,env=env,cwd=cwd)
        stdout=bytearray();stderr=bytearray();pending=memoryview(input or b'');offset=0
        deadline=time.monotonic()+timeout
        with selectors.DefaultSelector() as select:
            for stream,output in [(process.stdout,stdout),(process.stderr,stderr)]:
                os.set_blocking(stream.fileno(),False);select.register(stream,selectors.EVENT_READ,output)
            if input:
                os.set_blocking(process.stdin.fileno(),False);select.register(process.stdin,selectors.EVENT_WRITE,None)
            while select.get_map():
                remaining=deadline-time.monotonic()
                if remaining<=0:raise ReleaseError('command_timeout')
                for key,event in select.select(min(.1,remaining)):
                    if event & selectors.EVENT_WRITE:
                        written=os.write(key.fd,pending[offset:offset+8192]);offset+=written
                        if offset==len(pending):select.unregister(key.fileobj);key.fileobj.close()
                    else:
                        chunk=os.read(key.fd,8192)
                        if not chunk:select.unregister(key.fileobj);key.fileobj.close();continue
                        key.data.extend(chunk)
                        if len(stdout)+len(stderr)>max_output:raise ReleaseError('command_output_too_large')
        status=process.wait(timeout=max(.001,deadline-time.monotonic()))
        if status:raise CommandFailed(status,bytes(stderr))
        return subprocess.CompletedProcess(args,status,bytes(stdout),bytes(stderr))
    except BaseException as error:
        if process is not None:
            try:_terminate_owned_group(process)
            except (OSError,subprocess.TimeoutExpired):raise ReleaseError('command_cleanup_failed') from None
        if isinstance(error,(ReleaseError,KeyboardInterrupt,SystemExit)):raise
        raise ReleaseError('command_failed') from None
    finally:
        if process is not None:
            for stream in [process.stdin,process.stdout,process.stderr]:
                if stream is not None and not stream.closed:stream.close()


def report_cleanup_failure(code):
    print(json.dumps({'status':'failed','cleanup_code':code}),file=sys.stderr,flush=True)


@contextmanager
def command_operation(code):
    """Label an operation using only a caller-owned code, never child data."""
    try:yield
    except ReleaseError as error:
        if error.code not in ('command_failed','command_timeout','command_input_too_large',
                              'command_output_too_large','command_cleanup_failed'):raise
        if error.code=='command_cleanup_failed':report_cleanup_failure('command_cleanup_failed')
        raise ReleaseError(code) from None
    except OSError:raise ReleaseError(code) from None


def run_operation(code,args,**kwargs):
    with command_operation(code):return command(args,**kwargs)


@dataclass(frozen=True)
class SigningConfig:
    identity:str
    team_id:str
    certificate_ref:str
    password_ref:str
    notary_key_ref:str
    issuer_id:str
    key_id:str
    # The certificate password may be supplied in memory instead of an
    # ambient environment variable, so unrelated children never inherit it.
    password:object=None

    def __post_init__(self):
        if not re.fullmatch('[A-F0-9]{40}',self.identity) or not re.fullmatch('[A-Z0-9]{10}',self.team_id):
            raise ReleaseError('signing_identity_invalid')
        if self.password is not None and (
                not isinstance(self.password,str) or not self.password
                or len(self.password)>4096 or any(c in self.password for c in '\r\n\0')):
            raise ReleaseError('certificate_password_missing_or_invalid')


def _private_reference(reference:str)->Path:
    path=Path(reference)
    info=path.lstat()
    if not path.is_file() or path.is_symlink() or info.st_mode & 0o077 or info.st_uid!=os.geteuid():
        raise ReleaseError('credential_reference_not_private')
    return path


def _security_input(parts):
    # security.c split_line is not a shell: quoted backslashes escape the next
    # byte and adjacent shell-quoted fragments become separate arguments.
    values=[str(p) for p in parts]
    if len(values)>32 or any(any(ord(c)<32 or ord(c)==127 for c in p) for p in values):
        raise ReleaseError('security_input_invalid_or_too_large')
    line=(' '.join('"'+p.replace('\\','\\\\').replace('"','\\"')+'"' for p in values)+'\n').encode()
    if len(line)>=4096:raise ReleaseError('security_input_invalid_or_too_large')
    return line


def _edit_search_list(helper,operation,keychain):
    with command_operation('keychain_search_list_failed'):
        try:command([helper,operation,keychain],env={})
        except CommandFailed as error:
            if error.returncode==2:raise ReleaseError('keychain_search_list_unverified') from None
            raise


@contextmanager
def temporary_identity(config:SigningConfig,parent:Path):
    certificate=_private_reference(config.certificate_ref)
    password=config.password if config.password is not None else os.environ.get(config.password_ref,'')
    if (not isinstance(password,str) or not password or len(password)>4096
            or any(c in password for c in '\r\n\0')):
        raise ReleaseError('certificate_password_missing_or_invalid')
    with command_operation('keychain_staging_failed'):
        root=Path(tempfile.mkdtemp(prefix='release-keychain-',dir=parent.resolve()))
    keychain=root/'signing.keychain-db';created=False;failure=None
    helper=root/'keychain-search-list'
    try:
        with command_operation('keychain_staging_failed'):root.chmod(0o700)
        tool_env={k:os.environ[k] for k in ('DEVELOPER_DIR',) if k in os.environ}
        run_operation('keychain_search_list_helper_build_failed',
                      ['/usr/bin/xcrun','--sdk','macosx','swiftc',Path(__file__).with_name('keychain-search-list.swift'),'-o',helper],
                      env=tool_env)
        key_password=secrets.token_urlsafe(32)
        run_operation('keychain_create_failed',['/usr/bin/security','-i'],input=_security_input(['create-keychain','-p',key_password,keychain]))
        created=True
        # Signing needs this keychain on the user search list; keep every
        # existing entry so the system can still resolve the certificate chain.
        _edit_search_list(helper,'add',keychain)
        for code,parts in [
            ('keychain_settings_failed',['set-keychain-settings','-lut','7200',keychain]),
            ('keychain_unlock_failed',['unlock-keychain','-p',key_password,keychain]),
            ('keychain_import_failed',['import',certificate,'-k',keychain,'-P',password,'-T','/usr/bin/codesign']),
            ('keychain_partition_list_failed',['set-key-partition-list','-S','apple-tool:,apple:,codesign:','-s','-k',key_password,keychain]),
        ]:run_operation(code,['/usr/bin/security','-i'],input=_security_input(parts))
        try:
            identities=run_operation('keychain_find_identity_failed',['/usr/bin/security','find-identity','-v','-p','codesigning',keychain]).stdout.decode()
        except UnicodeError:raise ReleaseError('keychain_find_identity_failed') from None
        if not re.search(r'\b'+config.identity+r'\s+"Developer ID Application:',identities):
            raise ReleaseError('developer_id_identity_missing')
        certificate=run_operation('keychain_find_certificate_failed',['/usr/bin/security','find-certificate','-c','Developer ID Application','-p',keychain]).stdout
        try:
            details=run_operation('certificate_expired_or_invalid',['/usr/bin/openssl','x509','-noout','-checkend','0','-fingerprint','-sha1','-subject','-nameopt','RFC2253'],input=certificate).stdout.decode()
        except UnicodeError:raise ReleaseError('certificate_expired_or_invalid') from None
        fingerprint=re.search(r'Fingerprint=([A-Fa-f0-9:]+)',details)
        if not fingerprint or fingerprint[1].replace(':','').upper()!=config.identity or not re.search(r'(?:^|[,\n])OU='+config.team_id+r'(?:,|\n|$)',details):
            raise ReleaseError('certificate_identity_mismatch')
        yield keychain
    except BaseException as error:
        failure=error
        raise
    finally:
        try:
            if created or keychain.exists():
                try:_edit_search_list(helper,'remove',keychain)
                finally:command(['/usr/bin/security','delete-keychain',keychain])
            shutil.rmtree(root)
        except BaseException:
            if failure is None:raise ReleaseError('keychain_cleanup_failed') from None
            report_cleanup_failure('keychain_cleanup_failed')


def verify_signature(path:Path,config:SigningConfig,*,app=False,runtime=True):
    code='codesign_app_verify_failed' if runtime else 'codesign_dmg_verify_failed'
    run_operation(code,['/usr/bin/codesign','--verify',*(['--deep'] if app else []),'--strict',path])
    try:details=run_operation(code,['/usr/bin/codesign','--display','--verbose=4',path]).stderr.decode()
    except UnicodeError:raise ReleaseError(code) from None
    if ('TeamIdentifier='+config.team_id+'\n') not in details or 'Authority=Developer ID Application:' not in details:
        raise ReleaseError('signature_team_mismatch')
    if (runtime and '(runtime)' not in details) or not re.search(r'^Timestamp=.+',details,re.MULTILINE):
        raise ReleaseError('signature_runtime_or_timestamp_missing')
    return {'team_id':config.team_id,'secure_timestamp':True}


def sign_app(app:Path,config:SigningConfig)->dict:
    from .runtime_manifest import _core_name,inspect_runtime_contract
    from . import guard_ort
    # Inspect bytes before loading credentials and again after signing. No Core
    # is executed here. Metadata was frozen by build_app; signing never repairs it.
    runtime_contract=inspect_runtime_contract(app)
    guard_ort.verify_app(app)
    root=app.resolve();main=root/'Contents/MacOS/sluice-gui'
    measured=runtime_contract['pairing'] != {'source_build_id':'','evidence':''}
    core=root/'Contents/MacOS'/_core_name(app);frozen_core=sha256(core) if measured else None
    with temporary_identity(config,app.parent) as keychain:
        entitlements=run_operation('codesign_app_entitlements_failed',['/usr/bin/codesign','--display','--entitlements',':-',main if measured else app]).stdout
        try:values=plistlib.loads(entitlements) if entitlements else {}
        except Exception:raise ReleaseError('entitlements_invalid') from None
        if values.get('com.apple.security.get-task-allow'):raise ReleaseError('debug_entitlement_forbidden')
        entitlement_file=keychain.parent/'entitlements.plist';entitlement_file.write_bytes(plistlib.dumps(values))
        nested=[]
        for path in root.rglob('*'):
            if path.is_symlink():
                if not path.resolve().is_relative_to(root):raise ReleaseError('bundle_path_escape')
                continue
            if path.is_dir() and path.suffix in ['.framework','.app','.xpc']:nested.append(path)
            elif path.is_file() and path!=main:
                with path.open('rb') as stream:magic=stream.read(4)
                if magic in [b'\xcf\xfa\xed\xfe',b'\xfe\xed\xfa\xcf',b'\xca\xfe\xba\xbe']:nested.append(path)
        for path in sorted(nested,key=lambda p:len(p.parts),reverse=True):
            # The paired copy carries the already signed, measured Core. Every
            # nested signature must remain valid; finalization signs only outer.
            if not measured:
                run_operation('codesign_app_nested_failed',['/usr/bin/codesign','--force','--sign',config.identity,'--keychain',keychain,'--options','runtime','--timestamp',path])
            verify_signature(path,config)
        # Developer ID re-signing changes each nested signature's raw length but
        # not its measured code identity. Re-seal the exact final sizes and prove
        # the pair still matches the sealed resource before the outer signature.
        guard_ort.refresh_app_resource(app,guard_ort.measure_app(app))
        guard_ort.verify_app(app)
        run_operation('codesign_app_failed',['/usr/bin/codesign','--force','--sign',config.identity,'--keychain',keychain,'--options','runtime','--timestamp','--entitlements',entitlement_file,app])
        result=verify_signature(app,config,app=True)
        if (measured and sha256(core)!=frozen_core) or inspect_runtime_contract(app)!=runtime_contract:
            raise ReleaseError('runtime_contract_mismatch')
    return result


def _remaining(deadline):
    remaining=deadline-clock()
    if remaining<=0:raise ReleaseError('deadline_exceeded')
    return min(60,remaining)


def notarize_and_staple(path:Path,config:SigningConfig,deadline:float,*,identity=None)->dict:
    key=_private_reference(config.notary_key_ref)
    kind='app' if path.suffix=='.app' else 'dmg'
    credentials=['--key',key,'--key-id',config.key_id,'--issuer',config.issuer_id]
    with tempfile.TemporaryDirectory(prefix='release-notary-',dir=path.parent) as temporary:
        upload=path
        if kind=='app':
            upload=Path(temporary)/'application.zip'
            run_operation('notary_app_zip_failed',['/usr/bin/ditto','-c','-k','--keepParent',path,upload],timeout=_remaining(deadline))
        artifact_digest=sha256(upload)
        response=run_operation(f'notary_{kind}_submit_failed',['xcrun','notarytool','submit',upload,*credentials,'--output-format','json','--no-wait'],timeout=_remaining(deadline))
        try:
            submission=json.loads(response.stdout)['id']
            if not re.fullmatch('[0-9a-fA-F-]{36}',submission):raise ValueError()
        except (ValueError,KeyError,TypeError):raise ReleaseError('notary_response_invalid') from None
        event={'event':'notarization','submission_id':submission,'artifact_kind':kind,
               'artifact_sha256':artifact_digest,'version':identity.version if identity else None,'commit':identity.commit if identity else None}
        status='Submitted'
        print(json.dumps({**event,'phase':'submitted','status':status}),flush=True)
        try:
            while True:
                response=run_operation(f'notary_{kind}_info_failed',['xcrun','notarytool','info',submission,*credentials,'--output-format','json'],timeout=_remaining(deadline))
                try:record=json.loads(response.stdout);received_status=record['status']
                except (ValueError,KeyError,TypeError):raise ReleaseError('notary_response_invalid') from None
                if record.get('id')!=submission:raise ReleaseError('notary_identity_mismatch')
                status=received_status if received_status in ['Accepted','Invalid','Rejected','In Progress','Uploaded'] else 'Unknown'
                if status=='Accepted':break
                if status not in ['In Progress','Uploaded']:raise ReleaseError('notarization_rejected')
                sleep(min(10,_remaining(deadline)))
            run_operation(f'notary_{kind}_staple_failed',['xcrun','stapler','staple',path],timeout=_remaining(deadline))
            if kind=='app':
                # Stapler can create a 0664 ticket; production staging rejects group writes.
                try:
                    descriptor=os.open(path/'Contents/CodeResources',os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK)
                    with os.fdopen(descriptor,'rb') as ticket:
                        info=os.fstat(ticket.fileno())
                        if not stat.S_ISREG(info.st_mode):raise ReleaseError('notary_ticket_invalid')
                        os.fchmod(ticket.fileno(),stat.S_IMODE(info.st_mode) & ~0o022)
                except OSError:raise ReleaseError('notary_ticket_invalid') from None
            run_operation(f'notary_{kind}_validate_failed',['xcrun','stapler','validate',path],timeout=_remaining(deadline))
        except BaseException as error:
            print(json.dumps({**event,'phase':'failed','status':status,'code':error.code if isinstance(error,ReleaseError) else 'cancelled'}),flush=True)
            raise
        print(json.dumps({**event,'phase':'complete','status':status}),flush=True)
    return {'submission_id':submission,'notarization_status':'Accepted'}
