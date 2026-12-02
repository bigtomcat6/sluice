"""GitHub-hosted macOS release packager with credential-isolated steps.

The workflow runs four thin modes in one job:
  receipt  credential-free: bind the checked-out candidate and archive
  package  Apple/Tauri credentials only: sign, notarize, build DMG/updater
  smoke    no Apple secrets or GitHub write token: mount and execute the final DMG
  upload   GITHUB_TOKEN only: bind the prepared journal, rehash and upload

Only reviewed main history is trusted. Each step writes a small receipt under
RUNNER_TEMP; the next step compares the exact bytes before continuing.
"""
import base64
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
from typing import Callable,Mapping
from .archive import inspect_app,inspect_archive,require_verification
from .build_macos import sha256
from .contract import ReleaseError,parse_candidate_tag
from .dmg import mounted_readonly,release_dmg
from .github import GitHubClient,REQUIRED_CHECKS,EXTERNAL_REGRESSION,asset_fingerprint
from .http import CurlTransport
from .signing import SigningConfig,command_operation,run_operation as signing_operation,verify_signature
from .smoke import smoke_app
from . import updater_artifacts


TARGET_REPOSITORY='bigtomcat6/sluice'
# The trusted dispatch helpers always run from this source tree; the candidate
# source is a separately checked-out tree with its own Git directory.
HELPERS=Path(__file__).resolve().parents[2]
SIGNING_DIRECTORY='sluice-release-signing'
TOOLS_DIRECTORY='sluice-release-tools'
PACKAGE_DIRECTORY='sluice-release-package'
ARCHIVE_RECEIPT='sluice-release-archive.json'
PACKAGE_RECEIPT='sluice-release-package.json'
SMOKE_RECEIPT='sluice-release-smoke.json'
PACKAGE_BUDGET_SECONDS=90*60
BUILD_JOB='build-macos'
MAX_DECIMAL_ID=10**20-1
UPDATER_PLATFORM='darwin-aarch64'
# These inputs must already exist in the candidate tree. In particular,
# actions_post.py is the marker that the commit contains the hosted build
# pipeline rather than the retired Xcode Cloud hook.
HOSTED_BUILD_INPUTS=(
    'apps/gui/macos/Release.xcconfig',
    'apps/gui/macos/Sluice.xcodeproj/project.pbxproj',
    'apps/gui/macos/Sluice.xcodeproj/xcshareddata/xcschemes/Sluice.xcscheme',
    'scripts/release/actions_post.py',
    'scripts/release/archive.py',
    'scripts/release/build_macos.py',
    'scripts/release/contract.py',
    'scripts/release/dmg.py',
    'scripts/release/guard_ort.py',
    'scripts/release/runtime_manifest.py',
    'scripts/release/signing.py',
    'scripts/release/toolchains.json',
    'scripts/release/updater_artifacts.py',
)
CREDENTIAL_NAMES=('ASC_PRIVATE_KEY_P8','APPLE_CERTIFICATE_P12_BASE64',
                  'APPLE_CERTIFICATE_PASSWORD','TAURI_SIGNING_PRIVATE_KEY',
                  'TAURI_SIGNING_PRIVATE_KEY_PATH','TAURI_SIGNING_PRIVATE_KEY_PASSWORD')
PACKAGE_CHECKS=('developer_id','app_notarization','dmg_notarization','gatekeeper',
                'readonly_mount','mount_detached')
SMOKE_CHECKS=('core_prepared','health','snapshot','normal_exit','private_state')


@dataclass(frozen=True)
class ActionsBuild:
    # Canonical positive-decimal strings, matching GitHub's environment and the
    # draft journal. The Linux verifier parses them as integers.
    run_id:str
    run_attempt:str
    job:str


@dataclass
class ActionsDeps:
    signing:object=None
    github:object=None
    clock:Callable=time.monotonic
    work:Path=None
    prepare_signing:object=None
    teardown_credentials:object=None


def _positive_decimal(value,maximum=MAX_DECIMAL_ID):
    if type(value) is int:return 1<=value<=maximum
    return (isinstance(value,str)
            and re.fullmatch(r'[1-9][0-9]*',value,flags=re.ASCII) is not None
            and int(value)<=maximum)


def _decimal(value):
    """Return a canonical positive decimal string for an int or digit string."""
    if type(value) is int:
        return str(value) if value>0 else None
    if isinstance(value,str) and re.fullmatch(r'[1-9][0-9]*',value,flags=re.ASCII):
        return value
    return None


def _runner_temp(env:Mapping[str,str])->Path:
    runner=env.get('RUNNER_TEMP','')
    if not runner:raise ReleaseError('runner_temp_missing')
    parent=Path(runner)
    if not parent.is_absolute() or parent.is_symlink() or not parent.is_dir():
        raise ReleaseError('runner_temp_invalid')
    return parent


