"""Signed-App runtime resource; final signed-file identity remains Stage's owner."""
import hashlib
import json
from pathlib import Path
import re
import shlex
import struct
import tempfile
from .contract import ReleaseError, parse_identity


RESOURCE = 'Contents/Resources/core-runtime-contract.json'
DESCRIPTION_RESOURCE = 'Contents/Resources/core-runtime-description.json'
PAIR_RESOURCE = 'Contents/Resources/core-runtime-pair-evidence.json'
PAIR_FILES = ('config.toml', 'state/router.json', 'state/data-token', 'state/control-token',
              'state/session-hmac-key', 'state/privacy.json', 'state/privacy.key',
              'state/accounts.json', 'state/credential-key')
# Absent optional files are measured as null. Presence-only files publish only
# 'present' after private A/B/A and freeze byte comparison, never a digest.
PAIR_OPTIONAL_FILES = frozenset({'state/accounts.json', 'state/credential-key'})
PAIR_PRESENCE_ONLY_FILES = frozenset({'state/credential-key'})
# Pair evidence written before credential-key existed used exactly this v1 set.
PAIR_V1_FILES = frozenset({'config.toml', 'state/router.json', 'state/data-token',
                           'state/control-token', 'state/session-hmac-key',
                           'state/privacy.json', 'state/privacy.key', 'state/accounts.json'})
LIMIT = 1024 * 1024
DESCRIPTION = {'build_mode', 'build', 'os', 'arch', 'min_system',
               'manager_ipc', 'capabilities', 'control_contract', 'formats'}
CONTRACT = {'schema_version', 'version', 'commit', 'code_sha256', 'os', 'arch',
            'min_system', 'manager_ipc', 'capabilities', 'control_contract', 'formats', 'pairing'}


def _invalid():
    raise ReleaseError('runtime_contract_invalid')


def _object(value, fields):
    if not isinstance(value, dict) or set(value) != fields:
        _invalid()
    return value


def _decode(raw):
    def pairs(items):
        result = {}
        for key, value in items:
            if key in result:
                _invalid()
            result[key] = value
        return result
    try:
        if not 0 < len(raw) <= LIMIT:
            _invalid()
        return json.loads(raw.decode('utf-8'), object_pairs_hook=pairs,
                          parse_constant=lambda _: _invalid())
    except (ValueError, UnicodeError):
        _invalid()


def _member(app, name):
    root = Path(app).resolve(strict=True)
    path = root/name
    if not path.resolve(strict=True).is_relative_to(root) or not path.is_file():
        raise ReleaseError('runtime_bundle_path_invalid')
    return path


def _core_name(app):
    """Return the one Core executable name; an App never carries two names.

    `sluice` is the current official name. A previous ModelRouter or
    LocalLLMRouter App remains readable when inspected directly, but the release
    archive/app identity checks above this function accept only the current
    Sluice package.
    """
    root = Path(app).resolve(strict=True)
    present = [name for name in ('sluice', 'model-router', 'router')
               if (root/'Contents/MacOS'/name).exists()]
    if len(present) != 1:
        raise ReleaseError('runtime_bundle_path_invalid')
    _member(app, 'Contents/MacOS/'+present[0])
    return present[0]


def _read(app, name):
    path = _member(app, name)
    if path.stat().st_size > LIMIT:
        _invalid()
    return _decode(path.read_bytes())


def _hex(value, size):
    return isinstance(value, str) and re.fullmatch('[0-9a-f]{'+str(size)+'}', value) is not None


