import hashlib
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from scripts.release.build_macos import verify_download, validate_build_number
from scripts.release.contract import ReleaseError


class ToolchainTests(unittest.TestCase):
    def test_corrupt_download_is_never_accepted(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)/'download'
            path.write_bytes(b'wrong')
            with self.assertRaisesRegex(ReleaseError, 'toolchain_hash_mismatch'):
                verify_download(path, hashlib.sha256(b'official').hexdigest())

    def test_valid_download_and_invalid_build_numbers(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)/'download'
            path.write_bytes(b'official')
            verify_download(path, '6896191a14f6c66534bac457f50996b9330cd702cb6dbaae4c08d1d213e93d98')
        for text in ['0', '-1', '01', '1.0', '1;id', '1\n']:
            with self.subTest(text=text), self.assertRaises(ReleaseError):
                validate_build_number(text)
        self.assertEqual(validate_build_number('123'), '123')

    def test_low_sdk_is_rejected_before_build(self):
        from scripts.release import build_macos
        with self.assertRaisesRegex(ReleaseError, 'macos_sdk_too_old'):
            build_macos.validate_sdk_version('25.4')
        build_macos.validate_sdk_version('26.0')
        build_macos.validate_sdk_version('27.0')

    def test_tar_unpack_blocks_escape_and_preserves_valid_payload(self):
        import io
        import tarfile
        from scripts.release.build_macos import _unpack
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            archive=root/'test.tar.gz'
            with tarfile.open(archive,'w:gz') as tar:
                item=tarfile.TarInfo('package/bin/tool');item.size=3;item.mode=0o755
                tar.addfile(item,io.BytesIO(b'run'))
            _unpack(archive,root/'valid')
            self.assertEqual((root/'valid/package/bin/tool').read_bytes(),b'run')
            with tarfile.open(archive,'w:gz') as tar:
                item=tarfile.TarInfo('../outside');item.size=3
                tar.addfile(item,io.BytesIO(b'bad'))
            with self.assertRaisesRegex(ReleaseError,'toolchain_path_escape'):
                _unpack(archive,root/'invalid')
            self.assertFalse((root/'outside').exists())

    def test_cargo_version_is_checked_even_with_a_ready_rust_install(self):
        import json
        from scripts.release.build_macos import ensure_toolchains
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            entry={'version':'1.91.1','components':[]}
            manifest=root/'manifest.json';manifest.write_text(json.dumps({'rust':entry}))
            install=root/'tools/rust-1.91.1';(install/'bin').mkdir(parents=True)
            (install/'.ready').write_text(json.dumps(entry,sort_keys=True))
            for name,version in [('rustc','rustc 1.91.1'),('cargo','cargo 9.0.0')]:
                path=install/'bin'/name;path.write_text('#!/bin/sh\nprintf "%s\\n" "'+version+'"\n');path.chmod(0o755)
            with self.assertRaisesRegex(ReleaseError,'toolchain_version_mismatch'):
                ensure_toolchains(manifest,root/'tools')

    def test_wrong_source_is_rejected_before_downloading_tools(self):
        from unittest.mock import patch
        from scripts.release.build_macos import build_app
        from scripts.release.contract import parse_identity
        with tempfile.TemporaryDirectory() as tmp,patch('scripts.release.build_macos.subprocess.check_output',return_value='a'*40+'\n'),patch('scripts.release.build_macos.ensure_toolchains',side_effect=AssertionError('tools contacted')):
            with self.assertRaisesRegex(ReleaseError,'build_source_mismatch'):
                build_app(Path(tmp),parse_identity('0.1.0','b'*40),Path(tmp)/'out','1')

    def test_hosted_build_refuses_dirty_tracked_source_before_downloading_tools(self):
        import os
        from unittest.mock import patch
        from scripts.release.build_macos import build_app
        from scripts.release.contract import parse_identity
        with tempfile.TemporaryDirectory() as tmp:
            parent={'GITHUB_ACTIONS':'true','RUNNER_ENVIRONMENT':'github-hosted','SLUICE_CANDIDATE_SHA':'a'*40}
            with patch.dict(os.environ,parent,clear=True), \
                 patch('scripts.release.build_macos.subprocess.check_output',side_effect=['a'*40,' M tracked\n']), \
                 patch('scripts.release.build_macos.ensure_toolchains',side_effect=AssertionError('tools contacted')):
                with self.assertRaisesRegex(ReleaseError,'dirty'):
                    build_app(Path(tmp),parse_identity('0.1.0','a'*40),Path(tmp)/'out','1')

    def test_tauri_cli_normalizes_ci_without_changing_hosted_context(self):
        import os
        from unittest.mock import patch
        from scripts.release.build_macos import build_app
        from scripts.release.contract import parse_identity
        class ReachedTauri(Exception):pass
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','node','bun_root','bun_gui']}
            seen=[]
            def execute(args,**kwargs):
                seen.append((args,dict(kwargs['env'])))
                if args[1:4]==['run','tauri','build']:raise ReachedTauri()
            parent={'CI':'TRUE','GITHUB_ACTIONS':'true','RUNNER_ENVIRONMENT':'github-hosted','SLUICE_CANDIDATE_SHA':'a'*40,'PATH':'/usr/bin:/bin',
                    'APPLE_SIGNING_IDENTITY':'A'*40,'APPLE_CERTIFICATE_PASSWORD':'private-password',
                    'APPLE_CERTIFICATE_P12_BASE64':'private-container','ASC_PRIVATE_KEY_P8':'private-pem',
                    'GITHUB_TOKEN':'private-upload'}
            with patch.dict(os.environ,parent,clear=True),patch('scripts.release.build_macos.subprocess.check_output',side_effect=['a'*40,'','27.0']),patch('scripts.release.build_macos.ensure_toolchains',return_value=tools),patch('scripts.release.build_macos.verify_release',side_effect=AssertionError('hosted build ran regression tests')),patch('scripts.release.build_macos.subprocess.run',side_effect=execute):
                with self.assertRaises(ReachedTauri):
                    build_app(root,parse_identity('0.1.0','a'*40),root/'out','1')
                self.assertEqual(os.environ['CI'],'TRUE')
                self.assertEqual(os.environ['GITHUB_ACTIONS'],'true')
                self.assertEqual(os.environ['APPLE_SIGNING_IDENTITY'],'A'*40)
                self.assertEqual(os.environ['GITHUB_TOKEN'],'private-upload')
            tauri=next(env for args,env in seen if args[1:4]==['run','tauri','build'])
            self.assertEqual(tauri['CI'],'true')
            self.assertEqual(tauri['GITHUB_ACTIONS'],'true')
            for name in ['APPLE_SIGNING_IDENTITY','APPLE_CERTIFICATE_PASSWORD','APPLE_CERTIFICATE_P12_BASE64','ASC_PRIVATE_KEY_P8','GITHUB_TOKEN']:
                self.assertNotIn(name,tauri)
            self.assertTrue(all(env['CI']=='TRUE' for args,env in seen if args[1:4]!=['run','tauri','build']))

    def test_build_children_never_receive_updater_signing_secrets(self):
        import os
        from unittest.mock import patch
        from scripts.release.build_macos import build_app
        from scripts.release.contract import parse_identity
        class ReachedCoreBuild(Exception):pass
        secrets={'TAURI_SIGNING_PRIVATE_KEY':'PUBLIC-FIXTURE-UPDATER-KEY',
                 'TAURI_SIGNING_PRIVATE_KEY_PATH':'/private/fixture/updater.key',
                 'TAURI_SIGNING_PRIVATE_KEY_PASSWORD':'PUBLIC-FIXTURE-UPDATER-PASSWORD'}
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','node','bun_root','bun_gui']};children=[]
            def check_output(args,**kwargs):
                children.append((list(args),dict(kwargs.get('env',{}))))
                if args[:2]==['git','rev-parse']:return 'a'*40+'\n'
                if args[:2]==['git','status']:return ''
                if args[:2]==['git','show']:return '2026-01-01T00:00:00Z\n'
                if args[:2]==['xcrun','--sdk']:return '27.0\n'
                raise AssertionError(args)
            def execute(args,**kwargs):
                children.append((list(args),dict(kwargs.get('env',{}))))
                if args[1:4]==['run','tauri','build']:
                    (root/'out/cargo-target/aarch64-apple-darwin/release/bundle/macos/Sluice.app').mkdir(parents=True)
                elif args[0]==str(tools['go']) and args[1]=='build':
                    raise ReachedCoreBuild()
                return subprocess.CompletedProcess(args,0)
            parent={'CI':'TRUE','GITHUB_ACTIONS':'true','RUNNER_ENVIRONMENT':'github-hosted','SLUICE_CANDIDATE_SHA':'a'*40,'PATH':'/usr/bin:/bin',
                    'HTTPS_PROXY':'http://proxy.invalid:8080',**secrets}
            with patch.dict(os.environ,parent,clear=True), \
                 patch('scripts.release.build_macos.subprocess.check_output',side_effect=check_output), \
                 patch('scripts.release.build_macos.subprocess.run',side_effect=execute), \
                 patch('scripts.release.build_macos.ensure_toolchains',return_value=tools) as toolchains, \
                 patch('scripts.release.build_macos.guard_ort.prepare',return_value=object()), \
                 patch('scripts.release.build_macos.guard_ort.install_into_app'), \
                 patch('scripts.release.build_macos.guard_ort.write_app_resource'), \
                 patch('scripts.release.build_macos.guard_ort.write_overlay',return_value=root/'out/pins_overlay.json'), \
                 patch('scripts.release.build_macos.guard_ort.remove_overlay'), \
                 patch('scripts.release.build_macos.guard_ort.verify_app'):
                with self.assertRaises(ReachedCoreBuild):
                    build_app(root,parse_identity('0.1.0','a'*40),root/'out','1')
                contexts=[toolchains.call_args.kwargs['env'],*[env for _,env in children]]
                self.assertEqual([key for key in secrets if key in os.environ],list(secrets))
            commands=[[str(arg) for arg in args] for args,_ in children]
            for env in contexts:
                for key in secrets:self.assertNotIn(key,env)
                self.assertEqual(env['HTTPS_PROXY'],parent['HTTPS_PROXY'])
                self.assertEqual(env['GITHUB_ACTIONS'],'true')
            self.assertEqual(sum('install' in args for args in commands),2)
            self.assertTrue(any(args[0]==str(tools['go']) and 'build' in args for args in commands))
            self.assertTrue(any(args[1:4]==['run','tauri','build'] for args in commands))

    def test_toolchain_commands_never_receive_updater_signing_secrets(self):
        import os
        import shutil
        import zipfile
        from unittest.mock import patch
        from scripts.release.build_macos import ensure_toolchains
        secrets={'TAURI_SIGNING_PRIVATE_KEY':'PUBLIC-FIXTURE-UPDATER-KEY',
                 'TAURI_SIGNING_PRIVATE_KEY_PATH':'/private/fixture/updater.key',
                 'TAURI_SIGNING_PRIVATE_KEY_PASSWORD':'PUBLIC-FIXTURE-UPDATER-PASSWORD'}
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);archive=root/'bun.zip'
            with zipfile.ZipFile(archive,'w') as bundle:
                item=zipfile.ZipInfo('bun-darwin-aarch64/bun');item.external_attr=0o755<<16
                bundle.writestr(item,b'#!/bin/sh\nprintf "1.2.3\\n"\n')
            rust={'version':'1.91.1','components':[]}
            bun={'version':'1.2.3','url':'https://example.invalid/bun.zip','sha256':hashlib.sha256(archive.read_bytes()).hexdigest()}
            manifest=root/'manifest.json';manifest.write_text(json.dumps({'rust':rust,'bun':bun}))
            install=root/'tools/rust-1.91.1';(install/'bin').mkdir(parents=True)
            (install/'.ready').write_text(json.dumps(rust,sort_keys=True))
            for name,version in [('rustc','rustc 1.91.1'),('cargo','cargo 1.91.1')]:
                path=install/'bin'/name;path.write_text('#!/bin/sh\nprintf "'+version+'\\n"\n');path.chmod(0o755)
            logged=[];checked=[];native=subprocess.check_output
            def check_output(args,**kwargs):
                checked.append(dict(kwargs['env']));return native(args,**kwargs)
            def run_logged(args,**kwargs):
                logged.append(dict(kwargs['env']))
                if args[0]=='/usr/bin/curl':shutil.copy2(archive,args[args.index('--output')+1])
                return subprocess.CompletedProcess(args,0)
            parent={'PATH':'/usr/bin:/bin','HTTPS_PROXY':'http://proxy.invalid:8080',**secrets}
            with patch.dict(os.environ,parent,clear=True), \
                 patch('scripts.release.build_macos._run_logged',side_effect=run_logged), \
                 patch('scripts.release.build_macos.subprocess.check_output',side_effect=check_output):
                tools=ensure_toolchains(manifest,root/'tools')
                self.assertEqual([key for key in secrets if key in os.environ],list(secrets))
            self.assertEqual(tools['bun'],(root/'tools/bun-1.2.3/bun').resolve())
            # One download, then rustc, bun and cargo version probes.
            self.assertEqual(len(logged),1);self.assertEqual(len(checked),3)
            for env in [*logged,*checked]:
                for key in secrets:self.assertNotIn(key,env)
                self.assertEqual(env['HTTPS_PROXY'],parent['HTTPS_PROXY'])

    def test_code_signature_inspection_never_receives_updater_signing_secrets(self):
        import os
        import struct
        from unittest.mock import patch
        from scripts.release.build_macos import code_sha256
        secrets={'TAURI_SIGNING_PRIVATE_KEY':'PUBLIC-FIXTURE-UPDATER-KEY',
                 'TAURI_SIGNING_PRIVATE_KEY_PATH':'/private/fixture/updater.key',
                 'TAURI_SIGNING_PRIVATE_KEY_PASSWORD':'PUBLIC-FIXTURE-UPDATER-PASSWORD'}
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'payload'
            path.write_bytes(struct.pack('<8I',0xfeedfacf,0x100000c,0,2,1,16,0,0)
                             +struct.pack('<2I',0x1d,16)+b'\0'*8)
            parent={'PATH':'/usr/bin:/bin','HTTPS_PROXY':'http://proxy.invalid:8080',**secrets}
            with patch.dict(os.environ,parent,clear=True), \
                 patch('scripts.release.build_macos.subprocess.run',return_value=subprocess.CompletedProcess([],0)) as run:
                self.assertEqual(len(code_sha256(path)),64)
                child=dict(run.call_args.kwargs['env'])
            for key in secrets:self.assertNotIn(key,child)
            self.assertEqual(child['HTTPS_PROXY'],parent['HTTPS_PROXY'])

    def test_logged_children_copy_environment_without_updater_secrets(self):
        import io
        import os
        from unittest.mock import patch
        from scripts.release import build_macos
        secrets={'TAURI_SIGNING_PRIVATE_KEY':'PUBLIC-FIXTURE-UPDATER-KEY',
                 'TAURI_SIGNING_PRIVATE_KEY_PATH':'/private/fixture/updater.key',
                 'TAURI_SIGNING_PRIVATE_KEY_PASSWORD':'PUBLIC-FIXTURE-UPDATER-PASSWORD'}
        class Process:
            pid=43210
            def wait(self,*args,**kwargs):return 0
        parent={'PATH':'/usr/bin:/bin','HTTPS_PROXY':'http://proxy.invalid:8080',**secrets}
        with patch.dict(os.environ,parent,clear=True), \
             patch.object(build_macos.subprocess,'Popen',return_value=Process()) as popen:
            build_macos._run_logged(['/bin/true'],stdout=io.StringIO())
            inherited=dict(popen.call_args.kwargs['env'])
            build_macos._run_logged(['/bin/true'],env=dict(parent),stdout=io.StringIO())
            explicit=dict(popen.call_args.kwargs['env'])
            self.assertEqual({key:os.environ[key] for key in secrets},secrets)
        for env in [inherited,explicit]:
            for key in secrets:self.assertNotIn(key,env)
            self.assertEqual(env['HTTPS_PROXY'],parent['HTTPS_PROXY'])

    def test_node_archive_installs_runtime_and_rechecks_cached_version(self):
        import io
        import json
        import shutil
        import subprocess
        import tarfile
        from unittest.mock import patch
        from scripts.release.build_macos import ensure_toolchains
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);archive=root/'node.tar.gz'
            data=b'#!/bin/sh\nprintf "v24.6.0\\n"\n'
            with tarfile.open(archive,'w:gz') as tar:
                item=tarfile.TarInfo('node-v24.6.0-darwin-arm64/bin/node')
                item.size=len(data);item.mode=0o755;tar.addfile(item,io.BytesIO(data))
            rust={'version':'1.91.1','components':[]}
            node={'version':'24.6.0','url':'https://nodejs.org/dist/v24.6.0/node.tar.gz','sha256':hashlib.sha256(archive.read_bytes()).hexdigest()}
            manifest=root/'manifest.json';manifest.write_text(json.dumps({'rust':rust,'node':node}))
            install=root/'tools/rust-1.91.1';(install/'bin').mkdir(parents=True)
            (install/'.ready').write_text(json.dumps(rust,sort_keys=True))
            for name in ['rustc','cargo']:
                p=install/'bin'/name;p.write_text('#!/bin/sh\nprintf "'+name+' 1.91.1\\n"\n');p.chmod(0o755)
            native_run=subprocess.run
            def download(args,**kwargs):
                if args[0]=='/usr/bin/curl':
                    shutil.copy2(archive,args[args.index('--output')+1])
                    return subprocess.CompletedProcess(args,0)
                return native_run(args,**kwargs)
            with patch('scripts.release.build_macos._run_logged',side_effect=download):
                tools=ensure_toolchains(manifest,root/'tools')
            self.assertEqual(tools['node'],(root/'tools/node-24.6.0/bin/node').resolve())
            tools['node'].write_text('#!/bin/sh\nprintf "v99.0.0\\n"\n')
            with self.assertRaisesRegex(ReleaseError,'toolchain_version_mismatch'):
                ensure_toolchains(manifest,root/'tools')

    def test_cloud_regression_gate_continues_after_a_failure_and_fails_aggregate(self):
        import contextlib
        import io
        import subprocess
        from unittest.mock import patch
        from scripts.release import build_macos
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','bun_root','bun_gui']};seen=[]
            def execute(args,**kwargs):
                seen.append([str(a) for a in args])
                if 'vitest' in args:
                    kwargs['stdout'].write('private diagnostic sentinel\n')
                    raise subprocess.CalledProcessError(1,args)
                kwargs['stdout'].write('fixture gate output\n')
                return subprocess.CompletedProcess(args,0)
            output=io.StringIO()
            with patch.object(build_macos,'_run_logged',side_effect=execute), \
                 contextlib.redirect_stdout(output):
                with self.assertRaisesRegex(ReleaseError,'release_regression_failed'):
                    build_macos.verify_release(root,tools,root/'verify',{})
            self.assertTrue(any('--locked' in args for args in seen))
            rust=next(args for args in seen if str(root/'cargo')==args[0])
            self.assertEqual(rust[-2:],['--','--test-threads=1'])
            # The failure is collected, not allowed to hide later gates.
            for entry in ('fast','integration','platform'):
                self.assertTrue(any(args[-1]==entry for args in seen),entry)
            self.assertFalse((root/'verify/verification.json').exists())
            self.assertIn('release_gate gui-tests FAIL exit=1',output.getvalue())
            self.assertNotIn('private diagnostic sentinel',output.getvalue())

    def test_long_gate_emits_safe_progress_and_stops_after_success_or_failure(self):
        import contextlib
        import io
        import subprocess
        import sys
        import threading
        from unittest.mock import patch
        from scripts.release import build_macos
        native_run=subprocess.run
        for exit_code in (0,3):
            with self.subTest(exit_code=exit_code),tempfile.TemporaryDirectory() as tmp:
                root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','bun_root','bun_gui']}
                running=threading.Event();started=[]
                class Progress(io.StringIO):
                    def write(self,text):
                        if ' RUNNING' in text:running.set()
                        return super().write(text)
                class RecordedThread(threading.Thread):
                    def start(self):
                        started.append(self);super().start()
                def execute(args,**kwargs):
                    if 'vue-tsc' in args:
                        # Only let the gate finish once the harness has really reported
                        # progress; a fixed child sleep would make that a timing race.
                        self.assertTrue(running.wait(10),'gui-types emitted no RUNNING heartbeat')
                        return native_run([sys.executable,'-c',
                            'print("private-child-output"); raise SystemExit('+str(exit_code)+')'],
                            stdout=kwargs['stdout'],stderr=subprocess.STDOUT,check=True,timeout=30)
                    kwargs['stdout'].write('fixture gate output\n')
                    return subprocess.CompletedProcess(args,0)
                output=Progress()
                with patch.object(threading,'Thread',RecordedThread), \
                     patch.object(build_macos,'GATE_HEARTBEAT_SECONDS',0.02,create=True), \
                     patch.object(build_macos,'_run_logged',side_effect=execute), \
                     contextlib.redirect_stdout(output):
                    if exit_code:
                        with self.assertRaisesRegex(ReleaseError,'release_regression_failed'):
                            build_macos.verify_release(root,tools,root/'verify',{})
                    else:
                        build_macos.verify_release(root,tools,root/'verify',{})
                    completed=output.getvalue()
                self.assertTrue(started)
                self.assertEqual([t.name for t in started if t.is_alive()],[])
                self.assertIn('release_gate gui-types RUNNING',completed)
                self.assertNotIn('private-child-output',completed)
                self.assertIn('release_gate gui-types '+('FAIL exit=3' if exit_code else 'PASS'),completed)

    def test_go_modules_are_prepared_before_offline_rust_fixtures(self):
        import subprocess
        from unittest.mock import patch
        from scripts.release.build_macos import verify_release
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','bun_root','bun_gui']};seen=[]
            def execute(args,**kwargs):
                seen.append([str(a) for a in args])
                kwargs['stdout'].write('fixture gate output\n')
                return subprocess.CompletedProcess(args,0)
            with patch('scripts.release.build_macos._run_logged',side_effect=execute):
                verify_release(root,tools,root/'verify',{})
            download=[str(root/'go'),'mod','download']
            rust=next(args for args in seen if args[0]==str(root/'cargo'))
            self.assertIn(download,seen)
            self.assertLess(seen.index(download),seen.index(rust))

    def test_regression_children_use_standard_umask(self):
        import subprocess
        from unittest.mock import patch
        from scripts.release.build_macos import verify_release
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','bun_root','bun_gui']};masks=[]
            def execute(args,**kwargs):
                masks.append(kwargs.get('umask'))
                kwargs['stdout'].write('fixture gate output\n')
                return subprocess.CompletedProcess(args,0)
            with patch('scripts.release.build_macos._run_logged',side_effect=execute):
                verify_release(root,tools,root/'verify',{})
            self.assertTrue(masks)
            self.assertTrue(all(mask==0o022 for mask in masks))

    def test_regression_children_share_explicit_private_go_caches(self):
        import stat
        import subprocess
        from unittest.mock import patch
        from scripts.release.build_macos import verify_release
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','bun_root','bun_gui']};envs=[]
            def execute(args,**kwargs):
                envs.append(kwargs['env'])
                kwargs['stdout'].write('fixture gate output\n')
                return subprocess.CompletedProcess(args,0)
            with patch('scripts.release.build_macos._run_logged',side_effect=execute):
                verify_release(root,tools,root/'verify',{})
            for key in ('GOMODCACHE','GOCACHE'):
                paths={env[key] for env in envs}
                self.assertEqual(len(paths),1)
                cache=Path(paths.pop())
                self.assertTrue(cache.is_dir())
                self.assertEqual(stat.S_IMODE(cache.stat().st_mode),0o700)

    def test_cloud_regression_runs_all_non_race_gates_with_no_release_defines(self):
        import subprocess
        from unittest.mock import patch
        from scripts.release.build_macos import verify_release
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','bun_root','bun_gui']};seen=[]
            def execute(args,**kwargs):
                seen.append((args,dict(kwargs['env'])))
                kwargs['stdout'].write('fixture gate output\n')
                return subprocess.CompletedProcess(args,0)
            with patch('scripts.release.build_macos._run_logged',side_effect=execute):
                proof=verify_release(root,tools,root/'verify',{'CGO_ENABLED':'0','ROUTER_VERSION':'0.1.0','ROUTER_COMMIT':'a'*40,'GOMAXPROCS':'64'})
            self.assertEqual([g['name'] for g in proof['gates']],['rust-ffi','gui-types','gui-build','rust-tests','gui-tests','release-python','go-fast','go-integration','go-platform'])
            self.assertFalse(any('race' in arg for args,env in seen for arg in args))
            self.assertTrue(all(env['CGO_ENABLED']=='1' for args,env in seen))
            self.assertTrue(all(env['GOMAXPROCS']=='64' for args,env in seen))
            self.assertTrue(all('ROUTER_VERSION' not in env for _,env in seen))

    def test_regression_children_never_inherit_distribution_credentials(self):
        import subprocess
        from unittest.mock import patch
        from scripts.release.build_macos import verify_release
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','bun_root','bun_gui']};seen=[]
            env={'ASC_PRIVATE_KEY_P8':'private-pem','APPLE_CERTIFICATE_P12_BASE64':'container',
                 'APPLE_CERTIFICATE_PASSWORD':'password','GITHUB_TOKEN':'github',
                 'HTTPS_PROXY':'http://proxy.example:8080','PATH':'/usr/bin:/bin'}
            def execute(args,**kwargs):
                kwargs['stdout'].write('fixture gate output\n')
                seen.append(kwargs['env']);return subprocess.CompletedProcess(args,0)
            with patch('scripts.release.build_macos._run_logged',side_effect=execute):
                verify_release(root,tools,root/'verify',env)
            for child in seen:
                self.assertEqual(child['HTTPS_PROXY'],env['HTTPS_PROXY'])
                self.assertTrue(all(k not in child for k in env if k not in ['HTTPS_PROXY','PATH']))

    def test_go_timeout_headline_survives_large_stacks_without_arbitrary_panics(self):
        import contextlib
        import io
        from scripts.release.build_macos import _gate_diagnostics
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'gate.log'
            log.write_text('panic: test timed out after 10m0s\n'
                'panic: private-panic-sentinel\n'
                'panic: test timed out after 10m0s private-duration-sentinel\n'
                +('x'*5000+'panic: test timed out after 1h0m0s\n')
                +('\t/private/fixture.go:42 +0x10\n'*2500))
            output=io.StringIO()
            with contextlib.redirect_stdout(output):
                _gate_diagnostics(log,{})
            value=output.getvalue()
            self.assertIn('panic: test timed out after 10m0s',value)
            self.assertIn('fixture.go:42',value)
            self.assertNotIn('private-panic-sentinel',value)
            self.assertNotIn('private-duration-sentinel',value)
            self.assertNotIn('1h0m0s',value)
            self.assertLess(len(value),8300)

    def test_failed_gate_reports_only_bounded_redacted_diagnostics(self):
        import contextlib
        import io
        import subprocess
        from unittest.mock import patch
        from scripts.release.build_macos import verify_release
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);tools={k:root/k for k in ['go','rust','cargo','bun_root','bun_gui']}
            token='github_pat_'+'S'*80
            env={'GITHUB_TOKEN':token,'APPLE_CERTIFICATE_PASSWORD':'private-password-value',
                 'ASC_PRIVATE_KEY_P8':'-----BEGIN PRIVATE KEY-----\nprivate-pem-line\n-----END PRIVATE KEY-----'}
            def execute(args,**kwargs):
                kwargs['stdout'].write('unstructured private diagnostic sentinel\n')
                kwargs['stdout'].write(('error: '+token+' private-password-value private-pem-line https://user:pass@example.com/private?key=secret\n')*300)
                kwargs['stdout'].write('error: could not compile app: missing native tool\n')
                kwargs['stdout'].write('called `Result::unwrap()` on an `Err` value: Os { code: 2, kind: NotFound, message: "No such file" }\n')
                kwargs['stdout'].write('  left: Err(ConfigInvalid)\n right: Err(CoreRunning)\n')
                kwargs['stdout'].write('  left: Err("private assertion sentinel")\n')
                raise subprocess.CalledProcessError(101,args)
            output=io.StringIO()
            with patch('scripts.release.build_macos._run_logged',side_effect=execute), \
                 contextlib.redirect_stdout(output):
                with self.assertRaisesRegex(ReleaseError,'release_regression_failed'):
                    verify_release(root,tools,root/'verify',env)
            value=output.getvalue()
            self.assertIn('missing native tool',value)
            self.assertIn('No such file',value)
            self.assertIn('left: Err(ConfigInvalid)',value)
            self.assertIn('right: Err(CoreRunning)',value)
            for secret in [token,'private-password-value','private-pem-line','user:pass','key=secret','unstructured private diagnostic sentinel','private assertion sentinel']:
                self.assertNotIn(secret,value)
            self.assertLess(len(value),120000)