def _state_path(env:Mapping[str,str],name:str)->Path:
    return _runner_temp(env)/name


def context(env:Mapping[str,str],*,require_token=False,require_source=False,require_archive=False):
    """Return the exact hosted build identity, or None outside that job.

    A malformed release job is refused rather than skipped: silently not
    uploading would look like a successful build with a missing draft.
    """
    if env.get('GITHUB_ACTIONS')!='true':return None
    if env.get('GITHUB_JOB')!=BUILD_JOB:return None
    if (env.get('RUNNER_ENVIRONMENT')!='github-hosted'
            or env.get('GITHUB_EVENT_NAME')!='workflow_dispatch'):
        raise ReleaseError('actions_context_invalid')
    tag=env.get('SLUICE_CANDIDATE_TAG','')
    commit=env.get('SLUICE_CANDIDATE_SHA','')
    archive=env.get('SLUICE_ARCHIVE_PATH','')
    draft=env.get('SLUICE_DRAFT_ID','')
    run_id=env.get('GITHUB_RUN_ID','')
    attempt=env.get('GITHUB_RUN_ATTEMPT','')
    dispatch=env.get('GITHUB_SHA','')
    if (not tag or not commit or not draft
            or not _positive_decimal(draft)
            or not _positive_decimal(run_id)
            or not _positive_decimal(attempt)
            or re.fullmatch('[0-9a-f]{40}',dispatch,flags=re.ASCII) is None):
        raise ReleaseError('actions_context_invalid')
    if require_token and not env.get('GITHUB_TOKEN'):
        raise ReleaseError('actions_context_invalid')
    if require_archive and (not archive or not Path(archive).is_absolute()):
        raise ReleaseError('actions_context_invalid')
    if require_source:
        root=env.get('SLUICE_CANDIDATE_ROOT','')
        if not root or not Path(root).is_absolute() or Path(root).is_symlink():
            raise ReleaseError('actions_context_invalid')
    if env.get('GITHUB_REPOSITORY')!=TARGET_REPOSITORY:
        raise ReleaseError('repository_context_mismatch')
    try:identity=parse_candidate_tag(tag,commit)
    except ReleaseError:raise ReleaseError('actions_context_invalid') from None
    return identity,int(draft),ActionsBuild(str(int(run_id)),str(int(attempt)),BUILD_JOB)


def _journal_binding(journal,identity,tag,build,dispatch):
    """Prove the draft carries this exact hosted run before upload."""
    if not isinstance(journal,dict) or journal.get('phase')!='prepared':
        raise ReleaseError('actions_journal_not_prepared')
    if journal.get('commit')!=identity.commit or journal.get('dispatch_sha')!=dispatch:
        raise ReleaseError('actions_journal_identity_mismatch')
    if journal.get('candidate_tag') not in [None,tag]:
        raise ReleaseError('actions_journal_identity_mismatch')
    if (_decimal(journal.get('actions_run_id'))!=build.run_id
            or _decimal(journal.get('actions_run_attempt'))!=build.run_attempt
            or journal.get('actions_job')!=build.job):
        raise ReleaseError('actions_request_binding_mismatch')


def _receipt_binding(value,identity,draft,build,dispatch,tag):
    if (not isinstance(value,dict) or value.get('schema_version')!=1
            or value.get('version')!=identity.version
            or value.get('commit')!=identity.commit
            or value.get('dispatch_sha')!=dispatch
            or value.get('candidate_tag')!=tag
            or value.get('draft_id')!=draft
            or _decimal(value.get('actions_run_id'))!=build.run_id
            or _decimal(value.get('actions_run_attempt'))!=build.run_attempt
            or value.get('actions_job')!=build.job):
        raise ReleaseError('release_receipt_mismatch')


def _read_receipt(env,name):
    path=_state_path(env,name)
    try:value=json.loads(path.read_bytes())
    except (OSError,ValueError):raise ReleaseError('release_receipt_missing_or_invalid') from None
    if not isinstance(value,dict):raise ReleaseError('release_receipt_missing_or_invalid')
    return value


def _write_receipt(env,name,value):
    _write_private(_state_path(env,name),(json.dumps(value,sort_keys=True,separators=(',',':'))+'\n').encode())


def _receipt_identity(identity,draft,build,dispatch,tag):
    return {'schema_version':1,'version':identity.version,'commit':identity.commit,
            'dispatch_sha':dispatch,'candidate_tag':tag,'draft_id':draft,
            'actions_run_id':build.run_id,'actions_run_attempt':build.run_attempt,
            'actions_job':build.job}


