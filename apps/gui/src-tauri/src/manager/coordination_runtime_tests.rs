//! Task 7 runtime tests: one Go-owned recovery selection, one manager-owned
//! registration/result path, and original-ID retention through CoreManager.

use super::bootstrap::{
    candidate_formats, fixture_app, write_candidate, write_candidate_exact, Candidate,
    ManagerPaths, Runtime,
};
use super::coordination::{
    CoordinationBinding, CoordinationResult, CustomOperationBinding, HandoffOperationBinding,
    OperationResult, RegisterCustomPayload, RegisteredCandidateResult, RESULT_CUSTOM_REGISTERED,
    RESULT_HANDOFF_COMPLETED, STATE_ACCEPTED, STATE_COMPLETED, STATE_FAILED,
};
use super::recovery::{decode_manager_recovery, HandoffBinding};
use super::tests::{hello, status, status_fixture, Fixture};
use super::{
    AutoPolicy, Build, CandidateStatus, Code, CommandAccepted, CommandReceipt, CoreStatus,
    HelloResult, Identity, ManagerError, ManagerIpc, ManagerStatus, Method, OperationId, Payload,
    Reply, ReplyResult, Request, Revision,
};
use crate::core::CoreManager;
use std::{
    fs,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
};

fn build(tag: u8) -> Build {
    let commit = format!("{tag:02x}").repeat(20);
    let binary = format!("{tag:02x}").repeat(32);
    Build {
        version: "2.0.0".into(),
        commit: commit.clone(),
        code_sha256: format!("{:02x}", tag.wrapping_add(1)).repeat(32),
        binary_sha256: binary.clone(),
        build_id: format!("{commit}-{binary}"),
    }
}

fn manager_candidate(paths: &ManagerPaths, tag: u8) -> Candidate {
    let bytes = format!("#!/bin/sh\nexit 0\n# manager-{tag}\n").into_bytes();
    let binary = super::hash::sha256_reader(bytes.as_slice()).unwrap();
    let commit = format!("{tag:02x}").repeat(20);
    let build = Build {
        version: "2.0.0".into(),
        commit: commit.clone(),
        code_sha256: format!("{:02x}", tag.wrapping_add(1)).repeat(32),
        binary_sha256: binary.clone(),
        build_id: format!("{commit}-{binary}"),
    };
    write_candidate_exact(paths, &build, &bytes, true)
}

fn custom_build() -> Build {
    Build {
        version: "custom".into(),
        commit: String::new(),
        code_sha256: format!("{:02x}", 7).repeat(32),
        binary_sha256: format!("{:02x}", 8).repeat(32),
        build_id: format!("custom-{}", format!("{:02x}", 8).repeat(32)),
    }
}

fn manager_hello(value: &Build, capabilities: &[&str]) -> HelloResult {
    HelloResult {
        kind: "hello".into(),
        manager_build: value.clone(),
        manager_ipc: ManagerIpc { major: 1, minor: 0 },
        capabilities: capabilities
            .iter()
            .map(|value| (*value).to_owned())
            .collect(),
    }
}

fn full_capabilities() -> Vec<&'static str> {
    vec![
        super::CAPABILITY_ACTIVATE,
        super::CAPABILITY_FORCE_STOP,
        super::CAPABILITY_MANAGER_OWNED_CUSTOM_V1,
        super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1,
        super::CAPABILITY_MANAGER_OPERATION_RESULT_V1,
    ]
}

fn flow_status(revision: u64, manager_build: &Build) -> ManagerStatus {
    let mut value = status_fixture("status-manual-stop.json");
    value.revision = Revision::from_u64(revision);
    value.manager_build = manager_build.clone();
    value.core = CoreStatus {
        state: "absent".into(),
        identity: None,
        build: None,
    };
    value.launch_target = None;
    value.candidate = Some(CandidateStatus {
        candidate_id: manager_build.build_id.clone(),
        build: manager_build.clone(),
        source_build_id: "source".into(),
        state: "prepared".into(),
    });
    value.job = None;
    value.recent_commands.clear();
    value.auto_policy = AutoPolicy { enabled: false };
    value.skipped_candidates.clear();
    value.manual_stop = None;
    value
}

fn selection_value(candidate: &Candidate, handoff: Option<&HandoffBinding>) -> serde_json::Value {
    serde_json::json!({
        "schema_version": 1,
        "kind": "manager_recovery_selection",
        "candidate": {
            "candidate_id": candidate.candidate_id,
            "path": candidate.path.to_string_lossy(),
            "manifest_path": candidate.manifest_path.to_string_lossy(),
            "build": candidate.build,
            "formats": candidate.formats,
            "auto_eligible": candidate.auto_eligible,
        },
        "handoff": handoff.map(|binding| serde_json::json!({
            "operation_id": binding.operation_id,
            "request_digest": binding.request_digest,
            "accepted_revision": binding.accepted_revision,
            "successor_build": binding.successor_build,
            "manifest_sha256": binding.manifest_sha256,
        })),
    })
}

fn handoff_binding(candidate: &Candidate, id: &str) -> HandoffBinding {
    let manifest = fs::read(&candidate.manifest_path).unwrap();
    let operation_id = OperationId::parse(id).unwrap();
    HandoffBinding {
        // The frozen request digest is the true canonical digest of the original
        // handoff request: this operation, expected revision 19 (accepted 20),
        // the selected candidate and its exact successor build.
        request_digest: super::tests::handoff_digest(
            &operation_id,
            19,
            &candidate.candidate_id,
            &candidate.build,
        ),
        operation_id,
        accepted_revision: Revision::from_u64(20),
        successor_build: candidate.build.clone(),
        manifest_sha256: super::hash::sha256_reader(manifest.as_slice()).unwrap(),
    }
}

struct SelectionTools {
    script: PathBuf,
    log: PathBuf,
}

fn selection_tools(home: &Path, value: &serde_json::Value) -> SelectionTools {
    let selection = home.join("selection.json");
    let log = home.join("router-args.log");
    fs::write(&selection, serde_json::to_vec(value).unwrap()).unwrap();
    let script = home.join("router");
    fs::write(
        &script,
        format!(
            "#!/bin/sh\nprintf '%s\\n' \"$@\" > '{}'\ncat '{}'\n",
            log.display(),
            selection.display()
        ),
    )
    .unwrap();
    fs::set_permissions(&script, fs::Permissions::from_mode(0o700)).unwrap();
    SelectionTools { script, log }
}

fn accepted_at(request: &Request, revision: u64) -> Reply {
    Reply::success(
        request.id.clone(),
        ReplyResult::Accepted(CommandAccepted {
            kind: "accepted".into(),
            operation_id: request.id.clone(),
            accepted_revision: Revision::from_u64(revision),
        }),
    )
}

/// An accepted START whose candidate/private copy never yields a verified Core
/// identity is a post-acceptance identity failure: it must retain the original
/// accepted operation ID and never replay the command.
#[test]
fn task9r3_accepted_id_identity() {
    let home = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let manager_build = hello().manager_build;
    let started = Arc::new(Mutex::new(None::<OperationId>));
    let captured = started.clone();
    let status_build = manager_build.clone();
    let fixture = Fixture::start(move |request| match request.method {
        Method::Status => {
            let accepted = captured.lock().unwrap().clone();
            let mut value = flow_status(if accepted.is_some() { 31 } else { 30 }, &status_build);
            if let Some(id) = accepted {
                // The manager accepted the start but the real candidate copy
                // did not produce a verified/running Core identity.
                value.core = CoreStatus {
                    state: "absent".into(),
                    identity: None,
                    build: None,
                };
                value.recent_commands = vec![super::CommandReceipt {
                    id,
                    request_digest: "a".repeat(64),
                    accepted_revision: Revision::from_u64(31),
                    state: "completed".into(),
                    result_code: "core_start_failed".into(),
                }];
            }
            status(request, value)
        }
        Method::Start => {
            assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 30);
            *captured.lock().unwrap() = Some(request.id.clone());
            accepted_at(request, 31)
        }
        other => panic!("accepted identity fixture cannot answer {other:?}"),
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client());
    let error = runtime
        .start_confirmed(Revision::from_u64(30), "candidate".into())
        .unwrap_err();
    let accepted = started.lock().unwrap().clone().expect("START was accepted");
    assert_eq!(error.code, Code::CoreIdentityUnverified);
    assert_eq!(
        error.request_id,
        Some(accepted),
        "the accepted START ID survives the identity failure"
    );
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::Start)
            .count(),
        1,
        "a failed identity observation never replays the accepted command"
    );
}

#[test]
fn task9r3_accepted_id_ack_mismatch_start() {
    let home = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let manager_build = hello().manager_build;
    let forged = OperationId::random().unwrap();
    let submitted = Arc::new(Mutex::new(None::<OperationId>));
    let captured = submitted.clone();
    let forged_for_handler = forged.clone();
    let status_build = manager_build.clone();
    let fixture = Fixture::start(move |request| match request.method {
        Method::Status => {
            // A verified Core and a completed receipt exist only under the
            // forged ACK ID: the mismatched acceptance must never poll them.
            let mut value = flow_status(31, &status_build);
            value.core = CoreStatus {
                state: "verified".into(),
                identity: Some(Identity {
                    pid: 4242,
                    started_at: 1_700_000_000_000,
                }),
                build: Some(status_build.clone()),
            };
            value.recent_commands = vec![CommandReceipt {
                id: forged_for_handler.clone(),
                request_digest: "a".repeat(64),
                accepted_revision: Revision::from_u64(31),
                state: "completed".into(),
                result_code: "start_completed".into(),
            }];
            status(request, value)
        }
        Method::Start => {
            *captured.lock().unwrap() = Some(request.id.clone());
            Reply::success(
                request.id.clone(),
                ReplyResult::Accepted(CommandAccepted {
                    kind: "accepted".into(),
                    operation_id: forged_for_handler.clone(),
                    accepted_revision: Revision::from_u64(31),
                }),
            )
        }
        other => panic!("ack mismatch fixture cannot answer {other:?}"),
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client());
    let error = runtime
        .start_confirmed(Revision::from_u64(30), "candidate".into())
        .unwrap_err();
    let submitted = submitted.lock().unwrap().clone().expect("START was sent");
    assert_eq!(error.code, Code::Protocol);
    assert_eq!(
        error.request_id,
        Some(submitted),
        "a mismatched ACK binds the submitted START ID, never the inner forged one"
    );
    assert_ne!(error.request_id, Some(forged));
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::Start)
            .count(),
        1,
        "the submitted START is never replayed"
    );
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::Status)
            .count(),
        0,
        "the inner forged ACK ID is never polled"
    );
}

