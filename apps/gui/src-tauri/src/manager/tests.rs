use super::*;
use crate::{core::CoreManager, error::Code};
use std::{
    fs,
    io::{Read, Write},
    os::{
        fd::AsRawFd,
        unix::{fs::PermissionsExt, net::UnixListener, net::UnixStream},
    },
    path::{Path, PathBuf},
    sync::{
        atomic::{AtomicBool, AtomicI32, Ordering},
        Arc, Mutex,
    },
    thread,
    time::Duration,
};

pub(crate) fn wire(name: &str) -> Vec<u8> {
    let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../../testdata/core-lifecycle/wire");
    fs::read(root.join(name)).unwrap()
}

/// The true canonical digest of one original v2 handoff request. Frozen test
/// fixtures must present this value instead of an arbitrary hash, so the stricter
/// completion check can reconstruct the request from the record and compare it.
pub(crate) fn handoff_digest(
    operation_id: &OperationId,
    expected: u64,
    candidate_id: &str,
    build: &Build,
) -> String {
    Request::handoff_manager_v2(
        operation_id.clone(),
        Revision::from_u64(expected),
        crate::manager::coordination::HandoffManagerV2Payload {
            candidate_id: candidate_id.to_owned(),
            successor_build: build.clone(),
        },
    )
    .unwrap()
    .coordination_digest()
    .unwrap()
}

pub(crate) fn status_fixture(name: &str) -> ManagerStatus {
    match decode_reply(&wire(name)).unwrap().result.unwrap() {
        ReplyResult::Status(value) => value.status,
        other => panic!("not a status reply: {other:?}"),
    }
}

pub(crate) struct Fixture {
    _dir: Option<tempfile::TempDir>,
    socket: PathBuf,
    requests: Arc<Mutex<Vec<Request>>>,
    stop: Arc<AtomicBool>,
    worker: Option<thread::JoinHandle<()>>,
}

impl Fixture {
    pub(crate) fn start(handler: impl Fn(&Request) -> Reply + Send + 'static) -> Self {
        Self::start_named(handler, None, true)
    }

    fn start_legacy(handler: impl Fn(&Request) -> Reply + Send + 'static) -> Self {
        Self::start_named(handler, None, false)
    }

    fn start_observing_accept(
        handler: impl Fn(&Request) -> Reply + Send + 'static,
        accepted: Arc<dyn Fn(&UnixStream) + Send + Sync>,
    ) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("manager.sock");
        Self::start_named_at_observed(Some(dir), Some(socket), handler, None, true, Some(accepted))
    }

    pub(crate) fn start_dynamic(
        handler: impl Fn(&Request) -> Reply + Send + 'static,
        hello: Arc<Mutex<HelloResult>>,
    ) -> Self {
        Self::start_named(handler, Some(hello), true)
    }

    /// Test seam for a manager that serves typed hello failures around a
    /// handoff. `hello_override` returns `None` to fall back to `hello`.
    pub(crate) fn start_dynamic_with_hello(
        handler: impl Fn(&Request) -> Reply + Send + 'static,
        hello: Arc<Mutex<HelloResult>>,
        hello_override: Arc<dyn Fn(&Request) -> Option<Reply> + Send + Sync>,
    ) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("manager.sock");
        Self::start_named_at_full(
            Some(dir),
            Some(socket),
            handler,
            Some(hello),
            true,
            None,
            Some(hello_override),
            None,
        )
    }

    /// Test seam that drops the connection for selected requests, modelling a
    /// manager disconnect at a deterministic point in the flow.
    pub(crate) fn start_dynamic_closing(
        handler: impl Fn(&Request) -> Reply + Send + 'static,
        hello: Arc<Mutex<HelloResult>>,
        close: Arc<dyn Fn(&Request) -> bool + Send + Sync>,
    ) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("manager.sock");
        Self::start_named_at_full(
            Some(dir),
            Some(socket),
            handler,
            Some(hello),
            true,
            None,
            None,
            Some(close),
        )
    }

    fn start_named(
        handler: impl Fn(&Request) -> Reply + Send + 'static,
        dynamic_hello: Option<Arc<Mutex<HelloResult>>>,
        current_hello: bool,
    ) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("manager.sock");
        Self::start_named_at(
            Some(dir),
            Some(socket),
            handler,
            dynamic_hello,
            current_hello,
        )
    }

    pub(crate) fn start_named_at(
        dir: Option<tempfile::TempDir>,
        socket: Option<PathBuf>,
        handler: impl Fn(&Request) -> Reply + Send + 'static,
        dynamic_hello: Option<Arc<Mutex<HelloResult>>>,
        current_hello: bool,
    ) -> Self {
        Self::start_named_at_observed(dir, socket, handler, dynamic_hello, current_hello, None)
    }

    fn start_named_at_observed(
        dir: Option<tempfile::TempDir>,
        socket: Option<PathBuf>,
        handler: impl Fn(&Request) -> Reply + Send + 'static,
        dynamic_hello: Option<Arc<Mutex<HelloResult>>>,
        current_hello: bool,
        accepted: Option<Arc<dyn Fn(&UnixStream) + Send + Sync>>,
    ) -> Self {
        Self::start_named_at_full(
            dir,
            socket,
            handler,
            dynamic_hello,
            current_hello,
            accepted,
            None,
            None,
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn start_named_at_full(
        dir: Option<tempfile::TempDir>,
        socket: Option<PathBuf>,
        handler: impl Fn(&Request) -> Reply + Send + 'static,
        dynamic_hello: Option<Arc<Mutex<HelloResult>>>,
        current_hello: bool,
        accepted: Option<Arc<dyn Fn(&UnixStream) + Send + Sync>>,
        hello_override: Option<Arc<dyn Fn(&Request) -> Option<Reply> + Send + Sync>>,
        close: Option<Arc<dyn Fn(&Request) -> bool + Send + Sync>>,
    ) -> Self {
        let socket = socket.unwrap();
        if let Some(parent) = socket.parent() {
            fs::create_dir_all(parent).unwrap();
        }
        let listener = UnixListener::bind(&socket).unwrap();
        listener.set_nonblocking(true).unwrap();
        fs::set_permissions(&socket, fs::Permissions::from_mode(0o600)).unwrap();
        let requests = Arc::new(Mutex::new(Vec::new()));
        let stop = Arc::new(AtomicBool::new(false));
        let captured_requests = requests.clone();
        let captured_stop = stop.clone();
        let worker = thread::spawn(move || {
            while !captured_stop.load(Ordering::Acquire) {
                let (mut stream, _) = match listener.accept() {
                    Ok(value) => value,
                    Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => {
                        thread::sleep(Duration::from_millis(2));
                        continue;
                    }
                    Err(_) => return,
                };
                stream.set_nonblocking(false).unwrap();
                if let Some(accepted) = &accepted {
                    accepted(&stream);
                }
                stream
                    .set_read_timeout(Some(Duration::from_secs(3)))
                    .unwrap();
                let mut header = [0u8; 4];
                if stream.read_exact(&mut header).is_err() {
                    continue;
                }
                let length = u32::from_be_bytes(header) as usize;
                if length == 0 || length > MAX_FRAME_BYTES {
                    continue;
                }
                let mut raw = vec![0; length];
                if stream.read_exact(&mut raw).is_err() {
                    continue;
                }
                let request = match decode_request(&raw) {
                    Ok(value) => value,
                    Err(_) => continue,
                };
                if request.method == Method::Hello {
                    if let Some(reply) = hello_override
                        .as_ref()
                        .and_then(|override_reply| override_reply(&request))
                    {
                        let encoded = reply.to_bytes().unwrap();
                        let mut header = (encoded.len() as u32).to_be_bytes().to_vec();
                        header.extend_from_slice(&encoded);
                        let _ = stream.write_all(&header);
                        continue;
                    }
                    let value = match &dynamic_hello {
                        Some(value) => value.lock().unwrap().clone(),
                        None if current_hello => hello(),
                        None => legacy_hello(),
                    };
                    let reply = Reply::success(request.id.clone(), ReplyResult::Hello(value));
                    let encoded = reply.to_bytes().unwrap();
                    let mut header = (encoded.len() as u32).to_be_bytes().to_vec();
                    header.extend_from_slice(&encoded);
                    let _ = stream.write_all(&header);
                    continue;
                }
                captured_requests.lock().unwrap().push(request.clone());
                if close
                    .as_ref()
                    .is_some_and(|should_close| should_close(&request))
                {
                    continue;
                }
                let reply = handler(&request);
                let encoded = reply.to_bytes().unwrap();
                let mut header = (encoded.len() as u32).to_be_bytes().to_vec();
                header.extend_from_slice(&encoded);
                let _ = stream.write_all(&header);
            }
        });
        Self {
            _dir: dir,
            socket,
            requests,
            stop,
            worker: Some(worker),
        }
    }

    pub(crate) fn client(&self) -> ManagerClient {
        ManagerClient::new(self.socket.clone())
    }

    pub(crate) fn requests(&self) -> Vec<Request> {
        self.requests.lock().unwrap().clone()
    }
}

impl Drop for Fixture {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        let _ = UnixStream::connect(&self.socket);
        if let Some(worker) = self.worker.take() {
            let _ = worker.join();
        }
    }
}

pub(crate) fn hello() -> HelloResult {
    match decode_reply(&wire("hello-response.json"))
        .unwrap()
        .result
        .unwrap()
    {
        ReplyResult::Hello(value) => value,
        other => panic!("not hello: {other:?}"),
    }
}

pub(crate) fn legacy_hello() -> HelloResult {
    match decode_reply(&wire("legacy-hello-response.json"))
        .unwrap()
        .result
        .unwrap()
    {
        ReplyResult::Hello(value) => value,
        other => panic!("not hello: {other:?}"),
    }
}

pub(crate) fn accepted(request: &Request) -> Reply {
    Reply::success(
        request.id.clone(),
        ReplyResult::Accepted(CommandAccepted {
            kind: "accepted".into(),
            operation_id: request.id.clone(),
            accepted_revision: Revision::parse("9007199254740994").unwrap(),
        }),
    )
}

pub(crate) fn status(request: &Request, value: ManagerStatus) -> Reply {
    Reply::success(
        request.id.clone(),
        ReplyResult::Status(StatusReply {
            kind: "status".into(),
            status: value,
        }),
    )
}

#[test]
fn manager_wire_revision_roundtrip() {
    let request = decode_request(&wire("force-stop-request.json")).unwrap();
    assert_eq!(
        request.expected_revision.as_ref().unwrap().as_str(),
        "9007199254740993"
    );
    assert_eq!(
        request.expected_core.as_ref().unwrap().pid,
        123,
        "identity must survive"
    );
    match &request.payload {
        Payload::ForceStop { stop_operation_id } => {
            assert_eq!(
                stop_operation_id.as_str(),
                "22222222222222222222222222222222"
            );
        }
        other => panic!("not force stop: {other:?}"),
    }
    let encoded = request.to_bytes().unwrap();
    let reparsed: serde_json::Value = serde_json::from_slice(&encoded).unwrap();
    let fixture: serde_json::Value =
        serde_json::from_slice(&wire("force-stop-request.json")).unwrap();
    assert_eq!(reparsed, fixture, "canonical round-trip");

    let reply = decode_reply(&wire("force-stop-accepted.json")).unwrap();
    match reply.result.unwrap() {
        ReplyResult::Accepted(value) => {
            assert_eq!(value.accepted_revision.as_str(), "9007199254740994")
        }
        other => panic!("not accepted: {other:?}"),
    }

    let status = status_fixture("status-command-results.json");
    assert_eq!(status.revision.as_str(), "9007199254741000");
    assert_eq!(status.recent_commands.len(), 3);

    for raw in [
        r#"{"v":1,"id":"70000000000000000000000000000001","result":null,"result":null,"error":{"code":"io"}}"#,
        r#"{"v":1,"id":"70000000000000000000000000000001","result":null,"error":{"code":"io","current_status":null}}"#,
        r#"{"v":1,"id":"70000000000000000000000000000001","result":null,"error":{"code":"io","current_status":{}}}"#,
        r#"{"v":1,"id":"11111111111111111111111111111111","method":"force_stop","expected_revision":9007199254740993,"expected_core":{"pid":123,"started_at":1700000000000},"payload":{"stop_operation_id":"22222222222222222222222222222222"}}"#,
        r#"{"v":1,"id":"11111111111111111111111111111111","method":"force_stop","expected_revision":"9007199254740993","payload":{"stop_operation_id":"22222222222222222222222222222222"}}"#,
    ] {
        assert!(
            decode_reply(raw.as_bytes()).is_err() && decode_request(raw.as_bytes()).is_err(),
            "strict frame accepted: {raw}"
        );
    }
}

