"""Private draft releases with immutable tags/assets and durable request journals."""
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import quote,urlsplit
import uuid
from .build_macos import sha256
from .contract import ReleaseError,parse_identity,require_distribution_version,parse_candidate_tag
from .http import MAX_BUFFER_BYTES,MAX_STREAM_BYTES

API='https://api.github.com'
PROOF_SCHEMA=2
PROOF_FIELDS={'schema_version','version','commit','release_id','dispatch_sha','actions_run_id','actions_run_attempt','actions_job','actions_job_id','dmg_sha256','manifest_sha256','sidecar_sha256','assets'}
PROOF_ASSET_FIELDS={'name','id','size','sha256'}
PIN_FIELDS=('release_id','dispatch_sha','actions_run_id','actions_run_attempt','actions_job','actions_job_id','dmg_sha256','proof_sha256')
MARKER=re.compile(r'<!-- model-router-release:([^\n]+) -->')
REQUIRED_CHECKS=['unit_regression','developer_id','app_notarization','dmg_notarization','gatekeeper','readonly_mount','mount_detached','core_prepared','health','snapshot','normal_exit','private_state']
EXTERNAL_REGRESSION_CONTEXT='modelrouter/release-regression/v1'
EXTERNAL_REGRESSION_CREATOR='bigtomcat6'
EXTERNAL_REGRESSION={'scope':'external','cloud':'not_run','context':EXTERNAL_REGRESSION_CONTEXT}
LINUX_RACE_CONTEXT='ci/linux-race'
LINUX_RACE_CREATOR='github-actions[bot]'
LINUX_RACE_WORKFLOW='.github/workflows/nightly.yml'
LINUX_RACE_EVENTS=frozenset(['schedule','workflow_dispatch'])
LINUX_RACE_TARGET=re.compile(r'/([A-Za-z0-9][A-Za-z0-9_.-]*)/([A-Za-z0-9][A-Za-z0-9_.-]*)/actions/runs/([1-9][0-9]{0,19})')
RELEASE_WORKFLOW='.github/workflows/release-macos.yml'
RELEASE_EVENT='workflow_dispatch'
RELEASE_BRANCH='main'
RELEASE_PRODUCER_JOB='build-macos'
RELEASE_RUNNER_LABEL='macos-26'
RELEASE_RUNNER_GROUP='GitHub Actions'
MAX_RUN_ID=10**20-1
MAX_JOB_ID=10**20-1
MAX_RELEASE_ID=2**63-1
MAX_MANIFEST_BYTES=65536
MAX_SIGNATURE_BYTES=65536
# Small metadata uses the buffered response path; large assets stream to a
# caller-owned file. Both maxima come from the transport, and every download
# passes its exact positive declared size as the per-request cap, so a response
# without Content-Length cannot exceed it and the received byte count is
# checked again after transfer.
MAX_BUFFERED_BYTES=MAX_BUFFER_BYTES
MAX_DOWNLOAD_BYTES=MAX_STREAM_BYTES
GATE_READ_RETRY_STATUS={403,429}


class LinuxRacePending(ReleaseError):
    def __init__(self):super().__init__('linux_race_not_verified')


def retryable_gate_read(error):
    """Status reads may be retried; an unproven success or a real state may not."""
    if error.code in ['http_transport_error','http_status_invalid']:return True
    match=re.fullmatch(r'github_http_([0-9]{3})',error.code)
    if not match:return False
    status=int(match[1])
    return status in GATE_READ_RETRY_STATUS or status>=500


def canonical_id(value):
    try:return str(uuid.UUID(value))
    except (ValueError,TypeError,AttributeError):return value


def _positive_actions_number(value,maximum,code='release_proof_incomplete'):
    if type(value) is not int or value<=0 or value>maximum:raise ReleaseError(code)
    return value


def _dispatch_sha(value,code='release_proof_incomplete'):
    if not isinstance(value,str) or not re.fullmatch('[0-9a-f]{40}',value,flags=re.ASCII):
        raise ReleaseError(code)
    return value


def verification_proof(verified,identity):
    """Build the immutable candidate fingerprint from one verified asset set.

    The release job exports a digest of this record so automatic promotion can
    prove it is publishing the same draft, producer job, dispatch commit,
    asset ids and bytes. The macOS manifest identifies the producer by run,
    attempt and fixed job name; the numeric job id is proved through the
    attempt-scoped Actions API before it enters the fingerprint. A v2 manifest
    adds the updater archive and its signature, so the proof covers exactly
    five assets; a v1 manifest still covers exactly three.
    """
    if not isinstance(verified,dict):raise ReleaseError('release_proof_incomplete')
    filename='Sluice-'+identity.version+'-macos-arm64.dmg'
    updater_filename='Sluice-'+identity.version+'-macos-arm64.app.tar.gz'
    schema=verified.get('schema_version')
    if 'updater' in verified:
        # A v2 manifest must prove both updater assets, not just the DMG trio.
        if schema not in (None,2):raise ReleaseError('release_proof_incomplete')
        expected={filename,filename+'.sha256','release-manifest.json',updater_filename,updater_filename+'.sig'}
    else:
        if schema not in (None,1):raise ReleaseError('release_proof_incomplete')
        expected={filename,filename+'.sha256','release-manifest.json'}
    return _proof_record(verified,identity,expected)


def _proof_record(verified,identity,expected):
    """Validate one complete proof record against the expected asset set."""
    if not isinstance(verified,dict):raise ReleaseError('release_proof_incomplete')
    records=verified.get('assets')
    filename='Sluice-'+identity.version+'-macos-arm64.dmg'
    if not isinstance(records,list) or len(records)!=len(expected):raise ReleaseError('release_proof_incomplete')
    assets=[]
    for record in records:
        if not isinstance(record,dict) or set(record)!=PROOF_ASSET_FIELDS:raise ReleaseError('release_proof_incomplete')
        if type(record.get('id')) is not int or type(record.get('size')) is not int or record['size']<0:
            raise ReleaseError('release_proof_incomplete')
        if not isinstance(record.get('name'),str) or not record['name']:raise ReleaseError('release_proof_incomplete')
        if not isinstance(record.get('sha256'),str) or not re.fullmatch('[0-9a-f]{64}',record['sha256']):
            raise ReleaseError('release_proof_incomplete')
        assets.append({key:record[key] for key in ['name','id','size','sha256']})
    by_name={record['name']:record for record in assets}
    if set(by_name)!=expected:raise ReleaseError('release_proof_incomplete')
    release_id=_positive_actions_number(verified.get('release_id'),MAX_RELEASE_ID)
    digest=verified.get('dmg_sha256')
    if not isinstance(digest,str) or not re.fullmatch('[0-9a-f]{64}',digest):raise ReleaseError('release_proof_incomplete')
    if digest!=by_name[filename]['sha256']:raise ReleaseError('release_proof_incomplete')
    dispatch_sha=_dispatch_sha(verified.get('dispatch_sha'))
    actions_run_id=_positive_actions_number(verified.get('actions_run_id'),MAX_RUN_ID)
    actions_run_attempt=_positive_actions_number(verified.get('actions_run_attempt'),MAX_RUN_ID)
    actions_job=verified.get('actions_job')
    if actions_job!=RELEASE_PRODUCER_JOB:raise ReleaseError('release_proof_incomplete')
    actions_job_id=_positive_actions_number(verified.get('actions_job_id'),MAX_JOB_ID)
    proof={'schema_version':PROOF_SCHEMA,'version':identity.version,'commit':identity.commit,
           'release_id':release_id,'dispatch_sha':dispatch_sha,
           'actions_run_id':actions_run_id,'actions_run_attempt':actions_run_attempt,
           'actions_job':actions_job,'actions_job_id':actions_job_id,'dmg_sha256':digest,
           'manifest_sha256':by_name['release-manifest.json']['sha256'],
           'sidecar_sha256':by_name[filename+'.sha256']['sha256'],
           'assets':sorted(assets,key=lambda record:record['name'])}
    if set(proof)!=PROOF_FIELDS:raise ReleaseError('release_proof_incomplete')
    return proof


