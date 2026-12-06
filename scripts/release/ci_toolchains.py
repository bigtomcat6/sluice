"""Fail-closed guard between hosted-CI Go pins and the release manifest.

`scripts/release/toolchains.json` is the release toolchain source of truth.
Hosted CI downloads Go archives directly, so its version and SHA-256 values
are duplicated in workflow YAML. This module reads both sides and refuses any
mismatch, including a missing or extra pin.

The single intentional exception is the `go_minimum` job: it runs Go 1.25 to
show that the compiler declared by `go.mod` (the module minimum, not the
release compiler) can still build the real Core with the Rust FFI. Its pin
comes from `ci_go.minimum`, and its major/minor version must match `go.mod`.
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
MINIMUM_JOB = 'go_minimum'


def _fail(message):
    print('ci_go_pin_invalid: ' + message, file=sys.stderr)
    raise ReleaseError('ci_go_pin_mismatch')


def _workflow_pins(path: Path):
    """Return explicit GO_* env triplets with their job ID.

    The workflows keep these three values adjacent. Any partial or unpaired
    pin is an error rather than silently ignored, so a malformed edit cannot
    escape the guard.
    """
    pins = []
    pending = None
    job = None
    in_jobs = False
    for number, line in enumerate(path.read_text().splitlines(), 1):
        if line == 'jobs:':
            in_jobs = True
            continue
        if in_jobs and line and not line.startswith(' '):
            in_jobs = False
            job = None
            continue
        if in_jobs:
            job_match = JOB_RE.match(line)
            if job_match:
                job = job_match.group('job')
        env_match = ENV_RE.match(line)
        if not env_match:
            continue
        key, value = env_match.group('key'), env_match.group('value')
        if key == 'GO_ARCHIVE':
            if pending is not None:
                _fail('%s:%d: GO_ARCHIVE without a complete preceding pin' % (path, number))
            pending = {'path': str(path), 'line': number, 'job': job, 'archive': value}
            continue
        if pending is None:
            _fail('%s:%d: %s outside a GO_ARCHIVE pin' % (path, number, key))
        pending[key.lower()] = value
        if all(name in pending for name in ('archive', 'go_archive_sha256', 'go_version')):
            pins.append(pending)
            pending = None
    if pending is not None:
        _fail('%s:%d: incomplete Go pin' % (pending['path'], pending['line']))
    return pins


def _expected(pins, spec):
    primary = spec['go']
    ci = spec['ci_go']
    minimum = ci['minimum']
    seen_minimum = 0
    seen_platforms = set()
    for pin in pins:
        archive = pin['archive']
        match = ARCHIVE_RE.fullmatch(archive)
        if not match:
            _fail('%s:%d: unsupported Go archive %r' % (pin['path'], pin['line'], archive))
        platform = match.group('os') + '-' + match.group('arch')
        version = 'go' + match.group('version')
        if pin['go_version'] != version:
            _fail('%s:%d: GO_VERSION %s does not match archive %s'
                  % (pin['path'], pin['line'], pin['go_version'], archive))
        if pin['job'] == MINIMUM_JOB:
            expected = minimum
            seen_minimum += 1
        else:
            expected = ci.get(platform)
            if expected is None and platform == 'darwin-arm64':
                expected = {'version': primary['version'], 'archive': primary['url'].rsplit('/', 1)[1],
                            'sha256': primary['sha256']}
            if expected is None:
                _fail('%s:%d: no release pin for platform %s' % (pin['path'], pin['line'], platform))
            seen_platforms.add(platform)
        expected_archive = expected.get('archive')
        if expected_archive is None:
            expected_archive = 'go' + expected['version'] + '.' + platform + '.tar.gz'
        if archive != expected_archive:
            _fail('%s:%d: archive %s is not the release pin %s'
                  % (pin['path'], pin['line'], archive, expected_archive))
        if version != 'go' + expected['version']:
            _fail('%s:%d: version %s is not the release pin go%s'
                  % (pin['path'], pin['line'], version, expected['version']))
        if pin['go_archive_sha256'] != expected['sha256']:
            _fail('%s:%d: SHA-256 for %s does not match the release pin'
                  % (pin['path'], pin['line'], archive))
    if seen_minimum != 1:
        _fail('exactly one %s Go pin is required, found %d' % (MINIMUM_JOB, seen_minimum))
    missing = {'linux-amd64', 'darwin-amd64'} - seen_platforms
    if missing:
        _fail('hosted CI is missing a release Go pin for: ' + ', '.join(sorted(missing)))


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
    for path in sorted((repo/'.github/workflows').glob('*.yml')):
        pins.extend(_workflow_pins(path))
    if not pins:
        _fail('no hosted-CI Go pin was found')
    _expected(pins, spec)
    return pins