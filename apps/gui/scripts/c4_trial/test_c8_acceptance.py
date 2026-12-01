"""Offline checks for acceptance evidence verification; no native launch."""
import unittest
from unittest.mock import patch
from pathlib import Path
import subprocess
import tempfile
import json
import sys
import time
import c8_acceptance as c8
import trial


class C8EvidenceTests(unittest.TestCase):
    def setUp(self):
        output = tempfile.TemporaryDirectory(prefix='sluice-c8-evidence-')
        self.addCleanup(output.cleanup)
        override = patch.object(c8, 'OUTPUT', Path(output.name).resolve())
        override.start()
        self.addCleanup(override.stop)

    def test_unreaped_core_is_an_expected_disconnect_not_an_ownership_failure(self):
        child = subprocess.Popen([sys.executable, '-B', '-c', ''])
        try:
            deadline = time.monotonic() + 5
            while subprocess.run(['/bin/ps', '-p', str(child.pid), '-o', 'stat='], capture_output=True).stdout[:1] != b'Z':
                self.assertLess(time.monotonic(), deadline)
                time.sleep(.02)
            with self.assertRaises(subprocess.CalledProcessError):
                c8.process(Path('/not-used'), child.pid)
        finally:
            child.wait()

    def test_retained_screenshot_bytes_can_exceed_config_read_limit(self):
        with tempfile.TemporaryDirectory(dir=c8.OUTPUT) as temp:
            path = Path(temp).resolve() / 'owned-window.png'
            raw = b'\x89PNG\r\n\x1a\n' + b'fixture' * 50000
            c8.retain_bytes(path, raw)
            self.assertEqual(path.read_bytes(), raw)
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_any_core_other_than_the_external_one_fails_the_run(self):
        manifest = {'children': [{'name': 'core', 'pid': 7}, {'name': 'gui', 'pid': 9}]}
        c8.require_external_core_survived({'processes': [{'pid': 7}]}, manifest, 7)
        for pids, current in (([7, 8], 8), ([7], 8), ([8], 8), ([], 7)):
            with self.assertRaisesRegex(trial.Unsafe, 'external-core-did-not-survive'):
                c8.require_external_core_survived({'processes': [{'pid': p} for p in pids]}, manifest, current)

    def test_lifecycle_steps_are_no_longer_claimed(self):
        self.assertFalse(set(c8.EXPECTED_STEPS) & {'C8ExternalStopped', 'C8Started', 'C8Restarted'})
        self.assertFalse(set(c8.SHOTS) & {'Stopped', 'Started', 'Restarted'})

    def test_final_proof_replaces_immediate_written_stage_checkpoint(self):
        with tempfile.TemporaryDirectory(dir=c8.OUTPUT) as temp:
            output = Path(temp).resolve()
            c8.save_proof(output, {'status': 'FAIL', 'opencode': {'status': 'VERIFIED_WRITTEN_STAGE'}})
            c8.save_proof(output, {'status': 'FAIL', 'failure': 'later-stage', 'cleanup': 'joined'})
            self.assertEqual(json.loads(trial.read_private(output / 'proof.json')),
                             {'status': 'FAIL', 'failure': 'later-stage', 'cleanup': 'joined'})

    def test_written_evidence_survives_a_later_failed_receipt_and_nonce_cleanup(self):
        with tempfile.TemporaryDirectory(dir=c8.OUTPUT) as temp:
            base = Path(temp).resolve()
            root, output = base / 'nonce', base / 'evidence'
            root.mkdir(mode=0o700); output.mkdir(mode=0o700)
            directory = root / 'opencode-config'; directory.mkdir(mode=0o700)
            before = b'{ "provider": {"other":{}}, "agent": {"keep":{}}, "n":1e3}\n'
            shadow = b'// unchanged\n{}\n'
            router = {'options':{'apiKey':'{file:' + str(root / 'core/state/data-token') + '}',
                                 'baseURL':'http://127.0.0.1:18917/v1'},
                      'models':{'build':{},'implementer':{},'tester':{}}}
            after = before.replace(b'"other":{}', b'"other":{},"sluice":' + json.dumps(router).encode())
            for path, raw in ((output / 'opencode.json.original', before),
                              (output / 'opencode.jsonc.original', shadow),
                              (directory / 'opencode.json', after),
                              (directory / 'opencode.jsonc', shadow),
                              (directory / 'opencode.json.sluice-123.bak', before)):
                trial.write_private(path, raw.decode())
            proof: dict = {'status':'FAIL'}
            text = 'C4 step=C8Opencode ok=true at_ms=123\nC4 step=Failed ok=false at_ms=124\n'
            with patch.object(trial, 'check_run'):
                c8.retain_opencode(root, output, proof, text)
            # Cleanup cannot erase or upgrade the independent written-stage proof.
            import shutil
            shutil.rmtree(root)
            self.assertEqual(proof['status'], 'FAIL')
            self.assertEqual(proof['opencode']['status'], 'VERIFIED_WRITTEN_STAGE')
            self.assertEqual((output / 'opencode.json.written').read_bytes(), after)
            self.assertEqual((output / 'opencode.json.backup').read_bytes(), before)
            self.assertEqual((output / 'opencode.jsonc.written').read_bytes(), shadow)
            for path in output.iterdir():
                self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_process_identity_reads_untruncated_executable_separately(self):
        root = Path('/private/owned-long-test-root')
        def ps(argv, **_):
            if argv[-1] == 'comm=':
                raw = str(root / 'home/bin/router.real')
            elif 'comm=' in argv:
                raw = f'12 34 /private/owned-l {root}/home/bin/router.real --config {root}/core/config.toml'
            else:
                raw = f'12 34 {root}/home/bin/router.real --config {root}/core/config.toml'
            return subprocess.CompletedProcess(argv, 0, (raw+'\n').encode())
        with patch.object(c8.subprocess, 'run', side_effect=ps), patch.object(trial, 'identity', return_value='verified'):
            self.assertEqual(c8.process(root, 34), {'pid':34,'parent':12,'group':34,'identity':'verified'})

    def test_router_insertion_preserves_every_other_byte_not_just_json_values(self):
        before = b'{ "provider": {"other":{}}, "agent" : {}, "n":1e3}\n'
        after = b'{ "provider": {"other":{},"sluice":{"options":{}}}, "agent" : {}, "n":1e3}\n'
        self.assertEqual(c8.only_router_provider_added(before, after), {'options': {}})
        for changed in (after.replace(b'1e3', b'1000.0'), after.replace(b'"agent" : {}', b'"agent" : {"extra":{}}')):
            with self.assertRaises(trial.Unsafe):
                c8.only_router_provider_added(before, changed)
