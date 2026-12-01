import contextlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest
from scripts.release import orchestrate
from scripts.release.apple import BuildOutcomeUnknown
from scripts.release.contract import parse_identity,ReleaseError,candidate_tag
from scripts.release.github import GitHubClient,EXTERNAL_REGRESSION_CONTEXT
from scripts.release.tests.test_github import Api

RUN='00000000-0000-0000-0000-000000000001'
class GateClock:
    def __init__(self):self.value=0
    def now(self):return self.value
    def sleep(self,seconds):self.value+=seconds
class Apple:
    workflow_id='workflow';product_id='product'
    def __init__(self):self.posts=0;self.unknown=False;self.ambiguous=False;self.status='SUCCEEDED';self.sha='a'*40;self.ids=[]
    def clock(self):return 1700000000
    def resolve_reference(self,*args):return 'ref'
    def start_build(self,*args):
        self.posts+=1;self.ids=[self.build(RUN)]
        if self.ambiguous:self.ids.append(self.build('00000000-0000-0000-0000-000000000002'))
        if self.unknown:raise BuildOutcomeUnknown()
        return RUN
    def build(self,id):return {'id':id,'attributes':{'createdDate':'2023-11-14T22:13:20Z','sourceCommit':{'commitSha':self.sha},'isPullRequestBuild':False,'executionProgress':'COMPLETE','completionStatus':self.status},'relationships':{'workflow':{'data':{'id':'workflow'}},'product':{'data':{'id':'product'}},'sourceBranchOrTag':{'data':{'id':'ref'}}}}
    def list_builds(self,*args):return self.ids
    def read_build(self,id):return self.build(id)
class GitHub:
    def __init__(self):
        self.journal=None;self.verified=0;self.candidate_tag=candidate_tag(parse_identity('0.1.0','a'*40),'fixture');self.promoted=0;self.promote_kwargs=None
        self.gates={'external_regression':{'state':'ready','code':'external_regression_not_verified'},
                    'linux_race':{'state':'ready','code':'linux_race_not_verified'}}
    def ensure_draft(self,*args):return 1
    def existing_draft(self,*args):return {'id':1}
    def read_journal(self,*args):return self.journal
    def write_journal(self,id,journal):self.journal=dict(journal)
    def verify_assets(self,id,identity,run,work):self.verified+=1;return {'cloud_run_id':run,'commit':identity.commit}
    def external_regression_state(self,identity):return dict(self.gates['external_regression'])
    def linux_race_state(self,identity):return dict(self.gates['linux_race'])
    def promote(self,*args,**kwargs):self.promoted+=1;self.promote_kwargs=kwargs;return {'status':'published'}