def _validate(contract):
    _object(contract, CONTRACT)
    parse_identity(contract['version'], contract['commit'])
    if (type(contract['schema_version']) is not int or contract['schema_version'] != 1
            or not _hex(contract['code_sha256'], 64)
            or (contract['os'], contract['arch'], contract['min_system']) != ('darwin', 'arm64', '26.0')):
        _invalid()
    ipc = _object(contract['manager_ipc'], {'major', 'minor'})
    if (type(ipc['major']) is not int or ipc['major'] != 1
            or type(ipc['minor']) is not int or not 0 <= ipc['minor'] < 2**32):
        _invalid()
    caps = contract['capabilities']
    if (not isinstance(caps, list) or not caps
            or any(not isinstance(c, str) or re.fullmatch('[a-z0-9_]{1,64}', c) is None for c in caps)):
        _invalid()
    control = _object(contract['control_contract'], {'snapshot', 'configuration'})
    if control != {'snapshot': 'snapshot-v3-configured-v1', 'configuration': 'configuration-v3-v1'}:
        _invalid()
    formats = _object(contract['formats'], {'config_toml', 'router_json', 'credentials',
                                           'session_binding', 'migration_ledger_sha256'})
    if (not _hex(formats['migration_ledger_sha256'], 64)
            or any(not isinstance(formats[k], str) or re.fullmatch('[a-z0-9._+-]{1,128}', formats[k]) is None
                   for k in formats if k != 'migration_ledger_sha256')):
        _invalid()
    pair = _object(contract['pairing'], {'source_build_id', 'evidence'})
    if pair != {'source_build_id': '', 'evidence': ''}:
        if (not isinstance(pair['source_build_id'], str)
                or re.fullmatch('[0-9a-f]{40}-[0-9a-f]{64}', pair['source_build_id']) is None
                or not isinstance(pair['evidence'], str)
                or re.fullmatch('sha256:[0-9a-f]{64}', pair['evidence']) is None):
            raise ReleaseError('runtime_pairing_unverified')
    return contract


def _pair_encoded(value):
    return (json.dumps(value, sort_keys=True, separators=(',', ':'), allow_nan=False)+'\n').encode()


def _pair_build(build):
    _object(build, {'version', 'commit', 'code_sha256', 'binary_sha256', 'build_id'})
    parse_identity(build['version'], build['commit'])
    if (not _hex(build['code_sha256'], 64) or not _hex(build['binary_sha256'], 64)
            or build['build_id'] != build['commit']+'-'+build['binary_sha256']):
        _invalid()


def _pair_manifest(manifest):
    _object(manifest, (CONTRACT-{'version', 'commit', 'code_sha256'}) | {'build', 'auto_eligible'})
    _pair_build(manifest['build'])
    value={key:manifest[key] for key in CONTRACT-{'version', 'commit', 'code_sha256'}}
    value.update({key:manifest['build'][key] for key in ('version', 'commit', 'code_sha256')})
    _validate(value)
    if manifest['auto_eligible'] is not True or manifest['pairing'] != {'source_build_id':'', 'evidence':''}:
        raise ReleaseError('runtime_pair_measurement_not_empty')
    return value


def _pair_data(data):
    _object(data, {'files', 'schema_sha256', 'migrations_sha256', 'migration_ledger_sha256', 'all_rows_sha256', 'rows'})
    if not isinstance(data['files'], dict) or frozenset(data['files']) not in (PAIR_V1_FILES, frozenset(PAIR_FILES)):
        _invalid()
    for name, value in data['files'].items():
        if name in PAIR_PRESENCE_ONLY_FILES:
            if value not in (None, 'present'):
                _invalid()
        elif not _hex(value, 64) and not (name in PAIR_OPTIONAL_FILES and value is None):
            _invalid()
    for key in ('schema_sha256', 'migrations_sha256', 'migration_ledger_sha256', 'all_rows_sha256'):
        if not _hex(data[key], 64): _invalid()
    rows=_object(data['rows'], {'request_records', 'session_bindings'})
    for value in rows.values():
        _object(value, {'count', 'sha256'})
        if type(value['count']) is not int or not 0 < value['count'] <= 64 or not _hex(value['sha256'], 64):
            _invalid()


