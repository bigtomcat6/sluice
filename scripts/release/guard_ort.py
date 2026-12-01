"""Pinned ONNX Runtime helper build for the macOS Guard accelerator.

The helper and its runtime dylib are never downloaded or resolved at runtime.
This module fetches the exact official Microsoft.ML.OnnxRuntime NuGet package
at build time, verifies the archive and its one member, builds the Rust helper
with a locked manifest, signs both nested binaries, and records their
signature-independent Mach-O code identity in a generated Go manifest before
Core is built and signed.
"""
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import zipfile
from typing import Optional
from .contract import ReleaseError


ORT_VERSION = '1.31.1'
ORT_PACKAGE = 'microsoft.ml.onnxruntime.' + ORT_VERSION + '.nupkg'
ORT_URL = ('https://api.nuget.org/v3-flatcontainer/microsoft.ml.onnxruntime/'
           + ORT_VERSION + '/' + ORT_PACKAGE)
ORT_PACKAGE_SIZE = 159626394
ORT_PACKAGE_SHA256 = '6871ccbc97f3d5bdb4095a1dcec33aa78d56f6ed8de5980ef5fa1d9f2e7c679a'
ORT_MEMBER = 'runtimes/osx-arm64/native/libonnxruntime.dylib'
ORT_DYLIB_SIZE = 44830288
ORT_DYLIB_SHA256 = '2685dc296147c47b0dbd8e0615547b12fc0c445d158d1f374cbd0705d9626fdc'

HELPER_NAME = 'guard-ort'
DYLIB_NAME = 'libonnxruntime.dylib'
# Manifest target is the product platform; Cargo target is the Rust triple.
TARGET = 'darwin-arm64'
CARGO_TARGET = 'aarch64-apple-darwin'
PROTOCOL = 1
SCHEMA = 'model-router/guard-ort/artifact/v1'
RESOURCE_NAME = 'guard-ort-v1.json'
RESOURCE_RELATIVE = 'Contents/Resources/' + RESOURCE_NAME
ATTACHMENT_NAME = 'guard-ort-v1'
PINS_NAME = 'pins.json'
MAX_RESOURCE_BYTES = 16 << 10
MAX_HELPER_BYTES = 64 << 20
MAX_DYLIB_BYTES = 64 << 20
PINS_SOURCE_RELATIVE = 'internal/privacy/pii/guardort/pins_absent.go'

_MACH_MAGIC = b'\xcf\xfa\xed\xfe'
_MH_EXECUTE = 2  # Mach-O executable filetype
_MH_DYLIB = 6    # Mach-O dynamic library filetype


@dataclass(frozen=True)
class Artifacts:
    helper: Path
    dylib: Path
    helper_code_sha256: str
    dylib_code_sha256: str
    helper_size: int
    dylib_size: int


def sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with Path(path).open('rb') as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b''):
            digest.update(chunk)
    return digest.hexdigest()


def _verify_exact(path: Path, size: int, digest: str, code: str):
    if path.is_symlink() or not path.is_file() or path.stat().st_size != size or sha256(path) != digest:
        raise ReleaseError(code)


def _arm64_macho(path: Path, *, executable: bool, filetype: int):
    if path.is_symlink() or not path.is_file():
        raise ReleaseError('guard_ort_artifact_invalid')
    if executable and not os.access(path, os.X_OK):
        raise ReleaseError('guard_ort_artifact_invalid')
    with path.open('rb') as stream:
        header = stream.read(32)
    if len(header) != 32 or header[:4] != _MACH_MAGIC:
        raise ReleaseError('guard_ort_artifact_invalid')
    import struct
    magic, cpu, _, kind, ncmds, sizeofcmds, _, _ = struct.unpack('<8I', header)
    # The helper is MH_EXECUTE and the pinned ORT dylib is MH_DYLIB. A dylib
    # member with the executable filetype is not the accepted runtime.
    if (magic != 0xfeedfacf or cpu != 0x100000c or kind != filetype
            or sizeofcmds > 16 * 1024 * 1024):
        raise ReleaseError('guard_ort_artifact_invalid')
    with path.open('rb') as stream:
        stream.seek(32)
        commands = stream.read(sizeofcmds)
    offset = 0
    macos = False
    for _ in range(ncmds):
        if offset + 8 > len(commands):
            raise ReleaseError('guard_ort_artifact_invalid')
        command, length = struct.unpack_from('<2I', commands, offset)
        if length < 8 or offset + length > len(commands):
            raise ReleaseError('guard_ort_artifact_invalid')
        if command == 0x32 and length >= 24:
            macos = struct.unpack_from('<I', commands, offset + 8)[0] == 1
        elif command == 0x24 and length >= 16:
            macos = True
        offset += length
    if not macos:
        raise ReleaseError('guard_ort_artifact_invalid')


