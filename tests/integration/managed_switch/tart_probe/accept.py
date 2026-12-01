#!/usr/bin/env python3
"""Full Tart acceptance for managed OpenCode switching on official 2.4.2.

Runs in the disposable guest. The host has already built the Native/Core
binaries and staged the official archive under `.build`; this script verifies
their source identity and then:

1. provision: private root, synthetic CA/upstreams, hosts mapping, Core, official OpenCode;
2. synthetic accounts: `opencode auth import` of one chatgpt-browser and one
   chatgpt-token-sharing OAuth credential with far-future expiry;
3. enable/select: the DEBUG-only `GUI_MANAGED_PROBE` Native entry runs the exact
   `pair_at`/`preview_at`/`write_prepared`/`list_accounts_at`/
   `identify_accounts_at`/`select_scope_at` logic;
4. switching: A -> B -> API -> A in one OpenCode session, checked at the fake
   upstreams and independently at Core's data listener;
5. evidence: `$TART_CI_ARTIFACTS_DIR/managed-switch-242/summary.json`, only
   summaries and digests, never tokens or raw request/response bodies.

All test processes run behind guest-wide PF that allows only loopback
outbound connections, after a preflight checks the block and
the mapped OpenAI names resolve to loopback. There is no system trust change;
the synthetic CA is supplied to OpenCode through `NODE_EXTRA_CA_CERTS`.
"""

import base64
import ctypes
import datetime
import errno
import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import platform
import pwd
import re
import secrets
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import time

from source_identity import source_digest, tree_digest
from official_asset import ASSET, VERSION, ZIP_SHA

HOSTS = ["chatgpt.com", "api.openai.com", "auth.openai.com"]
MARKER_BEGIN = "# BEGIN modelrouter-managed-tart"
MARKER_END = "# END modelrouter-managed-tart"
PF_RULES = "set skip on lo0\nblock drop out quick all\n"
ACCOUNT_METHODS = {"A": "chatgpt-browser", "B": "chatgpt-token-sharing"}
ROUNDS = [(1, "A"), (2, "B"), (3, "API"), (4, "A")]
# Core resolves its privacy container from the OS account home (os/user),
# never from a child's HOME. The fixture root must therefore be a unique leaf
# below that account's canonical Application Support/ModelRouter directory.
APP_CONTAINER_PARTS = ("Library", "Application Support", "ModelRouter")
ACCEPT_RUN_PREFIX = "oc242-"
# Darwin's sockaddr_un.sun_path is 104 bytes including the terminator. The
# explicit Core test runtime root is the longest socket-bearing path this
# fixture creates; an overlong leaf must be refused, not silently shortened.
DARWIN_SOCKET_PATH_LIMIT = 104
PRIVACY_DOCUMENT_LIMIT = 264192
# Node/Bun import overlays are never a legitimate part of this fixture: the
# host refuses to build with them and every guest child environment is exact.
# A caller's OpenCode config is also excluded; the fixture writes its own under
# the private root.
IMPORT_OVERLAY_ENV = ("NODE_PATH", "NODE_OPTIONS", "NODE_REPL_EXTERNAL_MODULE",
                      "BUN_INSTALL", "BUN_BE_BUN")
TARGETS = {
    "A": {"kind": "subscription", "server": "subscription", "host": "chatgpt.com",
          "path": "/backend-api/codex/responses", "authorization_kind": "account_a"},
    "B": {"kind": "subscription", "server": "subscription", "host": "api.openai.com",
          "path": "/v1/responses", "authorization_kind": "account_b"},
    "API": {"kind": "api", "server": "api", "host": None,
            "path": "/v1/responses", "authorization_kind": "router_key"},
}
SHARE = Path("/Volumes/My Shared Files")
ARTIFACTS = SHARE / "artifacts"
OUT = ARTIFACTS / "managed-switch-242"
ENTRY = "tests/integration/managed_switch/tart_probe/accept.py"
SOURCE = Path(os.environ.get("TART_CI_SOURCE_DIR", Path(__file__).resolve().parents[4])).resolve()
STAGE = SOURCE / "tests/integration/managed_switch/tart_probe/.build"
SUMMARY = {
    "probe": "managed-switch-opencode-2.4.2",
    "result": "FAIL",
    "reason": "did not complete",
    "checks": {},
    "rounds": [],
    "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    "source_commit": os.environ.get("TART_CI_SOURCE_COMMIT"),
    "official_version": VERSION,
}
SECRETS = []
COMMANDS = []


class Blocked(Exception):
    pass


class Failed(Exception):
    pass


def utcnow():
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def redact(text):
    if text is None:
        return None
    if not isinstance(text, str):
        text = str(text)
    for secret in SECRETS:
        if secret:
            text = text.replace(secret, "<redacted>")
    text = re.sub(r"(?i)bearer\s+[A-Za-z0-9._~+/=-]+", "Bearer <redacted>", text)
    text = re.sub(r"sk-[A-Za-z0-9_-]{8,}", "sk-<redacted>", text)
    return text


def sha_bytes(raw):
    return hashlib.sha256(raw or b"").hexdigest()


# The pinned official OpenCode 2.4.2 CLI prints `<name> v<version>` for
# `--version` (packages/cli-rs/parity/scenarios/H.3/version.cli.ts); OpenCode's
# own service discovery also accepts a bare version
# (packages/cli-rs/crates/service/src/discover.rs). Acceptance allows only
# those two complete single-line forms for the exact pin. Anything else --
# prefix, suffix, whitespace difference, extra line or a different version --
# is a mismatch, never a substring match.
OFFICIAL_VERSION_FORMS = ("opencode v{version}", "{version}")


def pinned_version_line(stdout, version):
    """Return the exact accepted version line, or None for any lookalike."""
    if not isinstance(stdout, str):
        return None
    for form in OFFICIAL_VERSION_FORMS:
        line = form.format(version=version)
        if stdout in (line + "\n", line):
            return line
    return None


def sha_file(path):
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def rfc3339(value):
    return datetime.datetime.fromtimestamp(value, datetime.timezone.utc).isoformat().replace("+00:00", "Z")


def parse_time(value):
    if not isinstance(value, str) or not re.fullmatch(
        r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z", value
    ):
        return None
    try:
        second, dot, fraction = value[:-1].partition(".")
        return datetime.datetime.fromisoformat(second + "+00:00").timestamp() + (
            float("0." + fraction) if dot else 0)
    except ValueError:
        return None


def command_record(name, exit_code, stdout_sha256, stderr_sha256, stdout_len, stderr_len):
    return {
        "name": name,
        "exit": exit_code,
        "stdout_sha256": stdout_sha256,
        "stderr_sha256": stderr_sha256,
        "stdout_len": stdout_len,
        "stderr_len": stderr_len,
    }


# The 2.4.2 CLI emits SessionStructuredError. Its message/body can contain
# arbitrary upstream output; only export the enum, HTTP status and fixed causes.
TURN_EVENTS = ("error", "retry", "step_start", "step_finish", "text", "tool_use",
               "reasoning", "background_wait")
TURN_ERRORS = ("unknown", "aborted", "permission.rejected", "tool.execution",
               "provider.no-route", "provider.transport", "provider.auth", "provider.internal",
               "provider.invalid-output", "provider.invalid-request", "provider.unsupported-operation",
               "provider.unknown", "provider.timeout", "provider.rate-limit", "provider.quota")
TURN_CAUSES = (
    ("managed claim failed", "managed_claim_failed"),
    ("cannot find package", "plugin_package_missing"),
    ("cannot initialize", "plugin_init_failed"),
    ("target-bound history requires a private provenance record", "history_provenance_missing"),
    ("cannot replay an openai message phase", "api_target_phase"),
    ("without a matching provenance proof", "current_root_proof_missing"),
    ("non replayable", "history_unreplayable"),
    ("failed to fetch", "fetch_failed"),
    ("connection refused", "connection_refused"),
)
TURN_RESPONSE_CODES = (
    "not_found", "cap_invalid", "scope_invalid", "scope_mismatch", "missing_binding",
    "unknown_binding", "sealed_binding", "binding_epoch_mismatch", "expired_binding",
    "plugin_not_ready", "session_mismatch", "missing_request", "request_mismatch",
    "invalid_wire", "invalid_body", "intent_missing", "observer_blocked", "request_aborted",
    "permit_failed", "permit_kind_mismatch", "permit_expired", "bridge_upstream_failed",
    "data_edge_not_responses", "data_edge_failed", "thinking_unsupported",
)


def parse_turn_stream(stdout):
    """Parse NDJSON 2.4.x run events without retaining prompts or answers."""
    stream = {"events": 0, "session_ids": [], "answers": [], "stops": [], "identity_invalid": False,
              "event_types": {}, "error_events": [], "retry_events": []}
    sessions = set()
    for line in (stdout or "").splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if not isinstance(event, dict):
            continue
        stream["events"] += 1
        kind = event.get("type")
        diagnostic_kind = kind if kind in TURN_EVENTS else "other"
        stream["event_types"][diagnostic_kind] = stream["event_types"].get(diagnostic_kind, 0) + 1
        session = event.get("sessionID")
        part = event.get("part")
        part_session = part.get("sessionID") if isinstance(part, dict) else None
        if isinstance(session, str) and session:
            sessions.add(session)
        if isinstance(part_session, str) and part_session:
            sessions.add(part_session)
        if kind in ("error", "retry"):
            error = event.get("error")
            records = stream[kind + "_events"]
            if isinstance(error, dict) and len(records) < 4:
                error_type = error.get("type")
                value = {"type": error_type if error_type in TURN_ERRORS else "other"}
                status = error.get("status")
                if type(status) is int and 100 <= status <= 599:
                    value["status"] = status
                message = error.get("message")
                if isinstance(message, str):
                    cause = next((code for needle, code in TURN_CAUSES if needle in message.lower()), None)
                    if cause:
                        value["cause"] = cause
                response = error.get("response")
                body = response.get("body") if isinstance(response, dict) else None
                if isinstance(body, str) and len(body) <= 4096:
                    try:
                        code = json.loads(body)["error"]["code"]
                    except (ValueError, KeyError, TypeError):
                        code = None
                    if code in TURN_RESPONSE_CODES:
                        value["response_code"] = code
                attempt = event.get("attempt")
                if kind == "retry" and type(attempt) is int and attempt > 0:
                    value["attempt"] = attempt
                records.append(value)
            continue
        if kind not in ("text", "step_finish"):
            continue
        message = part.get("messageID") if isinstance(part, dict) else None
        if (not isinstance(message, str) or not message or not session or part_session != session
                or part.get("type") != kind.replace("_", "-")):
            stream["identity_invalid"] = True
            continue
        if kind == "text":
            stream["answers"].append((message, part.get("text")))
        elif part.get("reason") == "stop":
            stream["stops"].append(message)
    stream["session_ids"] = sorted(sessions)
    return stream


