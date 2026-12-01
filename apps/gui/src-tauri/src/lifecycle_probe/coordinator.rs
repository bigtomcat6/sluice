//! Private debug fixture channel. Numeric identities never transfer a Child.
use super::{decode, hash, hex, invalid, native_launch, Code, Guard, Source, LIMIT};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::{
    fs::File,
    io::{Read, Write},
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::fs::{MetadataExt, OpenOptionsExt},
        unix::net::UnixStream,
    },
    path::{Path, PathBuf},
    process::{Child, Command},
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
struct Identity {
    pid: i32,
    birth: [i64; 2],
    uid: u32,
    ppid: i32,
    pgid: i32,
    executable: PathBuf,
    raw_sha256: String,
}
#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct Configuration {
    schema_version: u32,
    test: bool,
    kind: String,
    nonce: String,
    root: PathBuf,
    device: u64,
    inode: u64,
    uid: u32,
    socket: PathBuf,
    guardian: Identity,
    launch_id: String,
    role: String,
    executable: PathBuf,
    raw_sha256: String,
    source_tree_sha256: String,
    binding_sha256: String,
    policy_sha256: String,
    fd_plan_sha256: String,
    outer_root: super::fixed_stdio::Root,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Reply {
    schema_version: u32,
    nonce: String,
    launch_id: String,
    status: String,
    body: Value,
}
#[derive(Clone, Debug)]
pub(super) struct Channel {
    cfg: Configuration,
    aborted: Arc<std::sync::atomic::AtomicBool>,
    retained: Arc<Mutex<Vec<RetainedChild>>>,
    selection_slot: Option<HelperSlot>,
    #[cfg(test)]
    test_exchange: Option<TestExchange>,
}

pub(super) struct LaunchCorrelation<'a> {
    pub(super) role: &'a str,
    pub(super) operation: &'a str,
    pub(super) revision: u64,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub(super) struct HelperSlot {
    semantic_id: String,
    pub(super) ordinal: u64,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct HelperSlotContext {
    schema_version: u32,
    kind: String,
    test: bool,
    nonce: String,
    binding_sha256: String,
    source_tree_sha256: String,
    gui_instance: String,
    role: String,
    raw_sha256: String,
    slots: Vec<HelperSlot>,
}
fn parse_helper_slot(
    raw: &[u8],
    cfg: &Configuration,
    gui: &str,
    router_raw: &str,
) -> Result<Option<HelperSlot>, Code> {
    let context: HelperSlotContext = decode(raw)?;
    if context.schema_version != 1
        || context.kind != "fixture_helper_slot"
        || !context.test
        || context.nonce != cfg.nonce
        || context.binding_sha256 != cfg.binding_sha256
        || context.source_tree_sha256 != cfg.source_tree_sha256
        || context.gui_instance != gui
        || gui != cfg.launch_id
        || context.role != "bootstrap_selection"
        || context.raw_sha256 != router_raw
        || context.slots.len() > 1
    {
        return invalid();
    }
    let slot = context.slots.into_iter().next();
    if let Some(slot) = &slot {
        let bytes = slot.semantic_id.as_bytes();
        if slot.ordinal == 0
            || bytes.is_empty()
            || bytes.len() > 64
            || !bytes[0].is_ascii_lowercase()
            || !bytes
                .iter()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b"_.-".contains(b))
        {
            return invalid();
        }
    }
    Ok(slot)
}
#[cfg(test)]
#[derive(Clone)]
struct TestExchange(Arc<dyn Fn(Value) -> Result<Vec<u8>, Code> + Send + Sync>);
#[cfg(test)]
impl std::fmt::Debug for TestExchange {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("injected transport boundary")
    }
}

// Construct immediately after successful spawn, before any capture/transport.
// Error and panic both preserve the actual handle. There is no signal in Drop.
struct AbortOnDrop<'a>(&'a Channel, bool);
impl Drop for AbortOnDrop<'_> {
    fn drop(&mut self) {
        if self.1 {
            self.0
                .aborted
                .store(true, std::sync::atomic::Ordering::Release);
        }
    }
}
struct Creation<H> {
    handle: Option<H>,
    retained: Arc<Mutex<Vec<H>>>,
}
impl<H> Creation<H> {
    fn capture(
        handle: H,
        retained: Arc<Mutex<Vec<H>>>,
        capture: impl FnOnce(&H) -> Result<(), Code>,
    ) -> Result<H, Code> {
        let mut created = Self {
            handle: Some(handle),
            retained,
        };
        capture(created.handle.as_ref().ok_or(Code::Io)?)?;
        created.handle.take().ok_or(Code::Io)
    }
}
impl<H> Drop for Creation<H> {
    fn drop(&mut self) {
        if let Some(handle) = self.handle.take() {
            self.retained
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .push(handle);
        }
    }
}
#[derive(Debug)]
struct FixedTransients {
    command: Command,
    stdio: super::FixedStdio,
}
#[derive(Debug)]
struct RetainedChild<H = Child> {
    child: H,
    transients: Option<FixedTransients>,
}
pub(super) struct SpawnedFixed<H = Child> {
    created: Option<RetainedChild<H>>,
    retained: Arc<Mutex<Vec<RetainedChild<H>>>>,
}
impl SpawnedFixed<Child> {
    pub(super) fn child_mut(&mut self) -> Result<&mut Child, Code> {
        Ok(&mut self.created.as_mut().ok_or(Code::Io)?.child)
    }
}
impl<H> SpawnedFixed<H> {
    pub(super) fn stdio_mut(&mut self) -> Result<&mut super::FixedStdio, Code> {
        Ok(&mut self
            .created
            .as_mut()
            .ok_or(Code::Io)?
            .transients
            .as_mut()
            .ok_or(Code::Io)?
            .stdio)
    }
    pub(super) fn joined(mut self) {
        if let Some(created) = self.created.as_mut() {
            drop(created.transients.take());
        }
    }
}
impl<H> Drop for SpawnedFixed<H> {
    fn drop(&mut self) {
        if let Some(created) = self.created.take() {
            self.retained
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .push(created);
        }
    }
}
fn json_hash(value: &impl Serialize) -> Result<String, Code> {
    let mut raw = serde_json::to_vec(value).map_err(|_| Code::Protocol)?;
    raw.push(b'\n');
    hash(&raw)
}
fn command_values(command: &Command) -> Result<(Vec<String>, Vec<String>), Code> {
    let mut argv = vec![command
        .get_program()
        .to_str()
        .ok_or(Code::SettingsInvalid)?
        .to_owned()];
    for arg in command.get_args() {
        argv.push(arg.to_str().ok_or(Code::SettingsInvalid)?.to_owned());
    }
    let mut env = Vec::new();
    for (key, value) in command.get_envs() {
        env.push(format!(
            "{}={}",
            key.to_str().ok_or(Code::SettingsInvalid)?,
            value
                .ok_or(Code::SettingsInvalid)?
                .to_str()
                .ok_or(Code::SettingsInvalid)?
        ));
    }
    env.sort();
    Ok((argv, env))
}

