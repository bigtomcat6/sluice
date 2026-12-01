use super::*;
use crate::manager::{ManagerPaths, ReplyResult};
use std::os::unix::fs::OpenOptionsExt;

fn status() -> ManagerStatus {
    let raw = std::fs::read(
        std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../testdata/core-lifecycle/wire/status-manual-stop.json"),
    )
    .unwrap();
    match crate::manager::decode_reply(&raw).unwrap().result.unwrap() {
        ReplyResult::Status(value) => value.status,
        _ => panic!("fixture is not status"),
    }
}

#[test]
fn compatibility_state_has_no_gui_owned_child_and_reports_managed_identity() {
    let root = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(root.path().join("runtime"));
    let core =
        CoreManager::with_client(crate::manager::ManagerClient::new(root.path().join("none")));
    let mut status = status();
    status.manual_stop = None;
    let state = core.project(&status);
    assert_eq!(state.kind, "running");
    assert_eq!(state.owned_pid, None, "no GUI-owned child launcher remains");
    assert_eq!(state.revision, "9007199254740993");
    assert_eq!(paths.root.file_name().unwrap(), "runtime");
}

#[test]
fn log_tail_reads_the_manager_owned_core_stdio_without_a_child_handle() {
    let root = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(root.path().join("runtime"));
    fs::create_dir_all(&paths.logs).unwrap();
    let log = paths.core_log.clone();
    fs::write(&log, "first\nsecond\nthird\n").unwrap();
    fs::set_permissions(&log, std::os::unix::fs::PermissionsExt::from_mode(0o600)).unwrap();
    let core = CoreManager {
        runtime: None,
        publication: Mutex::new(NativePublication::new()),
        proof_admission: Arc::new(tokio::sync::Semaphore::new(1)),
        client: crate::manager::ManagerClient::new(root.path().join("none")),
        paths: Some(paths),
        cache: Mutex::new(None),
        last_error: Mutex::new(None),
        quit_confirmed: AtomicBool::new(false),
        legacy: false,
    };
    assert_eq!(core.log_tail(2).unwrap(), "second\nthird\n");
    assert_eq!(core.log_tail(0).unwrap(), "");
    assert_eq!(core.log_tail(201), Err(Code::SettingsInvalid));
}

#[test]
fn disconnect_projection_is_unknown_not_absent() {
    assert_eq!(CoreState::unknown("4".into()).kind, "unknown");
    assert_eq!(CoreState::unknown("4".into()).owned_pid, None);
}

fn startup_candidate(paths: &ManagerPaths, tag: u8) -> crate::manager::bootstrap::Candidate {
    let bytes = format!("#!/bin/sh\nexit 0\n# startup-{tag}\n");
    let binary = crate::manager::hash::sha256_reader(bytes.as_bytes()).unwrap();
    let commit = format!("{tag:02x}").repeat(20);
    let build = crate::manager::Build {
        version: "2.0.0".into(),
        commit: commit.clone(),
        code_sha256: format!("{:02x}", tag.wrapping_add(1)).repeat(32),
        binary_sha256: binary.clone(),
        build_id: format!("{commit}-{binary}"),
    };
    crate::manager::bootstrap::write_candidate_exact(paths, &build, bytes.as_bytes(), true)
}

fn startup_hello(build: &crate::manager::Build) -> crate::manager::HelloResult {
    crate::manager::HelloResult {
        kind: "hello".into(),
        manager_build: build.clone(),
        manager_ipc: crate::manager::ManagerIpc { major: 1, minor: 0 },
        capabilities: vec![
            crate::manager::CAPABILITY_ACTIVATE.into(),
            crate::manager::CAPABILITY_MANAGER_OWNED_CUSTOM_V1.into(),
            crate::manager::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1.into(),
            crate::manager::CAPABILITY_MANAGER_OPERATION_RESULT_V1.into(),
        ],
    }
}

fn startup_selection(
    candidate: &crate::manager::bootstrap::Candidate,
    binding: &crate::manager::recovery::HandoffBinding,
) -> serde_json::Value {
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
        "handoff": {
            "operation_id": binding.operation_id,
            "request_digest": binding.request_digest,
            "accepted_revision": binding.accepted_revision,
            "successor_build": binding.successor_build,
            "manifest_sha256": binding.manifest_sha256,
        },
    })
}

/// Task 8 test-harness process entry. It is inert unless the native process
/// matrix spawns this test binary with an explicit scenario. In that case it
/// runs the same production `startup_recovering_for_test` delegate (or one
/// other production entry body) inside this independent process.
#[test]
fn manager_coord_process_startup_helper() {
    let Ok(scenario) = std::env::var(crate::manager::coordination_process_tests::HELPER_ENV) else {
        return;
    };
    crate::manager::coordination_process_tests::run_coordination_process_case(&scenario);
}

