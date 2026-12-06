"""Fail-closed guard between hosted-CI Go pins and the release manifest.

`scripts/release/toolchains.json` is the release toolchain source of truth.
Hosted CI downloads Go archives directly, so its version and SHA-256 values
are duplicated in workflow YAML. This module reads both sides and refuses any
mismatch, including a missing, moved or extra pin.

`ci_go` supplies the exact archive and checksum for each CI platform. The
compiler version is not independently authoritative: every primary workflow
pin must match the release `go.version` itself.

The single intentional exception is the `go_minimum` job: it runs Go 1.25 to
show that the compiler declared by `go.mod` (the module minimum, not the
release compiler) can still build the real Core with the Rust FFI. Its pin
comes from `ci_go.minimum`, it must stay in `verify.yml`'s `go_minimum` job,
and its major/minor version must match `go.mod`.
"""
from __future__ import annotations

import json
from pathlib import Path
import re
import sys

from .contract import ReleaseError

PIN_KEYS = ('GO_ARCHIVE', 'GO_ARCHIVE_SHA256', 'GO_VERSION')
ARCHIVE_RE = re.compile(r'^go(?P<version>[0-9]+\.[0-9]+\.[0-9]+)\.'
                        r'(?P<os>linux|darwin)-(?P<arch>amd64|arm64)\.tar\.gz$')
GO_MOD_RE = re.compile(r'^go\s+(?P<version>[0-9]+\.[0-9]+)(?:\.[0-9]+)?\s*$', re.M)
JOB_RE = re.compile(r'^  (?P<job>[A-Za-z0-9_-]+):\s*$')
ENV_RE = re.compile(r'^[ \t]+(?P<key>GO_ARCHIVE|GO_ARCHIVE_SHA256|GO_VERSION):\s*'
                    r'(?P<value>\S+)\s*$')
ENV_ANCHOR_RE = re.compile(r'^\s*env:\s*&(?P<anchor>[A-Za-z0-9_-]+)\s*$')
ENV_ALIAS_RE = re.compile(r'^\s*env:\s*\*(?P<anchor>[A-Za-z0-9_-]+)\s*$')
RUN_ANCHOR_RE = re.compile(r'^\s*run:\s*&(?P<anchor>[A-Za-z0-9_-]+)\s*(?:[|>].*)?$')
RUN_ALIAS_RE = re.compile(r'^\s*run:\s*\*(?P<anchor>[A-Za-z0-9_-]+)\s*$')
INSTALLER_RE = re.compile(r'\$\{?GO_ARCHIVE\}?')
MINIMUM_JOB = 'go_minimum'

# The known hosted-CI entry points. A pin in any other workflow or job is a
# setup error, not a harmless extra download. The platform is the architecture
# that job's runner and native tests require.
EXPECTED_JOBS = {
    ('verify.yml', 'fast'): ('linux-amd64', False),
    ('verify.yml', 'integration'): ('linux-amd64', False),
    ('verify.yml', MINIMUM_JOB): ('linux-amd64', True),
    ('verify.yml', 'darwin_amd64'): ('darwin-amd64', False),
    ('warm-go-cache.yml', 'warm-go'): ('linux-amd64', False),
    ('nightly.yml', 'race'): ('linux-amd64', False),
}


def _fail(message):
    print('ci_go_pin_invalid: ' + message, file=sys.stderr)
    raise ReleaseError('ci_go_pin_mismatch')


