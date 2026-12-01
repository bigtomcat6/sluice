"""Own only this probe's children; never read credentials/config/state/DB or send data requests.

Usage: python3 scripts/g2-runtime.py owned|auto|external|quit PRIVATE_RUN_DIR
Run the isolated native paths preflight and build the worktree Core first (README).
"""
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
import time

MODE, run_dir = sys.argv[1:]
assert MODE in ("owned", "auto", "external", "quit")
RUN = Path(run_dir).resolve()
HOME = RUN / "home"
REPO = Path(__file__).resolve().parents[3]
LAB = REPO.parent / "router-lab"
BIN = REPO / "apps/gui/src-tauri/target/debug/sluice-gui"
assert RUN.is_dir() and (RUN.stat().st_mode & 0o077) == 0
assert RUN.stat().st_uid == os.getuid() and HOME.is_dir() and not HOME.is_symlink()
assert (HOME / ".local/bin/sluice").is_file() and not (HOME / ".local/bin/sluice").is_symlink()
CONFIG = HOME / "Library/Application Support/local.modelrouter.gui.g2-runtime"
assert CONFIG.is_dir(), "Perform native paths preflight first"
env = dict(HOME=str(HOME), GUI_G2_PROBE=MODE, PATH='/usr/bin:/bin:/usr/sbin:/sbin',
           ROUTER_TEST_INSTANCE='1', MODELROUTER_AUTOSTART_TEST='1',
           MODELROUTER_OPENCODE_CONFIG_DIR=str(RUN / 'opencode-config'),
           XDG_CONFIG_HOME=str(HOME / '.config'), XDG_STATE_HOME=str(HOME / '.local/state'),
           XDG_DATA_HOME=str(HOME / '.local/share'), XDG_CACHE_HOME=str(HOME / '.cache'),TMPDIR=str(RUN / 'tmp'))
for key in ("GUI_G0_PROBE", "VITE_GUI_G0_PROBE", "GUI_G1_PROBE"):
    env.pop(key, None)
records = []
LABEL = f"{MODE}-{time.time_ns()}"
gui = external = None
initial = None
core_children = {}


def assertion_ok(step, ok):
    return step == "ActionFocused" or ok == "true"


# Native activation can settle after set_focus returns; the later Vue/native
# confirmation read is the required assertion, not the immediate sample.
assert assertion_ok("ActionFocused", "false")
assert not assertion_ok("MenuBeforeConfirm", "false")
assert not assertion_ok("FlipRestored", "false")
assert assertion_ok("MenuBeforeConfirm", "true")


def stamp():
    return time.time_ns() // 1_000_000


def record(process, owner):
    records.append({"pid": process.pid, "owner": owner, "at_ms": stamp()})
    (RUN / f"{LABEL}-pids.json").write_text(json.dumps(records))


def listening(port):
    with socket.socket() as sock:
        return sock.connect_ex(("127.0.0.1", port)) == 0


