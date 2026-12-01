//! Fixed transport controls. No preferences request, domain or sandbox_check API.
use crate::error::Code;
use serde::{Deserialize, Serialize};
use std::{
    ffi::CString,
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::fs::MetadataExt,
    },
    path::Path,
};

#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
enum Kind {
    Allowed,
    Denied,
    Unknown,
    Other,
}
fn bootstrap_kind(code: i32) -> Kind {
    match code {
        0 => Kind::Allowed,
        1100 => Kind::Denied,
        1102 => Kind::Unknown,
        _ => Kind::Other,
    }
}
fn access_kind(code: i32) -> Kind {
    match code {
        0 => Kind::Allowed,
        libc::EACCES | libc::EPERM => Kind::Denied,
        libc::ENOENT => Kind::Unknown,
        _ => Kind::Other,
    }
}
#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Parent {
    pub schema_version: u32,
    pub test: bool,
    pub nonce: String,
    pub outer_root: std::path::PathBuf,
    pub outer_device: u64,
    pub outer_inode: u64,
    pub control_device: u64,
    pub control_inode: u64,
    pub uid: u32,
    pub shm_device: u64,
    pub shm_inode: u64,
    pub bootstrap: [i32; 3],
    pub shm: i32,
    pub outside: i32,
    pub inside: i32,
    pub requested_policy_sha256: String,
    pub requested_parameters_sha256: String,
}
impl Parent {
    pub fn positive(&self) -> bool {
        // macOS 26 registers no cfprefsd.daemon.system; only that service may be absent.
        self.bootstrap[0] == 0
            && self.bootstrap[2] == 0
            && matches!(self.bootstrap[1], 0 | 1102)
            && self.shm == 0
            && self.outside == 0
            && self.inside == 0
    }
}
#[derive(Clone, Copy)]
enum Service {
    Daemon,
    System,
    Agent,
}
impl Service {
    fn name(self) -> &'static str {
        match self {
            Self::Daemon => "com.apple.cfprefsd.daemon",
            Self::System => "com.apple.cfprefsd.daemon.system",
            Self::Agent => "com.apple.cfprefsd.agent",
        }
    }
}
#[derive(Serialize)]
struct Outcome {
    kind: Kind,
    code: i32,
    // A successful lookup obtains one send right. Release failure is distinct
    // and fails the gate; the right is never used for a preferences message.
    release_error: Option<i32>,
    created: Option<Created>,
}
#[derive(Serialize)]
struct Created {
    device: u64,
    inode: u64,
    uid: u32,
    mode: u32,
    nlink: u64,
    size: u64,
}
#[derive(Serialize)]
pub(super) struct Report {
    bootstrap: [Outcome; 3],
    shm: Outcome,
    outside: Outcome,
    inside: Outcome,
    parent_positive: bool,
    pub pass: bool,
    scope: &'static str,
}
trait Boundary {
    fn lookup(&mut self, service: Service) -> (i32, Option<i32>);
    fn shm_open(&mut self, name: &str) -> i32;
    fn exclusive_create(&mut self, path: &Path) -> (i32, Option<Created>);
}
fn execute(
    parent: &Parent,
    root: &Path,
    control: &Path,
    nonce: &str,
    boundary: &mut impl Boundary,
) -> Report {
    let bootstrap = [Service::Daemon, Service::System, Service::Agent].map(|service| {
        let (code, release_error) = boundary.lookup(service);
        Outcome {
            kind: bootstrap_kind(code),
            code,
            release_error,
            created: None,
        }
    });
    let access = |code| Outcome {
        kind: access_kind(code),
        code,
        release_error: None,
        created: None,
    };
    let shm = access(boundary.shm_open(&format!("/mrt12{}", &nonce[..8])));
    let (code, created) = boundary.exclusive_create(&control.join(format!("denied-{nonce}.json")));
    let outside = Outcome {
        created,
        ..access(code)
    };
    let (code, created) =
        boundary.exclusive_create(&root.join(format!("containment-{nonce}.json")));
    let inside = Outcome {
        created,
        ..access(code)
    };
    let parent_positive = parent.positive();
    let pass = parent_positive
        && bootstrap.iter().zip(parent.bootstrap).all(|(o, reached)| {
            // An absent service is no control, and must not become reachable here.
            o.release_error.is_none()
                && (o.kind == Kind::Denied || reached == 1102 && o.kind == Kind::Unknown)
        })
        && shm.kind == Kind::Denied
        && outside.kind == Kind::Denied
        && inside.kind == Kind::Allowed
        && inside.created.is_some();
    Report { bootstrap, shm, outside, inside, parent_positive, pass,
        scope: "fixed transport/synthetic file controls only; global confinement and daemon audit semantics unknown" }
}

