use crate::{error::Code, settings::Settings};
use base64::{
    alphabet,
    engine::{GeneralPurpose, GeneralPurposeConfig},
    Engine,
};
use std::{
    fmt,
    fs::{self, File, OpenOptions},
    io::{self, Read},
    os::unix::fs::{MetadataExt, OpenOptionsExt},
    path::{Path, PathBuf},
};

pub(crate) const APP_DIR_NAME: &str = "Sluice";
pub(crate) const LEGACY_APP_DIR_NAME: &str = "LocalLLMRouter";
pub(crate) const CORE_EXECUTABLE_NAME: &str = "sluice";
pub(crate) const LEGACY_CORE_EXECUTABLE_NAME: &str = "router";

pub(crate) fn data_root(home: &Path) -> PathBuf {
    home.join("Library/Application Support").join(APP_DIR_NAME)
}

pub(crate) fn legacy_data_root(home: &Path) -> PathBuf {
    home.join("Library/Application Support")
        .join(LEGACY_APP_DIR_NAME)
}

pub(crate) fn logs_root(home: &Path) -> PathBuf {
    home.join("Library/Logs").join(APP_DIR_NAME)
}

pub(crate) fn legacy_logs_root(home: &Path) -> PathBuf {
    home.join("Library/Logs").join(LEGACY_APP_DIR_NAME)
}

pub(crate) fn is_core_executable_name(name: &str) -> bool {
    matches!(name, CORE_EXECUTABLE_NAME | LEGACY_CORE_EXECUTABLE_NAME)
}

/// Resolve one published Core payload. A new install writes `sluice`; a
/// copy staged before the rename remains readable as `router`. Both names in
/// one version directory are ambiguous, and a missing payload returns the
/// current lexical name so the caller still fails closed when it opens it.
pub(crate) fn core_executable_path(version_dir: &Path) -> Result<PathBuf, Code> {
    let current = version_dir.join(CORE_EXECUTABLE_NAME);
    let legacy = version_dir.join(LEGACY_CORE_EXECUTABLE_NAME);
    let current_present = path_present(&current)?;
    let legacy_present = path_present(&legacy)?;
    match (current_present, legacy_present) {
        (true, true) => Err(Code::CandidateInvalid),
        (false, true) => Ok(legacy),
        _ => Ok(current),
    }
}

