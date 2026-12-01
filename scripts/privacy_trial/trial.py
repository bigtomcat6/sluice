"""Fail-closed trial entry. No ambient credentials, raw subprocess logs or defaults."""
import argparse
from contextlib import AbstractContextManager
import hashlib
import json
import os
from pathlib import Path
import re
import select
import signal
import stat
import subprocess
import struct
import sys
import time

from .workload import OFFLINE

SOURCE = Path(__file__).resolve().parents[2]
# Approved disposable parent, not the historical LAB or a user-state location.
PARENT = Path('/private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode')
MODES = ('offline', 'model', 'native', 'performance', 'history')


class Unsafe(Exception):
    """Fixed-code failure; never wrap arbitrary exceptions."""


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def checked_directory(path, private=False):
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid not in (0, os.getuid()):
        raise Unsafe('directory_identity')
    if private and (info.st_uid != os.getuid() or info.st_mode & 0o7077):
        raise Unsafe('directory_permissions')
    return info


class Owned(AbstractContextManager):
    def __init__(self, root, parent):
        self.root = root
        self.parent = parent
        self.fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        self.identity = os.fstat(self.fd)
        self.closed = False
        self.module_cache = None

    def check(self):
        info = checked_directory(self.root, private=True)
        if (info.st_dev, info.st_ino) != (self.identity.st_dev, self.identity.st_ino):
            raise Unsafe('root_substituted')
        return self

    def mkdir(self, name):
        self.check()
        if not re.fullmatch('[a-z][a-z0-9_-]*', name):
            raise Unsafe('directory_name')
        os.mkdir(name, 0o700, dir_fd=self.fd)

    def write(self, name, value):
        self.check()
        if not re.fullmatch(r'[a-z][a-z0-9_-]*\.json', name):
            raise Unsafe('evidence_name')
        raw = json.dumps(value, sort_keys=True, separators=(',', ':')).encode()
        fd = os.open(name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=self.fd)
        with os.fdopen(fd, 'wb') as stream:
            stream.write(raw)
            stream.flush()
            os.fsync(stream.fileno())
        self.check()

    def environment(self):
        self.check()
        # Toolchain caches are private too; dependency downloads are disabled.
        env = {'PATH': os.environ.get('PATH', '/usr/bin:/bin'),
                'HOME': str(self.root / 'home'), 'TMPDIR': str(self.root / 'tmp'),
                'XDG_CONFIG_HOME': str(self.root / 'config'), 'XDG_STATE_HOME': str(self.root / 'state'),
                'XDG_CACHE_HOME': str(self.root / 'cache'),
                'GOCACHE': str(self.root / 'go-cache'), 'GOPATH': str(self.root / 'go-path'),
                'GOTOOLCHAIN': 'local', 'GOPROXY': 'off', 'GOSUMDB': 'off',
                'GOENV': 'off', 'GOFLAGS': '-mod=readonly',
                'CGO_ENABLED': '1', 'LC_ALL': 'C', 'PYTHONDONTWRITEBYTECODE': '1'}
        if self.module_cache:
            env['GOMODCACHE'] = str(self.module_cache)
        return env

    def __exit__(self, *args):
        if not self.closed:
            os.close(self.fd)
            self.closed = True
        # Evidence/root intentionally retained. Never recursively delete via a pathname.


def claim(root, *, parent=PARENT):
    """Validate every ancestor before the first write; claim a never-used leaf."""
    if root is None:
        raise Unsafe('explicit_root_required')
    root, parent = Path(root), Path(parent)
    raw = str(root)
    if (not root.is_absolute() or any(part in ('.', '..') for part in raw.split('/'))
            or root.parent != parent or not re.fullmatch('[a-z][a-z0-9_-]{2,95}', root.name)):
        raise Unsafe('root_boundary')
    # Parent is an explicit trusted test seam, never accepted from the command line.
    for path in reversed((parent, *parent.parents)):
        checked_directory(path)
    info = checked_directory(parent)
    if info.st_uid != os.getuid() or info.st_mode & 0o7022:
        raise Unsafe('parent_permissions')
    for forbidden in (SOURCE, Path.home().resolve()):
        if root == forbidden or root in forbidden.parents or forbidden in root.parents:
            raise Unsafe('protected_overlap')
    parent_fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        before = os.fstat(parent_fd)
        current = parent.lstat()
        if (before.st_dev, before.st_ino) != (current.st_dev, current.st_ino):
            raise Unsafe('parent_substituted')
        # mkdirat is exclusive even when two processes race on the same leaf.
        os.mkdir(root.name, 0o700, dir_fd=parent_fd)
        owned = Owned(root, parent)
        after = parent.lstat()
        if (before.st_dev, before.st_ino) != (after.st_dev, after.st_ino):
            owned.__exit__()
            raise Unsafe('parent_substituted')
        return owned
    except FileExistsError:
        raise Unsafe('root_reuse') from None
    finally:
        os.close(parent_fd)


