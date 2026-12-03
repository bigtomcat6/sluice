import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest
from unittest.mock import Mock,patch
from scripts.release import orchestrate
from scripts.release.contract import ReleaseError,parse_identity,candidate_tag
from scripts.release.github import PIN_FIELDS,asset_fingerprint,proof_sha256,verification_proof

IDENTITY=parse_identity('0.1.0','a'*40)
HELPER='b'*40
RUN_ID='42'
DISPATCH='c'*40


def _verified(identity=IDENTITY,producer=None,release_id=1,**overrides):
    producer=producer or {'dispatch_sha':DISPATCH,'actions_run_id':int(RUN_ID),
                          'actions_run_attempt':1,'actions_job':'build-macos','actions_job_id':77}
    name='Sluice-'+identity.version+'-macos-arm64.dmg'
    dmg=b'immutable candidate bytes';sidecar=(hashlib.sha256(dmg).hexdigest()+'  '+name+'\n').encode()
    manifest=b'{"fixture":"manifest"}'
    assets=[
        {'name':name,'id':11,'size':len(dmg),'sha256':hashlib.sha256(dmg).hexdigest()},
        {'name':name+'.sha256','id':12,'size':len(sidecar),'sha256':hashlib.sha256(sidecar).hexdigest()},
        {'name':'release-manifest.json','id':13,'size':len(manifest),'sha256':hashlib.sha256(manifest).hexdigest()}]
    return {'schema_version':1,'release_id':release_id,'checks':{'unit_regression':False},
            **producer,'dmg_sha256':assets[0]['sha256'],'assets':assets,
            'manifest_sha256':assets[2]['sha256'],'sidecar_sha256':assets[1]['sha256'],
            **overrides}


def _proof(identity=IDENTITY,**overrides):
    return verification_proof(_verified(identity,**overrides),identity)


def _journal(identity=IDENTITY,tag=None,phase='prepared',**overrides):
    values={'request_id':'fixture','phase':phase,'commit':identity.commit,
            'dispatch_sha':DISPATCH,'candidate_tag':tag or candidate_tag(identity,RUN_ID+'-1'),
            'actions_run_id':int(RUN_ID),'actions_run_attempt':1,
            'actions_job':'build-macos','release_id':1}
    values.update(overrides)
    return values


class GitHub:
    def __init__(self,identity=IDENTITY):
        self.base='fixture';self.candidate_tag=candidate_tag(identity,RUN_ID+'-1')
        self.journal=None;self.drafts=0;self.writes=0;self.verified=0;self.promoted=0
        self.proved=0;self.promote_kwargs=None;self.promote_pin=None
        self.fail_job=False;self.verify_result=None;self.promote_result={'status':'published','tag':'v0.1.0'}
        self.gates={'external_regression':{'state':'ready','code':'external_regression_not_verified'},
                    'linux_race':{'state':'ready','code':'linux_race_not_verified'}}
        self.identity=identity
    def _json(self,*args,**kwargs):return {'default_branch':'main'}
    def ensure_draft(self,identity):self.drafts+=1;return 1
    def existing_draft(self,identity):return {'id':self.journal.get('release_id',1) if isinstance(self.journal,dict) else 1}
    def read_journal(self,id):return json.loads(json.dumps(self.journal)) if self.journal is not None else None
    def write_journal(self,id,journal):
        if self.journal and self.journal.get('phase')=='verified':raise ReleaseError('release_journal_conflict')
        self.writes+=1;self.journal=json.loads(json.dumps(journal))
    def actions_journal(self,journal,*,require_verified=False):
        if not isinstance(journal,dict):raise ReleaseError('release_actions_journal_required')
        if journal.get('phase') not in (['verified'] if require_verified else ['prepared','verified']):
            raise ReleaseError('release_actions_journal_unverified' if require_verified else 'release_actions_journal_required')
        if not isinstance(journal.get('actions_run_id'),int) or not isinstance(journal.get('actions_run_attempt'),int):
            raise ReleaseError('release_actions_journal_invalid')
        if require_verified and not isinstance(journal.get('actions_job_id'),int):
            raise ReleaseError('release_actions_journal_invalid')
        return {'commit':journal['commit'],'dispatch_sha':journal['dispatch_sha'],
                'actions_run_id':journal['actions_run_id'],
                'actions_run_attempt':journal['actions_run_attempt'],
                'actions_job':journal['actions_job'],
                **({'actions_job_id':journal['actions_job_id']} if 'actions_job_id' in journal else {})}
    def require_actions_job(self,expected):
        self.proved+=1
        if self.fail_job:raise ReleaseError('actions_job_proof_invalid')
        return {**expected,'actions_job_id':expected.get('actions_job_id',77)}
    def verify_assets(self,release,identity,producer,work):
        self.verified+=1
        result=dict(self.verify_result) if self.verify_result is not None else _verified(identity,producer)
        result.setdefault('asset_fingerprint',asset_fingerprint(result['assets']))
        result.setdefault('proof_sha256',proof_sha256(verification_proof(result,identity)))
        return result
    def bound_identity(self,version,*,require_verified=False):
        if self.journal is None:raise ReleaseError('release_missing_or_ambiguous')
        if require_verified and self.journal.get('phase')!='verified':raise ReleaseError('release_actions_journal_unverified')
        return parse_identity(version,self.journal['commit'])
    def external_regression_state(self,identity):return dict(self.gates['external_regression'])
    def linux_race_state(self,identity):return dict(self.gates['linux_race'])
    def promote(self,release,identity,producer,work,**kwargs):
        self.promoted+=1;self.promote_kwargs=kwargs;self.promote_pin=kwargs.get('pinned_proof')
        return dict(self.promote_result)


