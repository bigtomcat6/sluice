# AUTO-GENERATED C4 TRIAL TOOL v1; canonical source apps/gui/scripts/c4_trial/
"""Manual C4 trial supervisor. No production settings or state are read."""
import contextlib
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import select
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tempfile
import time
import uuid

LAB = (Path(os.environ['SLUICE_GUI_TRIAL_LAB']) if 'SLUICE_GUI_TRIAL_LAB' in os.environ
       else Path(tempfile.gettempdir()).resolve() / 'sluice-gui-trial-lab')
HERE = Path(__file__).absolute().parent
SOURCE_RECORD = 'source-checkout'
IDENTIFIER = 'local.modelrouter.gui.c3-runtime'
PORTS = (18917, 18918, 18921, 18922)
CONFIG = 'schema_version = 4\n[server]\ndata_addr = "127.0.0.1:18917"\ncontrol_addr = "127.0.0.1:18918"\n'
ACTIVE = LAB / '.c4-trial-active.json'
LOCK = LAB / '.c4-trial.lock'
# Core creates these itself; their contents are its own and are only checked for ownership and mode.
OWNED_STATE_TREES = ('catalog', 'privacy')
STATE_DIRECTORIES = ('logs', *OWNED_STATE_TREES)
BUILD_PATHS = ('CARGO_HOME', 'CARGO_TARGET_DIR', 'RUSTUP_HOME', 'GOPATH', 'GOCACHE', 'GOMODCACHE',
               'BUN_INSTALL_CACHE_DIR', 'BUN_RUNTIME_TRANSPILER_CACHE_PATH')


class Unsafe(RuntimeError):
    pass


def source_checkout(here=HERE):
    # The canonical copy builds its own checkout; a deployed copy names the one that deployed it.
    record = here / SOURCE_RECORD
    if record.exists():
        return clean(Path(read_private(record).splitlines()[1]))
    return here.parents[3]


def clean(path):
    path = Path(path)
    if not path.is_absolute() or any(part in ('.', '..') for part in str(path).split('/')):
        raise Unsafe('path-invalid')
    for ancestor in (path, *path.parents):
        try:
            if ancestor.is_symlink():
                raise Unsafe('path-symlink')
        except OSError as e:
            raise Unsafe('path-invalid') from e
    return path


def private(path, directory=None):
    path = clean(path)
    meta = path.lstat()
    private_meta(meta, directory)
    return meta


def private_meta(meta, directory):
    if meta.st_uid != os.getuid() or stat.S_IMODE(meta.st_mode) & 0o7077:
        raise Unsafe('path-not-private')
    if directory is True and not stat.S_ISDIR(meta.st_mode):
        raise Unsafe('directory-required')
    if directory is False and (not stat.S_ISREG(meta.st_mode) or meta.st_nlink != 1):
        raise Unsafe('file-required')


def require_lab(path):
    try:
        private(path, True)
    except FileNotFoundError as e:
        raise Unsafe('prepare-private-lab') from e


def same_file(before, after):
    if (before.st_dev, before.st_ino) != (after.st_dev, after.st_ino):
        raise Unsafe('file-substituted')


@contextlib.contextmanager
def parent_handle(path):
    clean(path)
    fd = os.open('/', os.O_RDONLY | os.O_DIRECTORY)
    try:
        for name in path.parent.parts[1:]:
            before = os.stat(name, dir_fd=fd, follow_symlinks=False)
            child = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            try:
                same_file(before, os.fstat(child))
            except BaseException:
                os.close(child)
                raise
            os.close(fd)
            fd = child
        yield fd
    finally:
        os.close(fd)


@contextlib.contextmanager
def checked_open(name, parent, directory=False):
    before = os.stat(name, dir_fd=parent, follow_symlinks=False)
    private_meta(before, directory)
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    if directory:
        flags |= os.O_DIRECTORY
    fd = os.open(name, flags, dir_fd=parent)
    try:
        private_meta(os.fstat(fd), directory)
        same_file(before, os.fstat(fd))
        yield fd
        private_meta(os.fstat(fd), directory)
        same_file(os.fstat(fd), os.stat(name, dir_fd=parent, follow_symlinks=False))
    finally:
        os.close(fd)


def write_private(path, value, replace=False, mode=0o600):
    clean(path)
    if replace:
        if path.exists() or path.is_symlink():
            private(path, False)
        temp = path.with_name(path.name + '.tmp_' + uuid.uuid4().hex)
        try:
            write_private(temp, value, mode=mode)
            os.replace(temp, path)
        finally:
            if temp.exists():
                temp.unlink()
        return
    flags = os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW
    flags |= os.O_EXCL
    fd = os.open(path, flags, mode)
    with os.fdopen(fd, 'w') as handle:
        handle.write(value)
        handle.flush()
        os.fsync(handle.fileno())