def _git_environment():
    # Read-only provenance commands get no release credentials, user/system
    # configuration, replacement objects or prompts.
    return {'PATH':'/usr/bin:/bin:/usr/sbin:/sbin',
            'HOME':os.environ.get('HOME','/var/empty'),'LC_ALL':'C',
            'GIT_CONFIG_GLOBAL':os.devnull,'GIT_CONFIG_NOSYSTEM':'1',
            'GIT_NO_REPLACE_OBJECTS':'1','GIT_TERMINAL_PROMPT':'0'}


def _git(repo:Path,args):
    try:
        result=subprocess.run(['git','-C',str(repo),*args],env=_git_environment(),
                              stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,
                              timeout=60)
    except (OSError,subprocess.TimeoutExpired):
        raise ReleaseError('source_provenance_unavailable') from None
    if result.returncode:raise ReleaseError('source_provenance_unavailable')
    return result.stdout


def _git_text(repo:Path,args):
    try:return _git(repo,args).decode('ascii').strip()
    except UnicodeError:raise ReleaseError('source_provenance_unavailable') from None


def _blob_at(repo:Path,commit:str,path:str):
    """True only for a regular checked-in blob at the exact candidate commit."""
    try:raw=_git(repo,['ls-tree','-z',commit,'--',path])
    except ReleaseError:return False
    if not raw:return False
    header,separator,observed=raw.partition(b'\t')
    fields=header.split(b' ')
    if not separator or len(fields)!=3 or observed.rstrip(b'\0')!=path.encode('utf-8'):
        return False
    mode,kind,object_id=fields
    return (mode==b'100644' and kind==b'blob'
            and re.fullmatch(rb'[0-9a-f]{40,64}',object_id) is not None)


def _verify_source(env:Mapping[str,str],identity,helpers=None):
    """Bind the trusted dispatch helper tree and the separate candidate tree.

    The helper commit is the dispatch commit. The candidate commit must be the
    checked-out source that produced the archive and must itself contain the
    hosted build inputs; otherwise an older ancestor cannot honestly claim this
    SHA.
    """
    roots=Path(helpers or HELPERS)
    try:
        helpers=roots.resolve(strict=True)
        candidate=Path(env['SLUICE_CANDIDATE_ROOT']).resolve(strict=True)
    except OSError:
        raise ReleaseError('source_provenance_unavailable') from None
    if candidate==helpers:raise ReleaseError('candidate_source_not_separate')
    helper_git=Path(_git_text(helpers,['rev-parse','--absolute-git-dir']))
    candidate_git=Path(_git_text(candidate,['rev-parse','--absolute-git-dir']))
    if helper_git.resolve()==candidate_git.resolve():
        raise ReleaseError('candidate_source_not_separate')
    if Path(_git_text(helpers,['rev-parse','--show-toplevel'])).resolve()!=helpers:
        raise ReleaseError('helper_source_mismatch')
    if Path(_git_text(candidate,['rev-parse','--show-toplevel'])).resolve()!=candidate:
        raise ReleaseError('candidate_source_mismatch')
    if _git_text(helpers,['rev-parse','HEAD'])!=env['GITHUB_SHA']:
        raise ReleaseError('helper_source_mismatch')
    if _git_text(candidate,['rev-parse','HEAD'])!=identity.commit:
        raise ReleaseError('candidate_source_mismatch')
    for path in HOSTED_BUILD_INPUTS:
        if not _blob_at(candidate,identity.commit,path):
            raise ReleaseError('candidate_source_predates_hosted_build')
    return None


def _write_private(path:Path,data:bytes):
    try:
        descriptor=os.open(path,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW|os.O_CLOEXEC,0o600)
    except OSError:
        raise ReleaseError('credential_staging_failed') from None
    try:
        with os.fdopen(descriptor,'wb') as stream:
            os.fchmod(stream.fileno(),0o600)
            stream.write(data)
    except OSError:
        try:path.unlink(missing_ok=True)
        except OSError:pass
        raise ReleaseError('credential_staging_failed') from None


def _scrub_credentials(env):
    for name in CREDENTIAL_NAMES:env.pop(name,None)


