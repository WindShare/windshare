use super::scope::current_euid;
use crate::{
    protocol::{EncodedMessage, MAX_MESSAGE_BYTES, decode},
    transport::{AcceptOutcome, Channel},
};
use anyhow::{Context as _, ensure};
use serde::de::DeserializeOwned;
use std::{
    fs,
    io::{self, Read, Write},
    os::unix::{
        fs::{FileTypeExt, MetadataExt, PermissionsExt},
        io::AsRawFd,
        net::{UnixListener, UnixStream},
    },
    path::{Path, PathBuf},
    time::{Duration, Instant},
};

const SOCKET_MODE: u32 = 0o600;
const MIN_IO_TIMEOUT: Duration = Duration::from_millis(1);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct PeerCredentials {
    pub pid: u32,
    pub uid: u32,
}

#[derive(Debug, PartialEq, Eq)]
struct SocketIdentity {
    device: u64,
    inode: u64,
}

impl SocketIdentity {
    fn read(path: &Path) -> io::Result<Self> {
        // On Linux the listening descriptor and the filesystem entry have different inodes.
        let metadata = fs::symlink_metadata(path)?;
        if !metadata.file_type().is_socket() {
            return Err(io::Error::new(
                io::ErrorKind::AlreadyExists,
                "activation path is not a Unix socket",
            ));
        }
        Ok(Self {
            device: metadata.dev(),
            inode: metadata.ino(),
        })
    }
}

pub struct Listener {
    socket: UnixListener,
    path: PathBuf,
    identity: SocketIdentity,
}

impl Listener {
    // Only the elected owner can infer that a previous socket is stale. Dispatch
    // endpoints use fresh names and must leave any existing entry untouched.
    pub fn bind_owner(path: &Path) -> anyhow::Result<Self> {
        match SocketIdentity::read(path).and_then(|_| fs::remove_file(path)) {
            Ok(()) => tracing::debug!(
                event = "activation.stale_socket_removed",
                endpoint = %path.display(),
            ),
            Err(error) if error.kind() == io::ErrorKind::NotFound => {}
            Err(error) => {
                return Err(error)
                    .with_context(|| format!("clear stale socket {}", path.display()));
            }
        }
        Self::bind(path)
    }

    pub fn bind(path: &Path) -> anyhow::Result<Self> {
        let bound = Self {
            socket: UnixListener::bind(path).with_context(|| format!("bind {}", path.display()))?,
            path: path.to_path_buf(),
            identity: SocketIdentity::read(path)
                .with_context(|| format!("inspect {}", path.display()))?,
        };
        fs::set_permissions(path, fs::Permissions::from_mode(SOCKET_MODE))
            .with_context(|| format!("chmod {}", path.display()))?;
        bound
            .socket
            .set_nonblocking(true)
            .with_context(|| format!("nonblocking {}", path.display()))?;
        Ok(bound)
    }

    pub fn accept_outcome(&self, deadline: Instant) -> AcceptOutcome<Connection> {
        loop {
            match self.socket.accept() {
                Ok((stream, _)) => {
                    return match Connection::from_accepted(stream) {
                        Ok(connection) => AcceptOutcome::Accepted(connection),
                        // Peer setup and UID verification failures belong to the
                        // accepted client socket; the listening socket stays healthy.
                        Err(error) => AcceptOutcome::Retryable(error),
                    };
                }
                Err(error) if error.kind() == io::ErrorKind::WouldBlock => {
                    match poll_readable(self.socket.as_raw_fd(), deadline) {
                        Ok(PollOutcome::Ready) => {}
                        Ok(PollOutcome::TimedOut) => return AcceptOutcome::TimedOut,
                        Ok(PollOutcome::Fatal(reason)) => {
                            return AcceptOutcome::Fatal(anyhow::anyhow!(
                                "poll {}: {reason}",
                                self.path.display()
                            ));
                        }
                        Ok(PollOutcome::Error(reason)) => {
                            return AcceptOutcome::Retryable(anyhow::anyhow!(
                                "poll {}: {reason}",
                                self.path.display()
                            ));
                        }
                        Err(error) => return self.classify_poll_error(error),
                    }
                }
                Err(error) if error.kind() == io::ErrorKind::Interrupted => {}
                Err(error) => return self.classify_accept_error(error),
            }
        }
    }