#[test]
fn manager_coord_runtime_startup_uses_go_selection() {
    use crate::manager::coordination::OperationResult;
    use crate::manager::coordination::{
        CoordinationBinding, CoordinationResult, HandoffOperationBinding, RESULT_HANDOFF_ABANDONED,
        RESULT_HANDOFF_COMPLETED, STATE_COMPLETED, STATE_FAILED,
    };
    use crate::manager::tests_support::{status as status_reply, status_fixture, Fixture};
    use crate::manager::{recovery::HandoffBinding, OperationId, ReplyResult, Revision};
    use std::sync::{Arc, Mutex};

    let accepted = OperationId::parse("30000000000000000000000000000001").unwrap();
    for cached in [true, false] {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, _) = crate::manager::bootstrap::fixture_app(app_root.path(), "startup");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(
            &paths.root,
            std::os::unix::fs::PermissionsExt::from_mode(0o700),
        )
        .unwrap();
        let cached_candidate = startup_candidate(&paths, 40);
        let selected = startup_candidate(&paths, 41);
        let binding = HandoffBinding {
            // The frozen digest is the true canonical digest of the original
            // handoff request: this operation, expected revision 19 (accepted
            // 20), the selected candidate and its exact successor build.
            request_digest: crate::manager::tests_support::handoff_digest(
                &accepted,
                19,
                &selected.candidate_id,
                &selected.build,
            ),
            operation_id: accepted.clone(),
            accepted_revision: Revision::from_u64(20),
            successor_build: selected.build.clone(),
            manifest_sha256: crate::manager::hash::sha256_reader(
                fs::read(&selected.manifest_path).unwrap().as_slice(),
            )
            .unwrap(),
        };
        let selection = startup_selection(&selected, &binding);
        let selection_path = home.path().join("selection.json");
        fs::write(&selection_path, serde_json::to_vec(&selection).unwrap()).unwrap();
        let script = home.path().join("router");
        fs::write(
            &script,
            format!("#!/bin/sh\ncat '{}'\n", selection_path.display()),
        )
        .unwrap();
        fs::set_permissions(&script, std::os::unix::fs::PermissionsExt::from_mode(0o700)).unwrap();

        let events = Arc::new(Mutex::new(Vec::new()));
        let captured_events = events.clone();
        let result_binding = binding.clone();
        let result_candidate = selected.candidate_id.clone();
        let status_value = {
            let mut value = status_fixture("status-manual-stop.json");
            value.revision = Revision::from_u64(21);
            value.manager_build = selected.build.clone();
            value.core = crate::manager::CoreStatus {
                state: "absent".into(),
                identity: None,
                build: None,
            };
            value.launch_target = None;
            value.candidate = None;
            value.job = None;
            value.recent_commands.clear();
            value.manual_stop = None;
            value
        };
        let handler_status = status_value.clone();
        let socket = paths.socket.clone();
        let spawns = Arc::new(Mutex::new(0usize));
        let captured_spawns = spawns.clone();
        let spawned = Arc::new(Mutex::new(None));
        let keep = spawned.clone();
        let selected_id = selected.candidate_id.clone();
        let runtime = crate::manager::Runtime::with_client(
            paths.clone(),
            home.path().to_path_buf(),
            crate::manager::ManagerClient::new(paths.socket.clone()),
        )
        .with_tools(script, app.clone())
        .with_spawner(Arc::new(move |selection| {
            assert_eq!(selection.candidate.candidate_id, selected_id);
            assert_eq!(
                selection
                    .handoff
                    .as_ref()
                    .map(|binding| &binding.operation_id),
                Some(&result_binding.operation_id)
            );
            *captured_spawns.lock().unwrap() += 1;
            let manager = startup_hello(&selection.candidate.build);
            let events = captured_events.clone();
            let binding = result_binding.clone();
            let candidate_id = result_candidate.clone();
            let handler_status = handler_status.clone();
            *keep.lock().unwrap() = Some(Fixture::start_named_at(
                None,
                Some(socket.clone()),
                move |request| match request.method {
                    crate::manager::Method::Status => {
                        events.lock().unwrap().push("status");
                        status_reply(request, handler_status.clone())
                    }
                    crate::manager::Method::OperationResult => {
                        events.lock().unwrap().push("result");
                        let record = CoordinationResult {
                            method: crate::manager::Method::HandoffManagerV2.as_str().to_owned(),
                            request_digest: binding.request_digest.clone(),
                            expected_revision: Revision::from_u64(19),
                            accepted_revision: binding.accepted_revision.clone(),
                            state: STATE_COMPLETED.to_owned(),
                            completed_revision: Some(Revision::from_u64(21)),
                            result_code: RESULT_HANDOFF_COMPLETED.to_owned(),
                            binding: CoordinationBinding::Handoff(HandoffOperationBinding {
                                kind: "handoff".into(),
                                candidate_id: candidate_id.clone(),
                                successor_build: binding.successor_build.clone(),
                                manifest_sha256: binding.manifest_sha256.clone(),
                            }),
                            candidate: None,
                        };
                        crate::manager::Reply::success(
                            request.id.clone(),
                            ReplyResult::OperationResult(OperationResult {
                                kind: "operation_result".into(),
                                operation_id: binding.operation_id.clone(),
                                record: Some(record),
                            }),
                        )
                    }
                    other => panic!("unexpected startup frame {other:?}"),
                },
                Some(Arc::new(Mutex::new(manager))),
                true,
            ));
            Ok(())
        }));
        if cached {
            runtime.seed_cached_candidate(cached_candidate);
        }
        let core = CoreManager::from_runtime(runtime);
        core.startup_recovering_for_test().unwrap();
        assert_eq!(
            *spawns.lock().unwrap(),
            1,
            "cached={cached}: at most one startup spawn"
        );
        assert_eq!(
            *events.lock().unwrap(),
            vec!["result", "status"],
            "cached={cached}: result must be confirmed before status observation"
        );
        assert_eq!(core.cached().unwrap().revision.as_str(), "21");
    }

    // Failure before status observation retains the original accepted ID and
    // produces no Core start/signal traffic.
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = crate::manager::bootstrap::fixture_app(app_root.path(), "startup-fail");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(
        &paths.root,
        std::os::unix::fs::PermissionsExt::from_mode(0o700),
    )
    .unwrap();
    let selected = startup_candidate(&paths, 42);
    let binding = HandoffBinding {
        request_digest: crate::manager::tests_support::handoff_digest(
            &accepted,
            19,
            &selected.candidate_id,
            &selected.build,
        ),
        operation_id: accepted.clone(),
        accepted_revision: Revision::from_u64(20),
        successor_build: selected.build.clone(),
        manifest_sha256: crate::manager::hash::sha256_reader(
            fs::read(&selected.manifest_path).unwrap().as_slice(),
        )
        .unwrap(),
    };
    let selection = startup_selection(&selected, &binding);
    let selection_path = home.path().join("selection.json");
    fs::write(&selection_path, serde_json::to_vec(&selection).unwrap()).unwrap();
    let script = home.path().join("router");
    fs::write(
        &script,
        format!("#!/bin/sh\ncat '{}'\n", selection_path.display()),
    )
    .unwrap();
    fs::set_permissions(&script, std::os::unix::fs::PermissionsExt::from_mode(0o700)).unwrap();
    let events = Arc::new(Mutex::new(Vec::new()));
    let captured_events = events.clone();
    let result_binding = binding.clone();
    let socket = paths.socket.clone();
    let spawns = Arc::new(Mutex::new(0usize));
    let captured_spawns = spawns.clone();
    let spawned = Arc::new(Mutex::new(None));
    let keep = spawned.clone();
    let runtime = crate::manager::Runtime::with_client(
        paths.clone(),
        home.path().to_path_buf(),
        crate::manager::ManagerClient::new(paths.socket.clone()),
    )
    .with_tools(script, app.clone())
    .with_spawner(Arc::new(move |selection| {
        *captured_spawns.lock().unwrap() += 1;
        let manager = startup_hello(&selection.candidate.build);
        let events = captured_events.clone();
        let binding = result_binding.clone();
        let candidate_id = selection.candidate.candidate_id.clone();
        *keep.lock().unwrap() = Some(Fixture::start_named_at(
            None,
            Some(socket.clone()),
            move |request| match request.method {
                crate::manager::Method::OperationResult => {
                    events.lock().unwrap().push("result");
                    let record = CoordinationResult {
                        method: crate::manager::Method::HandoffManagerV2.as_str().to_owned(),
                        request_digest: binding.request_digest.clone(),
                        expected_revision: Revision::from_u64(19),
                        accepted_revision: binding.accepted_revision.clone(),
                        state: STATE_FAILED.to_owned(),
                        completed_revision: Some(Revision::from_u64(21)),
                        result_code: RESULT_HANDOFF_ABANDONED.to_owned(),
                        binding: CoordinationBinding::Handoff(HandoffOperationBinding {
                            kind: "handoff".into(),
                            candidate_id: candidate_id.clone(),
                            successor_build: binding.successor_build.clone(),
                            manifest_sha256: binding.manifest_sha256.clone(),
                        }),
                        candidate: None,
                    };
                    crate::manager::Reply::success(
                        request.id.clone(),
                        ReplyResult::OperationResult(OperationResult {
                            kind: "operation_result".into(),
                            operation_id: binding.operation_id.clone(),
                            record: Some(record),
                        }),
                    )
                }
                other => panic!("failed startup must not observe {other:?}"),
            },
            Some(Arc::new(Mutex::new(manager))),
            true,
        ));
        Ok(())
    }));
    let core = CoreManager::from_runtime(runtime);
    let error = core.startup_recovering_for_test().unwrap_err();
    assert_eq!(error.request_id, Some(accepted));
    assert_eq!(*spawns.lock().unwrap(), 1);
    assert_eq!(*events.lock().unwrap(), vec!["result"]);
    assert!(core.cached().is_none(), "failed startup observed no status");
}

