"""Tauri updater archive and signature built from the exact finalized App."""
import base64
from collections import deque
import json
import os
from pathlib import Path
import posixpath
import re
import shutil
import stat
import sys
import tarfile
import tempfile
from . import minisign, signing
from .archive import inspect_app
from .build_macos import _unpack, sha256
from .contract import ReleaseError


REPO = Path(__file__).resolve().parents[2]
TAURI_CLI = REPO/'apps/gui/node_modules/@tauri-apps/cli/tauri.js'
# The verifier example is compiled by its own manifest so the release host
# never needs the App's Tauri GUI dependency graph. The example still reuses
# the App's checked-in sources, public-key accessor and crypto versions.
TOOLCHAINS = Path(__file__).with_name('toolchains.json')


def _candidate_root(env=None):
    """Use the separately checked-out candidate, never the dispatch helper.

    The hosted workflow installs Bun/Tauri and the pinned tools under the
    candidate tree, and an older candidate may carry different toolchain and
    updater public-key pins. Local callers without the variable keep using
    this module's own worktree.
    """
    env = os.environ if env is None else env
    reference = env.get('SLUICE_CANDIDATE_ROOT','')
    if not reference:
        return REPO
    root = Path(reference)
    if not root.is_absolute():
        raise ReleaseError('updater_source_mismatch')
    try:
        resolved = root.resolve(strict=True)
    except OSError:
        raise ReleaseError('updater_source_mismatch') from None
    if root.is_symlink() or not resolved.is_dir():
        raise ReleaseError('updater_source_mismatch')
    return resolved
ROOT = 'Sluice.app'
SIGNATURE_LIMIT = 1024*1024
KEY_LIMIT = 16384
SOURCE_LIMIT = 1024*1024
SEARCH_DEPTH = 16
SEARCH_ENTRIES = 200000
EXPLICIT_UPDATER = 'MODELROUTER_RELEASE_UPDATER'
PRIVATE_ENVIRONMENT = re.compile(r'TOKEN|SECRET|PASSWORD|PRIVATE_KEY|CERTIFICATE_P12', re.I)
VERIFIER_CODES = {'updater_pin_unconfigured','updater_pin_invalid',
                  'updater_verification_failed','updater_verifier_usage'}
# Everything the verifier compiles or trusts must be the exact checked-in bytes
# at the release commit, even when the helper worktree has moved ahead.
VERIFIER_SOURCES = ('scripts/release/Cargo.toml','scripts/release/Cargo.lock',
                    'apps/gui/src-tauri/examples/verify_updater.rs',
                    'apps/gui/src-tauri/src/error.rs',
                    'apps/gui/src-tauri/src/update/signature.rs',
                    'apps/gui/src-tauri/src/update/trusted_key.rs',
                    'apps/gui/src-tauri/resources/updater-public-key.txt')
PUBLIC_KEY_SOURCE = VERIFIER_SOURCES[-1]
# The isolated cargo home contains only this config plus a link to the host's
# offline registry. Ambient or worktree cargo configuration never applies.
VERIFIER_CONFIG = '[net]\noffline = true\n'


def _filename(identity):
    return f'Sluice-{identity.version}-macos-arm64.app.tar.gz'


def configured(env=None) -> bool:
    """Only an explicit request selects updater assets.

    A signing key alone never enables the v2 path, so an operator cannot
    silently downgrade a requested updater release to v1 by omitting the flag.
    Likewise an explicit `0` plus a key is a contradiction, not a downgrade.
    """
    env = os.environ if env is None else env
    request = env.get(EXPLICIT_UPDATER, '')
    if request not in ('','0','1'):
        raise ReleaseError('updater_request_invalid')
    requested = request == '1'
    keyed = bool(env.get('TAURI_SIGNING_PRIVATE_KEY')
                 or env.get('TAURI_SIGNING_PRIVATE_KEY_PATH'))
    if keyed and not requested:
        raise ReleaseError('updater_request_required')
    return requested


