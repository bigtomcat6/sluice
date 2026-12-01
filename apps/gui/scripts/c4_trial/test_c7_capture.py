"""Offline closed-value fake diagnostics; only fresh owned temporary fixtures."""
import http.client
import json
import os
from pathlib import Path
import tempfile
import threading
import unittest
from unittest.mock import patch
import fake_upstream as fake
import trial


class ThinkingCaptureTests(unittest.TestCase):
    def test_capture_closed_enums_deduplicates_and_never_logs_unknown_sentinel(self):
        self.assertTrue(callable(getattr(fake, 'ThinkingCapture', None)), 'fake upstream has no closed thinking capture')
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = trial.create_run(lab, 'a' * 32)
            trial.initialize(root)
            with patch.object(trial, 'LAB', lab):
                capture = fake.ThinkingCapture(root / 'home')
            try:
                for port in (18921, 18922):
                    for effort in ('high', 'max'):
                        body = {'model': 'fake-small', 'thinking': {'type': 'enabled'}, 'reasoning_effort': effort}
                        capture.record(port, body)
                        capture.record(port, body)
                capture.record(18921, {'model': 'big-upstream'})
                sentinel = 'UNKNOWN_C7_SENTINEL_NEVER_LOG_THIS'
                capture.record(18922, {'model': sentinel, 'thinking': {'type': sentinel},
                    'reasoning_effort': [sentinel], 'reasoning': {'effort': sentinel},
                    'messages': [{'content': sentinel}], 'key': sentinel})
                for effort in ('low', 'medium', 'high', 'max', 'none'):
                    capture.record(18921, {'model': 'fake-small', 'reasoning': {'effort': effort}})
                capture.record(18921, {'model': 'fake-small', 'thinking': {'type': 'disabled'}, 'reasoning': {'enabled': True}})
                capture.record(18921, {'model': 'fake-small', 'reasoning': {'enabled': False}})
                capture.record(12345, {'model': sentinel})  # Never arbitrary ports.
            finally:
                capture.close()
            path = root / 'logs/c7-thinking.jsonl'
            raw = path.read_text()
            self.assertNotIn(sentinel, raw)
            rows = [json.loads(line) for line in raw.splitlines()]
            self.assertEqual(len(rows), 13)
            self.assertEqual(rows[0], {'port': 18921, 'model': 'small', 'thinking': 'enabled', 'effort': 'high', 'reasoning': 'absent'})
            self.assertEqual(rows[4], {'port': 18921, 'model': 'big', 'thinking': 'absent', 'effort': 'absent', 'reasoning': 'absent'})
            self.assertEqual(rows[5], {'port': 18922, 'model': 'other', 'thinking': 'other', 'effort': 'other', 'reasoning': 'other'})
            for row in rows:
                self.assertEqual(set(row), {'port', 'model', 'thinking', 'effort', 'reasoning'})
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_capture_refuses_unowned_home_and_existing_or_linked_output(self):
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            with patch.object(trial, 'LAB', lab):
                with self.assertRaises(trial.Unsafe):
                    fake.ThinkingCapture(lab)
                root = trial.create_run(lab, 'b' * 32)
                trial.initialize(root)
                output = root / 'logs/c7-thinking.jsonl'
                target = lab / 'unrelated'
                trial.write_private(target, 'keep')
                output.symlink_to(target)
                with self.assertRaises((OSError, trial.Unsafe)):
                    fake.ThinkingCapture(root / 'home')
                self.assertEqual(target.read_text(), 'keep')
                output.unlink()
                trial.write_private(output, 'keep-existing')
                with self.assertRaises((OSError, trial.Unsafe)):
                    fake.ThinkingCapture(root / 'home')
                self.assertEqual(output.read_text(), 'keep-existing')

    def test_real_request_handler_records_body_params_without_ambient_home_reads(self):
        # The ordinary unit-server factory must not inspect HOME or create diagnostics.
        with patch.dict(os.environ, {'HOME': '/unowned-do-not-open'}):
            server = fake.server(0)
        self.assertIsNone(getattr(server, 'thinking_capture', None))
        port = server.server_port
        # Only the platform port is doubled; real HTTP parser -> capture -> private file.
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            root = trial.create_run(lab, 'c' * 32)
            trial.initialize(root)
            with patch.object(trial, 'LAB', lab):
                capture = fake.ThinkingCapture(root / 'home')
            server.thinking_capture = capture
            server.server_port = 18921
            thread = threading.Thread(target=server.serve_forever)
            thread.start()
            conn = http.client.HTTPConnection('127.0.0.1', port, timeout=4)
            try:
                conn.request('POST', '/v1/chat/completions', json.dumps({'model': 'fake-small', 'stream': True,
                    'messages': [{'role': 'user', 'content': 'UNKNOWN_C7_SENTINEL_NEVER_LOG_THIS'}],
                    'thinking': {'type': 'enabled'}, 'reasoning_effort': 'max'}))
                response = conn.getresponse()
                self.assertEqual(response.status, 200)
                response.read()
                rows = [json.loads(line) for line in (root / 'logs/c7-thinking.jsonl').read_text().splitlines()]
                self.assertEqual(rows, [{'port': 18921, 'model': 'small', 'thinking': 'enabled', 'effort': 'max', 'reasoning': 'absent'}])
            finally:
                conn.close()
                server.shutdown()
                server.server_close()
                thread.join()
                capture.close()