def read_private(path, limit=262144):
    with parent_handle(path) as parent, checked_open(path.name, parent) as fd:
        if stat.S_IMODE(os.fstat(fd).st_mode) != 0o600:
            raise Unsafe('file-mode')
        with os.fdopen(os.dup(fd), 'r') as handle:
            value = handle.read(limit + 1)
        if stat.S_IMODE(os.fstat(fd).st_mode) != 0o600:
            raise Unsafe('file-mode')
    if len(value) > limit:
        raise Unsafe('file-too-large')
    return value


def check_run(root, lab=LAB, nonce=None):
    clean(root)
    match = re.fullmatch(r'c3-runtime\.c4_trial_([a-f0-9]{32})', root.name)
    if root.parent != lab or not match or nonce is not None and match[1] != nonce:
        raise Unsafe('run-path-invalid')
    private(root, True)
    if read_private(root / '.c4-owner', 32) != match[1]:
        raise Unsafe('owner-invalid')
    if (root / 'home').exists() or (root / 'home').is_symlink():
        private(root / 'home', True)
    return match[1]


def create_run(lab, nonce):
    require_lab(lab)
    if not re.fullmatch('[a-f0-9]{32}', nonce):
        raise Unsafe('nonce-invalid')
    root = lab / ('c3-runtime.c4_trial_' + nonce)
    root.mkdir(mode=0o700)
    write_private(root / '.c4-owner', nonce)
    return root


def remove_run(root, lab=LAB, inode=None):
    clean(root)
    clean(lab)
    if root.parent != lab:
        raise Unsafe('run-path-invalid')
    with parent_handle(root) as parent:
        with checked_open(root.name, parent, True) as owned:
            check_run(root, lab)
            same_file(os.fstat(owned), root.lstat())
            if inode is not None and os.fstat(owned).st_ino != inode:
                raise Unsafe('run-inode-substituted')
            # Keep every validated inode alive through deletion; never reopen a recursive target.
            with contextlib.ExitStack() as leases:
                tree = cleanup_tree(owned, leases)
                same_file(os.fstat(owned), os.stat(root.name, dir_fd=parent, follow_symlinks=False))
                remove_tree(owned, tree)
        os.rmdir(root.name, dir_fd=parent)


def cleanup_tree(owned, leases):
    with os.scandir(owned) as entries:
        names = [entry.name for entry in entries]
    tree = []
    for name in names:
        meta = os.stat(name, dir_fd=owned, follow_symlinks=False)
        directory = stat.S_ISDIR(meta.st_mode)
        with checked_open(name, owned, directory) as child:
            same_file(meta, os.fstat(child))
            retained = os.dup(child)
            leases.callback(os.close, retained)
            subtree = cleanup_tree(retained, leases) if directory else None
            tree.append((name, retained, subtree))
    return tree


def remove_tree(owned, tree):
    for name, child, subtree in tree:
        directory = subtree is not None
        meta = os.fstat(child)
        private_meta(meta, directory)
        same_file(meta, os.stat(name, dir_fd=owned, follow_symlinks=False))
        if directory:
            remove_tree(child, subtree)
        same_file(meta, os.stat(name, dir_fd=owned, follow_symlinks=False))
        (os.rmdir if directory else os.unlink)(name, dir_fd=owned)


@contextlib.contextmanager
def exclusive(path):
    require_lab(path.parent)
    with parent_handle(path) as parent:
        private_meta(os.fstat(parent), True)
        try:
            fd = os.open(path.name, os.O_CREAT | os.O_EXCL | os.O_RDWR | os.O_NOFOLLOW, 0o600, dir_fd=parent)
            created = True
        except FileExistsError:
            fd = os.open(path.name, os.O_RDWR | os.O_NOFOLLOW, dir_fd=parent)
            created = False
    try:
        same_file(os.fstat(fd), private(path, False))
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as e:
            raise Unsafe('already-running') from e
        marker = b'C4-TRIAL-LOCK-v1\n'
        if created:
            os.write(fd, marker)
            os.fsync(fd)
        else:
            if os.read(fd, 64) != marker:
                raise Unsafe('unknown-lock-file')
        yield fd
    finally:
        os.close(fd)


@contextlib.contextmanager
def inherited_lock(fd):
    require_lab(LOCK.parent)
    private(LOCK, False)
    if os.fstat(fd).st_ino != LOCK.lstat().st_ino or os.fstat(fd).st_dev != LOCK.lstat().st_dev:
        raise Unsafe('lock-substituted')
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield
    finally:
        os.close(fd)


def profile(ports=(18921, 18922)):
    if not ports or any(type(p) is not int or not 1 <= p <= 65535 for p in ports):
        raise Unsafe('profile-ports')
    # Seatbelt calls the literal IPv4 loopback filter tcp4/localhost (not a DNS lookup).
    return '(version 1)\n(allow default)\n(deny network-outbound)\n(allow network-outbound ' + ' '.join(
        f'(remote tcp4 "localhost:{p}")' for p in ports) + ')\n'


