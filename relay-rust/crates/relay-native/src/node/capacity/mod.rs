//! Startup sizing for self-hosted relays. It never runs on the admission path.
#[cfg(any(target_os = "linux", test))]
mod linux;
#[cfg(test)]
#[path = "capacity_tests.rs"]
mod tests;

use std::sync::LazyLock;

// Idle registrations are cheap, but a receiver can activate each route. Leave
// room for queued frames, socket buffers, the reverse proxy and the host itself.
const BYTES_PER_PUBLIC_CONNECTION: u64 = 2 * 1024 * 1024;
const BASE_PUBLIC_CONNECTIONS: usize = 64;
const MAX_PUBLIC_CONNECTIONS: usize = 4_096;
// The remainder covers the distinct receiver/control pools, handover sockets,
// HTTP upgrades and the relay's own files.
const DESCRIPTORS_PER_PUBLIC_CONNECTION: u64 = 2;
const SENDERS_PER_RECEIVER: usize = 2;
const SENDERS_PER_CONTROL: usize = 16;
// Retain headroom for disconnected shares while their senders recover.
const RESIDENTS_PER_SENDER: usize = 2;

#[derive(Clone, Copy, Debug, Default)]
struct Resources {
    memory_bytes: Option<u64>,
    open_files: Option<u64>,
}

static HOST: LazyLock<Resources> = LazyLock::new(Resources::detect);

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct CapacityDefaults {
    pub(super) public_connections: usize,
}

impl Default for CapacityDefaults {
    fn default() -> Self {
        Self {
            public_connections: BASE_PUBLIC_CONNECTIONS,
        }
    }
}

impl CapacityDefaults {
    pub(super) fn host() -> Self {
        // File reloads and console edits must agree with the pools bound at startup.
        static PROFILE: LazyLock<CapacityDefaults> = LazyLock::new(|| {
            let resources = *HOST;
            let profile = CapacityDefaults::from_resources(resources);
            tracing::info!(
                event = "relay_capacity_defaults",
                memory_bytes = resources.memory_bytes,
                open_files = resources.open_files,
                public_connections = profile.public_connections,
            );
            profile
        });
        *PROFILE
    }

    pub(crate) fn pairing_per_role(reserved_sockets: usize) -> usize {
        Self::host().pairing_slots(HOST.open_files, reserved_sockets)
    }

    fn pairing_slots(self, open_files: Option<u64>, reserved_sockets: usize) -> usize {
        // Never shrink the sender, receiver, handover or HTTP pools to
        // make room for pairing. Leave descriptors for SQLite, STUN and logs.
        const HOST_FILES: usize = 32;
        const ROLES: usize = 2;
        let available = open_files
            .and_then(|n| usize::try_from(n).ok())
            .unwrap_or(usize::MAX)
            .saturating_sub(reserved_sockets)
            .saturating_sub(HOST_FILES);
        self.public_connections.min(available) / ROLES
    }

    fn from_resources(resources: Resources) -> Self {
        let memory_slots = resources.memory_bytes.unwrap_or_default() / BYTES_PER_PUBLIC_CONNECTION;
        let socket_slots =
            resources.open_files.unwrap_or(u64::MAX) / DESCRIPTORS_PER_PUBLIC_CONNECTION;
        let budget = memory_slots.min(socket_slots);
        let mut public_connections = BASE_PUBLIC_CONNECTIONS;
        while public_connections < MAX_PUBLIC_CONNECTIONS
            && (public_connections * 2) as u64 <= budget
        {
            public_connections *= 2;
        }
        Self { public_connections }
    }

    pub(super) fn pools(self) -> crate::ConnectionLimits {
        let senders = self.public_connections;
        let base = crate::ConnectionLimits::default();
        crate::ConnectionLimits {
            senders: base.senders.max(senders),
            receivers: base.receivers.max(senders / SENDERS_PER_RECEIVER),
            controls: base.controls.max(senders / SENDERS_PER_CONTROL),
            ..base
        }
    }

    pub(super) const fn resident_shares(self) -> usize {
        self.public_connections * RESIDENTS_PER_SENDER
    }
}

impl Resources {
    #[cfg(target_os = "linux")]
    fn detect() -> Self {
        linux::read(|path| std::fs::read_to_string(path).ok())
    }

    #[cfg(windows)]
    fn detect() -> Self {
        use windows_sys::Win32::System::SystemInformation::{GlobalMemoryStatusEx, MEMORYSTATUSEX};
        let mut status = MEMORYSTATUSEX {
            dwLength: u32::try_from(size_of::<MEMORYSTATUSEX>()).expect("Windows structure size"),
            ..MEMORYSTATUSEX::default()
        };
        // SAFETY: status is initialized with the ABI size and writable for the call.
        let success = unsafe { GlobalMemoryStatusEx(&raw mut status) } != 0;
        Self {
            memory_bytes: success.then_some(status.ullTotalPhys),
            open_files: None,
        }
    }

    #[cfg(not(any(target_os = "linux", windows)))]
    fn detect() -> Self {
        Self::default()
    }
}
