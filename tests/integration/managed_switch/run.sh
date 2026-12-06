#!/bin/sh
# Product-integration acceptance runner for the managed OpenCode switch.
# Private run root, env -i, loopback-only, no real account or credential.
#
# The runner is fail-closed: a required positive target that is missing,
# BLOCKED or NOTPROVEN makes summary.json accepted:false and exits non-zero.
# Negative regressions are evidence, not acceptance.
set -eu
umask 077
BASE=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
REPO=$(CDPATH= cd -- "$BASE/../../.." && pwd -P)
SOURCE_ROOT=${MODELROUTER_OPENCODE_SOURCE_ROOT:-${XDG_CACHE_HOME:-$HOME/.cache}/sluice/opencode-sources}
S=${OPENCODE_FIXED_SOURCE:-$SOURCE_ROOT/opencode-v2.4.2}
P=${OPENCODE_PROBE_ROOT:-$SOURCE_ROOT/opencode-probe-v2.4.2}
PARENT=${MR_MANAGED_TMP:-/private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode}
BUN=${BUN_BIN:-/opt/homebrew/bin/bun}
OPENCODE_TAG=v2.4.2
OPENCODE_COMMIT=fc31a485317970bcf6be7b431a9830aaef875731

if [ ! -f "$S/packages/sdk/src/opencode.ts" ]; then
  echo "OPENCODE_FIXED_SOURCE is not the read-only OpenCode v2.4.2 source: $S" >&2
  exit 64
fi
if [ "$(git -C "$S" describe --tags --exact-match 2>/dev/null)" != "$OPENCODE_TAG" ]; then
  echo "OPENCODE_FIXED_SOURCE must be checked out at official tag $OPENCODE_TAG: $S" >&2
  exit 64
fi
if [ "$(git -C "$S" rev-parse HEAD 2>/dev/null)" != "$OPENCODE_COMMIT" ]; then
  echo "OPENCODE_FIXED_SOURCE tag $OPENCODE_TAG must point at $OPENCODE_COMMIT: $S" >&2
  exit 64
fi
if [ ! -d "$P/node_modules" ] || [ ! -f "$P/node_modules/@silvia-odwyer/photon-node/photon_rs_bg.wasm" ]; then
  echo "OPENCODE_PROBE_ROOT is not the read-only v2.4.2 dependency root: $P" >&2
  exit 64
fi

mkdir -p "$PARENT"
RUN=$(mktemp -d "$PARENT/managed-switch-e2-XXXXXXXX")
chmod 700 "$RUN"
mkdir -p "$RUN/node_modules" "$RUN/resource" "$RUN/evidence"

sh "$BASE/setup-mirror.sh" "$RUN" "$S" "$P"

# Copy the shipped product resource byte-for-byte into the run root. Its
# package.json lets the fixed config plugin loader resolve the directory.
cp -R "$REPO/apps/gui/src-tauri/resources/opencode-managed-switch/." "$RUN/resource/"
chmod -R u+rwX,go-rwx "$RUN/resource"
ln -sfn "$RUN/resource" "$RUN/node_modules/modelrouter-opencode-managed-switch"

if [ -z "${MR_MANAGED_ROUTER_BIN:-}" ]; then
  MR_MANAGED_ROUTER_BIN="$RUN/router"
  (
    cd "$REPO"
    export CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=26.0
    go run ./scripts/build-ffi --target "$(go env GOOS)/$(go env GOARCH)"
    go build -o "$MR_MANAGED_ROUTER_BIN" ./tests/integration/strict_loop/routerwrapper
  )
fi

python3 - "$REPO" "$RUN" "$S" <<'PY'
import hashlib, json, os, subprocess, sys
repo, run, source = sys.argv[1:4]

def sha(data):
    return hashlib.sha256(data).hexdigest()

def git(*args):
    return subprocess.run(["git", "-C", repo, *args], check=True, capture_output=True).stdout

def tree(root):
    files = {}
    for base, dirs, names in os.walk(root):
        dirs.sort()
        for name in sorted(names):
            path = os.path.join(base, name)
            rel = os.path.relpath(path, root)
            with open(path, "rb") as handle:
                files[rel] = sha(handle.read())
    aggregate = sha(json.dumps(files, sort_keys=True, separators=(",", ":")).encode())
    return files, aggregate

def file_hash(rel):
    with open(os.path.join(repo, rel), "rb") as handle:
        return sha(handle.read())

