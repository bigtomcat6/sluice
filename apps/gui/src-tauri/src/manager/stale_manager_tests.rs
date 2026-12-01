//! An App upgrade leaves the previous resident manager running. That manager
//! stages with its own (older) release rules, so it can reject the new App's
//! release-build format (`release_manifest_invalid`). These tests cover the
//! GUI side: an idle old manager is retired and this App's manager prepares
//! the bundled Core; a busy one is kept and the failure becomes actionable.

use super::bootstrap::{fixture_app, write_candidate_exact, ManagerPaths, Runtime};
use super::tests::{hello, status, status_fixture, Fixture};
use super::{
    Build, CandidateStatus, Code, CommandAccepted, CommandReceipt, CoreStatus, HelloResult,
    ManagerClient, ManagerStatus, Method, OperationId, Reply, ReplyResult, Request, Revision,
};
use std::{
    fs,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
};

fn manager_hello(build: &Build) -> HelloResult {
    let mut value = hello();
    value.manager_build = build.clone();
    value
}

fn idle_status(revision: u64, manager_build: &Build) -> ManagerStatus {
    let mut value = status_fixture("status-manual-stop.json");
    value.revision = Revision::from_u64(revision);
    value.manager_build = manager_build.clone();
    value.core = CoreStatus {
        state: "absent".into(),
        identity: None,
        build: None,
    };
    value.launch_target = None;
    value.candidate = None;
    value.job = None;
    value.recent_commands.clear();
    value.skipped_candidates.clear();
    value.manual_stop = None;
    value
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

fn receipt(id: &OperationId, revision: u64, state: &str, code: &str) -> CommandReceipt {
    CommandReceipt {
        id: id.clone(),
        request_digest: "a".repeat(64),
        accepted_revision: Revision::from_u64(revision),
        state: state.into(),
        result_code: code.into(),
    }
}

/// The older manager's staging rules: it accepts the prepare and then fails it
/// exactly like a pre-#89 build fails the new `verification.status=not_run`.
fn old_manager(socket: &Path, build: &Build, core: CoreStatus) -> Fixture {
    let prepared = Arc::new(Mutex::new(None::<OperationId>));
    let captured = prepared.clone();
    let status_build = build.clone();
    Fixture::start_named_at(
        None,
        Some(socket.to_path_buf()),
        move |request| match request.method {
            Method::Status => {
                let mut value = idle_status(10, &status_build);
                value.core = core.clone();
                if let Some(id) = captured.lock().unwrap().as_ref() {
                    value.revision = Revision::from_u64(12);
                    value.recent_commands =
                        vec![receipt(id, 11, "failed", "release_manifest_invalid")];
                }
                status(request, value)
            }
            Method::PrepareCandidate => {
                *captured.lock().unwrap() = Some(request.id.clone());
                accepted_at(request, 11)
            }
            other => panic!("old manager fixture cannot answer {other:?}"),
        },
        Some(Arc::new(Mutex::new(manager_hello(build)))),
        true,
    )
}

/// This App's manager stages the App normally.
fn app_manager(socket: &Path, build: &Build) -> Fixture {
    let prepared = Arc::new(Mutex::new(None::<OperationId>));
    let captured = prepared.clone();
    let status_build = build.clone();
    Fixture::start_named_at(
        None,
        Some(socket.to_path_buf()),
        move |request| match request.method {
            Method::Status => {
                let mut value = idle_status(20, &status_build);
                if let Some(id) = captured.lock().unwrap().as_ref() {
                    value.revision = Revision::from_u64(22);
                    value.recent_commands =
                        vec![receipt(id, 21, "completed", "candidate_prepared")];
                    value.candidate = Some(CandidateStatus {
                        candidate_id: status_build.build_id.clone(),
                        build: status_build.clone(),
                        source_build_id: "source".into(),
                        state: "prepared".into(),
                    });
                }
                status(request, value)
            }
            Method::PrepareCandidate => {
                assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 20);
                *captured.lock().unwrap() = Some(request.id.clone());
                accepted_at(request, 21)
            }
            other => panic!("app manager fixture cannot answer {other:?}"),
        },
        Some(Arc::new(Mutex::new(manager_hello(build)))),
        true,
    )
}