class OrchestrateTests(unittest.TestCase):
    def test_only_successful_full_cloud_build_can_promote(self):
        for status in ['FAILED','CANCELED','SUCCEEDED']:
            apple=Apple();github=GitHub();apple.status=status
            github.journal={'commit':'a'*40,'reference_id':'ref','workflow_id':'workflow','product_id':'product','run_id':RUN,'phase':'bound'}
            with tempfile.TemporaryDirectory() as tmp:
                if status=='SUCCEEDED':orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),resume_only=True,promote=True)
                else:
                    with self.assertRaises(ReleaseError):orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),resume_only=True,promote=True)
            self.assertEqual(github.promoted,int(status=='SUCCEEDED'))

    def test_auto_promotion_rechecks_a_newer_invalid_proof_after_snapshot_ready(self):
        from unittest.mock import patch
        clock=GateClock();apple=Apple();github=GitHub()
        github.journal={'commit':'a'*40,'reference_id':'ref','workflow_id':'workflow','product_id':'product','run_id':RUN,'phase':'bound'}
        calls={'linux':0}
        def macos(identity):return {'state':'ready'}
        def linux(identity):
            calls['linux']+=1
            return {'state':'ready'} if calls['linux']==1 else {'state':'failed','code':'linux_race_not_verified'}
        github.external_regression_state=macos;github.linux_race_state=linux
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ReleaseError,'linux_race_not_verified'):
                orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,clock.now,10000,Path(tmp),
                                resume_only=True,promote=True,wait_for_gates=True)
        self.assertEqual((github.verified,github.promoted),(1,0))

    def test_auto_promotion_waits_for_pending_gates_then_promotes_the_original_candidate(self):
        from unittest.mock import patch
        clock=GateClock();apple=Apple();github=GitHub()
        github.journal={'commit':'a'*40,'reference_id':'ref','workflow_id':'workflow','product_id':'product','run_id':RUN,'phase':'bound'}
        reads={'macos_regression':0,'linux_race':0}
        def macos_regression(identity):
            reads['macos_regression']+=1
            return {'state':'pending','code':'external_regression_not_verified'} if reads['macos_regression']<2 else {'state':'ready'}
        def linux_race(identity):
            reads['linux_race']+=1
            return {'state':'pending','code':'linux_race_not_verified'} if reads['linux_race']<3 else {'state':'ready'}
        github.external_regression_state=macos_regression;github.linux_race_state=linux_race
        with tempfile.TemporaryDirectory() as tmp,patch.object(orchestrate,'sleep',clock.sleep):
            result=orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,clock.now,10000,Path(tmp),
                                   resume_only=True,promote=True,wait_for_gates=True)
        self.assertEqual((apple.posts,github.verified,github.promoted),(0,1,1))
        self.assertEqual(result['candidate_tag'],github.candidate_tag)
        self.assertGreaterEqual(clock.value,120)
        self.assertEqual((reads['macos_regression'],reads['linux_race']),(3,3))

    def test_gates_ready_before_the_candidate_promote_without_waiting(self):
        from unittest.mock import patch
        apple=Apple();github=GitHub()
        github.journal={'commit':'a'*40,'reference_id':'ref','workflow_id':'workflow','product_id':'product','run_id':RUN,'phase':'bound'}
        with tempfile.TemporaryDirectory() as tmp,patch.object(orchestrate,'sleep',side_effect=AssertionError('waited for ready gates')):
            result=orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),
                                   resume_only=True,promote=True,wait_for_gates=True)
        self.assertEqual((github.verified,github.promoted),(1,1))
        self.assertEqual(result['status'],'published')

    def test_trusted_gate_failure_stops_without_waiting_or_publishing(self):
        from unittest.mock import patch
        apple=Apple();github=GitHub()
        github.journal={'commit':'a'*40,'reference_id':'ref','workflow_id':'workflow','product_id':'product','run_id':RUN,'phase':'bound'}
        github.gates['external_regression']={'state':'failed','code':'external_regression_not_verified'}
        with tempfile.TemporaryDirectory() as tmp,patch.object(orchestrate,'sleep',side_effect=AssertionError('waited after failure')):
            with self.assertRaisesRegex(ReleaseError,'external_regression_not_verified'):
                orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),
                                resume_only=True,promote=True,wait_for_gates=True)
        self.assertEqual((github.verified,github.promoted),(1,0))

    def test_pending_gates_fail_closed_at_the_deadline_without_publishing(self):
        from unittest.mock import patch
        clock=GateClock();apple=Apple();github=GitHub()
        github.journal={'commit':'a'*40,'reference_id':'ref','workflow_id':'workflow','product_id':'product','run_id':RUN,'phase':'bound'}
        github.gates={'external_regression':{'state':'pending','code':'external_regression_not_verified'},
                      'linux_race':{'state':'pending','code':'linux_race_not_verified'}}
        with tempfile.TemporaryDirectory() as tmp,patch.object(orchestrate,'sleep',clock.sleep):
            with self.assertRaisesRegex(ReleaseError,'release_deadline_exceeded'):
                orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,clock.now,100,Path(tmp),
                                resume_only=True,promote=True,wait_for_gates=True)
        self.assertEqual((github.verified,github.promoted),(1,0))
        self.assertGreaterEqual(clock.value,100)

    def test_gate_wait_requires_promotion_and_has_no_side_effects(self):
        apple=Apple();github=GitHub()
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ReleaseError,'gate_wait_requires_promotion'):
                orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),wait_for_gates=True)
        self.assertEqual((apple.posts,github.verified,github.promoted),(0,0,0))

    def test_new_attempt_refuses_an_active_cloud_build_before_creating_a_draft(self):
        from unittest.mock import patch
        apple=Apple();github=GitHub();build=apple.build(RUN);build['attributes']['executionProgress']='RUNNING';apple.ids=[build]
        with tempfile.TemporaryDirectory() as tmp,patch.object(github,'ensure_draft',side_effect=AssertionError('created draft')):
            with self.assertRaisesRegex(ReleaseError,'cloud_build_already_active'):
                orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp))

    def test_main_resume_keeps_helper_checkout_binding_and_selects_existing_source(self):
        import io
        from contextlib import redirect_stdout
        from unittest.mock import Mock,patch
        github=GitHub();github.base='fixture';github._json=Mock(return_value={'default_branch':'main'})
        github.bound_identity=Mock(return_value=parse_identity('0.1.0','a'*40))
        env={'RELEASE_VERSION':'0.1.0','RELEASE_COMMIT':'b'*40,'RELEASE_RESUME':'true','GITHUB_REPOSITORY':'bigtomcat6/sluice','GITHUB_REF':'refs/heads/main','ASC_PRIVATE_KEY_P8':'public-fixture','ASC_ISSUER_ID':'issuer','ASC_KEY_ID':'key','XCODE_CLOUD_PRODUCT_ID':'product','XCODE_CLOUD_WORKFLOW_ID':'workflow'}
        result={'version':'0.1.0','commit':'a'*40,'cloud_run_id':RUN,'dmg_sha256':'0'*64,'release_id':1}
        with patch.dict(orchestrate.os.environ,env,clear=True),patch.object(orchestrate.subprocess,'check_output',return_value='b'*40),patch.object(orchestrate,'GitHubClient',return_value=github),patch.object(orchestrate,'AppleClient'),patch.object(orchestrate,'run',return_value=result) as run,redirect_stdout(io.StringIO()):
            orchestrate.main()
        github.bound_identity.assert_called_once_with('0.1.0')
        self.assertEqual(run.call_args.args[0].commit,'a'*40)
        self.assertIs(run.call_args.kwargs['resume_only'],True)

    def test_resume_never_bypasses_checkout_default_branch_or_boolean_validation(self):
        from unittest.mock import Mock,patch
        github=GitHub();github.base='fixture';github._json=Mock(return_value={'default_branch':'main'});github.bound_identity=Mock()
        base={'RELEASE_VERSION':'0.1.0','RELEASE_COMMIT':'b'*40,'RELEASE_RESUME':'true','GITHUB_REPOSITORY':'bigtomcat6/sluice','GITHUB_REF':'refs/heads/main'}
        for changes,checkout,code in [({},'c'*40,'checkout_source_mismatch'),({'GITHUB_REF':'refs/heads/other'},'b'*40,'default_branch_context_required'),({'RELEASE_RESUME':'yes'},'b'*40,'invalid_resume_mode')]:
            with self.subTest(code=code),patch.dict(orchestrate.os.environ,{**base,**changes},clear=True),patch.object(orchestrate.subprocess,'check_output',return_value=checkout),patch.object(orchestrate,'GitHubClient',return_value=github),patch.object(orchestrate,'run') as run:
                with self.assertRaisesRegex(ReleaseError,code):orchestrate.main()
                run.assert_not_called()
        github.bound_identity.assert_not_called()

    def test_resume_only_verifies_the_bound_run_without_creating_or_rewriting(self):
        from unittest.mock import patch
        apple=Apple();github=GitHub()
        github.journal={'commit':'a'*40,'reference_id':'ref','workflow_id':'workflow','product_id':'product','run_id':RUN,'phase':'bound'}
        with tempfile.TemporaryDirectory() as tmp,patch.object(github,'ensure_draft',side_effect=AssertionError('new draft')),patch.object(github,'write_journal',side_effect=AssertionError('journal rewrite')):
            result=orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),resume_only=True)
        self.assertEqual(result['cloud_run_id'],RUN);self.assertEqual(apple.posts,0);self.assertEqual(github.verified,1)

    def test_resume_only_refuses_missing_unbound_or_wrong_resource_journals(self):
        from unittest.mock import patch
        for journal in [None,{'run_id':None,'phase':'prepared'},{'run_id':RUN,'phase':'bound','commit':'a'*40,'reference_id':'wrong','workflow_id':'workflow','product_id':'product'}]:
            apple=Apple();github=GitHub();github.journal=journal
            with self.subTest(journal=journal),tempfile.TemporaryDirectory() as tmp,patch.object(github,'ensure_draft',side_effect=AssertionError('new draft')):
                with self.assertRaises(ReleaseError):orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),resume_only=True)
            self.assertEqual((apple.posts,github.verified),(0,0))

    def test_membership_proof_never_overrides_a_conflicting_product(self):
        apple=Apple();build=apple.build(RUN);build['_verified_product_id']='product'
        build['relationships']['product']['data']['id']='other'
        with self.assertRaisesRegex(ReleaseError,'resource_mismatch'):
            orchestrate.validate_build(build,parse_identity('0.1.0','a'*40),'workflow','product','ref')
        build['relationships']['product']['data']=None
        self.assertTrue(orchestrate.validate_build(build,parse_identity('0.1.0','a'*40),'workflow','product','ref'))

    def test_non_stable_or_out_of_series_version_has_no_release_side_effects(self):
        from unittest.mock import patch
        for version in ['0.1.0-beta.1','0.2.0','1.0.0']:
            with self.subTest(version=version),tempfile.TemporaryDirectory() as tmp:
                apple=Apple();github=GitHub()
                with patch.object(github,'ensure_draft',side_effect=AssertionError('created release')):
                    with self.assertRaisesRegex(ReleaseError,'stable_0_1_x_version_required'):
                        orchestrate.run(parse_identity(version,'a'*40),apple,github,lambda:0,100,Path(tmp))
                self.assertEqual(apple.posts,0)

    def test_final_asset_verification_cannot_succeed_after_total_deadline(self):
        ticks=[0];apple=Apple();github=GitHub()
        def verify(*args):ticks[0]=101;return {'status':'late'}
        github.verify_assets=verify
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ReleaseError,'deadline_exceeded'):
                orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:ticks[0],100,Path(tmp))
            self.assertFalse((Path(tmp)/'verified-release.json').exists())

    def run_flow(self,apple,github):
        with tempfile.TemporaryDirectory() as tmp:return orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp))
    def test_unknown_response_is_reconciled_without_a_second_post_even_on_retry(self):
        apple=Apple();github=GitHub();apple.unknown=True
        self.assertEqual(self.run_flow(apple,github)['cloud_run_id'],RUN)
        self.assertEqual(self.run_flow(apple,github)['cloud_run_id'],RUN)
        self.assertEqual(apple.posts,1)
    def test_ambiguous_new_builds_fail_without_guessing_or_reposting(self):
        apple=Apple();github=GitHub();apple.unknown=True;apple.ambiguous=True
        with self.assertRaisesRegex(ReleaseError,'ambiguous'):self.run_flow(apple,github)
        self.assertEqual(apple.posts,1);self.assertEqual(github.verified,0)
    def test_failure_cancellation_and_wrong_source_never_verify_assets(self):
        for status,sha in [('FAILED','a'*40),('CANCELED','a'*40),('SUCCEEDED','b'*40)]:
            apple=Apple();github=GitHub();apple.status=status;apple.sha=sha
            with self.assertRaises(ReleaseError):self.run_flow(apple,github)
            self.assertEqual(github.verified,0)
    def test_deadline_prevents_any_cloud_creation(self):
        apple=Apple();github=GitHub()
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(ReleaseError):orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:101,100,Path(tmp))
        self.assertEqual(apple.posts,0)

    def test_poll_timeout_can_resume_the_same_build_without_reposting(self):
        from unittest.mock import patch
        apple=Apple();github=GitHub();original=apple.read_build
        def pending(id):
            build=original(id);build['attributes'].update(executionProgress='RUNNING',completionStatus=None);return build
        apple.read_build=pending
        ticks=iter(range(0,1000,20))
        with tempfile.TemporaryDirectory() as tmp,patch.object(orchestrate,'sleep',lambda _:None):
            with self.assertRaisesRegex(ReleaseError,'deadline'):
                orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:next(ticks),100,Path(tmp))
        self.assertEqual(apple.posts,1);self.assertEqual(github.verified,0)
        apple.read_build=original
        self.assertEqual(self.run_flow(apple,github)['cloud_run_id'],RUN)
        self.assertEqual(apple.posts,1)

    def test_unknown_response_waits_for_a_queued_build_source_within_the_total_budget(self):
        from unittest.mock import patch
        apple=Apple();github=GitHub();apple.unknown=True
        class Clock:
            value=0
            def now(self):return self.value
            def sleep(self,seconds):self.value+=seconds
        clock=Clock();original=apple.list_builds
        apple.list_builds=lambda *args:[] if apple.posts and clock.value<70 else original(*args)
        with tempfile.TemporaryDirectory() as tmp,patch.object(orchestrate,'sleep',clock.sleep):
            result=orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,clock.now,200,Path(tmp))
        self.assertEqual(result['cloud_run_id'],RUN);self.assertEqual(apple.posts,1)

    def test_new_tag_visibility_is_retried_without_creating_a_build_early(self):
        from unittest.mock import patch
        apple=Apple();github=GitHub();attempts=[]
        def resolve(*args):
            attempts.append(1)
            if len(attempts)<3:raise ReleaseError('cloud_tag_reference_missing')
            return 'ref'
        apple.resolve_reference=resolve
        with patch.object(orchestrate,'sleep',lambda _:None):result=self.run_flow(apple,github)
        self.assertEqual(result['cloud_run_id'],RUN);self.assertEqual(apple.posts,1);self.assertEqual(len(attempts),3)

    def test_pending_empty_source_waits_but_terminal_missing_or_wrong_source_fails(self):
        from unittest.mock import patch
        apple=Apple();github=GitHub();reads=[]
        def read(id):
            build=apple.build(id);reads.append(id)
            if len(reads)==1:
                build['attributes'].update(executionProgress='PENDING',completionStatus=None,sourceCommit={'commitSha':''})
            return build
        apple.read_build=read
        with patch.object(orchestrate,'sleep',lambda _:None):self.run_flow(apple,github)
        self.assertEqual((apple.posts,len(reads),github.verified),(1,2,1))
        for progress,sha in [('COMPLETE',''),('RUNNING','b'*40)]:
            build=apple.build(RUN);build['attributes'].update(executionProgress=progress,sourceCommit={'commitSha':sha})
            with self.assertRaisesRegex(ReleaseError,'source_mismatch'):
                orchestrate.validate_build(build,parse_identity('0.1.0','a'*40),'workflow','product','ref',allow_pending=True)


