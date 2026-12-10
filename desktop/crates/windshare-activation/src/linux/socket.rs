use super::scope::current_euid;
use crate::{
    protocol::{MAX_MESSAGE_BYTES, decode, encode},
    transport::Channel,
};
use anyhow::{Context as _, ensure};
use serde::{Serialize, de::DeserializeOwned};
use std::{
    fs,
    io::{self, Read, Write},
    os::unix::{
        fs::PermissionsExt,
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

pub struct Listener {
    listener: UnixListener,
    path: PathBuf,
}

impl Listener {
    pub fn bind(path: &Path) -> anyhow::Result<Self> {
        remove_stale_socket(path)?;
        let listener =
            UnixListener::bind(path).with_context(|| format!("bind {}", path.display()))?;
        fs::set_permissions(path, fs::Permissions::from_mode(SOCKET_MODE))
            .with_context(|| format!("chmod {}", path.display()))?;
        listener
            .set_nonblocking(true)
            .with_context(|| format!("nonblocking {}", path.display()))?;
        Ok(Self {
            listener,
            path: path.to_path_buf(),
        })
    }

    pub fn accept_until(&self, deadline: Instant) -> anyhow::Result<Option<Connection>> {
        loop {
            match self.listener.accept() {
                Ok((stream, _)) => return Connection::from_accepted(stream).map(Some),
                Err(error) if error.kind() == io::ErrorKind::WouldBlock => {
                    if !poll_readable(self.listener.as_raw_fd(), deadline)? {
                        return Ok(None);
                    }
                }
                Err(error) if error.kind() == io::ErrorKind::Interrupted => {}
                Err(error) => {
                    return Err(error).with_context(|| format!("accept {}", self.path.display()));
                }
            }
        }
    }
}

impl Drop for Listener {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.path);
    }
}

pub struct Connection {
    stream: UnixStream,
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
        Ok(Self { stream, peer })
    }

    fn from_accepted(stream: UnixStream) -> anyhow::Result<Self> {
        stream.set_nonblocking(false)?;
        let peer = peer_credentials(&stream).context("read peer credentials")?;
        ensure!(
            peer.uid == current_euid(),
            "rejected activation client from uid {}",
            peer.uid
        );
        Ok(Self { stream, peer })
    }

    pub fn send<T: Serialize>(&self, value: &T, deadline: Instant) -> anyhow::Result<()> {
        let payload = encode(value).map_err(anyhow::Error::msg)?;
        let length = u32::try_from(payload.len())?;
        write_all_until(&self.stream, &length.to_le_bytes(), deadline)?;
        write_all_until(&self.stream, &payload, deadline)?;
        Ok(())
    }

    pub fn receive<T: DeserializeOwned>(&self, deadline: Instant) -> anyhow::Result<T> {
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

impl Channel for Connection {
    fn send<T: Serialize>(&self, value: &T, deadline: Instant) -> anyhow::Result<()> {
        Self::send(self, value, deadline)
    }

    fn receive<T: DeserializeOwned>(&self, deadline: Instant) -> anyhow::Result<T> {
        Self::receive(self, deadline)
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

fn remove_stale_socket(path: &Path) -> anyhow::Result<()> {
    match fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(()),
        Err(error) => Err(error).with_context(|| format!("remove stale {}", path.display())),
    }
}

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

fn poll_readable(fd: i32, deadline: Instant) -> io::Result<bool> {
    let mut pollfd = libc::pollfd {
        fd,
        events: libc::POLLIN,
        revents: 0,
    };
    loop {
        // Recompute remaining time on every iteration so `EINTR` from runtime
        // signals never resets the deadline.
        let Some(remaining) = deadline.checked_duration_since(Instant::now()) else {
            return Ok(false);
        };
        let timeout_ms = i32::try_from(remaining.as_millis().max(1)).unwrap_or(i32::MAX);
        // SAFETY: `pollfd` is a valid single-element array for the duration of the syscall.
        let rc = unsafe { libc::poll(&raw mut pollfd, 1, timeout_ms) };
        if rc > 0 {
            return Ok(true);
        }
        if rc == 0 {
            return Ok(false);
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