def hash_files(root, names):
    files = []
    for name in sorted(set(names)):
        path = Path(root) / name
        if not path.is_relative_to(root) or '..' in Path(name).parts:
            raise Unsafe('source_path')
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode):
            raise Unsafe('source_not_regular')
        h = hashlib.sha256()
        with path.open('rb') as stream:
            for block in iter(lambda: stream.read(1 << 20), b''):
                h.update(block)
        files.append({'path': name, 'sha256': h.hexdigest(), 'bytes': info.st_size,
                      'executable': bool(info.st_mode & 0o111)})
    return {'files': files, 'sha256': digest(json.dumps(files, sort_keys=True, separators=(',', ':')).encode())}


def source_identity():
    # Includes tracked modifications AND every non-ignored untracked feature file.
    env = {'PATH': os.environ.get('PATH', '/usr/bin:/bin'), 'GIT_CONFIG_NOSYSTEM': '1',
           'GIT_CONFIG_GLOBAL': '/dev/null', 'LC_ALL': 'C'}
    def git(*args):
        result = subprocess.run(('git', '-C', str(SOURCE), *args), env=env,
                                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=30)
        if result.returncode:
            raise Unsafe('source_identity_failed')
        return result.stdout
    names = git('ls-files', '-z', '--cached', '--others', '--exclude-standard').decode().split('\0')
    # Keep dangling links in scope so they fail closed instead of disappearing.
    names = [n for n in names if n and ((SOURCE / n).exists() or (SOURCE / n).is_symlink())]
    alias = 'apps/gui/macos/ci_scripts/release'
    alias_row = None
    if alias in names:
        # This one main-branch release alias is source, never an artifact. Bind
        # both committed and indexed Git type/content before inspecting its
        # working-tree spelling. No other source link receives this exception.
        blob = '8f4b18a063239d876b18bbb143d8dbf087aefca6'
        target_text = '../../../../scripts/release'
        if (git('ls-files', '--stage', '-z', '--', alias)
                != f'120000 {blob} 0\t{alias}\0'.encode()
                or git('ls-tree', '-z', 'HEAD', '--', alias)
                != f'120000 blob {blob}\t{alias}\0'.encode()):
            raise Unsafe('source_release_alias_invalid')
        path, target = SOURCE / alias, SOURCE / 'scripts/release'
        try:
            before = path.lstat()
            if not stat.S_ISLNK(before.st_mode) or os.readlink(path) != target_text:
                raise Unsafe('source_release_alias_invalid')
            for directory in (SOURCE, SOURCE / 'apps', SOURCE / 'apps/gui',
                              SOURCE / 'apps/gui/macos', path.parent,
                              SOURCE / 'scripts', target):
                checked_directory(directory)
            if path.resolve(strict=True) != target:
                raise Unsafe('source_release_alias_invalid')
            after = path.lstat()
            if ((before.st_dev, before.st_ino) != (after.st_dev, after.st_ino)
                    or os.readlink(path) != target_text):
                raise Unsafe('source_release_alias_invalid')
        except (OSError, RuntimeError):
            raise Unsafe('source_release_alias_invalid') from None
        # Same file-row shape as before: hash link bytes, never target contents
        # under the alias. Actual scripts/release files stay separately in names.
        raw = target_text.encode()
        alias_row = {'path': alias, 'sha256': digest(raw), 'bytes': len(raw), 'executable': False}
    manifest = hash_files(SOURCE, [n for n in names if n != alias])
    if alias_row:
        manifest['files'].append(alias_row)
        manifest['files'].sort(key=lambda row: row['path'])
    manifest['head'] = git('rev-parse', 'HEAD').decode().strip()
    manifest['dirty'] = bool(git('status', '--porcelain', '--untracked-files=all'))
    manifest['scope'] = ('git cached + nonignored untracked regular files'
                         + (' + canonical tracked release symlink' if alias_row else '')
                         + '; deleted paths listed separately')
    manifest['deleted'] = git('ls-files', '--deleted', '-z').decode().strip('\0').split('\0')
    # Bind deletions too, not just files still present.
    manifest['sha256'] = digest(json.dumps({'files': manifest['files'], 'deleted': manifest['deleted']}, sort_keys=True, separators=(',', ':')).encode())
    return manifest