def _archive_digest(root:Path)->str:
    """Hash the exact archive tree, including symlink targets and modes."""
    root=Path(root)
    try:resolved=root.resolve(strict=True)
    except OSError:raise ReleaseError('archive_invalid') from None
    if root.is_symlink() or not resolved.is_dir():raise ReleaseError('archive_invalid')
    digest=hashlib.sha256()
    def record(*parts):
        digest.update(json.dumps(parts,separators=(',',':')).encode()+b'\n')
    def visit(directory,prefix):
        try:entries=sorted(os.scandir(directory),key=lambda item:item.name)
        except OSError:raise ReleaseError('archive_invalid') from None
        for entry in entries:
            relative=prefix+entry.name
            try:
                if entry.is_symlink():
                    record('symlink',relative,os.readlink(entry.path))
                elif entry.is_dir(follow_symlinks=False):
                    record('dir',relative,stat.S_IMODE(entry.stat(follow_symlinks=False).st_mode))
                    visit(Path(entry.path),relative+'/')
                elif entry.is_file(follow_symlinks=False):
                    info=entry.stat(follow_symlinks=False)
                    record('file',relative,stat.S_IMODE(info.st_mode),info.st_size,
                           sha256(Path(entry.path)))
                else:raise ReleaseError('archive_invalid')
            except OSError:raise ReleaseError('archive_invalid') from None
    visit(resolved,'')
    return digest.hexdigest()


def _verify_external_archive(env,identity):
    report=inspect_archive(Path(env['SLUICE_ARCHIVE_PATH']),identity)
    if require_verification(report,identity) is not False:
        # The hosted producer builds distribution bytes and never executes the
        # external regression gates; claiming their success is forbidden.
        raise ReleaseError('actions_archive_regression_not_external')


def _private_root(env:Mapping[str,str])->Path:
    root=_runner_temp(env)/SIGNING_DIRECTORY
    try:root.mkdir(mode=0o700)
    except FileExistsError:raise ReleaseError('signing_directory_exists') from None
    except OSError:raise ReleaseError('signing_directory_invalid') from None
    try:
        if root.is_symlink() or stat.S_IMODE(root.stat().st_mode)!=0o700:
            raise ReleaseError('signing_directory_invalid')
    except OSError:raise ReleaseError('signing_directory_invalid') from None
    return root


def receipt(env:Mapping[str,str])->dict:
    release_context=context(env,require_source=True,require_archive=True)
    if release_context is None:return {'status':'skipped'}
    identity,draft,build=release_context
    _verify_source(env,identity)
    _verify_external_archive(env,identity)
    digest=_archive_digest(Path(env['SLUICE_ARCHIVE_PATH']))
    value={**_receipt_identity(identity,draft,build,env['GITHUB_SHA'],env['SLUICE_CANDIDATE_TAG']),
           'archive_path':str(Path(env['SLUICE_ARCHIVE_PATH'])),'archive_digest':digest}
    _write_receipt(env,ARCHIVE_RECEIPT,value)
    return {'status':'received','version':identity.version,'commit':identity.commit,
            'release_id':draft,'archive_digest':digest,
            'actions_run_id':build.run_id,'actions_run_attempt':build.run_attempt,
            'actions_job':build.job}


def _package_report_checks(checks):
    if not isinstance(checks,dict) or any(checks.get(name) is not True for name in PACKAGE_CHECKS):
        raise ReleaseError('actions_package_checks_incomplete')


def _package_updater(report,identity):
    description=report.get('updater')
    keys={'filename','sha256','size','signature_filename','signature_sha256'}
    if not isinstance(description,dict) or set(description)!=keys:
        raise ReleaseError('actions_updater_description_invalid')
    filename='Sluice-'+identity.version+'-macos-arm64.app.tar.gz'
    if description['filename']!=filename or description['signature_filename']!=filename+'.sig':
        raise ReleaseError('actions_updater_description_invalid')
    return description


def _upload_record(path:Path,asset):
    """Bind one uploaded asset's GitHub descriptor to its local bytes."""
    if not isinstance(asset,dict):
        raise ReleaseError('actions_asset_upload_mismatch')
    asset_id=asset.get('id');size=asset.get('size')
    if (type(asset_id) is not int or not 1<=asset_id<=MAX_DECIMAL_ID
            or type(size) is not int or size<=0 or size>MAX_DECIMAL_ID
            or asset.get('name')!=path.name or asset.get('state')!='uploaded'
            or path.is_symlink() or not path.is_file() or path.stat().st_size!=size):
        raise ReleaseError('actions_asset_upload_mismatch')
    return {'name':path.name,'id':asset_id,'size':size,'sha256':sha256(path)}


def _write_step_output(env:Mapping[str,str],name,value):
    """Append one line to GITHUB_OUTPUT only after the whole step succeeded."""
    path=env.get('GITHUB_OUTPUT','')
    if not path:raise ReleaseError('actions_output_missing')
    try:
        with open(path,'a',encoding='ascii',newline='\n') as stream:
            stream.write(name+'='+value+'\n')
    except (OSError,UnicodeError):
        raise ReleaseError('actions_output_invalid') from None