def runtime_env(root):
    home = root / 'home'
    return {'HOME': str(home), 'PATH': '/usr/bin:/bin:/usr/sbin:/sbin',
            'ROUTER_TEST_INSTANCE': '1', 'MODELROUTER_AUTOSTART_TEST': '1',
            'MODELROUTER_OPENCODE_CONFIG_DIR': str(root / 'opencode-config'),
            'XDG_CONFIG_HOME': str(home / '.config'), 'XDG_DATA_HOME': str(home / '.local/share'),
            'XDG_STATE_HOME': str(home / '.local/state'), 'XDG_CACHE_HOME': str(home / '.cache'),
            'TMPDIR': str(root / 'tmp'), 'LANG': 'en_US.UTF-8', 'PYTHONDONTWRITEBYTECODE': '1'}


def acceptance_env(env, mode, target):
    if mode not in (None, 'workflow', 'stress', 'c5', 'c8') or target not in ('gui', 'workload'):
        raise Unsafe('acceptance-mode')
    result = {k: v for k, v in env.items() if k != 'GUI_C4_ACCEPTANCE'}
    if mode and (target == 'gui' or mode == 'workflow'):
        result['GUI_C4_ACCEPTANCE'] = mode
    return result


def router_args(root, args):
    prefix = ['--config', str(root / 'core/config.toml'), '--state-dir', str(root / 'core/state')]
    if args[:4] != prefix or args[4:] not in (['serve'], ['config', 'check'],
            ['integrate', 'opencode', '--print'],
            ['integrate', 'opencode', '--print', '--opencode-version', '1'],
            ['integrate', 'opencode', '--print', '--opencode-version', '2'], ['migrate']):
        raise Unsafe('router-argv-rejected')
    return args[4:]


def check_state_tree(directory):
    if stat.S_IMODE(os.fstat(directory).st_mode) != 0o700:
        raise Unsafe('state-directory-mode')
    with os.scandir(directory) as entries:
        names = [entry.name for entry in entries]
    for name in names:
        nested = stat.S_ISDIR(os.stat(name, dir_fd=directory, follow_symlinks=False).st_mode)
        with checked_open(name, directory, nested) as child:
            if nested:
                check_state_tree(child)
            elif stat.S_IMODE(os.fstat(child).st_mode) != 0o600:
                raise Unsafe('state-file-mode')


def router(root, args):
    check_run(root)
    router_args(root, args)
    for path in (root / 'home/bin/router.real', root / 'core/config.toml'):
        private(path, False)
    for directory in ('core', 'core/state', 'home', 'home/bin'):
        private(root / directory, True)
    binary = root / 'home/bin/router.real'
    with parent_handle(binary) as parent, checked_open(binary.name, parent):
        pass
    if read_private(root / 'core/config.toml') != CONFIG:
        raise Unsafe('router-config-rejected')
    # Startup preflight only: Core/SQLite still owns its subsequent pathname opens.
    with parent_handle(root / 'core/state') as parent, checked_open('state', parent, True) as state:
        with os.scandir(state) as entries:
            names = [entry.name for entry in entries]
        with contextlib.ExitStack() as files:
            for name in names:
                leaf = files.enter_context(checked_open(name, state, directory=name in STATE_DIRECTORIES))
                if name in OWNED_STATE_TREES:
                    check_state_tree(leaf)
                elif name == 'logs':
                    if stat.S_IMODE(os.fstat(leaf).st_mode) != 0o700:
                        raise Unsafe('log-directory-mode')
                    with os.scandir(leaf) as entries:
                        log_names = {entry.name for entry in entries}
                    if not log_names <= {'core.log', 'core.log.1', 'core.log.2', 'core.log.3'}:
                        raise Unsafe('log-entry-invalid')
                    for log_name in log_names:
                        log_file = files.enter_context(checked_open(log_name, leaf))
                        if stat.S_IMODE(os.fstat(log_file).st_mode) != 0o600:
                            raise Unsafe('log-file-mode')
                elif stat.S_IMODE(os.fstat(leaf).st_mode) != 0o600:
                    raise Unsafe('state-file-mode')
            with os.scandir(state) as entries:
                if {entry.name for entry in entries} != set(names):
                    raise Unsafe('state-entries-changed')
    os.execve('/usr/bin/sandbox-exec', ['/usr/bin/sandbox-exec', '-p', profile(),
              str(root / 'home/bin/router.real'), *args], runtime_env(root))


def ports_free(ports=PORTS):
    held = []
    try:
        for port in ports:
            sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            held.append(sock)
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            sock.bind(('127.0.0.1', port))
            sock.listen()
    except OSError as e:
        raise Unsafe('unknown-listener-or-port-unavailable') from e
    finally:
        for sock in held:
            sock.close()