def run_command(command, owned, timeout=1200, *, trial_mode=None, imported=False):
    """Only children started here are signaled and joined. Raw output is never saved."""
    owned.check()
    started = time.monotonic()
    env = owned.environment()
    if trial_mode is not None:
        if trial_mode not in ('model', 'performance', 'history'):
            raise Unsafe('artifact_mode_invalid')
        env.update(MODELROUTER_PRIVACY_TRIAL_MODE=trial_mode,
                   MODELROUTER_PRIVACY_TRIAL_ROOT=str(owned.root),
                   MODELROUTER_PRIVACY_TRIAL_IMPORTED='1' if imported else '0')
    # Same ownership principle as native's build supervisor: this leader stays
    # unreaped until group cleanup on EVERY exit. Its stdout is exactly a fixed
    # status word, never command output. Pipe loss also kills the owned group.
    supervisor = "import os,signal,struct,subprocess,sys,threading; threading.Thread(target=lambda:(sys.stdin.buffer.read(1),os.killpg(os.getpid(),signal.SIGKILL)),daemon=True).start(); p=subprocess.Popen(sys.argv[1:],stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL); code=p.wait(); os.write(1,struct.pack('!i',code)); threading.Event().wait()"
    process = subprocess.Popen((sys.executable, '-B', '-c', supervisor, *command), cwd=SOURCE, env=env,
                               stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                               stderr=subprocess.DEVNULL, start_new_session=True, umask=0o077)
    try:
        if not select.select([process.stdout], [], [], timeout)[0]:
            raise Unsafe('command_timeout')
        raw = process.stdout.read(4)
        if len(raw) != 4:
            raise Unsafe('command_status_missing')
        code = struct.unpack('!i', raw)[0]
    except BaseException:
        raise Unsafe('command_interrupted') from None
    finally:
        # Never poll/wait before killpg: even a crashed leader pins this PGID.
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        process.wait(timeout=10)
        process.stdin.close()
        process.stdout.close()
    owned.check()
    return {'command': list(command), 'status': 'PASS' if code == 0 else 'FAIL',
            'exit_code': code, 'elapsed_ms': round((time.monotonic() - started) * 1000)}


def toolchain(owned):
    """Read-only reuse of installed modules, never a download or user runtime HOME."""
    owned.check()
    # go env reads no provider/account data and makes no business request. Only
    # the pre-existing module cache is borrowed; compilation/cache writes stay
    # in this run. Missing modules fail with GOPROXY=off, not an implicit fetch.
    probe = subprocess.run(('go', 'env', 'GOMODCACHE'), cwd=SOURCE,
                           env={'PATH': os.environ.get('PATH', '/usr/bin:/bin'),
                                'HOME': str(owned.root / 'home'),
                                'GOPATH': os.environ.get('GOPATH', str(Path.home() / 'go')),
                                'GOENV': 'off', 'GOTOOLCHAIN': 'local'},
                           stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=30)
    if probe.returncode:
        raise Unsafe('module_cache_missing')
    cache = Path(probe.stdout.decode().strip())
    if not cache.is_absolute() or not cache.is_dir() or cache.is_symlink():
        raise Unsafe('module_cache_invalid')
    owned.module_cache = cache
    versions = {}
    for name, command in (('go', ('go', 'version')), ('python', (sys.executable, '--version')),
                          ('bun', ('bun', '--version')), ('cargo', ('cargo', '--version'))):
        value = subprocess.run(command, env=owned.environment(), stdout=subprocess.PIPE,
                               stderr=subprocess.DEVNULL, timeout=30)
        match = re.search(rb'\d+\.\d+(?:\.\d+)?', value.stdout)
        versions[name] = match[0].decode() if value.returncode == 0 and match else None
    return versions


