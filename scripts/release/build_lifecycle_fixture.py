#!/usr/bin/env python3
"""Build the private A/B inputs NATIVE_UPGRADE.md describes. Debug fixtures only.

Compiles the selected checkout twice with distinct versions and a closed synthetic
seed. Nothing here is signed, installed or usable as a formal compatibility pair.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

REPO = Path(__file__).resolve().parents[2]
GUI = REPO/'apps/gui'
# Go stamps vcs.modified only for a dirty tree, and the fixture reader requires it.
DIRTY_MARKER = REPO/'.lifecycle-fixture-build'
IDENTIFIER = 'local.sluice.gui.lifecycle-fixture'
CONFIG = ('schema_version = 4\n[server]\ndata_addr = "@DATA_ENDPOINT@"\n'
          'control_addr = "@CONTROL_ENDPOINT@"\n')
SESSION = 'a'*64
REQUEST = 'b'*32


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def encoded(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':'), ensure_ascii=False).encode()+b'\n'


def write_private(path, raw, mode=0o600):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    path.write_bytes(raw)
    path.chmod(mode)


def source_manifest():
    names = subprocess.run(['git', 'ls-files', '-co', '--exclude-standard', '-z'], cwd=REPO,
                           check=True, capture_output=True).stdout.decode().split('\0')
    files = {}
    for name in sorted(filter(None, names)):
        path = REPO/name
        if path.is_file() and not path.is_symlink() and path != DIRTY_MARKER:
            files[name] = digest(path.read_bytes())
    return encoded({'schema_version': 1, 'kind': 'lifecycle_fixture_source', 'files': files})


def go_build(output, tags, flags):
    env = dict(os.environ, CGO_ENABLED='1')
    subprocess.run(['go', 'run', './scripts/build-ffi', '--target', 'darwin/arm64'],
                   cwd=REPO, env=env, check=True)
    command = ['go', 'build', '-buildvcs=true', '-ldflags', flags, '-o', str(output)]
    if tags:
        command += ['-tags', tags]
    subprocess.run([*command, './cmd/sluice'], cwd=REPO, env=env, check=True)


def build_core(output, version, commit, source):
    go_build(output, 'lifecyclefixture',
             f'-X sluice/internal/app.Version={version} '
             f'-X sluice/internal/app.Commit={commit} '
             f'-X sluice/internal/coreruntime.fixtureSourceSHA256={source}')


def build_gui(output, version, commit, source, target_dir):
    # Same merge the ordinary build uses: only the fixture context differs.
    config = {'identifier': IDENTIFIER, 'build': {'devUrl': None, 'beforeBuildCommand': 'bun run build'},
              'app': {'windows': [{'label': 'main', 'create': False}]}}
    # Debug assertions stay on; without optimization the GUI's own SHA-256 of the
    # Core binary cannot fit inside the product's 3 s proof deadline.
    env = dict(os.environ, ROUTER_VERSION=version, ROUTER_COMMIT=commit,
               GUI_SOURCE_TREE_SHA256=source, CARGO_TARGET_DIR=str(target_dir),
               CARGO_PROFILE_DEV_OPT_LEVEL='2')
    subprocess.run(['bun', 'run', 'tauri', 'build', '--debug', '--no-bundle', '--config', json.dumps(config)],
                   cwd=GUI, env=env, check=True)
    shutil.copyfile(target_dir/'debug/sluice-gui', output)
    output.chmod(0o755)


def free_port():
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        return listener.getsockname()[1]


def synthetic_document():
    key = 'LIFECYCLE_SYNTHETIC_NOT_A_SECRET_'+'a'*40
    return {'version': 1, 'models': [{'id': 'fake-small', 'context_limit': 50000, 'output_limit': 2048}],
            'providers': [{'id': 'fake-a', 'name': 'Fake A (fixture only)', 'preset': None,
                           'base_url': 'http://127.0.0.1:9/v1', 'auth': {'type': 'api', 'key': key},
                           'cache_ttl_seconds': 300, 'models': [{'model': 'fake-small'}]}],
            'links': [{'id': 'build', 'models': ['fake-small'], 'model': 'fake-small', 'providers': ['fake-a']}],
            'retired': {'providers': []}}


def wait_snapshot(port, token, process):
    request = urllib.request.Request(f'http://127.0.0.1:{port}/api/v3/snapshot',
                                     headers={'Authorization': 'Bearer '+token})
    end = time.monotonic()+20
    while time.monotonic() < end:
        if process.poll() is not None:
            raise SystemExit(f'seed Core exited early: {process.returncode}')
        try:
            with urllib.request.urlopen(request, timeout=2) as response:
                return json.load(response)
        except (OSError, urllib.error.URLError):
            time.sleep(.1)
    raise SystemExit('seed Core did not answer')


def insert_rows(database, revision):
    """Closed synthetic history: one finished request and its session binding."""
    now = int(time.time()*1000)
    db = sqlite3.connect(database)
    try:
        db.execute("""INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,model_id,
            upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,finished_at_ms,
            duration_ms,status,upstream_status,downstream_commit_state)
            VALUES(?,?,'build','fake-a','fake-small','fake-small',?,'new_turn','new_session',1,?,?,10,'completed',200,'yes')""",
                   (REQUEST, SESSION, revision, now-10, now))
        db.execute("""INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,
            last_activity_at_ms,model_id,head_request_id) VALUES(?,'build','fake-a',?,?,'fake-small',?)""",
                   (SESSION, now-10, now, REQUEST))
        db.commit()
    finally:
        db.close()


def checkpoint(database):
    """The admitted seed is one closed file with no WAL sidecars."""
    db = sqlite3.connect(database)
    try:
        db.execute('PRAGMA wal_checkpoint(TRUNCATE)')
        db.execute('PRAGMA journal_mode=DELETE')
    finally:
        db.close()


def build_seed(seed):
    """Let a real production Core of this source migrate the DB, then add rows."""
    with tempfile.TemporaryDirectory(prefix='mrl-seed-') as temporary:
        work = Path(os.path.realpath(temporary))
        work.chmod(0o700)
        state = work/'state'
        data_token = secrets.token_urlsafe(32)
        control_token = secrets.token_urlsafe(32)
        write_private(state/'router.json', encoded(synthetic_document()))
        write_private(state/'data-token', data_token.encode())
        write_private(state/'control-token', control_token.encode())
        write_private(state/'session-hmac-key', secrets.token_bytes(32))
        data_port, control_port = free_port(), free_port()
        write_private(work/'config.toml', CONFIG.replace('@DATA_ENDPOINT@', f'127.0.0.1:{data_port}')
                      .replace('@CONTROL_ENDPOINT@', f'127.0.0.1:{control_port}').encode())
        router = work/'router'
        go_build(router, '', '-X sluice/internal/app.Version=0.1.0-seed')
        env = {'HOME': str(work), 'TMPDIR': str(work), 'PATH': '/usr/bin:/bin'}

        def snapshot():
            process = subprocess.Popen([str(router), '--config', str(work/'config.toml'), '--state-dir', str(state), 'serve'],
                                       cwd=work, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                       stderr=subprocess.DEVNULL, start_new_session=True)
            try:
                return wait_snapshot(control_port, control_token, process)
            finally:
                process.send_signal(signal.SIGTERM)
                process.wait(timeout=15)
        insert_rows(state/'router.db', snapshot()['config_revision'])
        seeded = snapshot()
        if not seeded.get('sessions') or not seeded.get('recent_requests'):
            raise SystemExit('seed rows are not projected by the snapshot')
        checkpoint(state/'router.db')
        write_private(seed/'config.toml', CONFIG.encode())
        # The seed Core protects the plaintext fixture document on its first
        # run, so the admitted seed is always the protected spelling plus its
        # master key.
        for name in ('router.json', 'data-token', 'control-token', 'session-hmac-key',
                     'credential-key', 'router.db'):
            write_private(seed/'state'/name, (state/name).read_bytes())


def assemble(app, gui, router, source, seed_hash):
    (app/'Contents/MacOS').mkdir(mode=0o700, parents=True)
    (app/'Contents/Resources').mkdir(mode=0o700)
    shutil.copyfile(gui, app/'Contents/MacOS/sluice-gui')
    shutil.copyfile(router, app/'Contents/MacOS/sluice')
    for name in ('sluice-gui', 'sluice'):
        (app/'Contents/MacOS'/name).chmod(0o700)
    write_private(app/'Contents/Resources/native-upgrade-source.json', source)
    write_private(app/'Contents/Resources/native-upgrade-input.json', encoded({
        'schema_version': 1, 'kind': 'native_upgrade_fixture_input', 'test': True,
        'source_sha256': digest(source), 'seed_sha256': seed_hash}))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('output', type=Path, help='new private directory for Fixture A.app and Fixture B.app')
    parser.add_argument('--target-dir', type=Path, help='CARGO_TARGET_DIR, reused between fixture builds')
    arguments = parser.parse_args()
    output = arguments.output.resolve()
    if output.exists():
        raise SystemExit('output must not exist')
    output.mkdir(mode=0o700, parents=True)
    target_dir = (arguments.target_dir or output/'target').resolve()
    DIRTY_MARKER.write_bytes(b'')
    try:
        commit = subprocess.run(['git', 'rev-parse', 'HEAD'], cwd=REPO, check=True, capture_output=True,
                                text=True).stdout.strip()
        source = source_manifest()
        source_hash = digest(source)
        seed = output/'seed'
        build_seed(seed)
        seed_files = sorted(str(path.relative_to(seed)) for path in seed.rglob('*') if path.is_file())
        seed_hash = digest(encoded({name: digest((seed/name).read_bytes()) for name in seed_files}))
        for label in ('A', 'B'):
            version = '0.1.0-fixture.'+label.lower()
            router, gui = output/f'router-{label}', output/f'gui-{label}'
            build_core(router, version, commit, source_hash)
            build_gui(gui, version, commit, source_hash, target_dir)
            app = output/f'Fixture {label}.app'
            assemble(app, gui, router, source, seed_hash)
            if label == 'A':
                shutil.copytree(seed, app/'Contents/Resources/native-upgrade-seed')
    finally:
        DIRTY_MARKER.unlink(missing_ok=True)
    print(output)


if __name__ == '__main__':
    sys.exit(main())
