use super::{decode_reply, OperationId, Reply, Request, MAX_FRAME_BYTES};
use crate::error::Code;
use std::{
    io::{ErrorKind, Read, Write},
    mem::MaybeUninit,
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::{ffi::OsStrExt, net::UnixStream},
    },
    path::Path,
    time::{Duration, Instant},
};

const IO_DEADLINE: Duration = Duration::from_secs(3);

/// One bounded request/response connection to the private manager socket.
/// Connect, write and read share one absolute deadline so slow progress cannot
/// turn the documented three-second exchange into an unbounded one.
#[derive(Clone, Debug)]
pub struct ManagerClient {
    socket: std::path::PathBuf,
    timeout: Duration,
}

impl ManagerClient {
    pub fn new(socket: std::path::PathBuf) -> Self {
        Self {
            socket,
            timeout: IO_DEADLINE,
        }
    }

    #[cfg(test)]
    pub(crate) fn with_timeout(socket: std::path::PathBuf, timeout: Duration) -> Self {
        Self { socket, timeout }
    }

    pub fn call(&self, request: &Request) -> Result<Reply, Code> {
        let encoded = request.to_bytes()?;
        if encoded.len() > MAX_FRAME_BYTES {
            return Err(Code::TooLarge);
        }
        let deadline = Instant::now() + self.timeout;
        self.exchange(request, encoded, deadline)
    }

    /// Only observation may inherit an earlier aggregate deadline. Mutation
    /// callers retain `call` and its independent acknowledgement budget.
    pub fn status_until(&self, id: OperationId, deadline: Instant) -> Result<Reply, Code> {
        let deadline = deadline.min(Instant::now() + self.timeout);
        remaining(deadline)?;
        let request = Request::status(id);
        let encoded = request.to_bytes()?;
        remaining(deadline)?;
        self.exchange(&request, encoded, deadline)
    }

    fn exchange(
        &self,
        request: &Request,
        encoded: Vec<u8>,
        deadline: Instant,
    ) -> Result<Reply, Code> {
        remaining(deadline)?;
        let mut stream = connect_until(&self.socket, deadline)?;
        let mut frame = (encoded.len() as u32).to_be_bytes().to_vec();
        frame.extend_from_slice(&encoded);
        write_all_until(&mut stream, &frame, deadline)?;
        let mut header = [0u8; 4];
        read_exact_until(&mut stream, &mut header, deadline)?;
        let length = u32::from_be_bytes(header) as usize;
        if length == 0 || length > MAX_FRAME_BYTES {
            return Err(Code::Protocol);
        }
        let mut body = vec![0u8; length];
        read_exact_until(&mut stream, &mut body, deadline)?;
        remaining(deadline)?;
        let decoded = decode_reply(&body);
        remaining(deadline)?;
        let reply = decoded?;
        if reply.v != request.v || reply.id != request.id {
            return Err(Code::Protocol);
        }
        remaining(deadline)?;
        Ok(reply)
    }
}

fn remaining(deadline: Instant) -> Result<Duration, Code> {
    let left = deadline.saturating_duration_since(Instant::now());
    if left.is_zero() {
        return Err(Code::Timeout);
    }
    Ok(left)
}

pub(super) fn wait_fd(fd: i32, events: i16, deadline: Instant) -> Result<(), Code> {
    loop {
        let left = remaining(deadline)?;
        let millis = left.as_millis().min(i32::MAX as u128) as i32;
        let mut descriptor = libc::pollfd {
            fd,
            events,
            revents: 0,
        };
        let result = unsafe { libc::poll(&mut descriptor, 1, millis) };
        if result > 0 {
            if descriptor.revents & events != 0 {
                return Ok(());
            }
            if descriptor.revents & (libc::POLLERR | libc::POLLHUP | libc::POLLNVAL) != 0 {
                return Err(Code::ConnectFailed);
            }
            continue;
        }
        if result == 0 {
            return Err(Code::Timeout);
        }
        if std::io::Error::last_os_error().kind() != ErrorKind::Interrupted {
            return Err(Code::Io);
        }
    }
}