def _key_value(env):
    """Return the literal private key without ever putting it on argv.

    A path is opened once, with no symlink following, and replaced by its
    contents for the signer's environment so a swap cannot change what is
    signed after validation.
    """
    value = env.get('TAURI_SIGNING_PRIVATE_KEY','')
    reference = env.get('TAURI_SIGNING_PRIVATE_KEY_PATH','')
    if value and reference:
        raise ReleaseError('updater_signing_key_ambiguous')
    if value:
        if len(value) > KEY_LIMIT or any(c in value for c in '\r\n\0'):
            raise ReleaseError('updater_signing_key_invalid')
        return value
    if not reference:
        raise ReleaseError('updater_signing_key_missing')
    try:
        descriptor = os.open(reference, os.O_RDONLY|os.O_NOFOLLOW|os.O_CLOEXEC)
    except OSError:
        raise ReleaseError('updater_signing_key_unreadable') from None
    try:
        with os.fdopen(descriptor, 'rb') as stream:
            info = os.fstat(stream.fileno())
            if (not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077
                    or info.st_uid != os.geteuid()):
                raise ReleaseError('updater_signing_key_not_private')
            raw = stream.read(KEY_LIMIT+1)
    except OSError:
        raise ReleaseError('updater_signing_key_unreadable') from None
    if len(raw) > KEY_LIMIT:
        raise ReleaseError('updater_signing_key_invalid')
    try:
        value = raw.decode('utf-8').strip()
    except UnicodeError:
        raise ReleaseError('updater_signing_key_invalid') from None
    if not value or any(c in value for c in '\r\n\0'):
        raise ReleaseError('updater_signing_key_invalid')
    return value


def _require_key(env=None):
    """Accept a key string or a private key file; neither ever reaches argv."""
    _key_value(os.environ if env is None else env)


def _spec(name, env=None):
    root = _candidate_root(env)
    toolchains = TOOLCHAINS if root==REPO else root/'scripts/release/toolchains.json'
    try:
        entry = json.loads(toolchains.read_text())[name]
        version = entry['version']
        expected = json.dumps(entry,sort_keys=True)
    except (OSError,ValueError,KeyError,TypeError):
        raise ReleaseError('updater_toolchain_invalid') from None
    if not isinstance(version,str) or not version:
        raise ReleaseError('updater_toolchain_invalid')
    return version,expected


def _discover(root: Path, name: str):
    """Yield pinned installs shallowest first without following links."""
    queue=deque([(root,0)])
    seen=0
    while queue:
        current,level=queue.popleft()
        try:
            entries=list(os.scandir(current))
        except OSError:
            continue
        for entry in entries:
            seen+=1
            if seen>SEARCH_ENTRIES:
                raise ReleaseError('updater_toolchain_missing')
            try:
                if not entry.is_dir(follow_symlinks=False):continue
            except OSError:
                continue
            path=Path(entry.path)
            if entry.name==name:
                yield path
            elif level<SEARCH_DEPTH:
                queue.append((path,level+1))


def _installs(env, name):
    version,expected=_spec(name,env)
    install_name=name+'-'+version
    explicit=env.get('RELEASE_TOOLS_DIR','')
    if explicit:
        return version,expected,[Path(explicit)/install_name],True
    derived=env.get('CI_DERIVED_DATA_PATH','')
    if not derived:
        raise ReleaseError('updater_toolchain_missing')
    return version,expected,_discover(Path(derived),install_name),False


