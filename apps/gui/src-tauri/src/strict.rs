use crate::{error::Code, paths::Token, services, settings::SettingsStore};
use serde::{Deserialize, Serialize};
use std::{
    fs,
    io::Write,
    os::unix::fs::{OpenOptionsExt, PermissionsExt},
    path::{Path, PathBuf},
    sync::Arc,
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tauri::State;

const MAX_PAIR_RESPONSE: usize = 64 * 1024;
const MAX_SNAPSHOT_RESPONSE: usize = 512 * 1024;

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct StrictPairReceipt {
    pub scope_id: String,
    pub path: String,
    pub expires_at: String,
}

fn base64url_43(value: &str) -> bool {
    value.len() == 43
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}

fn valid_scope_id(value: &str) -> bool {
    value.len() == 32
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn text(value: &str, max: usize) -> bool {
    !value.is_empty() && value.len() <= max && !value.chars().any(|c| c.is_control())
}

fn stamp(value: &str) -> bool {
    value.len() <= 35
        && value.bytes().all(|b| {
            b.is_ascii_digit() || b == b'-' || b == b':' || b == b'.' || b == b'Z' || b == b'T'
        })
}

async fn revoke(client: &reqwest::Client, addr: &str, token: &Token, scope: &str) {
    if let Ok(auth) = token.authorization() {
        let _ = client
            .delete(format!("http://{addr}/api/v3/opencode/scopes/{scope}"))
            .header(reqwest::header::AUTHORIZATION, auth)
            .timeout(Duration::from_secs(2))
            .send()
            .await;
    }
}

// valid_data_addr mirrors the Core's canonical data listener shape: plain
// IPv4 loopback with a privileged-range port. The capability carries it, and
// the plugin will only send inference there, so no hostname is acceptable.
fn valid_data_addr(value: &str) -> bool {
    let Some((host, port_text)) = value.rsplit_once(':') else {
        return false;
    };
    if host != "127.0.0.1" {
        return false;
    }
    let Ok(port) = port_text.parse::<u16>() else {
        return false;
    };
    port >= 1024
}

// snapshot_data_addr reads the authenticated control snapshot, which is the
// only source that proves where the Core data plane actually listens. The
// control address must never be reused as the data address.
async fn snapshot_data_addr(
    client: &reqwest::Client,
    addr: &str,
    token: &Token,
) -> Result<String, Code> {
    let mut response = client
        .get(format!("http://{addr}/api/v3/snapshot"))
        .header(reqwest::header::AUTHORIZATION, token.authorization()?)
        .header(reqwest::header::ACCEPT, "application/json")
        .timeout(Duration::from_secs(5))
        .send()
        .await
        .map_err(|error| {
            if error.is_timeout() {
                Code::Timeout
            } else {
                Code::ConnectFailed
            }
        })?;
    if response.status() != reqwest::StatusCode::OK {
        return Err(Code::Protocol);
    }
    if response
        .content_length()
        .is_some_and(|length| length > MAX_SNAPSHOT_RESPONSE as u64)
    {
        return Err(Code::TooLarge);
    }
    let mut raw = Vec::new();
    loop {
        let chunk = response.chunk().await.map_err(|error| {
            if error.is_timeout() {
                Code::Timeout
            } else {
                Code::ConnectFailed
            }
        })?;
        let Some(chunk) = chunk else { break };
        if raw.len() + chunk.len() > MAX_SNAPSHOT_RESPONSE {
            return Err(Code::TooLarge);
        }
        raw.extend_from_slice(&chunk);
    }
    let value: serde_json::Value = serde_json::from_slice(&raw).map_err(|_| Code::Protocol)?;
    if value.get("api_version").and_then(serde_json::Value::as_u64) != Some(3) {
        return Err(Code::Protocol);
    }
    let data_addr = value
        .get("settings")
        .and_then(|settings| settings.get("data_addr"))
        .and_then(serde_json::Value::as_str)
        .ok_or(Code::Protocol)?;
    if !valid_data_addr(data_addr) {
        return Err(Code::Protocol);
    }
    Ok(data_addr.to_owned())
}

fn private_write(target: &Path, bytes: &[u8]) -> Result<(), Code> {
    let parent = target.parent().ok_or(Code::Io)?;
    fs::create_dir_all(parent).map_err(|_| Code::Io)?;
    fs::set_permissions(parent, fs::Permissions::from_mode(0o700)).map_err(|_| Code::Io)?;
    let stamp = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_err(|_| Code::Io)?
        .as_nanos();
    let name = target
        .file_name()
        .and_then(|v| v.to_str())
        .ok_or(Code::Io)?;
    let temp = parent.join(format!(".{name}.{}.{}.tmp", std::process::id(), stamp));
    let mut file = fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .custom_flags(libc::O_NOFOLLOW)
        .open(&temp)
        .map_err(|_| Code::Io)?;
    let result = (|| {
        file.write_all(bytes).map_err(|_| Code::Io)?;
        file.sync_all().map_err(|_| Code::Io)?;
        fs::set_permissions(&temp, fs::Permissions::from_mode(0o600)).map_err(|_| Code::Io)?;
        fs::rename(&temp, target).map_err(|_| Code::Io)
    })();
    if result.is_err() {
        let _ = fs::remove_file(&temp);
    }
    result
}

/// pair_with is the native trusted pairing step. It receives the control token
/// from the existing native boundary, creates one scope, then writes the
/// capability to a private file. The capability is never part of the returned
/// receipt and is never placed in a URL, log or WebView response.
pub(crate) async fn pair_with(
    client: &reqwest::Client,
    addr: &str,
    token: &Token,
    instance_id: &str,
    location: &str,
    directory: &Path,
) -> Result<StrictPairReceipt, Code> {
    if !text(instance_id, 256) || !text(location, 4096) || !directory.is_absolute() {
        return Err(Code::SettingsInvalid);
    }
    let body = serde_json::to_vec(&serde_json::json!({
        "instance_id": instance_id,
        "location": location,
    }))
    .map_err(|_| Code::Protocol)?;
    let mut response = client
        .post(format!("http://{addr}/api/v3/opencode/scopes"))
        .header(reqwest::header::AUTHORIZATION, token.authorization()?)
        .header(reqwest::header::CONTENT_TYPE, "application/json")
        .header(reqwest::header::ACCEPT, "application/json")
        .timeout(Duration::from_secs(5))
        .body(body)
        .send()
        .await
        .map_err(|error| {
            if error.is_timeout() {
                Code::Timeout
            } else {
                Code::ConnectFailed
            }
        })?;
    if response.status() != reqwest::StatusCode::OK {
        return Err(Code::Protocol);
    }
    if response
        .content_length()
        .is_some_and(|length| length > MAX_PAIR_RESPONSE as u64)
    {
        return Err(Code::TooLarge);
    }
    let mut raw = Vec::new();
    loop {
        let chunk = response.chunk().await.map_err(|_| Code::Io)?;
        let Some(chunk) = chunk else { break };
        if raw.len() + chunk.len() > MAX_PAIR_RESPONSE {
            return Err(Code::TooLarge);
        }
        raw.extend_from_slice(&chunk);
    }
    let value: serde_json::Value = serde_json::from_slice(&raw).map_err(|_| Code::Protocol)?;
    let object = value.as_object().ok_or(Code::Protocol)?;
    let scope = object
        .get("scope")
        .and_then(serde_json::Value::as_object)
        .ok_or(Code::Protocol)?;
    let scope_id = scope
        .get("id")
        .and_then(serde_json::Value::as_str)
        .ok_or(Code::Protocol)?;
    let capability = object
        .get("capability")
        .and_then(serde_json::Value::as_str)
        .ok_or(Code::Protocol)?;
    let expires_at = object
        .get("expires_at")
        .and_then(serde_json::Value::as_str)
        .ok_or(Code::Protocol)?;
    if !valid_scope_id(scope_id) || !base64url_43(capability) || !stamp(expires_at) {
        return Err(Code::Protocol);
    }
    let data_addr = match snapshot_data_addr(client, addr, token).await {
        Ok(data_addr) if data_addr != addr => data_addr,
        Ok(_) => {
            revoke(client, addr, token, scope_id).await;
            return Err(Code::Protocol);
        }
        Err(error) => {
            revoke(client, addr, token, scope_id).await;
            return Err(error);
        }
    };
    let content = serde_json::to_vec(&serde_json::json!({
        "version": 2,
        "scope_id": scope_id,
        "instance_id": instance_id,
        "location": location,
        "core_url": format!("http://{addr}"),
        "data_url": format!("http://{data_addr}"),
        "capability": capability,
    }))
    .map_err(|_| Code::Protocol)?;
    let target = directory.join(format!("strict-scope-{scope_id}.json"));
    if let Err(error) = private_write(&target, &content) {
        revoke(client, addr, token, scope_id).await;
        return Err(error);
    }
    let path = target.to_str().ok_or(Code::Io)?.to_owned();
    Ok(StrictPairReceipt {
        scope_id: scope_id.to_owned(),
        path,
        expires_at: expires_at.to_owned(),
    })
}

#[tauri::command]
pub async fn strict_pair_scope(
    settings: State<'_, Arc<SettingsStore>>,
    instance_id: String,
    location: String,
) -> Result<StrictPairReceipt, Code> {
    let capture = settings.inner().clone();
    let paths = tauri::async_runtime::spawn_blocking(move || capture.core_paths())
        .await
        .map_err(|_| Code::Io)??;
    let addr = paths.control_addr()?;
    let token = paths.read_token()?;
    let directory: PathBuf = settings.app_config_dir().join("opencode-strict");
    pair_with(
        &services::http()?,
        &addr,
        &token,
        &instance_id,
        &location,
        &directory,
    )
    .await
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::paths::{parse_token, Token};
    use std::{io::Read, net::TcpListener, os::unix::fs::PermissionsExt, sync::mpsc, thread};

    fn test_token() -> Token {
        parse_token("A".repeat(43).into_bytes()).unwrap()
    }

    fn read_request(stream: &mut std::net::TcpStream) -> String {
        let mut raw = Vec::new();
        let mut buffer = [0u8; 4096];
        loop {
            let n = stream.read(&mut buffer).unwrap();
            raw.extend_from_slice(&buffer[..n]);
            if raw.windows(4).any(|w| w == b"\r\n\r\n") {
                break;
            }
        }
        let text = String::from_utf8_lossy(&raw).into_owned();
        let length = text
            .lines()
            .find_map(|line| line.strip_prefix("content-length: "))
            .or_else(|| {
                text.lines()
                    .find_map(|line| line.strip_prefix("Content-Length: "))
            })
            .and_then(|v| v.parse::<usize>().ok())
            .unwrap_or(0);
        let header_end = raw
            .windows(4)
            .position(|w| w == b"\r\n\r\n")
            .map(|i| i + 4)
            .unwrap_or(raw.len());
        while raw.len() < header_end + length {
            let n = stream.read(&mut buffer).unwrap();
            raw.extend_from_slice(&buffer[..n]);
        }
        String::from_utf8_lossy(&raw).into_owned()
    }

    fn fake_core(
        responses: Vec<(u16, String)>,
    ) -> (String, mpsc::Receiver<String>, thread::JoinHandle<()>) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        fake_core_on(listener, responses)
    }

    fn fake_core_on(
        listener: TcpListener,
        responses: Vec<(u16, String)>,
    ) -> (String, mpsc::Receiver<String>, thread::JoinHandle<()>) {
        let addr = listener.local_addr().unwrap().to_string();
        let (tx, rx) = mpsc::channel();
        let handle = thread::spawn(move || {
            for (status, body) in responses {
                let (mut stream, _) = listener.accept().unwrap();
                let request = read_request(&mut stream);
                tx.send(request).unwrap();
                let reason = if status == 200 { "OK" } else { "ERR" };
                let response = format!(
                    "HTTP/1.1 {status} {reason}\r\ncontent-type: application/json\r\ncontent-length: {}\r\nconnection: close\r\n\r\n{}",
                    body.len(),
                    body
                );
                // A refusal path may drop the body before it is written.
                let _ = stream.write_all(response.as_bytes());
            }
        });
        (addr, rx, handle)
    }

    fn scope_body() -> String {
        r#"{"scope":{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"capability":"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB","expires_at":"2026-11-14T12:00:00Z"}"#.to_owned()
    }

    fn snapshot_body(data_addr: &str) -> String {
        format!(r#"{{"api_version":3,"settings":{{"data_addr":"{data_addr}"}}}}"#)
    }

    #[test]
    fn pair_writes_private_capability_without_returning_it() {
        let (addr, rx, handle) = fake_core(vec![
            (200, scope_body()),
            (200, snapshot_body("127.0.0.1:18787")),
        ]);
        let dir = tempfile::tempdir().unwrap();
        let client = services::http().unwrap();
        let receipt = tauri::async_runtime::block_on(pair_with(
            &client,
            &addr,
            &test_token(),
            "opencode-1",
            "/workspace",
            dir.path(),
        ))
        .unwrap();
        handle.join().unwrap();
        let request = rx.recv().unwrap();
        assert!(request.contains("\"instance_id\":\"opencode-1\""));
        assert!(!request.contains("BBBB"));
        let snapshot = rx.recv().unwrap();
        assert!(snapshot.starts_with("GET /api/v3/snapshot HTTP/1.1"));
        assert!(snapshot
            .to_lowercase()
            .contains(&format!("authorization: bearer {}", "a".repeat(43))));
        assert!(!snapshot.contains("BBBB"));
        assert!(!serde_json::to_string(&receipt).unwrap().contains("BBBB"));
        let path = Path::new(&receipt.path);
        let metadata = fs::metadata(path).unwrap();
        assert_eq!(metadata.permissions().mode() & 0o777, 0o600);
        let raw = fs::read_to_string(path).unwrap();
        let value: serde_json::Value = serde_json::from_str(&raw).unwrap();
        assert_eq!(
            value["capability"],
            "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
        );
        assert_eq!(value["scope_id"], "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa");
        assert_eq!(value["version"], 2);
        assert_eq!(value["core_url"], format!("http://{addr}"));
        assert_eq!(value["data_url"], "http://127.0.0.1:18787");
    }

    #[test]
    fn valid_data_addr_accepts_only_loopback_ports() {
        assert!(valid_data_addr("127.0.0.1:1024"));
        assert!(valid_data_addr("127.0.0.1:65535"));
        for value in [
            "localhost:18787",
            "http://127.0.0.1:18787",
            "127.0.0.2:18787",
            "127.0.0.1:80",
            "127.0.0.1:0",
            "127.0.0.1:65536",
            "127.0.0.1",
            "[::1]:18787",
        ] {
            assert!(!valid_data_addr(value), "{value}");
        }
    }

    #[test]
    fn pair_refuses_the_control_port_as_the_data_port_and_revokes() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let (addr, rx, handle) = fake_core_on(
            listener,
            vec![
                (200, scope_body()),
                (200, snapshot_body(&addr)),
                (200, "{}".to_owned()),
            ],
        );
        let dir = tempfile::tempdir().unwrap();
        let client = services::http().unwrap();
        let result = tauri::async_runtime::block_on(pair_with(
            &client,
            &addr,
            &test_token(),
            "opencode-1",
            "/workspace",
            dir.path(),
        ));
        handle.join().unwrap();
        let _scope = rx.recv().unwrap();
        let _snapshot = rx.recv().unwrap();
        let revoke = rx.recv().unwrap();
        assert!(revoke.starts_with(
            "DELETE /api/v3/opencode/scopes/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa HTTP/1.1"
        ));
        assert_eq!(result, Err(Code::Protocol));
        assert_eq!(fs::read_dir(dir.path()).unwrap().count(), 0);
    }

    #[test]
    fn pair_refuses_an_oversized_snapshot_and_revokes() {
        let body = format!(
            r#"{{"api_version":3,"settings":{{"data_addr":"127.0.0.1:18787"}},"padding":"{}"}}"#,
            "A".repeat(MAX_SNAPSHOT_RESPONSE)
        );
        let (addr, rx, handle) = fake_core(vec![
            (200, scope_body()),
            (200, body),
            (200, "{}".to_owned()),
        ]);
        let dir = tempfile::tempdir().unwrap();
        let client = services::http().unwrap();
        let result = tauri::async_runtime::block_on(pair_with(
            &client,
            &addr,
            &test_token(),
            "opencode-1",
            "/workspace",
            dir.path(),
        ));
        handle.join().unwrap();
        let _scope = rx.recv().unwrap();
        let _snapshot = rx.recv().unwrap();
        let revoke = rx.recv().unwrap();
        assert!(revoke.starts_with(
            "DELETE /api/v3/opencode/scopes/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa HTTP/1.1"
        ));
        assert_eq!(result, Err(Code::TooLarge));
        assert_eq!(fs::read_dir(dir.path()).unwrap().count(), 0);
    }

    #[test]
    fn pair_refuses_an_unverified_snapshot_data_addr_and_revokes() {
        let (addr, rx, handle) = fake_core(vec![
            (200, scope_body()),
            (200, snapshot_body("localhost:18787")),
            (200, "{}".to_owned()),
        ]);
        let dir = tempfile::tempdir().unwrap();
        let client = services::http().unwrap();
        let result = tauri::async_runtime::block_on(pair_with(
            &client,
            &addr,
            &test_token(),
            "opencode-1",
            "/workspace",
            dir.path(),
        ));
        handle.join().unwrap();
        let _scope = rx.recv().unwrap();
        let _snapshot = rx.recv().unwrap();
        let revoke = rx.recv().unwrap();
        assert!(revoke.starts_with(
            "DELETE /api/v3/opencode/scopes/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa HTTP/1.1"
        ));
        assert_eq!(result, Err(Code::Protocol));
        assert_eq!(fs::read_dir(dir.path()).unwrap().count(), 0);
    }

    #[test]
    fn pair_refuses_a_snapshot_without_settings_and_revokes() {
        let (addr, rx, handle) = fake_core(vec![
            (200, scope_body()),
            (200, r#"{"api_version":3}"#.to_owned()),
            (200, "{}".to_owned()),
        ]);
        let dir = tempfile::tempdir().unwrap();
        let client = services::http().unwrap();
        let result = tauri::async_runtime::block_on(pair_with(
            &client,
            &addr,
            &test_token(),
            "opencode-1",
            "/workspace",
            dir.path(),
        ));
        handle.join().unwrap();
        let _scope = rx.recv().unwrap();
        let _snapshot = rx.recv().unwrap();
        let _revoke = rx.recv().unwrap();
        assert_eq!(result, Err(Code::Protocol));
        assert_eq!(fs::read_dir(dir.path()).unwrap().count(), 0);
    }

    #[test]
    fn pair_rejects_an_error_response_without_writing() {
        let (addr, _rx, handle) = fake_core(vec![(
            401,
            r#"{"error":{"code":"unauthorized"}}"#.to_owned(),
        )]);
        let dir = tempfile::tempdir().unwrap();
        let client = services::http().unwrap();
        let result = tauri::async_runtime::block_on(pair_with(
            &client,
            &addr,
            &test_token(),
            "opencode-1",
            "/workspace",
            dir.path(),
        ));
        handle.join().unwrap();
        assert_eq!(result, Err(Code::Protocol));
        assert_eq!(fs::read_dir(dir.path()).unwrap().count(), 0);
    }

    #[test]
    fn pair_rejects_a_malformed_capability() {
        let body = r#"{"scope":{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"capability":"short","expires_at":"2026-11-14T12:00:00Z"}"#;
        let (addr, _rx, handle) = fake_core(vec![(200, body.to_owned())]);
        let dir = tempfile::tempdir().unwrap();
        let client = services::http().unwrap();
        let result = tauri::async_runtime::block_on(pair_with(
            &client,
            &addr,
            &test_token(),
            "opencode-1",
            "/workspace",
            dir.path(),
        ));
        handle.join().unwrap();
        assert_eq!(result, Err(Code::Protocol));
        assert_eq!(fs::read_dir(dir.path()).unwrap().count(), 0);
    }
}
