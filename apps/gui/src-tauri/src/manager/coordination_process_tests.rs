//! Task 8 checkpoint B2: the native coordination process matrix.
//!
//! Every case owns an exclusive private HOME with an explicit custom test
//! runtime root (`<home>/test-runtime`) validated by the production
//! `platform.ValidateTestRuntimeRoot` boundary: it is absolute, not a symlink,
//! and outside the official Application Support config/state/runtime trees. Every
//! actual Core/manager child of this matrix receives `ROUTER_TEST_INSTANCE=1`
//! plus that explicit root, and only that marker/root.
//!
//! The GUI-helper processes are independent executions of this test binary; each
//! drives the same production `CoreManager::startup_recovering` body (through
//! the Task 7 `startup_recovering_for_test` delegate), real Go selection through
//! a test-only `go test -c` CLI helper process, and the real bound manager
//! started through the shared production command/setup/start owner. The
//! `#[cfg(test)]` spawn delegate appends only the existing
//! `--test-runtime-root` parser flag and the test-instance marker; production
//! argv, environment, permissions and semantics are unchanged.
//!
//! The Go helper process is a test binary: it dispatches the real
//! `supervise bootstrap ...` argv through the production CLI entry, with only an
//! explicit fixture `TrustPolicy` for staging and an explicit validated private
//! test-root dependency. It never becomes a production command and it computes
//! the selection through the real `SelectManagerRecovery` under the real manager
//! lock.

#![cfg(test)]

use crate::core::CoreManager;
use crate::manager::bootstrap::Candidate;
use crate::manager::recovery::ManagerRecoverySelection;
use crate::manager::{
    hash::sha256_reader, ManagerAction, ManagerClient, ManagerError, ManagerPaths, Runtime,
};
use serde::{Deserialize, Serialize};
use std::{
    collections::BTreeMap,
    ffi::OsStr,
    fs,
    io::{Read, Write},
    os::unix::{
        fs::{FileTypeExt, PermissionsExt},
        net::{UnixListener, UnixStream},
    },
    path::{Path, PathBuf},
    process::{Child, Command, ExitStatus, Stdio},
    sync::{
        atomic::{AtomicBool, AtomicUsize, Ordering},
        Arc, Mutex,
    },
    time::{Duration, Instant},
};

pub(crate) const HELPER_ENV: &str = "MR_COORD_GUI_SCENARIO";
pub(crate) const FIXTURE_ENV: &str = "MR_COORD_HELPER_FIXTURE";
/// Test-only injection: the helper hangs after it really started its manager
/// child, so the timeout cleanup path can be driven without a product change.
pub(crate) const HANG_ENV: &str = "MR_COORD_HELPER_HANG_AFTER_SPAWN";
pub(crate) const HOME_ENV: &str = "MR_COORD_HELPER_HOME";
pub(crate) const TOOLS_ENV: &str = "MR_COORD_HELPER_TOOLS";
pub(crate) const CACHE_ENV: &str = "MR_COORD_HELPER_CACHE";
pub(crate) const OUT_ENV: &str = "MR_COORD_HELPER_OUT";
pub(crate) const EXPECT_ENV: &str = "MR_COORD_HELPER_EXPECT";
pub(crate) const EXPECT_CANDIDATE_ENV: &str = "MR_COORD_HELPER_EXPECT_CANDIDATE";

const GO_PREP_ENV: &str = "MR_COORD_GO_PREP";
const GO_INSPECT_ENV: &str = "MR_COORD_GO_INSPECT";
const GO_SELECTION_LOG_ENV: &str = "MR_COORD_GO_SELECTION_LOG";
const GO_OUT_ENV: &str = "MR_COORD_GO_OUT";
const GO_ROUTER_A_ENV: &str = "MR_COORD_GO_ROUTER_A";
const GO_ROUTER_B_ENV: &str = "MR_COORD_GO_ROUTER_B";
const GO_CASE_DIR_ENV: &str = "MR_COORD_GO_CASE_DIR";
const GO_MODE_ENV: &str = "MR_COORD_GO_MODE";
const GO_ACCEPTED_ID_ENV: &str = "MR_COORD_GO_ACCEPTED_ID";
const GO_TEST_ROOT_ENV: &str = "MR_COORD_GO_TEST_ROOT";

/// The only inherited variables a test child of this matrix may keep. They are
/// toolchain/path variables with known shapes; every other variable the runner
/// happens to export (provider keys, CI tokens, cloud credentials) is dropped
/// from the fixture ancestor by [`isolated_command`] and can therefore never be
/// inherited by a manager child or appear in a receipt.
const INHERITED_ENV_ALLOWLIST: &[&str] = &["PATH", "TMPDIR", "HOME", "GOCACHE", "GOMODCACHE"];

/// The only environment variables an actual spawned manager child may carry:
/// the explicit private HOME and synthetic test marker set by the shared spawn
/// owner, plus the allowlisted toolchain paths. Any other token in the observed
/// `ps eww` environment is a receipt-privacy failure.
const MANAGER_CHILD_ENV_ALLOWLIST: &[&str] = &["HOME", "ROUTER_TEST_INSTANCE", "PATH", "TMPDIR"];

/// Build one test child with an explicit allowlist environment. Production
/// inheritance is untouched: this helper is only used for test helpers, the Go
/// fixture/toolchain processes and the real capture child of the spawn
/// regression.
fn isolated_command(program: impl AsRef<OsStr>) -> Command {
    let mut command = Command::new(program);
    command.env_clear();
    for key in INHERITED_ENV_ALLOWLIST {
        if let Some(value) = std::env::var_os(key) {
            command.env(key, value);
        }
    }
    command
}

/// The explicit custom test runtime root of every case: private, absolute and
/// outside the official Application Support tree.
const TEST_ROOT_DIR: &str = "test-runtime";

const ACCEPTED_ID: &str = "30000000000000000000000000000001";
const OBSERVE_SOCKET: &str = "observe.sock";

#[allow(dead_code)]
#[derive(Debug, Clone, Deserialize)]
pub(crate) struct FixtureMeta {
    pub home: String,
    pub test_instance: bool,
    pub root: String,
    pub versions: String,
    pub socket: String,
    pub lock: String,
    pub state: String,
    pub manager_log: String,
    pub source_app_b: String,
    pub mode: String,
    pub accepted_id: String,
    pub accepted_revision: String,
    pub request_digest: String,
    pub claim_id: String,
    pub candidate_a: Candidate,
    pub candidate_b: Candidate,
    pub manifest_sha256: String,
    pub manifest_raw_sha256: String,
    pub journal_raw_sha256: String,
    pub journal_revision: String,
    pub journal_bytes: u64,
    pub built_router_hashes: BTreeMap<String, String>,
}

#[derive(Debug, Clone, Deserialize)]
pub(crate) struct InspectResult {
    pub method: String,
    pub request_digest: String,
    pub accepted_revision: String,
    pub state: String,
    pub completed_revision: Option<String>,
    pub result_code: String,
    pub candidate_id: String,
    pub successor_build: Option<serde_json::Value>,
    pub manifest_sha256: String,
}

#[allow(dead_code)]
#[derive(Debug, Clone, Deserialize)]
pub(crate) struct InspectDoc {
    pub root: String,
    pub revision: String,
    pub journal_raw_sha256: String,
    pub journal_bytes: u64,
    pub execution_present: bool,
    pub execution_kind: String,
    pub execution_phase: String,
    pub execution_operation_id: String,
    pub coordination_count: usize,
    pub result: Option<InspectResult>,
    pub job_present: bool,
    pub launch_target_present: bool,
    pub manual_stop_present: bool,
    pub recent_commands: usize,
    pub socket_present: bool,
    pub test_instance_present: bool,
    pub instance_present: bool,
    pub core_log_bytes: u64,
    pub manager_log_bytes: u64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub(crate) struct WireEvent {
    pub method: String,
    pub id: String,
    /// The `payload.operation_id` a query names, when present.
    pub target: String,
    pub forwarded: bool,
}

/// One observed wire exchange. It records the request frames the production
/// client actually sent, in order, so startup can prove the handoff result was
/// confirmed before the status observation. It forwards bytes unchanged.
pub(crate) struct WireObserver {
    events: Arc<Mutex<Vec<WireEvent>>>,
}

impl WireObserver {
    pub(crate) fn start(path: &Path, target: &Path) -> std::io::Result<Self> {
        let listener = UnixListener::bind(path)?;
        fs::set_permissions(path, fs::Permissions::from_mode(0o600))?;
        let events = Arc::new(Mutex::new(Vec::new()));
        let captured = events.clone();
        let target = target.to_path_buf();
        std::thread::spawn(move || {
            for stream in listener.incoming() {
                let Ok(mut client) = stream else { continue };
                let mut header = [0u8; 4];
                if client.read_exact(&mut header).is_err() {
                    continue;
                }
                let length = u32::from_be_bytes(header) as usize;
                if length == 0 || length > crate::manager::MAX_FRAME_BYTES {
                    continue;
                }
                let mut body = vec![0u8; length];
                if client.read_exact(&mut body).is_err() {
                    continue;
                }
                let value: serde_json::Value = match serde_json::from_slice(&body) {
                    Ok(value) => value,
                    Err(_) => {
                        captured.lock().unwrap().push(WireEvent {
                            method: "<undecodable>".into(),
                            id: String::new(),
                            target: String::new(),
                            forwarded: false,
                        });
                        continue;
                    }
                };
                let method = value
                    .get("method")
                    .and_then(serde_json::Value::as_str)
                    .unwrap_or("")
                    .to_owned();
                let id = value
                    .get("id")
                    .and_then(serde_json::Value::as_str)
                    .unwrap_or("")
                    .to_owned();
                let target_id = value
                    .get("payload")
                    .and_then(|payload| payload.get("operation_id"))
                    .and_then(serde_json::Value::as_str)
                    .unwrap_or("")
                    .to_owned();
                let Some(mut upstream) = connect_short(&target) else {
                    captured.lock().unwrap().push(WireEvent {
                        method,
                        id,
                        target: target_id,
                        forwarded: false,
                    });
                    continue;
                };
                let mut frame = header.to_vec();
                frame.extend_from_slice(&body);
                if upstream.write_all(&frame).is_err() {
                    captured.lock().unwrap().push(WireEvent {
                        method,
                        id,
                        target: target_id,
                        forwarded: false,
                    });
                    continue;
                }
                let mut reply_header = [0u8; 4];
                if upstream.read_exact(&mut reply_header).is_err() {
                    captured.lock().unwrap().push(WireEvent {
                        method,
                        id,
                        target: target_id,
                        forwarded: false,
                    });
                    continue;
                }
                let reply_length = u32::from_be_bytes(reply_header) as usize;
                if reply_length == 0 || reply_length > crate::manager::MAX_FRAME_BYTES {
                    continue;
                }
                let mut reply_body = vec![0u8; reply_length];
                if upstream.read_exact(&mut reply_body).is_err() {
                    continue;
                }
                let mut reply = reply_header.to_vec();
                reply.extend_from_slice(&reply_body);
                let _ = client.write_all(&reply);
                captured.lock().unwrap().push(WireEvent {
                    method,
                    id,
                    target: target_id,
                    forwarded: true,
                });
            }
        });
        Ok(Self { events })
    }