def identity(pid):
    # Popen keeps live child PIDs reserved until wait. Include OS start/uid/exe/argv,
    # including the trial root, not just a PID or a listener discovered by port.
    result = subprocess.run(['/bin/ps', '-ww', '-p', str(pid), '-o', 'lstart=', '-o', 'uid=', '-o', 'comm=', '-o', 'args='],
                            capture_output=True, timeout=5, check=True)
    if not result.stdout.strip():
        raise Unsafe('process-identity-unavailable')
    return hashlib.sha256(result.stdout).hexdigest()


class Children:
    def __init__(self, changed=None):
        self.records = []
        self.changed = changed or (lambda: None)

    def spawn(self, name, argv, env, log=None, cwd=None, final_exe=None):
        child = subprocess.Popen(argv, env=env, cwd=cwd, stdin=subprocess.DEVNULL,
                                 stdout=log, stderr=log, start_new_session=True)
        record = {'name': name, 'child': child, 'identity': None}
        self.records.append(record)
        self.changed()
        # exec can briefly expose the wrapper command; wait for an identical sample.
        previous = None
        for _ in range(100):
            if child.poll() is not None:
                return child
            current = identity(child.pid)
            command = subprocess.run(['/bin/ps', '-ww', '-p', str(child.pid), '-o', 'comm='],
                                     capture_output=True, timeout=5, check=True).stdout.decode().strip()
            if current == previous and (final_exe is None or command == str(final_exe)):
                record['identity'] = current
                self.changed()
                return child
            previous = current
            time.sleep(.02)
        raise Unsafe('process-identity-unstable')

    def close(self, timeout=40.0):
        errors = []
        # Reverse spawn order: GUI, workload, Core, fakes. Send all TERM before joins.
        for record in reversed(self.records):
            child = record['child']
            if child.poll() is not None:
                continue
            try:
                if record['identity'] is None or identity(child.pid) != record['identity']:
                    raise Unsafe('process-identity-mismatch')
                if os.getpgid(child.pid) != child.pid:
                    raise Unsafe('process-group-mismatch')
                os.killpg(child.pid, signal.SIGTERM)
            except (OSError, subprocess.SubprocessError, Unsafe) as e:
                errors.append(type(e).__name__)
        deadline = time.monotonic() + timeout
        for record in reversed(self.records):
            try:
                record['child'].wait(timeout=max(.01, deadline - time.monotonic()))
            except subprocess.TimeoutExpired:
                errors.append('child-still-alive')
        for record in self.records:
            try:
                os.killpg(record['child'].pid, 0)
                errors.append('owned-process-group-not-empty')
            except ProcessLookupError:
                pass
        if errors:
            raise Unsafe('cleanup-incomplete:' + ','.join(errors))


def parent_gone():
    return bool(select.select([sys.stdin], [], [], 0)[0]) and not os.read(sys.stdin.fileno(), 1)


def offline_guardian(record):
    children = Children()
    try:
        child = children.spawn('offline-child', [sys.executable, '-c', 'import time; time.sleep(60)'], os.environ.copy())
        write_private(Path(record), str(child.pid))
        while not parent_gone():
            time.sleep(.02)
    finally:
        children.close(timeout=4)


def document():
    return {'version': 1,
            'models': [{'id': 'fake-big', 'context_limit': 200000, 'output_limit': 4096},
                       {'id': 'fake-small', 'context_limit': 50000, 'output_limit': 2048}],
            'providers': [
                {'id': 'fake-a', 'name': 'Fake A (trial only)', 'preset': None,
                 'base_url': 'http://127.0.0.1:18921/v1', 'auth': {'type': 'api', 'key': 'C4_SYNTHETIC_NOT_A_SECRET_' + 'a' * 48},
                 'cache_ttl_seconds': 300, 'models': [{'model': 'fake-big', 'upstream': 'big-upstream'}, {'model': 'fake-small'}]},
                {'id': 'fake-b', 'name': 'Fake B (trial only)', 'preset': None,
                 'base_url': 'http://127.0.0.1:18922/v1', 'auth': {'type': 'api', 'key': 'C4_SYNTHETIC_NOT_A_SECRET_' + 'b' * 48},
                 'cache_ttl_seconds': 300, 'models': [{'model': 'fake-small'}]}],
            'links': [{'id': name, 'models': ['fake-big', 'fake-small'] if name == 'build' else ['fake-small'],
                       'model': 'fake-small', 'providers': providers}
                      for name, providers in [('build', ['fake-a', 'fake-b']), ('implementer', ['fake-a', 'fake-b']), ('tester', ['fake-b'])]],
            'retired': {'providers': []}}


def initialize(root):
    for suffix in ('home', 'home/bin', 'core', 'core/state', 'tmp', 'logs',
                   'home/Library', 'home/Library/Application Support', 'home/Library/Logs',
                   f'home/Library/Application Support/{IDENTIFIER}', f'home/Library/Logs/{IDENTIFIER}',
                   'home/.config', 'home/.local', 'home/.local/share', 'home/.local/state', 'home/.cache'):
        (root / suffix).mkdir(mode=0o700, exist_ok=True)
    write_private(root / 'core/config.toml', CONFIG)
    write_private(root / 'core/state/router.json', json.dumps(document()))


