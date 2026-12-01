import os
from pathlib import Path
import sys
import tempfile
import time
import unittest

class ProcessTests(unittest.TestCase):
    def test_exit_between_probe_and_signal_does_not_fail_cleanup(self):
        from scripts.live_opencode.processes import OwnedProcess
        from unittest.mock import patch
        from types import SimpleNamespace
        import signal
        for raced_signal in (signal.SIGTERM,signal.SIGKILL):
            with self.subTest(signal=raced_signal):
                alive=True
                p=OwnedProcess([],Path('/tmp'),{},time.monotonic()+1)
                p.process=SimpleNamespace(pid=123,poll=lambda:None,wait=lambda timeout:0)
                def kernel(pid,sig):
                    nonlocal alive
                    if not alive: raise ProcessLookupError()
                    if sig==raced_signal: alive=False;raise PermissionError()
                with patch('os.killpg',side_effect=kernel): self.assertTrue(p.stop(0))

    def test_denied_signal_to_live_group_is_not_hidden(self):
        from scripts.live_opencode.processes import OwnedProcess
        from unittest.mock import patch
        from types import SimpleNamespace
        p=OwnedProcess([],Path('/tmp'),{},time.monotonic()+1)
        p.process=SimpleNamespace(pid=123,poll=lambda:None,wait=lambda timeout:0)
        def kernel(pid,sig):
            if sig: raise PermissionError()
        with patch('os.killpg',side_effect=kernel):
            with self.assertRaises(PermissionError): p.stop(0)

    def test_exiting_leader_permission_race_reaps_and_rechecks_group(self):
        from scripts.live_opencode.processes import OwnedProcess
        from unittest.mock import patch
        from types import SimpleNamespace
        p=OwnedProcess([],Path('/tmp'),{},time.monotonic()+1)
        class Leader:
            pid=123
            returncode=None
            def poll(self): return self.returncode
            def wait(self,timeout): self.returncode=120;return 120
        p.process=Leader()
        with patch('os.killpg',side_effect=[PermissionError(),ProcessLookupError()]):
            self.assertFalse(p.alive_group())
        self.assertEqual(p.process.returncode,120)

    def test_reaped_leader_does_not_hide_live_descendant_group(self):
        from scripts.live_opencode.processes import OwnedProcess
        from unittest.mock import patch
        from types import SimpleNamespace
        p=OwnedProcess([],Path('/tmp'),{},time.monotonic()+1)
        p.process=SimpleNamespace(pid=123,poll=lambda:None,wait=lambda timeout:120)
        with patch('os.killpg',side_effect=[PermissionError(),None]):
            self.assertTrue(p.alive_group())

    def test_live_permission_denial_is_not_treated_as_successful_cleanup(self):
        from scripts.live_opencode.processes import OwnedProcess
        from unittest.mock import patch
        from types import SimpleNamespace
        import subprocess
        p=OwnedProcess([],Path('/tmp'),{},time.monotonic()+1)
        def wait(timeout): raise subprocess.TimeoutExpired('synthetic',timeout)
        p.process=SimpleNamespace(pid=123,poll=lambda:None,wait=wait)
        with patch('os.killpg',side_effect=PermissionError()):
            with self.assertRaises(PermissionError): p.alive_group()

    def test_timeout_reaps_only_owned_group(self):
        from scripts.live_opencode.processes import OwnedProcess
        with tempfile.TemporaryDirectory() as tmp:
            sentinel=OwnedProcess([sys.executable,'-c','import time;time.sleep(30)'],Path(tmp),dict(os.environ),time.monotonic()+30);sentinel.start()
            owned=OwnedProcess([sys.executable,'-c','import subprocess,sys,time; p=subprocess.Popen([sys.executable,"-c","import time;time.sleep(30)"]);print(p.pid,flush=True);time.sleep(30)'],Path(tmp),dict(os.environ),time.monotonic()+.3);owned.start()
            try:
                with self.assertRaises(Exception): owned.collect()
                self.assertTrue(owned.stop(.1));self.assertIsNone(sentinel.process.poll())
            finally: sentinel.stop(.1)
    def test_cli_output_limit_stops_process(self):
        from scripts.live_opencode.processes import OwnedProcess
        with tempfile.TemporaryDirectory() as tmp:
            p=OwnedProcess([sys.executable,'-c','import sys;sys.stdout.write("x"*9000000)'],Path(tmp),dict(os.environ),time.monotonic()+5);p.start()
            try:
                with self.assertRaises(Exception): p.collect()
            finally: self.assertTrue(p.stop(.1))
    def test_malformed_json_after_marker_invalidates_reader(self):
        from scripts.live_opencode.processes import OwnedProcess
        from scripts.live_opencode.evidence import EventCollector
        from scripts.live_opencode.contract import LiveError
        with tempfile.TemporaryDirectory() as tmp:
            c=EventCollector('MR_x')
            text='{"type":"text","sessionID":"s","part":{"text":"MR_x"}}\n[]\n'
            child=OwnedProcess([sys.executable,'-c','import sys;sys.stdout.write('+repr(text)+')'],Path(tmp),dict(os.environ),time.monotonic()+3,c.feed).start()
            try:
                with self.assertRaises(LiveError): child.collect()
            finally: self.assertTrue(child.stop(.1))
