"""Xcode Cloud post hook. Non-release actions never materialize credentials."""
import base64
from dataclasses import dataclass
import json
import os
from pathlib import Path
import shutil
import signal
import sys
import tempfile
import time
from typing import Callable,Mapping
from urllib.parse import urlsplit
from .apple import AppleClient
from .archive import inspect_archive,require_verification
from .build_macos import sha256
from .contract import ReleaseError,build_identity
from .dmg import release_dmg
from .github import GitHubClient,canonical_id,REQUIRED_CHECKS,EXTERNAL_REGRESSION
from .http import CurlTransport
from .orchestrate import validate_build,_date,_cancel,TARGET_REPOSITORY
from .signing import SigningConfig
from . import updater_artifacts


@dataclass
class CloudDeps:
    signing:SigningConfig
    github:GitHubClient
    clock:Callable
    work:Path
    apple:object=None
    wall_clock:Callable=time.time
    prepare_signing:object=None
    teardown_credentials:object=None


def context(env:Mapping[str,str]):
    fields={'CI_XCODE_CLOUD':'TRUE','CI_PRODUCT_PLATFORM':'macOS','CI_XCODE_SCHEME':'Sluice','CI_BUNDLE_ID':'local.sluice.gui','CI_XCODEBUILD_ACTION':'archive','CI_XCODEBUILD_EXIT_CODE':'0'}
    if any(env.get(k)!=v for k,v in fields.items()):return None
    if env.get('CI_START_CONDITION') not in ['manual','manual_rebuild']:return None
    for key in ['PRODUCT','WORKFLOW']:
        expected=env.get('XCODE_CLOUD_'+key+'_ID')
        if not expected or canonical_id(env.get('CI_'+key+'_ID'))!=canonical_id(expected):return None
    tag=env.get('CI_TAG')
    reference=env.get('CI_GIT_REF','')
    if not tag and reference.startswith('refs/tags/'):tag=reference[len('refs/tags/'):]
    if not tag or not tag.startswith('sluice-candidate/') or (reference and reference!='refs/tags/'+tag):return None
    if not env.get('CI_BUILD_ID') or not env.get('CI_ARCHIVE_PATH'):return None
    try:identity=build_identity(env)
    except ReleaseError:return None
    return identity,canonical_id(env['CI_BUILD_ID'])


def _write_private(path:Path,data:bytes):
    descriptor=os.open(path,os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600)
    with os.fdopen(descriptor,'wb') as stream:stream.write(data)


def _updater_description(report:dict,identity,work:Path)->dict:
    """Bind a v2 updater description to the exact files staged in work."""
    filename='Sluice-'+identity.version+'-macos-arm64.app.tar.gz'
    description=report.get('updater')
    keys={'filename','sha256','size','signature_filename','signature_sha256'}
    if not isinstance(description,dict) or set(description)!=keys:
        raise ReleaseError('cloud_updater_description_invalid')
    if description['filename']!=filename or description['signature_filename']!=filename+'.sig':
        raise ReleaseError('cloud_updater_description_invalid')
    size=description['size']
    if type(size) is not int or size<=0:raise ReleaseError('cloud_updater_description_invalid')
    for name,field in [(filename,'sha256'),(filename+'.sig','signature_sha256')]:
        digest=description[field]
        if (not isinstance(digest,str) or len(digest)!=64
                or any(character not in '0123456789abcdef' for character in digest)):
            raise ReleaseError('cloud_updater_description_invalid')
        path=work/name
        if (path.is_symlink() or not path.is_file()
                or not path.resolve().is_relative_to(work.resolve()) or sha256(path)!=digest):
            raise ReleaseError('cloud_updater_file_invalid')
    if (work/filename).stat().st_size!=size:raise ReleaseError('cloud_updater_file_invalid')
    return {**description,'platform':'darwin-aarch64'}


