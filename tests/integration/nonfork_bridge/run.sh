#!/bin/sh
# Offline non-fork prototype: real OpenCode 2.2.5 loader/Runner/Inbox/SQLite,
# a real loopback bridge, and the real Go Router strict API branch.
#
# Required:
#   OPENCODE_PROBE_ROOT  read-only probe tree with node_modules, probe/,
#                        probe-v3/ and probe-v4/preload.ts
# Optional:
#   NONFORK_BRIDGE_TMP   parent for run roots (default: ${TMPDIR:-/tmp}/opencode)
#   NONFORK_BRIDGE_SCENARIOS  comma-separated scenario labels for a focused run
#   ROUTER_BIN           prebuilt wrapper binary (otherwise go build is run)
set -u
umask 077
BASE=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
REPO=$(CDPATH= cd -- "$BASE/../../.." && pwd -P)
PROBE=${OPENCODE_PROBE_ROOT:-}
if [ -z "$PROBE" ] || [ ! -d "$PROBE/node_modules" ] || [ ! -f "$PROBE/probe-v4/preload.ts" ]; then
  echo "OPENCODE_PROBE_ROOT must point at the read-only probe tree" >&2
  exit 64
fi
if [ ! -d "$PROBE/opencode-9bbb8ce18c80f099e0e448775f59d965ead40a21" ]; then
  echo "OPENCODE_PROBE_ROOT does not contain the fixed OpenCode 2.2.5 source" >&2
  exit 64