def cli(*args):
    start = stamp()
    p = subprocess.Popen([str(LAB / "lab-router"), *args], env=env,
                         stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    record(p, "harness-cli")
    try:
        out, _ = p.communicate(timeout=15)
    except subprocess.TimeoutExpired:
        p.terminate()
        p.communicate(timeout=5)
        raise AssertionError("CLI timeout; not a pass") from None
    end = stamp()
    print(f"CLI {args[0]} exit={p.returncode} start_ms={start} return_ms={end}", flush=True)
    assert p.returncode == 0, "CLI failed; output intentionally not printed"
    return out, start, end


def status():
    raw, _, _ = cli("status", "--json")
    snapshot = json.loads(raw)
    selected = next(s["current"] for s in snapshot["selections"] if s["endpoint"] == "lab")
    assert selected in ("go-a", "go-b")
    return selected


def capture_children():
    if gui is None or gui.poll() is not None or core_children or MODE == "external":
        return
    ps = subprocess.run(["ps", "-axo", "pid=,ppid=,comm="], capture_output=True, text=True, check=True)
    for row in ps.stdout.splitlines():
        pid, ppid, command = row.strip().split(None, 2)
        if int(ppid) == gui.pid and command == str(HOME / ".local/bin/sluice"):
            pid = int(pid)
            start = subprocess.check_output(["ps", "-p", str(pid), "-o", "lstart="]).decode().strip()
            if pid not in core_children:
                core_children[pid] = start
                records.append({"pid": pid, "owner": "gui-owned-core", "ppid": gui.pid, "start": start})
                (RUN / f"{LABEL}-pids.json").write_text(json.dumps(records))
                print(f"owned_core_pid={pid}", flush=True)


def owned_running():
    if external and external.poll() is None:
        return True
    for pid, start in core_children.items():
        current = subprocess.run(["ps", "-p", str(pid), "-o", "lstart="], capture_output=True, text=True, timeout=5)
        if current.stdout.strip() == start:
            return True
    return False


for port in (18787, 18788, 14210):
    assert not listening(port), f"BLOCKED: port {port} occupied; do not kill unknown process"
settings = {"router_path": str(LAB / "lab-router"), "config_path": str(LAB / "core/config.toml"),
            "state_dir": str(LAB / "core/state"), "auto_start_core": MODE in ("auto", "external")}
fd = os.open(CONFIG / "gui-settings.json", os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
with os.fdopen(fd, "w") as stream:
    json.dump(settings, stream)
assert (CONFIG / "gui-settings.json").stat().st_mode & 0o777 == 0o600
log_path = RUN / f"{LABEL}.log"
assert not log_path.exists(), "Use a fresh private directory for each repeat"
events = []
seen = 0
hidden = switched = checked = None
try:
    if MODE == "external":
        external_log = (RUN / f"{LABEL}-core.log").open("wb")
        external = subprocess.Popen([str(LAB / "lab-router"), "serve"], env=env,
                                    stdin=subprocess.DEVNULL, stdout=external_log, stderr=subprocess.STDOUT)
        record(external, "harness-owned-external-core")
        until = time.monotonic() + 15
        while not listening(18788):
            assert external.poll() is None and time.monotonic() < until
            time.sleep(.05)
        initial = status()
    with log_path.open("wb") as log:
        gui = subprocess.Popen([str(BIN)], env=env, stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT)
        record(gui, "harness-gui")
        until = time.monotonic() + (740 if MODE == "owned" else 80)
        while True:
            capture_children()
            lines = log_path.read_text(errors="replace").splitlines()
            for line in lines[seen:]:
                match = re.fullmatch(r"G2 step=(\w+) ok=(true|false) at_ms=(\d+)", line)
                if not match:
                    continue
                step, ok, at = match.groups()
                at = int(at)
                events.append((step, ok, at))
                print(line, flush=True)
                assert assertion_ok(step, ok), "native probe assertion failed"
                if step in ("InitialGoA", "InitialGoB"):
                    initial = "go-a" if step == "InitialGoA" else "go-b"
                if step == "MenuBeforeConfirm" and not checked:
                    assert status() == "go-a", "selection changed before confirmation"
                    assert not any(e[0] == "SelectSend" for e in events[events.index(next(e for e in events if e[0] == "Baseline")) + 1:])
                    checked = True
                    print("before_confirm_cli_go_a=true zero_post=true", flush=True)
                if step == "MenuCancel":
                    assert status() == "go-a"
                    print("cancel_cli_go_a=true", flush=True)
                if step == "Hidden":
                    hidden = at
                if step == "NativeGoB" and switched:
                    print(f"hidden_cli_to_native_ms={at - switched[0]} return_to_native_ms={at - switched[1]}", flush=True)
                    assert at - switched[0] <= 2200, "G2 latency failed; stop, never replace with Rust polling"
            seen = len(lines)
            if hidden and not switched and stamp() - hidden >= 600100:
                _, start, end = cli("use", "go-b", "--endpoint", "lab")
                switched = (start, end)
                print(f"continuous_hidden_before_cli_ms={start-hidden}", flush=True)
            if gui.poll() is not None:
                break
            assert time.monotonic() < until, "probe timeout; not a pass"
            time.sleep(.05)
        assert gui.returncode == 0
    assert any(e[0] == ("QuitConfirm" if MODE == "quit" else "Complete") for e in events)
    assert sum(e[0] == "CoreStart" for e in events) == (0 if MODE == "external" else 1)
    if MODE == "auto":
        assert next(i for i, e in enumerate(events) if e[0] == "ConnectFailed") < next(i for i, e in enumerate(events) if e[0] == "CoreStart")
    if MODE == "owned":
        assert switched and any(e[0] == "CliObserved" for e in events)
        first = next(i for i, e in enumerate(events) if e[0] == "Baseline")
        confirm = next(i for i, e in enumerate(events) if e[0] == "MenuConfirmed")
        assert sum(e[0] == "SelectSend" for e in events[first:confirm]) == 1
        segment = [e for e in events if hidden <= e[2] <= switched[1]]
        assert not any(e[0] in ("SnapshotSend", "EventsSend", "CoreStart", "SelectSend", "ActionFocused") for e in segment)
        print("one_post_per_menu_confirm=true hidden_no_reconnect_or_native_wake=true", flush=True)
    if external:
        assert external.poll() is None and listening(18788)
        assert status() == initial
        print("external_survived_gui_no_stop=true", flush=True)
finally:
    # No unknown listener/process is ever signalled; preserve state and the original selection.
    cleanup_errors = []
    try:
        if initial and owned_running() and listening(18788):
            if status() != initial:
                cli("use", initial, "--endpoint", "lab")
    except Exception as error:
        cleanup_errors.append(f"restore_selection:{type(error).__name__}")
    finally:
        # Each owned resource gets its own attempt, even if an earlier wait fails.
        for owner, process in (("gui", gui), ("external", external)):
            try:
                if process and process.poll() is None:
                    process.terminate()
                    code = process.wait(timeout=40)
                    print(f"{owner}_exit={code}", flush=True)
            except Exception as error:
                cleanup_errors.append(f"{owner}:{type(error).__name__}")
        for pid, start in core_children.items():
            try:
                current = subprocess.run(["ps", "-p", str(pid), "-o", "lstart="],
                                         capture_output=True, text=True, timeout=5)
                if current.stdout.strip() == start:
                    os.kill(pid, 15)
            except Exception as error:
                cleanup_errors.append(f"owned_core_{pid}:{type(error).__name__}")
        try:
            until = time.monotonic() + 40
            while listening(18788) and time.monotonic() < until:
                time.sleep(.1)
            assert not listening(18788) and not listening(18787), "owned lab ports not released"
            print("lab_ports_released=true", flush=True)
        except Exception as error:
            cleanup_errors.append(f"lab_ports:{type(error).__name__}")
    if cleanup_errors:
        raise AssertionError("cleanup failed: " + ", ".join(cleanup_errors))
print(f"scenario={MODE} PASS gui_exit=0", flush=True)