def package(env:Mapping[str,str],deps:ActionsDeps)->dict:
    release_context=context(env,require_source=True,require_archive=True)
    if release_context is None:return {'status':'skipped'}
    if deps.signing is None:raise ReleaseError('actions_package_context_missing')
    identity,draft,build=release_context
    archive=Path(env['SLUICE_ARCHIVE_PATH'])
    value=_read_receipt(env,ARCHIVE_RECEIPT)
    _receipt_binding(value,identity,draft,build,env['GITHUB_SHA'],env['SLUICE_CANDIDATE_TAG'])
    if value.get('archive_path')!=str(archive):raise ReleaseError('actions_archive_receipt_mismatch')
    _verify_source(env,identity)
    _verify_external_archive(env,identity)
    if value.get('archive_digest')!=_archive_digest(archive):
        raise ReleaseError('actions_archive_receipt_mismatch')
    deadline=deps.clock()+PACKAGE_BUDGET_SECONDS
    def check_budget():
        if deps.clock()>=deadline:raise ReleaseError('actions_budget_exceeded')
    check_budget()
    package_root=_runner_temp(env)/PACKAGE_DIRECTORY
    try:package_root.mkdir(mode=0o700)
    except FileExistsError:raise ReleaseError('release_output_exists') from None
    except OSError:raise ReleaseError('actions_package_directory_invalid') from None
    updater_requested=updater_artifacts.configured(env)
    if updater_requested:
        if not env.get('RELEASE_TOOLS_DIR'):
            env['RELEASE_TOOLS_DIR']=str(_runner_temp(env)/TOOLS_DIRECTORY)
        with command_operation('updater_preflight_failed'):updater_artifacts.require_ready(env)
    check_budget()
    if deps.prepare_signing is not None:deps.prepare_signing()
    check_budget()
    updater_hook=None
    if updater_requested:
        def updater_hook(app,identity_,out,*,same_as):
            with command_operation('updater_packaging_failed'):
                return updater_artifacts.make_updater_artifacts(app,identity_,out,env=env,same_as=same_as)
    report=release_dmg(archive,identity,deps.signing,package_root,deadline,
                       updater=updater_hook,smoke=False,work_parent=deps.work)
    if deps.teardown_credentials is not None:deps.teardown_credentials()
    check_budget()
    image=Path(report['dmg_path']);expected_name='Sluice-'+identity.version+'-macos-arm64.dmg'
    if (image.is_symlink() or not image.is_file()
            or image.parent.resolve()!=package_root.resolve()
            or image.name!=expected_name or sha256(image)!=report['dmg_sha256']):
        raise ReleaseError('actions_package_path_or_hash_mismatch')
    expected={'version':identity.version,'marketing_version':identity.marketing_version,
              'commit':identity.commit,'team_id':deps.signing.team_id,'dmg_filename':expected_name}
    if report.get('schema_version')!=1 or any(report.get(k)!=v for k,v in expected.items()):
        raise ReleaseError('actions_package_identity_mismatch')
    checks=report.get('checks',{})
    _package_report_checks(checks)
    updater=_package_updater(report,identity) if updater_requested else None
    if (updater is not None) != ('updater' in report):
        raise ReleaseError('actions_updater_description_invalid')
    sidecar=package_root/(expected_name+'.sha256')
    _write_private(sidecar,(report['dmg_sha256']+'  '+expected_name+'\n').encode())
    value={**_receipt_identity(identity,draft,build,env['GITHUB_SHA'],env['SLUICE_CANDIDATE_TAG']),
           'marketing_version':identity.marketing_version,'team_id':report['team_id'],
           'archive_digest':value['archive_digest'],'dmg_path':str(image),
           'dmg_filename':expected_name,'dmg_sha256':report['dmg_sha256'],
           'app_notarization_id':report['app_notarization_id'],
           'dmg_notarization_id':report['dmg_notarization_id'],'checks':checks}
    if updater is not None:value['updater']=updater
    _write_receipt(env,PACKAGE_RECEIPT,value)
    return {'status':'packaged','version':identity.version,'commit':identity.commit,
            'release_id':draft,'dmg_sha256':report['dmg_sha256'],
            'actions_run_id':build.run_id,'actions_run_attempt':build.run_attempt,
            'actions_job':build.job}