def validate_verification_proof(record,identity):
    """Revalidate a stored proof without inferring a manifest or build state."""
    if not isinstance(record,dict) or record.get('schema_version')!=PROOF_SCHEMA:
        raise ReleaseError('release_proof_incomplete')
    filename='Sluice-'+identity.version+'-macos-arm64.dmg'
    updater_filename='Sluice-'+identity.version+'-macos-arm64.app.tar.gz'
    records=record.get('assets')
    names={item.get('name') for item in records} if isinstance(records,list) else set()
    legacy={filename,filename+'.sha256','release-manifest.json'}
    updater={*legacy,updater_filename,updater_filename+'.sig'}
    if names==updater:expected=updater
    elif names==legacy:expected=legacy
    else:raise ReleaseError('release_proof_incomplete')
    return _proof_record(record,identity,expected)


def require_journal_proof(journal,identity):
    """Return the durable verified proof and numeric producer job id.

    A prepared journal has no numeric job id, dispatch proof or attachment
    descriptor. Resume and promotion fail closed instead of minting a fresh
    proof from whatever the mutable draft currently contains.
    """
    if not isinstance(journal,dict) or journal.get('phase')!='verified':
        raise ReleaseError('release_actions_journal_unverified')
    proof=validate_verification_proof(journal.get('proof'),identity)
    digest=proof_sha256(proof)
    if journal.get('proof_sha256')!=digest:
        raise ReleaseError('release_journal_proof_mismatch')
    if (journal.get('commit')!=proof['commit']
            or journal.get('dispatch_sha')!=proof['dispatch_sha']
            or journal.get('actions_run_id')!=proof['actions_run_id']
            or journal.get('actions_run_attempt')!=proof['actions_run_attempt']
            or journal.get('actions_job')!=proof['actions_job']
            or journal.get('actions_job_id')!=proof['actions_job_id']
            or journal.get('release_id') not in (None,proof['release_id'])):
        raise ReleaseError('release_journal_proof_mismatch')
    return {'job_id':proof['actions_job_id'],'proof':proof,'proof_sha256':digest}


def producer_coordinates(expected):
    """Validate the exact producer identity accepted by manifest verification."""
    if not isinstance(expected,dict):raise ReleaseError('actions_job_proof_invalid')
    dispatch_sha=_dispatch_sha(expected.get('dispatch_sha'),'actions_job_proof_invalid')
    actions_run_id=_positive_actions_number(expected.get('actions_run_id'),MAX_RUN_ID,'actions_job_proof_invalid')
    actions_run_attempt=_positive_actions_number(expected.get('actions_run_attempt'),MAX_RUN_ID,'actions_job_proof_invalid')
    actions_job=expected.get('actions_job')
    if actions_job!=RELEASE_PRODUCER_JOB:raise ReleaseError('actions_job_proof_invalid')
    actions_job_id=_positive_actions_number(expected.get('actions_job_id'),MAX_JOB_ID,'actions_job_proof_invalid')
    return {'dispatch_sha':dispatch_sha,'actions_run_id':actions_run_id,
            'actions_run_attempt':actions_run_attempt,'actions_job':actions_job,
            'actions_job_id':actions_job_id}


def proof_sha256(proof):
    return hashlib.sha256(json.dumps(proof,sort_keys=True,separators=(',',':')).encode()).hexdigest()


def asset_fingerprint(assets):
    """Digest the exact uploaded attachment descriptors by filename.

    The upload step emits this digest and the Linux verifier recomputes it
    from its own downloads before it trusts or journals the draft. Names are
    sorted so the digest is independent of listing order; each descriptor is
    the canonical ``{name,id,size,sha256}`` record used by the proof.
    """
    if not isinstance(assets,list):raise ReleaseError('release_proof_incomplete')
    records=[]
    for record in assets:
        if not isinstance(record,dict) or set(record)!=PROOF_ASSET_FIELDS:
            raise ReleaseError('release_proof_incomplete')
        if type(record.get('id')) is not int or record['id']<=0:
            raise ReleaseError('release_proof_incomplete')
        if type(record.get('size')) is not int or record['size']<0:
            raise ReleaseError('release_proof_incomplete')
        if not isinstance(record.get('name'),str) or not record['name']:
            raise ReleaseError('release_proof_incomplete')
        if not isinstance(record.get('sha256'),str) or not re.fullmatch('[0-9a-f]{64}',record['sha256']):
            raise ReleaseError('release_proof_incomplete')
        records.append({key:record[key] for key in ['name','id','size','sha256']})
    if len({record['name'] for record in records})!=len(records):
        raise ReleaseError('release_proof_incomplete')
    records.sort(key=lambda record:record['name'])
    return hashlib.sha256(json.dumps(records,sort_keys=True,separators=(',',':')).encode()).hexdigest()


def require_verification_proof(verified,identity,pinned):
    """Return the proof digest only when it matches the build job's fingerprint."""
    if not isinstance(pinned,dict) or set(pinned)!=set(PIN_FIELDS):
        raise ReleaseError('release_proof_mismatch')
    proof=verification_proof(verified,identity);digest=proof_sha256(proof)
    if any(proof.get(field)!=pinned.get(field) for field in PIN_FIELDS if field!='proof_sha256'):
        raise ReleaseError('release_proof_mismatch')
    if digest!=pinned.get('proof_sha256'):
        raise ReleaseError('release_proof_mismatch')
    return digest


def _asset_record(asset,path):
    if type(asset.get('id')) is not int or not isinstance(asset.get('name'),str):
        raise ReleaseError('asset_not_uploaded')
    return {'name':asset['name'],'id':asset['id'],'size':path.stat().st_size,'sha256':sha256(path)}


@contextmanager
def _verification_directory(work, prefix):
    """A private local work directory whose I/O failures stay ReleaseErrors.

    Verification after publication must still report the already-published
    release id. An OSError escaping here would lose that bounded diagnostic and
    invite a second remote action, so every create, use and cleanup failure
    becomes one fixed code instead.
    """
    try:
        work.mkdir(parents=True,mode=0o700,exist_ok=True)
        with tempfile.TemporaryDirectory(prefix=prefix,dir=work) as temporary:
            yield Path(temporary)
    except OSError:
        raise ReleaseError('release_verification_io_failed') from None


