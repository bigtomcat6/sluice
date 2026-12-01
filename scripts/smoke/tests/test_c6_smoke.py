"""Offline checks of the actual embedded smoke inputs and validators."""
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import tomllib
import unittest

SMOKE=Path(__file__).resolve().parents[1]


def python_block(marker):
    source=(SMOKE/'package-smoke.sh').read_text()
    start=source.index(marker)
    return source[start:source.index('\nPY',start)]


class SmokeCallerTests(unittest.TestCase):
    def test_both_smokes_render_server_only_schema4_and_private_library(self):
        for name,pattern in [('package-smoke.sh',r'cat > "\$WORK/config.toml" <<CFG\n(.*?)\nCFG'),('package-smoke.ps1',r'@"\n(schema_version.*?)\n"@')]:
            with self.subTest(script=name):
                source=(SMOKE/name).read_text()
                match=re.search(pattern,source,re.S);self.assertIsNotNone(match)
                assert match is not None
                config=tomllib.loads(match[1])
                self.assertEqual(config['schema_version'],4)
                self.assertEqual(set(config),{'schema_version','server'})
                # Parse the emitted library, not a second copy of the fixture.
                match=re.search(r'\n(\{"version":1,"models":.*)\n',source);self.assertIsNotNone(match)
                assert match is not None
                library=json.loads(match[1])
                self.assertEqual(library['models'],[{'id':'same-model','context_limit':8192,'output_limit':1024}])
                self.assertEqual(library['links'],[{'id':'smoke','models':['same-model'],'model':'same-model','providers':['a','b','c']}])
                self.assertEqual([p['models'] for p in library['providers']],[[{'model':'same-model','upstream':'same-model'}]]*3)
                self.assertEqual([p['auth'] for p in library['providers']][:2],[{'type':'env','env':'SMOKE_A_KEY'},{'type':'env','env':'SMOKE_B_KEY'}])
                self.assertEqual(library['providers'][2]['auth'],{'type':'api','key':'T12_SYNTHETIC_C_KEY'})

    def run_validator(self,code,files,args=()):
        with tempfile.TemporaryDirectory() as tmp:
            paths=[]
            for index,raw in enumerate(files):
                path=Path(tmp)/str(index);path.write_bytes(raw);paths.append(str(path))
            return subprocess.run([sys.executable,'-c',code,*paths,*args],capture_output=True,timeout=5)

    def test_status_validator_accepts_v3_and_rejects_v2_and_malformed(self):
        code=python_block('# API3 status validator')
        snapshot={'api_version':3,'data_state':'ready','status':{'ready':True},'server_epoch':'00000000-0000-4000-8000-000000000000','sequence':'1','providers':[{}, {}, {}],'endpoints':[{}],'selections':[{'endpoint':'smoke','current':'a','generation':'1'}]}
        self.assertEqual(self.run_validator(code,[json.dumps(snapshot).encode()],('a','1')).returncode,0)
        for raw in [json.dumps(dict(snapshot,api_version=2)).encode(),json.dumps(dict(snapshot,api_version=True)).encode(),b'{"api_version":3,"api_version":3}',b'\xff',b'x'*524289]:
            with self.subTest(raw=raw[:40]): self.assertNotEqual(self.run_validator(code,[raw],('a','1')).returncode,0)

    def test_frozen_tui_incompatibility_requires_empty_output_and_distinct_tokens(self):
        source=(SMOKE/'package-smoke.sh').read_text()
        start=source.index('import sys',source.index('# Wire-exact validation:'))
        code=source[start:source.index('\nPY',start)]
        self.assertEqual(self.run_validator(code,[b'control-synthetic',b'data-synthetic',b'',b'']).returncode,0)
        for files in ([b'same',b'same',b'',b''],[b'control-synthetic',b'data-synthetic',b'control-synthetic',b''],[b'control-synthetic',b'data-synthetic',b'',b'data-synthetic'],[b'control-synthetic',b'data-synthetic',b'',b'ROUTER_TUI_CONTROL_SELFTEST {"connected":true,"phase":"connected","api_version":2,"data_state":"ready"}\n']):
            with self.subTest(files=files): self.assertNotEqual(self.run_validator(code,files).returncode,0)


