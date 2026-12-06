"""Dormant, explicit native trial against TEST-HOSTED production Core composition.

Importing this module neither builds nor launches anything. Runtime children share
one private supervisor session; its PID is deliberately not reaped until cleanup.
No control credential is read here: authentication belongs to Rust.
"""
import errno
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import select
import socket
import stat
import struct
import subprocess
import sys
import threading
import time
import tomllib

from .trial import (Unsafe, SOURCE, PARENT, private_file, read_private_json,
                    import_artifacts, digest, hash_files)

IDENTIFIER = 'local.modelrouter.gui.privacy-native'
STEPS = ('mounted', 'saved', 'preview', 'ordinary', 'stream', 'tools',
         'observed', 'cleared', 'cancelled', 'unloaded', 'cleanup')
REQUIRED_RUST = ('save_completed_joined', 'preview_completed_joined',
                 'records_completed_joined', 'clear_completed_joined',
                 'model_cancel_completed_joined', 'model_remove_completed_joined',
                 'events_cancelled_joined', 'ordinary_completed_joined',
                 'stream_completed_joined', 'tools_completed_joined',
                 'data_cancelled_joined')


def validate_receipt(value, manifest):
    if (not isinstance(manifest,dict) or not re.fullmatch('[a-f0-9]{32}',str(manifest.get('nonce','')))
            or any(not isinstance(manifest.get(k),str) or not re.fullmatch('[a-f0-9]{64}',manifest[k])
                   for k in ('source_sha256','host_sha256','gui_sha256','artifact_sha256'))):
        raise Unsafe('native_receipt_context_invalid')
    allowed = {'authority', 'nonce', 'document', 'source_sha256', 'host_sha256',
               'gui_sha256', 'artifact_sha256', 'steps', 'rust', 'complete'}
    if (not isinstance(value, dict) or set(value) != allowed
            or value['authority'] != 'mounted_vue_rust_debug'
            or value['nonce'] != manifest['nonce'] or type(value['document']) is not int
            or value['document'] != 1 or value['complete'] is not True
            or value['steps'] != list(STEPS)
            or any(value[k] != manifest[k] for k in
                   ('source_sha256', 'host_sha256', 'gui_sha256', 'artifact_sha256'))
            or not isinstance(value['rust'], dict)
            or not set(REQUIRED_RUST).issubset(value['rust'])
            or any(k not in {f'{r}_{end}' for r in
                            ('get', 'save', 'preview', 'model_cancel', 'model_remove',
                             'summary', 'records', 'clear', 'events', 'other')
                            for end in ('completed_joined', 'cancelled_joined')}
                   | set(REQUIRED_RUST) for k in value['rust'])
            or any(type(v) is not int or not 1 <= v <= 64 for v in value['rust'].values())):
        raise Unsafe('native_receipt_invalid')
    return value


def write_private(root, name, value):
    # Fixed names only, and every parent is a prevalidated private run directory.
    if name not in ('native-manifest.json', 'native-child.json', 'upstream-ready.json',
                    'native-supervisor-joined.json'):
        raise Unsafe('native_write_name')
    fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info=os.fstat(fd)
        proof=value if name=='native-manifest.json' else read_private_json(root/'native-manifest.json',root,16384)
        if ((info.st_dev,info.st_ino)!=(proof.get('device'),proof.get('inode'))
                or info.st_uid!=os.getuid() or info.st_mode&0o7077):raise Unsafe('native_output_root_substituted')
        out = os.open(name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW,
                      0o600, dir_fd=fd)
        with os.fdopen(out, 'wb') as stream:
            stream.write(json.dumps(value, separators=(',', ':')).encode())
            stream.flush()
            os.fsync(stream.fileno())
    finally:
        os.close(fd)