def _is_symlink_member(info: zipfile.ZipInfo) -> bool:
    mode = (info.external_attr >> 16) & 0o170000
    return mode == stat.S_IFLNK


def extract_runtime(archive: Path, out_dir: Path) -> Path:
    """Verify the pinned package and extract exactly one direct member."""
    _verify_exact(archive, ORT_PACKAGE_SIZE, ORT_PACKAGE_SHA256, 'guard_ort_package_mismatch')
    out_dir = Path(out_dir)
    out_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
    destination = out_dir / DYLIB_NAME
    part = out_dir / (DYLIB_NAME + '.part')
    try:
        with zipfile.ZipFile(archive) as bundle:
            members = [item for item in bundle.infolist() if item.filename == ORT_MEMBER]
            if len(members) != 1:
                raise ReleaseError('guard_ort_member_invalid')
            member = members[0]
            if member.is_dir() or _is_symlink_member(member) or member.file_size != ORT_DYLIB_SIZE:
                raise ReleaseError('guard_ort_member_invalid')
            digest = hashlib.sha256()
            written = 0
            with bundle.open(member) as source, part.open('wb') as target:
                for chunk in iter(lambda: source.read(1024 * 1024), b''):
                    written += len(chunk)
                    if written > ORT_DYLIB_SIZE:
                        raise ReleaseError('guard_ort_member_invalid')
                    digest.update(chunk)
                    target.write(chunk)
                target.flush()
                os.fsync(target.fileno())
            if written != ORT_DYLIB_SIZE or digest.hexdigest() != ORT_DYLIB_SHA256:
                raise ReleaseError('guard_ort_member_mismatch')
            part.chmod(0o600)
            os.replace(part, destination)
    finally:
        part.unlink(missing_ok=True)
    _verify_exact(destination, ORT_DYLIB_SIZE, ORT_DYLIB_SHA256, 'guard_ort_member_mismatch')
    _arm64_macho(destination, executable=False, filetype=_MH_DYLIB)
    return destination


def _clean_env(env):
    from .build_macos import _without_updater_secrets
    result = _without_updater_secrets(dict(env))
    for name in list(result):
        if re.search(r'TOKEN|SECRET|PASSWORD|PRIVATE_KEY|CERTIFICATE_P12', name, re.I):
            result.pop(name, None)
    return result


def build_helper(repo: Path, work: Path, *, cargo: Path, rustc: Path, target=CARGO_TARGET):
    crate = Path(repo) / 'native' / 'guard-ort'
    if not (crate / 'Cargo.toml').is_file() or not (crate / 'Cargo.lock').is_file():
        raise ReleaseError('guard_ort_manifest_missing')
    target_dir = Path(work) / 'cargo-target'
    target_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
    env = _clean_env(os.environ)
    env.update(CARGO_TARGET_DIR=str(target_dir), MACOSX_DEPLOYMENT_TARGET='26.0',
               RUSTC=str(rustc), CARGO_TERM_COLOR='never')
    env['PATH'] = str(Path(rustc).parent) + ':' + env.get('PATH', '')
    from .build_macos import _run_logged
    _run_logged([str(cargo), 'build', '--locked', '--release',
                 '--manifest-path', str(crate / 'Cargo.toml'), '--target', target], cwd=repo, env=env)
    built = target_dir / target / 'release' / HELPER_NAME
    if built.is_symlink() or not built.is_file() or built.stat().st_size <= 0 or built.stat().st_size > MAX_HELPER_BYTES:
        raise ReleaseError('guard_ort_helper_missing')
    _arm64_macho(built, executable=True, filetype=_MH_EXECUTE)
    return built


def _codesign(path: Path, *, verify=True):
    process = subprocess.run(['/usr/bin/codesign', '--force', '--sign', '-',
                              '--options', 'runtime', '--timestamp=none', str(path)],
                             capture_output=True, timeout=120, env=_clean_env(os.environ))
    if process.returncode:
        raise ReleaseError('guard_ort_sign_failed')
    if verify:
        process = subprocess.run(['/usr/bin/codesign', '--verify', '--strict', str(path)],
                                 capture_output=True, timeout=120, env=_clean_env(os.environ))
        if process.returncode:
            raise ReleaseError('guard_ort_signature_invalid')