def _tool(env, name, relative, matches):
    """Resolve one pinned executable and prove its version without PATH lookup."""
    version,expected,installs,explicit=_installs(env,name)
    for install in installs:
        try:
            ready=(install/'.ready').read_text()
        except OSError:
            if explicit:raise ReleaseError('updater_toolchain_missing') from None
            continue
        if ready!=expected:
            if explicit:raise ReleaseError('updater_toolchain_mismatch')
            continue
        binary=install/relative
        try:
            info=os.lstat(binary)
        except OSError:
            if explicit:raise ReleaseError('updater_toolchain_missing') from None
            continue
        if not stat.S_ISREG(info.st_mode) or not os.access(binary,os.X_OK):
            if explicit:raise ReleaseError('updater_toolchain_invalid')
            continue
        try:
            # Only ask the pinned runtime for its version; it must not inherit
            # release credentials.
            observed=signing.command([binary,'--version'],timeout=30,
                                     env={'PATH':str(binary.parent)+':/usr/bin:/bin:/usr/sbin:/sbin'}).stdout.decode('utf-8').strip()
        except (UnicodeError,ReleaseError):
            if explicit:raise ReleaseError('updater_toolchain_invalid')
            continue
        if not matches(version,observed):
            if explicit:raise ReleaseError('updater_toolchain_mismatch')
            continue
        return version,binary
    raise ReleaseError('updater_toolchain_missing')


def _node(env=None):
    """Resolve the pinned Node used for the signer CLI's shebang script."""
    env = os.environ if env is None else env
    version,node=_tool(env,'node','bin/node',lambda version,observed:observed=='v'+version)
    return node


def _cargo(env=None):
    """Resolve the pinned Cargo/Rust used by the checked-in verifier example."""
    env = os.environ if env is None else env
    version,cargo=_tool(env,'rust','bin/cargo',lambda version,observed:version in observed.split())
    cargo=cargo.absolute()
    rustc=cargo.with_name('rustc')
    try:
        info=os.lstat(rustc)
    except OSError:
        raise ReleaseError('updater_toolchain_missing') from None
    if not stat.S_ISREG(info.st_mode) or not os.access(rustc,os.X_OK):
        raise ReleaseError('updater_toolchain_invalid')
    return cargo,rustc


def _signer(env=None):
    """The CLI is a Node script; run the pinned Node on the installed entry."""
    env = os.environ if env is None else env
    root = _candidate_root(env)
    cli = TAURI_CLI if root==REPO else root/'apps/gui/node_modules/@tauri-apps/cli/tauri.js'
    try:
        info=os.lstat(cli)
    except OSError:
        raise ReleaseError('updater_signer_missing') from None
    if not stat.S_ISREG(info.st_mode) or not os.access(cli,os.R_OK):
        raise ReleaseError('updater_signer_missing')
    return _node(env),cli


def require_ready(env=None):
    """Fail before package work when an explicit updater request is unusable."""
    env = os.environ if env is None else env
    if not configured(env):
        raise ReleaseError('updater_request_missing')
    _require_key(env)
    _signer(env)
    cargo,rustc=_cargo(env)
    _run_verifier(['--self-check'],env,cargo,rustc)


def _signer_environment(env, key):
    """The signer sees its own key only, never other release credentials."""
    child={'PATH':'/usr/bin:/bin:/usr/sbin:/sbin','TAURI_SIGNING_PRIVATE_KEY':key}
    password=env.get('TAURI_SIGNING_PRIVATE_KEY_PASSWORD','')
    if password:child['TAURI_SIGNING_PRIVATE_KEY_PASSWORD']=password
    return child


def _sanitized_environment(env):
    """Children that are not the signer never inherit release credentials."""
    return {name:value for name,value in env.items()
            if not PRIVATE_ENVIRONMENT.search(name)}


def _source_name(name):
    """Only a normalized, relative checked-in path may enter the private tree."""
    if (not isinstance(name,str) or not name or name.startswith('/')
            or '\\' in name or '\0' in name
            or posixpath.normpath(name)!=name
            or any(part in ('','.','..') for part in name.split('/'))):
        raise ReleaseError('updater_source_mismatch')
    return name


def _git(env, args):
    """Read one bounded Git response without host config or release secrets."""
    child=_sanitized_environment(env)
    child.update(GIT_CONFIG_NOSYSTEM='1',GIT_CONFIG_GLOBAL=os.devnull,
                 GIT_NO_REPLACE_OBJECTS='1',GIT_TERMINAL_PROMPT='0')
    try:
        response=signing.command(['git','-C',str(_candidate_root(env)),*args],timeout=60,
                                 max_output=SOURCE_LIMIT,env=child)
    except ReleaseError:
        raise ReleaseError('updater_source_mismatch') from None
    return response.stdout