def _validate_pair_evidence(contract, evidence, raw_sha256):
    """Verify persisted fixed-owner evidence; bundle signature authenticates it at Stage.

    There is no JSON intake API. Only the retained production measurement owner
    can freeze this resource. Inspection checks its hash and complete A/B/A
    bindings; it never treats a fixture receipt or a caller boolean as proof.
    """
    from .archive import require_verification
    _object(evidence, {'schema_version', 'kind', 'source', 'target', 'source_verification',
                       'target_verification', 'data', 'staging', 'executions'})
    if type(evidence['schema_version']) is not int or evidence['schema_version'] != 1 or evidence['kind'] != 'production_core_pair_v1':
        _invalid()
    source, target=evidence['source'], evidence['target']
    source_contract, target_contract=_pair_manifest(source), _pair_manifest(target)
    pair=contract['pairing']
    if (source['build']['commit'] == target['build']['commit']
            or source['build']['binary_sha256'] == target['build']['binary_sha256']
            or source['build']['code_sha256'] == target['build']['code_sha256']
            or pair['source_build_id'] != source['build']['build_id']
            or target['build']['binary_sha256'] != raw_sha256):
        raise ReleaseError('runtime_pair_identity_mismatch')
    expected=dict(contract, pairing={'source_build_id':'', 'evidence':''})
    if target_contract != expected:
        raise ReleaseError('runtime_pair_target_mismatch')
    for key in ('formats', 'control_contract', 'manager_ipc', 'os', 'arch', 'min_system'):
        if source_contract[key] != target_contract[key]:
            raise ReleaseError('runtime_pair_format_mismatch')
    for role in ('source', 'target'):
        build=evidence[role]['build']
        require_verification({'verification':evidence[role+'_verification']}, parse_identity(build['version'], build['commit']))
    if ('idle_stop' not in source_contract['capabilities']
            or not {'idle_stop', 'activate'} <= set(target_contract['capabilities'])):
        raise ReleaseError('runtime_pair_capability_missing')
    staging=evidence['staging']
    if not isinstance(staging, list) or len(staging) != 2: _invalid()
    for exit_record, stage in zip(staging, (source, target)):
        _object(exit_record, {'build', 'pid', 'exit_code'})
        if (exit_record['build'] != stage['build'] or type(exit_record['pid']) is not int
                or not 0 < exit_record['pid'] < 2**32
                or type(exit_record['exit_code']) is not int or exit_record['exit_code'] != 0): _invalid()
    data=evidence['data'];_pair_data(data)
    if data['migration_ledger_sha256'] != contract['formats']['migration_ledger_sha256']:
        raise ReleaseError('runtime_pair_migration_mismatch')
    runs=evidence['executions']
    if not isinstance(runs, list) or len(runs) != 3: _invalid()
    identities=set();operations=set()
    for run, stage in zip(runs, (source, target, source)):
        _object(run, {'build', 'identity', 'launch_fingerprint', 'snapshot_sha256', 'history_count',
                      'session_count', 'operation_id', 'exit_code', 'exit_receipt', 'data'})
        identity=_object(run['identity'], {'pid', 'started_at'})
        if (type(identity['pid']) is not int or not 0 < identity['pid'] < 2**32
                or type(identity['started_at']) is not int or identity['started_at'] <= 0): _invalid()
        binding=(identity['pid'], identity['started_at'])
        operation=run['operation_id']
        if (binding in identities or not _hex(operation, 32) or operation in operations
                or run['build'] != stage['build'] or type(run['exit_code']) is not int or run['exit_code'] != 0
                or not isinstance(run['launch_fingerprint'], str)
                or re.fullmatch('sha256:[0-9a-f]{64}', run['launch_fingerprint']) is None
                or not _hex(run['snapshot_sha256'], 64) or run['data'] != data): _invalid()
        identities.add(binding);operations.add(operation)
        for key, table in [('history_count', 'request_records'), ('session_count', 'session_bindings')]:
            if type(run[key]) is not int or not 0 < run[key] <= data['rows'][table]['count']: _invalid()
        expected_exit={'version':1, 'operation_id':operation, 'identity':identity, 'build':stage['build'],
                       'launch_fingerprint':run['launch_fingerprint'], 'mode':'manual_stop', 'clean':True}
        receipt=run['exit_receipt']
        if (not isinstance(receipt, dict) or receipt != expected_exit
                or type(receipt.get('version')) is not int or receipt.get('clean') is not True):
            raise ReleaseError('runtime_pair_exit_unproven')
    if (runs[0]['launch_fingerprint'] != runs[2]['launch_fingerprint']
            or runs[0]['launch_fingerprint'] == runs[1]['launch_fingerprint']):
        raise ReleaseError('runtime_pair_launch_mismatch')
    return evidence