fi
TMP=${NONFORK_BRIDGE_TMP:-${TMPDIR:-/tmp}/opencode}
mkdir -p "$TMP"
RUN=$(mktemp -d "$TMP/nonfork-bridge-XXXXXXXX")
echo "$RUN"
mkdir -p "$RUN/scene/nonfork_bridge" "$RUN/home" "$RUN/tmp" "$RUN/xdg/config" "$RUN/xdg/data" "$RUN/xdg/cache" "$RUN/xdg/state" "$RUN/project" "$RUN/bun-cache/transpile"
ln -s "$PROBE/node_modules" "$RUN/node_modules"
ln -s "$PROBE/probe" "$RUN/probe"
ln -s "$PROBE/probe-v3" "$RUN/probe-v3"
ln -s "$PROBE/probe-v4" "$RUN/probe-v4"
for file in "$BASE"/*.ts; do
  cp "$file" "$RUN/scene/nonfork_bridge/"
done
: > "$RUN/commands.tsv"
BUILD_CODE=0
BUILD_SECONDS=0
BUILD_COMMAND=""
if [ -z "${ROUTER_BIN:-}" ]; then
  ROUTER_BIN="$RUN/router"
  BUILD_COMMAND="go run ./scripts/build-ffi --target <host> && go build -o $ROUTER_BIN ./tests/integration/strict_loop/routerwrapper"
  BUILD_START=$(date +%s)
  (
    cd "$REPO" || exit
    export CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=26.0
    go run ./scripts/build-ffi --target "$(go env GOOS)/$(go env GOARCH)" &&
      go build -o "$ROUTER_BIN" ./tests/integration/strict_loop/routerwrapper
  ) || BUILD_CODE=$?
  BUILD_SECONDS=$(( $(date +%s) - BUILD_START ))
  printf 'router-build\t%s\t%s\t%s\n' "$BUILD_CODE" "$BUILD_SECONDS" "$BUILD_COMMAND" >> "$RUN/commands.tsv"
  if [ "$BUILD_CODE" -ne 0 ]; then
    echo "failed to build the real Router wrapper" >&2
    exit 70
  fi
fi
BUN_BIN=${BUN_BIN:-$(command -v bun || true)}
if [ -z "$BUN_BIN" ]; then BUN_BIN=/opt/homebrew/bin/bun; fi
PYTHON=${PYTHON:-$(command -v python3 || true)}
if [ -z "$PYTHON" ]; then
  echo "python3 is required for the run summary" >&2
  exit 69
fi

"$PYTHON" - "$REPO" "$PROBE" "$RUN" "$BASE" "$ROUTER_BIN" <<'PY'
import hashlib, json, os, subprocess, sys
repo, probe, run, base, router_bin = sys.argv[1:6]
files = []
for name in sorted(os.listdir(base)):
    if not name.endswith((".ts", ".sh", ".md")):
        continue
    path = os.path.join(base, name)
    files.append({"name": name, "sha256": hashlib.sha256(open(path, "rb").read()).hexdigest()})
try:
    commit = subprocess.check_output(["git", "-C", repo, "rev-parse", "HEAD"], text=True).strip()
    branch = subprocess.check_output(["git", "-C", repo, "branch", "--show-current"], text=True).strip()
except Exception:
    commit, branch = "unknown", "unknown"
fixed = os.path.join(probe, "opencode-9bbb8ce18c80f099e0e448775f59d965ead40a21")
identity = {
    "base_commit": commit,
    "branch": branch,
    "probe_root": probe,
    "fixed_source": fixed,
    "fixed_source_package": os.path.join(fixed, "packages/ai/package.json"),
    "files": files,
    "router_bin": router_bin,
}
json.dump(identity, open(os.path.join(run, "source-identity.json"), "w"), indent=2)
PY

STATUS=0
run() {
  NAME=$1
  shift
  START=$(date +%s)
  /usr/bin/env -i \
    PATH=/usr/bin:/bin:/opt/homebrew/bin \
    HOME="$RUN/home" TMPDIR="$RUN/tmp" TEMP="$RUN/tmp" TMP="$RUN/tmp" \
    XDG_CONFIG_HOME="$RUN/xdg/config" XDG_DATA_HOME="$RUN/xdg/data" \
    XDG_CACHE_HOME="$RUN/xdg/cache" XDG_STATE_HOME="$RUN/xdg/state" \
    BUN_INSTALL_CACHE_DIR="$RUN/bun-cache" BUN_RUNTIME_TRANSPILER_CACHE_PATH="$RUN/bun-cache/transpile" \
    TZ=UTC LANG=C.UTF-8 NO_PROXY="127.0.0.1,localhost,::1" no_proxy="127.0.0.1,localhost,::1" \
    NONFORK_BRIDGE_RUN="$RUN" NONFORK_BRIDGE_TMP="$TMP" ROUTER_BIN="$ROUTER_BIN" \
    OPENCODE_PROBE_ROOT="$PROBE" \
    "$@" > "$RUN/$NAME.log" 2>&1
  CODE=$?
  END=$(date +%s)
  printf '%s\t%s\t%s\t%s\n' "$NAME" "$CODE" "$((END - START))" "$*" >> "$RUN/commands.tsv"
  if [ "$CODE" -ne 0 ]; then STATUS=1; fi
}

run profiles "$BUN_BIN" test --preload "$RUN/probe-v4/preload.ts" "$RUN/scene/nonfork_bridge/profiles.test.ts" --timeout 30000
run unit "$BUN_BIN" test --preload "$RUN/probe-v4/preload.ts" "$RUN/scene/nonfork_bridge/unit.test.ts" --timeout 30000
run scenario "$BUN_BIN" test --preload "$RUN/probe-v4/preload.ts" "$RUN/scene/nonfork_bridge/scenario.test.ts" --timeout 90000

"$PYTHON" - "$RUN" "$STATUS" <<'PY'
import json, os, re, sys
run, status = sys.argv[1], int(sys.argv[2])
commands = []
for line in open(os.path.join(run, "commands.tsv")):
    name, code, seconds, command = line.rstrip("\n").split("\t", 3)
    log_path = os.path.join(run, f"{name}.log")
    text = open(log_path, errors="replace").read() if os.path.exists(log_path) else ""
    pass_matches = re.findall(r"(\d+) pass", text)
    fail_matches = re.findall(r"(\d+) fail", text)
    commands.append({
        "name": name,
        "exit": int(code),
        "seconds": int(seconds),
        "command": command,
        "log": log_path,
        "tests_pass": int(pass_matches[-1]) if pass_matches else None,
        "tests_fail": int(fail_matches[-1]) if fail_matches else None,
    })
report = None
path = os.path.join(run, "harness-report.json")
if os.path.exists(path):
    report = json.load(open(path))
summary = {
    "status": "pass" if status == 0 and (report is None or report.get("ok") is True) else "fail",
    "exit_code": status,
    "source_identity": json.load(open(os.path.join(run, "source-identity.json"))),
    "commands": commands,
    "report": path if report is not None else None,
    "scenarios": [
        {
            "label": item["label"],
            "kind": item["kind"],
            "failure": item.get("failure"),
            "error": item.get("error"),
            "model": item.get("model"),
            "wire": [{"server": entry["server"], "account": entry["account"], "model": entry["model"], "session_id": entry.get("sessionID"), "body": entry["body"], "bridge_auth_header": entry["bridgeAuthHeader"], "binding_header": entry["bindingHeader"]} for entry in item["wire"]],
            "resolver": item["resolver"],
            "bridge": item["bridge"],
            "events": item["events"],
            "trace": item.get("trace", []),
        }
        for item in (report or {}).get("scenarios", [])
    ],
    "trap_loads": (report or {}).get("trapLoads"),
}
json.dump(summary, open(os.path.join(run, "summary.json"), "w"), indent=2)
PY

echo "status=$([ "$STATUS" -eq 0 ] && echo pass || echo fail)"
echo "summary=$RUN/summary.json"
exit "$STATUS"
