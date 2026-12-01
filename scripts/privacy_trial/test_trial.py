"""Offline safety tests: assertions never render private payloads."""
import importlib.util
import json
import shutil
import subprocess
import os
from pathlib import Path
import tempfile
import sys
import time
import unittest
from unittest.mock import patch


class TrialTests(unittest.TestCase):
    def test_actual_success_projects_exact_acceptance_rows(self):
        from scripts.privacy_trial import native
        trial = self.api()
        for mode, expected in (('model', 'P20'), ('performance', 'P22'), ('native', 'P21')):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                parent = Path(directory).resolve(); os.chmod(parent, 0o700)
                root = parent / ('native-' + 'a'*32 if mode == 'native' else 'run')
                manifest = {'head': 'a'*40, 'dirty': True, 'sha256': 'a'*64}
                result = {'command': ['actual-boundary'], 'status': 'PASS',
                          'limitations': ['synthetic_scope'], 'artifact_sha256': 'b'*64}
                with patch.object(trial, 'toolchain', return_value={}), \
                     patch.object(trial, 'source_identity', return_value=manifest), \
                     patch.object(trial, 'artifact_mode', return_value=result), \
                     patch.object(native, 'native_mode', return_value=result), \
                     patch.object(trial, 'import_artifacts'):
                    report = trial.run(mode, root, parent=parent, artifacts_from=parent/'source' if mode != 'model' else None)
                self.assertTrue(all(row['status'] == 'PASS' for row in report['evidence'] if row['p'] == expected and (mode != 'performance' or row['layer'] == 'real_performance')), 'actual_success_demoted')

    def test_source_change_fails_run_cli_and_refuses_artifact_handoff(self):
        import io
        from contextlib import redirect_stdout
        trial = self.api()
        for mode in ('offline', 'model', 'performance', 'native', 'history'):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                parent = Path(directory).resolve(); os.chmod(parent, 0o700)
                root = parent / ('native-' + 'a'*32 if mode == 'native' else 'run')
                manifest = {'head': 'a'*40, 'dirty': True, 'sha256': 'a'*64}
                def command(command, owned, **kwargs):
                    return {'command': list(command), 'status': 'PASS', 'limitations': []}
                def actual(mode, owned, source):
                    for name in ('state/privacy', 'state/privacy/model-cache'):
                        (owned.root / name).mkdir(mode=0o700)
                    artifact = owned.root / 'state/privacy/model-cache/fixture'
                    artifact.write_bytes(b'fixture'); artifact.chmod(0o600)
                    receipt = {'version': 1, **trial.hash_files(owned.root, [str(artifact.relative_to(owned.root))])}
                    owned.write('artifacts.json', receipt)
                    owned.write('helper-measurements.json', {'status': 'PASS', 'joined': True})
                    return {'command': ['fixed-trial'], 'status': 'PASS', 'limitations': [],
                            'artifact_sha256': receipt['sha256'], 'measurements': {'status': 'PASS', 'joined': True},
                            'receipt': {'complete': True}, 'artifact_files': receipt['files']}
                from scripts.privacy_trial import native
                # Only actual-mode boundaries are doubled; run/report/CLI and
                # handoff validation use the real private filesystem code.
                actual_run = trial.run
                argv = ['trial', '--mode', mode, '--run-root', str(root)]
                if mode in ('native', 'performance'):
                    argv += ['--artifacts-from', str(parent/'source')]
                with patch.object(trial, 'toolchain', return_value={}), \
                     patch.object(trial, 'source_identity', side_effect=[manifest, dict(manifest, sha256='b'*64)]), \
                     patch.object(trial, 'OFFLINE', [('component', ('fixed-test',))]), \
                     patch.object(trial, 'run_command', side_effect=command), \
                     patch.object(trial, 'artifact_mode', side_effect=actual), \
                     patch.object(native, 'native_mode', side_effect=lambda owned, manifest, source: actual('native', owned, source)), \
                     patch.object(trial, 'import_artifacts'), \
                     patch.object(sys, 'argv', argv), \
                     patch.object(trial, 'run', side_effect=lambda mode, root, **kwargs: actual_run(mode, root, parent=parent, **kwargs)), \
                     redirect_stdout(io.StringIO()) as output:
                    exit_code = trial.main()
                self.assertTrue(exit_code == 1, 'source_change_cli_zero')
                self.assertTrue(output.getvalue().strip() == 'privacy_trial_fail', 'source_change_cli_code')
                report = trial.read_private_json(root/'evidence.json', root)
                self.assertTrue(report['status'] == 'FAIL', 'source_change_run_not_failed')
                self.assertTrue(all(r['status'] == 'FAIL' for r in report['results']), 'source_change_result_not_failed')
                self.assertTrue(all(r['status'] == 'FAIL' for r in report['evidence'] if r['command']), 'source_change_row_not_failed')
                self.assertTrue(all(not r.get('measurements') and not r.get('artifact_sha256') for r in report['results']), 'source_change_proof_retained')
                self.assertTrue(all(not r.get('receipt') and not r.get('artifact_files') for r in report['results']), 'source_change_native_proof_retained')
                self.assertTrue(report['source_unchanged'] is False and 'source_changed_during_run' in report['limitations'], 'source_change_attribution_retained')
                self.assertTrue(all(not r['artifact_sha256'] for r in report['evidence']), 'source_change_row_artifact_retained')
                if mode != 'offline':
                    self.assertTrue((root/'artifacts.json').is_file(), 'unowned_receipt_deleted')
                    with self.assertRaises(trial.Unsafe) as refused:
                        trial.import_artifacts(root, None, parent=parent, validate_only=True)
                    self.assertTrue(str(refused.exception) == 'source_changed_during_run', 'source_change_handoff_code')
                    with trial.claim(parent/'target', parent=parent) as target:
                        with self.assertRaises(trial.Unsafe):
                            trial.import_artifacts(root, target, parent=parent)
                        self.assertTrue(not list(target.root.iterdir()), 'source_change_handoff_wrote')

    def test_artifact_success_requires_full_measured_matrix(self):
        trial = self.api()
        phase = {'masking_ns': [10]*20, 'model_wait_ns': [3]*20,
                 'local_excluding_model_wait_ns': [7]*20,
                 'mask_p50_ns': 10, 'mask_p95_ns': 10,
                 'model_wait_p50_ns': 3, 'model_wait_p95_ns': 3,
                 'local_p50_ns': 7, 'local_p95_ns': 7}
        report = {'accuracy_passed': 4, 'model_only_engine_mask': True,
                  'history_diagnostics': {'units':8, 'detected_units':8, 'accepted_units':8, 'filtered_units':0, 'unmasked_units':0, 'detected_unmasked_units':0, 'accepted_unmasked_units':0, 'exact_person_units':8, 'marker_overlap_units':0},
                  'model_person_recognition': {name: {'detected': 12, 'missed': 8, 'accepted': 12, 'filtered': 0} for name in ('process_cold', 'process_warm_cache_miss', 'cache_hit')}, 'model_unloaded_joined': True,
                  'rules_8mib_passed': True, 'history_messages': 8, 'history_texts_SUBMITTED': 3, 'history_cache_no_submission': True,
                  'cache_no_submission': True, 'cancel_acknowledged': True,
                  'joined': True, 'concurrency': 8, 'concurrent_completed': 8, 'concurrent_finished': 8,
                  'helper_sampling_scope':'load_runtime_until_planned_unload','rss_failures':None,
                  'completed_requests': 60, 'cache_resets':40, 'rss_failure_codes':None,
                  'disabled_no_submission': True, 'process_cold_loads': 20,
                  'trial_host_rss': {'baseline_kib': 64, 'final_kib': 72, 'peak_kib': 80, 'samples': 3, 'code': 'sampled_workload_and_joins'},
                  'helper_load_ms': [2]*21, 'helper_load_p50_ms': 2, 'helper_load_p95_ms': 2,
                  'process_cold_ms': [4]*20, 'process_cold_p50_ms': 4, 'process_cold_p95_ms': 4,
                  'cold_ms': [2]*20, 'cold_p50_ms': 2, 'cold_p95_ms': 2,
                  'warm_ms': [0]*20, 'warm_p50_ms': 0, 'warm_p95_ms': 0, 'peak_rss_kib': 128,
                  'load_peak_rss_kib': 128, 'load_rss_samples': 2,
                  'runtime_rss_samples': 2, 'rss_code': 'sampled_load_and_runtime',
                  'rules_local': {**phase, 'model_wait_ns': [0]*20, 'local_excluding_model_wait_ns': [10]*20,
                                  'model_wait_p50_ns': 0, 'model_wait_p95_ns': 0, 'local_p50_ns': 10, 'local_p95_ns': 10},
                  'rules_model_process_cold_local': phase, 'rules_model_process_warm_cache_miss_local': phase, 'rules_model_cache_hit_local': phase}
        report['disabled_local'] = report['rules_local']
        self.assertTrue(trial.complete_matrix(report), 'full_matrix_rejected')
        for key in ('accuracy_passed', 'model_unloaded_joined', 'load_peak_rss_kib', 'runtime_rss_samples', 'disabled_no_submission', 'process_cold_loads', 'trial_host_rss', 'model_only_engine_mask', 'model_person_recognition'):
            bad = dict(report); bad[key] = None
            self.assertTrue(not trial.complete_matrix(bad), 'incomplete_matrix_promoted')
        bad = dict(report); bad['rules_model_process_warm_cache_miss_local'] = dict(phase, local_excluding_model_wait_ns=[9]*20)
        self.assertTrue(not trial.complete_matrix(bad), 'stats_not_exact')

    def test_command_joins_descendant_after_success_failure_and_timeout(self):
        trial = self.api()
        for outcome in ('0', '7', 'timeout', 'cancel'):
            with self.subTest(outcome=outcome), tempfile.TemporaryDirectory() as directory:
                parent = Path(directory).resolve(); os.chmod(parent, 0o700)
                # The descendant owns a pipe writer. EOF, not elapsed time or a
                # vanished PID, proves it stopped holding that resource.
                with trial.claim(parent / 'run', parent=parent) as owned:
                    fifo = owned.root / 'joined.pipe'; os.mkfifo(fifo, 0o600)
                    reader = os.open(fifo, os.O_RDONLY | os.O_NONBLOCK)
                    code = ("import os,subprocess,sys,time; "
                            "p=subprocess.Popen([sys.executable,'-c',"
                            "'import os,sys,time; f=open(sys.argv[1],\\\"wb\\\",buffering=0); f.write(b\\\"x\\\"); time.sleep(20)',sys.argv[1]]); "
                            "time.sleep(.25); " + ('time.sleep(20)' if outcome in ('timeout', 'cancel') else 'sys.exit(' + outcome + ')'))
                    try:
                        if outcome == 'cancel':
                            select = trial.select.select
                            def interrupt(*args):
                                select(args[0], [], [], .8)
                                raise KeyboardInterrupt
                            with patch.object(trial.select, 'select', side_effect=interrupt), self.assertRaises(trial.Unsafe):
                                trial.run_command((sys.executable, '-c', code, str(fifo)), owned, timeout=5)
                        elif outcome == 'timeout':
                            with self.assertRaises(trial.Unsafe):
                                trial.run_command((sys.executable, '-c', code, str(fifo)), owned, timeout=.8)
                        else:
                            result = trial.run_command((sys.executable, '-c', code, str(fifo)), owned, timeout=5)
                            self.assertTrue(result['exit_code'] == int(outcome), 'exit_code')
                        self.assertTrue(os.read(reader, 1) == b'x', 'descendant_not_started')
                        deadline = time.monotonic() + 2
                        joined = False
                        while time.monotonic() < deadline:
                            try:
                                joined = os.read(reader, 1) == b''
                            except BlockingIOError:
                                pass
                            if joined: break
                            time.sleep(.01)
                        self.assertTrue(joined, 'owned_descendant_pipe_not_joined')
                    finally:
                        os.close(reader)

    def api(self):
        spec = importlib.util.find_spec('scripts.privacy_trial.trial')
        self.assertTrue(spec is not None, 'harness_missing')
        from scripts.privacy_trial import trial
        return trial

    def test_missing_and_reused_roots_do_not_write_or_execute(self):
        trial = self.api()
        with tempfile.TemporaryDirectory() as directory:
            parent = Path(directory).resolve()
            os.chmod(parent, 0o700)
            before = set(parent.iterdir())
            with patch.object(trial, 'run_command') as execute:
                for root in (None, Path.home(), Path('/'), parent, parent / '..' / 'escape'):
                    with self.assertRaises(trial.Unsafe):
                        trial.run('offline', root, parent=parent)
                self.assertTrue(execute.call_count == 0, 'guard_executed')
            self.assertTrue(set(parent.iterdir()) == before, 'guard_wrote')

    def test_symlink_and_public_parent_refused(self):
        trial = self.api()
        with tempfile.TemporaryDirectory() as directory:
            parent = Path(directory).resolve()
            os.chmod(parent, 0o700)
            link = parent / 'link'
            link.symlink_to(parent, target_is_directory=True)
            for root in (link / 'run', link):
                with self.assertRaises(trial.Unsafe):
                    trial.claim(root, parent=parent)
            os.chmod(parent, 0o777)
            with self.assertRaises(trial.Unsafe):
                trial.claim(parent / 'run', parent=parent)

    def test_exclusive_claim_private_environment_and_reuse(self):
        trial = self.api()
        with tempfile.TemporaryDirectory() as directory:
            parent = Path(directory).resolve()
            os.chmod(parent, 0o700)
            root = parent / 'run'
            with trial.claim(root, parent=parent) as owned:
                env = owned.environment()
                self.assertTrue(Path(env['HOME']).is_relative_to(root), 'home_escape')
                self.assertTrue('OPENAI_API_KEY' not in env, 'credential_inherited')
                self.assertTrue(root.stat().st_mode & 0o777 == 0o700, 'mode')
            with self.assertRaises(trial.Unsafe):
                trial.claim(root, parent=parent)

    def source_git(self, root, *args):
        result = subprocess.run(('git', '-C', str(root), *args),
                                env={'PATH': os.environ.get('PATH', '/usr/bin:/bin'),
                                     'GIT_CONFIG_GLOBAL': '/dev/null', 'GIT_CONFIG_NOSYSTEM': '1',
                                     'LC_ALL': 'C'},
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=10)
        self.assertEqual(result.returncode, 0, 'temporary_git_failed')
        return result.stdout

    def source_repo(self, root, alias=True):
        self.source_git(root, 'init', '-q')
        target = root / 'scripts/release'
        target.mkdir(parents=True)
        (target / 'fixture.py').write_bytes(b'first target source')
        link = root / 'apps/gui/macos/ci_scripts/release'
        link.parent.mkdir(parents=True)
        if alias:
            link.symlink_to('../../../../scripts/release', target_is_directory=True)
        self.source_git(root, 'add', '.')
        self.source_git(root, '-c', 'user.name=fixture', '-c', 'user.email=fixture@example.invalid',
                        '-c', 'commit.gpgsign=false', 'commit', '-qm', 'source fixture')
        return link, target

    def test_source_identity_regular_manifest_remains_compatible(self):
        trial = self.api()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            self.source_repo(root, alias=False)
            (root / 'feature.py').write_bytes(b'dirty feature')
            with patch.object(trial, 'SOURCE', root):
                manifest = trial.source_identity()
            expected = trial.hash_files(root, ['feature.py', 'scripts/release/fixture.py'])
            self.assertEqual(manifest['files'], expected['files'], 'regular_rows_changed')
            self.assertEqual(set(manifest), {'files', 'sha256', 'head', 'dirty', 'scope', 'deleted'})
            self.assertEqual(manifest['sha256'], trial.digest(json.dumps(
                {'files': expected['files'], 'deleted': ['']}, sort_keys=True, separators=(',', ':')).encode()))
            self.assertEqual(manifest['scope'], 'git cached + nonignored untracked regular files; deleted paths listed separately')

    def test_source_identity_accepts_only_canonical_tracked_release_alias_and_binds_target(self):
        trial = self.api()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            link, target = self.source_repo(root)
            with patch.object(trial, 'SOURCE', root):
                try:
                    first = trial.source_identity()
                except trial.Unsafe:
                    self.fail('canonical_tracked_source_alias_refused')
                link_row = next(row for row in first['files'] if row['path'] == str(link.relative_to(root)))
                self.assertEqual(link_row, {'path': 'apps/gui/macos/ci_scripts/release',
                                 'sha256': trial.digest(b'../../../../scripts/release'),
                                 'bytes': len(b'../../../../scripts/release'), 'executable': False})
                self.assertTrue(any(row['path'] == 'scripts/release/fixture.py' for row in first['files']), 'target_source_omitted')
                (target / 'fixture.py').write_bytes(b'changed target source')
                second = trial.source_identity()
            self.assertNotEqual(first['sha256'], second['sha256'], 'target_change_not_bound')
            self.assertEqual(link_row, next(row for row in second['files'] if row['path'] == link_row['path']))
            self.assertEqual(set(first), {'files', 'sha256', 'head', 'dirty', 'scope', 'deleted'})

    def test_source_identity_rejects_changed_untracked_or_wrong_git_type_alias(self):
        trial = self.api()
        for variant in ('changed', 'staged_changed', 'untracked', 'regular', 'index_only'):
            with self.subTest(variant=variant), tempfile.TemporaryDirectory() as directory:
                root = Path(directory).resolve()
                link, target = self.source_repo(root, alias=variant != 'index_only')
                if variant in ('changed', 'staged_changed'):
                    link.unlink(); (root / 'scripts/other').mkdir()
                    link.symlink_to('../../../../scripts/other', target_is_directory=True)
                    if variant == 'staged_changed': self.source_git(root, 'add', str(link.relative_to(root)))
                elif variant == 'untracked':
                    self.source_git(root, 'rm', '--cached', str(link.relative_to(root)))
                elif variant == 'regular':
                    link.unlink(); link.write_bytes(b'../../../../scripts/release')
                    self.source_git(root, 'add', str(link.relative_to(root)))
                else:
                    link.symlink_to('../../../../scripts/release', target_is_directory=True)
                    self.source_git(root, 'add', str(link.relative_to(root)))
                with patch.object(trial, 'SOURCE', root), self.assertRaises(trial.Unsafe):
                    trial.source_identity()

    def test_source_identity_refuses_missing_external_or_nondirectory_alias_target(self):
        trial = self.api()
        for variant in ('missing', 'external', 'file'):
            with self.subTest(variant=variant), tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as outside:
                root = Path(directory).resolve()
                link, target = self.source_repo(root)
                shutil.rmtree(target)
                if variant == 'external': target.symlink_to(Path(outside).resolve(), target_is_directory=True)
                elif variant == 'file': target.write_bytes(b'not a directory')
                with patch.object(trial, 'SOURCE', root), self.assertRaises(trial.Unsafe):
                    trial.source_identity()

    def test_source_identity_and_artifact_hash_reject_unknown_links(self):
        trial = self.api()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            link, target = self.source_repo(root)
            with self.assertRaises(trial.Unsafe):
                trial.hash_files(root, [str(link.relative_to(root))])
            unknown = root / 'unknown-alias'
            unknown.symlink_to('scripts/release', target_is_directory=True)
            with patch.object(trial, 'SOURCE', root), self.assertRaises(trial.Unsafe):
                trial.source_identity()
            with self.assertRaises(trial.Unsafe):
                trial.hash_files(root, ['unknown-alias'])

    def test_source_manifest_binds_dirty_bytes(self):
        trial = self.api()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'feature.go').write_bytes(b'first')
            one = trial.hash_files(root, ['feature.go'])
            (root / 'feature.go').write_bytes(b'second')
            two = trial.hash_files(root, ['feature.go'])
            self.assertTrue(one['sha256'] != two['sha256'], 'dirty_not_bound')
            self.assertTrue(len(one['files']) == 1, 'manifest_missing')

    def test_evidence_is_layered_and_unrun_is_not_pass(self):
        trial = self.api()
        rows = trial.evidence_rows('a' * 64)
        layers = {row['layer'] for row in rows if row['p'] == 'P07'}
        self.assertTrue(layers == {'component', 'relay', 'dispatcher_http', 'actual_helper_native'}, 'p07_layers')
        self.assertTrue(all(row['status'] == 'NOT_RUN' for row in rows), 'fabricated_pass')
        self.assertTrue(all({'p', 'layer', 'source_sha256', 'artifact_sha256', 'command', 'status', 'limitations'} <= row.keys() for row in rows), 'evidence_shape')

    def test_modes_closed_before_claim(self):
        trial = self.api()
        with patch.object(trial, 'claim') as claim:
            with self.assertRaises(trial.Unsafe):
                trial.run('unknown', Path('/forbidden'))
            self.assertTrue(claim.call_count == 0, 'unknown_claimed')

    def test_native_activation_fails_before_root_claim_or_business_process(self):
        trial=self.api()
        with patch.object(trial,'claim') as claim:
            for root,source in ((Path('/forbidden'),None),(Path('/forbidden/native-'+'a'*32),None)):
                with self.assertRaises(trial.Unsafe):trial.run('native',root,artifacts_from=source)
            with patch.dict(os.environ,{'GUI_C4_TRIAL_ROOT':'present'}):
                with self.assertRaises(trial.Unsafe):trial.run('native',Path('/forbidden')/('native-'+'a'*32),artifacts_from=Path('/source'))
            self.assertTrue(claim.call_count==0,'native_guard_claimed')

    def test_native_missing_handoff_proof_fails_without_creating_run(self):
        trial=self.api()
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700)
            source=parent/'source';source.mkdir(mode=0o700);root=parent/('native-'+'a'*32)
            with self.assertRaises((trial.Unsafe,OSError)):
                trial.run('native',root,parent=parent,artifacts_from=source)
            self.assertTrue(not root.exists(),'native_preflight_claimed')

    def test_native_runtime_failure_records_only_bounded_failure_not_pass(self):
        import json
        from scripts.privacy_trial import native
        trial=self.api()
        with tempfile.TemporaryDirectory() as directory:
            parent=Path(directory).resolve();os.chmod(parent,0o700);source=parent/'source';source.mkdir(mode=0o700)
            for name in ('state','state/privacy','state/privacy/model-cache'):(source/name).mkdir(mode=0o700)
            artifact=source/'state/privacy/model-cache/fixture';artifact.write_bytes(b'fixture');artifact.chmod(0o600)
            receipt={'version':1,**trial.hash_files(source,[str(artifact.relative_to(source))])}
            (source/'artifacts.json').write_text(json.dumps(receipt));(source/'artifacts.json').chmod(0o600)
            manifest={'head':'a'*40,'sha256':'a'*64,'dirty':True}
            with patch.object(trial,'toolchain',return_value={}),patch.object(trial,'source_identity',return_value=manifest),patch.object(native,'native_mode',side_effect=trial.Unsafe('native_probe_timeout')):
                result=trial.run('native',parent/('native-'+'a'*32),parent=parent,artifacts_from=source)
            self.assertTrue(result['status']=='FAIL' and all(row['status']=='FAIL' for row in result['evidence'] if row['p']=='P21'),'native_failure_promoted')

    def test_artifact_modes_invoke_production_package_trial_not_generic_stub(self):
        trial = self.api()
        self.assertTrue(callable(getattr(trial, 'artifact_command', None)), 'artifact_adapter_missing')
        for mode in ('model', 'performance'):
            command = trial.artifact_command(mode)
            self.assertTrue(command == ('go', 'test', './internal/privacy/pii', '-run', '^TestPrivacyActualHelperTrial$', '-count=1', '-timeout=37m' if mode == 'model' else '-timeout=12m'), 'wrong_production_entry')
        with self.assertRaises(trial.Unsafe):
            trial.artifact_command('offline')

    def test_handoff_rejects_symlinks_hardlinks_and_unknown_receipt_fields(self):
        trial = self.api()
        self.assertTrue(callable(getattr(trial, 'import_artifacts', None)), 'handoff_missing')
        with tempfile.TemporaryDirectory() as directory:
            parent = Path(directory).resolve()
            source, target = parent / 'source', parent / 'target'
            source.mkdir(mode=0o700)
            for name in ('state', 'state/privacy', 'state/privacy/model-cache'):
                (source / name).mkdir(mode=0o700)
            artifact = source / 'state/privacy/model-cache/synthetic.gguf'
            artifact.write_bytes(b'synthetic')
            artifact.chmod(0o600)
            with trial.claim(target, parent=parent) as owned:
                owned.mkdir('state')
                # No receipt must fail before importing anything.
                with self.assertRaises((trial.Unsafe, OSError)):
                    trial.import_artifacts(source, owned, parent=parent)
                self.assertTrue(not list((target / 'state').iterdir()), 'unverified_import')
                manifest = trial.hash_files(source, ['state/privacy/model-cache/synthetic.gguf'])
                import json
                receipt = {'version': 1, 'files': manifest['files'], 'sha256': manifest['sha256']}
                (source / 'artifacts.json').write_text(json.dumps(receipt))
                (source / 'artifacts.json').chmod(0o600)
                link = source / 'linked'
                os.link(artifact, link)
                with self.assertRaises(trial.Unsafe):
                    trial.import_artifacts(source, owned, parent=parent)
                link.unlink()
                artifact.unlink()
                artifact.symlink_to(source / 'artifacts.json')
                with self.assertRaises(trial.Unsafe):
                    trial.import_artifacts(source, owned, parent=parent)
                artifact.unlink()
                artifact.write_bytes(b'synthetic')
                artifact.chmod(0o600)
                receipt['body'] = 'forbidden'
                (source / 'artifacts.json').write_text(json.dumps(receipt))
                with self.assertRaises(trial.Unsafe):
                    trial.import_artifacts(source, owned, parent=parent)

    def test_handoff_copies_only_hash_bound_bytes_into_new_run(self):
        trial = self.api()
        import json
        with tempfile.TemporaryDirectory() as directory:
            parent = Path(directory).resolve()
            source = parent / 'source'
            source.mkdir(mode=0o700)
            for name in ('state', 'state/privacy', 'state/privacy/model-cache'):
                (source / name).mkdir(mode=0o700)
            artifact = source / 'state/privacy/model-cache/synthetic.gguf'
            artifact.write_bytes(b'synthetic')
            artifact.chmod(0o600)
            manifest = trial.hash_files(source, ['state/privacy/model-cache/synthetic.gguf'])
            receipt = {'version': 1, 'files': manifest['files'], 'sha256': manifest['sha256']}
            (source / 'artifacts.json').write_text(json.dumps(receipt))
            (source / 'artifacts.json').chmod(0o600)
            before=set(parent.iterdir())
            self.assertTrue(trial.import_artifacts(source,None,parent=parent,validate_only=True)==receipt['sha256'],'native_preflight_digest')
            self.assertTrue(set(parent.iterdir())==before,'native_preflight_wrote')
            with trial.claim(parent / 'target', parent=parent) as owned:
                owned.mkdir('state')
                sha = trial.import_artifacts(source, owned, parent=parent)
                copied = owned.root / manifest['files'][0]['path']
                self.assertTrue(sha == receipt['sha256'], 'handoff_digest')
                self.assertTrue(copied.read_bytes() == artifact.read_bytes(), 'handoff_bytes')
                self.assertTrue(copied.stat().st_ino != artifact.stat().st_ino, 'handoff_hardlinked')
                self.assertTrue(not (owned.root / 'artifacts.json').exists(), 'verification_proof_copied')


if __name__ == '__main__':
    unittest.main()
