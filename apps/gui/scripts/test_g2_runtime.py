"""Offline stdlib regressions: execute the real finalizer, never the native scenario.

Run from apps/gui: python3 -B -m unittest discover -s scripts -p 'test_g2_runtime.py' -v
"""
import ast
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import Mock, call


SOURCE = Path(__file__).with_name("g2-runtime.py")
TREE = ast.parse(SOURCE.read_text(), filename=str(SOURCE))
SCENARIO = next(node for node in reversed(TREE.body) if isinstance(node, ast.Try))
# Keep the script's startup/path checks and real scenario out of this pure-memory test.
HELPERS = compile(ast.Module(body=[node for node in TREE.body
                                 if isinstance(node, ast.FunctionDef)
                                 and node.name in ("cli", "status", "owned_running")],
                             type_ignores=[]), str(SOURCE), "exec")
FINALIZER = compile(ast.Module(body=SCENARIO.finalbody, type_ignores=[]),
                    str(SOURCE), "exec")


class CleanupTests(unittest.TestCase):
    def setUp(self):
        self.gui = Mock(pid=101)
        self.external = Mock(pid=202)
        for process in (self.gui, self.external):
            process.poll.return_value = None
            process.wait.return_value = 0
        self.cli_process = Mock(returncode=0)
        snapshot = json.dumps({"selections": [{"endpoint": "lab", "current": "go-a"}]}).encode()
        self.cli_process.communicate.return_value = (snapshot, b"")
        self.subprocess = Mock(spec=subprocess)
        self.subprocess.TimeoutExpired = subprocess.TimeoutExpired
        self.subprocess.Popen.return_value = self.cli_process
        self.subprocess.run.return_value = subprocess.CompletedProcess([], 0, "start\n", "")
        self.os = Mock()
        ports = iter((True, False, False, False))
        self.listening = Mock(side_effect=lambda port: next(ports, False))
        self.time = Mock(monotonic=Mock(return_value=0))
        self.ns: dict = dict(subprocess=self.subprocess, os=self.os, json=json,
                       LAB=Path("/offline-lab"), env={}, stamp=Mock(return_value=0),
                       record=Mock(), print=Mock(), gui=self.gui, external=self.external,
                       initial="go-a", core_children={301: "start", 302: "start"},
                       listening=self.listening, time=self.time)
        exec(HELPERS, self.ns)

    def finalize(self):
        try:
            exec(FINALIZER, self.ns)
        except Exception as error:
            return error
        return None

    def assert_all_cleanup_attempted(self):
        self.gui.terminate.assert_called_once_with()
        self.gui.wait.assert_called_once_with(timeout=40)
        self.external.terminate.assert_called_once_with()
        self.external.wait.assert_called_once_with(timeout=40)
        self.assertEqual(self.os.kill.call_args_list, [call(301, 15), call(302, 15)])

    def assert_cleanup_failed(self, error, reason):
        self.assertIsInstance(error, AssertionError)
        self.assertIn(reason, str(error))

    def test_cli_failure_still_cleans_all_owned_processes(self):
        self.cli_process.returncode = 1
        error = self.finalize()
        self.assert_all_cleanup_attempted()
        self.assert_cleanup_failed(error, "restore_selection:AssertionError")

    def test_cli_timeout_still_cleans_all_owned_processes(self):
        self.cli_process.communicate.side_effect = [
            subprocess.TimeoutExpired("lab-router", 15), (b"", b"")]
        error = self.finalize()
        self.assert_all_cleanup_attempted()
        self.cli_process.terminate.assert_called_once_with()
        self.assert_cleanup_failed(error, "restore_selection:AssertionError")

    def test_selection_restore_failure_still_cleans_all_owned_processes(self):
        snapshot = b'{"selections":[{"endpoint":"lab","current":"go-b"}]}'
        failing_cli = Mock(returncode=1)
        failing_cli.communicate.return_value = (b"", b"")
        self.cli_process.communicate.return_value = (snapshot, b"")
        self.subprocess.Popen.side_effect = [self.cli_process, failing_cli]
        error = self.finalize()
        self.assert_all_cleanup_attempted()
        self.assert_cleanup_failed(error, "restore_selection:AssertionError")

    def test_gui_wait_timeout_still_cleans_external_and_owned_cores(self):
        self.gui.wait.side_effect = subprocess.TimeoutExpired("gui", 40)
        error = self.finalize()
        self.assert_all_cleanup_attempted()
        self.assert_cleanup_failed(error, "gui:TimeoutExpired")

    def test_external_wait_timeout_still_cleans_owned_cores(self):
        self.external.wait.side_effect = subprocess.TimeoutExpired("core", 40)
        error = self.finalize()
        self.assert_all_cleanup_attempted()
        self.assert_cleanup_failed(error, "external:TimeoutExpired")

    def test_one_owned_core_signal_failure_does_not_skip_the_next(self):
        self.os.kill.side_effect = [PermissionError("injected"), None]
        error = self.finalize()
        self.assert_all_cleanup_attempted()
        self.assert_cleanup_failed(error, "owned_core_301:PermissionError")

    def test_one_owned_core_identity_timeout_does_not_skip_the_next(self):
        self.subprocess.run.side_effect = [
            subprocess.TimeoutExpired("ps", 5),
            subprocess.CompletedProcess([], 0, "start\n", "")]
        error = self.finalize()
        self.os.kill.assert_called_once_with(302, 15)
        self.assert_cleanup_failed(error, "owned_core_301:TimeoutExpired")

    def test_owned_core_identity_checks_are_bounded(self):
        self.assertIsNone(self.finalize())
        for invocation in self.subprocess.run.call_args_list:
            self.assertEqual(invocation.kwargs.get("timeout"), 5)

    def test_restore_ownership_check_timeout_still_cleans_known_processes(self):
        self.ns["external"] = None
        self.subprocess.run.side_effect = [
            subprocess.TimeoutExpired("ps", 5),
            subprocess.CompletedProcess([], 0, "start\n", ""),
            subprocess.CompletedProcess([], 0, "start\n", "")]
        error = self.finalize()
        self.gui.terminate.assert_called_once_with()
        self.assertEqual(self.os.kill.call_args_list, [call(301, 15), call(302, 15)])
        self.subprocess.Popen.assert_not_called()
        self.assert_cleanup_failed(error, "restore_selection:TimeoutExpired")
        for invocation in self.subprocess.run.call_args_list:
            self.assertEqual(invocation.kwargs.get("timeout"), 5)

    def test_port_release_timeout_remains_a_failure(self):
        self.listening.side_effect = None
        self.listening.return_value = True
        self.time.monotonic.side_effect = [0, 41]
        error = self.finalize()
        self.assert_all_cleanup_attempted()
        self.assert_cleanup_failed(error, "lab_ports:AssertionError")

    def test_reused_pid_is_never_signalled(self):
        self.subprocess.run.side_effect = [
            subprocess.CompletedProcess([], 0, "different-start\n", ""),
            subprocess.CompletedProcess([], 0, "start\n", "")]
        self.assertIsNone(self.finalize())
        self.os.kill.assert_called_once_with(302, 15)

    def test_success_releases_ports_without_failure(self):
        self.assertIsNone(self.finalize())
        self.assert_all_cleanup_attempted()

    def test_cleanup_success_does_not_swallow_scenario_failure(self):
        # Execute the finalizer while unwinding a real exception, as the script does.
        with self.assertRaisesRegex(RuntimeError, "scenario failed"):
            try:
                raise RuntimeError("scenario failed")
            finally:
                exec(FINALIZER, self.ns)
        self.assert_all_cleanup_attempted()

    def test_multiple_cleanup_failures_keep_all_reasons_and_scenario_context(self):
        self.cli_process.returncode = 1
        self.gui.wait.side_effect = subprocess.TimeoutExpired("gui", 40)
        with self.assertRaises(AssertionError) as caught:
            try:
                raise RuntimeError("scenario failed")
            finally:
                exec(FINALIZER, self.ns)
        self.assert_all_cleanup_attempted()
        self.assert_cleanup_failed(caught.exception, "restore_selection:AssertionError")
        self.assert_cleanup_failed(caught.exception, "gui:TimeoutExpired")
        self.assertIsInstance(caught.exception.__context__, RuntimeError)


if __name__ == "__main__":
    unittest.main()