    pub(crate) fn events(&self) -> Vec<WireEvent> {
        self.events.lock().unwrap().clone()
    }
}

fn connect_short(path: &Path) -> Option<UnixStream> {
    let deadline = Instant::now() + Duration::from_millis(500);
    loop {
        match UnixStream::connect(path) {
            Ok(stream) => return Some(stream),
            Err(_) if Instant::now() < deadline => std::thread::sleep(Duration::from_millis(20)),
            Err(_) => return None,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
struct SelectedSummary {
    candidate_id: String,
    path: String,
    build_id: String,
    version: String,
    commit: String,
    code_sha256: String,
    binary_sha256: String,
    handoff_operation_id: Option<String>,
    handoff_request_digest: Option<String>,
    handoff_accepted_revision: Option<String>,
    handoff_manifest_sha256: Option<String>,
    handoff_successor_build_id: Option<String>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
struct HelperReport {
    scenario: String,
    home: String,
    root: String,
    cached: bool,
    entry: String,
    outcome: String,
    error_code: Option<String>,
    error_request_id: Option<String>,
    status_revision: Option<String>,
    monitor_connected: Option<bool>,
    action_reply_error: Option<String>,
    spawn_attempts: usize,
    spawn_error: Option<String>,
    selected: Option<SelectedSummary>,
    manifest_reverified: bool,
    frozen_manifest_sha256: Option<String>,
    events: Vec<WireEvent>,
    manager_pids: Vec<u32>,
    /// The actual observed command tokens of the spawned manager: argv followed
    /// by the `ps eww` environment tokens. Empty when no manager was spawned.
    manager_tokens: Vec<String>,
    manager_gone: bool,
    socket_present_after: bool,
    manager_log_tail: String,
    elapsed_ms: u128,
}

/// Test-only helper process entry. It runs exactly one production entry body in
/// its own process, observes the wire order, then stops only the manager child
/// it spawned (matched by this fixture's unique private copy path).
pub(crate) fn run_coordination_process_case(scenario: &str) {
    let started = Instant::now();
    let home = PathBuf::from(std::env::var(HOME_ENV).expect("helper HOME"));
    let tools = PathBuf::from(std::env::var(TOOLS_ENV).expect("helper tools"));
    let fixture_path = PathBuf::from(std::env::var(FIXTURE_ENV).expect("helper fixture"));
    let out_path = PathBuf::from(std::env::var(OUT_ENV).expect("helper output"));
    let cached = std::env::var(CACHE_ENV).as_deref() == Ok("a");
    let fixture: FixtureMeta =
        serde_json::from_slice(&fs::read(&fixture_path).expect("fixture metadata"))
            .expect("fixture metadata shape");
    let canonical_home = home.canonicalize().expect("canonical helper home");
    assert_eq!(
        fixture.home,
        canonical_home.to_string_lossy().to_string(),
        "the fixture HOME is not this helper's private HOME"
    );
    assert!(
        fixture.test_instance,
        "the fixture must run in the explicit test instance mode"
    );
    assert_eq!(
        std::env::var(GO_TEST_ROOT_ENV).ok().as_deref(),
        Some(fixture.root.as_str()),
        "the fixture root is not the explicit custom test runtime root"
    );
    assert!(
        Path::new(&fixture.root).starts_with(&canonical_home),
        "fixture root escapes the private home"
    );
    let official = official_runtime_root(&canonical_home);
    assert!(
        Path::new(&fixture.root) != official
            && !Path::new(&fixture.root).starts_with(&official)
            && !official.starts_with(Path::new(&fixture.root)),
        "fixture root overlaps the official runtime tree"
    );
    let paths = ManagerPaths::for_root(PathBuf::from(&fixture.root));
    assert!(paths.validate().is_ok(), "fixture paths are not canonical");

    let observe = home.join(OBSERVE_SOCKET);
    // The socket file is this helper's own private case artifact; a previous
    // helper in the same fixture may have left it behind.
    let _ = fs::remove_file(&observe);
    let observer = WireObserver::start(&observe, Path::new(&fixture.socket)).expect("observer");
    let attempts = Arc::new(Mutex::new(0usize));
    let spawn_failure = Arc::new(Mutex::new(None::<String>));
    let selected_summary = Arc::new(Mutex::new(None::<SelectedSummary>));
    let pids = Arc::new(Mutex::new(Vec::<u32>::new()));
    let tokens = Arc::new(Mutex::new(Vec::<Vec<String>>::new()));

    let expected = if std::env::var(EXPECT_CANDIDATE_ENV).as_deref() == Ok("a") {
        fixture.candidate_a.clone()
    } else {
        fixture.candidate_b.clone()
    };
    let expected_handoff = std::env::var(EXPECT_ENV).as_deref() == Ok("handoff");
    let expected_id = fixture.accepted_id.clone();
    let expected_digest = fixture.request_digest.clone();
    let expected_revision = fixture.accepted_revision.clone();
    let expected_manifest = fixture.manifest_sha256.clone();
    let spawn_paths = paths.clone();
    let spawn_home = home.clone();
    let captured_attempts = attempts.clone();
    let captured_failure = spawn_failure.clone();
    let captured_selected = selected_summary.clone();
    let captured_pids = pids.clone();
    let captured_tokens = tokens.clone();
    let observer_manifest = expected_manifest.clone();

    // Explicit startup/action rows retain real Go selection under private
    // test-instance paths. Plain status/monitor must not reach this wrapper.
    // Clearing the marker for the action lets its production recovery owner
    // run; the wrapper restores isolation for the selection CLI.
    let entry_tools = if matches!(
        scenario,
        "status" | "monitor" | "status_after_startup" | "monitor_after_startup" | "action"
    ) {
        let wrapper = home.join("go-helper-entry.sh");
        fs::write(
            &wrapper,
            format!(
                "#!/bin/sh\nexport ROUTER_TEST_INSTANCE=1\nexec '{}' \"$@\"\n",
                tools.display()
            ),
        )
        .expect("entry selection wrapper");
        fs::set_permissions(&wrapper, fs::Permissions::from_mode(0o700))
            .expect("entry selection wrapper mode");
        wrapper
    } else {
        tools
    };
    let runtime = Runtime::with_client(
        paths.clone(),
        home.clone(),
        ManagerClient::new(observe.clone()),
    )
    .with_tools(entry_tools, PathBuf::from(&fixture.source_app_b))
    .with_spawner(Arc::new(move |selection: &ManagerRecoverySelection| {
        {
            let mut count = captured_attempts.lock().unwrap();
            *count += 1;
            assert!(*count <= 1, "a single trigger must never spawn twice");
        }
        let candidate = &selection.candidate;
        assert_eq!(
            candidate.candidate_id, expected.candidate_id,
            "the selected copy is not the frozen successor"
        );
        assert_eq!(candidate.path, expected.path);
        let summary = SelectedSummary {
            candidate_id: candidate.candidate_id.clone(),
            path: candidate.path.to_string_lossy().into_owned(),
            build_id: candidate.build.build_id.clone(),
            version: candidate.build.version.clone(),
            commit: candidate.build.commit.clone(),
            code_sha256: candidate.build.code_sha256.clone(),
            binary_sha256: candidate.build.binary_sha256.clone(),
            handoff_operation_id: selection
                .handoff
                .as_ref()
                .map(|binding| binding.operation_id.as_str().to_owned()),
            handoff_request_digest: selection
                .handoff
                .as_ref()
                .map(|binding| binding.request_digest.clone()),
            handoff_accepted_revision: selection
                .handoff
                .as_ref()
                .map(|binding| binding.accepted_revision.as_str().to_owned()),
            handoff_manifest_sha256: selection
                .handoff
                .as_ref()
                .map(|binding| binding.manifest_sha256.clone()),
            handoff_successor_build_id: selection
                .handoff
                .as_ref()
                .map(|binding| binding.successor_build.build_id.clone()),
        };
        if expected_handoff {
            assert_eq!(
                summary.handoff_operation_id.as_deref(),
                Some(expected_id.as_str())
            );
            assert_eq!(
                summary.handoff_request_digest.as_deref(),
                Some(expected_digest.as_str())
            );
            assert_eq!(
                summary.handoff_accepted_revision.as_deref(),
                Some(expected_revision.as_str())
            );
            assert_eq!(
                summary.handoff_manifest_sha256.as_deref(),
                Some(observer_manifest.as_str())
            );
            assert_eq!(
                summary.handoff_successor_build_id.as_deref(),
                Some(expected.build.build_id.as_str())
            );
        } else {
            assert!(
                summary.handoff_operation_id.is_none(),
                "an ordinary selection must not invent a handoff"
            );
        }
        *captured_selected.lock().unwrap() = Some(summary);
        match crate::manager::bootstrap::spawn_manager_process_for_test(
            &spawn_paths,
            &spawn_home,
            selection,
        ) {
            Ok(()) => {
                if let Some(pid) = wait_manager_pid(&candidate.path, Duration::from_secs(3)) {
                    captured_pids.lock().unwrap().push(pid);
                    captured_tokens
                        .lock()
                        .unwrap()
                        .push(manager_process_tokens(pid));
                }
                if std::env::var(HANG_ENV).is_ok() {
                    // Test-only injection: hang after the real manager child was
                    // started, so the matrix can drive its timeout cleanup path.
                    loop {
                        std::thread::sleep(Duration::from_secs(1));
                    }
                }
                Ok(())
            }
            Err(error) => {
                *captured_failure.lock().unwrap() = Some(format!("{error:?}"));
                Err(error)
            }
        }
    }));

    if cached {
        runtime.seed_cached_candidate(fixture.candidate_a.clone());
    }
    let core = CoreManager::from_runtime(runtime);

    let entry = scenario.to_owned();
    let mut report = HelperReport {
        scenario: scenario.to_owned(),
        home: home.to_string_lossy().into_owned(),
        root: fixture.root.clone(),
        cached,
        entry: entry.clone(),
        outcome: "ok".into(),
        manager_pids: Vec::new(),
        ..HelperReport::default()
    };

    let after_startup = scenario.ends_with("_after_startup");
    if after_startup {
        core.startup_recovering_for_test()
            .expect("explicit startup owns recovery");
    }
    let operation = scenario.strip_suffix("_after_startup").unwrap_or(scenario);
    let outcome: Result<(), ManagerError> = match operation {
        "startup" => core.startup_recovering_for_test(),
        // Read entries never select. Action retains production recovery; the
        // separately named after-startup rows have an explicit recovery owner.
        // The action selects/spawns/negotiates hello under the injected
        // isolated Runtime. Plain observations only send status to the socket.
        // The selection wrapper restores the child CLI isolation marker.
        "status" | "monitor" | "action" => {
            std::env::remove_var("ROUTER_TEST_INSTANCE");
            let result = match operation {
                "status" => core.status().map(|status| {
                    report.status_revision = Some(status.revision.as_str().to_owned());
                }),
                "monitor" => {
                    let snapshot = core.manager_snapshot();
                    report.monitor_connected = Some(snapshot.connected);
                    if let Some(status) = snapshot.status {
                        report.status_revision = Some(status.revision.as_str().to_owned());
                    }
                    if snapshot.connected {
                        Ok(())
                    } else {
                        Err(ManagerError::new(
                            snapshot.code.unwrap_or(crate::error::Code::Protocol),
                        ))
                    }
                }
                "action" => core
                    .manager_action(ManagerAction::SetAutoPolicy {
                        expected_revision: crate::manager::Revision::parse(
                            &fixture.journal_revision,
                        )
                        .expect("Go fixture baseline revision"),
                        enabled: true,
                    })
                    .map(|reply| {
                        report.action_reply_error =
                            reply.error.as_ref().map(|error| error.code.clone());
                        if reply.error.is_some() {
                            report.outcome = "reply_error".into();
                        }
                    }),
                _ => unreachable!("guarded by the outer match"),
            };
            std::env::set_var("ROUTER_TEST_INSTANCE", "1");
            result
        }
        other => panic!("unknown coordination process scenario {other:?}"),
    };
    if let Err(error) = &outcome {
        report.outcome = "error".into();
        report.error_code = Some(format!("{:?}", error.code));
        report.error_request_id = error.request_id.as_ref().map(|id| id.as_str().to_owned());
        if report.spawn_error.is_none() {
            report.spawn_error = None;
        }
    }

    // Independent verification of the actual frozen manifest bytes (never the
    // journal): the production selection also performs this check.
    let manifest_raw =
        fs::read(&fixture.candidate_b.manifest_path).expect("frozen manifest is readable");
    let manifest_sha = sha256_reader(manifest_raw.as_slice()).expect("manifest digest");
    assert_eq!(
        manifest_sha, fixture.manifest_sha256,
        "frozen manifest bytes changed"
    );
    assert_eq!(
        manifest_sha, fixture.manifest_raw_sha256,
        "manifest digests disagree"
    );
    report.manifest_reverified = true;
    report.frozen_manifest_sha256 = Some(manifest_sha);

    report.selected = selected_summary.lock().unwrap().clone();
    report.spawn_attempts = *attempts.lock().unwrap();
    report.spawn_error = spawn_failure.lock().unwrap().clone();
    report.events = observer.events();

    let observed = pids.lock().unwrap().clone();
    report.manager_pids = observed.clone();
    report.manager_tokens = tokens.lock().unwrap().first().cloned().unwrap_or_default();
    // Both fixture copies are private to this case; only the selected one can
    // be running, and only those exact paths are ever signalled.
    let cleanup = [
        fixture.candidate_a.path.clone(),
        fixture.candidate_b.path.clone(),
    ];
    for path in &cleanup {
        for pid in &observed {
            stop_private_manager(*pid, path);
        }
        for pid in manager_processes(path) {
            stop_private_manager(pid, path);
        }
    }
    report.manager_gone = cleanup
        .iter()
        .all(|path| wait_processes_gone(path, Duration::from_secs(6)));
    report.socket_present_after = fs::symlink_metadata(&fixture.socket)
        .map(|meta| meta.file_type().is_socket())
        .unwrap_or(false);
    report.manager_log_tail = fs::read(&fixture.manager_log)
        .map(|raw| String::from_utf8_lossy(&raw).chars().take(4096).collect())
        .unwrap_or_default();
    report.elapsed_ms = started.elapsed().as_millis();

    let raw = serde_json::to_vec(&report).expect("helper report");
    fs::write(&out_path, raw).expect("write helper report");
    let _ = fs::remove_file(&observe);
}

fn official_runtime_root(home: &Path) -> PathBuf {
    crate::paths::data_root(home).join("runtime")
}

fn manager_process_tokens(pid: u32) -> Vec<String> {
    let output = Command::new("ps")
        .args(["eww", "-p", &pid.to_string(), "-o", "command="])
        .output()
        .expect("ps");
    String::from_utf8_lossy(&output.stdout)
        .split_whitespace()
        .map(str::to_owned)
        .collect()
}

fn manager_processes(candidate: &Path) -> Vec<u32> {
    let prefix = format!("{} supervise run", candidate.display());
    let output = Command::new("ps")
        .args(["-axo", "pid=,command="])
        .output()
        .expect("ps");
    String::from_utf8_lossy(&output.stdout)
        .lines()
        .filter_map(|line| {
            let line = line.trim_start();
            let (pid, command) = line.split_once(char::is_whitespace)?;
            let command = command.trim_start();
            if command.starts_with(&prefix) {
                pid.parse::<u32>().ok()
            } else {
                None
            }
        })
        .collect()
}

fn wait_manager_pid(candidate: &Path, timeout: Duration) -> Option<u32> {
    let deadline = Instant::now() + timeout;
    loop {
        let pids = manager_processes(candidate);
        if let Some(pid) = pids.first() {
            return Some(*pid);
        }
        if Instant::now() >= deadline {
            return None;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
}

fn stop_private_manager(pid: u32, candidate: &Path) {
    let prefix = format!("{} supervise run", candidate.display());
    let owned = Command::new("ps")
        .args(["-p", &pid.to_string(), "-o", "command="])
        .output()
        .ok()
        .map(|output| {
            String::from_utf8_lossy(&output.stdout)
                .trim_start()
                .starts_with(&prefix)
        })
        .unwrap_or(false);
    if !owned {
        return;
    }
    unsafe {
        libc::kill(pid as i32, libc::SIGTERM);
    }
    let deadline = Instant::now() + Duration::from_secs(5);
    while Instant::now() < deadline {
        if !process_alive(pid) {
            return;
        }
        std::thread::sleep(Duration::from_millis(25));
    }
    unsafe {
        libc::kill(pid as i32, libc::SIGKILL);
    }
}

fn process_alive(pid: u32) -> bool {
    unsafe { libc::kill(pid as i32, 0) == 0 }
}

fn wait_processes_gone(candidate: &Path, timeout: Duration) -> bool {
    let deadline = Instant::now() + timeout;
    loop {
        let remaining = manager_processes(candidate);
        if remaining.is_empty() {
            return true;
        }
        if Instant::now() >= deadline {
            for pid in remaining {
                stop_private_manager(pid, candidate);
            }
            return manager_processes(candidate).is_empty();
        }
        std::thread::sleep(Duration::from_millis(25));
    }
}

/// The Go binary is a `go test -c` test binary: it dispatches the real CLI argv
/// through the production entry. Built once per matrix.
struct Builds {
    router_a: PathBuf,
    router_b: PathBuf,
    go_helper: PathBuf,
}

impl Builds {
    fn prepare(work: &Path) -> Self {
        let repo = Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../..")
            .canonicalize()
            .expect("repository root");
        let router_a = work.join("router-a");
        let router_b = work.join("router-b");
        build_router(&repo, &router_a, "0.3.0", &"a".repeat(40));
        build_router(&repo, &router_b, "0.4.0", &"b".repeat(40));
        let go_helper = work.join("go-helper.test");
        let status = isolated_command("go")
            .args(["test", "-c", "-o"])
            .arg(&go_helper)
            .arg("./internal/app")
            .current_dir(&repo)
            .envs(go_env())
            .status()
            .expect("go test -c");
        assert!(status.success(), "go test -c failed");
        // The production client validates the tool path like any executable.
        fs::set_permissions(&go_helper, fs::Permissions::from_mode(0o755)).unwrap();
        Self {
            router_a,
            router_b,
            go_helper,
        }
    }
}

fn go_env() -> Vec<(&'static str, &'static str)> {
    vec![
        ("GOTOOLCHAIN", "local"),
        ("GOPROXY", "off"),
        ("GOSUMDB", "off"),
    ]
}

fn build_router(repo: &Path, output: &Path, version: &str, commit: &str) {
    let status = isolated_command("go")
        .args(["build", "-ldflags"])
        .arg(format!(
            "-X sluice/internal/app.Version={version} -X sluice/internal/app.Commit={commit}"
        ))
        .arg("-o")
        .arg(output)
        .arg("./cmd/sluice")
        .current_dir(repo)
        .envs(go_env())
        .status()
        .expect("go build");
    assert!(status.success(), "go build {version} failed");
}

/// One private case environment: a short private HOME (the official runtime
/// socket path must stay inside the UNIX socket length limit), a case directory
/// for fixture artifacts, and RAII cleanup of everything this case created.
struct CaseDir {
    base: PathBuf,
    home: PathBuf,
    case_dir: PathBuf,
    /// Set when owned-child cleanup could not be verified. The tree is then
    /// kept as evidence instead of being removed while a child may still live.
    preserve: Arc<AtomicBool>,
}

impl CaseDir {
    fn new(_label: &str) -> Self {
        // A short base is required: the official socket path is derived from
        // HOME and must stay under the 104-byte unix socket limit.
        let base = PathBuf::from("/private/tmp").join(format!(
            "mr8-{}-{:04x}",
            std::process::id(),
            next_case()
        ));
        let home = base.join("h");
        let case_dir = base.join("c");
        fs::create_dir_all(&home).unwrap();
        fs::create_dir_all(&case_dir).unwrap();
        for dir in [&base, &home, &case_dir] {
            fs::set_permissions(dir, fs::Permissions::from_mode(0o700)).unwrap();
        }
        Self {
            base,
            home,
            case_dir,
            preserve: Arc::new(AtomicBool::new(false)),
        }
    }

    fn home(&self) -> &Path {
        &self.home
    }

    fn case_dir(&self) -> &Path {
        &self.case_dir
    }

    fn preserve(&self) -> Arc<AtomicBool> {
        self.preserve.clone()
    }

    /// The private tree this owner removes on `Drop` unless preservation was set.
    fn base_path(&self) -> PathBuf {
        self.base.clone()
    }
}

impl Drop for CaseDir {
    fn drop(&mut self) {
        // Only this case's private tree, and only after the helper guard proved
        // that both the helper and its manager child are gone. A failed cleanup
        // keeps the tree (and its receipt) instead of erasing evidence.
        if self.preserve.load(Ordering::SeqCst) {
            eprintln!(
                "cleanup evidence preserved at {}: owned-child termination was not verified",
                self.base.display()
            );
            return;
        }
        let _ = fs::remove_dir_all(&self.base);
    }
}

fn test_runtime_root(home: &Path) -> PathBuf {
    home.join(TEST_ROOT_DIR)
}

fn next_case() -> u64 {
    use std::sync::atomic::{AtomicU64, Ordering};
    static COUNT: AtomicU64 = AtomicU64::new(0);
    COUNT.fetch_add(1, Ordering::Relaxed)
}

struct Fixture {
    dir: CaseDir,
    meta: FixtureMeta,
    tools: PathBuf,
}

impl Fixture {
    fn prepare(label: &str, mode: &str, builds: &Builds) -> Self {
        let dir = CaseDir::new(label);
        let out = dir.case_dir().join("fixture.json");
        let home = dir.home().canonicalize().unwrap();
        let status = isolated_command(&builds.go_helper)
            .args(["-test.run=^TestCoordRustFixturePrep$"])
            .env("HOME", &home)
            .env("ROUTER_TEST_INSTANCE", "1")
            .env(GO_TEST_ROOT_ENV, test_runtime_root(&home))
            .env(GO_PREP_ENV, "1")
            .env(GO_OUT_ENV, &out)
            .env(GO_CASE_DIR_ENV, dir.case_dir())
            .env(GO_ROUTER_A_ENV, &builds.router_a)
            .env(GO_ROUTER_B_ENV, &builds.router_b)
            .env(GO_MODE_ENV, mode)
            .env(GO_ACCEPTED_ID_ENV, ACCEPTED_ID)
            .stdout(Stdio::null())
            .stderr(Stdio::piped())
            .output()
            .expect("go fixture prep");
        assert!(
            status.status.success(),
            "fixture prep failed: {}",
            String::from_utf8_lossy(&status.stderr)
        );
        let meta: FixtureMeta =
            serde_json::from_slice(&fs::read(&out).expect("fixture metadata")).expect("shape");
        assert_eq!(
            meta.home,
            home.to_string_lossy().to_string(),
            "the fixture HOME is not the private case HOME"
        );
        assert!(
            meta.test_instance,
            "the fixture ran without the test marker"
        );
        assert_eq!(
            meta.root,
            test_runtime_root(&home).to_string_lossy().to_string(),
            "the fixture did not use the explicit custom test runtime root"
        );
        assert!(
            meta.root.starts_with(home.to_str().unwrap()),
            "fixture root escapes the private home"
        );
        assert!(
            !Path::new(&meta.root).starts_with(official_runtime_root(&home)),
            "the fixture root overlaps the official runtime tree"
        );
        Self {
            dir,
            meta,
            tools: builds.go_helper.clone(),
        }
    }

    fn inspect(&self, accepted_id: &str) -> InspectDoc {
        let out = self
            .dir
            .case_dir()
            .join(format!("inspect-{accepted_id}.json"));
        let home = self.dir.home().canonicalize().unwrap();
        let output = isolated_command(&self.tools)
            .args(["-test.run=^TestCoordRustFixtureInspect$"])
            .env("HOME", &home)
            .env("ROUTER_TEST_INSTANCE", "1")
            .env(GO_TEST_ROOT_ENV, test_runtime_root(&home))
            .env(GO_INSPECT_ENV, "1")
            .env(GO_OUT_ENV, &out)
            .env(GO_ACCEPTED_ID_ENV, accepted_id)
            .stdout(Stdio::null())
            .stderr(Stdio::piped())
            .output()
            .expect("go fixture inspect");
        assert!(
            output.status.success(),
            "fixture inspect failed: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        serde_json::from_slice(&fs::read(&out).expect("inspect metadata")).expect("inspect shape")
    }

    fn run_helper(
        &self,
        scenario: &str,
        cache: Option<&str>,
        expect_handoff: bool,
        expect_candidate: &str,
    ) -> (HelperReport, String, Vec<serde_json::Value>) {
        self.run_helper_with(
            scenario,
            cache,
            expect_handoff,
            expect_candidate,
            &[],
            Duration::from_secs(120),
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn run_helper_with(
        &self,
        scenario: &str,
        cache: Option<&str>,
        expect_handoff: bool,
        expect_candidate: &str,
        extra_env: &[(&str, &str)],
        timeout: Duration,
    ) -> (HelperReport, String, Vec<serde_json::Value>) {
        let out = self.dir.case_dir().join(format!(
            "helper-{scenario}-{}.json",
            cache.unwrap_or("cold")
        ));
        let selection_log = self.dir.case_dir().join(format!(
            "selection-{scenario}-{}.jsonl",
            cache.unwrap_or("cold")
        ));
        let home = self.dir.home().canonicalize().unwrap();
        let mut command = isolated_command(std::env::current_exe().expect("test binary"));
        command.args([
            "--exact",
            "core::tests::manager_coord_process_startup_helper",
            "--nocapture",
        ]);
        command
            .env("ROUTER_TEST_INSTANCE", "1")
            .env("HOME", &home)
            .env(GO_TEST_ROOT_ENV, test_runtime_root(&home))
            .env(HELPER_ENV, format!("{scenario}"))
            .env(FIXTURE_ENV, self.dir.case_dir().join("fixture.json"))
            .env(HOME_ENV, &home)
            .env(TOOLS_ENV, &self.tools)
            .env(OUT_ENV, &out)
            .env(
                EXPECT_ENV,
                if expect_handoff {
                    "handoff"
                } else {
                    "ordinary"
                },
            )
            .env(EXPECT_CANDIDATE_ENV, expect_candidate)
            .env(GO_SELECTION_LOG_ENV, &selection_log);
        if let Some(cache) = cache {
            command.env(CACHE_ENV, cache);
        }
        for (key, value) in extra_env {
            command.env(key, value);
        }
        let child = command
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .expect("gui helper process");
        let receipt = self
            .dir
            .case_dir()
            .join(format!("cleanup-{scenario}-{}.json", next_case()));
        let mut guard = HelperGuard {
            child: Some(child),
            candidates: [
                self.meta.candidate_a.path.as_path(),
                self.meta.candidate_b.path.as_path(),
            ],
            root: self.meta.root.as_str(),
            receipt,
            preserve: self.dir.preserve(),
            scenario: scenario.to_owned(),
            cleaned: false,
        };
        let waited = guard.wait(timeout);
        // The manager cleanup is installed before the wait, so a timeout or an
        // unwind below never releases the case while its child is still alive.
        let cleanup = guard.cleanup();
        let (status, output) = match waited {
            Ok(waited) => waited,
            Err(()) => panic!(
                "helper process exceeded {timeout:?}; cleanup={} ({})",
                cleanup.summary(),
                guard.receipt.display()
            ),
        };
        assert!(
            cleanup.terminated(),
            "owned-child cleanup was not verified: {} (evidence: {})",
            cleanup.summary(),
            guard.receipt.display()
        );
        let log = String::from_utf8_lossy(&output).into_owned();
        let raw = fs::read(&out).unwrap_or_else(|_| {
            panic!(
                "helper report missing for {scenario} (exit={:?}) log:\n{log}",
                status.code()
            )
        });
        let report: HelperReport = serde_json::from_slice(&raw).expect("helper report shape");
        let selections = read_selection_log(&selection_log);
        (report, log, selections)
    }
}

fn read_selection_log(path: &Path) -> Vec<serde_json::Value> {
    fs::read_to_string(path)
        .unwrap_or_default()
        .lines()
        .filter_map(|line| serde_json::from_str(line).ok())
        .collect()
}

/// The owned cleanup receipt. It records only this case's own observed PIDs and
/// the verification result; a failed cleanup keeps the case tree.
#[derive(Serialize)]
struct CleanupReceipt {
    scenario: String,
    helper_pid: Option<u32>,
    helper_reaped: bool,
    manager_pids_before: Vec<u32>,
    manager_gone: bool,
    root: String,
    root_present_after: bool,
    preserved: bool,
}

struct CleanupOutcome {
    helper_pid: Option<u32>,
    helper_reaped: bool,
    manager_pids_before: Vec<u32>,
    manager_gone: bool,
}

impl CleanupOutcome {
    fn terminated(&self) -> bool {
        self.helper_reaped && self.manager_gone
    }

    fn summary(&self) -> String {
        format!(
            "helper_pid={:?} helper_reaped={} manager_pids={:?} manager_gone={}",
            self.helper_pid, self.helper_reaped, self.manager_pids_before, self.manager_gone
        )
    }
}

/// The owned helper handle as cleanup sees it. The failed-poll regression drives
/// this seam with a scripted handle, so an unconfirmed termination is observable
/// without an unkillable OS process and without hanging the test.
trait OwnedHelper {
    fn pid(&self) -> Option<u32>;
    fn poll(&mut self) -> std::io::Result<Option<ExitStatus>>;
    fn kill(&mut self) -> std::io::Result<()>;
    /// Blocking wait. Cleanup must never call it: a helper stuck in kernel I/O
    /// would block manager cleanup, preservation and the failure report forever.
    /// It stays in the seam so an accidental reintroduction is observable.
    #[allow(dead_code)]
    fn wait(&mut self) -> std::io::Result<ExitStatus>;
}

impl OwnedHelper for Child {
    fn pid(&self) -> Option<u32> {
        Some(Child::id(self))
    }

    fn poll(&mut self) -> std::io::Result<Option<ExitStatus>> {
        self.try_wait()
    }

    fn kill(&mut self) -> std::io::Result<()> {
        Child::kill(self)
    }

    fn wait(&mut self) -> std::io::Result<ExitStatus> {
        Child::wait(self)
    }
}

/// Bounded budget for proving one owned helper was reaped.
const HELPER_REAP_BUDGET: Duration = Duration::from_secs(8);

/// Bounded termination of exactly one owned helper. Only `poll` may prove the
/// reap: on a poll error or deadline the termination stays UNCONFIRMED and this
/// returns `false` without ever blocking (no `wait`), so the caller still
/// preserves the case tree, reports the failure and cleans up its own manager.
fn terminate_owned_helper(helper: &mut dyn OwnedHelper, budget: Duration) -> bool {
    if helper.poll().ok().flatten().is_some() {
        return true;
    }
    let _ = helper.kill();
    let deadline = Instant::now() + budget;
    loop {
        match helper.poll() {
            Ok(Some(_)) => return true,
            Ok(None) if Instant::now() < deadline => {
                std::thread::sleep(Duration::from_millis(20));
            }
            _ => {
                let _ = helper.kill();
                return helper.poll().ok().flatten().is_some();
            }
        }
    }
}

/// Bounded budget for proving this test's own sleep stand-in was reaped.
/// `/bin/sleep` dies on the first SIGKILL; the deadline only bounds proof.
const STANDIN_TERMINATION_BUDGET: Duration = Duration::from_secs(2);

/// Observation shared with the test that owns an [`OwnedStandIn`], so the owned
/// termination result is still readable after the guard's `Drop` ran.
#[derive(Default)]
struct StandInState {
    /// PID of the `Child` handle this test spawned (never a scanned PID).
    pid: AtomicUsize,
    reaped: AtomicBool,
}

/// A scripted owned helper whose poll never reports exit, so termination stays
/// unconfirmed by construction. `wait` records any attempt and never blocks, so
/// a regression cannot hang even when cleanup wrongly tries it.
struct ScriptedUnconfirmedHelper {
    /// Only observable through the deliberately uncalled blocking `wait` seam.
    #[allow(dead_code)]
    wait_attempts: Arc<AtomicUsize>,
}

impl OwnedHelper for ScriptedUnconfirmedHelper {
    fn pid(&self) -> Option<u32> {
        None
    }

    fn poll(&mut self) -> std::io::Result<Option<ExitStatus>> {
        Ok(None)
    }

    fn kill(&mut self) -> std::io::Result<()> {
        Ok(())
    }

    fn wait(&mut self) -> std::io::Result<ExitStatus> {
        self.wait_attempts.fetch_add(1, Ordering::SeqCst);
        Err(std::io::Error::other("blocking helper wait is forbidden"))
    }
}

/// RAII guard for exactly one test-owned stand-in child. It is installed
/// immediately after `spawn`, before any PID discovery, assertion or other
/// fallible step, together with the REAL owning [`CaseDir`] preservation flag.
/// `Drop` (normal return, `?`/early return or unwind) runs the existing bounded
/// termination owner against its OWN `Child` handle: bounded `try_wait`/kill
/// only, never the blocking `Child::wait`, never a global process scan or
/// arbitrary PID. A failure therefore cannot orphan it AND cannot let the
/// owner delete the case tree while the process may still live.
struct OwnedStandIn {
    child: Option<Child>,
    state: Arc<StandInState>,
    /// The owning `CaseDir`'s flag, never a new independent one.
    preserve: Arc<AtomicBool>,
}

impl OwnedStandIn {
    /// Spawn the stand-in labelled with this case's private candidate command
    /// and take the guard in the same step, so no fallible work happens between
    /// `spawn` and ownership.
    fn spawn(
        candidate: &Path,
        state: Arc<StandInState>,
        preserve: Arc<AtomicBool>,
    ) -> std::io::Result<Self> {
        use std::os::unix::process::CommandExt;
        let mut command = Command::new("/bin/sleep");
        command
            .arg0(format!("{} supervise run", candidate.display()))
            .arg("600")
            .stdout(Stdio::null())
            .stderr(Stdio::null());
        let child = command.spawn()?;
        state.pid.store(child.id() as usize, Ordering::SeqCst);
        Ok(Self {
            child: Some(child),
            state,
            preserve,
        })
    }

    fn pid(&self) -> u32 {
        self.state.pid.load(Ordering::SeqCst) as u32
    }
}

/// Settle one owned stand-in through the bounded termination owner and publish
/// the result. Unconfirmed termination sets the OWNING case's preservation flag
/// directly (the same flag its `CaseDir::drop` reads), so the owner cannot
/// remove the assets while the process may still live. This also runs while
/// unwinding: report, never panic, and never leak the process.
fn settle_stand_in(
    owned: &mut dyn OwnedHelper,
    state: &StandInState,
    preserve: &AtomicBool,
) -> bool {
    let reaped = terminate_owned_helper(owned, STANDIN_TERMINATION_BUDGET);
    state.reaped.store(reaped, Ordering::SeqCst);
    if !reaped {
        preserve.store(true, Ordering::SeqCst);
        eprintln!(
            "owned stand-in {} was not confirmed reaped within {STANDIN_TERMINATION_BUDGET:?}; case assets preserved",
            state.pid.load(Ordering::SeqCst)
        );
    }
    reaped
}

impl Drop for OwnedStandIn {
    fn drop(&mut self) {
        let Some(mut child) = self.child.take() else {
            return;
        };
        settle_stand_in(&mut child, &self.state, &self.preserve);
    }
}

/// RAII guard for one helper process and its manager child. `wait` is bounded;
/// `cleanup` (also run from `Drop`, i.e. on panic/unwind) terminates only the
/// `Child` handle this test owns and only manager PIDs whose command is exactly
/// one of this case's private copies, then verifies both are gone.
struct HelperGuard<'a> {
    child: Option<Child>,
    candidates: [&'a Path; 2],
    root: &'a str,
    receipt: PathBuf,
    preserve: Arc<AtomicBool>,
    scenario: String,
    cleaned: bool,
}

impl HelperGuard<'_> {
    fn wait(&mut self, timeout: Duration) -> Result<(ExitStatus, Vec<u8>), ()> {
        let child = self.child.as_mut().expect("live helper child");
        let deadline = Instant::now() + timeout;
        loop {
            if let Some(status) = child.try_wait().expect("child status") {
                let mut output = Vec::new();
                if let Some(mut pipe) = child.stdout.take() {
                    let _ = pipe.read_to_end(&mut output);
                }
                if let Some(mut pipe) = child.stderr.take() {
                    let _ = pipe.read_to_end(&mut output);
                }
                return Ok((status, output));
            }
            if Instant::now() >= deadline {
                return Err(());
            }
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    fn cleanup(&mut self) -> CleanupOutcome {
        let owned: Option<Box<dyn OwnedHelper + '_>> = self
            .child
            .take()
            .map(|child| Box::new(child) as Box<dyn OwnedHelper>);
        self.cleanup_owned(owned, HELPER_REAP_BUDGET)
    }

    /// The single cleanup composition: bounded owned-helper termination first,
    /// then this case's owned manager cleanup, the preservation decision and the
    /// receipt. A failed or unconfirmed helper termination always continues with
    /// the manager stage instead of blocking on the helper.
    fn cleanup_owned(
        &mut self,
        mut owned: Option<Box<dyn OwnedHelper + '_>>,
        helper_budget: Duration,
    ) -> CleanupOutcome {
        if self.cleaned {
            return CleanupOutcome {
                helper_pid: None,
                helper_reaped: true,
                manager_pids_before: Vec::new(),
                manager_gone: true,
            };
        }
        self.cleaned = true;
        let helper_pid = owned.as_ref().and_then(|helper| helper.pid());
        let helper_reaped = match owned.as_mut() {
            Some(helper) => terminate_owned_helper(helper.as_mut(), helper_budget),
            None => true,
        };

        let mut manager_pids_before = Vec::new();
        for candidate in self.candidates {
            manager_pids_before.extend(manager_processes(candidate));
        }
        reap_manager(self.candidates);
        let manager_gone = self
            .candidates
            .iter()
            .all(|candidate| wait_processes_gone(candidate, Duration::from_secs(8)));

        let outcome = CleanupOutcome {
            helper_pid,
            helper_reaped,
            manager_pids_before,
            manager_gone,
        };
        let preserved = !outcome.terminated();
        if preserved {
            self.preserve.store(true, Ordering::SeqCst);
        }
        let receipt = CleanupReceipt {
            scenario: self.scenario.clone(),
            helper_pid: outcome.helper_pid,
            helper_reaped: outcome.helper_reaped,
            manager_pids_before: outcome.manager_pids_before.clone(),
            manager_gone: outcome.manager_gone,
            root: self.root.to_owned(),
            root_present_after: Path::new(self.root).exists(),
            preserved,
        };
        // Only this case's private receipt; it carries no environment dump.
        let _ = fs::write(
            &self.receipt,
            serde_json::to_vec(&receipt).expect("cleanup receipt"),
        );
        outcome
    }
}

impl Drop for HelperGuard<'_> {
    fn drop(&mut self) {
        // Covers a panic anywhere after the helper started (including inside
        // `wait`), before the case directory could be removed.
        let outcome = self.cleanup();
        if !outcome.terminated() {
            eprintln!(
                "owned-child cleanup failed for {}: {} (evidence: {})",
                self.scenario,
                outcome.summary(),
                self.receipt.display()
            );
        }
    }
}

fn reap_manager(candidates: [&Path; 2]) {
    for path in candidates {
        for pid in manager_processes(path) {
            stop_private_manager(pid, path);
        }
        let _ = wait_processes_gone(path, Duration::from_secs(8));
    }
}

fn assert_events_complete_before_status(report: &HelperReport, accepted_id: &str) {
    assert!(
        !report.events.is_empty(),
        "no manager wire exchange observed"
    );
    assert_eq!(
        report.events.first().map(|event| event.method.as_str()),
        Some("hello"),
        "startup must begin with a manager hello"
    );
    assert_eq!(
        report.events.last().map(|event| event.method.as_str()),
        Some("status"),
        "status must be the final startup observation"
    );
    let first_status = report
        .events
        .iter()
        .position(|event| event.method == "status")
        .expect("status event");
    let completed = report
        .events
        .iter()
        .enumerate()
        .filter(|(_, event)| event.method == "operation_result" && event.forwarded)
        .map(|(index, event)| (index, event))
        .collect::<Vec<_>>();
    assert!(
        !completed.is_empty(),
        "startup never queried the accepted operation"
    );
    for (index, event) in &completed {
        assert_eq!(
            event.target, accepted_id,
            "startup queried a different operation id"
        );
        assert!(
            *index < first_status,
            "startup observed status before confirming the handoff result"
        );
    }
}

fn print_receipt(label: &str, report: &HelperReport, inspect: &InspectDoc) {
    let selected = report.selected.as_ref();
    let marker = report
        .manager_tokens
        .iter()
        .any(|token| token == "ROUTER_TEST_INSTANCE=1");
    let child_home = report
        .manager_tokens
        .iter()
        .any(|token| *token == format!("HOME={}", report.home));
    eprintln!(
        "receipt case={label} root={} cached={} entry={} outcome={:?} spawns={} selected={:?} manifest={:?} events={:?} manager_gone={} child_argv={:?} child_marker={} child_home={} revision={} accepted={:?} completed={:?} state={:?} code={:?} coordination={} socket={} instance={} test_instance={} core_log_bytes={} manager_log_bytes={}",
        report.root,
        report.cached,
        report.entry,
        report.outcome,
        report.spawn_attempts,
        selected.map(|summary| summary.candidate_id.as_str()),
        report.frozen_manifest_sha256,
        report.events,
        report.manager_gone,
        report.manager_tokens,
        marker,
        child_home,
        inspect.revision,
        inspect.result.as_ref().map(|result| result.accepted_revision.as_str()),
        inspect.result.as_ref().and_then(|result| result.completed_revision.as_deref()),
        inspect.result.as_ref().map(|result| result.state.as_str()),
        inspect.result.as_ref().map(|result| result.result_code.as_str()),
        inspect.coordination_count,
        inspect.socket_present,
        inspect.instance_present,
        inspect.test_instance_present,
        inspect.core_log_bytes,
        inspect.manager_log_bytes,
    );
}

fn assert_isolated_manager(report: &HelperReport, expected_argv: &[String]) {
    assert!(
        report.manager_tokens.len() > expected_argv.len(),
        "no actual manager argv/env was observed"
    );
    assert_eq!(
        &report.manager_tokens[..expected_argv.len()],
        expected_argv,
        "the actual manager child argv is not the isolated production shape"
    );
    let environment = &report.manager_tokens[expected_argv.len()..];
    assert!(
        environment
            .iter()
            .any(|token| token == "ROUTER_TEST_INSTANCE=1"),
        "the actual manager child lacks ROUTER_TEST_INSTANCE=1: {environment:?}"
    );
    assert!(
        environment
            .iter()
            .any(|token| token == &format!("HOME={}", report.home)),
        "the actual manager child lacks the private HOME: {environment:?}"
    );
    // Receipt privacy: the observed child environment may contain only the
    // explicit private HOME, the synthetic marker and allowlisted toolchain
    // paths. A runner-exported variable here would leak through `ps eww`.
    for token in environment {
        // `ps eww` separates environment entries with spaces, so a value that
        // contains a space yields a continuation fragment without `=`. Only
        // assignment tokens identify a variable; continuations cannot.
        let Some((key, _)) = token.split_once('=') else {
            continue;
        };
        assert!(
            MANAGER_CHILD_ENV_ALLOWLIST.contains(&key),
            "the actual manager child inherited a non-allowlisted variable {key:?}"
        );
    }
}

fn assert_completed_inspect(doc: &InspectDoc, meta: &FixtureMeta) {
    assert_eq!(doc.root, meta.root);
    assert!(
        !doc.execution_present,
        "the execution record must be cleared"
    );
    assert_eq!(doc.coordination_count, 1, "exactly one coordination result");
    assert!(doc.result.is_some(), "no coordination result recorded");
    let result = doc.result.as_ref().unwrap();
    assert_eq!(result.method, "handoff_manager_v2");
    assert_eq!(result.state, "completed");
    assert_eq!(result.result_code, "manager_handoff_completed");
    assert_eq!(result.request_digest, meta.request_digest);
    assert_eq!(result.accepted_revision, meta.accepted_revision);
    assert_eq!(result.candidate_id, meta.candidate_b.candidate_id);
    assert_eq!(result.manifest_sha256, meta.manifest_sha256);
    let completed = result
        .completed_revision
        .as_deref()
        .expect("completed revision");
    let accepted = meta.accepted_revision.parse::<u64>().unwrap();
    assert_eq!(
        completed.parse::<u64>().unwrap(),
        accepted + 2,
        "completion must follow exactly one claim"
    );
    assert!(
        !doc.socket_present,
        "the manager endpoint was not cleaned up"
    );
    assert!(!doc.instance_present, "no user instance may be published");
    assert!(
        !doc.test_instance_present,
        "no test instance may be published"
    );
    assert!(!doc.job_present && !doc.launch_target_present);
    assert_eq!(doc.core_log_bytes, 0, "no Core may write a stdio log");
}

/// The required named case: cached-A and cold helper processes in exclusive
/// private fixtures, each running the production startup recovery body against
/// the real Go selection and the real bound B manager.
fn startup_production_selection(builds: &Builds) {
    for (label, cache) in [("cached", Some("a")), ("cold", None)] {
        eprintln!("case=startup_production_selection row={label}");
        let fixture = Fixture::prepare(&format!("startup-{label}"), "accepted", builds);
        let expected = fixture.meta.clone();
        let (report, log, selections) = fixture.run_helper("startup", cache, true, "b");
        eprintln!("helper log ({label}):\n{log}");
        assert_eq!(
            report.outcome, "ok",
            "startup failed: {:?} events={:?} pids={:?} log={}",
            report.error_code, report.events, report.manager_pids, report.manager_log_tail
        );
        assert_eq!(report.spawn_attempts, 1, "exactly one boot trigger");
        assert!(report.manifest_reverified);
        assert_eq!(
            report.frozen_manifest_sha256.as_deref(),
            Some(expected.manifest_sha256.as_str())
        );
        let selected = report.selected.as_ref().expect("selected successor");
        assert_eq!(selected.candidate_id, expected.candidate_b.candidate_id);
        assert_eq!(selected.build_id, expected.candidate_b.build.build_id);
        assert_eq!(selected.version, "0.4.0");
        assert_eq!(selected.commit, "b".repeat(40));
        assert_eq!(selected.code_sha256, expected.candidate_b.build.code_sha256);
        assert_eq!(
            selected.binary_sha256,
            expected.candidate_b.build.binary_sha256
        );
        assert_eq!(selected.handoff_operation_id.as_deref(), Some(ACCEPTED_ID));
        assert_eq!(
            selected.handoff_manifest_sha256.as_deref(),
            Some(expected.manifest_sha256.as_str())
        );
        assert_eq!(report.root, expected.root);
        assert_isolated_manager(
            &report,
            &[
                selected.path.clone(),
                "supervise".into(),
                "run".into(),
                "--handoff-operation-id".into(),
                ACCEPTED_ID.into(),
                "--handoff-request-digest".into(),
                expected.request_digest.clone(),
                "--handoff-accepted-revision".into(),
                expected.accepted_revision.clone(),
                "--test-runtime-root".into(),
                expected.root.clone(),
            ],
        );
        assert!(report.manager_gone, "the spawned manager must be gone");
        assert!(!report.socket_present_after);
        assert_events_complete_before_status(&report, ACCEPTED_ID);

        // The real CLI selection ran exactly once with the expected cache hint.
        assert_eq!(selections.len(), 1, "one selection per trigger");
        assert_eq!(
            selections[0]["test_instance"].as_str(),
            Some("1"),
            "the selection helper process did not run in the test instance"
        );
        assert_eq!(
            selections[0]["resolved_root"].as_str(),
            Some(expected.root.as_str()),
            "the selection helper did not resolve the explicit custom test root"
        );
        let argv = selections[0]["argv"].as_array().expect("selection argv");
        let argv: Vec<&str> = argv.iter().filter_map(|value| value.as_str()).collect();
        assert_eq!(selections[0]["exit"], 0, "selection must succeed");
        assert_eq!(argv.first().copied(), Some("supervise"));
        assert_eq!(argv.get(1).copied(), Some("bootstrap"));
        assert!(argv.contains(&"--resolve-manager"));
        assert!(argv.contains(&"--source-app"));
        match cache {
            Some(_) => {
                let index = argv
                    .iter()
                    .position(|value| *value == "--cached-candidate-id")
                    .expect("cached row carries the hint");
                assert_eq!(
                    argv.get(index + 1).copied(),
                    Some(expected.candidate_a.candidate_id.as_str())
                );
            }
            None => assert!(
                !argv.contains(&"--cached-candidate-id"),
                "the cold row must not carry a cache hint"
            ),
        }

        let inspected = fixture.inspect(ACCEPTED_ID);
        assert_completed_inspect(&inspected, &expected);
        print_receipt(
            &format!("startup_production_selection/{label}"),
            &report,
            &inspected,
        );
        assert_eq!(
            inspected.result.as_ref().unwrap().successor_build,
            Some(serde_json::to_value(&expected.candidate_b.build).unwrap())
        );
        assert!(
            inspected.manager_log_bytes > 0,
            "the real manager wrote its own log"
        );
    }
}

/// A claimed record is not a success: a fresh owner may only abandon the
/// original ID and must not fall back to a cached or ordinary start.
fn claimed_handoff_fails_closed(builds: &Builds) {
    eprintln!("case=claimed_handoff_fails_closed");
    let fixture = Fixture::prepare("claimed", "claimed", builds);
    let expected = fixture.meta.clone();
    let (report, log, selections) = fixture.run_helper("startup", None, true, "b");
    eprintln!("helper log (claimed):\n{log}");
    assert_eq!(report.outcome, "error");
    assert_eq!(report.error_request_id.as_deref(), Some(ACCEPTED_ID));
    assert_eq!(
        report.spawn_attempts, 1,
        "one deterministic successor attempt"
    );
    let selected = report.selected.as_ref().unwrap();
    assert_eq!(selected.candidate_id, expected.candidate_b.candidate_id);
    assert_isolated_manager(
        &report,
        &[
            selected.path.clone(),
            "supervise".into(),
            "run".into(),
            "--handoff-operation-id".into(),
            ACCEPTED_ID.into(),
            "--handoff-request-digest".into(),
            expected.request_digest.clone(),
            "--handoff-accepted-revision".into(),
            expected.accepted_revision.clone(),
            "--test-runtime-root".into(),
            expected.root.clone(),
        ],
    );
    assert!(report.manager_gone);
    assert_eq!(selections.len(), 1);
    assert_eq!(selections[0]["exit"], 0);

    let inspected = fixture.inspect(ACCEPTED_ID);
    print_receipt("claimed_handoff_fails_closed", &report, &inspected);
    assert!(!inspected.execution_present);
    assert_eq!(inspected.coordination_count, 1);
    let result = inspected.result.as_ref().expect("abandoned result");
    assert_eq!(result.state, "failed");
    assert_eq!(result.result_code, "manager_handoff_abandoned");
    assert_eq!(result.accepted_revision, expected.accepted_revision);
    assert_eq!(result.request_digest, expected.request_digest);
    assert_eq!(result.candidate_id, expected.candidate_b.candidate_id);
    assert_eq!(result.manifest_sha256, expected.manifest_sha256);
    assert_eq!(
        result
            .completed_revision
            .as_deref()
            .unwrap()
            .parse::<u64>()
            .unwrap(),
        expected.accepted_revision.parse::<u64>().unwrap() + 2
    );
    assert!(!inspected.socket_present);
}

/// A missing frozen successor fails closed: the selection itself fails, so no
/// cached A fallback is ever spawned.
fn frozen_successor_missing_fails_closed(builds: &Builds) {
    eprintln!("case=frozen_successor_missing_fails_closed");
    let fixture = Fixture::prepare("missing", "accepted", builds);
    let expected = fixture.meta.clone();
    fs::remove_file(&expected.candidate_b.path).expect("remove the frozen successor");
    let before = fixture.inspect(ACCEPTED_ID);
    assert!(before.result.is_none());
    assert!(before.execution_present);
    let (report, log, selections) = fixture.run_helper("startup", Some("a"), true, "b");
    eprintln!("helper log (missing successor):\n{log}");
    assert_eq!(report.outcome, "error");
    // The native caller never reads the journal itself, so an unavailable
    // selection cannot name the operation ID before a selection exists. It must
    // still fail closed with no spawn and no fallback.
    assert!(
        report.error_request_id.is_none(),
        "no ID is learned from a failed selection"
    );
    assert_eq!(report.spawn_attempts, 0, "no fallback spawn is permitted");
    assert!(report.selected.is_none());
    assert!(
        report.manager_tokens.is_empty(),
        "no manager child may be started when selection fails"
    );
    assert!(report.manager_gone);
    assert_eq!(selections.len(), 1);
    assert_ne!(
        selections[0]["exit"], 0,
        "the real CLI must refuse an unavailable successor"
    );
    assert!(selections[0]["argv"]
        .as_array()
        .unwrap()
        .iter()
        .any(|value| value.as_str() == Some("--cached-candidate-id")));
    let after = fixture.inspect(ACCEPTED_ID);
    print_receipt("frozen_successor_missing_fails_closed", &report, &after);
    assert_eq!(after.journal_raw_sha256, before.journal_raw_sha256);
    assert_eq!(after.revision, before.revision);
    assert!(after.execution_present);
    assert_eq!(after.execution_phase, "accepted");
    assert_eq!(after.coordination_count, 0);
    assert!(!after.socket_present);
}

/// After both an accepted helper and its manager are gone, a resumed start uses
/// the ordinary selection: it never replays the completed handoff, never adds a
/// claim, and never rewrites the stored result.
fn resume_after_two_helpers_no_replay(builds: &Builds) {
    eprintln!("case=resume_after_two_helpers_no_replay");
    let fixture = Fixture::prepare("resume", "accepted", builds);
    let expected = fixture.meta.clone();
    let (first, log, _) = fixture.run_helper("startup", Some("a"), true, "b");
    eprintln!("first helper log (resume):\n{log}");
    assert_eq!(first.outcome, "ok");
    let completed = fixture.inspect(ACCEPTED_ID);
    assert_completed_inspect(&completed, &expected);

    let (second, log, selections) = fixture.run_helper("startup", None, false, "b");
    eprintln!("resume helper log:\n{log}");
    assert_eq!(
        second.outcome, "ok",
        "resume start failed: {:?}",
        second.error_code
    );
    assert_eq!(second.spawn_attempts, 1);
    let selected = second.selected.as_ref().expect("ordinary selection");
    assert_eq!(selected.candidate_id, expected.candidate_b.candidate_id);
    assert!(selected.handoff_operation_id.is_none(), "no binding replay");
    assert_isolated_manager(
        &second,
        &[
            selected.path.clone(),
            "supervise".into(),
            "run".into(),
            "--test-runtime-root".into(),
            expected.root.clone(),
        ],
    );
    assert!(second.manager_gone);
    assert_eq!(selections.len(), 1);
    assert_eq!(selections[0]["exit"], 0);

    let resumed = fixture.inspect(ACCEPTED_ID);
    print_receipt("resume_after_two_helpers_no_replay", &second, &resumed);
    assert_eq!(resumed.coordination_count, 1);
    let result = resumed.result.as_ref().expect("result survives");
    assert_eq!(result.state, "completed");
    assert_eq!(result.result_code, "manager_handoff_completed");
    assert_eq!(
        result.completed_revision,
        completed.result.as_ref().unwrap().completed_revision,
        "resume must not rebase or recomplete"
    );
    assert!(resumed.journal_bytes >= completed.journal_bytes);
}

/// Plain status/monitor observe only; separate rows establish explicit startup
/// first and then prove connected reads cause no additional selection/spawn.
fn plain_process_entries(builds: &Builds) {
    for (label, scenario, cache) in [
        ("status_cached", "status", Some("a")),
        ("status_cold", "status", None),
        ("monitor", "monitor", Some("a")),
        ("action", "action", Some("a")),
        ("status_after_startup", "status_after_startup", Some("a")),
        ("monitor_after_startup", "monitor_after_startup", None),
    ] {
        eprintln!("case={label} entry={scenario} cache={cache:?}");
        let fixture = Fixture::prepare(
            label,
            if scenario == "action" {
                "ordinary_action"
            } else {
                "ordinary"
            },
            builds,
        );
        let expected = fixture.meta.clone();
        let (report, log, selections) = fixture.run_helper(
            scenario,
            cache,
            false,
            if cache.is_some() { "a" } else { "b" },
        );
        eprintln!("helper log ({label}):\n{log}");
        if matches!(scenario, "status" | "monitor") {
            assert_eq!(
                report.outcome, "error",
                "{label}: missing authority stays unavailable"
            );
            assert_eq!(
                report.spawn_attempts, 0,
                "{label}: observation never spawns"
            );
            assert!(report.selected.is_none());
            assert!(selections.is_empty(), "{label}: observation never selects");
            assert!(report.manager_pids.is_empty());
            assert!(report.events.iter().all(|event| event.method == "status"));
            assert!(report.events.iter().all(|event| !event.forwarded));
            assert!(report.status_revision.is_none());
            if scenario == "monitor" {
                assert_eq!(report.monitor_connected, Some(false));
            }
            let inspected = fixture.inspect("");
            print_receipt(label, &report, &inspected);
            assert_eq!(inspected.coordination_count, 0);
            assert!(
                !inspected.socket_present
                    && !inspected.instance_present
                    && !inspected.test_instance_present
            );
            assert_eq!(inspected.core_log_bytes, 0);
            assert_eq!(inspected.manager_log_bytes, 0);
            continue;
        }
        assert_eq!(
            report.outcome,
            "ok",
            "entry {label}: {:?} events={:?} pids={:?} tokens={:?} log={}",
            report.error_code,
            report.events,
            report.manager_pids,
            report.manager_tokens,
            report.manager_log_tail
        );
        assert_eq!(report.spawn_attempts, 1, "{label}: one recovery spawn");
        // The production entry itself selected, validated, spawned at most once
        // and spoke hello to that child before its own status/action frame.
        assert_eq!(
            report.events.first().map(|event| event.method.as_str()),
            Some("hello"),
            "{label}: the entry's own manager hello must open the exchange"
        );
        assert!(
            !report
                .events
                .iter()
                .any(|event| event.method == "operation_result"),
            "{label}: an ordinary entry has no frozen handoff result to confirm"
        );
        let selected = report.selected.as_ref().expect("selection");
        let expected_id = if cache.is_some() {
            expected.candidate_a.candidate_id.clone()
        } else {
            expected.candidate_b.candidate_id.clone()
        };
        assert_eq!(selected.candidate_id, expected_id);
        assert!(selected.handoff_operation_id.is_none());
        assert_isolated_manager(
            &report,
            &[
                selected.path.clone(),
                "supervise".into(),
                "run".into(),
                "--test-runtime-root".into(),
                expected.root.clone(),
            ],
        );
        if scenario != "action" {
            assert!(report.status_revision.is_some(), "{label}: status observed");
        }
        if scenario == "monitor_after_startup" {
            assert_eq!(report.monitor_connected, Some(true));
        }
        if scenario == "action" {
            assert!(
                !report.events.first().unwrap().forwarded,
                "action must enter with unavailable authority"
            );
            assert_eq!(
                report
                    .events
                    .iter()
                    .filter(|event| event.forwarded)
                    .map(|event| event.method.as_str())
                    .collect::<Vec<_>>(),
                ["hello", "set_auto_policy"],
                "action must recover directly, without a preceding status/startup"
            );
            assert_eq!(report.action_reply_error, None, "{label}: action accepted");
        }
        assert!(report.manager_gone, "{label}: manager cleaned up");
        assert!(!report.socket_present_after);
        assert_eq!(selections.len(), 1, "{label}: one selection");
        assert_eq!(selections[0]["exit"], 0);
        assert_eq!(
            selections[0]["test_instance"], "1",
            "{label}: the real selection CLI ran in explicit test-instance mode"
        );
        match cache {
            Some(_) => assert!(selections[0]["argv"]
                .as_array()
                .unwrap()
                .iter()
                .any(|value| value.as_str() == Some("--cached-candidate-id"))),
            None => assert!(!selections[0]["argv"]
                .as_array()
                .unwrap()
                .iter()
                .any(|value| value.as_str() == Some("--cached-candidate-id"))),
        }
        let inspected = fixture.inspect("");
        print_receipt(label, &report, &inspected);
        assert_eq!(inspected.coordination_count, 0);
        assert!(!inspected.socket_present);
        assert!(!inspected.instance_present && !inspected.test_instance_present);
        assert_eq!(inspected.core_log_bytes, 0, "{label}: no Core");
        assert!(inspected.manager_log_bytes > 0);
    }
}

/// The fixture ancestor must drop everything except the explicit allowlist
/// before any helper executes. The proof uses a synthetic parent-only sentinel
/// and the child's own capture; it never reads or prints the real environment.
#[test]
fn manager_coord_helper_ancestor_env_is_allowlisted() {
    const SENTINEL: &str = "MR_COORD_PARENT_SENTINEL";
    let sentinel = format!("synthetic-{}-{}", std::process::id(), next_case());
    std::env::set_var(SENTINEL, &sentinel);
    let dir = CaseDir::new("env");
    // `/usr/bin/env` reports exactly the environment it received; no shell is
    // involved, so no shell-generated variable (PWD/SHLVL) can mask a leak.
    let output = isolated_command("/usr/bin/env")
        .output()
        .expect("isolated env child");
    std::env::remove_var(SENTINEL);
    assert!(output.status.success(), "the isolated child did not run");
    let raw = String::from_utf8_lossy(&output.stdout);
    assert!(
        !raw.contains(SENTINEL) && !raw.contains(&sentinel),
        "a parent-only sentinel reached the isolated child"
    );
    let keys = raw
        .lines()
        .filter_map(|line| line.split_once('=').map(|(key, _)| key))
        .collect::<Vec<_>>();
    assert!(!keys.is_empty(), "the child captured no environment");
    for key in keys {
        assert!(
            INHERITED_ENV_ALLOWLIST.contains(&key),
            "the isolated child inherited a non-allowlisted variable {key:?}"
        );
    }
    assert!(
        dir.case_dir().exists(),
        "the sentinel case must stay inside its own private case directory"
    );
}

fn panic_message(payload: Box<dyn std::any::Any + Send>) -> String {
    if let Some(text) = payload.downcast_ref::<String>() {
        text.clone()
    } else if let Some(text) = payload.downcast_ref::<&str>() {
        (*text).to_owned()
    } else {
        "<non-string panic>".to_owned()
    }
}

/// A helper that hangs after the real manager child was started must not bypass
/// cleanup: the timeout path terminates and verifies the helper and its manager
/// before the case directory may be removed, and records only its own PIDs.
#[test]
fn manager_coord_helper_timeout_cleans_helper_and_manager() {
    let work = CaseDir::new("build-hang");
    let builds = Builds::prepare(work.home());
    let fixture = Fixture::prepare("hang", "accepted", &builds);
    let expected = fixture.meta.clone();
    let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        fixture.run_helper_with(
            "startup",
            None,
            true,
            "b",
            &[(HANG_ENV, "1")],
            Duration::from_secs(12),
        )
    }));
    let message = panic_message(result.err().expect("a hanging helper must abort the case"));
    assert!(
        message.contains("exceeded"),
        "unexpected failure cause: {message}"
    );
    assert!(
        message.contains("helper_reaped=true") && message.contains("manager_gone=true"),
        "the timeout path did not verify owned termination: {message}"
    );
    for candidate in [&expected.candidate_a, &expected.candidate_b] {
        assert!(
            manager_processes(candidate.path.as_path()).is_empty(),
            "a manager child survived the timeout cleanup"
        );
    }
    let receipts = fs::read_dir(fixture.dir.case_dir())
        .unwrap()
        .filter_map(|entry| entry.ok())
        .map(|entry| entry.path())
        .filter(|path| {
            path.file_name()
                .and_then(|name| name.to_str())
                .is_some_and(|name| name.starts_with("cleanup-"))
        })
        .collect::<Vec<_>>();
    assert_eq!(receipts.len(), 1, "one cleanup receipt");
    let receipt: serde_json::Value =
        serde_json::from_slice(&fs::read(&receipts[0]).unwrap()).expect("receipt shape");
    assert_eq!(receipt["helper_reaped"], true);
    assert_eq!(receipt["manager_gone"], true);
    assert_eq!(receipt["preserved"], false);
    assert_eq!(receipt["root_present_after"], true);
    assert!(
        receipt["helper_pid"].as_u64().is_some(),
        "the cleanup receipt must name the helper it reaped"
    );
    assert_eq!(
        receipt["manager_pids_before"]
            .as_array()
            .expect("manager pids")
            .len(),
        1,
        "the injected hang must happen after exactly one real manager spawn"
    );
}

#[test]
fn manager_coord_unconfirmed_helper_cleanup_is_bounded() {
    // A scripted owned helper whose poll never reports exit. Termination stays
    // unconfirmed by construction; `wait` records any attempt and never blocks,
    // so the regression cannot hang even when cleanup wrongly tries it.
    let dir = CaseDir::new("failed-poll");
    let case_dir = dir.case_dir();
    let root = dir.home().join(TEST_ROOT_DIR);
    fs::create_dir_all(&root).unwrap();
    let candidate_a = case_dir.join("manager-a");
    let candidate_b = case_dir.join("manager-b");
    // A real process owned by this test, labelled with this case's private
    // candidate command so the owned-manager cleanup stage has exactly one
    // matching child to stop. It is a sleep stand-in, not a router manager.
    // The RAII guard is installed in the same step as `spawn`, before any PID
    // discovery or other fallible work.
    let stand_in_state = Arc::new(StandInState::default());
    let stand_in = OwnedStandIn::spawn(&candidate_a, stand_in_state.clone(), dir.preserve())
        .expect("owned manager stand-in");
    let manager_pid = wait_manager_pid(&candidate_a, Duration::from_secs(5))
        .expect("the private manager stand-in did not start");
    assert_eq!(
        manager_pid,
        stand_in.pid(),
        "the stand-in observed by its private command is not this test's own handle"
    );
    let wait_attempts = Arc::new(AtomicUsize::new(0));
    let receipt = case_dir.join("cleanup-failed-poll.json");
    // The REAL owning case flag: an unconfirmed cleanup must preserve this
    // owner's tree, not an unrelated `AtomicBool`.
    let preserve = dir.preserve();
    let mut guard = HelperGuard {
        child: None,
        candidates: [candidate_a.as_path(), candidate_b.as_path()],
        root: root.to_str().expect("utf-8 private root"),
        receipt: receipt.clone(),
        preserve: preserve.clone(),
        scenario: "failed-poll".to_owned(),
        cleaned: false,
    };
    let scripted = ScriptedUnconfirmedHelper {
        wait_attempts: wait_attempts.clone(),
    };
    let started = Instant::now();
    let outcome = guard.cleanup_owned(Some(Box::new(scripted)), Duration::from_millis(40));
    let elapsed = started.elapsed();

    assert!(
        elapsed < Duration::from_secs(20),
        // Bounded by the owned manager stop (5 s SIGTERM->SIGKILL) plus the
        // 8 s manager-gone verification; the point is finite, not unbounded.
        "unconfirmed helper cleanup took {elapsed:?}"
    );
    assert!(
        !outcome.helper_reaped,
        "a helper whose poll never reported exit must not be reaped"
    );
    assert!(
        !outcome.terminated(),
        "unconfirmed helper termination must not be reported as success"
    );
    assert!(
        outcome.manager_gone,
        "the owned manager cleanup did not run after the failed helper poll"
    );
    assert_eq!(outcome.manager_pids_before, vec![manager_pid]);
    assert!(
        preserve.load(Ordering::SeqCst),
        "a failed cleanup must preserve the case tree"
    );
    let receipt: serde_json::Value =
        serde_json::from_slice(&fs::read(&receipt).expect("cleanup receipt")).expect("shape");
    assert_eq!(receipt["helper_reaped"], false);
    assert_eq!(receipt["manager_gone"], true);
    assert_eq!(receipt["preserved"], true);
    assert_eq!(receipt["root_present_after"], true);
    assert!(root.exists(), "the preserved root must still exist");
    eprintln!(
        "failed-poll cleanup: elapsed={elapsed:?} helper_reaped={} manager_gone={} preserved={} manager_pids={:?} wait_attempts={}",
        outcome.helper_reaped,
        outcome.manager_gone,
        preserve.load(Ordering::SeqCst),
        outcome.manager_pids_before,
        wait_attempts.load(Ordering::SeqCst)
    );
    // Final cleanup of this test's own stand-in is the guard's bounded `Drop`:
    // it reaps only its own `Child` handle (bounded `try_wait`/kill, no blocking
    // `Child::wait`). The manager stage above already signalled it by its
    // verified private command.
    let reaped_state = stand_in_state.clone();
    drop(stand_in);
    assert!(
        reaped_state.reaped.load(Ordering::SeqCst),
        "the owned stand-in was not confirmed reaped within the bound"
    );
    assert!(
        manager_processes(&candidate_a).is_empty(),
        "the cleanup left an owned manager stand-in behind"
    );
    assert_eq!(
        wait_attempts.load(Ordering::SeqCst),
        0,
        "cleanup attempted a blocking wait on the owned helper"
    );
    // The unconfirmed branch deliberately left this owner's tree in place; the
    // owned processes above are now proven gone, so this test removes its own
    // evidence tree explicitly rather than leaving a `/private/tmp` leftover.
    fs::remove_dir_all(dir.base_path()).expect("own evidence tree removal");
}

/// A controlled failure that happens before any PID discovery. Kept as a
/// separate fallible callback so the regressions drive the exact old hazard
/// (spawn, then fail before `wait_manager_pid`, with manual cleanup never
/// reached) without manufacturing a product failure.
fn inject_pre_discovery_failure() -> Result<(), &'static str> {
    Err("injected failure before PID discovery")
}

/// A failure before PID discovery must still terminate and reap this test's own
/// stand-in: the guard owns the `Child` handle from the moment of `spawn`.
#[test]
fn manager_coord_standin_pre_discovery_failure_reaps_owned_child() {
    let dir = CaseDir::new("pre-pid-return");
    let candidate = dir.case_dir().join("manager-a");
    let state = Arc::new(StandInState::default());
    let started = Instant::now();
    let result = (|| -> Result<(), &'static str> {
        let _stand_in = OwnedStandIn::spawn(&candidate, state.clone(), dir.preserve())
            .map_err(|_| "stand-in spawn failed")?;
        // Fails before `wait_manager_pid` and before any assertion or manual
        // cleanup, like the unprotected path this guard replaces.
        inject_pre_discovery_failure()
    })();
    let elapsed = started.elapsed();
    if !state.reaped.load(Ordering::SeqCst) {
        // Do not erase this case's assets while its process may still live.
        dir.preserve().store(true, Ordering::SeqCst);
    }
    let pid = state.pid.load(Ordering::SeqCst) as u32;
    assert!(
        result.is_err(),
        "the injected pre-discovery failure did not fail"
    );
    assert!(
        elapsed < Duration::from_secs(5),
        "pre-discovery failure cleanup took {elapsed:?}"
    );
    assert!(
        state.reaped.load(Ordering::SeqCst),
        "the owned stand-in was not reaped by the guard after an early return"
    );
    assert!(
        !process_alive(pid),
        "the owned stand-in is still alive after the guard's bounded cleanup"
    );
    assert!(
        manager_processes(&candidate).is_empty(),
        "an owned stand-in survived the pre-discovery failure"
    );
    assert!(
        dir.case_dir().exists(),
        "the case directory was erased before its owned child was proven gone"
    );
    eprintln!(
        "pre-pid failure: elapsed={elapsed:?} reaped={} pid={pid}",
        state.reaped.load(Ordering::SeqCst)
    );
}

/// The same bound must hold while unwinding, and the guard must not panic during
/// unwind (a second panic would abort the binary instead of failing the test).
#[test]
fn manager_coord_standin_guard_is_bounded_and_panic_free_during_unwind() {
    let dir = CaseDir::new("pre-pid-unwind");
    let candidate = dir.case_dir().join("manager-a");
    let state = Arc::new(StandInState::default());
    let started = Instant::now();
    let unwound = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        let _stand_in = OwnedStandIn::spawn(&candidate, state.clone(), dir.preserve())
            .expect("owned manager stand-in");
        // Unwinds before PID discovery; the guard's `Drop` must run bounded and
        // without panicking.
        panic!("injected failure before PID discovery");
    }));
    let elapsed = started.elapsed();
    if !state.reaped.load(Ordering::SeqCst) {
        dir.preserve().store(true, Ordering::SeqCst);
    }
    let pid = state.pid.load(Ordering::SeqCst) as u32;
    assert!(
        unwound.is_err(),
        "the injected pre-discovery failure did not unwind"
    );
    assert!(
        elapsed < Duration::from_secs(5),
        "unwind cleanup took {elapsed:?}"
    );
    assert!(
        state.reaped.load(Ordering::SeqCst),
        "the owned stand-in was not reaped by the guard during unwind"
    );
    assert!(
        !process_alive(pid),
        "the owned stand-in is still alive after the unwind cleanup"
    );
    eprintln!(
        "pre-pid unwind: elapsed={elapsed:?} reaped={} pid={pid}",
        state.reaped.load(Ordering::SeqCst)
    );
}

/// The controlled OWNER regression: an unconfirmed stand-in termination must set
/// the REAL owning `CaseDir` flag directly, so dropping that owner keeps the
/// directory and its evidence. A confirmed termination with the same flag still
/// lets the owner remove the tree.
#[test]
fn manager_coord_unconfirmed_standin_preserves_owner_assets() {
    // Unconfirmed branch: scripted poll fault, so no real unkillable process and
    // no orphan is created.
    let dir = CaseDir::new("owner-preserve");
    let base = dir.base_path();
    let marker = dir.case_dir().join("owned-evidence.txt");
    fs::write(&marker, b"owned stand-in evidence").unwrap();
    let preserve = dir.preserve();
    let state = StandInState::default();
    let mut scripted = ScriptedUnconfirmedHelper {
        wait_attempts: Arc::new(AtomicUsize::new(0)),
    };
    let reaped = settle_stand_in(&mut scripted, &state, &preserve);
    assert!(!reaped, "the scripted poll must not confirm termination");
    drop(dir);
    assert!(
        base.exists(),
        "the owning CaseDir removed the tree while its stand-in was unconfirmed"
    );
    assert!(
        marker.exists(),
        "the owning CaseDir removed this case's evidence"
    );
    assert!(
        preserve.load(Ordering::SeqCst),
        "unconfirmed termination must set the OWNING case flag"
    );
    let kept_while_unconfirmed = base.exists();
    // This test's own verified cleanup after the preservation proof.
    fs::remove_dir_all(&base).expect("own preserved evidence tree removal");

    // Confirmed branch: the same owner flag still permits normal cleanup.
    let clean = CaseDir::new("owner-clean");
    let clean_base = clean.base_path();
    let candidate = clean.case_dir().join("manager-a");
    let clean_state = Arc::new(StandInState::default());
    let stand_in = OwnedStandIn::spawn(&candidate, clean_state.clone(), clean.preserve())
        .expect("owned manager stand-in");
    let pid = stand_in.pid();
    drop(stand_in);
    assert!(
        clean_state.reaped.load(Ordering::SeqCst),
        "the owned stand-in was not confirmed reaped"
    );
    assert!(
        !process_alive(pid),
        "the owned stand-in is still alive after confirmed cleanup"
    );
    drop(clean);
    assert!(
        !clean_base.exists(),
        "a confirmed cleanup must still remove the owner's tree"
    );
    eprintln!("owner preserve: unconfirmed_kept={kept_while_unconfirmed} confirmed_pid={pid}");
}

#[test]
fn manager_coord_process_matrix() {
    let work = CaseDir::new("build");
    let builds = Builds::prepare(work.home());
    eprintln!(
        "builds: a={:?} b={:?} helper={:?}",
        builds.router_a, builds.router_b, builds.go_helper
    );
    startup_production_selection(&builds);
    claimed_handoff_fails_closed(&builds);
    frozen_successor_missing_fails_closed(&builds);
    resume_after_two_helpers_no_replay(&builds);
    plain_process_entries(&builds);
    eprintln!("case=matrix_complete");
}
