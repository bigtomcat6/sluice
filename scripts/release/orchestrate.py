"""Linux release orchestration: prepare, verify and guarded promotion only."""
import json
import os
import re
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import uuid
from .contract import ReleaseError,parse_identity,require_distribution_version,candidate_tag,parse_candidate_tag
from .github import (GitHubClient,LinuxRacePending,PIN_FIELDS,RELEASE_PRODUCER_JOB,
                     proof_sha256,require_journal_proof,
                     require_verification_proof,retryable_gate_read,verification_proof)
from .http import CurlTransport
from . import updater_artifacts

sleep=time.sleep
TARGET_REPOSITORY='bigtomcat6/sluice'
GATE_POLL_SECONDS=60
MAX_ACTIONS_ID=10**20-1
PIN_ENV={
    'RELEASE_PINNED_RELEASE_ID':'release_id',
    'RELEASE_PINNED_DISPATCH_SHA':'dispatch_sha',
    'RELEASE_PINNED_ACTIONS_RUN_ID':'actions_run_id',
    'RELEASE_PINNED_ACTIONS_RUN_ATTEMPT':'actions_run_attempt',
    'RELEASE_PINNED_ACTIONS_JOB':'actions_job',
    'RELEASE_PINNED_ACTIONS_JOB_ID':'actions_job_id',
    'RELEASE_PINNED_DMG_SHA256':'dmg_sha256',
    'RELEASE_PINNED_PROOF_SHA256':'proof_sha256'}
PHASES=frozenset(['prepare','verify','promote'])


def _check_time(clock,deadline):
    remaining=deadline-clock()
    if remaining<=0:raise ReleaseError('release_deadline_exceeded')
    return remaining


def _number(value,maximum=MAX_ACTIONS_ID):
    return isinstance(value,str) and re.fullmatch('[1-9][0-9]*',value,flags=re.ASCII) is not None and int(value)<=maximum


def _new_candidate_attempt(env):
    """Return the attempt that may mint a candidate, or None for recovery.

    A full workflow re-run keeps the run id and increments GITHUB_RUN_ATTEMPT.
    It must never mint another candidate (new draft tag plus hosted build); the
    supported recovery is a manual resume/promote dispatch of the original tag.
    """
    if env.get('RELEASE_RESUME','false')=='true' or env.get('RELEASE_PROMOTE','false')=='true':
        return None
    attempt=env.get('GITHUB_RUN_ATTEMPT','1')
    if attempt!='1':raise ReleaseError('new_candidate_rerun_refused')
    return attempt


def _pin_from_proof(proof,digest):
    values={field:proof[field] for field in PIN_FIELDS if field!='proof_sha256'}
    values['proof_sha256']=digest
    return values


def _pinned_proof(env):
    """Parse the release job's verification fingerprint; all-or-nothing."""
    values={field:env.get(name,'') for name,field in PIN_ENV.items()}
    if not any(values.values()):return None
    if not all(values.values()):raise ReleaseError('release_proof_pin_incomplete')
    for name,field in [('release_id','release_id'),('dmg_sha256','dmg_sha256'),('proof_sha256','proof_sha256')]:
        if field=='dmg_sha256' or field=='proof_sha256':
            if not re.fullmatch('[0-9a-f]{64}',values[field]):raise ReleaseError('release_proof_pin_invalid')
        elif not re.fullmatch('[1-9][0-9]{0,18}',values[field],flags=re.ASCII):
            raise ReleaseError('release_proof_pin_invalid')
    if (not _number(values['actions_run_id']) or not _number(values['actions_run_attempt'])
            or not _number(values['actions_job_id'])
            or not re.fullmatch('[0-9a-f]{40}',values['dispatch_sha'])
            or values['actions_job']!=RELEASE_PRODUCER_JOB):
        raise ReleaseError('release_proof_pin_invalid')
    return {'release_id':int(values['release_id']),'dispatch_sha':values['dispatch_sha'],
            'actions_run_id':int(values['actions_run_id']),
            'actions_run_attempt':int(values['actions_run_attempt']),
            'actions_job':values['actions_job'],'actions_job_id':int(values['actions_job_id']),
            'dmg_sha256':values['dmg_sha256'],'proof_sha256':values['proof_sha256']}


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