#[cfg(target_os = "macos")]
fn identity(pid: i32, expected: &Path) -> Result<Identity, Code> {
    fn kernel(pid: i32) -> Result<Identity, Code> {
        let mut info: libc::proc_bsdinfo = unsafe { std::mem::zeroed() };
        let size = std::mem::size_of_val(&info) as i32;
        if unsafe {
            libc::proc_pidinfo(
                pid,
                libc::PROC_PIDTBSDINFO,
                0,
                (&mut info as *mut libc::proc_bsdinfo).cast(),
                size,
            )
        } != size
            || info.pbi_pid != pid as u32
            || info.pbi_status == 5
            || info.pbi_start_tvsec == 0
            || info.pbi_start_tvsec > i64::MAX as u64
            || info.pbi_start_tvusec >= 1_000_000
            || info.pbi_ppid == 0
            || info.pbi_pgid == 0
        {
            return invalid();
        }
        Ok(Identity {
            pid,
            birth: [info.pbi_start_tvsec as i64, info.pbi_start_tvusec as i64],
            uid: info.pbi_uid,
            ppid: info.pbi_ppid as i32,
            pgid: info.pbi_pgid as i32,
            executable: PathBuf::new(),
            raw_sha256: String::new(),
        })
    }
    fn actual_path(pid: i32) -> Result<PathBuf, Code> {
        let mut raw = vec![0u8; 4096];
        let count = unsafe { libc::proc_pidpath(pid, raw.as_mut_ptr().cast(), raw.len() as u32) };
        if count <= 0 || count as usize >= raw.len() {
            return invalid();
        }
        let end = raw
            .iter()
            .position(|b| *b == 0)
            .ok_or(Code::SettingsInvalid)?;
        Ok(PathBuf::from(
            std::str::from_utf8(&raw[..end]).map_err(|_| Code::SettingsInvalid)?,
        ))
    }
    if pid <= 0 || !expected.is_absolute() {
        return invalid();
    }
    let mut before = kernel(pid)?;
    if actual_path(pid)? != expected {
        return invalid();
    }
    let mut file = std::fs::OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK)
        .open(expected)
        .map_err(|_| Code::Io)?;
    let first = file.metadata().map_err(|_| Code::Io)?;
    if !first.is_file() || first.len() == 0 || first.len() > 256 * 1024 * 1024 {
        return invalid();
    }
    let raw = super::sha256_reader(&mut file).map_err(|_| Code::Io)?;
    let last = file.metadata().map_err(|_| Code::Io)?;
    let entry = std::fs::symlink_metadata(expected).map_err(|_| Code::Io)?;
    let same = |a: &std::fs::Metadata, b: &std::fs::Metadata| {
        (a.dev(), a.ino(), a.len(), a.mtime(), a.mtime_nsec())
            == (b.dev(), b.ino(), b.len(), b.mtime(), b.mtime_nsec())
    };
    if !same(&first, &last)
        || !same(&first, &entry)
        || entry.file_type().is_symlink()
        || actual_path(pid)? != expected
        || before != kernel(pid)?
    {
        return invalid();
    }
    before.executable = expected.into();
    before.raw_sha256 = raw;
    Ok(before)
}
#[cfg(not(target_os = "macos"))]
fn identity(_: i32, _: &Path) -> Result<Identity, Code> {
    Err(Code::Unsupported)
}