#[test]
fn identified_action_retains_invocation_id_on_unbound_errors_and_direct_refusals() {
    use crate::manager::tests_support::{status_fixture, Fixture};
    use crate::manager::{ManagerAction, OperationId, ReplyError, Revision};
    let id = OperationId::parse("11111111111111111111111111111111").unwrap();
    let root = tempfile::tempdir().unwrap();
    let core = CoreManager::with_client(crate::manager::ManagerClient::new(
        root.path().join("missing"),
    ));
    let error = core
        .manager_action_with_id(
            ManagerAction::SetAutoPolicy {
                expected_revision: Revision::from_u64(12),
                enabled: false,
            },
            id.clone(),
        )
        .unwrap_err();
    assert_eq!(error.request_id, Some(id.clone()));
    let error = core
        .manager_action_with_id(
            ManagerAction::HandoffManager {
                expected_revision: Revision::from_u64(12),
                candidate_id: "missing".into(),
            },
            id.clone(),
        )
        .unwrap_err();
    assert_eq!(
        error.request_id,
        Some(id.clone()),
        "preflight error identifies B without implying acceptance"
    );
    let frozen_status = status_fixture("status-manual-stop.json");
    let captured = frozen_status.clone();
    let fixture = Fixture::start(move |request| {
        crate::manager::Reply::failure(
            request.id.clone(),
            ReplyError {
                code: "revision_conflict".into(),
                current_status: Some(captured.clone()),
            },
        )
    });
    let core = CoreManager::with_client(fixture.client());
    let reply = core
        .manager_action_with_id(
            ManagerAction::SetAutoPolicy {
                expected_revision: Revision::from_u64(12),
                enabled: false,
            },
            id.clone(),
        )
        .unwrap();
    assert_eq!(reply.id, id);
    assert!(reply.result.is_none());
    assert_eq!(
        reply.error.unwrap().current_status.as_ref(),
        Some(&frozen_status)
    );
}

#[test]
fn identified_action_recovery_preserves_learned_origin_and_frozen_query() {
    use crate::manager::recovery::HandoffBinding;
    use crate::manager::tests_support::{status_fixture, Fixture};
    use crate::manager::{ManagerAction, Method, OperationId, ReplyError, Revision};
    use std::os::unix::fs::PermissionsExt;
    let invocation = OperationId::parse("11111111111111111111111111111111").unwrap();
    let origin = OperationId::parse("22222222222222222222222222222222").unwrap();
    for stage in [
        "invalid_binding",
        "invalid_candidate",
        "candidate_file",
        "spawn",
        "hello",
        "result",
        "query_rejection",
    ] {
        let home = tempfile::tempdir().unwrap();
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        let app_root = tempfile::tempdir().unwrap();
        let (app, _) =
            crate::manager::bootstrap::fixture_app(app_root.path(), "identified-recovery");
        let candidate = startup_candidate(&paths, 80);
        let binding = HandoffBinding {
            operation_id: origin.clone(),
            request_digest: crate::manager::tests_support::handoff_digest(
                &origin,
                19,
                &candidate.candidate_id,
                &candidate.build,
            ),
            accepted_revision: Revision::from_u64(20),
            successor_build: candidate.build.clone(),
            manifest_sha256: crate::manager::hash::sha256_reader(
                fs::read(&candidate.manifest_path).unwrap().as_slice(),
            )
            .unwrap(),
        };
        let mut selection = startup_selection(&candidate, &binding);
        if stage == "invalid_binding" {
            selection["handoff"]
                .as_object_mut()
                .unwrap()
                .remove("request_digest");
        }
        if stage == "invalid_candidate" {
            selection["candidate"] = serde_json::json!(3);
        }
        if stage == "candidate_file" {
            fs::remove_file(&candidate.path).unwrap();
        }
        let selection_path = home.path().join("selection.json");
        fs::write(&selection_path, serde_json::to_vec(&selection).unwrap()).unwrap();
        let script = home.path().join("selector");
        fs::write(
            &script,
            format!("#!/bin/sh\ncat '{}'\n", selection_path.display()),
        )
        .unwrap();
        fs::set_permissions(&script, fs::Permissions::from_mode(0o700)).unwrap();
        let spawned = Arc::new(Mutex::new(None));
        let keep = spawned.clone();
        let spawns = Arc::new(Mutex::new(0usize));
        let captured_spawns = spawns.clone();
        let queries = Arc::new(Mutex::new(Vec::new()));
        let captured_queries = queries.clone();
        let frozen = Arc::new(Mutex::new(None));
        let captured_frozen = frozen.clone();
        let socket = paths.socket.clone();
        let runtime = crate::manager::Runtime::with_client(paths.clone(), home.path().to_path_buf(), crate::manager::ManagerClient::new(socket.clone()))
            .with_tools(script, app)
            .with_spawner(Arc::new(move |selection| {
                *captured_spawns.lock().unwrap() += 1;
                if stage == "spawn" { return Err(ManagerError::new(Code::Io)); }
                let mut hello = startup_hello(&selection.candidate.build);
                if stage == "hello" { hello.manager_build.version = "different".into(); }
                let queries = captured_queries.clone();
                let frozen = captured_frozen.clone();
                *keep.lock().unwrap() = Some(Fixture::start_named_at(None, Some(socket.clone()), move |request| {
                    queries.lock().unwrap().push(request.clone());
                    assert_eq!(request.method, Method::OperationResult, "B must not be submitted");
                    assert!(matches!(&request.payload, crate::manager::Payload::OperationResult(value) if value.operation_id.as_str() == "22222222222222222222222222222222"));
                    let reply = if stage == "query_rejection" {
                        crate::manager::Reply::failure(request.id.clone(), ReplyError { code: "revision_conflict".into(), current_status: Some(status_fixture("status-manual-stop.json")) })
                    } else {
                        // Fully decoded frame with an unrelated result shape is invalid for this query.
                        crate::manager::tests_support::accepted(request)
                    };
                    *frozen.lock().unwrap() = Some(reply.clone());
                    reply
                }, Some(Arc::new(Mutex::new(hello))), true));
                Ok(())
            }));
        let core = CoreManager::from_runtime(runtime);
        let error = core
            .manager_action_with_id(
                ManagerAction::SetAutoPolicy {
                    expected_revision: Revision::from_u64(19),
                    enabled: false,
                },
                invocation.clone(),
            )
            .unwrap_err();
        let expected = if stage == "invalid_binding" {
            &invocation
        } else {
            &origin
        };
        assert_eq!(
            error.request_id.as_ref(),
            Some(expected),
            "stage={stage}: {error:?}"
        );
        if stage == "query_rejection" {
            let reply = frozen.lock().unwrap().clone().unwrap();
            assert_ne!(reply.id, origin);
            assert_ne!(reply.id, invocation);
            assert_eq!(error.frozen_reply.as_deref(), Some(&reply));
            assert_eq!(
                error.frozen_reply.as_ref().unwrap().to_bytes().unwrap(),
                reply.to_bytes().unwrap()
            );
            assert_eq!(
                error.current_status.as_deref(),
                reply.error.as_ref().unwrap().current_status.as_ref()
            );
        }
        let expected_spawns = usize::from(!matches!(
            stage,
            "invalid_binding" | "invalid_candidate" | "candidate_file"
        ));
        assert_eq!(*spawns.lock().unwrap(), expected_spawns, "stage={stage}");
        let queries = queries.lock().unwrap();
        assert_eq!(
            queries.len(),
            usize::from(matches!(stage, "result" | "query_rejection")),
            "stage={stage}"
        );
        assert!(queries.iter().all(|r| r.id != invocation));
    }
}