def evaluate_turn(stream, number, expected_session):
    if stream["events"] == 0:
        return None, "no_json_events"
    session_ids = stream["session_ids"]
    if expected_session is None:
        if len(session_ids) != 1:
            return None, "session_id_missing_or_ambiguous"
        session = session_ids[0]
    else:
        changed = [item for item in session_ids if item != expected_session]
        if changed or not session_ids:
            return (changed[0] if changed else None), "session_id_changed"
        session = expected_session
    if stream["identity_invalid"]:
        return session, "part_identity_invalid"
    if [text for _, text in stream["answers"]] != ["ANSWER-%d" % number]:
        return session, "assistant_answer_mismatch"
    if stream["stops"] != [stream["answers"][0][0]]:
        return session, "no_completed_step"
    return session, None


def core_session_hash(key, endpoint, session):
    # Core session.IdentifyEndpoint, using only this run's synthetic HMAC key.
    mac = hmac.new(key, digestmod="sha256")
    for item in ("local-llm-router/v2/endpoint-session", endpoint, session):
        raw = item.encode()
        mac.update(len(raw).to_bytes(8, "big") + raw)
    return mac.hexdigest()


# Core's RoutingRequest projection renders finished_at (and dispatch_at /
# first_byte_at) with time.RFC3339, i.e. without a fractional part
# (internal/app/snapshot.go formatNullableMillis), while started_at keeps
# RFC3339Nano from the stored UnixMilli. The recorded finish is therefore the
# floor of the real completion instant: the true finish is in the half-open
# interval [finished, finished + 1 s). Correlating the upstream witness against
# the truncated second as if it were exact rejects every request that did not
# complete on a second boundary.
CORE_FINISHED_AT_RESOLUTION_SECONDS = 1.0


def core_request_evidence(before, after, upstream_record, endpoint, provider, turn,
                          session_hash, ingress, turn_start):
    before_ids = {row.get("request_id") for row in before.get("recent_requests") or []}
    rows = [row for row in after.get("recent_requests") or []
            if row.get("endpoint") == endpoint and row.get("provider") == provider]
    new = [row for row in rows if row.get("request_id") not in before_ids]
    if not new:
        return None, "core_request_not_fresh"
    if len(new) != 1:
        return None, "core_request_ambiguous"
    row = new[0]
    if not re.fullmatch(r"[a-f0-9]{32}", row.get("request_id") or ""):
        return None, "core_request_id_invalid"
    if row.get("session_hash") != session_hash or row.get("model") != endpoint:
        return None, "core_request_session_or_model_mismatch"
    if row.get("status") != "completed" or row.get("commit_state") != "yes":
        return None, "core_request_not_completed"
    if not row.get("finished_at"):
        return None, "core_request_not_finished"
    if row.get("upstream_status") != 200:
        return None, "core_request_upstream_status"
    if upstream_record.get("server") != "api" or upstream_record.get("path") != "/v1/responses":
        return None, "core_upstream_path_mismatch"
    if (upstream_record.get("turn") != turn or upstream_record.get("authorization_kind") != "router_key"
            or upstream_record.get("history_exact") is not True):
        return None, "core_upstream_record_mismatch"
    started = parse_time(row.get("started_at"))
    finished = parse_time(row.get("finished_at"))
    request_ts = upstream_record.get("ts")
    if started is None or finished is None or not isinstance(request_ts, (int, float)):
        return None, "core_request_time_invalid"
    if not (turn_start <= started + 0.001 <= request_ts + 0.001
            and request_ts < finished + CORE_FINISHED_AT_RESOLUTION_SECONDS):
        return None, "core_request_time_mismatch"
    if len(ingress) != 1 or not (turn_start <= ingress[0] <= started + 0.001):
        return None, "core_ingress_missing_stale_or_ambiguous"
    return {
        "request_id": row.get("request_id"),
        "endpoint": row.get("endpoint"),
        "provider": row.get("provider"),
        "model": row.get("model"),
        "status": row.get("status"),
        "commit_state": row.get("commit_state"),
        "upstream_status": row.get("upstream_status"),
        "started_at": row.get("started_at"),
        "finished_at": row.get("finished_at"),
        "body_sha256": upstream_record.get("body_sha256"),
        "upstream_seq": upstream_record.get("seq"),
        "core_ingress_path": "/v1/responses",
        "core_ingress_at": rfc3339(ingress[0]),
        "correlated": True,
    }, None


def pf_reports_active(info_text):
    return bool(re.search(r"^Status: Enabled(?:\s|$)", info_text or "", re.MULTILINE))


def pf_rules_block_all(rules_text):
    # pfctl -s rules renders filter rules, not `set skip` interface options.
    return (rules_text or "").strip().splitlines() == ["block drop out quick all"]


def verify_loopback():
    for family, address in ((socket.AF_INET, "127.0.0.1"), (socket.AF_INET6, "::1")):
        with socket.socket(family, socket.SOCK_STREAM) as listener, socket.socket(family, socket.SOCK_STREAM) as client:
            listener.bind((address, 0))
            listener.listen()
            client.settimeout(2)
            client.connect(listener.getsockname())


# Binding a privileged port (<1024) as the non-root guest user always fails
# with EACCES, so an unprivileged bind probe reports `port443_still_held` even
# when no process listens. Probe under the same passwordless sudo used for pf:
# a successful bind proves closure, a failed bind proves a listener remains,
# and a probe that cannot run is itself a cleanup failure (never a pass).
PORT_BIND_PROBE = """
import socket, sys
held = []
for raw in sys.argv[1:]:
    port = int(raw)
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.bind(("127.0.0.1", port))
    except OSError:
        held.append(str(port))
    finally:
        sock.close()
print(" ".join(held))
"""


def probe_closed_ports(ports):
    """Return (held_ports, error) from a root bind probe; error means unverified."""
    result = sudo(["/usr/bin/python3", "-c", PORT_BIND_PROBE] + [str(port) for port in ports], timeout=30)
    if result.returncode != 0:
        return None, "ports-probe-exit-%d" % result.returncode
    tokens = (result.stdout or "").split()
    if any(not re.fullmatch(r"\d+", token) for token in tokens):
        return None, "ports-probe-output-invalid"
    return {int(token) for token in tokens}, None



def ingress_filter(port):
    # Compare only the literal request-line prefix, including the delimiter
    # after the path, at the start of TCP data (variable TCP header length).
    prefix = b"POST /v1/responses HTTP/"
    offset = "((tcp[12] & 0xf0) >> 2)"
    signature = ["tcp[%s + %d:4] = 0x%s" % (offset, i, prefix[i:i + 4].hex())
                 for i in range(0, len(prefix), 4)]
    return " and ".join(["ip", "src host 127.0.0.1", "dst host 127.0.0.1",
                         "tcp dst port %d" % port, *signature])


def refuse_isolation_override(environ):
    if environ.get("MR_TART_SKIP_ISOLATION"):
        raise Blocked("isolation override is not accepted")


def process_executable(pid):
    # /usr/bin/python3 may exec its selected Xcode framework interpreter.
    # Compare the actual process images, not the launcher spelling in argv.
    buf = ctypes.create_string_buffer(4096)
    read = ctypes.CDLL("/usr/lib/libSystem.B.dylib").proc_pidpath
    if read(pid, buf, len(buf)) <= 0:
        raise Blocked("Tart runner process identity is unavailable")
    return os.fsdecode(buf.value)


def virtiofs_share_mount(mount_output, share=SHARE):
    # macOS renders Tart's VirtioFS as "AppleVirtIOFS" and escapes spaces in
    # mount points as \040. Treat the type token case-insensitively, but still
    # require exactly the runner's share as the mount point.
    for line in (mount_output or "").splitlines():
        match = re.match(r".+ on (.+) \(([^,)]+)", line)
        if not match:
            continue
        mount_point = re.sub(r"\\040", " ", match.group(1))
        if mount_point == str(share) and match.group(2).lower() in ("virtiofs", "applevirtiofs"):
            return line
    return None


def runner_command_matches(command, executable, runner):
    # tart exec starts guest_run.py with the selected Xcode framework Python.
    # ps renders the actual image path, while the documented launcher spelling
    # is /usr/bin/python3; either form identifies the same official runner.
    return command in (f"/usr/bin/python3 {runner}", f"{executable} {runner}")


def require_tart_guest(environ):
    refuse_isolation_override(environ)
    if platform.system() != "Darwin" or platform.machine() != "arm64" or environ.get("TART_CI") != "1":
        raise Blocked("disposable ARM64 Tart runner required")

    def system(*argv):
        return subprocess.check_output(argv, text=True, stderr=subprocess.DEVNULL, timeout=5).strip()

    try:
        if system("/usr/sbin/sysctl", "-n", "kern.hv_vmm_present") != "1":
            raise Blocked("kernel does not identify a virtual guest")
        mount = virtiofs_share_mount(system("/sbin/mount"))
        runner = SHARE / "inputs/guest_run.py"
        parent_pid = os.getppid()
        parent = system("/bin/ps", "-ww", "-p", str(parent_pid), "-o", "command=")
        executable = process_executable(os.getpid())
        if (not mount or not runner_command_matches(parent, executable, runner)
                or process_executable(parent_pid) != executable):
            raise Blocked("not launched by the Tart VirtioFS guest runner")
        task = json.loads((runner.parent / "task.json").read_text())
        job = task["job"]
        if (not isinstance(job, str) or not re.fullmatch(r"\d{8}T\d{6}-[0-9a-f]{8}", job)
                or task["command"] != ["/usr/bin/python3", ENTRY]
                or Path(environ["TART_CI_SOURCE_DIR"]) != Path.home() / "ci-work" / job
                or Path.cwd().resolve() != SOURCE or Path(__file__).resolve() != SOURCE / ENTRY
                or environ.get("TART_CI_ARTIFACTS_DIR") != str(ARTIFACTS)):
            raise Blocked("Tart runner task context does not match this fixture")
    except (OSError, ValueError, KeyError, subprocess.SubprocessError):
        raise Blocked("Tart runner context could not be verified") from None


def finish_exit(exit_code, cleanup_errors, summary_error):
    if cleanup_errors or summary_error:
        return exit_code if exit_code != 0 else 1
    return exit_code


