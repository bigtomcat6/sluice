import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from scripts.release.cloud_post import run

CANDIDATE='sluice-candidate/0.1.0/'+'a'*40+'-fixture'

BASE_ENV={'CI_XCODE_CLOUD':'TRUE','CI_XCODE_SCHEME':'Sluice','CI_BUNDLE_ID':'local.sluice.gui','CI_PRODUCT_PLATFORM':'macOS','CI_XCODEBUILD_ACTION':'archive','CI_XCODEBUILD_EXIT_CODE':'0','CI_WORKFLOW_ID':'workflow','XCODE_CLOUD_WORKFLOW_ID':'workflow','CI_PRODUCT_ID':'product','XCODE_CLOUD_PRODUCT_ID':'product','CI_START_CONDITION':'manual','CI_GIT_REF':'refs/tags/'+CANDIDATE,'CI_COMMIT':'a'*40,'CI_BUILD_ID':'run','CI_ARCHIVE_PATH':'/unused'}

def release_env(**extra):
    return {**BASE_ENV,**extra}

def updater_release_env(run_id):
    return release_env(CI_BUILD_ID=run_id,MODELROUTER_RELEASE_UPDATER='1',
                       TAURI_SIGNING_PRIVATE_KEY='PUBLIC-FIXTURE-UPDATER-KEY')

class Untouchable:
    def __getattribute__(self,name):raise AssertionError('non-release context accessed credentials: '+name)