#[test]
fn task9r3_accepted_id_ack_mismatch_prepare() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "ack-mismatch");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let manager_build = hello().manager_build;
    let forged = OperationId::random().unwrap();
    let submitted = Arc::new(Mutex::new(None::<OperationId>));
    let captured = submitted.clone();
    let forged_for_handler = forged.clone();
    let status_build = manager_build.clone();
    let fixture = Fixture::start(move |request| match request.method {
        Method::Status => {
            let mut value = flow_status(10, &status_build);
            if captured.lock().unwrap().is_some() {
                value.recent_commands = vec![CommandReceipt {
                    id: forged_for_handler.clone(),
                    request_digest: "b".repeat(64),
                    accepted_revision: Revision::from_u64(11),
                    state: "failed".into(),
                    result_code: "prepare_failed".into(),
                }];
            }
            status(request, value)
        }
        Method::PrepareCandidate => {
            *captured.lock().unwrap() = Some(request.id.clone());
            Reply::success(
                request.id.clone(),
                ReplyResult::Accepted(CommandAccepted {
                    kind: "accepted".into(),
                    operation_id: forged_for_handler.clone(),
                    accepted_revision: Revision::from_u64(11),
                }),
            )
        }
        other => panic!("ack mismatch fixture cannot answer {other:?}"),
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let error = runtime.prepare_candidate(None).unwrap_err();
    let submitted = submitted.lock().unwrap().clone().expect("PREPARE was sent");
    assert_eq!(error.code, Code::Protocol);
    assert_eq!(
        error.request_id,
        Some(submitted),
        "every accepted caller binds the submitted ID, not an inner forged ACK ID"
    );
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::PrepareCandidate)
            .count(),
        1,
        "the submitted PREPARE is never replayed"
    );
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::Status)
            .count(),
        1,
        "only the pre-acceptance status is read; the forged ACK ID is never polled"
    );
}

#[test]
fn task9r3_accepted_id_configure_result_shape() {
    let home = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let manager_build = hello().manager_build;
    let submitted = Arc::new(Mutex::new(None::<OperationId>));
    let captured = submitted.clone();
    let status_build = manager_build.clone();
    let fixture = Fixture::start(move |request| match request.method {
        Method::ConfigureTarget => {
            *captured.lock().unwrap() = Some(request.id.clone());
            // The frame was sent and the manager answered with a valid reply
            // that is not an ACK: the original CONFIGURE ID must be retained.
            status(request, flow_status(11, &status_build))
        }
        other => panic!("configure shape fixture cannot answer {other:?}"),
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client());
    let error = runtime
        .configure_target_confirmed(Revision::from_u64(10), registration_target())
        .unwrap_err();
    let submitted = submitted
        .lock()
        .unwrap()
        .clone()
        .expect("CONFIGURE was sent");
    assert_eq!(error.code, Code::Protocol);
    assert_eq!(
        error.request_id,
        Some(submitted),
        "a non-ACK CONFIGURE result binds the submitted CONFIGURE ID"
    );
    assert!(error.current_status.is_none());
    assert!(
        error.frozen_reply.is_none(),
        "only a typed manager rejection may freeze the reply envelope"
    );
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::ConfigureTarget)
            .count(),
        1,
        "a malformed CONFIGURE result is never replayed"
    );
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::Status)
            .count(),
        0
    );
}

#[test]
fn manager_coord_runtime_cold_status_observes_without_recovery() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "cold");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let candidate = manager_candidate(&paths, 1);
    let selection = selection_value(&candidate, None);
    let tools = selection_tools(home.path(), &selection);
    let socket = paths.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let expected_candidate = candidate.candidate_id.clone();
    let status_value = flow_status(7, &candidate.build);
    let spawned = Arc::new(Mutex::new(None));
    let capture = spawned.clone();
    let runtime = Runtime::with_client(
        paths.clone(),
        home.path().to_path_buf(),
        super::ManagerClient::new(paths.socket.clone()),
    )
    .with_tools(tools.script.clone(), app.clone())
    .with_spawner(Arc::new(move |selection| {
        assert_eq!(selection.candidate.candidate_id, expected_candidate);
        *captured.lock().unwrap() += 1;
        let value = status_value.clone();
        let manager = manager_hello(&value.manager_build, &full_capabilities());
        *capture.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            move |request| status(request, value.clone()),
            Some(Arc::new(Mutex::new(manager))),
            true,
        ));
        Ok(())
    }));
    let core = CoreManager::from_runtime(runtime);
    assert!(core.status().is_err());
    assert_eq!(*spawns.lock().unwrap(), 0);
    assert!(!tools.log.exists(), "status must not select authority");
    core.startup_recovering_for_test().unwrap();
    let current = core.status().unwrap();
    assert_eq!(current.revision.as_str(), "7");
    assert_eq!(*spawns.lock().unwrap(), 1);
    let args = fs::read_to_string(&tools.log).unwrap();
    assert!(args.contains("--resolve-manager"), "{args}");
    assert!(!args.contains("register-custom"), "old CLI chain: {args}");
}

#[test]
fn manager_coord_runtime_cached_status_observes_without_recovery() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "cached");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let cached = manager_candidate(&paths, 2);
    let selected = manager_candidate(&paths, 3);
    let selection = selection_value(&selected, None);
    let tools = selection_tools(home.path(), &selection);
    let socket = paths.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let selected_id = selected.candidate_id.clone();
    let status_value = flow_status(8, &selected.build);
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = Runtime::with_client(
        paths.clone(),
        home.path().to_path_buf(),
        super::ManagerClient::new(paths.socket.clone()),
    )
    .with_tools(tools.script.clone(), app.clone())
    .with_spawner(Arc::new(move |selection| {
        assert_eq!(selection.candidate.candidate_id, selected_id);
        *captured.lock().unwrap() += 1;
        let value = status_value.clone();
        let manager = manager_hello(&value.manager_build, &full_capabilities());
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            move |request| status(request, value.clone()),
            Some(Arc::new(Mutex::new(manager))),
            true,
        ));
        Ok(())
    }));
    runtime.seed_cached_candidate(cached.clone());
    let core = CoreManager::from_runtime(runtime);
    assert!(core.status().is_err());
    assert_eq!(*spawns.lock().unwrap(), 0);
    assert!(
        !tools.log.exists(),
        "cached status must not select authority"
    );
    core.startup_recovering_for_test().unwrap();
    assert_eq!(core.status().unwrap().revision.as_str(), "8");
    assert_eq!(*spawns.lock().unwrap(), 1);
    let args = fs::read_to_string(&tools.log).unwrap();
    assert!(args.contains("--cached-candidate-id"), "{args}");
    assert!(args.contains(&cached.candidate_id), "{args}");
}

#[test]
fn manager_coord_runtime_monitor_observes_without_recovery() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "monitor");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let candidate = manager_candidate(&paths, 4);
    let selection = selection_value(&candidate, None);
    let tools = selection_tools(home.path(), &selection);
    let socket = paths.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let status_value = flow_status(9, &candidate.build);
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = Runtime::with_client(
        paths.clone(),
        home.path().to_path_buf(),
        super::ManagerClient::new(paths.socket.clone()),
    )
    .with_tools(tools.script.clone(), app.clone())
    .with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        let value = status_value.clone();
        let manager = manager_hello(&value.manager_build, &full_capabilities());
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            move |request| status(request, value.clone()),
            Some(Arc::new(Mutex::new(manager))),
            true,
        ));
        Ok(())
    }));
    let core = CoreManager::from_runtime(runtime);
    assert!(!core.manager_snapshot().connected);
    assert!(!core.manager_snapshot().connected);
    assert_eq!(*spawns.lock().unwrap(), 0, "monitor never recovers");
    assert!(!tools.log.exists(), "monitor must not select authority");
    core.startup_recovering_for_test().unwrap();
    assert!(core.manager_snapshot().connected);
    assert!(core.manager_snapshot().connected);
    assert_eq!(*spawns.lock().unwrap(), 1, "only explicit startup recovers");
}

#[test]
fn manager_coord_runtime_action_uses_go_selection() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "action");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let candidate = manager_candidate(&paths, 5);
    let selection = selection_value(&candidate, None);
    let tools = selection_tools(home.path(), &selection);
    let socket = paths.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let status_value = flow_status(10, &candidate.build);
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = Runtime::with_client(
        paths.clone(),
        home.path().to_path_buf(),
        super::ManagerClient::new(paths.socket.clone()),
    )
    .with_tools(tools.script.clone(), app.clone())
    .with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        let value = status_value.clone();
        let manager = manager_hello(&value.manager_build, &full_capabilities());
        let status_copy = value.clone();
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            move |request| match request.method {
                Method::Status => status(request, status_copy.clone()),
                _ => accepted_at(request, 11),
            },
            Some(Arc::new(Mutex::new(manager))),
            true,
        ));
        Ok(())
    }));
    let core = CoreManager::from_runtime(runtime);
    core.manager_action(super::ManagerAction::SetAutoPolicy {
        expected_revision: Revision::from_u64(10),
        enabled: true,
    })
    .unwrap();
    assert_eq!(*spawns.lock().unwrap(), 1);
}

#[test]
fn manager_coord_runtime_force_and_quit_have_no_recovery_side_effects() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "quit");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let candidate = manager_candidate(&paths, 6);
    let selection = selection_value(&candidate, None);
    let tools = selection_tools(home.path(), &selection);
    let spawned = Arc::new(Mutex::new(0usize));
    let captured = spawned.clone();
    let runtime = Runtime::with_client(
        paths.clone(),
        home.path().to_path_buf(),
        super::ManagerClient::new(home.path().join("dead.sock")),
    )
    .with_tools(tools.script.clone(), app.clone())
    .with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        Ok(())
    }));
    let core = CoreManager::from_runtime(runtime);
    core.normal_quit().unwrap();
    let target = super::ForceStopTarget::new(
        Revision::from_u64(3),
        super::Identity {
            pid: 42,
            started_at: 1_700_000_000_000,
        },
        OperationId::parse("22222222222222222222222222222222").unwrap(),
    )
    .unwrap();
    assert!(core
        .force_stop(
            target,
            OperationId::parse("11111111111111111111111111111111").unwrap()
        )
        .is_err());
    assert_eq!(*spawned.lock().unwrap(), 0);
    assert!(
        !tools.log.exists(),
        "force/ordinary quit must not resolve or spawn"
    );
}

fn registration_target() -> super::LaunchTarget {
    super::LaunchTarget {
        config_path: "/tmp/config.toml".into(),
        state_dir: "/tmp/state".into(),
        source: "custom".into(),
        candidate_id: "custom".into(),
    }
}