def _source_entries(commit, env):
    """Describe every required verifier input at the exact candidate commit."""
    if not isinstance(commit,str) or re.fullmatch('[0-9a-f]{40}',commit) is None:
        raise ReleaseError('updater_source_mismatch')
    entries={}
    for record in _git(env,['ls-tree','-z',commit,'--',*VERIFIER_SOURCES]).split(b'\0'):
        if not record:continue
        header,separator,path=record.partition(b'\t')
        fields=header.split(b' ')
        if not separator or len(fields)!=3:raise ReleaseError('updater_source_mismatch')
        mode,kind,object_id=fields
        try:name=path.decode('utf-8');object_id=object_id.decode('ascii')
        except UnicodeError:raise ReleaseError('updater_source_mismatch') from None
        if name in entries:raise ReleaseError('updater_source_mismatch')
        entries[_source_name(name)]=(mode,kind,object_id)
    if set(entries)!=set(VERIFIER_SOURCES):raise ReleaseError('updater_source_mismatch')
    for mode,kind,object_id in entries.values():
        # A symlink, submodule or tree would compile something other than the
        # checked-in regular file; only a plain blob is acceptable.
        if (mode!=b'100644' or kind!=b'blob'
                or re.fullmatch('[0-9a-f]{40}|[0-9a-f]{64}',object_id) is None):
            raise ReleaseError('updater_source_mismatch')
    return entries


def _worktree_sources(env):
    """Read the packaging worktree's same fixed inputs without following links."""
    sources={}
    root=_candidate_root(env)
    for name in VERIFIER_SOURCES:
        _source_name(name)
        current=root;parts=name.split('/')
        try:
            for index,part in enumerate(parts):
                current=current/part
                info=os.lstat(current)
                if not (stat.S_ISREG(info.st_mode) if index==len(parts)-1
                        else stat.S_ISDIR(info.st_mode)):
                    raise ReleaseError('updater_source_mismatch')
            with os.fdopen(os.open(current,os.O_RDONLY|os.O_NOFOLLOW|os.O_CLOEXEC),'rb') as stream:
                info=os.fstat(stream.fileno())
                if not stat.S_ISREG(info.st_mode) or info.st_size>SOURCE_LIMIT:
                    raise ReleaseError('updater_source_mismatch')
                raw=stream.read(SOURCE_LIMIT+1)
        except ReleaseError:
            raise
        except OSError:
            raise ReleaseError('updater_source_mismatch') from None
        if len(raw)>SOURCE_LIMIT:raise ReleaseError('updater_source_mismatch')
        sources[name]=raw
    return sources


def _write_source(tree, name, data):
    target=tree/name
    try:
        target.parent.mkdir(parents=True,exist_ok=True,mode=0o700)
        descriptor=os.open(target,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW|os.O_CLOEXEC,0o600)
        with os.fdopen(descriptor,'wb') as stream:stream.write(data)
    except OSError:
        raise ReleaseError('updater_verifier_io_failed') from None


def _materialize(tree, env, commit):
    """Write the verifier's exact inputs under a fresh private tree."""
    tree.mkdir(mode=0o700)
    if commit is None:
        sources=_worktree_sources(env)
    else:
        entries=_source_entries(commit,env);sources={}
        for name in VERIFIER_SOURCES:
            raw=_git(env,['cat-file','blob',entries[name][2]])
            if len(raw)>SOURCE_LIMIT:raise ReleaseError('updater_source_mismatch')
            sources[name]=raw
    for name in VERIFIER_SOURCES:_write_source(tree,name,sources[name])


def _cargo_home(root, env):
    """Reuse the host's offline registry while ignoring its cargo config."""
    home=root/'cargo-home';home.mkdir(mode=0o700)
    source=env.get('CARGO_HOME','')
    base=(Path(source) if source and os.path.isabs(source)
          else Path(env.get('HOME',str(Path.home())))/'.cargo')
    try:
        # A link shares the host cache without copying, refreshing or cleaning
        # it; --offline uses only packages that are already present.
        if (base/'registry').is_dir():
            os.symlink(base/'registry',home/'registry',target_is_directory=True)
        (home/'config.toml').write_text(VERIFIER_CONFIG)
    except OSError:
        raise ReleaseError('updater_verifier_io_failed') from None
    return home