def sign_artifacts(helper: Path, dylib: Path) -> Artifacts:
    helper = Path(helper)
    dylib = Path(dylib)
    _arm64_macho(helper, executable=True, filetype=_MH_EXECUTE)
    _arm64_macho(dylib, executable=False, filetype=_MH_DYLIB)
    _codesign(helper)
    _codesign(dylib)
    from .build_macos import code_sha256
    helper_size = helper.stat().st_size
    dylib_size = dylib.stat().st_size
    if not 0 < helper_size <= MAX_HELPER_BYTES or not 0 < dylib_size <= MAX_DYLIB_BYTES:
        raise ReleaseError('guard_ort_artifact_invalid')
    return Artifacts(
        helper=helper, dylib=dylib,
        helper_code_sha256=code_sha256(helper),
        dylib_code_sha256=code_sha256(dylib),
        helper_size=helper_size, dylib_size=dylib_size,
    )


def prepare(repo: Path, work: Path, *, cargo: Path, rustc: Path,
            download_dir: Optional[Path] = None) -> Artifacts:
    """Build, sign and measure the pinned helper pair in *work*."""
    repo = Path(repo)
    work = Path(work)
    work.mkdir(parents=True, exist_ok=True, mode=0o700)
    download_dir = Path(download_dir) if download_dir is not None else work / 'downloads'
    download_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
    archive = download_dir / ORT_PACKAGE
    if not (archive.is_file() and archive.stat().st_size == ORT_PACKAGE_SIZE
            and sha256(archive) == ORT_PACKAGE_SHA256):
        part = archive.with_name(archive.name + '.part')
        part.unlink(missing_ok=True)
        try:
            subprocess.run(['/usr/bin/curl', '-q', '--fail', '--location', '--silent', '--show-error',
                            '--proto', '=https', '--proto-redir', '=https', '--connect-timeout', '15',
                            '--max-time', '600', '--output', str(part), ORT_URL],
                           env=_clean_env(os.environ), check=True, timeout=660)
            _verify_exact(part, ORT_PACKAGE_SIZE, ORT_PACKAGE_SHA256, 'guard_ort_package_mismatch')
            os.replace(part, archive)
        except subprocess.CalledProcessError:
            raise ReleaseError('guard_ort_download_failed') from None
        finally:
            part.unlink(missing_ok=True)
    dylib = extract_runtime(archive, work / ('onnxruntime-' + ORT_VERSION))
    helper = build_helper(repo, work, cargo=cargo, rustc=rustc, target=CARGO_TARGET)
    artifacts_dir = work / 'artifacts'
    if artifacts_dir.exists():
        shutil.rmtree(artifacts_dir)
    artifacts_dir.mkdir(mode=0o700)
    helper_copy = artifacts_dir / HELPER_NAME
    dylib_copy = artifacts_dir / DYLIB_NAME
    shutil.copy2(helper, helper_copy)
    shutil.copy2(dylib, dylib_copy)
    helper_copy.chmod(0o700)
    dylib_copy.chmod(0o600)
    return sign_artifacts(helper_copy, dylib_copy)


def resource_document(artifacts: Artifacts) -> dict:
    for value in (artifacts.helper_code_sha256, artifacts.dylib_code_sha256):
        if not re.fullmatch('[0-9a-f]{64}', value):
            raise ReleaseError('guard_ort_artifact_invalid')
    if not 0 < artifacts.helper_size <= MAX_HELPER_BYTES or not 0 < artifacts.dylib_size <= MAX_DYLIB_BYTES:
        raise ReleaseError('guard_ort_artifact_invalid')
    return {
        'schema': SCHEMA,
        'target': TARGET,
        'protocol': PROTOCOL,
        'helper': {'name': HELPER_NAME, 'code_sha256': artifacts.helper_code_sha256,
                   'size': artifacts.helper_size},
        'dylib': {'name': DYLIB_NAME, 'code_sha256': artifacts.dylib_code_sha256,
                  'size': artifacts.dylib_size},
    }


def _resource_bytes(artifacts: Artifacts) -> bytes:
    encoded = (json.dumps(resource_document(artifacts), sort_keys=True, separators=(',', ':')) + '\n').encode()
    if not 0 < len(encoded) <= MAX_RESOURCE_BYTES:
        raise ReleaseError('guard_ort_resource_invalid')
    return encoded