def c8_fixture(root):
    # Public, non-networked OpenCode fixture only. Product writes still require UI confirmation.
    directory = root / 'opencode-config'
    directory.mkdir(mode=0o700)
    write_private(directory / 'opencode.json', '{\n  "provider": {"fixture-cloud": {"npm":"@ai-sdk/openai-compatible","options":{"baseURL":"https://offline.invalid/v1","apiKey":"{env:NEVER_SET_FIXTURE_KEY}"},"models":{"offline":{}}}},\n  "agent": {"fixture-agent": {"model":"fixture-cloud/offline"}},\n  "theme": "system"\n}\n')
    write_private(directory / 'opencode.jsonc', '// Read-only shadow fixture\n{"provider":{"sluice":{"options":{"baseURL":"http://127.0.0.1:18917/shadow"}}},}\n')


def wait_for(predicate, children, stop, timeout, step):
    deadline = time.monotonic() + timeout
    while True:
        if stop() or any(r['child'].poll() is not None for r in children.records
                         if r['name'] in ('fakes', 'core', 'workload', 'gui')):
            raise Unsafe(step + '-interrupted')
        if predicate():
            return
        if time.monotonic() > deadline:
            raise Unsafe(step + '-timeout')
        time.sleep(.1)


def healthy(port):
    conn = http.client.HTTPConnection('127.0.0.1', port, timeout=.5)
    try:
        conn.request('GET', '/health')
        response = conn.getresponse()
        response.read(256)
        return response.status == 200
    except (OSError, http.client.HTTPException):
        return False
    finally:
        conn.close()


def listening(port):
    with socket.socket() as sock:
        sock.settimeout(.1)
        return sock.connect_ex(('127.0.0.1', port)) == 0


def owns_listeners(child, ports):
    if child.poll() is not None:
        raise Unsafe('listener-owner-exited')
    result = subprocess.run(['/usr/sbin/lsof', '-nP', '-a', '-p', str(child.pid),
                             '-iTCP', '-sTCP:LISTEN', '-Fn'], capture_output=True, timeout=5, check=True)
    actual = {line[1:] for line in result.stdout.decode().splitlines() if line.startswith('n')}
    if actual != {f'127.0.0.1:{port}' for port in ports}:
        raise Unsafe('listener-owner-mismatch')


def sandbox_contract(children, env, log, stopping):
    # Prove this exact kernel profile against owned local sockets, not a remote URL.
    with socket.socket() as denied:
        denied.bind(('127.0.0.1', 0))
        denied.listen()
        code = ('import socket,errno; '
                'a=socket.socket(); a.connect(("127.0.0.1",18921)); a.close(); '
                'b=socket.socket(); b.connect(("127.0.0.1",18922)); b.close(); '
                f'c=socket.socket(); assert c.connect_ex(("127.0.0.1",{denied.getsockname()[1]}))==errno.EPERM; '
                'd=socket.socket(socket.AF_INET6); assert d.connect_ex(("::1",18921))==errno.EPERM')
        child = children.spawn('kernel-egress-check', ['/usr/bin/sandbox-exec', '-p', profile(),
                                sys.executable, '-c', code], env, log)
        wait_for(lambda: child.poll() is not None, children, stopping, 10, 'kernel-egress-check')
        if child.returncode != 0:
            raise Unsafe('kernel-egress-unavailable-no-fallback')


def manifest(root, children, phase, lab=None):
    return {'version': 1, 'nonce': check_run(root, lab or LAB), 'root': str(root),
            'inode': root.stat().st_ino, 'uid': os.getuid(), 'supervisor_pid': os.getpid(),
            'supervisor_identity': identity(os.getpid()), 'phase': phase,
            'children': [{'name': r['name'], 'pid': r['child'].pid, 'identity': r['identity']}
                         for r in children.records]}


def runtime_child_exited(children):
    # After readiness, stopping/restarting Core is an explicit GUI acceptance action.
    for record in children.records:
        if record['name'] == 'core':
            record['child'].poll()  # Its Popen owner must reap even an intentional exit.
    return any(r['child'].poll() is not None for r in children.records
               if r['name'] in ('fakes', 'workload'))


def build_environment(env, real_home, tools):
    return {**env, 'PATH': ':'.join(dict.fromkeys(str(Path(p).parent) for p in tools.values())) + ':' + env['PATH'],
            'CARGO_HOME': str(real_home / '.cargo'), 'RUSTUP_HOME': str(real_home / '.rustup'),
            'CARGO_NET_OFFLINE': 'true', 'GOCACHE': str(real_home / 'Library/Caches/go-build'),
            'GOMODCACHE': str(real_home / 'go/pkg/mod'), 'GOPROXY': 'off', 'GOSUMDB': 'off', 'GOTOOLCHAIN': 'local',
            **{name: os.environ[name] for name in BUILD_PATHS if name in os.environ}}