resource_files, resource_hash = tree(os.path.join(run, "resource"))
source_files, source_hash = tree(os.path.join(run, "opencode-src"))
shim_files, shim_hash = tree(os.path.join(repo, "tests/integration/managed_switch/leaf-shims"))
harness_files, harness_hash = tree(os.path.join(repo, "tests/integration/managed_switch"))
key_source = [
    "packages/sdk/src/opencode.ts",
    "packages/sdk/src/promise.ts",
    "packages/sdk/src/internal/host.ts",
    "packages/server/src/routes.ts",
    "packages/core/src/plugin/host.ts",
    "packages/core/src/config/plugin/source.ts",
    "packages/schema/src/session-event.ts",
    "packages/schema/src/session-message.ts",
    "packages/ai/src/effect.ts",
    "packages/ai/src/public.ts",
    "packages/ai/src/route/client.ts",
    "packages/ai/src/protocols/openai-responses.ts",
    "packages/core/src/plugin/provider/openai.ts",
    "packages/core/src/plugin/provider/chatgpt.ts",
]
key_hashes = {}
for rel in key_source:
    with open(os.path.join(source, rel), "rb") as handle:
        key_hashes[rel] = sha(handle.read())
key_product = [
    "apps/gui/src-tauri/src/opencode/managed.rs",
    "apps/gui/src/transport/managed.ts",
    "apps/gui/src/control/api/managed.ts",
    "apps/gui/src/control/api/schema.d.ts",
    "internal/app/managed_dispatch.go",
    "internal/control/managed_selection.go",
    "internal/control/managed_types.go",
    "internal/managedselection/types.go",
    "internal/managedselection/authority.go",
    "internal/session/router.go",
    "internal/app/serve.go",
    "internal/app/failover_dispatch.go",
    "tests/fixtures/managed-switch-rpc.json",
]
product_hashes = {}
for rel in key_product:
    path = os.path.join(repo, rel)
    if os.path.isfile(path):
        product_hashes[rel] = file_hash(rel)
untracked = git("ls-files", "--others", "--exclude-standard").decode().splitlines()
untracked_files = {}
for rel in sorted(untracked):
    path = os.path.join(repo, rel)
    if os.path.isfile(path):
        untracked_files[rel] = file_hash(rel)
untracked_manifest = sha(json.dumps(untracked_files, sort_keys=True, separators=(",", ":")).encode())
value = {
    "git": {
        "head": git("rev-parse", "HEAD").decode().strip(),
        "branch": git("rev-parse", "--abbrev-ref", "HEAD").decode().strip(),
        "statusSha256": sha(git("status", "--porcelain")),
        "diffHeadSha256": sha(git("diff", "HEAD")),
        "untrackedManifestSha256": untracked_manifest,
        "untrackedFiles": untracked_files,
    },
    "resource": {
        "root": "apps/gui/src-tauri/resources/opencode-managed-switch",
        "treeSha256": resource_hash,
        "files": resource_files,
    },
    "productKeyFiles": product_hashes,
    "harness": {
        "root": "tests/integration/managed_switch",
        "treeSha256": harness_hash,
        "files": harness_files,
    },
    "fixedOpencode": {
        "version": "2.4.2",
        "tag": "v2.4.2",
        "commit": "fc31a485317970bcf6be7b431a9830aaef875731",
        "sourceRoot": source,
        "sourceTreeSha256": source_hash,
        "keyFiles": key_hashes,
    },
    "leafShims": {"treeSha256": shim_hash, "files": shim_files},
    "run": run,
}
with open(os.path.join(run, "evidence", "identity.json"), "w") as handle:
    json.dump(value, handle, indent=2, sort_keys=True)
    handle.write("\n")
print(json.dumps({
    "resourceTreeSha256": resource_hash,
    "gitHead": value["git"]["head"],
    "diffHeadSha256": value["git"]["diffHeadSha256"],
    "untrackedManifestSha256": untracked_manifest,
    "harnessTreeSha256": harness_hash,
}))
PY