def _git(root,*args):
    environment={**os.environ,'GIT_AUTHOR_NAME':'release-fixture','GIT_AUTHOR_EMAIL':'release-fixture@example.com',
                 'GIT_COMMITTER_NAME':'release-fixture','GIT_COMMITTER_EMAIL':'release-fixture@example.com'}
    options=['-c','commit.gpgsign=false','-c','tag.gpgsign=false']
    return subprocess.check_output(['git',*options,*args],cwd=root,text=True,stderr=subprocess.DEVNULL,env=environment).strip()


def _commit(root,message):
    _git(root,'commit','--allow-empty','-m',message)
    return _git(root,'rev-parse','HEAD')


def _history(root):
    """Two main commits, one unmerged commit, one annotated tag and one blob."""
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


class MainClient:
    def __init__(self,transport,repository,token_ref,*,expected_team_id=None,candidate_tag=None):
        self.base='fixture';self.candidate_tag=candidate_tag
    def _json(self,*args):return {'default_branch':'main'}


def _main_env(commit,*,resume='false',promote='false',sha=None):
    environment={'RELEASE_VERSION':'0.1.0','RELEASE_COMMIT':commit,'RELEASE_RESUME':resume,'RELEASE_PROMOTE':promote,
                 'GITHUB_REPOSITORY':'bigtomcat6/sluice','GITHUB_REF':'refs/heads/main',
                 'GITHUB_RUN_ID':'42','GITHUB_RUN_ATTEMPT':'1','ASC_PRIVATE_KEY_P8':'public-fixture',
                 'ASC_ISSUER_ID':'issuer','ASC_KEY_ID':'key','XCODE_CLOUD_PRODUCT_ID':'product',
                 'XCODE_CLOUD_WORKFLOW_ID':'workflow'}
    if sha is not None:environment['RELEASE_REQUESTED_SHA']=sha
    return environment