def evidence_rows(sha):
    layers = {
        'component': ('P02', 'P03', 'P04', 'P05', 'P06', 'P07', 'P08', 'P10', 'P11', 'P15', 'P17'),
        'relay': ('P01', 'P06', 'P07', 'P08', 'P09'),
        'dispatcher_http': ('P01', 'P03', 'P05', 'P07', 'P08', 'P09', 'P10', 'P11', 'P15', 'P17'),
        'installer_worker_cache': ('P12', 'P13', 'P14', 'P15', 'P17', 'P22'),
        'journal': ('P15', 'P16', 'P17'), 'control': ('P10', 'P18'),
        'vue_rust': ('P18', 'P19'), 'actual_helper_native': ('P07', 'P20', 'P21'),
        'real_performance': ('P22',),
    }
    return [{'p': p, 'layer': layer, 'source_sha256': sha, 'artifact_sha256': None,
             'command': [], 'status': 'NOT_RUN', 'limitations': ['not_executed']}
            for layer, ids in layers.items() for p in ids]


def artifact_command(mode):
    if mode not in ('model', 'performance', 'history'):
        raise Unsafe('artifact_mode_invalid')
    return ('go', 'test', './internal/privacy/pii', '-run', '^TestPrivacyActualHelperTrial$',
            '-count=1', '-timeout=37m' if mode == 'model' else '-timeout=12m')


def private_file(path, root, limit):
    """Bounded no-follow read; owner and identity checked on both sides."""
    if not path.is_absolute() or not path.is_relative_to(root) or '..' in path.parts:
        raise Unsafe('artifact_file_path')
    parent = os.open('/', os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        absolute = Path('/')
        for component in path.parent.parts[1:]:
            absolute /= component
            child = os.open(component, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)
            try:
                info = os.fstat(child)
                current = checked_directory(absolute, private=absolute.is_relative_to(root))
                if (info.st_dev, info.st_ino) != (current.st_dev, current.st_ino):
                    raise Unsafe('artifact_parent_substituted')
            except BaseException:
                os.close(child)
                raise
            os.close(parent)
            parent = child
        fd = os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent)
    except OSError:
        raise Unsafe('artifact_file_unreadable') from None
    finally:
        os.close(parent)
    try:
        info = os.fstat(fd)
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid()
                or info.st_nlink != 1 or info.st_mode & 0o7077 or info.st_size > limit):
            raise Unsafe('artifact_file_invalid')
        current = path.lstat()
        if (current.st_dev, current.st_ino) != (info.st_dev, info.st_ino):
            raise Unsafe('artifact_file_substituted')
        return fd, info
    except BaseException:
        os.close(fd)
        raise


def read_private_json(path, root, limit=65536):
    fd, info = private_file(path, root, limit)
    with os.fdopen(fd, 'rb') as stream:
        raw = stream.read(limit + 1)
        after = path.lstat()
        if len(raw) > limit or (after.st_dev, after.st_ino) != (info.st_dev, info.st_ino):
            raise Unsafe('artifact_file_substituted')
    return json.loads(raw)