class CloudPostTests(unittest.TestCase):
    def test_shared_deadline_blocks_preparation_hash_upload_and_late_verification(self):
        import hashlib,json
        from unittest.mock import patch
        from scripts.release.cloud_post import CloudDeps
        from scripts.release.contract import ReleaseError
        from scripts.release.signing import SigningConfig
        from scripts.release.tests.test_orchestrate import Apple,RUN
        env={'CI_XCODE_CLOUD':'TRUE','CI_XCODE_SCHEME':'Sluice','CI_BUNDLE_ID':'local.sluice.gui','CI_PRODUCT_PLATFORM':'macOS','CI_XCODEBUILD_ACTION':'archive','CI_XCODEBUILD_EXIT_CODE':'0','CI_WORKFLOW_ID':'workflow','XCODE_CLOUD_WORKFLOW_ID':'workflow','CI_PRODUCT_ID':'product','XCODE_CLOUD_PRODUCT_ID':'product','CI_START_CONDITION':'manual','CI_GIT_REF':'refs/tags/'+CANDIDATE,'CI_COMMIT':'a'*40,'CI_BUILD_ID':RUN,'CI_ARCHIVE_PATH':'/fixture'}
        for stage in ['prepare','hash','upload','verify']:
            with self.subTest(stage=stage),tempfile.TemporaryDirectory() as tmp:
                ticks=[0];uploaded=[];work=Path(tmp)
                class GitHub:
                    def existing_draft(self,identity):return {'id':1}
                    def read_journal(self,id):return {'run_id':RUN,'reference_id':'ref','commit':'a'*40,'workflow_id':'workflow','product_id':'product'}
                    def list_assets(self,id):return []
                    def upload_asset(self,id,path):
                        uploaded.append(path.name)
                        if stage=='upload':ticks[0]=5401
                    def verify_assets(self,*args):
                        if stage=='verify':ticks[0]=5401
                        return json.loads((work/'release-manifest.json').read_text())
                def package(*args,**kwargs):
                    ticks[0]=5399;image=work/'Sluice-0.1.0-macos-arm64.dmg';image.write_bytes(b'FINAL')
                    from scripts.release.github import REQUIRED_CHECKS
                    return {'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0','commit':'a'*40,'dmg_path':str(image),'dmg_filename':image.name,'dmg_sha256':hashlib.sha256(b'FINAL').hexdigest(),'team_id':'TESTTEAM01','checks':{**{k:True for k in REQUIRED_CHECKS},'developer_tools_on_path':False},'app_notarization_id':'00000000-0000-0000-0000-000000000002','dmg_notarization_id':'00000000-0000-0000-0000-000000000003'}
                def digest(path):
                    if stage=='hash':ticks[0]=5401
                    return hashlib.sha256(path.read_bytes()).hexdigest()
                def prepare():
                    if stage=='prepare':ticks[0]=5401
                deps=CloudDeps(SigningConfig('A'*40,'TESTTEAM01','unused','ref','unused','issuer','key'),GitHub(),lambda:ticks[0],work,apple=Apple(),wall_clock=lambda:1700000000,prepare_signing=prepare)
                with patch('scripts.release.cloud_post.inspect_archive',return_value={}),patch('scripts.release.cloud_post.require_verification',return_value=True),patch('scripts.release.cloud_post.release_dmg',side_effect=package) as build,patch('scripts.release.cloud_post.sha256',side_effect=digest):
                    with self.assertRaisesRegex(ReleaseError,'budget_exceeded'):run(env,deps)
                self.assertEqual(len(uploaded),{'prepare':0,'hash':0,'upload':1,'verify':3}[stage])
                if stage=='prepare':self.assertEqual(build.call_count,0)

    def test_external_regression_is_not_claimed_as_cloud_pass(self):
        import hashlib,json
        from unittest.mock import patch
        from scripts.release.cloud_post import CloudDeps
        from scripts.release.github import REQUIRED_CHECKS,EXTERNAL_REGRESSION
        from scripts.release.signing import SigningConfig
        from scripts.release.tests.test_orchestrate import Apple,RUN
        env={'CI_XCODE_CLOUD':'TRUE','CI_XCODE_SCHEME':'Sluice','CI_BUNDLE_ID':'local.sluice.gui','CI_PRODUCT_PLATFORM':'macOS','CI_XCODEBUILD_ACTION':'archive','CI_XCODEBUILD_EXIT_CODE':'0','CI_WORKFLOW_ID':'workflow','XCODE_CLOUD_WORKFLOW_ID':'workflow','CI_PRODUCT_ID':'product','XCODE_CLOUD_PRODUCT_ID':'product','CI_START_CONDITION':'manual','CI_GIT_REF':'refs/tags/'+CANDIDATE,'CI_COMMIT':'a'*40,'CI_BUILD_ID':RUN,'CI_ARCHIVE_PATH':'/fixture'}
        class GitHub:
            def existing_draft(self,identity):return {'id':1}
            def read_journal(self,id):return {'run_id':RUN,'reference_id':'ref','commit':'a'*40,'workflow_id':'workflow','product_id':'product'}
            def list_assets(self,id):return []
            def upload_asset(self,id,path):pass
            def verify_assets(self,id,identity,run,work):return json.loads((root/'release-manifest.json').read_text())
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            def package(*args,**kwargs):
                image=root/'Sluice-0.1.0-macos-arm64.dmg';image.write_bytes(b'FINAL')
                return {'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0','commit':'a'*40,'dmg_path':str(image),'dmg_filename':image.name,'dmg_sha256':hashlib.sha256(b'FINAL').hexdigest(),'team_id':'TESTTEAM01','checks':{**{k:True for k in REQUIRED_CHECKS if k!='unit_regression'},'developer_tools_on_path':False},'app_notarization_id':'00000000-0000-0000-0000-000000000002','dmg_notarization_id':'00000000-0000-0000-0000-000000000003'}
            deps=CloudDeps(SigningConfig('A'*40,'TESTTEAM01','unused','ref','unused','issuer','key'),GitHub(),lambda:0,root,apple=Apple(),wall_clock=lambda:1700000000)
            with patch('scripts.release.cloud_post.inspect_archive',return_value={}),patch('scripts.release.cloud_post.require_verification',return_value=False),patch('scripts.release.cloud_post.release_dmg',side_effect=package):
                result=run(env,deps)
            self.assertIs(result['checks']['unit_regression'],False)
            self.assertEqual(result['regression'],EXTERNAL_REGRESSION)

    def test_non_release_context_does_not_touch_signing_or_upload_credentials(self):
        base={'CI_XCODE_CLOUD':'TRUE','CI_XCODE_SCHEME':'Sluice','CI_BUNDLE_ID':'local.sluice.gui','CI_PRODUCT_PLATFORM':'macOS','CI_XCODEBUILD_ACTION':'archive','CI_XCODEBUILD_EXIT_CODE':'0','CI_WORKFLOW_ID':'workflow','XCODE_CLOUD_WORKFLOW_ID':'workflow','CI_PRODUCT_ID':'product','XCODE_CLOUD_PRODUCT_ID':'product','CI_START_CONDITION':'manual','CI_TAG':CANDIDATE,'CI_GIT_REF':'refs/tags/'+CANDIDATE,'CI_COMMIT':'a'*40,'CI_BUILD_ID':'run','CI_ARCHIVE_PATH':'/unused'}
        for field,value in [('CI_PRODUCT_PLATFORM','iOS'),('CI_XCODEBUILD_ACTION','test-without-building'),('CI_XCODEBUILD_EXIT_CODE','65'),('CI_WORKFLOW_ID','other'),('CI_TAG',''),('CI_START_CONDITION','push')]:
            env={**base,field:value}
            if field=='CI_TAG':env.pop('CI_GIT_REF')
            self.assertEqual(run(env,Untouchable())['status'],'skipped')
        for tag in ['v0.1.0','v0.1.0-beta.1','v0.2.0','v1.0.0']:
            self.assertEqual(run({**base,'CI_TAG':tag,'CI_GIT_REF':'refs/tags/'+tag},Untouchable())['status'],'skipped')
    def test_hook_without_repository_files_can_load_helpers(self):
        repo=Path(__file__).resolve().parents[3]
        with tempfile.TemporaryDirectory() as tmp:
            dest=Path(tmp)/'ci_scripts';shutil.copytree(repo/'apps/gui/macos/ci_scripts',dest,symlinks=False)
            process=subprocess.run(['/bin/bash',str(dest/'ci_post_xcodebuild.sh')],cwd=tmp,env={'PATH':'/usr/bin:/bin:/usr/sbin:/sbin'},capture_output=True,timeout=10)
            self.assertEqual(process.returncode,0,process.stderr.decode());self.assertIn(b'skipped',process.stdout)

    def test_release_context_requires_bound_run_source_before_packaging(self):
        import hashlib,json,time
        from unittest.mock import patch
        from scripts.release.cloud_post import CloudDeps
        from scripts.release.contract import ReleaseError
        from scripts.release.signing import SigningConfig
        from scripts.release.tests.test_orchestrate import Apple,RUN
        apple=Apple()
        from scripts.release.tests import test_archive
        fixture=test_archive.ArchiveTests();fixture.setUp();self.addCleanup(fixture.doCleanups);fixture.info["version"]="0.1.0";fixture.write_info()
        class GitHub:
            def __init__(self):self.uploaded=[];self.run=RUN
            def existing_draft(self,identity):return {'id':1}
            def read_journal(self,id):return {'run_id':self.run,'reference_id':'ref','commit':'a'*40,'workflow_id':'workflow','product_id':'product','requested_at':1700000000}
            def list_assets(self,id):return []
            def upload_asset(self,id,path):self.uploaded.append((path.name,path.read_bytes()))
            def verify_assets(self,id,identity,run,work):return json.loads(self.uploaded[-1][1])
        env={'CI_XCODE_CLOUD':'TRUE','CI_XCODE_SCHEME':'Sluice','CI_BUNDLE_ID':'local.sluice.gui','CI_PRODUCT_PLATFORM':'macOS','CI_XCODEBUILD_ACTION':'archive','CI_XCODEBUILD_EXIT_CODE':'0','CI_WORKFLOW_ID':'workflow','XCODE_CLOUD_WORKFLOW_ID':'workflow','CI_PRODUCT_ID':'product','XCODE_CLOUD_PRODUCT_ID':'product','CI_START_CONDITION':'manual','CI_GIT_REF':'refs/tags/'+CANDIDATE,'CI_COMMIT':'a'*40,'CI_BUILD_ID':RUN,'CI_ARCHIVE_PATH':'/unused'}
        env['CI_ARCHIVE_PATH']=str(fixture.archive)
        with tempfile.TemporaryDirectory() as tmp:
            work=Path(tmp);github=GitHub();deps=CloudDeps(SigningConfig('A'*40,'TESTTEAM01','unused','ref','unused','issuer','key'),github,time.monotonic,work,apple=apple,wall_clock=lambda:1700000000)
            def package(*args,**kwargs):
                image=deps.work/'Sluice-0.1.0-macos-arm64.dmg';image.write_bytes(b'FINAL')
                return {'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0','commit':'a'*40,'dmg_path':str(image),'dmg_filename':image.name,'dmg_sha256':hashlib.sha256(b'FINAL').hexdigest(),'team_id':'TESTTEAM01','checks':{**{k:True for k in ['developer_id','app_notarization','dmg_notarization','gatekeeper','readonly_mount','mount_detached','core_prepared','health','snapshot','normal_exit','private_state']},'developer_tools_on_path':False},'app_notarization_id':'00000000-0000-0000-0000-000000000002','dmg_notarization_id':'00000000-0000-0000-0000-000000000003'}
            with patch('scripts.release.cloud_post.release_dmg',side_effect=package) as build:
                result=run(env,deps);self.assertEqual(result['cloud_run_id'],RUN)
                self.assertEqual([name for name,_ in github.uploaded],['Sluice-0.1.0-macos-arm64.dmg','Sluice-0.1.0-macos-arm64.dmg.sha256','release-manifest.json'])
                manifest=json.loads((work/'release-manifest.json').read_text())
                self.assertEqual(manifest['schema_version'],1);self.assertNotIn('updater',manifest)
                github.uploaded.clear();github.run='other'
                with self.assertRaises(ReleaseError):run(env,deps)
                self.assertEqual(github.uploaded,[]);self.assertEqual(build.call_count,1)
                github.run=RUN;deps.work=work/'bad-proof';deps.work.mkdir();fixture.info['verification']['commit']='b'*40;fixture.write_info()
                with self.assertRaises(ReleaseError):run(env,deps)
                self.assertEqual(github.uploaded,[]);self.assertEqual(build.call_count,1)

    def test_explicit_updater_request_builds_v2_and_uploads_updater_before_manifest(self):
        import hashlib,json,time
        from unittest.mock import patch
        from scripts.release import cloud_post as module
        from scripts.release.cloud_post import CloudDeps
        from scripts.release.github import REQUIRED_CHECKS
        from scripts.release.signing import SigningConfig
        from scripts.release.tests.test_orchestrate import Apple,RUN
        env=updater_release_env(RUN)
        events=[];uploads=[];description={}
        with tempfile.TemporaryDirectory() as tmp:
            work=Path(tmp)
            class GitHub:
                def existing_draft(self,identity):return {'id':1}
                def read_journal(self,id):return {'run_id':RUN,'reference_id':'ref','commit':'a'*40,'workflow_id':'workflow','product_id':'product'}
                def list_assets(self,id):return []
                def upload_asset(self,id,path):uploads.append(path.name);events.append(('upload',path.name))
                def verify_assets(self,id,identity,run,verify_work,*,require_updater_ready=False):
                    events.append(('verify',require_updater_ready))
                    return json.loads((work/'release-manifest.json').read_text())
            def prepare():events.append('prepare')
            def package(archive,identity,config,out,deadline,**kwargs):
                events.append('package');out.mkdir(parents=True,exist_ok=True)
                image=out/'Sluice-0.1.0-macos-arm64.dmg';image.write_bytes(b'FINAL')
                tar=out/'Sluice-0.1.0-macos-arm64.app.tar.gz';tar.write_bytes(b'TAR')
                sig=out/(tar.name+'.sig');sig.write_bytes(b'SIG')
                description.update({'filename':tar.name,'sha256':hashlib.sha256(b'TAR').hexdigest(),'size':len(b'TAR'),
                                    'signature_filename':sig.name,'signature_sha256':hashlib.sha256(b'SIG').hexdigest()})
                return {'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0','commit':'a'*40,
                        'dmg_path':str(image),'dmg_filename':image.name,'dmg_sha256':hashlib.sha256(b'FINAL').hexdigest(),
                        'team_id':'TESTTEAM01','checks':{**{k:True for k in REQUIRED_CHECKS},'developer_tools_on_path':False},
                        'app_notarization_id':'00000000-0000-0000-0000-000000000002',
                        'dmg_notarization_id':'00000000-0000-0000-0000-000000000003','updater':dict(description)}
            def ready(value):events.append(('ready',value is env))
            def cleanup():
                events.append('cleanup')
                env.pop('TAURI_SIGNING_PRIVATE_KEY')
            def verify(args,value,cargo,rustc,**kwargs):
                archive,signature,version,filename=args
                self.assertEqual(Path(archive),work/'package'/description['filename'])
                self.assertEqual(Path(signature),work/'package'/description['signature_filename'])
                self.assertEqual((Path(archive).read_bytes(),Path(signature).read_bytes()),(b'TAR',b'SIG'))
                self.assertEqual((version,filename),('0.1.0',description['filename']))
                self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY',value)
                events.append('pinned verification')
            deps=CloudDeps(SigningConfig('A'*40,'TESTTEAM01','unused','ref','unused','issuer','key'),GitHub(),time.monotonic,work,
                           apple=Apple(),wall_clock=lambda:1700000000,prepare_signing=prepare,
                           teardown_credentials=cleanup)
            with patch.object(module,'inspect_archive',return_value={}), \
                 patch.object(module,'require_verification',return_value=True), \
                 patch.object(module.updater_artifacts,'require_ready',side_effect=ready), \
                 patch.object(module.updater_artifacts,'_cargo',return_value=('cargo','rustc')), \
                 patch.object(module.updater_artifacts,'_run_verifier',side_effect=verify), \
                 patch.object(module,'release_dmg',side_effect=package):
                result=run(env,deps)
            manifest=json.loads((work/'release-manifest.json').read_text())
        self.assertEqual(events,[('ready',True),'prepare','package','cleanup','pinned verification',
                                 ('upload','Sluice-0.1.0-macos-arm64.dmg'),
                                 ('upload','Sluice-0.1.0-macos-arm64.dmg.sha256'),
                                 ('upload','Sluice-0.1.0-macos-arm64.app.tar.gz'),
                                 ('upload','Sluice-0.1.0-macos-arm64.app.tar.gz.sig'),
                                 ('upload','release-manifest.json'),('verify',True)])
        self.assertEqual(manifest['schema_version'],2)
        self.assertEqual(manifest['updater'],{**description,'platform':'darwin-aarch64'})
        self.assertEqual(result['status'],'ready');self.assertEqual(result['updater'],manifest['updater'])
        self.assertEqual(uploads[-1],'release-manifest.json')

    def test_requested_updater_failure_never_downgrades_or_uploads(self):
        import time
        from unittest.mock import patch
        from scripts.release import cloud_post as module
        from scripts.release.cloud_post import CloudDeps
        from scripts.release.contract import ReleaseError
        from scripts.release.signing import SigningConfig
        from scripts.release.tests.test_orchestrate import Apple,RUN
        env=updater_release_env(RUN)
        uploads=[];verify=[]
        with tempfile.TemporaryDirectory() as tmp:
            work=Path(tmp)
            class GitHub:
                def existing_draft(self,identity):return {'id':1}
                def read_journal(self,id):return {'run_id':RUN,'reference_id':'ref','commit':'a'*40,'workflow_id':'workflow','product_id':'product'}
                def list_assets(self,id):return []
                def upload_asset(self,id,path):uploads.append(path.name)
                def verify_assets(self,*args,**kwargs):verify.append(kwargs);return {}
            def package(*args,**kwargs):raise ReleaseError('updater_failed')
            deps=CloudDeps(SigningConfig('A'*40,'TESTTEAM01','unused','ref','unused','issuer','key'),GitHub(),time.monotonic,work,
                           apple=Apple(),wall_clock=lambda:1700000000)
            with patch.object(module,'inspect_archive',return_value={}),patch.object(module,'require_verification',return_value=True),patch.object(module.updater_artifacts,'require_ready'),patch.object(module,'release_dmg',side_effect=package):
                with self.assertRaisesRegex(ReleaseError,'updater_failed'):run(env,deps)
            self.assertEqual(uploads,[]);self.assertEqual(verify,[])
            self.assertFalse((work/'release-manifest.json').exists())

    def test_updater_readiness_failure_precedes_certificate_and_package_work(self):
        import time
        from unittest.mock import patch
        from scripts.release import cloud_post as module
        from scripts.release.cloud_post import CloudDeps
        from scripts.release.contract import ReleaseError
        from scripts.release.signing import SigningConfig
        from scripts.release.tests.test_orchestrate import Apple,RUN
        env=updater_release_env(RUN)
        events=[]
        with tempfile.TemporaryDirectory() as tmp:
            class GitHub:
                def existing_draft(self,identity):return {'id':1}
                def read_journal(self,id):return {'run_id':RUN,'reference_id':'ref','commit':'a'*40,'workflow_id':'workflow','product_id':'product'}
                def list_assets(self,id):return []
            def ready(value):events.append(('ready',value is env));raise ReleaseError('updater_toolchain_missing')
            def prepare():events.append('prepare')
            deps=CloudDeps(SigningConfig('A'*40,'TESTTEAM01','unused','ref','unused','issuer','key'),GitHub(),time.monotonic,Path(tmp),
                           apple=Apple(),wall_clock=lambda:1700000000,prepare_signing=prepare)
            with patch.object(module,'inspect_archive',return_value={}),patch.object(module,'require_verification',return_value=True),patch.object(module.updater_artifacts,'require_ready',side_effect=ready),patch.object(module,'release_dmg') as build:
                with self.assertRaisesRegex(ReleaseError,'updater_request_required'):
                    run({k:v for k,v in env.items() if k!='MODELROUTER_RELEASE_UPDATER'},deps)
                with self.assertRaisesRegex(ReleaseError,'updater_toolchain_missing'):run(env,deps)
            self.assertEqual(events,[('ready',True)]);self.assertEqual(build.call_count,0)

    def test_updater_description_must_match_staged_bytes_after_cleanup(self):
        import hashlib,time
        from unittest.mock import patch
        from scripts.release import cloud_post as module
        from scripts.release.cloud_post import CloudDeps
        from scripts.release.contract import ReleaseError
        from scripts.release.github import REQUIRED_CHECKS
        from scripts.release.signing import SigningConfig
        from scripts.release.tests.test_orchestrate import Apple,RUN
        env=updater_release_env(RUN)
        fail=self.fail
        with tempfile.TemporaryDirectory() as tmp:
            work=Path(tmp)
            class GitHub:
                def existing_draft(self,identity):return {'id':1}
                def read_journal(self,id):return {'run_id':RUN,'reference_id':'ref','commit':'a'*40,'workflow_id':'workflow','product_id':'product'}
                def list_assets(self,id):return []
                def upload_asset(self,id,path):fail('uploaded asset after staged bytes changed')
            def package(archive,identity,config,out,deadline,**kwargs):
                out.mkdir(parents=True,exist_ok=True)
                image=out/'Sluice-0.1.0-macos-arm64.dmg';image.write_bytes(b'FINAL')
                tar=out/'Sluice-0.1.0-macos-arm64.app.tar.gz';tar.write_bytes(b'TAR')
                sig=out/(tar.name+'.sig');sig.write_bytes(b'SIG')
                return {'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0','commit':'a'*40,
                        'dmg_path':str(image),'dmg_filename':image.name,'dmg_sha256':hashlib.sha256(b'FINAL').hexdigest(),
                        'team_id':'TESTTEAM01','checks':{**{k:True for k in REQUIRED_CHECKS},'developer_tools_on_path':False},
                        'app_notarization_id':'00000000-0000-0000-0000-000000000002',
                        'dmg_notarization_id':'00000000-0000-0000-0000-000000000003',
                         'updater':{'filename':tar.name,'sha256':hashlib.sha256(b'TAR').hexdigest(),'size':len(b'TAR'),
                                    'signature_filename':sig.name,'signature_sha256':hashlib.sha256(b'SIG').hexdigest()}}
            def cleanup():
                (work/'package'/'Sluice-0.1.0-macos-arm64.app.tar.gz.sig').write_bytes(b'NEW')
            deps=CloudDeps(SigningConfig('A'*40,'TESTTEAM01','unused','ref','unused','issuer','key'),GitHub(),time.monotonic,work,
                           apple=Apple(),wall_clock=lambda:1700000000,teardown_credentials=cleanup)
            with patch.object(module,'inspect_archive',return_value={}), \
                 patch.object(module,'require_verification',return_value=True), \
                 patch.object(module.updater_artifacts,'require_ready'), \
                 patch.object(module.updater_artifacts,'verify_staged'), \
                 patch.object(module,'release_dmg',side_effect=package):
                with self.assertRaisesRegex(ReleaseError,'cloud_updater_file_invalid'):run(env,deps)
            self.assertFalse((work/'release-manifest.json').exists())
