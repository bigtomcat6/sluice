"""One supervised current-source C8 run. No deployment, user state, or real providers.

The trial runs no lifecycle manager, so the external Core must survive the whole run and
stopping, starting or restarting it through the GUI is explicitly reported as not covered.

Builds and isolates exactly like `trial.py start`. Evidence survives outside the owned nonce.
This tester drives programmatic WK controls, never claims physical/manual input.
"""
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import shutil
import socket
import subprocess
import sys
import time
import uuid
import trial

OUTPUT = trial.LAB / 'c8-evidence'
SHOTS = ('Ready', 'StopConfirm', 'RestartConfirm',
         'OpencodePreview', 'OpencodeWritten', 'Autostart', 'Narrow', 'Health', 'Logs')
EXPECTED_STEPS = ('C8Ready', 'C8Confirmations', 'C8Opencode', 'C8Autostart', 'C8Layout', 'C8Complete', 'ProbeComplete')
NOT_COVERED = ('gui-stop-through-manager', 'gui-start-through-manager', 'gui-restart-through-manager', 'tray-confirmed-stop-or-restart')


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def only_router_provider_added(before, after):
    old, new = json.loads(before), json.loads(after)
    router = new['provider'].pop('sluice')
    if old != new:
        raise trial.Unsafe('opencode-unrelated-change')
    # Independently locate the ONE appended member, checking every original byte.
    anchor = ',"sluice":'
    text = after.decode()
    start = text.index(anchor)
    _, length = json.JSONDecoder().raw_decode(text[start + len(anchor):])
    if (text[:start] + text[start + len(anchor) + length:]).encode() != before:
        raise trial.Unsafe('opencode-unrelated-bytes')
    return router


def private_bytes(path, limit=262144):
    # Text-mode reads normalize CRLF; byte evidence must not do that.
    with trial.parent_handle(path) as parent, trial.checked_open(path.name, parent) as fd:
        if os.fstat(fd).st_mode & 0o777 != 0o600:
            raise trial.Unsafe('evidence-file-mode')
        with os.fdopen(os.dup(fd), 'rb') as handle:
            raw = handle.read(limit + 1)
    if len(raw) > limit:
        raise trial.Unsafe('evidence-file-too-large')
    return raw


def retain_bytes(path, raw):
    trial.clean(path)
    with open(path, 'xb') as handle:
        os.chmod(path, 0o600)
        handle.write(raw)
        handle.flush(); os.fsync(handle.fileno())
    if private_bytes(path, limit=len(raw)) != raw:
        raise trial.Unsafe('evidence-copy-mismatch')


def retain_opencode(root, output, proof, text):
    if proof.get('opencode'):
        return
    receipt = 'C4 step=C8Opencode ok=true' in text
    if not receipt:
        return
    trial.check_run(root)
    directory = root / 'opencode-config'
    proof['opencode'] = {'status':'PARTIAL_UI_RECEIPT_NOT_VERIFIED'}
    # Preserve *all* exact bytes first, even if an independent assertion fails.
    backups = list(directory.glob('opencode.json.sluice-*.bak'))
    paths = [('opencode.json.written', directory / 'opencode.json'),
             ('opencode.jsonc.written', directory / 'opencode.jsonc')]
    paths += [('opencode.json.backup' if len(backups) == 1 else f'opencode.json.backup-{i}', p)
              for i, p in enumerate(backups)]
    for name, path in paths:
        retain_bytes(output / name, private_bytes(path))
    before = private_bytes(output / 'opencode.json.original')
    after = private_bytes(output / 'opencode.json.written')
    router = only_router_provider_added(before, after)
    if router['options']['apiKey'] != '{file:' + str(root / 'core/state/data-token') + '}' or router['options']['baseURL'] != 'http://127.0.0.1:18917/v1' or set(router['models']) != {'build','implementer','tester'}:
        raise trial.Unsafe('opencode-generated-shape')
    if len(backups) != 1 or private_bytes(output / 'opencode.json.backup') != before:
        raise trial.Unsafe('opencode-backup')
    if private_bytes(output / 'opencode.jsonc.written') != private_bytes(output / 'opencode.jsonc.original'):
        raise trial.Unsafe('jsonc-changed')
    proof['opencode'] = {'status':'VERIFIED_WRITTEN_STAGE', 'backup_exact_0600':True,
                         'only_sluice_bytes':True, 'jsonc_unchanged':True,
                         'files':{p.name:{'sha256':digest(private_bytes(p)), 'bytes':p.stat().st_size, 'mode':p.stat().st_mode & 0o777}
                                  for p in output.glob('opencode.*')}}


