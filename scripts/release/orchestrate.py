"""Manual Linux release entry: durable reconciliation, never a blind build retry."""
import datetime
import json
import os
import re
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import uuid
from .apple import AppleClient,BuildOutcomeUnknown,relation
from .contract import ReleaseError,parse_identity,require_distribution_version,candidate_tag,parse_candidate_tag
from .github import GitHubClient,LinuxRacePending,canonical_id,retryable_gate_read,require_verification_proof
from .http import CurlTransport
from . import updater_artifacts

sleep=time.sleep
TARGET_REPOSITORY='bigtomcat6/sluice'


def _check_time(clock,deadline):
    remaining=deadline-clock()
    if remaining<=0:raise ReleaseError('release_deadline_exceeded')
    return remaining


GATE_POLL_SECONDS=60
PIN_KEYS=('RELEASE_PINNED_RELEASE_ID','RELEASE_PINNED_CLOUD_RUN_ID',
          'RELEASE_PINNED_DMG_SHA256','RELEASE_PINNED_PROOF_SHA256')


def _new_candidate_attempt(env):
    """Return the attempt that may mint a candidate, or None for recovery.

    A full workflow re-run keeps the run id and increments GITHUB_RUN_ATTEMPT.
    It must never mint another candidate (new draft tag plus Cloud build); the
    supported recovery is a manual resume/promote dispatch of the original tag.
    """
    if env.get('RELEASE_RESUME','false')=='true' or env.get('RELEASE_PROMOTE','false')=='true':
        return None
    attempt=env.get('GITHUB_RUN_ATTEMPT','1')
    if attempt!='1':raise ReleaseError('new_candidate_rerun_refused')
    return attempt


def _pinned_proof(env):
    """Parse the build job's verification fingerprint; all-or-nothing."""
    values=[env.get(key,'') for key in PIN_KEYS]
    if not any(values):return None
    if not all(values):raise ReleaseError('release_proof_pin_incomplete')
    release_id,cloud_run_id,dmg_sha256,digest=values
    if not re.fullmatch(r'[1-9][0-9]{0,18}',release_id,flags=re.ASCII):
        raise ReleaseError('release_proof_pin_invalid')
    if not isinstance(cloud_run_id,str) or not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9-]{0,127}',cloud_run_id,flags=re.ASCII):
        raise ReleaseError('release_proof_pin_invalid')
    if not re.fullmatch('[0-9a-f]{64}',dmg_sha256) or not re.fullmatch('[0-9a-f]{64}',digest):
        raise ReleaseError('release_proof_pin_invalid')
    return {'release_id':int(release_id),'cloud_run_id':cloud_run_id,
            'dmg_sha256':dmg_sha256,'proof_sha256':digest}


def wait_for_promotion_gates(identity,github,clock,deadline):
    """Wait for the two external gates, but never publish on an unverified proof."""
    announced=None;waited=False;confirmed=False
    while True:
        pending=[]
        for name,read in [('macos_regression',github.external_regression_state),
                          ('linux_race',github.linux_race_state)]:
            try:state=read(identity)
            except ReleaseError as error:
                if not retryable_gate_read(error):raise
                state={'state':'pending','reason':error.code,'code':error.code}
            if state['state']=='failed':
                print(json.dumps({'event':'promotion_gate_failed','gate':name,
                                  'reason':state.get('reason'),'code':state.get('code')}),flush=True)
                raise ReleaseError(state.get('code') or 'promotion_gate_not_verified')
            if state['state']!='ready':pending.append([name,state.get('reason','pending')])
        if not pending:
            # An immediately ready snapshot is confirmed once. Readiness that
            # follows a wait is already the newest poll; promotion rechecks the
            # same pair again immediately before its writes.
            if waited or confirmed:
                print(json.dumps({'event':'promotion_gates_ready','commit':identity.commit}),flush=True)
                return
            confirmed=True
            continue
        waited=True;confirmed=False
        snapshot=json.dumps(pending,sort_keys=True)
        if snapshot!=announced:
            print(json.dumps({'event':'promotion_gates_wait','pending':dict(pending)}),flush=True)
            announced=snapshot
        sleep(min(GATE_POLL_SECONDS,_check_time(clock,deadline)))


def _date(value):
    # Apple emits 1..6 fractional digits; Python 3.9 accepts only 3 or 6.
    # Normalize precision without changing the instant or accepting naive dates.
    try:
        match=re.fullmatch(r'(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,6}))?(Z|[+-]\d{2}:\d{2})',value)
        if match is None:raise ValueError()
        date,fraction,zone=match.groups()
        normalized=date+('.'+fraction.ljust(6,'0') if fraction else '')+zone.replace('Z','+00:00')
        return datetime.datetime.fromisoformat(normalized).timestamp()
    except (ValueError,TypeError,AttributeError):raise ReleaseError('cloud_date_invalid') from None