GUEST='synthetic-source-identity'
ACCOUNT='synthetic-account'
HOSTED='github-hosted'
TART='tart-guest'


def load_privacy_guard(tmp):
    code=python_block('# Privacy state guard')
    path=Path(tmp)/'privacy_state.py'
    path.write_text(code,encoding='utf-8')
    spec=importlib.util.spec_from_file_location('privacy_state_guard',path)
    module=importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


@unittest.skipUnless(os.name=='posix','privacy state guard is POSIX-only')
class PrivacyStateGuardTests(unittest.TestCase):
    PLATFORMS=('darwin','linux')

    def setUp(self):
        self.root=tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree,self.root,True)
        self.guard=load_privacy_guard(self.root)

    def fixture(self,platform,create_container=True):
        home=Path(tempfile.mkdtemp(prefix='account 空间 测试-',dir=self.root))
        os.chmod(home,0o700)
        container=Path(self.guard.application_container(str(home),platform))
        if create_container:
            container.mkdir(parents=True,mode=0o700)
            os.chmod(container,0o700)
        return home,container

    def marker(self,account_home,app_container,source=HOSTED,guest=GUEST,**changes):
        data={'schema_version':1,'kind':'one_time_privacy_smoke','source':source,'guest':guest,
              'account':ACCOUNT,'home':str(account_home),'container':str(app_container)}
        data.update(changes)
        path=app_container/self.guard.MARKER_NAME
        path.write_text(json.dumps(data),encoding='utf-8')
        os.chmod(path,0o600)
        return path

    def environ(self,platform='darwin',guest=GUEST,source=HOSTED,**extra):
        values={'ROUTER_SMOKE_PRIVACY_VM_OPTIN':'1','ROUTER_SMOKE_SOURCE_IDENTITY':guest}
        if source==HOSTED:
            values.update({'GITHUB_ACTIONS':'true','RUNNER_ENVIRONMENT':'github-hosted',
                           'RUNNER_OS':'macOS' if platform=='darwin' else 'Linux'})
        elif source==TART:
            values['TART_CI']='1'
        values.update(extra)
        return values

    def tart(self):
        self.guard.virtual_machine=lambda platform_name: True

    def assert_refused(self,platform,home,environ):
        with self.assertRaises(self.guard.GuardError) as raised:
            self.guard.guard_state(str(home),ACCOUNT,platform,environ)
        self.assertEqual(raised.exception.code,self.guard.NOT_RUN)

    def assert_only_marker(self,container):
        self.assertEqual([path.name for path in container.iterdir()],[self.guard.MARKER_NAME])

    def test_default_partial_and_fake_sources_never_allocate_state(self):
        for platform in self.PLATFORMS:
            with self.subTest(platform=platform):
                home,container=self.fixture(platform)
                self.assert_refused(platform,home,{})
                self.assert_refused(platform,home,{'ROUTER_SMOKE_PRIVACY_VM_OPTIN':'1'})
                self.assert_refused(platform,home,{'ROUTER_SMOKE_SOURCE_IDENTITY':GUEST})
                # Both opt-in variables are still not source evidence.
                self.assert_refused(platform,home,{'ROUTER_SMOKE_PRIVACY_VM_OPTIN':'1','ROUTER_SMOKE_SOURCE_IDENTITY':GUEST})
                self.assert_refused(platform,home,self.environ(platform,RUNNER_ENVIRONMENT='self-hosted'))
                self.assert_refused(platform,home,self.environ(platform,GITHUB_ACTIONS='false'))
                mismatch='Linux' if platform=='darwin' else 'macOS'
                self.assert_refused(platform,home,self.environ(platform,RUNNER_OS=mismatch))
                # TART_CI alone on a host that shows no VM evidence.
                self.guard.virtual_machine=lambda platform_name: False
                self.assert_refused(platform,home,self.environ(platform,source=TART))
                self.assertEqual(list(container.iterdir()),[])

    def test_fake_home_is_ignored_and_state_is_private_under_account_container(self):
        for platform in self.PLATFORMS:
            with self.subTest(platform=platform):
                home,container=self.fixture(platform)
                self.marker(home,container)
                decoy=Path(tempfile.mkdtemp(prefix='decoy home-',dir=self.root))
                state=Path(self.guard.guard_state(str(home),ACCOUNT,platform,self.environ(platform,HOME=str(decoy))))
                self.assertEqual(state.parent,container)
                self.assertTrue(state.name.startswith(self.guard.STATE_PREFIX))
                self.assertEqual(stat.S_IMODE(state.stat().st_mode),0o700)
                self.assertEqual(list(decoy.iterdir()),[])

    def test_symlink_non_directory_and_non_private_containers_are_refused(self):
        # A symlinked ancestor in the account-home path is never followed.
        home=Path(tempfile.mkdtemp(prefix='account 空间 测试-',dir=self.root))
        real=Path(tempfile.mkdtemp(prefix='real-',dir=self.root))
        (home/'Library').symlink_to(real,target_is_directory=True)
        self.assert_refused('darwin',home,self.environ())
        # A symlinked application container is refused even with a valid marker.
        home,container=self.fixture('darwin')
        moved=home/'container-real'
        container.rename(moved)
        container.symlink_to(moved,target_is_directory=True)
        self.marker(home,moved)
        self.assert_refused('darwin',home,self.environ())
        # A regular file where the application container must be is refused.
        home=Path(tempfile.mkdtemp(prefix='account 空间 测试-',dir=self.root))
        container=Path(self.guard.application_container(str(home),'darwin'))
        container.parent.mkdir(parents=True)
        container.write_text('not a directory',encoding='utf-8')
        self.assert_refused('darwin',home,self.environ())
        # An existing container with group/world access is not chmodded.
        home,container=self.fixture('darwin')
        self.marker(home,container)
        os.chmod(container,0o755)
        self.assert_refused('darwin',home,self.environ())
        self.assertEqual(stat.S_IMODE(container.stat().st_mode),0o755)

    def test_marker_must_be_private_exact_and_bound_to_source_account_and_home(self):
        cases=[]
        home,container=self.fixture('darwin')
        path=self.marker(home,container)
        os.chmod(path,0o644)
        cases.append(('mode',home,container,self.environ()))
        home,container=self.fixture('darwin')
        target=Path(self.root)/'marker-target'
        target.write_text('{}',encoding='utf-8')
        os.chmod(target,0o600)
        (container/self.guard.MARKER_NAME).symlink_to(target)
        cases.append(('symlink',home,container,self.environ()))
        for name,changes,env in (
            ('source',{'source':TART},self.environ()),
            ('guest',{'guest':'another-guest'},self.environ()),
            ('account',{'account':'another-account'},self.environ()),
            ('home',{'home':'/another/home'},self.environ()),
            ('container',{'container':'/another/container'},self.environ()),
            ('extra',{'extra':True},self.environ()),
            ('guest-env',{},self.environ(guest='another-guest')),
        ):
            home,container=self.fixture('darwin')
            self.marker(home,container,**changes)
            cases.append((name,home,container,env))
        for name,home,container,env in cases:
            with self.subTest(case=name):
                self.assert_refused('darwin',home,env)
                self.assert_only_marker(container)

    def test_preflight_creates_private_marker_and_a_normal_caller_reuses_it(self):
        for platform in self.PLATFORMS:
            with self.subTest(platform=platform):
                home,container=self.fixture(platform,create_container=False)
                self.guard.preflight_optin(str(home),ACCOUNT,platform,self.environ(platform))
                self.assertEqual(stat.S_IMODE(container.stat().st_mode),0o700)
                path=container/self.guard.MARKER_NAME
                self.assertEqual(stat.S_IMODE(path.stat().st_mode),0o600)
                self.assertEqual(json.loads(path.read_text(encoding='utf-8')),{
                    'schema_version':1,'kind':'one_time_privacy_smoke','source':HOSTED,'guest':GUEST,
                    'account':ACCOUNT,'home':str(home),'container':str(container)})
                state=Path(self.guard.guard_state(str(home),ACCOUNT,platform,self.environ(platform)))
                self.assertEqual(state.parent,container)
                self.guard.cleanup_state(str(state),str(home),platform)
                self.assertFalse(state.exists())
                # The marker is one-time: a second preflight never overwrites it.
                with self.assertRaises(self.guard.GuardError):
                    self.guard.preflight_optin(str(home),ACCOUNT,platform,self.environ(platform))
                self.assertEqual(json.loads(path.read_text(encoding='utf-8'))['guest'],GUEST)

    def test_preflight_is_zero_write_without_a_disposable_source(self):
        for platform in self.PLATFORMS:
            with self.subTest(platform=platform):
                home,container=self.fixture(platform,create_container=False)
                for env in ({},{'ROUTER_SMOKE_PRIVACY_VM_OPTIN':'1'},
                            {'ROUTER_SMOKE_PRIVACY_VM_OPTIN':'1','ROUTER_SMOKE_SOURCE_IDENTITY':GUEST},
                            self.environ(platform,RUNNER_ENVIRONMENT='self-hosted')):
                    with self.assertRaises(self.guard.GuardError):
                        self.guard.preflight_optin(str(home),ACCOUNT,platform,env)
                self.guard.virtual_machine=lambda platform_name: False
                with self.assertRaises(self.guard.GuardError):
                    self.guard.preflight_optin(str(home),ACCOUNT,platform,self.environ(platform,source=TART))
                self.assertFalse(container.exists())

    def test_preflight_never_changes_an_existing_container_or_marker(self):
        home,container=self.fixture('darwin')
        os.chmod(container,0o755)
        with self.assertRaises(self.guard.GuardError):
            self.guard.preflight_optin(str(home),ACCOUNT,'darwin',self.environ())
        self.assertEqual(stat.S_IMODE(container.stat().st_mode),0o755)
        self.assertEqual(list(container.iterdir()),[])
        home,container=self.fixture('darwin')
        path=self.marker(home,container)
        before=path.read_bytes()
        with self.assertRaises(self.guard.GuardError):
            self.guard.preflight_optin(str(home),ACCOUNT,'darwin',self.environ())
        self.assertEqual(path.read_bytes(),before)

    def test_tart_and_hosted_markers_are_not_interchangeable(self):
        self.tart()
        home,container=self.fixture('darwin')
        self.marker(home,container,source=TART)
        self.assert_refused('darwin',home,self.environ())  # hosted env on a tart marker
        # A hosted marker is refused while the live source is the Tart guest.
        other,other_container=self.fixture('darwin')
        self.marker(other,other_container,source=HOSTED)
        self.assert_refused('darwin',other,self.environ(source=TART))
        # The matching combination works and allocates only its own state.
        state=Path(self.guard.guard_state(str(home),ACCOUNT,'darwin',self.environ(source=TART)))
        self.assertEqual(state.parent,container)

    def test_cleanup_removes_only_the_exclusive_state_and_keeps_sentinel(self):
        for platform in self.PLATFORMS:
            with self.subTest(platform=platform):
                home,container=self.fixture(platform)
                self.marker(home,container)
                state=Path(self.guard.guard_state(str(home),ACCOUNT,platform,self.environ(platform)))
                sentinel=container/'existing-sentinel'
                sentinel.write_text('keep',encoding='utf-8')
                (state/'data-token').write_text('synthetic',encoding='utf-8')
                self.guard.cleanup_state(str(state),str(home),platform)
                self.assertFalse(state.exists())
                self.assertEqual(sentinel.read_text(encoding='utf-8'),'keep')
                self.assertEqual(stat.S_IMODE(container.stat().st_mode),0o700)
                # Cleanup is idempotent so a failure trap after a partial cleanup is safe.
                self.guard.cleanup_state(str(state),str(home),platform)
                other=Path(tempfile.mkdtemp(prefix='outside-',dir=self.root))
                with self.assertRaises(self.guard.GuardError):
                    self.guard.cleanup_state(str(other),str(home),platform)

    def test_unsupported_platform_is_explicit_not_run(self):
        home=Path(tempfile.mkdtemp(prefix='account-',dir=self.root))
        with self.assertRaises(self.guard.GuardError) as raised:
            self.guard.guard_state(str(home),ACCOUNT,'win32',self.environ())
        self.assertEqual(raised.exception.code,self.guard.NOT_RUN)

    def test_script_uses_one_opt_in_state_for_init_and_both_serves(self):
        source=(SMOKE/'package-smoke.sh').read_text()
        self.assertNotIn('WORK/state',source)
        self.assertGreaterEqual(source.count('--state-dir "$PRIVACY_STATE"'),8)
        self.assertEqual(source.count('--state-dir "$PRIVACY_STATE" serve'),2)
        for needle in ('"$PRIVACY_STATE/router.json"','"$PRIVACY_STATE/data-token"','"$PRIVACY_STATE/control-token"'):
            self.assertIn(needle,source)
        self.assertIn('ROUTER_SMOKE_PRIVACY_VM_OPTIN="${ROUTER_SMOKE_PRIVACY_VM_OPTIN:-}"',source)
        self.assertIn('ROUTER_SMOKE_SOURCE_IDENTITY="${ROUTER_SMOKE_SOURCE_IDENTITY:-}"',source)
        self.assertIn('SMOKE_NOT_RUN',source)
        self.assertLess(source.index('privacy_state.py'),source.index('== init =='))
        # The caller preflight shares the embedded helper and runs before args.
        self.assertIn('package-smoke.sh --preflight-optin',source)
        self.assertLess(source.index('--preflight-optin'),source.index('ARCHIVE_ARG='))
        self.assertLess(source.index('--preflight-optin'),source.index('== init =='))

    def test_every_exit_trap_runs_cleanup_and_cleanup_owns_only_its_state(self):
        source=(SMOKE/'package-smoke.sh').read_text()
        traps=re.findall(r'^trap [^\n]* EXIT$',source,re.M)
        self.assertTrue(traps)
        for trap in traps:
            self.assertIn('cleanup',trap)
        match=re.search(r'^cleanup\(\) \{\n(.*?)^\}',source,re.M|re.S)
        self.assertIsNotNone(match)
        assert match is not None
        body=match[1]
        self.assertIn('privacy_state.py" --cleanup "$PRIVACY_STATE"',body)
        self.assertIn('rm -rf "$WORK"',body)
        # The trap exists before the guard allocates this run's state. Initialise
        # the variable empty and assign it only from the successful guard output,
        # so an inherited caller value can never reach the cleanup call.
        init=re.search(r'^PRIVACY_STATE=""$',source,re.M)
        self.assertIsNotNone(init)
        assert init is not None
        self.assertLess(init.start(),source.index('trap cleanup EXIT'))
        allocations=re.findall(r'^PRIVACY_STATE=.*$',source,re.M)
        self.assertEqual(allocations,['PRIVACY_STATE=""','PRIVACY_STATE="$(privacy_python "$WORK/privacy_state.py")"'])
        guard_line=source.index('PRIVACY_STATE="$(privacy_python "$WORK/privacy_state.py")"')
        self.assertGreater(guard_line,source.index('== privacy state (one-time VM opt-in) =='))
        self.assertLess(guard_line,source.index('== init =='))

    def cleanup_driver(self, home, log):
        # The shell cleanup calls an embedded helper that resolves the real OS
        # account. Substitute a synthetic account only, exactly like the CLI
        # preflight tests; the helper logic itself runs unmodified.
        driver=Path(self.root)/'shell-cleanup-driver.py'
        driver.write_text(
            '#!'+sys.executable+'\n'
            'import importlib.util, sys, types\n'
            'spec=importlib.util.spec_from_file_location("guard",sys.argv[1])\n'
            'guard=importlib.util.module_from_spec(spec);spec.loader.exec_module(guard)\n'
            'account=types.SimpleNamespace(pw_dir=%r,pw_name=%r)\n' % (str(home),ACCOUNT)
            +'guard.pwd=types.SimpleNamespace(getpwuid=lambda uid: account)\n'
            'sys.platform="darwin"\n'
            'if len(sys.argv) > 2 and sys.argv[2] == "--cleanup":\n'
            '    open(%r,"a").write(" ".join(sys.argv[2:])+"\\n")\n' % (str(log),)
            +'sys.argv=[sys.argv[1]]+sys.argv[2:]\n'
            'sys.exit(guard.main())\n',encoding='utf-8')
        os.chmod(driver,0o700)
        return driver

    def run_shell_cleanup(self, driver, body, inherited=None, extra=None):
        setup=Path(self.root)/'smoke-setup.sh'
        source=(SMOKE/'package-smoke.sh').read_text()
        setup.write_text(source.split('if [ "${1:-}" = "--preflight-optin" ]',1)[0],encoding='utf-8')
        values={'PATH':'/usr/bin:/bin','HOME':self.root,'TMPDIR':self.root}
        if inherited is not None:
            values['PRIVACY_STATE']=str(inherited)
        values.update(extra or {})
        return subprocess.run(['/bin/bash','-c',body,'smoke',str(setup),str(driver)],
            env=values,capture_output=True,text=True,timeout=60)

    def test_inherited_privacy_state_from_another_smoke_is_never_cleaned(self):
        home,container=self.fixture('darwin')
        inherited=container/('package smoke 测试-other-smoke')
        inherited.mkdir(mode=0o700)
        sentinel=inherited/'sentinel'
        sentinel.write_text('keep',encoding='utf-8')
        log=Path(self.root)/'cleanup-calls.log'
        driver=self.cleanup_driver(home,log)
        # The default preflight refusal path (exit 77) keeps the EXIT trap
        # installed while this run has not allocated its own state. A caller
        # that exported another smoke's state must keep that directory and its
        # sentinel, although the helper would accept the path as a legitimate
        # private state directory once it is asked to clean it.
        failed=self.run_shell_cleanup(driver,
            'source "$1"\nPYTHON="$2"\nprivacy_python "$WORK/privacy_state.py" --preflight\nexit $?\n',
            inherited=inherited)
        self.assertEqual(failed.returncode,77,failed.stderr)
        self.assertIn('SMOKE_NOT_RUN',failed.stderr)
        self.assertTrue(sentinel.exists(),'inherited state was deleted before this run allocated its own')
        self.assertFalse(log.exists(),'a caller-inherited state must never reach cleanup')
        # Once this run allocates through the guard, cleanup removes only the
        # directory it just created and leaves the neighbour untouched.
        self.marker(home,container)
        completed=self.run_shell_cleanup(driver,
            'source "$1"\ntrap - EXIT\nPYTHON="$2"\n'
            'PRIVACY_STATE="$(privacy_python "$WORK/privacy_state.py")"\n'
            'test -d "$PRIVACY_STATE"\ncleanup\necho CLEANUP_OK\n',
            inherited=inherited,extra=self.environ('darwin'))
        self.assertEqual(completed.returncode,0,completed.stderr+completed.stdout)
        self.assertIn('CLEANUP_OK',completed.stdout)
        calls=log.read_text(encoding='utf-8').splitlines()
        self.assertEqual(len(calls),1,calls)
        own=Path(calls[0].split(' ',1)[1])
        self.assertEqual(own.parent,container)
        self.assertTrue(own.name.startswith(self.guard.STATE_PREFIX))
        self.assertFalse(own.exists(),'this run must remove the state it allocated')
        self.assertTrue(sentinel.exists(),'a neighbouring smoke state was deleted')
        self.assertEqual(sentinel.read_text(encoding='utf-8'),'keep')
        self.assertEqual(stat.S_IMODE(container.stat().st_mode),0o700)

    def run_preflight_cli(self, home, environ):
        helper=Path(self.root)/'cli-helper.py'
        helper.write_text(python_block('# Privacy state guard'),encoding='utf-8')
        driver=Path(self.root)/'run-preflight.py'
        driver.write_text(
            'import importlib.util, sys, types\n'
            'spec=importlib.util.spec_from_file_location("guard",sys.argv[1])\n'
            'guard=importlib.util.module_from_spec(spec);spec.loader.exec_module(guard)\n'
            'account=types.SimpleNamespace(pw_dir=sys.argv[2],pw_name=sys.argv[3])\n'
            'guard.pwd=types.SimpleNamespace(getpwuid=lambda uid: account)\n'
            'sys.platform="darwin"\n'
            'sys.argv=["privacy_state.py","--preflight"]\n'
            'sys.exit(guard.main())\n',encoding='utf-8')
        values={'PATH':'/usr/bin:/bin','HOME':str(Path(self.root)/'decoy-home')}
        values.update(environ)
        return subprocess.run([sys.executable,str(driver),str(helper),str(home),ACCOUNT],
            env=values,capture_output=True,text=True,timeout=5)

    def test_preflight_cli_creates_the_marker_for_a_synthetic_callable_account(self):
        home,container=self.fixture('darwin',create_container=False)
        result=self.run_preflight_cli(home,self.environ())
        self.assertEqual(result.returncode,0,result.stderr)
        self.assertIn('privacy opt-in marker created',result.stdout)
        self.assertEqual(json.loads((container/self.guard.MARKER_NAME).read_text(encoding='utf-8'))['source'],HOSTED)

    def test_preflight_cli_is_not_run_and_zero_write_on_the_host(self):
        home,container=self.fixture('darwin',create_container=False)
        result=self.run_preflight_cli(home,{'ROUTER_SMOKE_PRIVACY_VM_OPTIN':'1','ROUTER_SMOKE_SOURCE_IDENTITY':GUEST})
        self.assertEqual(result.returncode,77,result.stderr)
        self.assertIn('SMOKE_NOT_RUN',result.stderr)
        self.assertFalse(container.exists())

    def test_helper_main_defaults_to_not_run_without_reading_the_account_home(self):
        helper=Path(self.root)/'default-helper.py'
        helper.write_text(python_block('# Privacy state guard'),encoding='utf-8')
        result=subprocess.run([sys.executable,str(helper)],
            env={'PATH':'/usr/bin:/bin','HOME':str(Path(self.root)/'decoy-home')},
            capture_output=True,text=True,timeout=5)
        self.assertEqual(result.returncode,77)
        self.assertIn('SMOKE_NOT_RUN',result.stderr)
        self.assertEqual(result.stdout,'')

    def test_helper_cleanup_refuses_a_path_outside_the_account_container(self):
        helper=Path(self.root)/'cleanup-helper.py'
        helper.write_text(python_block('# Privacy state guard'),encoding='utf-8')
        victim=Path(tempfile.mkdtemp(prefix='victim-',dir=self.root))
        sentinel=victim/'sentinel'
        sentinel.write_text('keep',encoding='utf-8')
        result=subprocess.run([sys.executable,str(helper),'--cleanup',str(victim)],
            env={'PATH':'/usr/bin:/bin','HOME':str(Path(self.root)/'decoy-home')},
            capture_output=True,text=True,timeout=5)
        self.assertEqual(result.returncode,1)
        self.assertIn('outside the account container',result.stderr)
        self.assertEqual(sentinel.read_text(encoding='utf-8'),'keep')
