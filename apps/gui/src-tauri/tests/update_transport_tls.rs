#![cfg(target_os = "macos")]

//! Offline proof that the updater's `ReqwestTransport` speaks HTTPS and lets
//! the operating system decide whether a certificate is trusted.
//!
//! The fixture endpoint is a plain `TcpListener` wrapped by `native-tls`, the
//! same macOS Security.framework implementation reqwest uses through its
//! `native-tls` feature. Each run generates a disposable self-signed
//! certificate and key for `127.0.0.1`; they exist only in a private temporary
//! directory that is removed before the test proceeds, and are never added to a
//! keychain or trusted by the host. Nothing is downloaded and no real GitHub
//! endpoint, token, App, Core or user state is used.
//!
//! Three cases pin the behavior:
//!
//! 1. The production transport reaches the endpoint as TLS (the fixture sees a
//!    ClientHello) but rejects the identity because the OS trust store does not
//!    contain its root. A build without TLS never dials, and a verification
//!    bypass would answer `200` instead of a connect failure.
//! 2. A separately constructed client that explicitly anchors this fixture
//!    certificate completes the same endpoint. That proves the fixture is a
//!    usable TLS peer, so case 1 fails on trust rather than on a broken listener.
//! 3. Case 1 also succeeds in an isolated process with a user HTTPS proxy
//!    configured, without dialing the loopback proxy canary.
//!
//! The generated private key belongs to the throwaway fixture and authenticates
//! nothing outside this test.

#[path = "../src/error.rs"]
mod error;
#[path = "../src/manager/hash.rs"]
#[allow(dead_code)]
pub(crate) mod hash;
mod manager {
    pub(crate) use crate::hash;
}
// This module is included as source, and this test exercises only its transport
// half; `tests/update_github.rs` covers the discovery and download rules. Scope
// the resulting dead-code allowance to the included modules, not this test.
#[path = "../src/update/github.rs"]
#[allow(dead_code)]
mod github;
#[path = "../src/update/signature.rs"]
#[allow(dead_code)]
mod signature;

use github::{Accept, ReqwestTransport, Transport, TransportError, TransportRequest};
use native_tls::{Identity, TlsAcceptor};
use std::{
    io::{self, Read, Write},
    net::{TcpListener, TcpStream},
    process::Command,
    thread,
    time::{Duration, Instant},
};

const HTTP_RESPONSE: &[u8] = b"HTTP/1.1 200 OK\r\n\
    Content-Type: text/plain\r\n\
    Content-Length: 2\r\n\
    Connection: close\r\n\
    \r\n\
    ok";

/// Builds this run's disposable certificate and key with the system openssl.
/// macOS rejects TLS server identities whose validity span exceeds 825 days, so
/// the one-year span stays under that cap. The key is written only inside a
/// private temporary directory, read into memory, and deleted before returning;
/// it is never installed or trusted by the host.
struct FixtureIdentity {
    cert_pem: String,
    key_pem: String,
}

fn fixture_identity() -> FixtureIdentity {
    let dir = tempfile::tempdir().expect("fixture temporary directory must create");
    let key_path = dir.path().join("key.pem");
    let cert_path = dir.path().join("cert.pem");
    let output = Command::new("/usr/bin/openssl")
        .args([
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-days",
            "365",
            "-subj",
            "/CN=ModelRouter offline updater TLS fixture",
            "-addext",
            "subjectAltName=IP:127.0.0.1,DNS:localhost",
            "-addext",
            "basicConstraints=critical,CA:TRUE",
            "-addext",
            "keyUsage=critical,digitalSignature,keyEncipherment",
            "-addext",
            "extendedKeyUsage=serverAuth",
        ])
        .arg("-keyout")
        .arg(&key_path)
        .arg("-out")
        .arg(&cert_path)
        .output()
        .expect("fixture openssl must run");
    assert!(
        output.status.success(),
        "fixture openssl failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    FixtureIdentity {
        cert_pem: std::fs::read_to_string(&cert_path).expect("fixture certificate must read"),
        key_pem: std::fs::read_to_string(&key_path).expect("fixture key must read"),
    }
}

#[derive(Default)]
struct ServerObservation {
    client_hello: bool,
    handshake_completed: bool,
    request_line: String,
}

struct FixtureServer {
    port: u16,
    cert_pem: String,
    handle: thread::JoinHandle<ServerObservation>,
}

impl FixtureServer {
    fn url(&self, path: &str) -> String {
        format!("https://127.0.0.1:{}{path}", self.port)
    }

    fn cert_pem(&self) -> &[u8] {
        self.cert_pem.as_bytes()
    }

    fn join(self) -> ServerObservation {
        self.handle.join().expect("fixture server panicked")
    }
}

/// Serves exactly one TLS connection, and gives up after a bound so a transport
/// that never dials cannot hang the test.
fn start_https_fixture() -> FixtureServer {
    let listener = TcpListener::bind(("127.0.0.1", 0)).unwrap();
    let port = listener.local_addr().unwrap().port();
    let identity = fixture_identity();
    let native_identity =
        Identity::from_pkcs8(identity.cert_pem.as_bytes(), identity.key_pem.as_bytes())
            .expect("fixture identity must parse");
    let acceptor = TlsAcceptor::new(native_identity).expect("fixture acceptor must build");
    let handle = thread::spawn(move || {
        let Some(stream) = accept_before(&listener, Duration::from_secs(20)) else {
            return ServerObservation::default();
        };
        stream
            .set_read_timeout(Some(Duration::from_secs(20)))
            .unwrap();
        stream
            .set_write_timeout(Some(Duration::from_secs(20)))
            .unwrap();
        let mut observation = ServerObservation {
            client_hello: peek_client_hello(&stream),
            ..ServerObservation::default()
        };
        let Ok(mut stream) = acceptor.accept(stream) else {
            return observation;
        };
        observation.handshake_completed = true;
        observation.request_line = read_request_line(&mut stream);
        let _ = stream.write_all(HTTP_RESPONSE);
        let _ = stream.flush();
        observation
    });
    FixtureServer {
        port,
        cert_pem: identity.cert_pem,
        handle,
    }
}