#[test]
fn manager_force_stop_preserves_binding_and_errors() {
    let fixture = Fixture::start(|request| {
        if request.method == Method::Status {
            status(request, status_fixture("status-manual-stop.json"))
        } else {
            accepted(request)
        }
    });
    let core = CoreManager::with_client(fixture.client());
    let target = ForceStopTarget::new(
        Revision::parse("9007199254740993").unwrap(),
        Identity {
            pid: 123,
            started_at: 1_700_000_000_000,
        },
        OperationId::parse("22222222222222222222222222222222").unwrap(),
    )
    .unwrap();
    let reply = core
        .force_stop(
            target.clone(),
            OperationId::parse("11111111111111111111111111111111").unwrap(),
        )
        .unwrap();
    assert!(
        reply.result.is_some(),
        "force ACK is a result, not transport"
    );
    match reply.result.unwrap() {
        ReplyResult::Accepted(value) => {
            assert_eq!(value.accepted_revision.as_str(), "9007199254740994")
        }
        other => panic!("not accepted: {other:?}"),
    }
    let sent = fixture.requests();
    assert_eq!(sent.len(), 1, "force must not query a newer target");
    assert_eq!(sent[0].method, Method::ForceStop);
    assert_eq!(
        sent[0].expected_revision.as_ref(),
        Some(&target.expected_revision)
    );
    assert_eq!(sent[0].expected_core.as_ref(), Some(&target.expected_core));
    match &sent[0].payload {
        Payload::ForceStop { stop_operation_id } => {
            assert_eq!(stop_operation_id, &target.stop_operation_id)
        }
        other => panic!("not force: {other:?}"),
    }

    let errors: Vec<serde_json::Value> = serde_json::from_slice(&wire("error-codes.json")).unwrap();
    for error in errors {
        let reply = decode_reply(serde_json::to_string(&error).unwrap().as_bytes()).unwrap();
        assert!(reply.result.is_none());
        assert!(known_error_code(&reply.error.unwrap().code));
    }
    for fixture in [
        "status-force-early.json",
        "status-force-io-blocked.json",
        "status-force-restart-lost.json",
        "status-force-revalidated-eligible.json",
        "status-force-sent-blocked.json",
        "status-force-unknown-blocked.json",
    ] {
        let status = status_fixture(fixture);
        assert!(status.manual_stop.is_some(), "{fixture}");
    }

    // The old bool-only entry point has no inventable binding.
    let before = fixture.requests().len();
    assert_eq!(
        core.compat_stop(true, None),
        Err(crate::manager::ManagerError::from(Code::InvalidRequest)),
        "force without a confirmed target must fail closed"
    );
    assert_eq!(fixture.requests().len(), before);
}

#[test]
fn manager_force_retry_requires_new_confirmation() {
    let fixture = Fixture::start(accepted);
    let core = CoreManager::with_client(fixture.client());
    let target = |stop: &str| {
        ForceStopTarget::new(
            Revision::parse("9007199254740993").unwrap(),
            Identity {
                pid: 123,
                started_at: 1_700_000_000_000,
            },
            OperationId::parse(stop).unwrap(),
        )
        .unwrap()
    };
    core.force_stop(
        target("22222222222222222222222222222222"),
        OperationId::parse("11111111111111111111111111111111").unwrap(),
    )
    .unwrap();
    assert_eq!(
        fixture.requests().len(),
        1,
        "a failed/eligible status alone must never re-send"
    );
    core.force_stop(
        target("22222222222222222222222222222222"),
        OperationId::parse("33333333333333333333333333333333").unwrap(),
    )
    .unwrap();
    let sent = fixture.requests();
    assert_eq!(sent.len(), 2);
    assert_eq!(
        sent[1].id.as_str(),
        "33333333333333333333333333333333",
        "only a new explicit call supplies a new id"
    );
    assert_eq!(
        sent[1].payload,
        Payload::ForceStop {
            stop_operation_id: OperationId::parse("22222222222222222222222222222222").unwrap()
        }
    );
}

#[test]
fn manager_late_force_never_retargets() {
    let fixture = Fixture::start(|request| {
        Reply::failure(
            request.id.clone(),
            ReplyError {
                code: CODE_REVISION_CONFLICT.into(),
                current_status: Some(status_fixture("status-force-revalidated-eligible.json")),
            },
        )
    });
    let core = CoreManager::with_client(fixture.client());
    let target = ForceStopTarget::new(
        Revision::parse("9007199254740993").unwrap(),
        Identity {
            pid: 123,
            started_at: 1_700_000_000_000,
        },
        OperationId::parse("22222222222222222222222222222222").unwrap(),
    )
    .unwrap();
    let reply = core
        .force_stop(
            target.clone(),
            OperationId::parse("11111111111111111111111111111111").unwrap(),
        )
        .unwrap();
    let error = reply.error.expect("typed manager rejection");
    assert_eq!(error.code, CODE_REVISION_CONFLICT);
    assert_eq!(
        error.current_status.unwrap().revision.as_str(),
        "9007199254740997"
    );
    let sent = fixture.requests();
    assert_eq!(sent.len(), 1, "no retargeting status request");
    assert_eq!(sent[0].method, Method::ForceStop);
    assert_eq!(sent[0].expected_core.as_ref(), Some(&target.expected_core));
}

#[test]
fn manager_revision_conflict_preserves_current_status() {
    let raw = wire("revision-conflict.json");
    let reply = decode_reply(&raw).unwrap();
    let roundtrip: serde_json::Value = serde_json::from_slice(&reply.to_bytes().unwrap()).unwrap();
    let fixture: serde_json::Value = serde_json::from_slice(&raw).unwrap();
    assert_eq!(
        roundtrip, fixture,
        "typed current_status round-trips intact"
    );
    assert!(reply.result.is_none());
    let error = reply.error.expect("error");
    assert_eq!(error.code, CODE_REVISION_CONFLICT);
    let status = error.current_status.expect("typed current status");
    assert_eq!(status.revision.as_str(), "9007199254740993");
    assert_eq!(status.manual_stop.unwrap().force.kind, "eligible");

    for raw in [
        r#"{"v":1,"id":"70000000000000000000000000000003","result":null,"error":{"code":"revision_conflict"}}"#,
        r#"{"v":1,"id":"70000000000000000000000000000003","result":{"kind":"accepted","operation_id":"70000000000000000000000000000003","accepted_revision":"1"},"error":{"code":"revision_conflict","current_status":null}}"#,
        r#"{"v":1,"id":"70000000000000000000000000000003","result":null,"error":{"code":"io","current_status":{}}}"#,
    ] {
        assert!(
            decode_reply(raw.as_bytes()).is_err(),
            "illegal result/error combination accepted: {raw}"
        );
    }
}

#[test]
fn compatibility_rejection_serializes_the_exact_frozen_reply_envelope() {
    let fixture = Fixture::start(|request| match request.method {
        Method::Status => status(request, status_fixture("status-manual-stop.json")),
        Method::Stop => {
            let mut current = status_fixture("status-manual-stop.json");
            current.revision = Revision::parse("9007199254740997").unwrap();
            Reply::failure(
                request.id.clone(),
                ReplyError {
                    code: CODE_REVISION_CONFLICT.into(),
                    current_status: Some(current),
                },
            )
        }
        other => panic!("unexpected {other:?}"),
    });
    let core = CoreManager::with_client(fixture.client());
    let error = core.compat_stop(false, None).unwrap_err();
    let encoded = serde_json::to_value(&error).unwrap();
    assert_eq!(encoded["code"], "revision_conflict");
    assert_eq!(encoded["frozen_reply"]["result"], serde_json::Value::Null);
    assert_eq!(
        encoded["frozen_reply"]["error"]["code"],
        "revision_conflict"
    );
    assert_eq!(
        encoded["frozen_reply"]["error"]["current_status"]["revision"],
        "9007199254740997"
    );
    assert_eq!(
        encoded["frozen_reply"]["id"],
        error.request_id.as_ref().unwrap().as_str()
    );
}

#[test]
fn manager_error_context_stays_bounded_and_keeps_wire_shape() {
    // The internal boxing must never reintroduce the 2704-byte Result payload
    // that made every manager Result exceed clippy's error-size threshold.
    assert!(std::mem::size_of::<ManagerError>() <= 64);

    let id = OperationId::parse("0123456789abcdef0123456789abcdef").unwrap();
    let plain = ManagerError::new(Code::TransactionBusy);
    assert_eq!(
        serde_json::to_value(&plain).unwrap(),
        serde_json::json!({"code": "transaction_busy"})
    );

    let uncertain = ManagerError::uncertain(Code::Timeout, id.clone());
    assert_eq!(
        serde_json::to_value(&uncertain).unwrap(),
        serde_json::json!({"code": "timeout", "request_id": id.as_str()})
    );

    let status = status_fixture("status-force-revalidated-eligible.json");
    let typed = ManagerError {
        code: Code::RevisionConflict,
        current_status: Some(Box::new(status.clone())),
        request_id: Some(id.clone()),
        frozen_reply: None,
    };
    let encoded = serde_json::to_value(&typed).unwrap();
    assert_eq!(encoded["code"], "revision_conflict");
    assert_eq!(encoded["request_id"], id.as_str());
    assert_eq!(
        encoded["current_status"],
        serde_json::to_value(&status).unwrap()
    );
    assert!(encoded.get("frozen_reply").is_none());

    let reply = Reply::failure(
        id.clone(),
        ReplyError {
            code: CODE_REVISION_CONFLICT.into(),
            current_status: Some(status.clone()),
        },
    );
    let frozen = ManagerError::from_reply(&reply);
    assert_eq!(frozen.code, Code::RevisionConflict);
    assert_eq!(frozen.request_id.as_ref(), Some(&id));
    assert_eq!(frozen.current_status.as_deref(), Some(&status));
    assert_eq!(frozen.frozen_reply.as_deref(), Some(&reply));
    let encoded = serde_json::to_value(&frozen).unwrap();
    assert_eq!(encoded["code"], "revision_conflict");
    assert_eq!(encoded["request_id"], id.as_str());
    assert_eq!(
        encoded["current_status"],
        serde_json::to_value(&status).unwrap()
    );
    // The frozen reply keeps its exact envelope: protocol version, the
    // original request ID, `result:null` and the typed rejection error.
    assert_eq!(
        encoded["frozen_reply"],
        serde_json::to_value(&reply).unwrap()
    );
}

#[test]
fn wait_timeout_is_a_failed_outcome_and_never_projects_completion() {
    let fixture = Fixture::start(|request| match request.method {
        Method::Status => status(request, status_fixture("status-manual-stop.json")),
        other => panic!("unexpected {other:?}"),
    });
    let core = CoreManager::with_client(fixture.client());
    let id = OperationId::parse("44444444444444444444444444444444").unwrap();
    let outcome = core.wait_command(&id, Duration::ZERO).unwrap();
    assert!(!outcome.completed());
    let error = outcome.into_error();
    assert_eq!(error.code, Code::Timeout);
    assert_eq!(error.request_id, Some(id));
}