def supervise(real_home, lock_fd, acceptance=None):
    # Detached guardian owns every Popen. Foreground launcher's pipe EOF and signals
    # independently trigger cleanup, even if the foreground launcher is SIGKILLed.
    os.umask(0o077)
    ending = False
    def on_signal(*_):
        nonlocal ending
        ending = True
    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, on_signal)
    with inherited_lock(lock_fd):
        if ACTIVE.exists() or ACTIVE.is_symlink():
            raise Unsafe('stale-manifest-preserved-use-stop')
        ports_free()
        root = create_run(LAB, uuid.uuid4().hex)
        root_inode = root.lstat().st_ino
        children = Children()
        children.changed = lambda: write_private(root / 'children.json', json.dumps([
            {'name': r['name'], 'pid': r['child'].pid, 'identity': r['identity']} for r in children.records]),
            replace=(root / 'children.json').exists())
        failed = True
        cleanup_ok = False
        log = None
        def stopping():
            return ending or parent_gone() or (root / 'stop.request').exists()
        try:
            initialize(root)
            if acceptance == 'c8':
                c8_fixture(root)
            env = runtime_env(root)
            if acceptance == 'workflow':
                write_private(root / 'acceptance.command', 'resume')
                write_private(root / 'acceptance.status', 'running')
            write_private(ACTIVE, json.dumps(manifest(root, children, 'building')))
            log = open(root / 'logs/supervisor.log', 'x')
            print(f'C4 run={root}', flush=True)
            # Paths to tools/caches are explicit, not inherited provider/proxy env.
            available = {name: shutil.which(name) for name in ('go', 'bun', 'cargo')}
            if not all(available.values()):
                raise Unsafe('offline-build-tool-missing')
            tools = {name: str(path) for name, path in available.items()}
            build_env = build_environment(env, real_home, tools)
            env['SLUICE_GUI_TRIAL_LAB'] = str(LAB)
            def run_build(name, argv, cwd):
                child = children.spawn(name, argv, {**build_env, 'VITE_C4_TRIAL': '1'}, log, cwd)
                wait_for(lambda: child.poll() is not None, children, stopping, 600, name)
                if child.returncode != 0:
                    raise Unsafe(name + '-failed')
            source = source_checkout()
            run_build('build-core', [tools['go'], 'build', '-o', str(root / 'home/bin/router.real'), './apps/gui/scripts/c4_trial/corehost'], source)
            os.chmod(root / 'home/bin/router.real', 0o700)
            # Same as the probes' set_wide: Live Routing only draws wires at 760px of canvas or more.
            override = {'identifier': IDENTIFIER, 'app': {'windows': [{'label': 'main', 'create': False, 'title': 'Sluice C4 TRIAL — FAKE ONLY',
                        'width': 1100, 'height': 800, 'minWidth': 640, 'minHeight': 600, 'backgroundThrottling': 'disabled'}]}}
            run_build('build-gui', [tools['bun'], 'run', 'tauri', 'build', '--debug', '--no-bundle', '--config', json.dumps(override)], source / 'apps/gui')
            gui = root / 'home/bin/sluice-gui'
            target = Path(build_env.get('CARGO_TARGET_DIR', source / 'apps/gui/src-tauri/target'))
            shutil.copyfile(target / 'debug/sluice-gui', gui)
            os.chmod(gui, 0o700)
            # The private router entrypoint validates exact paths and always execs Seatbelt.
            wrapper = (f'#!{sys.executable}\nimport os\nos.execv({sys.executable!r}, '
                       f'[{sys.executable!r}, "-B", {str(HERE / "trial.py")!r}, "_router", {str(root)!r}] + __import__("sys").argv[1:])\n')
            write_private(root / 'home/bin/router', wrapper, mode=0o700)
            trial_env = {**env, 'GUI_C4_TRIAL_ROOT': str(root)}
            # Native paths-only probe must exit before SettingsStore or App mount.
            probe_log = open(root / 'logs/native-paths.log', 'x+')
            try:
                probe = children.spawn('native-precheck', [str(gui)], {**trial_env, 'GUI_C3_PROBE': 'paths'}, probe_log)
                wait_for(lambda: probe.poll() is not None, children, stopping, 30, 'native-precheck')
                probe_log.flush(); probe_log.seek(0)
                expected = f'C3 native home={root}/home config={root}/home/Library/Application Support/{IDENTIFIER} log={root}/home/Library/Logs/{IDENTIFIER}'
                if probe.returncode != 0 or expected not in probe_log.read(32768).splitlines():
                    raise Unsafe('native-paths-mismatch')
            finally:
                probe_log.close()
            settings = {'router_path': str(root / 'home/bin/router'), 'config_path': str(root / 'core/config.toml'),
                        'state_dir': str(root / 'core/state'), 'auto_start_core': False}
            write_private(root / f'home/Library/Application Support/{IDENTIFIER}/gui-settings.json', json.dumps(settings))
            # Verify sandbox support before launching the externally managed Core; no fallback.
            check = children.spawn('sandbox-check', ['/usr/bin/sandbox-exec', '-p', profile(), '/usr/bin/true'], env, log)
            wait_for(lambda: check.poll() is not None, children, stopping, 10, 'sandbox-check')
            if check.returncode != 0:
                raise Unsafe('sandbox-unavailable')
            ports_free()
            fakes = children.spawn('fakes', [sys.executable, '-B', str(HERE / 'fake_upstream.py')], env, log)
            wait_for(lambda: healthy(18921) and healthy(18922), children, stopping, 10, 'fake-ready')
            owns_listeners(fakes, (18921, 18922))
            sandbox_contract(children, env, log, stopping)
            core_log = open(root / 'logs/core.log', 'x')
            try:
                core_child = children.spawn('core', [str(root / 'home/bin/router'), '--config', settings['config_path'],
                                       '--state-dir', settings['state_dir'], 'serve'], env, core_log,
                               final_exe=root / 'home/bin/router.real')
            finally:
                core_log.close()
            wait_for(lambda: listening(18917) and listening(18918), children, stopping, 20, 'core-ready')
            owns_listeners(core_child, (18917, 18918))
            workload_env = acceptance_env(env, acceptance, 'workload')
            children.spawn('workload', [sys.executable, '-B', str(HERE / 'workload.py'), str(root)], workload_env, log)
            wait_for(lambda: (root / 'workload.ready').is_file(), children, stopping, 25, 'workload-ready')
            gui_env = acceptance_env(trial_env, acceptance, 'gui')
            gui_child = children.spawn('gui', [str(gui)], gui_env, log)
            time.sleep(2)
            if gui_child.poll() is not None:
                raise Unsafe('gui-exited-before-ready')
            write_private(ACTIVE, json.dumps(manifest(root, children, 'ready')), replace=True)
            gui_mode = 'test-acceptance-' + acceptance if acceptance else 'manual'
            print(f'C4 READY native-paths=verified fakes=2 Core=external sessions=8 GUI={gui_mode}; Ctrl+C or c4-trial stop', flush=True)
            failed = False
            while not stopping():
                if gui_child.poll() is not None:
                    print('C4 GUI quit; stopping trial children', flush=True)
                    break
                if runtime_child_exited(children):
                    failed = True
                    raise Unsafe('runtime-child-exited')
                time.sleep(.1)
        except BaseException as e:
            reason = str(e) if isinstance(e, Unsafe) else type(e).__name__
            write_private(root / 'failure.json', json.dumps({'category': type(e).__name__, 'reason': reason}))
            print(f'C4 FAILED category={type(e).__name__} reason={reason}; evidence={root}', flush=True)
            raise
        finally:
            try:
                children.close()
                deadline = time.monotonic() + 40
                while True:
                    try:
                        ports_free()
                        break
                    except Unsafe:
                        if time.monotonic() > deadline:
                            raise Unsafe('ports-not-released')
                        time.sleep(.2)
                cleanup_ok = True
            finally:
                if log:
                    log.close()
                if cleanup_ok:
                    if not failed or (root / 'stop.request').exists():
                        active()
                        remove_run(root, LAB, root_inode)
                        ACTIVE.unlink()
                        print('C4 STOPPED children=joined ports=free owned-run=removed', flush=True)
                    else:
                        write_private(ACTIVE, json.dumps(manifest(root, children, 'failed-stopped')), replace=True)
                        print('C4 children stopped; failure evidence preserved. Run c4-trial stop to remove this owned run.', flush=True)


