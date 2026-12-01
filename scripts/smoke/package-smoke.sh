#!/usr/bin/env bash
# T17 native package smoke. It runs ONLY the bytes of an extracted package with
# a minimal, allowlisted PATH that excludes Bun, Node and Go, then proves those
# runtimes are unresolved before claiming runtime_required=false.
#
# It is deliberately reusable: the release workflow calls it for the provisional
# archive and again for the rewritten final PASS archive, so the bytes that are
# uploaded are the bytes that were executed.
#
# Usage: scripts/smoke/package-smoke.sh <archive.tar.gz> <expected-version>
#        scripts/smoke/package-smoke.sh --preflight-optin
#
# Environment:
#   ROUTER_SMOKE_PATH              Optional explicit toolbox PATH (still checked fail-closed)
#   ROUTER_SMOKE_PRIVACY_VM_OPTIN  1 to allow account-container writes
#   ROUTER_SMOKE_SOURCE_IDENTITY   One-time identity minted for this run
#
# The shipping Core trusts only the OS account's application container for its
# privacy state, never a HOME override. This harness therefore writes one
# exclusive state directory there, but only after the explicit opt-in and only
# when the actual source is disposable: a one-time Tart guest that shows
# read-only macOS virtualization evidence, or a github-hosted Linux/macOS
# runner. The marker records the source, guest, account and home; it is an
# opt-in record, not evidence, so every write re-checks the live source first.
# `--preflight-optin` runs the same embedded helper to create that marker. A
# local Mac, a persistent real account or a self-hosted runner never qualifies,
# and without a valid source the script exits 77 (SMOKE_NOT_RUN) before writing.
set -euo pipefail
# The run/config/state root deliberately contains a space and CJK. Build a
# toolbox rather than exposing all of /usr/bin, which can contain Node on CI.
# Both provisional and final calls use this same isolated setup.
WORK="$(mktemp -d "${TMPDIR:-/tmp}/router package 测试.XXXXXX")"
# This run's exclusive state stays empty until the guard below allocates it and
# succeeds. A value inherited from a caller, a parent shell or another smoke's
# trap must never reach cleanup: that directory belongs to a different run.
PRIVACY_STATE=""
cleanup() {
  if [ -n "${FAKE_PID:-}" ]; then kill "$FAKE_PID" 2>/dev/null || true; wait "$FAKE_PID" 2>/dev/null || true; fi
  # Remove only the exclusive state directory this run allocated. The helper
  # re-derives the OS account container and refuses any other path; the
  # pre-existing container and its other children are never touched.
  if [ -n "${PRIVACY_STATE:-}" ] && [ -n "${PYTHON:-}" ] && [ -f "${WORK:-}/privacy_state.py" ]; then
    clean_python "$WORK/privacy_state.py" --cleanup "$PRIVACY_STATE" \
      || echo "package-smoke: privacy state cleanup was refused" >&2
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT
STRIPPED="${ROUTER_SMOKE_PATH:-$WORK/tools}"
if [ -z "${ROUTER_SMOKE_PATH:-}" ]; then
  mkdir "$STRIPPED"
  # Only utilities used by clean children; script itself is invoked absolutely.
  for tool in sh curl python3 cat; do
    source="$(PATH=/usr/bin:/bin command -v "$tool")"
    test -x "$source"
    ln -s "$source" "$STRIPPED/$tool"
  done
fi
# Resolve the one toolbox interpreter (python3) from the same allowlisted PATH
# the artifact is executed with, then invoke that exact absolute executable for
# every helper so no ambient unrestricted PATH is consulted.
PYTHON="$(env -i PATH="$STRIPPED" sh -c 'command -v python3' 2>/dev/null || true)"
if [ -z "$PYTHON" ] || [ ! -x "$PYTHON" ]; then
  echo "package-smoke: python3 is not resolvable on the stripped PATH" >&2
  exit 1
fi
# Run every Python helper through the same clean environment the artifact sees:
# stripped PATH and an isolated HOME, so no PYTHONPATH or other ambient variable
# can influence a helper.
clean_python() { env -i PATH="$STRIPPED" HOME="$WORK/home" "$PYTHON" "$@"; }
# The privacy guard needs the explicit authorization variables plus the
# read-only source markers the runner itself provides; every other ambient
# variable is still removed like every other helper.
privacy_python() {
  env -i PATH="$STRIPPED" HOME="$WORK/home" \
    ROUTER_SMOKE_PRIVACY_VM_OPTIN="${ROUTER_SMOKE_PRIVACY_VM_OPTIN:-}" \
    ROUTER_SMOKE_SOURCE_IDENTITY="${ROUTER_SMOKE_SOURCE_IDENTITY:-}" \
    TART_CI="${TART_CI:-}" \
    GITHUB_ACTIONS="${GITHUB_ACTIONS:-}" \
    RUNNER_ENVIRONMENT="${RUNNER_ENVIRONMENT:-}" \
    RUNNER_OS="${RUNNER_OS:-}" \
    "$PYTHON" "$@"
}

cat > "$WORK/privacy_state.py" <<'PY'
# Privacy state guard
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile

try:
    import pwd
except ImportError:  # Windows test import; main() reports NOT_RUN instead.
    pwd = None

MARKER_NAME = ".package-smoke-vm-optin.json"
STATE_PREFIX = "package smoke 测试-"
NOT_RUN = 77
MARKER_FIELDS = {"schema_version", "kind", "source", "guest", "account", "home", "container"}
SOURCE_GITHUB_HOSTED = "github-hosted"
SOURCE_TART_GUEST = "tart-guest"


class GuardError(Exception):
    def __init__(self, message, code=NOT_RUN):
        super().__init__(message)
        self.code = code


def _refuse(message):
    raise GuardError(message)


def _uid():
    # Match Go's user.Current(), which resolves the real uid account, not euid.
    return os.getuid() if hasattr(os, "getuid") else None


def application_container(account_home, platform_name):
    if not os.path.isabs(account_home) or os.path.normpath(account_home) != account_home:
        _refuse("the OS account home is not a clean absolute path")
    if platform_name == "darwin":
        parts = ("Library", "Application Support", "Sluice")
    elif platform_name.startswith("linux"):
        parts = (".local", "state", "sluice")
    else:
        raise GuardError("unsupported platform %r for the privacy state container" % (platform_name,))
    return os.path.join(account_home, *parts)


def _directory(path, exact_private=False):
    info = os.lstat(path)
    if stat.S_ISLNK(info.st_mode) or not stat.S_ISDIR(info.st_mode):
        _refuse("privacy container path is not a real directory")
    uid = _uid()
    if uid is not None and info.st_uid != uid:
        _refuse("privacy container path is not owned by the current account")
    if exact_private and stat.S_IMODE(info.st_mode) != 0o700:
        _refuse("the privacy application container must be mode 0700")
    return info


def virtual_machine(platform_name):
    # Read-only kernel evidence, never a forgeable environment string. This is
    # true inside a one-time Tart guest and false on a developer's own Mac.
    if platform_name != "darwin":
        return False
    try:
        result = subprocess.run(
            ["/usr/sbin/sysctl", "-n", "kern.hv_vmm_present"],
            capture_output=True, timeout=10, check=False)
    except (OSError, subprocess.SubprocessError):
        return False
    return result.returncode == 0 and result.stdout.strip() == b"1"


def source_kind(platform_name, environ):
    # Only a disposable source may receive the account-container state: a
    # one-time Tart guest (task identity plus read-only VM evidence) or a
    # github-hosted runner whose OS matches the actual host. A persistent real
    # account, the developer's own Mac and self-hosted runners are excluded.
    if environ.get("TART_CI", "") == "1":
        if platform_name != "darwin" or not virtual_machine(platform_name):
            _refuse("a one-time Tart guest must show read-only macOS virtualization evidence")
        return SOURCE_TART_GUEST
    if environ.get("GITHUB_ACTIONS", "") or environ.get("RUNNER_ENVIRONMENT", ""):
        if environ.get("RUNNER_ENVIRONMENT", "") != SOURCE_GITHUB_HOSTED:
            _refuse("only a github-hosted runner may write; self-hosted and local machines are excluded")
        if environ.get("GITHUB_ACTIONS", "") != "true":
            _refuse("a github-hosted runner must set GITHUB_ACTIONS=true")
        runner_os = environ.get("RUNNER_OS", "")
        if ((runner_os == "macOS" and platform_name == "darwin")
                or (runner_os == "Linux" and platform_name.startswith("linux"))):
            return SOURCE_GITHUB_HOSTED
        _refuse("the github-hosted runner OS must match the actual macOS or Linux host")
    _refuse("privacy state writes require a one-time Tart guest or a github-hosted runner")


def source_identity(environ):
    identity = environ.get("ROUTER_SMOKE_SOURCE_IDENTITY", "")
    if (not identity or len(identity) > 200
            or "\x00" in identity or "\n" in identity or "\r" in identity):
        raise GuardError("privacy state writes require the confirmed one-time source identity")
    return identity


def _read_marker(container, account_user, account_home, source, environ):
    optin = environ.get("ROUTER_SMOKE_PRIVACY_VM_OPTIN", "")
    guest = source_identity(environ)
    if optin != "1":
        raise GuardError("privacy state writes require ROUTER_SMOKE_PRIVACY_VM_OPTIN=1")
    path = os.path.join(container, MARKER_NAME)
    try:
        descriptor = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
    except OSError:
        raise GuardError("the preflight privacy opt-in marker is missing or unreadable") from None
    try:
        info = os.fstat(descriptor)
        uid = _uid()
        if (not stat.S_ISREG(info.st_mode) or (uid is not None and info.st_uid != uid)
                or stat.S_IMODE(info.st_mode) != 0o600 or info.st_size > 4096):
            _refuse("the preflight privacy opt-in marker is not a private regular file")
        raw = os.read(descriptor, 4097)
    finally:
        os.close(descriptor)
    if len(raw) > 4096:
        _refuse("the preflight privacy opt-in marker is too large")

    def unique(pairs):
        result = {}
        for key, value in pairs:
            if key in result:
                raise ValueError()
            result[key] = value
        return result

    def reject(_value):
        raise ValueError()

    try:
        marker = json.loads(raw.decode("utf-8"), object_pairs_hook=unique, parse_constant=reject)
    except (ValueError, UnicodeDecodeError):
        _refuse("the preflight privacy opt-in marker is not strict JSON")
    if type(marker) is not dict or set(marker) != MARKER_FIELDS:
        _refuse("the preflight privacy opt-in marker has an unexpected shape")
    if (type(marker["schema_version"]) is not int or marker["schema_version"] != 1
            or marker["kind"] != "one_time_privacy_smoke"
            or marker["source"] != source
            or type(marker["guest"]) is not str or marker["guest"] != guest
            or marker["account"] != account_user
            or marker["home"] != account_home
            or marker["container"] != container):
        _refuse("the preflight privacy opt-in marker does not authorize this source, account, home or guest")


def _ensure_container(account_home, container):
    # Create only missing children with mode 0700; an existing container or
    # ancestor is verified, never chmodded or replaced.
    _directory(account_home)
    relative = os.path.relpath(container, account_home)
    current = account_home
    for part in relative.split(os.sep):
        current = os.path.join(current, part)
        try:
            os.mkdir(current, 0o700)
        except FileExistsError:
            pass
        else:
            os.chmod(current, 0o700)
        _directory(current, exact_private=current == container)


def preflight_optin(account_home, account_user, platform_name, environ):
    if environ.get("ROUTER_SMOKE_PRIVACY_VM_OPTIN", "") != "1":
        raise GuardError("creating the opt-in marker requires ROUTER_SMOKE_PRIVACY_VM_OPTIN=1")
    source = source_kind(platform_name, environ)
    identity = source_identity(environ)
    container = application_container(account_home, platform_name)
    _ensure_container(account_home, container)
    marker = {
        "schema_version": 1,
        "kind": "one_time_privacy_smoke",
        "source": source,
        "guest": identity,
        "account": account_user,
        "home": account_home,
        "container": container,
    }
    payload = json.dumps(marker, sort_keys=True, separators=(",", ":")).encode("utf-8") + b"\n"
    path = os.path.join(container, MARKER_NAME)
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0)
    try:
        descriptor = os.open(path, flags, 0o600)
    except FileExistsError:
        raise GuardError("the one-time privacy opt-in marker already exists") from None
    try:
        try:
            os.write(descriptor, payload)
            os.fsync(descriptor)
        finally:
            os.close(descriptor)
        os.chmod(path, 0o600)
    except OSError:
        # Never leave a partial one-time marker that would block a clean retry.
        try:
            os.unlink(path)
        except OSError:
            pass
        raise


