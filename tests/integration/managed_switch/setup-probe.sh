#!/bin/sh
# Prepare the pinned OpenCode 2.4.2 dependency root for the managed switch
# acceptance runner. This is not a general OpenCode installer: it only copies
# the already-checked-out official tag into a private dependency tree, installs
# that lockfile, and flattens workspace dependencies for the Bun host import.
set -eu
BASE=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
SOURCE_ROOT=${MODELROUTER_OPENCODE_SOURCE_ROOT:-${XDG_CACHE_HOME:-$HOME/.cache}/sluice/opencode-sources}
S=${1:-$SOURCE_ROOT/opencode-v2.4.2}
P=${2:-$SOURCE_ROOT/opencode-probe-v2.4.2}
BUN=${BUN_BIN:-/opt/homebrew/bin/bun}
OPENCODE_TAG=v2.4.2
OPENCODE_COMMIT=fc31a485317970bcf6be7b431a9830aaef875731

if [ ! -f "$S/packages/sdk/src/opencode.ts" ]; then
  echo "source is not the read-only OpenCode v2.4.2 checkout: $S" >&2
  exit 64
fi
if [ "$(git -C "$S" describe --tags --exact-match 2>/dev/null)" != "$OPENCODE_TAG" ] ||
  [ "$(git -C "$S" rev-parse HEAD 2>/dev/null)" != "$OPENCODE_COMMIT" ]; then
  echo "source must be official tag $OPENCODE_TAG at $OPENCODE_COMMIT: $S" >&2
  exit 64
fi

P=$(python3 - "$S" "$P" <<'PY'
from pathlib import Path
import sys

source, probe = (Path(arg).resolve() for arg in sys.argv[1:])
if any(path.exists() and path.samefile(source) for path in (probe, *probe.parents)):
    sys.exit("dependency destination must not be the pinned source or inside the pinned source")
print(probe)
PY
) || exit 64
mkdir -p "$P"
if [ ! -f "$P/bun.lock" ]; then
  git -C "$S" archive --format=tar HEAD | tar -xf - -C "$P"
fi
if [ ! -d "$P/node_modules" ]; then
  echo "installing the pinned dependency tree in $P (no lifecycle scripts)"
  (cd "$P" && "$BUN" install --frozen-lockfile --ignore-scripts)
fi

# Bun keeps most workspace dependencies under packages/*/node_modules. The
# runner needs one flat node_modules at the probe root.
python3 - "$P" <<'PY'
import os
import sys

probe = sys.argv[1]
root = os.path.join(probe, "node_modules")
os.makedirs(root, exist_ok=True)

def link(src, name):
    dst = os.path.join(root, name)
    if os.path.lexists(dst):
        return
    os.makedirs(os.path.dirname(dst), exist_ok=True)
    os.symlink(src, dst)

for group in ("packages", "services", "packages/plugins", "packages/data"):
    directory = os.path.join(probe, group)
    if not os.path.isdir(directory):
        continue
    for package in sorted(os.listdir(directory)):
        modules = os.path.join(directory, package, "node_modules")
        if not os.path.isdir(modules):
            continue
        for entry in sorted(os.listdir(modules)):
            if entry in (".bin", ".cache", "@opencode"):
                continue
            if entry.startswith("@"):
                scope = os.path.join(modules, entry)
                if not os.path.isdir(scope):
                    continue
                for child in sorted(os.listdir(scope)):
                    link(os.path.join(scope, child), os.path.join(entry, child))
            else:
                link(os.path.join(modules, entry), entry)
PY

if [ ! -f "$P/node_modules/@silvia-odwyer/photon-node/photon_rs_bg.wasm" ] ||
  [ ! -d "$P/node_modules/effect" ]; then
  echo "dependency probe is incomplete: $P" >&2
  exit 65
fi
echo "OpenCode $OPENCODE_TAG source: $S"
echo "dependency probe: $P"