def active():
    value = json.loads(read_private(ACTIVE))
    if not isinstance(value, dict) or set(value) != {'version', 'nonce', 'root', 'inode', 'uid', 'supervisor_pid', 'supervisor_identity', 'phase', 'children'}:
        raise Unsafe('manifest-fields')
    if (not isinstance(value['nonce'], str) or not re.fullmatch('[a-f0-9]{32}', value['nonce'])
        or type(value['supervisor_pid']) is not int or value['supervisor_pid'] <= 1
        or value['phase'] not in ('building', 'ready', 'failed-stopped')
        or not isinstance(value['children'], list)):
        raise Unsafe('manifest-types')
    for record in value['children']:
        if (not isinstance(record, dict) or set(record) != {'name', 'pid', 'identity'}
            or type(record['pid']) is not int or record['pid'] <= 1
            or not isinstance(record['name'], str)
            or record['identity'] is not None and not re.fullmatch('[a-f0-9]{64}', record['identity'])):
            raise Unsafe('manifest-child-invalid')
    root = LAB / ('c3-runtime.c4_trial_' + value['nonce'])
    check_run(root, LAB, value['nonce'])
    if value['root'] != str(root) or value['inode'] != root.stat().st_ino or value['uid'] != os.getuid() or value['version'] != 1:
        raise Unsafe('manifest-substituted')
    return value, root