def guard_state(account_home, account_user, platform_name, environ):
    if environ.get("ROUTER_SMOKE_PRIVACY_VM_OPTIN", "") != "1":
        raise GuardError("privacy state writes require ROUTER_SMOKE_PRIVACY_VM_OPTIN=1")
    # Re-verify the disposable source on every write, before the marker is even
    # read, so an opt-in marker is never mistaken for VM or hosted evidence.
    source = source_kind(platform_name, environ)
    container = application_container(account_home, platform_name)
    _directory(account_home)
    relative = os.path.relpath(container, account_home)
    current = account_home
    for part in relative.split(os.sep)[:-1]:
        current = os.path.join(current, part)
        _directory(current)
    _directory(container, exact_private=True)
    _read_marker(container, account_user, account_home, source, environ)
    state = tempfile.mkdtemp(prefix=STATE_PREFIX, dir=container)
    os.chmod(state, 0o700)
    _directory(state, exact_private=True)
    return state


def cleanup_state(state, account_home, platform_name):
    container = application_container(account_home, platform_name)
    if not os.path.isabs(state) or os.path.normpath(state) != state:
        raise GuardError("refusing to clean a non-canonical state path", 1)
    if os.path.dirname(state) != container:
        raise GuardError("refusing to clean a state path outside the account container", 1)
    if not os.path.basename(state).startswith(STATE_PREFIX):
        raise GuardError("refusing to clean a directory this smoke did not create", 1)
    try:
        info = os.lstat(state)
    except FileNotFoundError:
        return
    uid = _uid()
    if (stat.S_ISLNK(info.st_mode) or not stat.S_ISDIR(info.st_mode)
            or (uid is not None and info.st_uid != uid)):
        raise GuardError("refusing to clean an unexpected state object", 1)
    _directory(container, exact_private=True)
    shutil.rmtree(state)