fn registration_flow() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "register");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let staged = write_candidate(&paths, &custom_build(), false);
    let manager_build = hello().manager_build;
    let manager = manager_hello(&manager_build, &full_capabilities());
    let flow_revision = Arc::new(Mutex::new(10u64));
    let target = Arc::new(Mutex::new(None::<super::LaunchTarget>));
    let register_digest = Arc::new(Mutex::new(None::<String>));
    let snapshot_raw = Arc::new(Mutex::new(None::<Vec<u8>>));
    let snapshot_sha = Arc::new(Mutex::new(None::<String>));
    let snapshot_dir = paths.root.join("custom-snapshots");
    let snapshot_dir_closure = snapshot_dir.clone();
    let register_id = Arc::new(Mutex::new(None::<OperationId>));
    let configure_expected = Arc::new(Mutex::new(None::<Revision>));
    let staged_for_handler = staged.clone();
    let captured_digest = register_digest.clone();
    let captured_snapshot = snapshot_raw.clone();
    let captured_sha = snapshot_sha.clone();
    let captured_id = register_id.clone();
    let captured_flow = flow_revision.clone();
    let captured_target = target.clone();
    let captured_configure = configure_expected.clone();
    let fixture = Fixture::start_dynamic(
        move |request| match request.method {
            Method::Status => {
                let mut value = flow_status(*captured_flow.lock().unwrap(), &manager_build);
                value.launch_target = captured_target.lock().unwrap().clone();
                status(request, value)
            }
            Method::RegisterCustom => {
                let Payload::RegisterCustom(payload) = &request.payload else {
                    panic!("not register custom");
                };
                let raw =
                    fs::read(snapshot_dir_closure.join(format!("{}.json", request.id))).unwrap();
                *captured_sha.lock().unwrap() = Some(payload.snapshot_sha256.clone());
                *captured_digest.lock().unwrap() = Some(request.coordination_digest().unwrap());
                *captured_id.lock().unwrap() = Some(request.id.clone());
                assert_eq!(
                    request.expected_revision.as_ref().unwrap().as_u64(),
                    10,
                    "the caller-captured revision is sent unchanged"
                );
                assert_eq!(
                    super::hash::sha256_reader(raw.as_slice()).unwrap(),
                    payload.snapshot_sha256
                );
                *captured_snapshot.lock().unwrap() = Some(raw);
                accepted_at(request, 11)
            }
            Method::OperationResult => {
                let Payload::OperationResult(payload) = &request.payload else {
                    panic!("not result query");
                };
                let digest = captured_digest.lock().unwrap().clone();
                let Some(digest) = digest else {
                    return Reply::success(
                        request.id.clone(),
                        ReplyResult::OperationResult(OperationResult {
                            kind: "operation_result".into(),
                            operation_id: payload.operation_id.clone(),
                            record: None,
                        }),
                    );
                };
                *captured_flow.lock().unwrap() = 12;
                let record = CoordinationResult {
                    method: Method::RegisterCustom.as_str().to_owned(),
                    request_digest: digest,
                    expected_revision: Revision::from_u64(10),
                    accepted_revision: Revision::from_u64(11),
                    state: STATE_COMPLETED.to_owned(),
                    completed_revision: Some(Revision::from_u64(12)),
                    result_code: RESULT_CUSTOM_REGISTERED.to_owned(),
                    binding: CoordinationBinding::Custom(CustomOperationBinding {
                        kind: "custom".into(),
                        snapshot_ref: captured_id.lock().unwrap().clone().unwrap(),
                        snapshot_sha256: captured_sha.lock().unwrap().clone().unwrap(),
                        settings_revision: Revision::from_u64(99),
                    }),
                    candidate: Some(RegisteredCandidateResult {
                        candidate_id: staged_for_handler.candidate_id.clone(),
                        build: staged_for_handler.build.clone(),
                        formats: staged_for_handler.formats.clone(),
                        auto_eligible: false,
                    }),
                };
                Reply::success(
                    request.id.clone(),
                    ReplyResult::OperationResult(OperationResult {
                        kind: "operation_result".into(),
                        operation_id: payload.operation_id.clone(),
                        record: Some(record),
                    }),
                )
            }
            Method::ConfigureTarget => {
                *captured_configure.lock().unwrap() = request.expected_revision.clone();
                *captured_flow.lock().unwrap() = 12;
                let Payload::ConfigureTarget {
                    config_path,
                    state_dir,
                    source,
                    candidate_id,
                } = &request.payload
                else {
                    panic!("not configure");
                };
                *captured_target.lock().unwrap() = Some(super::LaunchTarget {
                    config_path: config_path.clone(),
                    state_dir: state_dir.clone(),
                    source: source.clone(),
                    candidate_id: candidate_id.clone(),
                });
                *captured_flow.lock().unwrap() = 13;
                accepted_at(request, 13)
            }
            other => panic!("unexpected frame {other:?}"),
        },
        Arc::new(Mutex::new(manager)),
    );
    let runtime = Runtime::with_client(paths.clone(), home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let settings_revision = Revision::from_u64(99);
    let registered = runtime
        .register_custom(
            "/tmp/custom-router",
            settings_revision.clone(),
            &Revision::from_u64(10),
        )
        .unwrap();
    assert_eq!(registered.candidate.candidate_id, staged.candidate_id);
    assert_eq!(registered.completed_revision.as_str(), "12");
    assert_eq!(registered.settings_revision, settings_revision);
    let snapshot = snapshot_raw.lock().unwrap().clone().unwrap();
    let snapshot: serde_json::Value = serde_json::from_slice(&snapshot).unwrap();
    assert_eq!(snapshot["schema_version"], 1);
    assert_eq!(snapshot["revision"], "99");
    assert_eq!(snapshot["router_path"], "/tmp/custom-router");
    assert!(!snapshot_dir
        .join(format!("{}.json", registered.operation_id))
        .exists());
    assert!(!fixture
        .requests()
        .iter()
        .any(|request| request.method == Method::HandoffManager));
    let core = CoreManager::from_runtime(runtime.clone());
    assert_eq!(
        core.status_at_revision(&Revision::from_u64(11))
            .unwrap_err()
            .current_status
            .unwrap()
            .revision
            .as_str(),
        "12",
        "status_at_revision never rewrites the expected revision"
    );
    let target = super::LaunchTarget {
        candidate_id: staged.candidate_id.clone(),
        ..registration_target()
    };
    runtime
        .configure_target_confirmed(registered.completed_revision.clone(), target)
        .unwrap();
    assert_eq!(
        *configure_expected.lock().unwrap(),
        Some(registered.completed_revision.clone())
    );
}

#[test]
fn manager_coord_runtime_snapshot() {
    registration_flow();
}

#[test]
fn manager_coord_runtime_no_cli_chain() {
    registration_flow();
}

#[test]
fn manager_coord_runtime_completion_revision() {
    registration_flow();
}

#[test]
fn manager_coord_runtime_no_rebase() {
    registration_flow();
}

fn register_record(
    digest: &str,
    payload: &RegisterCustomPayload,
    candidate: &RegisteredCandidateResult,
    state: &str,
    completed: Option<Revision>,
    result_code: &str,
) -> CoordinationResult {
    CoordinationResult {
        method: Method::RegisterCustom.as_str().to_owned(),
        request_digest: digest.to_owned(),
        expected_revision: Revision::from_u64(10),
        accepted_revision: Revision::from_u64(11),
        state: state.to_owned(),
        completed_revision: completed,
        result_code: result_code.to_owned(),
        binding: CoordinationBinding::Custom(CustomOperationBinding {
            kind: "custom".into(),
            snapshot_ref: payload.snapshot_ref.clone(),
            snapshot_sha256: payload.snapshot_sha256.clone(),
            settings_revision: payload.settings_revision.clone(),
        }),
        candidate: (state == STATE_COMPLETED).then(|| candidate.clone()),
    }
}

fn registration_fixture(staged: &Candidate, mode: Arc<Mutex<RegistrationMode>>) -> Fixture {
    let manager_build = hello().manager_build;
    let manager = manager_hello(&manager_build, &full_capabilities());
    let digest = Arc::new(Mutex::new(None::<String>));
    let submitted = Arc::new(Mutex::new(None::<RegisterCustomPayload>));
    let staged = staged.clone();
    let captured_digest = digest.clone();
    let captured_submitted = submitted.clone();
    Fixture::start_dynamic(
        move |request| match request.method {
            Method::Status => status(request, flow_status(10, &manager_build)),
            Method::RegisterCustom => {
                let Payload::RegisterCustom(payload) = &request.payload else {
                    panic!("not register custom");
                };
                *captured_digest.lock().unwrap() = Some(request.coordination_digest().unwrap());
                *captured_submitted.lock().unwrap() = Some(payload.clone());
                accepted_at(request, 11)
            }
            Method::OperationResult => {
                let Payload::OperationResult(payload) = &request.payload else {
                    panic!("not result query");
                };
                let submitted = captured_submitted.lock().unwrap().clone().unwrap();
                let digest = captured_digest.lock().unwrap().clone().unwrap();
                let mut mode = mode.lock().unwrap();
                let candidate = RegisteredCandidateResult {
                    candidate_id: staged.candidate_id.clone(),
                    build: staged.build.clone(),
                    formats: staged.formats.clone(),
                    auto_eligible: false,
                };
                let (record, reply_error): (Option<CoordinationResult>, Option<&str>) =
                    match &mut *mode {
                        RegistrationMode::WrongResult => {
                            let alias = RegisteredCandidateResult {
                                candidate_id: build(9).build_id,
                                build: build(9),
                                formats: candidate_formats(),
                                auto_eligible: false,
                            };
                            (
                                Some(register_record(
                                    &digest,
                                    &submitted,
                                    &alias,
                                    STATE_COMPLETED,
                                    Some(Revision::from_u64(12)),
                                    RESULT_CUSTOM_REGISTERED,
                                )),
                                None,
                            )
                        }
                        RegistrationMode::ExpiredResult => (
                            Some(register_record(
                                &digest,
                                &submitted,
                                &candidate,
                                STATE_FAILED,
                                Some(Revision::from_u64(12)),
                                "custom_registration_abandoned",
                            )),
                            None,
                        ),
                        RegistrationMode::LateReply { polls } => {
                            *polls += 1;
                            let complete = *polls >= 2;
                            (
                                Some(register_record(
                                    &digest,
                                    &submitted,
                                    &candidate,
                                    if complete {
                                        STATE_COMPLETED
                                    } else {
                                        STATE_ACCEPTED
                                    },
                                    complete.then(|| Revision::from_u64(12)),
                                    if complete {
                                        RESULT_CUSTOM_REGISTERED
                                    } else {
                                        ""
                                    },
                                )),
                                None,
                            )
                        }
                        RegistrationMode::BindingMismatch(field) => {
                            let mut record = register_record(
                                &digest,
                                &submitted,
                                &candidate,
                                STATE_COMPLETED,
                                Some(Revision::from_u64(12)),
                                RESULT_CUSTOM_REGISTERED,
                            );
                            match field {
                                BindingField::Snapshot => {
                                    let CoordinationBinding::Custom(binding) = &mut record.binding
                                    else {
                                        panic!("not custom");
                                    };
                                    binding.snapshot_sha256 = "f".repeat(64);
                                }
                                BindingField::Settings => {
                                    let CoordinationBinding::Custom(binding) = &mut record.binding
                                    else {
                                        panic!("not custom");
                                    };
                                    binding.settings_revision = Revision::from_u64(98);
                                }
                                BindingField::Expected => {
                                    record.expected_revision = Revision::from_u64(9);
                                }
                                BindingField::Accepted => {
                                    record.accepted_revision = Revision::from_u64(12);
                                }
                            }
                            (Some(record), None)
                        }
                    };
                if let Some(code) = reply_error {
                    return Reply::failure(
                        request.id.clone(),
                        super::ReplyError {
                            code: code.into(),
                            current_status: None,
                        },
                    );
                }
                Reply::success(
                    request.id.clone(),
                    ReplyResult::OperationResult(OperationResult {
                        kind: "operation_result".into(),
                        operation_id: payload.operation_id.clone(),
                        record,
                    }),
                )
            }
            other => panic!("unexpected frame {other:?}"),
        },
        Arc::new(Mutex::new(manager)),
    )
}