    #[cfg(any(target_os = "linux", test))]
    pub fn accept_until(&self, deadline: Instant) -> anyhow::Result<Option<Connection>> {
        match self.accept_outcome(deadline) {
            AcceptOutcome::Accepted(connection) => Ok(Some(connection)),
            AcceptOutcome::TimedOut => Ok(None),
            AcceptOutcome::Retryable(error) | AcceptOutcome::Fatal(error) => Err(error),
        }
    }

    fn classify_accept_error(&self, error: io::Error) -> AcceptOutcome<Connection> {
        let fatal = error.raw_os_error().is_some_and(is_fatal_accept_errno);
        let error = anyhow::Error::new(error).context(format!("accept {}", self.path.display()));
        if fatal {
            AcceptOutcome::Fatal(error)
        } else {
            AcceptOutcome::Retryable(error)
        }
    }

    fn classify_poll_error(&self, error: io::Error) -> AcceptOutcome<Connection> {
        let fatal = error.raw_os_error().is_some_and(is_fatal_poll_errno);
        let error = anyhow::Error::new(error).context(format!("poll {}", self.path.display()));
        if fatal {
            AcceptOutcome::Fatal(error)
        } else {
            AcceptOutcome::Retryable(error)
        }
    }

    #[cfg(all(target_os = "linux", test))]
    pub fn raw_fd(&self) -> i32 {
        self.socket.as_raw_fd()
    }

    #[cfg(all(target_os = "linux", test))]
    pub fn replace_descriptor_for_test(&mut self, listener: UnixListener) {
        self.socket = listener;
    }

    fn unlink_owned_socket(&self) -> io::Result<()> {
        let current = SocketIdentity::read(&self.path)?;
        if current != self.identity {
            tracing::warn!(
                event = "activation.socket_replaced",
                endpoint = %self.path.display(),
                expected = ?self.identity,
                ?current,
            );
            return Ok(());
        }
        fs::remove_file(&self.path)
    }
}

impl Drop for Listener {
    fn drop(&mut self) {
        if let Err(error) = self.unlink_owned_socket()
            && error.kind() != io::ErrorKind::NotFound
        {
            tracing::warn!(
                event = "activation.socket_cleanup_failed",
                endpoint = %self.path.display(),
                expected = ?self.identity,
                %error,
            );
        }
    }
}

pub struct Connection {
    stream: UnixStream,
    #[cfg(any(target_os = "linux", test))]
    pub peer: PeerCredentials,
}

impl Connection {
    pub fn connect(path: &Path) -> io::Result<Self> {
        let stream = UnixStream::connect(path)?;
        let peer = peer_credentials(&stream)?;
        let expected_uid = current_euid();
        if peer.uid != expected_uid {
            return Err(io::Error::new(
                io::ErrorKind::PermissionDenied,
                "activation socket belongs to another user",
            ));
        }
        tracing::debug!(
            event = "activation.unix_connected",
            peer_pid = peer.pid,
            peer_uid = peer.uid
        );
        Ok(Self {
            stream,
            #[cfg(any(target_os = "linux", test))]
            peer,
        })
    }

    fn from_accepted(stream: UnixStream) -> anyhow::Result<Self> {
        stream.set_nonblocking(false)?;
        let peer = peer_credentials(&stream).context("read peer credentials")?;
        ensure!(
            peer.uid == current_euid(),
            "rejected activation client from uid {}",
            peer.uid
        );
        tracing::debug!(
            event = "activation.unix_accepted",
            peer_pid = peer.pid,
            peer_uid = peer.uid
        );
        Ok(Self {
            stream,
            #[cfg(any(target_os = "linux", test))]
            peer,
        })
    }
}