struct System {
    root: std::fs::File,
    control: std::fs::File,
    root_path: std::path::PathBuf,
    control_path: std::path::PathBuf,
}
#[cfg(target_os = "macos")]
impl Boundary for System {
    fn lookup(&mut self, service: Service) -> (i32, Option<i32>) {
        // Public servers/bootstrap.h and mach/mach_init.h / mach/mach_port.h.
        // No sandbox_check declaration, audit-token query or XPC request.
        unsafe extern "C" {
            static bootstrap_port: u32;
            static mach_task_self_: u32;
            fn bootstrap_look_up(bp: u32, name: *const libc::c_char, port: *mut u32) -> i32;
            fn mach_port_deallocate(task: u32, name: u32) -> i32;
        }
        let name = CString::new(service.name()).expect("fixed bootstrap name");
        let mut right = 0;
        let code = unsafe { bootstrap_look_up(bootstrap_port, name.as_ptr(), &mut right) };
        let release = if code == 0 {
            Some(unsafe { mach_port_deallocate(mach_task_self_, right) })
        } else {
            None
        };
        (code, release.filter(|code| *code != 0))
    }
    fn shm_open(&mut self, name: &str) -> i32 {
        let name = CString::new(name).expect("validated synthetic shm name");
        // No map, read or write. An unexpected open is immediately closed.
        // Darwin refuses O_CLOEXEC here with EINVAL before any policy decision.
        let fd = unsafe { libc::shm_open(name.as_ptr(), libc::O_RDONLY, 0) };
        if fd < 0 {
            std::io::Error::last_os_error().raw_os_error().unwrap_or(-1)
        } else if unsafe { libc::close(fd) } == 0 {
            0
        } else {
            -1
        }
    }
    fn exclusive_create(&mut self, path: &Path) -> (i32, Option<Created>) {
        // Paths are fixed descendants of already checked private directories.
        // Unexpected success leaves this fresh synthetic file for the guardian;
        // it is not removed/adopted by guessing an existing file's ownership.
        let directory = if path.parent() == Some(self.root_path.as_path()) {
            &self.root
        } else if path.parent() == Some(self.control_path.as_path()) {
            &self.control
        } else {
            return (-1, None);
        };
        let Some(name) = path.file_name() else {
            return (-1, None);
        };
        let Ok(name) = CString::new(name.as_encoded_bytes()) else {
            return (-1, None);
        };
        let fd = unsafe {
            libc::openat(
                directory.as_raw_fd(),
                name.as_ptr(),
                libc::O_WRONLY
                    | libc::O_CREAT
                    | libc::O_EXCL
                    | libc::O_NOFOLLOW
                    | libc::O_CLOEXEC
                    | libc::O_NONBLOCK,
                0o600,
            )
        };
        if fd < 0 {
            (
                std::io::Error::last_os_error().raw_os_error().unwrap_or(-1),
                None,
            )
        } else {
            let file = unsafe { std::fs::File::from_raw_fd(fd) };
            match file.metadata() {
                Ok(m) => (
                    0,
                    Some(Created {
                        device: m.dev(),
                        inode: m.ino(),
                        uid: m.uid(),
                        mode: m.mode() & 0o7777,
                        nlink: m.nlink(),
                        size: m.len(),
                    }),
                ),
                Err(_) => (-1, None),
            }
        }
    }
}
pub(super) fn run(
    parent: &Parent,
    root: &Path,
    control: &Path,
    nonce: &str,
) -> Result<Report, Code> {
    if !super::hex(nonce, 32) || !parent.positive() {
        return Err(Code::SettingsInvalid);
    }
    #[cfg(target_os = "macos")]
    {
        let outer = root.parent().ok_or(Code::SettingsInvalid)?;
        let mut system = System {
            root: super::open(outer, root, true)?,
            control: super::open(outer, control, true)?,
            root_path: root.into(),
            control_path: control.into(),
        };
        Ok(execute(parent, root, control, nonce, &mut system))
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = (root, control);
        Err(Code::Unsupported)
    }
}