class Clock:
    def __init__(self):self.value=0
    def now(self):return self.value
    def sleep(self,seconds):self.value+=seconds


def _pin_from_journal(journal):
    values={field:journal['proof'][field] for field in PIN_FIELDS if field!='proof_sha256'}
    values['proof_sha256']=journal['proof_sha256']
    return values


class PrepareTests(unittest.TestCase):
    def test_prepare_creates_the_draft_and_a_prepared_journal(self):
        github=GitHub()
        with tempfile.TemporaryDirectory() as tmp:
            result=orchestrate.prepare(IDENTITY,github,lambda:0,100,Path(tmp),
                                       dispatch_sha=DISPATCH,run_id=RUN_ID,run_attempt='1')
            written=Path(tmp,'request.json')
        self.assertEqual(github.drafts,1);self.assertEqual(github.writes,1)
        self.assertEqual((github.journal['phase'],github.journal['commit'],github.journal['dispatch_sha']),
                         ('prepared',IDENTITY.commit,DISPATCH))
        self.assertEqual((github.journal['actions_run_id'],github.journal['actions_run_attempt'],
                          github.journal['actions_job']),(42,1,'build-macos'))
        self.assertEqual(github.journal['candidate_tag'],github.candidate_tag)
        self.assertEqual((result['status'],result['commit']),( 'prepared_candidate',IDENTITY.commit))
        self.assertFalse(written.exists())

    def test_prepare_is_idempotent_only_for_the_same_request(self):
        github=GitHub();github.journal=_journal(tag=github.candidate_tag)
        with tempfile.TemporaryDirectory() as tmp:
            orchestrate.prepare(IDENTITY,github,lambda:0,100,Path(tmp),
                                dispatch_sha=DISPATCH,run_id=RUN_ID,run_attempt='1')
        self.assertEqual(github.writes,0)
        github.journal=_journal(tag=github.candidate_tag,actions_run_id=43)
        with tempfile.TemporaryDirectory() as tmp,self.assertRaisesRegex(ReleaseError,'journal_conflict'):
            orchestrate.prepare(IDENTITY,github,lambda:0,100,Path(tmp),
                                dispatch_sha=DISPATCH,run_id=RUN_ID,run_attempt='1')

    def test_prepare_rejects_invalid_dispatch_source_and_run_before_creating_a_draft(self):
        for changes,code in [({'dispatch_sha':'c'*39},'dispatch_sha_invalid'),
                             ({'run_id':'0'},'actions_run_identity_invalid'),
                             ({'run_attempt':'0'},'actions_run_identity_invalid')]:
            github=GitHub()
            values={'dispatch_sha':DISPATCH,'run_id':RUN_ID,'run_attempt':'1'};values.update(changes)
            with self.subTest(code=code),tempfile.TemporaryDirectory() as tmp:
                with self.assertRaisesRegex(ReleaseError,code):
                    orchestrate.prepare(IDENTITY,github,lambda:0,100,Path(tmp),**values)
            self.assertEqual(github.drafts,0)

    def test_full_workflow_rerun_is_refused_before_git_or_github(self):
        env={'RELEASE_PHASE':'prepare','RELEASE_VERSION':'0.1.0','RELEASE_COMMIT':HELPER,
             'RELEASE_RESUME':'false','RELEASE_PROMOTE':'false','GITHUB_RUN_ATTEMPT':'2',
             'GITHUB_EVENT_NAME':'workflow_dispatch','GITHUB_REPOSITORY':'bigtomcat6/sluice'}
        with patch.dict(orchestrate.os.environ,env,clear=True), \
             patch.object(orchestrate.subprocess,'check_output',side_effect=AssertionError('git ran')), \
             patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github created')), \
             patch.object(orchestrate,'prepare',side_effect=AssertionError('prepare ran')):
            with self.assertRaisesRegex(ReleaseError,'new_candidate_rerun_refused'):orchestrate.main()

    def test_prepare_uses_the_selected_ancestor_but_keeps_the_dispatch_helper(self):
        import io
        from contextlib import redirect_stdout
        with tempfile.TemporaryDirectory() as tmp:
            candidate,helper,_,_,_=_history(Path(tmp))
            github=GitHub();github.candidate_tag=candidate_tag(parse_identity('0.1.0',candidate),RUN_ID+'-1')
            env=_main_env(helper,phase='prepare',sha=candidate)
            with _inside(tmp),patch.dict(orchestrate.os.environ,env,clear=True), \
                 patch.object(orchestrate,'GitHubClient',return_value=github), \
                 patch.object(orchestrate,'prepare',return_value={'status':'prepared_candidate'}) as prepare, \
                 redirect_stdout(io.StringIO()):
                orchestrate.main()
        self.assertEqual(prepare.call_args.args[0].commit,candidate)
        self.assertEqual(prepare.call_args.kwargs['dispatch_sha'],helper)