#[test]
fn accepted_fixture_stream_is_blocking_before_read() {
    let flags = Arc::new(AtomicI32::new(-1));
    let observed = flags.clone();
    let fixture = Fixture::start_observing_accept(
        |request| match request.method {
            Method::Status => status(request, status_fixture("status-manual-stop.json")),
            other => panic!("unexpected {other:?}"),
        },
        Arc::new(move |stream| {
            let value = unsafe { libc::fcntl(stream.as_raw_fd(), libc::F_GETFL) };
            observed.store(value, Ordering::Release);
        }),
    );
    let request = Request::hello(OperationId::parse("11111111111111111111111111111111").unwrap());
    let reply = fixture.client().call(&request);
    let observed = flags.load(Ordering::Acquire);
    assert!(observed >= 0, "accepted stream flags were not observed");
    assert_eq!(
        observed & libc::O_NONBLOCK,
        0,
        "fixture must clear O_NONBLOCK inherited from its nonblocking listener"
    );
    reply.expect("accepted fixture stream serves the hello request");
}

#[test]
fn normal_quit_never_stops_managed_core() {
    let fixture =
        Fixture::start(|request| status(request, status_fixture("status-manual-stop.json")));
    let core = CoreManager::with_client(fixture.client());
    core.normal_quit().unwrap();
    assert_eq!(
        fixture.requests(),
        Vec::<Request>::new(),
        "parent exit never submits stop, cancel or a status request"
    );
}

#[test]
fn stop_and_quit_is_explicit() {
    let fixture = Fixture::start(|request| match request.method {
        Method::Status => {
            let mut value = status_fixture("status-manual-stop.json");
            value.manual_stop = None;
            status(request, value)
        }
        Method::Stop => accepted(request),
        _ => panic!("unexpected method {:?}", request.method),
    });
    let core = CoreManager::with_client(fixture.client());
    let reply = core.stop_and_quit_submit().unwrap();
    assert!(reply.error.is_none());
    let sent = fixture.requests();
    assert_eq!(sent.len(), 2);
    assert_eq!(sent[0].method, Method::Status);
    assert_eq!(sent[1].method, Method::Stop);
    assert_eq!(
        sent[1].expected_revision.as_ref().unwrap().as_str(),
        "9007199254740993"
    );
    assert_eq!(
        sent[1].expected_core.as_ref().unwrap().pid,
        123,
        "explicit stop binds the confirmed core"
    );
    match &sent[1].payload {
        Payload::Stop { confirmed_inflight } => assert!(*confirmed_inflight),
        other => panic!("not stop: {other:?}"),
    }
}

#[test]
fn stop_and_quit_submits_and_observes_an_external_unverified_identity() {
    let state = Arc::new(Mutex::new((false, None::<OperationId>)));
    let captured = state.clone();
    let fixture = Fixture::start(move |request| {
        let mut state = captured.lock().unwrap();
        match request.method {
            Method::Status => {
                let mut value = status_fixture("status-manual-stop.json");
                value.manual_stop = None;
                value.core.state = "unverified".into();
                value.core.build = None;
                if state.0 {
                    value.recent_commands = vec![CommandReceipt {
                        id: state.1.clone().unwrap(),
                        request_digest: "a".repeat(64),
                        accepted_revision: Revision::parse("9007199254740994").unwrap(),
                        state: "completed".into(),
                        result_code: "core_stop_requested".into(),
                    }];
                }
                status(request, value)
            }
            Method::Stop => {
                state.0 = true;
                state.1 = Some(request.id.clone());
                accepted(request)
            }
            other => panic!("unexpected {other:?}"),
        }
    });
    let core = CoreManager::with_client(fixture.client());
    let outcome = core
        .stop_and_quit()
        .unwrap()
        .expect("external stop submitted");
    assert!(outcome.completed());
    let requests = fixture.requests();
    let stop = requests
        .iter()
        .find(|request| request.method == Method::Stop)
        .expect("external manual stop submitted");
    assert_eq!(stop.expected_core.as_ref().unwrap().pid, 123);
    assert!(!requests
        .iter()
        .any(|request| request.method == Method::ForceStop));
}

#[test]
fn task9r3_quit_restart_receipt_is_not_stop() {
    let id = OperationId::parse("22222222222222222222222222222222").unwrap();
    let receipt = |result_code: &str| CommandReceipt {
        id: id.clone(),
        request_digest: "a".repeat(64),
        accepted_revision: Revision::parse("9007199254740994").unwrap(),
        state: "completed".into(),
        result_code: result_code.into(),
    };
    let fixture_for = |receipts: Vec<CommandReceipt>| {
        Fixture::start(move |request| match request.method {
            Method::Status => {
                let mut value = status_fixture("status-manual-stop.json");
                value.recent_commands = receipts.clone();
                status(request, value)
            }
            other => panic!("quit must not submit {other:?}"),
        })
    };

    // Honest same-ID C8 stop proof: the existing manual stop may be reused.
    let stop_fixture = fixture_for(vec![receipt("core_stop_requested")]);
    let stop_core = CoreManager::with_client(stop_fixture.client());
    let outcome = stop_core
        .stop_and_quit()
        .unwrap()
        .expect("completed stop proof is reusable");
    assert!(outcome.completed());
    assert_eq!(outcome.operation_id, id);
    assert_eq!(outcome.result_code.as_deref(), Some("core_stop_requested"));
    assert!(stop_fixture
        .requests()
        .iter()
        .all(|r| r.method == Method::Status));

    // A completed restart receipt is not a stop proof: it may have started B.
    let restart_fixture = fixture_for(vec![receipt("")]);
    let restart_core = CoreManager::with_client(restart_fixture.client());
    let error = restart_core
        .stop_and_quit()
        .expect_err("a completed restart must not let quit exit");
    assert_eq!(error.code, Code::TransactionBusy);
    assert!(restart_fixture
        .requests()
        .iter()
        .all(|r| r.method == Method::Status));

    // An active/ambiguous manual operation cannot be classified, so fail closed.
    let ambiguous_fixture = fixture_for(vec![]);
    let ambiguous_core = CoreManager::with_client(ambiguous_fixture.client());
    let error = ambiguous_core
        .stop_and_quit_submit()
        .expect_err("an unproven manual operation is busy");
    assert_eq!(error.code, Code::TransactionBusy);
    assert!(ambiguous_fixture
        .requests()
        .iter()
        .all(|r| r.method == Method::Status));
}

#[test]
fn manager_target_reservation_is_cross_gui() {
    let target = LaunchTarget {
        config_path: "/tmp/target-a/config.toml".into(),
        state_dir: "/tmp/target-a/state".into(),
        source: "bundled".into(),
        candidate_id: "candidate-a".into(),
    };
    let state = Arc::new(Mutex::new((Revision::parse("7").unwrap(), target.clone())));
    let captured = state.clone();
    let fixture = Fixture::start(move |request| match request.method {
        Method::Status => {
            let (revision, target) = captured.lock().unwrap().clone();
            let mut value = status_fixture("status-manual-stop.json");
            value.revision = revision;
            value.launch_target = Some(target);
            value.core.state = "absent".into();
            value.core.identity = None;
            value.core.build = None;
            value.manual_stop = None;
            status(request, value)
        }
        Method::ConfigureTarget => {
            let payload = match &request.payload {
                Payload::ConfigureTarget {
                    config_path,
                    state_dir,
                    source,
                    candidate_id,
                } => (
                    config_path.clone(),
                    state_dir.clone(),
                    source.clone(),
                    candidate_id.clone(),
                ),
                other => panic!("not configure: {other:?}"),
            };
            let mut current = captured.lock().unwrap();
            if request.expected_revision.as_ref() != Some(&current.0) {
                return Reply::failure(
                    request.id.clone(),
                    ReplyError {
                        code: CODE_REVISION_CONFLICT.into(),
                        current_status: Some({
                            let mut value = status_fixture("status-manual-stop.json");
                            value.revision = current.0.clone();
                            value.launch_target = Some(current.1.clone());
                            value.core.state = "absent".into();
                            value.core.identity = None;
                            value.core.build = None;
                            value.manual_stop = None;
                            value
                        }),
                    },
                );
            }
            current.0 = Revision::parse("8").unwrap();
            current.1 = LaunchTarget {
                config_path: payload.0,
                state_dir: payload.1,
                source: payload.2,
                candidate_id: payload.3,
            };
            accepted(request)
        }
        other => panic!("unexpected {other:?}"),
    });

    let first = CoreManager::with_client(fixture.client());
    let status = first.status().unwrap();
    assert_eq!(status.launch_target.as_ref().unwrap(), &target);
    let reply = first
        .configure_target(
            Revision::parse("7").unwrap(),
            LaunchTarget {
                config_path: "/tmp/target-a/config.toml".into(),
                state_dir: "/tmp/target-a/state".into(),
                source: "bundled".into(),
                candidate_id: "candidate-a".into(),
            },
            OperationId::parse("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa").unwrap(),
        )
        .unwrap();
    assert!(reply.error.is_none());

    // A second GUI with the old view is rejected with the same authoritative
    // status, never a second reservation or a silent overwrite.
    let second = CoreManager::with_client(fixture.client());
    let stale = second
        .configure_target(
            Revision::parse("7").unwrap(),
            LaunchTarget {
                config_path: "/tmp/target-b/config.toml".into(),
                state_dir: "/tmp/target-b/state".into(),
                source: "bundled".into(),
                candidate_id: "candidate-b".into(),
            },
            OperationId::parse("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb").unwrap(),
        )
        .unwrap();
    let error = stale.error.expect("revision conflict");
    assert_eq!(error.code, CODE_REVISION_CONFLICT);
    assert_eq!(error.current_status.unwrap().launch_target.unwrap(), target);
}

#[test]
fn legacy_core_never_enables_idle_upgrade() {
    let legacy = match decode_reply(&wire("legacy-hello-response.json"))
        .unwrap()
        .result
        .unwrap()
    {
        ReplyResult::Hello(value) => value,
        other => panic!("not hello: {other:?}"),
    };
    assert!(legacy.supports(CAPABILITY_ACTIVATE));
    assert!(!legacy.supports(CAPABILITY_FORCE_STOP));
    assert!(
        !hello().capabilities.is_empty(),
        "current manager advertises force_stop"
    );
    assert!(hello().supports(CAPABILITY_FORCE_STOP));
    let status = status_fixture("status-command-results.json");
    assert!(
        !status.auto_policy.enabled,
        "upgrades stay opt-in unless the manager explicitly enables them"
    );
}

#[test]
fn settings_authority_overrides_stale_cache_and_protects_background_paths() {
    use crate::{settings::RouterSource, settings::SettingsStore};
    use std::sync::Arc;

    let status_value = status_fixture("status-manual-stop.json");
    let fixture = Fixture::start(move |request| status(request, status_value.clone()));
    let core = Arc::new(CoreManager::with_client(fixture.client()));
    let home = tempfile::tempdir().unwrap();
    let stale = serde_json::json!({
        "router_source": "bundled",
        "router_path": "",
        "config_path": "/tmp/stale/config.toml",
        "state_dir": "/tmp/stale/state",
        "auto_start_core": false
    });
    let dir = home.path().join("gui");
    fs::create_dir_all(&dir).unwrap();
    let path = dir.join("gui-settings.json");
    fs::write(&path, serde_json::to_vec(&stale).unwrap()).unwrap();
    fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();

    let store = SettingsStore::new(home.path().into(), dir, core.clone());
    let effective = store.get().unwrap();
    assert_eq!(
        effective.config_path.as_deref(),
        Some("/tmp/router-config.toml"),
        "manager launch_target is authoritative over stale GUI JSON"
    );
    assert_eq!(effective.state_dir.as_deref(), Some("/tmp/router-state"));
    let mut changed = effective.clone();
    changed.state_dir = Some("/tmp/other-state".into());
    assert_eq!(
        store.set(changed),
        Err(crate::manager::ManagerError::from(Code::SettingsInvalid)),
        "a background managed Core still protects config/state paths"
    );
    assert_eq!(store.get().unwrap(), effective);
    assert_eq!(RouterSource::Bundled, effective.router_source);

    let captured = crate::core::settings_revision(&effective).unwrap();
    assert_eq!(Revision::parse(captured.as_str()).unwrap(), captured);
    assert!(captured.as_u64() > 0);
    let mut changed = effective.clone();
    changed.auto_start_core = true;
    assert_ne!(crate::core::settings_revision(&changed).unwrap(), captured);
}