def _decode_resource(raw: bytes) -> dict:
    if not 0 < len(raw) <= MAX_RESOURCE_BYTES:
        raise ReleaseError('guard_ort_resource_invalid')
    def pairs(items):
        result = {}
        for key, item in items:
            if key in result:
                raise ReleaseError('guard_ort_resource_invalid')
            result[key] = item
        return result
    try:
        value = json.loads(raw.decode('utf-8'), object_pairs_hook=pairs)
    except (ValueError, UnicodeError):
        raise ReleaseError('guard_ort_resource_invalid') from None
    if not isinstance(value, dict) or set(value) != {'schema', 'target', 'protocol', 'helper', 'dylib'}:
        raise ReleaseError('guard_ort_resource_invalid')
    if value['schema'] != SCHEMA or value['target'] != TARGET or value['protocol'] != PROTOCOL:
        raise ReleaseError('guard_ort_resource_invalid')
    for name, expected in (('helper', HELPER_NAME), ('dylib', DYLIB_NAME)):
        member = value[name]
        if (not isinstance(member, dict) or set(member) != {'name', 'code_sha256', 'size'}
                or member['name'] != expected
                or not isinstance(member['code_sha256'], str)
                or re.fullmatch('[0-9a-f]{64}', member['code_sha256']) is None
                or type(member['size']) is not int or member['size'] <= 0):
            raise ReleaseError('guard_ort_resource_invalid')
    return value


def write_app_resource(app: Path, artifacts: Artifacts) -> Path:
    resources = Path(app) / 'Contents' / 'Resources'
    if not resources.is_dir():
        raise ReleaseError('guard_ort_app_invalid')
    destination = resources / RESOURCE_NAME
    if destination.is_symlink():
        raise ReleaseError('guard_ort_app_invalid')
    part = resources / ('.' + RESOURCE_NAME + '.part')
    part.write_bytes(_resource_bytes(artifacts))
    part.chmod(0o644)
    os.replace(part, destination)
    return destination


def read_app_resource(app: Path) -> dict:
    path = Path(app) / RESOURCE_RELATIVE
    if path.is_symlink() or not path.is_file():
        raise ReleaseError('guard_ort_resource_missing')
    if path.stat().st_size > MAX_RESOURCE_BYTES:
        raise ReleaseError('guard_ort_resource_invalid')
    return _decode_resource(path.read_bytes())


def pins_source(artifacts: Artifacts) -> str:
    for value in (artifacts.helper_code_sha256, artifacts.dylib_code_sha256):
        if not re.fullmatch('[0-9a-f]{64}', value):
            raise ReleaseError('guard_ort_artifact_invalid')
    return f'''// Code generated by scripts/release/guard_ort.py; DO NOT EDIT.

package guardort

func embeddedPins() (artifactPins, bool) {{
	return artifactPins{{
		schema:     "{SCHEMA}",
		target:     "{TARGET}",
		protocol:   {PROTOCOL},
		helperName: "{HELPER_NAME}",
		helperCode: "{artifacts.helper_code_sha256}",
		helperMax:  {MAX_HELPER_BYTES},
		dylibName:  "{DYLIB_NAME}",
		dylibCode:  "{artifacts.dylib_code_sha256}",
		dylibMax:   {MAX_DYLIB_BYTES},
	}}, true
}}
'''


def write_overlay(repo: Path, work: Path, artifacts: Artifacts) -> Path:
    """Write the generated pin source and a Go overlay without touching the tree."""
    repo = Path(repo)
    work = Path(work)
    work.mkdir(parents=True, exist_ok=True, mode=0o700)
    source = repo / PINS_SOURCE_RELATIVE
    if not source.is_file():
        raise ReleaseError('guard_ort_package_missing')
    generated = work / 'pins_release.go'
    generated.write_text(pins_source(artifacts))
    generated.chmod(0o600)
    overlay = work / 'pins_overlay.json'
    overlay.write_text(json.dumps({'Replace': {str(source.resolve()): str(generated.resolve())}}))
    overlay.chmod(0o600)
    return overlay


def remove_overlay(work: Path):
    for name in ('pins_release.go', 'pins_overlay.json'):
        Path(work, name).unlink(missing_ok=True)


def install_into_app(app: Path, artifacts: Artifacts):
    """Place the signed pair as fixed direct members of the App's MacOS dir."""
    macos = Path(app) / 'Contents' / 'MacOS'
    if not macos.is_dir():
        raise ReleaseError('guard_ort_app_invalid')
    for name, source, mode in ((HELPER_NAME, artifacts.helper, 0o755),
                               (DYLIB_NAME, artifacts.dylib, 0o644)):
        destination = macos / name
        if destination.exists() or destination.is_symlink():
            raise ReleaseError('guard_ort_app_invalid')
        shutil.copyfile(source, destination)
        destination.chmod(mode)