STATUS=0
run_file() {
  name=$1
  file=$2
  root="$RUN/$name"
  mkdir -p "$root/home" "$root/tmp" "$root/xdg/config" "$root/xdg/cache" "$root/xdg/data" "$root/xdg/state" "$root/cache" "$root/evidence"
  start=$(python3 -c 'import time;print(time.time())')
  set +e
  /usr/bin/env -i \
    PATH=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin \
    HOME="$root/home" \
    TMPDIR="$root/tmp" TEMP="$root/tmp" TMP="$root/tmp" \
    XDG_CONFIG_HOME="$root/xdg/config" XDG_CACHE_HOME="$root/xdg/cache" \
    XDG_DATA_HOME="$root/xdg/data" XDG_STATE_HOME="$root/xdg/state" \
    BUN_INSTALL_CACHE_DIR="$root/cache" BUN_RUNTIME_TRANSPILER_CACHE_PATH="$root/cache/transpile" \
    TZ=UTC LANG=C.UTF-8 \
    NO_PROXY="127.0.0.1,localhost,::1" no_proxy="127.0.0.1,localhost,::1" \
    NODE_PATH="$RUN/node_modules" \
    MR_MANAGED_RUN="$root" \
    MR_MANAGED_OPENCODE_SRC="$RUN/opencode-src" \
    MR_MANAGED_RESOURCE_DIR="$RUN/resource" \
    MR_MANAGED_ROUTER_BIN="$MR_MANAGED_ROUTER_BIN" \
    "$BUN" test "$BASE/$file" --timeout 120000 > "$RUN/evidence/$name.log" 2>&1
  code=$?
  set -e
  cat "$RUN/evidence/$name.log"
  end=$(python3 -c 'import time;print(time.time())')
  elapsed=$(python3 -c "print(round($end-$start,2))")
  pass=$(sed -nE 's/^ ([0-9]+) pass$/\1/p' "$RUN/evidence/$name.log" 2>/dev/null | tail -1)
  fail=$(sed -nE 's/^ ([0-9]+) fail$/\1/p' "$RUN/evidence/$name.log" 2>/dev/null | tail -1)
  skip=$(sed -nE 's/^ ([0-9]+) skip$/\1/p' "$RUN/evidence/$name.log" 2>/dev/null | tail -1)
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$file" "$code" "$elapsed" "$pass" "$fail" "$skip" | tee -a "$RUN/evidence/commands.tsv"
  [ "$code" -eq 0 ] || STATUS=1
}

run_unit() {
  name=resource-unit
  root="$RUN/$name"
  mkdir -p "$root/home" "$root/tmp" "$root/xdg/config" "$root/xdg/cache" "$root/xdg/data" "$root/xdg/state" "$root/cache" "$root/evidence"
  start=$(python3 -c 'import time;print(time.time())')
  set +e
  (cd "$REPO/apps/gui/src-tauri/resources/opencode-managed-switch" && umask 022 && /usr/bin/env -i \
    PATH=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin \
    HOME="$root/home" \
    TMPDIR="$root/tmp" TEMP="$root/tmp" TMP="$root/tmp" \
    XDG_CONFIG_HOME="$root/xdg/config" XDG_CACHE_HOME="$root/xdg/cache" \
    XDG_DATA_HOME="$root/xdg/data" XDG_STATE_HOME="$root/xdg/state" \
    BUN_INSTALL_CACHE_DIR="$root/cache" BUN_RUNTIME_TRANSPILER_CACHE_PATH="$root/cache/transpile" \
    TZ=UTC LANG=C.UTF-8 "$BUN" test > "$root/evidence/unit.log" 2>&1)
  code=$?
  set -e
  cat "$root/evidence/unit.log"
  end=$(python3 -c 'import time;print(time.time())')
  elapsed=$(python3 -c "print(round($end-$start,2))")
  pass=$(sed -nE 's/^ ([0-9]+) pass$/\1/p' "$root/evidence/unit.log" 2>/dev/null | tail -1)
  skip=$(sed -nE 's/^ ([0-9]+) skip$/\1/p' "$root/evidence/unit.log" 2>/dev/null | tail -1)
  fail=$(sed -nE 's/^ ([0-9]+) fail$/\1/p' "$root/evidence/unit.log" 2>/dev/null | tail -1)
  python3 - "$root" "$code" "$pass" "$skip" "$fail" <<'PY'
import json, sys
root, code, passed, skipped, failed = sys.argv[1:]
value = {
    "result": "PASS" if code == "0" else "FAIL",
    "required": True,
    "target": "resource.unit",
    "exitCode": int(code),
    "pass": int(passed or 0),
    "skip": int(skipped or 0),
    "fail": int(failed or 0),
    "note": "Shipped resource unit suite (Node/Bun). Covers the product's narrow source scenarios; it is not FullHost acceptance.",
}
with open(root + "/evidence/unit.json", "w") as handle:
    json.dump(value, handle, indent=2, sort_keys=True)
    handle.write("\n")
PY
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "resource-unit" "$code" "$elapsed" "$pass" "$fail" "$skip" | tee -a "$RUN/evidence/commands.tsv"
  [ "$code" -eq 0 ] || STATUS=1
}

run_file product product.test.ts
run_file history history.test.ts
run_file core core.test.ts
run_file lifecycle lifecycle.test.ts
run_file native-rpc native-rpc.test.ts
run_file config-entry config-entry.test.ts
run_file observer observer.test.ts
run_file queue queue.test.ts
run_file notproven notproven.test.ts
run_unit