def _run_result(commit):
    return {'version':'0.1.0','commit':commit,'cloud_run_id':RUN,'dmg_sha256':'0'*64,'release_id':1}


class ReleaseWorkflowTests(unittest.TestCase):
    def test_the_trusted_workflow_waits_and_auto_promotes_only_a_new_attempt(self):
        root=Path(__file__).resolve().parents[3]
        workflow=(root/'.github/workflows/release-macos.yml').read_text()
        self.assertIn('auto-promote:',workflow)
        self.assertIn('needs.release.outputs.candidate_tag',workflow)
        self.assertIn("RELEASE_WAIT_FOR_GATES: 'true'",workflow)
        self.assertIn("RELEASE_DEADLINE_MINUTES: '330'",workflow)
        self.assertIn('timeout-minutes: 350',workflow)
        self.assertIn('needs.release.result == \'success\' && inputs.resume == false && inputs.promote == false',workflow)
        self.assertIn('Export the candidate tag for automatic promotion',workflow)
        for output in ['release_id','cloud_run_id','dmg_sha256','proof_sha256']:
            self.assertIn('needs.release.outputs.'+output,workflow)
            self.assertIn('RELEASE_PINNED_',workflow)
        self.assertIn("RELEASE_PINNED_PROOF_SHA256: ${{ needs.release.outputs.proof_sha256 }}",workflow)
        self.assertIn('new_candidate_rerun_refused',workflow)