def smoke(env:Mapping[str,str],*,clock:Callable=time.monotonic)->dict:
    release_context=context(env)
    if release_context is None:return {'status':'skipped'}
    identity,draft,build=release_context
    value=_read_receipt(env,PACKAGE_RECEIPT)
    _receipt_binding(value,identity,draft,build,env['GITHUB_SHA'],env['SLUICE_CANDIDATE_TAG'])
    package_root=_runner_temp(env)/PACKAGE_DIRECTORY
    expected_name='Sluice-'+identity.version+'-macos-arm64.dmg'
    image=Path(value.get('dmg_path',''))
    if (value.get('dmg_filename')!=expected_name or image!=package_root/expected_name
            or image.is_symlink() or not image.is_file()
            or sha256(image)!=value.get('dmg_sha256')):
        raise ReleaseError('actions_package_receipt_mismatch')
    try:
        config=SigningConfig(env['APPLE_SIGNING_IDENTITY'],env['APPLE_DEVELOPER_TEAM_ID'],
                             '','','','','')
    except KeyError:raise ReleaseError('signing_context_missing') from None
    with tempfile.TemporaryDirectory(prefix='sluice-release-smoke-',
                                     dir=_runner_temp(env)) as temporary:
        root=Path(temporary)
        with mounted_readonly(image,root) as mount:
            mounted=mount/'Sluice.app'
            inspect_app(mounted,identity,require_guard=True)
            verify_signature(mounted,config,app=True)
            signing_operation('notary_app_validate_failed',['xcrun','stapler','validate',mounted])
            signing_operation('app_gatekeeper_failed',['/usr/sbin/spctl','--assess','--type','execute',mounted])
            checks=smoke_app(mounted,identity,root/'smoke',host_container=True)
        if not all(checks.get(name) is True for name in SMOKE_CHECKS):
            raise ReleaseError('smoke_checks_incomplete')
    receipt_value={**_receipt_identity(identity,draft,build,env['GITHUB_SHA'],
                                       env['SLUICE_CANDIDATE_TAG']),
                   'dmg_sha256':value['dmg_sha256'],'checks':checks}
    _write_receipt(env,SMOKE_RECEIPT,receipt_value)
    return {'status':'smoked','version':identity.version,'commit':identity.commit,
            'release_id':draft,'dmg_sha256':value['dmg_sha256'],
            'actions_run_id':build.run_id,'actions_run_attempt':build.run_attempt,
            'actions_job':build.job}


def _updater_manifest(value,package_root,identity):
    description=value.get('updater')
    keys={'filename','sha256','size','signature_filename','signature_sha256'}
    if not isinstance(description,dict) or set(description)!=keys:
        raise ReleaseError('actions_updater_description_invalid')
    filename='Sluice-'+identity.version+'-macos-arm64.app.tar.gz'
    if description['filename']!=filename or description['signature_filename']!=filename+'.sig':
        raise ReleaseError('actions_updater_description_invalid')
    size=description['size']
    if type(size) is not int or size<=0:raise ReleaseError('actions_updater_description_invalid')
    for name,field in [(filename,'sha256'),(filename+'.sig','signature_sha256')]:
        digest=description[field]
        if (not isinstance(digest,str) or re.fullmatch('[0-9a-f]{64}',digest) is None):
            raise ReleaseError('actions_updater_description_invalid')
        path=package_root/name
        if (path.is_symlink() or not path.is_file() or sha256(path)!=digest):
            raise ReleaseError('actions_updater_file_invalid')
    if (package_root/filename).stat().st_size!=size:raise ReleaseError('actions_updater_file_invalid')
    return {**description,'platform':UPDATER_PLATFORM}