def _cargo_build_cwd():
    # Cargo searches the cwd and its ancestors, not the absolute manifest path.
    # From the trusted OS root, refusing any /.cargo entry also rules out linked
    # or writable directories containing either config spelling.
    if sys.platform not in ('darwin','linux'):
        raise ReleaseError('updater_verifier_cwd_unsafe')
    try:
        info=os.lstat('/')
        if not stat.S_ISDIR(info.st_mode) or info.st_uid!=0 or info.st_mode&0o022:
            raise ReleaseError('updater_verifier_cwd_unsafe')
        try:
            os.lstat('/.cargo')
        except FileNotFoundError:
            return '/'
    except OSError:
        raise ReleaseError('updater_verifier_cwd_unsafe') from None
    raise ReleaseError('updater_verifier_cwd_unsafe')


def _verifier_environment(cargo, rustc, home, target):
    """A fixed build environment: no ambient Cargo/Rust switches or secrets."""
    return {'PATH':str(cargo.parent)+':/usr/bin:/bin:/usr/sbin:/sbin',
            'RUSTC':str(rustc),'CARGO_HOME':str(home),
            'CARGO_TARGET_DIR':str(target),'CARGO_NET_OFFLINE':'true',
            'RUSTFLAGS':'','LC_ALL':'C'}


def _verifier_run_environment():
    """The built verifier needs no host environment at all."""
    return {'PATH':'/usr/bin:/bin:/usr/sbin:/sbin','LC_ALL':'C'}


def _verifier_error(stderr: bytes) -> str:
    try:
        text=stderr.decode('utf-8')
    except UnicodeError:
        return 'updater_verification_failed'
    for line in text.splitlines():
        prefix='verify_updater_error='
        if line.startswith(prefix):
            code=line[len(prefix):]
            if code in VERIFIER_CODES:return code
    return 'updater_verification_failed'


def _run_verifier(args, env, cargo, rustc, commit=None):
    """Build the exact source tree in isolation, then run that built verifier.

    Promotion reads every input from the candidate commit itself, so an
    untracked, symlinked or absent helper-worktree file can never be compiled
    in place of the checked-in verifier. Packaging passes no commit and reads
    the verified candidate worktree that is producing the package, still
    copied out of it.
    """
    try:
        root=Path(tempfile.mkdtemp(prefix='updater-verifier-')).resolve()
    except OSError:
        raise ReleaseError('updater_verifier_io_failed') from None
    failure=None
    try:
        try:
            root.chmod(0o700)
            tree=root/'tree'
            _materialize(tree,env,commit)
            manifest=tree/'scripts/release/Cargo.toml'
            target=root/'target'
            child=_verifier_environment(cargo,rustc,_cargo_home(root,env),target)
            try:
                signing.command([cargo,'build','--locked','--offline','--quiet',
                                  '--manifest-path',str(manifest),'--example','verify_updater'],
                                 timeout=900,max_output=1024*1024,env=child,
                                 cwd=_cargo_build_cwd())
            except signing.CommandFailed as error:
                raise ReleaseError(_verifier_error(error.stderr)) from None
            binary=target/'debug/examples/verify_updater'
            try:info=os.lstat(binary)
            except OSError:raise ReleaseError('updater_verification_failed') from None
            if not stat.S_ISREG(info.st_mode) or not os.access(binary,os.X_OK):
                raise ReleaseError('updater_verification_failed')
            try:
                response=signing.command([binary,*args],timeout=300,max_output=1024*1024,
                                         env=_verifier_run_environment())
            except signing.CommandFailed as error:
                raise ReleaseError(_verifier_error(error.stderr)) from None
            if b'verify_updater_ok' not in response.stdout:
                raise ReleaseError('updater_verification_failed')
        except ReleaseError:
            raise
        except OSError:
            raise ReleaseError('updater_verifier_io_failed') from None
    except BaseException as error:
        failure=error
        raise
    finally:
        try:
            shutil.rmtree(root)
        except OSError:
            if failure is None:
                raise ReleaseError('updater_verifier_io_failed') from None


