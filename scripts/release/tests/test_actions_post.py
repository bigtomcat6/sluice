import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch
from scripts.release import actions_post as module
from scripts.release.actions_post import ActionsDeps,ActionsBuild,context,package,receipt,smoke,upload
from scripts.release.contract import ReleaseError,parse_candidate_tag,parse_identity
from scripts.release.github import EXTERNAL_REGRESSION,REQUIRED_CHECKS
from scripts.release.signing import SigningConfig


CANDIDATE_SHA='a'*40
DISPATCH_SHA='b'*40
CANDIDATE='sluice-candidate/0.1.0/'+CANDIDATE_SHA+'-42-1'
RUN_ID='42'
RUN_ATTEMPT='1'
DRAFT_ID=7


def env(root=Path('/fixture'),**extra):
    values={'GITHUB_ACTIONS':'true','RUNNER_ENVIRONMENT':'github-hosted',
            'GITHUB_EVENT_NAME':'workflow_dispatch','GITHUB_JOB':'build-macos',
            'GITHUB_REPOSITORY':'bigtomcat6/sluice','GITHUB_RUN_ID':RUN_ID,
            'GITHUB_RUN_ATTEMPT':RUN_ATTEMPT,'GITHUB_SHA':DISPATCH_SHA,
            'GITHUB_TOKEN':'fixture-github-token','SLUICE_CANDIDATE_TAG':CANDIDATE,
            'SLUICE_CANDIDATE_SHA':CANDIDATE_SHA,'SLUICE_DRAFT_ID':str(DRAFT_ID),
            'SLUICE_CANDIDATE_ROOT':str(root/'candidate'),
            'SLUICE_ARCHIVE_PATH':str(root/'Sluice.xcarchive'),
            'RUNNER_TEMP':str(root),'GITHUB_OUTPUT':str(root/'github-output'),
            'APPLE_SIGNING_IDENTITY':'A'*40,
            'APPLE_DEVELOPER_TEAM_ID':'TESTTEAM01'}
    values.update(extra)
    return values


def identity():
    return parse_candidate_tag(CANDIDATE,CANDIDATE_SHA)


def build():
    return ActionsBuild(RUN_ID,RUN_ATTEMPT,'build-macos')


def journal(**extra):
    values={'phase':'prepared','commit':CANDIDATE_SHA,'dispatch_sha':DISPATCH_SHA,
            'actions_run_id':int(RUN_ID),'actions_run_attempt':int(RUN_ATTEMPT),
            'actions_job':'build-macos','candidate_tag':CANDIDATE}
    values.update(extra)
    return values


def signing():
    return SigningConfig('A'*40,'TESTTEAM01','unused','ref','unused','issuer','key')


def archive_receipt(values,digest='d'*64):
    value={**module._receipt_identity(identity(),DRAFT_ID,build(),DISPATCH_SHA,CANDIDATE),
           'archive_path':str(Path(values['SLUICE_ARCHIVE_PATH'])),
           'archive_digest':digest}
    module._write_receipt(values,module.ARCHIVE_RECEIPT,value)
    return value


def package_report(out,*,updater=False,checks=None):
    image=out/'Sluice-0.1.0-macos-arm64.dmg';image.write_bytes(b'FINAL')
    values={'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0',
            'commit':CANDIDATE_SHA,'dmg_path':str(image),'dmg_filename':image.name,
            'dmg_sha256':hashlib.sha256(b'FINAL').hexdigest(),'team_id':'TESTTEAM01',
            'checks':dict({name:True for name in module.PACKAGE_CHECKS},**(checks or {})),
            'app_notarization_id':'00000000-0000-0000-0000-000000000002',
            'dmg_notarization_id':'00000000-0000-0000-0000-000000000003'}
    if updater:
        tar=out/'Sluice-0.1.0-macos-arm64.app.tar.gz';tar.write_bytes(b'TAR')
        signature=out/(tar.name+'.sig');signature.write_bytes(b'SIG')
        values['updater']={'filename':tar.name,'sha256':hashlib.sha256(b'TAR').hexdigest(),
                           'size':len(b'TAR'),'signature_filename':signature.name,
                           'signature_sha256':hashlib.sha256(b'SIG').hexdigest()}
    return values