fn old_build() -> Build {
    let commit = "1".repeat(40);
    let binary = "2".repeat(64);
    Build {
        version: "0.1.18".into(),
        commit: commit.clone(),
        code_sha256: "3".repeat(64),
        binary_sha256: binary.clone(),
        build_id: format!("{commit}-{binary}"),
    }
}

struct Env {
    _home: tempfile::TempDir,
    _app_root: tempfile::TempDir,
    home: PathBuf,
    paths: ManagerPaths,
    app: PathBuf,
    app_build: Build,
    router: PathBuf,
    args_log: PathBuf,
}

/// An isolated runtime root, a fixture App and a built-in router stand-in that
/// answers the cold-path `supervise bootstrap --resolve-manager` with this
/// App's manager copy (what the real router stages from the App).
fn env(label: &str) -> Env {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, app_build) = fixture_app(app_root.path(), label);
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    let bytes = fs::read(app.join("Contents/MacOS/sluice")).unwrap();
    let candidate = write_candidate_exact(&paths, &app_build, &bytes, true);
    let selection = serde_json::json!({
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
        "handoff": null,
    });
    let selection_path = home.path().join("selection.json");
    fs::write(&selection_path, serde_json::to_vec(&selection).unwrap()).unwrap();
    let args_log = home.path().join("router-args.log");
    let router = home.path().join("router");
    fs::write(
        &router,
        format!(
            "#!/bin/sh\nprintf '%s\\n' \"$@\" > '{}'\ncat '{}'\n",
            args_log.display(),
            selection_path.display()
        ),
    )
    .unwrap();
    fs::set_permissions(&router, fs::Permissions::from_mode(0o700)).unwrap();
    Env {
        home: home.path().to_path_buf(),
        _home: home,
        _app_root: app_root,
        paths,
        app,
        app_build,
        router,
        args_log,
    }
}

#[test]
fn idle_old_manager_is_retired_and_the_app_manager_prepares_the_bundled_core() {
    let env = env("upgrade-idle");
    let old = old_build();
    let absent = CoreStatus {
        state: "absent".into(),
        identity: None,
        build: None,
    };
    let previous = Arc::new(Mutex::new(Some(old_manager(
        &env.paths.socket,
        &old,
        absent,
    ))));
    let old_requests = Arc::new(Mutex::new(Vec::new()));
    let retired = Arc::new(Mutex::new(Vec::<Build>::new()));
    let successor = Arc::new(Mutex::new(None::<Fixture>));

    let retire_previous = previous.clone();
    let retire_requests = old_requests.clone();
    let retire_log = retired.clone();
    let retire_socket = env.paths.socket.clone();
    let spawn_slot = successor.clone();
    let spawn_socket = env.paths.socket.clone();
    let spawn_build = env.app_build.clone();
    let runtime = Runtime::with_client(
        env.paths.clone(),
        env.home.clone(),
        ManagerClient::new(env.paths.socket.clone()),
    )
    .with_tools(env.router.clone(), env.app.clone())
    .with_retire(Arc::new(move |build| {
        retire_log.lock().unwrap().push(build.clone());
        // The old manager's ordered exit: it stops serving and removes its
        // own socket before releasing manager.lock.
        let fixture = retire_previous.lock().unwrap().take().unwrap();
        *retire_requests.lock().unwrap() = fixture.requests();
        drop(fixture);
        fs::remove_file(&retire_socket).unwrap();
        Ok(())
    }))
    .with_spawner(Arc::new(move |selection| {
        assert_eq!(selection.candidate.build, spawn_build);
        assert!(selection.handoff.is_none());
        *spawn_slot.lock().unwrap() = Some(app_manager(&spawn_socket, &spawn_build));
        Ok(())
    }));

    let prepared = runtime
        .prepare_candidate(Some(&Revision::from_u64(10)))
        .unwrap();

    assert_eq!(prepared.candidate_id, env.app_build.build_id);
    assert_eq!(prepared.status.manager_build, env.app_build);
    assert_eq!(*retired.lock().unwrap(), vec![old.clone()]);
    assert!(
        old_requests
            .lock()
            .unwrap()
            .iter()
            .all(|request| request.method == Method::Status),
        "the old manager never receives the App it would reject"
    );
    let args = fs::read_to_string(&env.args_log).unwrap();
    assert!(args.contains("--resolve-manager"), "{args}");
    assert!(
        !args.contains("--cached-candidate-id"),
        "the cold path stages this App instead of a cached copy: {args}"
    );
    let methods: Vec<_> = successor
        .lock()
        .unwrap()
        .as_ref()
        .unwrap()
        .requests()
        .iter()
        .map(|request| request.method)
        .collect();
    assert!(methods.contains(&Method::PrepareCandidate), "{methods:?}");
}

