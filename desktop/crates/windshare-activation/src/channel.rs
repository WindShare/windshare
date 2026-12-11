use std::fmt;

const DEVELOPMENT: &str = "development";
const RELEASE: &str = "release";
const INVALID_CHANNEL_MESSAGE: &str =
    "WINDSHARE_INSTALL_CHANNEL must be \"development\" or \"release\" when set";

/// Installation channel compiled into the desktop binaries, IPC scope, and shell extensions.
///
/// Mirrors the `development | release` contract enforced by `desktop/install/identity.mjs`,
/// `desktop/install/lifetime.ps1`, and `desktop/install/linux/entries.mjs` so direct Cargo
/// builds cannot diverge from packaged Windows or Linux installs.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum InstallChannel {
    Development,
    Release,
}

impl InstallChannel {
    // Evaluate unconditionally at compile time so an empty or unknown
    // WINDSHARE_INSTALL_CHANNEL fails every build target rather than baking
    // inconsistent paths, IPC scopes, desktop app IDs, or COM CLSIDs into binaries.
    const CURRENT: Self = match Self::from_env(option_env!("WINDSHARE_INSTALL_CHANNEL")) {
        Ok(channel) => channel,
        Err(message) => panic!("{}", message),
    };

    pub const fn current() -> Self {
        Self::CURRENT
    }

    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Development => DEVELOPMENT,
            Self::Release => RELEASE,
        }
    }

    /// XDG / Wayland application ID matching the installed `.desktop` basename.
    pub const fn desktop_app_id(self) -> &'static str {
        match self {
            Self::Development => "top.ourworld.WindShare.Development",
            Self::Release => "top.ourworld.WindShare",
        }
    }

    const fn from_env(raw: Option<&str>) -> Result<Self, &'static str> {
        match raw {
            None => Ok(Self::Development),
            Some(value) => Self::parse(value),
        }
    }

    const fn parse(raw: &str) -> Result<Self, &'static str> {
        match raw.as_bytes() {
            b"development" => Ok(Self::Development),
            b"release" => Ok(Self::Release),
            _ => Err(INVALID_CHANNEL_MESSAGE),
        }
    }
}

impl fmt::Display for InstallChannel {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str(self.as_str())
    }
}

#[cfg(test)]
#[path = "channel_tests.rs"]
mod tests;