def process(root, pid):
    # A draining Core can answer one last snapshot and exit before its parent reaps it.
    state = subprocess.run(['/bin/ps', '-p', str(pid), '-o', 'stat='], check=True, capture_output=True, timeout=5).stdout
    if state.startswith(b'Z'):
        raise subprocess.CalledProcessError(1, 'ps')
    executable = subprocess.run(['/bin/ps', '-ww', '-p', str(pid), '-o', 'comm='],
                                check=True, capture_output=True, timeout=5).stdout.decode().strip()
    raw = subprocess.run(['/bin/ps', '-ww', '-p', str(pid), '-o', 'ppid=', '-o', 'pgid=', '-o', 'args='],
                         check=True, capture_output=True, timeout=5).stdout.decode().strip()
    pieces = raw.split(None, 2)
    if len(pieces) != 3 or executable != str(root / 'home/bin/router.real') or str(root / 'core/config.toml') not in pieces[2]:
        raise trial.Unsafe('core-process-not-owned')
    return {'pid': pid, 'parent': int(pieces[0]), 'group': int(pieces[1]), 'identity': trial.identity(pid)}


def require_external_core_survived(proof, manifest, current_pid):
    # C8 only cancels confirmations, so any other Core means a lifecycle action really ran.
    core = next(c['pid'] for c in manifest['children'] if c['name'] == 'core')
    if [p['pid'] for p in proof['processes']] != [core] or current_pid != core:
        raise trial.Unsafe('external-core-did-not-survive')


def save_proof(output, proof):
    trial.write_private(output / 'proof.json', json.dumps(proof, indent=2), replace=True)


def snapshot(root, method='GET', expected=None):
    trial.check_run(root)
    # Ownership is established by the fresh manifest + explicit process/lsof checks,
    # never by finding/connecting to an unknown listener.
    token = trial.read_private(root / 'core/state/control-token', 44).strip()
    headers = {'Authorization': 'Bearer ' + token}
    if expected:
        headers['X-ModelRouter-Core-Identity'] = f"{expected['pid']}:{expected['started_at']}"
    conn = http.client.HTTPConnection('127.0.0.1', 18918, timeout=2)
    try:
        conn.request(method, '/api/v3/snapshot' if method == 'GET' else '/api/v3/core/shutdown', headers=headers)
        response = conn.getresponse()
        raw = response.read(524289)
        if len(raw) > 524288 or response.status not in (200, 202):
            raise trial.Unsafe('owned-core-response')
        return json.loads(raw)
    finally:
        conn.close()


def owned_core_snapshot(root, timeout=15):
    # A failure can land mid-restart; a GUI-started Core outlives the GUI, so wait for it.
    deadline = time.monotonic() + timeout
    while True:
        try:
            return snapshot(root)
        except (OSError, http.client.HTTPException):
            if time.monotonic() >= deadline:
                raise
            time.sleep(.2)


