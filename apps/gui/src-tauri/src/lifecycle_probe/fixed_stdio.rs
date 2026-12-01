//! Retained actual origins and borrowed inherited-slot corroboration only.
//! No process/FD inventory, libproc call, owning File around child stdio, or RPC.
use super::{decode, invalid, Code};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::{
    fs::{File, OpenOptions},
    os::{fd::AsRawFd, unix::fs::OpenOptionsExt},
    process::Command,
};

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn increment4_fixed_stdio_selection_keeps_actual_origin_and_clone_recipe() {
        let dir = tempfile::tempdir().unwrap();
        let output = OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .mode(0o600)
            .open(dir.path().join("output"))
            .unwrap();
        let mut fixed = FixedStdio::selection(output).unwrap();
        let mut command = Command::new("/synthetic/router");
        fixed.configure(&mut command).unwrap();
        let (objects, mappings, provenance) = fixed.facts().unwrap();
        assert_eq!(objects.len(), 3);
        assert_eq!(objects[1].access, "readwrite");
        assert_eq!(
            mappings.iter().map(|m| m.target).collect::<Vec<_>>(),
            vec![0, 1, 2]
        );
        assert!(provenance
            .iter()
            .all(|p| p.operation == "try_clone_from_retained"));
    }
    #[test]
    fn increment4_fixed_stdio_manager_alias_is_source_provenance_not_vnode_inference() {
        let dir = tempfile::tempdir().unwrap();
        let log = OpenOptions::new()
            .append(true)
            .create_new(true)
            .mode(0o600)
            .open(dir.path().join("log"))
            .unwrap();
        let mut fixed = FixedStdio::manager(log).unwrap();
        let mut command = Command::new("/synthetic/router");
        fixed.configure(&mut command).unwrap();
        let (objects, mappings, provenance) = fixed.facts().unwrap();
        assert_eq!(objects.len(), 2);
        assert_eq!(mappings[1].object_id, mappings[2].object_id);
        assert!(objects[1].append);
        assert_eq!(provenance.len(), 3);
    }
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub(super) struct Root {
    pub path: String,
    pub device: u64,
    pub inode: u64,
    pub uid: u32,
}
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
struct Scope {
    kind: String,
    outer_root: Root,
    runtime_root: Root,
}
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub(super) struct Object {
    id: String,
    parent_fd: i32,
    kind: String,
    device: u32,
    inode: u64,
    rdev: u32,
    mode: u16,
    uid: u32,
    nlink: u16,
    access: String,
    append: bool,
    nonblock: bool,
    parent_cloexec: bool,
}
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Mapping {
    target: i32,
    object_id: String,
    child_cloexec: String,
}
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Provenance {
    target: i32,
    object_id: String,
    operation: String,
}
type DescriptorFacts = (Vec<Object>, Vec<Mapping>, Vec<Provenance>);

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Plan {
    schema_version: u32,
    kind: String,
    test: bool,
    nonce: String,
    launch_id: String,
    role: String,
    source_tree_sha256: String,
    binding_sha256: String,
    raw_sha256: String,
    operation_id: String,
    revision: u64,
    ordinal: u64,
    scope: Scope,
    objects: Vec<Object>,
    mappings: Vec<Mapping>,
    mapping_provenance: Vec<Provenance>,
}

fn borrowed(fd: i32) -> Result<Object, Code> {
    let mut info: libc::stat = unsafe { std::mem::zeroed() };
    let flags = unsafe { libc::fcntl(fd, libc::F_GETFL) };
    let phase = unsafe { libc::fcntl(fd, libc::F_GETFD) };
    if fd < 0 || flags < 0 || phase < 0 || unsafe { libc::fstat(fd, &mut info) } != 0 {
        return invalid();
    }
    let kind = match info.st_mode & libc::S_IFMT {
        libc::S_IFREG => {
            if info.st_uid != unsafe { libc::getuid() }
                || info.st_nlink != 1
                || info.st_mode & 0o777 != 0o600
            {
                return invalid();
            }
            "regular"
        }
        libc::S_IFCHR => {
            use std::os::unix::fs::MetadataExt;
            let null = std::fs::metadata("/dev/null").map_err(|_| Code::Io)?;
            if null.rdev() as u32 != info.st_rdev as u32 {
                return invalid();
            }
            "null"
        }
        libc::S_IFIFO => "pipe",
        _ => return invalid(),
    };
    let access = match flags & libc::O_ACCMODE {
        libc::O_RDONLY => "read",
        libc::O_WRONLY => "write",
        libc::O_RDWR => "readwrite",
        _ => return invalid(),
    };
    Ok(Object {
        id: String::new(),
        parent_fd: fd,
        kind: kind.into(),
        device: info.st_dev as u32,
        inode: info.st_ino,
        rdev: info.st_rdev as u32,
        mode: info.st_mode,
        nlink: info.st_nlink,
        uid: info.st_uid,
        access: access.into(),
        append: flags & libc::O_APPEND != 0,
        nonblock: flags & libc::O_NONBLOCK != 0,
        parent_cloexec: phase & libc::FD_CLOEXEC != 0,
    })
}