class VerifyTests(unittest.TestCase):
    def _verify(self,github=None,*,candidate=None,phase='verify',resume=False,producer_fingerprint=None):
        github=github or GitHub();tag=candidate or github.candidate_tag
        if producer_fingerprint is None:
            producer_fingerprint=asset_fingerprint(_verified()['assets'])
        with tempfile.TemporaryDirectory() as tmp:
            if phase=='verify':
                result=orchestrate.verify_new(IDENTITY,github,lambda:0,100,Path(tmp),
                                              candidate=tag,dispatch_sha=DISPATCH,
                                              producer_fingerprint=producer_fingerprint)
            else:
                result=orchestrate.verify_resume(IDENTITY,github,lambda:0,100,Path(tmp),candidate=tag)
        return github,result

    def test_verify_new_binds_the_numeric_job_and_durable_fingerprint(self):
        github=GitHub();github.journal=_journal()
        github,result=self._verify(github)
        proof=_proof()
        self.assertEqual((github.verified,github.writes),(1,1))
        self.assertEqual((github.journal['phase'],github.journal['actions_job_id']),
                         ('verified',77))
        self.assertEqual(github.journal['proof'],proof)
        self.assertEqual(github.journal['proof_sha256'],proof_sha256(proof))
        self.assertEqual((result['status'],result['actions_job_id'],result['proof_sha256']),
                         ('verified_candidate',77,proof_sha256(proof)))

    def test_verify_new_requires_the_prepared_journal_and_dispatch_binding(self):
        github=GitHub()
        with tempfile.TemporaryDirectory() as tmp, \
             self.assertRaisesRegex(ReleaseError,'release_actions_journal_required'):
            orchestrate.verify_new(IDENTITY,github,lambda:0,100,Path(tmp),
                                   candidate=github.candidate_tag,dispatch_sha=DISPATCH,
                                   producer_fingerprint=asset_fingerprint(_verified()['assets']))
        proof=_proof();github=GitHub()
        github.journal=_journal(phase='verified',actions_job_id=77,proof=proof,
                                proof_sha256=proof_sha256(proof))
        github,result=self._verify(github)
        self.assertEqual(result['status'],'verified_candidate')
        github=GitHub();github.journal=_journal()
        with tempfile.TemporaryDirectory() as tmp, \
             self.assertRaisesRegex(ReleaseError,'journal_identity_mismatch'):
            orchestrate.verify_new(IDENTITY,github,lambda:0,100,Path(tmp),
                                   candidate=github.candidate_tag,dispatch_sha='d'*40,
                                   producer_fingerprint=asset_fingerprint(_verified()['assets']))

    def test_verify_new_requires_the_uploaded_asset_fingerprint_before_journaling(self):
        github=GitHub();github.journal=_journal()
        with tempfile.TemporaryDirectory() as tmp, \
             self.assertRaisesRegex(ReleaseError,'release_producer_fingerprint_mismatch'):
            orchestrate.verify_new(IDENTITY,github,lambda:0,100,Path(tmp),
                                   candidate=github.candidate_tag,dispatch_sha=DISPATCH,
                                   producer_fingerprint='0'*64)
        self.assertEqual((github.writes,github.journal['phase']),(0,'prepared'))
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(github,'existing_draft',side_effect=AssertionError('draft read')):
            with self.assertRaisesRegex(ReleaseError,'release_producer_fingerprint_invalid'):
                orchestrate.verify_new(IDENTITY,github,lambda:0,100,Path(tmp),
                                       candidate=github.candidate_tag,dispatch_sha=DISPATCH,
                                       producer_fingerprint='not-a-digest')

    def test_verified_journal_is_idempotent_only_for_the_same_proof(self):
        proof=_proof();github=GitHub()
        github.journal=_journal(phase='verified',actions_job_id=77,proof=proof,
                                proof_sha256=proof_sha256(proof))
        github,result=self._verify(github)
        self.assertEqual((github.verified,github.writes,result['status']),(1,0,'verified_candidate'))
        github.verify_result=_verified(release_id=2)
        with self.assertRaisesRegex(ReleaseError,'release_proof_mismatch'):
            self._verify(github)

    def test_resume_requires_an_already_bound_verified_fingerprint(self):
        github=GitHub();github.journal=_journal()
        with self.assertRaisesRegex(ReleaseError,'journal_unverified'):
            self._verify(github,phase='resume')
        proof=_proof();github.journal=_journal(phase='verified',actions_job_id=77,
                                               proof=proof,proof_sha256=proof_sha256(proof))
        github,result=self._verify(github,phase='resume')
        self.assertEqual((github.verified,github.writes,result['status']),(1,0,'verified_candidate'))
        github.verify_result=_verified(actions_job_id=78)
        with self.assertRaises(ReleaseError):
            self._verify(github,phase='resume')

    def test_resume_never_mints_evidence_from_a_changed_draft(self):
        proof=_proof();github=GitHub()
        github.journal=_journal(phase='verified',actions_job_id=77,proof=proof,
                                proof_sha256=proof_sha256(proof))
        github.verify_result=_verified(release_id=2)
        with self.assertRaisesRegex(ReleaseError,'release_proof_mismatch'):
            self._verify(github,phase='resume')