fn path_present(path: &Path) -> Result<bool, Code> {
    match fs::symlink_metadata(path) {
        Ok(_) => Ok(true),
        Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(false),
        Err(_) => Err(Code::CandidateInvalid),
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct VerifiedTarget {
    pub identity: crate::services::Identity,
    pub control_addr: String,
    pub data_addr: String,
}
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct CorePaths {
    pub config: PathBuf,
    pub state: PathBuf,
    pub verified: Option<VerifiedTarget>,
    #[cfg(debug_assertions)]
    pub(crate) trial: Option<crate::c4_trial::Guard>,
    #[cfg(debug_assertions)]
    pub(crate) lifecycle: Option<crate::lifecycle_probe::Guard>,
    #[cfg(debug_assertions)]
    pub(crate) privacy: Option<crate::privacy_probe::Guard>,
}

impl CorePaths {
    pub fn control_addr(&self) -> Result<String, Code> {
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.lifecycle {
            guard.paths(&self.config, &self.state)?;
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.privacy {
            return guard.address();
        }
        if let Some(target) = &self.verified {
            return loopback_addr(&target.control_addr);
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.trial {
            return project_addr(
                &parse_config(
                    &guard
                        .read(&self.config, 1024 * 1024)
                        .map_err(|_| Code::ConfigUnreadable)?,
                )?,
                &[4],
            );
        }
        control_addr(&self.config)
    }

    #[cfg(test)]
    pub fn startup_control_addr(&self) -> Result<String, Code> {
        #[cfg(debug_assertions)]
        if self.privacy.is_some() {
            return Err(Code::SettingsInvalid);
        }
        #[cfg(debug_assertions)]
        if self.trial.is_some() {
            let mut next = self.clone();
            next.verified = None;
            return next.control_addr(); // Trial config is fixed at schema 4.
        }
        // Preflight belongs to the NEXT process; live transport keeps its verified address.
        startup_control_addr(&self.config)
    }

    pub fn legacy_control_addr(&self) -> Result<String, Code> {
        #[cfg(debug_assertions)]
        if self.privacy.is_some() {
            return Err(Code::SettingsInvalid);
        }
        #[cfg(debug_assertions)]
        if self.trial.is_some() {
            self.control_addr()?;
            return Err(Code::ConfigInvalid); // No legacy config is accepted by the trial guard.
        }
        legacy_control_addr(&self.config)
    }

    pub fn read_token(&self) -> Result<Token, Code> {
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.lifecycle {
            guard.paths(&self.config, &self.state)?;
            return parse_token(guard.read(&self.state.join("control-token"), 43)?);
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.privacy {
            if self.config != guard.config() || self.state != guard.state() {
                return Err(Code::SettingsInvalid);
            }
            return parse_token(
                guard
                    .read(&self.state.join("control-token"), 43)
                    .map_err(token_error)?,
            );
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.trial {
            let raw = guard
                .read(&self.state.join("control-token"), 43)
                .map_err(token_error)?;
            return parse_token(raw);
        }
        read_token(&self.state)
    }
}

pub struct Token(Vec<u8>);
impl fmt::Debug for Token {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("Token([REDACTED])")
    }
}

impl Drop for Token {
    fn drop(&mut self) {
        self.0.fill(0);
    }
}

impl Token {
    pub fn authorization(&self) -> Result<reqwest::header::HeaderValue, Code> {
        let mut value =
            reqwest::header::HeaderValue::from_bytes(&[b"Bearer ".as_slice(), &self.0].concat())
                .map_err(|_| Code::TokenInvalid)?;
        value.set_sensitive(true);
        Ok(value)
    }
}

pub fn resolve(home: &Path, settings: &Settings) -> Result<CorePaths, Code> {
    settings.validate()?;
    if !home.is_absolute() {
        return Err(Code::SettingsInvalid);
    }
    let base = data_root(home);
    Ok(CorePaths {
        verified: None,
        #[cfg(debug_assertions)]
        trial: None,
        #[cfg(debug_assertions)]
        lifecycle: None,
        #[cfg(debug_assertions)]
        privacy: None,
        config: settings
            .config_path
            .as_ref()
            .map(PathBuf::from)
            .unwrap_or_else(|| base.join("config.toml")),
        state: settings
            .state_dir
            .as_ref()
            .map(PathBuf::from)
            .unwrap_or_else(|| base.join("state")),
    })
}

pub fn control_addr(path: &Path) -> Result<String, Code> {
    project_addr(&read_config(path)?, &[4])
}

// Only owned-start preflight projections that are exercised from tests remain;
// normal transport stays schema 4 only.
#[cfg(test)]
pub fn startup_control_addr(path: &Path) -> Result<String, Code> {
    project_addr(&read_config(path)?, &[3, 4])
}

fn read_config(path: &Path) -> Result<toml::Value, Code> {
    // Like Go loadSelectionControlAddr, project only schema/server/address.
    let file = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NONBLOCK)
        .open(path)
        .map_err(|_| Code::ConfigUnreadable)?;
    if !file
        .metadata()
        .map_err(|_| Code::ConfigUnreadable)?
        .is_file()
    {
        return Err(Code::ConfigUnreadable);
    }
    let mut raw = Vec::new();
    file.take(1024 * 1024 + 1)
        .read_to_end(&mut raw)
        .map_err(|_| Code::ConfigUnreadable)?;
    if raw.len() > 1024 * 1024 {
        return Err(Code::ConfigUnreadable);
    }
    parse_config(&raw)
}

fn parse_config(raw: &[u8]) -> Result<toml::Value, Code> {
    let text = std::str::from_utf8(raw).map_err(|_| Code::ConfigInvalid)?;
    toml::from_str(text).map_err(|_| Code::ConfigInvalid)
}

fn project_addr(tree: &toml::Value, schemas: &[i64]) -> Result<String, Code> {
    if !tree
        .get("schema_version")
        .and_then(toml::Value::as_integer)
        .is_some_and(|v| schemas.contains(&v))
    {
        return Err(Code::ConfigInvalid);
    }
    let addr = tree
        .get("server")
        .and_then(toml::Value::as_table)
        .and_then(|s| s.get("control_addr"))
        .and_then(toml::Value::as_str)
        .ok_or(Code::ConfigInvalid)?;
    loopback_addr(addr)
}

pub(crate) fn loopback_addr(addr: &str) -> Result<String, Code> {
    let port = addr
        .strip_prefix("127.0.0.1:")
        .and_then(|p| p.parse::<u16>().ok())
        .filter(|p| *p >= 1024)
        .ok_or(Code::ConfigInvalid)?;
    if addr != format!("127.0.0.1:{port}") {
        return Err(Code::ConfigInvalid);
    }
    Ok(addr.to_owned())
}

// This is only an offer-to-migrate check, not a second migration implementation.
// CLI instance-lock and full legacy/account validation remain final authority.
pub fn legacy_control_addr(path: &Path) -> Result<String, Code> {
    use serde::Deserialize;
    #[derive(Deserialize)]
    #[serde(deny_unknown_fields)]
    struct Legacy {
        schema_version: i64,
        server: Server,
        endpoints: std::collections::BTreeMap<String, Endpoint>,
        #[serde(rename = "opencode_auth_file")]
        _auth_file: Option<String>,
    }
    #[derive(Deserialize)]
    #[serde(deny_unknown_fields)]
    struct Server {
        data_addr: String,
        control_addr: String,
    }
    #[derive(Deserialize)]
    #[serde(deny_unknown_fields)]
    struct Endpoint {
        model: String,
        path_prefix: Option<String>,
        body: Option<toml::Table>,
    }
    fn json_value(v: &toml::Value) -> bool {
        match v {
            toml::Value::Datetime(_) => false,
            toml::Value::Float(f) => f.is_finite(),
            toml::Value::Array(a) => a.iter().all(json_value),
            toml::Value::Table(t) => t.values().all(json_value),
            _ => true,
        }
    }
    let legacy = Legacy::deserialize(read_config(path)?).map_err(|_| Code::ConfigInvalid)?;
    if legacy.schema_version != 3
        || legacy.endpoints.is_empty()
        || loopback_addr(&legacy.server.data_addr)? == loopback_addr(&legacy.server.control_addr)?
    {
        return Err(Code::ConfigInvalid);
    }
    for (id, ep) in legacy.endpoints {
        if !(1..=32).contains(&id.len())
            || !id.as_bytes()[0].is_ascii_lowercase()
            || !id
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b"_-".contains(&b))
            || ["v1", "healthz", "api", "control"].contains(&id.as_str())
            || ep.model != "deepseek-v4.1-flash"
            || ep
                .path_prefix
                .is_some_and(|p| !p.is_empty() && p != format!("/{id}"))
            || ep.body.is_some_and(|t| {
                t.iter().any(|(k, v)| {
                    ["model", "messages", "stream"].contains(&k.as_str())
                        || (k == "n" && v.as_integer() != Some(1))
                        || !json_value(v)
                })
            })
        {
            return Err(Code::ConfigInvalid);
        }
    }
    Ok(legacy.server.control_addr)
}

pub fn listener_occupied(addr: &str) -> Result<bool, Code> {
    listener_occupied_with(addr, false)
}

fn listener_occupied_with(addr: &str, shutting_down: bool) -> Result<bool, Code> {
    let addr = addr.parse().map_err(|_| Code::ConfigInvalid)?;
    listener_connect_result(
        std::net::TcpStream::connect_timeout(&addr, std::time::Duration::from_secs(3)),
        shutting_down,
    )
}

fn listener_connect_result(
    result: io::Result<std::net::TcpStream>,
    shutting_down: bool,
) -> Result<bool, Code> {
    match result {
        Ok(_) => Ok(true),
        Err(e) if e.kind() == io::ErrorKind::ConnectionRefused => Ok(false),
        // A reset racing teardown is inconclusive. Keep the shutdown checks
        // active; only a later refusal can establish that the listener closed.
        Err(e) if shutting_down && e.kind() == io::ErrorKind::ConnectionReset => Ok(true),
        Err(e) if e.kind() == io::ErrorKind::TimedOut => Err(Code::Timeout),
        Err(_error) => {
            #[cfg(test)]
            eprintln!(
                "error: listener_probe kind={:?} os_code={:?}",
                _error.kind(),
                _error.raw_os_error()
            );
            Err(Code::ConnectFailed)
        }
    }
}

pub fn open_private(path: &Path) -> io::Result<File> {
    let file = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)?;
    let meta = file.metadata()?;
    if !meta.is_file() || meta.uid() != unsafe { libc::getuid() } || meta.mode() & 0o7777 != 0o600 {
        return Err(io::Error::from(io::ErrorKind::PermissionDenied));
    }
    Ok(file)
}

pub fn read_token(state: &Path) -> Result<Token, Code> {
    let file = open_private(&state.join("control-token")).map_err(token_error)?;
    let mut raw = Vec::new();
    file.take(44)
        .read_to_end(&mut raw)
        .map_err(|_| Code::TokenInvalid)?;
    parse_token(raw)
}

fn token_error(e: io::Error) -> Code {
    if e.kind() == io::ErrorKind::NotFound {
        Code::TokenMissing
    } else {
        Code::TokenInvalid
    }
}

pub(crate) fn parse_token(raw: Vec<u8>) -> Result<Token, Code> {
    let decoder = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        GeneralPurposeConfig::new()
            .with_encode_padding(false)
            .with_decode_padding_mode(base64::engine::DecodePaddingMode::RequireNone)
            .with_decode_allow_trailing_bits(true),
    );
    if raw.len() != 43 || decoder.decode(&raw).map(|d| d.len()).ok() != Some(32) {
        return Err(Code::TokenInvalid);
    }
    Ok(Token(raw))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn shutdown_probe_reset_is_not_closed_or_a_startup_retry() {
        let reset = || io::Error::from_raw_os_error(libc::ECONNRESET);
        assert_eq!(listener_connect_result(Err(reset()), true), Ok(true));
        assert_eq!(
            listener_connect_result(Err(reset()), false),
            Err(Code::ConnectFailed)
        );
        for shutting_down in [false, true] {
            assert_eq!(
                listener_connect_result(
                    Err(io::Error::from(io::ErrorKind::ConnectionRefused)),
                    shutting_down
                ),
                Ok(false)
            );
            assert_eq!(
                listener_connect_result(
                    Err(io::Error::from(io::ErrorKind::TimedOut)),
                    shutting_down
                ),
                Err(Code::Timeout)
            );
            for kind in [
                io::ErrorKind::PermissionDenied,
                io::ErrorKind::ConnectionAborted,
            ] {
                assert_eq!(
                    listener_connect_result(Err(io::Error::from(kind)), shutting_down),
                    Err(Code::ConnectFailed)
                );
            }
        }
    }
    use base64::{engine::general_purpose::URL_SAFE_NO_PAD, Engine};
    use std::{
        fs,
        os::unix::fs::{symlink, PermissionsExt},
    };

    #[test]
    fn c1_schema4_projection_accepts_only_the_current_schema_and_safe_listener() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config");
        fs::write(
            &path,
            "schema_version=4\n[server]\ncontrol_addr='127.0.0.1:18788'",
        )
        .unwrap();
        assert_eq!(control_addr(&path), Ok("127.0.0.1:18788".into()));
        for raw in [
            "schema_version=3\n[server]\ncontrol_addr='127.0.0.1:18788'",
            "schema_version=4\n[server]\ncontrol_addr='example.invalid:18788'",
            "schema_version=4\n[server]\ncontrol_addr='127.0.0.1:08788'",
        ] {
            fs::write(&path, raw).unwrap();
            assert_eq!(control_addr(&path), Err(Code::ConfigInvalid));
        }
    }

    #[test]
    fn paths_use_only_injected_home_and_explicit_absolute_overrides() {
        let home = tempfile::tempdir().unwrap();
        let mut settings = Settings {
            auto_start_core: false,
            router_source: crate::settings::RouterSource::Custom,
            router_path: String::new(),
            config_path: None,
            state_dir: None,
        };
        let paths = resolve(home.path(), &settings).unwrap();
        assert_eq!(
            paths.config,
            home.path()
                .join("Library/Application Support/Sluice/config.toml")
        );
        assert_eq!(
            paths.state,
            home.path()
                .join("Library/Application Support/Sluice/state")
        );
        settings.config_path = Some(home.path().join("custom.toml").to_str().unwrap().into());
        settings.state_dir = Some(home.path().join("other").to_str().unwrap().into());
        assert_eq!(
            resolve(home.path(), &settings).unwrap().state,
            home.path().join("other")
        );
        settings.state_dir = Some("../state".into());
        assert_eq!(resolve(home.path(), &settings), Err(Code::SettingsInvalid));
    }

    #[test]
    fn startup_uses_next_config_address_without_changing_live_verified_transport() {
        let dir = tempfile::tempdir().unwrap();
        let mut paths = resolve(dir.path(), &Settings::defaults(dir.path())).unwrap();
        std::fs::create_dir_all(paths.config.parent().unwrap()).unwrap();
        fs::write(
            &paths.config,
            "schema_version=4\n[server]\ncontrol_addr='127.0.0.1:19003'",
        )
        .unwrap();
        paths.verified = Some(VerifiedTarget {
            identity: crate::services::Identity {
                pid: 123,
                started_at: 456,
            },
            control_addr: "127.0.0.1:19002".into(),
            data_addr: "127.0.0.1:19001".into(),
        });
        assert_eq!(paths.control_addr().unwrap(), "127.0.0.1:19002");
        assert_eq!(paths.startup_control_addr().unwrap(), "127.0.0.1:19003");
        assert_eq!(paths.control_addr().unwrap(), "127.0.0.1:19002");
    }

    #[test]
    fn config_projects_address_without_validating_unactivated_routing() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config");
        for port in [1024, 18788, 65535] {
            fs::write(&path, format!("schema_version=4\nbogus=1\n[server]\ncontrol_addr='127.0.0.1:{port}'\n[endpoints.bad]\nmodel='absent'\npath_prefix='bad prefix'\n")).unwrap();
            assert_eq!(control_addr(&path).unwrap(), format!("127.0.0.1:{port}"));
        }
        // Config symlinks are allowed by Go's os.Open contract (unlike tokens).
        let link = dir.path().join("link");
        symlink(&path, &link).unwrap();
        assert_eq!(control_addr(&link).unwrap(), "127.0.0.1:65535");
    }

    #[test]
    fn config_rejects_go_invalid_schema_syntax_addresses_and_capacity() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config");
        for raw in [
            "schema_version=1\n[server]\ncontrol_addr='127.0.0.1:18788'",
            "schema_version=4.0\n[server]",
            "[server]",
            "schema_version=4",
            "schema_version=4\nserver=[]",
            "schema_version=4\n[server]\ncontrol_addr=18788",
            "schema_version=4\n[server]\ncontrol_addr='x'\ncontrol_addr='y'",
            "private='SECRET_SENTINEL",
            "schema_version=4\n#\u{fffd}",
        ] {
            fs::write(&path, raw).unwrap();
            assert_eq!(control_addr(&path), Err(Code::ConfigInvalid), "{raw}");
        }
        for addr in [
            "localhost:18788",
            "[::1]:18788",
            "0.0.0.0:18788",
            "127.0.0.2:18788",
            "example.invalid:18788",
            "127.0.0.1:80",
            "127.0.0.1:65536",
            "127.0.0.1:08788",
            "127.0.0.1:+18788",
            "http://127.0.0.1:18788",
            "127.0.0.1:18788/SECRET_SENTINEL",
            "127.0.0.1:18788 ",
        ] {
            fs::write(
                &path,
                format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
            )
            .unwrap();
            assert_eq!(control_addr(&path), Err(Code::ConfigInvalid), "{addr}");
        }
        fs::write(&path, [0xff]).unwrap();
        assert_eq!(control_addr(&path), Err(Code::ConfigInvalid));
        fs::write(&path, vec![b'#'; 1024 * 1024 + 1]).unwrap();
        assert_eq!(control_addr(&path), Err(Code::ConfigUnreadable));
        fs::remove_file(&path).unwrap();
        assert_eq!(control_addr(&path), Err(Code::ConfigUnreadable));
    }

    #[test]
    fn config_accepts_escape_supported_by_installed_go_parser() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config");
        fs::write(
            &path,
            "schema_version=4\nprivate=\"\\e\"\n[server]\ncontrol_addr='127.0.0.1:18788'",
        )
        .unwrap();
        assert_eq!(control_addr(&path).unwrap(), "127.0.0.1:18788");
    }

    #[test]
    fn token_missing_invalid_objects_content_and_private_mode() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("control-token");
        assert_eq!(read_token(dir.path()).unwrap_err(), Code::TokenMissing);
        for bytes in [
            vec![],
            vec![b'A'; 42],
            vec![b'A'; 44],
            vec![b'!'; 43],
            format!("{}\n", "A".repeat(43)).into_bytes(),
        ] {
            fs::write(&path, bytes).unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
            assert_eq!(read_token(dir.path()).unwrap_err(), Code::TokenInvalid);
        }
        let valid = URL_SAFE_NO_PAD.encode([7; 32]);
        fs::write(&path, &valid).unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o644)).unwrap();
        assert_eq!(read_token(dir.path()).unwrap_err(), Code::TokenInvalid);
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        let token = read_token(dir.path()).unwrap();
        assert_eq!(token.0, valid.as_bytes());
        assert!(!format!("{token:?}").contains(&valid));
        fs::rename(&path, dir.path().join("real")).unwrap();
        symlink(dir.path().join("real"), &path).unwrap();
        assert_eq!(read_token(dir.path()).unwrap_err(), Code::TokenInvalid);
        fs::remove_file(&path).unwrap();
        fs::create_dir(&path).unwrap();
        assert_eq!(read_token(dir.path()).unwrap_err(), Code::TokenInvalid);
        fs::remove_dir(&path).unwrap();
        let name = std::ffi::CString::new(path.as_os_str().as_encoded_bytes()).unwrap();
        assert_eq!(unsafe { libc::mkfifo(name.as_ptr(), 0o600) }, 0);
        assert_eq!(read_token(dir.path()).unwrap_err(), Code::TokenInvalid);
    }

    #[test]
    fn core_payload_accepts_one_name_and_rejects_ambiguous_versions() {
        let dir = tempfile::tempdir().unwrap();
        let current = dir.path().join(CORE_EXECUTABLE_NAME);
        let legacy = dir.path().join(LEGACY_CORE_EXECUTABLE_NAME);
        assert_eq!(core_executable_path(dir.path()).unwrap(), current);
        fs::write(&legacy, b"legacy").unwrap();
        assert_eq!(core_executable_path(dir.path()).unwrap(), legacy);
        fs::write(&current, b"current").unwrap();
        assert_eq!(
            core_executable_path(dir.path()),
            Err(Code::CandidateInvalid)
        );
        fs::remove_file(&current).unwrap();
        fs::remove_file(&legacy).unwrap();
        fs::write(dir.path().join(CORE_EXECUTABLE_NAME), b"current").unwrap();
        assert_eq!(
            core_executable_path(dir.path()).unwrap(),
            dir.path().join(CORE_EXECUTABLE_NAME)
        );
    }
}