def _reject_fixture_material(app):
    root = Path(app).resolve(strict=True)
    for path in root.rglob('*'):
        if ('fixture' in path.name.lower() or 'verifier' in path.name.lower()
                or path.name in {'lifecycle-probe.js', 'lifecycle_probe.toml'}):
            raise ReleaseError('runtime_fixture_forbidden')
    # These native commands/stamps are compiled only in debug GUI builds. This
    # discriminator supplements bundle ID and formal signature checks; it is not
    # a claim to detect arbitrarily rewritten binaries.
    gui = _member(root, 'Contents/MacOS/sluice-gui')
    probes = [b'MRT12_GUI_FACTS_V1\0', b'lifecycle_probe', b'g0_probe_report',
              b'g1_probe', b'g2_probe', b'c3_probe', b'c4_probe']
    tail = b''
    with gui.open('rb') as stream:
        for chunk in iter(lambda: stream.read(1024*1024), b''):
            data = tail + chunk
            if any(probe in data for probe in probes):
                raise ReleaseError('runtime_debug_probe_forbidden')
            tail = data[-64:]


def _describe(app):
    from . import signing
    core = _member(app, 'Contents/MacOS/'+_core_name(app))
    # describe has no lifecycle/state side effects. Keep HOME, temp and ambient
    # fixture/probe/toolchain variables out of this production invocation.
    with tempfile.TemporaryDirectory(prefix='release-runtime-') as temporary:
        root = Path(temporary)
        home = root/'home'; home.mkdir(mode=0o700)
        tmp = root/'tmp'; tmp.mkdir(mode=0o700)
        env = {'HOME': str(home), 'TMPDIR': str(tmp), 'PATH': '/usr/bin:/bin:/usr/sbin:/sbin', 'LANG': 'en_US.UTF-8'}
        raw = signing.command([core, 'supervise', 'describe'], env=env, cwd=root,
                              timeout=15, max_output=LIMIT).stdout
    return _decode(raw)