class PromoteTests(unittest.TestCase):
    def _journal(self):
        proof=_proof()
        return _journal(phase='verified',actions_job_id=77,proof=proof,
                        proof_sha256=proof_sha256(proof))

    def test_promote_uses_the_journal_fingerprint_and_updater_verifier(self):
        github=GitHub();github.journal=self._journal()
        pin=_pin_from_journal(github.journal)
        with tempfile.TemporaryDirectory() as tmp:
            result=orchestrate.promote(IDENTITY,github,lambda:0,100,Path(tmp),
                                       candidate=github.candidate_tag)
        self.assertEqual((github.promoted,result['status']),(1,'published'))
        self.assertEqual(github.promote_pin,pin)
        self.assertIs(github.promote_kwargs['verify_updater'],orchestrate.updater_artifacts.verify_promoted)

    def test_auto_promotion_waits_for_gates_and_never_skips_the_pin(self):
        clock=Clock();github=GitHub();github.journal=self._journal()
        calls={'macos':0,'linux':0}
        def macos(identity):
            calls['macos']+=1
            return {'state':'ready'}
        def linux(identity):
            calls['linux']+=1
            return {'state':'pending'} if calls['linux']<2 else {'state':'ready'}
        github.external_regression_state=macos;github.linux_race_state=linux
        with tempfile.TemporaryDirectory() as tmp,patch.object(orchestrate,'sleep',clock.sleep):
            orchestrate.promote(IDENTITY,github,clock.now,10000,Path(tmp),
                                candidate=github.candidate_tag,wait_for_gates=True,
                                pinned_proof=_pin_from_journal(github.journal))
        self.assertEqual(github.promoted,1);self.assertGreaterEqual(clock.value,60)
        self.assertEqual((calls['macos'],calls['linux']),(2,2))

    def test_gate_failure_and_pin_mismatch_never_publish(self):
        github=GitHub();github.journal=self._journal()
        github.gates['external_regression']={'state':'failed','code':'external_regression_not_verified'}
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ReleaseError,'external_regression_not_verified'):
                orchestrate.promote(IDENTITY,github,lambda:0,100,Path(tmp),
                                    candidate=github.candidate_tag,wait_for_gates=True,
                                    pinned_proof=_pin_from_journal(github.journal))
        self.assertEqual(github.promoted,0)
        github=GitHub();github.journal=self._journal()
        wrong={**_pin_from_journal(github.journal),'dmg_sha256':'0'*64}
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ReleaseError,'release_proof_mismatch'):
                orchestrate.promote(IDENTITY,github,lambda:0,100,Path(tmp),
                                    candidate=github.candidate_tag,pinned_proof=wrong)
        self.assertEqual(github.promoted,0)

    def test_waiting_for_gates_requires_a_complete_pinned_fingerprint(self):
        github=GitHub();github.journal=self._journal()
        with tempfile.TemporaryDirectory() as tmp, \
             self.assertRaisesRegex(ReleaseError,'release_proof_pin_incomplete'):
            orchestrate.promote(IDENTITY,github,lambda:0,100,Path(tmp),
                                candidate=github.candidate_tag,wait_for_gates=True)

    def test_promotion_rejects_a_prepared_journal(self):
        github=GitHub();github.journal=_journal()
        with tempfile.TemporaryDirectory() as tmp, \
             self.assertRaisesRegex(ReleaseError,'journal_unverified'):
            orchestrate.promote(IDENTITY,github,lambda:0,100,Path(tmp),
                                candidate=github.candidate_tag)