def resolve_requested_commit(helper_commit,requested):
    """Select the optional candidate commit from the dispatch commit's history.

    The helper commit stays the one checked out and run; only the immutable
    source identity for the candidate tag, draft and Cloud build is selected.
    """
    if not requested:return helper_commit
    if not isinstance(requested,str) or not re.fullmatch('[0-9a-fA-F]{40}',requested,flags=re.ASCII):
        raise ReleaseError('requested_sha_invalid')
    commit=requested.lower()
    if commit==helper_commit:return commit
    try:
        kind=subprocess.check_output(['git','cat-file','-t',commit],text=True,stderr=subprocess.DEVNULL).strip()
    except (OSError,subprocess.CalledProcessError):raise ReleaseError('requested_sha_not_commit') from None
    if kind!='commit':raise ReleaseError('requested_sha_not_commit')
    try:
        subprocess.check_output(['git','merge-base','--is-ancestor',commit,helper_commit],text=True,stderr=subprocess.DEVNULL)
    except (OSError,subprocess.CalledProcessError):raise ReleaseError('requested_sha_not_ancestor') from None
    return commit


def validate_build(build,identity,workflow,product,reference,*,allow_pending=False):
    owner=relation(build,'product')
    if owner is None:owner=build.get('_verified_product_id')
    if canonical_id(relation(build,'workflow'))!=canonical_id(workflow) or canonical_id(owner)!=canonical_id(product) or relation(build,'sourceBranchOrTag')!=reference:
        raise ReleaseError('cloud_build_resource_mismatch')
    attributes=build.get('attributes',{})
    if attributes.get('isPullRequestBuild') is not False:raise ReleaseError('cloud_pull_request_build_refused')
    commit=(attributes.get('sourceCommit') or {}).get('commitSha')
    if commit in [None,''] and allow_pending and attributes.get('executionProgress')!='COMPLETE':return False
    if commit!=identity.commit:
        observed=commit if isinstance(commit,str) and re.fullmatch('[0-9a-fA-F]{40}',commit) else 'unavailable'
        progress=attributes.get('executionProgress')
        print(json.dumps({'event':'cloud_source_check','expected':identity.commit,'observed':observed,
                          'progress':progress if progress in ['PENDING','RUNNING','COMPLETE'] else 'unknown'}),flush=True)
        raise ReleaseError('cloud_build_source_mismatch')
    return True


