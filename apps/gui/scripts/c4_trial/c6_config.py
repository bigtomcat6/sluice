# AUTO-GENERATED C4 TRIAL TOOL v1; canonical source apps/gui/scripts/c4_trial/
"""Prepare C6 config from the managed ready C4 run; never read token bytes."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys

import trial


def configuration(token):
    return {'$schema': 'https://opencode.ai/config.json',
            'enabled_providers': ['sluice'],
            'model': 'sluice/build', 'small_model': 'sluice/build',
            'agent': {name: {'model': 'sluice/build'} for name in ('general', 'explore', 'build', 'plan')},
            'provider': {'sluice': {
                'npm': '@ai-sdk/openai-compatible', 'name': 'Sluice',
                'options': {'baseURL': 'http://127.0.0.1:18917/v1', 'apiKey': '{file:' + str(token) + '}'},
                'models': {name: {'name': name, 'limit': {'context': 50000, 'output': 2048}}
                           for name in ('build', 'implementer', 'tester')}}}}


def prepare():
    value, root = trial.active()  # Checked manifest + owned nonce/inode, not arbitrary paths.
    if value['phase'] != 'ready' or trial.identity(value['supervisor_pid']) != value['supervisor_identity']:
        raise trial.Unsafe('c6-ready-supervisor-required')
    token = root / 'core/state/data-token'
    if trial.private(token, False).st_mode & 0o777 != 0o600:
        raise trial.Unsafe('c6-token-mode')
    output = trial.LAB / 'opencode-config/c6-trial.json'
    trial.clean(output)
    if output.exists():
        previous = json.loads(trial.read_private(output))
        ref = previous.get('provider', {}).get('sluice', {}).get('options', {}).get('apiKey', '')
        prefix = '{file:' + str(trial.LAB) + '/c3-runtime.c4_trial_'
        if not isinstance(ref, str) or not ref.startswith(prefix) or not re.fullmatch(
                r'(?:[a-f0-9]{32}|USERPREP_REGENERATE)/core/state/data-token\}', ref[len(prefix):]):
            raise trial.Unsafe('c6-unknown-output')
        if previous != configuration(Path(ref[6:-1])):
            raise trial.Unsafe('c6-unknown-output')
    if trial.active() != (value, root):
        raise trial.Unsafe('c6-run-changed')
    trial.write_private(output, json.dumps(configuration(token), indent=2) + '\n', replace=output.exists())
    return output


if __name__ == '__main__':
    os.umask(0o077)
    try:
        print(prepare())
    except (trial.Unsafe, OSError, ValueError, AttributeError, subprocess.SubprocessError):
        sys.exit('C6 config refused: ready owned trial required; unknown files preserved.')