#[derive(Clone, Copy)]
enum BindingField {
    Snapshot,
    Settings,
    Expected,
    Accepted,
}

enum RegistrationMode {
    WrongResult,
    ExpiredResult,
    LateReply { polls: usize },
    BindingMismatch(BindingField),
}

fn runtime_for_registration(
    paths: &ManagerPaths,
    home: &Path,
    fixture: &Fixture,
    app: &Path,
) -> Runtime {
    Runtime::with_client(paths.clone(), home.to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.to_path_buf())
}

#[test]
fn manager_coord_runtime_wrong_result() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "wrong-result");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let staged = write_candidate(&paths, &custom_build(), false);
    let fixture =
        registration_fixture(&staged, Arc::new(Mutex::new(RegistrationMode::WrongResult)));
    let runtime = runtime_for_registration(&paths, home.path(), &fixture, &app);
    let error = runtime
        .register_custom(
            "/tmp/custom-router",
            Revision::from_u64(99),
            &Revision::from_u64(10),
        )
        .unwrap_err();
    assert_eq!(error.code, Code::Protocol);
    let register = fixture
        .requests()
        .into_iter()
        .find(|request| request.method == Method::RegisterCustom)
        .unwrap();
    assert_eq!(error.request_id, Some(register.id));
}

#[test]
fn manager_coord_runtime_expired_result() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "expired-result");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let staged = write_candidate(&paths, &custom_build(), false);
    let fixture = registration_fixture(
        &staged,
        Arc::new(Mutex::new(RegistrationMode::ExpiredResult)),
    );
    let runtime = runtime_for_registration(&paths, home.path(), &fixture, &app);
    let error = runtime
        .register_custom(
            "/tmp/custom-router",
            Revision::from_u64(99),
            &Revision::from_u64(10),
        )
        .unwrap_err();
    assert_eq!(error.code, Code::Protocol);
    let register = fixture
        .requests()
        .into_iter()
        .find(|request| request.method == Method::RegisterCustom)
        .unwrap();
    assert_eq!(error.request_id, Some(register.id));
}

#[test]
fn manager_coord_runtime_late_reply() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "late-reply");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let staged = write_candidate(&paths, &custom_build(), false);
    let fixture = registration_fixture(
        &staged,
        Arc::new(Mutex::new(RegistrationMode::LateReply { polls: 0 })),
    );
    let runtime = runtime_for_registration(&paths, home.path(), &fixture, &app);
    let registered = runtime
        .register_custom(
            "/tmp/custom-router",
            Revision::from_u64(99),
            &Revision::from_u64(10),
        )
        .unwrap();
    assert_eq!(registered.completed_revision.as_str(), "12");
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::RegisterCustom)
            .count(),
        1,
        "late completion must not replay the register command"
    );
}

#[test]
fn manager_coord_runtime_registration_binding_mismatch() {
    for field in [
        BindingField::Snapshot,
        BindingField::Settings,
        BindingField::Expected,
        BindingField::Accepted,
    ] {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, _) = fixture_app(app_root.path(), "binding-mismatch");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let staged = write_candidate(&paths, &custom_build(), false);
        let fixture = registration_fixture(
            &staged,
            Arc::new(Mutex::new(RegistrationMode::BindingMismatch(field))),
        );
        let runtime = runtime_for_registration(&paths, home.path(), &fixture, &app);
        let error = runtime
            .register_custom(
                "/tmp/custom-router",
                Revision::from_u64(99),
                &Revision::from_u64(10),
            )
            .unwrap_err();
        assert_eq!(error.code, Code::Protocol);
        let register = fixture
            .requests()
            .into_iter()
            .find(|request| request.method == Method::RegisterCustom)
            .unwrap();
        assert_eq!(
            error.request_id,
            Some(register.id),
            "a contradictory frozen registration record must carry the original ID"
        );
    }
}

struct HandoffEnv {
    runtime: Runtime,
    candidate: Candidate,
    binding: HandoffBinding,
    tools: SelectionTools,
    socket: PathBuf,
}

fn handoff_env(home: &Path, app_root: &Path, tag: &str, label: &str) -> HandoffEnv {
    let (app, _) = fixture_app(app_root, label);
    let paths = ManagerPaths::for_root(home.join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let candidate = manager_candidate(&paths, tag.as_bytes()[0] % 200 + 10);
    let binding = handoff_binding(&candidate, "30000000000000000000000000000001");
    let selection = selection_value(&candidate, Some(&binding));
    let tools = selection_tools(home, &selection);
    let runtime = Runtime::with_client(
        paths.clone(),
        home.to_path_buf(),
        super::ManagerClient::new(paths.socket.clone()),
    )
    .with_tools(tools.script.clone(), app);
    HandoffEnv {
        runtime,
        candidate,
        binding,
        tools,
        socket: paths.socket,
    }
}

fn handoff_result(
    binding: &HandoffBinding,
    candidate_id: &str,
    state: &str,
    result_code: &str,
    completed: Option<Revision>,
    manifest_sha256: &str,
) -> CoordinationResult {
    CoordinationResult {
        method: Method::HandoffManagerV2.as_str().to_owned(),
        request_digest: binding.request_digest.clone(),
        expected_revision: Revision::from_u64(19),
        accepted_revision: binding.accepted_revision.clone(),
        state: state.to_owned(),
        completed_revision: completed,
        result_code: result_code.to_owned(),
        binding: CoordinationBinding::Handoff(HandoffOperationBinding {
            kind: "handoff".into(),
            candidate_id: candidate_id.to_owned(),
            successor_build: binding.successor_build.clone(),
            manifest_sha256: manifest_sha256.to_owned(),
        }),
        candidate: None,
    }
}

#[test]
fn manager_coord_runtime_helping_gui_accepted_id_resolve() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "30", "accepted-resolve");
    // A complete binding followed by an invalid candidate still carries A.
    let selection = fs::read(home.path().join("selection.json")).unwrap();
    let mut value: serde_json::Value = serde_json::from_slice(&selection).unwrap();
    value["candidate"]["candidate_id"] = serde_json::json!("not-the-build");
    fs::write(
        home.path().join("selection.json"),
        serde_json::to_vec(&value).unwrap(),
    )
    .unwrap();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 0);
    assert!(
        !env.tools.log.exists()
            || !fs::read_to_string(&env.tools.log)
                .unwrap()
                .contains("register-custom")
    );
}

#[test]
fn manager_coord_runtime_helping_gui_accepted_id_spawn() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "31", "accepted-spawn");
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        Err(Code::Io.into())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 1);
}

#[test]
fn manager_coord_runtime_helping_gui_accepted_id_hello() {
    // Wrong build: the successor hello must be exactly the frozen successor.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "32", "accepted-hello-build");
    let wrong = build(77);
    let wrong_hello = manager_hello(&wrong, &full_capabilities());
    let socket = env.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            |request| panic!("unexpected non-hello frame: {:?}", request.method),
            Some(Arc::new(Mutex::new(wrong_hello.clone()))),
            true,
        ));
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.code, Code::CoreIdentityMismatch);
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 1);

    // Missing result token after a correct hello.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "33", "accepted-hello-token");
    let mut capabilities = full_capabilities();
    capabilities.retain(|value| *value != super::CAPABILITY_MANAGER_OPERATION_RESULT_V1);
    let hello = manager_hello(&env.candidate.build, &capabilities);
    let socket = env.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            |request| panic!("unexpected non-hello frame: {:?}", request.method),
            Some(Arc::new(Mutex::new(hello.clone()))),
            true,
        ));
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.code, Code::Unsupported);
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 1);

    // No hello before the bounded deadline.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "34", "accepted-hello-timeout");
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.code, Code::ConnectFailed);
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 1);
}

#[test]
fn manager_coord_runtime_helping_gui_accepted_id_result() {
    // Missing record times out with the original ID.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(
        home.path(),
        app_root.path(),
        "35",
        "accepted-result-missing",
    );
    let hello = manager_hello(&env.candidate.build, &full_capabilities());
    let socket = env.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            |request| {
                let Payload::OperationResult(payload) = &request.payload else {
                    panic!("not result query");
                };
                Reply::success(
                    request.id.clone(),
                    ReplyResult::OperationResult(OperationResult {
                        kind: "operation_result".into(),
                        operation_id: payload.operation_id.clone(),
                        record: None,
                    }),
                )
            },
            Some(Arc::new(Mutex::new(hello.clone()))),
            true,
        ));
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.code, Code::Timeout);
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 1);

    // A wrong frozen binding is rejected with the same ID.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(
        home.path(),
        app_root.path(),
        "36",
        "accepted-result-binding",
    );
    let hello = manager_hello(&env.candidate.build, &full_capabilities());
    let socket = env.socket.clone();
    let binding = env.binding.clone();
    let candidate_id = env.candidate.candidate_id.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        let record = handoff_result(
            &binding,
            &candidate_id,
            STATE_COMPLETED,
            RESULT_HANDOFF_COMPLETED,
            Some(Revision::from_u64(21)),
            &"0".repeat(64),
        );
        let target = binding.operation_id.clone();
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            move |request| {
                Reply::success(
                    request.id.clone(),
                    ReplyResult::OperationResult(OperationResult {
                        kind: "operation_result".into(),
                        operation_id: target.clone(),
                        record: Some(record.clone()),
                    }),
                )
            },
            Some(Arc::new(Mutex::new(hello.clone()))),
            true,
        ));
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.code, Code::Protocol);
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 1);

    // A query rejection keeps the original ID even though the reply envelope
    // carries the fresh query ID.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "37", "accepted-result-query");
    let hello = manager_hello(&env.candidate.build, &full_capabilities());
    let socket = env.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            |request| {
                Reply::failure(
                    request.id.clone(),
                    super::ReplyError {
                        code: super::CODE_INVALID_REQUEST.into(),
                        current_status: None,
                    },
                )
            },
            Some(Arc::new(Mutex::new(hello.clone()))),
            true,
        ));
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    let frozen = error.frozen_reply.as_ref().unwrap();
    assert_ne!(&frozen.id, &env.binding.operation_id);
    assert_eq!(*spawns.lock().unwrap(), 1);
}

fn handoff_manifest_missing(capability: &str) {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "39", "manifest-token");
    let mut manifest: serde_json::Value =
        serde_json::from_slice(&fs::read(&env.candidate.manifest_path).unwrap()).unwrap();
    let capabilities = manifest["capabilities"].as_array_mut().unwrap();
    capabilities.retain(|value| value.as_str() != Some(capability));
    fs::write(
        &env.candidate.manifest_path,
        serde_json::to_vec(&manifest).unwrap(),
    )
    .unwrap();
    let digest =
        super::hash::sha256_reader(fs::read(&env.candidate.manifest_path).unwrap().as_slice())
            .unwrap();
    let binding = HandoffBinding {
        manifest_sha256: digest,
        ..env.binding.clone()
    };
    fs::write(
        home.path().join("selection.json"),
        serde_json::to_vec(&selection_value(&env.candidate, Some(&binding))).unwrap(),
    )
    .unwrap();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.code, Code::Unsupported);
    assert_eq!(error.request_id.as_ref(), Some(&binding.operation_id));
    assert_eq!(
        *spawns.lock().unwrap(),
        0,
        "an ineligible successor manifest must be refused before any spawn"
    );
}