def _report(error):
    prefix = "SMOKE_NOT_RUN" if error.code == NOT_RUN else "privacy state refused"
    sys.stderr.write("package-smoke: %s: %s\n" % (prefix, error))
    return error.code


def main():
    if pwd is None or not hasattr(os, "getuid"):
        sys.stderr.write("package-smoke: SMOKE_NOT_RUN: a POSIX account database is required\n")
        return NOT_RUN
    try:
        account = pwd.getpwuid(os.getuid())
    except KeyError:
        sys.stderr.write("package-smoke: SMOKE_NOT_RUN: the OS account is not in the local database\n")
        return NOT_RUN
    if len(sys.argv) == 3 and sys.argv[1] == "--cleanup":
        try:
            cleanup_state(sys.argv[2], account.pw_dir, sys.platform)
        except GuardError as error:
            sys.stderr.write("package-smoke: privacy state cleanup refused: %s\n" % error)
            return 1
        except OSError:
            sys.stderr.write("package-smoke: privacy state cleanup failed\n")
            return 1
        return 0
    if len(sys.argv) == 2 and sys.argv[1] == "--preflight":
        try:
            preflight_optin(account.pw_dir, account.pw_name, sys.platform, os.environ)
        except GuardError as error:
            return _report(error)
        except OSError:
            sys.stderr.write("package-smoke: SMOKE_NOT_RUN: the privacy opt-in marker could not be created\n")
            return NOT_RUN
        print("privacy opt-in marker created")
        return 0
    if len(sys.argv) != 1:
        sys.stderr.write("usage: privacy_state.py [--preflight | --cleanup STATE]\n")
        return 1
    try:
        state = guard_state(account.pw_dir, account.pw_name, sys.platform, os.environ)
    except GuardError as error:
        return _report(error)
    except OSError:
        sys.stderr.write("package-smoke: SMOKE_NOT_RUN: privacy state allocation failed\n")
        return NOT_RUN
    print(state)
    return 0