#[derive(Debug)]
pub(crate) struct FixedStdio {
    stdin: File,
    output: File,
    stderr: Option<File>,
    configured: bool,
    #[cfg(test)]
    configured_clones: [i32; 3],
}
impl FixedStdio {
    fn null(write: bool) -> Result<File, Code> {
        OpenOptions::new()
            .read(!write)
            .write(write)
            .custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC)
            .open("/dev/null")
            .map_err(|_| Code::Io)
    }
    pub(crate) fn manager(log: File) -> Result<Self, Code> {
        Ok(Self {
            stdin: Self::null(false)?,
            output: log,
            stderr: None,
            configured: false,
            #[cfg(test)]
            configured_clones: [-1; 3],
        })
    }
    pub(super) fn selection(output: File) -> Result<Self, Code> {
        Ok(Self {
            stdin: Self::null(false)?,
            output,
            stderr: Some(Self::null(true)?),
            configured: false,
            #[cfg(test)]
            configured_clones: [-1; 3],
        })
    }
    pub(crate) fn configure(&mut self, command: &mut Command) -> Result<(), Code> {
        // Actual successful try_clone operations are the closed provenance;
        // stable vnode equality alone never supplies this fact.
        let stdin = self.stdin.try_clone().map_err(|_| Code::Io)?;
        let stdout = self.output.try_clone().map_err(|_| Code::Io)?;
        let stderr = self
            .stderr
            .as_ref()
            .unwrap_or(&self.output)
            .try_clone()
            .map_err(|_| Code::Io)?;
        #[cfg(test)]
        {
            self.configured_clones = [stdin.as_raw_fd(), stdout.as_raw_fd(), stderr.as_raw_fd()];
        }
        command.stdin(stdin).stdout(stdout).stderr(stderr);
        self.configured = true;
        Ok(())
    }
    pub(super) fn output_mut(&mut self) -> &mut File {
        &mut self.output
    }
    #[cfg(test)]
    pub(super) fn descriptor_witnesses(&self) -> Vec<i32> {
        // Borrowed witnesses of actual acquisitions only; never close or wrap
        // these numbers. Command owns all three configured clone objects.
        let mut fds = vec![self.stdin.as_raw_fd(), self.output.as_raw_fd()];
        if let Some(stderr) = &self.stderr {
            fds.push(stderr.as_raw_fd());
        }
        fds.extend(self.configured_clones);
        fds
    }
    fn facts(&self) -> Result<DescriptorFacts, Code> {
        if !self.configured {
            return invalid();
        }
        let mut input = borrowed(self.stdin.as_raw_fd())?;
        input.id = "stdin".into();
        let mut output = borrowed(self.output.as_raw_fd())?;
        output.id = "output".into();
        if input.kind != "null"
            || input.access != "read"
            || !matches!(output.kind.as_str(), "regular" | "null")
            || output.access == "read"
        {
            return invalid();
        }
        let mut objects = vec![input, output];
        let stderr_id = if let Some(stderr) = &self.stderr {
            let mut fact = borrowed(stderr.as_raw_fd())?;
            fact.id = "stderr".into();
            if fact.kind != "null" || fact.access != "write" {
                return invalid();
            }
            objects.push(fact);
            "stderr"
        } else {
            "output"
        };
        let mappings = vec![(0, "stdin"), (1, "output"), (2, stderr_id)]
            .into_iter()
            .map(|(target, id)| Mapping {
                target,
                object_id: id.into(),
                child_cloexec: "clear_after_exec".into(),
            })
            .collect::<Vec<_>>();
        let provenance = mappings
            .iter()
            .map(|m| Provenance {
                target: m.target,
                object_id: m.object_id.clone(),
                operation: "try_clone_from_retained".into(),
            })
            .collect();
        Ok((objects, mappings, provenance))
    }
    pub(super) fn plan(
        &self,
        base: &Value,
        nonce: &str,
        id: &str,
        scope: Value,
    ) -> Result<Vec<u8>, Code> {
        let (objects, mappings, provenance) = self.facts()?;
        let plan = Plan {
            schema_version: 1,
            kind: "fixture_fixed_descriptors".into(),
            test: true,
            nonce: nonce.into(),
            launch_id: id.into(),
            role: base["role"].as_str().ok_or(Code::Protocol)?.into(),
            source_tree_sha256: base["source_tree_sha256"]
                .as_str()
                .ok_or(Code::Protocol)?
                .into(),
            binding_sha256: base["binding_sha256"]
                .as_str()
                .ok_or(Code::Protocol)?
                .into(),
            raw_sha256: base["raw_sha256"].as_str().ok_or(Code::Protocol)?.into(),
            operation_id: base["operation_id"].as_str().ok_or(Code::Protocol)?.into(),
            revision: base["revision"].as_u64().ok_or(Code::Protocol)?,
            ordinal: base["ordinal"].as_u64().ok_or(Code::Protocol)?,
            scope: serde_json::from_value(scope).map_err(|_| Code::Protocol)?,
            objects,
            mappings,
            mapping_provenance: provenance,
        };
        let mut raw = serde_json::to_vec(&plan).map_err(|_| Code::Protocol)?;
        raw.push(b'\n');
        Ok(raw)
    }
}

