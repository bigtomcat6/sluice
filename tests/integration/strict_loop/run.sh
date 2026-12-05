#!/bin/sh
# Offline strict-loop harness: real Go Core data/control listeners + real
# OpenCode 2.2.5 SessionRunner/Inbox/Execution/tool loop + the shipped
# opencode-strict-switch plugin loaded through the public PluginModule/Host.
#
# Required:
#   OPENCODE_PROBE_ROOT  read-only probe tree containing node_modules, probe/,
#                        probe-v3/ and probe-v4/preload.ts
# Optional:
#   STRICT_LOOP_ORDERS   space-separated orders (default: "reverse forward")
#   STRICT_LOOP_TMP      parent directory for run roots
#   ROUTER_BIN           prebuilt router binary (otherwise requires pinned Rust)
set -eu
umask 077
BASE=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
REPO=$(CDPATH= cd -- "$BASE/../../.." && pwd -P)
PROBE=${OPENCODE_PROBE_ROOT:-}
if [ -z "$PROBE" ] || [ ! -d "$PROBE/node_modules" ] || [ ! -f "$PROBE/probe-v4/preload.ts" ]; then
  echo "OPENCODE_PROBE_ROOT must point at the read-only probe tree" >&2
  exit 64
fi
ORDERS=${STRICT_LOOP_ORDERS:-"reverse forward"}
TMP=${STRICT_LOOP_TMP:-${TMPDIR:-/tmp}}
RUN=$(mktemp -d "$TMP/opencode-strict-loop-XXXXXXXX")
echo "$RUN"
mkdir -p "$RUN/scene" "$RUN/home" "$RUN/tmp" "$RUN/xdg/config" "$RUN/xdg/data" "$RUN/xdg/cache" "$RUN/xdg/state" "$RUN/project"
ln -s "$PROBE/node_modules" "$RUN/node_modules"
ln -s "$PROBE/probe" "$RUN/probe"
ln -s "$PROBE/probe-v3" "$RUN/probe-v3"
cp "$BASE/strict-loop.test.ts" "$RUN/scene/strict-loop.test.ts"
if [ -z "${ROUTER_BIN:-}" ]; then
  ROUTER_BIN="$RUN/router"
  (
    cd "$REPO"
    export CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=26.0
    go run ./scripts/build-ffi --target "$(go env GOOS)/$(go env GOARCH)"
    go build -o "$ROUTER_BIN" ./tests/integration/strict_loop/routerwrapper
  )
fi
STATUS=0
BUN_BIN=${BUN_BIN:-$(command -v bun || true)}
if [ -z "$BUN_BIN" ]; then BUN_BIN=/opt/homebrew/bin/bun; fi
for ORDER in $ORDERS; do
  if ! /usr/bin/env -i PATH=/usr/bin:/bin:/opt/homebrew/bin \
    HOME="$RUN/home" TMPDIR="$RUN/tmp" XDG_CONFIG_HOME="$RUN/xdg/config" \
    XDG_DATA_HOME="$RUN/xdg/data" XDG_CACHE_HOME="$RUN/xdg/cache" XDG_STATE_HOME="$RUN/xdg/state" \
    TZ=UTC LANG=C.UTF-8 NO_PROXY="127.0.0.1,localhost,::1" no_proxy="127.0.0.1,localhost,::1" \
    STRICT_LOOP_RUN="$RUN" STRICT_LOOP_ORDER="$ORDER" \
    STRICT_LOOP_PLUGIN_DIR="$REPO/apps/gui/src-tauri/resources/opencode-strict-switch" \
    STRICT_LOOP_REPO="$REPO" ROUTER_BIN="$ROUTER_BIN" OPENCODE_PROBE_ROOT="$PROBE" \
    "$BUN_BIN" test --preload "$PROBE/probe-v4/preload.ts" \
      "$RUN/scene/strict-loop.test.ts" --timeout 90000; then
    STATUS=1
  fi
done
exit "$STATUS"