def lock_fixture(root):
    base = root / 'lock-fixture'
    base.mkdir(mode=0o700)
    home = base / 'home'
    home.mkdir(mode=0o700)
    env = trial.runtime_env(root)
    env.update(HOME=str(home), XDG_CONFIG_HOME=str(home / 'config'), XDG_STATE_HOME=str(home / 'state'),
               XDG_DATA_HOME=str(home / 'data'), XDG_CACHE_HOME=str(home / 'cache'))
    env.pop('ROUTER_TEST_INSTANCE')
    # Hold ephemeral sockets while choosing disjoint explicit addresses; no probe
    # connection before actual child ownership has been checked with lsof.
    held = [socket.socket() for _ in range(6)]
    for sock in held:
        sock.bind(('127.0.0.1', 0)); sock.listen()
    ports = [s.getsockname()[1] for s in held]
    for n in range(3):
        config = base / f'{n}.toml'
        trial.write_private(config, f'schema_version = 4\n[server]\ndata_addr = "127.0.0.1:{ports[n*2]}"\ncontrol_addr = "127.0.0.1:{ports[n*2+1]}"\n')
        state = base / f'state-{n}'
        state.mkdir(mode=0o700)
        trial.write_private(state / 'router.json', json.dumps(trial.document()))
    children = trial.Children()
    result: dict = {'ports': ports}
    try:
        for index in range(3):
            for sock in held[index*2:index*2+2]:
                sock.close()
            argv = ['/usr/bin/sandbox-exec', '-p', trial.profile(), str(root / 'home/bin/router.real'),
                    '--config', str(base / f'{index}.toml'), '--state-dir', str(base / f'state-{index}'), 'serve']
            with open(root / f'logs/c8-lock-{index}.log', 'x') as log:
                child = children.spawn(f'lock-{index}', argv, {**env, **({'ROUTER_TEST_INSTANCE': '1'} if index == 2 else {})}, log,
                                       final_exe=root / 'home/bin/router.real')
            if index == 1:
                code = child.wait(timeout=10)
                output = trial.read_private(root / 'logs/c8-lock-1.log')
                if code == 0 or '已有一个 Core 在运行' not in output or f'pid {children.records[0]["child"].pid}' not in output or f'127.0.0.1:{ports[1]}' not in output:
                    raise trial.Unsafe('normal-second-not-refused')
                result['second_exit'] = code
                continue
            end = time.monotonic() + 15
            while True:
                if child.poll() is not None or time.monotonic() > end:
                    raise trial.Unsafe('lock-fixture-start')
                try:
                    trial.owns_listeners(child, ports[index*2:index*2+2]); break
                except subprocess.CalledProcessError:
                    time.sleep(.05)
            result['first_pid' if index == 0 else 'test_pid'] = child.pid
        result['normal_and_test_coexist'] = all(children.records[n]['child'].poll() is None for n in (0, 2))
    finally:
        for sock in held:
            sock.close()
        children.close()
    trial.ports_free(ports)
    result['cleanup'] = 'joined-groups-empty-ports-free'
    return result