pub(super) fn corroborate(raw: &[u8], expected: &Value) -> Result<Value, Code> {
    let plan: Plan = decode(raw)?;
    let notification_target = i32::try_from(
        expected["notification_target"]
            .as_i64()
            .ok_or(Code::Protocol)?,
    )
    .map_err(|_| Code::Protocol)?;
    if !plan.role.starts_with("gui_")
        || !plan.operation_id.is_empty()
        || plan.revision != 0
        || plan.ordinal == 0
        || notification_target <= 2
    {
        return invalid();
    }
    if plan.schema_version != 1
        || !plan.test
        || plan.kind != "fixture_fixed_descriptors"
        || expected["role"].as_str() != Some(plan.role.as_str())
        || expected["nonce"].as_str() != Some(plan.nonce.as_str())
        || expected["launch_id"].as_str() != Some(plan.launch_id.as_str())
        || expected["raw_sha256"].as_str() != Some(plan.raw_sha256.as_str())
        || expected["source_tree_sha256"].as_str() != Some(plan.source_tree_sha256.as_str())
        || expected["binding_sha256"].as_str() != Some(plan.binding_sha256.as_str())
        || plan.scope.kind != "runtime_actor"
        || serde_json::to_value(&plan.scope.outer_root).map_err(|_| Code::Protocol)?
            != expected["outer_root"]
        || serde_json::to_value(&plan.scope.runtime_root).map_err(|_| Code::Protocol)?
            != expected["runtime_root"]
        || plan.mappings.len() != 4
        || plan.objects.len() < 3
        || plan.objects.len() > 4
        || plan.mapping_provenance.len() != 4
    {
        return invalid();
    }
    let mut objects = std::collections::BTreeMap::new();
    let mut origins = std::collections::BTreeSet::new();
    for object in &plan.objects {
        if !matches!(
            object.id.as_str(),
            "stdin" | "output" | "stderr" | "notification"
        ) || object.parent_fd < 0
            || !origins.insert(object.parent_fd)
            || objects.insert(object.id.clone(), object).is_some()
        {
            return invalid();
        }
    }
    let mut result = Vec::new();
    let mut targets = std::collections::BTreeSet::new();
    let mut used = std::collections::BTreeSet::new();
    for (index, mapping) in plan.mappings.iter().enumerate() {
        let expected_object = objects.get(&mapping.object_id).ok_or(Code::Protocol)?;
        let p = &plan.mapping_provenance[index];
        if index == 0
            && (mapping.object_id != "stdin"
                || expected_object.kind != "null"
                || expected_object.access != "read")
        {
            return invalid();
        }
        if (1..3).contains(&index)
            && (!matches!(mapping.object_id.as_str(), "output" | "stderr")
                || !matches!(expected_object.kind.as_str(), "regular" | "null")
                || expected_object.access == "read")
        {
            return invalid();
        }
        if index == 3
            && (expected_object.kind != "pipe"
                || expected_object.access != "write"
                || expected_object.parent_fd != mapping.target)
        {
            return invalid();
        }
        used.insert(mapping.object_id.clone());
        if (index < 3 && mapping.target != index as i32)
            || (index == 3
                && (mapping.target <= 2
                    || mapping.object_id != "notification"
                    || mapping.target != notification_target))
            || !targets.insert(mapping.target)
            || mapping.child_cloexec != "clear_after_exec"
            || p.target != mapping.target
            || p.object_id != mapping.object_id
            || !matches!(
                p.operation.as_str(),
                "direct_same_file" | "try_clone_from_retained"
            )
        {
            return invalid();
        }
        let mut actual = borrowed(mapping.target)?;
        if actual.parent_cloexec {
            return invalid();
        }
        actual.id = expected_object.id.clone();
        actual.parent_fd = expected_object.parent_fd;
        actual.parent_cloexec = expected_object.parent_cloexec;
        if &actual != *expected_object {
            return invalid();
        }
        let mut value = serde_json::to_value(actual).map_err(|_| Code::Protocol)?;
        let fields = value.as_object_mut().ok_or(Code::Protocol)?;
        fields.remove("id");
        fields.remove("parent_fd");
        fields.remove("parent_cloexec");
        fields.insert("target".into(), json!(mapping.target));
        fields.insert("cloexec".into(), json!(false));
        result.push(value);
    }
    if used.len() != objects.len() {
        return invalid();
    }
    Ok(json!(result))
}