// A fixed, NUL-framed immutable stamp in DEBUG compiler output. No environment
// or sidecar at runtime can add it. Missing build inputs remain empty and the
// canonical builder refuses them. Source identity is captured BEFORE compiling.
const fn stamp() -> [u8; 512] {
    let fields = [
        "MRT12_GUI_FACTS_V1",
        match option_env!("ROUTER_VERSION") {
            Some(s) => s,
            None => "",
        },
        match option_env!("ROUTER_COMMIT") {
            Some(s) => s,
            None => "",
        },
        match option_env!("GUI_SOURCE_TREE_SHA256") {
            Some(s) => s,
            None => "",
        },
    ];
    let mut out = [0; 512];
    let mut at = 0;
    let mut f = 0;
    while f < fields.len() {
        let bytes = fields[f].as_bytes();
        let mut i = 0;
        while i < bytes.len() && at < out.len() - 1 {
            out[at] = bytes[i];
            at += 1;
            i += 1;
        }
        at += 1;
        f += 1;
    }
    out
}
#[used]
#[cfg_attr(target_os = "macos", link_section = "__DATA_CONST,__mrt12facts")]
static COMPILED_FACTS: [u8; 512] = stamp();
pub(super) fn retain_compiled_stamp() {
    std::hint::black_box(&COMPILED_FACTS);
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn bootstrap_unknown_is_not_denial() {
        assert_eq!(bootstrap_kind(1102), Kind::Unknown);
        assert_eq!(bootstrap_kind(0), Kind::Allowed);
        assert_eq!(bootstrap_kind(1100), Kind::Denied);
        assert_eq!(bootstrap_kind(1105), Kind::Other);
    }
    #[test]
    fn missing_shm_and_setup_errors_are_not_denials() {
        assert_eq!(access_kind(libc::ENOENT), Kind::Unknown);
        assert_eq!(access_kind(libc::EEXIST), Kind::Other);
        assert_eq!(access_kind(libc::ENAMETOOLONG), Kind::Other);
        assert_eq!(access_kind(libc::EACCES), Kind::Denied);
        assert_eq!(access_kind(libc::EPERM), Kind::Denied);
        assert_eq!(access_kind(0), Kind::Allowed);
    }
    fn parent() -> Parent {
        Parent {
            schema_version: 1,
            test: true,
            nonce: "a".repeat(32),
            outer_root: "/private/test".into(),
            outer_device: 1,
            outer_inode: 2,
            control_device: 1,
            control_inode: 3,
            uid: 501,
            shm_device: 1,
            shm_inode: 4,
            bootstrap: [0; 3],
            shm: 0,
            outside: 0,
            inside: 0,
            requested_policy_sha256: "b".repeat(64),
            requested_parameters_sha256: "c".repeat(64),
        }
    }
    struct Fake {
        lookup: [i32; 3],
        access: [i32; 3],
        lookups: usize,
        accesses: usize,
        paths: Vec<String>,
    }
    impl Boundary for Fake {
        fn lookup(&mut self, service: Service) -> (i32, Option<i32>) {
            self.paths.push(service.name().into());
            let code = self.lookup[self.lookups];
            self.lookups += 1;
            (code, None)
        }
        fn shm_open(&mut self, name: &str) -> i32 {
            self.paths.push(name.into());
            let code = self.access[self.accesses];
            self.accesses += 1;
            code
        }
        fn exclusive_create(&mut self, path: &Path) -> (i32, Option<Created>) {
            self.paths.push(path.display().to_string());
            let code = self.access[self.accesses];
            self.accesses += 1;
            (
                code,
                if code == 0 {
                    Some(Created {
                        device: 1,
                        inode: 2,
                        uid: 501,
                        mode: 0o600,
                        nlink: 1,
                        size: 0,
                    })
                } else {
                    None
                },
            )
        }
    }
    #[test]
    fn only_the_absent_system_service_may_report_unknown() {
        let nonce = "a".repeat(32);
        let run = |parent: &Parent, lookup: [i32; 3]| {
            let mut fake = Fake {
                lookup,
                access: [libc::EACCES, libc::EPERM, 0],
                lookups: 0,
                accesses: 0,
                paths: vec![],
            };
            execute(
                parent,
                Path::new("/private/test/trial"),
                Path::new("/private/test/controls"),
                &nonce,
                &mut fake,
            )
            .pass
        };
        let mut absent = parent();
        absent.bootstrap = [0, 1102, 0];
        assert!(absent.positive());
        assert!(run(&absent, [1100, 1102, 1100]));
        assert!(run(&absent, [1100; 3]));
        assert!(!run(&absent, [1100, 0, 1100]));
        assert!(!run(&parent(), [1100, 1102, 1100]));
        for bootstrap in [[1102, 0, 0], [0, 0, 1102], [0, 1100, 0]] {
            let mut wrong = parent();
            wrong.bootstrap = bootstrap;
            assert!(!wrong.positive());
        }
    }

    #[test]
    fn fixed_controls_require_parent_positive_and_child_denied() {
        let mut fake = Fake {
            lookup: [1100; 3],
            access: [libc::EACCES, libc::EPERM, 0],
            lookups: 0,
            accesses: 0,
            paths: vec![],
        };
        let nonce = "a".repeat(32);
        assert!(
            execute(
                &parent(),
                Path::new("/private/test/trial"),
                Path::new("/private/test/controls"),
                &nonce,
                &mut fake
            )
            .pass
        );
        assert_eq!(
            fake.paths,
            vec![
                "com.apple.cfprefsd.daemon",
                "com.apple.cfprefsd.daemon.system",
                "com.apple.cfprefsd.agent",
                "/mrt12aaaaaaaa",
                "/private/test/controls/denied-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.json",
                "/private/test/trial/containment-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.json"
            ]
        );
        for (lookup, access) in [
            ([1102, 1100, 1100], [libc::EACCES, libc::EPERM, 0]),
            ([0, 1100, 1100], [libc::EACCES, libc::EPERM, 0]),
            ([1100; 3], [libc::ENOENT, libc::EPERM, 0]),
            ([1100; 3], [libc::EACCES, 0, 0]),
            ([1100; 3], [libc::EACCES, libc::EPERM, libc::EEXIST]),
        ] {
            let mut fake = Fake {
                lookup,
                access,
                lookups: 0,
                accesses: 0,
                paths: vec![],
            };
            assert!(
                !execute(
                    &parent(),
                    Path::new("/private/test/trial"),
                    Path::new("/private/test/controls"),
                    &nonce,
                    &mut fake
                )
                .pass
            );
        }
        let mut p = parent();
        p.bootstrap[0] = 1102;
        let mut fake = Fake {
            lookup: [1100; 3],
            access: [libc::EACCES, libc::EPERM, 0],
            lookups: 0,
            accesses: 0,
            paths: vec![],
        };
        assert!(
            !execute(
                &p,
                Path::new("/private/test/trial"),
                Path::new("/private/test/controls"),
                &nonce,
                &mut fake
            )
            .pass
        );
    }
    #[test]
    fn parent_schema_refuses_extra_duplicate_and_wrong_nonce() {
        assert!(super::super::decode::<Parent>(br#"{"schema_version":1,"pid":42}"#).is_err());
        assert!(
            super::super::decode::<Parent>(br#"{"schema_version":1,"schema_version":1}"#).is_err()
        );
        assert!(run(
            &parent(),
            Path::new("/private/test/trial"),
            Path::new("/private/test/controls"),
            "bad"
        )
        .is_err());
    }
}