class GateWaitTests(unittest.TestCase):
    def test_linux_status_turning_pending_during_proof_waits_for_a_new_proof(self):
        from unittest.mock import patch
        for phase in ('poll','after-tag'):
            with self.subTest(phase=phase),tempfile.TemporaryDirectory() as tmp, \
                 patch.dict(os.environ,{'FIXTURE_GH_TOKEN':'fixture'}):
                identity=parse_identity('0.1.0','a'*40);clock=GateClock();api=Api()
                client=GitHubClient(api,orchestrate.TARGET_REPOSITORY,'FIXTURE_GH_TOKEN',
                                    candidate_tag=candidate_tag(identity,'fixture'))
                release=client.ensure_draft(identity)
                client.write_journal(release,{'commit':identity.commit,'reference_id':'ref','workflow_id':'workflow',
                                              'product_id':'product','run_id':RUN,'phase':'bound'})
                api.calls.clear()
                old=api.statuses[0]
                api.statuses.append({'context':EXTERNAL_REGRESSION_CONTEXT,'state':'success',
                                     'creator':{'login':'bigtomcat6'}})
                def pending():api.statuses.insert(0,{**old,'state':'pending'})
                if phase=='poll':api.on_run=pending
                else:
                    original=api.request
                    def request(method,url,**kwargs):
                        response=original(method,url,**kwargs)
                        if method=='POST' and url.endswith('/git/refs'):api.on_run=pending
                        return response
                    api.request=request
                def sleep_for_new_proof(seconds):
                    self.assertTrue(api.releases[0]['draft'])
                    api.statuses.insert(0,{**old,'target_url':old['target_url'][:-1]+'2'})
                    api.run={**api.run,'id':2}
                    clock.sleep(seconds)
                with patch.object(orchestrate,'sleep',sleep_for_new_proof), \
                     patch.object(client,'verify_assets',return_value={'checks':{'unit_regression':False}}):
                    result=orchestrate.run(identity,Apple(),client,clock.now,1000,Path(tmp),
                                           resume_only=True,promote=True,wait_for_gates=True)
                self.assertGreater(clock.value,0)
                self.assertTrue(any(url.endswith('/actions/runs/2') for _,url,_ in api.calls))
                self.assertEqual([method for method,_,_ in api.calls if method!='GET'],['POST','PATCH'])
                self.assertEqual(result['status'],'published')

    def test_transient_status_reads_are_retried_within_the_bound(self):
        from unittest.mock import patch
        clock=GateClock()
        reads={'linux':0}
        def ready(identity):return {'state':'ready'}
        def retry_then_ready(identity):
            reads['linux']+=1
            if reads['linux']==1:raise ReleaseError('github_http_502')
            return {'state':'ready'}
        with patch.object(orchestrate,'sleep',clock.sleep):
            orchestrate.wait_for_promotion_gates(parse_identity('0.1.0','a'*40),
                type('GitHub',(),{'external_regression_state':staticmethod(ready),
                                  'linux_race_state':staticmethod(retry_then_ready)})(),
                clock.now,10000)
        self.assertEqual(reads['linux'],2)
        self.assertGreaterEqual(clock.value,60)

    def test_permanent_or_trusted_errors_fail_immediately(self):
        from unittest.mock import patch
        clock=GateClock()
        for code in ['github_http_401','github_json_invalid','external_regression_proof_invalid']:
            def failing(identity,code=code):raise ReleaseError(code)
            with self.subTest(code=code),patch.object(orchestrate,'sleep',side_effect=AssertionError('waited after permanent error')):
                with self.assertRaisesRegex(ReleaseError,code):
                    orchestrate.wait_for_promotion_gates(parse_identity('0.1.0','a'*40),
                        type('GitHub',(),{'external_regression_state':staticmethod(failing),
                                          'linux_race_state':lambda self,identity:{'state':'ready'}})(),
                        clock.now,10000)

    def test_promotion_binds_the_staged_updater_verifier(self):
        apple=Apple();github=GitHub()
        github.journal={'commit':'a'*40,'reference_id':'ref','workflow_id':'workflow','product_id':'product','run_id':RUN,'phase':'bound'}
        with tempfile.TemporaryDirectory() as tmp:
            orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),
                            resume_only=True,promote=True)
        self.assertEqual(github.promoted,1)
        # The updater verification hooks into promotion; a v2 candidate can
        # only publish after it consumes the exact staged archive and signature.
        # Promotion runs on the Linux release runner, so it must use the
        # portable verifier, never the pinned-macOS-toolchain one.
        self.assertIs(github.promote_kwargs['verify_updater'],
                      orchestrate.updater_artifacts.verify_promoted)
        self.assertIsNone(github.promote_kwargs['pinned_proof'])