#[test]
fn identified_action_fresh_handoff_preserves_supplied_id_through_accepted_and_reply() {
    use crate::manager::coordination::{
        CoordinationBinding, CoordinationResult, HandoffOperationBinding, OperationResult,
        RESULT_HANDOFF_COMPLETED, STATE_COMPLETED,
    };
    use crate::manager::tests_support::{status as status_reply, Fixture};
    use crate::manager::{ManagerAction, Method, OperationId, Revision};
    let home = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    let candidate = startup_candidate(&paths, 81);
    let manifest_sha256 =
        crate::manager::hash::sha256_reader(fs::read(&candidate.manifest_path).unwrap().as_slice())
            .unwrap();
    let id = OperationId::parse("11111111111111111111111111111111").unwrap();
    let observed_handoff = Arc::new(Mutex::new(None::<crate::manager::Request>));
    let captured = observed_handoff.clone();
    let manager = startup_hello(&candidate.build);
    let candidate_id = candidate.candidate_id.clone();
    let fixture = Fixture::start_dynamic(
        move |request| match request.method {
            Method::Status => {
                let mut value = status();
                value.revision = Revision::from_u64(if captured.lock().unwrap().is_some() {
                    12
                } else {
                    10
                });
                value.manager_build = candidate.build.clone();
                value.manual_stop = None;
                value.core = crate::manager::CoreStatus {
                    state: "absent".into(),
                    identity: None,
                    build: None,
                };
                value.launch_target = None;
                value.candidate = None;
                value.job = None;
                value.recent_commands.clear();
                status_reply(request, value)
            }
            Method::HandoffManagerV2 => {
                *captured.lock().unwrap() = Some(request.clone());
                crate::manager::Reply::success(
                    request.id.clone(),
                    ReplyResult::Accepted(crate::manager::CommandAccepted {
                        kind: "accepted".into(),
                        operation_id: request.id.clone(),
                        accepted_revision: Revision::from_u64(11),
                    }),
                )
            }
            Method::OperationResult => {
                let submitted = captured.lock().unwrap().clone().unwrap();
                assert!(
                    matches!(&request.payload, crate::manager::Payload::OperationResult(value) if value.operation_id == submitted.id)
                );
                crate::manager::Reply::success(
                    request.id.clone(),
                    ReplyResult::OperationResult(OperationResult {
                        kind: "operation_result".into(),
                        operation_id: submitted.id.clone(),
                        record: Some(CoordinationResult {
                            method: Method::HandoffManagerV2.as_str().into(),
                            request_digest: submitted.coordination_digest().unwrap(),
                            expected_revision: Revision::from_u64(10),
                            accepted_revision: Revision::from_u64(11),
                            state: STATE_COMPLETED.into(),
                            completed_revision: Some(Revision::from_u64(12)),
                            result_code: RESULT_HANDOFF_COMPLETED.into(),
                            binding: CoordinationBinding::Handoff(HandoffOperationBinding {
                                kind: "handoff".into(),
                                candidate_id: candidate.candidate_id.clone(),
                                successor_build: candidate.build.clone(),
                                manifest_sha256: manifest_sha256.clone(),
                            }),
                            candidate: None,
                        }),
                    }),
                )
            }
            other => panic!("unexpected request {other:?}"),
        },
        Arc::new(Mutex::new(manager)),
    );
    let runtime =
        crate::manager::Runtime::with_client(paths, home.path().to_path_buf(), fixture.client());
    let core = CoreManager::from_runtime(runtime);
    let reply = core
        .manager_action_with_id(
            ManagerAction::HandoffManager {
                expected_revision: Revision::from_u64(10),
                candidate_id,
            },
            id.clone(),
        )
        .unwrap();
    assert_eq!(reply.id, id);
    assert!(matches!(reply.result, Some(ReplyResult::Accepted(value)) if value.operation_id == id));
    assert_eq!(observed_handoff.lock().unwrap().as_ref().unwrap().id, id);
    assert_eq!(
        fixture
            .requests()
            .iter()
            .filter(|r| r.method == Method::HandoffManagerV2)
            .count(),
        1
    );
}

#[test]
fn identified_action_rejects_unrelated_accepted_operation_without_retargeting() {
    use crate::manager::tests_support::{accepted, Fixture};
    use crate::manager::{ManagerAction, OperationId, Revision};
    let id = OperationId::parse("11111111111111111111111111111111").unwrap();
    let fixture = Fixture::start(|request| {
        let mut reply = accepted(request);
        if let Some(ReplyResult::Accepted(value)) = &mut reply.result {
            value.operation_id = OperationId::parse("22222222222222222222222222222222").unwrap();
        }
        reply
    });
    let error = CoreManager::with_client(fixture.client())
        .manager_action_with_id(
            ManagerAction::SetAutoPolicy {
                expected_revision: Revision::from_u64(12),
                enabled: false,
            },
            id.clone(),
        )
        .unwrap_err();
    assert_eq!(error.code, Code::Protocol);
    assert_eq!(error.request_id, Some(id));
    assert_eq!(
        fixture.requests().len(),
        1,
        "unrelated acceptance must not cause a query/replay"
    );
}

#[test]
fn identified_action_configure_target_preserves_supplied_id_and_private_target() {
    use crate::manager::tests_support::{accepted, status as status_reply, Fixture};
    use crate::manager::{ManagerAction, Method, OperationId, Payload, Revision};
    let id = OperationId::parse("11111111111111111111111111111111").unwrap();
    let root = tempfile::tempdir().unwrap();
    let config_path = root
        .path()
        .join("config.toml")
        .to_string_lossy()
        .into_owned();
    let state_dir = root.path().join("state").to_string_lossy().into_owned();
    let fixture = Fixture::start(|request| match request.method {
        Method::Status => {
            let mut value = status();
            value.core = crate::manager::CoreStatus {
                state: "absent".into(),
                identity: None,
                build: None,
            };
            value.manual_stop = None;
            status_reply(request, value)
        }
        Method::ConfigureTarget => accepted(request),
        other => panic!("unexpected request {other:?}"),
    });
    let reply = CoreManager::with_client(fixture.client())
        .manager_action_with_id(
            ManagerAction::ConfigureTarget {
                expected_revision: Revision::from_u64(12),
                config_path: config_path.clone(),
                state_dir: state_dir.clone(),
                source: "custom".into(),
                candidate_id: "captured".into(),
            },
            id.clone(),
        )
        .unwrap();
    assert_eq!(reply.id, id);
    assert!(matches!(reply.result, Some(ReplyResult::Accepted(value)) if value.operation_id == id));
    let request = fixture
        .requests()
        .into_iter()
        .find(|r| r.method == Method::ConfigureTarget)
        .unwrap();
    assert_eq!(request.id, id);
    assert!(
        matches!(request.payload, Payload::ConfigureTarget { config_path: config, state_dir: state, source, candidate_id } if config == config_path && state == state_dir && source == "custom" && candidate_id == "captured")
    );
}

struct ProofHarness {
    home: tempfile::TempDir,
    core: Arc<CoreManager>,
    store: Arc<SettingsStore>,
    manager: crate::manager::tests_support::Fixture,
    current: Arc<Mutex<ManagerStatus>>,
    lock: fs::File,
    listener: std::net::TcpListener,
    delays: Arc<Mutex<std::collections::VecDeque<Duration>>>,
}