def cleanup_outcome(exit_code, cleanup_errors):
    """Report cleanup independently without replacing the primary failure."""
    if not cleanup_errors:
        return {"cleanup": "PASS"}
    fields = {"cleanup": "FAIL", "cleanup_errors": list(cleanup_errors)}
    if exit_code == 0:
        fields["result"] = "FAIL"
        fields["reason"] = redact("cleanup failed: " + ", ".join(cleanup_errors))
    return fields


def write_json(path, value, mode=0o600):
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp." + secrets.token_hex(4))
    with open(tmp, "w", encoding="utf-8") as handle:
        json.dump(value, handle, indent=2, sort_keys=True)
        handle.write("\n")
        handle.flush()
        os.fsync(handle.fileno())
    os.chmod(tmp, mode)
    os.replace(tmp, path)


def run(name, argv, env=None, cwd=None, timeout=120, input_text=None, capture=True):
    entry = {"name": name, "started_at": utcnow()}
    COMMANDS.append(entry)
    try:
        completed = subprocess.run(
            [str(item) for item in argv],
            env=env,
            cwd=str(cwd) if cwd else None,
            input=input_text,
            stdout=subprocess.PIPE if capture else subprocess.DEVNULL,
            stderr=subprocess.PIPE if capture else subprocess.DEVNULL,
            text=True,
            errors="replace",
            timeout=timeout,
        )
    except subprocess.TimeoutExpired:
        entry.update({"exit": None, "timeout": True})
        raise Failed("%s timed out after %ss" % (name, timeout))
    except OSError as exc:
        entry.update({"exit": None, "error": type(exc).__name__})
        raise Failed("%s could not start: %s" % (name, type(exc).__name__))
    stdout = completed.stdout or ""
    stderr = completed.stderr or ""
    entry.update(command_record(name, completed.returncode, sha_bytes(stdout.encode()),
                                sha_bytes(stderr.encode()), len(stdout), len(stderr)))
    return completed


def require(condition, message):
    if not condition:
        raise Failed(message)


def account_home():
    """Return the OS account home that Core's privacy runtime resolves.

    The production boundary uses os/user, not HOME. An env-selected or
    nearest-existing parent is deliberately not evidence, so the fixture must
    provision its state below this same account home.
    """
    return Path(pwd.getpwuid(os.getuid()).pw_dir)


def app_container(home):
    return Path(home).joinpath(*APP_CONTAINER_PARTS)


def require_os_dir(path, message):
    """Require one real directory in the OS-provisioned container chain.

    lstat is intentional: an aliased Application Support would let the fixture
    write somewhere Core will not authorize, and lstat is also what the
    production container chain check rejects.
    """
    try:
        info = os.lstat(path)
    except OSError:
        raise Failed(message) from None
    require(stat.S_ISDIR(info.st_mode) and not stat.S_ISLNK(info.st_mode), message)
    return info


def prepare_fixture_container(home):
    """Prepare the unique run root's parent without reading app data.

    Only the container itself is inspected. A preexisting ModelRouter
    directory is never listed, opened, chmodded or removed; a missing one is
    created exactly as the production privacy owner would create it. A leaf
    with the wrong owner or mode fails closed instead of being repaired.
    """
    home = Path(home)
    require(home.is_absolute() and os.path.realpath(home) == str(home),
            "account home is not canonical")
    require_os_dir(home / "Library", "OS application container chain is unavailable")
    require_os_dir(home / "Library" / "Application Support",
                   "OS application container chain is unavailable")
    container = app_container(home)
    created = False
    try:
        info = os.lstat(container)
    except FileNotFoundError:
        try:
            os.mkdir(container, 0o700)
        except OSError:
            raise Failed("application container could not be created") from None
        created = True
        info = os.lstat(container)
    except OSError:
        raise Failed("application container is unavailable") from None
    require(stat.S_ISDIR(info.st_mode) and not stat.S_ISLNK(info.st_mode),
            "application container is not a directory")
    require(info.st_uid == os.getuid(), "application container is not owned by this account")
    require(stat.S_IMODE(info.st_mode) == 0o700, "application container is not private")
    return container, created


def privacy_state_layout_error(home, state_dir):
    """Return the fixed layout refusal for a state dir Core would not authorize.

    provisionPrivacyAncestorAt takes the OS container (Application Support),
    requires the first relative component to be the application directory name
    and admits only directories strictly below it. Mirror exactly that rule.
    """
    application_support = app_container(home).parent
    try:
        relative = Path(os.path.abspath(state_dir)).relative_to(
            Path(os.path.abspath(application_support)))
    except ValueError:
        return "privacy_state_outside_app_container"
    if len(relative.parts) < 2 or relative.parts[0] != APP_CONTAINER_PARTS[-1]:
        return "privacy_state_outside_app_container"
    return None


def require_privacy_layout(home, state_dir):
    problem = privacy_state_layout_error(home, state_dir)
    require(problem is None, problem or "privacy_state_outside_app_container")


def runtime_socket_path(root):
    # The explicit Core test runtime root owns manager.sock in this fixture;
    # no other UNIX socket is created by the acceptance children.
    return Path(root) / "core" / "runtime" / "manager.sock"


def darwin_socket_path_error(path):
    if len(os.fsencode(str(path))) >= DARWIN_SOCKET_PATH_LIMIT:
        return "runtime_socket_path_too_long"
    return None


def create_fixture_root(home):
    """Create the unique 0700 run root below the real account app container.

    Everything else in the fixture (state, child HOME/XDG, TMPDIR, resources)
    is provisioned below this one leaf and removed with it. The parent
    container is only created when missing and is removed by cleanup only if
    this run created it and it is still empty. A partial provision removes
    what this call created instead of leaving it behind.
    """
    container, created = prepare_fixture_container(home)
    root = None
    try:
        root = Path(os.path.realpath(tempfile.mkdtemp(
            prefix=ACCEPT_RUN_PREFIX, dir=str(container))))
        os.chmod(root, 0o700)
        require_privacy_layout(home, root / "core" / "state")
        return root, container, created
    except Exception:
        if root is not None:
            shutil.rmtree(root, ignore_errors=True)
        if created:
            try:
                os.rmdir(container)
            except OSError:
                pass
        raise


def privacy_readiness_problem(document):
    """Judge only the existing safe privacy status projection.

    The Core can answer HTTP 200 with an unavailable document, so HTTP status
    alone is not readiness. A request is admitted only when the repository has
    published settings/key admission; that is the document's available flag.
    """
    if not isinstance(document, dict) or document.get("privacy_version") != 2:
        return "privacy_status_invalid"
    if document.get("available") is not True:
        return "privacy_unavailable"
    if document.get("error_code"):
        return "privacy_error_code"
    if not isinstance(document.get("settings"), dict):
        return "privacy_status_invalid"
    if not isinstance(document.get("model"), dict):
        return "privacy_status_invalid"
    return None


def safe_privacy_summary(document):
    settings = document.get("settings") if isinstance(document.get("settings"), dict) else {}
    model = document.get("model") if isinstance(document.get("model"), dict) else {}
    revision = document.get("revision")
    return {
        "source": "GET /api/v3/privacy",
        "privacy_version": document.get("privacy_version"),
        "available": document.get("available"),
        "error_code": document.get("error_code"),
        "revision_sha256_16": sha_bytes(str(revision).encode())[:16] if revision else None,
        "model_enabled": settings.get("model_enabled"),
        "model_id": model.get("model_id"),
    }


def clean_child_env(env):
    """Reject any Node/Bun import overlay in an exact child environment.

    Every guest child is started with a literal env mapping, so an overlay can
    only appear through a code change. This guard makes such a change fail
    closed instead of silently changing which modules the provider or OpenCode
    loads. Deliberate OPENCODE_CONFIG_DIR pins are not import overlays.
    """
    leaked = [key for key in IMPORT_OVERLAY_ENV if key in env]
    require(not leaked, "child environment carries an import overlay: " + ", ".join(leaked))
    return env


def sudo(args, **kwargs):
    return run("sudo-" + str(args[0]).split("/")[-1], ["/usr/bin/sudo", "-n"] + list(args), **kwargs)


def resets(*paths):
    for path in paths:
        try:
            os.unlink(path)
        except FileNotFoundError:
            pass


def verify_staged_resource(manifest, stage):
    """Fail-closed check of the staged `.app` resource tree and companion files.

    Companion-file presence is checked before the tree digest so a single
    missing provider entry fails with an exact per-file reason instead of
    the broader tree-digest mismatch. The tree digest still covers every
    byte and name under the staged resource directory.
    """
    resource_manifest = manifest.get("resource") or {}
    require(isinstance(resource_manifest, dict) and resource_manifest.get("tree_sha256"),
            "staged manifest is missing the app resource tree digest")
    staged_resource = stage / "resource"
    require(staged_resource.is_dir(), "staged app resource directory is missing")
    for name in ("package.json", "index.mjs", "managed-provider.mjs", "provider-entry.mjs",
                 "managed-provider-ai.mjs", "managed-provider-ai.json",
                 "managed-provider-ai.LICENSE.txt"):
        require((staged_resource / name).is_file(),
                "staged app resource is missing " + name)
    staged_tree, staged_count = tree_digest(staged_resource)
    require(staged_tree == resource_manifest["tree_sha256"],
            "staged app resource tree digest differs from manifest")
    require(staged_count == resource_manifest["file_count"],
            "staged app resource file count differs from manifest")
    return staged_tree, staged_count