def write_complete(root,name):
    if name not in ('upstream-ready-complete','native-supervisor-joined-complete','native-supervisor-failed-complete'):raise Unsafe('native_complete_name')
    proof=read_private_json(root/'native-manifest.json',root,16384)
    fd=os.open(root,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    try:
        info=os.fstat(fd)
        if (info.st_dev,info.st_ino)!=(proof['device'],proof['inode']):raise Unsafe('native_output_root_substituted')
        complete=os.open(name,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600,dir_fd=fd)
        os.close(complete)
    finally:os.close(fd)


def completed(root,name):
    path=root/name
    try:path.lstat()
    except FileNotFoundError:return False
    fd,info=private_file(path,root,0)
    os.close(fd)
    if info.st_size!=0:raise Unsafe('native_complete_invalid')
    return True


def checked_manifest(root, nonce):
    if (root.parent != PARENT or root.name != 'native-' + nonce
            or len(nonce) != 32 or any(c not in '0123456789abcdef' for c in nonce)):
        raise Unsafe('native_root_invalid')
    m = read_private_json(root / 'native-manifest.json', root, 16384)
    info = root.lstat()
    fields = {'version', 'nonce', 'device', 'inode', 'source_sha256', 'host_sha256',
              'gui_sha256', 'artifact_sha256', 'config', 'state', 'data_port',
              'control_port', 'upstream_port', 'parent_pid', 'command'}
    if (not isinstance(m, dict) or set(m) != fields or m['version'] != 1
            or m['nonce'] != nonce or (m['device'], m['inode']) != (info.st_dev, info.st_ino)
            or m['config'] != 'config/core.toml' or m['state'] != 'container/application/state'
            or m['command'] != 'init-serve' or info.st_mode & 0o7077
            or info.st_uid != os.getuid() or not stat.S_ISDIR(info.st_mode)
            or any(type(m[k]) is not int or not 1024 <= m[k] <= 65535
                   for k in ('data_port', 'control_port', 'upstream_port'))
            or len({m[k] for k in ('data_port', 'control_port', 'upstream_port')}) != 3):
        raise Unsafe('native_manifest_invalid')
    for name, key in (('bin/native-core', 'host_sha256'), ('bin/privacy-gui', 'gui_sha256')):
        fd, _ = private_file(root / name, root, 512 << 20)
        with os.fdopen(fd, 'rb') as stream:
            h = hashlib.file_digest(stream, 'sha256').hexdigest()
        if h != m[key]:
            raise Unsafe('native_binary_substituted')
    for name,key,fields in (('source-manifest.json','source_sha256',{'files','sha256','head','dirty','scope','deleted'}),
                            ('native-artifacts.json','artifact_sha256',{'files','sha256'})):
        proof=read_private_json(root/name,root,8<<20)
        if not isinstance(proof,dict) or set(proof)!=fields or proof['sha256']!=m[key]:raise Unsafe('native_proof_invalid')
    return m


_NATIVE_UNSAFE_CODES=frozenset({
    'native_receipt_context_invalid','native_receipt_invalid','native_probe_stage_failed',
    'native_child_ended_before_probe','native_probe_timeout','native_cleanup_unverified',
    'native_build_timeout','native_build_failed','native_artifact_copy_digest',
    'native_join_receipt_invalid','native_join_marker_missing','native_supervisor_failed',
    'artifact_file_invalid','artifact_file_substituted','artifact_file_unreadable',
    'artifact_parent_substituted','directory_identity','directory_permissions','root_substituted',
    'native_group_leader_reaped','native_group_inventory_unsafe','native_group_inventory_unavailable',
})
def native_failure_code(error):
    """Only fixed codes: never stringify arbitrary errors or their payloads."""
    if isinstance(error,Unsafe):
        value=error.args[0] if len(error.args)==1 else None
        return value if isinstance(value,str) and value in _NATIVE_UNSAFE_CODES else 'unsafe_other'
    if isinstance(error,OSError):
        return {2:'os_file_missing',13:'os_permission_denied',1:'os_operation_denied',4:'os_interrupted',5:'os_io_error',22:'os_invalid_argument'}.get(error.errno,'os_error')
    if isinstance(error,subprocess.TimeoutExpired):return 'subprocess_timeout'
    if isinstance(error,subprocess.SubprocessError):return 'subprocess_error'
    if isinstance(error,ValueError):return 'value_error'
    if isinstance(error,(KeyboardInterrupt,SystemExit)):return 'interrupted'
    return 'python_exception'


def zombie_only_group(raw, leader, uid):
    """Strict numeric Darwin ps projection; no empty/unknown inventory is proof."""
    if not isinstance(raw,bytes) or not 0<len(raw)<=65536:return False
    try:rows=raw.decode('ascii').strip().splitlines()
    except UnicodeError:return False
    if not 1<=len(rows)<=256:return False
    seen=set()
    for row in rows:
        fields=row.split()
        if (len(fields)!=4 or any(not re.fullmatch('[0-9]{1,10}',v) for v in fields[:3])
                or not re.fullmatch(r'Z[+<>AELNSsVWX]*',fields[3])):return False
        pid,group,owner=map(int,fields[:3])
        if not 2<=pid<=2147483647 or pid in seen or group!=leader or owner!=uid or owner>4294967295:return False
        seen.add(pid)
    return leader in seen


def native_group_inventory(leader):
    """Bounded fixed-command metadata only; the native leader stays unreaped."""
    probe=subprocess.Popen(('/bin/ps','-o','pid=,pgid=,uid=,stat=','-g',str(leader)),
                           stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,
                           env={'PATH':'/usr/bin:/bin','LC_ALL':'C'})
    raw=bytearray();deadline=time.monotonic()+2
    try:
        while True:
            remaining=deadline-time.monotonic()
            if remaining<=0 or not select.select([probe.stdout],[],[],remaining)[0]:raise Unsafe('native_group_inventory_unavailable')
            block=os.read(probe.stdout.fileno(),min(4096,65537-len(raw)))
            if not block:break
            raw.extend(block)
            if len(raw)>65536:raise Unsafe('native_group_inventory_unsafe')
        if probe.wait(timeout=max(.001,deadline-time.monotonic()))!=0:raise Unsafe('native_group_inventory_unavailable')
        return bytes(raw)
    except (OSError,ValueError,subprocess.SubprocessError):
        raise Unsafe('native_group_inventory_unavailable') from None
    finally:
        if probe.returncode is None:probe.kill();probe.wait(timeout=2)
        probe.stdout.close()


def signal_native_group(process):
    # No poll/wait before the last possible signal: this exact owned Popen
    # leader pins PID/PGID. Darwin can deny killpg for a zombie-only group.
    if type(process.pid) is not int or process.pid<2:raise Unsafe('native_group_inventory_unsafe')
    if process.returncode is not None:raise Unsafe('native_group_leader_reaped')
    try:os.killpg(process.pid,signal.SIGKILL)
    except ProcessLookupError:pass
    except PermissionError as error:
        if sys.platform!='darwin' or error.errno!=errno.EPERM:raise
        raw=native_group_inventory(process.pid)
        if process.returncode is not None or not zombie_only_group(raw,process.pid,os.getuid()):
            raise Unsafe('native_group_inventory_unsafe') from None
        # Every member is proven dead and owned, including the still-unreaped
        # leader. Caller may now wait once; no signal follows that reap.


class NativeAdapter:
    def __init__(self, owned, source, artifacts_from):
        if owned is None or artifacts_from is None:
            raise Unsafe('native_explicit_context_required')
        owned.check()
        self.owned, self.source, self.artifacts_from = owned, source, artifacts_from
        self.process = None
        self.manifest = None
        self.close_failure = None

    def build(self):
        o = self.owned
        nonce = o.root.name.removeprefix('native-')
        if o.root.name != 'native-' + nonce or len(nonce) != 32 or any(c not in '0123456789abcdef' for c in nonce):
            raise Unsafe('native_root_name')
        # The handoff is copied with the existing no-follow/private/single-link
        # checks. No installer acquisition API is invoked in native mode.
        artifact = import_artifacts(self.artifacts_from, o)
        files = [str(p.relative_to(o.root)) for p in (o.root/'state/privacy/model-cache').rglob('*') if p.is_file()]
        self.artifact_files = hash_files(o.root,files)
        if self.artifact_files['sha256'] != artifact: raise Unsafe('native_artifact_copy_digest')
        o.write('native-artifacts.json', self.artifact_files)
        for name in ('bin', 'container', 'logs', 'webview', 'artifacts'):
            o.mkdir(name)
        os.mkdir(o.root / 'container/application', 0o700)
        # Keep the hash-bound cache in separate staging until Core initializes
        # a pristine runtime policy/key pair. The guarded host moves only cache.
        os.mkdir(o.root / 'container/application/state', 0o700)
        env = o.environment()
        env.update(CARGO_NET_OFFLINE='true', VITE_PRIVACY_NATIVE='1')
        # Build tools may read installed compiler/cache bytes, never runtime
        # account/config/token data. Cargo's writable cache is a private copy.
        toolchains = Path(os.environ.get('RUSTUP_HOME', str(Path.home() / '.rustup'))) / 'toolchains'
        installed = sorted(p for p in toolchains.glob('*/bin/cargo') if p.is_file() and p.resolve()==p)
        if not installed: raise Unsafe('native_installed_toolchain_required')
        cargo = str(installed[-1]); rustc = str(installed[-1].with_name('rustc'))
        cache = Path(os.environ.get('CARGO_HOME', str(Path.home() / '.cargo'))) / 'registry'
        if not Path(cargo).is_absolute() or not Path(rustc).is_file() or Path(rustc).resolve()!=Path(rustc) or cache.resolve()!=cache:
            raise Unsafe('native_toolchain_invalid')
        cargo_home = o.root / 'cargo-home'
        os.mkdir(cargo_home, 0o700)
        def copy(src, dst):
            info=Path(src).lstat()
            if not stat.S_ISREG(info.st_mode) or info.st_nlink!=1:
                raise Unsafe('native_toolchain_cache_link')
            shutil.copyfile(src, dst)
            os.chmod(dst, 0o600)
        locked = [p for path in ('apps/gui/src-tauri/Cargo.lock', 'Cargo.lock')
                  for p in tomllib.loads((SOURCE / path).read_text())['package']
                  if p.get('source') == 'registry+https://github.com/rust-lang/crates.io-index']
        packages = {p['name'] + '-' + p['version'] for p in locked}
        names = {p['name'] for p in locked}
        def index_path(name):
            if len(name)<=2:return str(len(name))+'/'+name
            if len(name)==3:return '3/'+name[0]+'/'+name
            return name[:2]+'/'+name[2:4]+'/'+name
        index_files={index_path(n) for n in names}
        def ignore(directory,entries):
            parts=Path(directory).relative_to(cache).parts
            if not parts:return [n for n in entries if n not in ('src','cache','index')]
            if len(parts)==1:return [n for n in entries if not n.startswith('index.crates.io-')]
            if parts[0]=='src' and len(parts)==2:return [n for n in entries if n not in packages]
            if parts[0]=='cache' and len(parts)==2:return [n for n in entries if not n.endswith('.crate') or n[:-6] not in packages]
            if parts[0]=='index':
                if len(parts)==2:return [n for n in entries if n!='.cache']
                prefix='/'.join(parts[3:])
                return [n for n in entries if not any(f==('/'.join(filter(None,(prefix,n)))) or f.startswith('/'.join(filter(None,(prefix,n)))+'/') for f in index_files)]
            return []
        # Only locked crates from the public crates.io cache, not unrelated
        # registries, Cargo credentials/configuration or arbitrary cached code.
        shutil.copytree(cache, cargo_home / 'registry', copy_function=copy,symlinks=True,ignore=ignore)
        for directory, dirs, files in os.walk(cargo_home):
            os.chmod(directory, 0o700)
            if any((Path(directory) / d).is_symlink() for d in (*dirs,*files)):
                raise Unsafe('native_toolchain_cache_link')
        for index in (cargo_home/'registry/index').glob('index.crates.io-*'):
            self._file(index/'config.json',b'{"dl":"https://static.crates.io/crates","api":"https://crates.io"}')
        env.update(CARGO_HOME=str(cargo_home), RUSTC=rustc,
                   CARGO_TARGET_DIR=str(o.root / 'cargo-target'))
        frontend = o.root / 'frontend'
        machine = os.uname().machine
        arch = {'arm64': 'arm64', 'x86_64': 'amd64'}.get(machine)
        if arch is None:
            raise Unsafe('native_toolchain_invalid')
        pin = json.loads((SOURCE / 'scripts/release/toolchains.json').read_text())['rust']['version']
        rust_arch = 'aarch64' if arch == 'arm64' else 'x86_64'
        ffi_tools = toolchains / f'{pin}-{rust_arch}-apple-darwin/bin'
        if any(not p.is_file() or p.resolve() != p for p in (ffi_tools/'cargo', ffi_tools/'rustc')):
            raise Unsafe('native_installed_toolchain_required')
        core_env = dict(env, GOOS='darwin', GOARCH=arch, MACOSX_DEPLOYMENT_TARGET='26.0')
        self._build(('go', 'run', './scripts/build-ffi', '--target', f'darwin/{arch}',
                     '--cargo', str(ffi_tools/'cargo'), '--rustc', str(ffi_tools/'rustc')), SOURCE, core_env)
        self._build(('go', 'test', '-c', './internal/app', '-o', str(o.root / 'bin/native-core')), SOURCE, core_env)
        self._build(('bun', 'x', '--no-install', 'vite', 'build', '--outDir', str(frontend)), SOURCE / 'apps/gui', env)
        override = {'identifier': IDENTIFIER, 'build': {'frontendDist': str(frontend)},
                    'app': {'windows': [{'label': 'main', 'create': False, 'width': 1000,
                                         'height': 700, 'incognito': True}]}}
        env['TAURI_CONFIG'] = json.dumps(override)
        self._build((cargo, 'build', '--locked', '--offline', '--features', 'tauri/custom-protocol'), SOURCE / 'apps/gui/src-tauri', env)
        shutil.copyfile(o.root / 'cargo-target/debug/sluice-gui', o.root / 'bin/privacy-gui')
        for exe in ('native-core', 'privacy-gui'):
            os.chmod(o.root / 'bin' / exe, 0o700)
        home = o.root / 'home/Library/Application Support' / IDENTIFIER
        home.mkdir(parents=True, mode=0o700)
        for d in (o.root / 'home/Library', o.root / 'home/Library/Application Support', home):
            os.chmod(d, 0o700)
        ports = []
        reservations = []
        try:
            for _ in range(3):
                sock = socket.socket(); sock.bind(('127.0.0.1', 0))
                reservations.append(sock); ports.append(sock.getsockname()[1])
        finally:
            for sock in reservations: sock.close()
        info = o.check().identity
        self.manifest = {'version': 1, 'nonce': nonce, 'device': info.st_dev, 'inode': info.st_ino,
                         'source_sha256': self.source['sha256'], 'host_sha256': digest((o.root / 'bin/native-core').read_bytes()),
                         'gui_sha256': digest((o.root / 'bin/privacy-gui').read_bytes()), 'artifact_sha256': artifact,
                         'config': 'config/core.toml', 'state': 'container/application/state',
                         'data_port': ports[0], 'control_port': ports[1], 'upstream_port': ports[2],
                         'parent_pid': 0, 'command': 'init-serve'}
        config = f'schema_version = 4\n[server]\ndata_addr = "127.0.0.1:{ports[0]}"\ncontrol_addr = "127.0.0.1:{ports[1]}"\n'
        self._file(o.root / 'config/core.toml', config.encode())
        self._file(home / 'gui-settings.json', json.dumps({'router_path': '', 'config_path': str(o.root / 'config/core.toml'), 'state_dir': str(o.root / 'container/application/state'), 'auto_start_core': False}).encode())

    def _file(self,path, raw):
        self.owned.check()
        if not path.is_relative_to(self.owned.root) or '..' in path.parts:raise Unsafe('native_output_path')
        parent=os.dup(self.owned.fd)
        try:
            for part in path.relative_to(self.owned.root).parts[:-1]:
                child=os.open(part,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW,dir_fd=parent)
                os.close(parent);parent=child
                info=os.fstat(parent)
                if info.st_uid!=os.getuid() or info.st_mode&0o7077:raise Unsafe('native_output_parent')
            fd=os.open(path.name,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600,dir_fd=parent)
            with os.fdopen(fd,'wb') as stream:stream.write(raw);stream.flush();os.fsync(stream.fileno())
        finally:os.close(parent)

    def _build(self, argv, cwd, env):
        # A live/unreaped session leader pins group ownership even when the
        # compiler fails/exits before descendants. Its only stdout is four bytes
        # of exit status; raw compiler output is discarded. Parent loss kills
        # this dedicated group, including an in-progress compiler invocation.
        supervisor = "import os,signal,struct,subprocess,sys,threading; threading.Thread(target=lambda:(sys.stdin.buffer.read(1),os.killpg(os.getpid(),signal.SIGKILL)),daemon=True).start(); p=subprocess.Popen(sys.argv[1:],stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL); code=p.wait(); os.write(1,struct.pack('!i',code)); threading.Event().wait()"
        child = subprocess.Popen((sys.executable, '-B', '-c', supervisor, *argv), cwd=cwd, env=env,
                                 stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                 stderr=subprocess.DEVNULL, start_new_session=True, umask=0o077)
        try:
            if not select.select([child.stdout], [], [], 1200)[0]: raise Unsafe('native_build_timeout')
            raw = child.stdout.read(4)
            if len(raw) != 4 or struct.unpack('!i', raw)[0] != 0: raise Unsafe('native_build_failed')
        finally:
            # No poll()/wait() precedes killpg, including abnormal leader exit.
            try: os.killpg(child.pid, signal.SIGKILL)
            except ProcessLookupError: pass
            child.wait(timeout=10)
            child.stdin.close(); child.stdout.close()
        self.owned.check()

    def start(self):
        self.build()
        env = self.owned.environment()
        env.update(MODELROUTER_NATIVE_ROOT=str(self.owned.root),
                   MODELROUTER_NATIVE_NONCE=self.manifest['nonce'],
                   ROUTER_TEST_INSTANCE='1', MODELROUTER_AUTOSTART_TEST='1')
        self.process = subprocess.Popen((sys.executable, '-B', '-m', 'scripts.privacy_trial.native', 'supervise'),
                                        cwd=SOURCE, env=env, stdin=subprocess.PIPE,
                                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                        start_new_session=True, umask=0o077)
        self.manifest['parent_pid'] = self.process.pid
        write_private(self.owned.root, 'native-manifest.json', self.manifest)
        self.process.stdin.write((self.manifest['nonce'] + '\n').encode()); self.process.stdin.flush()

    def receive(self):
        deadline = time.monotonic() + 540
        while time.monotonic() < deadline:
            self.owned.check()
            path = self.owned.root / 'native-probe.json'
            if completed(self.owned.root,'native-probe-complete'):
                return validate_receipt(read_private_json(path, self.owned.root, 16384), self.manifest)
            failed=any(self.owned.root.glob('native-diagnostic-*-failed.json'))
            ended=completed(self.owned.root,'native-supervisor-failed-complete') or completed(self.owned.root,'native-supervisor-joined-complete')
            if failed or ended:
                # The producer can commit its receipt between the first marker
                # read and this terminal observation. Recheck that authority;
                # validation and independent cleanup requirements stay intact.
                if completed(self.owned.root,'native-probe-complete'):
                    return validate_receipt(read_private_json(path,self.owned.root,16384),self.manifest)
                raise Unsafe('native_probe_stage_failed' if failed else 'native_child_ended_before_probe')
            time.sleep(.05)
        raise Unsafe('native_probe_timeout')

    def close(self):
        if self.process is None: return True
        clean = False
        try:
            try: self.process.stdin.close()
            except (BrokenPipeError, OSError): pass
            self.owned.check()
            joined = self.owned.root / 'native-supervisor-joined.json'
            end = time.monotonic() + 45
            while time.monotonic() < end and not completed(self.owned.root,'native-supervisor-joined-complete'):
                if completed(self.owned.root,'native-supervisor-failed-complete'):
                    self.close_failure='native_supervisor_failed';break
                time.sleep(.05)
            if completed(self.owned.root,'native-supervisor-joined-complete'):
                clean = read_private_json(joined, self.owned.root) == {'nonce': self.manifest['nonce'], 'joined': True}
                if not clean:self.close_failure='native_join_receipt_invalid'
            elif self.close_failure is None:self.close_failure='native_join_marker_missing'
        except (Unsafe, OSError, ValueError) as error:
            self.close_failure=native_failure_code(error)
            clean = False
        finally:
            # Never poll/reap the supervisor beforehand. Even an abnormal exited
            # leader retains its PID, so this cannot signal a reused group ID.
            signal_native_group(self.process)
            self.process.wait(timeout=10)
            self.process = None
        return clean


def native_mode(owned, source, artifacts_from):
    adapter = NativeAdapter(owned, source, artifacts_from)
    receipt = None
    phase, failure = 'start', 'none'
    try:
        adapter.start()
        phase='receive'
        receipt=adapter.receive()
        phase='complete'
    except BaseException as error:
        failure=native_failure_code(error)
        raise
    finally:
        clean=False
        cleanup_error=None
        try:clean=adapter.close()
        except BaseException as error:cleanup_error=error
        cleanup_code='none' if clean else native_failure_code(cleanup_error) if cleanup_error else getattr(adapter,'close_failure',None) or 'native_cleanup_unverified'
        context_matches=None
        if isinstance(adapter.manifest,dict):
            try:
                disk=read_private_json(owned.root/'native-manifest.json',owned.root)
                context_matches=all(adapter.manifest.get(k)==disk.get(k) for k in ('nonce','source_sha256','host_sha256','gui_sha256','artifact_sha256'))
            except (Unsafe,OSError,ValueError):pass
        owned.write('native-python-outcome.json',{'authority':'diagnostic_only','source_sha256':source['sha256'],
                    'nonce':owned.root.name.removeprefix('native-'),'phase':phase if failure!='none' else 'complete' if clean else 'cleanup',
                    'failure_code':failure,'cleanup_code':cleanup_code,'receive_passed':receipt is not None,
                    'cleanup_verified':clean,'manifest_context_matches_disk':context_matches})
        if cleanup_error is not None:raise cleanup_error
        if not clean:raise Unsafe('native_cleanup_unverified')
    return {'command': [sys.executable,'-B','-m','scripts.privacy_trial.trial','--mode','native','--run-root',str(owned.root),'--artifacts-from',str(artifacts_from)],
            'status': 'PASS', 'artifact_sha256': receipt['artifact_sha256'],
            'artifact_files': adapter.artifact_files, 'receipt': receipt,
            'limitations': ['native_GUI_against_test_hosted_production_Core_composition',
            'no_production_router_startup_packaging_OS_container_services_or_physical_interaction']}


def supervise(root, nonce):
    # A private pipe loss is a stop request, including abnormal parent exit.
    challenge = sys.stdin.buffer.read(33)
    if challenge != (nonce + '\n').encode(): raise Unsafe('native_parent_challenge')
    manifest = checked_manifest(root, nonce)
    if manifest['parent_pid'] != os.getpid(): raise Unsafe('native_supervisor_identity')
    stop = threading.Event()
    def monitor():
        sys.stdin.buffer.read(1); stop.set()
    threading.Thread(target=monitor, daemon=True).start()
    children = []
    host = None
    clean = False
    try:
        upstream = subprocess.Popen((sys.executable, '-B', '-m', 'scripts.privacy_trial.native', 'upstream'), stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        children.append(upstream)
        end = time.monotonic() + 10
        while not completed(root,'upstream-ready-complete'):
            if stop.wait(.05) or time.monotonic() >= end or upstream.poll() is not None: raise Unsafe('native_upstream_start')
        if read_private_json(root/'upstream-ready.json',root)!={'nonce':nonce,'pid':upstream.pid}:raise Unsafe('native_upstream_identity')
        host = subprocess.Popen((str(root / 'bin/native-core'), '-test.run=^TestPrivacyNativeCoreHost$', '-test.timeout=12m'), stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        children.append(host)
        write_private(root, 'native-child.json', {'nonce': nonce, 'pid': host.pid})
        host.stdin.write((nonce + '\n').encode()); host.stdin.flush()
        end = time.monotonic() + 90
        while not completed(root,'native-ready-complete'):
            if stop.wait(.05) or time.monotonic() >= end or host.poll() is not None or upstream.poll() is not None: raise Unsafe('native_host_start')
        ready = read_private_json(root / 'native-ready.json', root)
        if ready != {'nonce': nonce, 'source_sha256': manifest['source_sha256'], 'host_sha256': manifest['host_sha256'], 'pid': host.pid}: raise Unsafe('native_readiness_invalid')
        if host.poll() is not None or upstream.poll() is not None: raise Unsafe('native_host_start')
        gui = subprocess.Popen((str(root / 'bin/privacy-gui'),), stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        children.append(gui)
        end = time.monotonic() + 600
        while not stop.wait(.05) and time.monotonic() < end:
            if any(p.poll() is not None for p in children): break
    finally:
        if host is not None:
            try: host.stdin.close()
            except (OSError, BrokenPipeError): pass
            try:
                clean = host.wait(timeout=40) == 0 and read_private_json(root / 'native-host-joined.json', root) == {'nonce': nonce, 'joined': True}
            except (subprocess.TimeoutExpired, OSError, ValueError, Unsafe): clean = False
        for child in reversed(children):
            if child is host: continue
            if child.poll() is None: child.terminate()
            try: child.wait(timeout=5)
            except subprocess.TimeoutExpired: child.kill(); child.wait()
        if clean:
            write_private(root, 'native-supervisor-joined.json', {'nonce': nonce, 'joined': True})
            write_complete(root,'native-supervisor-joined-complete')
        # On incomplete host cleanup stay alive until the owner kills this
        # entire dedicated group; never abandon potentially owned descendants.
        if not clean:
            write_complete(root,'native-supervisor-failed-complete')
            while True: time.sleep(1)


def upstream(root, nonce):
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    manifest = checked_manifest(root, nonce)
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_): pass
        def do_POST(self):
            try:length = int(self.headers.get('Content-Length', '0'))
            except ValueError:self.send_error(400);return
            if self.path != '/v1/chat/completions' or not 0 < length <= 1 << 20:
                self.send_error(400); return
            try:body = json.loads(self.rfile.read(length)); text = body['messages'][0]['content']
            except (ValueError,KeyError,IndexError,TypeError):self.send_error(400);return
            if not isinstance(text,str) or len(text)>16384 or 'native@example.invalid' in text or '{{' not in text:
                self.send_error(400); return
            if not body.get('stream'):
                raw = json.dumps({'id': 'native', 'object': 'chat.completion', 'model': 'native', 'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': text}, 'finish_reason': 'stop'}]}).encode()
                self.send_response(200); self.send_header('Content-Type', 'application/json'); self.send_header('Content-Length', str(len(raw))); self.end_headers(); self.wfile.write(raw); return
            self.send_response(200); self.send_header('Content-Type', 'text/event-stream'); self.end_headers()
            delta = {'content': text}
            if body.get('tools'):
                delta = {'content': text, 'tool_calls': [{'index': i, 'id': f't{i}', 'type': 'function', 'function': {'name': 'native', 'arguments': json.dumps({'value': text})}} for i in range(2)]}
            event = {'id': 'native', 'model': 'native', 'choices': [{'index': 0, 'delta': delta, 'finish_reason': None}]}
            try:
                self.wfile.write(('data: ' + json.dumps(event) + '\n\n').encode()); self.wfile.flush()
                if text.startswith('Cancel '):
                    self.connection.settimeout(15)
                    try: self.connection.recv(1)
                    except (TimeoutError, OSError): pass
                    return
                self.wfile.write(('data: ' + json.dumps({'id': 'native', 'choices': [{'index': 0, 'delta': {}, 'finish_reason': 'stop'}]}) + '\n\ndata: [DONE]\n\n').encode()); self.wfile.flush()
            except (BrokenPipeError, ConnectionResetError): pass
    class Server(ThreadingHTTPServer):
        def handle_error(self,*_):pass  # No raw exception/HTTP body diagnostics.
    server = Server(('127.0.0.1', manifest['upstream_port']), Handler)
    write_private(root, 'upstream-ready.json', {'nonce': nonce, 'pid': os.getpid()})
    write_complete(root,'upstream-ready-complete')
    server.serve_forever()


if __name__ == '__main__':
    try:
        role = sys.argv[1:]
        root = Path(os.environ['MODELROUTER_NATIVE_ROOT']); nonce = os.environ['MODELROUTER_NATIVE_NONCE']
        if role == ['supervise']: supervise(root, nonce)
        elif role == ['upstream']: upstream(root, nonce)
        else: raise Unsafe('native_role_invalid')
    except (Unsafe, OSError, ValueError, KeyError, subprocess.SubprocessError):
        sys.exit(2)  # No tracebacks/raw child output.