#[test]
fn external_verified_stop_uses_manager_authority_without_local_signal() {
    let fixture = Fixture::start(|request| match request.method {
        Method::Status => status(request, status_fixture("status-manual-stop.json")),
        Method::Stop => accepted(request),
        _ => panic!("unexpected method {:?}", request.method),
    });
    let core = CoreManager::with_client(fixture.client());
    let expected = crate::services::Identity {
        pid: 123,
        started_at: 1_700_000_000_000,
    };
    let reply = core.stop_expected(&expected, true).unwrap();
    assert!(reply.error.is_none());
    let sent = fixture.requests();
    assert_eq!(sent.len(), 2);
    assert_eq!(sent[1].method, Method::Stop);
    match &sent[1].payload {
        Payload::Stop { confirmed_inflight } => assert!(*confirmed_inflight),
        other => panic!("not stop: {other:?}"),
    }
    assert_eq!(sent[1].expected_core.as_ref().unwrap().pid, expected.pid);
}

#[test]
fn spawn_count_for_occupied_or_uncertain_instance_is_zero() {
    use std::sync::atomic::AtomicUsize;

    let home = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let listener = UnixListener::bind(&paths.socket).unwrap();
    fs::set_permissions(&paths.socket, fs::Permissions::from_mode(0o600)).unwrap();
    let stop = Arc::new(AtomicBool::new(false));
    let accepted_stop = stop.clone();
    let worker = thread::spawn(move || {
        listener.set_nonblocking(true).unwrap();
        while !accepted_stop.load(Ordering::Acquire) {
            match listener.accept() {
                Ok((stream, _)) => drop(stream),
                Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => {
                    thread::sleep(Duration::from_millis(2))
                }
                Err(_) => return,
            }
        }
    });
    let spawns = Arc::new(AtomicUsize::new(0));
    let captured = spawns.clone();
    let runtime = Runtime::with_client(
        paths.clone(),
        home.path().to_path_buf(),
        ManagerClient::new(paths.socket.clone()),
    )
    .with_spawner(Arc::new(move |_| {
        captured.fetch_add(1, Ordering::AcqRel);
        Ok(())
    }));
    assert!(runtime.ensure_started().is_err());
    assert_eq!(
        spawns.load(Ordering::Acquire),
        0,
        "an occupied/uncertain socket never starts a second manager or Core"
    );
    stop.store(true, Ordering::Release);
    let _ = worker.join();

    let other = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(other.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    fs::write(&paths.socket, b"not a socket").unwrap();
    let spawns = Arc::new(AtomicUsize::new(0));
    let captured = spawns.clone();
    let runtime = Runtime::with_client(
        paths.clone(),
        other.path().to_path_buf(),
        ManagerClient::new(paths.socket.clone()),
    )
    .with_spawner(Arc::new(move |_| {
        captured.fetch_add(1, Ordering::AcqRel);
        Ok(())
    }));
    assert!(runtime.ensure_started().is_err());
    assert_eq!(spawns.load(Ordering::Acquire), 0);
}

#[test]
fn malformed_missing_and_deep_frames_never_panic() {
    for raw in [
        b"{}".as_slice(),
        br#"{"v":1,"id":"70000000000000000000000000000001","result":null}"#,
        br#"{"v":1,"id":"70000000000000000000000000000001","error":null}"#,
        br#"{"v":1,"id":"70000000000000000000000000000001","method":"hello","payload":null}"#,
    ] {
        assert!(
            decode_request(raw).is_err(),
            "{:?}",
            String::from_utf8_lossy(raw)
        );
        assert!(
            decode_reply(raw).is_err(),
            "{:?}",
            String::from_utf8_lossy(raw)
        );
    }
    let deep_body = format!(
        r#"{{"v":1,"id":"70000000000000000000000000000001","method":"hello","payload":{{"x":{}{}}}}}"#,
        "[".repeat(80),
        "]".repeat(80)
    );
    assert!(decode_request(deep_body.as_bytes()).is_err());
    let deep_reply = format!(
        r#"{{"v":1,"id":"70000000000000000000000000000001","result":null,"error":{{"code":"io","x":{}{}}}}}"#,
        "[".repeat(80),
        "]".repeat(80)
    );
    assert!(decode_reply(deep_reply.as_bytes()).is_err());
}

#[test]
fn manager_client_enforces_one_absolute_deadline_across_slow_io() {
    let dir = tempfile::tempdir().unwrap();
    let socket = dir.path().join("slow.sock");
    let listener = UnixListener::bind(&socket).unwrap();
    let worker = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let mut header = [0u8; 4];
        let _ = stream.read_exact(&mut header);
        let length = u32::from_be_bytes(header) as usize;
        let mut raw = vec![0u8; length];
        let _ = stream.read_exact(&mut raw);
        let mut encoded = (200u32).to_be_bytes().to_vec();
        encoded.extend(std::iter::repeat(b' ').take(200));
        for byte in encoded {
            if stream.write_all(&[byte]).is_err() {
                return;
            }
            thread::sleep(Duration::from_millis(20));
        }
    });
    let client = ManagerClient::with_timeout(socket, Duration::from_millis(180));
    let request = Request::hello(OperationId::parse("11111111111111111111111111111111").unwrap());
    let started = std::time::Instant::now();
    assert_eq!(client.call(&request), Err(Code::Timeout));
    assert!(started.elapsed() < Duration::from_secs(1));
    let _ = worker.join();
}

#[test]
fn legacy_manager_has_no_force_capability_and_receives_no_mutation() {
    let fixture = Fixture::start_legacy(accepted);
    let core = CoreManager::with_client(fixture.client());
    let target = ForceStopTarget::new(
        Revision::parse("9007199254740993").unwrap(),
        Identity {
            pid: 123,
            started_at: 1_700_000_000_000,
        },
        OperationId::parse("22222222222222222222222222222222").unwrap(),
    )
    .unwrap();
    assert_eq!(
        core.force_stop(
            target,
            OperationId::parse("11111111111111111111111111111111").unwrap()
        ),
        Err(crate::manager::ManagerError::from(Code::Unsupported))
    );
    assert!(fixture.requests().is_empty());
}

#[test]
fn uncertain_force_ack_keeps_the_original_request_id_without_replay() {
    let dir = tempfile::tempdir().unwrap();
    let socket = dir.path().join("manager.sock");
    let listener = UnixListener::bind(&socket).unwrap();
    let worker = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let mut header = [0u8; 4];
        stream.read_exact(&mut header).unwrap();
        let length = u32::from_be_bytes(header) as usize;
        let mut raw = vec![0u8; length];
        stream.read_exact(&mut raw).unwrap();
        let request = decode_request(&raw).unwrap();
        if request.method == Method::Hello {
            let reply = Reply::success(request.id.clone(), ReplyResult::Hello(hello()));
            let encoded = reply.to_bytes().unwrap();
            let mut frame = (encoded.len() as u32).to_be_bytes().to_vec();
            frame.extend_from_slice(&encoded);
            stream.write_all(&frame).unwrap();
            let (mut stream, _) = listener.accept().unwrap();
            let mut header = [0u8; 4];
            stream.read_exact(&mut header).unwrap();
            let length = u32::from_be_bytes(header) as usize;
            let mut raw = vec![0u8; length];
            stream.read_exact(&mut raw).unwrap();
            let request = decode_request(&raw).unwrap();
            assert_eq!(request.method, Method::ForceStop);
        }
        // Drop the connection without a reply: delivery is uncertain.
    });
    let core = CoreManager::with_client(ManagerClient::new(socket));
    let target = ForceStopTarget::new(
        Revision::parse("9007199254740993").unwrap(),
        Identity {
            pid: 123,
            started_at: 1_700_000_000_000,
        },
        OperationId::parse("22222222222222222222222222222222").unwrap(),
    )
    .unwrap();
    let id = OperationId::parse("11111111111111111111111111111111").unwrap();
    let error = core.force_stop(target, id.clone()).unwrap_err();
    assert_eq!(error.request_id, Some(id));
    assert!(matches!(error.code, Code::ConnectFailed | Code::Io));
    worker.join().unwrap();
}

#[test]
fn post_acceptance_status_failure_retains_the_accepted_operation_id() {
    let home = tempfile::tempdir().unwrap();
    let socket = home.path().join("manager.sock");
    let listener = UnixListener::bind(&socket).unwrap();
    let captured_socket = socket.clone();
    let worker = thread::spawn(move || {
        // accepted tool command, then the manager dies before status polling.
        let (mut stream, _) = listener.accept().unwrap();
        let mut header = [0u8; 4];
        stream.read_exact(&mut header).unwrap();
        let length = u32::from_be_bytes(header) as usize;
        let mut raw = vec![0u8; length];
        stream.read_exact(&mut raw).unwrap();
        let request = decode_request(&raw).unwrap();
        assert_eq!(request.method, Method::RunTool);
        let reply = accepted(&request);
        let encoded = reply.to_bytes().unwrap();
        let mut frame = (encoded.len() as u32).to_be_bytes().to_vec();
        frame.extend_from_slice(&encoded);
        stream.write_all(&frame).unwrap();
        fs::remove_file(captured_socket).unwrap();
    });
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let runtime =
        Runtime::with_client(paths, home.path().to_path_buf(), ManagerClient::new(socket));
    let error = runtime
        .run_tool_confirmed(Revision::parse("10").unwrap(), "init", "candidate-a".into())
        .unwrap_err();
    assert_partial_eq_request_id(&error);
    worker.join().unwrap();
}

fn assert_partial_eq_request_id(error: &ManagerError) {
    assert!(
        error.request_id.is_some(),
        "accepted ID retained: {error:?}"
    );
}

#[test]
fn configure_completion_poll_failure_retains_the_accepted_request_id() {
    let home = tempfile::tempdir().unwrap();
    let socket = home.path().join("manager.sock");
    let listener = UnixListener::bind(&socket).unwrap();
    let captured_socket = socket.clone();
    let worker = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let mut header = [0u8; 4];
        stream.read_exact(&mut header).unwrap();
        let length = u32::from_be_bytes(header) as usize;
        let mut raw = vec![0u8; length];
        stream.read_exact(&mut raw).unwrap();
        let request = decode_request(&raw).unwrap();
        assert_eq!(request.method, Method::ConfigureTarget);
        let reply = accepted(&request);
        let encoded = reply.to_bytes().unwrap();
        let mut frame = (encoded.len() as u32).to_be_bytes().to_vec();
        frame.extend_from_slice(&encoded);
        stream.write_all(&frame).unwrap();
        fs::remove_file(captured_socket).unwrap();
    });
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let runtime =
        Runtime::with_client(paths, home.path().to_path_buf(), ManagerClient::new(socket));
    let target = LaunchTarget {
        config_path: home
            .path()
            .join("config.toml")
            .to_string_lossy()
            .into_owned(),
        state_dir: home.path().join("state").to_string_lossy().into_owned(),
        source: "bundled".into(),
        candidate_id: "candidate-a".into(),
    };
    let error = runtime
        .configure_target_confirmed(Revision::parse("10").unwrap(), target)
        .unwrap_err();
    assert_eq!(error.code, Code::ConnectFailed);
    assert_partial_eq_request_id(&error);
    worker.join().unwrap();
}

#[derive(Clone)]
struct ProductionFlow {
    revision: u64,
    candidate: Option<CandidateStatus>,
    target: Option<LaunchTarget>,
    core: CoreStatus,
    receipts: Vec<CommandReceipt>,
    initialized: bool,
    build: super::Build,
}

fn production_status(state: &ProductionFlow) -> ManagerStatus {
    ManagerStatus {
        revision: Revision::from_u64(state.revision),
        manager_build: hello().manager_build,
        core: state.core.clone(),
        launch_target: state.target.clone(),
        candidate: state.candidate.clone(),
        job: None,
        recent_commands: state.receipts.clone(),
        auto_policy: AutoPolicy { enabled: false },
        skipped_candidates: vec![],
        manual_stop: None,
    }
}