impl Channel for Connection {
    fn send_encoded(&self, message: EncodedMessage, deadline: Instant) -> anyhow::Result<()> {
        let length = u32::try_from(message.len())?;
        write_all_until(&self.stream, &length.to_le_bytes(), deadline)?;
        write_all_until(&self.stream, &message, deadline)?;
        Ok(())
    }

    fn receive<T: DeserializeOwned>(&self, deadline: Instant) -> anyhow::Result<T> {
        let mut header = [0_u8; 4];
        read_exact_until(&self.stream, &mut header, deadline)?;
        let length = u32::from_le_bytes(header) as usize;
        ensure!(
            length <= MAX_MESSAGE_BYTES,
            "Activation message exceeds the local transport limit"
        );
        let mut payload = vec![0_u8; length];
        read_exact_until(&self.stream, &mut payload, deadline)?;
        decode(&payload).map_err(anyhow::Error::msg)
    }
}

fn read_exact_until(stream: &UnixStream, mut buf: &mut [u8], deadline: Instant) -> io::Result<()> {
    let mut reader = stream;
    while !buf.is_empty() {
        set_read_deadline(stream, deadline)?;
        match reader.read(buf) {
            Ok(0) => {
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "activation socket closed",
                ));
            }
            Ok(read) => buf = &mut buf[read..],
            Err(error) if error.kind() == io::ErrorKind::Interrupted => {}
            Err(error) => return Err(error),
        }
    }
    Ok(())
}

fn write_all_until(stream: &UnixStream, mut buf: &[u8], deadline: Instant) -> io::Result<()> {
    let mut writer = stream;
    while !buf.is_empty() {
        set_write_deadline(stream, deadline)?;
        match writer.write(buf) {
            Ok(0) => {
                return Err(io::Error::new(
                    io::ErrorKind::WriteZero,
                    "activation socket closed",
                ));
            }
            Ok(written) => buf = &buf[written..],
            Err(error) if error.kind() == io::ErrorKind::Interrupted => {}
            Err(error) => return Err(error),
        }
    }
    Ok(())
}

#[cfg(target_os = "linux")]
fn peer_credentials(stream: &UnixStream) -> io::Result<PeerCredentials> {
    let mut cred = libc::ucred {
        pid: 0,
        uid: 0,
        gid: 0,
    };
    let mut len = libc::socklen_t::try_from(std::mem::size_of::<libc::ucred>())
        .expect("ucred size fits socklen_t");
    // SAFETY: `cred` and `len` are valid writable buffers matching `SO_PEERCRED`.
    let rc = unsafe {
        libc::getsockopt(
            stream.as_raw_fd(),
            libc::SOL_SOCKET,
            libc::SO_PEERCRED,
            (&raw mut cred).cast::<libc::c_void>(),
            &raw mut len,
        )
    };
    if rc != 0 {
        return Err(io::Error::last_os_error());
    }
    let pid = u32::try_from(cred.pid).map_err(|_| {
        io::Error::new(
            io::ErrorKind::InvalidData,
            "peer credentials reported a negative pid",
        )
    })?;
    Ok(PeerCredentials { pid, uid: cred.uid })
}

#[cfg(target_os = "macos")]
fn peer_credentials(stream: &UnixStream) -> io::Result<PeerCredentials> {
    let mut uid: libc::uid_t = 0;
    let mut gid: libc::gid_t = 0;
    // SAFETY: `uid` and `gid` are valid writable out-parameters for `getpeereid`.
    let rc = unsafe { libc::getpeereid(stream.as_raw_fd(), &raw mut uid, &raw mut gid) };
    if rc != 0 {
        return Err(io::Error::last_os_error());
    }
    let mut pid: libc::pid_t = 0;
    let mut len = libc::socklen_t::try_from(std::mem::size_of::<libc::pid_t>())
        .expect("pid_t size fits socklen_t");
    // SAFETY: `pid` and `len` are valid writable buffers matching `LOCAL_PEERPID`.
    let pid_rc = unsafe {
        libc::getsockopt(
            stream.as_raw_fd(),
            libc::SOL_LOCAL,
            libc::LOCAL_PEERPID,
            (&raw mut pid).cast::<libc::c_void>(),
            &raw mut len,
        )
    };
    if pid_rc != 0 {
        return Err(io::Error::last_os_error());
    }
    let pid = u32::try_from(pid).map_err(|_| {
        io::Error::new(
            io::ErrorKind::InvalidData,
            "peer credentials reported a negative pid",
        )
    })?;
    Ok(PeerCredentials { pid, uid })
}