fn remaining(deadline: Instant) -> Result<Duration, Code> {
    deadline
        .checked_duration_since(Instant::now())
        .filter(|d| !d.is_zero())
        .ok_or(Code::Timeout)
}
#[cfg(target_os = "macos")]
fn connect(path: &Path, deadline: Instant) -> Result<UnixStream, Code> {
    use std::os::unix::ffi::OsStrExt;
    let bytes = path.as_os_str().as_bytes();
    let mut address: libc::sockaddr_un = unsafe { std::mem::zeroed() };
    if bytes.is_empty() || bytes.len() >= address.sun_path.len() || bytes.contains(&0) {
        return invalid();
    }
    address.sun_family = libc::AF_UNIX as libc::sa_family_t;
    address.sun_len = std::mem::size_of_val(&address) as u8;
    for (slot, byte) in address.sun_path.iter_mut().zip(bytes) {
        *slot = *byte as libc::c_char;
    }
    let fd = unsafe { libc::socket(libc::AF_UNIX, libc::SOCK_STREAM, 0) };
    if fd < 0 {
        return Err(Code::Io);
    }
    let stream = unsafe { UnixStream::from_raw_fd(fd) };
    stream.set_nonblocking(true).map_err(|_| Code::Io)?;
    let flags = unsafe { libc::fcntl(fd, libc::F_GETFD) };
    if flags < 0 || unsafe { libc::fcntl(fd, libc::F_SETFD, flags | libc::FD_CLOEXEC) } < 0 {
        return Err(Code::Io);
    }
    let result = unsafe {
        libc::connect(
            fd,
            (&address as *const libc::sockaddr_un).cast(),
            std::mem::size_of_val(&address) as libc::socklen_t,
        )
    };
    if result != 0 {
        if !matches!(
            std::io::Error::last_os_error().raw_os_error(),
            Some(libc::EINPROGRESS) | Some(libc::EAGAIN)
        ) {
            return Err(Code::ConnectFailed);
        }
        loop {
            let mut poll = libc::pollfd {
                fd,
                events: libc::POLLOUT,
                revents: 0,
            };
            let wait = remaining(deadline)?
                .as_millis()
                .saturating_add(1)
                .min(i32::MAX as u128) as i32;
            let result = unsafe { libc::poll(&mut poll, 1, wait) };
            if result == 0 {
                return Err(Code::Timeout);
            }
            if result < 0 {
                if std::io::Error::last_os_error().raw_os_error() == Some(libc::EINTR) {
                    continue;
                }
                return Err(Code::ConnectFailed);
            }
            let mut error = 0i32;
            let mut size = std::mem::size_of_val(&error) as libc::socklen_t;
            if unsafe {
                libc::getsockopt(
                    fd,
                    libc::SOL_SOCKET,
                    libc::SO_ERROR,
                    (&mut error as *mut i32).cast(),
                    &mut size,
                )
            } != 0
                || error != 0
            {
                return Err(Code::ConnectFailed);
            }
            break;
        }
    }
    remaining(deadline)?;
    stream.set_nonblocking(false).map_err(|_| Code::Io)?;
    Ok(stream)
}
#[cfg(not(target_os = "macos"))]
fn connect(_: &Path, _: Instant) -> Result<UnixStream, Code> {
    Err(Code::Unsupported)
}
fn write_deadline(stream: &mut UnixStream, mut raw: &[u8], deadline: Instant) -> Result<(), Code> {
    while !raw.is_empty() {
        stream
            .set_write_timeout(Some(remaining(deadline)?))
            .map_err(|_| Code::Io)?;
        let count = stream.write(raw).map_err(|_| Code::Io)?;
        if count == 0 {
            return Err(Code::Io);
        }
        raw = &raw[count..];
    }
    Ok(())
}
fn read_deadline(stream: &UnixStream, mut raw: &mut [u8], deadline: Instant) -> Result<(), Code> {
    while !raw.is_empty() {
        // Darwin refuses this with EINVAL once the Guardian has already replied and
        // closed; recvmsg can no longer block on such a socket.
        match stream.set_read_timeout(Some(remaining(deadline)?)) {
            Err(error) if error.raw_os_error() != Some(libc::EINVAL) => return Err(Code::Io),
            _ => {}
        }
        let mut storage = [0usize; 16];
        let mut iov = libc::iovec {
            iov_base: raw.as_mut_ptr().cast(),
            iov_len: raw.len(),
        };
        let mut message: libc::msghdr = unsafe { std::mem::zeroed() };
        message.msg_iov = &mut iov;
        message.msg_iovlen = 1;
        message.msg_control = storage.as_mut_ptr().cast();
        message.msg_controllen = std::mem::size_of_val(&storage) as _;
        let count = unsafe { libc::recvmsg(stream.as_raw_fd(), &mut message, 0) };
        if count <= 0 {
            return Err(Code::Io);
        }
        let mut ancillary = false;
        unsafe {
            let mut header = libc::CMSG_FIRSTHDR(&message);
            while !header.is_null() {
                ancillary = true;
                if (*header).cmsg_level == libc::SOL_SOCKET
                    && (*header).cmsg_type == libc::SCM_RIGHTS
                {
                    let length =
                        ((*header).cmsg_len as usize).saturating_sub(libc::CMSG_LEN(0) as usize);
                    let descriptors = libc::CMSG_DATA(header).cast::<i32>();
                    for i in 0..length / std::mem::size_of::<i32>() {
                        libc::close(*descriptors.add(i));
                    }
                }
                header = libc::CMSG_NXTHDR(&message, header);
            }
        }
        if ancillary || message.msg_flags & (libc::MSG_CTRUNC | libc::MSG_TRUNC) != 0 {
            return Err(Code::Protocol);
        }
        raw = &mut raw[count as usize..];
    }
    Ok(())
}
fn decode_reply(raw: &[u8], nonce: &str) -> Result<Reply, Code> {
    let reply: Reply = decode(raw)?;
    if reply.schema_version != 1
        || reply.nonce != nonce
        || !hex(&reply.launch_id, 32)
        || reply.body != json!({})
    {
        return invalid();
    }
    Ok(reply)
}

