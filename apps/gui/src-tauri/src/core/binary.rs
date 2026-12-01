use crate::{error::Code, settings::RouterSource};
use std::{
    fs,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
};

pub fn resolve(source: RouterSource, custom: &str, executable: &Path) -> Result<PathBuf, Code> {
    let path = match source {
        RouterSource::Custom => {
            if !Path::new(custom).is_absolute()
                || custom.chars().any(char::is_control)
                || custom.split('/').any(|part| part == "." || part == "..")
            {
                return Err(Code::SettingsInvalid);
            }
            PathBuf::from(custom)
        }
        RouterSource::Bundled => {
            let macos = executable.parent().ok_or(Code::SettingsInvalid)?;
            let contents = macos.parent().ok_or(Code::SettingsInvalid)?;
            let app = contents.parent().ok_or(Code::SettingsInvalid)?;
            if !executable.is_absolute()
                || macos.file_name().is_none_or(|p| p != "MacOS")
                || contents.file_name().is_none_or(|p| p != "Contents")
                || app.extension().is_none_or(|p| p != "app")
            {
                return Err(Code::SettingsInvalid);
            }
            let app = app.canonicalize().map_err(|_| Code::SettingsInvalid)?;
            let directory = macos.canonicalize().map_err(|_| Code::SettingsInvalid)?;
            let actual_exe = executable
                .canonicalize()
                .map_err(|_| Code::SettingsInvalid)?;
            if directory != app.join("Contents/MacOS")
                || actual_exe.parent() != Some(directory.as_path())
            {
                return Err(Code::SettingsInvalid);
            }
            let core = macos
                .join(crate::paths::CORE_EXECUTABLE_NAME)
                .canonicalize()
                .map_err(|_| Code::SettingsInvalid)?;
            if !core.starts_with(&directory) {
                return Err(Code::SettingsInvalid);
            }
            core
        }
    };
    let meta = fs::metadata(&path).map_err(|_| Code::SettingsInvalid)?;
    if !meta.is_file() || meta.permissions().mode() & 0o111 == 0 {
        return Err(Code::SettingsInvalid);
    }
    Ok(path)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{error::Code, settings::RouterSource};
    use std::{
        fs,
        os::unix::fs::{symlink, PermissionsExt},
    };
    #[test]
    fn bundled_follows_the_current_app_after_moving_with_cjk_and_spaces() {
        let root = tempfile::tempdir().unwrap();
        let original = root.path().join("Old.app");
        let macos = original.join("Contents/MacOS");
        fs::create_dir_all(&macos).unwrap();
        fs::write(macos.join("sluice-gui"), b"gui").unwrap();
        fs::write(macos.join("sluice"), b"core").unwrap();
        fs::set_permissions(
            macos.join("sluice"),
            fs::Permissions::from_mode(0o755),
        )
        .unwrap();
        let moved = root.path().join("新版 应用.app");
        fs::rename(&original, &moved).unwrap();
        let executable = moved.join("Contents/MacOS/sluice-gui");
        assert_eq!(
            resolve(RouterSource::Bundled, "", &executable).unwrap(),
            moved
                .join("Contents/MacOS/sluice")
                .canonicalize()
                .unwrap()
        );
        assert!(!original.exists());
    }
    #[test]
    fn bundled_rejects_escaping_symlinks_missing_and_nonexecutable_core() {
        let root = tempfile::tempdir().unwrap();
        let macos = root.path().join("App.app/Contents/MacOS");
        fs::create_dir_all(&macos).unwrap();
        let executable = macos.join("sluice-gui");
        fs::write(&executable, b"gui").unwrap();
        let core = macos.join("sluice");
        assert_eq!(
            resolve(RouterSource::Bundled, "", &executable),
            Err(Code::SettingsInvalid)
        );
        let outside = root.path().join("outside");
        fs::write(&outside, b"core").unwrap();
        fs::set_permissions(&outside, fs::Permissions::from_mode(0o755)).unwrap();
        symlink(&outside, &core).unwrap();
        assert_eq!(
            resolve(RouterSource::Bundled, "", &executable),
            Err(Code::SettingsInvalid)
        );
        fs::remove_file(&core).unwrap();
        fs::write(&core, b"core").unwrap();
        fs::set_permissions(&core, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(
            resolve(RouterSource::Bundled, "", &executable),
            Err(Code::SettingsInvalid)
        );
        assert_eq!(
            resolve(RouterSource::Custom, outside.to_str().unwrap(), &executable).unwrap(),
            outside
        );
    }
}
