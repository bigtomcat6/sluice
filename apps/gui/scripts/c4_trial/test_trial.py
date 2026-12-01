"""Offline only: owned local fakes/children; never starts GUI or Core."""
import json
import os
from pathlib import Path
import socket
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import uuid
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))


class TrialTests(unittest.TestCase):
    def test_router_print_accepts_only_the_two_explicit_opencode_versions(self):
        trial = self.module()
        root = Path('/private/fixture/c3-runtime.c4_trial_' + 'a' * 32)
        prefix = ['--config', str(root / 'core/config.toml'), '--state-dir', str(root / 'core/state')]
        for version in ('1', '2'):
            tail = ['integrate', 'opencode', '--print', '--opencode-version', version]
            self.assertEqual(trial.router_args(root, prefix + tail), tail)
        for version in ('3', '2;echo unsafe', ''):
            with self.assertRaises(trial.Unsafe):
                trial.router_args(root, prefix + ['integrate', 'opencode', '--print', '--opencode-version', version])

    def test_port_preflight_refuses_unknown_listener_without_connecting_to_it(self):
        m = self.module()
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            listener.listen()
            with self.assertRaises(m.Unsafe):
                m.ports_free((listener.getsockname()[1],))
            listener.setblocking(False)
            try:
                connection, _ = listener.accept()
            except BlockingIOError:
                pass
            else:
                connection.close()
                self.fail('preflight connected to an unknown listener')

    def test_offline_build_respects_explicit_private_cache_paths_without_inheriting_provider_env(self):
        m = self.module()
        env = m.runtime_env(Path('/private/fixture/run'))
        private_cache = {'CARGO_HOME': '/private/fixture/cargo', 'CARGO_TARGET_DIR': '/private/fixture/target',
                         'GOCACHE': '/private/fixture/go-cache', 'GOMODCACHE': '/private/fixture/mod',
                         'PRIVATE_PROVIDER_KEY': 'must-not-inherit'}
        with patch.dict(os.environ, private_cache, clear=True):
            actual = m.build_environment(env, Path('/private/fixture/home'), {'cargo': '/explicit/bin/cargo'})
        self.assertEqual(actual['CARGO_HOME'], '/private/fixture/cargo')
        self.assertEqual(actual['CARGO_TARGET_DIR'], '/private/fixture/target')
        self.assertEqual(actual['GOCACHE'], '/private/fixture/go-cache')
        self.assertEqual(actual['GOMODCACHE'], '/private/fixture/mod')
        self.assertNotIn('PRIVATE_PROVIDER_KEY', actual)
        self.assertEqual(actual['CARGO_NET_OFFLINE'], 'true')

    def test_ready_supervisor_does_not_close_gui_when_external_core_is_intentionally_stopped(self):
        m = self.module()
        class Exited:
            def poll(self):
                return 0
        children = m.Children()
        children.records = [{'name': 'core', 'child': Exited()}]
        self.assertFalse(m.runtime_child_exited(children))
        for name in ('fakes', 'workload'):
            with self.subTest(mandatory=name):
                children.records = [{'name': 'core', 'child': Exited()}, {'name': name, 'child': Exited()}]
                self.assertTrue(m.runtime_child_exited(children))

    def test_ready_supervisor_reaps_original_owned_core_without_runtime_failure(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = m.create_run(lab, uuid.uuid4().hex)
            self._run_owned_core_reap(m, lab, root)

    def _run_owned_core_reap(self, m, lab, root):
        children = m.Children()
        evidence: dict = {'parent_pid': os.getpid()}
        def state(pid):
            result = subprocess.run(['/bin/ps', '-ww', '-p', str(pid), '-o', 'pid=',
                                     '-o', 'ppid=', '-o', 'stat=', '-o', 'comm='],
                                    capture_output=True, timeout=2)
            return {'code': result.returncode, 'stdout': result.stdout.decode(),
                    'stderr': result.stderr.decode()}
        try:
            m.initialize(root)
            gate = root / 'exit-now'
            code = ('import pathlib,time,sys; gate=pathlib.Path(sys.argv[1]); '
                    '\nwhile not gate.exists(): time.sleep(.01)\n'
                    'sys.exit(23)')
            child = children.spawn('core', [sys.executable, '-B', '-c', code, str(gate)],
                                   m.runtime_env(root))
            evidence.update(pid=child.pid, identity=children.records[0]['identity'],
                            running=state(child.pid))
            m.write_private(gate, 'exit')
            deadline = time.monotonic() + 3
            while True:
                before = state(child.pid)
                if 'Z' in before['stdout'].split()[2]:
                    break
                self.assertLess(time.monotonic(), deadline, before)
                time.sleep(.02)
            evidence['before_runtime_check'] = before
            # Do not poll/wait in the test: the real ready-loop helper must reap.
            for _ in range(5):
                self.assertFalse(m.runtime_child_exited(children))
                time.sleep(.02)
            evidence.update(after_runtime_check=state(child.pid), exit_status=child.returncode)
            self.assertEqual(child.returncode, 23, evidence)
            self.assertEqual(evidence['after_runtime_check']['code'], 1, evidence)
            self.assertEqual(evidence['after_runtime_check']['stdout'].strip(), '', evidence)
        finally:
            children.close(timeout=4)
            evidence['joined_exit_status'] = children.records[0]['child'].returncode if children.records else None
            evidence['after_parent_join'] = state(children.records[0]['child'].pid) if children.records else None
            m.remove_run(root, lab)
            evidence['owned_root_removed'] = not root.exists()
            print('OWNED_CORE_REAP ' + json.dumps(evidence), flush=True)

    def test_private_core_log_directory_does_not_prevent_integrate_or_restart_preflight(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = m.create_run(lab, 'f' * 32)
            m.initialize(root)
            m.write_private(root / 'home/bin/router.real', 'fake', mode=0o700)
            (root / 'core/state/logs').mkdir(mode=0o700)
            m.write_private(root / 'core/state/logs/core.log', 'fake log')
            check_run = m.check_run
            with patch.object(m, 'check_run', side_effect=lambda path: check_run(path, lab)), patch.object(os, 'execve') as execute:
                m.router(root, ['--config', str(root / 'core/config.toml'), '--state-dir', str(root / 'core/state'), 'integrate', 'opencode', '--print'])
                self.assertEqual(execute.call_count, 1)

    def test_core_created_state_trees_pass_only_when_private(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = m.create_run(lab, 'e' * 32)
            m.initialize(root)
            m.write_private(root / 'home/bin/router.real', 'fake', mode=0o700)
            state = root / 'core/state'
            (state / 'catalog').mkdir(mode=0o700)
            (state / 'privacy').mkdir(mode=0o700)
            (state / 'privacy/masking').mkdir(mode=0o700)
            m.write_private(state / 'privacy/masking/run.open', 'fake')
            args = ['--config', str(root / 'core/config.toml'), '--state-dir', str(state), 'integrate', 'opencode', '--print']
            check_run = m.check_run
            with patch.object(m, 'check_run', side_effect=lambda path: check_run(path, lab)), patch.object(os, 'execve') as execute:
                m.router(root, args)
                self.assertEqual(execute.call_count, 1)
                os.chmod(state / 'privacy/masking/run.open', 0o640)
                with self.assertRaises(m.Unsafe):
                    m.router(root, args)
                os.chmod(state / 'privacy/masking/run.open', 0o600)
                (state / 'unknown').mkdir(mode=0o700)
                with self.assertRaises(m.Unsafe):
                    m.router(root, args)
                self.assertEqual(execute.call_count, 1)

    def test_canonical_copy_builds_its_checkout_and_deployed_copy_its_record(self):
        m = self.module()
        self.assertTrue((m.source_checkout() / 'cmd/sluice/main.go').is_file())
        with tempfile.TemporaryDirectory() as td:
            here = Path(td).resolve()
            m.write_private(here / m.SOURCE_RECORD, '# marker\n/some/checkout\n')
            self.assertEqual(m.source_checkout(here), Path('/some/checkout'))

    def test_provider_removal_candidate_keeps_models_covered_and_initial_sharing(self):
        doc = self.module().document()
        links = doc['links']
        self.assertEqual([(l['id'], l['model'], l['providers'][0]) for l in links],
                         [('build', 'fake-small', 'fake-a'),
                          ('implementer', 'fake-small', 'fake-a'),
                          ('tester', 'fake-small', 'fake-b')])
        # C5 removes small from A through the provider editor; B must cover every
        # declared route model before normal business validation can allow save.
        for provider in doc['providers']:
            if provider['id'] == 'fake-a':
                provider['models'] = [m for m in provider['models'] if m['model'] != 'fake-small']
        offered = {p['id']: {m['model'] for m in p['models']} for p in doc['providers']}
        for link in links:
            for model in link['models']:
                self.assertTrue(any(model in offered[p] for p in link['providers']),
                                f"C5 removal leaves {link['id']}/{model} uncovered")

    def test_router_rechecks_earlier_leaf_after_later_leaf_validation(self):
        m = self.module()
        check_run = m.check_run
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = m.create_run(lab, 'f' * 32)
            m.initialize(root)
            m.write_private(root / 'home/bin/router.real', 'fake', mode=0o700)
            state = root / 'core/state'
            m.write_private(state / 'router.db', 'fixture, not a DB')
            names = os.listdir(state)
            first, last = names[0], names[-1]
            other = lab / 'replacement'
            m.write_private(other, 'keep')
            real_open = os.open
            replaced = False

            def replace_earlier(name, flags, *args, **kwargs):
                nonlocal replaced
                if name == last and not replaced:
                    replaced = True
                    (state / first).rename(lab / 'saved')
                    other.rename(state / first)
                return real_open(name, flags, *args, **kwargs)

            args = ['--config', str(root / 'core/config.toml'), '--state-dir', str(state), 'serve']
            with patch.object(m, 'check_run', side_effect=lambda path: check_run(path, lab)), patch.object(os, 'open', side_effect=replace_earlier), patch.object(os, 'execve') as execute:
                with self.assertRaises(m.Unsafe):
                    m.router(root, args)
                execute.assert_not_called()
            self.assertTrue(replaced)
            self.assertEqual((state / first).read_text(), 'keep')

    def test_private_read_checks_opened_metadata_not_only_lookup(self):
        m = self.module()
        for change in ('mode', 'owner'):
            with self.subTest(change=change), tempfile.TemporaryDirectory() as td:
                path = Path(td).resolve() / 'control-token'
                m.write_private(path, 'synthetic')
                real_open = os.open
                uid = os.getuid()
                owner = patch.object(os, 'getuid', return_value=uid + 1)
                changed = False

                def change_after_open(name, flags, *args, **kwargs):
                    nonlocal changed
                    fd = real_open(name, flags, *args, **kwargs)
                    if not changed and name == path.name:
                        changed = True
                        if change == 'mode':
                            os.fchmod(fd, 0o644)
                        else:
                            owner.start()  # Model wrong ownership without chown/system changes.
                    return fd

                try:
                    with patch.object(os, 'open', side_effect=change_after_open):
                        with self.assertRaises(m.Unsafe):
                            m.read_private(path)
                finally:
                    owner.stop()
                self.assertTrue(changed)

    def test_private_read_rejects_file_replaced_between_lookup_and_open(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            path = Path(td).resolve() / 'data-token'
            m.write_private(path, 'owned')
            replacement = path.with_name('unrelated')
            m.write_private(replacement, 'do-not-read')
            real_open = os.open
            swapped = False

            def replace_then_open(name, flags, *args, **kwargs):
                nonlocal swapped
                if not swapped and (name == path or name == path.name):
                    swapped = True
                    path.rename(path.with_name('saved'))
                    replacement.rename(path)
                return real_open(name, flags, *args, **kwargs)

            with patch.object(os, 'open', side_effect=replace_then_open):
                with self.assertRaises(m.Unsafe, msg='replacement must not be read'):
                    m.read_private(path)
            self.assertTrue(swapped)

    def test_router_rejects_linked_state_leaves_before_exec(self):
        m = self.module()
        check_run = m.check_run
        for leaf in ('data-token', 'control-token', 'router.json', 'router.db',
                     'router.db-wal', 'router.db-shm', 'router.db-journal'):
            for link in ('symlink', 'hardlink'):
                with self.subTest(leaf=leaf, link=link), tempfile.TemporaryDirectory() as td:
                    lab = Path(td).resolve()
                    root = m.create_run(lab, 'f' * 32)
                    m.initialize(root)
                    m.write_private(root / 'home/bin/router.real', 'fake', mode=0o700)
                    target = lab / 'unrelated'
                    m.write_private(target, 'keep')
                    entry = root / 'core/state' / leaf
                    entry.unlink(missing_ok=True)
                    (entry.symlink_to if link == 'symlink' else lambda p: os.link(p, entry))(target)
                    args = ['--config', str(root / 'core/config.toml'), '--state-dir', str(root / 'core/state'), 'serve']
                    with patch.object(m, 'check_run', side_effect=lambda path: check_run(path, lab)), patch.object(m.os, 'execve') as execute:
                        with self.assertRaises(m.Unsafe):
                            m.router(root, args)
                        execute.assert_not_called()
                    self.assertEqual(target.read_text(), 'keep')

    def test_router_rejects_database_and_sidecar_replaced_during_open(self):
        m = self.module()
        check_run = m.check_run
        for leaf in ('router.db', 'router.db-wal', 'router.db-shm', 'router.db-journal'):
            with self.subTest(leaf=leaf), tempfile.TemporaryDirectory() as td:
                lab = Path(td).resolve()
                root = m.create_run(lab, 'f' * 32)
                m.initialize(root)
                m.write_private(root / 'home/bin/router.real', 'fake', mode=0o700)
                entry = root / 'core/state' / leaf
                m.write_private(entry, 'owned')
                other = lab / 'replacement'
                m.write_private(other, 'keep')
                real_open = os.open
                swapped = False

                def replace_then_open(name, flags, *args, **kwargs):
                    nonlocal swapped
                    if not swapped and (name == entry or name == leaf):
                        swapped = True
                        entry.rename(entry.with_name('saved'))
                        other.rename(entry)
                    return real_open(name, flags, *args, **kwargs)

                args = ['--config', str(root / 'core/config.toml'), '--state-dir', str(root / 'core/state'), 'serve']
                with patch.object(m, 'check_run', side_effect=lambda path: check_run(path, lab)), patch.object(os, 'open', side_effect=replace_then_open), patch.object(os, 'execve') as execute:
                    with self.assertRaises(m.Unsafe):
                        m.router(root, args)
                    execute.assert_not_called()
                self.assertTrue(swapped)
                self.assertEqual(entry.read_text(), 'keep')

    def test_cleanup_never_recurses_into_replacement_after_validation(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = m.create_run(lab, 'e' * 32)
            other = lab / 'unrelated'
            other.mkdir(mode=0o700)
            for directory in (root, other):
                m.write_private(directory / 'payload', 'keep' if directory == other else 'owned')
            m.write_private(other / '.c4-owner', 'e' * 32)
            original = root.stat()
            saved = lab / 'renamed-owned'
            scandir = os.scandir
            swapped = False

            def rename_after_validation(path):
                nonlocal swapped
                entries = scandir(path)
                if not swapped and ((not isinstance(path, int) and Path(path) == root)
                                    or isinstance(path, int) and os.fstat(path).st_ino == original.st_ino):
                    swapped = True
                    root.rename(saved)
                    other.rename(root)
                return entries

            with patch.object(os, 'scandir', side_effect=rename_after_validation):
                try:
                    m.remove_run(root, lab, original.st_ino)
                except m.Unsafe:
                    pass
            self.assertTrue(swapped, 'deterministic rename callback must run')
            self.assertTrue((root / 'payload').exists(), 'unrelated replacement was cleaned')
            self.assertEqual((root / 'payload').read_text(), 'keep')

    def module(self):
        self.assertTrue((HERE / "trial.py").is_file(), "canonical trial tooling missing")
        import trial
        return trial

    def test_profile_is_fail_closed_and_wrapper_has_fixed_paths(self):
        m = self.module()
        profile = m.profile((18921, 18922))
        self.assertIn('(deny network-outbound)', profile)
        self.assertIn('(remote tcp4 "localhost:18921")', profile)
        self.assertNotIn('"*:"', profile)
        root = Path('/lab/c3-runtime.c4_trial_' + 'a' * 32)
        args = ['--config', str(root / 'core/config.toml'), '--state-dir', str(root / 'core/state'), 'serve']
        self.assertEqual(m.router_args(root, args), ['serve'])
        for bad in [args + ['--config', '/real'], ['serve'], args[:-1] + ['doctor', '--live'],
                    ['--config', '/real', *args[2:]], args[:-1] + ['use', 'fake-b']]:
            with self.assertRaises(m.Unsafe):
                m.router_args(root, bad)
        env = m.runtime_env(root)
        self.assertNotIn('HTTP_PROXY', env)
        self.assertNotIn('OPENAI_API_KEY', env)
        self.assertEqual(env['HOME'], str(root / 'home'))

    def test_manifest_rejects_symlink_substitution_and_wrong_nonce(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = m.create_run(lab, 'a' * 32)
            m.initialize(root)
            m.check_run(root, lab)
            with self.assertRaises(m.Unsafe):
                m.check_run(root, lab, 'b' * 32)
            (root / 'home').rename(root / 'oldhome')
            (root / 'home').symlink_to(root / 'oldhome')
            with self.assertRaises(m.Unsafe):
                m.check_run(root, lab)
            (root / 'home').unlink()
            (root / 'oldhome').rename(root / 'home')
            outsider = lab / 'untouched'
            outsider.write_text('keep')
            (root / 'escape').symlink_to(outsider)
            with self.assertRaises(m.Unsafe):
                m.remove_run(root, lab)
            self.assertEqual(outsider.read_text(), 'keep')

    def test_exclusive_start_and_unknown_listener_never_spawn(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lock = Path(td).resolve() / 'lock'
            with m.exclusive(lock):
                with self.assertRaises(m.Unsafe):
                    with m.exclusive(lock):
                        self.fail('second start acquired lock')
            with socket.socket() as listener:
                listener.bind(('127.0.0.1', 0))
                listener.listen()
                with self.assertRaises(m.Unsafe):
                    m.ports_free((listener.getsockname()[1],))

    def test_real_children_terminate_join_and_stale_identity_never_signalled(self):
        m = self.module()
        children = m.Children()
        child = children.spawn('offline-child', [sys.executable, '-c', 'import time; time.sleep(60)'], os.environ.copy())
        saved = children.records[0]['identity']
        children.records[0]['identity'] = 'substituted'
        with self.assertRaises(m.Unsafe):
            children.close(timeout=0.1)
        self.assertIsNone(child.poll())
        children.records[0]['identity'] = saved
        children.close(timeout=3)
        self.assertIsNotNone(child.returncode)
        children.close(timeout=0.1)

    def test_wait_does_not_treat_completed_builds_as_runtime_failure(self):
        m = self.module()
        children = m.Children()
        child = children.spawn('build-core', [sys.executable, '-c', 'pass'], os.environ.copy())
        child.wait(timeout=3)
        states = iter([False, True])
        m.wait_for(lambda: next(states), children, lambda: False, 1, 'next-step')

    def test_wrapper_exec_final_identity_and_group_are_joined(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            exe = Path(td).resolve() / 'child.real'
            shutil.copyfile('/bin/sleep', exe)
            exe.chmod(0o700)
            children = m.Children()
            child = children.spawn('offline-exec', [sys.executable, '-c',
                f'import os; os.execv({str(exe)!r}, [{str(exe)!r}, "60"])'],
                os.environ.copy(), final_exe=exe)
            children.close(timeout=4)
            self.assertIsNotNone(child.returncode)
            with self.assertRaises(ProcessLookupError):
                os.killpg(child.pid, 0)

    def test_unknown_lock_file_is_never_modified(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lock = Path(td).resolve() / 'lock'
            lock.write_text('')
            lock.chmod(0o600)
            with self.assertRaises(m.Unsafe):
                with m.exclusive(lock):
                    self.fail('unknown lock accepted')
            self.assertEqual(lock.read_text(), '')

    def test_owned_fake_readiness_requires_exact_listener_pid_and_join(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            port_file = Path(td).resolve() / 'port'
            children = m.Children()
            code = ('import fake_upstream,pathlib; s=fake_upstream.server(0); '
                    f'pathlib.Path({str(port_file)!r}).write_text(str(s.server_port)); s.serve_forever()')
            try:
                child = children.spawn('fakes', [sys.executable, '-B', '-c', code], os.environ.copy(), cwd=HERE)
                m.wait_for(port_file.exists, children, lambda: False, 3, 'offline-fake')
                port = int(port_file.read_text())
                self.assertTrue(m.healthy(port))
                m.owns_listeners(child, (port,))
                with self.assertRaises(m.Unsafe):
                    m.owns_listeners(child, (port + 1,))
            finally:
                children.close(timeout=4)
            self.assertFalse(m.listening(port))

    def test_guardian_inherits_lock_without_duplicate_start_window(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lock = Path(td).resolve() / 'lock'
            code = ('import trial,sys; from pathlib import Path; trial.LOCK=Path(sys.argv[1]); '
                    'ctx=trial.inherited_lock(int(sys.argv[2])); ctx.__enter__(); '
                    'print("ready",flush=True); sys.stdin.read(); ctx.__exit__(None,None,None)')
            with m.exclusive(lock) as fd:
                child = subprocess.Popen([sys.executable, '-B', '-c', code, str(lock), str(fd)],
                                         pass_fds=(fd,), cwd=HERE, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
                assert child.stdout is not None
                self.assertEqual(child.stdout.readline(), b'ready\n')
            try:
                with self.assertRaises(m.Unsafe):
                    with m.exclusive(lock):
                        self.fail('guardian lost exclusive lock')
            finally:
                assert child.stdin is not None
                child.stdin.close()
                self.assertEqual(child.wait(timeout=4), 0)
                child.stdout.close()
            with m.exclusive(lock):
                pass

    def test_stop_waits_for_guardian_lock_release_before_claiming_stopped(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            old = m.LAB, m.ACTIVE, m.LOCK
            m.LAB, m.ACTIVE, m.LOCK = lab, lab / 'active', lab / 'lock'
            errors = []
            done = threading.Event()
            def stop():
                try:
                    m.stop_trial()
                except Exception as error:
                    errors.append(error)
                finally:
                    done.set()
            try:
                with m.exclusive(m.LOCK):
                    thread = threading.Thread(target=stop)
                    thread.start()
                    self.assertFalse(done.wait(.2), 'stop must wait for actual guardian completion')
                thread.join(timeout=3)
                self.assertTrue(done.is_set())
                self.assertEqual(errors, [])
            finally:
                m.LAB, m.ACTIVE, m.LOCK = old

    def test_failure_evidence_stop_is_explicit_and_repeated_stop_is_safe(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = m.create_run(lab, 'd' * 32)
            m.initialize(root)
            old = m.LAB, m.ACTIVE, m.LOCK
            m.LAB, m.ACTIVE, m.LOCK = lab, lab / 'active', lab / 'lock'
            try:
                value = m.manifest(root, m.Children(), 'failed-stopped', lab=lab)
                m.write_private(m.ACTIVE, json.dumps(value))
                with self.assertRaises(m.Unsafe):
                    m.start_trial()
                bad = dict(value, root=str(lab / 'untouched'))
                m.write_private(m.ACTIVE, json.dumps(bad), replace=True)
                with self.assertRaises(m.Unsafe):
                    m.stop_trial()
                self.assertTrue(root.exists())
                m.write_private(m.ACTIVE, json.dumps(value), replace=True)
                m.stop_trial()
                self.assertFalse(root.exists())
                m.stop_trial()
            finally:
                m.LAB, m.ACTIVE, m.LOCK = old

    def test_guardian_cleans_children_when_foreground_parent_disappears(self):
        m = self.module()
        # This harness exposes only the real lifecycle helper, no Core/GUI route.
        with tempfile.TemporaryDirectory() as td:
            record = Path(td).resolve() / 'pid'
            code = ('import trial,sys; trial.offline_guardian(sys.argv[1])')
            guardian = subprocess.Popen([sys.executable, '-c', code, str(record)],
                                        cwd=HERE, stdin=subprocess.PIPE)
            try:
                deadline = time.monotonic() + 5
                while not record.exists() and time.monotonic() < deadline:
                    time.sleep(.02)
                pid = int(record.read_text())
                assert guardian.stdin is not None
                guardian.stdin.close()
                self.assertEqual(guardian.wait(timeout=8), 0)
                with self.assertRaises(ProcessLookupError):
                    os.kill(pid, 0)
            finally:
                if guardian.poll() is None:
                    guardian.terminate()
                    guardian.wait(timeout=8)

    def test_fake_sse_usage_cache_and_deadline_compensated_speed(self):
        m = self.module()
        import fake_upstream as fake
        import http.client
        server = fake.server(0)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            def request(model='fake-small', key='synthetic-a'):
                conn = http.client.HTTPConnection('127.0.0.1', server.server_port, timeout=4)
                body = json.dumps({'model': model, 'stream': True, 'messages': [{'role': 'user', 'content': 'synthetic prefix'}]})
                start = time.monotonic()
                conn.request('POST', '/v1/chat/completions', body, {'Content-Type': 'application/json', 'Authorization': 'Bearer ' + key})
                response = conn.getresponse()
                self.assertEqual(response.status, 200)
                chunks = [json.loads(line[6:]) for line in response.read().decode().splitlines()
                          if line.startswith('data: {')]
                conn.close()
                return chunks, time.monotonic() - start
            first, elapsed = request()
            # Any 1Hz phase needs at least two full intervals of actual inflight SSE.
            self.assertGreaterEqual(elapsed, 2.9, 'fixture cannot reliably span two snapshots')
            self.assertLess(elapsed, 4, 'keep existing request/readiness deadlines')
            self.assertEqual(sum(bool(c['choices'] and c['choices'][0]['delta'].get('content')) for c in first), 60)
            usage = first[-1]['usage']
            self.assertEqual(usage['prompt_tokens'], 1000)
            self.assertEqual(usage['completion_tokens'], 60)
            self.assertEqual(usage['total_tokens'], 1060)
            self.assertEqual(usage['prompt_tokens_details']['cached_tokens'], 0)
            self.assertLess(abs(60 / elapsed - 20), 1)
            warm, _ = request()
            self.assertEqual(warm[-1]['usage']['prompt_tokens_details']['cached_tokens'], 800)
            cold, _ = request('big-upstream')
            self.assertEqual(cold[-1]['usage']['prompt_tokens_details']['cached_tokens'], 0)
            provider_cold, _ = request(key='synthetic-b')
            self.assertEqual(provider_cold[-1]['usage']['prompt_tokens_details']['cached_tokens'], 0)
            self.assertEqual(fake.cached_tokens({}, 'prefix', 'model', 1), 0)
            cache = {('prefix', 'model'): 1}
            self.assertEqual(fake.cached_tokens(cache, 'prefix', 'model', 12), 0)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

    def test_eight_stable_sessions_valid_tool_history_and_cohorts(self):
        self.module()
        import workload
        sessions = workload.sessions('a' * 32)
        self.assertEqual(len(sessions), 8)
        self.assertEqual([s['link'] for s in sessions].count('build'), 4)
        self.assertEqual([s['link'] for s in sessions].count('implementer'), 2)
        self.assertEqual([s['link'] for s in sessions].count('tester'), 2)
        self.assertEqual(len({s['header'] for s in sessions}), 8)
        self.assertTrue(any(s['cohort'] == 'idle' and s['delay'] == 15 for s in sessions))
        self.assertTrue(any(s['cohort'] == 'continual' for s in sessions))
        for s in sessions:
            messages = workload.messages(s, True)
            self.assertEqual(messages[-1]['role'], 'tool')
            self.assertEqual(messages[-2]['tool_calls'][0]['id'], messages[-1]['tool_call_id'])
            self.assertEqual(workload.messages(s, False)[-1]['role'], 'user')
            headers = workload.request_headers(s, 'synthetic-token')
            self.assertEqual(headers['Authorization'], 'Bearer synthetic-token')
        continual = next(s for s in sessions if s['cohort'] == 'continual')
        self.assertTrue(workload.continuation(continual, 17))
        self.assertFalse(workload.continuation(continual, 18))
        # 3s streaming + 2s idle must still start a new turn within ~90s, not 150s.
        self.assertEqual(next(i for i in range(1, 40) if not workload.continuation(continual, i)) * 5, 90)

    def test_workload_fixed_path_selects_each_link_by_model(self):
        import http.client
        from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
        import workload
        observed = []
        stop = threading.Event()

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                pass

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                observed.append((self.path, body['model']))
                self.send_response(200)
                self.send_header('Content-Length', '0')
                self.end_headers()
                stop.set()

        server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        connection = http.client.HTTPConnection

        def local_connection(host, port, **kwargs):
            self.assertEqual((host, port), ('127.0.0.1', 18917))
            return connection('127.0.0.1', server.server_port, **kwargs)

        try:
            with patch.object(workload.http.client, 'HTTPConnection', local_connection):
                for link in ('build', 'implementer', 'tester'):
                    stop.clear()
                    session = next(s for s in workload.sessions('a' * 32) if s['link'] == link)
                    workload.run_session(session, stop, threading.Event(), 'synthetic-token')
            self.assertEqual(observed, [('/v1/chat/completions', 'build'), ('/v1/chat/completions', 'implementer'), ('/v1/chat/completions', 'tester')])
        finally:
            stop.set()
            server.shutdown()
            server.server_close()
            thread.join()

    def test_deployment_rejects_unknown_files_without_partial_overwrite(self):
        self.module()
        import deploy
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            deploy.deploy(lab)
            fake = lab / 'c4-trial-tools/fake_upstream.py'
            self.assertEqual(fake.read_bytes(), (HERE / 'fake_upstream.py').read_bytes())
            fake.write_text('user-owned unknown file')
            with self.assertRaises(Exception):
                deploy.deploy(lab)
            self.assertEqual(fake.read_text(), 'user-owned unknown file')

    def test_deployment_refuses_active_manifest_run_or_held_lock(self):
        m = self.module()
        import deploy
        for blocked in ('manifest', 'run', 'lock'):
            with self.subTest(blocked=blocked), tempfile.TemporaryDirectory() as td:
                lab = Path(td).resolve()
                if blocked == 'manifest':
                    m.write_private(lab / '.c4-trial-active.json', 'fixture')
                if blocked == 'run':
                    m.create_run(lab, 'a' * 32)
                if blocked == 'lock':
                    with m.exclusive(lab / '.c4-trial.lock'):
                        with self.assertRaises(m.Unsafe):
                            deploy.deploy(lab)
                else:
                    with self.assertRaises(m.Unsafe):
                        deploy.deploy(lab)
                self.assertFalse((lab / 'c4-trial-tools').exists())

    @unittest.skipUnless(sys.platform == 'darwin', 'macOS kernel egress enforcement')
    def test_actual_sandbox_allows_owned_fake_and_denies_other_loopback(self):
        m = self.module()
        # Denial targets are owned local sockets, not remote providers.
        with socket.socket() as good, socket.socket() as bad:
            good.bind(('127.0.0.1', 0)); good.listen()
            bad.bind(('127.0.0.1', 0)); bad.listen()
            ports = [good.getsockname()[1], bad.getsockname()[1]]
            code = ('import socket,errno; '
                    f'good=socket.socket(); good.connect(("127.0.0.1",{ports[0]})); good.close(); '
                    f'bad=socket.socket(); assert bad.connect_ex(("127.0.0.1",{ports[1]}))==errno.EPERM; '
                    f'alias=socket.socket(); assert alias.connect_ex(("127.0.0.2",{ports[0]}))==errno.EPERM; '
                    f'v6=socket.socket(socket.AF_INET6); assert v6.connect_ex(("::1",{ports[0]}))==errno.EPERM')
            result = subprocess.run(['/usr/bin/sandbox-exec', '-p', m.profile((ports[0],)), sys.executable, '-c', code], capture_output=True, timeout=10)
            self.assertEqual(result.returncode, 0, result.stderr.decode())


if __name__ == '__main__':
    unittest.main()