#[test]
fn manager_coord_runtime_handoff_manifest_requires_claim_token() {
    handoff_manifest_missing(super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1);
}

#[test]
fn manager_coord_runtime_handoff_manifest_requires_result_token() {
    handoff_manifest_missing(super::CAPABILITY_MANAGER_OPERATION_RESULT_V1);
}

fn handoff_hello_missing(capability: &str) {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "40", "hello-token");
    let mut capabilities = full_capabilities();
    capabilities.retain(|value| *value != capability);
    let hello = manager_hello(&env.candidate.build, &capabilities);
    let socket = env.socket.clone();
    let binding = env.binding.clone();
    let candidate_id = env.candidate.candidate_id.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        let record = handoff_result(
            &binding,
            &candidate_id,
            STATE_COMPLETED,
            RESULT_HANDOFF_COMPLETED,
            Some(Revision::from_u64(21)),
            &binding.manifest_sha256,
        );
        let target = binding.operation_id.clone();
        let successor_build = binding.successor_build.clone();
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            move |request| match request.method {
                Method::Status => status(request, flow_status(21, &successor_build)),
                Method::OperationResult => Reply::success(
                    request.id.clone(),
                    ReplyResult::OperationResult(OperationResult {
                        kind: "operation_result".into(),
                        operation_id: target.clone(),
                        record: Some(record.clone()),
                    }),
                ),
                other => panic!("unexpected frame {other:?}"),
            },
            Some(Arc::new(Mutex::new(hello.clone()))),
            true,
        ));
        Ok(())
    }));
    let error = CoreManager::from_runtime(runtime)
        .startup_recovering_for_test()
        .unwrap_err();
    assert_eq!(error.code, Code::Unsupported);
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 1);
}

#[test]
fn manager_coord_runtime_handoff_hello_requires_claim_token() {
    handoff_hello_missing(super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1);
}

#[test]
fn manager_coord_runtime_handoff_hello_requires_result_token() {
    handoff_hello_missing(super::CAPABILITY_MANAGER_OPERATION_RESULT_V1);
}

fn completed_handoff_record(
    candidate: &Candidate,
    digest: &str,
    accepted: Revision,
    completed: Revision,
    manifest_sha256: &str,
) -> CoordinationResult {
    CoordinationResult {
        method: Method::HandoffManagerV2.as_str().to_owned(),
        request_digest: digest.to_owned(),
        expected_revision: Revision::from_u64(10),
        accepted_revision: accepted,
        state: STATE_COMPLETED.to_owned(),
        completed_revision: Some(completed),
        result_code: RESULT_HANDOFF_COMPLETED.to_owned(),
        binding: CoordinationBinding::Handoff(HandoffOperationBinding {
            kind: "handoff".into(),
            candidate_id: candidate.candidate_id.clone(),
            successor_build: candidate.build.clone(),
            manifest_sha256: manifest_sha256.to_owned(),
        }),
        candidate: None,
    }
}

fn handoff_flow_fixture(
    env: &HandoffEnv,
    status: Arc<dyn Fn(&Request) -> Reply + Send + Sync>,
    hello_override: Option<Arc<dyn Fn(&Request) -> Option<Reply> + Send + Sync>>,
    close: Option<Arc<dyn Fn(&Request) -> bool + Send + Sync>>,
) -> Fixture {
    let manager = manager_hello(&env.candidate.build, &full_capabilities());
    let candidate = env.candidate.clone();
    let manifest_sha256 = env.binding.manifest_sha256.clone();
    let accepted = Arc::new(Mutex::new(None::<OperationId>));
    let digest = Arc::new(Mutex::new(None::<String>));
    let captured_accepted = accepted.clone();
    let captured_digest = digest.clone();
    let handler = move |request: &Request| match request.method {
        Method::Status => status(request),
        Method::HandoffManagerV2 => {
            *captured_accepted.lock().unwrap() = Some(request.id.clone());
            *captured_digest.lock().unwrap() = Some(request.coordination_digest().unwrap());
            accepted_at(request, 11)
        }
        Method::OperationResult => {
            let id = captured_accepted.lock().unwrap().clone().unwrap();
            let digest = captured_digest.lock().unwrap().clone().unwrap();
            let record = completed_handoff_record(
                &candidate,
                &digest,
                Revision::from_u64(11),
                Revision::from_u64(12),
                &manifest_sha256,
            );
            Reply::success(
                request.id.clone(),
                ReplyResult::OperationResult(OperationResult {
                    kind: "operation_result".into(),
                    operation_id: id,
                    record: Some(record),
                }),
            )
        }
        other => panic!("unexpected frame {other:?}"),
    };
    let hello = Arc::new(Mutex::new(manager));
    match (hello_override, close) {
        (Some(hello_override), None) => {
            Fixture::start_dynamic_with_hello(handler, hello, hello_override)
        }
        (None, Some(close)) => Fixture::start_dynamic_closing(handler, hello, close),
        (None, None) => Fixture::start_dynamic(handler, hello),
        (Some(_), Some(_)) => unreachable!(),
    }
}

#[test]
fn manager_coord_runtime_handoff_hello_tolerates_shutdown_after_ack() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "41", "hello-io");
    let statuses = Arc::new(Mutex::new(0usize));
    let captured_statuses = statuses.clone();
    let build = env.candidate.build.clone();
    let status = Arc::new(move |request: &Request| {
        let mut count = captured_statuses.lock().unwrap();
        *count += 1;
        let revision = if *count == 1 { 10 } else { 12 };
        status(request, flow_status(revision, &build))
    });
    let hello_calls = Arc::new(Mutex::new(0usize));
    let captured_hello_calls = hello_calls.clone();
    let hello_override = Arc::new(move |request: &Request| {
        let mut count = captured_hello_calls.lock().unwrap();
        *count += 1;
        (*count == 2).then(|| {
            Reply::failure(
                request.id.clone(),
                super::ReplyError {
                    code: super::CODE_IO.into(),
                    current_status: None,
                },
            )
        })
    });
    let fixture = handoff_flow_fixture(&env, status, Some(hello_override), None);
    let runtime = Runtime::with_client(
        ManagerPaths::for_root(home.path().join("runtime")),
        home.path().to_path_buf(),
        fixture.client(),
    );
    let (_, status) = runtime
        .handoff_and_restart(&env.candidate.candidate_id, Some(&Revision::from_u64(10)))
        .unwrap();
    assert_eq!(status.revision.as_str(), "12");
    assert_eq!(
        *hello_calls.lock().unwrap(),
        4,
        "one capability hello, the retried shutdown hello and the result-query hello"
    );
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|request| request.method == Method::HandoffManagerV2)
            .count(),
        1,
        "the accepted handoff is never replayed"
    );
}

#[test]
fn manager_coord_runtime_handoff_hello_protocol_after_ack_is_fatal() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "46", "hello-protocol");
    let build = env.candidate.build.clone();
    let status =
        Arc::new(move |request: &Request| super::tests::status(request, flow_status(10, &build)));
    let hello_calls = Arc::new(Mutex::new(0usize));
    let captured_hello_calls = hello_calls.clone();
    let hello_override = Arc::new(move |request: &Request| {
        let mut count = captured_hello_calls.lock().unwrap();
        *count += 1;
        (*count == 2).then(|| {
            Reply::failure(
                request.id.clone(),
                super::ReplyError {
                    code: super::CODE_INVALID_REQUEST.into(),
                    current_status: None,
                },
            )
        })
    });
    let fixture = handoff_flow_fixture(&env, status, Some(hello_override), None);
    let runtime = Runtime::with_client(
        ManagerPaths::for_root(home.path().join("runtime")),
        home.path().to_path_buf(),
        fixture.client(),
    );
    let error = runtime
        .handoff_and_restart(&env.candidate.candidate_id, Some(&Revision::from_u64(10)))
        .unwrap_err();
    let handoff_id = fixture
        .requests()
        .into_iter()
        .find(|request| request.method == Method::HandoffManagerV2)
        .unwrap()
        .id;
    assert_eq!(error.code, Code::InvalidRequest);
    assert_eq!(error.request_id, Some(handoff_id));
    assert_eq!(
        *hello_calls.lock().unwrap(),
        2,
        "no retry for malformed hello"
    );
    assert!(
        !fixture
            .requests()
            .iter()
            .any(|request| request.method == Method::OperationResult),
        "a fatal hello must not fall through to a result query"
    );
}

#[test]
fn manager_coord_runtime_handoff_status_failure_keeps_accepted_id() {
    // A typed rejection after the completed binding was verified still carries A.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "42", "status-reject");
    let statuses = Arc::new(Mutex::new(0usize));
    let captured_statuses = statuses.clone();
    let build = env.candidate.build.clone();
    let status = Arc::new(move |request: &Request| {
        let mut count = captured_statuses.lock().unwrap();
        *count += 1;
        if *count == 1 {
            status(request, flow_status(10, &build))
        } else {
            Reply::failure(
                request.id.clone(),
                super::ReplyError {
                    code: super::CODE_IO.into(),
                    current_status: None,
                },
            )
        }
    });
    let fixture = handoff_flow_fixture(&env, status, None, None);
    let runtime = Runtime::with_client(
        ManagerPaths::for_root(home.path().join("runtime")),
        home.path().to_path_buf(),
        fixture.client(),
    );
    let error = runtime
        .handoff_and_restart(&env.candidate.candidate_id, Some(&Revision::from_u64(10)))
        .unwrap_err();
    let handoff_id = fixture
        .requests()
        .into_iter()
        .find(|request| request.method == Method::HandoffManagerV2)
        .unwrap()
        .id;
    assert_eq!(error.code, Code::Protocol, "{error:?}");
    assert_eq!(error.request_id, Some(handoff_id.clone()));

    // A disconnect at the same point also carries A, with no frozen reply.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "43", "status-close");
    let build = env.candidate.build.clone();
    let status =
        Arc::new(move |request: &Request| super::tests::status(request, flow_status(10, &build)));
    let closes = Arc::new(Mutex::new(0usize));
    let captured_closes = closes.clone();
    let close = Arc::new(move |request: &Request| {
        if request.method != Method::Status {
            return false;
        }
        let mut count = captured_closes.lock().unwrap();
        *count += 1;
        *count == 2
    });
    let fixture = handoff_flow_fixture(&env, status, None, Some(close));
    let runtime = Runtime::with_client(
        ManagerPaths::for_root(home.path().join("runtime")),
        home.path().to_path_buf(),
        fixture.client(),
    );
    let error = runtime
        .handoff_and_restart(&env.candidate.candidate_id, Some(&Revision::from_u64(10)))
        .unwrap_err();
    assert!(
        matches!(error.code, Code::ConnectFailed | Code::Io | Code::Timeout),
        "unexpected disconnect code: {:?}",
        error.code
    );
    let handoff_id = fixture
        .requests()
        .into_iter()
        .find(|request| request.method == Method::HandoffManagerV2)
        .unwrap()
        .id;
    assert_eq!(error.request_id, Some(handoff_id));
    assert!(error.frozen_reply.is_none());
}