#[test]
fn candidate_reuse_rejects_a_stale_expected_revision_instead_of_returning_fresh_status() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, build) = super::bootstrap::fixture_app(app_root.path(), "stale-candidate");
    let value = Arc::new(Mutex::new(super::ManagerStatus {
        revision: Revision::from_u64(11),
        manager_build: hello().manager_build,
        core: CoreStatus {
            state: "unverified".into(),
            identity: None,
            build: None,
        },
        launch_target: None,
        candidate: Some(CandidateStatus {
            candidate_id: build.build_id.clone(),
            build: build.clone(),
            source_build_id: "source".into(),
            state: "prepared".into(),
        }),
        job: None,
        recent_commands: vec![],
        auto_policy: AutoPolicy { enabled: false },
        skipped_candidates: vec![],
        manual_stop: None,
    }));
    let captured = value.clone();
    let fixture = Fixture::start(move |request| status(request, captured.lock().unwrap().clone()));
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let error = runtime
        .prepare_candidate(Some(&Revision::from_u64(10)))
        .unwrap_err();
    assert_eq!(error.code, Code::RevisionConflict);
    assert_eq!(error.current_status.unwrap().revision.as_str(), "11");
    assert!(fixture
        .requests()
        .iter()
        .all(|request| request.method == Method::Status));
}

#[test]
fn custom_registration_respects_the_submitted_expected_revision() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = super::bootstrap::fixture_app(app_root.path(), "stale-custom");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let manager = HelloResult {
        kind: "hello".into(),
        manager_build: hello().manager_build,
        manager_ipc: ManagerIpc { major: 1, minor: 0 },
        capabilities: vec![
            CAPABILITY_MANAGER_OWNED_CUSTOM_V1.into(),
            CAPABILITY_MANAGER_HANDOFF_CLAIM_V1.into(),
            CAPABILITY_MANAGER_OPERATION_RESULT_V1.into(),
        ],
    };
    let fixture = Fixture::start_dynamic(
        move |request| {
            assert_eq!(request.method, Method::Status);
            let mut value = status_fixture("status-manual-stop.json");
            value.revision = Revision::from_u64(11);
            value.core.state = "absent".into();
            value.core.identity = None;
            value.core.build = None;
            value.manual_stop = None;
            status(request, value)
        },
        Arc::new(Mutex::new(manager)),
    );
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let error = runtime
        .register_custom(
            "/tmp/custom-router",
            Revision::from_u64(12_345),
            &Revision::from_u64(10),
        )
        .unwrap_err();
    assert_eq!(error.code, Code::RevisionConflict);
    assert_eq!(error.current_status.unwrap().revision.as_str(), "11");
    assert!(
        fixture
            .requests()
            .iter()
            .all(|request| request.method == Method::Status),
        "a stale custom registration must not hand off or stage"
    );
}