def package_receipt(values,*,updater=False,checks=None):
    root=Path(values['RUNNER_TEMP']);package_root=root/module.PACKAGE_DIRECTORY
    package_root.mkdir(mode=0o700,exist_ok=True)
    report=package_report(package_root,updater=updater,checks=checks)
    image=Path(report['dmg_path'])
    (package_root/(image.name+'.sha256')).write_text(report['dmg_sha256']+'  '+image.name+'\n')
    value={**module._receipt_identity(identity(),DRAFT_ID,build(),DISPATCH_SHA,CANDIDATE),
           'marketing_version':'0.1.0','team_id':'TESTTEAM01','archive_digest':'d'*64,
           **{key:report[key] for key in ['dmg_path','dmg_filename','dmg_sha256',
                                          'app_notarization_id','dmg_notarization_id','checks']}}
    if 'updater' in report:value['updater']=report['updater']
    module._write_receipt(values,module.PACKAGE_RECEIPT,value)
    return value


def smoke_checks(**extra):
    values={name:True for name in module.SMOKE_CHECKS}
    values['developer_tools_on_path']=False
    values.update(extra)
    return values


def smoke_receipt(values,dmg_sha,checks=None):
    value={**module._receipt_identity(identity(),DRAFT_ID,build(),DISPATCH_SHA,CANDIDATE),
           'dmg_sha256':dmg_sha,'checks':dict(smoke_checks(),**(checks or {}))}
    module._write_receipt(values,module.SMOKE_RECEIPT,value)
    return value


def deps(*,github=None,events=None,clock=None,signing_value=None,work=None):
    events=[] if events is None else events
    return ActionsDeps(signing=signing_value or signing(),github=github,
                       clock=clock or (lambda:0),work=work,
                       prepare_signing=lambda:events.append('prepare'),
                       teardown_credentials=lambda:events.append('teardown'))


class FakeGitHub:
    def __init__(self,journal_value=None,draft=DRAFT_ID,assets=None,upload_transform=None):
        self.journal_value=journal() if journal_value is None else journal_value
        self.draft=draft
        self.assets=[] if assets is None else assets
        self.uploads=[]
        self.calls=[]
        self.upload_transform=upload_transform

    def existing_draft(self,value):
        self.calls.append('existing_draft');return {'id':self.draft}

    def read_journal(self,draft):
        self.calls.append('read_journal');return self.journal_value

    def list_assets(self,draft):
        self.calls.append('list_assets');return list(self.assets)

    def upload_asset(self,draft,path):
        self.calls.append('upload_asset');self.uploads.append(path.name)
        asset={'id':100+len(self.uploads),'name':path.name,'state':'uploaded',
               'size':path.stat().st_size}
        return self.upload_transform(path,asset) if self.upload_transform else asset

    def verify_assets(self,*args,**kwargs):
        raise AssertionError('the hosted build must not call the retired verifier')