def run():
    os.umask(0o077)
    trial.clean(OUTPUT)
    OUTPUT.mkdir(mode=0o700, exist_ok=True)
    trial.private(OUTPUT, True)
    output = OUTPUT / ('native-' + uuid.uuid4().hex)
    output.mkdir(mode=0o700)
    launcher_log = open(output / 'launcher.log', 'x+')
    launcher = None
    root = None
    proof = {'status': 'FAIL', 'charges': 0, 'screenshots': [], 'processes': [], 'steps': [], 'commands': [],
             'interaction': 'programmatic owned WK DOM / fixed native menu; not manual clicks'}
    def command(args):
        proof['commands'].append(args)
        return subprocess.run(args, cwd=trial.source_checkout(), capture_output=True, timeout=100)
    try:
        trial.ports_free()
        if trial.ACTIVE.exists() or trial.ACTIVE.is_symlink():
            raise trial.Unsafe('preexisting-active-run-not-owned')
        argv = [sys.executable, '-B', str(trial.HERE / 'trial.py'), 'start', '--test-acceptance=c8']
        proof['commands'].append(argv)
        # This foreground owner keeps stdin and its guardian relationship live.
        launcher = subprocess.Popen(argv, cwd=trial.source_checkout(), stdin=subprocess.PIPE, stdout=launcher_log, stderr=launcher_log)
        end = time.monotonic() + 660
        manifest = None
        seen = set()
        while time.monotonic() < end:
            launcher_log.flush(); launcher_log.seek(0)
            launch_text = launcher_log.read()
            match = re.search(r'C4 run=(\S+)', launch_text)
            if match and root is None:
                root = Path(match[1]); trial.check_run(root)
                proof['root'] = str(root)
            if root:
                log_path = root / 'logs/supervisor.log'
                text = trial.read_private(log_path) if log_path.exists() else ''
                proof['steps'] = re.findall(r'C4 step=(\w+) ok=(true|false) at_ms=(\d+)', text)
                proof['intervals'] = re.findall(r'C8 stage=(\w+) edge=(Enter|Return|Failed)', text)
                proof['menu_helper'] = re.findall(r'C8 helper=menu edge=(\w+)(?: ok=(true|false))?', text)
                proof['layout_metrics'] = re.findall(r'C4 metric=(C8\w+) value=([-\d.]+)', text)
                proof['native_geometry'] = re.findall(r'C8 geometry (.+)', text)
                if trial.ACTIVE.exists():
                    manifest, active_root = trial.active()
                    if active_root != root:
                        raise trial.Unsafe('different-active-root')
                    proof['supervisor'] = {'pid': manifest['supervisor_pid'], 'identity': manifest['supervisor_identity']}
                    proof['children'] = manifest['children']
                # Read only the explicit current trial listener after READY's
                # PID ownership contract, not default-port discovery.
                if manifest and manifest['phase'] == 'ready':
                    if not proof.get('fixture_original'):
                        directory = root / 'opencode-config'
                        for name in ('opencode.json', 'opencode.jsonc'):
                            retain_bytes(output / (name + '.original'), private_bytes(directory / name))
                        proof['fixture_original'] = True
                    try:
                        value = snapshot(root)
                        c = value['core']
                        record = process(root, c['pid'])
                        if c['pid'] not in seen:
                            seen.add(c['pid']); proof['processes'].append({**record, 'started_at': c['started_at'], 'test': c['test']})
                    except (OSError, http.client.HTTPException, subprocess.CalledProcessError):
                        pass  # Expected bounded disconnect during UI stop/restart.
                # Receipt-triggered capture precedes every later-stage failure check.
                retain_opencode(root, output, proof, text)
                if proof.get('opencode'):
                    save_proof(output, proof)
                if 'C4 step=Failed ok=false' in text or 'C4 FAILED' in launch_text:
                    raise trial.Unsafe('native-run-failed')
                if 'C4 step=ProbeComplete ok=true' in text:
                    break
            if launcher.poll() is not None:
                raise trial.Unsafe('launcher-exited-before-completion')
            time.sleep(.1)
        else:
            raise trial.Unsafe('native-run-deadline')
        if any(not any(step == name and ok == 'true' for step, ok, _ in proof['steps']) for name in EXPECTED_STEPS):
            raise trial.Unsafe('native-receipt-missing')
        # No Go/lock change in this follow-up; retain the independently completed
        # CLI proof, not an unnecessary second lock fixture during GUI acceptance.
        proof['lock_fixture'] = {'status': 'prior_PASS_not_repeated', 'evidence': 'lock-0f4dad3adfba4b10a0d549d4664cea3a'}
        if proof.get('opencode', {}).get('status') != 'VERIFIED_WRITTEN_STAGE':
            raise trial.Unsafe('independent-stage-proof-missing')
        if manifest is None:
            raise trial.Unsafe('ready-manifest-missing')
        require_external_core_survived(proof, manifest, snapshot(root)['core']['pid'])
        # Screen Recording belongs to the launching app and is never granted from here.
        missing = [shot for shot in SHOTS if not (root / 'logs' / f'c8-{shot}.png').exists()]
        proof['screenshots_not_run'] = missing
        proof['not_covered'] = list(NOT_COVERED)
        proof['status'] = 'PASS_WITHOUT_MANAGER_LIFECYCLE_WITH_UNVERIFIED_HIDDEN_START' + ('_AND_SCREENSHOTS_NOT_RUN' if missing else '')
    except BaseException as error:
        proof['failure'] = str(error) if isinstance(error, trial.Unsafe) else type(error).__name__
    finally:
        if root and root.exists():
            try:
                retain_opencode(root, output, proof, trial.read_private(root / 'logs/supervisor.log', 8 * 1024 * 1024))
            except BaseException as error:
                proof['opencode_preservation_error'] = str(error) if isinstance(error, trial.Unsafe) else type(error).__name__
            # Preserve evidence BEFORE managed stop removes the owned run.
            for name in ('supervisor.log', 'native-paths.log', 'core.log', 'c8-lock-0.log', 'c8-lock-1.log', 'c8-lock-2.log'):
                source = root / 'logs' / name
                if source.exists():
                    trial.write_private(output / name, trial.read_private(source, 8 * 1024 * 1024))
            for shot in (*SHOTS, 'Failed'):
                source = root / 'logs' / f'c8-{shot}.png'
                if not source.exists():
                    continue
                target = output / source.name
                retain_bytes(target, private_bytes(source, limit=8 * 1024 * 1024))
                proof['screenshots'].append({'path': str(target), 'sha256': digest(target.read_bytes()), 'bytes': target.stat().st_size})
            # Cleanup is not an acceptance shortcut: independently verify the
            # currently owned Core PID before sending its authenticated drain.
            try:
                value = owned_core_snapshot(root)
                c = value['core']; process(root, c['pid'])
                snapshot(root, 'POST', c)
                until = time.monotonic() + 40
                while time.monotonic() < until:
                    try:
                        subprocess.run(['/bin/ps','-p',str(c['pid'])], check=True, capture_output=True, timeout=5)
                    except subprocess.CalledProcessError:
                        break
                    time.sleep(.1)
                else:
                    raise trial.Unsafe('cleanup-core-not-reaped')
                proof['cleanup_drain'] = 'verified-owned-core-shutdown-and-reaped'
            except (ConnectionError, OSError, http.client.HTTPException):
                proof['cleanup_drain'] = 'core-already-unreachable'
            except BaseException as error:
                proof['cleanup_error'] = str(error) if isinstance(error, trial.Unsafe) else type(error).__name__
        if launcher and root:
            for _ in range(2):
                stopped = command([sys.executable,'-B',str(trial.HERE / 'trial.py'),'stop'])
                proof.setdefault('stop', []).append({'code': stopped.returncode, 'stdout': stopped.stdout.decode(), 'stderr': stopped.stderr.decode()})
        if launcher:
            if launcher.stdin:
                launcher.stdin.close()
            try:
                proof['launcher_exit'] = launcher.wait(timeout=100)
            except subprocess.TimeoutExpired:
                proof['cleanup_error'] = 'launcher-still-alive-no-force'
        launcher_log.close()
        try:
            trial.ports_free()
            if trial.ACTIVE.exists() or root and root.exists():
                raise trial.Unsafe('owned-run-retained')
            for record in proof['processes']:
                try:
                    os.killpg(record['group'], 0)
                except ProcessLookupError:
                    continue
                raise trial.Unsafe('owned-core-group-remains')
            proof['cleanup'] = 'ports-free-manifest-removed-run-removed-core-groups-empty'
        except BaseException as error:
            proof['cleanup_error'] = str(error) if isinstance(error, trial.Unsafe) else type(error).__name__
        save_proof(output, proof)
        print(json.dumps({'evidence': str(output), 'status': proof['status'], 'failure': proof.get('failure'), 'cleanup': proof.get('cleanup'), 'cleanup_error': proof.get('cleanup_error')}, indent=2))
    return 0 if proof['status'].startswith('PASS') and 'cleanup_error' not in proof else 1


if __name__ == '__main__':
    sys.exit(run())