impl Channel {
    pub(super) fn admit(guard: &Guard) -> Result<Self, Code> {
        let launch = std::env::var("ROUTER_FIXTURE_LAUNCH_ID").map_err(|_| Code::Unsupported)?;
        if !hex(&launch, 32) {
            return invalid();
        }
        let cfg: Configuration = decode(
            &guard.read(
                &guard
                    .runtime()
                    .join(format!(".fixture-coordinator-{launch}.json")),
                LIMIT,
            )?,
        )?;
        let meta = super::open(guard.root(), guard.runtime(), true)?
            .metadata()
            .map_err(|_| Code::Io)?;
        let outer = guard.root().parent().ok_or(Code::SettingsInvalid)?;
        let role = match guard.entry_mode() {
            super::Entry::PathsOnly => "gui_paths_only",
            super::Entry::Observe => "gui_observe",
            super::Entry::Quit => "gui_quit",
            super::Entry::ScheduleIdle => "gui_schedule_idle",
            super::Entry::CoreControls => "gui_core_controls",
        };
        if cfg.schema_version != 1
            || !cfg.test
            || cfg.kind != "fixture_coordination"
            || cfg.nonce != guard.binding.nonce
            || cfg.root != guard.runtime()
            || (cfg.device, cfg.inode, cfg.uid)
                != (meta.dev(), meta.ino(), unsafe { libc::getuid() })
            || cfg.socket != outer.join("controls/guardian.sock")
            || cfg.launch_id != launch
            || cfg.role != role
            || cfg.executable != guard.gui()
            || cfg.raw_sha256 != guard.native.gui_sha256
            || cfg.source_tree_sha256 != guard.source.source_tree_sha256
            || cfg.binding_sha256 != guard.binding_hash
            || cfg.policy_sha256 != guard.native.child_policy_sha256
            || !hex(&cfg.fd_plan_sha256, 64)
            || cfg.outer_root.path != outer.to_str().ok_or(Code::SettingsInvalid)?
            || cfg.outer_root.uid != cfg.uid
        {
            return invalid();
        }
        let selection_slot = parse_helper_slot(
            &guard.read(
                &guard
                    .runtime()
                    .join(format!(".fixture-helper-slot-{launch}.json")),
                LIMIT,
            )?,
            &cfg,
            &guard.native.gui_instance,
            &guard.source.router_sha256,
        )?;
        let channel = Self {
            cfg,
            aborted: Arc::new(std::sync::atomic::AtomicBool::new(false)),
            retained: Arc::new(Mutex::new(Vec::new())),
            selection_slot,
            #[cfg(test)]
            test_exchange: None,
        };
        let argv: Vec<String> = std::env::args().collect();
        let mut env: Vec<String> = std::env::vars().map(|(k, v)| format!("{k}={v}")).collect();
        env.sort();
        let descriptor_raw = guard.read(
            &guard.runtime().join(format!(".fixture-fd-{launch}.json")),
            LIMIT,
        )?;
        if hash(&descriptor_raw)? != channel.cfg.fd_plan_sha256 {
            return invalid();
        }
        let local_fixed = super::fixed_stdio::corroborate(
            &descriptor_raw,
            &json!({"role":channel.cfg.role,"nonce":channel.cfg.nonce,
            "launch_id":launch,"raw_sha256":channel.cfg.raw_sha256,"source_tree_sha256":channel.cfg.source_tree_sha256,
            "binding_sha256":channel.cfg.binding_sha256,"outer_root":channel.cfg.outer_root,
            "runtime_root":{"path":channel.cfg.root,"device":channel.cfg.device,"inode":channel.cfg.inode,"uid":channel.cfg.uid},
            "notification_target":guard.native.exit_fd}),
        )?;
        let body = json!({"role":channel.cfg.role,"executable":channel.cfg.executable,"raw_sha256":channel.cfg.raw_sha256,
            "source_tree_sha256":channel.cfg.source_tree_sha256,"binding_sha256":channel.cfg.binding_sha256,
            "policy_sha256":channel.cfg.policy_sha256,"argv_sha256":json_hash(&argv)?,"env_sha256":json_hash(&env)?,"fd_plan_sha256":channel.cfg.fd_plan_sha256,"local_fixed":local_fixed});
        channel.await_ack(&launch, "child_entry", body)?;
        Ok(channel)
    }
    pub(super) fn fence(&self) -> Result<(), Code> {
        if self.aborted.load(std::sync::atomic::Ordering::Acquire) {
            Err(Code::CoreIdentityUnverified)
        } else {
            Ok(())
        }
    }
    pub(super) fn abort<T>(&self, code: Code) -> Result<T, Code> {
        self.aborted
            .store(true, std::sync::atomic::Ordering::Release);
        Err(code)
    }
    #[cfg(target_os = "macos")]
    fn peer(&self, socket: &UnixStream) -> Result<(), Code> {
        let mut uid = 0;
        let mut gid = 0;
        let mut pid = 0i32;
        let mut size = std::mem::size_of_val(&pid) as libc::socklen_t;
        if unsafe { libc::getpeereid(socket.as_raw_fd(), &mut uid, &mut gid) } != 0
            || unsafe {
                libc::getsockopt(
                    socket.as_raw_fd(),
                    0,
                    libc::LOCAL_PEERPID,
                    (&mut pid as *mut i32).cast(),
                    &mut size,
                )
            } != 0
            || size as usize != std::mem::size_of_val(&pid)
            || uid != self.cfg.uid
            || pid != self.cfg.guardian.pid
            || identity(pid, &self.cfg.guardian.executable)? != self.cfg.guardian
        {
            return invalid();
        }
        Ok(())
    }
    #[cfg(not(target_os = "macos"))]
    fn peer(&self, _: &UnixStream) -> Result<(), Code> {
        Err(Code::Unsupported)
    }
    fn request(&self, id: &str, kind: &str, body: Value, deadline: Instant) -> Result<Reply, Code> {
        self.fence()?;
        let frame = json!({"schema_version":1,"kind":kind,"nonce":self.cfg.nonce,"sender":self.cfg.launch_id,"launch_id":id,"body":body});
        #[cfg(test)]
        if let Some(exchange) = &self.test_exchange {
            return match (exchange.0)(frame) {
                Ok(raw) => match decode_reply(&raw, &self.cfg.nonce) {
                    Ok(reply) => Ok(reply),
                    Err(e) => self.abort(e),
                },
                Err(e) => self.abort(e),
            };
        }
        let result = (|| {
            let mut socket = connect(&self.cfg.socket, deadline)?;
            self.peer(&socket)?;
            remaining(deadline)?;
            let raw = serde_json::to_vec(&frame).map_err(|_| Code::Protocol)?;
            if raw.len() > LIMIT {
                return invalid();
            }
            write_deadline(&mut socket, &(raw.len() as u32).to_be_bytes(), deadline)?;
            write_deadline(&mut socket, &raw, deadline)?;
            // The Guardian reads to end of stream to reject extra frame bytes.
            socket
                .shutdown(std::net::Shutdown::Write)
                .map_err(|_| Code::Io)?;
            let mut header = [0; 4];
            read_deadline(&socket, &mut header, deadline)?;
            let size = u32::from_be_bytes(header) as usize;
            if size == 0 || size > LIMIT {
                return invalid();
            }
            let mut raw = vec![0; size];
            read_deadline(&socket, &mut raw, deadline)?;
            decode_reply(&raw, &self.cfg.nonce)
        })();
        match result {
            Ok(r) => Ok(r),
            Err(e) => self.abort(e),
        }
    }
    fn await_ack(&self, id: &str, kind: &str, body: Value) -> Result<(), Code> {
        let deadline = Instant::now() + Duration::from_secs(2);
        let mut kind = kind;
        let mut body = body;
        loop {
            let r = self.request(id, kind, body, deadline)?;
            if r.launch_id != id {
                return self.abort(Code::Protocol);
            }
            match r.status.as_str() {
                "ack" => return Ok(()),
                "pending" => {}
                _ => return self.abort(Code::Protocol),
            }
            if Instant::now() >= deadline {
                return self.abort(Code::Timeout);
            }
            std::thread::sleep(Duration::from_millis(5));
            kind = "wait_ack";
            body = json!({});
        }
    }
    pub(super) fn selection_ordinal(&self) -> Result<u64, Code> {
        self.fence()?;
        self.selection_slot
            .as_ref()
            .map(|slot| slot.ordinal)
            .ok_or(Code::Unsupported)
    }
    fn launch_plan(
        &self,
        command: &mut Command,
        source: &Source,
        role: &str,
        operation: &str,
        revision: u64,
        id: &str,
    ) -> Result<Value, Code> {
        let ordinal = if role == "bootstrap_selection" {
            self.selection_ordinal()?
        } else {
            1
        };
        if !matches!(role, "bootstrap_selection" | "manager" | "successor")
            || (matches!(role, "successor") && (!hex(operation, 32) || revision == 0))
        {
            return invalid();
        }
        command.env("ROUTER_FIXTURE_LAUNCH_ID", id);
        let (argv, env) = command_values(command)?;
        let fixed = argv.get(1).is_some_and(|v| v == "supervise")
            && match role {
                "bootstrap_selection" => {
                    argv.get(2).is_some_and(|v| v == "bootstrap")
                        && argv.last().is_some_and(|v| v == "--resolve-manager")
                }
                "manager" => {
                    argv.get(2).is_some_and(|v| v == "run")
                        && !argv.iter().any(|v| v == "--handoff-operation-id")
                }
                "successor" => {
                    argv.get(2).is_some_and(|v| v == "run")
                        && argv
                            .windows(2)
                            .any(|v| v[0] == "--handoff-operation-id" && v[1] == operation)
                        && argv.windows(2).any(|v| {
                            v[0] == "--handoff-accepted-revision" && v[1] == revision.to_string()
                        })
                }
                _ => false,
            };
        if !fixed {
            return self.abort(Code::SettingsInvalid);
        }
        let plan = json!({"role":role,"executable":command.get_program(),"raw_sha256":source.router_sha256,
            "source_tree_sha256":source.source_tree_sha256,"binding_sha256":self.cfg.binding_sha256,
            "policy_sha256":self.cfg.policy_sha256,"argv_sha256":json_hash(&argv)?,"env_sha256":json_hash(&env)?,
            "operation_id":operation,"revision":revision,"ordinal":ordinal});
        Ok(plan)
    }
    fn reserved_launch<T>(
        &self,
        id: &str,
        plan: Value,
        spawn: impl FnOnce() -> Result<T, Code>,
    ) -> Result<T, Code> {
        let reply = self.request(id, "prearm", plan, Instant::now() + Duration::from_secs(2))?;
        if reply.status != "allocated" || reply.launch_id != id {
            return self.abort(Code::Protocol);
        }
        spawn()
    }
    pub(super) fn spawn(
        &self,
        guard: &Guard,
        mut command: Command,
        fixed: super::FixedStdio,
        source: &Source,
        correlation: LaunchCorrelation<'_>,
    ) -> Result<SpawnedFixed, Code> {
        let LaunchCorrelation {
            role,
            operation,
            revision,
        } = correlation;
        self.fence()?;
        guard.revalidate()?;
        let mut file = super::open(guard.root(), Path::new(command.get_program()), false)?;
        // Same opened bytes are checked before any prearm or spawn effect.
        let facts = super::go_facts(&mut file)?;
        native_launch(&facts, source, || {
            guard.binary_source(Path::new(command.get_program()), source)?;
            // Generate the exact launch ID before the one durable prearm so the
            // child environment hash already includes its final launch ID.
            // Use OS random bytes directly; no process, caller token or renderer ID.
            let mut random = File::open("/dev/urandom").map_err(|_| Code::Io)?;
            let mut bytes = [0; 16];
            random.read_exact(&mut bytes).map_err(|_| Code::Io)?;
            let id = bytes.iter().map(|b| format!("{b:02x}")).collect::<String>();
            let mut plan =
                self.launch_plan(&mut command, source, role, operation, revision, &id)?;
            let descriptor_raw=fixed.plan(&plan,&self.cfg.nonce,&id,json!({"kind":"runtime_actor","outer_root":self.cfg.outer_root,
                "runtime_root":{"path":self.cfg.root,"device":self.cfg.device,"inode":self.cfg.inode,"uid":self.cfg.uid}}))?;
            let directory = super::open(guard.root(), guard.runtime(), true)?;
            let leaf =
                std::ffi::CString::new(format!(".fixture-fd-{id}.json")).map_err(|_| Code::Io)?;
            let fd = unsafe {
                libc::openat(
                    directory.as_raw_fd(),
                    leaf.as_ptr(),
                    libc::O_WRONLY
                        | libc::O_CREAT
                        | libc::O_EXCL
                        | libc::O_NOFOLLOW
                        | libc::O_CLOEXEC,
                    0o600,
                )
            };
            if fd < 0 {
                return self.abort(Code::Io);
            }
            let mut output = unsafe { File::from_raw_fd(fd) };
            output.write_all(&descriptor_raw).map_err(|_| Code::Io)?;
            output.sync_all().map_err(|_| Code::Io)?;
            guard.revalidate()?;
            plan["fd_plan_sha256"] = json!(hash(&descriptor_raw)?);
            self.reserved_launch(&id, plan, || {
                let child = match command.spawn() {
                    Ok(child) => child,
                    Err(_) => return self.abort(Code::Io),
                };
                let mut fence = AbortOnDrop(self, true);
                let result = Creation::capture(
                    RetainedChild {
                        child,
                        transients: Some(FixedTransients {
                            command,
                            stdio: fixed,
                        }),
                    },
                    self.retained.clone(),
                    |created| {
                        let command = &created.transients.as_ref().ok_or(Code::Io)?.command;
                        let actual =
                            identity(created.child.id() as i32, Path::new(command.get_program()))?;
                        if actual.ppid != std::process::id() as i32
                            || actual.raw_sha256 != source.router_sha256
                        {
                            return invalid();
                        }
                        self.await_ack(&id, "register_started", json!({"child":actual}))
                    },
                );
                match result {
                    Ok(created) => {
                        fence.1 = false;
                        Ok(SpawnedFixed {
                            created: Some(created),
                            retained: self.retained.clone(),
                        })
                    }
                    Err(_) => self.abort(Code::CoreIdentityUnverified),
                }
            })
        })
    }
    #[cfg(test)]
    pub(super) fn selection_test_channel(
        source: &Source,
        gui: &str,
        ordinal: u64,
        exchange: impl Fn(Value) -> Result<Vec<u8>, Code> + Send + Sync + 'static,
    ) -> Self {
        Self {
            cfg: Configuration {
                schema_version: 1,
                test: true,
                kind: "fixture_coordination".into(),
                nonce: "a".repeat(32),
                root: "/pure/root".into(),
                device: 1,
                inode: 2,
                uid: 501,
                socket: "/pure/controls/guardian.sock".into(),
                guardian: Identity {
                    pid: 7,
                    birth: [1, 2],
                    uid: 501,
                    ppid: 6,
                    pgid: 7,
                    executable: "/pure/guardian".into(),
                    raw_sha256: "f".repeat(64),
                },
                launch_id: gui.into(),
                role: "gui_observe".into(),
                executable: "/pure/gui".into(),
                raw_sha256: "d".repeat(64),
                source_tree_sha256: source.source_tree_sha256.clone(),
                binding_sha256: source.binding_sha256.clone(),
                policy_sha256: "e".repeat(64),
                fd_plan_sha256: "f".repeat(64),
                outer_root: super::fixed_stdio::Root {
                    path: "/pure".into(),
                    device: 1,
                    inode: 2,
                    uid: 501,
                },
            },
            aborted: Arc::new(std::sync::atomic::AtomicBool::new(false)),
            retained: Arc::new(Mutex::new(Vec::new())),
            selection_slot: Some(HelperSlot {
                semantic_id: format!("selection-{ordinal}"),
                ordinal,
            }),
            test_exchange: Some(TestExchange(Arc::new(exchange))),
        }
    }
    pub(super) fn retain(&self, created: SpawnedFixed) {
        drop(created);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicUsize, Ordering};

