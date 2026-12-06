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
from textwrap import dedent

from .contract import ReleaseError

PIN_KEYS = ('GO_ARCHIVE', 'GO_ARCHIVE_SHA256', 'GO_VERSION')
ARCHIVE_RE = re.compile(r'^go(?P<version>[0-9]+\.[0-9]+\.[0-9]+)\.'
                        r'(?P<os>linux|darwin)-(?P<arch>amd64|arm64)\.tar\.gz$')
GO_MOD_RE = re.compile(r'^go\s+(?P<version>[0-9]+\.[0-9]+)(?:\.[0-9]+)?\s*$', re.M)
ENV_RE = re.compile(r'^[ \t]+(?P<key>GO_ARCHIVE|GO_ARCHIVE_SHA256|GO_VERSION):\s*'
                    r'(?P<value>\S+)\s*$')
ANCHOR_RE = re.compile(r'&([A-Za-z0-9_-]+)(?:\s+\|)?')
MINIMUM_JOB = 'go_minimum'
MINIMUM_GO = '1.25'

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
RUNNERS = {'linux-amd64': 'ubuntu-24.04', 'darwin-amd64': 'macos-15-intel'}


def _installer_script(platform, nightly):
    # Check the whole literal block, not just mentions of the pin variables:
    # an echo, comment or skipped command does not install and verify Go.
    checksum = 'sha256sum' if platform == 'linux-amd64' else 'shasum -a 256'
    lines = ['set -euo pipefail']
    if nightly:
        lines.append(r'''fail() { printf '::error::%s\n' "$*" >&2; exit 1; }''')
    lines.extend([
        'archive="$RUNNER_TEMP/$GO_ARCHIVE"',
        'curl -fsSL --retry 3 -o "$archive" "https://go.dev/dl/$GO_ARCHIVE"',
        r'''printf '%s  %s\n' "$GO_ARCHIVE_SHA256" "$archive" | ''' + checksum + ' -c -',
    ])
    if nightly:
        lines[-2] += ' \\\n  || fail "cannot download $GO_ARCHIVE"'
        lines[-1] += ' \\\n  || fail "$GO_ARCHIVE does not match the pinned SHA-256"'
    lines.extend([
        'tar -C "$RUNNER_TEMP" -xzf "$archive"',
        'rm -f -- "$archive"',
        'go_bin="$RUNNER_TEMP/go/bin/go"',
        '[ "$("$go_bin" env GOVERSION)" = "$GO_VERSION" ] \\',
        '  || fail "unpacked Go is not $GO_VERSION"' if nightly else
        r'''  || { printf '::error::unpacked Go is not %s\n' "$GO_VERSION"; exit 1; }''',
        '[ "$("$go_bin" env GOTOOLCHAIN)" = local ] \\',
        '  || fail "GOTOOLCHAIN is not local"' if nightly else
        r'''  || { printf '::error::GOTOOLCHAIN is not local\n'; exit 1; }''',
        r'''printf '%s\n' "$RUNNER_TEMP/go/bin" >> "$GITHUB_PATH"''',
        '"$go_bin" version',
    ])
    return '\n'.join(lines)


def _fail(message):
    print('ci_go_pin_invalid: ' + message, file=sys.stderr)
    raise ReleaseError('ci_go_pin_mismatch')


def _blocks(lines, indent):
    """Split the repository's block-style YAML at one indentation level."""
    start = None
    for i, (_, line) in enumerate(lines):
        if not line.strip() or line.lstrip().startswith('#'):
            continue
        if len(line) - len(line.lstrip(' ')) == indent:
            if start is not None:
                number, head = lines[start]
                yield number, head, lines[start + 1:i]
            start = i
    if start is not None:
        number, head = lines[start]
        yield number, head, lines[start + 1:]