impl ProofHarness {
    fn new() -> Self {
        use std::os::{fd::AsRawFd, unix::fs::PermissionsExt};
        let home = tempfile::tempdir().unwrap();
        let base = crate::paths::data_root(home.path());
        fs::create_dir_all(base.join("state")).unwrap();
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        fs::write(
            base.join("config.toml"),
            format!(
                "schema_version=4\n[server]\ncontrol_addr='{}'\n",
                listener.local_addr().unwrap()
            ),
        )
        .unwrap();
        fs::write(base.join("state/control-token"), "A".repeat(43)).unwrap();
        fs::set_permissions(
            base.join("state/control-token"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        let mut current = status();
        current.manual_stop = None;
        current.launch_target.as_mut().unwrap().config_path =
            base.join("config.toml").to_string_lossy().into_owned();
        current.launch_target.as_mut().unwrap().state_dir =
            base.join("state").to_string_lossy().into_owned();
        fs::write(base.join("instance.json"),serde_json::to_vec(&serde_json::json!({
            "pid":123,"started_at":1700000000000u64,"version":"0.1.0","commit":"a".repeat(40),
            "control_addr":listener.local_addr().unwrap().to_string(),"data_addr":"127.0.0.1:19876",
            "state_dir":base.join("state"),"test":false
        })).unwrap()).unwrap();
        fs::set_permissions(
            base.join("instance.json"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        let lock = fs::OpenOptions::new()
            .create_new(true)
            .read(true)
            .write(true)
            .mode(0o600)
            .open(base.join("instance.lock"))
            .unwrap();
        assert_eq!(unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_EX) }, 0);
        let current = Arc::new(Mutex::new(current));
        let capture = current.clone();
        let delays = Arc::new(Mutex::new(std::collections::VecDeque::<Duration>::new()));
        let captured_delays = delays.clone();
        let manager = crate::manager::tests_support::Fixture::start(move |request| {
            if request.method == crate::manager::Method::ForceStop {
                return crate::manager::tests_support::accepted(request);
            }
            assert_eq!(
                request.method,
                crate::manager::Method::Status,
                "proof never submits mutation/recovery"
            );
            let delay = captured_delays
                .lock()
                .unwrap()
                .pop_front()
                .unwrap_or_default();
            std::thread::sleep(delay);
            crate::manager::tests_support::status(request, capture.lock().unwrap().clone())
        });
        let core = Arc::new(CoreManager::with_client(manager.client()));
        let store = Arc::new(SettingsStore::new(
            home.path().into(),
            home.path().join("gui"),
            core.clone(),
        ));
        Self {
            home,
            core,
            store,
            manager,
            current,
            lock,
            listener,
            delays,
        }
    }

    fn serve(
        &self,
        body: String,
        status: u16,
        header_delay: Duration,
        body_delay: Duration,
    ) -> std::thread::JoinHandle<Option<String>> {
        self.serve_with_gate(body, status, header_delay, body_delay, None)
    }
    fn serve_with_gate(
        &self,
        body: String,
        status: u16,
        header_delay: Duration,
        body_delay: Duration,
        gate: Option<(std::sync::mpsc::Sender<()>, std::sync::mpsc::Receiver<()>)>,
    ) -> std::thread::JoinHandle<Option<String>> {
        use std::io::{Read, Write};
        let listener = self.listener.try_clone().unwrap();
        listener.set_nonblocking(true).unwrap();
        std::thread::spawn(move || {
            let start = Instant::now();
            let mut stream = loop {
                match listener.accept() {
                    Ok((s, _)) => break s,
                    Err(e)
                        if e.kind() == std::io::ErrorKind::WouldBlock
                            && start.elapsed() < Duration::from_secs(2) =>
                    {
                        std::thread::sleep(Duration::from_millis(2))
                    }
                    Err(_) => return None,
                }
            };
            stream.set_nonblocking(false).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            let mut request = Vec::new();
            let mut byte = [0; 1];
            while !request.ends_with(b"\r\n\r\n") {
                if stream.read_exact(&mut byte).is_err() {
                    return None;
                }
                request.push(byte[0]);
            }
            if let Some((entered, release)) = gate {
                entered.send(()).unwrap();
                release.recv_timeout(Duration::from_secs(2)).unwrap();
            }
            std::thread::sleep(header_delay);
            let _=write!(stream,"HTTP/1.1 {status} Test\r\nContent-Length: {}\r\nLocation: http://127.0.0.1:19999/fallback\r\nConnection: close\r\n\r\n",body.len());
            std::thread::sleep(body_delay);
            let _ = stream.write_all(body.as_bytes());
            Some(String::from_utf8(request).unwrap())
        })
    }
    fn proof(&self, budget: Duration) -> crate::manager::ManagerSnapshot {
        tauri::async_runtime::block_on(
            self.core
                .proof_snapshot(self.store.clone(), Instant::now() + budget),
        )
    }
}

#[test]
fn native_proof_registered_stable_older_core_and_nullable_failures() {
    let stable = crate::services::tests::lifecycle_fixture();
    let mut cases = vec![(stable.clone(), true)];
    for key in ["operation_id", "activated_operation_id"] {
        let mut omitted = stable.clone();
        omitted.as_object_mut().unwrap().remove(key);
        cases.push((omitted, false));
        for bad in [
            serde_json::json!(""),
            serde_json::json!("A".repeat(32)),
            serde_json::json!(1),
            serde_json::json!(true),
            serde_json::json!("1".repeat(31)),
        ] {
            let mut value = stable.clone();
            value[key] = bad;
            cases.push((value, false));
        }
    }
    for (body, valid) in cases {
        let h = ProofHarness::new();
        let server = h.serve(body.to_string(), 200, Duration::ZERO, Duration::ZERO);
        let snapshot = h.proof(Duration::from_secs(3));
        let request = server.join().unwrap();
        let value = serde_json::to_value(snapshot).unwrap();
        if valid {
            if let Ok(directory) = std::env::var("NATIVE_PROOF_EVIDENCE_DIR") {
                let directory = std::path::PathBuf::from(directory);
                fs::create_dir_all(&directory).unwrap();
                let input = serde_json::to_vec_pretty(&body).unwrap();
                let output = serde_json::to_vec_pretty(&value).unwrap();
                fs::write(
                    directory.join("older-core-both-null-lifecycle.json"),
                    &input,
                )
                .unwrap();
                fs::write(
                    directory.join("actual-native-manager-snapshot.json"),
                    &output,
                )
                .unwrap();
                let observed = h.current.lock().unwrap().clone();
                fs::write(directory.join("provenance.json"),serde_json::to_vec_pretty(&serde_json::json!({
                    "synthetic":true,"producer":"actual native proof_snapshot full verifier",
                    "lifecycle_sha256":crate::manager::hash::sha256_reader(input.as_slice()).unwrap(),
                    "snapshot_sha256":crate::manager::hash::sha256_reader(output.as_slice()).unwrap(),
                    "full_build":observed.core.build,
                    "target":observed.launch_target
                })).unwrap()).unwrap();
            }
        }
        assert_eq!(
            value["native_seam"]["compatibility"]["kind"].as_str(),
            if valid {
                Some("verified_contract")
            } else {
                None
            },
            "full verifier: {body}"
        );
        let request = request.expect("one lifecycle GET");
        assert!(request.starts_with("GET /api/v3/core/lifecycle HTTP/1.1\r\n"));
        assert!(request
            .to_lowercase()
            .contains(&format!("authorization: bearer {}", "A".repeat(43)).to_lowercase()));
        assert!(!h.home.path().join("gui/settings.json").exists());
        assert!(h
            .manager
            .requests()
            .iter()
            .all(|r| r.method == crate::manager::Method::Status));
    }
}

#[test]
fn native_proof_heartbeats_carry_original_expiry_and_exact_binding() {
    let h = ProofHarness::new();
    let server = h.serve(
        crate::services::tests::lifecycle_fixture().to_string(),
        200,
        Duration::ZERO,
        Duration::ZERO,
    );
    let deadline = Instant::now() + Duration::from_millis(200);
    let initial = tauri::async_runtime::block_on(h.core.proof_snapshot(h.store.clone(), deadline));
    server.join().unwrap();
    let proof = initial
        .native_seam
        .compatibility
        .clone()
        .expect("stable proof");
    let heartbeat = h.core.manager_snapshot();
    assert_eq!(heartbeat.native_seam.compatibility, Some(proof.clone()));
    assert_ne!(initial.native_seam.sequence, heartbeat.native_seam.sequence);
    assert_eq!(
        h.core
            .publication
            .lock()
            .unwrap()
            .proof
            .as_ref()
            .unwrap()
            .expires,
        deadline
    );
    assert!(crate::manager::OperationId::parse(&heartbeat.native_seam.epoch).is_ok());
    assert!(crate::manager::Revision::parse(&heartbeat.native_seam.sequence).is_ok());
    std::thread::sleep(
        deadline.saturating_duration_since(Instant::now()) + Duration::from_millis(10),
    );
    assert!(h
        .core
        .manager_snapshot()
        .native_seam
        .compatibility
        .is_none());
    assert_eq!(
        h.manager.requests().len(),
        4,
        "two proof reads and two diagnostics, never heartbeat HTTP"
    );
}

#[test]
fn native_proof_provenance_rejects_before_http_without_effects() {
    use std::os::{
        fd::AsRawFd,
        unix::fs::{symlink, PermissionsExt},
    };
    for cause in [
        "unheld_lock",
        "instance_symlink",
        "instance_mode",
        "token_missing",
        "token_symlink",
        "target_path",
        "state_path",
        "identity",
        "address",
    ] {
        let h = ProofHarness::new();
        let base = crate::paths::data_root(h.home.path());
        match cause {
            "unheld_lock" => {
                assert_eq!(unsafe { libc::flock(h.lock.as_raw_fd(), libc::LOCK_UN) }, 0);
            }
            "instance_symlink" => {
                fs::rename(base.join("instance.json"), base.join("real-instance")).unwrap();
                symlink(base.join("real-instance"), base.join("instance.json")).unwrap();
            }
            "instance_mode" => fs::set_permissions(
                base.join("instance.json"),
                fs::Permissions::from_mode(0o644),
            )
            .unwrap(),
            "token_missing" => fs::remove_file(base.join("state/control-token")).unwrap(),
            "token_symlink" => {
                fs::rename(
                    base.join("state/control-token"),
                    base.join("state/real-token"),
                )
                .unwrap();
                symlink(
                    base.join("state/real-token"),
                    base.join("state/control-token"),
                )
                .unwrap();
            }
            "target_path" => {
                h.current
                    .lock()
                    .unwrap()
                    .launch_target
                    .as_mut()
                    .unwrap()
                    .config_path = "/different/config".into()
            }
            "state_path" | "identity" | "address" => {
                let mut value: serde_json::Value =
                    serde_json::from_slice(&fs::read(base.join("instance.json")).unwrap()).unwrap();
                match cause {
                    "state_path" => value["state_dir"] = serde_json::json!("/other/state"),
                    "identity" => value["pid"] = serde_json::json!(124),
                    _ => value["control_addr"] = serde_json::json!("127.0.0.1:019876"),
                }
                fs::write(
                    base.join("instance.json"),
                    serde_json::to_vec(&value).unwrap(),
                )
                .unwrap();
            }
            _ => unreachable!(),
        }
        let snapshot = h.proof(Duration::from_secs(3));
        assert!(snapshot.native_seam.compatibility.is_none(), "{cause}");
        h.listener.set_nonblocking(true).unwrap();
        assert_eq!(
            h.listener.accept().unwrap_err().kind(),
            std::io::ErrorKind::WouldBlock,
            "{cause}: no HTTP fallback"
        );
        assert!(h
            .manager
            .requests()
            .iter()
            .all(|r| r.method == crate::manager::Method::Status));
    }
}

#[test]
fn native_proof_http_rejects_redirect_oversize_truncated_unknown_and_contract_mismatch() {
    let stable = crate::services::tests::lifecycle_fixture();
    let mut cases = vec![
        (302, stable.to_string()),
        (404, stable.to_string()),
        (200, " ".repeat(65537)),
        (200, "{".into()),
    ];
    for cause in ["contract", "full_build", "identity", "unknown", "nested"] {
        let mut value = stable.clone();
        match cause {
            "contract" => value["control_contract"]["snapshot"] = serde_json::json!("snapshot-v4"),
            "full_build" => value["build"]["code_sha256"] = serde_json::json!("d".repeat(64)),
            "identity" => value["identity"]["pid"] = serde_json::json!(124),
            "unknown" => value["extra"] = serde_json::json!(1),
            _ => value["formats"]["migration_ledger_sha256"] = serde_json::json!("bad"),
        };
        cases.push((200, value.to_string()));
    }
    cases.push((
        200,
        stable
            .to_string()
            .replacen("\"protocol\":1", "\"protocol\":1,\"protocol\":1", 1),
    ));
    for (code, body) in cases {
        let h = ProofHarness::new();
        let server = h.serve(body, code, Duration::ZERO, Duration::ZERO);
        assert!(h
            .proof(Duration::from_secs(3))
            .native_seam
            .compatibility
            .is_none());
        server.join().unwrap().expect("one request");
        h.listener.set_nonblocking(true).unwrap();
        assert!(h.listener.accept().is_err(), "no redirect/fallback/retry");
    }
}

#[test]
fn native_proof_equal_diagnostics_do_not_starve_but_changed_bindings_defeat_worker() {
    for changed in [
        "equal",
        "revision",
        "target",
        "build",
        "build_digest",
        "identity",
        "manager_build",
        "force",
        "disconnect",
        "token",
        "registration",
    ] {
        let h = ProofHarness::new();
        let (entered, seen) = std::sync::mpsc::channel();
        let (release, wait) = std::sync::mpsc::channel();
        let server = h.serve_with_gate(
            crate::services::tests::lifecycle_fixture().to_string(),
            200,
            Duration::ZERO,
            Duration::ZERO,
            Some((entered, wait)),
        );
        let core = h.core.clone();
        let store = h.store.clone();
        let pending = std::thread::spawn(move || {
            tauri::async_runtime::block_on(
                core.proof_snapshot(store, Instant::now() + Duration::from_secs(3)),
            )
        });
        seen.recv_timeout(Duration::from_secs(1)).unwrap();
        match changed {
            "revision" => h.current.lock().unwrap().revision = Revision::from_u64(9007199254740994),
            "target" => {
                h.current
                    .lock()
                    .unwrap()
                    .launch_target
                    .as_mut()
                    .unwrap()
                    .candidate_id = "another".into()
            }
            "build" => {
                h.current
                    .lock()
                    .unwrap()
                    .core
                    .build
                    .as_mut()
                    .unwrap()
                    .version = "0.1.1".into()
            }
            "build_digest" => {
                h.current
                    .lock()
                    .unwrap()
                    .core
                    .build
                    .as_mut()
                    .unwrap()
                    .code_sha256 = "d".repeat(64)
            }
            "identity" => {
                h.current
                    .lock()
                    .unwrap()
                    .core
                    .identity
                    .as_mut()
                    .unwrap()
                    .pid = 124
            }
            "manager_build" => h.current.lock().unwrap().manager_build.version = "0.1.1".into(),
            "force" => h.current.lock().unwrap().manual_stop = status().manual_stop,
            "disconnect" => h.core.remember_error(Code::ConnectFailed),
            "token" => {
                fs::write(
                    h.home
                        .path()
                        .join("Library/Application Support/Sluice/state/control-token"),
                    "B".repeat(43),
                )
                .unwrap();
            }
            "registration" => {
                let path = h
                    .home
                    .path()
                    .join("Library/Application Support/Sluice/instance.json");
                let mut value: serde_json::Value =
                    serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
                value["pid"] = serde_json::json!(124);
                fs::write(path, serde_json::to_vec(&value).unwrap()).unwrap();
            }
            _ => {}
        }
        let diagnostic = h.core.manager_snapshot();
        assert!(diagnostic.connected);
        release.send(()).unwrap();
        let result = pending.join().unwrap();
        server.join().unwrap();
        assert_eq!(
            result.native_seam.compatibility.is_some(),
            changed == "equal",
            "{changed}"
        );
        if changed != "equal" {
            assert!(
                h.core.publication.lock().unwrap().proof.is_none(),
                "{changed}: no late cache"
            );
        }
        if [
            "revision",
            "target",
            "build",
            "build_digest",
            "identity",
            "manager_build",
            "force",
        ]
        .contains(&changed)
        {
            assert_eq!(
                result.status.as_ref().unwrap(),
                &*h.current.lock().unwrap(),
                "newest diagnostic survives"
            );
        }
    }
}

#[test]
fn native_proof_stalled_http_keeps_diagnostics_and_matching_force_independent() {
    let h = ProofHarness::new();
    h.current.lock().unwrap().manual_stop = status().manual_stop;
    let (entered, seen) = std::sync::mpsc::channel();
    let (release, wait) = std::sync::mpsc::channel();
    let server = h.serve_with_gate(
        crate::services::tests::lifecycle_fixture().to_string(),
        200,
        Duration::ZERO,
        Duration::ZERO,
        Some((entered, wait)),
    );
    let core = h.core.clone();
    let store = h.store.clone();
    let pending = std::thread::spawn(move || {
        tauri::async_runtime::block_on(
            core.proof_snapshot(store, Instant::now() + Duration::from_secs(3)),
        )
    });
    seen.recv_timeout(Duration::from_secs(1)).unwrap();
    let started = Instant::now();
    let diagnostic = h.core.manager_snapshot();
    assert!(diagnostic.connected);
    assert_eq!(
        diagnostic
            .status
            .as_ref()
            .unwrap()
            .manual_stop
            .as_ref()
            .unwrap()
            .force
            .kind,
        "eligible"
    );
    let target = crate::manager::ForceStopTarget::new(
        status().revision,
        status().core.identity.unwrap(),
        OperationId::parse("22222222222222222222222222222222").unwrap(),
    )
    .unwrap();
    let force_id = OperationId::parse("11111111111111111111111111111111").unwrap();
    let reply = h.core.force_stop(target, force_id.clone()).unwrap();
    assert_eq!(reply.id, force_id);
    assert!(reply.error.is_none());
    assert!(
        started.elapsed() < Duration::from_millis(250),
        "proof HTTP never locks diagnostics/force"
    );
    release.send(()).unwrap();
    pending.join().unwrap();
    server.join().unwrap();
}

#[test]
fn native_proof_busy_admission_never_queues_or_does_io_and_expired_work_is_inert() {
    let h = ProofHarness::new();
    let permit = h.core.proof_admission.clone().try_acquire_owned().unwrap();
    let started = Instant::now();
    for _ in 0..40 {
        assert!(h
            .proof(Duration::from_secs(3))
            .native_seam
            .compatibility
            .is_none());
    }
    assert!(started.elapsed() < Duration::from_millis(200));
    assert!(h.manager.requests().is_empty());
    drop(permit);
    assert!(h.proof(Duration::ZERO).native_seam.compatibility.is_none());
    std::thread::sleep(Duration::from_millis(30));
    assert!(h.manager.requests().is_empty());
    h.listener.set_nonblocking(true).unwrap();
    assert!(h.listener.accept().is_err());
}

#[test]
fn native_proof_outer_deadline_retains_permit_until_blocked_worker_unwinds() {
    let h = ProofHarness::new();
    let permit = h.core.proof_admission.clone().try_acquire_owned().unwrap();
    let (entered, seen) = std::sync::mpsc::channel();
    let (release, wait) = std::sync::mpsc::channel();
    let core = h.core.clone();
    let started = Instant::now();
    let pending = std::thread::spawn(move || {
        tauri::async_runtime::block_on(core.bounded_proof_worker(
            Instant::now() + Duration::from_millis(80),
            permit,
            move || {
                entered.send(()).unwrap();
                wait.recv().unwrap();
                None
            },
        ))
    });
    seen.recv_timeout(Duration::from_secs(1)).unwrap();
    let result = pending.join().unwrap();
    assert!(result.native_seam.compatibility.is_none());
    assert!(started.elapsed() < Duration::from_millis(250));
    assert!(h.core.proof_admission.clone().try_acquire_owned().is_err());
    let sequence = h.core.publication.lock().unwrap().sequence;
    for _ in 0..10 {
        assert!(h
            .proof(Duration::from_secs(3))
            .native_seam
            .compatibility
            .is_none());
    }
    let after_busy = h.core.publication.lock().unwrap().sequence;
    assert!(after_busy > sequence);
    release.send(()).unwrap();
    let end = Instant::now() + Duration::from_secs(1);
    while h.core.proof_admission.available_permits() == 0 && Instant::now() < end {
        std::thread::sleep(Duration::from_millis(2));
    }
    assert_eq!(h.core.proof_admission.available_permits(), 1);
    assert_eq!(
        h.core.publication.lock().unwrap().sequence,
        after_busy,
        "worker never publishes late"
    );
    let touched = Arc::new(AtomicBool::new(false));
    let captured = touched.clone();
    let permit = h.core.proof_admission.clone().try_acquire_owned().unwrap();
    tauri::async_runtime::block_on(h.core.bounded_proof_worker(
        Instant::now(),
        permit,
        move || {
            captured.store(true, Ordering::SeqCst);
            None
        },
    ));
    std::thread::sleep(Duration::from_millis(20));
    assert!(
        !touched.load(Ordering::SeqCst),
        "expired scheduled work performs no IO"
    );
}

#[test]
fn native_proof_absolute_http_and_total_ipc_budgets_do_not_sum() {
    for (phase, first, header, body, second, budget) in [
        ("ipc1", 180, 0, 0, 0, 60),
        ("headers", 0, 180, 0, 0, 60),
        ("body", 0, 0, 180, 0, 60),
        ("ipc2", 0, 0, 0, 180, 60),
        ("combined", 60, 0, 60, 120, 170),
        ("http_absolute", 0, 600, 600, 0, 3000),
    ] {
        let h = ProofHarness::new();
        h.delays
            .lock()
            .unwrap()
            .extend([Duration::from_millis(first), Duration::from_millis(second)]);
        let server = if phase == "ipc1" {
            None
        } else {
            Some(h.serve(
                crate::services::tests::lifecycle_fixture().to_string(),
                200,
                Duration::from_millis(header),
                Duration::from_millis(body),
            ))
        };
        let start = Instant::now();
        let snapshot = h.proof(Duration::from_millis(budget));
        let elapsed = start.elapsed();
        assert!(snapshot.native_seam.compatibility.is_none(), "{phase}");
        let limit = if phase == "http_absolute" {
            1300
        } else {
            budget + 180
        };
        assert!(
            elapsed < Duration::from_millis(limit),
            "{phase}: {elapsed:?}"
        );
        let seq = h.core.publication.lock().unwrap().sequence;
        if let Some(server) = server {
            server.join().unwrap();
        } else {
            std::thread::sleep(Duration::from_millis(190));
        }
        assert!(
            h.core.publication.lock().unwrap().proof.is_none(),
            "{phase}: no late cache"
        );
        assert_eq!(
            h.core.publication.lock().unwrap().sequence,
            seq,
            "{phase}: no late publication"
        );
    }
}

#[test]
fn native_proof_sequence_overflow_never_wraps_or_preserves_connected_authority() {
    let h = ProofHarness::new();
    h.core.publication.lock().unwrap().sequence = u64::MAX;
    let snapshot = h.core.manager_snapshot();
    assert_eq!(snapshot.native_seam.sequence, u64::MAX.to_string());
    assert!(snapshot.native_seam.compatibility.is_none());
    assert!(!snapshot.connected);
    assert!(!snapshot.core.connected);
    assert_eq!(snapshot.core.kind, "unknown");
}

#[test]
fn native_proof_chunked_body_bound_and_truncated_declared_body_fail_closed() {
    use std::io::{Read, Write};
    for chunked in [true, false] {
        let h = ProofHarness::new();
        let listener = h.listener.try_clone().unwrap();
        let server = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            stream.set_nonblocking(false).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            let mut request = Vec::new();
            let mut byte = [0; 1];
            while !request.ends_with(b"\r\n\r\n") {
                stream.read_exact(&mut byte).unwrap();
                request.push(byte[0]);
            }
            if chunked {
                let _ = stream.write_all(
                    b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n",
                );
                for _ in 0..5 {
                    if write!(stream, "4000\r\n{}\r\n", " ".repeat(16384)).is_err() {
                        break;
                    }
                }
                let _ = stream.write_all(b"0\r\n\r\n");
            } else {
                let body = crate::services::tests::lifecycle_fixture().to_string();
                let _ = write!(
                    stream,
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    body.len() + 100,
                    body
                );
            }
        });
        assert!(h
            .proof(Duration::from_secs(3))
            .native_seam
            .compatibility
            .is_none());
        server.join().unwrap();
    }
}