#[test]
fn handoff_restart_respects_the_submitted_expected_revision() {
    use crate::manager::bootstrap::write_candidate;
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = super::bootstrap::fixture_app(app_root.path(), "stale-handoff");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let build = super::Build {
        version: "successor".into(),
        commit: "1".repeat(40),
        code_sha256: "2".repeat(64),
        binary_sha256: "3".repeat(64),
        build_id: format!("{}-{}", "1".repeat(40), "3".repeat(64)),
    };
    let candidate = write_candidate(&paths, &build, true);
    let fixture = Fixture::start(move |request| {
        assert_eq!(request.method, Method::Status);
        let mut value = status_fixture("status-manual-stop.json");
        value.revision = Revision::from_u64(21);
        value.core.state = "absent".into();
        value.core.identity = None;
        value.core.build = None;
        value.manual_stop = None;
        status(request, value)
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let error = runtime
        .handoff_and_restart(&candidate.candidate_id, Some(&Revision::from_u64(20)))
        .unwrap_err();
    assert_eq!(error.code, Code::RevisionConflict);
    assert_eq!(error.current_status.unwrap().revision.as_str(), "21");
    assert!(
        fixture
            .requests()
            .iter()
            .all(|request| request.method == Method::Status),
        "a stale handoff must not submit the successor request"
    );
}

#[test]
fn first_start_chains_prepare_configure_fresh_init_and_explicit_start_revisions() {
    use crate::{settings::RouterSource, settings::SettingsStore};
    let home = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, expected_build) = super::bootstrap::fixture_app(app_root.path(), "current");
    let initial = ProductionFlow {
        revision: 10,
        candidate: Some(CandidateStatus {
            candidate_id: "old-candidate".into(),
            build: super::Build {
                version: "old".into(),
                commit: "d".repeat(40),
                code_sha256: "e".repeat(64),
                binary_sha256: "f".repeat(64),
                build_id: format!("{}-{}", "d".repeat(40), "f".repeat(64)),
            },
            source_build_id: "old-source".into(),
            state: "prepared".into(),
        }),
        target: None,
        core: CoreStatus {
            state: "unverified".into(),
            identity: None,
            build: None,
        },
        receipts: vec![],
        initialized: false,
        build: expected_build.clone(),
    };
    let state = Arc::new(Mutex::new(initial));
    let captured = state.clone();
    let fixture = Fixture::start(move |request| {
        let mut state = captured.lock().unwrap();
        if request.method == Method::Status {
            return status(request, production_status(&state));
        }
        let expected = request
            .expected_revision
            .as_ref()
            .expect("mutation revision");
        assert_eq!(expected.as_u64(), state.revision);
        state.revision += 1;
        let id = request.id.clone();
        let mut result = "".to_owned();
        match &request.payload {
            Payload::PrepareCandidate { .. } => {
                state.candidate = Some(CandidateStatus {
                    candidate_id: state.build.build_id.clone(),
                    build: state.build.clone(),
                    source_build_id: "source-current".into(),
                    state: "prepared".into(),
                });
                result = "candidate_prepared".into();
            }
            Payload::ConfigureTarget {
                config_path,
                state_dir,
                source,
                candidate_id,
            } => {
                state.target = Some(LaunchTarget {
                    config_path: config_path.clone(),
                    state_dir: state_dir.clone(),
                    source: source.clone(),
                    candidate_id: candidate_id.clone(),
                });
            }
            Payload::RunTool { kind, .. } => {
                assert_eq!(kind, "init");
                state.initialized = true;
            }
            Payload::Start { candidate_id } => {
                assert_eq!(candidate_id, &state.build.build_id);
                state.core = CoreStatus {
                    state: "verified".into(),
                    identity: Some(Identity {
                        pid: 999,
                        started_at: 1_700_000_000_000,
                    }),
                    build: Some(state.build.clone()),
                };
            }
            other => panic!("unexpected {other:?}"),
        }
        state.receipts = vec![CommandReceipt {
            id: id.clone(),
            request_digest: "a".repeat(64),
            accepted_revision: Revision::from_u64(state.revision),
            state: "completed".into(),
            result_code: result,
        }];
        Reply::success(
            id.clone(),
            ReplyResult::Accepted(CommandAccepted {
                kind: "accepted".into(),
                operation_id: id,
                accepted_revision: Revision::from_u64(state.revision),
            }),
        )
    });
    let runtime = Runtime::with_client(paths.clone(), home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone())
        .with_executable(app.join("Contents/MacOS/sluice-gui"));
    let current = store
        .set(crate::settings::Settings {
            router_source: RouterSource::Bundled,
            router_path: String::new(),
            config_path: None,
            state_dir: None,
            auto_start_core: false,
        })
        .unwrap();
    let _ = current;
    let state_before = core.start(&store).unwrap();
    assert_eq!(state_before.kind, "running");
    assert_eq!(state_before.revision, "14");
    let mutations: Vec<_> = fixture
        .requests()
        .into_iter()
        .filter(|request| request.method != Method::Status)
        .collect();
    let methods: Vec<_> = mutations.iter().map(|request| request.method).collect();
    assert_eq!(
        methods,
        vec![
            Method::PrepareCandidate,
            Method::ConfigureTarget,
            Method::RunTool,
            Method::Start
        ],
        "the exact resulting revision must be chained into the next mutation"
    );
    let revisions: Vec<_> = mutations
        .iter()
        .map(|request| {
            request
                .expected_revision
                .as_ref()
                .unwrap()
                .as_str()
                .to_owned()
        })
        .collect();
    assert_eq!(revisions, vec!["10", "11", "12", "13"]);
    assert!(state.lock().unwrap().initialized);
}

#[test]
fn persisted_default_target_retries_fresh_init_and_reopen_without_skipping_configuration() {
    use crate::{settings::RouterSource, settings::SettingsStore};
    let home = tempfile::tempdir().unwrap();
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, expected_build) = super::bootstrap::fixture_app(app_root.path(), "retry-init");
    super::bootstrap::write_candidate_exact(
        &paths,
        &expected_build,
        &fs::read(app.join("Contents/MacOS/sluice")).unwrap(),
        true,
    );
    let state = Arc::new(Mutex::new(ProductionFlow {
        revision: 20,
        candidate: None,
        target: None,
        core: CoreStatus {
            state: "unverified".into(),
            identity: None,
            build: None,
        },
        receipts: vec![],
        initialized: false,
        build: expected_build.clone(),
    }));
    let attempts = Arc::new(Mutex::new(0usize));
    let seen_attempts = attempts.clone();
    let captured = state.clone();
    let fixture = Fixture::start(move |request| {
        let mut state = captured.lock().unwrap();
        if request.method == Method::Status {
            return status(request, production_status(&state));
        }
        assert_eq!(
            request.expected_revision.as_ref().unwrap().as_u64(),
            state.revision
        );
        state.revision += 1;
        let id = request.id.clone();
        let mut result = String::new();
        let mut receipt_state = "completed";
        match &request.payload {
            Payload::PrepareCandidate { .. } => {
                state.candidate = Some(CandidateStatus {
                    candidate_id: state.build.build_id.clone(),
                    build: state.build.clone(),
                    source_build_id: "source-current".into(),
                    state: "prepared".into(),
                });
                result = "candidate_prepared".into();
            }
            Payload::ConfigureTarget {
                config_path,
                state_dir,
                source,
                candidate_id,
            } => {
                state.target = Some(LaunchTarget {
                    config_path: config_path.clone(),
                    state_dir: state_dir.clone(),
                    source: source.clone(),
                    candidate_id: candidate_id.clone(),
                });
            }
            Payload::RunTool { kind, .. } => {
                assert_eq!(kind, "init");
                let mut attempt = seen_attempts.lock().unwrap();
                *attempt += 1;
                if *attempt == 1 {
                    // Simulate a failed init after configure was committed but
                    // before any config/state file was written.
                    receipt_state = "failed";
                    result = "io".into();
                } else {
                    state.initialized = true;
                }
            }
            Payload::Start { candidate_id } => {
                assert_eq!(candidate_id, &state.build.build_id);
                state.core = CoreStatus {
                    state: "verified".into(),
                    identity: Some(Identity {
                        pid: 1001,
                        started_at: 1_700_000_000_111,
                    }),
                    build: Some(state.build.clone()),
                };
            }
            other => panic!("unexpected {other:?}"),
        }
        state.receipts = vec![CommandReceipt {
            id: id.clone(),
            request_digest: "a".repeat(64),
            accepted_revision: Revision::from_u64(state.revision),
            state: receipt_state.into(),
            result_code: result,
        }];
        Reply::success(
            id.clone(),
            ReplyResult::Accepted(CommandAccepted {
                kind: "accepted".into(),
                operation_id: id,
                accepted_revision: Revision::from_u64(state.revision),
            }),
        )
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone())
        .with_executable(app.join("Contents/MacOS/sluice-gui"));
    store
        .set(crate::settings::Settings {
            router_source: RouterSource::Bundled,
            router_path: String::new(),
            config_path: None,
            state_dir: None,
            auto_start_core: false,
        })
        .unwrap();
    let first = core.start(&store).unwrap_err();
    assert_eq!(first.code, Code::Io, "first init failure is reported");
    let reopened = store.get().unwrap();
    assert!(
        reopened.config_path.is_some(),
        "approved default target is already persisted for reopen: {reopened:?} target={:?}",
        state.lock().unwrap().target
    );
    assert!(!home.path().join("config.toml").exists());
    let running = core.start(&store).unwrap();
    assert_eq!(running.kind, "running");
    assert_eq!(*attempts.lock().unwrap(), 2, "retry must run init again");
    assert!(state.lock().unwrap().initialized);
}

#[test]
fn default_selection_never_initializes_an_authority_approved_custom_target() {
    use crate::manager::bootstrap::write_candidate;
    use crate::settings::SettingsStore;
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = super::bootstrap::fixture_app(app_root.path(), "custom-authority");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let custom_build = super::Build {
        version: "custom-authority".into(),
        commit: String::new(),
        code_sha256: "6".repeat(64),
        binary_sha256: "7".repeat(64),
        build_id: format!("custom-{}", "7".repeat(64)),
    };
    let candidate = write_candidate(&paths, &custom_build, false);
    let target = LaunchTarget {
        config_path: home
            .path()
            .join("approved/config.toml")
            .to_string_lossy()
            .into_owned(),
        state_dir: home
            .path()
            .join("approved/state")
            .to_string_lossy()
            .into_owned(),
        source: "custom".into(),
        candidate_id: candidate.candidate_id.clone(),
    };
    let state = Arc::new(Mutex::new(ProductionFlow {
        revision: 70,
        candidate: None,
        target: Some(target),
        core: CoreStatus {
            state: "absent".into(),
            identity: None,
            build: None,
        },
        receipts: vec![],
        initialized: false,
        build: candidate.build.clone(),
    }));
    let initialized = Arc::new(Mutex::new(false));
    let seen_init = initialized.clone();
    let captured = state.clone();
    let fixture = Fixture::start(move |request| {
        let mut state = captured.lock().unwrap();
        if request.method == Method::Status {
            return status(request, production_status(&state));
        }
        let id = request.id.clone();
        match &request.payload {
            Payload::RunTool { kind, .. } => {
                assert_eq!(kind, "init");
                *seen_init.lock().unwrap() = true;
                Reply::failure(
                    id,
                    ReplyError {
                        code: "transaction_busy".into(),
                        current_status: None,
                    },
                )
            }
            Payload::Start { candidate_id } => {
                assert_eq!(candidate_id, &candidate.candidate_id);
                state.core = CoreStatus {
                    state: "verified".into(),
                    identity: Some(Identity {
                        pid: 901,
                        started_at: 1_700_000_002_000,
                    }),
                    build: Some(state.build.clone()),
                };
                state.revision += 1;
                state.receipts = vec![CommandReceipt {
                    id: id.clone(),
                    request_digest: "a".repeat(64),
                    accepted_revision: Revision::from_u64(state.revision),
                    state: "completed".into(),
                    result_code: String::new(),
                }];
                accepted(request)
            }
            other => panic!("unexpected {other:?}"),
        }
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone())
        .with_executable(app.join("Contents/MacOS/sluice-gui"));
    let settings_path = home.path().join("gui/gui-settings.json");
    fs::create_dir_all(settings_path.parent().unwrap()).unwrap();
    fs::write(
        &settings_path,
        serde_json::to_vec(&serde_json::json!({
            "router_source": "bundled",
            "router_path": "",
            "config_path": null,
            "state_dir": null,
            "auto_start_core": false
        }))
        .unwrap(),
    )
    .unwrap();
    fs::set_permissions(&settings_path, fs::Permissions::from_mode(0o600)).unwrap();
    let started = core.start(&store).unwrap();
    assert_eq!(started.kind, "running");
    assert!(
        !*initialized.lock().unwrap(),
        "a custom authority target must not receive default init"
    );
    assert!(fixture
        .requests()
        .iter()
        .all(|request| matches!(request.method, Method::Status | Method::Start)));
}

#[test]
fn explicit_start_reuses_the_approved_custom_target_instead_of_restaging_its_private_copy() {
    use crate::manager::bootstrap::write_candidate;
    use crate::settings::SettingsStore;
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, _) = super::bootstrap::fixture_app(app_root.path(), "custom-start");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let custom_build = super::Build {
        version: "custom".into(),
        commit: String::new(),
        code_sha256: "4".repeat(64),
        binary_sha256: "5".repeat(64),
        build_id: format!("custom-{}", "5".repeat(64)),
    };
    let candidate = write_candidate(&paths, &custom_build, false);
    let target = LaunchTarget {
        config_path: home
            .path()
            .join("custom/config.toml")
            .to_string_lossy()
            .into_owned(),
        state_dir: home
            .path()
            .join("custom/state")
            .to_string_lossy()
            .into_owned(),
        source: "custom".into(),
        candidate_id: candidate.candidate_id.clone(),
    };
    let flow = Arc::new(Mutex::new(ProductionFlow {
        revision: 60,
        candidate: Some(CandidateStatus {
            candidate_id: candidate.candidate_id.clone(),
            build: candidate.build.clone(),
            source_build_id: "source-custom".into(),
            state: "prepared".into(),
        }),
        target: Some(target.clone()),
        core: CoreStatus {
            state: "absent".into(),
            identity: None,
            build: None,
        },
        receipts: vec![],
        initialized: false,
        build: candidate.build.clone(),
    }));
    let state = flow.clone();
    let used = Arc::new(Mutex::new(None::<String>));
    let used_candidate = used.clone();
    let fixture = Fixture::start(move |request| {
        let mut state = state.lock().unwrap();
        if request.method == Method::Status {
            return status(request, production_status(&state));
        }
        assert_eq!(request.method, Method::Start);
        assert_eq!(
            request.expected_revision.as_ref().unwrap().as_u64(),
            state.revision
        );
        match &request.payload {
            Payload::Start { candidate_id } => {
                *used_candidate.lock().unwrap() = Some(candidate_id.clone());
                state.core = CoreStatus {
                    state: "verified".into(),
                    identity: Some(Identity {
                        pid: 321,
                        started_at: 1_700_000_001_000,
                    }),
                    build: Some(state.build.clone()),
                };
                state.revision += 1;
                let id = request.id.clone();
                state.receipts = vec![CommandReceipt {
                    id: id.clone(),
                    request_digest: "a".repeat(64),
                    accepted_revision: Revision::from_u64(state.revision),
                    state: "completed".into(),
                    result_code: String::new(),
                }];
                Reply::success(
                    id,
                    ReplyResult::Accepted(CommandAccepted {
                        kind: "accepted".into(),
                        operation_id: request.id.clone(),
                        accepted_revision: Revision::from_u64(state.revision),
                    }),
                )
            }
            other => panic!("unexpected {other:?}"),
        }
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone())
        .with_executable(app.join("Contents/MacOS/sluice-gui"));
    let settings_path = home.path().join("gui/gui-settings.json");
    fs::create_dir_all(settings_path.parent().unwrap()).unwrap();
    fs::write(
        &settings_path,
        serde_json::to_vec(&serde_json::json!({
            "router_source": "custom",
            "router_path": "/tmp/original-custom-router",
            "config_path": target.config_path,
            "state_dir": target.state_dir,
            "auto_start_core": false
        }))
        .unwrap(),
    )
    .unwrap();
    fs::set_permissions(&settings_path, fs::Permissions::from_mode(0o600)).unwrap();
    let state = core.start(&store).unwrap();
    assert_eq!(state.kind, "running");
    assert_eq!(
        used.lock().unwrap().as_deref(),
        Some(candidate.candidate_id.as_str())
    );
    assert!(fixture
        .requests()
        .iter()
        .all(|request| matches!(request.method, Method::Status | Method::Start)));
}

#[test]
fn settings_save_keeps_the_revision_the_gui_observed_and_returns_typed_conflict() {
    use crate::settings::SettingsStore;
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, build) = super::bootstrap::fixture_app(app_root.path(), "settings");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let target = LaunchTarget {
        config_path: home
            .path()
            .join("a/config.toml")
            .to_string_lossy()
            .into_owned(),
        state_dir: home.path().join("a/state").to_string_lossy().into_owned(),
        source: "bundled".into(),
        candidate_id: build.build_id.clone(),
    };
    let flow = Arc::new(Mutex::new((
        10u64,
        Some(target.clone()),
        Some(CandidateStatus {
            candidate_id: build.build_id.clone(),
            build: build.clone(),
            source_build_id: "source".into(),
            state: "prepared".into(),
        }),
    )));
    let captured = flow.clone();
    let fixture = Fixture::start(move |request| {
        let (revision, target, candidate) = captured.lock().unwrap().clone();
        if request.method == Method::Status {
            let mut value = status_fixture("status-manual-stop.json");
            value.revision = Revision::from_u64(revision);
            value.launch_target = target;
            value.candidate = candidate;
            value.core.state = "absent".into();
            value.core.identity = None;
            value.core.build = None;
            value.manual_stop = None;
            return status(request, value);
        }
        panic!("stale save must not issue a mutation: {:?}", request.method);
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone())
        .with_executable(app.join("Contents/MacOS/sluice-gui"));
    let observed = store.get().unwrap();
    assert_eq!(
        observed.config_path.as_deref(),
        Some(target.config_path.as_str())
    );
    // Another GUI advances the authority after this GUI observed revision 10.
    flow.lock().unwrap().0 = 11;
    let mut next = observed;
    next.config_path = Some(
        home.path()
            .join("b/config.toml")
            .to_string_lossy()
            .into_owned(),
    );
    next.state_dir = Some(home.path().join("b/state").to_string_lossy().into_owned());
    let error = store.set(next).unwrap_err();
    assert_eq!(error.code, Code::RevisionConflict);
    assert_eq!(
        error.current_status.unwrap().revision.as_str(),
        "11",
        "typed rejection keeps the current authority instead of rebasing"
    );
    assert!(fixture
        .requests()
        .iter()
        .all(|request| request.method == Method::Status));
}

#[test]
fn background_read_never_rebases_an_inflight_settings_edit() {
    use crate::settings::SettingsStore;
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, build) = super::bootstrap::fixture_app(app_root.path(), "edit-snapshot");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let target = LaunchTarget {
        config_path: home
            .path()
            .join("a/config.toml")
            .to_string_lossy()
            .into_owned(),
        state_dir: home.path().join("a/state").to_string_lossy().into_owned(),
        source: "bundled".into(),
        candidate_id: build.build_id.clone(),
    };
    let flow = Arc::new(Mutex::new((10u64, target.clone())));
    let captured = flow.clone();
    let fixture = Fixture::start(move |request| {
        let (revision, target) = captured.lock().unwrap().clone();
        if request.method == Method::Status {
            let mut value = status_fixture("status-manual-stop.json");
            value.revision = Revision::from_u64(revision);
            value.launch_target = Some(target);
            value.core.state = "absent".into();
            value.core.identity = None;
            value.core.build = None;
            value.manual_stop = None;
            return status(request, value);
        }
        panic!("stale edit must not issue a mutation: {:?}", request.method);
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let core = Arc::new(CoreManager::from_runtime(runtime));
    let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone())
        .with_executable(app.join("Contents/MacOS/sluice-gui"));
    let edit = store.get().unwrap();
    let expected = store
        .observed_revision()
        .expect("renderer-visible authority revision");
    assert_eq!(expected.as_str(), "10");
    // A background read observes a newer authority while the renderer still
    // holds the immutable edit snapshot.
    flow.lock().unwrap().0 = 11;
    let _background = store.get().unwrap();
    let mut next = edit;
    next.config_path = Some(
        home.path()
            .join("b/config.toml")
            .to_string_lossy()
            .into_owned(),
    );
    next.state_dir = Some(home.path().join("b/state").to_string_lossy().into_owned());
    let error = store.set_with_revision(next, Some(expected)).unwrap_err();
    assert_eq!(error.code, Code::RevisionConflict);
    assert_eq!(error.current_status.unwrap().revision.as_str(), "11");
}

#[test]
fn settings_mutation_fails_closed_while_manager_authority_is_unknown() {
    use crate::settings::{Settings, SettingsStore};
    let home = tempfile::tempdir().unwrap();
    let core = Arc::new(CoreManager::with_client(ManagerClient::new(
        home.path().join("absent-manager.sock"),
    )));
    let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core);
    assert_eq!(
        store.set(Settings::defaults(home.path())),
        Err(ManagerError::from(Code::ConnectFailed)),
        "an unobserved manager never acknowledges a settings mutation"
    );
    assert!(
        !home.path().join("gui/gui-settings.json").exists(),
        "failed authority observation wrote no compatibility cache"
    );
}

#[test]
fn typed_configure_action_cannot_retarget_a_running_core() {
    let target_a = LaunchTarget {
        config_path: "/tmp/a/config.toml".into(),
        state_dir: "/tmp/a/state".into(),
        source: "bundled".into(),
        candidate_id: "candidate-a".into(),
    };
    let fixture = Fixture::start(move |request| {
        let mut value = status_fixture("status-command-results.json");
        value.core.state = "verified".into();
        value.launch_target = Some(target_a.clone());
        status(request, value)
    });
    let core = CoreManager::with_client(fixture.client());
    let error = core
        .manager_action(ManagerAction::ConfigureTarget {
            expected_revision: Revision::parse("9007199254741000").unwrap(),
            config_path: "/tmp/b/config.toml".into(),
            state_dir: "/tmp/b/state".into(),
            source: "bundled".into(),
            candidate_id: "candidate-b".into(),
        })
        .unwrap_err();
    assert_eq!(error.code, Code::CoreRunning);
    assert!(
        fixture
            .requests()
            .iter()
            .all(|request| request.method == Method::Status),
        "no configure frame was sent"
    );
}

#[test]
fn cached_bootstrap_candidate_is_revalidated_from_manifest_and_actual_bytes() {
    use crate::manager::bootstrap::write_candidate;
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, build) = super::bootstrap::fixture_app(app_root.path(), "cached");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let candidate = write_candidate(&paths, &build, true);
    let runtime = Runtime::with_client(paths.clone(), home.path().to_path_buf(), fixture_client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    runtime.validate_candidate(&candidate).unwrap();
    runtime.seed_cached_candidate(candidate.clone());
    assert_eq!(
        runtime.cached_candidate_id().as_deref(),
        Some(candidate.candidate_id.as_str())
    );
    runtime.validate_candidate(&candidate).unwrap();
    let manifest = fs::read(&candidate.manifest_path).unwrap();
    let mut tampered: serde_json::Value = serde_json::from_slice(&manifest).unwrap();
    tampered["build"]["binary_sha256"] = serde_json::json!("0".repeat(64));
    tampered["build"]["build_id"] =
        serde_json::json!(format!("{}-{}", "a".repeat(40), "0".repeat(64)));
    fs::write(
        &candidate.manifest_path,
        serde_json::to_vec(&tampered).unwrap(),
    )
    .unwrap();
    assert_eq!(
        runtime.validate_candidate(&candidate),
        Err(Code::Protocol),
        "cached candidate manifest identity is checked before every execution"
    );
    fs::write(&candidate.manifest_path, &manifest).unwrap();
    runtime.validate_candidate(&candidate).unwrap();
    let mut bytes = fs::read(&candidate.path).unwrap();
    bytes.push(b'x');
    fs::write(&candidate.path, bytes).unwrap();
    assert_eq!(
        runtime.validate_candidate(&candidate),
        Err(Code::Protocol),
        "cached candidate bytes are checked before every execution"
    );
    assert_eq!(runtime.validate_candidate(&candidate), Err(Code::Protocol));
}

fn fixture_client() -> ManagerClient {
    ManagerClient::new(std::env::temp_dir().join("unused-manager.sock"))
}

#[test]
fn preparation_recognizes_the_current_app_build_instead_of_reusing_any_candidate() {
    let home = tempfile::tempdir().unwrap();
    let app_root = tempfile::tempdir().unwrap();
    let (app, build) = super::bootstrap::fixture_app(app_root.path(), "same");
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    let expected = build.clone();
    let fixture = Fixture::start(move |request| {
        let mut value = status_fixture("status-manual-stop.json");
        value.core.state = "absent".into();
        value.core.identity = None;
        value.core.build = None;
        value.manual_stop = None;
        value.candidate = Some(CandidateStatus {
            candidate_id: expected.build_id.clone(),
            build: expected.clone(),
            source_build_id: "current-source".into(),
            state: "prepared".into(),
        });
        status(request, value)
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
    let prepared = runtime.prepare_candidate(None).unwrap();
    assert_eq!(prepared.candidate_id, build.build_id);
    assert!(fixture
        .requests()
        .iter()
        .all(|request| request.method == Method::Status));
}

#[test]
fn cached_guard_repair_executes_only_the_verified_staged_copy() {
    let home = tempfile::tempdir().unwrap();
    let (app, mut build) = super::bootstrap::fixture_app(home.path(), "repair");
    let source = app.join("Contents/MacOS/sluice");
    let script = br#"#!/bin/sh
printf '%s' "$0" > "$HOME/guard-repair-marker"
printf '%s\n' '{"schema_version":1,"status":"attached"}'
"#;
    fs::write(&source, script).unwrap();
    build.binary_sha256 = super::hash::sha256_reader(script.as_slice()).unwrap();
    build.build_id = format!("{}-{}", build.commit, build.binary_sha256);
    let paths = ManagerPaths::for_root(home.path().join("runtime"));
    let staged = super::bootstrap::write_candidate_exact(&paths, &build, script, true);
    let expected = build.clone();
    let fixture = Fixture::start(move |request| {
        let mut value = status_fixture("status-manual-stop.json");
        value.core.state = "absent".into();
        value.core.identity = None;
        value.core.build = None;
        value.manual_stop = None;
        value.candidate = Some(CandidateStatus {
            candidate_id: expected.build_id.clone(),
            build: expected.clone(),
            source_build_id: "current-source".into(),
            state: "prepared".into(),
        });
        status(request, value)
    });
    let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
        .with_tools(source, app);
    let marker = home.path().join("guard-repair-marker");
    assert_eq!(
        runtime.prepare_candidate(None).unwrap().candidate_id,
        build.build_id
    );
    assert_eq!(
        PathBuf::from(fs::read_to_string(&marker).unwrap()),
        staged.path
    );
    fs::remove_file(&marker).unwrap();
    fs::write(&staged.path, script.repeat(2)).unwrap();
    assert_eq!(
        runtime.prepare_candidate(None).unwrap().candidate_id,
        build.build_id
    );
    assert!(
        !marker.exists(),
        "repair executed despite a staged digest mismatch"
    );
    assert!(fixture
        .requests()
        .iter()
        .all(|request| request.method == Method::Status));
}

#[test]
fn preparation_failure_codes_remain_typed_without_exposing_unknown_diagnostics() {
    for token in [
        "runtime_unsupported",
        "source_invalid",
        "source_changed",
        "signature_invalid",
        "bundle_mismatch",
        "team_mismatch",
        "release_manifest_invalid",
        "app_contract_invalid",
        "code_digest_mismatch",
        "binary_digest_mismatch",
        "runtime_io",
        "runtime_version_exists",
        "candidate_invalid",
        "settings_invalid",
    ] {
        assert_eq!(
            serde_json::to_value(code_from_manager(token)).unwrap(),
            token
        );
    }
    assert_eq!(
        code_from_manager("source_invalid PRIVATE_SENTINEL"),
        Code::Protocol
    );
}

#[test]
fn identified_input_accepts_legacy_and_exact_envelope_and_rejects_mixed_shapes() {
    let command =
        serde_json::json!({"action":"set_auto_policy","expected_revision":"12","enabled":false});
    let legacy: ManagerActionInput = serde_json::from_value(command.clone()).unwrap();
    assert!(matches!(
        legacy,
        ManagerActionInput::Legacy(ManagerAction::SetAutoPolicy { .. })
    ));
    let envelope =
        serde_json::json!({"request_id":"11111111111111111111111111111111","command":command});
    let input: ManagerActionInput = serde_json::from_value(envelope.clone()).unwrap();
    assert!(
        matches!(input, ManagerActionInput::Identified { request_id, .. } if request_id.as_str() == "11111111111111111111111111111111")
    );
    let mut invalid = vec![
        serde_json::json!({"command":command}),
        serde_json::json!({"request_id":"11111111111111111111111111111111"}),
    ];
    for id in [
        serde_json::Value::Null,
        serde_json::json!("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"),
        serde_json::json!(""),
        serde_json::json!(3),
    ] {
        let mut value = envelope.clone();
        value["request_id"] = id;
        invalid.push(value);
    }
    for key in ["id", "pid", "signal", "argv", "path", "action"] {
        let mut value = envelope.clone();
        value[key] = serde_json::json!("unexpected");
        invalid.push(value);
        let mut value = command.clone();
        value[key] = serde_json::json!("unexpected");
        invalid.push(value);
    }
    let mut value = envelope.clone();
    value["command"] = serde_json::Value::Null;
    invalid.push(value);
    let mut value = envelope.clone();
    value["command"]["action"] = serde_json::json!("unknown");
    invalid.push(value);
    let mut value = envelope;
    value["command"]["pid"] = serde_json::json!(123);
    invalid.push(value);
    let fixture = Fixture::start(|_| panic!("invalid input reached manager"));
    let core = CoreManager::with_client(fixture.client());
    for value in invalid {
        let decoded = serde_json::from_value::<ManagerActionInput>(value.clone());
        if let Ok(action) = decoded {
            let result = action.execute(&core);
            panic!("accepted malformed input: {value}: {result:?}");
        }
    }
    assert!(fixture.requests().is_empty());
}

#[test]
fn identified_input_preserves_supplied_id_and_captured_cancel_replace_force_targets() {
    let fixture = Fixture::start(|request| {
        if request.method == Method::ScheduleIdleRestart {
            request.expected_core.as_ref().unwrap().validate().unwrap();
        }
        accepted(request)
    });
    let core = CoreManager::with_client(fixture.client());
    let id = "11111111111111111111111111111111";
    let commands = [
        serde_json::json!({"action":"set_auto_policy","expected_revision":"9007199254740993","enabled":false}),
        serde_json::json!({"action":"cancel_idle_restart","expected_revision":"9007199254740993","operation_id":"22222222222222222222222222222222"}),
        serde_json::json!({"action":"schedule_idle_restart","expected_revision":"9007199254740993","expected_core":{"pid":123,"started_at":1700000000000i64},"candidate_id":"captured","replace_operation_id":"33333333333333333333333333333333"}),
        serde_json::json!({"action":"force_stop","target":{"expected_revision":"9007199254740993","expected_core":{"pid":123,"started_at":1700000000000i64},"stop_operation_id":"44444444444444444444444444444444"}}),
    ];
    for command in commands {
        let action: ManagerActionInput =
            serde_json::from_value(serde_json::json!({"request_id":id,"command":command})).unwrap();
        let reply = action.execute(&core).unwrap();
        assert_eq!(reply.id.as_str(), id);
        assert!(
            matches!(reply.result, Some(ReplyResult::Accepted(value)) if value.operation_id.as_str() == id)
        );
    }
    let requests = fixture.requests();
    let mutations: Vec<_> = requests
        .iter()
        .filter(|r| r.method != Method::Hello)
        .collect();
    assert_eq!(mutations.len(), 4);
    for r in &mutations {
        assert_eq!(r.id.as_str(), id);
        assert_eq!(
            r.expected_revision.as_ref().unwrap().as_str(),
            "9007199254740993"
        );
    }
    assert!(
        matches!(&mutations[1].payload, Payload::CancelIdleRestart { operation_id } if operation_id.as_str() == "22222222222222222222222222222222")
    );
    assert!(
        matches!(&mutations[2].payload, Payload::ScheduleIdleRestart { replace_operation_id: Some(operation_id), .. } if operation_id.as_str() == "33333333333333333333333333333333")
    );
    assert!(
        matches!(&mutations[3].payload, Payload::ForceStop { stop_operation_id } if stop_operation_id.as_str() == "44444444444444444444444444444444")
    );
    assert_eq!(mutations[3].expected_core.as_ref().unwrap().pid, 123);
    let legacy: ManagerActionInput = serde_json::from_value(
        serde_json::json!({"action":"set_auto_policy","expected_revision":"12","enabled":true}),
    )
    .unwrap();
    let reply = legacy.execute(&core).unwrap();
    assert_ne!(reply.id.as_str(), id);
    assert!(
        matches!(reply.result, Some(ReplyResult::Accepted(value)) if value.operation_id == reply.id)
    );
}

#[test]
fn identified_input_preserves_every_legacy_action_variant() {
    let commands = [
        (
            serde_json::json!({"action":"prepare_candidate","expected_revision":"12","source_app":"/synthetic/Sluice.app"}),
            Method::PrepareCandidate,
        ),
        (
            serde_json::json!({"action":"start","expected_revision":"12","candidate_id":"captured"}),
            Method::Start,
        ),
        (
            serde_json::json!({"action":"stop","expected_revision":"12","expected_core":{"pid":123,"started_at":1700000000000i64},"confirmed_inflight":false}),
            Method::Stop,
        ),
        (
            serde_json::json!({"action":"force_stop","target":{"expected_revision":"12","expected_core":{"pid":123,"started_at":1700000000000i64},"stop_operation_id":"22222222222222222222222222222222"}}),
            Method::ForceStop,
        ),
        (
            serde_json::json!({"action":"restart_now","expected_revision":"12","expected_core":{"pid":123,"started_at":1700000000000i64},"candidate_id":"captured","confirmed_inflight":true}),
            Method::RestartNow,
        ),
        (
            serde_json::json!({"action":"schedule_idle_restart","expected_revision":"12","candidate_id":"captured","replace_operation_id":null}),
            Method::ScheduleIdleRestart,
        ),
        (
            serde_json::json!({"action":"cancel_idle_restart","expected_revision":"12","operation_id":"22222222222222222222222222222222"}),
            Method::CancelIdleRestart,
        ),
        (
            serde_json::json!({"action":"set_auto_policy","expected_revision":"12","enabled":false}),
            Method::SetAutoPolicy,
        ),
        (
            serde_json::json!({"action":"configure_target","expected_revision":"12","config_path":"/synthetic/config.toml","state_dir":"/synthetic/state","source":"custom","candidate_id":"captured"}),
            Method::ConfigureTarget,
        ),
        (
            serde_json::json!({"action":"run_tool","expected_revision":"12","kind":"init","candidate_id":"captured"}),
            Method::RunTool,
        ),
        (
            serde_json::json!({"action":"handoff_manager","expected_revision":"12","candidate_id":"captured"}),
            Method::HandoffManager,
        ),
    ];
    for (command, method) in commands {
        let legacy: ManagerActionInput = serde_json::from_value(command.clone()).unwrap();
        let ManagerActionInput::Legacy(action) = legacy else {
            panic!("legacy action misclassified")
        };
        let request =
            action.into_request(OperationId::parse("11111111111111111111111111111111").unwrap());
        if method == Method::ScheduleIdleRestart {
            assert_eq!(
                request.unwrap_err(),
                Code::InvalidRequest,
                "old unbound JSON decodes but is not an accepted operation"
            );
        } else {
            assert_eq!(request.unwrap().method, method);
        }
        let envelope =
            serde_json::json!({"request_id":"11111111111111111111111111111111","command":command});
        assert!(matches!(
            serde_json::from_value::<ManagerActionInput>(envelope).unwrap(),
            ManagerActionInput::Identified { .. }
        ));
    }
    for raw in [
        r#"{"request_id":"11111111111111111111111111111111","request_id":"22222222222222222222222222222222","command":{"action":"set_auto_policy","expected_revision":"12","enabled":false}}"#,
        r#"{"request_id":"11111111111111111111111111111111","command":{"action":"set_auto_policy","expected_revision":"12","enabled":false,"enabled":true}}"#,
    ] {
        assert!(
            serde_json::from_str::<ManagerActionInput>(raw).is_err(),
            "duplicate keys accepted"
        );
    }
}

#[test]
fn native_status_deadline_expired_never_connects_and_does_not_shorten_mutations() {
    let dir = tempfile::tempdir().unwrap();
    let socket = dir.path().join("deadline.sock");
    let listener = UnixListener::bind(&socket).unwrap();
    listener.set_nonblocking(true).unwrap();
    let client = ManagerClient::new(socket);
    assert_eq!(
        client.status_until(
            OperationId::parse("11111111111111111111111111111111").unwrap(),
            std::time::Instant::now()
        ),
        Err(Code::Timeout)
    );
    assert_eq!(
        listener.accept().unwrap_err().kind(),
        std::io::ErrorKind::WouldBlock
    );
    drop(listener);
    let fixture = Fixture::start(accepted);
    let request = Request::set_auto_policy(
        OperationId::parse("11111111111111111111111111111111").unwrap(),
        Revision::from_u64(1),
        true,
    );
    assert!(fixture.client().call(&request).is_ok());
}

#[test]
fn native_status_deadline_uses_remaining_read_budget() {
    let dir = tempfile::tempdir().unwrap();
    let socket = dir.path().join("slow.sock");
    let listener = UnixListener::bind(&socket).unwrap();
    let worker = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let mut header = [0; 4];
        stream.read_exact(&mut header).unwrap();
        let mut raw = vec![0; u32::from_be_bytes(header) as usize];
        stream.read_exact(&mut raw).unwrap();
        thread::sleep(Duration::from_millis(180));
    });
    let started = std::time::Instant::now();
    assert_eq!(
        ManagerClient::new(socket).status_until(
            OperationId::parse("11111111111111111111111111111111").unwrap(),
            started + Duration::from_millis(60)
        ),
        Err(Code::Timeout)
    );
    assert!(started.elapsed() < Duration::from_millis(160));
    worker.join().unwrap();
}

#[test]
fn native_status_deadline_connect_backpressure_and_write_stall_are_bounded() {
    let dir = tempfile::tempdir().unwrap();
    let socket = dir.path().join("backlog.sock");
    let listener = UnixListener::bind(&socket).unwrap();
    assert_eq!(unsafe { libc::listen(listener.as_raw_fd(), 1) }, 0);
    let mut connected = Vec::new();
    let mut saturated = false;
    for _ in 0..8 {
        let start = std::time::Instant::now();
        match super::client::connect_until(&socket, start + Duration::from_millis(60)) {
            Ok(stream) => connected.push(stream),
            Err(code) => {
                assert!(matches!(code, Code::Timeout | Code::ConnectFailed));
                assert!(start.elapsed() < Duration::from_millis(250));
                saturated = true;
                break;
            }
        }
    }
    assert!(
        saturated,
        "held accept queue deterministically stalls connect"
    );
    let (mut writer, mut reader) = UnixStream::pair().unwrap();
    writer.set_nonblocking(true).unwrap();
    reader.set_nonblocking(true).unwrap();
    let start = std::time::Instant::now();
    assert_eq!(
        super::client::write_all_until(
            &mut writer,
            &vec![0; 8 * 1024 * 1024],
            start + Duration::from_millis(60)
        ),
        Err(Code::Timeout)
    );
    assert!(start.elapsed() < Duration::from_millis(250));
    // This macOS kernel refuses a full Unix accept queue immediately. A
    // saturated socket exercises the same POLLOUT deadline used for pending
    // connect completion, independently of that kernel-specific refusal.
    let pending = std::time::Instant::now();
    assert_eq!(
        super::client::wait_fd(
            writer.as_raw_fd(),
            libc::POLLOUT,
            pending + Duration::from_millis(60)
        ),
        Err(Code::Timeout)
    );
    assert!(pending.elapsed() < Duration::from_millis(250));
    // Immediate-progress syscalls must also check D before consuming data.
    let mut buffer = [0; 1];
    assert_eq!(
        super::client::read_exact_until(&mut reader, &mut buffer, std::time::Instant::now()),
        Err(Code::Timeout)
    );
    assert_eq!(
        super::client::write_all_until(&mut writer, b"x", std::time::Instant::now()),
        Err(Code::Timeout)
    );
}

#[test]
fn renderer_schedule_requires_bound_identity_before_any_recovery_or_frame() {
    let id = "11111111111111111111111111111111";
    for expected in [
        None,
        Some(serde_json::Value::Null),
        Some(serde_json::json!({"pid":0,"started_at":1700000000000i64})),
        Some(serde_json::json!({"pid":123,"started_at":0})),
    ] {
        let fixture = Fixture::start(|request| {
            if request.method == Method::ScheduleIdleRestart && request.expected_core.is_none() {
                Reply::failure(
                    request.id.clone(),
                    ReplyError {
                        code: CODE_INVALID_REQUEST.into(),
                        current_status: None,
                    },
                )
            } else {
                accepted(request)
            }
        });
        let home = tempfile::tempdir().unwrap();
        let runtime = Runtime::with_client(
            ManagerPaths::for_root(home.path().join("runtime")),
            home.path().into(),
            fixture.client(),
        )
        .with_spawner(Arc::new(|_| {
            panic!("invalid schedule attempted authority recovery")
        }));
        let core = CoreManager::from_runtime(runtime);
        let mut command = serde_json::json!({"action":"schedule_idle_restart","expected_revision":"9007199254740993","candidate_id":"captured","replace_operation_id":null});
        if let Some(value) = expected {
            command["expected_core"] = value;
        }
        for identified in [false, true] {
            let value = if identified {
                serde_json::json!({"request_id":id,"command":command})
            } else {
                command.clone()
            };
            if let Ok(input) = serde_json::from_value::<ManagerActionInput>(value) {
                let error = input
                    .execute(&core)
                    .expect_err("unbound schedule must fail natively before recovery");
                assert_eq!(error.code, Code::InvalidRequest);
                if identified {
                    assert_eq!(error.request_id.unwrap().as_str(), id);
                }
            }
        }
        assert!(
            fixture.requests().is_empty(),
            "invalid binding reached recovery/frame: {:?}",
            fixture.requests()
        );
    }
}

#[test]
fn renderer_bound_schedule_reaches_existing_go_identity_slot_and_preserves_b() {
    let fixture = Fixture::start(|request| {
        if request.method == Method::ScheduleIdleRestart {
            assert_eq!(request.expected_core.as_ref().unwrap().pid, 123);
            assert_eq!(
                request.expected_core.as_ref().unwrap().started_at,
                1700000000000
            );
        }
        accepted(request)
    });
    let core = CoreManager::with_client(fixture.client());
    let value = serde_json::json!({"request_id":"11111111111111111111111111111111","command":{"action":"schedule_idle_restart","expected_revision":"9007199254740993","expected_core":{"pid":123,"started_at":1700000000000i64},"candidate_id":"captured","replace_operation_id":"33333333333333333333333333333333"}});
    let input: ManagerActionInput = serde_json::from_value(value).unwrap();
    let reply = input.execute(&core).unwrap();
    assert_eq!(reply.id.as_str(), "11111111111111111111111111111111");
    let requests = fixture.requests();
    let schedule = requests
        .iter()
        .find(|r| r.method == Method::ScheduleIdleRestart)
        .unwrap();
    assert_eq!(
        schedule.expected_revision.as_ref().unwrap().as_str(),
        "9007199254740993"
    );
    assert!(
        matches!(&schedule.payload, Payload::ScheduleIdleRestart{replace_operation_id:Some(id),..} if id.as_str()=="33333333333333333333333333333333")
    );
}

#[test]
fn renderer_raw_false_manual_consent_stays_rejected_by_go_boundary() {
    let fixture = Fixture::start(|request| {
        let refused = matches!(
            &request.payload,
            Payload::Stop {
                confirmed_inflight: false
            } | Payload::RestartNow {
                confirmed_inflight: false,
                ..
            }
        );
        if refused {
            Reply::failure(
                request.id.clone(),
                ReplyError {
                    code: CODE_INVALID_REQUEST.into(),
                    current_status: None,
                },
            )
        } else {
            accepted(request)
        }
    });
    let core = CoreManager::with_client(fixture.client());
    let input: ManagerActionInput = serde_json::from_value(serde_json::json!({"request_id":"11111111111111111111111111111111","command":{"action":"stop","expected_revision":"12","expected_core":{"pid":123,"started_at":1700000000000i64},"confirmed_inflight":false}})).unwrap();
    let reply = input.execute(&core).unwrap();
    assert_eq!(reply.error.unwrap().code, CODE_INVALID_REQUEST);
}
