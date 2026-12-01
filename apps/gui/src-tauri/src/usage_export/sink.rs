use super::random_hex;
use crate::{
    error::Code,
    opencode::{bind_existing, BoundDirectory},
};
#[cfg(test)]
use std::path::PathBuf;
use std::{
    ffi::{OsStr, OsString},
    fs::File,
    io::{self, Write},
    path::Path,
};

/// A same-directory private temporary file that is published with an
/// inode-checked, no-replace link. The bound parent descriptor keeps every
/// relative operation out of a replacement directory.
pub(crate) struct ExportSink {
    directory: BoundDirectory,
    temp: OsString,
    target: OsString,
    file: Option<File>,
    published: bool,
}

impl ExportSink {
    pub(crate) fn create(path: &Path) -> Result<Self, Code> {
        let parent = path.parent().ok_or(Code::ExportUnavailable)?;
        let target = path.file_name().ok_or(Code::ExportUnavailable)?;
        if target.is_empty() || target == OsStr::new(".") || target == OsStr::new("..") {
            return Err(Code::ExportUnavailable);
        }
        let directory = bind_existing(parent).map_err(|_| Code::ExportUnavailable)?;
        if directory
            .entry_exists(target)
            .map_err(|_| Code::ExportUnavailable)?
        {
            return Err(Code::ExportTargetExists);
        }
        for _ in 0..4 {
            let temp = OsString::from(format!(".sluice-export-{}.tmp", random_hex(16)?));
            match directory.open_exclusive(&temp) {
                Ok(file) => {
                    return Ok(Self {
                        directory,
                        temp,
                        target: target.to_owned(),
                        file: Some(file),
                        published: false,
                    })
                }
                Err(Code::ExportTargetExists) => continue,
                Err(code) => return Err(code),
            }
        }
        Err(Code::ExportUnavailable)
    }

    /// Flush the staged file to stable storage. Publication authorization and
    /// the no-replace link happen later, after any slow sync has completed.
    pub(crate) fn sync(&mut self) -> Result<(), Code> {
        let file = self.file.as_ref().ok_or(Code::Io)?;
        file.sync_all().map_err(|_| Code::Io)
    }

    /// Link an already-synced staging file without overwriting a target.
    pub(crate) fn publish_synced(mut self) -> Result<(), Code> {
        let result = {
            let file = self.file.as_ref().ok_or(Code::Io)?;
            self.directory
                .verify_identity()
                .map_err(|_| Code::ExportTargetChanged)?;
            self.directory
                .publish_noreplace(&self.temp, &self.target, file)
        };
        if result.is_ok() {
            // From here Drop must never unlink the successfully published name.
            self.published = true;
        }
        result
    }

    #[cfg(test)]
    pub(crate) fn publish(mut self) -> Result<(), Code> {
        self.sync()?;
        self.publish_synced()
    }

    #[cfg(test)]
    pub(crate) fn temp_path(&self) -> PathBuf {
        self.directory.path().join(&self.temp)
    }
}

impl Write for ExportSink {
    fn write(&mut self, buffer: &[u8]) -> io::Result<usize> {
        self.file
            .as_mut()
            .ok_or_else(|| io::Error::from(io::ErrorKind::BrokenPipe))?
            .write(buffer)
    }

    fn flush(&mut self) -> io::Result<()> {
        self.file
            .as_mut()
            .ok_or_else(|| io::Error::from(io::ErrorKind::BrokenPipe))?
            .flush()
    }
}

impl Drop for ExportSink {
    fn drop(&mut self) {
        if self.published {
            return;
        }
        if let Some(file) = &self.file {
            // Only the exact inode this process created is removed. A replaced
            // temporary name or renamed parent leaves the foreign file alone.
            let _ = self.directory.unlink_owned(&self.temp, file);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::error::Code;
    use std::{
        fs,
        io::Write,
        os::unix::fs::{symlink, MetadataExt},
        path::{Path, PathBuf},
    };

    fn entries(dir: &Path) -> Vec<PathBuf> {
        let mut paths: Vec<_> = fs::read_dir(dir)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .collect();
        paths.sort();
        paths
    }

    #[test]
    fn usage_export_parent_swap_and_no_replace() {
        let root = tempfile::tempdir().unwrap();
        let root = root.path().canonicalize().unwrap();
        let existing = root.join("usage.csv");
        fs::write(&existing, b"KEEP").unwrap();
        assert_eq!(
            ExportSink::create(&existing).err(),
            Some(Code::ExportTargetExists)
        );
        assert_eq!(fs::read(&existing).unwrap(), b"KEEP");

        let linked = root.join("linked.csv");
        let missing = root.join("missing.csv");
        symlink(&missing, &linked).unwrap();
        assert_eq!(
            ExportSink::create(&linked).err(),
            Some(Code::ExportTargetExists)
        );
        assert!(fs::symlink_metadata(&linked)
            .unwrap()
            .file_type()
            .is_symlink());

        let fresh = root.join("fresh.csv");
        let mut sink = ExportSink::create(&fresh).unwrap();
        let temp_metadata = fs::metadata(sink.temp_path()).unwrap();
        assert_eq!(temp_metadata.mode() & 0o777, 0o600);
        assert_eq!(temp_metadata.uid(), unsafe { libc::getuid() });
        sink.write_all(b"complete export").unwrap();
        fs::write(&fresh, b"KEEP").unwrap();
        assert_eq!(sink.publish().err(), Some(Code::ExportTargetExists));
        assert_eq!(fs::read(&fresh).unwrap(), b"KEEP");
        assert_eq!(
            entries(&root),
            vec![fresh.clone(), linked.clone(), existing.clone()]
        );

        let sub = root.join("sub");
        fs::create_dir(&sub).unwrap();
        let target = sub.join("usage.csv");
        let mut sink = ExportSink::create(&target).unwrap();
        sink.write_all(b"bound directory").unwrap();
        let temp = sink.temp_path();
        fs::rename(&sub, root.join("moved")).unwrap();
        fs::create_dir(&sub).unwrap();
        fs::write(&target, b"SECRET").unwrap();
        assert_eq!(sink.publish().err(), Some(Code::ExportTargetChanged));
        assert_eq!(fs::read(&target).unwrap(), b"SECRET");
        assert!(!root.join("moved/usage.csv").exists());
        assert!(!root.join("moved").join(temp.file_name().unwrap()).exists());
        assert!(!temp.exists());

        let replace_dir = root.join("replace");
        fs::create_dir(&replace_dir).unwrap();
        let replace_target = replace_dir.join("usage.csv");
        let sink = ExportSink::create(&replace_target).unwrap();
        let temp = sink.temp_path();
        let ours = replace_dir.join("ours");
        fs::rename(&temp, &ours).unwrap();
        fs::write(&temp, b"attacker").unwrap();
        drop(sink);
        assert_eq!(fs::read(&temp).unwrap(), b"attacker");
        assert!(ours.exists());
    }
}