def run(env:Mapping[str,str],deps:CloudDeps)->dict:
    release_context=context(env)
    if release_context is None:return {'status':'skipped'}
    identity,run_id=release_context
    release=deps.github.existing_draft(identity);journal=deps.github.read_journal(release['id'])
    if not isinstance(journal,dict) or canonical_id(journal.get('run_id'))!=run_id or journal.get('commit')!=identity.commit or canonical_id(journal.get('workflow_id'))!=canonical_id(env['CI_WORKFLOW_ID']) or canonical_id(journal.get('product_id'))!=canonical_id(env['CI_PRODUCT_ID']):
        raise ReleaseError('cloud_request_binding_mismatch')
    if deps.apple is None:raise ReleaseError('cloud_api_verifier_missing')
    build=deps.apple.read_build(run_id)
    if canonical_id(build.get('id'))!=run_id:raise ReleaseError('cloud_run_id_mismatch')
    validate_build(build,identity,env['CI_WORKFLOW_ID'],env['CI_PRODUCT_ID'],journal['reference_id'])
    attrs=build['attributes']
    if attrs.get('completionStatus') not in [None,'SUCCEEDED']:raise ReleaseError('cloud_build_not_successful')
    elapsed=max(0,deps.wall_clock()-_date(attrs.get('startedDate') or attrs.get('createdDate')))
    if elapsed>=90*60:raise ReleaseError('cloud_budget_exceeded')
    deadline=deps.clock()+90*60-elapsed
    def check_budget():
        if deps.clock()>=deadline:raise ReleaseError('cloud_budget_exceeded')
    for client in [deps.apple,deps.github]:
        transport=getattr(client,'transport',None)
        if isinstance(transport,CurlTransport):transport.set_deadline(deps.clock,deadline)
    if deps.github.list_assets(release['id']):raise ReleaseError('release_assets_already_present')
    regression_in_cloud=require_verification(inspect_archive(Path(env['CI_ARCHIVE_PATH']),identity),identity)
    check_budget()
    updater_requested=updater_artifacts.configured(env)
    if updater_requested:updater_artifacts.require_ready(env)
    check_budget()
    if deps.prepare_signing is not None:deps.prepare_signing()
    check_budget()
    updater_hook=None
    if updater_requested:
        def updater_hook(app,identity_,out,*,same_as):
            return updater_artifacts.make_updater_artifacts(app,identity_,out,env=env,same_as=same_as)
    package=deps.work/'package'
    report=release_dmg(Path(env['CI_ARCHIVE_PATH']),identity,deps.signing,package,deadline,updater=updater_hook)
    check_budget()
    # Packaging has removed its working stages. Remove staged Apple credentials
    # before binding the final file hashes or starting any upload.
    if deps.teardown_credentials is not None:deps.teardown_credentials()
    check_budget()
    image=Path(report['dmg_path']);expected_name='Sluice-'+identity.version+'-macos-arm64.dmg'
    if image.is_symlink() or not image.resolve().is_relative_to(deps.work.resolve()) or image.name!=expected_name or sha256(image)!=report['dmg_sha256']:
        raise ReleaseError('cloud_package_path_or_hash_mismatch')
    check_budget()
    expected={'version':identity.version,'marketing_version':identity.marketing_version,'commit':identity.commit,'team_id':deps.signing.team_id,'dmg_filename':expected_name}
    if report.get('schema_version')!=1 or any(report.get(k)!=v for k,v in expected.items()):raise ReleaseError('cloud_package_identity_mismatch')
    updater_description=_updater_description(report,identity,package) if updater_requested else None
    checks={**report.get('checks',{}),'unit_regression':regression_in_cloud}
    report['checks']=checks
    if any(checks.get(k) is not True for k in REQUIRED_CHECKS if k!='unit_regression') or checks.get('developer_tools_on_path') is not False:raise ReleaseError('cloud_package_checks_incomplete')
    manifest={'schema_version':2 if updater_requested else 1,
              **{key:report[key] for key in [*expected,'dmg_sha256','app_notarization_id','dmg_notarization_id','checks']}}
    if updater_description is not None:manifest['updater']=updater_description
    if not regression_in_cloud:manifest['regression']=dict(EXTERNAL_REGRESSION)
    manifest['cloud_run_id']=run_id
    url=env.get('CI_BUILD_URL','');parsed=urlsplit(url)
    if parsed.scheme=='https' and parsed.hostname=='appstoreconnect.apple.com' and not parsed.query and not parsed.username:manifest['cloud_build_url']=url
    sidecar=deps.work/(expected_name+'.sha256');manifest_path=deps.work/'release-manifest.json'
    _write_private(sidecar,(report['dmg_sha256']+'  '+expected_name+'\n').encode())
    _write_private(manifest_path,(json.dumps(manifest,indent=2)+'\n').encode())
    if updater_description is not None:
        # Re-prove the exact files still on disk immediately before upload; the
        # verifier reads only the embedded native pin, never the signer's key.
        updater_artifacts.verify_staged(package/updater_description['filename'],
                                        package/updater_description['signature_filename'],
                                        identity,env)
        check_budget()
    assets=[image,sidecar]
    if updater_description is not None:
        assets.extend([package/updater_description['filename'],package/updater_description['signature_filename']])
    assets.append(manifest_path)
    for path in assets:
        check_budget();deps.github.upload_asset(release['id'],path);check_budget()
    if updater_requested:
        verified=deps.github.verify_assets(release['id'],identity,run_id,deps.work/'verify',require_updater_ready=True)
    else:
        verified=deps.github.verify_assets(release['id'],identity,run_id,deps.work/'verify')
    check_budget()
    return {'status':'ready',**verified}