def _workflow_pins(path: Path):
    """Return explicit or anchor-aliased GO_* triplets with their job ID.

    The workflows keep these three values adjacent. Any partial or unpaired
    pin is an error rather than silently ignored, so a malformed edit cannot
    escape the guard. A job may reuse the pinned installer through YAML anchors
    (`env: &go-toolchain` / `run: *install-go`); those aliases count as a pin
    and installer in the reusing job.
    """
    workflow = path.name
    pins = []
    jobs = {}
    anchors = {}
    env_aliases = []
    run_aliases = []
    pending = None
    active_anchor = None
    run_anchor = None
    run_anchor_indent = None
    job = None
    in_jobs = False
    for number, line in enumerate(path.read_text().splitlines(), 1):
        if line == 'jobs:':
            if pending is not None:
                _fail('%s:%d: incomplete Go pin' % (pending['path'], pending['line']))
            in_jobs = True
            job = None
            active_anchor = None
            run_anchor = None
            continue
        if in_jobs and line and not line.startswith(' '):
            if pending is not None:
                _fail('%s:%d: incomplete Go pin' % (pending['path'], pending['line']))
            in_jobs = False
            job = None
            active_anchor = None
            run_anchor = None
            continue
        if not in_jobs:
            if ENV_RE.match(line):
                _fail('%s:%d: Go pin outside a job' % (path, number))
            continue
        job_match = JOB_RE.match(line)
        if job_match:
            if pending is not None:
                _fail('%s:%d: incomplete Go pin' % (pending['path'], pending['line']))
            job = job_match.group('job')
            jobs.setdefault((workflow, job), {'pins': [], 'installer': False})
            active_anchor = None
            run_anchor = None
            continue
        if job is None:
            if ENV_RE.match(line):
                _fail('%s:%d: Go pin outside a job' % (path, number))
            continue
        indent = len(line) - len(line.lstrip(' '))
        if run_anchor is not None and line.strip() and indent <= run_anchor_indent:
            run_anchor = None
        run_match = RUN_ANCHOR_RE.match(line)
        if run_match:
            run_anchor = run_match.group('anchor')
            run_anchor_indent = indent
            anchors.setdefault(run_anchor, {'installer': False})
        elif run_anchor is not None and indent > run_anchor_indent and INSTALLER_RE.search(line):
            anchors[run_anchor]['installer'] = True
            jobs[(workflow, job)]['installer'] = True
        run_alias = RUN_ALIAS_RE.match(line)
        if run_alias:
            run_aliases.append((workflow, job, number, run_alias.group('anchor')))
        env_anchor = ENV_ANCHOR_RE.match(line)
        if env_anchor:
            if pending is not None:
                _fail('%s:%d: incomplete Go pin' % (pending['path'], pending['line']))
            active_anchor = env_anchor.group('anchor')
            anchors.setdefault(active_anchor, {'pin': None, 'installer': False})
            continue
        env_alias = ENV_ALIAS_RE.match(line)
        if env_alias:
            if pending is not None:
                _fail('%s:%d: incomplete Go pin' % (pending['path'], pending['line']))
            env_aliases.append((workflow, job, number, env_alias.group('anchor')))
            active_anchor = None
            continue
        env_match = ENV_RE.match(line)
        if not env_match:
            if INSTALLER_RE.search(line):
                jobs[(workflow, job)]['installer'] = True
            continue
        key, value = env_match.group('key'), env_match.group('value')
        if key == 'GO_ARCHIVE':
            if pending is not None:
                _fail('%s:%d: GO_ARCHIVE without a complete preceding pin' % (path, number))
            pending = {'path': str(path), 'line': number, 'workflow': workflow,
                       'job': job, 'archive': value, 'anchor': active_anchor}
            continue
        if pending is None:
            _fail('%s:%d: %s outside a GO_ARCHIVE pin' % (path, number, key))
        pending[key.lower()] = value
        if all(name in pending for name in ('archive', 'go_archive_sha256', 'go_version')):
            if active_anchor is not None:
                anchors[active_anchor]['pin'] = pending
            pins.append(pending)
            jobs[(workflow, job)]['pins'].append(pending)
            pending = None
            active_anchor = None
    if pending is not None:
        _fail('%s:%d: incomplete Go pin' % (pending['path'], pending['line']))
    for workflow, job, number, name in env_aliases:
        anchor = anchors.get(name)
        if anchor is None:
            _fail('%s:%d: env alias *%s has no anchor' % (path, number, name))
        if anchor.get('pin') is None:
            # Legitimate non-Go aliases (for example the Bun toolchain) are
            # not part of this guard. Expected Go jobs still fail if they end
            # up with no pin.
            continue
        pin = dict(anchor['pin'])
        pin.update({'line': number, 'workflow': workflow, 'job': job, 'anchor': name})
        pins.append(pin)
        jobs[(workflow, job)]['pins'].append(pin)
    for workflow, job, number, name in run_aliases:
        anchor = anchors.get(name)
        if anchor is None:
            _fail('%s:%d: run alias *%s has no anchor' % (path, number, name))
        if anchor.get('installer'):
            jobs[(workflow, job)]['installer'] = True
    return pins, jobs