def upload(env:Mapping[str,str],deps:ActionsDeps)->dict:
    release_context=context(env,require_token=True)
    if release_context is None:return {'status':'skipped'}
    if deps.github is None:raise ReleaseError('actions_upload_context_missing')
    identity,draft,build=release_context
    package_value=_read_receipt(env,PACKAGE_RECEIPT)
    _receipt_binding(package_value,identity,draft,build,env['GITHUB_SHA'],env['SLUICE_CANDIDATE_TAG'])
    smoke_value=_read_receipt(env,SMOKE_RECEIPT)
    _receipt_binding(smoke_value,identity,draft,build,env['GITHUB_SHA'],env['SLUICE_CANDIDATE_TAG'])
    if smoke_value.get('dmg_sha256')!=package_value.get('dmg_sha256'):
        raise ReleaseError('release_receipt_mismatch')
    checks={**package_value.get('checks',{}),**smoke_value.get('checks',{}),'unit_regression':False}
    _package_report_checks(checks)
    if any(checks.get(name) is not True for name in SMOKE_CHECKS):
        raise ReleaseError('actions_package_checks_incomplete')
    if checks.get('developer_tools_on_path') is not False:
        raise ReleaseError('actions_package_checks_incomplete')
    package_root=_runner_temp(env)/PACKAGE_DIRECTORY
    expected_name='Sluice-'+identity.version+'-macos-arm64.dmg'
    image=package_root/expected_name
    sidecar=package_root/(expected_name+'.sha256')
    if (package_value.get('dmg_filename')!=expected_name
            or package_value.get('dmg_path')!=str(image)
            or image.is_symlink() or not image.is_file()
            or sha256(image)!=package_value.get('dmg_sha256')):
        raise ReleaseError('actions_package_receipt_mismatch')
    digests=package_value.get('dmg_sha256')+'  '+expected_name+'\n'
    if sidecar.is_symlink() or not sidecar.is_file() or sidecar.read_text()!=digests:
        raise ReleaseError('actions_package_receipt_mismatch')
    updater=_updater_manifest(package_value,package_root,identity) if 'updater' in package_value else None
    manifest={'schema_version':2 if updater is not None else 1,
              'version':identity.version,'marketing_version':package_value['marketing_version'],
              'commit':identity.commit,'team_id':package_value['team_id'],
              'dmg_filename':expected_name,'dmg_sha256':package_value['dmg_sha256'],
              'app_notarization_id':package_value['app_notarization_id'],
              'dmg_notarization_id':package_value['dmg_notarization_id'],'checks':checks}
    if updater is not None:manifest['updater']=updater
    manifest['regression']=dict(EXTERNAL_REGRESSION)
    manifest['actions_run_id']=build.run_id
    manifest['actions_run_attempt']=build.run_attempt
    manifest['actions_job']=build.job
    manifest_path=package_root/'release-manifest.json'
    _write_private(manifest_path,(json.dumps(manifest,indent=2)+'\n').encode())
    deadline=deps.clock()+PACKAGE_BUDGET_SECONDS
    def check_budget():
        if deps.clock()>=deadline:raise ReleaseError('actions_budget_exceeded')
    transport=getattr(deps.github,'transport',None)
    if isinstance(transport,CurlTransport):transport.set_deadline(deps.clock,deadline)
    check_budget()
    release=deps.github.existing_draft(identity)
    if release.get('id')!=draft:raise ReleaseError('actions_draft_mismatch')
    check_budget()
    journal=deps.github.read_journal(release['id'])
    _journal_binding(journal,identity,env['SLUICE_CANDIDATE_TAG'],build,env['GITHUB_SHA'])
    check_budget()
    if deps.github.list_assets(release['id']):raise ReleaseError('release_assets_already_present')
    assets=[image,sidecar]
    if updater is not None:
        assets.extend([package_root/updater['filename'],package_root/updater['signature_filename']])
    assets.append(manifest_path)
    records=[]
    for path in assets:
        check_budget()
        asset=deps.github.upload_asset(release['id'],path)
        check_budget()
        records.append(_upload_record(path,asset))
    fingerprint=asset_fingerprint(sorted(records,key=lambda record:record['name']))
    if not isinstance(fingerprint,str) or re.fullmatch('[0-9a-f]{64}',fingerprint,flags=re.ASCII) is None:
        raise ReleaseError('actions_asset_fingerprint_invalid')
    _write_step_output(env,'asset_fingerprint',fingerprint)
    return {'status':'uploaded','version':identity.version,'commit':identity.commit,
            'release_id':release['id'],'schema_version':manifest['schema_version'],
            'dmg_sha256':manifest['dmg_sha256'],'manifest_sha256':sha256(manifest_path),
            'asset_fingerprint':fingerprint,
            'actions_run_id':build.run_id,'actions_run_attempt':build.run_attempt,
            'actions_job':build.job}


def _failure_code(error):
    return error.code if isinstance(error,ReleaseError) else 'cancelled'