fn assert_stale_proof_is_display_only(snapshot: &crate::manager::ManagerSnapshot) {
    assert!(
        !snapshot.connected,
        "cached manager facts cannot authorize force"
    );
    assert!(!snapshot.core.connected);
    assert_eq!(snapshot.core.kind, "unknown");
    assert!(snapshot.native_seam.compatibility.is_none());
    assert_eq!(
        snapshot
            .status
            .as_ref()
            .unwrap()
            .manual_stop
            .as_ref()
            .unwrap()
            .force
            .kind,
        "eligible",
        "the old status may remain visible only behind disconnected/unknown"
    );
}

fn stale_proof_after_ordinary_observation_without_wrapper(disconnect: bool) {
    let h = ProofHarness::new();
    h.current.lock().unwrap().manual_stop = status().manual_stop;
    let published = h.core.manager_snapshot();
    assert!(published.connected && published.core.connected);
    assert_eq!(
        published
            .status
            .as_ref()
            .unwrap()
            .manual_stop
            .as_ref()
            .unwrap()
            .force
            .kind,
        "eligible"
    );
    let (entered, seen) = std::sync::mpsc::channel();
    let (release, wait) = std::sync::mpsc::channel();
    let server = h.serve_with_gate(
        crate::services::tests::lifecycle_fixture().to_string(),
        200,
        Duration::ZERO,
        Duration::ZERO,
        Some((entered, wait)),
    );
    let core = h.core.clone();
    let store = h.store.clone();
    let pending = std::thread::spawn(move || {
        tauri::async_runtime::block_on(
            core.proof_snapshot(store, Instant::now() + Duration::from_secs(3)),
        )
    });
    seen.recv_timeout(Duration::from_secs(1)).unwrap();
    let core = h.core.clone();
    let current = h.current.clone();
    if disconnect {
        drop(h.manager);
        assert!(
            core.status().is_err(),
            "ordinary failed status remembers disconnection"
        );
    } else {
        current
            .lock()
            .unwrap()
            .launch_target
            .as_mut()
            .unwrap()
            .candidate_id = "changed-target".into();
        let observed = core.status().unwrap();
        assert_eq!(
            observed.launch_target.as_ref().unwrap().candidate_id,
            "changed-target"
        );
    }
    let (generation, binding, cached) = {
        let publication = core.publication.lock().unwrap();
        assert_eq!(
            publication.latest.as_ref(),
            Some(&published),
            "no fresh wrapper intervened"
        );
        assert_eq!(
            publication.sequence.to_string(),
            published.native_seam.sequence
        );
        (
            publication.generation,
            publication.binding.clone(),
            core.cached(),
        )
    };
    release.send(()).unwrap();
    let result = pending.join().unwrap();
    server.join().unwrap().expect("one captured lifecycle GET");
    assert_stale_proof_is_display_only(&result);
    assert_eq!(result.native_seam.sequence, published.native_seam.sequence);
    let publication = core.publication.lock().unwrap();
    assert_eq!(
        publication.latest.as_ref(),
        Some(&published),
        "old worker never publishes a replacement wrapper/event"
    );
    assert_eq!(
        publication.sequence.to_string(),
        published.native_seam.sequence
    );
    assert_eq!(publication.generation, generation);
    assert!(publication.binding == binding);
    assert!(publication.proof.is_none());
    assert_eq!(
        core.cached(),
        cached,
        "old worker cannot overwrite ordinary status memory"
    );
}