#[test]
fn manager_coord_runtime_decoder_candidate_shape_keeps_binding_id() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "44", "decoder-shape");
    let valid = selection_value(&env.candidate, Some(&env.binding));
    for candidate in [
        serde_json::Value::Null,
        serde_json::json!([]),
        serde_json::json!("not-an-object"),
    ] {
        let mut value = valid.clone();
        value["candidate"] = candidate;
        let error = decode_manager_recovery(&serde_json::to_vec(&value).unwrap()).unwrap_err();
        assert_eq!(
            error.request_id.as_ref(),
            Some(&env.binding.operation_id),
            "a candidate shape failure after a complete binding keeps its original ID"
        );
    }
    let mut value = valid;
    value["handoff"]["request_digest"] = serde_json::json!("not-a-digest");
    let error = decode_manager_recovery(&serde_json::to_vec(&value).unwrap()).unwrap_err();
    assert!(
        error.request_id.is_none(),
        "a malformed binding before a complete binding is learned stays ID-less"
    );
}

#[test]
fn manager_coord_runtime_integrate_observes_without_recovery() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "45", "integrate-recovery");
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *captured.lock().unwrap() += 1;
        Err(ManagerError::new(Code::Io))
    }));
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let gui = home.path().join("gui");
    fs::create_dir_all(&gui).unwrap();
    let store = crate::settings::SettingsStore::new(home.path().into(), gui, core.clone());
    let error = core
        .integrate(&store, crate::opencode::Version::V1)
        .unwrap_err();
    assert_eq!(error.code, Code::ConnectFailed);
    assert!(
        error.request_id.is_none(),
        "read-only integrate never learns recovery A"
    );
    assert_eq!(*spawns.lock().unwrap(), 0);
    assert!(!env.tools.log.exists());
}

fn capability_runtime(
    home: &Path,
    app_root: &Path,
    label: &str,
    capabilities: Vec<&'static str>,
) -> (Runtime, Candidate, Fixture, Arc<Mutex<usize>>) {
    let (app, _) = fixture_app(app_root, label);
    let paths = ManagerPaths::for_root(home.join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let candidate = manager_candidate(&paths, 60);
    let status_value = flow_status(10, &candidate.build);
    let manager = manager_hello(&candidate.build, &capabilities);
    let fixture = Fixture::start_dynamic(
        move |request| status(request, status_value.clone()),
        Arc::new(Mutex::new(manager)),
    );
    let spawns = Arc::new(Mutex::new(0usize));
    let captured = spawns.clone();
    let runtime = Runtime::with_client(paths, home.to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app)
        .with_spawner(Arc::new(move |_| {
            *captured.lock().unwrap() += 1;
            Ok(())
        }));
    (runtime, candidate, fixture, spawns)
}

fn methods(fixture: &Fixture) -> Vec<Method> {
    fixture
        .requests()
        .iter()
        .map(|request| request.method)
        .collect()
}

fn assert_no_coordination_frames(fixture: &Fixture) {
    assert!(
        fixture
            .requests()
            .iter()
            .all(|request| matches!(request.method, Method::Hello | Method::Status)),
        "unexpected frame: {:?}",
        methods(fixture)
    );
}

#[test]
fn manager_coord_runtime_capability_live_old() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (runtime, candidate, fixture, spawns) = capability_runtime(
        home.path(),
        app_root.path(),
        "cap-old",
        vec![
            super::CAPABILITY_ACTIVATE,
            super::CAPABILITY_FORCE_STOP,
            super::CAPABILITY_IDLE_STOP,
        ],
    );
    assert_eq!(
        runtime
            .register_custom(
                "/tmp/custom-router",
                Revision::from_u64(99),
                &Revision::from_u64(10)
            )
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    assert_eq!(
        runtime
            .handoff_and_restart(&candidate.candidate_id, Some(&Revision::from_u64(10)))
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    assert_eq!(
        runtime
            .operation_result(&OperationId::parse("10000000000000000000000000000001").unwrap())
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    assert_no_coordination_frames(&fixture);
    assert_eq!(*spawns.lock().unwrap(), 0);
}

#[test]
fn manager_coord_runtime_capability_v1() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (runtime, candidate, fixture, spawns) = capability_runtime(
        home.path(),
        app_root.path(),
        "cap-v1",
        vec![
            super::CAPABILITY_MANAGER_OWNED_CUSTOM_V1,
            super::CAPABILITY_ACTIVATE,
        ],
    );
    assert_eq!(
        runtime
            .register_custom(
                "/tmp/custom-router",
                Revision::from_u64(99),
                &Revision::from_u64(10)
            )
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    assert_eq!(
        runtime
            .handoff_and_restart(&candidate.candidate_id, Some(&Revision::from_u64(10)))
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    assert_eq!(
        runtime
            .operation_result(&OperationId::parse("10000000000000000000000000000001").unwrap())
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    assert_no_coordination_frames(&fixture);
    assert_eq!(*spawns.lock().unwrap(), 0);
}

#[test]
fn manager_coord_runtime_capability_missing_token() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let mut capabilities = full_capabilities();
    capabilities.retain(|value| *value != super::CAPABILITY_MANAGER_OPERATION_RESULT_V1);
    let (runtime, candidate, fixture, spawns) =
        capability_runtime(home.path(), app_root.path(), "cap-missing", capabilities);
    assert_eq!(
        runtime
            .register_custom(
                "/tmp/custom-router",
                Revision::from_u64(99),
                &Revision::from_u64(10)
            )
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    assert_eq!(
        runtime
            .handoff_and_restart(&candidate.candidate_id, Some(&Revision::from_u64(10)))
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    let id = OperationId::parse("10000000000000000000000000000001").unwrap();
    let error = runtime.operation_result(&id).unwrap_err();
    assert_eq!(error.code, Code::Unsupported);
    assert_eq!(error.request_id, Some(id));
    assert_no_coordination_frames(&fixture);
    assert_eq!(*spawns.lock().unwrap(), 0);

    // A successor manifest that lacks the two handoff tokens is refused by the
    // handoff caller before any frame, even with a fully capable live manager.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (runtime, candidate, fixture, _) = capability_runtime(
        home.path(),
        app_root.path(),
        "cap-manifest",
        full_capabilities(),
    );
    let mut manifest: serde_json::Value =
        serde_json::from_slice(&fs::read(&candidate.manifest_path).unwrap()).unwrap();
    manifest["capabilities"] = serde_json::json!([super::CAPABILITY_ACTIVATE]);
    fs::write(
        &candidate.manifest_path,
        serde_json::to_vec(&manifest).unwrap(),
    )
    .unwrap();
    assert_eq!(
        runtime
            .handoff_and_restart(&candidate.candidate_id, Some(&Revision::from_u64(10)))
            .unwrap_err()
            .code,
        Code::Unsupported
    );
    assert_no_coordination_frames(&fixture);
}

#[test]
fn manager_coord_runtime_selection_argv_is_fixed() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "38", "argv");
    let ordinary = super::bootstrap::manager_selection_for_test(&env.candidate);
    assert_eq!(
        super::bootstrap::manager_run_argv_for_test(&ordinary),
        vec![
            env.candidate.path.to_string_lossy().into_owned(),
            "supervise".into(),
            "run".into(),
        ]
    );
    let handoff =
        super::bootstrap::manager_selection_for_test_with_handoff(&env.candidate, &env.binding);
    let argv = super::bootstrap::manager_run_argv_for_test(&handoff);
    assert_eq!(
        argv,
        vec![
            env.candidate.path.to_string_lossy().into_owned(),
            "supervise".into(),
            "run".into(),
            "--handoff-operation-id".into(),
            env.binding.operation_id.as_str().into(),
            "--handoff-request-digest".into(),
            env.binding.request_digest.clone(),
            "--handoff-accepted-revision".into(),
            env.binding.accepted_revision.as_str().into(),
        ],
        "successor argv carries only the frozen binding"
    );
}

/// A fresh external *custom* Core has no manager launch target yet, so quit
/// target preparation normally has to register the private custom snapshot and
/// re-read the completed revision. That whole quit chain must stay observe-only:
/// the only hello is the capability gate, and no recovery resolve/spawn happens.
#[test]
fn task9r3_quit_external_custom_prep_is_observe_only() {
    use crate::{
        core::{quit_authorization_for_test, STOP_RECEIPT},
        paths::{CorePaths, VerifiedTarget},
        services::Identity,
        settings::{RouterSource, Settings, SettingsStore},
    };
    use std::time::Duration;

    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = fixture_app(app_root.path(), "quit-custom");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let staged = write_candidate(&paths, &custom_build(), false);

    let config = home.path().join("external/config.toml");
    let state = home.path().join("external/state");
    let config_text = config.to_string_lossy().into_owned();
    let state_text = state.to_string_lossy().into_owned();
    let seed = SettingsStore::new(
        home.path().into(),
        home.path().join("gui"),
        Arc::new(CoreManager::new(home.path().join("logs"))),
    );
    seed.set(Settings {
        router_source: RouterSource::Custom,
        router_path: staged.path.to_string_lossy().into_owned(),
        config_path: Some(config_text.clone()),
        state_dir: Some(state_text.clone()),
        auto_start_core: false,
    })
    .unwrap();

    let manager_build = hello().manager_build;
    let hello_result = manager_hello(&manager_build, &full_capabilities());
    let hellos = Arc::new(Mutex::new(0usize));
    let revision = Arc::new(Mutex::new(40u64));
    let target = Arc::new(Mutex::new(None::<super::LaunchTarget>));
    let receipts = Arc::new(Mutex::new(Vec::new()));
    let registration = Arc::new(Mutex::new(None::<(OperationId, String, Revision, String)>));
    let stop_id = Arc::new(Mutex::new(None::<OperationId>));

    let captured_revision = revision.clone();
    let captured_target = target.clone();
    let captured_receipts = receipts.clone();
    let captured_registration = registration.clone();
    let captured_stop = stop_id.clone();
    let staged_for_handler = staged.clone();
    let snapshot_dir = paths.root.join("custom-snapshots");
    let fixture = Fixture::start_dynamic_with_hello(
        move |request| match request.method {
            Method::Status => {
                let mut value = flow_status(*captured_revision.lock().unwrap(), &manager_build);
                value.core = CoreStatus {
                    state: "unverified".into(),
                    identity: Some(super::Identity {
                        pid: 777,
                        started_at: 1_700_000_000_123,
                    }),
                    build: None,
                };
                value.launch_target = captured_target.lock().unwrap().clone();
                value.recent_commands = captured_receipts.lock().unwrap().clone();
                status(request, value)
            }
            Method::RegisterCustom => {
                let Payload::RegisterCustom(payload) = &request.payload else {
                    panic!("not register custom");
                };
                let raw = fs::read(snapshot_dir.join(format!("{}.json", request.id))).unwrap();
                assert_eq!(
                    super::hash::sha256_reader(raw.as_slice()).unwrap(),
                    payload.snapshot_sha256
                );
                assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 40);
                *captured_registration.lock().unwrap() = Some((
                    request.id.clone(),
                    request.coordination_digest().unwrap(),
                    payload.settings_revision.clone(),
                    payload.snapshot_sha256.clone(),
                ));
                *captured_revision.lock().unwrap() = 41;
                accepted_at(request, 41)
            }
            Method::OperationResult => {
                let Payload::OperationResult(payload) = &request.payload else {
                    panic!("not result query");
                };
                let (id, digest, settings_revision, snapshot_sha256) = captured_registration
                    .lock()
                    .unwrap()
                    .clone()
                    .expect("register custom first");
                let record = CoordinationResult {
                    method: Method::RegisterCustom.as_str().to_owned(),
                    request_digest: digest,
                    expected_revision: Revision::from_u64(40),
                    accepted_revision: Revision::from_u64(41),
                    state: STATE_COMPLETED.to_owned(),
                    completed_revision: Some(Revision::from_u64(41)),
                    result_code: RESULT_CUSTOM_REGISTERED.to_owned(),
                    binding: CoordinationBinding::Custom(CustomOperationBinding {
                        kind: "custom".into(),
                        snapshot_ref: id,
                        snapshot_sha256,
                        settings_revision,
                    }),
                    candidate: Some(RegisteredCandidateResult {
                        candidate_id: staged_for_handler.candidate_id.clone(),
                        build: staged_for_handler.build.clone(),
                        formats: staged_for_handler.formats.clone(),
                        auto_eligible: false,
                    }),
                };
                Reply::success(
                    request.id.clone(),
                    ReplyResult::OperationResult(OperationResult {
                        kind: "operation_result".into(),
                        operation_id: payload.operation_id.clone(),
                        record: Some(record),
                    }),
                )
            }
            Method::ConfigureTarget => {
                let Payload::ConfigureTarget {
                    config_path,
                    state_dir,
                    source,
                    candidate_id,
                } = &request.payload
                else {
                    panic!("not configure target");
                };
                assert_eq!(request.expected_core.as_ref().unwrap().pid, 777);
                assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 41);
                assert_eq!(config_path, &config_text);
                assert_eq!(state_dir, &state_text);
                assert_eq!(source, "custom");
                assert_eq!(candidate_id, &staged_for_handler.candidate_id);
                *captured_target.lock().unwrap() = Some(super::LaunchTarget {
                    config_path: config_path.clone(),
                    state_dir: state_dir.clone(),
                    source: source.clone(),
                    candidate_id: candidate_id.clone(),
                });
                *captured_revision.lock().unwrap() = 42;
                accepted_at(request, 42)
            }
            Method::Stop => {
                assert_eq!(request.expected_core.as_ref().unwrap().pid, 777);
                assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 42);
                *captured_stop.lock().unwrap() = Some(request.id.clone());
                *captured_receipts.lock().unwrap() = vec![super::CommandReceipt {
                    id: request.id.clone(),
                    request_digest: "a".repeat(64),
                    accepted_revision: Revision::from_u64(43),
                    state: "completed".into(),
                    result_code: STOP_RECEIPT.into(),
                }];
                *captured_revision.lock().unwrap() = 43;
                accepted_at(request, 43)
            }
            other => panic!("quit fixture cannot answer {other:?}"),
        },
        Arc::new(Mutex::new(hello_result)),
        {
            let counted = hellos.clone();
            Arc::new(move |_| {
                *counted.lock().unwrap() += 1;
                None
            })
        },
    );

    let marker = home.path().join("recovery-resolve-ran");
    let router = home.path().join("fake-router");
    fs::write(
        &router,
        format!("#!/bin/sh\ntouch '{}'\nexit 1\n", marker.display()),
    )
    .unwrap();
    fs::set_permissions(&router, fs::Permissions::from_mode(0o700)).unwrap();
    let spawned = Arc::new(Mutex::new(0usize));
    let counter = spawned.clone();
    let runtime = Runtime::with_client(paths.clone(), home.path().to_path_buf(), fixture.client())
        .with_tools(router, app)
        .with_spawner(Arc::new(move |_| {
            *counter.lock().unwrap() += 1;
            Err(Code::Unsupported.into())
        }));
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone());
    store
        .adopt_reserved(CorePaths {
            config: config.clone(),
            state: state.clone(),
            verified: Some(VerifiedTarget {
                identity: Identity {
                    pid: 777,
                    started_at: 1_700_000_000_123,
                },
                control_addr: "127.0.0.1:41001".into(),
                data_addr: "127.0.0.1:41002".into(),
            }),
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        })
        .unwrap();

    let outcome = quit_authorization_for_test(&store, &core, Duration::from_secs(5))
        .expect("the same-ID completed C8 stop proves exit");
    assert!(outcome.completed());
    assert_eq!(outcome.result_code.as_deref(), Some(STOP_RECEIPT));
    assert_eq!(Some(outcome.operation_id.clone()), *stop_id.lock().unwrap());
    assert_eq!(
        *hellos.lock().unwrap(),
        2,
        "quit preparation reads the live hello only for the register/result capability gates, never to recover"
    );
    assert_eq!(
        *spawned.lock().unwrap(),
        0,
        "quit preparation spawned nothing"
    );
    assert!(!marker.exists(), "quit preparation resolved a selection");
    let requests = fixture.requests();
    assert!(!requests
        .iter()
        .any(|request| request.method == Method::ForceStop));
    assert_eq!(
        requests
            .iter()
            .filter(|request| request.method == Method::Status)
            .count(),
        6,
        "one observation each: capture, quit status, registration, completed revision, configure, receipt"
    );
}