class RequestedCandidateTests(unittest.TestCase):
    def test_empty_requested_sha_keeps_the_dispatch_helper_as_identity(self):
        import io
        from contextlib import redirect_stdout
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as tmp:
            _,helper,_,_,_=_history(Path(tmp))
            with _inside(tmp),patch.dict(orchestrate.os.environ,_main_env(helper),clear=True), \
                 patch.object(orchestrate,'GitHubClient',side_effect=MainClient) as client, \
                 patch.object(orchestrate,'AppleClient'), \
                 patch.object(orchestrate,'run',return_value=_run_result(helper)) as run, \
                 redirect_stdout(io.StringIO()):
                orchestrate.main()
        self.assertEqual(run.call_args.args[0].commit,helper)
        self.assertEqual(client.call_args.kwargs['candidate_tag'],
                         candidate_tag(parse_identity('0.1.0',helper),'42-1'))

    def test_requested_ancestor_sha_is_normalized_and_used_for_identity_and_candidate_tag(self):
        import io
        from contextlib import redirect_stdout
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as tmp:
            candidate,helper,_,_,_=_history(Path(tmp))
            with _inside(tmp),patch.dict(orchestrate.os.environ,_main_env(helper,sha=candidate.upper()),clear=True), \
                 patch.object(orchestrate,'GitHubClient',side_effect=MainClient) as client, \
                 patch.object(orchestrate,'AppleClient'), \
                 patch.object(orchestrate,'run',return_value=_run_result(candidate)) as run, \
                 redirect_stdout(io.StringIO()):
                orchestrate.main()
        self.assertNotEqual(candidate.upper(),candidate)
        self.assertEqual(run.call_args.args[0].commit,candidate)
        self.assertEqual(client.call_args.kwargs['candidate_tag'],
                         candidate_tag(parse_identity('0.1.0',candidate),'42-1'))

    def test_requested_sha_equal_to_the_helper_is_accepted(self):
        import io
        from contextlib import redirect_stdout
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as tmp:
            _,helper,_,_,_=_history(Path(tmp))
            with _inside(tmp),patch.dict(orchestrate.os.environ,_main_env(helper,sha=helper.upper()),clear=True), \
                 patch.object(orchestrate,'GitHubClient',side_effect=MainClient) as client, \
                 patch.object(orchestrate,'AppleClient'), \
                 patch.object(orchestrate,'run',return_value=_run_result(helper)) as run, \
                 redirect_stdout(io.StringIO()):
                orchestrate.main()
        self.assertEqual(run.call_args.args[0].commit,helper)
        self.assertEqual(client.call_args.kwargs['candidate_tag'],
                         candidate_tag(parse_identity('0.1.0',helper),'42-1'))

    def test_candidate_identity_is_used_for_reference_draft_and_verification(self):
        identity=parse_identity('0.1.0','d'*40)
        apple=Apple();apple.sha=identity.commit
        github=GitHub();github.candidate_tag=candidate_tag(identity,'fixture')
        references=[];drafts=[];verified=[]
        original_resolve=apple.resolve_reference
        def resolve(*args):references.append(args);return original_resolve(*args)
        apple.resolve_reference=resolve
        def ensure_draft(value):drafts.append(value);return 1
        github.ensure_draft=ensure_draft
        def verify_assets(release,value,run,work):verified.append((value.commit,run));return {'cloud_run_id':run,'commit':value.commit}
        github.verify_assets=verify_assets
        with tempfile.TemporaryDirectory() as tmp:
            result=orchestrate.run(identity,apple,github,lambda:0,100,Path(tmp))
        self.assertEqual(result['commit'],identity.commit)
        self.assertEqual(drafts,[identity])
        self.assertEqual(references[0],('refs/tags/'+github.candidate_tag,identity.commit))
        self.assertEqual(verified,[(identity.commit,RUN)])

    def test_requested_sha_rejects_invalid_lengths_objects_and_non_ancestors(self):
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as tmp:
            _,helper,sibling,tag_object,blob=_history(Path(tmp))
            cases=[('a'*39,'requested_sha_invalid'),('a'*41,'requested_sha_invalid'),
                   ('g'*40,'requested_sha_invalid'),('a'*40+'\n','requested_sha_invalid'),
                   ('Ａ'*40,'requested_sha_invalid'),(tag_object,'requested_sha_not_commit'),
                   (blob,'requested_sha_not_commit'),('f'*40,'requested_sha_not_commit'),
                   (sibling,'requested_sha_not_ancestor')]
            for requested,code in cases:
                with self.subTest(code=code,requested=requested), \
                     patch.dict(orchestrate.os.environ,_main_env(helper,sha=requested),clear=True), \
                     patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github client created')), \
                     patch.object(orchestrate,'AppleClient',side_effect=AssertionError('apple client created')), \
                     patch.object(orchestrate,'run',side_effect=AssertionError('run started')), \
                     _inside(tmp):
                    with self.assertRaises(ReleaseError) as raised:orchestrate.main()
                self.assertEqual(raised.exception.code,code)

    def test_main_auto_promotion_mode_waits_with_an_aligned_deadline_and_exports_the_candidate_tag(self):
        import io
        from contextlib import redirect_stdout
        from unittest.mock import Mock,patch
        identity=parse_identity('0.1.0','a'*40);tag=candidate_tag(identity,'fixture')
        github=GitHub();github.base='fixture';github._json=Mock(return_value={'default_branch':'main'})
        github.bound_identity=Mock(return_value=identity)
        env=_main_env('b'*40,resume='true',promote='true')
        env.update({'RELEASE_CANDIDATE':tag,'RELEASE_WAIT_FOR_GATES':'true','RELEASE_DEADLINE_MINUTES':'330',
                    'RELEASE_PINNED_RELEASE_ID':'1','RELEASE_PINNED_CLOUD_RUN_ID':RUN,
                    'RELEASE_PINNED_DMG_SHA256':'0'*64,'RELEASE_PINNED_PROOF_SHA256':'1'*64})
        result={'version':'0.1.0','commit':identity.commit,'cloud_run_id':RUN,'dmg_sha256':'0'*64,
                'release_id':1,'status':'published','candidate_tag':tag,'proof_sha256':'1'*64}
        with tempfile.TemporaryDirectory() as tmp:
            result_path=Path(tmp)/'result.json';env['RELEASE_RESULT_PATH']=str(result_path)
            before=orchestrate.time.monotonic()
            with patch.dict(orchestrate.os.environ,env,clear=True), \
                 patch.object(orchestrate.subprocess,'check_output',return_value='b'*40), \
                 patch.object(orchestrate,'GitHubClient',return_value=github), \
                 patch.object(orchestrate,'AppleClient'), \
                 patch.object(orchestrate,'run',return_value=result) as run, \
                 redirect_stdout(io.StringIO()):
                orchestrate.main()
            deadline=run.call_args.args[4]
            written=json.loads(result_path.read_text())
        self.assertIs(run.call_args.kwargs['wait_for_gates'],True)
        self.assertEqual(run.call_args.kwargs['pinned_proof'],
                         {'release_id':1,'cloud_run_id':RUN,'dmg_sha256':'0'*64,'proof_sha256':'1'*64})
        self.assertTrue(329*60<=deadline-before<=331*60)
        self.assertEqual(written['candidate_tag'],tag)
        self.assertEqual(written['proof_sha256'],'1'*64)
        self.assertEqual(written['status'],'published')

    def test_main_rejects_partial_or_invalid_pinned_proof_before_release_work(self):
        from unittest.mock import patch
        base=_main_env('b'*40,resume='true',promote='true')
        pin={'RELEASE_PINNED_RELEASE_ID':'1','RELEASE_PINNED_CLOUD_RUN_ID':RUN,
             'RELEASE_PINNED_DMG_SHA256':'0'*64,'RELEASE_PINNED_PROOF_SHA256':'1'*64}
        cases=[({**pin,'RELEASE_PINNED_PROOF_SHA256':''},'release_proof_pin_incomplete'),
               ({**pin,'RELEASE_PINNED_RELEASE_ID':'-1'},'release_proof_pin_invalid'),
               ({**pin,'RELEASE_PINNED_DMG_SHA256':'0'*63},'release_proof_pin_invalid'),
               ({**pin,'RELEASE_PINNED_PROOF_SHA256':'g'*64},'release_proof_pin_invalid'),
               ({**pin,'RELEASE_PINNED_CLOUD_RUN_ID':''},'release_proof_pin_incomplete'),
               ({'RELEASE_WAIT_FOR_GATES':'true'},'release_proof_pin_incomplete')]
        for pin_values,code in cases:
            with self.subTest(code=code),patch.dict(orchestrate.os.environ,{**base,**pin_values},clear=True), \
                 patch.object(orchestrate.subprocess,'check_output',side_effect=AssertionError('git ran')), \
                 patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github client created')), \
                 patch.object(orchestrate,'run',side_effect=AssertionError('run started')):
                with self.assertRaisesRegex(ReleaseError,code):orchestrate.main()

    def test_new_candidate_full_rerun_is_refused_before_github_or_cloud_side_effects(self):
        from unittest.mock import patch
        env=_main_env('b'*40);env['GITHUB_RUN_ATTEMPT']='2'
        with patch.dict(orchestrate.os.environ,env,clear=True), \
             patch.object(orchestrate.subprocess,'check_output',side_effect=AssertionError('git ran')), \
             patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github client created')), \
             patch.object(orchestrate,'AppleClient',side_effect=AssertionError('apple client created')), \
             patch.object(orchestrate,'run',side_effect=AssertionError('run started')):
            with self.assertRaisesRegex(ReleaseError,'new_candidate_rerun_refused'):orchestrate.main()

    def test_manual_resume_keeps_working_on_a_later_run_attempt(self):
        env=_main_env('b'*40,resume='true');env['GITHUB_RUN_ATTEMPT']='2'
        self.assertEqual(orchestrate._new_candidate_attempt(env),None)
        self.assertEqual(orchestrate._new_candidate_attempt(_main_env('b'*40)),'1')
        rerun=_main_env('b'*40);rerun['GITHUB_RUN_ATTEMPT']='2'
        with self.assertRaisesRegex(ReleaseError,'new_candidate_rerun_refused'):
            orchestrate._new_candidate_attempt(rerun)

    def test_run_refuses_a_pinned_proof_without_a_candidate_resume(self):
        apple=Apple();github=GitHub()
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ReleaseError,'release_proof_pin_requires_candidate_resume'):
                orchestrate.run(parse_identity('0.1.0','a'*40),apple,github,lambda:0,100,Path(tmp),
                                pinned_proof={'release_id':1,'cloud_run_id':RUN,'dmg_sha256':'0'*64,'proof_sha256':'1'*64})
        self.assertEqual((apple.posts,github.verified,github.promoted),(0,0,0))

    def test_auto_promotion_requires_the_build_fingerprint_to_match_the_reverified_candidate(self):
        import hashlib
        from scripts.release.github import verification_proof,proof_sha256
        identity=parse_identity('0.1.0','a'*40)
        image=b'immutable candidate bytes';digest=hashlib.sha256(image).hexdigest()
        filename='Sluice-0.1.0-macos-arm64.dmg'
        sidecar=(digest+'  '+filename+'\n').encode();manifest=b'{"fixture":"manifest"}'
        assets=[{'name':filename,'id':11,'size':len(image),'sha256':digest},
                {'name':filename+'.sha256','id':12,'size':len(sidecar),
                 'sha256':hashlib.sha256(sidecar).hexdigest()},
                {'name':'release-manifest.json','id':13,'size':len(manifest),
                 'sha256':hashlib.sha256(manifest).hexdigest()}]
        verified={'version':'0.1.0','commit':identity.commit,'cloud_run_id':RUN,'dmg_sha256':digest,
                  'release_id':1,'checks':{'unit_regression':False},'assets':assets}
        proof=verification_proof(verified,identity)
        pin={'release_id':1,'cloud_run_id':RUN,'dmg_sha256':digest,
             'proof_sha256':proof_sha256(proof)}
        def github_fixture():
            apple=Apple();github=GitHub()
            github.journal={'commit':identity.commit,'reference_id':'ref','workflow_id':'workflow',
                            'product_id':'product','run_id':RUN,'phase':'bound'}
            def verify_assets(*args):github.verified+=1;return json.loads(json.dumps(verified))
            def promote(*args,**kwargs):
                github.promoted+=1
                return {**verified,'status':'published','proof_sha256':proof_sha256(proof)}
            github.verify_assets=verify_assets
            github.promote=promote
            return apple,github
        apple,github=github_fixture()
        with tempfile.TemporaryDirectory() as tmp:
            result=orchestrate.run(identity,apple,github,lambda:0,100,Path(tmp),
                                   resume_only=True,promote=True,pinned_proof=pin)
        self.assertEqual((github.verified,github.promoted),(1,1))
        self.assertEqual(result['proof_sha256'],pin['proof_sha256'])
        invalid=[{**pin,'release_id':2},
                 {**pin,'dmg_sha256':'0'*64},
                 {**pin,'proof_sha256':'0'*64}]
        for changed in invalid:
            apple,github=github_fixture()
            with self.subTest(changed=changed),tempfile.TemporaryDirectory() as tmp:
                with self.assertRaisesRegex(ReleaseError,'release_proof_mismatch'):
                    orchestrate.run(identity,apple,github,lambda:0,100,Path(tmp),
                                    resume_only=True,promote=True,pinned_proof=changed)
            self.assertEqual((github.verified,github.promoted),(1,0))

    def test_main_rejects_invalid_gate_wait_mode_or_deadline_before_release_work(self):
        from unittest.mock import patch
        base=_main_env('b'*40)
        cases=[({'RELEASE_WAIT_FOR_GATES':'yes'},'invalid_gate_wait_mode'),
               ({'RELEASE_WAIT_FOR_GATES':'true'},'gate_wait_requires_promotion'),
               ({'RELEASE_DEADLINE_MINUTES':'0'},'release_deadline_invalid'),
               ({'RELEASE_DEADLINE_MINUTES':'351'},'release_deadline_invalid'),
               ({'RELEASE_DEADLINE_MINUTES':'1.5'},'release_deadline_invalid')]
        for changes,code in cases:
            with self.subTest(code=code),patch.dict(orchestrate.os.environ,{**base,**changes},clear=True), \
                 patch.object(orchestrate.subprocess,'check_output',side_effect=AssertionError('git ran')), \
                 patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github client created')), \
                 patch.object(orchestrate,'run',side_effect=AssertionError('run started')):
                with self.assertRaisesRegex(ReleaseError,code):orchestrate.main()

    def test_resume_rejects_any_requested_sha_before_git_or_release_work(self):
        from unittest.mock import patch
        for requested in ['a'*40,'not-a-sha']:
            with self.subTest(requested=requested), \
                 patch.dict(orchestrate.os.environ,_main_env('b'*40,resume='true',sha=requested),clear=True), \
                 patch.object(orchestrate.subprocess,'check_output',side_effect=AssertionError('git ran')), \
                 patch.object(orchestrate,'GitHubClient',side_effect=AssertionError('github client created')), \
                 patch.object(orchestrate,'run',side_effect=AssertionError('run started')):
                with self.assertRaises(ReleaseError) as raised:orchestrate.main()
            self.assertEqual(raised.exception.code,'requested_sha_resume_conflict')