def _go_build_identity(core, identity):
    """Read the actual Go compiler settings without executing an archive Core."""
    with core.open('rb') as stream:
        header = stream.read(32)
        if len(header) != 32 or struct.unpack_from('<II', header) != (0xfeedfacf, 0x100000c):
            _invalid()
        count, size = struct.unpack_from('<II', header, 16)
        if count > 1024 or size > 16*1024*1024:
            _invalid()
        commands = stream.read(size)
        pos, section = 0, None
        for _ in range(count):
            if pos+8 > len(commands): _invalid()
            kind, length = struct.unpack_from('<II', commands, pos)
            if length < 8 or pos+length > len(commands): _invalid()
            if kind == 0x19:
                if length < 72: _invalid()
                sections = struct.unpack_from('<I', commands, pos+64)[0]
                if sections > (length-72)//80: _invalid()
                for index in range(sections):
                    offset = pos+72+80*index
                    if commands[offset:offset+16].rstrip(b'\0') == b'__go_buildinfo':
                        if section is not None: _invalid()
                        length2, offset2 = struct.unpack_from('<QI', commands, offset+40)
                        if not 32 <= length2 <= LIMIT: _invalid()
                        stream.seek(offset2); section = stream.read(length2)
                        if len(section) != length2: _invalid()
            pos += length
        if pos != len(commands) or section is None or section[:16] != b'\xff Go buildinf:\x08\x02':
            _invalid()
    pos = 32
    def string():
        nonlocal pos
        size = 0
        for index in range(10):
            if pos >= len(section): _invalid()
            value = section[pos]; pos += 1
            if index == 9 and value > 1: _invalid()
            size |= (value & 127) << (7*index)
            if value < 128: break
        else: _invalid()
        if pos+size > len(section): _invalid()
        value = section[pos:pos+size]; pos += size
        return value
    compiler, framed = string(), string()
    if not compiler.startswith(b'go1.') or len(framed) < 33 or framed[-17] != 10:
        _invalid()
    facts = {}
    for line in framed[16:-16].decode('utf-8').splitlines():
        if line.startswith('path\t'):
            key, value = 'path', line[5:]
        elif line.startswith('build\t') and '=' in line:
            key, value = line[6:].split('=', 1)
        else: continue
        if key in facts: _invalid()
        facts[key] = value
    # A Core built before the Sluice rename keeps its original module path and
    # command. Accept a complete recorded identity, never a mixture, so an
    # existing App remains verifiable without weakening any other build fact.
    modules = {'sluice/cmd/sluice': 'sluice',
               'model-router/cmd/model-router': 'model-router',
               'model-router/cmd/router': 'model-router',
               'local-llm-router/cmd/router': 'local-llm-router'}
    module = modules.get(facts.get('path'))
    # The formal recipe uses no Go tags; fixture/verifier-tag builds cannot be
    # admitted by replacing release JSON or returning a fabricated describe.
    if (module is None or facts.get('-tags', '')
            or facts.get('GOOS') != 'darwin' or facts.get('GOARCH') != 'arm64'
            or facts.get('-buildmode') != 'exe' or facts.get('-compiler') != 'gc'):
        raise ReleaseError('runtime_build_mode_forbidden')
    if '-ldflags' not in facts:
        # cmd/go deliberately omits linker flags with -trimpath because flags
        # may contain system paths. This representation supplies no static
        # version/commit proof; the actual build describe, frozen resources,
        # normalized code digest and signature owners retain those checks.
        # The module above is already the complete recorded identity, so return
        # it rather than leaving the caller with no identity to compare.
        if facts.get('-trimpath') == 'true':
            return module
        raise ReleaseError('runtime_build_mismatch')
    flags = facts['-ldflags']
    if flags.startswith('"'): flags = json.loads(flags)
    words = shlex.split(flags)
    assignments, index = {}, 0
    while index < len(words):
        word = words[index]; index += 1
        if word == '-X':
            if index == len(words): _invalid()
            word = words[index]; index += 1
        elif word.startswith('-X='): word = word[3:]
        else: continue
        if '=' not in word: _invalid()
        key, value = word.split('=', 1)
        if key in assignments: _invalid()
        assignments[key] = value
    if (assignments.get(module+'/internal/app.Version') != identity.version
            or assignments.get(module+'/internal/app.Commit') != identity.commit
            or any('fixture' in key.lower() for key in assignments)):
        raise ReleaseError('runtime_build_mismatch')
    return module