def _add(bundle: tarfile.TarFile, path: Path, name: str):
    # lstat, not the tar default, decides whether this is representable.
    info = os.lstat(path)
    if not (stat.S_ISREG(info.st_mode) or stat.S_ISDIR(info.st_mode) or stat.S_ISLNK(info.st_mode)):
        raise ReleaseError('updater_archive_invalid')
    bundle.add(str(path), arcname=name, recursive=False)


def _write_archive(app: Path, destination: Path):
    """One PAX tar root, byte-for-byte bundle members, no dereferenced links."""
    try:
        entries = sorted(app.rglob('*'), key=lambda path: path.relative_to(app).as_posix())
    except OSError:
        raise ReleaseError('updater_archive_invalid') from None
    try:
        with tarfile.open(destination, 'w:gz', format=tarfile.PAX_FORMAT, dereference=False) as bundle:
            _add(bundle, app, ROOT)
            for path in entries:
                _add(bundle, path, ROOT+'/'+path.relative_to(app).as_posix())
    except ReleaseError:
        raise
    except (OSError, tarfile.TarError):
        raise ReleaseError('updater_archive_invalid') from None


def _tree(root: Path) -> dict:
    """Describe exact bundle data, modes and link targets without following links."""
    result = {}
    def visit(path: Path, name: str):
        info = os.lstat(path)
        mode = stat.S_IMODE(info.st_mode)
        if stat.S_ISDIR(info.st_mode):
            result[name] = ('dir', mode)
            for entry in sorted(os.scandir(path), key=lambda item: item.name):
                visit(Path(entry.path), name+'/'+entry.name)
        elif stat.S_ISREG(info.st_mode):
            result[name] = ('file', mode, info.st_size, sha256(path))
        elif stat.S_ISLNK(info.st_mode):
            result[name] = ('link', os.readlink(path))
        else:
            raise ReleaseError('updater_archive_mismatch')
    try:
        visit(root, ROOT)
    except ReleaseError:
        raise
    except OSError:
        raise ReleaseError('updater_archive_invalid') from None
    return result


def _verify(app: Path, env):
    child=_sanitized_environment(env)
    signing.command(['/usr/bin/codesign','--verify','--deep','--strict',app], timeout=60, env=child)
    signing.command(['xcrun','stapler','validate',app], timeout=60, env=child)
    signing.command(['/usr/sbin/spctl','--assess','--type','execute',app], timeout=60, env=child)


def _decode(value: bytes):
    return base64.b64decode(value, validate=True)


def _check_signature(path: Path, filename: str, version: str):
    """Validate the Tauri/minisign container and its trusted target binding."""
    try:
        descriptor = os.open(path, os.O_RDONLY|os.O_NOFOLLOW|os.O_CLOEXEC)
    except FileNotFoundError:
        raise ReleaseError('updater_signature_missing') from None
    except OSError:
        raise ReleaseError('updater_signature_invalid') from None
    try:
        with os.fdopen(descriptor, 'rb') as stream:
            info = os.fstat(stream.fileno())
            if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= SIGNATURE_LIMIT:
                raise ReleaseError('updater_signature_invalid')
            raw = stream.read(SIGNATURE_LIMIT+1)
    except OSError:
        raise ReleaseError('updater_signature_invalid') from None
    if len(raw) != info.st_size:
        raise ReleaseError('updater_signature_invalid')
    _check_signature_bytes(raw, filename, version)