class ActionsPostTests(unittest.TestCase):
    def test_context_requires_hosted_build_and_token_only_for_upload(self):
        root=Path('/fixture');values=env(root)
        parsed=context(values,require_source=True,require_archive=True)
        self.assertEqual((parsed[0].version,parsed[0].commit),('0.1.0',CANDIDATE_SHA))
        self.assertEqual((parsed[2].run_id,parsed[2].run_attempt,parsed[2].job),
                         (RUN_ID,RUN_ATTEMPT,'build-macos'))
        with self.assertRaisesRegex(ReleaseError,'actions_context_invalid'):
            context({**values,'GITHUB_TOKEN':''},require_token=True)
        self.assertIsNone(context({**values,'GITHUB_ACTIONS':'false'}))
        self.assertIsNone(context({**values,'GITHUB_JOB':'release'}))
        for field,value in [('RUNNER_ENVIRONMENT','self-hosted'),('GITHUB_EVENT_NAME','push'),
                            ('SLUICE_CANDIDATE_SHA','a'*39),('SLUICE_DRAFT_ID','0'),
                            ('GITHUB_RUN_ID','01'),('GITHUB_RUN_ATTEMPT','0'),
                            ('GITHUB_SHA','B'*40)]:
            with self.subTest(field=field),self.assertRaisesRegex(ReleaseError,'actions_context_invalid'):
                context({**values,field:value},require_source=True,require_archive=True)
        with self.assertRaisesRegex(ReleaseError,'actions_context_invalid'):
            context({**values,'SLUICE_ARCHIVE_PATH':'relative.xcarchive'},require_archive=True)
        with self.assertRaisesRegex(ReleaseError,'actions_context_invalid'):
            context({**values,'SLUICE_CANDIDATE_ROOT':''},require_source=True)
        with self.assertRaisesRegex(ReleaseError,'repository_context_mismatch'):
            context({**values,'GITHUB_REPOSITORY':'other/repo'})

    def test_receipt_binds_external_archive_without_credentials(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);values=env(root)
            with patch.object(module,'_verify_source'), \
                 patch.object(module,'inspect_archive',return_value={}), \
                 patch.object(module,'require_verification',return_value=False), \
                 patch.object(module,'_archive_digest',return_value='d'*64):
                result=receipt({k:v for k,v in values.items() if k!='GITHUB_TOKEN'})
            path=root/module.ARCHIVE_RECEIPT
            value=json.loads(path.read_text())
            self.assertEqual(result['status'],'received')
            self.assertEqual(value['archive_digest'],'d'*64)
            self.assertEqual(value['candidate_tag'],CANDIDATE)
            self.assertEqual(path.stat().st_mode & 0o777,0o600)
            with patch.object(module,'_verify_source'), \
                 patch.object(module,'inspect_archive',return_value={}), \
                 patch.object(module,'require_verification',return_value=True):
                with self.assertRaisesRegex(ReleaseError,'actions_archive_regression_not_external'):
                    receipt(values)

    def test_package_requires_the_archive_receipt_and_writes_only_package_assets(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);values={k:v for k,v in env(root).items() if k!='GITHUB_TOKEN'}
            archive_receipt(values);events=[];calls=[]
            def fake_release(archive,value,config,out,deadline,**kwargs):
                calls.append(kwargs);out.mkdir(parents=True,exist_ok=True)
                return package_report(out)
            deps_value=deps(events=events,work=root)
            with patch.object(module,'_verify_source'), \
                 patch.object(module,'_verify_external_archive'), \
                 patch.object(module,'_archive_digest',return_value='d'*64), \
                 patch.object(module,'release_dmg',side_effect=fake_release):
                result=package(values,deps_value)
            value=json.loads((root/module.PACKAGE_RECEIPT).read_text())
            self.assertEqual(result['status'],'packaged')
            self.assertIs(calls[0]['smoke'],False)
            self.assertEqual(calls[0]['work_parent'],root)
            self.assertEqual(events,['prepare','teardown'])
            self.assertEqual(set(value['checks']),set(module.PACKAGE_CHECKS))
            self.assertNotIn('core_prepared',value['checks'])
            self.assertFalse((root/module.PACKAGE_DIRECTORY/'release-manifest.json').exists())
            self.assertEqual((root/module.PACKAGE_DIRECTORY/'Sluice-0.1.0-macos-arm64.dmg.sha256').read_text(),
                             value['dmg_sha256']+'  Sluice-0.1.0-macos-arm64.dmg\n')
            with patch.object(module,'_verify_source'), \
                 patch.object(module,'_verify_external_archive'), \
                 patch.object(module,'_archive_digest',return_value='e'*64), \
                 patch.object(module,'release_dmg',side_effect=AssertionError('packaged')):
                with self.assertRaisesRegex(ReleaseError,'actions_archive_receipt_mismatch'):
                    package(values,deps_value)

    def test_smoke_mounts_the_final_dmg_without_signing_credentials(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);values=env(root);package_value=package_receipt(values)
            @contextlib.contextmanager
            def mount(image,parent):
                mount_root=Path(tempfile.mkdtemp(prefix='fixture-mount-',dir=parent))
                (mount_root/'Sluice.app').mkdir()
                try:yield mount_root
                finally:shutil.rmtree(mount_root)
            seen=[]
            def smoke_app(*args,**kwargs):
                seen.append((Path(args[0]).name,kwargs));return smoke_checks()
            without_token={k:v for k,v in values.items() if k!='GITHUB_TOKEN'}
            with patch.object(module,'mounted_readonly',side_effect=mount), \
                 patch.object(module,'inspect_app'), \
                 patch.object(module,'verify_signature'), \
                 patch.object(module,'signing_command'), \
                 patch.object(module,'smoke_app',side_effect=smoke_app):
                result=smoke(without_token)
            value=json.loads((root/module.SMOKE_RECEIPT).read_text())
            self.assertEqual(result['status'],'smoked')
            self.assertEqual(value['dmg_sha256'],package_value['dmg_sha256'])
            self.assertEqual(set(value['checks']),set(module.SMOKE_CHECKS)|{'developer_tools_on_path'})
            self.assertEqual(seen[0][0],'Sluice.app')
            self.assertEqual((root/module.SMOKE_RECEIPT).stat().st_mode & 0o777,0o600)
            changed=root/module.PACKAGE_DIRECTORY/'Sluice-0.1.0-macos-arm64.dmg'
            changed.write_bytes(b'CHANGED')
            with self.assertRaisesRegex(ReleaseError,'actions_package_receipt_mismatch'):
                smoke(values)

    def test_upload_binds_prepared_draft_and_writes_required_updater_platform(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);values=env(root);package_value=package_receipt(values,updater=True)
            smoke_receipt(values,package_value['dmg_sha256'])
            github=FakeGitHub()
            result=upload(values,ActionsDeps(github=github,clock=lambda:0))
            manifest=json.loads((root/module.PACKAGE_DIRECTORY/'release-manifest.json').read_text())
            output=(root/'github-output').read_text()
            self.assertEqual(output,'asset_fingerprint='+result['asset_fingerprint']+'\n')
            self.assertRegex(result['asset_fingerprint'],'^[0-9a-f]{64}$')
            self.assertNotIn('fixture-github-token',output)
            self.assertEqual(result['status'],'uploaded')
            self.assertEqual(manifest['schema_version'],2)
            self.assertEqual(manifest['updater']['platform'],module.UPDATER_PLATFORM)
            self.assertEqual(manifest['actions_run_id'],RUN_ID)
            self.assertEqual(manifest['actions_run_attempt'],RUN_ATTEMPT)
            self.assertEqual(manifest['actions_job'],'build-macos')
            self.assertNotIn('cloud_run_id',manifest)
            self.assertEqual(manifest['regression'],EXTERNAL_REGRESSION)
            self.assertIs(manifest['checks']['unit_regression'],False)
            self.assertTrue(all(manifest['checks'][name] is True for name in REQUIRED_CHECKS if name!='unit_regression'))
            self.assertEqual(github.uploads,['Sluice-0.1.0-macos-arm64.dmg',
                                             'Sluice-0.1.0-macos-arm64.dmg.sha256',
                                             'Sluice-0.1.0-macos-arm64.app.tar.gz',
                                             'Sluice-0.1.0-macos-arm64.app.tar.gz.sig',
                                             'release-manifest.json'])
            self.assertNotIn('verify_assets',github.calls)

    def test_upload_fingerprints_exact_local_assets_before_writing_output(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);values=env(root);package_value=package_receipt(values,updater=True)
            smoke_receipt(values,package_value['dmg_sha256'])
            seen=[]
            real=module.asset_fingerprint
            def capture(records):
                seen.extend(records);return real(records)
            with patch.object(module,'asset_fingerprint',side_effect=capture):
                result=upload(values,ActionsDeps(github=FakeGitHub(),clock=lambda:0))
            package_root=root/module.PACKAGE_DIRECTORY
            expected=['Sluice-0.1.0-macos-arm64.app.tar.gz',
                      'Sluice-0.1.0-macos-arm64.app.tar.gz.sig',
                      'Sluice-0.1.0-macos-arm64.dmg',
                      'Sluice-0.1.0-macos-arm64.dmg.sha256',
                      'release-manifest.json']
            ids={'Sluice-0.1.0-macos-arm64.dmg':101,
                 'Sluice-0.1.0-macos-arm64.dmg.sha256':102,
                 'Sluice-0.1.0-macos-arm64.app.tar.gz':103,
                 'Sluice-0.1.0-macos-arm64.app.tar.gz.sig':104,
                 'release-manifest.json':105}
            self.assertEqual([record['name'] for record in seen],expected)
            for record in seen:
                path=package_root/record['name']
                self.assertEqual(set(record),{'name','id','size','sha256'})
                self.assertEqual((record['id'],record['size']),
                                 (ids[record['name']],path.stat().st_size))
                self.assertEqual(record['sha256'],hashlib.sha256(path.read_bytes()).hexdigest())
            self.assertEqual((root/'github-output').read_text(),
                             'asset_fingerprint='+result['asset_fingerprint']+'\n')

    def test_upload_rejects_tampered_descriptors_without_writing_an_output(self):
        cases={'id':lambda path,asset:{**asset,'id':'1'},
               'name':lambda path,asset:{**asset,'name':'other'},
               'size':lambda path,asset:{**asset,'size':asset['size']+1},
               'state':lambda path,asset:{**asset,'state':'starter'}}
        for name,transform in cases.items():
            with self.subTest(field=name),tempfile.TemporaryDirectory() as tmp:
                root=Path(tmp);values=env(root);package_value=package_receipt(values)
                smoke_receipt(values,package_value['dmg_sha256'])
                github=FakeGitHub(upload_transform=transform)
                with self.assertRaisesRegex(ReleaseError,'actions_asset_upload_mismatch'):
                    upload(values,ActionsDeps(github=github,clock=lambda:0))
                self.assertFalse((root/'github-output').exists())

    def test_upload_refuses_a_journal_mismatch_or_missing_smoke_checks(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);values=env(root);package_value=package_receipt(values)
            smoke_receipt(values,package_value['dmg_sha256'],{'private_state':False})
            github=FakeGitHub()
            with self.assertRaisesRegex(ReleaseError,'actions_package_checks_incomplete'):
                upload(values,ActionsDeps(github=github,clock=lambda:0))
            self.assertEqual(github.uploads,[])
            smoke_receipt_path=root/module.SMOKE_RECEIPT;smoke_receipt_path.unlink()
            smoke_receipt(values,package_value['dmg_sha256'])
            github=FakeGitHub(journal_value=journal(actions_run_id=43))
            with self.assertRaisesRegex(ReleaseError,'actions_request_binding_mismatch'):
                upload(values,ActionsDeps(github=github,clock=lambda:0))
            self.assertEqual(github.uploads,[])

    def test_main_removes_ambient_apple_secrets_before_any_child(self):
        with patch.dict(os.environ,{'APPLE_CERTIFICATE_PASSWORD':'fixture-password',
                                    'APPLE_SIGNING_IDENTITY':'A'*40,
                                    'APPLE_DEVELOPER_TEAM_ID':'TESTTEAM01'},clear=True):
            def inspect_env(value):
                self.assertEqual(value['APPLE_CERTIFICATE_PASSWORD'],'fixture-password')
                self.assertNotIn('APPLE_CERTIFICATE_PASSWORD',os.environ)
                return {'status':'received'}
            with patch.object(module,'receipt',side_effect=inspect_env) as invoked:
                module.main(['receipt'])
            invoked.assert_called_once()

    def test_non_release_job_skips_before_private_root(self):
        with patch.dict(os.environ,{'GITHUB_ACTIONS':'true','GITHUB_JOB':'release'},clear=True), \
             patch.object(module,'_private_root',side_effect=AssertionError('private root touched')):
            output=io.StringIO()
            with contextlib.redirect_stdout(output):
                module.main([])
        self.assertIn('skipped',output.getvalue())

    def test_private_signing_directory_is_fixed_private_and_never_reused(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=module._private_root({'RUNNER_TEMP':tmp})
            self.assertEqual(root.name,'sluice-release-signing')
            self.assertEqual(root.stat().st_mode & 0o777,0o700)
            with self.assertRaisesRegex(ReleaseError,'signing_directory_exists'):
                module._private_root({'RUNNER_TEMP':tmp})
            key=root/'AuthKey.p8'
            module._write_private(key,b'fixture-pem')
            self.assertEqual(key.read_bytes(),b'fixture-pem')
            self.assertEqual(key.stat().st_mode & 0o777,0o600)
            with self.assertRaisesRegex(ReleaseError,'credential_staging_failed'):
                module._write_private(key,b'overwrite')
        with self.assertRaisesRegex(ReleaseError,'runner_temp_missing'):
            module._private_root({})
        with self.assertRaisesRegex(ReleaseError,'runner_temp_invalid'):
            module._private_root({'RUNNER_TEMP':'relative'})

    def test_archive_digest_changes_with_file_bytes_and_symlink_targets(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);archive=root/'Sluice.xcarchive';archive.mkdir()
            (archive/'Info.plist').write_bytes(b'first')
            (archive/'link').symlink_to('Info.plist')
            first=module._archive_digest(archive)
            (archive/'Info.plist').write_bytes(b'second')
            self.assertNotEqual(first,module._archive_digest(archive))
            (archive/'link').unlink();(archive/'link').symlink_to('missing')
            self.assertNotEqual(module._archive_digest(archive),first)

    def git(self,root,*args):
        result=subprocess.run(('git','-C',str(root),*args),
                              env={'PATH':os.environ.get('PATH','/usr/bin:/bin'),
                                   'GIT_CONFIG_GLOBAL':'/dev/null','GIT_CONFIG_NOSYSTEM':'1',
                                   'LC_ALL':'C'},
                              stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=30)
        self.assertEqual(result.returncode,0,result.stderr.decode())
        return result.stdout.decode().strip()

    def repository(self,root,files,message='fixture'):
        root.mkdir(parents=True)
        self.git(root,'init','-q')
        for name,data in files.items():
            target=root/name;target.parent.mkdir(parents=True,exist_ok=True)
            target.write_bytes(data)
        self.git(root,'add','-A')
        self.git(root,'-c','user.name=fixture','-c','user.email=fixture@example.invalid',
                 '-c','commit.gpgsign=false','commit','-qm',message)
        return self.git(root,'rev-parse','HEAD')

    def test_source_provenance_binds_helper_and_separate_candidate(self):
        inputs={name:b'fixture' for name in module.HOSTED_BUILD_INPUTS}
        with tempfile.TemporaryDirectory() as tmp:
            base=Path(tmp).resolve()
            helper=base/'helper';candidate=base/'candidate'
            helper_head=self.repository(helper,{'README.md':b'helper'})
            candidate_head=self.repository(candidate,inputs)
            source_env={'GITHUB_SHA':helper_head,'SLUICE_CANDIDATE_ROOT':str(candidate)}
            value=parse_identity('0.1.0',candidate_head)
            self.assertIsNone(module._verify_source(source_env,value,helpers=helper))
            with self.assertRaisesRegex(ReleaseError,'helper_source_mismatch'):
                module._verify_source({**source_env,'GITHUB_SHA':candidate_head},value,helpers=helper)
            with self.assertRaisesRegex(ReleaseError,'candidate_source_mismatch'):
                module._verify_source(source_env,parse_identity('0.1.0',helper_head),helpers=helper)
            with self.assertRaisesRegex(ReleaseError,'candidate_source_not_separate'):
                module._verify_source({'GITHUB_SHA':helper_head,'SLUICE_CANDIDATE_ROOT':str(helper)},
                                      parse_identity('0.1.0',helper_head),helpers=helper)
            old=base/'old'
            old_head=self.repository(old,{'README.md':b'old'})
            with self.assertRaisesRegex(ReleaseError,'candidate_source_predates_hosted_build'):
                module._verify_source({'GITHUB_SHA':helper_head,'SLUICE_CANDIDATE_ROOT':str(old)},
                                      parse_identity('0.1.0',old_head),helpers=helper)


if __name__=='__main__':
    unittest.main()