class GitHubClient:
    def __init__(self,transport,repository,token_ref,*,expected_team_id=None,candidate_tag=None):
        if not re.fullmatch('[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*',repository):raise ReleaseError('repository_invalid')
        self.transport=transport;self.repository=repository;self.token_ref=token_ref;self.team_id=expected_team_id
        self.base=API+'/repos/'+repository;self.identity=None;self.candidate_tag=candidate_tag

    def _headers(self,binary=False):
        token=os.environ.get(self.token_ref,'')
        if not token:raise ReleaseError('github_token_missing')
        return {'Authorization':'Bearer '+token,'Accept':'application/octet-stream' if binary else 'application/vnd.github+json','X-GitHub-Api-Version':'2026-03-10','User-Agent':'Sluice-release','Content-Type':'application/octet-stream' if binary else 'application/json'}

    def _json(self,method,path,body=None,*,expected=(200,),missing=False):
        url=path if path.startswith('https:') else self.base+path
        if urlsplit(url).hostname!='api.github.com':raise ReleaseError('github_origin_invalid')
        response=self.transport.request(method,url,headers=self._headers(),body=json.dumps(body).encode() if body is not None else None)
        if missing and response.status==404:return None
        if response.status not in expected:raise ReleaseError('github_http_'+str(response.status))
        try:return json.loads(response.body)
        except ValueError:raise ReleaseError('github_json_invalid') from None

    def _collection(self,path):
        result=[]
        page_size=10 if path=='/releases' else 100
        for page in range(1,1000//page_size+1):
            data=self._json('GET',path+('?page=' if '?' not in path else '&page=')+str(page)+'&per_page='+str(page_size))
            if not isinstance(data,list):raise ReleaseError('github_collection_invalid')
            result+=data
            if len(data)<page_size:return result
        raise ReleaseError('github_collection_too_large')

    @staticmethod
    def _actions_number(value,maximum,code):
        if type(value) is not int or value<=0 or value>maximum:raise ReleaseError(code)
        return value

    def _actions_attempt(self,run_id,attempt):
        """Read the exact original attempt, never the latest run state."""
        run_id=self._actions_number(run_id,MAX_RUN_ID,'actions_run_proof_invalid')
        attempt=self._actions_number(attempt,MAX_RUN_ID,'actions_run_proof_invalid')
        run=self._json('GET','/actions/runs/'+str(run_id)+'/attempts/'+str(attempt))
        if not isinstance(run,dict):
            raise ReleaseError('actions_run_proof_invalid')
        repository=run.get('repository')
        if (not isinstance(repository,dict) or repository.get('full_name')!=self.repository
                or type(run.get('id')) is not int or run['id']!=run_id
                or type(run.get('run_attempt')) is not int or run['run_attempt']!=attempt
                or run.get('path') not in (RELEASE_WORKFLOW,RELEASE_WORKFLOW+'@refs/heads/'+RELEASE_BRANCH)
                or run.get('event')!=RELEASE_EVENT or run.get('head_branch')!=RELEASE_BRANCH
                or not isinstance(run.get('head_sha'),str)
                or not re.fullmatch('[0-9a-f]{40}',run['head_sha'],flags=re.ASCII)):
            raise ReleaseError('actions_run_proof_invalid')
        return run

    def _actions_jobs(self,run_id,attempt):
        run_id=self._actions_number(run_id,MAX_RUN_ID,'actions_run_proof_invalid')
        attempt=self._actions_number(attempt,MAX_RUN_ID,'actions_run_proof_invalid')
        result=[];total=None
        for page in range(1,11):
            data=self._json('GET','/actions/runs/'+str(run_id)+'/attempts/'+str(attempt)
                            +'/jobs?per_page=100&page='+str(page))
            if (not isinstance(data,dict) or not isinstance(data.get('jobs'),list)
                    or type(data.get('total_count')) is not int or data['total_count']<0):
                raise ReleaseError('actions_job_proof_invalid')
            if total is None:total=data['total_count']
            elif total!=data['total_count']:raise ReleaseError('actions_job_proof_invalid')
            result.extend(data['jobs'])
            if len(result)>=total:break
        if total is None or len(result)!=total:raise ReleaseError('actions_job_proof_invalid')
        return result

    def require_actions_job(self,expected):
        """Prove the unique hosted producer job for the exact original attempt.

        The manifest carries only run, attempt and the fixed job name. This
        method supplies the numeric job id and rejects a whole-run success, a
        later attempt, a self-hosted runner and a caller-chosen runner name.
        """
        if not isinstance(expected,dict):raise ReleaseError('actions_job_proof_invalid')
        run_id=self._actions_number(expected.get('actions_run_id'),MAX_RUN_ID,'actions_job_proof_invalid')
        attempt=self._actions_number(expected.get('actions_run_attempt'),MAX_RUN_ID,'actions_job_proof_invalid')
        if expected.get('actions_job')!=RELEASE_PRODUCER_JOB:raise ReleaseError('actions_job_proof_invalid')
        dispatch_sha=expected.get('dispatch_sha')
        if (not isinstance(dispatch_sha,str)
                or not re.fullmatch('[0-9a-f]{40}',dispatch_sha,flags=re.ASCII)):
            raise ReleaseError('actions_job_proof_invalid')
        run=self._actions_attempt(run_id,attempt)
        if run['head_sha']!=dispatch_sha:raise ReleaseError('actions_run_proof_invalid')
        jobs=[job for job in self._actions_jobs(run_id,attempt)
              if isinstance(job,dict) and job.get('name')==RELEASE_PRODUCER_JOB]
        if len(jobs)!=1:raise ReleaseError('actions_job_missing_or_ambiguous')
        job=jobs[0]
        labels=job.get('labels')
        if (type(job.get('id')) is not int or job['id']<=0 or job['id']>MAX_JOB_ID
                or type(job.get('run_id')) is not int or job['run_id']!=run_id
                or type(job.get('run_attempt')) is not int or job['run_attempt']!=attempt
                or job.get('head_branch')!=RELEASE_BRANCH or job.get('head_sha')!=dispatch_sha
                or job.get('status')!='completed' or job.get('conclusion')!='success'
                or not isinstance(labels,list) or RELEASE_RUNNER_LABEL not in labels
                or not all(isinstance(label,str) for label in labels)
                or job.get('runner_group_name')!=RELEASE_RUNNER_GROUP):
            raise ReleaseError('actions_job_proof_invalid')
        expected_id=expected.get('actions_job_id')
        if expected_id is not None:
            expected_id=self._actions_number(expected_id,MAX_JOB_ID,'actions_job_identity_mismatch')
            if job['id']!=expected_id:raise ReleaseError('actions_job_identity_mismatch')
        return {'dispatch_sha':dispatch_sha,'actions_run_id':run_id,
                'actions_run_attempt':attempt,'actions_job':RELEASE_PRODUCER_JOB,
                'actions_job_id':job['id']}

    def actions_journal(self,journal,*,require_verified=False):
        """Parse the durable producer coordinates from a draft journal."""
        if not isinstance(journal,dict):raise ReleaseError('release_actions_journal_required')
        if require_verified:
            if journal.get('phase')!='verified':raise ReleaseError('release_actions_journal_unverified')
        elif journal.get('phase') not in ('prepared','verified'):
            raise ReleaseError('release_actions_journal_required')
        expected={'commit':journal.get('commit'),
                  'dispatch_sha':journal.get('dispatch_sha'),
                  'actions_run_id':journal.get('actions_run_id'),
                  'actions_run_attempt':journal.get('actions_run_attempt'),
                  'actions_job':journal.get('actions_job')}
        if (not isinstance(expected['commit'],str)
                or not re.fullmatch('[0-9a-f]{40}',expected['commit'],flags=re.ASCII)
                or not isinstance(expected['dispatch_sha'],str)
                or not re.fullmatch('[0-9a-f]{40}',expected['dispatch_sha'],flags=re.ASCII)
                or expected['actions_job']!=RELEASE_PRODUCER_JOB):
            raise ReleaseError('release_actions_journal_invalid')
        self._actions_number(expected['actions_run_id'],MAX_RUN_ID,'release_actions_journal_invalid')
        self._actions_number(expected['actions_run_attempt'],MAX_RUN_ID,'release_actions_journal_invalid')
        if journal.get('phase')=='verified':
            self._actions_number(journal.get('actions_job_id'),MAX_JOB_ID,'release_actions_journal_invalid')
            expected['actions_job_id']=journal['actions_job_id']
        return expected

    def _tag_value(self, tag):
        ref=self._json('GET','/git/ref/tags/'+quote(tag,safe=''),missing=True)
        if ref is None:return None
        for _ in range(5):
            obj=ref['object']
            if obj['type']=='commit':return obj['sha']
            if obj['type']!='tag':break
            ref=self._json('GET','/git/tags/'+quote(obj['sha'],safe=''))
        raise ReleaseError('github_tag_invalid')

    def _tag(self,identity,tag=None):
        return self._tag_value(tag or identity.tag)

    def _create_tag(self,tag,sha):
        """Create one exact tag and prove it points at the requested commit.

        GitHub may refuse an Actions token tag write (for example after main
        advances). Reconcile once; otherwise report only the tag, commit and
        status code and fail without creating a Release from target_commitish.
        """
        try:
            self._json('POST','/git/refs',{'ref':'refs/tags/'+tag,'sha':sha},expected=(201,))
        except ReleaseError as error:
            print(json.dumps({'event':'release_tag_create_failed','tag':tag,
                              'commit':sha,'code':error.code}),flush=True)
            if self._tag_value(tag)!=sha:raise ReleaseError('release_tag_create_failed') from None
        if self._tag_value(tag)!=sha:raise ReleaseError('release_tag_create_failed')

    def _marker_record(self,release):
        body=release.get('body') or '';matches=MARKER.findall(body)
        if len(matches)!=1 or len(matches[0])>60000:raise ReleaseError('release_request_marker_missing_or_ambiguous')
        try:record=json.loads(matches[0])
        except ValueError:raise ReleaseError('release_request_invalid') from None
        if not isinstance(record,dict):raise ReleaseError('release_request_invalid')
        return record

    def _marker(self,release,identity):
        record=self._marker_record(release)
        if record.get('schema_version')!=1 or record.get('version')!=identity.version or record.get('commit')!=identity.commit:
            raise ReleaseError('release_request_identity_mismatch')
        return record

    def _request_tag(self,release,identity):
        record=self._marker(release,identity);tag=record.get('candidate_tag')
        if tag is not None:
            if parse_candidate_tag(tag,identity.commit)!=identity:raise ReleaseError('release_request_identity_mismatch')
        if self.candidate_tag is not None and tag!=self.candidate_tag:raise ReleaseError('release_candidate_mismatch')
        return tag or identity.tag

    def _draft(self,release,identity):
        if release.get('draft') is not True or release.get('published_at'):
            raise ReleaseError('published_release_immutable')
        tag=self._request_tag(release,identity)
        if release.get('tag_name')!=tag:
            raise ReleaseError('release_target_mismatch')
        if self._tag(identity,tag)!=identity.commit:raise ReleaseError('release_tag_mismatch')
        self.identity=identity;return release

    def _published(self,release,identity):
        self._request_tag(release,identity)
        if (release.get('draft') is not False or release.get('prerelease') is not False
                or not isinstance(release.get('published_at'),str) or not release['published_at']
                or release.get('tag_name')!=identity.tag or self._tag(identity)!=identity.commit):
            raise ReleaseError('release_promotion_mismatch')
        self.identity=identity;return release

    def existing_draft(self,identity):
        matches=[r for r in self._collection('/releases') if r.get('tag_name')==(self.candidate_tag or identity.tag)]
        if len(matches)!=1:raise ReleaseError('release_missing_or_ambiguous')
        return self._draft(matches[0],identity)

    def _require_default_source(self,identity,head):
        """The candidate commit must be the default-branch head or its ancestor."""
        if head==identity.commit:return
        comparison=self._json('GET','/compare/'+quote(identity.commit+'...'+head,safe=''))
        if not isinstance(comparison,dict) or comparison.get('status') not in ['ahead','identical']:
            raise ReleaseError('release_source_not_default_branch')

    def bound_identity(self,version,*,require_verified=False):
        """Read an existing request; never infer a source from a draft title."""
        repository=self._json('GET',self.base)
        head=self._json('GET','/git/ref/heads/'+quote(repository['default_branch'],safe=''))['object']['sha']
        requested=require_distribution_version(parse_identity(version,head))
        matches=[r for r in self._collection('/releases') if r.get('tag_name')==(self.candidate_tag or requested.tag)]
        if len(matches)!=1:raise ReleaseError('release_missing_or_ambiguous')
        record=self._marker_record(matches[0])
        if not isinstance(record.get('commit'),str):raise ReleaseError('release_request_invalid')
        identity=require_distribution_version(parse_identity(version,record['commit']))
        release=self._draft(matches[0],identity);journal=self._marker(release,identity).get('journal')
        if require_verified:
            self.actions_journal(journal,require_verified=True)
            require_journal_proof(journal,identity)
        else:
            if isinstance(journal,dict) and journal.get('phase') in ('prepared','verified'):
                self.actions_journal(journal)
            elif (not isinstance(journal,dict) or journal.get('phase')!='bound'
                    or not isinstance(journal.get('run_id'),str) or not journal['run_id']):
                raise ReleaseError('release_bound_request_required')
        if journal.get('commit')!=identity.commit:raise ReleaseError('release_journal_identity_mismatch')
        self._require_default_source(identity,head)
        return identity

    def ensure_draft(self,identity):
        if self.candidate_tag is None:raise ReleaseError('candidate_reference_required')
        if parse_candidate_tag(self.candidate_tag,identity.commit)!=identity:raise ReleaseError('release_candidate_mismatch')
        repository=self._json('GET',self.base);branch=repository['default_branch']
        head=self._json('GET','/git/ref/heads/'+quote(branch,safe=''))['object']['sha']
        releases=self._collection('/releases')
        if self._tag(identity) is not None or any(r.get('tag_name')==identity.tag for r in releases):raise ReleaseError('formal_version_occupied')
        matches=[r for r in releases if r.get('tag_name')==self.candidate_tag]
        if len(matches)>1:raise ReleaseError('release_ambiguous')
        tag=self._tag(identity,self.candidate_tag)
        if tag is not None and tag!=identity.commit:raise ReleaseError('release_tag_mismatch')
        if matches:
            release=self._draft(matches[0],identity)
            self._require_default_source(identity,head)
            return release['id']
        self._require_default_source(identity,head)
        if tag is None:
            self._create_tag(self.candidate_tag,identity.commit)
        marker={'schema_version':1,'version':identity.version,'commit':identity.commit,'candidate_tag':self.candidate_tag,'journal':None}
        body='TRIAL / 试用: macOS ARM64 release candidate; external regression and installation acceptance are pending. Source: '+identity.commit+'\n\n<!-- model-router-release:'+json.dumps(marker,separators=(',',':'))+' -->'
        # The exact candidate tag above pins the commit. Never let Release
        # creation create or move a tag from target_commitish.
        try:release=self._json('POST','/releases',{'tag_name':self.candidate_tag,'name':'Sluice '+identity.version+' candidate','body':body,'draft':True,'prerelease':False},expected=(201,))
        except ReleaseError:release=self.existing_draft(identity)
        return self._draft(release,identity)['id']

    @staticmethod
    def _release_number(release_id):
        """Bound the release id reused in paths, diagnostics and errors."""
        if type(release_id) is int:number=release_id
        elif isinstance(release_id,str) and re.fullmatch('[1-9][0-9]{0,18}',release_id):number=int(release_id)
        else:raise ReleaseError('release_target_mismatch')
        if number<=0 or number>MAX_RELEASE_ID:raise ReleaseError('release_target_mismatch')
        return number

    def _bound(self,release_id,*,allow_published=False):
        if self.identity is None:raise ReleaseError('release_identity_unbound')
        number=self._release_number(release_id);release=self._json('GET','/releases/'+str(number))
        if type(release.get('id')) is not int or release['id']!=number:raise ReleaseError('release_target_mismatch')
        return self._published(release,self.identity) if allow_published and release.get('draft') is False else self._draft(release,self.identity)

    def read_journal(self,release_id):
        return self._marker(self._bound(release_id),self.identity).get('journal')

    def write_journal(self,release_id,journal):
        number=self._release_number(release_id);release=self._bound(number);marker=self._marker(release,self.identity);old=marker.get('journal')
        if old:
            # A bound request may gain its verified job id and proof exactly
            # once; neither those nor the source/dispatch/run coordinates may
            # ever change afterwards.
            immutable=['request_id','commit','dispatch_sha','candidate_tag','run_id',
                       'actions_run_id','actions_run_attempt','actions_job',
                       'actions_job_id','release_id','proof']
            for key in immutable:
                previous=old.get(key)
                if previous is not None and journal.get(key)!=previous:
                    raise ReleaseError('release_journal_conflict')
            if old.get('phase')=='verified' and journal.get('phase')!='verified':
                raise ReleaseError('release_journal_conflict')
        marker['journal']=journal
        body=MARKER.sub(lambda _: '<!-- model-router-release:'+json.dumps(marker,separators=(',',':'))+' -->',release['body'])
        # A body-only draft update can lose GitHub's tag association. Preserve
        # the already-verified identity explicitly, then validate the response.
        # _bound/_draft already proved the tag ref pins this commit. Never
        # ask Release to create or move it from target_commitish.
        updated=self._json('PATCH','/releases/'+str(number),{
            'tag_name':release['tag_name'],
            'draft':True,'prerelease':'-' in self.identity.version,'body':body})
        self._draft(updated,self.identity)
        if self._marker(updated,self.identity).get('journal')!=journal:
            raise ReleaseError('release_journal_update_mismatch')

    def list_assets(self,release_id,*,allow_published=False):
        number=self._release_number(release_id);self._bound(number,allow_published=allow_published)
        return self._collection('/releases/'+str(number)+'/assets')

    def _require_pinned_inventory(self,release_id,verified):
        # Replacement requires a new GitHub asset ID, even for identical bytes.
        expected={(a['name'],a['id'],a['size']) for a in verified['assets']}
        assets=self.list_assets(release_id)
        current={(a['name'],a['id'],a['size']) for a in assets
                 if isinstance(a,dict) and isinstance(a.get('name'),str)
                 and type(a.get('id')) is int and a['id']>0
                 and type(a.get('size')) is int and a.get('state')=='uploaded'}
        if len(assets)!=len(expected) or current!=expected:
            raise ReleaseError('release_proof_mismatch')

    def upload_asset(self,release_id,path:Path):
        if not path.is_file() or path.is_symlink():raise ReleaseError('asset_file_invalid')
        number=self._release_number(release_id)
        assets=self.list_assets(number)
        if any(a.get('name')==path.name for a in assets):raise ReleaseError('asset_conflict_no_overwrite')
        url='https://uploads.github.com/repos/'+self.repository+'/releases/'+str(number)+'/assets?name='+quote(path.name,safe='')
        # The request body is binary; GitHub's upload response is JSON.
        headers={**self._headers(),'Content-Type':'application/octet-stream'}
        response=self.transport.request('POST',url,headers=headers,upload_path=path)
        if response.status!=201:raise ReleaseError('github_asset_http_'+str(response.status))
        try:asset=json.loads(response.body)
        except ValueError:raise ReleaseError('asset_response_invalid') from None
        if asset.get('name')!=path.name or asset.get('state')!='uploaded' or asset.get('size')!=path.stat().st_size:
            raise ReleaseError('asset_upload_incomplete')
        return asset

    def _download(self,asset,path,*,limit=None,buffered=False):
        """Fetch one asset only within its exact positive declared size."""
        if asset.get('state')!='uploaded' or type(asset.get('id')) is not int or asset['id']<=0:
            raise ReleaseError('asset_not_uploaded')
        maximum=MAX_BUFFERED_BYTES if buffered else MAX_DOWNLOAD_BYTES
        if limit is None:limit=maximum
        if type(limit) is not int or limit<=0 or limit>maximum:
            raise ReleaseError('asset_download_too_large')
        size=asset.get('size')
        if type(size) is not int or size<=0 or size>limit:raise ReleaseError('asset_download_too_large')
        url=self.base+'/releases/assets/'+str(asset['id'])
        # The transport pins curl to this exact byte count before the response
        # body is written or buffered, so a missing or shorter Content-Length
        # cannot read up to a larger global cap.
        headers=self._headers(True)
        try:
            if buffered:
                response=self.transport.request('GET',url,headers=headers,max_bytes=size)
                if response.status!=200 or len(response.body)!=size:
                    raise ReleaseError('asset_download_incomplete')
                path.write_bytes(response.body)
                return
            response=self.transport.request('GET',url,headers=headers,download_path=path,max_bytes=size)
        except ReleaseError as error:
            # A pinned cap that aborts mid-transfer is the declared size not
            # matching the received bytes; the transport already removed the
            # partially written file it owned.
            if error.code=='http_response_too_large':raise ReleaseError('asset_download_incomplete') from None
            raise
        if response.status!=200 or path.stat().st_size!=size:
            # The transport transfers file ownership only on 2xx.
            if 200<=response.status<300:path.unlink(missing_ok=True)
            raise ReleaseError('asset_download_incomplete')

    def _asset_index(self,assets):
        """Reject duplicate or malformed assets before any download."""
        if not isinstance(assets,list):raise ReleaseError('release_assets_incomplete_or_conflicting')
        names=[];identifiers=[]
        for asset in assets:
            name=asset.get('name') if isinstance(asset,dict) else None
            if not isinstance(name,str) or name in names:raise ReleaseError('release_assets_incomplete_or_conflicting')
            names.append(name)
        for asset in assets:
            identifier=asset.get('id')
            if (type(identifier) is not int or identifier<=0 or identifier in identifiers
                    or asset.get('state')!='uploaded'
                    or type(asset.get('size')) is not int or asset['size']<0):
                raise ReleaseError('release_asset_state_invalid')
            identifiers.append(identifier)
        return {asset['name']:asset for asset in assets}

    def _verify_updater_assets(self,manifest,by_name,root,filename):
        """v2 updater description pins names, platform, size and both hashes."""
        updater=manifest.get('updater')
        keys={'filename','sha256','size','signature_filename','signature_sha256','platform'}
        if not isinstance(updater,dict) or set(updater)!=keys:raise ReleaseError('release_manifest_updater_invalid')
        if updater['platform']!='darwin-aarch64':
            raise ReleaseError('release_manifest_updater_invalid')
        if updater['filename']!=filename or updater['signature_filename']!=filename+'.sig':
            raise ReleaseError('release_manifest_updater_invalid')
        for field in ['sha256','signature_sha256']:
            value=updater[field]
            if not isinstance(value,str) or not re.fullmatch('[0-9a-f]{64}',value):
                raise ReleaseError('release_digest_invalid')
        size=updater['size']
        if type(size) is not int or size<=0 or size>MAX_DOWNLOAD_BYTES:raise ReleaseError('release_manifest_updater_invalid')
        # The signature is a small base64 text; cap it before downloading.
        if not 0<by_name[filename+'.sig']['size']<=MAX_SIGNATURE_BYTES:raise ReleaseError('release_updater_asset_mismatch')
        if by_name[filename]['size']!=size:raise ReleaseError('release_updater_asset_mismatch')
        artifact=root/filename;self._download(by_name[filename],artifact,limit=size)
        if artifact.stat().st_size!=size or sha256(artifact)!=updater['sha256']:
            raise ReleaseError('release_updater_asset_mismatch')
        signature=root/(filename+'.sig')
        self._download(by_name[filename+'.sig'],signature,limit=MAX_SIGNATURE_BYTES,buffered=True)
        if sha256(signature)!=updater['signature_sha256']:
            raise ReleaseError('release_updater_asset_mismatch')

    def verify_assets(self,release_id,identity,expected,work:Path,*,allow_published=False,require_updater_ready=False,verify_updater=None,require_updater_verification=False):
        self.identity=identity;number=self._release_number(release_id);self._bound(number,allow_published=allow_published)
        producer=producer_coordinates(expected)
        assets=self.list_assets(number,allow_published=allow_published)
        filename='Sluice-'+identity.version+'-macos-arm64.dmg'
        updater_filename='Sluice-'+identity.version+'-macos-arm64.app.tar.gz'
        legacy=[filename,filename+'.sha256','release-manifest.json']
        updater=[*legacy,updater_filename,updater_filename+'.sig']
        by_name=self._asset_index(assets)
        if sorted(by_name) not in [sorted(legacy),sorted(updater)]:
            raise ReleaseError('release_assets_incomplete_or_conflicting')
        # The immutable DMG is the one asset with no manifest-declared size, so
        # reject metadata beyond the transport's own streaming cap up front.
        if by_name[filename]['size']>MAX_DOWNLOAD_BYTES:raise ReleaseError('asset_download_too_large')
        # A sidecar is always "<64 hex>  <filename>\n"; reject a wrong declared
        # size before any metadata is read, not just before the sidecar itself.
        expected_sidecar=('0'*64+'  '+filename+'\n').encode()
        if by_name[filename+'.sha256']['size']!=len(expected_sidecar):
            raise ReleaseError('release_sidecar_invalid')
        with _verification_directory(work,'verify-assets-') as root:
            manifest_path=root/'release-manifest.json'
            if by_name['release-manifest.json']['size']>MAX_MANIFEST_BYTES:raise ReleaseError('release_manifest_too_large')
            self._download(by_name['release-manifest.json'],manifest_path,limit=MAX_MANIFEST_BYTES,buffered=True)
            records=[_asset_record(by_name['release-manifest.json'],manifest_path)]
            manifest_sha256=sha256(manifest_path)
            try:manifest=json.loads(manifest_path.read_bytes())
            except ValueError:raise ReleaseError('release_manifest_invalid') from None
            if not isinstance(manifest,dict):raise ReleaseError('release_manifest_invalid')
            schema=manifest.get('schema_version')
            if type(schema) is not int or schema not in (1,2):raise ReleaseError('release_manifest_invalid')
            if require_updater_ready and schema!=2:raise ReleaseError('release_manifest_updater_required')
            expected=legacy if schema==1 else updater
            if sorted(by_name)!=sorted(expected):raise ReleaseError('release_manifest_updater_mismatch')
            if schema==1 and 'updater' in manifest:raise ReleaseError('release_manifest_updater_mismatch')
            fields={'version':identity.version,'marketing_version':identity.marketing_version,'commit':identity.commit,'dmg_filename':filename,'team_id':self.team_id}
            if (not self.team_id or any(manifest.get(k)!=v for k,v in fields.items())
                    or manifest.get('actions_run_id')!=str(producer['actions_run_id'])
                    or manifest.get('actions_run_attempt')!=str(producer['actions_run_attempt'])
                    or manifest.get('actions_job')!=producer['actions_job']):
                raise ReleaseError('release_manifest_identity_mismatch')
            digest=manifest.get('dmg_sha256','')
            if not isinstance(digest,str) or not re.fullmatch('[0-9a-f]{64}',digest):raise ReleaseError('release_digest_invalid')
            try:
                app_notary=uuid.UUID(manifest['app_notarization_id']);dmg_notary=uuid.UUID(manifest['dmg_notarization_id'])
                if app_notary==dmg_notary:raise ValueError()
            except (KeyError,ValueError,TypeError,AttributeError):raise ReleaseError('release_notary_ids_invalid') from None
            checks=manifest.get('checks',{})
            if not isinstance(checks,dict) or any(checks.get(k) is not True for k in REQUIRED_CHECKS if k!='unit_regression') or checks.get('developer_tools_on_path') is not False:
                raise ReleaseError('release_checks_incomplete')
            regression=checks.get('unit_regression')
            if regression is not True and not (regression is False and manifest.get('regression')==EXTERNAL_REGRESSION):
                raise ReleaseError('release_checks_incomplete')
            sidecar=root/(filename+'.sha256');sidecar_bytes=(digest+'  '+filename+'\n').encode()
            if by_name[filename+'.sha256']['size']!=len(sidecar_bytes):raise ReleaseError('release_sidecar_invalid')
            self._download(by_name[filename+'.sha256'],sidecar,limit=len(sidecar_bytes),buffered=True)
            records.append(_asset_record(by_name[filename+'.sha256'],sidecar))
            if sidecar.read_bytes()!=sidecar_bytes:raise ReleaseError('release_sidecar_mismatch')
            image=root/filename;self._download(by_name[filename],image,limit=MAX_DOWNLOAD_BYTES)
            records.append(_asset_record(by_name[filename],image))
            if sha256(image)!=digest:raise ReleaseError('release_final_hash_mismatch')
            native=False
            if schema==2:
                self._verify_updater_assets(manifest,by_name,root,updater_filename)
                records.append(_asset_record(by_name[updater_filename],root/updater_filename))
                records.append(_asset_record(by_name[updater_filename+'.sig'],root/(updater_filename+'.sig')))
                # The downloaded archive and signature above are the exact
                # bytes a caller-supplied native verifier must consume here,
                # while this private temporary directory still owns them. Only
                # a successful check makes this v2 result publishable.
                if verify_updater is not None:
                    verify_updater(root/updater_filename,root/(updater_filename+'.sig'),self.identity)
                    native=True
                elif require_updater_verification:
                    raise ReleaseError('release_updater_promotion_unverified')
        result={**manifest,'release_id':number,'assets':records,
                'dispatch_sha':producer['dispatch_sha'],
                'actions_run_id':producer['actions_run_id'],
                'actions_run_attempt':producer['actions_run_attempt'],
                'actions_job':producer['actions_job'],
                'actions_job_id':producer['actions_job_id'],
                'asset_ids':{name:asset['id'] for name,asset in by_name.items()},
                'asset_sizes':{name:asset['size'] for name,asset in by_name.items()},
                'manifest_sha256':manifest_sha256}
        result['asset_fingerprint']=asset_fingerprint(result['assets'])
        if schema==2:result['native_updater_verified']=native
        result['proof_sha256']=proof_sha256(verification_proof(result,identity))
        return result

    @staticmethod
    def _snapshot(verified):
        """Exact attachment bindings that must survive publication."""
        if not isinstance(verified,dict):raise ReleaseError('release_snapshot_invalid')
        release_id=verified.get('release_id');identifiers=verified.get('asset_ids')
        sizes=verified.get('asset_sizes');digest=verified.get('manifest_sha256')
        if (type(release_id) is not int
                or not isinstance(identifiers,dict)
                or not all(isinstance(name,str) and type(identifier) is int and identifier>0
                           for name,identifier in identifiers.items())
                or not isinstance(sizes,dict) or set(sizes)!=set(identifiers)
                or not all(type(size) is int and size>=0 for size in sizes.values())
                or not isinstance(digest,str) or not re.fullmatch('[0-9a-f]{64}',digest)):
            raise ReleaseError('release_snapshot_invalid')
        return release_id,dict(identifiers),dict(sizes),digest

    def _revalidate(self,number,snapshot,work:Path):
        """Prove a verified attachment set still binds this draft before publishing."""
        by_name=self._asset_index(self.list_assets(number))
        release_id,identifiers,sizes,digest=snapshot
        if (release_id!=number
                or {name:asset['id'] for name,asset in by_name.items()}!=identifiers
                or {name:asset['size'] for name,asset in by_name.items()}!=sizes):
            raise ReleaseError('release_asset_identity_changed')
        if 'release-manifest.json' not in identifiers:return
        with _verification_directory(work,'verify-snapshot-') as root:
            manifest=root/'release-manifest.json'
            self._download(by_name['release-manifest.json'],manifest,limit=MAX_MANIFEST_BYTES,buffered=True)
            if sha256(manifest)!=digest:raise ReleaseError('release_asset_identity_changed')

    @staticmethod
    def _publish_failure(code,number,detail=None):
        """Report the exact public release before failing after a write."""
        print('release publish state: release_id='+str(number)+' code='+code
              +((' detail='+detail) if detail else ''),flush=True)
        return ReleaseError(code)

    def _read_statuses(self,identity,error_code,invalid_code=None):
        statuses=self._json('GET','/commits/'+identity.commit+'/statuses?per_page=100')
        if not isinstance(statuses,list):raise ReleaseError(invalid_code or error_code)
        return statuses

    def _latest_from(self,statuses,context):
        # GitHub returns statuses newest first; preserve that order. Status
        # contexts are case-insensitive, so a newer variant must mask an older
        # success rather than being filtered out.
        wanted=context.casefold() if isinstance(context,str) else context
        matches=[s for s in statuses if isinstance(s,dict) and isinstance(s.get('context'),str) and s['context'].casefold()==wanted]
        return matches[0] if matches else None

    def _latest_status(self,identity,context,error_code,invalid_code=None):
        return self._latest_from(self._read_statuses(identity,error_code,invalid_code),context)

    def _classify_status(self,latest,creator,error_code):
        """Classify one latest status; validate its creator before any wait decision."""
        if latest is None:return {'state':'pending','reason':'missing','code':error_code}
        source=latest.get('creator')
        login=source.get('login','') if isinstance(source,dict) else ''
        if str(login).lower()!=creator.lower():
            return {'state':'failed','reason':'creator','code':error_code}
        state=latest.get('state')
        if state=='pending':return {'state':'pending','reason':'pending','code':error_code}
        if state!='success':return {'state':'failed','reason':'state','code':error_code}
        return {'state':'ready','status':latest,'code':error_code}

    def _gate_status(self,identity,context,creator,error_code,invalid_code=None):
        """Classify a trusted status gate without hiding newer failures.

        Missing and pending proofs may be waited for by the release orchestrator;
        a present non-success state or any untrusted creator is a closed failure.
        """
        latest=self._latest_status(identity,context,error_code,invalid_code)
        return self._classify_status(latest,creator,error_code)

    def _require_latest_status(self,identity,context,creator,error_code,invalid_code=None):
        gate=self._gate_status(identity,context,creator,error_code,invalid_code)
        if gate['state']!='ready':raise ReleaseError(error_code)
        return gate['status']

    def external_regression_state(self,identity):
        return self._gate_status(identity,EXTERNAL_REGRESSION_CONTEXT,EXTERNAL_REGRESSION_CREATOR,
                                 'external_regression_not_verified','external_regression_proof_invalid')

    def require_external_regression(self,identity):
        # Kept for callers that only own this gate. Promotion uses the paired
        # require_promotion_gates snapshot so macOS cannot flip during Linux proof.
        self._require_latest_status(identity,EXTERNAL_REGRESSION_CONTEXT,
                                    EXTERNAL_REGRESSION_CREATOR,'external_regression_not_verified',
                                    'external_regression_proof_invalid')
        return True

    def _linux_race_target(self,status):
        """Return the restricted run id from an exact same-repository run URL."""
        url=status.get('target_url')
        if not isinstance(url,str):raise ReleaseError('linux_race_not_verified')
        try:reference=urlsplit(url)
        except ValueError:raise ReleaseError('linux_race_not_verified') from None
        match=LINUX_RACE_TARGET.fullmatch(reference.path)
        owner,repository=self.repository.split('/')
        if (reference.scheme!='https' or reference.netloc!='github.com'
                or reference.query or reference.fragment or not match
                or match[1]!=owner or match[2]!=repository):
            raise ReleaseError('linux_race_not_verified')
        return match[3]

    def _linux_race_run(self,run_id,identity):
        """Fetch by numeric id only and prove this nightly run covers the candidate."""
        run=self._json('GET','/actions/runs/'+run_id)
        if not isinstance(run,dict):raise ReleaseError('linux_race_not_verified')
        run_id_value=run.get('id')
        if type(run_id_value) is not int or run_id_value!=int(run_id):
            raise ReleaseError('linux_race_not_verified')
        if run.get('path') not in (LINUX_RACE_WORKFLOW,LINUX_RACE_WORKFLOW+'@refs/heads/main'):
            raise ReleaseError('linux_race_not_verified')
        event=run.get('event')
        if run.get('head_branch')!='main' or not isinstance(event,str) or event not in LINUX_RACE_EVENTS:
            raise ReleaseError('linux_race_not_verified')
        head=run.get('head_sha')
        if not isinstance(head,str) or not re.fullmatch('[0-9a-f]{40}',head):
            raise ReleaseError('linux_race_not_verified')
        if head!=identity.commit:
            comparison=self._json('GET','/compare/'+quote(identity.commit+'...'+head,safe=''))
            if not isinstance(comparison,dict) or comparison.get('status')!='ahead':
                raise ReleaseError('linux_race_not_verified')
            for key in ('base_commit','merge_base_commit'):
                commit=comparison.get(key)
                if not isinstance(commit,dict) or commit.get('sha')!=identity.commit:
                    raise ReleaseError('linux_race_not_verified')
        return True

    def _linux_race_hint(self,identity):
        # Any unverifiable proof fails promotion uniformly; report the exact
        # rerun that publishes a same-repository nightly result for this SHA.
        print('linux_race_not_verified: no newest '+LINUX_RACE_CONTEXT+' success by '
              +LINUX_RACE_CREATOR+' for '+identity.commit+' backed by a same-repository '
              +LINUX_RACE_WORKFLOW+' run on main; rerun the Linux race with: '
              'gh workflow run nightly.yml --ref main -f sha='+identity.commit,
              flush=True)

    def _linux_race_from_status(self,status,identity):
        """Validate the nightly run behind an already-classified success status."""
        self._linux_race_run(self._linux_race_target(status),identity)
        return True

    def linux_race_state(self,identity):
        """Return pending for missing proofs and failed for any unverifiable one.

        A success status is only ready after its canonical same-repository nightly
        run is proven for this commit and the status is still the newest record.
        """
        failed={'state':'failed','reason':'proof','code':'linux_race_not_verified'}
        try:
            gate=self._gate_status(identity,LINUX_RACE_CONTEXT,
                                   LINUX_RACE_CREATOR,'linux_race_not_verified')
        except ReleaseError as error:
            if retryable_gate_read(error):raise
            self._linux_race_hint(identity)
            return failed
        if gate['state']=='failed':
            self._linux_race_hint(identity)
            return gate
        if gate['state']!='ready':return gate
        try:
            status=gate['status']
            self._linux_race_from_status(status,identity)
            # Re-read immediately after proving the run, so a newer status that
            # appeared while the run was being verified cannot ride on this proof.
            # Only the very record just verified may proceed; never fall back to
            # an older success or to the unproven newer result.
            current=self._gate_status(identity,LINUX_RACE_CONTEXT,
                                      LINUX_RACE_CREATOR,'linux_race_not_verified')
            if current['state']=='pending':return current
            if current['state']=='failed':
                self._linux_race_hint(identity)
                return current
            if current['status']!=status:
                self._linux_race_hint(identity)
                return {**failed,'reason':'changed'}
            return gate
        except ReleaseError as error:
            # Transient reads of an otherwise valid success may be retried by the
            # orchestrator; a definite unverifiable proof is a closed failure.
            if retryable_gate_read(error):raise
            self._linux_race_hint(identity)
            return failed

    def _promotion_gates(self,identity):
        """Prove both external gates from one newest snapshot, then confirm them.

        The Linux run lookup can take seconds; the macOS status must be judged
        from the same snapshot and both gates re-read immediately after that
        slower proof. Every production write is preceded by this fresh pair.
        A proof rejected by creator/state/run metadata is a closed failure.
        Transient reads are left to the orchestrator's bounded retry.
        """
        statuses=self._read_statuses(identity,'external_regression_not_verified',
                                     'external_regression_proof_invalid')
        macos=self._classify_status(self._latest_from(statuses,EXTERNAL_REGRESSION_CONTEXT),
                                    EXTERNAL_REGRESSION_CREATOR,'external_regression_not_verified')
        linux=self._classify_status(self._latest_from(statuses,LINUX_RACE_CONTEXT),
                                    LINUX_RACE_CREATOR,'linux_race_not_verified')
        if macos['state']!='ready':raise ReleaseError('external_regression_not_verified')
        if linux.get('reason')=='pending':raise LinuxRacePending()
        if linux['state']=='failed':
            self._linux_race_hint(identity)
            raise ReleaseError('linux_race_not_verified')
        if linux['state']!='ready':raise ReleaseError('linux_race_not_verified')
        try:
            self._linux_race_from_status(linux['status'],identity)
        except ReleaseError as error:
            if retryable_gate_read(error):raise
            self._linux_race_hint(identity)
            raise ReleaseError('linux_race_not_verified') from None
        current=self._read_statuses(identity,'external_regression_not_verified',
                                    'external_regression_proof_invalid')
        current_macos=self._classify_status(self._latest_from(current,EXTERNAL_REGRESSION_CONTEXT),
                                            EXTERNAL_REGRESSION_CREATOR,'external_regression_not_verified')
        current_linux=self._classify_status(self._latest_from(current,LINUX_RACE_CONTEXT),
                                            LINUX_RACE_CREATOR,'linux_race_not_verified')
        if current_macos['state']!='ready' or current_macos.get('status')!=macos['status']:
            raise ReleaseError('external_regression_not_verified')
        if current_linux.get('reason')=='pending':raise LinuxRacePending()
        if current_linux['state']!='ready' or current_linux.get('status')!=linux['status']:
            self._linux_race_hint(identity)
            raise ReleaseError('linux_race_not_verified')
        return {'macos_regression':current_macos['status'],'linux_race':current_linux['status']}

    def require_promotion_gates(self,identity):
        """Prove both gates from one newest pre-write status snapshot."""
        self._promotion_gates(identity);return True

    def require_linux_race(self,identity,*,proven=None):
        """Prove the Linux race gate.

        Without a previous proof the newest trusted success is validated against
        its canonical nightly run. With a proof, the exact same newest success
        record must still be current: any newer record, even an identical
        success, needs its own proof before the next write.
        """
        if proven is not None:
            try:latest=self._gate_status(identity,LINUX_RACE_CONTEXT,
                                          LINUX_RACE_CREATOR,'linux_race_not_verified')
            except ReleaseError as error:
                if retryable_gate_read(error):raise
                self._linux_race_hint(identity)
                raise ReleaseError('linux_race_not_verified') from None
            if latest['state']=='pending':raise LinuxRacePending()
            if latest['state']=='failed' or latest['status']!=proven:
                self._linux_race_hint(identity)
                raise ReleaseError('linux_race_not_verified')
            return proven
        try:state=self.linux_race_state(identity)
        except ReleaseError:
            self._linux_race_hint(identity)
            raise ReleaseError('linux_race_not_verified') from None
        if state['state']!='ready':
            if state['state']=='pending':self._linux_race_hint(identity)
            if state.get('reason')=='pending':raise LinuxRacePending()
            raise ReleaseError('linux_race_not_verified')
        return state['status']

    def promote(self,release_id,identity,expected,work:Path,*,pinned_proof=None,require_updater_ready=False,verify_updater=None):
        self.identity=identity;number=self._release_number(release_id);release=self._bound(number)
        if not self.candidate_tag:raise ReleaseError('candidate_reference_required')
        expected=producer_coordinates(expected)
        journal=self.read_journal(number)
        if not isinstance(journal,dict) or journal.get('phase') not in ('prepared','verified'):
            raise ReleaseError('release_actions_journal_required')
        if (journal.get('commit')!=identity.commit
                or journal.get('dispatch_sha')!=expected['dispatch_sha']
                or journal.get('actions_run_id')!=expected['actions_run_id']
                or journal.get('actions_run_attempt')!=expected['actions_run_attempt']
                or journal.get('actions_job')!=expected['actions_job']):
            raise ReleaseError('release_actions_journal_identity_mismatch')
        if journal.get('phase')=='verified' and journal.get('actions_job_id')!=expected['actions_job_id']:
            raise ReleaseError('release_actions_journal_identity_mismatch')
        verified=self.verify_assets(number,identity,expected,work/'candidate',
                                    require_updater_ready=require_updater_ready,
                                    verify_updater=verify_updater,
                                    require_updater_verification=True)
        # A v2 candidate is only publishable after the bound native verifier
        # consumed the exact downloaded archive and signature above. This marker
        # is set solely by that successful call; reading or shape-checking a v2
        # candidate never authorizes the formal tag or release PATCH. A result
        # without a schema is an internal double or the v1 shape; only an
        # explicit updater-ready caller must prove the v2 marker.
        schema=verified.get('schema_version')
        native_verified=(verify_updater is not None and schema==2
                         and 'updater' in verified
                         and verified.get('native_updater_verified') is True)
        if schema not in (None,1,2) or ('updater' in verified and not native_verified):
            raise ReleaseError('release_updater_promotion_unverified')
        if require_updater_ready and not native_verified:
            raise ReleaseError('release_updater_promotion_unverified')
        # The final pre-write verification must still be the build job's exact
        # draft, producer job, asset ids and bytes, even after a long gate wait.
        if pinned_proof is not None:require_verification_proof(verified,identity,pinned_proof)
        # Only a v2 result layers attachment and byte revalidation over main's
        # gate and pinned-inventory sequence. A v1 candidate keeps main's exact
        # behavior: no attachment re-reads and no cross-write gate history, so a
        # newer independently verified Linux success is still accepted.
        snapshot=self._snapshot(verified) if 'updater' in verified and 'asset_ids' in verified else None
        tag=self._tag(identity)
        if tag is not None and tag!=identity.commit:raise ReleaseError('release_tag_mismatch')
        proven={}
        def gate_check():
            if verified.get('checks',{}).get('unit_regression') is False:
                self.require_promotion_gates(identity)
            elif snapshot is None:
                self.require_linux_race(identity)
            else:
                # v2 attachment re-reads follow this proof, so the same newest
                # success record must remain current across every write.
                current=self.require_linux_race(identity)
                if 'linux' in proven and current!=proven['linux']:
                    self._linux_race_hint(identity)
                    raise ReleaseError('linux_race_not_verified')
                proven['linux']=current
        def check_before_write(work_path):
            # Main proves the gates before the attachment reads; the pinned
            # inventory is the authoritative last read before every write.
            gate_check()
            if snapshot is not None:
                self._revalidate(number,snapshot,work_path)
                gate_check()
            if pinned_proof is not None:self._require_pinned_inventory(number,verified)

        if tag is None:
            check_before_write(work/'snapshot')
            self._create_tag(identity.tag,identity.commit)
        # Tag creation/reconciliation may have taken time; GitHub cannot make
        # the status snapshot, asset inventory and release update atomic.
        check_before_write(work/'snapshot-before-publish')
        trial='TRIAL / 试用: macOS ARM64 release candidate; external regression and installation acceptance are pending. Source: '
        body=release['body'].replace(trial,'Sluice macOS ARM64 release. Source: ',1)
        write_failed=False
        try:
            self._json('PATCH','/releases/'+str(number),{
                'tag_name':identity.tag,'name':'Sluice '+identity.version,
                'draft':False,'prerelease':False,'make_latest':'true','body':body})
        except ReleaseError:
            # The write outcome is unknown; reconcile below and never publish again.
            write_failed=True
        # Do not trust a PATCH response that may still describe a draft or
        # prerelease: re-read the exact release and require published stable
        # state, while still reporting an unknown outcome with the target id.
        try:promoted=self._json('GET','/releases/'+str(number))
        except ReleaseError:raise self._publish_failure('release_publish_outcome_unknown',number) from None
        if (not isinstance(promoted,dict) or type(promoted.get('id')) is not int
                or promoted['id']!=number):
            raise self._publish_failure('release_published_verification_failed',number,'release_target_mismatch') from None
        if promoted.get('draft') is not False:
            # A failed write cannot be called unpublished: the PATCH may have
            # landed after the read. Only a successful write is merely unconfirmed.
            code='release_publish_outcome_unknown' if write_failed else 'release_publish_not_confirmed'
            raise self._publish_failure(code,number)
        try:self._published(promoted,identity)
        except ReleaseError as error:raise self._publish_failure('release_published_verification_failed',number,error.code) from None
        try:
            result=self.verify_assets(number,identity,expected,work/'published',allow_published=True,
                                      require_updater_ready=require_updater_ready,
                                      verify_updater=verify_updater,
                                      require_updater_verification=True)
        except ReleaseError as error:raise self._publish_failure('release_published_verification_failed',number,error.code) from None
        if pinned_proof is not None:
            try:require_verification_proof(result,identity,pinned_proof)
            except ReleaseError as error:raise ReleaseError('published_'+error.code) from None
        # Publishing must not replace the exact attachments verified above.
        if snapshot is not None and self._snapshot(result)!=snapshot:
            raise self._publish_failure('release_asset_identity_changed',number)
        return {**result,'status':'published','tag':identity.tag}