def _check_signature_bytes(raw: bytes, filename: str, version: str):
    try:
        armored = _decode(raw.strip()).decode('utf-8')
        lines = armored.splitlines()
    except (UnicodeError, ValueError):
        raise ReleaseError('updater_signature_invalid') from None
    if len(lines) != 4 or not lines[0].startswith('untrusted comment: '):
        raise ReleaseError('updater_signature_invalid')
    try:
        signature, global_signature = _decode(lines[1].encode('ascii')), _decode(lines[3].encode('ascii'))
    except (UnicodeError, ValueError):
        raise ReleaseError('updater_signature_invalid') from None
    if len(signature) != 74 or signature[:2] not in (b'Ed', b'ED') or len(global_signature) != 64:
        raise ReleaseError('updater_signature_invalid')
    prefix = 'trusted comment: '
    if not lines[2].startswith(prefix):
        raise ReleaseError('updater_signature_invalid')
    fields = lines[2][len(prefix):].split('\t')
    if (len(fields) != 3 or re.fullmatch('timestamp:[0-9]{1,20}', fields[0]) is None
            or fields[1] != 'file:'+filename or fields[2] != 'version:'+version):
        raise ReleaseError('updater_signature_invalid')


def _publish(staged: Path, final: Path):
    """Atomically place owned bytes only where no file or link exists."""
    if os.path.lexists(final):
        raise ReleaseError('updater_output_exists')
    try:
        os.link(staged, final)
    except FileExistsError:
        raise ReleaseError('updater_output_exists') from None
    except OSError:
        raise ReleaseError('updater_publication_failed') from None
    try:
        staged.unlink()
    except OSError:
        # The hard link already published the bytes; stage cleanup removes this name.
        pass


def _report_cleanup(error):
    code=getattr(error,'code','cleanup_failed')
    print(json.dumps({'status':'failed','cleanup_code':code}),file=sys.stderr,flush=True)


def verify_staged(archive: Path, signature: Path, identity, env=None):
    """Prove the exact final staged bytes still bind the embedded native pin.

    Verification is independent of the packaging trigger and the user's action
    signing key: the packaging host supplies only the pinned toolchain and the
    checked-in public pin. A host without those fails closed. Promotion runs
    on Linux without that toolchain and uses `verify_promoted` instead.
    """
    env = os.environ if env is None else env
    cargo,rustc=_cargo(env)
    _run_verifier([os.path.abspath(archive),os.path.abspath(signature),
                   identity.version,_filename(identity)],env,cargo,rustc,
                  commit=identity.commit)


def _read_private(path, limit):
    """Read one regular file without following a link, refusing oversize."""
    try:
        with os.fdopen(os.open(path,os.O_RDONLY|os.O_NOFOLLOW|os.O_CLOEXEC),'rb') as stream:
            info=os.fstat(stream.fileno())
            if not stat.S_ISREG(info.st_mode) or not 0<info.st_size<=limit:
                raise ReleaseError('updater_verification_failed')
            raw=stream.read(limit+1)
    except OSError:
        raise ReleaseError('updater_verification_failed') from None
    if len(raw)!=info.st_size:raise ReleaseError('updater_verification_failed')
    return raw


def verify_promoted(archive: Path, signature: Path, identity, env=None):
    """Re-prove the downloaded updater bytes on the promotion host.

    The release runner is Linux and has no pinned macOS toolchain, so this
    needs only the standard library: the public pin is read from the
    candidate commit itself, the trusted comment must name exactly this
    archive and version, and `minisign.verify_prehashed` checks both
    signatures over the exact bytes. Packaging already ran the App's native
    verifier on the same digest-bound bytes before upload.
    """
    env = os.environ if env is None else env
    entries=_source_entries(identity.commit,env)
    key=_git(env,['cat-file','blob',entries[PUBLIC_KEY_SOURCE][2]])
    if not key.strip():raise ReleaseError('updater_pin_unconfigured')
    raw=_read_private(signature,minisign.SIGNATURE_LIMIT)
    try:
        _check_signature_bytes(raw,_filename(identity),identity.version)
    except ReleaseError:
        raise ReleaseError('updater_verification_failed') from None
    try:
        with os.fdopen(os.open(archive,os.O_RDONLY|os.O_NOFOLLOW|os.O_CLOEXEC),'rb') as stream:
            if not stat.S_ISREG(os.fstat(stream.fileno()).st_mode):
                raise ReleaseError('updater_verification_failed')
            minisign.verify_prehashed(key,raw,stream)
    except OSError:
        raise ReleaseError('updater_verification_failed') from None