def _package_main(env,root):
    key=root/'AuthKey.p8';certificate=root/'DeveloperID.p12'
    credentials_clean=False;staging_clean=False
    def teardown_credentials():
        nonlocal credentials_clean
        if credentials_clean:return
        _scrub_credentials(env);_scrub_credentials(os.environ)
        try:
            key.unlink(missing_ok=True);certificate.unlink(missing_ok=True)
        except OSError:
            raise ReleaseError('credential_cleanup_failed') from None
        if list(root.glob('**/release-mount-*')):raise ReleaseError('mount_cleanup_failed')
        if list(root.glob('**/*.keychain-db')):raise ReleaseError('keychain_cleanup_failed')
        credentials_clean=True
    def cleanup_staging():
        nonlocal staging_clean
        if staging_clean:return
        for name in ['GITHUB_TOKEN','GH_TOKEN']:
            env.pop(name,None);os.environ.pop(name,None)
        if list(root.glob('**/release-mount-*')):raise ReleaseError('mount_cleanup_failed')
        if list(root.glob('**/*.keychain-db')):raise ReleaseError('keychain_cleanup_failed')
        try:shutil.rmtree(root)
        except OSError:raise ReleaseError('staging_cleanup_failed') from None
        staging_clean=True
    failure=None
    try:
        try:
            password=env.get('APPLE_CERTIFICATE_PASSWORD','')
            if not password:raise ReleaseError('signing_context_missing')
            try:
                config=SigningConfig(env['APPLE_SIGNING_IDENTITY'],env['APPLE_DEVELOPER_TEAM_ID'],
                                     str(certificate),'APPLE_CERTIFICATE_PASSWORD',str(key),
                                     env['ASC_ISSUER_ID'],env['ASC_KEY_ID'],
                                     password=password)
            except KeyError:raise ReleaseError('signing_context_missing') from None
            def prepare():
                # Credentials are materialized only after the source, archive
                # receipt and transcript checks have passed.
                raw=env.get('ASC_PRIVATE_KEY_P8','')
                if not raw or len(raw)>16384:raise ReleaseError('asc_private_key_missing_or_invalid')
                try:_write_private(key,raw.encode())
                except UnicodeError:raise ReleaseError('asc_private_key_missing_or_invalid') from None
                raw=env.get('APPLE_CERTIFICATE_P12_BASE64','')
                if not raw or len(raw)>1024*1024:raise ReleaseError('developer_id_container_missing_or_too_large')
                try:data=base64.b64decode(raw,validate=True)
                except ValueError:raise ReleaseError('developer_id_container_invalid') from None
                _write_private(certificate,data)
            result=package(env,ActionsDeps(signing=config,clock=time.monotonic,work=root,
                                           prepare_signing=prepare,
                                           teardown_credentials=teardown_credentials))
        except BaseException as error:
            failure=error
            raise
    finally:
        cleanup_error=None
        for cleanup in (teardown_credentials,cleanup_staging):
            try:cleanup()
            except BaseException as error:
                if cleanup_error is None:cleanup_error=error
        if cleanup_error is not None:
            if failure is None:raise cleanup_error
            print(json.dumps({'status':'failed','code':_failure_code(failure),
                              'cleanup_code':_failure_code(cleanup_error)}),file=sys.stderr,flush=True)
    return result


def _print(result):
    print(json.dumps(result,separators=(',',':')),flush=True)


def _main(argv=None):
    argv=sys.argv[1:] if argv is None else argv
    mode=argv[0] if argv else 'package'
    if mode not in ('receipt','package','smoke','upload'):
        print(json.dumps({'status':'failed','code':'actions_mode_invalid'}));raise SystemExit(2)
    env=dict(os.environ)
    # Raw signing secrets never enter an unrelated child's environment. The
    # local env retains them only for this process's explicit use.
    _scrub_credentials(os.environ)
    if mode!='upload':
        for name in ('GITHUB_TOKEN','GH_TOKEN'):os.environ.pop(name,None)
    if mode=='receipt':
        _print(receipt(env));return
    if mode=='smoke':
        _print(smoke(env));return
    if mode=='upload':
        if context(env,require_token=True) is None:_print({'status':'skipped'});return
        with tempfile.TemporaryDirectory(prefix='sluice-release-upload-',
                                         dir=_runner_temp(env)) as temporary:
            transport=CurlTransport(Path(temporary)/'http')
            github=GitHubClient(transport,TARGET_REPOSITORY,'GITHUB_TOKEN',
                                candidate_tag=env['SLUICE_CANDIDATE_TAG'])
            _print(upload(env,ActionsDeps(github=github,clock=time.monotonic)))
        return
    if context(env,require_source=True,require_archive=True) is None:
        _print({'status':'skipped'});return
    signal.signal(signal.SIGTERM,_cancel);signal.signal(signal.SIGINT,_cancel)
    root=_private_root(env)
    if env.get('MODELROUTER_RELEASE_UPDATER')=='1' and not env.get('RELEASE_TOOLS_DIR'):
        env['RELEASE_TOOLS_DIR']=str(root.parent/TOOLS_DIRECTORY)
        os.environ['RELEASE_TOOLS_DIR']=env['RELEASE_TOOLS_DIR']
    for name in ['TAURI_SIGNING_PRIVATE_KEY','TAURI_SIGNING_PRIVATE_KEY_PATH',
                 'TAURI_SIGNING_PRIVATE_KEY_PASSWORD']:
        os.environ.pop(name,None)
    _print(_package_main(env,root))


def _cancel(*_):raise ReleaseError('cancelled')


def main(argv=None):
    try:_main(argv)
    except ReleaseError as error:
        print(json.dumps({'status':'failed','code':error.code}));raise SystemExit(1)
    except KeyboardInterrupt:
        print(json.dumps({'status':'failed','code':'cancelled'}));raise SystemExit(1)
    except BaseException:
        # Never emit an uncaught traceback that could include paths or secrets.
        print(json.dumps({'status':'failed','code':'internal_error'}));raise SystemExit(1)


if __name__=='__main__':main()