def _workflow_pins(path: Path):
    """Read only the fixed job/step, env and literal run forms we use.

    This is a drift guard, not a general YAML or shell parser. A Go install
    must be one actual bash step using its own pin or the enclosing job's pin.
    Anchor reuse is local to the workflow and does not move an env into scope.
    """
    workflow = path.name
    lines = list(enumerate(path.read_text().splitlines(), 1))
    pins, jobs, handled = [], {}, set()
    env_anchors, run_anchors = {}, {}

    def resolve(value, anchors, number):
        name = value[1:]
        if name not in anchors:
            _fail('%s:%d: alias %s has no matching anchor' % (path, number, value))
        return anchors[name]

    def env_pin(value, body, indent, job, number):
        values = {}
        if value.startswith('*'):
            values = resolve(value, env_anchors, number)
        else:
            anchor = ANCHOR_RE.fullmatch(value)
            if not value or anchor:
                for n, line, _ in _blocks(body, indent):
                    match = ENV_RE.fullmatch(line.rstrip())
                    if not match:
                        continue
                    key, pin_value = match.group('key', 'value')
                    if key in values:
                        _fail('%s:%d: duplicate %s in Go pin' % (path, n, key))
                    values[key] = pin_value
                    handled.add(n)
            if anchor:
                env_anchors[anchor[1]] = values
        if not values:
            return False
        if set(values) != set(PIN_KEYS):
            _fail('%s:%d: incomplete Go pin' % (path, number))
        pins.append({'path': str(path), 'line': number, 'workflow': workflow, 'job': job,
                     'archive': values['GO_ARCHIVE'], 'go_archive_sha256': values['GO_ARCHIVE_SHA256'],
                     'go_version': values['GO_VERSION']})
        return True

    def run_script(value, body, number):
        if value.startswith('*'):
            return resolve(value, run_anchors, number)
        anchor = ANCHOR_RE.fullmatch(value)
        if value != '|' and not (anchor and value.endswith(' |')):
            return None
        script = dedent('\n'.join(line for _, line in body if not line.strip()
                                  or line.startswith('         '))).strip('\n')
        if anchor:
            run_anchors[anchor[1]] = script
        return script

    for _, top, body in _blocks(lines, 0):
        if top.rstrip() != 'jobs:':
            continue
        for _, header, job_body in _blocks(body, 2):
            job = header.strip().removesuffix(':')
            job_pinned, runners, steps = False, [], []
            for number, prop, prop_body in _blocks(job_body, 4):
                key, _, value = prop.strip().partition(':')
                value = value.strip()
                if key == 'env':
                    job_pinned = env_pin(value, prop_body, 6, job, number)
                elif key == 'runs-on':
                    runners.append(value)
                elif key == 'steps' and not value:
                    for step_number, head, step_body in _blocks(prop_body, 6):
                        if not head.startswith('      - '):
                            continue
                        settings, step_pinned = {}, False
                        step_body = [(step_number, '        ' + head[8:])] + step_body
                        for n, setting, setting_body in _blocks(step_body, 8):
                            name, _, val = setting.strip().partition(':')
                            val = val.strip()
                            if name in settings:
                                _fail('%s:%d: duplicate step field %s' % (path, n, name))
                            if name == 'env':
                                step_pinned = env_pin(val, setting_body, 10, job, n)
                            if name == 'run':
                                val = run_script(val, setting_body, n)
                            settings[name] = val
                        steps.append((settings, step_pinned))
            key = (workflow, job)
            if key in jobs:
                _fail('%s: duplicate job %s' % (path, job))
            jobs[key] = (runners, job_pinned, steps)
    for number, line in lines:
        if number not in handled and ENV_RE.match(line):
            _fail('%s:%d: Go pin outside a job or step env' % (path, number))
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
    for key, (platform, _) in EXPECTED_JOBS.items():
        count = sum((pin['workflow'], pin['job']) == key for pin in pins)
        if count == 0:
            _fail('missing hosted-CI Go pin in %s/%s' % key)
        if count != 1:
            _fail('%s/%s has %d Go pins, expected exactly one'
                  % (key[0], key[1], count))
        runners, job_pinned, steps = jobs[key]
        runner = RUNNERS[platform]
        if runners != [runner]:
            _fail('%s/%s must run on %s (%s)' % (*key, runner, platform))
        script = _installer_script(platform, key == ('nightly.yml', 'race'))
        installers = [step for step, pinned in steps if (job_pinned or pinned)
                      and step.get('run') == script and step.get('shell') == 'bash'
                      and not {'if', 'continue-on-error', 'uses'}.intersection(step)]
        if len(installers) != 1:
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
    if match.group('version') != MINIMUM_GO:
        _fail('the %s exception is only for Go %s' % (MINIMUM_JOB, MINIMUM_GO))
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