def run(identity,apple,github,clock,deadline,work:Path,*,resume_only=False,promote=False,wait_for_gates=False,pinned_proof=None):
    if wait_for_gates and not promote:raise ReleaseError('gate_wait_requires_promotion')
    if pinned_proof is not None and (not resume_only or not github.candidate_tag):
        raise ReleaseError('release_proof_pin_requires_candidate_resume')
    require_distribution_version(identity)
    if promote and (not resume_only or not github.candidate_tag):raise ReleaseError('promotion_requires_candidate_resume')
    tag=github.candidate_tag or identity.tag
    if github.candidate_tag and parse_candidate_tag(tag,identity.commit)!=identity:raise ReleaseError('release_candidate_mismatch')
    for client in [apple,github]:
        transport=getattr(client,'transport',None)
        if isinstance(transport,CurlTransport):transport.set_deadline(clock,deadline)
    _check_time(clock,deadline);work.mkdir(parents=True,exist_ok=True,mode=0o700)
    known=[] if resume_only else apple.list_builds(apple.workflow_id)
    if any(build.get('attributes',{}).get('executionProgress')!='COMPLETE' for build in known):raise ReleaseError('cloud_build_already_active')
    release=github.existing_draft(identity)['id'] if resume_only else github.ensure_draft(identity)
    reference_deadline=min(deadline,clock()+300)
    while True:
        try:
            reference=apple.resolve_reference('refs/tags/'+tag,identity.commit);break
        except ReleaseError as error:
            if error.code!='cloud_tag_reference_missing':raise
            sleep(min(5,_check_time(clock,reference_deadline)))
    journal=github.read_journal(release)
    if resume_only and (not isinstance(journal,dict) or journal.get('phase')!='bound' or not journal.get('run_id')):
        raise ReleaseError('release_bound_request_required')
    if journal:
        fields={'commit':identity.commit,'reference_id':reference,'workflow_id':apple.workflow_id,'product_id':apple.product_id}
        if any(journal.get(k)!=v for k,v in fields.items()):raise ReleaseError('release_journal_identity_mismatch')
    else:
        journal={'request_id':str(uuid.uuid4()),'commit':identity.commit,'reference_id':reference,'canonical_reference':'refs/tags/'+tag,'workflow_id':apple.workflow_id,'product_id':apple.product_id,'known_run_ids':[b['id'] for b in known],'requested_at':apple.clock(),'run_id':None,'phase':'prepared'}
        github.write_journal(release,journal)
        _check_time(clock,deadline)
        try:journal['run_id']=apple.start_build(apple.workflow_id,reference)
        except BuildOutcomeUnknown:pass
        except ReleaseError:
            journal['phase']='create_rejected';github.write_journal(release,journal);raise
    if journal.get('phase')=='create_rejected':raise ReleaseError('previous_cloud_create_rejected')
    if not journal.get('run_id'):
        reconcile_end=deadline
        while True:
            candidates=[]
            for build in apple.list_builds(apple.workflow_id):
                if build['id'] in journal['known_run_ids']:continue
                created=_date(build.get('attributes',{}).get('createdDate'))
                if not journal['requested_at']-30<=created<=journal['requested_at']+300:continue
                try:matched=validate_build(build,identity,apple.workflow_id,apple.product_id,reference)
                except ReleaseError:continue
                if matched:candidates.append(build['id'])
            if len(candidates)>1:raise ReleaseError('cloud_create_ambiguous')
            if candidates:journal['run_id']=candidates[0];break
            sleep(min(5,_check_time(clock,reconcile_end)))
    if journal.get('phase')!='bound':
        journal['phase']='bound';github.write_journal(release,journal)
    (work/'request.json').write_text(json.dumps(journal,indent=2)+'\n')
    run_id=journal['run_id']
    print(json.dumps({'event':'cloud_run_bound','version':identity.version,'commit':identity.commit,'cloud_run_id':run_id}),flush=True)
    previous_progress=None
    while True:
        _check_time(clock,deadline);build=apple.read_build(run_id)
        if canonical_id(build.get('id'))!=canonical_id(run_id):raise ReleaseError('cloud_run_id_mismatch')
        valid=validate_build(build,identity,apple.workflow_id,apple.product_id,reference,allow_pending=True)
        attrs=build['attributes'];progress=attrs.get('executionProgress')
        if progress!=previous_progress:
            print(json.dumps({'event':'cloud_progress','cloud_run_id':run_id,'progress':progress,'completion':attrs.get('completionStatus')}),flush=True)
            previous_progress=progress
        if progress=='COMPLETE':
            if attrs.get('completionStatus')!='SUCCEEDED':raise ReleaseError('cloud_build_'+str(attrs.get('completionStatus','unknown')).lower())
            if not valid:raise ReleaseError('cloud_build_source_unavailable')
            _check_time(clock,deadline)
            result=github.verify_assets(release,identity,run_id,work)
            _check_time(clock,deadline)
            if pinned_proof is not None:
                require_verification_proof(result,identity,pinned_proof)
            if promote:
                while True:
                    if wait_for_gates:wait_for_promotion_gates(identity,github,clock,deadline)
                    _check_time(clock,deadline)
                    try:
                        result=github.promote(release,identity,run_id,work/'promotion',
                                              pinned_proof=pinned_proof,
                                              verify_updater=updater_artifacts.verify_promoted)
                        break
                    except LinuxRacePending:
                        if not wait_for_gates:raise
                        print(json.dumps({'event':'promotion_gates_wait','pending':{'linux_race':'pending'}}),flush=True)
                        sleep(min(GATE_POLL_SECONDS,_check_time(clock,deadline)))
            _check_time(clock,deadline)
            result={**result,'candidate_tag':github.candidate_tag}
            (work/'verified-release.json').write_text(json.dumps(result,indent=2)+'\n')
            return result
        if progress not in ['PENDING','RUNNING']:raise ReleaseError('cloud_progress_invalid')
        sleep(min(15,_check_time(clock,deadline)))


def _cancel(*_):raise ReleaseError('cancelled')


