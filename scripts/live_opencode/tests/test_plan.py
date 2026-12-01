import dataclasses
import hashlib
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch

class PlanningTests(unittest.TestCase):
    def _package(self, base, product, *, archive_product=None):
        version, commit = '0.1.0', 'a'*40
        archive_product = archive_product or product
        root = Path(base)/'package'; root.mkdir()
        files = {
            'router': (b'core-binary', 0o755),
            'router-tui': (b'tui-binary', 0o644),
            'manifest.json': (json.dumps({'schema_version': 1, 'product': product,
                'version': version, 'commit': commit, 'os': 'darwin', 'arch': 'arm64',
                'tested_native': True}).encode(), 0o644),
            'LICENSE': (b'license-fixture', 0o644),
        }
        for name, (data, mode) in files.items():
            path = root/name; path.write_bytes(data); path.chmod(mode)
        archive = Path(base)/'archive.tar.gz'; prefix = f'{archive_product}-{version}-darwin-arm64/'
        with tarfile.open(archive, 'w:gz') as tar:
            for name, (data, mode) in files.items():
                member = tarfile.TarInfo(prefix+name); member.size = len(data); member.mode = mode
                tar.addfile(member, io.BytesIO(data))
        source = Path(base)/'source-manifest.json'; source.write_bytes(b'source-manifest')
        log = Path(base)/'verification.log'; log.write_bytes(b'verification-log')
        archive_sha256 = hashlib.sha256(archive.read_bytes()).hexdigest()
        info = {'archive_sha256': archive_sha256, 'native_evidence_status': 'PASS',
                'native_evidence': {'archive_sha256_bound': archive_sha256,
                    'log': log.name, 'log_sha256': hashlib.sha256(log.read_bytes()).hexdigest()},
                'source_manifest_sha256': hashlib.sha256(source.read_bytes()).hexdigest()}
        (Path(base)/'BUILD_INFO.json').write_text(json.dumps(info))
        return root, version, commit

    def _identity_reader(self, product, version, commit):
        def read(path, argv):
            path = Path(path)
            output = f'{product} {version} commit={commit} built=fixture' if path.name == 'router' else '1.18.35'
            return {'path': str(path), 'resolved_path': str(path), 'sha256': '0'*64, 'version_output': output}
        return read

    def test_provider_wire_ids_and_low(self):
        from scripts.live_opencode.plan import load_profiles
        p = load_profiles(Path('configs/live-opencode-profiles.json'))
        self.assertEqual([(p[k]['key_env'],p[k]['model'],p[k]['effort']) for k in p],
            [('OPENCODE','deepseek-v4.1-flash','low'),('COMMANDCODE','deepseek/deepseek-v4.1-flash','low'),('DEEPSEEK','deepseek-flash','low')])

    def test_case_budgets(self):
        from scripts.live_opencode.contract import CASES
        self.assertEqual([CASES[x][:3] for x in CASES],[(1,1024,120),(1,1024,120),(2,2048,180),(3,4096,180),(3,2048,240),(2,2048,240),(3,4096,240)])

    def test_duplicate_or_oversized_plan_rejected(self):
        from scripts.live_opencode.contract import strict_json, LiveError
        for raw in [b'{"x":{"a":1,"a":2}}',b'{"a":NaN}',b' '*65537,b'['*65+b'0'+b']'*65]:
            with self.assertRaises(LiveError): strict_json(raw,65536)

    def test_plan_does_not_read_env_or_start_network(self):
        from scripts.live_opencode.plan import create_plan, load_plan, write_plan
        with tempfile.TemporaryDirectory() as tmp, patch('scripts.live_opencode.plan.capture_identity',return_value=({'core':{'path':'/fake','version':'test','commit':'a'}},{'path':'/fake','version':'1.18.35'})),patch('socket.socket',side_effect=AssertionError('network')):
            root=Path(tmp)
            (root/'configs').mkdir(); (root/'tests/fixtures/live-opencode').mkdir(parents=True)
            (root/'configs/live-opencode-profiles.json').write_bytes(Path('configs/live-opencode-profiles.json').read_bytes())
            (root/'tests/fixtures/live-opencode/marker.txt').write_text('public')
            env=root/'missing.env'
            plan=create_plan(root,'commandcode','smoke',root/'package',root/'opencode',env)
            self.assertFalse(env.exists())
            path=write_plan(plan)
            self.assertEqual(load_plan(path).digest,plan.digest)
            data=json.loads(path.read_text());data['case']['max_requests']=99;path.write_text(json.dumps(data))
            from scripts.live_opencode.contract import LiveError
            with self.assertRaises(LiveError): load_plan(path)

    def test_identity_change_requires_new_plan(self):
        from scripts.live_opencode.plan import verify_identity
        from scripts.live_opencode.contract import Plan, LiveError
        p=Plan({'package_identity':{'old':1},'opencode_identity':{'old':1},'package_path':'/package','opencode_path':'/cli','repo':'/repo','workflow_sha256':'x','profiles_sha256':'x'})
        with patch('scripts.live_opencode.plan.capture_identity',return_value=({'new':1},{'old':1})):
            with self.assertRaises(LiveError): verify_identity(p)

    def test_capture_identity_accepts_complete_legacy_and_current_packages(self):
        from scripts.live_opencode.plan import capture_identity
        for product in ('sluice', 'local-llm-router'):
            with self.subTest(product=product), tempfile.TemporaryDirectory() as tmp:
                package, version, commit = self._package(tmp, product)
                reader = self._identity_reader(product, version, commit)
                with patch('scripts.live_opencode.plan.tool_identity', side_effect=reader):
                    identity, cli = capture_identity(package, Path(tmp)/'opencode')
                self.assertEqual(identity['core']['version_output'],
                    f'{product} {version} commit={commit} built=fixture')
                self.assertEqual(cli['version_output'], '1.18.35')

    def test_capture_identity_rejects_mixed_package_identity(self):
        from scripts.live_opencode.plan import capture_identity
        from scripts.live_opencode.contract import LiveError
        cases = [
            ('sluice', 'local-llm-router', 'package_inventory_mismatch'),
            ('local-llm-router', 'sluice', 'core_build_mismatch'),
        ]
        for archive_product, core_product, error in cases:
            with self.subTest(archive_product=archive_product, core_product=core_product), tempfile.TemporaryDirectory() as tmp:
                package, version, commit = self._package(tmp, 'local-llm-router', archive_product=archive_product)
                reader = self._identity_reader(core_product, version, commit)
                with patch('scripts.live_opencode.plan.tool_identity', side_effect=reader):
                    with self.assertRaises(LiveError) as raised:
                        capture_identity(package, Path(tmp)/'opencode')
                self.assertEqual(str(raised.exception), error)

    def test_capture_identity_requires_a_known_package_product(self):
        from scripts.live_opencode.plan import capture_identity
        from scripts.live_opencode.contract import LiveError
        with tempfile.TemporaryDirectory() as tmp:
            package, version, commit = self._package(tmp, 'local-llm-router-unrecognized')
            reader = self._identity_reader('local-llm-router', version, commit)
            with patch('scripts.live_opencode.plan.tool_identity', side_effect=reader):
                with self.assertRaises(LiveError) as raised:
                    capture_identity(package, Path(tmp)/'opencode')
            self.assertEqual(str(raised.exception), 'package_identity_mismatch')