def import_artifacts(source, owned, *, parent=PARENT, validate_only=False):
    """Explicit read-only handoff into THIS exclusive run; never launch source files.

    The receipt binds copied bytes, not launch authority. Production Installer
    performs its pinned full-SHA verification and issues fresh credentials here.
    No token/settings/cache/credential is copied from the earlier run.
    """
    source = Path(source)
    if (not source.is_absolute() or source.parent != parent or (owned is not None and source == owned.root)
            or source.resolve() != source):
        raise Unsafe('artifact_source_invalid')
    before = checked_directory(source, private=True)
    # A changed-source run may retain raw child measurements/receipts for
    # diagnosis, but none of them is valid handoff proof. Never delete files
    # supplied by a child (or an unowned source run) to enforce this boundary.
    if os.path.lexists(source / 'source-invalid.json'):
        raise Unsafe('source_changed_during_run')
    receipt = read_private_json(source / 'artifacts.json', source)
    if (not isinstance(receipt, dict) or set(receipt) != {'version', 'files', 'sha256'}
            or receipt['version'] != 1 or not isinstance(receipt['files'], list)
            or not 1 <= len(receipt['files']) <= 64):
        raise Unsafe('artifact_receipt_invalid')
    if digest(json.dumps(receipt['files'], sort_keys=True, separators=(',', ':')).encode()) != receipt['sha256']:
        raise Unsafe('artifact_receipt_digest')
    paths = set()
    opened = []
    total = 0
    try:
        # Validate and open the whole set before the first destination write.
        for entry in receipt['files']:
            if (not isinstance(entry, dict) or set(entry) != {'path', 'bytes', 'sha256', 'executable'}
                    or not isinstance(entry['path'], str)
                    or not re.fullmatch(r'state/privacy/model-cache/[a-zA-Z0-9_.-]+(?:/[a-zA-Z0-9_.-]+)?', entry['path'])
                    or any(p in ('.', '..') for p in Path(entry['path']).parts)
                    or entry['path'] in paths or type(entry['bytes']) is not int
                    or not 0 <= entry['bytes'] <= 6 << 30 or type(entry['executable']) is not bool
                    or not isinstance(entry['sha256'], str) or not re.fullmatch('[a-f0-9]{64}', entry['sha256'])):
                raise Unsafe('artifact_entry_invalid')
            paths.add(entry['path'])
            total += entry['bytes']
            if total > 8 << 30:
                raise Unsafe('artifact_total_invalid')
            fd, info = private_file(source / entry['path'], source, entry['bytes'])
            opened.append((entry, fd, info))
            if info.st_size != entry['bytes'] or bool(info.st_mode & 0o111) != entry['executable']:
                raise Unsafe('artifact_size_invalid')
        if validate_only:
            for entry, fd, info in opened:
                h=hashlib.sha256()
                while block:=os.read(fd,1<<20): h.update(block)
                current=(source/entry['path']).lstat()
                if ((info.st_dev,info.st_ino,info.st_size,info.st_mtime_ns)!=(current.st_dev,current.st_ino,current.st_size,current.st_mtime_ns)
                        or current.st_nlink!=1 or h.hexdigest()!=entry['sha256']):
                    raise Unsafe('artifact_changed_during_validation')
            after=checked_directory(source,private=True)
            if (before.st_dev,before.st_ino)!=(after.st_dev,after.st_ino):raise Unsafe('artifact_source_substituted')
            if os.path.lexists(source / 'source-invalid.json'):
                raise Unsafe('source_changed_during_run')
            return receipt['sha256']
        for entry, fd, info in opened:
            owned.check()
            # All writes are relative to the captured root descriptor. A swapped
            # pathname cannot redirect mkdir/open into an account directory.
            parent_fd = os.dup(owned.fd)
            parts = Path(entry['path']).parts
            try:
                for component in parts[:-1]:
                    try:
                        os.mkdir(component, 0o700, dir_fd=parent_fd)
                    except FileExistsError:
                        pass
                    child = os.open(component, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW,
                                    dir_fd=parent_fd)
                    meta = os.fstat(child)
                    if meta.st_uid != os.getuid() or meta.st_mode & 0o7077:
                        os.close(child)
                        raise Unsafe('artifact_destination_invalid')
                    os.close(parent_fd)
                    parent_fd = child
                out = os.open(parts[-1], os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW,
                              0o700 if entry['executable'] else 0o600, dir_fd=parent_fd)
            finally:
                os.close(parent_fd)
            h = hashlib.sha256()
            with os.fdopen(out, 'wb') as stream:
                while block := os.read(fd, 1 << 20):
                    h.update(block)
                    stream.write(block)
                stream.flush()
                os.fsync(stream.fileno())
            current = (source / entry['path']).lstat()
            if ((info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns) !=
                    (current.st_dev, current.st_ino, current.st_size, current.st_mtime_ns)
                    or current.st_nlink != 1 or h.hexdigest() != entry['sha256']):
                raise Unsafe('artifact_changed_during_copy')
        after = checked_directory(source, private=True)
        if (before.st_dev, before.st_ino) != (after.st_dev, after.st_ino):
            raise Unsafe('artifact_source_substituted')
        owned.check()
        if os.path.lexists(source / 'source-invalid.json'):
            raise Unsafe('source_changed_during_run')
    finally:
        for _, fd, _ in opened:
            os.close(fd)
    return receipt['sha256']