if __name__ == "__main__":
    sys.exit(main())
PY

# A caller that already checked the disposable source (a one-time Tart guest or
# a github-hosted runner) creates the one-time opt-in marker before the first
# package smoke. The smoke itself re-checks the source before it writes.
if [ "${1:-}" = "--preflight-optin" ]; then
  shift
  if [ "$#" -ne 0 ]; then
    echo "usage: package-smoke.sh --preflight-optin" >&2
    exit 2
  fi
  privacy_python "$WORK/privacy_state.py" --preflight
  exit $?
fi

ARCHIVE_ARG="${1:?usage: package-smoke.sh <archive.tar.gz> <expected-version>}"
VERSION="${2:?usage: package-smoke.sh <archive.tar.gz> <expected-version>}"
ARCHIVE="$(cd "$(dirname "$ARCHIVE_ARG")" && pwd)/$(basename "$ARCHIVE_ARG")"

if [ ! -f "$ARCHIVE" ]; then
  echo "package-smoke: archive not found: $ARCHIVE" >&2
  exit 1
fi

mkdir -p "$WORK/home" "$WORK/extract"
chmod 700 "$WORK" "$WORK/home"
tar -xzf "$ARCHIVE" -C "$WORK/extract"
ROOT=""
for candidate in "$WORK"/extract/*; do
  [ -e "$candidate" ] || continue
  if [ -n "$ROOT" ]; then
    echo "package-smoke: archive has more than one top-level entry" >&2
    exit 1
  fi
  ROOT="$candidate"
done
if [ -z "$ROOT" ] || [ ! -d "$ROOT" ]; then
  echo "package-smoke: archive has no single top-level directory" >&2
  exit 1
fi
test -x "$ROOT/sluice"
test -x "$ROOT/router-tui"

clean() { env -i PATH="$STRIPPED" HOME="$WORK/home" ROUTER_TEST_INSTANCE=1 SMOKE_A_KEY="smoke-a" SMOKE_B_KEY="smoke-b" "$@"; }

# Bounded, portable stop of an owned background Core: SIGTERM, then poll for at
# most STOP_BOUND_TICKS * 0.2s with kill -0, then SIGKILL that owned pid only.
# This keeps a hung Core from holding the generated-secret run root until the CI
# deadline while never touching an unrelated process. Portable across bash 3.2 and
# BSD: it relies only on kill/sleep/wait, not on GNU-only timer binaries or the
# bash-5-only job-wait extension. The bound is a fixed production constant, not a
# loose environment knob.
#
# When the bound is reached it does NOT wait for the killed child: a task stuck in
# uninterruptible sleep ignores SIGKILL until its kernel call returns, so waiting
# could still block the caller's trap cleanup of the secret run root. It marks
# STOP_STATUS=137 and STOP_TIMED_OUT=1 and returns at once. A child that
# terminated before the bound is waited on as before, preserving its status.
STOP_BOUND_TICKS=150
stop_owned() {
  stop_owned_pid="$1"
  stop_owned_n=0
  STOP_TIMED_OUT=0
  STOP_STATUS=0
  kill -TERM "$stop_owned_pid" 2>/dev/null || true
  while kill -0 "$stop_owned_pid" 2>/dev/null; do
    if [ "$stop_owned_n" -ge "$STOP_BOUND_TICKS" ]; then
      kill -KILL "$stop_owned_pid" 2>/dev/null || true
      STOP_STATUS=137
      STOP_TIMED_OUT=1
      return 0
    fi
    stop_owned_n=$((stop_owned_n + 1))
    sleep 0.2
  done
  if wait "$stop_owned_pid" 2>/dev/null; then
    STOP_STATUS=0
  else
    STOP_STATUS=$?
  fi
  return 0
}

# Explicitly prove no development runtime is resolvable on the stripped PATH
# before any runtime-free claim is made.
if env -i PATH="$STRIPPED" sh -c 'command -v bun >/dev/null 2>&1 || command -v node >/dev/null 2>&1 || command -v go >/dev/null 2>&1'; then
  echo "package-smoke: a development runtime leaked into the stripped PATH" >&2
  exit 1
fi

echo "== version =="
clean "$ROOT/sluice" version | tee "$WORK/version.log"
grep -q "sluice ${VERSION} " "$WORK/version.log"

# The shipping Core resolves its privacy container from the OS account database,
# not HOME. Allocate one exclusive state directory below that container only
# after re-verifying the disposable source, the actual account binding and a
# private `--preflight-optin` marker. Tests import these pure helpers with
# synthetic paths; main() is the only code that consults the real account
# database or filesystem.
echo "== privacy state (one-time VM opt-in) =="
PRIVACY_STATE="$(privacy_python "$WORK/privacy_state.py")"
if [ -z "$PRIVACY_STATE" ] || [ ! -d "$PRIVACY_STATE" ]; then
  echo "package-smoke: privacy state guard produced no private state directory" >&2
  exit 1
fi

echo "== init =="
clean "$ROOT/sluice" --config "$WORK/config.toml" --state-dir "$PRIVACY_STATE" init
cat > "$WORK/config.toml" <<CFG
schema_version = 4

[server]
data_addr = "127.0.0.1:18787"
control_addr = "127.0.0.1:18788"

CFG
# Schema 4 keeps providers/links and managed-local credentials in router.json.
cat > "$PRIVACY_STATE/router.json" <<'JSON'
{"version":1,"models":[{"id":"same-model","context_limit":8192,"output_limit":1024}],"providers":[{"id":"a","preset":null,"base_url":"http://127.0.0.1:18881/v1","auth":{"type":"env","env":"SMOKE_A_KEY"},"models":[{"model":"same-model","upstream":"same-model"}]},{"id":"b","preset":null,"base_url":"http://127.0.0.1:18882/v1","auth":{"type":"env","env":"SMOKE_B_KEY"},"models":[{"model":"same-model","upstream":"same-model"}]},{"id":"c","preset":null,"base_url":"http://127.0.0.1:18883/v1","auth":{"type":"api","key":"T12_SYNTHETIC_C_KEY"},"models":[{"model":"same-model","upstream":"same-model"}]}],"links":[{"id":"smoke","models":["same-model"],"model":"same-model","providers":["a","b","c"]}],"retired":{"providers":[]}}
JSON
chmod 600 "$PRIVACY_STATE/router.json"
clean "$ROOT/sluice" --config "$WORK/config.toml" --state-dir "$PRIVACY_STATE" config check

# Record the digest of the generated data token (never the token itself) so the
# reopen can prove it reused the original secret, not a regenerated one.
clean_python - "$PRIVACY_STATE/data-token" "$WORK/data-token.sha256" <<'PY'
import hashlib
import sys

with open(sys.argv[1], "rb") as handle:
    token = handle.read().strip()
with open(sys.argv[2], "w") as handle:
    handle.write(hashlib.sha256(token).hexdigest())
PY

echo "== serve + health =="
env -i PATH="$STRIPPED" HOME="$WORK/home" SMOKE_A_KEY="smoke-a" SMOKE_B_KEY="smoke-b" "$ROOT/sluice" \
  --config "$WORK/config.toml" --state-dir "$PRIVACY_STATE" serve >"$WORK/serve.log" 2>&1 &
SERVE=$!
stop_serve() { stop_owned "$SERVE"; }
trap 'stop_serve; cleanup' EXIT

ready=0
for _ in $(seq 1 60); do
  if clean curl -fsS http://127.0.0.1:18787/healthz -o "$WORK/health1.json" 2>/dev/null; then
    ready=1; break
  fi
  sleep 0.5
done
if [ "$ready" != "1" ]; then
  # Never echo raw Core output: it is unredacted and could leak a token.
  echo "package-smoke: health never became ready" >&2
  exit 1
fi
grep -q '"ready":true' "$WORK/health1.json"

echo "== packaged router status --json against the running Core =="
clean "$ROOT/sluice" --config "$WORK/config.toml" --state-dir "$PRIVACY_STATE" status --json >"$WORK/status.json"
grep -q '"data_state": "ready"' "$WORK/status.json"
cat > "$WORK/status_validator.py" <<'PY'
# API3 status validator
import json
import re
import sys

def unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError()
        result[key] = value
    return result

def depth(value, level=0):
    if level >= 64 and type(value) in (dict, list):
        raise ValueError()
    if type(value) is dict:
        for child in value.values():
            depth(child, level + 1)
    elif type(value) is list:
        for child in value:
            depth(child, level + 1)

def reject_constant(value):
    raise ValueError()

try:
    raw = open(sys.argv[1], "rb").read(512 * 1024 + 1)
    if len(raw) > 512 * 1024:
        raise ValueError()
    s = json.loads(raw.decode("utf-8"), object_pairs_hook=unique, parse_constant=reject_constant)
    depth(s)
    if type(s["api_version"]) is not int or s["api_version"] != 3:
        raise ValueError()
    if s["data_state"] != "ready" or not s["status"]["ready"]:
        raise ValueError()
    if type(s["server_epoch"]) is not str or not re.fullmatch(r"[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}", s["server_epoch"]):
        raise ValueError()
    seq = s["sequence"]
    if type(seq) is not str or not re.fullmatch(r"0|[1-9][0-9]{0,18}", seq) or (len(seq) == 19 and seq > "9223372036854775807"):
        raise ValueError()
    if any(key in s for key in ("routing_mode", "configured", "registry", "legacy_settings")):
        raise ValueError()
    if len(s["providers"]) != 3 or len(s["endpoints"]) != 1 or len(s["selections"]) != 1:
        raise ValueError()
    selection = s["selections"][0]
    if selection["endpoint"] != "smoke" or selection["current"] != sys.argv[2] or selection["generation"] != sys.argv[3]:
        raise ValueError()
except Exception:
    sys.stderr.write("package-smoke: API3 status check failed\n")
    sys.exit(1)
PY
clean_python "$WORK/status_validator.py" "$WORK/status.json" a 1

# One stdlib HTTP helper reads the generated token straight from its private
# file and never prints it, so no token value can reach argv, a log or the
# terminal. Proxies are disabled so loopback is never routed off-host.
cat > "$WORK/http_probe.py" <<'PY'
import sys
import json
import os
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import urllib.error
import urllib.request

if sys.argv[1] == "--fake-upstreams":
    root = sys.argv[2]
    counts = {"a": 0, "b": 0, "c": 0}
    lock = threading.Lock()
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass
        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            provider = self.server.provider
            if self.path != "/v1/chat/completions" or body["model"] != "same-model" or self.headers.get("Authorization") != "Bearer smoke-" + provider:
                self.send_error(500)
                return
            with lock:
                counts[provider] += 1
                with open(os.path.join(root, "counts.json"), "w") as out:
                    json.dump(counts, out)
            if body["messages"][-1]["content"] == "first":
                message = {"role": "assistant", "content": None, "tool_calls": [{"id": "smoke-call", "type": "function", "function": {"name": "read", "arguments": "{\"value\":9007199254740993}"}}]}
                finish = "tool_calls"
            else:
                message, finish = {"role": "assistant", "content": "ok"}, "stop"
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps({"choices": [{"index": 0, "message": message, "finish_reason": finish}], "usage": {"prompt_tokens": 10, "completion_tokens": 1, "prompt_cache_hit_tokens": 0}}).encode())
    servers = []
    for i, provider in enumerate(("a", "b", "c")):
        server = ThreadingHTTPServer(("127.0.0.1", 18881+i), Handler)
        server.provider = provider
        servers.append(server)
        threading.Thread(target=server.serve_forever, daemon=True).start()
    open(os.path.join(root, "fake-ready"), "w").close()
    threading.Event().wait()
    sys.exit(0)

token_path, out_path, url, want = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
with open(token_path, "rb") as handle:
    token = handle.read().strip().decode("ascii")
payload = None
if len(sys.argv) == 6:
    payload = open(sys.argv[5], "rb").read()
request = urllib.request.Request(url, data=payload, method="POST" if payload is not None else "GET")
request.add_header("Authorization", "Bearer " + token)
if payload is not None:
    request.add_header("Content-Type", "application/json")
    request.add_header("X-Session-Id", "T12_SMOKE_PRIVATE_SESSION")
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
status = 0
body = b""
try:
    with opener.open(request, timeout=10) as response:
        status = response.status
        body = response.read()
except urllib.error.HTTPError as error:
    status = error.code
    body = error.read()
with open(out_path, "wb") as handle:
    handle.write(body)
if status != want:
    sys.stderr.write("package-smoke: GET %s returned %d, want %d\n" % (url, status, want))
    sys.exit(1)
PY

echo "== authenticated GET /v1/models with the generated data token =="
clean_python "$WORK/http_probe.py" "$PRIVACY_STATE/data-token" "$WORK/models.json" \
  "http://127.0.0.1:18787/v1/models" 200
grep -q '"id":"smoke"' "$WORK/models.json"

echo "== wrong data token is rejected with 401 =="
# A different well-formed 43-byte base64url token, written to a private file and
# never printed; the helper still reads it from disk.
clean_python -c 'import sys; open(sys.argv[1], "w").write("A" * 43)' "$WORK/wrong-token"
chmod 600 "$WORK/wrong-token"
clean_python "$WORK/http_probe.py" "$WORK/wrong-token" "$WORK/unauthorized.json" \
  "http://127.0.0.1:18787/v1/models" 401

echo "== same-model fake upstreams + actual use + continuation/new-turn =="
env -i PATH="$STRIPPED" HOME="$WORK/home" "$PYTHON" "$WORK/http_probe.py" --fake-upstreams "$WORK" >"$WORK/fake.log" 2>&1 &
FAKE_PID=$!
for _ in $(seq 1 60); do [ ! -f "$WORK/fake-ready" ] || break; sleep 0.1; done
if [ ! -f "$WORK/fake-ready" ]; then
  echo "package-smoke: synthetic upstreams failed to bind exclusively" >&2
  exit 1
fi
clean_python -c 'import json,sys; json.dump({"model":"smoke","messages":[{"role":"user","content":"first"}],"tools":[{"type":"function","function":{"name":"read"}}]},open(sys.argv[1],"w"))' "$WORK/first.json"
clean_python "$WORK/http_probe.py" "$PRIVACY_STATE/data-token" "$WORK/first-response.json" "http://127.0.0.1:18787/v1/chat/completions" 200 "$WORK/first.json"
clean "$ROOT/sluice" --config "$WORK/config.toml" --state-dir "$PRIVACY_STATE" use b --endpoint smoke --json >"$WORK/use-b.json"
clean_python - "$WORK/first-response.json" "$WORK/continue.json" <<'PY'
import json, sys
assistant = json.load(open(sys.argv[1]))["choices"][0]["message"]
assert assistant["tool_calls"][0]["function"]["arguments"] == '{"value":9007199254740993}'
json.dump({"model":"smoke","messages":[{"role":"user","content":"first"},assistant,{"role":"tool","tool_call_id":"smoke-call","content":"synthetic result"}]},open(sys.argv[2],"w"))
PY
clean_python "$WORK/http_probe.py" "$PRIVACY_STATE/data-token" "$WORK/continue-response.json" "http://127.0.0.1:18787/v1/chat/completions" 200 "$WORK/continue.json"
clean_python -c 'import json,sys; json.dump({"model":"smoke","messages":[{"role":"user","content":"new"}]},open(sys.argv[1],"w"))' "$WORK/new.json"
clean_python "$WORK/http_probe.py" "$PRIVACY_STATE/data-token" "$WORK/new-response.json" "http://127.0.0.1:18787/v1/chat/completions" 200 "$WORK/new.json"
clean "$ROOT/sluice" --config "$WORK/config.toml" --state-dir "$PRIVACY_STATE" use c --endpoint smoke --json >"$WORK/use-c.json"
clean_python "$WORK/http_probe.py" "$PRIVACY_STATE/data-token" "$WORK/managed-response.json" "http://127.0.0.1:18787/v1/chat/completions" 200 "$WORK/new.json"
clean_python - "$WORK/counts.json" "$WORK/use-b.json" "$WORK/use-c.json" <<'PY'
import json,sys
assert json.load(open(sys.argv[1])) == {"a":2,"b":1,"c":1}
for path,provider,generation in ((sys.argv[2],"b",2),(sys.argv[3],"c",3)):
    result=json.load(open(path))
    assert result["endpoint"]=="smoke" and result["current"]==provider and type(result["generation"]) is int and result["generation"]==generation and result["changed"] is True
PY

echo "== packaged router-tui selftest in a PTY while Core runs =="
if [ "$(uname -s)" = "Darwin" ]; then
  ( cd "$ROOT" && env -i PATH="$STRIPPED" HOME="$WORK/home" \
    ROUTER_TUI_SELFTEST=1 ROUTER_TUI_EXIT_MS=800 \
    /usr/bin/script -q "$WORK/tui.log" "$ROOT/router-tui" )
else
  ( cd "$ROOT" && env -i PATH="$STRIPPED" HOME="$WORK/home" \
    ROUTER_TUI_SELFTEST=1 ROUTER_TUI_EXIT_MS=800 \
    /usr/bin/script -q -e -c 'exec ./router-tui' "$WORK/tui.log" )
fi
grep -aq '"native_library_loaded":true' "$WORK/tui.log"
grep -aq '"rendered":true' "$WORK/tui.log"
grep -aq 'Endpoint synthetic: current synthetic | default synthetic' "$WORK/tui.log"
grep -aq 'keys: 1/2/3/4/5' "$WORK/tui.log"

# Compare compiled TUI identity with the actual control snapshot, Core version
# and package manifest (derived from the verified staging inventory). All errors
# are content-free; parsing is strict-known.
clean_python - "$ROOT/manifest.json" "$WORK/status.json" "$WORK/tui.log" "$WORK/version.log" <<'PY'
# Native identity validator
import json
import re
import sys

def unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError()
        result[key] = value
    return result

try:
    inventory = json.loads(open(sys.argv[1], encoding="utf-8").read(), object_pairs_hook=unique)
    snapshot = json.loads(open(sys.argv[2], encoding="utf-8").read(), object_pairs_hook=unique)
    identity = {key: inventory[key] for key in ("version", "commit")}
    if any(type(value) is not str or not value for value in identity.values()):
        raise ValueError()
    if snapshot["core_build"] != identity:
        raise ValueError()
    version = open(sys.argv[4], encoding="utf-8").read().strip()
    if not version.startswith("sluice " + identity["version"] + " commit=" + identity["commit"] + " built="):
        raise ValueError()
    reports = re.findall(r'ROUTER_TUI_SELFTEST (\{[^\r\n]*\})', open(sys.argv[3], encoding="utf-8").read())
    if not reports:
        raise ValueError()
    rendered = False
    keys = {"phase", "app", "core_build", "product", "platform", "arch", "bun", "opentui_core", "opentui_solid", "solid_js", "native_library_loaded", "rendered"}
    for raw in reports:
        report = json.loads(raw, object_pairs_hook=unique)
        if type(report) is not dict or set(report) != keys or report["core_build"] != identity:
            raise ValueError()
        if report["app"] != "router-tui" or report["phase"] not in ("native-resolved", "rendered"):
            raise ValueError()
        for key in ("product", "native_library_loaded", "rendered"):
            if type(report[key]) is not bool:
                raise ValueError()
        if not report["product"] or not report["native_library_loaded"]:
            raise ValueError()
        for key in ("platform", "arch", "bun", "opentui_core", "opentui_solid", "solid_js"):
            if type(report[key]) is not str or not report[key]:
                raise ValueError()
        rendered = rendered or (report["phase"] == "rendered" and report["rendered"])
    if not rendered:
        raise ValueError()
except Exception:
    sys.stderr.write("package-smoke: native identity check failed\n")
    sys.exit(1)
PY
echo "NATIVE_IDENTITY_OK"

echo "== frozen v2 router-tui control self-test rejects v3 Core (renderer-free) =="
# The token is read into the child's environment from its private file. It is
# never an argv element of any process and never written to a log.
set +e
env -i PATH="$STRIPPED" HOME="$WORK/home" sh -c '
  export ROUTER_TUI_CONTROL_SELFTEST=1
  export ROUTER_TUI_CONTROL_SELFTEST_TIMEOUT_MS=5000
  export ROUTER_CONTROL_URL="http://127.0.0.1:18788"
  ROUTER_CONTROL_TOKEN="$(cat "$1")"
  export ROUTER_CONTROL_TOKEN
  cd "$2" || exit 1
  exec "./router-tui"
' sh "$PRIVACY_STATE/control-token" "$ROOT" >"$WORK/tui-control.out" 2>"$WORK/tui-control.err"
CONTROL_EXIT=$?
set -e
if [ "$CONTROL_EXIT" != "1" ]; then
  echo "package-smoke: frozen TUI must reject v3 Core with exit 1 (got $CONTROL_EXIT)" >&2
  exit 1
fi

# Wire-exact validation: frozen TUI emits nothing on incompatibility. Keep the
# distinct-token and no-leak gates; never reflect captured bytes in errors.
clean_python - "$PRIVACY_STATE/control-token" "$PRIVACY_STATE/data-token" \
  "$WORK/tui-control.out" "$WORK/tui-control.err" <<'PY'
import sys

def fail(reason):
    sys.stderr.write("package-smoke: control self-test wire check failed: %s\n" % reason)
    sys.exit(1)


def check():
    control_token = open(sys.argv[1], "rb").read().strip()
    data_token = open(sys.argv[2], "rb").read().strip()
    stdout_bytes = open(sys.argv[3], "rb").read()
    stderr_bytes = open(sys.argv[4], "rb").read()

    if not control_token or not data_token or control_token == data_token:
        fail("generated data and control bearer tokens are equal or empty")
    if control_token in stdout_bytes or control_token in stderr_bytes:
        fail("control token was leaked")
    if data_token in stdout_bytes or data_token in stderr_bytes:
        fail("data token was leaked")
    if stdout_bytes:
        fail("stdout was not empty")

    if stderr_bytes:
        fail("frozen incompatible TUI stderr was not empty")


try:
    check()
except SystemExit:
    raise
except Exception:
    fail("internal validation error")
PY
echo "CONTROL_WIRE_OK"

echo "== health still succeeds after both TUI self-tests exit =="
clean curl -fsS http://127.0.0.1:18787/healthz -o "$WORK/health2.json"
grep -q '"ready":true' "$WORK/health2.json"

echo "== clean stop =="
stop_owned "$SERVE"
SERVE_EXIT=$STOP_STATUS
SERVE_TIMED_OUT=$STOP_TIMED_OUT
trap 'cleanup' EXIT
if [ "$SERVE_TIMED_OUT" = "1" ]; then
  echo "package-smoke: router serve ignored SIGTERM and was killed after the bound (exit $SERVE_EXIT)" >&2
  exit 1
fi
if [ "$SERVE_EXIT" != "0" ]; then
  echo "package-smoke: router serve did not stop cleanly (exit $SERVE_EXIT)" >&2
  exit 1
fi

# Close/reopen gate: start the packaged Core again from the SAME extracted
# archive, the same config file and the same private state directory. A package
# that cannot reopen its own state is not releasable even if the first run was
# green. The restarted child gets the same stripped PATH/HOME as the first run,
# so no Bun/Node/Go runtime is resolvable. The restore trap owns the second
# child, so a readiness/probe failure stops it and removes the run root.
echo "== reopen: packaged Core from the same extracted archive, config and private state =="
env -i PATH="$STRIPPED" HOME="$WORK/home" SMOKE_A_KEY="smoke-a" SMOKE_B_KEY="smoke-b" "$ROOT/sluice" \
  --config "$WORK/config.toml" --state-dir "$PRIVACY_STATE" serve >"$WORK/serve-reopen.log" 2>&1 &
SERVE_REOPEN=$!
stop_reopen() { stop_owned "$SERVE_REOPEN"; }
trap 'stop_reopen; cleanup' EXIT

reopen_ready=0
for _ in $(seq 1 60); do
  if clean curl -fsS http://127.0.0.1:18787/healthz -o "$WORK/health-reopen.json" 2>/dev/null; then
    reopen_ready=1; break
  fi
  sleep 0.5
done
if [ "$reopen_ready" != "1" ]; then
  # Never echo raw Core output: it is unredacted and could leak a token.
  echo "package-smoke: reopened Core health never became ready" >&2
  exit 1
fi
grep -q '"ready":true' "$WORK/health-reopen.json"

echo "== reopened packaged router status --json =="
clean "$ROOT/sluice" --config "$WORK/config.toml" --state-dir "$PRIVACY_STATE" status --json >"$WORK/status-reopen.json"
grep -q '"data_state": "ready"' "$WORK/status-reopen.json"
clean_python "$WORK/status_validator.py" "$WORK/status-reopen.json" c 3

# Verify the reopened Core reused the originally generated data token (compare
# digests only; the token itself never enters a shell variable, argv or log).
clean_python - "$PRIVACY_STATE/data-token" "$WORK/data-token.sha256" <<'PY'
import hashlib
import sys

with open(sys.argv[1], "rb") as handle:
    reopened = hashlib.sha256(handle.read().strip()).hexdigest()
with open(sys.argv[2], "r") as handle:
    original = handle.read().strip()
if reopened != original:
    sys.stderr.write("package-smoke: reopened Core did not reuse the original data token\n")
    sys.exit(1)
PY

echo "== reopened authenticated GET /v1/models with the original data token =="
clean_python "$WORK/http_probe.py" "$PRIVACY_STATE/data-token" "$WORK/models-reopen.json" \
  "http://127.0.0.1:18787/v1/models" 200
grep -q '"id":"smoke"' "$WORK/models-reopen.json"

echo "== reopened clean stop =="
stop_owned "$SERVE_REOPEN"
SERVE_REOPEN_EXIT=$STOP_STATUS
SERVE_REOPEN_TIMED_OUT=$STOP_TIMED_OUT
trap 'cleanup' EXIT
if [ "$SERVE_REOPEN_TIMED_OUT" = "1" ]; then
  echo "package-smoke: reopened router serve ignored SIGTERM and was killed after the bound (exit $SERVE_REOPEN_EXIT)" >&2
  exit 1
fi
if [ "$SERVE_REOPEN_EXIT" != "0" ]; then
  echo "package-smoke: reopened router serve did not stop cleanly (exit $SERVE_REOPEN_EXIT)" >&2
  exit 1
fi

echo "== terminal restore markers =="
clean_python - "$WORK/tui.log" <<'PY'
import sys
data = open(sys.argv[1], "rb").read()
checks = {
    "alt_screen_on": b"\x1b[?1049h" in data,
    "alt_screen_off": b"\x1b[?1049l" in data,
    "cursor_shown": b"\x1b[?25h" in data,
}
print(checks)
if not (checks["alt_screen_on"] and checks["alt_screen_off"] and checks["cursor_shown"]):
    sys.exit("terminal was not restored")
PY

echo "SMOKE_PASS $(uname -s)"
