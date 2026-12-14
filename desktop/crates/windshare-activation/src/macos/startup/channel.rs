use super::FailureEndpoint;
use std::{
    fs, io,
    os::unix::net::UnixDatagram,
    path::{Path, PathBuf},
};

// Keep a diagnostic in one small datagram, even for an unbounded OS error.
const MAX_FAILURE_BYTES: usize = 1024;

/// The desktop listener itself may fail to bind. A separate, nonblocking
/// datagram lets the app report that failure before exiting, with no success
/// handshake or dependency on the lifetime of the terminal.
pub(in crate::macos) struct FailureInbox {
    socket: UnixDatagram,
    path: PathBuf,
}

impl FailureInbox {
    #[cfg(target_os = "macos")]
    pub(in crate::macos) fn open(launcher: FailureEndpoint) -> anyhow::Result<Self> {
        let directory = crate::macos::short_runtime_directory();
        crate::unix::scope::ensure_private_directory(&directory)?;
        Ok(Self::bind(&directory, launcher)?)
    }

    fn bind(directory: &Path, launcher: FailureEndpoint) -> io::Result<Self> {
        let path = launcher.path(directory);
        let socket = UnixDatagram::bind(&path)?;
        let inbox = Self { socket, path };
        inbox.socket.set_nonblocking(true)?;
        Ok(inbox)
    }

    pub(in crate::macos) fn receive(&self) -> Option<String> {
        let mut bytes = [0; MAX_FAILURE_BYTES];
        match self.socket.recv(&mut bytes) {
            Ok(len) => Some(String::from_utf8_lossy(&bytes[..len]).into_owned()),
            Err(error) if error.kind() == io::ErrorKind::WouldBlock => None,
            Err(error) => {
                tracing::warn!(
                    event = "activation.macos_read_startup_failure_failed",
                    session = std::process::id(),
                    %error
                );
                None
            }
        }
    }
}

impl Drop for FailureInbox {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.path);
    }
}

impl FailureEndpoint {
    fn path(self, directory: &Path) -> PathBuf {
        directory.join(format!("startup-{}", self.0.simple()))
    }

    #[cfg(target_os = "macos")]
    pub fn report(self, message: &str) {
        use crate::unix::scope::{current_euid, verify_private_dir};
        let directory = crate::macos::short_runtime_directory();
        // A closed terminal must never turn a headless failure back into a dialog.
        if let Err(error) = verify_private_dir(&directory, current_euid())
            .and_then(|()| Ok(self.send(&directory, message)?))
        {
            tracing::warn!(
                event = "activation.macos_startup_report_failed",
                session = std::process::id(),
                %error
            );
        }
    }

    fn send(self, directory: &Path, message: &str) -> io::Result<()> {
        let socket = UnixDatagram::unbound()?;
        socket.set_nonblocking(true)?;
        let end = message.floor_char_boundary(MAX_FAILURE_BYTES);
        socket.send_to(&message.as_bytes()[..end], self.path(directory))?;
        Ok(())
    }
}

#[cfg(test)]
#[path = "channel_tests.rs"]
mod tests;