/// A completed custom registration must keep its original operation ID when the
/// post-registration status read conflicts or the transport drops. The GUI must
/// never continue into configure/migrate on that unproven completion.
#[test]
fn task8_migrate_post_registration_status_failure_keeps_registration_id() {
    use crate::settings::{RouterSource, Settings, SettingsStore};
    use std::sync::atomic::{AtomicBool, Ordering};

    for case in ["conflict", "transport"] {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, _) = fixture_app(app_root.path(), "migrate-status");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let staged = write_candidate(&paths, &custom_build(), false);

        let config = home.path().join("config.toml");
        let state_dir = home.path().join("state");
        let settings = Settings {
            router_source: RouterSource::Custom,
            router_path: staged.path.to_string_lossy().into_owned(),
            config_path: Some(config.to_string_lossy().into_owned()),
            state_dir: Some(state_dir.to_string_lossy().into_owned()),
            auto_start_core: false,
        };
        let seed = SettingsStore::new(
            home.path().into(),
            home.path().join("gui"),
            Arc::new(CoreManager::new(home.path().join("seed-logs"))),
        );
        seed.set(settings).unwrap();

        let manager_build = hello().manager_build;
        let hello_result = manager_hello(&manager_build, &full_capabilities());
        let registration = Arc::new(Mutex::new(None::<(OperationId, String, Revision, String)>));
        let configured = Arc::new(Mutex::new(0usize));
        let tools_run = Arc::new(Mutex::new(0usize));
        let served = Arc::new(AtomicBool::new(false));
        let captured_registration = registration.clone();
        let captured_configured = configured.clone();
        let captured_tools = tools_run.clone();
        let captured_served = served.clone();
        let staged_for_handler = staged.clone();
        let snapshot_dir = paths.root.join("custom-snapshots");
        let fixture = if case == "transport" {
            let closing_served = served.clone();
            Fixture::start_dynamic_closing(
                move |request| {
                    handle_migrate_frame(
                        request,
                        &manager_build,
                        &staged_for_handler,
                        &snapshot_dir,
                        &captured_registration,
                        &captured_configured,
                        &captured_tools,
                        &captured_served,
                    )
                    .unwrap_or_else(|| panic!("unexpected frame {:?}", request.method))
                },
                Arc::new(Mutex::new(hello_result.clone())),
                Arc::new(move |request| {
                    closing_served.load(Ordering::Acquire) && request.method == Method::Status
                }),
            )
        } else {
            Fixture::start_dynamic(
                move |request| {
                    handle_migrate_frame(
                        request,
                        &manager_build,
                        &staged_for_handler,
                        &snapshot_dir,
                        &captured_registration,
                        &captured_configured,
                        &captured_tools,
                        &captured_served,
                    )
                    .unwrap_or_else(|| panic!("unexpected frame {:?}", request.method))
                },
                Arc::new(Mutex::new(hello_result)),
            )
        };

        let spawns = Arc::new(Mutex::new(0usize));
        let captured_spawns = spawns.clone();
        let router = home.path().join("fake-router");
        fs::write(&router, "#!/bin/sh\nexit 1\n").unwrap();
        fs::set_permissions(&router, fs::Permissions::from_mode(0o700)).unwrap();
        let runtime =
            Runtime::with_client(paths.clone(), home.path().to_path_buf(), fixture.client())
                .with_tools(router, app)
                .with_spawner(Arc::new(move |_| {
                    *captured_spawns.lock().unwrap() += 1;
                    Err(Code::Unsupported.into())
                }));
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone());

        let error = core
            .migrate(&store)
            .expect_err(&format!("{case}: an unproven completion must not migrate"));
        let register_id = registration
            .lock()
            .unwrap()
            .clone()
            .expect("the custom registration was submitted")
            .0;
        assert_eq!(
            error.request_id,
            Some(register_id.clone()),
            "{case}: the completed registration ID is retained"
        );
        if case == "conflict" {
            assert_eq!(error.code, Code::RevisionConflict, "{case}");
            assert!(
                error.current_status.is_some(),
                "{case}: the conflicting status is carried"
            );
        } else {
            assert!(
                matches!(error.code, Code::ConnectFailed | Code::Io),
                "{case}: a dropped status read is a transport failure, got {:?}",
                error.code
            );
        }
        assert_eq!(*configured.lock().unwrap(), 0, "{case}: no configure");
        assert_eq!(*tools_run.lock().unwrap(), 0, "{case}: no migrate tool");
        assert_eq!(*spawns.lock().unwrap(), 0, "{case}: no spawn");
        let requests = fixture.requests();
        assert!(!requests
            .iter()
            .any(|request| request.method == Method::ConfigureTarget));
        assert!(!requests
            .iter()
            .any(|request| request.method == Method::RunTool));
    }
}