set +e
python3 - "$RUN" <<'PY'
import glob, json, os, sys
run = sys.argv[1]
items = []
for path in sorted(glob.glob(os.path.join(run, "*", "evidence", "*.json"))):
    try:
        value = json.load(open(path))
    except Exception:
        continue
    if not isinstance(value, dict) or "result" not in value:
        continue
    network = value.get("network") if isinstance(value.get("network"), dict) else {}
    items.append({
        "file": os.path.relpath(path, run),
        "result": value.get("result"),
        "target": value.get("target"),
        "required": value.get("required") is True,
        "reason": value.get("reason"),
        "test": value.get("item"),
        "leafTraps": value.get("leafTraps") if isinstance(value.get("leafTraps"), int) else 0,
        "networkViolations": len(network.get("violations", [])) if isinstance(network.get("violations"), list) else 0,
        "notProvenItems": [entry.get("target") for entry in value.get("items", [])] if isinstance(value.get("items"), list) else [],
    })

commands = []
if os.path.exists(os.path.join(run, "evidence", "commands.tsv")):
    for line in open(os.path.join(run, "evidence", "commands.tsv")).read().splitlines():
        parts = line.split("\t")
        if len(parts) >= 3:
            commands.append({
                "file": parts[0],
                "exit": int(parts[1]),
                "seconds": float(parts[2]),
                "pass": int(parts[3]) if len(parts) > 3 and parts[3].isdigit() else None,
                "fail": int(parts[4]) if len(parts) > 4 and parts[4].isdigit() else None,
                "skip": int(parts[5]) if len(parts) > 5 and parts[5].isdigit() else None,
            })

required = [item for item in items if item["required"]]
required_pass = sorted({item["target"] for item in required if str(item["result"]).startswith("PASS")})
required_blocked = sorted({item["target"] for item in required if not str(item["result"]).startswith("PASS")})
expected_required = [
    "api.default-responses.tool-continuation",
    "core.api-bound-state-reject",
    "core.api-edge",
    "core.auth-separation",
    "core.revoke",
    "core.subscription-lease",
    "history.rebuild.credential-generation",
    "history.rebuild.mixed-api-subscription",
    "history.rebuild.old-provenance-unavailable",
    "history.rebuild.subscription-to-api",
    "history.rebuild.subscription-to-subscription",
    "host.single-product",
    "lifecycle.old-epoch-cap",
    "native.config.directory",
    "native.rpc.live",
    "native.rpc.refusals",
    "oauth.three-methods-identify",
    "observer.tool-continuation",
    "observer.user-turn-closure",
    "queue.aab.api-to-subscription",
    "queue.aab.api-to-subscription.queue-select",
    "queue.aab.subscription-to-api",
    "queue.aab.subscription-to-api.queue-select",
    "resource.unit",
    "safety.leaf-and-network",
    "subscription.method.chatgpt-browser.tool-continuation",
    "subscription.method.chatgpt-headless.tool-continuation",
    "subscription.method.chatgpt-token-sharing.tool-continuation",
]
manifest_missing = sorted(set(expected_required) - set(required_pass))
required_blocked = sorted(set(required_blocked) | set(manifest_missing))
blocked = [item for item in items if str(item["result"]).startswith("BLOCKED")]
not_proven = sorted({target for item in items if str(item["result"]).startswith("NOTPROVEN") for target in item["notProvenItems"]})
failed = [item for item in items if str(item["result"]).startswith("FAIL")]
leaf_traps = sum(item["leafTraps"] for item in items)
network_violations = sum(item["networkViolations"] for item in items)
commands_failed = [command for command in commands if command["exit"] != 0]
accepted = not required_blocked and not failed and not commands_failed and leaf_traps == 0 and network_violations == 0
summary = {
    "accepted": accepted,
    "requiredPass": required_pass,
    "requiredBlocked": required_blocked,
    "manifestMissing": manifest_missing,
    "blocked": [
        {"target": item["target"], "file": item["file"], "result": item["result"], "reason": item["reason"]}
        for item in blocked
    ],
    "notProven": not_proven,
    "failed": [{"target": item["target"], "file": item["file"], "result": item["result"]} for item in failed],
    "leafTraps": leaf_traps,
    "networkViolations": network_violations,
    "commands": commands,
    "evidence": items,
}
with open(os.path.join(run, "evidence", "summary.json"), "w") as handle:
    json.dump(summary, handle, indent=2, sort_keys=True)
    handle.write("\n")
print(json.dumps({
    "accepted": accepted,
    "requiredPass": len(required_pass),
    "requiredBlocked": required_blocked,
    "manifestMissing": manifest_missing,
    "notProven": not_proven,
    "blocked": [item["target"] for item in blocked],
    "leafTraps": leaf_traps,
    "networkViolations": network_violations,
    "commandsFailed": len(commands_failed),
}))
sys.exit(0 if accepted else 1)
PY
SUMMARY_CODE=$?
set -e
if [ "$SUMMARY_CODE" -ne 0 ]; then STATUS=1; fi

echo "RUN=$RUN"
exit "$STATUS"