def _verify_signature(path: Path):
    from . import signing
    try:
        signing.command(['/usr/bin/codesign', '--verify', '--strict', str(path)], timeout=120)
    except ReleaseError:
        raise ReleaseError('guard_ort_signature_invalid') from None


def verify_app(app: Path, *, require=True, verify_signatures=None):
    """Verify the sealed resource and fixed pair as one production arm64 unit."""
    app = Path(app)
    macos = app / 'Contents' / 'MacOS'
    helper = macos / HELPER_NAME
    dylib = macos / DYLIB_NAME
    resource = app / RESOURCE_RELATIVE
    present = [path.exists() or path.is_symlink() for path in (helper, dylib, resource)]
    if not any(present):
        if require:
            raise ReleaseError('guard_ort_app_invalid')
        return
    if not all(present) or helper.is_symlink() or dylib.is_symlink() or resource.is_symlink():
        raise ReleaseError('guard_ort_app_invalid')
    if verify_signatures is None:
        verify_signatures = require
    document = read_app_resource(app)
    _arm64_macho(helper, executable=True, filetype=_MH_EXECUTE)
    _arm64_macho(dylib, executable=False, filetype=_MH_DYLIB)
    for path, member, maximum in ((helper, document['helper'], MAX_HELPER_BYTES),
                                  (dylib, document['dylib'], MAX_DYLIB_BYTES)):
        if path.stat().st_size != member['size'] or not 0 < member['size'] <= maximum:
            raise ReleaseError('guard_ort_artifact_invalid')
        from .build_macos import code_sha256
        if code_sha256(path) != member['code_sha256']:
            raise ReleaseError('guard_ort_artifact_invalid')
    if verify_signatures:
        _verify_signature(helper)
        _verify_signature(dylib)
    return document


def measure_app(app: Path) -> Artifacts:
    """Measure the current sealed pair after a signing pass."""
    app = Path(app)
    helper = app / 'Contents' / 'MacOS' / HELPER_NAME
    dylib = app / 'Contents' / 'MacOS' / DYLIB_NAME
    _arm64_macho(helper, executable=True, filetype=_MH_EXECUTE)
    _arm64_macho(dylib, executable=False, filetype=_MH_DYLIB)
    from .build_macos import code_sha256
    return Artifacts(helper=helper, dylib=dylib,
                     helper_code_sha256=code_sha256(helper),
                     dylib_code_sha256=code_sha256(dylib),
                     helper_size=helper.stat().st_size,
                     dylib_size=dylib.stat().st_size)


def refresh_app_resource(app: Path, artifacts: Artifacts):
    """Rewrite exact final sizes after nested Developer ID signing."""
    document = read_app_resource(app)
    if (document['helper']['code_sha256'] != artifacts.helper_code_sha256
            or document['dylib']['code_sha256'] != artifacts.dylib_code_sha256):
        raise ReleaseError('guard_ort_artifact_invalid')
    write_app_resource(app, artifacts)


def main():
    import argparse
    parser = argparse.ArgumentParser()
    parser.add_argument('--repo', required=True)
    parser.add_argument('--work', required=True)
    parser.add_argument('--cargo', default=shutil.which('cargo') or 'cargo')
    parser.add_argument('--rustc', default=shutil.which('rustc') or 'rustc')
    parser.add_argument('--no-pins', action='store_true')
    args = parser.parse_args()
    repo = Path(args.repo).resolve()
    work = Path(args.work).resolve()
    artifacts = prepare(repo, work, cargo=Path(args.cargo), rustc=Path(args.rustc))
    overlay = None
    if not args.no_pins:
        overlay = write_overlay(repo, work, artifacts)
    print(json.dumps({'helper': str(artifacts.helper), 'dylib': str(artifacts.dylib),
                      'helper_code_sha256': artifacts.helper_code_sha256,
                      'dylib_code_sha256': artifacts.dylib_code_sha256,
                      'helper_size': artifacts.helper_size, 'dylib_size': artifacts.dylib_size,
                      'overlay': str(overlay) if overlay else None}))


if __name__ == '__main__':
    try:
        main()
    except ReleaseError as error:
        print(json.dumps({'status': 'failed', 'code': error.code}))
        raise SystemExit(1)