def stop_trial():
    require_lab(LAB)
    deadline = time.monotonic() + 90
    while not ACTIVE.exists() and not ACTIVE.is_symlink():
        # No active manifest during the tiny lock acquisition window is NOT success.
        try:
            with exclusive(LOCK):
                print('C4 already stopped', flush=True)
                return
        except Unsafe as e:
            if str(e) != 'already-running' or time.monotonic() > deadline:
                raise
            time.sleep(.1)
    value, root = active()
    if value['phase'] == 'failed-stopped':
        with exclusive(LOCK):
            value, root = active()
            for record in value['children']:
                try:
                    os.kill(record['pid'], 0)
                except ProcessLookupError:
                    continue
                raise Unsafe('stale-pid-preserve-evidence')
            ports_free()
            remove_run(root, LAB, value['inode'])
            ACTIVE.unlink()
            print('C4 STOPPED preserved-failure-run=removed', flush=True)
            return
    try:
        if identity(value['supervisor_pid']) != value['supervisor_identity']:
            raise Unsafe('stale-supervisor-no-signal')
    except subprocess.SubprocessError as e:
        raise Unsafe('stale-supervisor-preserve-evidence') from e
    # No kill-by-PID from the stop command, even for a valid manifest.
    request = root / 'stop.request'
    if not request.exists():
        write_private(request, value['nonce'])
    else:
        if read_private(request) != value['nonce']:
            raise Unsafe('stop-request-substituted')
    while ACTIVE.exists():
        if time.monotonic() > deadline:
            raise Unsafe('stop-not-confirmed-evidence-preserved')
        time.sleep(.1)
    while True:
        try:
            with exclusive(LOCK):
                ports_free()
                if root.exists():
                    raise Unsafe('run-not-removed')
            break
        except Unsafe as e:
            if str(e) != 'already-running' or time.monotonic() > deadline:
                raise
            time.sleep(.1)
    print('C4 STOPPED confirmed children=dead ports=free owned-run=removed', flush=True)


def start_trial(acceptance=None):
    if acceptance not in (None, 'workflow', 'stress', 'c5', 'c8'):
        raise Unsafe('acceptance-mode')
    # Reject repeated starts before spawning even a guardian.
    with exclusive(LOCK) as fd:
        if ACTIVE.exists() or ACTIVE.is_symlink():
            raise Unsafe('active-or-stale-run-use-stop')
        ports_free()
        clean(LAB)
        real_home = Path.home()
        guardian = subprocess.Popen([sys.executable, '-B', str(HERE / 'trial.py'), '_supervise', str(real_home), str(fd), acceptance or 'manual'],
                                stdin=subprocess.PIPE, start_new_session=True,
                                pass_fds=(fd,),
                                 env={'HOME': str(real_home), 'PATH': os.environ.get('PATH', '/usr/bin:/bin'),
                                      'PYTHONDONTWRITEBYTECODE': '1', 'LANG': 'en_US.UTF-8',
                                      'SLUICE_GUI_TRIAL_LAB': str(LAB),
                                      **{name: os.environ[name] for name in BUILD_PATHS if name in os.environ}})
    assert guardian.stdin is not None
    pipe = guardian.stdin
    def close_pipe(*_):
        if not pipe.closed:
            pipe.close()
    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, close_pipe)
    try:
        return guardian.wait()
    finally:
        close_pipe()
        guardian.wait()


def acceptance_mode(command):
    if command == ['start']:
        return None
    if command == ['start', '--test-acceptance=workflow']:
        return 'workflow'
    if command == ['start', '--test-acceptance=stress']:
        return 'stress'
    if command == ['start', '--test-acceptance=c5']:
        return 'c5'
    if command == ['start', '--test-acceptance=c8']:
        return 'c8'
    raise Unsafe('acceptance-argv')


def main():
    try:
        command = sys.argv[1:]
        if command and command[0] == 'start':
            return start_trial(acceptance_mode(command))
        if command == ['stop']:
            stop_trial()
        elif len(command) == 4 and command[0] == '_supervise' and command[3] in ('manual', 'workflow', 'stress', 'c5', 'c8'):
            supervise(Path(command[1]), int(command[2]), None if command[3] == 'manual' else command[3])
        elif len(command) >= 2 and command[0] == '_router':
            router(Path(command[1]), command[2:])
        else:
            print('Usage: c4-trial start [--test-acceptance=workflow|stress|c5|c8] | stop', flush=True)
            return 2
        return 0
    except (Unsafe, OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError) as e:
        # Never print arbitrary exception bodies (they may contain runtime inputs).
        if isinstance(e, Unsafe) and e.args == ('prepare-private-lab',):
            print('C4 refused: prepare an owner-only lab directory (0700) before running; see the trial README.',
                  file=sys.stderr, flush=True)
        else:
            print(f'C4 refused/failed category={type(e).__name__}', file=sys.stderr, flush=True)
        return 1


if __name__ == '__main__':
    sys.exit(main())