def _projection(app, identity, description, *, current_raw):
    from .build_macos import code_sha256, sha256
    from .archive import _arm64_executable
    _reject_fixture_material(app)
    description = _object(description, DESCRIPTION)
    if description['build_mode'] != 'production':
        raise ReleaseError('runtime_fixture_forbidden')
    build = _object(description['build'], {'version', 'commit', 'code_sha256', 'binary_sha256', 'build_id'})
    release = _read(app, 'Contents/Resources/release-build.json')
    if (not isinstance(release, dict)
            or set(release)-{'version', 'commit', 'binary_digest_kind', 'binaries', 'verification', 'toolchains'}
            or release.get('version') != identity.version or release.get('commit') != identity.commit
            or release.get('binary_digest_kind') != 'unsigned_macho_sha256'
            or not isinstance(release.get('binaries'), dict)):
        raise ReleaseError('runtime_release_mismatch')
    core_name = next((name for name in ('sluice', 'model-router', 'router')
                      if name in release['binaries']), None)
    if (core_name is None or _core_name(app) != core_name
            or set(release['binaries']) != {core_name, 'sluice-gui'}
            or release['binaries'][core_name] != build['code_sha256']):
        raise ReleaseError('runtime_release_mismatch')
    core = _member(app, 'Contents/MacOS/'+core_name)
    _arm64_executable(core)
    _arm64_executable(_member(app, 'Contents/MacOS/sluice-gui'))
    module = _go_build_identity(core, identity)
    # Keep the new package identity self-consistent: the official Sluice Core
    # name only goes with the Sluice module/command, while a previous App may
    # pair its own Core name with its complete historical module identity.
    if core_name == 'sluice' and module != 'sluice':
        raise ReleaseError('runtime_build_mismatch')
    if core_name in ('model-router', 'router') and module not in ('model-router', 'local-llm-router'):
        raise ReleaseError('runtime_build_mismatch')
    if (build['version'] != identity.version or build['commit'] != identity.commit
            or not _hex(build['binary_sha256'], 64)
            or (current_raw and build['binary_sha256'] != sha256(core))
            or build['build_id'] != identity.commit+'-'+build['binary_sha256']
            or build['code_sha256'] != code_sha256(core)):
        raise ReleaseError('runtime_build_mismatch')
    contract = {key: description[key] for key in DESCRIPTION-{'build_mode', 'build'}}
    contract.update(schema_version=1, version=identity.version, commit=identity.commit,
                    code_sha256=build['code_sha256'], pairing={'source_build_id': '', 'evidence': ''})
    return _validate(contract)


def write_runtime_contract(app: Path, identity) -> dict:
    """Write only before the outer App is signed; never repair a signed App."""
    app = Path(app).resolve(strict=True)
    if any((app/name).exists() for name in ['Contents/_CodeSignature', 'Contents/CodeResources']):
        raise ReleaseError('runtime_signed_app_immutable')
    description = _describe(app)
    contract = _projection(app, identity, description, current_raw=True)
    destination = app/RESOURCE
    frozen = app/DESCRIPTION_RESOURCE
    if (destination.is_symlink() or frozen.is_symlink()
            or not destination.parent.resolve(strict=True).is_relative_to(app)):
        raise ReleaseError('runtime_bundle_path_invalid')
    destination.write_text(json.dumps(contract, sort_keys=True, indent=2)+'\n')
    frozen.write_text(json.dumps(description, sort_keys=True, indent=2)+'\n')
    return contract


def inspect_runtime_contract(app: Path) -> dict:
    """Read/compare frozen build facts and executable bytes; never run the Core."""
    try:
        contract = _validate(_read(app, RESOURCE))
        identity = parse_identity(contract['version'], contract['commit'])
        projected=_projection(app, identity, _read(app, DESCRIPTION_RESOURCE), current_raw=False)
        if dict(contract, pairing={'source_build_id':'', 'evidence':''}) != projected:
            raise ReleaseError('runtime_contract_mismatch')
        if contract['pairing'] != {'source_build_id':'', 'evidence':''}:
            from .build_macos import sha256
            resource=_member(app, PAIR_RESOURCE)
            if resource.stat().st_size > LIMIT: _invalid()
            raw=resource.read_bytes()
            if (len(raw) > LIMIT or contract['pairing']['evidence'] != 'sha256:'+hashlib.sha256(raw).hexdigest()):
                raise ReleaseError('runtime_pair_evidence_mismatch')
            _validate_pair_evidence(contract, _decode(raw),
                                    sha256(_member(app, 'Contents/MacOS/'+_core_name(app))))
        elif (Path(app)/PAIR_RESOURCE).exists():
            raise ReleaseError('runtime_pair_evidence_unbound')
        return contract
    except ReleaseError:
        raise
    except (OSError, RuntimeError, ValueError, TypeError, KeyError, struct.error):
        raise ReleaseError('runtime_contract_invalid') from None
