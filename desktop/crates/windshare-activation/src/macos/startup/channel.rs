use super::{FailureEndpoint, MAX_FAILURE_BYTES, StartupFailure};
use std::{
    fs, io,
    os::unix::net::UnixDatagram,
    path::{Path, PathBuf},
};

/// The desktop listener itself may fail to bind. A separate, nonblocking
/// datagram lets the app report that failure before exiting, with no success
/// handshake or dependency on the lifetime of the terminal.
pub struct FailureInbox {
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

    // Read after observing exit. A failure can arrive between two polls,
    // even before Launch Services has returned a PID.
    #[cfg(target_os = "macos")]
    pub(in crate::macos) fn check(failures: Option<&Self>) -> anyhow::Result<()> {
        if let Some(failure) = failures.and_then(Self::receive) {
            tracing::warn!(
                event = "activation.macos_startup_failure_received",
                session = std::process::id(),
                ?failure
            );
            return Err(failure.into());
        }
        Ok(())
    }

    fn receive(&self) -> Option<StartupFailure> {
        let mut bytes = [0; MAX_FAILURE_BYTES];
        match self.socket.recv(&mut bytes) {
            Ok(len) => StartupFailure::from_datagram(&bytes[..len]),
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
    pub fn report(self, failure: &StartupFailure) {
        use crate::unix::scope::{current_euid, verify_private_dir};
        let directory = crate::macos::short_runtime_directory();
        // The launcher may already have timed out and shown its own notice.
        if let Err(error) = verify_private_dir(&directory, current_euid())
            .and_then(|()| Ok(self.send(&directory, failure)?))
        {
            tracing::warn!(
                event = "activation.macos_startup_report_failed",
                session = std::process::id(),
                %error
            );
        }
    }

    fn send(self, directory: &Path, failure: &StartupFailure) -> io::Result<()> {
        let socket = UnixDatagram::unbound()?;
        socket.set_nonblocking(true)?;
        socket.send_to(&failure.datagram(), self.path(directory))?;
        Ok(())
    }
}

#[cfg(test)]
#[path = "channel_tests.rs"]
mod tests;