# Git-history helpers for the requested-candidate tests.
def _git(root,*args):
    environment={**os.environ,'GIT_AUTHOR_NAME':'release-fixture','GIT_AUTHOR_EMAIL':'release-fixture@example.com',
                 'GIT_COMMITTER_NAME':'release-fixture','GIT_COMMITTER_EMAIL':'release-fixture@example.com'}
    options=['-c','commit.gpgsign=false','-c','tag.gpgsign=false','-c','core.hooksPath=/dev/null']
    return subprocess.check_output(['git',*options,*args],cwd=root,text=True,stderr=subprocess.DEVNULL,env=environment).strip()


def _commit(root,message):
    _git(root,'commit','--allow-empty','-m',message)
    return _git(root,'rev-parse','HEAD')


def _history(root):
    _git(root,'init','-b','main')
    candidate=_commit(root,'candidate')
    while not re.search('[a-f]',candidate):candidate=_commit(root,'candidate-letter')
    helper=_commit(root,'helper')
    _git(root,'branch','side');_git(root,'checkout','side')
    sibling=_commit(root,'sibling')
    _git(root,'checkout','main')
    _git(root,'tag','-a','annotated','-m','annotated',candidate)
    tag_object=_git(root,'rev-parse','refs/tags/annotated')
    blob_file=Path(root)/'blob';blob_file.write_bytes(b'blob')
    blob=_git(root,'hash-object','-w',str(blob_file))
    return candidate,helper,sibling,tag_object,blob


@contextlib.contextmanager
def _inside(root):
    previous=os.getcwd();os.chdir(root)
    try:yield
    finally:os.chdir(previous)


def _main_env(commit,*,phase='verify',resume='false',promote='false',sha=None,candidate=None):
    environment={'RELEASE_PHASE':phase,'RELEASE_VERSION':'0.1.0','RELEASE_COMMIT':commit,
                 'RELEASE_RESUME':resume,'RELEASE_PROMOTE':promote,
                 'GITHUB_EVENT_NAME':'workflow_dispatch',
                 'GITHUB_REPOSITORY':'bigtomcat6/sluice','GITHUB_REF':'refs/heads/main',
                 'GITHUB_RUN_ID':RUN_ID,'GITHUB_RUN_ATTEMPT':'1'}
    if sha is not None:environment['RELEASE_REQUESTED_SHA']=sha
    if candidate is not None:environment['RELEASE_CANDIDATE']=candidate
    return environment


