use crate::{error::Code, paths};
use std::{fs, io::Read, os::unix::fs::MetadataExt, path::Path};

#[derive(Debug, PartialEq, Eq)]
pub enum BootstrapDecision {
    Fresh,
    Existing,
    NeedsRepair,
}

pub fn classify(
    config: &Path,
    state: &Path,
    custom_paths: bool,
) -> Result<BootstrapDecision, Code> {
    let metadata = |path: &Path| match fs::symlink_metadata(path) {
        Ok(meta) => Ok(Some(meta)),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(_) => Err(Code::Io),
    };
    let config_meta = metadata(config)?;
    let state_meta = metadata(state)?;
    if config_meta.is_none() && state_meta.is_none() {
        return Ok(if custom_paths {
            BootstrapDecision::NeedsRepair
        } else {
            BootstrapDecision::Fresh
        });
    }
    let valid = config_meta.is_some_and(|m| m.is_file())
        && state_meta.is_some_and(|m| {
            m.is_dir() && m.mode() & 0o077 == 0 && m.uid() == unsafe { libc::geteuid() }
        });
    if !valid || paths::control_addr(config).is_err() {
        return Ok(BootstrapDecision::NeedsRepair);
    }
    let read = |name: &str, limit: u64| -> Option<Vec<u8>> {
        let mut bytes = Vec::new();
        paths::open_private(&state.join(name))
            .ok()?
            .take(limit + 1)
            .read_to_end(&mut bytes)
            .ok()?;
        if bytes.len() as u64 > limit {
            None
        } else {
            Some(bytes)
        }
    };
    let control = read("control-token", 43);
    let data = read("data-token", 43);
    let key = read("session-hmac-key", 32);
    if paths::read_token(state).is_err()
        || control == data
        || data.as_ref().is_none_or(|b| {
            b.len() != 43
                || !b
                    .iter()
                    .all(|v| v.is_ascii_alphanumeric() || *v == b'_' || *v == b'-')
        })
        || key.is_none_or(|b| b.len() != 32)
        || read("router.json", 1024 * 1024).is_none()
    {
        return Ok(BootstrapDecision::NeedsRepair);
    }
    Ok(BootstrapDecision::Existing)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{fs, os::unix::fs::PermissionsExt};

    fn initialized(config: &Path, state: &Path) {
        fs::create_dir_all(config.parent().unwrap()).unwrap();
        fs::create_dir_all(state).unwrap();
        fs::set_permissions(state, fs::Permissions::from_mode(0o700)).unwrap();
        fs::write(
            config,
            b"schema_version=4\n[server]\ncontrol_addr=\"127.0.0.1:8788\"\ndata_addr=\"127.0.0.1:8787\"\n",
        )
        .unwrap();
        fs::set_permissions(config, fs::Permissions::from_mode(0o600)).unwrap();
        for (name, bytes) in [
            (
                "control-token",
                b"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa".as_slice(),
            ),
            (
                "data-token",
                b"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb".as_slice(),
            ),
            (
                "session-hmac-key",
                b"01234567890123456789012345678901".as_slice(),
            ),
            ("router.json", b"{}".as_slice()),
        ] {
            let path = state.join(name);
            fs::write(&path, bytes).unwrap();
            fs::set_permissions(path, fs::Permissions::from_mode(0o600)).unwrap();
        }
    }

    #[test]
    fn bootstrap_classification_never_initializes_partial_or_custom_paths() {
        let dir = tempfile::tempdir().unwrap();
        let config = dir.path().join("config.toml");
        let state = dir.path().join("state");
        assert_eq!(
            classify(&config, &state, false).unwrap(),
            BootstrapDecision::Fresh
        );
        assert_eq!(
            classify(&config, &state, true).unwrap(),
            BootstrapDecision::NeedsRepair
        );
        initialized(&config, &state);
        assert_eq!(
            classify(&config, &state, false).unwrap(),
            BootstrapDecision::Existing
        );
        fs::write(&config, b"schema_version=4").unwrap();
        assert_eq!(
            classify(&config, &state, false).unwrap(),
            BootstrapDecision::NeedsRepair
        );
    }
}
