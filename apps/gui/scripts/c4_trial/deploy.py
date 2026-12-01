"""Copy only marked tooling into sibling lab. Does not launch anything."""
import os
from pathlib import Path
import sys
import trial

MARKER = '# AUTO-GENERATED C4 TRIAL TOOL v1; canonical source apps/gui/scripts/c4_trial/'
HERE = Path(__file__).resolve().parent


def deploy(lab=trial.LAB):
    trial.clean(lab)
    with trial.exclusive(lab / '.c4-trial.lock'):
        active = lab / '.c4-trial-active.json'
        if active.exists() or active.is_symlink() or any(lab.glob('c3-runtime.c4_trial_*')):
            raise trial.Unsafe('active-or-preserved-run-no-deploy')
        return _deploy(lab)


def _deploy(lab):
    target = lab / 'c4-trial-tools'
    launcher = ('#!/usr/bin/env python3\n' + MARKER + '\n'
                'from pathlib import Path\nimport runpy, sys\n'
                'tools = Path(__file__).absolute().parent / "c4-trial-tools"\n'
                'sys.path.insert(0, str(tools))\n'
                'runpy.run_path(str(tools / "trial.py"), run_name="__main__")\n')
    files = {target / name: (HERE / name).read_text() for name in ('trial.py', 'fake_upstream.py', 'workload.py', 'c6_config.py', 'README.md')}
    files[lab / 'c4-trial'] = launcher
    files[target / trial.SOURCE_RECORD] = f'{MARKER}\n{trial.source_checkout(HERE)}\n'
    # Preflight every destination before replacing any known generated file.
    if target.exists():
        trial.private(target, True)
        if {p.name for p in target.iterdir()} - {p.name for p in files if p.parent == target}:
            raise trial.Unsafe('unknown-deploy-directory-content')
    for path in files:
        trial.clean(path)
        if path.exists():
            trial.private(path, False)
            if MARKER not in path.read_text()[:256].splitlines():
                raise trial.Unsafe('unknown-user-file-preserved')
    target.mkdir(mode=0o700, exist_ok=True)
    for path, content in files.items():
        trial.write_private(path, content, replace=path.exists(), mode=0o700 if path.name == 'c4-trial' else 0o600)
    return tuple(files)


if __name__ == '__main__':
    os.umask(0o077)
    try:
        for path in deploy():
            print(path)
    except (trial.Unsafe, OSError):
        print('C4 deployment refused; unknown files preserved', file=sys.stderr)
        sys.exit(1)
