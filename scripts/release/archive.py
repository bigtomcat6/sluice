"""Fail-closed inspection of a native macOS application archive."""
import argparse
import json
import os
from pathlib import Path
import plistlib
import struct
from .build_macos import code_sha256, validate_build_number, REGRESSION_GATES
from .contract import ReleaseError, parse_identity
from .runtime_manifest import inspect_runtime_contract


def _contained(root: Path, path: Path) -> Path:
    try:
        resolved = path.resolve(strict=True)
    except (OSError, RuntimeError):
        raise ReleaseError('bundle_file_missing') from None
    if not resolved.is_relative_to(root.resolve()):
        raise ReleaseError('bundle_path_escape')
    return resolved


def _arm64_executable(path: Path):
    if not path.is_file() or not os.access(path, os.X_OK):
        raise ReleaseError('binary_not_executable')
    with path.open('rb') as stream:
        header = stream.read(32)
        if len(header) != 32:
            raise ReleaseError('binary_not_arm64_macos')
        magic,cpu,_,kind,ncmds,sizeofcmds,_,_ = struct.unpack('<8I',header)
        if (magic,cpu,kind) != (0xfeedfacf,0x100000c,2) or sizeofcmds > 16*1024*1024:
            raise ReleaseError('binary_not_arm64_macos')
        commands = stream.read(sizeofcmds)
    offset = 0
    macos = False
    for _ in range(ncmds):
        if offset+8 > len(commands):
            raise ReleaseError('binary_invalid_load_commands')
        command,length = struct.unpack_from('<2I',commands,offset)
        if length < 8 or offset+length > len(commands):
            raise ReleaseError('binary_invalid_load_commands')
        if command == 0x32 and length >= 24:
            macos = struct.unpack_from('<I',commands,offset+8)[0] == 1
        elif command == 0x24 and length >= 16:
            macos = True
        offset += length
    if not macos:
        raise ReleaseError('binary_not_arm64_macos')


def inspect_archive(archive: Path, identity, *, require_guard=False) -> dict:
    try:
        info = plistlib.loads((archive/'Info.plist').read_bytes())
        properties = info.get('ApplicationProperties',{})
        if properties.get('ApplicationPath') != 'Applications/Sluice.app':
            raise ReleaseError('archive_not_macos_app')
        app = _contained(archive,archive/'Products/Applications/Sluice.app')
        return inspect_app(app,identity,require_guard=require_guard)
    except ReleaseError:
        raise
    except (OSError,ValueError,KeyError,TypeError,plistlib.InvalidFileException):
        raise ReleaseError('archive_invalid') from None


def inspect_app(app: Path, identity, *, require_guard=False) -> dict:
    try:
        app=app.resolve(strict=True)
        plist = plistlib.loads(_contained(app,app/'Contents/Info.plist').read_bytes())
        expected = {'CFBundleIdentifier':'local.sluice.gui','CFBundleExecutable':'sluice-gui',
                    'CFBundlePackageType':'APPL','CFBundleShortVersionString':identity.marketing_version,
                    'LSMinimumSystemVersion':'26.0'}
        if any(plist.get(key) != value for key,value in expected.items()):
            raise ReleaseError('app_identity_mismatch')
        validate_build_number(plist.get('CFBundleVersion',''))
        icon = plist.get('CFBundleIconFile','')
        if not icon or Path(icon).name != icon:
            raise ReleaseError('app_icon_missing')
        _contained(app,app/'Contents/Resources'/icon)
        build = json.loads(_contained(app,app/'Contents/Resources/release-build.json').read_bytes())
        if build.get('version') != identity.version or build.get('commit') != identity.commit:
            raise ReleaseError('build_identity_mismatch')
        if build.get('binary_digest_kind') != 'unsigned_macho_sha256':
            raise ReleaseError('binary_digest_kind_invalid')
        binaries = build.get('binaries')
        # The release archive is a current Sluice package. Previous ModelRouter
        # and LocalLLMRouter Apps remain directly readable by the runtime
        # inspector, but they are not accepted as a new release artifact.
        cores = [name for name in ('sluice',)
                 if isinstance(binaries, dict) and name in binaries]
        if not isinstance(binaries, dict) or len(cores) != 1:
            raise ReleaseError('binary_hash_mismatch')
        for path in app.rglob('*'):
            if (path.name.lower().endswith(('.p8','.p12','.pfx','.keychain','.keychain-db')) or
                path.name in {'router.db','router.db-wal','router.db-shm','router.json',
                              'control-token','data-token','session-hmac-key','credential-key',
                              'gui-settings.json'}):
                raise ReleaseError('forbidden_bundle_material')
            if path.is_symlink():
                _contained(app,path)
        for name in ['sluice-gui', cores[0]]:
            binary = _contained(app,app/'Contents/MacOS'/name)
            _arm64_executable(binary)
            if code_sha256(binary) != binaries.get(name):
                raise ReleaseError('binary_hash_mismatch')
        runtime_contract = inspect_runtime_contract(app)
        from . import guard_ort
        guard_ort.verify_app(app, require=require_guard)
        return dict(app_path=str(app),bundle_id=plist['CFBundleIdentifier'],executable=plist['CFBundleExecutable'],
                    version=identity.version,marketing_version=identity.marketing_version,commit=identity.commit,
                    minimum_system_version='26.0',architectures=['arm64'],binaries=build['binaries'],verification=build.get('verification'),
                    runtime_contract=runtime_contract)
    except ReleaseError:
        raise
    except (OSError,ValueError,KeyError,TypeError,plistlib.InvalidFileException):
        raise ReleaseError('archive_invalid') from None


def require_verification(report:dict,identity):
    proof=report.get('verification')
    if not isinstance(proof,dict) or proof.get('commit')!=identity.commit or proof.get('source_clean') is not True:
        raise ReleaseError('archive_regression_proof_missing_or_mismatched')
    if proof.get('status')=='not_run':
        if proof.get('scope')!='external' or proof.get('gates')!=[]:
            raise ReleaseError('archive_regression_gates_incomplete')
        return False
    if proof.get('status')!='passed':raise ReleaseError('archive_regression_proof_missing_or_mismatched')
    gates=proof.get('gates')
    if not isinstance(gates,list) or len(gates)!=len(REGRESSION_GATES) or sorted(g.get('name','') for g in gates)!=sorted(REGRESSION_GATES) or any(g.get('exit')!=0 for g in gates):
        raise ReleaseError('archive_regression_gates_incomplete')
    return True


def main():
    parser = argparse.ArgumentParser()
    for name in ['archive','version','commit','out']:
        parser.add_argument('--'+name,required=True)
    args=parser.parse_args()
    report=inspect_archive(Path(args.archive),parse_identity(args.version,args.commit))
    Path(args.out).write_text(json.dumps(report,indent=2)+'\n')
    print(json.dumps(report))


if __name__ == '__main__':
    main()