def main():
    resume=os.environ.get('RELEASE_RESUME','false')
    if resume not in ['false','true']:raise ReleaseError('invalid_resume_mode')
    promote=os.environ.get('RELEASE_PROMOTE','false')
    if promote not in ['false','true']:raise ReleaseError('invalid_promote_mode')
    if promote=='true' and resume!='true':raise ReleaseError('promotion_requires_candidate_resume')
    requested=os.environ.get('RELEASE_REQUESTED_SHA','')
    if resume=='true' and requested:raise ReleaseError('requested_sha_resume_conflict')
    wait_for_gates=os.environ.get('RELEASE_WAIT_FOR_GATES','false')
    if wait_for_gates not in ['false','true']:raise ReleaseError('invalid_gate_wait_mode')
    deadline_minutes=os.environ.get('RELEASE_DEADLINE_MINUTES','120')
    if not re.fullmatch(r'[1-9][0-9]{0,2}',deadline_minutes,flags=re.ASCII) or int(deadline_minutes)>350:
        raise ReleaseError('release_deadline_invalid')
    if wait_for_gates=='true' and promote!='true':raise ReleaseError('gate_wait_requires_promotion')
    attempt=_new_candidate_attempt(os.environ)
    pinned_proof=_pinned_proof(os.environ)
    if pinned_proof is not None and (resume!='true' or promote!='true'):
        raise ReleaseError('release_proof_pin_requires_candidate_resume')
    if wait_for_gates=='true' and pinned_proof is None:
        raise ReleaseError('release_proof_pin_incomplete')
    identity=require_distribution_version(parse_identity(os.environ.get('RELEASE_VERSION',''),os.environ.get('RELEASE_COMMIT','')))
    if os.environ.get('GITHUB_REPOSITORY')!=TARGET_REPOSITORY:raise ReleaseError('repository_context_mismatch')
    # The checked-out helper remains the dispatch commit; only the release
    # identity may move to an older commit that the helper can prove in history.
    if subprocess.check_output(['git','rev-parse','HEAD'],text=True).strip()!=identity.commit:raise ReleaseError('checkout_source_mismatch')
    source=resolve_requested_commit(identity.commit,requested)
    if source!=identity.commit:identity=parse_identity(identity.version,source)
    signal.signal(signal.SIGTERM,_cancel);signal.signal(signal.SIGINT,_cancel)
    deadline=time.monotonic()+int(deadline_minutes)*60
    with tempfile.TemporaryDirectory(prefix='sluice-release-') as temporary:
        root=Path(temporary);transport=CurlTransport(root/'http',deadline=deadline)
        candidate=os.environ.get('RELEASE_CANDIDATE','')
        if resume!='true':
            if candidate:raise ReleaseError('new_attempt_candidate_is_generated')
            candidate=candidate_tag(identity,os.environ.get('GITHUB_RUN_ID','')+'-'+attempt)
        github=GitHubClient(transport,TARGET_REPOSITORY,'GITHUB_TOKEN',expected_team_id=os.environ.get('APPLE_DEVELOPER_TEAM_ID'),candidate_tag=candidate or None)
        metadata=github._json('GET',github.base)
        if os.environ.get('GITHUB_REF')!='refs/heads/'+metadata['default_branch']:raise ReleaseError('default_branch_context_required')
        if resume=='true':
            helper_commit=identity.commit;identity=github.bound_identity(identity.version)
            print(json.dumps({'event':'resume_bound_request','helper_commit':helper_commit,'commit':identity.commit,'version':identity.version}),flush=True)
        key=root/'AuthKey.p8'
        raw=os.environ.get('ASC_PRIVATE_KEY_P8','')
        if not raw or len(raw)>16384:raise ReleaseError('asc_private_key_missing_or_invalid')
        key.write_text(raw);key.chmod(0o600)
        apple=AppleClient(transport,os.environ['ASC_ISSUER_ID'],os.environ['ASC_KEY_ID'],key,os.environ['XCODE_CLOUD_PRODUCT_ID'],TARGET_REPOSITORY,time.time,workflow_id=os.environ['XCODE_CLOUD_WORKFLOW_ID'])
        result=run(identity,apple,github,time.monotonic,deadline,root/'result',resume_only=resume=='true',promote=promote=='true',wait_for_gates=wait_for_gates=='true',pinned_proof=pinned_proof)
        summary={'status':result.get('status','verified_candidate'),'version':result['version'],'commit':result['commit'],'cloud_run_id':result['cloud_run_id'],'dmg_sha256':result['dmg_sha256'],'release_id':result['release_id'],'candidate_tag':result.get('candidate_tag'),'proof_sha256':result.get('proof_sha256')}
        result_path=os.environ.get('RELEASE_RESULT_PATH','')
        if result_path:
            path=Path(result_path);path.parent.mkdir(parents=True,exist_ok=True,mode=0o700)
            path.write_text(json.dumps(summary,indent=2)+'\n');path.chmod(0o600)
        print(json.dumps(summary))


if __name__=='__main__':
    try:main()
    except ReleaseError as error:
        print(json.dumps({'status':'failed','code':error.code}));raise SystemExit(1)
