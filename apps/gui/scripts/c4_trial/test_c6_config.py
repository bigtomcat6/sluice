"""C6 config generation uses only managed owned-run metadata, never token bytes."""
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import trial


class DeploymentTests(unittest.TestCase):
    def test_guarded_deploy_includes_c6_helper_and_preserves_unknown_file(self):
        import deploy
        with tempfile.TemporaryDirectory() as td:
            lab = Path(td).resolve()
            deploy.deploy(lab)
            helper = lab / 'c4-trial-tools/c6_config.py'
            self.assertTrue(helper.exists(), 'guarded deployment must include C6 config helper')
            self.assertEqual(helper.read_bytes(), Path(__file__).with_name('c6_config.py').read_bytes())
            trial.write_private(helper, 'unknown-user-file', replace=True)
            with self.assertRaises(trial.Unsafe):
                deploy.deploy(lab)
            self.assertEqual(helper.read_text(), 'unknown-user-file')


class C6ConfigTests(unittest.TestCase):
    def setUp(self):
        path = Path(__file__).with_name('c6_config.py')
        self.assertTrue(path.exists(), 'Owned-trial C6 config helper is not implemented')
        spec = importlib.util.spec_from_file_location('c6_config', path)
        assert spec is not None and spec.loader is not None
        self.helper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.helper)
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.lab = Path(self.temp.name).resolve()
        self.root = trial.create_run(self.lab, 'a' * 32)
        (self.root / 'core').mkdir(mode=0o700)
        (self.root / 'core/state').mkdir(mode=0o700)
        self.token = self.root / 'core/state/data-token'
        trial.write_private(self.token, 'DO_NOT_READ_SYNTHETIC_TOKEN')
        (self.lab / 'opencode-config').mkdir(mode=0o700)
        self.output = self.lab / 'opencode-config/c6-trial.json'
        self.manifest = trial.manifest(self.root, trial.Children(), 'ready', self.lab)
        trial.write_private(self.lab / '.c4-trial-active.json', json.dumps(self.manifest))
        self.addCleanup(patch.stopall)
        patch.object(trial, 'LAB', self.lab).start()
        patch.object(trial, 'ACTIVE', self.lab / '.c4-trial-active.json').start()

    def test_owned_ready_run_generates_file_reference_without_reading_token(self):
        read = trial.read_private
        def no_token(path, *args):
            self.assertNotEqual(path, self.token, 'must never read token bytes')
            return read(path, *args)
        with patch.object(trial, 'read_private', no_token):
            self.helper.prepare()
        d = json.loads(self.output.read_text())
        self.assertEqual(set(d['provider']), {'sluice'})
        p = d['provider']['sluice']
        self.assertEqual(p['options'], {'baseURL': 'http://127.0.0.1:18917/v1', 'apiKey': '{file:' + str(self.token) + '}'})
        self.assertEqual(list(p['models']), ['build', 'implementer', 'tester'])
        self.assertTrue(all('id' not in model for model in p['models'].values()))
        self.assertEqual(d['model'], 'sluice/build')
        self.assertEqual(d['small_model'], 'sluice/build')
        self.assertEqual({v['model'] for v in d['agent'].values()}, {'sluice/build'})
        self.assertEqual(set(d['agent']), {'general', 'explore', 'build', 'plan'})
        self.assertNotIn('DO_NOT_READ', self.output.read_text())
        self.assertEqual(self.output.stat().st_mode & 0o777, 0o600)
        self.helper.prepare()  # Regeneration of our own exact shape is allowed.

    def test_missing_active_run_refuses_without_output(self):
        trial.ACTIVE.unlink()
        with self.assertRaises((trial.Unsafe, OSError)):
            self.helper.prepare()
        self.assertFalse(self.output.exists())

    def test_unready_or_stale_supervisor_refuses_without_output(self):
        for field, value in [('phase', 'building'), ('supervisor_identity', '0' * 64), ('inode', -1)]:
            with self.subTest(field=field):
                trial.write_private(trial.ACTIVE, json.dumps(dict(self.manifest, **{field: value})), replace=True)
                with self.assertRaises(trial.Unsafe):
                    self.helper.prepare()
                self.assertFalse(self.output.exists())

    def test_symlink_token_and_nonprivate_token_are_rejected(self):
        self.token.chmod(0o644)
        with self.assertRaises(trial.Unsafe):
            self.helper.prepare()
        self.token.unlink()
        self.token.symlink_to(self.lab / 'not-a-token')
        with self.assertRaises(trial.Unsafe):
            self.helper.prepare()
        self.assertFalse(self.output.exists())

    def test_unknown_output_is_preserved(self):
        trial.write_private(self.output, '{"user":"owned"}')
        with self.assertRaises(trial.Unsafe):
            self.helper.prepare()
        self.assertEqual(self.output.read_text(), '{"user":"owned"}')

    def test_only_explicit_inert_template_can_be_replaced(self):
        template_token = self.lab / 'c3-runtime.c4_trial_USERPREP_REGENERATE/core/state/data-token'
        trial.write_private(self.output, json.dumps(self.helper.configuration(template_token)))
        self.helper.prepare()
        self.assertIn(str(self.token), self.output.read_text())


if __name__ == '__main__':
    unittest.main()