def _expected(pins, jobs, spec):
    primary = spec['go']
    release_version = 'go' + primary['version']
    ci = spec['ci_go']
    minimum = ci['minimum']
    minimum_version = 'go' + minimum['version']
    minimum_pins = [pin for pin in pins
                    if pin['archive'] == minimum['archive']
                    or pin['go_version'] == minimum_version]
    if len(minimum_pins) != 1:
        _fail('exactly one %s Go pin is required, found %d'
              % (MINIMUM_JOB, len(minimum_pins)))
    if (minimum_pins[0]['workflow'], minimum_pins[0]['job']) != ('verify.yml', MINIMUM_JOB):
        _fail('%s Go pin must stay in verify.yml/%s, found in %s/%s'
              % (MINIMUM_JOB, MINIMUM_JOB,
                 minimum_pins[0]['workflow'], minimum_pins[0]['job']))
    for pin in pins:
        key = (pin['workflow'], pin['job'])
        expected_job = EXPECTED_JOBS.get(key)
        if expected_job is None:
            _fail('%s:%d: unexpected Go pin in %s/%s'
                  % (pin['path'], pin['line'], pin['workflow'], pin['job']))
        expected_platform, is_minimum = expected_job
        archive = pin['archive']
        match = ARCHIVE_RE.fullmatch(archive)
        if not match:
            _fail('%s:%d: unsupported Go archive %r' % (pin['path'], pin['line'], archive))
        platform = match.group('os') + '-' + match.group('arch')
        version = 'go' + match.group('version')
        if platform != expected_platform:
            _fail('%s:%d: %s/%s requires a %s Go archive, found %s'
                  % (pin['path'], pin['line'], pin['workflow'], pin['job'],
                     expected_platform, archive))
        if is_minimum:
            if (pin['workflow'], pin['job']) != ('verify.yml', MINIMUM_JOB):
                _fail('%s:%d: the only minimum Go exception is verify.yml/%s'
                      % (pin['path'], pin['line'], MINIMUM_JOB))
            expected = minimum
        else:
            if pin['go_version'] != release_version:
                _fail('%s:%d: %s is not the release Go version %s'
                      % (pin['path'], pin['line'], pin['go_version'], release_version))
            if archive == minimum['archive'] or pin['go_version'] == minimum_version:
                _fail('%s:%d: minimum Go pin is only allowed in verify.yml/%s'
                      % (pin['path'], pin['line'], MINIMUM_JOB))
            expected = ci.get(platform)
            if expected is None and platform == 'darwin-arm64':
                expected = {'version': primary['version'],
                            'archive': primary['url'].rsplit('/', 1)[1],
                            'sha256': primary['sha256']}
            if expected is None:
                _fail('%s:%d: no release pin for platform %s' % (pin['path'], pin['line'], platform))
        expected_archive = expected.get('archive')
        if expected_archive is None:
            expected_archive = 'go' + expected['version'] + '.' + platform + '.tar.gz'
        if archive != expected_archive:
            _fail('%s:%d: archive %s is not the release pin %s'
                  % (pin['path'], pin['line'], archive, expected_archive))
        if version != 'go' + expected['version']:
            _fail('%s:%d: version %s is not the release pin go%s'
                  % (pin['path'], pin['line'], version, expected['version']))
        if pin['go_version'] != version:
            _fail('%s:%d: GO_VERSION %s does not match archive %s'
                  % (pin['path'], pin['line'], pin['go_version'], archive))
        if pin['go_archive_sha256'] != expected['sha256']:
            _fail('%s:%d: SHA-256 for %s does not match the release pin'
                  % (pin['path'], pin['line'], archive))
    for key in EXPECTED_JOBS:
        job = jobs.get(key)
        if job is None or len(job['pins']) == 0:
            _fail('missing hosted-CI Go pin in %s/%s' % key)
        if len(job['pins']) != 1:
            _fail('%s/%s has %d Go pins, expected exactly one'
                  % (key[0], key[1], len(job['pins'])))
        if not job['installer']:
            _fail('%s/%s does not install its pinned Go toolchain' % key)


def validate(repo: Path):
    repo = Path(repo)
    try:
        spec = json.loads((repo/'scripts/release/toolchains.json').read_text())
    except (OSError, ValueError) as error:
        _fail('cannot read scripts/release/toolchains.json: %s' % error)
    try:
        minimum = spec['ci_go']['minimum']['version']
    except (KeyError, TypeError):
        _fail('ci_go.minimum is missing from scripts/release/toolchains.json')
    go_mod = (repo/'go.mod').read_text()
    match = GO_MOD_RE.search(go_mod)
    if not match:
        _fail('go.mod has no minimum Go directive')
    if not minimum.startswith(match.group('version') + '.'):
        _fail('ci_go.minimum is %s but go.mod requires %s'
              % (minimum, match.group('version')))
    pins = []
    jobs = {}
    for path in sorted((repo/'.github/workflows').glob('*.yml')):
        workflow_pins, workflow_jobs = _workflow_pins(path)
        pins.extend(workflow_pins)
        jobs.update(workflow_jobs)
    if not pins:
        _fail('no hosted-CI Go pin was found')
    _expected(pins, jobs, spec)
    return pins
