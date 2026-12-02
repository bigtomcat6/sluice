"""Signed App → accepted/stapled App → signed/stapled DMG → mounted verification."""
from contextlib import contextmanager
import json
from pathlib import Path
import plistlib
import shutil
import sys
import tempfile
from . import signing
from .archive import inspect_archive,inspect_app
from .build_macos import sha256
from .contract import ReleaseError
from .smoke import smoke_app


def build_dmg(app:Path,out:Path)->Path:
    """out is a new .dmg file path. Existing bytes are never overwritten."""
    if out.exists() or out.is_symlink():raise ReleaseError('dmg_output_exists')
    out.parent.mkdir(parents=True,exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='dmg-stage-',dir=out.parent) as temporary:
        stage=Path(temporary);shutil.copytree(app,stage/'Sluice.app',symlinks=True)
        (stage/'Applications').symlink_to('/Applications',target_is_directory=True)
        signing.run_operation('dmg_create_failed',['/usr/bin/hdiutil','create','-volname','Sluice','-srcfolder',stage,'-format','UDZO',out],timeout=300)
    return out


@contextmanager
def mounted_readonly(image:Path,parent:Path):
    mount=Path(tempfile.mkdtemp(prefix='release-mount-',dir=parent));attempted=False;clean=False
    failure=None
    try:
        attempted=True
        response=signing.run_operation('dmg_attach_failed',['/usr/bin/hdiutil','attach','-readonly','-nobrowse','-noautoopen','-mountpoint',mount,'-plist',image],timeout=60)
        try:entities=plistlib.loads(response.stdout)['system-entities']
        except Exception:raise ReleaseError('mount_response_invalid') from None
        if not any(e.get('mount-point')==str(mount) for e in entities):raise ReleaseError('mount_identity_mismatch')
        yield mount
    except BaseException as error:
        failure=error
        raise
    finally:
        try:
            if attempted:
                try:signing.command(['/usr/bin/hdiutil','detach',mount],timeout=30);clean=True
                except BaseException:raise ReleaseError('mount_cleanup_failed') from None
            if clean or not attempted:
                try:shutil.rmtree(mount)
                except OSError:raise ReleaseError('mount_cleanup_failed') from None
        except BaseException as cleanup:
            if failure is None:raise
            # The original failure stays authoritative; a detach failure is
            # still reported rather than replaced or ignored.
            print(json.dumps({'status':'failed','cleanup_code':cleanup.code if isinstance(cleanup,ReleaseError) else 'cancelled'}),file=sys.stderr,flush=True)


def release_dmg(archive:Path,identity,config:signing.SigningConfig,out:Path,deadline:float,*,prepare=None,updater=None,smoke=True,work_parent=None)->dict:
    """Sign and staple once; both the DMG and updater archive use that App.

    prepare(app) runs before the outer signature for release-time metadata that
    must itself be signed. updater(app, identity, out, *, same_as) runs only
    after every DMG gate while the image is still mounted; same_as is the App
    read back from that DMG, so the updater archive can prove it ships the same
    bytes. Its description enters the report only after cleanup succeeds. With
    smoke=False the report omits candidate execution checks; a separate
    credential-free step must mount and smoke the final image. work_parent keeps
    transient keychains and mounts under the caller's private cleanup root.
    """
    report=inspect_archive(archive,identity,require_guard=True)
    out.mkdir(parents=True,exist_ok=True,mode=0o700)
    image=out/f'Sluice-{identity.version}-macos-arm64.dmg'
    package_report=out/'package-report.json'
    if image.exists() or package_report.exists():raise ReleaseError('release_output_exists')
    complete=False
    work=Path(tempfile.mkdtemp(prefix='release-package-',dir=work_parent or out))
    failure=None
    try:
        app=work/'Sluice.app'
        shutil.copytree(Path(report['app_path']),app,symlinks=True)
        inner_failure=None
        try:
            if prepare is not None:prepare(app)
            signing._remaining(deadline)
            signed=signing.sign_app(app,config)
            app_notary=signing.notarize_and_staple(app,config,deadline,identity=identity)
            inspect_app(app,identity,require_guard=True)
            build_dmg(app,image)
            with signing.temporary_identity(config,work) as keychain:
                signing.run_operation('codesign_dmg_failed',['/usr/bin/codesign','--force','--sign',config.identity,'--keychain',keychain,'--timestamp',image],timeout=signing._remaining(deadline))
                signing.verify_signature(image,config,runtime=False)
            dmg_notary=signing.notarize_and_staple(image,config,deadline,identity=identity)
            signing.run_operation('dmg_gatekeeper_failed',['/usr/sbin/spctl','--assess','--type','open','--context','context:primary-signature',image],timeout=signing._remaining(deadline))
            artifacts=None
            with mounted_readonly(image,work) as mount:
                mounted_app=mount/'Sluice.app'
                inspect_app(mounted_app,identity,require_guard=True)
                signing.verify_signature(mounted_app,config,app=True)
                signing.run_operation('notary_app_validate_failed',['xcrun','stapler','validate',mounted_app],timeout=signing._remaining(deadline))
                signing.run_operation('app_gatekeeper_failed',['/usr/sbin/spctl','--assess','--type','execute',mounted_app],timeout=signing._remaining(deadline))
                smoke_checks={}
                if smoke:
                    smoke_checks=smoke_app(mounted_app,identity,work/'smoke',host_container=True)
                    if not all(smoke_checks.get(k) is True for k in ['core_prepared','health','snapshot','normal_exit']):raise ReleaseError('smoke_checks_incomplete')
                if updater is not None:
                    artifacts=updater(app,identity,out,same_as=mounted_app)
                    signing._remaining(deadline)
            signing._remaining(deadline)
            result={'schema_version':1,'version':identity.version,'marketing_version':identity.marketing_version,'commit':identity.commit,
                    'dmg_path':str(image),'dmg_filename':image.name,'dmg_sha256':sha256(image),'team_id':signed['team_id'],
                    'app_notarization_id':app_notary['submission_id'],'dmg_notarization_id':dmg_notary['submission_id'],
                    'checks':{'developer_id':True,'app_notarization':True,'dmg_notarization':True,'gatekeeper':True,'readonly_mount':True,'mount_detached':True,**smoke_checks}}
            if artifacts is not None:result['updater']=artifacts
            complete=True
        except BaseException as error:
            inner_failure=error
            raise
        finally:
            if not complete and image.exists():
                try:image.unlink()
                except OSError as cleanup:
                    if inner_failure is None:raise ReleaseError('package_cleanup_failed') from None
                    print(json.dumps({'status':'failed','cleanup_code':'package_cleanup_failed'}),file=sys.stderr,flush=True)
    except BaseException as error:
        failure=error
        raise
    finally:
        try:
            if list(work.glob('release-mount-*')):
                raise ReleaseError('mount_cleanup_failed')
            if list(work.glob('**/*.keychain-db')):
                raise ReleaseError('keychain_cleanup_failed')
            shutil.rmtree(work)
        except BaseException as cleanup:
            if failure is None:raise
            # A staging cleanup failure is reported, but it never replaces the
            # original packaging failure that made this run fail.
            print(json.dumps({'status':'failed','cleanup_code':cleanup.code if isinstance(cleanup,ReleaseError) else 'cancelled'}),file=sys.stderr,flush=True)
    # No report exists until keychain cleanup, detach, smoke and staging cleanup succeed.
    package_report.write_text(json.dumps(result,indent=2)+'\n')
    return result