fn accept_before(listener: &TcpListener, timeout: Duration) -> Option<TcpStream> {
    listener.set_nonblocking(true).unwrap();
    let deadline = Instant::now() + timeout;
    loop {
        match listener.accept() {
            Ok((stream, _)) => {
                stream.set_nonblocking(false).unwrap();
                return Some(stream);
            }
            Err(error) if error.kind() == io::ErrorKind::WouldBlock => {
                if Instant::now() >= deadline {
                    return None;
                }
                thread::sleep(Duration::from_millis(10));
            }
            Err(error) => panic!("fixture listener failed: {error}"),
        }
    }
}

/// Peeks, without consuming, the first TLS record header. Content type 22 is a
/// handshake record; a client built without TLS support never sends one.
fn peek_client_hello(stream: &TcpStream) -> bool {
    let mut record = [0u8; 5];
    loop {
        match stream.peek(&mut record) {
            Ok(length) if length >= record.len() => return record[0] == 0x16 && record[1] == 0x03,
            Ok(_) => thread::sleep(Duration::from_millis(5)),
            Err(_) => return false,
        }
    }
}

fn read_request_line(stream: &mut impl Read) -> String {
    let mut line = Vec::new();
    let mut byte = [0u8; 1];
    while !line.ends_with(b"\r\n") {
        if stream.read(&mut byte).unwrap_or(0) != 1 {
            break;
        }
        line.push(byte[0]);
    }
    String::from_utf8_lossy(&line).into_owned()
}

fn blocking_runtime() -> tokio::runtime::Runtime {
    tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
}

#[test]
fn the_transport_rejects_a_certificate_the_os_does_not_trust() {
    let server = start_https_fixture();
    let transport = ReqwestTransport::new().unwrap();
    let request = TransportRequest::new(
        server.url("/release"),
        None,
        Accept::Json,
        Duration::from_secs(5),
    );
    let error = match transport.get(&request) {
        Ok(response) => panic!(
            "the updater transport answered {} for an untrusted certificate",
            response.status
        ),
        Err(error) => error,
    };
    assert_eq!(error, TransportError::Connect);

    let observation = server.join();
    assert!(
        observation.client_hello,
        "the request never reached the endpoint as TLS"
    );
    assert!(
        !observation.handshake_completed,
        "an untrusted certificate must not complete the handshake"
    );
    assert!(
        observation.request_line.is_empty(),
        "no HTTP request may be sent before the certificate is verified"
    );
}

#[test]
fn the_transport_ignores_environment_proxies() {
    // A passive loopback canary, not a forwarding proxy. Only the child sees
    // these environment variables; other tests and the host are unaffected.
    let canary = TcpListener::bind(("127.0.0.1", 0)).unwrap();
    canary.set_nonblocking(true).unwrap();
    let home = tempfile::tempdir().unwrap();
    let child = Command::new(std::env::current_exe().unwrap())
        .args([
            "--exact",
            "the_transport_rejects_a_certificate_the_os_does_not_trust",
        ])
        .env_clear()
        .env("HOME", home.path())
        .env("TMPDIR", home.path())
        .env(
            "HTTPS_PROXY",
            format!("http://{}", canary.local_addr().unwrap()),
        )
        .output()
        .unwrap();
    assert!(
        matches!(canary.accept(), Err(error) if error.kind() == io::ErrorKind::WouldBlock),
        "the updater dialed the environment proxy"
    );
    assert!(
        child.status.success(),
        "{}",
        String::from_utf8_lossy(&child.stdout)
    );
}

#[test]
fn the_same_endpoint_verifies_when_a_test_client_anchors_the_fixture() {
    let server = start_https_fixture();
    let runtime = blocking_runtime();
    let client = runtime
        .block_on(async {
            reqwest::Client::builder()
                // Test-only: the production transport deliberately offers no
                // trust injection or bypass. Anchoring the fixture here proves
                // case 1 failed on OS trust, not on TLS or on the listener.
                .no_proxy()
                .redirect(reqwest::redirect::Policy::none())
                .retry(reqwest::retry::never())
                .add_root_certificate(reqwest::Certificate::from_pem(server.cert_pem()).unwrap())
                .build()
        })
        .unwrap();
    let response = runtime
        .block_on(async {
            client
                .get(server.url("/release"))
                .header(reqwest::header::ACCEPT, Accept::Json.value())
                .timeout(Duration::from_secs(20))
                .send()
                .await
        })
        .expect("an anchored fixture certificate must verify");
    assert_eq!(response.status(), 200);
    let body = runtime.block_on(async { response.bytes().await }).unwrap();
    assert_eq!(body.as_ref(), b"ok");

    let observation = server.join();
    assert!(
        observation.client_hello,
        "the anchored request must still be TLS"
    );
    assert!(
        observation.handshake_completed,
        "the anchored fixture certificate must complete the handshake"
    );
    assert_eq!(observation.request_line, "GET /release HTTP/1.1\r\n");
}