pub(super) fn connect_until(path: &Path, deadline: Instant) -> Result<UnixStream, Code> {
    remaining(deadline)?;
    let raw = path.as_os_str().as_bytes();
    if raw.contains(&0) {
        return Err(Code::Io);
    }
    let fd = unsafe { libc::socket(libc::AF_UNIX, libc::SOCK_STREAM, 0) };
    if fd < 0 {
        return Err(Code::Io);
    }
    let stream = unsafe { UnixStream::from_raw_fd(fd) };
    stream.set_nonblocking(true).map_err(|_| Code::Io)?;
    let mut address: libc::sockaddr_un = unsafe { MaybeUninit::zeroed().assume_init() };
    address.sun_family = libc::AF_UNIX as libc::sa_family_t;
    if raw.len() >= address.sun_path.len() {
        return Err(Code::Io);
    }
    for (slot, byte) in address.sun_path.iter_mut().zip(raw.iter()) {
        *slot = *byte as libc::c_char;
    }
    let length = (std::mem::size_of::<libc::sa_family_t>() + raw.len() + 1) as libc::socklen_t;
    remaining(deadline)?;
    let result = unsafe {
        libc::connect(
            fd,
            &address as *const libc::sockaddr_un as *const libc::sockaddr,
            length,
        )
    };
    if result != 0 {
        let error = std::io::Error::last_os_error();
        if error.kind() == ErrorKind::WouldBlock
            || error.raw_os_error() == Some(libc::EINPROGRESS)
            || error.raw_os_error() == Some(libc::EALREADY)
        {
            wait_fd(fd, libc::POLLOUT, deadline)?;
            let mut value: libc::c_int = 0;
            let mut size = std::mem::size_of::<libc::c_int>() as libc::socklen_t;
            let checked = unsafe {
                libc::getsockopt(
                    fd,
                    libc::SOL_SOCKET,
                    libc::SO_ERROR,
                    &mut value as *mut libc::c_int as *mut libc::c_void,
                    &mut size,
                )
            };
            if checked != 0 || value != 0 {
                return Err(connect_error(std::io::Error::from_raw_os_error(value)));
            }
        } else {
            return Err(connect_error(error));
        }
    }
    remaining(deadline)?;
    Ok(stream)
}

pub(super) fn write_all_until(
    stream: &mut UnixStream,
    mut data: &[u8],
    deadline: Instant,
) -> Result<(), Code> {
    while !data.is_empty() {
        remaining(deadline)?;
        match stream.write(data) {
            Ok(0) => return Err(Code::ConnectFailed),
            Ok(written) => data = &data[written..],
            Err(error) if error.kind() == ErrorKind::WouldBlock => {
                wait_fd(stream.as_raw_fd(), libc::POLLOUT, deadline)?;
            }
            Err(error) if error.kind() == ErrorKind::Interrupted => {}
            Err(error) => return Err(io_error(error)),
        }
    }
    remaining(deadline)?;
    Ok(())
}

pub(super) fn read_exact_until(
    stream: &mut UnixStream,
    data: &mut [u8],
    deadline: Instant,
) -> Result<(), Code> {
    let mut filled = 0;
    while filled < data.len() {
        remaining(deadline)?;
        match stream.read(&mut data[filled..]) {
            Ok(0) => return Err(Code::ConnectFailed),
            Ok(read) => filled += read,
            Err(error) if error.kind() == ErrorKind::WouldBlock => {
                wait_fd(stream.as_raw_fd(), libc::POLLIN, deadline)?;
            }
            Err(error) if error.kind() == ErrorKind::Interrupted => {}
            Err(error) => return Err(io_error(error)),
        }
    }
    remaining(deadline)?;
    Ok(())
}

fn connect_error(error: std::io::Error) -> Code {
    match error.kind() {
        ErrorKind::NotFound | ErrorKind::ConnectionRefused | ErrorKind::ConnectionReset => {
            Code::ConnectFailed
        }
        ErrorKind::TimedOut | ErrorKind::WouldBlock => Code::Timeout,
        _ => Code::Io,
    }
}

fn io_error(error: std::io::Error) -> Code {
    match error.kind() {
        ErrorKind::TimedOut | ErrorKind::WouldBlock => Code::Timeout,
        ErrorKind::ConnectionRefused
        | ErrorKind::ConnectionReset
        | ErrorKind::BrokenPipe
        | ErrorKind::UnexpectedEof => Code::ConnectFailed,
        _ => Code::Io,
    }
}