def complete_matrix(m):
    """Check coverage/stats, never derive detector or join facts in Python."""
    if (m.get('accuracy_passed') != 4 or m.get('model_only_engine_mask') is not True or m.get('completed_requests') != 60
            or m.get('process_cold_loads') != 20 or m.get('cache_resets') != 40
            or m.get('history_messages') != 8 or m.get('history_texts_SUBMITTED') != 3
            or m.get('concurrency') != 8 or m.get('concurrent_completed') != 8 or m.get('concurrent_finished') != 8
            or any(m.get(k) is not True for k in ('joined', 'model_unloaded_joined', 'cache_no_submission', 'cancel_acknowledged', 'history_cache_no_submission', 'rules_8mib_passed', 'disabled_no_submission'))
            or m.get('rss_code') != 'sampled_load_and_runtime'
            or m.get('helper_sampling_scope') != 'load_runtime_until_planned_unload'):
        return False
    if any(type(m.get(k)) is not int or m[k] <= 0 for k in
           ('peak_rss_kib', 'load_peak_rss_kib', 'load_rss_samples', 'runtime_rss_samples')):
        return False
    recognition = m.get('model_person_recognition')
    if (not isinstance(recognition, dict) or set(recognition) != {'process_cold', 'process_warm_cache_miss', 'cache_hit'}):
        return False
    for phase in recognition.values():
        if (not isinstance(phase, dict) or set(phase) != {'detected', 'missed', 'accepted', 'filtered'}
                or any(type(v) is not int or v < 0 for v in phase.values()) or phase['detected']+phase['missed'] != 20 or phase['accepted']+phase['filtered'] != phase['detected']):
            return False
    if recognition['process_warm_cache_miss'] != recognition['cache_hit']:
        return False
    history=m.get('history_diagnostics')
    fields={'units','detected_units','unmasked_units','detected_unmasked_units','accepted_units','filtered_units','accepted_unmasked_units','exact_person_units','marker_overlap_units'}
    if (not isinstance(history,dict) or set(history)!=fields
            or any(type(v) is not int or not 0<=v<=8 for v in history.values())
            or history['units']!=8 or history['accepted_unmasked_units']!=0
            or history['accepted_units']+history['filtered_units']!=history['detected_units']
            or history['detected_unmasked_units']>min(history['detected_units'],history['unmasked_units'])
            or m.get('rss_failure_codes') not in (None,[]) or m.get('rss_failures') not in (None,[])):
        return False
    host = m.get('trial_host_rss')
    if (not isinstance(host, dict) or set(host) != {'baseline_kib', 'final_kib', 'peak_kib', 'samples', 'code'}
            or host['code'] != 'sampled_workload_and_joins'
            or any(type(host[k]) is not int or host[k] <= 0 for k in ('baseline_kib', 'final_kib', 'peak_kib', 'samples'))
            or host['samples'] < 2 or host['peak_kib'] < max(host['baseline_kib'], host['final_kib'])):
        return False
    for array, p50, p95, minimum in (
            ('process_cold_ms', 'process_cold_p50_ms', 'process_cold_p95_ms', 20),
            ('cold_ms', 'cold_p50_ms', 'cold_p95_ms', 20), ('warm_ms', 'warm_p50_ms', 'warm_p95_ms', 20),
            ('helper_load_ms', 'helper_load_p50_ms', 'helper_load_p95_ms', 21)):
        values = m.get(array)
        if (not isinstance(values, list) or len(values) < minimum or (array != 'helper_load_ms' and len(values) != 20)
                or any(type(v) is not int or v < 0 for v in values)):
            return False
        values = sorted(values)
        if any(type(m.get(k)) is not int or m[k] != values[(len(values)*q+99)//100-1] for k,q in ((p50,50),(p95,95))):
            return False
    for name in ('disabled_local', 'rules_local', 'rules_model_process_cold_local',
                 'rules_model_process_warm_cache_miss_local', 'rules_model_cache_hit_local'):
        p = m.get(name)
        arrays = ('masking_ns', 'model_wait_ns', 'local_excluding_model_wait_ns')
        quantiles = ('mask_p50_ns', 'mask_p95_ns', 'model_wait_p50_ns', 'model_wait_p95_ns', 'local_p50_ns', 'local_p95_ns')
        if not isinstance(p, dict) or set(p) != set(arrays + quantiles):
            return False
        if any(not isinstance(p[k], list) or len(p[k]) != 20 or any(type(v) is not int or v < 0 for v in p[k]) for k in arrays):
            return False
        if any(a != b+c for a,b,c in zip(*(p[k] for k in arrays))):
            return False
        if name in ('disabled_local', 'rules_local') and any(p['model_wait_ns']):
            return False
        for array, keys in zip(arrays, (quantiles[:2], quantiles[2:4], quantiles[4:])):
            values = sorted(p[array])
            if any(type(p[k]) is not int or p[k] != values[(20*q+99)//100-1] for k,q in zip(keys, (50,95))):
                return False
    return True


def artifact_mode(mode, owned, artifacts_from):
    if mode in ('performance', 'history') or artifacts_from is not None:
        if artifacts_from is None:
            return {'command': [], 'status': 'NOT_RUN', 'limitations': ['explicit_verified_artifact_source_required']}
        import_artifacts(artifacts_from, owned)
    result = run_command(artifact_command(mode), owned, timeout=2250 if mode == 'model' else 750, trial_mode=mode, imported=artifacts_from is not None)
    path = owned.root / 'helper-measurements.json'
    if not path.exists():
        result.update(status='FAIL', limitations=['helper_measurements_missing'])
        return result
    # Never persist arbitrary child output. The package-local entry writes a
    # closed count/code-only report, not stdout/stderr or synthetic originals.
    measurements = read_private_json(path, owned.root)
    allowed = {'mode', 'status', 'code', 'artifact', 'helper_batches_SUBMITTED', 'helper_texts_SUBMITTED',
               'concurrent_finished', 'completed_requests', 'cold_ms', 'warm_ms', 'cold_p50_ms', 'cold_p95_ms',
               'warm_p50_ms', 'warm_p95_ms', 'concurrency', 'concurrent_completed',
               'cache_no_submission', 'cancel_acknowledged', 'cancel_return_ms', 'reclaim_ms',
               'joined', 'peak_rss_kib', 'rss_samples', 'rss_code',
               'load_peak_rss_kib', 'load_rss_samples', 'runtime_rss_samples',
               'helper_load_ms', 'helper_load_p50_ms', 'helper_load_p95_ms',
               'accuracy_passed', 'rules_local', 'rules_model_process_warm_cache_miss_local',
               'rules_model_cache_hit_local', 'model_unloaded_joined', 'disabled_local',
               'disabled_no_submission', 'rules_model_process_cold_local', 'process_cold_ms',
               'process_cold_p50_ms', 'process_cold_p95_ms', 'process_cold_loads', 'trial_host_rss',
               'failure_detail_code', 'failure_sample', 'model_only_engine_mask', 'model_person_recognition', 'history_diagnostics', 'rss_failure_codes', 'cache_resets', 'rss_failures', 'helper_sampling_scope'}
    allowed.update(('rules_8mib_passed', 'rules_8mib_ns', 'history_messages', 'history_texts_SUBMITTED', 'history_cache_no_submission'))
    if not isinstance(measurements, dict) or set(measurements) != allowed or measurements['mode'] != mode:
        raise Unsafe('helper_measurements_invalid')
    if mode == 'history':
        result.update(status=measurements['status'], measurements=measurements,
                      limitations=['history_diagnostic_only_no_acceptance_projection'])
        return result
    if measurements['status'] != 'PASS' or not complete_matrix(measurements):
        result.update(status='FAIL', limitations=['helper_trial_failed_or_release_unknown'])
        return result
    names = [str(p.relative_to(owned.root)) for p in (owned.root / 'state/privacy/model-cache').rglob('*') if p.is_file()]
    artifact = hash_files(owned.root, names)
    owned.write('artifacts.json', {'version': 1, 'files': artifact['files'], 'sha256': artifact['sha256']})
    result.update(artifact_sha256=artifact['sha256'], measurements=measurements,
                   limitations=['synthetic_workload_only', 'submissions_not_completed_inferences',
                                'malformed_output_negatives_use_offline_fake_helper_not_pinned_helper',
                                'process_cold_not_OS_filesystem_cache_cold', 'rss_sampled_not_continuous_peak',
                                'trial_host_RSS_not_total_production_or_GUI_RSS', 'model_wait_is_queue_wait_only',
                               'no_native_or_release_acceptance'])
    if any(p['missed'] for p in measurements['model_person_recognition'].values()):
        result['limitations'].append('synthetic_performance_person_detection_misses_observed')
    if measurements['history_diagnostics']['filtered_units']:
        result['limitations'].append('synthetic_history_raw_person_candidates_filtered_by_policy')
    return result


def run(mode, root, *, parent=PARENT, artifacts_from=None):
    if mode not in MODES:
        raise Unsafe('mode_invalid')
    if artifacts_from is not None and mode not in ('model', 'performance', 'native', 'history'):
        raise Unsafe('artifact_handoff_mode_invalid')
    if mode == 'native':
        if (sys.platform != 'darwin' or root is None or not re.fullmatch(r'native-[a-f0-9]{32}', Path(root).name)
                or artifacts_from is None
                or any(os.environ.get(name) is not None for name in
                       ('GUI_C4_TRIAL_ROOT', 'GUI_C4_ACCEPTANCE', 'GUI_C3_PROBE',
                        'GUI_G0_PROBE', 'GUI_G1_PROBE', 'GUI_G2_PROBE',
                        'MODELROUTER_NATIVE_ROOT', 'MODELROUTER_NATIVE_NONCE'))):
            raise Unsafe('native_activation_invalid')
        import_artifacts(artifacts_from, None, parent=parent, validate_only=True)
    with claim(root, parent=parent) as owned:
        for name in ('home', 'tmp', 'config', 'state', 'cache', 'go-cache', 'go-path'):
            owned.mkdir(name)
        versions = toolchain(owned)
        manifest = source_identity()
        owned.write('source-manifest.json', manifest)
        rows = evidence_rows(manifest['sha256'])
        results = []
        if mode == 'offline':
            for layer, command in OFFLINE:
                result = run_command(command, owned)
                results.append(result)
                for row in rows:
                    if row['layer'] == layer:
                        row.update(command=result['command'], status=result['status'],
                                   limitations=['named_package_tests_only', 'synthetic_fixtures_not_real_model_or_native'])
        elif mode in ('model', 'performance', 'history'):
            result = artifact_mode(mode, owned, artifacts_from)
            results.append(result)
            for row in rows:
                if ((mode == 'model' and row['p'] == 'P20') or
                        (mode == 'performance' and row['layer'] == 'real_performance')):
                    row.update(command=result['command'], status=result['status'],
                               artifact_sha256=result.get('artifact_sha256'), limitations=result['limitations'])
        else:
            from .native import native_mode
            try:
                result = native_mode(owned, manifest, artifacts_from)
            except (Unsafe,OSError,ValueError,subprocess.SubprocessError):
                result={'command':[sys.executable,'-B','-m','scripts.privacy_trial.trial','--mode','native','--run-root',str(owned.root),'--artifacts-from',str(artifacts_from)],
                        'status':'FAIL','artifact_sha256':None,'limitations':['native_trial_failed_or_cleanup_unverified']}
            results.append(result)
            for row in rows:
                if row['layer'] == 'vue_rust':
                    row.update(command=result['command'], status=result['status'],
                               artifact_sha256=result['artifact_sha256'], limitations=result['limitations'])
                elif row['p'] == 'P21':
                    row.update(command=result['command'], status=result['status'], artifact_sha256=result['artifact_sha256'],
                               limitations=result['limitations'])
        after = source_identity()
        source_unchanged = after['sha256'] == manifest['sha256']
        if not source_unchanged:
            owned.write('source-invalid.json', {'status': 'FAIL', 'code': 'source_changed_during_run'})
            for result in results:
                result.update(status='FAIL', limitations=['source_changed_during_run'])
                for proof in ('measurements', 'receipt', 'artifact_files'):
                    result.pop(proof, None)
                result['artifact_sha256'] = None
            for row in rows:
                if row['command'] or row['status'] == 'PASS' or row['artifact_sha256']:
                    row.update(status='FAIL', artifact_sha256=None, limitations=['source_changed_during_run'])
        report = {'mode': mode, 'run_root': str(owned.root), 'source': {k: manifest[k] for k in ('head', 'dirty', 'sha256')},
                  'source_unchanged': source_unchanged,
                  'tool_versions': versions,
                  'results': results, 'evidence': rows,
                  'status': ('FAIL' if not source_unchanged or any(r['status'] == 'FAIL' for r in results)
                             else 'NOT_RUN' if all(r['status'] == 'NOT_RUN' for r in results) else 'PARTIAL'),
                  'limitations': ([] if source_unchanged else ['source_changed_during_run']) + ['P20_P21_P22_require_separately_authorized_actual_runs',
                                  'no_raw_subprocess_output_retained', 'prior_tasks_TDD_history_not_reconstructed']}
        owned.write('evidence.json', report)
        return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--mode', required=True, choices=MODES)
    parser.add_argument('--run-root', required=True, type=Path)
    parser.add_argument('--artifacts-from', type=Path, help='explicit earlier model run; copied and fully reverified in this run')
    args = parser.parse_args()
    try:
        report = run(args.mode, args.run_root, artifacts_from=args.artifacts_from)
        print('privacy_trial_' + report['status'].lower())
        return {'FAIL': 1, 'NOT_RUN': 3}.get(report['status'], 0)
    except (Unsafe, OSError, ValueError, subprocess.SubprocessError):
        print('privacy_trial_refused', file=sys.stderr)
        return 2


if __name__ == '__main__':
    # Native's deferred import must share the same fixed exception boundary
    # when this module is executed through -m rather than imported by tests.
    sys.modules['scripts.privacy_trial.trial'] = sys.modules[__name__]
    sys.exit(main())