class RequestedCandidateTests(unittest.TestCase):
    def test_requested_sha_rejects_invalid_objects_non_ancestors_before_github(self):
        with tempfile.TemporaryDirectory() as tmp:
            _,helper,sibling,tag_object,blob=_history(Path(tmp))
            cases=[('a'*39,'requested_sha_invalid'),('g'*40,'requested_sha_invalid'),
                   (tag_object,'requested_sha_not_commit'),(blob,'requested_sha_not_commit'),
                   ('f'*40,'requested_sha_not_commit'),(sibling,'requested_sha_not_ancestor')]
            for requested,code in cases:
                with self.subTest(code=code),patch.dict(orchestrate.os.environ,_main_env(helper,phase='prepare',sha=requested),clear=True), \
                     patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github created')), \
                     patch.object(orchestrate,'prepare',side_effect=AssertionError('prepare ran')), \
                     _inside(tmp):
                    with self.assertRaises(ReleaseError) as raised:orchestrate.main()
                self.assertEqual(raised.exception.code,code)

    def test_resume_and_promotion_require_the_existing_candidate_tag(self):
        base=_main_env(HELPER,resume='true')
        for phase,promote in [('verify','false'),('promote','true')]:
            env={**base,'RELEASE_PHASE':phase,'RELEASE_PROMOTE':promote}
            with self.subTest(phase=phase),patch.dict(orchestrate.os.environ,env,clear=True), \
                 patch.object(orchestrate.subprocess,'check_output',return_value=HELPER), \
                 patch.object(orchestrate,'GitHubClient') as client:
                with self.assertRaisesRegex(ReleaseError,'candidate_reference_required'):orchestrate.main()
            client.assert_not_called()

    def test_manual_resume_never_accepts_a_requested_sha(self):
        env=_main_env(HELPER,resume='true',sha='a'*40)
        with patch.dict(orchestrate.os.environ,env,clear=True), \
             patch.object(orchestrate.subprocess,'check_output',side_effect=AssertionError('git ran')), \
             patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github created')):
            with self.assertRaisesRegex(ReleaseError,'requested_sha_resume_conflict'):orchestrate.main()

    def test_phase_and_mode_validation_happens_before_side_effects(self):
        cases=[
            ({'RELEASE_PHASE':'unknown'},'release_phase_invalid'),
            ({'RELEASE_PHASE':'prepare','RELEASE_RESUME':'true'},'prepare_requires_new_attempt'),
            ({'RELEASE_PHASE':'verify','RELEASE_PROMOTE':'true'},'promotion_requires_promotion_phase'),
            ({'RELEASE_PHASE':'promote','RELEASE_RESUME':'true','RELEASE_PROMOTE':'false'},'promotion_requires_candidate_resume'),
            ({'RELEASE_PHASE':'verify','RELEASE_WAIT_FOR_GATES':'true'},'gate_wait_requires_promotion'),
            ({'RELEASE_PHASE':'verify','RELEASE_PINNED_DMG_SHA256':'0'*64},'release_proof_pin_incomplete')]
        for changes,code in cases:
            env={**_main_env(HELPER),**changes}
            with self.subTest(code=code),patch.dict(orchestrate.os.environ,env,clear=True), \
                 patch.object(orchestrate.subprocess,'check_output',side_effect=AssertionError('git ran')), \
                 patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github created')):
                with self.assertRaisesRegex(ReleaseError,code):orchestrate.main()

    def test_main_requires_the_upload_fingerprint_before_github_for_a_new_verify(self):
        github=GitHub();github.journal=_journal()
        env=_main_env(HELPER,candidate=github.candidate_tag)
        env['GITHUB_REF']='refs/heads/main'
        with patch.dict(orchestrate.os.environ,env,clear=True), \
             patch.object(orchestrate.subprocess,'check_output',return_value=HELPER), \
             patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github created')):
            with self.assertRaisesRegex(ReleaseError,'release_producer_fingerprint_invalid'):
                orchestrate.main()
        env['RELEASE_PRODUCER_ASSET_FINGERPRINT']='0'*64
        with patch.dict(orchestrate.os.environ,env,clear=True), \
             patch.object(orchestrate.subprocess,'check_output',return_value=HELPER), \
             patch.object(orchestrate,'GitHubClient') as client:
            client.return_value._json=Mock(return_value={'default_branch':'main'})
            with self.assertRaises(ReleaseError):
                orchestrate.main()

    def test_prepare_rejects_a_dispatch_supplied_candidate_before_github(self):
        env=_main_env(HELPER,phase='prepare',candidate='sluice-candidate/0.1.0/'+'a'*40+'-1-1')
        with patch.dict(orchestrate.os.environ,env,clear=True), \
             patch.object(orchestrate.subprocess,'check_output',return_value=HELPER), \
             patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github created')):
            with self.assertRaisesRegex(ReleaseError,'new_attempt_candidate_is_generated'):
                orchestrate.main()

    def test_main_resume_reuses_the_journal_identity_and_never_prepares(self):
        github=GitHub();github.journal=_journal(phase='verified')
        env=_main_env(HELPER,resume='true',candidate=github.candidate_tag)
        with patch.dict(orchestrate.os.environ,env,clear=True), \
             patch.object(orchestrate.subprocess,'check_output',return_value=HELPER), \
             patch.object(orchestrate,'GitHubClient',return_value=github), \
             patch.object(orchestrate,'prepare',side_effect=AssertionError('prepare ran')), \
             patch.object(orchestrate,'verify_resume',return_value={'status':'verified_candidate'}) as resume, \
             patch.object(orchestrate,'verify_new',side_effect=AssertionError('new verify ran')), \
             contextlib.redirect_stdout(io.StringIO()):
            orchestrate.main()
        self.assertEqual(resume.call_args.args[0],IDENTITY)