def _failure_code(error):
    return error.code if isinstance(error,ReleaseError) else 'cancelled'


def main():
    env=dict(os.environ)
    if context(env) is None:print(json.dumps({'status':'skipped'}));return
    signal.signal(signal.SIGTERM,_cancel);signal.signal(signal.SIGINT,_cancel)
    root=Path(tempfile.mkdtemp(prefix='sluice-cloud-'));root.chmod(0o700)
    key=root/'AuthKey.p8';certificate=root/'DeveloperID.p12'
    # The updater signer alone receives its key through its explicit child
    # environment. Remove it from the ambient environment before packaging so
    # no unrelated child (codesign, hdiutil, cargo, curl) inherits it.
    for name in ['TAURI_SIGNING_PRIVATE_KEY','TAURI_SIGNING_PRIVATE_KEY_PATH',
                 'TAURI_SIGNING_PRIVATE_KEY_PASSWORD']:
        os.environ.pop(name,None)
    credentials_clean=False;staging_clean=False
    def teardown_credentials():
        nonlocal credentials_clean
        if credentials_clean:return
        for name in ['ASC_PRIVATE_KEY_P8','APPLE_CERTIFICATE_P12_BASE64','APPLE_CERTIFICATE_PASSWORD',
                     'TAURI_SIGNING_PRIVATE_KEY','TAURI_SIGNING_PRIVATE_KEY_PATH',
                     'TAURI_SIGNING_PRIVATE_KEY_PASSWORD']:
            env.pop(name,None);os.environ.pop(name,None)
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
        if list(root.glob('**/release-mount-*')):raise ReleaseError('mount_cleanup_failed')
        if list(root.glob('**/*.keychain-db')):raise ReleaseError('keychain_cleanup_failed')
        try:shutil.rmtree(root)
        except OSError:raise ReleaseError('staging_cleanup_failed') from None
        staging_clean=True
    failure=None
    try:
        try:
            raw=env.get('ASC_PRIVATE_KEY_P8','')
            if not raw or len(raw)>16384:raise ReleaseError('asc_private_key_missing_or_invalid')
            _write_private(key,raw.encode())
            transport=CurlTransport(root/'http')
            tag=env.get('CI_TAG') or env.get('CI_GIT_REF','').removeprefix('refs/tags/')
            github=GitHubClient(transport,TARGET_REPOSITORY,'RELEASE_UPLOAD_TOKEN',expected_team_id=env['APPLE_DEVELOPER_TEAM_ID'],candidate_tag=tag)
            apple=AppleClient(transport,env['ASC_ISSUER_ID'],env['ASC_KEY_ID'],key,env['XCODE_CLOUD_PRODUCT_ID'],TARGET_REPOSITORY,time.time,workflow_id=env['XCODE_CLOUD_WORKFLOW_ID'])
            config=SigningConfig(env['APPLE_SIGNING_IDENTITY'],env['APPLE_DEVELOPER_TEAM_ID'],str(certificate),'APPLE_CERTIFICATE_PASSWORD',str(key),env['ASC_ISSUER_ID'],env['ASC_KEY_ID'])
            def prepare():
                raw=env.get('APPLE_CERTIFICATE_P12_BASE64','')
                if not raw or len(raw)>1024*1024:raise ReleaseError('developer_id_container_missing_or_too_large')
                try:data=base64.b64decode(raw,validate=True)
                except ValueError:raise ReleaseError('developer_id_container_invalid') from None
                _write_private(certificate,data)
            result=run(env,CloudDeps(config,github,time.monotonic,root,apple=apple,prepare_signing=prepare,teardown_credentials=teardown_credentials))
        except BaseException as error:
            failure=error
            raise
    finally:
        try:
            teardown_credentials()
            cleanup_staging()
        except BaseException as cleanup:
            if failure is None:raise
            # Preserve the original failure, but never hide that cleanup also
            # failed: report both codes on separate channels.
            print(json.dumps({'status':'failed','code':_failure_code(failure),
                              'cleanup_code':_failure_code(cleanup)}),file=sys.stderr,flush=True)
    print(json.dumps({'status':result['status'],'version':result['version'],'commit':result['commit'],'cloud_run_id':result['cloud_run_id'],'dmg_sha256':result['dmg_sha256']}))


if __name__=='__main__':
    try:main()
    except ReleaseError as error:
        print(json.dumps({'status':'failed','code':error.code}));raise SystemExit(1)