def _rollback(owned):
    failed=False
    for path in owned:
        try:
            path.unlink(missing_ok=True)
        except OSError:
            failed=True
    if failed:
        _report_cleanup(ReleaseError('updater_publication_cleanup_failed'))


def make_updater_artifacts(final_app: Path, identity, out: Path, *, env=None, same_as=None) -> dict:
    """Archive, verify and sign final_app; same_as is the packaged (DMG) copy."""
    try:
        return _make_updater_artifacts(final_app, identity, out, env=env, same_as=same_as)
    except OSError:
        # A local host failure must stay a bounded release code, not a traceback.
        raise ReleaseError('updater_staging_io_failed') from None


def _make_updater_artifacts(final_app: Path, identity, out: Path, *, env=None, same_as=None) -> dict:
    out = Path(out)
    env = os.environ if env is None else env
    if not configured(env):
        raise ReleaseError('updater_request_missing')
    filename = _filename(identity)
    signature_filename = filename+'.sig'
    final, final_signature = out/filename, out/signature_filename
    if os.path.lexists(final) or os.path.lexists(final_signature):
        raise ReleaseError('updater_output_exists')
    key = _key_value(env)
    node, cli = _signer(env)
    cargo, rustc = _cargo(env)
    app = Path(inspect_app(Path(final_app), identity)['app_path'])
    packaged = Path(inspect_app(Path(same_as), identity)['app_path']) if same_as is not None else None
    if out.resolve().is_relative_to(app):
        # Staging inside the bundle would add its own bytes to the archive.
        raise ReleaseError('updater_output_inside_app')
    exact = _tree(app)
    if packaged is not None and _tree(packaged) != exact:
        raise ReleaseError('updater_archive_mismatch')
    out.mkdir(parents=True, exist_ok=True, mode=0o700)
    stage = Path(tempfile.mkdtemp(prefix='updater-stage-', dir=out)).resolve()
    owned = []
    failure = None
    try:
        stage.chmod(0o700)
        archive = stage/filename
        _write_archive(app, archive)
        unpacked = stage/'unpacked'
        try:
            _unpack(archive, unpacked)
        except ReleaseError as error:
            if error.code in ('toolchain_path_escape','toolchain_special_file'):
                raise ReleaseError('updater_archive_invalid') from None
            raise
        extracted = unpacked/ROOT
        if not extracted.is_dir() or _tree(extracted) != exact:
            raise ReleaseError('updater_archive_mismatch')
        for candidate in (app, extracted):
            _verify(candidate, env)
        digest = sha256(archive)
        signing.command([node,cli,'signer','sign','--app-version',identity.version,archive],
                        timeout=60,env=_signer_environment(env,key),cwd=str(stage))
        signature = Path(str(archive)+'.sig')
        _check_signature(signature, filename, identity.version)
        _run_verifier([str(archive),str(signature),identity.version,filename],env,cargo,rustc)
        if sha256(archive) != digest:
            raise ReleaseError('updater_archive_invalid')
        # Only now, after the exact staged bytes passed both the shape check and
        # the pinned-key verifier, are either bytes made visible in `out`.
        _publish(archive, final); owned.append(final)
        _publish(signature, final_signature); owned.append(final_signature)
        result = {'filename': filename, 'sha256': sha256(final), 'size': final.stat().st_size,
                  'signature_filename': signature_filename, 'signature_sha256': sha256(final_signature)}
    except BaseException as error:
        failure = error
        _rollback(owned)
        raise
    finally:
        try:
            shutil.rmtree(stage)
        except OSError:
            if failure is None:
                _rollback(owned)
                raise ReleaseError('updater_stage_cleanup_failed') from None
            _report_cleanup(ReleaseError('updater_stage_cleanup_failed'))
    return result
