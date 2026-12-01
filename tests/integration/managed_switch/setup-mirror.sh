#!/bin/sh
# Build the private hardlink mirror and the leaf-only dependency overlay.
# Never writes into S, P/node_modules or the product resource source.
set -eu
RUN=$1
S=$2
P=$3
BASE=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)

DST=$RUN/opencode-src
if [ ! -f "$DST/packages/sdk/src/opencode.ts" ]; then
  mkdir -p "$DST"
  # Copy only the checked-out tag tree: the runner already verified the exact
  # official tag/commit, and .git is neither needed nor part of the identity.
  git -C "$S" archive --format=tar HEAD | tar -xf - -C "$DST"
fi

NM=$RUN/node_modules
mkdir -p "$NM/@opencode" "$NM/@ff-labs" "$NM/@silvia-odwyer"

for entry in "$P/node_modules"/*; do
  name=$(basename "$entry")
  case "$name" in @opencode|@ff-labs|@silvia-odwyer) continue ;; esac
  ln -sfn "$entry" "$NM/$name"
done
for scope in "$P"/node_modules/@*; do
  base=$(basename "$scope")
  case "$base" in @opencode|@ff-labs|@silvia-odwyer) continue ;; esac
  ln -sfn "$scope" "$NM/$base"
done

for pkg in "$DST"/packages/*; do
  [ -f "$pkg/package.json" ] || continue
  name=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("name", ""))' "$pkg/package.json")
  case "$name" in @opencode/*) ln -sfn "$pkg" "$NM/$name" ;; esac
done

ln -sfn "$P/node_modules/@silvia-odwyer/photon-node" "$NM/@silvia-odwyer/photon-node"
ln -sfn "$BASE/leaf-shims/fff-bun" "$NM/@ff-labs/fff-bun"
ln -sfn "$BASE/leaf-shims/opencode-pty" "$NM/@opencode/pty"
