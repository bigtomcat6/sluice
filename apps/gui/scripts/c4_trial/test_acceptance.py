"""Offline acceptance gates only; never launches a trial, GUI or Core."""
import os
import ast
import json
from pathlib import Path
import threading
import tempfile
import unittest
from unittest.mock import patch
import trial
import workload


class AcceptanceTests(unittest.TestCase):
    def test_c8_fixture_is_exclusive_private_and_retains_other_provider_agent_bytes(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            trial.c8_fixture(root)
            target = root / 'opencode-config/opencode.json'
            raw = target.read_bytes()
            self.assertEqual(json.loads(raw)['agent'], {'fixture-agent': {'model': 'fixture-cloud/offline'}})
            self.assertEqual(set(json.loads(raw)['provider']), {'fixture-cloud'})
            self.assertEqual(target.stat().st_mode & 0o777, 0o600)
            self.assertEqual((root / 'opencode-config/opencode.jsonc').stat().st_mode & 0o777, 0o600)
            with self.assertRaises(FileExistsError):
                trial.c8_fixture(root)
            self.assertEqual(target.read_bytes(), raw)

    def test_c8_opt_in_is_gui_only_with_private_autostart_and_opencode(self):
        self.assertEqual(trial.acceptance_mode(['start', '--test-acceptance=c8']), 'c8')
        base = trial.runtime_env(Path('/private/owned'))
        self.assertEqual(trial.acceptance_env(base, 'c8', 'gui')['GUI_C4_ACCEPTANCE'], 'c8')
        self.assertNotIn('GUI_C4_ACCEPTANCE', trial.acceptance_env(base, 'c8', 'workload'))
        self.assertEqual(base['MODELROUTER_AUTOSTART_TEST'], '1')
        self.assertEqual(base['MODELROUTER_OPENCODE_CONFIG_DIR'], '/private/owned/opencode-config')

    def test_workload_requests_enough_output_for_three_second_fixture(self):
        stop, ready = threading.Event(), threading.Event()
        bodies = []
        class Response:
            status = 200
            def read(self, _):
                stop.set()
                return b''
        class Connection:
            def __init__(self, host, port, timeout):
                pass
            def request(self, method, path, body, headers):
                bodies.append(json.loads(body))
            def getresponse(self):
                return Response()
            def close(self):
                pass
        with patch.object(workload.http.client, 'HTTPConnection', Connection):
            workload.run_session(workload.sessions('a' * 32)[0], stop, ready, 'synthetic')
        self.assertTrue(ready.is_set())
        self.assertEqual(len(bodies), 1)
        self.assertGreaterEqual(bodies[0]['max_tokens'], 60)
        self.assertEqual(bodies[0]['stream_options'], {'include_usage': True})

    def test_trial_build_disables_automatic_webviews_without_changing_normal_config(self):
        tree = ast.parse(Path(trial.__file__).read_text())
        override = next(node.value for node in ast.walk(tree) if isinstance(node, ast.Assign)
                        and any(isinstance(target, ast.Name) and target.id == 'override'
                                for target in node.targets))
        config = eval(compile(ast.Expression(override), '<trial-config>', 'eval'),
                      {'IDENTIFIER': trial.IDENTIFIER})
        self.assertEqual(len(config['app']['windows']), 1)
        self.assertIs(config['app']['windows'][0].get('create'), False,
                      'Tauri creates configured WebViews before setup unless create:false')
        normal = json.loads((Path(__file__).parents[2] / 'src-tauri/tauri.conf.json').read_text())
        self.assertTrue(normal['app']['windows'][0].get('create', True))

    def test_native_trial_window_is_built_only_after_validation_and_managed_state(self):
        main = (Path(__file__).parents[2] / 'src-tauri/src/main.rs').read_text()
        build = 'tauri::WebviewWindowBuilder::from_config'
        self.assertIn(build, main, 'trial needs explicit deferred WebView construction')
        for before in ['c4_trial::prepare(', 'c4_probe::prepare(', 'c3_probe::prepare(',
                       'settings.get()', 'app.manage(settings)', 'app.manage(control)', 'app.manage(core.clone())',
                       'tray::setup(app.handle())', 'core::monitor(']:
            self.assertLess(main.index(before), main.index(build), before)
        self.assertIn('c4_probe::inject(&window)', main)
        config_check = main.index('c4_trial::window_config(context.config())')
        self.assertLess(main.index('tauri::generate_context!();'), config_check)
        self.assertLess(config_check, main.index('.build(context)'))

    def test_opt_in_is_closed_and_never_inherited_by_manual_runtime(self):
        with patch.dict(os.environ, {'GUI_C4_ACCEPTANCE': 'workflow', 'OPENAI_API_KEY': 'not-inherited'}):
            self.assertEqual(trial.acceptance_mode(['start']), None)
            self.assertEqual(trial.acceptance_mode(['start', '--test-acceptance=workflow']), 'workflow')
            self.assertEqual(trial.acceptance_mode(['start', '--test-acceptance=stress']), 'stress')
            self.assertEqual(trial.acceptance_mode(['start', '--test-acceptance=c5']), 'c5')
            for args in [['start', '--test-acceptance=exec'], ['stop', '--test-acceptance=workflow']]:
                with self.assertRaises(trial.Unsafe):
                    trial.acceptance_mode(args)
            self.assertNotIn('GUI_C4_ACCEPTANCE', trial.runtime_env(Path('/private/test')))

    def test_c5_closed_env_pass_is_gui_only_and_manual_never_inherits(self):
        base = trial.runtime_env(Path('/private/test'))
        for mode in (None, 'workflow', 'stress', 'c5'):
            gui = trial.acceptance_env(base, mode, 'gui')
            workload_env = trial.acceptance_env(base, mode, 'workload')
            self.assertEqual(gui.get('GUI_C4_ACCEPTANCE'), mode)
            self.assertEqual(workload_env.get('GUI_C4_ACCEPTANCE'), 'workflow' if mode == 'workflow' else None)
            self.assertNotIn('GUI_C4_ACCEPTANCE', base)
        for mode, target in [('exec', 'gui'), ('c5 ', 'gui'), ('c5', 'core')]:
            with self.assertRaises(trial.Unsafe):
                trial.acceptance_env(base, mode, target)

    def test_test_gate_pauses_other_cohorts_and_forces_only_existing_idle_continuation(self):
        gate = workload.AcceptanceGate()
        idle = workload.sessions('a' * 32)[3]
        other = workload.sessions('a' * 32)[0]
        gate.command('pause')
        self.assertEqual(gate.status(), 'paused')
        self.assertIsNone(gate.take(other, 100))
        gate.command('prime')
        self.assertEqual(gate.take(idle, 100), True)
        self.assertIsNone(gate.take(idle, 100))
        gate.finish(True, 101)
        self.assertEqual(gate.status(), 'primed')
        gate.command('continue')
        self.assertIsNone(gate.take(idle, 115.9))
        self.assertEqual(gate.take(idle, 116), True)
        gate.finish(True, 117)
        self.assertEqual(gate.status(), 'continued')
        self.assertIsNone(gate.take(other, 200))
        gate.command('resume')
        self.assertEqual(gate.take(other, 200), False)
        gate.finish(True, 201)
        with self.assertRaises(ValueError):
            gate.command('arbitrary')

    def test_gate_active_requests_must_finish_before_paused_ack_and_errors_freeze(self):
        gate = workload.AcceptanceGate()
        idle = workload.sessions('b' * 32)[3]
        self.assertEqual(gate.take(idle, 1), False)
        gate.command('pause')
        self.assertNotEqual(gate.status(), 'paused')
        gate.finish(True, 2)
        self.assertEqual(gate.status(), 'paused')
        gate.command('prime')
        self.assertTrue(gate.take(idle, 3))
        gate.finish(False, 4)
        self.assertEqual(gate.status(), 'failed')
        self.assertIsNone(gate.take(idle, 100))

    def test_paused_session_remains_interruptible_without_any_request_or_signal_stop(self):
        gate = workload.AcceptanceGate()
        gate.command('pause')
        stop = threading.Event()
        with patch.object(workload.http.client, 'HTTPConnection') as connection:
            thread = threading.Thread(target=workload.run_session,
                args=(workload.sessions('c' * 32)[3], stop, threading.Event(), 'synthetic', gate))
            thread.start()
            stop.set()
            thread.join(timeout=1)
            self.assertFalse(thread.is_alive())
            connection.assert_not_called()