class ReleaseWorkflowTests(unittest.TestCase):
    def setUp(self):
        root=Path(__file__).resolve().parents[3]
        self.workflow=(root/'.github/workflows/release-macos.yml').read_text()

    def test_the_workflow_has_the_four_release_jobs_and_no_cloud_path(self):
        for job in ['prepare:','build-macos:','release:','auto-promote:']:
            self.assertIn('\n  '+job,self.workflow)
        self.assertEqual(self.workflow.count('\n  prepare:'),1)
        for marker in ['XCODE'+'_CLOUD','CI_'+'XCODE'+'_CLOUD','ci'+'Products','ci'+'Workflows',
                       'RELEASE_'+'UPLOAD_TOKEN','cloud'+'_run_id']:
            self.assertNotIn(marker,self.workflow)
        self.assertNotIn('self-hosted',self.workflow)

    def test_the_macos_producer_is_pinned_to_macos_26_and_the_release_environment(self):
        self.assertIn('runs-on: macos-26',self.workflow)
        self.assertIn('environment: release',self.workflow)
        self.assertIn('DEVELOPER_DIR: /Applications/Xcode_26.6.app/Contents/Developer',self.workflow)
        self.assertIn('xcodebuild_version="$(xcodebuild -version)"',self.workflow)
        self.assertIn('"${xcodebuild_version%%$' + "'\\n'*}\" = 'Xcode 26.6'",self.workflow)
        self.assertIn('26.*',self.workflow)
        self.assertIn('xcodebuild -project apps/gui/macos/Sluice.xcodeproj',self.workflow)
        self.assertIn('-scheme Sluice',self.workflow)
        self.assertIn('persist-credentials: false',self.workflow)
        self.assertIn('promote requires resume',self.workflow)
        build=self.workflow.split('\n  build-macos:',1)[1].split('\n  release:',1)[0]
        package=build.split('- name: Package,',1)[1].split('- name: Remove signing material',1)[0]
        smoke=build.split('- name: Smoke the final DMG',1)[1].split('- name: Upload the exact',1)[0]
        self.assertIn('DEVELOPER_DIR: /Applications/Xcode_26.6.app/Contents/Developer',package)
        self.assertIn('DEVELOPER_DIR: /Applications/Xcode_26.6.app/Contents/Developer',smoke)

    def test_the_macos_producer_publishes_the_upload_fingerprint_to_linux(self):
        build=self.workflow.split('\n  build-macos:',1)[1].split('\n  release:',1)[0]
        self.assertIn('asset_fingerprint: ${{ steps.upload.outputs.asset_fingerprint }}',build)
        self.assertIn('id: upload',build)
        release=self.workflow.split('\n  release:',1)[1].split('\n  auto-promote:',1)[0]
        self.assertIn('RELEASE_PRODUCER_ASSET_FINGERPRINT: ${{ needs.build-macos.outputs.asset_fingerprint }}',release)
        prepare=self.workflow.split('\n  prepare:',1)[1].split('\n  build-macos:',1)[0]
        self.assertIn('RELEASE_CANDIDATE: ${{ inputs.candidate_tag }}',prepare)

    def test_the_macos_pipeline_uses_the_credential_free_modes(self):
        for command in ['actions_post receipt','actions_post package',
                        'actions_post smoke','actions_post upload']:
            self.assertIn('python3 -m scripts.release.'+command,self.workflow)
        self.assertIn('sluice-release-signing',self.workflow)
        self.assertIn('if: always()',self.workflow)
        build=self.workflow.split('\n  build-macos:',1)[1].split('\n  release:',1)[0]
        receipt=build.split('- name: Bind the archive',1)[1].split('- name: Package,',1)[0]
        package=build.split('- name: Package,',1)[1].split('- name: Remove signing material',1)[0]
        smoke=build.split('- name: Smoke the final DMG',1)[1].split('- name: Upload the exact',1)[0]
        upload=build.split('- name: Upload the exact',1)[1].split('- name: Remove temporary',1)[0]
        for name,block in [('receipt',receipt),('package',package),('smoke',smoke)]:
            self.assertNotIn('GITHUB_TOKEN',block,name)
        for name,block in [('receipt',receipt),('smoke',smoke),('upload',upload)]:
            for secret in ['ASC_PRIVATE_KEY_P8','APP_STORE_CONNECT_API_KEY_P8',
                           'APPLE_CERTIFICATE_P12_BASE64','MACOS_CERTIFICATE_P12_BASE64',
                           'APPLE_CERTIFICATE_PASSWORD','MACOS_CERTIFICATE_PASSWORD',
                           'TAURI_SIGNING_PRIVATE_KEY']:
                self.assertNotIn(secret,block, name+' '+secret)
        self.assertIn('GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}',upload)
        self.assertIn('ASC_ISSUER_ID: ${{ vars.APP_STORE_CONNECT_ISSUER_ID }}',package)
        self.assertIn('ASC_KEY_ID: ${{ vars.APP_STORE_CONNECT_KEY_ID }}',package)
        self.assertIn('ASC_PRIVATE_KEY_P8: ${{ secrets.APP_STORE_CONNECT_API_KEY_P8 }}',package)
        self.assertIn('APPLE_DEVELOPER_TEAM_ID: ${{ vars.APPLE_TEAM_ID }}',package)
        self.assertIn('APPLE_CERTIFICATE_P12_BASE64: ${{ secrets.MACOS_CERTIFICATE_P12_BASE64 }}',package)
        self.assertIn('APPLE_CERTIFICATE_PASSWORD: ${{ secrets.MACOS_CERTIFICATE_PASSWORD }}',package)
        self.assertIn('TAURI_SIGNING_PRIVATE_KEY: ${{ secrets.TAURI_SIGNING_PRIVATE_KEY }}',package)
        self.assertIn('Remove signing material before the credential-free smoke',build)

    def test_auto_promotion_is_the_only_publishing_job_and_waits_with_a_pin(self):
        auto=self.workflow.split('\n  auto-promote:',1)[1]
        self.assertIn('environment: release',auto)
        self.assertIn("RELEASE_WAIT_FOR_GATES: ${{ inputs.resume == false && 'true' || 'false' }}",auto)
        self.assertIn("RELEASE_DEADLINE_MINUTES: ${{ inputs.resume == false && '330' || '120' }}",auto)
        for field in ['release_id','dispatch_sha','actions_run_id','actions_run_attempt',
                      'actions_job','actions_job_id','dmg_sha256','proof_sha256']:
            self.assertIn('RELEASE_PINNED_'+field.upper()+':',auto)
        self.assertIn('inputs.resume == true && inputs.promote == true',auto)
        release=self.workflow.split('\n  release:',1)[1].split('\n  auto-promote:',1)[0]
        self.assertNotIn('environment:',release)
        self.assertNotIn('APPLE_CERTIFICATE',release)
        self.assertNotIn('ASC_PRIVATE_KEY',release)


if __name__=='__main__':
    unittest.main()