/// One deterministic manager frame for the migrate status-failure matrix.
/// Returns `None` for a frame this fixture does not serve.
fn handle_migrate_frame(
    request: &Request,
    manager_build: &Build,
    staged: &Candidate,
    snapshot_dir: &Path,
    registration: &Arc<Mutex<Option<(OperationId, String, Revision, String)>>>,
    configured: &Arc<Mutex<usize>>,
    tools_run: &Arc<Mutex<usize>>,
    served: &Arc<std::sync::atomic::AtomicBool>,
) -> Option<Reply> {
    Some(match request.method {
        Method::Status => status(request, flow_status(40, manager_build)),
        Method::RegisterCustom => {
            let Payload::RegisterCustom(payload) = &request.payload else {
                panic!("not register custom");
            };
            let raw = fs::read(snapshot_dir.join(format!("{}.json", request.id))).unwrap();
            assert_eq!(
                super::hash::sha256_reader(raw.as_slice()).unwrap(),
                payload.snapshot_sha256
            );
            *registration.lock().unwrap() = Some((
                request.id.clone(),
                request.coordination_digest().unwrap(),
                payload.settings_revision.clone(),
                payload.snapshot_sha256.clone(),
            ));
            served.store(true, std::sync::atomic::Ordering::Release);
            accepted_at(request, 41)
        }
        Method::OperationResult => {
            let Payload::OperationResult(payload) = &request.payload else {
                panic!("not result query");
            };
            let (id, digest, settings_revision, snapshot_sha256) = registration
                .lock()
                .unwrap()
                .clone()
                .expect("register custom first");
            let record = CoordinationResult {
                method: Method::RegisterCustom.as_str().to_owned(),
                request_digest: digest,
                expected_revision: Revision::from_u64(40),
                accepted_revision: Revision::from_u64(41),
                state: STATE_COMPLETED.to_owned(),
                completed_revision: Some(Revision::from_u64(41)),
                result_code: RESULT_CUSTOM_REGISTERED.to_owned(),
                binding: CoordinationBinding::Custom(CustomOperationBinding {
                    kind: "custom".into(),
                    snapshot_ref: id,
                    snapshot_sha256,
                    settings_revision,
                }),
                candidate: Some(RegisteredCandidateResult {
                    candidate_id: staged.candidate_id.clone(),
                    build: staged.build.clone(),
                    formats: staged.formats.clone(),
                    auto_eligible: false,
                }),
            };
            Reply::success(
                request.id.clone(),
                ReplyResult::OperationResult(OperationResult {
                    kind: "operation_result".into(),
                    operation_id: payload.operation_id.clone(),
                    record: Some(record),
                }),
            )
        }
        Method::ConfigureTarget => {
            *configured.lock().unwrap() += 1;
            accepted_at(request, 42)
        }
        Method::RunTool => {
            *tools_run.lock().unwrap() += 1;
            accepted_at(request, 42)
        }
        _ => return None,
    })
}

/// A completed handoff must describe the frozen original request: a record that
/// is otherwise fully valid but contradicts only its candidate payload, only
/// its expected revision, or only the frozen digest is refused with the
/// original operation ID and no acceptance.
#[test]
fn task8_handoff_completion_requires_the_canonical_original_request() {
    for case in ["candidate_only", "expected_only", "digest_only"] {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let env = handoff_env(home.path(), app_root.path(), "44", "canonical-handoff");
        let hello = manager_hello(&env.candidate.build, &full_capabilities());
        let socket = env.socket.clone();
        let binding = env.binding.clone();
        let candidate_id = env.candidate.candidate_id.clone();
        let manifest_sha256 = env.binding.manifest_sha256.clone();
        let spawns = Arc::new(Mutex::new(0usize));
        let captured = spawns.clone();
        let spawned = Arc::new(Mutex::new(None));
        let keep = spawned.clone();
        let mutate = move |record: &mut CoordinationResult| match case {
            "candidate_only" => {
                let CoordinationBinding::Handoff(stored) = &mut record.binding else {
                    panic!("not a handoff binding");
                };
                stored.candidate_id = "another-candidate".into();
            }
            "expected_only" => record.expected_revision = Revision::from_u64(18),
            "digest_only" => record.request_digest = "f".repeat(64),
            other => panic!("unknown case {other:?}"),
        };
        let runtime = env.runtime.with_spawner(Arc::new(move |_| {
            *captured.lock().unwrap() += 1;
            let mut record = handoff_result(
                &binding,
                &candidate_id,
                STATE_COMPLETED,
                RESULT_HANDOFF_COMPLETED,
                Some(Revision::from_u64(21)),
                &manifest_sha256,
            );
            mutate(&mut record);
            let target = binding.operation_id.clone();
            let successor_build = binding.successor_build.clone();
            *keep.lock().unwrap() = Some(Fixture::start_named_at(
                None,
                Some(socket.clone()),
                move |request| match request.method {
                    Method::OperationResult => Reply::success(
                        request.id.clone(),
                        ReplyResult::OperationResult(OperationResult {
                            kind: "operation_result".into(),
                            operation_id: target.clone(),
                            record: Some(record.clone()),
                        }),
                    ),
                    Method::Status => status(request, flow_status(21, &successor_build)),
                    other => panic!("canonical handoff fixture cannot answer {other:?}"),
                },
                Some(Arc::new(Mutex::new(hello.clone()))),
                true,
            ));
            Ok(())
        }));
        let error = CoreManager::from_runtime(runtime)
            .startup_recovering_for_test()
            .unwrap_err();
        assert_eq!(error.code, Code::Protocol, "{case}");
        assert_eq!(
            error.request_id.as_ref(),
            Some(&env.binding.operation_id),
            "{case}: the original operation ID is retained"
        );
        assert_eq!(*spawns.lock().unwrap(), 1, "{case}: one selection spawn");
    }
}

#[test]
fn step2_settings_explicit_save_recovers_after_edit_basis_but_plain_reads_do_not() {
    for conflict in [false, true] {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, _) = fixture_app(
            app_root.path(),
            if conflict { "save-conflict" } else { "save" },
        );
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let candidate = manager_candidate(&paths, 41);
        let selection = selection_value(&candidate, None);
        let tools = selection_tools(home.path(), &selection);
        let first = flow_status(7, &candidate.build);
        let captured = first.clone();
        let initial = Fixture::start_named_at(
            None,
            Some(paths.socket.clone()),
            move |request| status(request, captured.clone()),
            Some(Arc::new(Mutex::new(manager_hello(
                &candidate.build,
                &full_capabilities(),
            )))),
            true,
        );
        let recovered = flow_status(if conflict { 8 } else { 7 }, &first.manager_build);
        let socket = paths.socket.clone();
        let spawns = Arc::new(Mutex::new(0usize));
        let count = spawns.clone();
        let keep = Arc::new(Mutex::new(None));
        let worker = keep.clone();
        let runtime = Runtime::with_client(
            paths.clone(),
            home.path().into(),
            super::ManagerClient::new(paths.socket.clone()),
        )
        .with_tools(tools.script.clone(), app)
        .with_spawner(Arc::new(move |_| {
            *count.lock().unwrap() += 1;
            let value = recovered.clone();
            let hello = manager_hello(&value.manager_build, &full_capabilities());
            *worker.lock().unwrap() = Some(Fixture::start_named_at(
                None,
                Some(socket.clone()),
                move |request| status(request, value.clone()),
                Some(Arc::new(Mutex::new(hello))),
                true,
            ));
            Ok(())
        }));
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = crate::settings::SettingsStore::new(
            home.path().into(),
            home.path().join("gui"),
            core.clone(),
        );
        let mut next = store.get().unwrap();
        let basis = store.observed_revision().unwrap();
        assert_eq!(basis.as_str(), "7");
        drop(initial);
        // Fixture Drop closes its listener but deliberately leaves the owned
        // socket pathname; remove that fixture artifact before its replacement.
        fs::remove_file(&paths.socket).unwrap();
        assert!(core.status().is_err());
        assert!(store.get().is_ok());
        assert_eq!(*spawns.lock().unwrap(), 0);
        assert!(!tools.log.exists());
        next.auto_start_core = true;
        if conflict {
            next.config_path = Some(
                home.path()
                    .join("edited-config.toml")
                    .to_string_lossy()
                    .into_owned(),
            );
        }
        let result = store.set_with_revision(next, Some(basis));
        if conflict {
            let error = result.unwrap_err();
            assert_eq!(error.code, Code::RevisionConflict);
            assert_eq!(error.current_status.unwrap().revision.as_str(), "8");
            assert!(
                !home.path().join("gui/gui-settings.json").exists(),
                "conflict never persists/rebases the edit"
            );
        } else {
            result.unwrap();
            assert!(store.get().unwrap().auto_start_core);
        }
        assert_eq!(
            *spawns.lock().unwrap(),
            1,
            "save owns one selected recovery before its first observe"
        );
        let args = fs::read_to_string(&tools.log).unwrap();
        assert!(args.contains("--resolve-manager"));
        assert!(
            keep.lock()
                .unwrap()
                .as_ref()
                .unwrap()
                .requests()
                .iter()
                .all(|r| r.method == Method::Status),
            "preference save/conflict never submits a new lifecycle mutation"
        );
    }
}

#[test]
fn step2_settings_save_recovery_failure_keeps_accepted_id() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "45", "save-recovery");
    let spawns = Arc::new(Mutex::new(0usize));
    let count = spawns.clone();
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *count.lock().unwrap() += 1;
        Err(ManagerError::new(Code::Io))
    }));
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store =
        crate::settings::SettingsStore::new(home.path().into(), home.path().join("gui"), core);
    let error = store
        .set_with_revision(
            crate::settings::Settings::defaults(home.path()),
            Some(Revision::from_u64(1)),
        )
        .unwrap_err();
    assert_eq!(error.code, Code::Io);
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(*spawns.lock().unwrap(), 1);
}

#[test]
fn step2_settings_save_recovery_preserves_original_a_and_frozen_query_q() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let env = handoff_env(home.path(), app_root.path(), "47", "save-query");
    let hello = manager_hello(&env.candidate.build, &full_capabilities());
    let socket = env.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let count = spawns.clone();
    let keep = Arc::new(Mutex::new(None));
    let worker = keep.clone();
    let frozen = Arc::new(Mutex::new(None::<Reply>));
    let reply_seen = frozen.clone();
    let status = flow_status(21, &env.candidate.build);
    let runtime = env.runtime.with_spawner(Arc::new(move |_| {
        *count.lock().unwrap() += 1;
        let captured = reply_seen.clone();
        let current = status.clone();
        *worker.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            move |request| {
                assert_eq!(request.method, Method::OperationResult);
                let reply = Reply::failure(
                    request.id.clone(),
                    super::ReplyError {
                        code: super::CODE_REVISION_CONFLICT.into(),
                        current_status: Some(current.clone()),
                    },
                );
                *captured.lock().unwrap() = Some(reply.clone());
                reply
            },
            Some(Arc::new(Mutex::new(hello.clone()))),
            true,
        ));
        Ok(())
    }));
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store =
        crate::settings::SettingsStore::new(home.path().into(), home.path().join("gui"), core);
    let error = store
        .set_with_revision(
            crate::settings::Settings::defaults(home.path()),
            Some(Revision::from_u64(1)),
        )
        .unwrap_err();
    assert_eq!(error.code, Code::RevisionConflict);
    assert_eq!(error.request_id.as_ref(), Some(&env.binding.operation_id));
    assert_eq!(
        error.frozen_reply.as_deref(),
        frozen.lock().unwrap().as_ref()
    );
    assert_ne!(
        error.frozen_reply.as_ref().unwrap().id,
        env.binding.operation_id
    );
    assert_eq!(
        error.current_status.as_deref(),
        error
            .frozen_reply
            .as_ref()
            .unwrap()
            .error
            .as_ref()
            .unwrap()
            .current_status
            .as_ref()
    );
    assert_eq!(*spawns.lock().unwrap(), 1);
    assert!(!home.path().join("gui/gui-settings.json").exists());
}