// Only unrecoverable structural errors on the listening descriptor are fatal.
// Resource exhaustion (EMFILE/ENFILE/ENOMEM/ENOBUFS), peer aborts (ECONNABORTED),
// policy denials (EPERM/EACCES), and unknown errors remain retryable so the
// single-instance listener can recover once conditions clear.
pub const fn is_fatal_accept_errno(errno: i32) -> bool {
    matches!(
        errno,
        libc::EBADF | libc::EINVAL | libc::ENOTSOCK | libc::EOPNOTSUPP
    )
}

// On `poll(2)`, `EBADF` means the descriptor is permanently invalid, whereas
// `ENOMEM` and `EINVAL` (e.g. `nfds > RLIMIT_NOFILE`) reflect transient limits.
pub const fn is_fatal_poll_errno(errno: i32) -> bool {
    errno == libc::EBADF
}

enum PollOutcome {
    Ready,
    TimedOut,
    // `POLLNVAL` or `POLLHUP` on a listening Unix socket means the descriptor
    // is invalid, closed, or shut down and can never accept connections again.
    Fatal(&'static str),
    // `POLLERR` without `POLLIN` is surfaced instead of looping back into
    // `accept()` (which would busy-spin if `accept()` keeps returning EAGAIN).
    Error(&'static str),
}

fn poll_readable(fd: i32, deadline: Instant) -> io::Result<PollOutcome> {
    let mut pollfd = libc::pollfd {
        fd,
        events: libc::POLLIN,
        revents: 0,
    };
    loop {
        // Recompute remaining time on every iteration so `EINTR` from runtime
        // signals never resets the deadline.
        let Some(remaining) = deadline.checked_duration_since(Instant::now()) else {
            return Ok(PollOutcome::TimedOut);
        };
        let timeout_ms = i32::try_from(remaining.as_millis().max(1)).unwrap_or(i32::MAX);
        // SAFETY: `pollfd` is a valid single-element array for the duration of the syscall.
        let rc = unsafe { libc::poll(&raw mut pollfd, 1, timeout_ms) };
        if rc > 0 {
            if pollfd.revents & libc::POLLNVAL != 0 {
                return Ok(PollOutcome::Fatal("invalid listener descriptor (POLLNVAL)"));
            }
            if pollfd.revents & libc::POLLHUP != 0 {
                return Ok(PollOutcome::Fatal("listener socket hung up (POLLHUP)"));
            }
            if pollfd.revents & libc::POLLERR != 0 && pollfd.revents & libc::POLLIN == 0 {
                return Ok(PollOutcome::Error("listener socket error (POLLERR)"));
            }
            return Ok(PollOutcome::Ready);
        }
        if rc == 0 {
            return Ok(PollOutcome::TimedOut);
        }
        let error = io::Error::last_os_error();
        if error.kind() != io::ErrorKind::Interrupted {
            return Err(error);
        }
    }
}

fn remaining_timeout(deadline: Instant) -> io::Result<Duration> {
    let remaining = deadline
        .checked_duration_since(Instant::now())
        .ok_or_else(|| io::Error::new(io::ErrorKind::TimedOut, "activation I/O timed out"))?;
    Ok(remaining.max(MIN_IO_TIMEOUT))
}

fn set_read_deadline(stream: &UnixStream, deadline: Instant) -> io::Result<()> {
    stream.set_read_timeout(Some(remaining_timeout(deadline)?))
}

fn set_write_deadline(stream: &UnixStream, deadline: Instant) -> io::Result<()> {
    stream.set_write_timeout(Some(remaining_timeout(deadline)?))
}

#[cfg(test)]
#[path = "socket_tests.rs"]
mod tests;