#[test]
fn busy_old_manager_is_kept_and_its_rejection_reports_manager_outdated() {
    let env = env("upgrade-busy");
    let old = old_build();
    let running = status_fixture("status-manual-stop.json").core;
    assert!(running.running());
    let fixture = old_manager(&env.paths.socket, &old, running);
    let runtime = Runtime::with_client(
        env.paths.clone(),
        env.home.clone(),
        ManagerClient::new(env.paths.socket.clone()),
    )
    .with_tools(env.router.clone(), env.app.clone())
    .with_retire(Arc::new(|_| {
        panic!("a manager with a running Core is never retired")
    }))
    .with_spawner(Arc::new(|_| {
        panic!("no second manager while the old one serves")
    }));

    let error = runtime
        .prepare_candidate(Some(&Revision::from_u64(10)))
        .unwrap_err();

    let prepare = fixture
        .requests()
        .into_iter()
        .find(|request| request.method == Method::PrepareCandidate)
        .expect("the old manager may still try to stage while Core runs");
    assert_eq!(error.code, Code::ManagerOutdated);
    assert_eq!(error.request_id, Some(prepare.id));
    assert!(!env.args_log.exists());
}

#[test]
fn unverified_core_without_identity_keeps_the_old_manager_and_reports_manager_outdated() {
    let env = env("upgrade-unverified");
    let old = old_build();
    // A previous manager can launch a Core and exit before claiming it; the
    // surviving manager then reports `unverified` without inventing a PID.
    // That Core still belongs to the manager, so it is not idle.
    let unclaimed = CoreStatus {
        state: "unverified".into(),
        identity: None,
        build: None,
    };
    let fixture = old_manager(&env.paths.socket, &old, unclaimed);
    let runtime = Runtime::with_client(
        env.paths.clone(),
        env.home.clone(),
        ManagerClient::new(env.paths.socket.clone()),
    )
    .with_tools(env.router.clone(), env.app.clone())
    .with_retire(Arc::new(|_| {
        panic!("a manager that may own an unverified Core is never retired")
    }))
    .with_spawner(Arc::new(|_| {
        panic!("no second manager while the old one may own a Core")
    }));

    let error = runtime
        .prepare_candidate(Some(&Revision::from_u64(10)))
        .unwrap_err();

    let prepare = fixture
        .requests()
        .into_iter()
        .find(|request| request.method == Method::PrepareCandidate)
        .expect("the old manager may still try to stage while its Core runs");
    assert_eq!(error.code, Code::ManagerOutdated);
    assert_eq!(error.request_id, Some(prepare.id));
    assert!(!env.args_log.exists());
}

#[test]
fn unidentifiable_old_manager_is_left_running() {
    let env = env("upgrade-unknown");
    let old = old_build();
    let absent = CoreStatus {
        state: "absent".into(),
        identity: None,
        build: None,
    };
    let fixture = old_manager(&env.paths.socket, &old, absent);
    let attempts = Arc::new(Mutex::new(0usize));
    let counted = attempts.clone();
    let runtime = Runtime::with_client(
        env.paths.clone(),
        env.home.clone(),
        ManagerClient::new(env.paths.socket.clone()),
    )
    .with_tools(env.router.clone(), env.app.clone())
    .with_retire(Arc::new(move |_| {
        *counted.lock().unwrap() += 1;
        Err(Code::Unsupported.into())
    }))
    .with_spawner(Arc::new(|_| {
        panic!("an unidentified manager is never replaced")
    }));

    let error = runtime.prepare_candidate(None).unwrap_err();

    assert_eq!(*attempts.lock().unwrap(), 1);
    assert_eq!(error.code, Code::ManagerOutdated);
    assert!(fixture
        .requests()
        .iter()
        .any(|request| request.method == Method::PrepareCandidate));
    assert!(!env.args_log.exists());
}
