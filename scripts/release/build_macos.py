"""Pinned tools and a real Tauri/Core build, consumed by the native Xcode target."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import plistlib
import re
import shutil
import signal
import subprocess
import sys
import struct
import tarfile
import tempfile
import threading
import zipfile
from .contract import ReleaseError, parse_identity
from . import guard_ort


def sha256(path: Path) -> str:
    with path.open('rb') as stream:
        digest = hashlib.sha256()
        for chunk in iter(lambda: stream.read(1024*1024), b''):
            digest.update(chunk)
        return digest.hexdigest()


def receipt_paths(work, gate):
    return Path(work)/(gate+'.json'),Path(work)/(gate+'.log')


def code_sha256(path: Path, *, env=None) -> str:
    """Hash exact unsigned Mach-O bytes, allowing only signature replacement.

    Xcode and Developer ID signing change LC_CODE_SIGNATURE and __LINKEDIT.
    Apple's removal tool normalizes these on a private copy; original bytes
    and the installed app are never modified by inspection.
    """
    with path.open('rb') as stream:
        header=stream.read(32)
        if len(header) != 32 or struct.unpack_from('<I',header)[0] != 0xfeedfacf:
            raise ReleaseError('binary_invalid_macho')
        ncmds,size=struct.unpack_from('<2I',header,16)
        if size > 16*1024*1024:
            raise ReleaseError('binary_invalid_load_commands')
        commands=stream.read(size)
    offset=0
    signed=False
    for _ in range(ncmds):
        if offset+8 > len(commands):
            raise ReleaseError('binary_invalid_load_commands')
        command,length=struct.unpack_from('<2I',commands,offset)
        if length < 8 or offset+length > len(commands):
            raise ReleaseError('binary_invalid_load_commands')
        signed |= command == 0x1d
        offset += length
    if not signed:
        return _unsigned_code_hash(path)
    with tempfile.TemporaryDirectory(prefix='release-code-') as temporary:
        copy=Path(temporary)/'payload'
        shutil.copy2(path,copy)
        process=subprocess.run(['/usr/bin/codesign','--remove-signature',str(copy)],capture_output=True,
                               env=_without_updater_secrets(os.environ if env is None else env))
        if process.returncode:
            raise ReleaseError('binary_signature_unreadable')
        return _unsigned_code_hash(copy)


def _unsigned_code_hash(path: Path) -> str:
    # codesign removal restores file ranges, but retains signature-dependent
    # virtual padding in __LINKEDIT. That symbol/signature segment contains no
    # executable instructions; normalize only its vmsize, retaining every file
    # byte, mapping offset, protection and all other load-command fields.
    with path.open('rb') as stream:
        header=stream.read(32)
        ncmds,size=struct.unpack_from('<2I',header,16)
        commands=bytearray(stream.read(size))
        offset=0
        for _ in range(ncmds):
            command,length=struct.unpack_from('<2I',commands,offset)
            if command == 0x19 and length >= 72 and commands[offset+8:offset+24].rstrip(b'\0') == b'__LINKEDIT':
                struct.pack_into('<Q',commands,offset+32,0)
            offset += length
        digest=hashlib.sha256(header+commands)
        for chunk in iter(lambda: stream.read(1024*1024), b''):
            digest.update(chunk)
        return digest.hexdigest()


def unsigned_snapshot_code_sha256(path: Path) -> str:
    """Hash a proven unsigned snapshot without a tool or ambient temp path."""
    import stat
    fd=os.open(path,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK|os.O_CLOEXEC)
    try:
        before=os.fstat(fd)
        if not stat.S_ISREG(before.st_mode) or before.st_nlink!=1 or not 32<=before.st_size<=512*1024*1024:
            raise ReleaseError('binary_invalid_macho')
        with os.fdopen(fd,'rb',closefd=False) as stream:
            header=stream.read(32)
            if len(header)!=32 or struct.unpack_from('<I',header)[0]!=0xfeedfacf:
                raise ReleaseError('binary_invalid_macho')
            count,size=struct.unpack_from('<II',header,16)
            if size>16*1024*1024 or size>before.st_size-32:
                raise ReleaseError('binary_invalid_load_commands')
            commands=stream.read(size)
        offset=0
        for _ in range(count):
            if offset+8>len(commands):raise ReleaseError('binary_invalid_load_commands')
            command,length=struct.unpack_from('<II',commands,offset)
            if length<8 or offset+length>len(commands):raise ReleaseError('binary_invalid_load_commands')
            if command==0x1d:raise ReleaseError('binary_snapshot_still_signed')
            offset+=length
        if offset!=len(commands):raise ReleaseError('binary_invalid_load_commands')
        result=_unsigned_code_hash(path)
        def identity(s):return (s.st_dev,s.st_ino,s.st_size,s.st_mtime_ns,s.st_mode,s.st_nlink)
        if identity(before)!=identity(os.fstat(fd)) or identity(before)!=identity(os.stat(path,follow_symlinks=False)):
            raise ReleaseError('binary_snapshot_changed')
        return result
    finally:os.close(fd)


def verify_download(path: Path, expected: str):
    if not re.fullmatch('[0-9a-f]{64}', expected) or sha256(path) != expected:
        raise ReleaseError('toolchain_hash_mismatch')


def validate_build_number(text: str) -> str:
    if not re.fullmatch('[1-9][0-9]{0,8}', text):
        raise ReleaseError('invalid_build_number')
    return text


def validate_sdk_version(text: str):
    if not re.fullmatch(r'[0-9]+(?:\.[0-9]+){0,2}', text) or int(text.split('.')[0]) < 26:
        raise ReleaseError('macos_sdk_too_old')


def _unpack(archive: Path, dest: Path):
    dest.mkdir()
    if archive.name.endswith('.zip'):
        with zipfile.ZipFile(archive) as bundle:
            for entry in bundle.infolist():
                if not (dest/entry.filename).resolve().is_relative_to(dest.resolve()):
                    raise ReleaseError('toolchain_path_escape')
            bundle.extractall(dest)
            for entry in bundle.infolist():
                mode = (entry.external_attr >> 16) & 0o777
                if mode:
                    (dest/entry.filename).chmod(mode)
    else:
        with tarfile.open(archive) as bundle:
            # The Xcode-provided Python is 3.9: implement bounded-path extraction
            # here instead of relying on tarfile's newer filter= parameter.
            root = dest.resolve()
            for member in bundle:
                path = dest/member.name
                if not path.resolve().is_relative_to(root):
                    raise ReleaseError('toolchain_path_escape')
                if not (member.isfile() or member.isdir() or member.issym() or member.islnk()):
                    raise ReleaseError('toolchain_special_file')
                if member.issym() or member.islnk():
                    target = (path.parent/member.linkname) if member.issym() else (dest/member.linkname)
                    if not target.resolve().is_relative_to(root):
                        raise ReleaseError('toolchain_path_escape')
                bundle.extract(member,dest,set_attrs=False,**({'filter':'data'} if hasattr(tarfile,'data_filter') else {}))
                if not member.issym():
                    path.chmod(member.mode & 0o777)


def ensure_toolchains(manifest: Path, work: Path, env=None) -> dict[str, Path]:
    work = work.resolve()
    work.mkdir(parents=True, exist_ok=True, mode=0o700)
    child_env = _without_updater_secrets(os.environ if env is None else env)
    spec = json.loads(manifest.read_text())
    result = {}
    for name, entry in spec.items():
        # ci_go records the hosted-CI Go archives. It is not a release
        # toolchain this macOS build installs.
        if name == 'ci_go':
            continue
        install = work/(name+'-'+entry['version'])
        binary = install/({'rust':'bin/rustc','go':'bin/go','node':'bin/node'}.get(name,'bun'))
        if not (install/'.ready').exists():
            with tempfile.TemporaryDirectory(prefix=name+'-', dir=work) as temporary:
                stage = Path(temporary)
                prefix = stage/'installed'
                prefix.mkdir()
                components = entry.get('components', [entry])
                for component in components:
                    url = component['url']
                    archive = stage/url.rsplit('/',1)[1]
                    _run_logged(['/usr/bin/curl','-q','--fail','--location','--silent','--show-error',
                                 '--proto','=https','--proto-redir','=https','--connect-timeout','15',
                                 '--max-time','600','--output',str(archive),url],env=child_env)
                    verify_download(archive, component['sha256'])
                    unpacked = stage/('unpacked-'+component.get('name',name))
                    _unpack(archive, unpacked)
                    if name == 'rust':
                        installer = next(unpacked.glob('*/install.sh'))
                        _run_logged(['/bin/sh',str(installer),'--prefix='+str(prefix),
                                     '--disable-ldconfig'],env=child_env)
                    elif name == 'go':
                        shutil.copytree(unpacked/'go',prefix,dirs_exist_ok=True)
                    elif name == 'node':
                        (prefix/'bin').mkdir(exist_ok=True)
                        shutil.copy2(next(unpacked.glob('*/bin/node')),prefix/'bin/node')
                    else:
                        shutil.copy2(next(unpacked.glob('*/bun')),prefix/'bun')
                (prefix/'.ready').write_text(json.dumps(entry,sort_keys=True))
                if install.exists():
                    raise ReleaseError('toolchain_incomplete_install')
                prefix.rename(install)
        if (install/'.ready').read_text() != json.dumps(entry,sort_keys=True):
            raise ReleaseError('toolchain_manifest_changed')
        version = subprocess.check_output([str(binary), 'version' if name == 'go' else '--version'],text=True,env=child_env)
        expected = ('go' if name == 'go' else 'v' if name == 'node' else '')+entry['version']
        if expected not in version.split():
            raise ReleaseError('toolchain_version_mismatch')
        result[name] = binary
    result['cargo'] = result['rust'].with_name('cargo')
    cargo_version=subprocess.check_output([str(result['cargo']),'--version'],text=True,env=child_env)
    if spec['rust']['version'] not in cargo_version.split():
        raise ReleaseError('toolchain_version_mismatch')
    return result


# Historical archive manifests embedded the pre-Linux-race gate list. This is
# not the execution plan: archive.require_verification still checks those old
# proofs for compatibility. New macOS runs use MACOS_REGRESSION_GATES below.
REGRESSION_GATES = ['gui-types','gui-build','rust-tests','gui-tests','release-python','go-fast','go-integration','go-race','go-platform']
# The Linux CI race status is required at promotion; macOS execution runs no race gate.
MACOS_REGRESSION_GATES = ['gui-types','gui-build','rust-tests','gui-tests','release-python','go-fast','go-integration','go-platform']
# The Rust decision static library is the +1 gate in the release regression.
# Every Go Core gate below links it, so it runs before them and is reported in
# the same JSON. A complete run is 8 gates plus rust-ffi.
RUST_FFI_GATE = 'rust-ffi'
GO_LINK_GATES = frozenset({'go-fast','go-integration','go-platform'})
# The rust-ffi receipt is reusable only while the linked archive and the cgo
# header generated next to the Core agree with the bytes that were recorded.
# Otherwise a resume in a clean worktree could report a pass for a library the
# next Go link does not have.
RUST_FFI_ARTIFACTS = ('build/rust-lib/darwin-arm64/libsluice_ffi.a',
                      'internal/decisions/ffi_archive_default_darwin_arm64.h')
GATE_HEARTBEAT_SECONDS = 60


def _gate_heartbeat(name,done):
    # Keep long regression logs active within a hosted job timeout.
    while not done.wait(GATE_HEARTBEAT_SECONDS):
        print('release_gate '+name+' RUNNING',flush=True)


def _terminate(process):
    # Children always start in their own session. On interruption, terminate
    # exactly this run's process group, never unrelated work. The leader may
    # exit on TERM while a same-group descendant ignores it, so the final KILL
    # targets the group rather than only the already-reaped leader.
    try:os.killpg(process.pid,signal.SIGTERM)
    except (ProcessLookupError,PermissionError,OSError):pass
    try:
        process.wait(timeout=2)
    except (subprocess.TimeoutExpired,ChildProcessError,KeyboardInterrupt):pass
    try:os.killpg(process.pid,signal.SIGKILL)
    except (ProcessLookupError,PermissionError,OSError):pass
    try:process.wait(timeout=2)
    except (subprocess.TimeoutExpired,ChildProcessError,KeyboardInterrupt):pass


def _run_logged(args, *, cwd=None, env=None, stdout=None, stderr=subprocess.STDOUT,
                check=True, umask=0o022):
    child_env=_without_updater_secrets(os.environ if env is None else env)
    process=subprocess.Popen(args,cwd=cwd,env=child_env,stdout=stdout,stderr=stderr,
                             umask=umask,start_new_session=True)
    try:
        code=process.wait()
    except BaseException:
        _terminate(process)
        raise
    if check and code:
        raise subprocess.CalledProcessError(code,args)
    return subprocess.CompletedProcess(args,code)


# Updater signing inputs and the explicit updater request belong only to the
# post-build updater signer. A dependency install, compilation or toolchain
# probe must never inherit them.
UPDATER_SIGNING_INPUTS = ('TAURI_SIGNING_PRIVATE_KEY','TAURI_SIGNING_PRIVATE_KEY_PATH',
                          'TAURI_SIGNING_PRIVATE_KEY_PASSWORD','MODELROUTER_RELEASE_UPDATER')


def _without_updater_secrets(env):
    return {key:value for key,value in env.items()
            if key not in UPDATER_SIGNING_INPUTS}


def _credential_environment(env):
    return {key:value for key,value in env.items()
            if re.search(r'TOKEN|SECRET|PASSWORD|PRIVATE_KEY|CERTIFICATE_P12',key,re.I)}


def _gate_diagnostics(path: Path, env: dict):
    # Retain only standard error summaries from a bounded tail. Child gates
    # cannot read release credentials; redact known values again defensively.
    timeouts=[]
    timeout_line=re.compile(rb'panic: test timed out after (?:\d+(?:\.\d+)?(?:h|m|s|ms|us|\xc2\xb5s|ns))+')
    with path.open('rb') as stream:
        # A Go timeout's goroutine dump can push its headline out of the tail.
        line_start=True
        while len(timeouts)<4:
            line=stream.readline(4096)
            if not line:break
            if line_start and len(line)<=128 and timeout_line.fullmatch(line.rstrip(b'\r\n')):
                timeouts.append(line.decode('utf-8').rstrip('\r\n'))
            line_start=line.endswith(b'\n')
        stream.seek(0,os.SEEK_END)
        start=max(0,stream.tell()-32768);stream.seek(start)
        data=stream.read(32768)
    if start:data=data.partition(b'\n')[2]
    text=data.decode('utf-8','replace')
    values=[]
    for value in _credential_environment(env).values():
        if value:values.extend([value,*value.splitlines()])
    for value in sorted(set(values),key=len,reverse=True):
        if value:text=text.replace(value,'<redacted>')
    text=re.sub(r'\x1b\[[0-?]*[ -/]*[@-~]','',text)
    text=re.sub(r'\b(?:github_pat_|gh[pousr]_)[A-Za-z0-9_]+','<redacted-token>',text)
    text=re.sub(r'\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+','<redacted-jwt>',text)
    text=re.sub(r'https?://[^\s<>"\']+','<redacted-url>',text)
    summary=re.compile(r'^\s*(?:error(?:\[[^\]]+\])?:|Caused by:|failed to |could not |warning:|note:|thread .* panicked at |called .* on an .* value: Os \{ code: \d+, kind: \w+, message:|-->|= note:|\[\d+\])|\berror (?:TS\d+|E\d+):|^\s*[^:\s]+\.(?:go|rs|py|ts):\d+')
    enum_summary=re.compile(r'^\s*(?:left|right): (?:Err\([A-Za-z_][A-Za-z_0-9]*\)|Ok\(None\))$')
    lines=[''.join(c for c in line if c.isprintable() or c=='\t')
           for line in text.splitlines() if summary.search(line) or enum_summary.fullmatch(line)]
    prefix='\n'.join(timeouts)+('\n' if timeouts else '')
    result=prefix+'\n'.join(lines[-32:])[-(8192-len(prefix)):]
    if result:print('release_gate_diagnostics\n'+result,flush=True)


def _gate_plan(repo,tools):
    return {
        'rust-ffi':([[str(tools['go']),'run','./scripts/build-ffi','--target','darwin/arm64',
                      '--cargo',str(tools['cargo']),'--rustc',str(tools['rust'])]],repo),
        'gui-types':([[str(tools['bun_gui']),'x','vue-tsc','--noEmit']],repo/'apps/gui'),
        'gui-build':([[str(tools['bun_gui']),'run','build']],repo/'apps/gui'),
        'rust-tests':([[str(tools['go']),'mod','download'],
                       [str(tools['cargo']),'test','--locked','--manifest-path',
                        'apps/gui/src-tauri/Cargo.toml','--','--test-threads=1']],repo),
        'gui-tests':([[str(tools['bun_gui']),'x','vitest','run','--maxWorkers=1',
                       '--testTimeout=20000']],repo/'apps/gui'),
        'release-python':([[sys.executable,'-m','unittest','discover','-s',
                            'scripts/release/tests','-v']],repo),
        'go-fast':([[str(tools['go']),'run','./scripts/verify','fast']],repo),
        'go-integration':([[str(tools['go']),'run','./scripts/verify','integration']],repo),
        'go-platform':([[str(tools['go']),'run','./scripts/verify','platform']],repo),
    }


def verify_release(repo: Path, tools: dict, work: Path, env: dict, *, selected=None, evidence=None) -> dict:
    """Run independent regression gates, optionally reusing local evidence.

    An ordinary gate failure does not hide the other gates' results, but it can
    never produce a complete PASS. Source changes or interrupted runs propagate
    immediately and leave verification.json absent.
    """
    selected=set(MACOS_REGRESSION_GATES if selected is None else selected)
    if not selected.issubset(MACOS_REGRESSION_GATES):raise ReleaseError('regression_gate_invalid')
    work.mkdir(parents=True,exist_ok=True)
    (work/'verification.json').unlink(missing_ok=True)
    test_env=dict(env)
    for key in _credential_environment(test_env):test_env.pop(key)
    for key in ['ROUTER_VERSION','ROUTER_COMMIT','ROUTER_BUILD_DATE']:
        test_env.pop(key,None)
    for key,dirname in [('GOMODCACHE','go-mod-cache'),('GOCACHE','go-build-cache')]:
        cache=work/dirname
        cache.mkdir(mode=0o700,exist_ok=True)
        test_env[key]=str(cache)
    test_env['ROUTER_BUN']=str(tools['bun_root'])
    test_env['CGO_ENABLED']='1'
    test_env['MACOSX_DEPLOYMENT_TARGET']='26.0'
    test_env.pop('GOOS',None);test_env.pop('GOARCH',None)
    # Every Go Core gate links the Rust decision library. Build it with the
    # same pinned toolchain the release uses before the first gate, never via
    # an ambient rustc. It is a first-class gate in the result: a failure is
    # recorded and cannot be hidden by another failing gate or become PASS.
    plan=_gate_plan(repo,tools)
    include_rust_ffi=bool(selected & GO_LINK_GATES)
    ordered=[RUST_FFI_GATE]+MACOS_REGRESSION_GATES
    gates=[];failures=[]
    for name in ordered:
        selected_here=name in selected or (name == RUST_FFI_GATE and include_rust_ffi)
        commands,cwd=plan[name]
        artifacts=tuple(repo/path for path in RUST_FFI_ARTIFACTS) if name == RUST_FFI_GATE else ()
        if evidence is not None and evidence.reuse(name,commands,cwd,test_env,artifacts):
            log=work/(name+'.log')
            gates.append({'name':name,'exit':0,'source':'reused','log':log.name})
            print('release_gate '+name+' REUSED',flush=True)
            continue
        if not selected_here:continue
        if evidence is not None:evidence.invalidate(name)
        log=work/(name+'.log')
        with log.open('w') as stream:
            done=threading.Event()
            heartbeat=threading.Thread(target=_gate_heartbeat,args=(name,done),daemon=True)
            heartbeat.start()
            try:
                for args in commands:
                    _run_logged(args,cwd=cwd,env=test_env,stdout=stream,umask=0o022)
            except subprocess.CalledProcessError as error:
                code=error.returncode
            except OSError:
                code=127
            else:
                code=0
            finally:
                done.set();heartbeat.join()
        entry={'name':name,'exit':code,'source':'executed','log':log.name}
        if code:
            print('release_gate '+name+' FAIL exit='+str(code),flush=True)
            _gate_diagnostics(log,env)
            gates.append(entry)
            failures.append(name)
            continue
        if evidence is not None:evidence.record(name,commands,cwd,test_env,artifacts)
        gates.append(entry)
        print('release_gate '+name+' PASS',flush=True)
    if evidence is not None:evidence.check_source()
    if failures:
        summary={'status':'failed','commit':env.get('ROUTER_COMMIT'),
                 'source_clean':True,'gates':gates}
        print('release_regression_summary '+json.dumps(summary,separators=(',',':')),flush=True)
        raise ReleaseError('release_regression_failed')
    required={RUST_FFI_GATE,*MACOS_REGRESSION_GATES}
    complete=(len(gates)==len(required)
              and {entry['name'] for entry in gates}==required
              and all(entry['exit']==0 for entry in gates))
    result={'status':'passed' if complete else 'partial',
            'commit':env.get('ROUTER_COMMIT'),'source_clean':True,'gates':gates}
    (work/'verification.json').write_text(json.dumps(result,indent=2)+'\n')
    return result


def build_app(repo: Path, identity, output: Path, build_number: str) -> Path:
    validate_build_number(build_number)
    repo = repo.resolve()
    output = output.resolve()
    # Every child before the final outer signature runs without updater keys.
    pre_sign_env = _without_updater_secrets(os.environ)
    head=subprocess.check_output(['git','rev-parse','HEAD'],cwd=repo,text=True,env=pre_sign_env).strip()
    if head!=identity.commit:raise ReleaseError('build_source_mismatch')
    hosted=(pre_sign_env.get('GITHUB_ACTIONS')=='true'
            and pre_sign_env.get('RUNNER_ENVIRONMENT')=='github-hosted')
    if hosted and subprocess.check_output(['git','status','--porcelain','--untracked-files=no'],cwd=repo,text=True,env=pre_sign_env).strip():
        raise ReleaseError('build_checkout_dirty')
    if hosted:
        # The dispatch helper may differ from an older candidate commit; the
        # workflow must pin the exact candidate it asked this archive to build.
        pinned=pre_sign_env.get('SLUICE_CANDIDATE_SHA') or pre_sign_env.get('RELEASE_COMMIT')
        if pinned!=identity.commit:raise ReleaseError('build_source_mismatch')
    output.mkdir(parents=True,exist_ok=True)
    validate_sdk_version(subprocess.check_output(['xcrun','--sdk','macosx','--show-sdk-version'],text=True,env=pre_sign_env).strip())
    tools = ensure_toolchains(Path(__file__).with_name('toolchains.json'), Path(pre_sign_env.get('RELEASE_TOOLS_DIR',str(output/'tools'))),env=pre_sign_env)
    env = dict(pre_sign_env)
    env.update(PATH=str(tools['node'].parent)+':'+str(tools['rust'].parent)+':'+str(tools['go'].parent)+':'+str(tools['bun_gui'].parent)+':'+env.get('PATH',''),
               CARGO_TARGET_DIR=str(output/'cargo-target'), MACOSX_DEPLOYMENT_TARGET='26.0',
               ROUTER_VERSION=identity.version, ROUTER_COMMIT=identity.commit,
               CGO_ENABLED='1',GOOS='darwin',GOARCH='arm64')
    # Cargo uses its pinned binary directly (no rustup proxy or host toolchain selection).
    env['RUSTC'] = str(tools['rust'])
    # Build the static decision library before any Go compile; the Core has no
    # pure-Go fallback. rustlib also pins MACOSX_DEPLOYMENT_TARGET and remaps
    # source paths so no build-host path enters the Core.
    subprocess.run([str(tools['go']),'run','./scripts/build-ffi','--target','darwin/arm64',
                    '--cargo',str(tools['cargo']),'--rustc',str(tools['rust'])],
                   cwd=repo,env=env,check=True)
    subprocess.run([str(tools['bun_root']),'install','--frozen-lockfile'],cwd=repo,env=env,check=True)
    gui = repo/'apps/gui'
    subprocess.run([str(tools['bun_gui']),'install','--frozen-lockfile'],cwd=gui,env=env,check=True)
    # Hosted Actions builds distribution bytes; full regression runs independently on the same commit.
    verification={'status':'not_run','scope':'external','commit':identity.commit,'source_clean':True,'gates':[]} if hosted else None
    overlay = output/'tauri-release.json'
    overlay.write_text(json.dumps({'version':identity.version,'bundle':{'macOS':{'minimumSystemVersion':'26.0','signingIdentity':'-'}}}))
    tauri_env=dict(env)
    for key in _credential_environment(tauri_env):tauri_env.pop(key)
    # Tauri gives this variable precedence over the ad-hoc overlay. Formal
    # signing credentials belong exclusively to the bound post-build hook.
    tauri_env.pop('APPLE_SIGNING_IDENTITY',None)
    # GitHub Actions sets CI=true; Tauri's CLI accepts lowercase boolean values.
    # Keep the original hosted context for gates and the post-build hook.
    if tauri_env.get('CI','').lower() in ['true','false']:
        tauri_env['CI']=tauri_env['CI'].lower()
    subprocess.run([str(tools['bun_gui']),'run','tauri','build','--target','aarch64-apple-darwin',
                    '--config',str(overlay),'--bundles','app','--','--locked'],cwd=gui,env=tauri_env,check=True)
    app = output/'Sluice.app'
    if app.exists():
        shutil.rmtree(app)
    shutil.copytree(output/'cargo-target/aarch64-apple-darwin/release/bundle/macos/Sluice.app',app,symlinks=True)
    stamp = subprocess.check_output(['git','show','-s','--format=%cI',identity.commit],cwd=repo,text=True,env=env).strip()
    flags = f'-s -w -X sluice/internal/app.Version={identity.version} -X sluice/internal/app.Commit={identity.commit} -X sluice/internal/app.BuildDate={stamp}'
    # The helper pair is signed and measured first; Core embeds that fixed
    # manifest and is built afterwards. Distribution signing later replaces the
    # nested signatures only, so the measured code identity remains the same.
    artifacts = guard_ort.prepare(repo, output/'guard-ort', cargo=tools['cargo'], rustc=tools['rust'])
    guard_ort.install_into_app(app, artifacts)
    guard_ort.write_app_resource(app, artifacts)
    overlay = guard_ort.write_overlay(repo, output/'guard-ort', artifacts)
    try:
        subprocess.run([str(tools['go']),'build','-trimpath','-buildvcs=false','-overlay',str(overlay),'-ldflags',flags,'-o',str(app/'Contents/MacOS/sluice'),'./cmd/sluice'],cwd=repo,env=env,check=True)
    finally:
        guard_ort.remove_overlay(output/'guard-ort')
    guard_ort.verify_app(app)
    plist = app/'Contents/Info.plist'
    info = plistlib.loads(plist.read_bytes())
    info.update(CFBundleShortVersionString=identity.marketing_version,CFBundleVersion=build_number,
                LSMinimumSystemVersion='26.0')
    plist.write_bytes(plistlib.dumps(info))
    # The native target owns the final outer signature after installing its payload.
    for signature in [app/'Contents/_CodeSignature',app/'Contents/CodeResources']:
        if signature.is_dir(): shutil.rmtree(signature)
        elif signature.exists(): signature.unlink()
    binaries = {name:code_sha256(app/'Contents/MacOS'/name,env=env) for name in ['sluice','sluice-gui']}
    (app/'Contents/Resources/release-build.json').write_text(json.dumps(dict(version=identity.version,commit=identity.commit,binary_digest_kind='unsigned_macho_sha256',verification=verification,binaries=binaries,toolchains=json.loads(Path(__file__).with_name('toolchains.json').read_text())),indent=2)+'\n')
    from .runtime_manifest import write_runtime_contract
    write_runtime_contract(app,identity)
    # Generated source plist is consumed by Xcode's ProcessInfoPlistFile phase.
    (output/'App-Info.plist').write_bytes(plist.read_bytes())
    return app


def main():
    parser = argparse.ArgumentParser()
    for name in ['repo','version','commit','output','build-number']:
        parser.add_argument('--'+name,required=True)
    args = parser.parse_args()
    build_app(Path(args.repo),parse_identity(args.version,args.commit),Path(args.output),args.build_number)


if __name__ == '__main__':
    main()