def resolve_requested_commit(helper_commit,requested):
    """Select the optional candidate commit from the dispatch commit's history.

    The helper commit stays the one checked out and run; only the immutable
    source identity for the candidate tag, draft and hosted build is selected.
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


def _summary(identity,*,release_id,proved,proof,digest,status,candidate):
    return {'status':status,'version':identity.version,'commit':identity.commit,
            'release_id':release_id,'candidate_tag':candidate,
            'dispatch_sha':proved['dispatch_sha'],
            'actions_run_id':proved['actions_run_id'],
            'actions_run_attempt':proved['actions_run_attempt'],
            'actions_job':proved['actions_job'],
            'actions_job_id':proved['actions_job_id'],
            'dmg_sha256':proof['dmg_sha256'],'proof_sha256':digest}


def prepare(identity,github,clock,deadline,work:Path,*,dispatch_sha,run_id,run_attempt):
    """Create the draft and its prepared journal before the macOS build."""
    require_distribution_version(identity)
    if not isinstance(dispatch_sha,str) or not re.fullmatch('[0-9a-f]{40}',dispatch_sha,flags=re.ASCII):
        raise ReleaseError('dispatch_sha_invalid')
    if not _number(run_id) or not _number(run_attempt):
        raise ReleaseError('actions_run_identity_invalid')
    _check_time(clock,deadline);work.mkdir(parents=True,exist_ok=True,mode=0o700)
    release=github.ensure_draft(identity)
    journal=github.read_journal(release)
    request={'request_id':str(uuid.uuid4()),'phase':'prepared','commit':identity.commit,
             'dispatch_sha':dispatch_sha,'candidate_tag':github.candidate_tag,
             'actions_run_id':int(run_id),'actions_run_attempt':int(run_attempt),
             'actions_job':RELEASE_PRODUCER_JOB,'release_id':release}
    if journal is not None:
        # Only an interrupted prepare for this exact request may be retried.
        # Any verified build is immutable and must go through resume/promote.
        if (not isinstance(journal,dict) or journal.get('phase')!='prepared'
                or journal.get('actions_job_id') is not None or journal.get('proof') is not None
                or journal.get('proof_sha256') is not None
                or any(journal.get(key)!=request[key] for key in
                       ['commit','dispatch_sha','candidate_tag','actions_run_id',
                        'actions_run_attempt','actions_job','release_id'])):
            raise ReleaseError('release_journal_conflict')
        request['request_id']=journal.get('request_id')
    else:
        github.write_journal(release,request)
    _check_time(clock,deadline)
    return {'status':'prepared_candidate','version':identity.version,'commit':identity.commit,
            'release_id':release,'candidate_tag':github.candidate_tag,
            'dispatch_sha':dispatch_sha,'actions_run_id':int(run_id),
            'actions_run_attempt':int(run_attempt),'actions_job':RELEASE_PRODUCER_JOB}


def _journal_coordinates(github,journal,identity,*,tag,dispatch_sha=None,verified=False,release_id=None):
    expected=github.actions_journal(journal,require_verified=verified)
    if expected['commit']!=identity.commit:raise ReleaseError('release_journal_identity_mismatch')
    if release_id is not None and journal.get('release_id') not in (None,release_id):
        raise ReleaseError('release_journal_identity_mismatch')
    if tag is not None:
        if journal.get('candidate_tag') not in (None,tag):raise ReleaseError('release_journal_identity_mismatch')
        try:derived=candidate_tag(identity,str(expected['actions_run_id'])+'-'+str(expected['actions_run_attempt']))
        except ReleaseError:raise ReleaseError('release_journal_identity_mismatch') from None
        if derived!=tag:raise ReleaseError('release_journal_identity_mismatch')
    if dispatch_sha is not None and expected['dispatch_sha']!=dispatch_sha:
        raise ReleaseError('release_journal_identity_mismatch')
    return expected


def _verify_assets(github,identity,release_id,journal,expected,work,pinned_proof=None,producer_fingerprint=None):
    proved=github.require_actions_job(expected)
    verified=github.verify_assets(release_id,identity,proved,work)
    if producer_fingerprint is not None and verified.get('asset_fingerprint')!=producer_fingerprint:
        raise ReleaseError('release_producer_fingerprint_mismatch')
    proof=verification_proof(verified,identity);digest=proof_sha256(proof)
    if verified.get('proof_sha256')!=digest:raise ReleaseError('release_proof_mismatch')
    if pinned_proof is not None:require_verification_proof(verified,identity,pinned_proof)
    if journal.get('phase')=='verified':
        bound=require_journal_proof(journal,identity)
        if (bound['proof']!=proof or bound['proof_sha256']!=digest
                or bound['job_id']!=proved['actions_job_id']):
            raise ReleaseError('release_proof_mismatch')
    return proved,proof,digest


def verify_new(identity,github,clock,deadline,work:Path,*,candidate,dispatch_sha,producer_fingerprint):
    """Verify the hosted build and bind its durable proof into the journal."""
    if not isinstance(producer_fingerprint,str) or not re.fullmatch('[0-9a-f]{64}',producer_fingerprint):
        raise ReleaseError('release_producer_fingerprint_invalid')
    parse_candidate_tag(candidate,identity.commit)
    _check_time(clock,deadline);work.mkdir(parents=True,exist_ok=True,mode=0o700)
    release=github.existing_draft(identity)
    journal=github.read_journal(release['id'])
    expected=_journal_coordinates(github,journal,identity,tag=candidate,dispatch_sha=dispatch_sha,release_id=release['id'])
    proved,proof,digest=_verify_assets(github,identity,release['id'],journal,expected,work/'assets',
                                       producer_fingerprint=producer_fingerprint)
    if journal.get('phase')!='verified':
        journal.update({'phase':'verified','actions_job_id':proved['actions_job_id'],
                        'proof':proof,'proof_sha256':digest})
        github.write_journal(release['id'],journal)
    _check_time(clock,deadline)
    return _summary(identity,release_id=release['id'],proved=proved,proof=proof,
                    digest=digest,status='verified_candidate',candidate=candidate)


def verify_resume(identity,github,clock,deadline,work:Path,*,candidate):
    """Re-prove the original prepared build, never the mutable draft alone."""
    parse_candidate_tag(candidate,identity.commit)
    _check_time(clock,deadline);work.mkdir(parents=True,exist_ok=True,mode=0o700)
    release=github.existing_draft(identity)
    journal=github.read_journal(release['id'])
    expected=_journal_coordinates(github,journal,identity,tag=candidate,verified=True,release_id=release['id'])
    require_journal_proof(journal,identity)
    proved,proof,digest=_verify_assets(github,identity,release['id'],journal,expected,work/'assets')
    _check_time(clock,deadline)
    return _summary(identity,release_id=release['id'],proved=proved,proof=proof,
                    digest=digest,status='verified_candidate',candidate=candidate)


def promote(identity,github,clock,deadline,work:Path,*,candidate,pinned_proof=None,wait_for_gates=False):
    """Promote the originally verified candidate after the trusted gates."""
    if wait_for_gates and pinned_proof is None:raise ReleaseError('release_proof_pin_incomplete')
    parse_candidate_tag(candidate,identity.commit)
    _check_time(clock,deadline);work.mkdir(parents=True,exist_ok=True,mode=0o700)
    release=github.existing_draft(identity)
    journal=github.read_journal(release['id'])
    expected=_journal_coordinates(github,journal,identity,tag=candidate,verified=True,release_id=release['id'])
    bound=require_journal_proof(journal,identity)
    if pinned_proof is None:pinned_proof=_pin_from_proof(bound['proof'],bound['proof_sha256'])
    proved,proof,digest=_verify_assets(github,identity,release['id'],journal,expected,work/'assets',pinned_proof)
    while True:
        if wait_for_gates:wait_for_promotion_gates(identity,github,clock,deadline)
        _check_time(clock,deadline)
        try:
            result=github.promote(release['id'],identity,proved,work/'promotion',
                                  pinned_proof=pinned_proof,
                                  verify_updater=updater_artifacts.verify_promoted)
            break
        except LinuxRacePending:
            if not wait_for_gates:raise
            print(json.dumps({'event':'promotion_gates_wait','pending':{'linux_race':'pending'}}),flush=True)
            sleep(min(GATE_POLL_SECONDS,_check_time(clock,deadline)))
    _check_time(clock,deadline)
    summary=_summary(identity,release_id=release['id'],proved=proved,proof=proof,
                     digest=digest,status='published',candidate=candidate)
    return {**result,**summary}


def _cancel(*_):raise ReleaseError('cancelled')


def main():
    phase=os.environ.get('RELEASE_PHASE','')
    if phase not in PHASES:raise ReleaseError('release_phase_invalid')
    resume=os.environ.get('RELEASE_RESUME','false')
    if resume not in ['false','true']:raise ReleaseError('invalid_resume_mode')
    promote_mode=os.environ.get('RELEASE_PROMOTE','false')
    if promote_mode not in ['false','true']:raise ReleaseError('invalid_promote_mode')
    requested=os.environ.get('RELEASE_REQUESTED_SHA','')
    if resume=='true' and requested:raise ReleaseError('requested_sha_resume_conflict')
    wait_for_gates=os.environ.get('RELEASE_WAIT_FOR_GATES','false')
    if wait_for_gates not in ['false','true']:raise ReleaseError('invalid_gate_wait_mode')
    deadline_minutes=os.environ.get('RELEASE_DEADLINE_MINUTES','120')
    if not re.fullmatch(r'[1-9][0-9]{0,2}',deadline_minutes,flags=re.ASCII) or int(deadline_minutes)>350:
        raise ReleaseError('release_deadline_invalid')
    if phase=='prepare':
        if resume!='false' or promote_mode!='false':raise ReleaseError('prepare_requires_new_attempt')
        attempt=_new_candidate_attempt(os.environ)
    elif phase=='verify':
        if promote_mode!='false':raise ReleaseError('promotion_requires_promotion_phase')
    else:
        if resume!='true' or promote_mode!='true':raise ReleaseError('promotion_requires_candidate_resume')
    if wait_for_gates=='true' and phase!='promote':raise ReleaseError('gate_wait_requires_promotion')
    pinned_proof=_pinned_proof(os.environ)
    if pinned_proof is not None and phase!='promote':
        raise ReleaseError('release_proof_pin_requires_candidate_resume')
    if phase=='promote' and wait_for_gates=='true' and pinned_proof is None:
        raise ReleaseError('release_proof_pin_incomplete')
    if os.environ.get('GITHUB_EVENT_NAME','')!='workflow_dispatch':
        raise ReleaseError('workflow_dispatch_required')
    identity=require_distribution_version(parse_identity(os.environ.get('RELEASE_VERSION',''),os.environ.get('RELEASE_COMMIT','')))
    if os.environ.get('GITHUB_REPOSITORY')!=TARGET_REPOSITORY:raise ReleaseError('repository_context_mismatch')
    helper_commit=identity.commit
    # The checked-out helper remains the dispatch commit; only the release
    # identity may move to an older commit that the helper can prove in history.
    if subprocess.check_output(['git','rev-parse','HEAD'],text=True).strip()!=helper_commit:raise ReleaseError('host_source_mismatch')
    if phase=='prepare':
        source=resolve_requested_commit(identity.commit,requested)
        if source!=identity.commit:identity=parse_identity(identity.version,source)
    signal.signal(signal.SIGTERM,_cancel);signal.signal(signal.SIGINT,_cancel)
    deadline=time.monotonic()+int(deadline_minutes)*60
    with tempfile.TemporaryDirectory(prefix='sluice-release-') as temporary:
        root=Path(temporary);transport=CurlTransport(root/'http',deadline=deadline)
        supplied=os.environ.get('RELEASE_CANDIDATE','')
        if phase=='prepare':
            if supplied:raise ReleaseError('new_attempt_candidate_is_generated')
            candidate=candidate_tag(identity,os.environ.get('GITHUB_RUN_ID','')+'-'+attempt)
        else:
            if not supplied:raise ReleaseError('candidate_reference_required')
            candidate=supplied
        producer_fingerprint=None
        if phase=='verify' and resume!='true':
            producer_fingerprint=os.environ.get('RELEASE_PRODUCER_ASSET_FINGERPRINT','')
            if not re.fullmatch('[0-9a-f]{64}',producer_fingerprint):
                raise ReleaseError('release_producer_fingerprint_invalid')
        github=GitHubClient(transport,TARGET_REPOSITORY,'GITHUB_TOKEN',expected_team_id=os.environ.get('APPLE_DEVELOPER_TEAM_ID'),candidate_tag=candidate)
        metadata=github._json('GET',github.base)
        if os.environ.get('GITHUB_REF')!='refs/heads/'+metadata['default_branch']:raise ReleaseError('default_branch_context_required')
        if phase=='prepare':
            result=prepare(identity,github,time.monotonic,deadline,root/'result',
                           dispatch_sha=helper_commit,
                           run_id=os.environ.get('GITHUB_RUN_ID',''),
                           run_attempt=attempt)
        else:
            if resume=='true':
                identity=github.bound_identity(identity.version,require_verified=True)
                print(json.dumps({'event':'resume_bound_request','helper_commit':helper_commit,
                                  'commit':identity.commit,'version':identity.version}),flush=True)
            elif phase=='verify':
                source=resolve_requested_commit(helper_commit,requested)
                if source!=identity.commit:identity=parse_identity(identity.version,source)
            if parse_candidate_tag(candidate,identity.commit)!=identity:raise ReleaseError('release_candidate_mismatch')
            if phase=='verify':
                runner=verify_resume if resume=='true' else verify_new
                args={'candidate':candidate}
                if resume!='true':
                    args['dispatch_sha']=helper_commit
                    args['producer_fingerprint']=producer_fingerprint
                result=runner(identity,github,time.monotonic,deadline,root/'result',**args)
            else:
                result=promote(identity,github,time.monotonic,deadline,root/'result',
                               candidate=candidate,pinned_proof=pinned_proof,
                               wait_for_gates=wait_for_gates=='true')
        summary={key:result.get(key) for key in
                 ['status','version','commit','release_id','candidate_tag','dispatch_sha',
                  'actions_run_id','actions_run_attempt','actions_job','actions_job_id',
                  'dmg_sha256','proof_sha256']}
        result_path=os.environ.get('RELEASE_RESULT_PATH','')
        if result_path:
            path=Path(result_path);path.parent.mkdir(parents=True,exist_ok=True,mode=0o700)
            path.write_text(json.dumps(summary,indent=2)+'\n');path.chmod(0o600)
        print(json.dumps(summary))


if __name__=='__main__':
    try:main()
    except ReleaseError as error:
        print(json.dumps({'status':'failed','code':error.code}));raise SystemExit(1)