class Harness:
    def __init__(self):
        self.root = None
        self.container = None
        self.container_created = False
        self.account_home = None
        self.proc = {}
        self.nonce = secrets.token_hex(16)
        self.tokens = {}
        self.config_revision = None
        self.control_token = None
        self.session_key = None
        self.resource_tree = None
        self.data_port = None
        self.control_port = None
        self.api_port = None
        self.opencode = None
        self.opencode_password = None
        self.server_port = None
        self.gui = STAGE / "bin/sluice-gui"
        self.core = STAGE / "bin/router"
        self.scope_id = None
        self.session_id = None
        self.account_catalog = {}
        self.hosts_backup = None
        self.upstream_log = None
        self.cert = None
        self.combined_ca = None
        self.router_sha = None

    def dirs(self):
        for rel in [
            "home/Library/Application Support/local.modelrouter.gui.c3-runtime",
            "home/.config", "home/.local/share", "home/.local/state", "home/.cache",
            "oc-home/.config", "oc-home/.local/share", "oc-home/.local/state", "oc-home/.cache",
            "opencode-config", "seed-config", "project", "tmp", "state", "bin",
            "core", "core/state", "core/runtime", "resource", "certs",
        ]:
            path = self.root / rel
            path.mkdir(parents=True, exist_ok=True)
            os.chmod(path, 0o700)
        for path in [self.root / "home", self.root / "home/Library",
                     self.root / "home/Library/Application Support", self.root / "oc-home"]:
            os.chmod(path, 0o700)

    def verify_stage(self):
        manifest_path = STAGE / "manifest.json"
        require(manifest_path.is_file(), "build stage manifest is missing")
        manifest = json.loads(manifest_path.read_text())
        require(manifest["opencode"] == {"asset": ASSET, "version": VERSION, "sha256": ZIP_SHA},
                "staged official asset identity differs")
        require(manifest["commit"] == os.environ.get("TART_CI_SOURCE_COMMIT"),
                "staged binaries were built from a different commit")
        for name in ("router", "sluice-gui"):
            path = STAGE / "bin" / name
            require(path.is_file(), "staged binary missing: " + name)
            require(sha_file(path) == manifest["binaries"][name]["sha256"],
                    "staged binary digest differs: " + name)
        # Recompute the actual transferred source digest with the same
        # algorithm as build_stage: tracked plus non-ignored untracked files,
        # excluding generated staging trees.
        tree, count = source_digest(SOURCE)
        require(tree == manifest["source_tree_sha256"],
                "staged binaries do not match this source tree")
        require(count == manifest["source_file_count"], "source file count differs")
        require((STAGE / ASSET).is_file() and sha_file(STAGE / ASSET) == ZIP_SHA,
                "staged official archive digest differs")
        # The host stages the exact bytes copied out of the unsigned `.app`
        # bundle, not a fresh source-tree copy. Re-digest that staged tree so
        # a swapped or partially-copied resource directory fails closed here
        # instead of silently exercising different bytes in the guest.
        resource_manifest = manifest.get("resource") or {}
        staged_tree, staged_count = verify_staged_resource(manifest, STAGE)
        self.resource_tree = staged_tree
        resource_manifest = manifest["resource"]
        SUMMARY["stage"] = {
            "commit": manifest["commit"],
            "dirty": manifest["dirty"],
            "tree_sha256": tree,
            "file_count": count,
            "resource_tree_sha256": staged_tree,
            "resource_file_count": staged_count,
            "resource_source": resource_manifest.get("source"),
            "resource_app_source": resource_manifest.get("app_source"),
            "binaries": manifest["binaries"],
            "opencode_sha256": ZIP_SHA,
            "host_tmpdir": (manifest.get("host") or {}).get("tmpdir"),
            "overlay_env_unset": (manifest.get("host") or {}).get("overlay_env_unset"),
            "app": manifest.get("app"),
            "native_binary": "debug GUI probe (release .app binary pinned separately)",
        }
        # Refuse to proceed if the caller leaked a Node/Bun import overlay into
        # this process. Ambient OpenCode config paths are recorded but cannot
        # reach any child: every guest process is started with an exact env,
        # and those two keys are always rewritten to private paths.
        for key in IMPORT_OVERLAY_ENV:
            require(key not in os.environ,
                    "ambient %s is set; refusing to run with import overlays" % key)
        SUMMARY["stage"]["ambient_opencode_config"] = sorted(
            key for key in ("OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR") if key in os.environ)

    def provision(self):
        self.account_home = account_home()
        self.root, self.container, self.container_created = create_fixture_root(
            self.account_home)
        os.chmod(self.root, 0o700)
        SUMMARY["work_root"] = str(self.root)
        # Prove the fixture layout before any Core or child is started. A
        # state dir that Core's account-home container would reject is a
        # fixture bug, not a turn-time privacy failure.
        layout_problem = privacy_state_layout_error(
            self.account_home, self.root / "core" / "state")
        require(layout_problem is None, layout_problem or "privacy_state_outside_app_container")
        socket_path = runtime_socket_path(self.root)
        socket_problem = darwin_socket_path_error(socket_path)
        require(socket_problem is None, socket_problem or "runtime_socket_path_too_long")
        SUMMARY["layout"] = {
            "run_root_parent": "account Library/Application Support/ModelRouter",
            "container_created": self.container_created,
            "run_root_mode": "0700",
            "privacy_state_inside_container": True,
            "runtime_socket_path_bytes": len(os.fsencode(str(socket_path))),
            "runtime_socket_path_limit": DARWIN_SOCKET_PATH_LIMIT,
        }
        self.dirs()
        # No test binary is started before the fail-closed pf ruleset is
        # active and verified, including before resolving any mapped names.
        self.pf_apply()
        self.install_hosts()
        self.verify_egress()
        self.extract_opencode()
        shutil.copy2(self.core, self.root / "bin/router")
        os.chmod(self.root / "bin/router", 0o700)
        self.router_sha = sha_file(self.root / "bin/router")
        shutil.copy2(self.gui, self.root / "bin/sluice-gui")
        os.chmod(self.root / "bin/sluice-gui", 0o700)
        # Copy the staged product resource byte-for-byte into the private root;
        # the managed config patch then points at this copy. The staged tree was
        # re-digested in verify_stage, but re-check the private copy so a
        # mid-provision fault cannot leave different bytes in place.
        shutil.copytree(STAGE / "resource", self.root / "resource", dirs_exist_ok=True)
        for path in (self.root / "resource").rglob("*"):
            if path.is_file():
                os.chmod(path, 0o600)
        (self.root / "resource").chmod(0o700)
        private_resource, private_count = tree_digest(self.root / "resource")
        require(private_resource == self.resource_tree,
                "private resource copy differs from the staged app resource")

        self.cert, self.combined_ca = self.certs()
        (self.root / "credentials.json").write_text(json.dumps(self.credentials()))
        os.chmod(self.root / "credentials.json", 0o600)
        (self.root / "markers.json").write_text(json.dumps(
            ["TURN-%d" % n for n in range(1, 5)] + ["ANSWER-%d" % n for n in range(1, 5)]
        ))
        os.chmod(self.root / "markers.json", 0o600)
        (self.root / "turns.json").write_text(json.dumps({"turns": self.turn_specs()}))
        os.chmod(self.root / "turns.json", 0o600)
        (self.root / "trial-owner").write_text(self.nonce)
        os.chmod(self.root / "trial-owner", 0o600)

        self.write_core()
        self.start_upstream()
        self.start_core()
        self.import_credentials()
        self.prepare_native()

    def extract_opencode(self):
        archive = self.root / ASSET
        shutil.copy2(STAGE / ASSET, archive)
        require(sha_file(archive) == ZIP_SHA, "guest archive digest differs")
        result = run("unzip-opencode", ["/usr/bin/unzip", "-q", "-o", archive, "-d", self.root / "official"], timeout=180)
        require(result.returncode == 0, "could not extract the official archive")
        candidates = [p for p in (self.root / "official").rglob("opencode") if p.is_file()]
        require(bool(candidates), "official archive has no opencode executable")
        self.opencode = candidates[0]
        os.chmod(self.opencode, 0o755)
        SUMMARY["opencode"] = {
            "version_expected": VERSION,
            "asset_sha256": ZIP_SHA,
            "binary_sha256": sha_file(self.opencode),
            "binary_bytes": self.opencode.stat().st_size,
            "file": run("opencode-file", ["/usr/bin/file", self.opencode], timeout=15).stdout.strip(),
        }
        version = run("opencode-version", [self.opencode, "--version"], timeout=60)
        observed = pinned_version_line(version.stdout, VERSION)
        require(version.returncode == 0 and observed is not None,
                "opencode --version did not print the exact pinned official version "
                "(stdout %d bytes sha256 %s)"
                % (len(version.stdout or ""), sha_bytes((version.stdout or "").encode())))
        SUMMARY["opencode"]["version_output"] = observed
        SUMMARY["opencode"]["version_stdout_sha256"] = sha_bytes((version.stdout or "").encode())
        SUMMARY["opencode"]["version_stdout_len"] = len(version.stdout or "")

    def turn_specs(self):
        specs = []
        for number, label in ROUNDS:
            if label == "API":
                prompt = "TURN-%d managed switch API" % number
            else:
                prompt = "TURN-%d managed switch %s" % (number, label)
            specs.append({"number": number, "label": label, "prompt": prompt})
        return specs

    def certs(self):
        certs = self.root / "certs"
        ca_key, ca_pem = certs / "ca.key", certs / "ca.pem"
        server_key, csr, server_pem = certs / "server.key", certs / "server.csr", certs / "server.pem"
        ca_cnf, server_cnf = certs / "ca.cnf", certs / "server.cnf"
        ca_cnf.write_text("[req]\ndistinguished_name=dn\nx509_extensions=v3\nprompt=no\n"
                          "[dn]\nCN=Managed Tart CA\n[v3]\nbasicConstraints=critical,CA:TRUE\n"
                          "keyUsage=critical,keyCertSign,cRLSign\nsubjectKeyIdentifier=hash\n")
        server_cnf.write_text(
            "[req]\ndistinguished_name=dn\nprompt=no\n[dn]\nCN=chatgpt.com\n[v3]\n"
            "basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\n"
            "extendedKeyUsage=serverAuth\nsubjectAltName=@alt\n[alt]\n"
            "DNS.1=chatgpt.com\nDNS.2=api.openai.com\nDNS.3=auth.openai.com\nDNS.4=localhost\n"
            "IP.1=127.0.0.1\n"
        )
        openssl = shutil.which("openssl") or "/opt/homebrew/bin/openssl"
        run("ca", [openssl, "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2",
                   "-keyout", ca_key, "-out", ca_pem, "-config", ca_cnf], timeout=60)
        run("csr", [openssl, "req", "-new", "-newkey", "rsa:2048", "-nodes",
                    "-keyout", server_key, "-out", csr, "-config", server_cnf], timeout=60)
        run("cert", [openssl, "x509", "-req", "-in", csr, "-CA", ca_pem, "-CAkey", ca_key,
                     "-CAcreateserial", "-out", server_pem, "-days", "2", "-sha256",
                     "-extfile", server_cnf, "-extensions", "v3"], timeout=60)
        combined = self.root / "certs/combined.pem"
        roots = Path("/etc/ssl/cert.pem")
        combined.write_text(ca_pem.read_text() + "\n" + (roots.read_text(errors="replace") if roots.exists() else ""))
        for path in (ca_key, server_key):
            os.chmod(path, 0o600)
        return server_pem, combined

    def credentials(self):
        def token(label):
            value = "tart-" + label + "-" + secrets.token_urlsafe(24)
            SECRETS.append(value)
            return value
        a_access, a_refresh = token("access-a"), token("refresh-a")
        b_access, b_refresh = token("access-b"), token("refresh-b")
        router_key = token("router-key")
        self.tokens = {"account_a": a_access, "account_b": b_access, "router_key": router_key}
        self.router_key = router_key
        return [
            {"id": "cred_tart_a", "integrationID": "openai", "label": "Synthetic A", "active": True,
             "value": {"type": "oauth", "methodID": "chatgpt-browser", "refresh": a_refresh,
                       "access": a_access, "expires": 4102444800000,
                       "metadata": {"accountID": "acct-tart-a"}}},
            {"id": "cred_tart_b", "integrationID": "openai", "label": "Synthetic B", "active": False,
             "value": {"type": "oauth", "methodID": "chatgpt-token-sharing", "refresh": b_refresh,
                       "access": b_access, "expires": 4102444800000,
                       "metadata": {"clientID": "client-tart-b",
                                    "scopes": ["chatgpt.tokens.use.direct"]}}},
        ]

    def free_port(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            return sock.getsockname()[1]

    def write_core(self):
        self.data_port = self.free_port()
        self.control_port = self.free_port()
        self.api_port = self.free_port()
        core = self.root / "core"
        (core / "config.toml").write_text(
            'schema_version = 4\n[server]\ndata_addr = "127.0.0.1:%d"\ncontrol_addr = "127.0.0.1:%d"\n'
            % (self.data_port, self.control_port)
        )
        os.chmod(core / "config.toml", 0o600)
        (core / "state/router.json").write_text(json.dumps({
            "version": 6,
            "models": [{"id": "modelresponses", "name": "Managed Responses",
                        "context_limit": 1000000, "output_limit": 384000}],
            "providers": [{"id": "a", "name": "Synthetic Router A", "preset": None,
                           "protocol": "openai-responses",
                           "base_url": "http://127.0.0.1:%d/v1" % self.api_port,
                           "auth": {"type": "env", "env": "MR_MANAGED_KEY_A"},
                           "models": [{"model": "modelresponses", "upstream": "modelresponses"}]}],
            "links": [{"id": "modelresponses", "models": ["modelresponses"],
                       "model": "modelresponses", "route": [{"provider": "a"}], "attempts": 1}],
            "retired": {"providers": []},
        }))
        os.chmod(core / "state/router.json", 0o600)
        self.control_token = base64.urlsafe_b64encode(os.urandom(32)).rstrip(b"=").decode()
        data_token = base64.urlsafe_b64encode(os.urandom(32)).rstrip(b"=").decode()
        (core / "state/control-token").write_text(self.control_token)
        (core / "state/data-token").write_text(data_token)
        self.session_key = os.urandom(32)
        (core / "state/session-hmac-key").write_bytes(self.session_key)
        for name in ("control-token", "data-token", "session-hmac-key"):
            os.chmod(core / "state" / name, 0o600)
        settings = {
            "router_source": "custom", "router_path": str(self.root / "bin/router"),
            "config_path": str(core / "config.toml"), "state_dir": str(core / "state"),
            "auto_start_core": False,
        }
        app = self.root / "home/Library/Application Support/local.modelrouter.gui.c3-runtime"
        (app / "gui-settings.json").write_text(json.dumps(settings))
        os.chmod(app / "gui-settings.json", 0o600)
        (self.root / "opencode-config/opencode.json").write_text(
            json.dumps({"$schema": "https://opencode.ai/config.json"}) + "\n")
        os.chmod(self.root / "opencode-config/opencode.json", 0o600)

    def install_hosts(self):
        hosts = Path("/etc/hosts")
        self.hosts_backup = self.root / "hosts.original"
        shutil.copy2(hosts, self.hosts_backup)
        if MARKER_BEGIN in hosts.read_text(errors="replace"):
            raise Blocked("guest /etc/hosts already carries the probe marker")
        block = "\n%s\n127.0.0.1 %s\n%s\n" % (MARKER_BEGIN, " ".join(HOSTS), MARKER_END)
        result = sudo(["/usr/bin/tee", "-a", "/etc/hosts"], input_text=block, timeout=30)
        require(result.returncode == 0, "could not write the guest hosts mapping")
        sudo(["/usr/bin/dscacheutil", "-flushcache"], timeout=20)
        try:
            sudo(["/usr/bin/killall", "-HUP", "mDNSResponder"], timeout=20)
        except Exception:
            pass
        for host in HOSTS:
            infos = socket.getaddrinfo(host, 443, socket.AF_UNSPEC, socket.SOCK_STREAM)
            addresses = sorted({item[4][0] for item in infos})
            require(addresses == ["127.0.0.1"], "%s did not resolve exclusively to loopback" % host)
        SUMMARY["hosts"] = {"mapped": HOSTS, "addresses": ["127.0.0.1"]}

    def start_upstream(self):
        token_digests = {name: sha_bytes(value.encode()) for name, value in self.tokens.items()}
        (self.root / "token-digests.json").write_text(json.dumps(token_digests))
        os.chmod(self.root / "token-digests.json", 0o600)
        self.upstream_log = self.root / "upstream.jsonl"
        self.upstream_log.write_text("")
        ready = self.root / "upstream.ready"
        resets(ready)
        env = dict(os.environ, HOME=str(self.root), TMPDIR=str(self.root / "tmp"))
        proc = subprocess.Popen(
            ["/usr/bin/sudo", "-n", "/usr/bin/python3", str(Path(__file__).parent / "upstream.py"),
             "--serve", "--cert", str(self.cert), "--key", str(self.root / "certs/server.key"),
             "--tls-port", "443", "--api-port", str(self.api_port),
             "--log", str(self.upstream_log), "--ready", str(ready),
             "--tokens", str(self.root / "token-digests.json"),
             "--markers", str(self.root / "markers.json"),
             "--turns", str(self.root / "turns.json"),
             "--uid", str(os.getuid()), "--gid", str(os.getgid())],
            env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        self.proc["upstream"] = proc
        deadline = time.time() + 15
        while not ready.exists():
            require(proc.poll() is None, "fake upstream exited before readiness")
            require(time.time() < deadline, "fake upstream did not become ready")
            time.sleep(0.1)
        SUMMARY["upstream"] = json.loads(ready.read_text())

    def pf_apply(self):
        self.pf_rules = self.root / "pf.conf"
        self.pf_rules.write_text(PF_RULES)
        os.chmod(self.pf_rules, 0o600)
        sudo(["/sbin/pfctl", "-e"], timeout=15)
        result = sudo(["/sbin/pfctl", "-f", str(self.pf_rules)], timeout=30)
        require(result.returncode == 0, "could not install the fail-closed pf ruleset")
        require(sudo(["/sbin/pfctl", "-F", "states"], timeout=15).returncode == 0,
                "could not remove preexisting pf states")
        info = sudo(["/sbin/pfctl", "-s", "info"], timeout=15)
        rules = sudo(["/sbin/pfctl", "-s", "rules"], timeout=15)
        require(info.returncode == 0 and pf_reports_active(info.stdout),
                "pf is not active after loading the ruleset")
        require(rules.returncode == 0 and pf_rules_block_all(rules.stdout),
                "pf effective ruleset is not a default outbound block")

    def pf_verify(self):
        try:
            verify_loopback()
        except OSError:
            raise Blocked("local IPv4/IPv6 loopback verification failed") from None
        # Documentation-only addresses; never stimulate an OpenAI endpoint.
        for family, address in ((socket.AF_INET, "192.0.2.1"), (socket.AF_INET6, "2001:db8::1")):
            with socket.socket(family, socket.SOCK_STREAM) as denied:
                denied.settimeout(2)
                require(denied.connect_ex((address, 443)) != 0, "PF non-loopback connection succeeded")

    def verify_egress(self):
        self.pf_verify()
        SUMMARY["isolation"] = {
            "method": "pf main ruleset: loopback only, default outbound block, v4/v6 checked",
            "external_egress": "blocked",
            "loopback": "allowed",
            "mapped_names": "loopback only",
        }

    def sandboxed(self, argv, env, timeout=120, name="sandboxed", cwd=None):
        return run(name, list(argv), env=env, timeout=timeout, cwd=cwd)

    def core_env(self):
        env = {
            "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
            "HOME": str(self.root / "oc-home"), "TMPDIR": str(self.root / "tmp"),
            "XDG_CONFIG_HOME": str(self.root / "oc-home/.config"),
            "XDG_DATA_HOME": str(self.root / "oc-home/.local/share"),
            "XDG_CACHE_HOME": str(self.root / "oc-home/.cache"),
            "XDG_STATE_HOME": str(self.root / "oc-home/.local/state"),
            "ROUTER_TEST_INSTANCE": "1",
            "ROUTER_TEST_RUNTIME_ROOT": str(self.root / "core/runtime"),
            "NO_PROXY": "*", "no_proxy": "*",
            "MR_MANAGED_KEY_A": self.router_key,
        }
        return clean_child_env(env)

    def start_core(self):
        log = self.root / "core.log"
        with open(log, "wb") as handle:
            proc = subprocess.Popen(
                [str(self.root / "bin/router"),
                 "--config", str(self.root / "core/config.toml"),
                 "--state-dir", str(self.root / "core/state"), "serve"],
                env=self.core_env(), stdout=handle, stderr=subprocess.STDOUT,
            )
        self.proc["core"] = proc
        deadline = time.time() + 20
        while True:
            try:
                snapshot = self.snapshot()
                break
            except Exception:
                require(proc.poll() is None, "Core exited before the control API was ready")
                require(time.time() < deadline, "Core control API did not become ready")
                time.sleep(0.1)
        self.config_revision = snapshot["config_revision"]
        require(re.fullmatch(r"[0-9a-f]{64}", self.config_revision or ""), "Core config revision is invalid")
        SUMMARY["core"] = {
            "privacy_container": "account Library/Application Support/ModelRouter",
            "privacy_state_dir": "fixture run root/core/state",
            "binary_sha256": sha_file(self.root / "bin/router"),
            "pid": proc.pid,
            "data_addr": "127.0.0.1:%d" % self.data_port,
            "control_addr": "127.0.0.1:%d" % self.control_port,
            "config_revision": self.config_revision,
        }

    def snapshot(self):
        conn = http.client.HTTPConnection("127.0.0.1", self.control_port, timeout=3)
        try:
            conn.request("GET", "/api/v3/snapshot",
                         headers={"Authorization": "Bearer " + self.control_token})
            response = conn.getresponse()
            raw = response.read(2 * 1024 * 1024)
            require(response.status == 200, "Core snapshot status %d" % response.status)
            return json.loads(raw)
        finally:
            conn.close()

    def privacy_document(self):
        """Read the existing bounded privacy status over the control listener."""
        conn = http.client.HTTPConnection("127.0.0.1", self.control_port, timeout=3)
        try:
            conn.request("GET", "/api/v3/privacy",
                         headers={"Authorization": "Bearer " + self.control_token})
            response = conn.getresponse()
            raw = response.read(PRIVACY_DOCUMENT_LIMIT + 1)
            require(response.status == 200, "Core privacy status %d" % response.status)
            require(len(raw) <= PRIVACY_DOCUMENT_LIMIT,
                    "Core privacy document exceeds the control response budget")
            return json.loads(raw)
        except (OSError, ValueError):
            raise Failed("privacy_status_unavailable") from None
        finally:
            conn.close()

    def assert_privacy_ready(self):
        """Fail before any turn if the Core would refuse its privacy prepare."""
        document = self.privacy_document()
        problem = privacy_readiness_problem(document)
        SUMMARY["privacy"] = {**safe_privacy_summary(document), "ready": problem is None}
        require(problem is None, problem or "privacy readiness preflight failed")

    def opencode_env(self, include_config=True):
        env = {
            "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
            "HOME": str(self.root / "oc-home"), "TMPDIR": str(self.root / "tmp"),
            "XDG_CONFIG_HOME": str(self.root / "oc-home/.config"),
            "XDG_DATA_HOME": str(self.root / "oc-home/.local/share"),
            "XDG_CACHE_HOME": str(self.root / "oc-home/.cache"),
            "XDG_STATE_HOME": str(self.root / "oc-home/.local/state"),
            "OPENCODE_DB": str(self.root / "opencode.db"),
            "OPENCODE_DISABLE_AUTOUPDATE": "1",
            "OPENCODE_DISABLE_AUTOCOMPACT": "1",
            "OPENCODE_DISABLE_MODELS_FETCH": "1",
            "OPENCODE_DISABLE_LSP_DOWNLOAD": "1",
            "OPENCODE_DISABLE_PROJECT_CONFIG": "1",
            "OPENCODE_DISABLE_CHANNEL_DB": "1",
            "NO_PROXY": "*", "no_proxy": "*",
            "NODE_EXTRA_CA_CERTS": str(self.root / "certs/ca.pem"),
            "SSL_CERT_FILE": str(self.combined_ca),
        }
        if include_config:
            env["OPENCODE_CONFIG_DIR"] = str(self.root / "opencode-config")
            env["OPENCODE_CONFIG"] = str(self.root / "opencode-config/opencode.json")
        else:
            env["OPENCODE_CONFIG_DIR"] = str(self.root / "seed-config")
        if self.opencode_password:
            env["OPENCODE_PASSWORD"] = self.opencode_password
        return clean_child_env(env)

    def import_credentials(self):
        result = self.sandboxed(
            [str(self.opencode), "auth", "import", str(self.root / "credentials.json"), "--standalone"],
            self.opencode_env(include_config=False), timeout=120, name="auth-import",
            cwd=str(self.root / "project"),
        )
        require(result.returncode == 0, "opencode auth import failed")
        require("Imported 2 credentials" in (result.stderr or "") + (result.stdout or ""),
                "opencode did not import both credentials")
        SUMMARY["accounts"] = {"imported": 2, "method": "official auth import (no interactive login)"}

    def probe_env(self, action):
        env = {
            "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
            "HOME": str(self.root / "home"), "TMPDIR": str(self.root / "tmp"),
            "XDG_CONFIG_HOME": str(self.root / "home/.config"),
            "XDG_DATA_HOME": str(self.root / "home/.local/share"),
            "XDG_CACHE_HOME": str(self.root / "home/.cache"),
            "XDG_STATE_HOME": str(self.root / "home/.local/state"),
            "ROUTER_TEST_INSTANCE": "1",
            "GUI_MANAGED_PROBE": "tart",
            "GUI_MANAGED_PROBE_ROOT": str(self.root),
            "GUI_MANAGED_PROBE_NONCE": self.nonce,
            "GUI_MANAGED_PROBE_ACTION": action,
            "GUI_MANAGED_PROBE_OUT": str(self.root / "state" / (action + ".json")),
            "GUI_MANAGED_PROBE_INSTANCE": "opencode-tart-242",
            "GUI_MANAGED_PROBE_LOCATION": str(self.root / "project"),
            "GUI_MANAGED_PROBE_CORE_RUNTIME": str(self.root / "core/runtime"),
            "GUI_MANAGED_PROBE_ROUTER_SHA256": self.router_sha,
            "GUI_MANAGED_PROBE_CORE_PID": str(self.proc["core"].pid),
            "GUI_MANAGED_PROBE_CORE_ADDR": "127.0.0.1:%d" % self.control_port,
            "GUI_MANAGED_PROBE_TOKEN_SHA256": sha_bytes(self.control_token.encode()),
            "MODELROUTER_OPENCODE_CONFIG_DIR": str(self.root / "opencode-config"),
            "MODELROUTER_MANAGED_RESOURCE_DIR": str(self.root / "resource"),
        }
        if "server" in self.proc:
            env["GUI_MANAGED_PROBE_HOST_PID"] = str(self.proc["server"].pid)
            env["GUI_MANAGED_PROBE_HOST_EXE"] = str(self.opencode)
        return clean_child_env(env)

    def probe(self, action, scope=None, target=None, timeout=90):
        env = self.probe_env(action)
        if scope:
            env["GUI_MANAGED_PROBE_SCOPE"] = scope
        if target is not None:
            path = self.root / "state/target.json"
            write_json(path, target)
            env["GUI_MANAGED_PROBE_TARGET"] = str(path)
        out = Path(env["GUI_MANAGED_PROBE_OUT"])
        resets(out)
        result = self.sandboxed([str(self.root / "bin/sluice-gui")], env, timeout=timeout,
                                name="probe-" + action)
        if not out.is_file():
            code = re.fullmatch(r"managed_probe_error=([a-z0-9_]+)\s*", result.stderr or "")
            raise Failed("probe %s: %s" % (action, code[1] if code else "no_safe_result"))
        value = json.loads(out.read_text())
        require(result.returncode == 0 and value.get("ok") is True,
                "probe %s failed: %s" % (action, value.get("error")))
        return value["result"]

    def activate_plugin(self):
        # `serve` and session creation do not boot a Location's plugins; the
        # first prompt does. Send one prompt for an unknown model: OpenCode
        # activates the configured plugin before model selection, then fails
        # with provider.no-route before any provider request. The one-shot
        # session is separate from the acceptance session.
        argv = [
            str(self.opencode), "run",
            "--server", "http://127.0.0.1:%d" % self.server_port,
            "--format", "json",
            "--title", "managed-tart-plugin-warmup-" + self.nonce[:8],
            "-m", "modelrouter-warmup/plugin-activation",
            "plugin activation warmup",
        ]
        result = self.sandboxed(argv, self.opencode_env(), timeout=90, name="plugin-warmup",
                                cwd=str(self.root / "project"))
        require(result.returncode != 0, "plugin warmup unexpectedly produced a model answer")
        SUMMARY["plugin_activation"] = {
            "exit": result.returncode,
            "stdout_sha256": sha_bytes((result.stdout or "").encode()),
            "stderr_sha256": sha_bytes((result.stderr or "").encode()),
            "reason": "first prompt boots the Location plugin; unknown model fails before any provider send",
        }

    def prepare_native(self):
        prepared = self.probe("prepare")
        require(prepared.get("configured") is True and prepared.get("paired") is True,
                "Native prepare did not configure and pair")
        self.scope_id = prepared["scope_id"]
        try:
            config = json.loads((self.root / "opencode-config/opencode.json").read_text())
            providers = config.get("providers") or {}
            plugins = config.get("plugins") or []
            SUMMARY["managed_config"] = {
                "keys": sorted(config.keys()),
                "model": config.get("model"),
                "provider_keys": sorted(providers.keys()),
                "plugin_count": len(plugins),
                "plugin_packages": [str(item.get("package"))[:160] for item in plugins if isinstance(item, dict)],
                "provider_package": str((providers.get("modelrouter-managed") or {}).get("package"))[:160],
            }
        except Exception as exc:
            SUMMARY["managed_config"] = {"error": type(exc).__name__}
        SUMMARY["native"] = {
            "scope_id": self.scope_id,
            "epoch": prepared.get("epoch"),
            "expires_at": prepared.get("expires_at"),
            "configured": prepared.get("configured"),
            "paired": prepared.get("paired"),
            "resource_ready": prepared.get("resource_ready"),
            "preview_lines": prepared.get("preview_lines"),
            "binding_sha256": prepared.get("binding_sha256"),
            "capability_sha256": prepared.get("capability_sha256"),
            "config_sha256": prepared.get("config_sha256"),
            "config_bytes": prepared.get("config_bytes"),
        }

    def start_server(self):
        self.opencode_password = secrets.token_urlsafe(32)
        SECRETS.append(self.opencode_password)
        self.server_port = self.free_port()
        log = self.root / "opencode.log"
        with open(log, "wb") as handle:
            proc = subprocess.Popen(
                [str(self.opencode), "serve",
                 "--hostname", "127.0.0.1", "--port", str(self.server_port), "--print-logs"],
                env=self.opencode_env(), stdout=handle, stderr=subprocess.STDOUT,
                cwd=str(self.root / "project"),
            )
        self.proc["server"] = proc
        deadline = time.time() + 60
        while True:
            try:
                conn = http.client.HTTPConnection("127.0.0.1", self.server_port, timeout=2)
                auth = base64.b64encode(("opencode:" + self.opencode_password).encode()).decode()
                conn.request("GET", "/api/info", headers={"Authorization": "Basic " + auth})
                response = conn.getresponse()
                response.read(1024 * 1024)
                conn.close()
                if response.status == 200:
                    break
            except Exception:
                pass
            require(proc.poll() is None, "OpenCode server exited before readiness")
            require(time.time() < deadline, "OpenCode server did not become ready")
            time.sleep(0.2)
        self.activate_plugin()
        rendezvous = (self.root / "home/Library/Application Support/local.modelrouter.gui.c3-runtime"
                      / "opencode-managed/scopes" / self.scope_id / "rendezvous.json")
        deadline = time.time() + 60
        while not rendezvous.exists():
            require(proc.poll() is None, "OpenCode server exited before the plugin rendezvous")
            require(time.time() < deadline, "plugin rendezvous did not appear")
            time.sleep(0.1)
        require((rendezvous.stat().st_mode & 0o777) == 0o600, "rendezvous mode is not 0600")
        deadline = time.time() + 60
        while True:
            state = self.probe("status", scope=self.scope_id, timeout=30)
            if state.get("bridge_ready") is True:
                break
            require(time.time() < deadline, "Native did not report a live bridge")
            time.sleep(0.2)
        SUMMARY["opencode_server"] = {
            "pid": proc.pid,
            "port": self.server_port,
            "version": SUMMARY["opencode"].get("version_output"),
            "rendezvous": "present 0600",
            "bridge_ready": True,
        }

    def accounts(self):
        deadline = time.time() + 60
        while True:
            try:
                result = self.probe("accounts", scope=self.scope_id, timeout=60)
                break
            except Failed:
                require(time.time() < deadline, "Native account list/identify did not become ready")
                time.sleep(0.3)
        catalog = result.get("identified") or []
        by_method = {}
        for entry in catalog:
            method = entry.get("method")
            if method in ("chatgpt-browser", "chatgpt-token-sharing", "chatgpt-headless"):
                by_method[method] = entry
        require("chatgpt-token-sharing" in by_method and "chatgpt-browser" in by_method,
                "both synthetic accounts were not identified")
        for entry in catalog:
            require(entry.get("status") == "available", "account is not available")
        self.account_catalog = by_method
        SUMMARY["native"]["selection_revision"] = result.get("selection_revision")
        SUMMARY["native"]["catalog_revision"] = result.get("catalog_revision")
        SUMMARY["native"]["accounts"] = [
            {"method": e.get("method"), "label": e.get("label"), "status": e.get("status"),
             "ref_sha256_16": sha_bytes((e.get("connection_ref") or "").encode())[:16],
             "models": [m.get("id") for m in e.get("models", [])]}
            for e in catalog
        ]

    def select(self, target):
        result = self.probe("select", scope=self.scope_id, target=target)
        require(result.get("pending", {}).get("target") == target, "selection pending target mismatch")
        return {
            "before": result.get("before_revision"),
            "after": result.get("after_revision"),
            "target": target,
        }

    def subscription_target(self, label):
        entry = self.account_catalog[ACCOUNT_METHODS[label]]
        return {"kind": "subscription", "connection_ref": entry["connection_ref"],
                "model": "gpt-5.6-sol"}

    def api_target(self):
        return {"kind": "api", "endpoint": "modelresponses", "provider": "a",
                "model": "modelresponses", "config_revision": self.config_revision}

    def target_for(self, label):
        if label == "API":
            return self.api_target()
        return self.subscription_target(label)

    def expected_target(self, label):
        target = dict(TARGETS[label])
        if label == "API":
            target["host"] = "127.0.0.1:%d" % self.api_port
        return target

    def turn_prompt(self, number, label):
        if label == "API":
            return "TURN-%d managed switch API" % number
        return "TURN-%d managed switch %s" % (number, label)

    def start_server(self):
        self.opencode_password = secrets.token_urlsafe(32)
        SECRETS.append(self.opencode_password)
        self.server_port = self.free_port()
        log = self.root / "opencode.log"
        with open(log, "wb") as handle:
            proc = subprocess.Popen(
                [str(self.opencode), "serve",
                 "--hostname", "127.0.0.1", "--port", str(self.server_port), "--print-logs"],
                env=self.opencode_env(), stdout=handle, stderr=subprocess.STDOUT,
                cwd=str(self.root / "project"),
            )
        self.proc["server"] = proc
        deadline = time.time() + 60
        while True:
            try:
                conn = http.client.HTTPConnection("127.0.0.1", self.server_port, timeout=2)
                auth = base64.b64encode(("opencode:" + self.opencode_password).encode()).decode()
                conn.request("GET", "/api/info", headers={"Authorization": "Basic " + auth})
                response = conn.getresponse()
                response.read(1024 * 1024)
                conn.close()
                if response.status == 200:
                    break
            except Exception:
                pass
            require(proc.poll() is None, "OpenCode server exited before readiness")
            require(time.time() < deadline, "OpenCode server did not become ready")
            time.sleep(0.2)
        self.activate_plugin()
        rendezvous = (self.root / "home/Library/Application Support/local.modelrouter.gui.c3-runtime"
                      / "opencode-managed/scopes" / self.scope_id / "rendezvous.json")
        deadline = time.time() + 60
        while not rendezvous.exists():
            require(proc.poll() is None, "OpenCode server exited before the plugin rendezvous")
            require(time.time() < deadline, "plugin rendezvous did not appear")
            time.sleep(0.1)
        require((rendezvous.stat().st_mode & 0o777) == 0o600, "rendezvous mode is not 0600")
        deadline = time.time() + 60
        while True:
            state = self.probe("status", scope=self.scope_id, timeout=30)
            if state.get("bridge_ready") is True:
                break
            require(time.time() < deadline, "Native did not report a live bridge")
            time.sleep(0.2)
        SUMMARY["opencode_server"] = {
            "pid": proc.pid,
            "port": self.server_port,
            "version": SUMMARY["opencode"].get("version_output"),
            "rendezvous": "present 0600",
            "bridge_ready": True,
        }

    def accounts(self):
        deadline = time.time() + 60
        while True:
            try:
                result = self.probe("accounts", scope=self.scope_id, timeout=60)
                break
            except Failed:
                require(time.time() < deadline, "Native account list/identify did not become ready")
                time.sleep(0.3)
        catalog = result.get("identified") or []
        by_method = {}
        for entry in catalog:
            method = entry.get("method")
            if method in ("chatgpt-browser", "chatgpt-token-sharing", "chatgpt-headless"):
                by_method[method] = entry
        require("chatgpt-token-sharing" in by_method and "chatgpt-browser" in by_method,
                "both synthetic accounts were not identified")
        for entry in catalog:
            require(entry.get("status") == "available", "account is not available")
        self.account_catalog = by_method
        SUMMARY["native"]["selection_revision"] = result.get("selection_revision")
        SUMMARY["native"]["catalog_revision"] = result.get("catalog_revision")
        SUMMARY["native"]["accounts"] = [
            {"method": e.get("method"), "label": e.get("label"), "status": e.get("status"),
             "ref_sha256_16": sha_bytes((e.get("connection_ref") or "").encode())[:16],
             "models": [m.get("id") for m in e.get("models", [])]}
            for e in catalog
        ]

    def select(self, target):
        result = self.probe("select", scope=self.scope_id, target=target)
        require(result.get("pending", {}).get("target") == target, "selection pending target mismatch")
        return {
            "before": result.get("before_revision"),
            "after": result.get("after_revision"),
            "target": target,
        }

    def turn(self, number, label, turn_start):
        expected_session = self.session_id
        argv = [str(self.opencode), "run",
                "--server", "http://127.0.0.1:%d" % self.server_port,
                "--format", "json", "-m", "modelrouter-managed/modelresponses"]
        if expected_session:
            argv += ["--session", expected_session]
        else:
            argv += ["--title", "managed-tart-" + self.nonce[:8]]
        argv.append(self.turn_prompt(number, label))
        result = self.sandboxed(argv, self.opencode_env(), timeout=180, name="turn-%d" % number,
                                cwd=str(self.root / "project"))
        stdout = result.stdout or ""
        stderr = result.stderr or ""
        stream = parse_turn_stream(stdout)
        session, error = evaluate_turn(stream, number, expected_session)
        if session:
            self.session_id = session
        record = {
            "number": number,
            "label": label,
            "exit": result.returncode,
            "events": stream["events"],
            "event_types": stream["event_types"],
            "error_events": stream["error_events"][:4],
            "retry_events": stream["retry_events"][:4],
            "identity_invalid": stream["identity_invalid"],
            "assistant_answer_count": len(stream["answers"]),
            "completed_step": error is None,
            "session_sha256_16": sha_bytes((session or "").encode())[:16],
            "stdout_sha256": sha_bytes(stdout.encode()),
            "stderr_sha256": sha_bytes(stderr.encode()),
        }
        if result.returncode != 0 or error:
            # Allowlisted attribution for a failed turn: bounded metadata from
            # this run's loopback fixture and the Core snapshot, never a body,
            # header or token.
            record["upstream_tail"] = self.safe_upstream_records()
            record["core_recent_requests"] = self.safe_core_recent_requests()
            if label == "API":
                record["core_ingress"] = {"path": "/v1/responses", "observer_running":
                    self.proc["ingress"].poll() is None,
                    "matches": len(self.ingress_timestamps(turn_start))}
            raw = (stdout + "\n" + stderr).lower()
            for needle, code in (
                ("cannot find package", "plugin_package_missing"),
                ("cannot initialize", "plugin_init_failed"),
                ("provider.no-route", "provider_no_route"),
            ):
                if needle in raw:
                    record["blocker"] = code
                    break
            record["turn_error"] = error or "exit_nonzero"
            SUMMARY["rounds"].append(record)
            raise Failed("round %d did not produce a completed managed answer: %s"
                         % (number, record["turn_error"]))
        SUMMARY["rounds"].append(record)
        return record

    def upstream_records(self):
        if not self.upstream_log.exists():
            return []
        return [json.loads(line) for line in self.upstream_log.read_text().splitlines() if line.strip()]

    def safe_upstream_records(self, limit=4):
        """Bounded metadata of recent fixture requests; no body, header or token."""
        keys = ("ts", "seq", "server", "host", "path", "method", "turn",
                "message_count", "history_exact", "history_expected_count",
                "authorization_kind", "body_sha256", "markers_found")
        try:
            records = self.upstream_records()
        except (OSError, ValueError):
            return [{"unavailable": True}]
        paths = {target["path"] for target in TARGETS.values()}
        return [{**{key: record.get(key) for key in keys if key not in ("host", "path")},
                 "host": record.get("host") if record.get("host") in HOSTS else "loopback-upstream",
                 "path": record.get("path") if record.get("path") in paths else "other"}
                for record in records[-limit:]]

    def safe_core_recent_requests(self, limit=6):
        """Allowlisted snapshot rows only; no control token or raw body."""
        try:
            snapshot = self.snapshot()
        except Exception:
            return {"available": False}
        rows = snapshot.get("recent_requests")
        if not isinstance(rows, list):
            return {"available": False}
        keys = ("request_id", "endpoint", "provider", "model", "upstream_model",
                "turn", "decision", "selection_generation", "status", "commit_state",
                "upstream_status", "error_code", "started_at", "finished_at",
                "duration_ms", "ttft_ms", "session_hash")
        return {"available": True,
                "rows": [{key: row.get(key) for key in keys} for row in rows[-limit:]]}

    def verify_round(self, number, expected):
        deadline = time.time() + 15
        while True:
            records = [r for r in self.upstream_records() if r.get("turn") == number]
            if records:
                break
            require(time.time() < deadline, "no upstream request recorded for round %d" % number)
            time.sleep(0.2)
        require(len(records) == 1, "round %d produced %d upstream requests" % (number, len(records)))
        record = records[0]
        require(record.get("method") == "POST", "round %d did not send POST" % number)
        require(record["server"] == expected["server"], "round %d hit the wrong server" % number)
        if expected["host"] is not None:
            require(record["host"] == expected["host"], "round %d hit the wrong origin" % number)
        require(record["path"] == expected["path"], "round %d hit the wrong path" % number)
        require(record["authorization_kind"] == expected["authorization_kind"],
                "round %d used the wrong account/credential" % number)
        require(record.get("history_exact") is True,
                "round %d did not carry exact ordered prior history" % number)
        round_record = next(item for item in SUMMARY["rounds"] if item["number"] == number)
        round_record["upstream"] = {
            "server": record["server"],
            "host": record["host"],
            "path": record["path"],
            "method": record.get("method"),
            "authorization_kind": record["authorization_kind"],
            "authorization_sha256_16": record["authorization_sha256_16"],
            "body_sha256": record["body_sha256"],
            "message_count": record["message_count"],
            "history_expected_count": record["history_expected_count"],
            "history_sequence_sha256": record["history_sequence_sha256"],
            "turn": record["turn"],
        }
        return record

    def start_ingress(self):
        # Match the request line on Core's *data listener*. tcpdump emits only
        # packet metadata, never a pcap, HTTP headers or payload bytes.
        filt = ingress_filter(self.data_port)
        packets, ready = self.root / "ingress.metadata", self.root / "ingress.ready"
        with packets.open("wb") as stdout, ready.open("wb") as stderr:
            self.proc["ingress"] = subprocess.Popen(
                ["/usr/bin/sudo", "-n", "/usr/sbin/tcpdump", "-n", "-l", "-tt", "-i", "lo0", filt],
                stdout=stdout, stderr=stderr,
            )
        deadline = time.monotonic() + 10
        while "listening on lo0," not in ready.read_text(errors="replace"):
            require(self.proc["ingress"].poll() is None and time.monotonic() < deadline,
                    "Core ingress observer did not become ready")
            time.sleep(0.05)

    def api_core_evidence(self, before, upstream_record, turn_start):
        session_hash = core_session_hash(self.session_key, "modelresponses", self.session_id)
        deadline = time.monotonic() + 8
        while True:
            require(self.proc["ingress"].poll() is None, "Core ingress observer exited early")
            ingress = self.ingress_timestamps(turn_start)
            evidence, error = core_request_evidence(
                before, self.snapshot(), upstream_record, "modelresponses", "a", 3,
                session_hash, ingress, turn_start,
            )
            if not error or time.monotonic() >= deadline:
                break
            time.sleep(0.1)
        if error:
            raise Failed("Core request evidence failed: " + error)
        SUMMARY["core"]["api_request"] = evidence
        SUMMARY["core"]["api_request_recorded"] = True

    def ingress_timestamps(self, turn_start):
        return [float(ts) for ts in re.findall(r"(?m)^(\d+\.\d+) IP ",
                (self.root / "ingress.metadata").read_text()) if float(ts) >= turn_start]

    def round_table(self):
        table = []
        for number, label in ROUNDS:
            expected = self.expected_target(label)
            table.append({
                "number": number,
                "label": label,
                "method": ACCOUNT_METHODS.get(label),
                "kind": expected["kind"],
                "server": expected["server"],
                "host": expected["host"],
                "path": expected["path"],
                "authorization_kind": expected["authorization_kind"],
            })
        return table

    def execute(self):
        self.verify_stage()
        self.provision()
        self.start_server()
        self.accounts()
        self.assert_privacy_ready()
        if os.environ.get("MR_TART_STAGE") == "accounts":
            raise Blocked("diagnostic stage accounts complete; turns intentionally not started")
        SUMMARY["round_table"] = self.round_table()
        for number, label in ROUNDS:
            target = self.target_for(label)
            selection = self.select(target)
            before = self.snapshot() if label == "API" else None
            if label == "API":
                self.start_ingress()
            turn_start = time.time()
            self.turn(number, label, turn_start)
            record = self.verify_round(number, self.expected_target(label))
            safe_target = dict(target)
            if "connection_ref" in safe_target:
                safe_target["connection_ref_sha256_16"] = sha_bytes(safe_target.pop("connection_ref").encode())[:16]
            SUMMARY["rounds"][-1]["selection"] = {**selection, "target": safe_target}
            if label == "API":
                self.api_core_evidence(before, record, turn_start)
        SUMMARY["session_sha256_16"] = sha_bytes((self.session_id or "").encode())[:16]
        SUMMARY["result"] = "PASS"
        SUMMARY["reason"] = (
            "official OpenCode 2.4.2 completed A -> B -> API -> A with exact ordered history, "
            "one session, and a fresh correlated Core /v1/responses request"
        )

    def diagnostics(self):
        entries = {}
        for name in ("opencode.log", "core.log", "oc-home/.local/share/opencode/log/opencode.log"):
            path = self.root / name
            if not path.exists():
                continue
            try:
                lines = path.read_text(errors="replace").splitlines()
            except OSError:
                continue
            counts = {}
            for word in ("error", "fail", "plugin", "rendezvous", "managed", "denied", "sandbox"):
                counts[word] = sum(1 for line in lines if word in line.lower())
            entries[name] = {
                "line_count": len(lines),
                "keyword_counts": {key: value for key, value in counts.items() if value},
            }
        return entries

    def process_alive(self, pid):
        try:
            os.kill(pid, 0)
            return True
        except ProcessLookupError:
            return False
        except PermissionError:
            return True

    def stop_upstream_pid(self, errors):
        ready = self.root / "upstream.ready"
        if not ready.exists():
            return
        try:
            pid = json.loads(ready.read_text()).get("pid")
        except Exception:
            errors.append("upstream-ready-invalid")
            return
        if not isinstance(pid, int) or pid <= 1:
            return
        for signal_name in ("-TERM", "-KILL"):
            try:
                sudo(["/bin/kill", signal_name, str(pid)], timeout=10)
            except Exception:
                pass
            deadline = time.time() + 5
            while time.time() < deadline:
                if not self.process_alive(pid):
                    return
                time.sleep(0.1)
        if self.process_alive(pid):
            errors.append("upstream-still-alive")

    def cleanup(self):
        errors = []
        if not self.root and not (self.container and self.container_created):
            return errors
        # Never reopen egress. The Tart runner destroys this VM even on timeout;
        # it is the last fence for a child that outlived its tracked parent.
        for name in ("server", "core", "upstream", "ingress"):
            proc = self.proc.get(name)
            if proc and proc.poll() is None:
                try:
                    proc.terminate()
                    proc.wait(timeout=15)
                except Exception:
                    try:
                        proc.kill()
                        proc.wait(timeout=5)
                    except Exception as exc:
                        errors.append("%s:%s" % (name, type(exc).__name__))
            if proc and proc.poll() is None:
                errors.append("%s-still-alive" % name)
        self.stop_upstream_pid(errors)
        self.verify_ports_closed(errors)
        if errors:
            SUMMARY["cleanup_errors"] = errors
        if self.root:
            try:
                shutil.rmtree(self.root)
            except Exception as exc:
                errors.append("rmtree:%s" % type(exc).__name__)
                SUMMARY["cleanup_errors"] = errors
            if self.root.exists():
                errors.append("run-root-still-exists")
                SUMMARY["cleanup_errors"] = errors
        # A container created by this run is removed only when it is empty.
        # A preexisting container is never read or altered. Non-empty means a
        # foreign child was placed there; that content is not ours to delete.
        if self.container and self.container_created:
            try:
                os.rmdir(self.container)
            except FileNotFoundError:
                pass
            except OSError as exc:
                if exc.errno != errno.ENOTEMPTY:
                    errors.append("container-rmdir:%s" % type(exc).__name__)
                    SUMMARY["cleanup_errors"] = errors
        return errors

    def verify_ports_closed(self, errors):
        ports = [443]
        if self.api_port:
            ports.append(self.api_port)
        if self.control_port:
            ports.append(self.control_port)
        if self.data_port:
            ports.append(self.data_port)
        if self.server_port:
            ports.append(self.server_port)
        held, error = probe_closed_ports(ports)
        if error:
            errors.append(error)
            return
        for port in sorted(held):
            errors.append("port%d_still_held" % port)


def main():
    try:
        require_tart_guest(os.environ)
    except Blocked as exc:
        print("BLOCKED: " + str(exc))
        return 77
    OUT.mkdir(parents=True, exist_ok=True)
    harness = Harness()
    exit_code = 1
    cleanup_errors = []
    summary_error = False
    try:
        sudo(["/usr/bin/true"], timeout=15)
        harness.execute()
        exit_code = 0
    except Blocked as exc:
        SUMMARY["result"] = "BLOCKED"
        SUMMARY["reason"] = redact(str(exc))
        exit_code = 77
    except Failed as exc:
        SUMMARY["result"] = "FAIL"
        SUMMARY["reason"] = redact(str(exc))
        exit_code = 1
    except Exception as exc:
        SUMMARY["result"] = "FAIL"
        SUMMARY["reason"] = "unexpected: " + type(exc).__name__
        exit_code = 1
    finally:
        try:
            SUMMARY["diagnostics"] = harness.diagnostics()
        except Exception:
            SUMMARY["diagnostics"] = {"error": "diagnostics_unavailable"}
        try:
            cleanup_errors = harness.cleanup() or []
        except Exception as exc:
            cleanup_errors = ["cleanup:" + type(exc).__name__]
        SUMMARY.update(cleanup_outcome(exit_code, cleanup_errors))
        SUMMARY["finished_at"] = utcnow()
        SUMMARY["commands"] = COMMANDS
        try:
            write_json(OUT / "summary.json", SUMMARY)
        except Exception as exc:
            summary_error = True
            sys.stderr.write("could not write summary: %s\n" % (type(exc).__name__,))
        print(json.dumps({
            "result": SUMMARY.get("result"),
            "reason": SUMMARY.get("reason"),
            "cleanup": SUMMARY.get("cleanup"),
            "cleanup_errors": SUMMARY.get("cleanup_errors", []),
            "opencode_version": SUMMARY.get("opencode", {}).get("version_output"),
            "rounds": len(SUMMARY.get("rounds", [])),
            "summary": str(OUT / "summary.json"),
        }, sort_keys=True))
    return finish_exit(exit_code, cleanup_errors, summary_error)


if __name__ == "__main__":
    sys.exit(main())