    #[derive(Debug)]
    struct TestCreationHandle(Arc<AtomicUsize>);
    impl Drop for TestCreationHandle {
        fn drop(&mut self) {
            self.0.fetch_add(1, Ordering::SeqCst);
        }
    }
    fn fixed_creation(
        root: &Path,
        selection: bool,
        dropped: Arc<AtomicUsize>,
    ) -> (RetainedChild<TestCreationHandle>, Vec<i32>) {
        let mut options = std::fs::OpenOptions::new();
        options.create_new(true).mode(0o600);
        if selection {
            options.read(true).write(true);
        } else {
            options.append(true);
        }
        let output = options.open(root.join("output")).unwrap();
        let mut stdio = if selection {
            super::super::FixedStdio::selection(output).unwrap()
        } else {
            super::super::FixedStdio::manager(output).unwrap()
        };
        let mut command = Command::new("/synthetic/router");
        command.arg("owned-command-witness");
        stdio.configure(&mut command).unwrap();
        let witnesses = stdio.descriptor_witnesses();
        assert_eq!(witnesses.len(), if selection { 6 } else { 5 });
        (
            RetainedChild {
                child: TestCreationHandle(dropped),
                transients: Some(FixedTransients { command, stdio }),
            },
            witnesses,
        )
    }
    fn descriptors_are(witnesses: &[i32], open: bool) {
        for &fd in witnesses {
            // Borrow only exact actual acquisitions; no PID query, inventory,
            // owning wrapper, numeric close or process action.
            assert_eq!(unsafe { libc::fcntl(fd, libc::F_GETFD) } >= 0, open);
        }
    }
    fn retained_command<H>(created: &RetainedChild<H>) {
        let transients = created.transients.as_ref().unwrap();
        assert_eq!(transients.command.get_program(), "/synthetic/router");
        assert_eq!(transients.command.get_args().count(), 1);
    }
    #[test]
    fn increment4_fix1_command_clones_survive_capture_error_and_panic() {
        for selection in [false, true] {
            for panic_capture in [false, true] {
                let root = tempfile::tempdir().unwrap();
                let dropped = Arc::new(AtomicUsize::new(0));
                let retained = Arc::new(Mutex::new(Vec::new()));
                let (created, witnesses) = fixed_creation(root.path(), selection, dropped.clone());
                let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                    Creation::capture(created, retained.clone(), |bundle| {
                        retained_command(bundle);
                        descriptors_are(&witnesses, true);
                        if panic_capture {
                            panic!("injected capture panic");
                        }
                        Err(Code::Protocol)
                    })
                }));
                if panic_capture {
                    assert_eq!(
                        result.err().unwrap().downcast_ref::<&str>(),
                        Some(&"injected capture panic")
                    );
                } else {
                    assert!(matches!(result, Ok(Err(Code::Protocol))));
                }
                // The caller-owned Command was moved; only the retained bundle
                // now owns its actual three Stdio clones and all origin Files.
                assert_eq!(retained.lock().unwrap().len(), 1);
                retained_command(&retained.lock().unwrap()[0]);
                descriptors_are(&witnesses, true);
                assert_eq!(dropped.load(Ordering::SeqCst), 0);
                drop(retained);
                descriptors_are(&witnesses, false);
                assert_eq!(dropped.load(Ordering::SeqCst), 1);
            }
        }
    }
    #[test]
    fn increment4_fix1_command_clones_follow_selection_assessment() {
        for outcome in ["complete", "error", "panic"] {
            let root = tempfile::tempdir().unwrap();
            let dropped = Arc::new(AtomicUsize::new(0));
            let retained = Arc::new(Mutex::new(Vec::new()));
            let (created, witnesses) = fixed_creation(root.path(), true, dropped.clone());
            let created = Creation::capture(created, retained.clone(), |bundle| {
                retained_command(bundle);
                descriptors_are(&witnesses, true);
                Ok(())
            })
            .unwrap();
            let mut live = SpawnedFixed {
                created: Some(created),
                retained: retained.clone(),
            };
            live.stdio_mut().unwrap().output_mut().metadata().unwrap();
            descriptors_are(&witnesses, true);
            match outcome {
                "complete" => live.joined(),
                "error" => {
                    let assessment: Result<(), Code> = Err(Code::Timeout);
                    assert!(assessment.is_err());
                    drop(live); // Same owner Drop as a fallible selection scope.
                }
                "panic" => {
                    let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                        let _owned = live;
                        panic!("injected selection assessment panic");
                    }));
                    assert_eq!(
                        result.err().unwrap().downcast_ref::<&str>(),
                        Some(&"injected selection assessment panic")
                    );
                }
                _ => unreachable!(),
            }
            assert_eq!(retained.lock().unwrap().len(), 1);
            descriptors_are(&witnesses, outcome != "complete");
            assert_eq!(dropped.load(Ordering::SeqCst), 0);
            if outcome != "complete" {
                retained_command(&retained.lock().unwrap()[0]);
            }
            drop(retained);
            descriptors_are(&witnesses, false);
            assert_eq!(dropped.load(Ordering::SeqCst), 1);
        }
    }

    #[test]
    fn increment2_fix1_helper_slot_context_is_strict_and_bound_to_exact_gui_source() {
        let source = super::super::tests::source();
        let gui = "1".repeat(32);
        let channel = Channel::selection_test_channel(&source, &gui, 7, |_| {
            panic!("no transport during slot parse")
        });
        let value = json!({"schema_version":1,"kind":"fixture_helper_slot","test":true,"nonce":channel.cfg.nonce,
            "binding_sha256":channel.cfg.binding_sha256,"source_tree_sha256":channel.cfg.source_tree_sha256,
            "gui_instance":gui,"role":"bootstrap_selection","raw_sha256":source.router_sha256,
            "slots":[{"semantic_id":"selection-a","ordinal":7}]});
        let parsed = parse_helper_slot(
            &serde_json::to_vec(&value).unwrap(),
            &channel.cfg,
            &gui,
            &source.router_sha256,
        )
        .unwrap()
        .unwrap();
        assert_eq!(parsed.ordinal, 7);
        for (key, bad) in [
            ("nonce", json!("b".repeat(32))),
            ("binding_sha256", json!("c".repeat(64))),
            ("source_tree_sha256", json!("d".repeat(64))),
            ("gui_instance", json!("2".repeat(32))),
            ("role", json!("bootstrap_describe")),
            ("raw_sha256", json!("e".repeat(64))),
            ("extra", json!(1)),
        ] {
            let mut bad_value = value.clone();
            bad_value[key] = bad;
            assert!(parse_helper_slot(
                &serde_json::to_vec(&bad_value).unwrap(),
                &channel.cfg,
                &gui,
                &source.router_sha256
            )
            .is_err());
        }
        let mut empty = value;
        empty["slots"] = json!([]);
        assert!(parse_helper_slot(
            &serde_json::to_vec(&empty).unwrap(),
            &channel.cfg,
            &gui,
            &source.router_sha256
        )
        .unwrap()
        .is_none());
        let mut unsupported = channel;
        unsupported.selection_slot = None;
        let mut command = Command::new("/pure/router");
        command.args(["supervise", "bootstrap", "--resolve-manager"]);
        assert!(unsupported
            .launch_plan(
                &mut command,
                &source,
                "bootstrap_selection",
                "",
                0,
                &"a".repeat(32)
            )
            .is_err());
    }
    #[test]
    fn increment2_fix1_two_gui_selection_producers_use_declared_global_slots_and_refuse_replacement(
    ) {
        use std::collections::HashSet;
        let source = super::super::tests::source();
        let reservations = Arc::new(Mutex::new(HashSet::new()));
        let spawns = Arc::new(std::sync::atomic::AtomicU64::new(0));
        let make = |gui: &str, slot: u64| {
            let reservations = reservations.clone();
            Channel::selection_test_channel(&source, gui, slot, move |frame| {
                let plan = &frame["body"];
                if plan["ordinal"] != slot {
                    return Err(Code::Protocol);
                }
                let key = (
                    plan["role"].to_string(),
                    plan["operation_id"].to_string(),
                    plan["raw_sha256"].to_string(),
                    plan["ordinal"].as_u64().unwrap(),
                );
                if !reservations.lock().unwrap().insert(key) {
                    return Err(Code::Protocol);
                }
                Ok(serde_json::to_vec(&json!({"schema_version":1,"nonce":frame["nonce"],"launch_id":frame["launch_id"],"status":"allocated","body":{}})).unwrap())
            })
        };
        let a = make(&"1".repeat(32), 1);
        let b = make(&"2".repeat(32), 2);
        let invoke = |channel: &Channel, id: &str| {
            let mut command = Command::new("/pure/router");
            command.args([
                "supervise",
                "bootstrap",
                "--source-app",
                "/pure/A.app",
                "--resolve-manager",
            ]);
            let plan =
                channel.launch_plan(&mut command, &source, "bootstrap_selection", "", 0, id)?;
            channel.reserved_launch(id, plan, || {
                spawns.fetch_add(1, std::sync::atomic::Ordering::AcqRel);
                Ok(())
            })
        };
        assert_eq!(invoke(&a, &"a".repeat(32)), Ok(()));
        assert_eq!(invoke(&b, &"b".repeat(32)), Ok(()));
        let replacement = make(&"3".repeat(32), 1);
        assert!(invoke(&replacement, &"c".repeat(32)).is_err());
        assert_eq!(spawns.load(std::sync::atomic::Ordering::Acquire), 2);
        assert_eq!(reservations.lock().unwrap().len(), 2);
    }
    #[test]
    fn increment2_reply_parser_refuses_wrong_context_extra_duplicate_and_null() {
        let nonce = "a".repeat(32);
        let id = "b".repeat(32);
        let good =
            json!({"schema_version":1,"nonce":nonce,"launch_id":id,"status":"ack","body":{}});
        let raw = serde_json::to_vec(&good).unwrap();
        assert!(decode_reply(&raw, &nonce).is_ok());
        assert!(decode_reply(&raw, &"c".repeat(32)).is_err());
        for (key, value) in [
            ("extra", json!(1)),
            ("body", Value::Null),
            ("launch_id", json!("x")),
        ] {
            let mut bad = good.clone();
            bad[key] = value;
            assert!(decode_reply(&serde_json::to_vec(&bad).unwrap(), &nonce).is_err());
        }
        assert!(decode_reply(b"{\"schema_version\":1,\"schema_version\":1}", &nonce).is_err());
    }
    #[test]
    fn increment2_creation_retains_handle_on_error_and_panic_before_ack() {
        let sink = Arc::new(Mutex::new(Vec::new()));
        assert_eq!(
            Creation::capture(17, sink.clone(), |h| {
                assert_eq!(*h, 17);
                Err(Code::Io)
            }),
            Err(Code::Io)
        );
        assert_eq!(*sink.lock().unwrap(), vec![17]);
        let result = std::panic::catch_unwind({
            let sink = sink.clone();
            move || Creation::capture(19, sink, |_| panic!("capture failed"))
        });
        assert!(result.is_err());
        assert_eq!(*sink.lock().unwrap(), vec![17, 19]);
        assert_eq!(Creation::capture(23, sink.clone(), |_| Ok(())), Ok(23));
        assert_eq!(*sink.lock().unwrap(), vec![17, 19]);
    }
}