#[test]
fn native_proof_stale_cached_eligible_latest_after_known_disconnect_is_display_only() {
    stale_proof_after_ordinary_observation_without_wrapper(true);
}

#[test]
fn native_proof_stale_cached_eligible_latest_after_changed_binding_is_display_only() {
    stale_proof_after_ordinary_observation_without_wrapper(false);
}

#[test]
fn native_proof_stale_cached_eligible_latest_after_expiry_is_display_only_without_publication() {
    let h = ProofHarness::new();
    h.current.lock().unwrap().manual_stop = status().manual_stop;
    let published = h.core.manager_snapshot();
    assert!(published.connected && published.core.connected);
    let generation = h.core.publication.lock().unwrap().generation;
    let result = h.core.publish_observation(
        Ok(published.status.clone().unwrap()),
        None,
        false,
        Some((Instant::now(), generation)),
    );
    assert_stale_proof_is_display_only(&result);
    assert_eq!(result.native_seam.sequence, published.native_seam.sequence);
    {
        let publication = h.core.publication.lock().unwrap();
        assert_eq!(publication.latest.as_ref(), Some(&published));
        assert_eq!(
            publication.generation, generation,
            "expiry needs no binding change to make cached facts stale"
        );
        assert_eq!(
            publication.sequence.to_string(),
            published.native_seam.sequence
        );
    }
    // A caller whose own D has elapsed also has only the old connected cache.
    // Its existing ordered no-proof timeout diagnostic must stay disconnected;
    // the expired queued worker must do no I/O or later publication.
    let requests = h.manager.requests().len();
    let caller = h.proof(Duration::ZERO);
    assert_stale_proof_is_display_only(&caller);
    let sequence = h.core.publication.lock().unwrap().sequence;
    let end = Instant::now() + Duration::from_secs(1);
    while h.core.proof_admission.available_permits() == 0 && Instant::now() < end {
        std::thread::sleep(Duration::from_millis(2));
    }
    assert_eq!(h.core.proof_admission.available_permits(), 1);
    assert_eq!(h.core.publication.lock().unwrap().sequence, sequence);
    assert_eq!(h.manager.requests().len(), requests);
}

#[test]
fn app_source_getter_uses_runtime_capture_without_observation_or_filesystem_read() {
    use crate::settings::CoreOwnership;
    let home = tempfile::tempdir().unwrap();
    let app = home.path().join("应用 新版.app");
    let executable = app.join("Contents/MacOS/gui");
    std::fs::create_dir_all(executable.parent().unwrap()).unwrap();
    let core = CoreManager::from_runtime(crate::manager::Runtime::discover(
        home.path().into(),
        &executable,
    ));
    std::fs::remove_dir_all(&app).unwrap();
    assert_eq!(core.app_source(), Some(app));
    let unbundled = CoreManager::from_runtime(crate::manager::Runtime::discover(
        home.path().into(),
        &home.path().join("gui"),
    ));
    assert_eq!(unbundled.app_source(), None);
    assert_eq!(
        CoreManager::new(home.path().join("logs")).app_source(),
        None
    );
}
