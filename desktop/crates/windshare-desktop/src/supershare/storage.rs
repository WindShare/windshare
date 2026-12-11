use super::{
    payments::Payment,
    state::{Activation, Entitlement, Plan},
};
use std::{
    fs,
    io::{self, Write},
    path::{Path, PathBuf},
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use windshare_activation::InstallChannel;

const FORMAT_VERSION: &str = "v2";
const KEY_SOURCE: &str = "source";
const SOURCE_PURCHASED: &str = "purchased";
const SOURCE_REDEEMED: &str = "redeemed";
const APP_DIRECTORY: &str = "windshare";
const DESKTOP_DIRECTORY: &str = "desktop";
const STATE_FILE: &str = "supershare";
const KEY_PLAN: &str = "plan";
const KEY_PAYMENT: &str = "payment";
const KEY_EXPIRES: &str = "expires";
const EXPIRES_NEVER: &str = "never";
const UNAVAILABLE_REASON: &str = "local_data_dir_unavailable";

#[derive(Debug, PartialEq, Eq)]
pub enum Storage {
    // Preview sessions intentionally skip disk persistence while SuperShare holds state in memory.
    Ephemeral,
    File(PathBuf),
    Unavailable,
}

impl Storage {
    pub const fn ephemeral() -> Self {
        Self::Ephemeral
    }

    pub fn local_install() -> Self {
        // Keep SuperShare activation scoped to the local install channel (separate from
        // roaming sharing settings) so development and release installs stay isolated and
        // uninstallation cleanly resets SuperShare without deleting user relay configs.
        Self::from_local_dir(dirs::data_local_dir(), InstallChannel::current())
    }

    fn from_local_dir(directory: Option<PathBuf>, channel: InstallChannel) -> Self {
        let Some(directory) = directory else {
            tracing::warn!(
                event = "supershare.storage_unavailable",
                session = std::process::id(),
                channel = channel.as_str(),
                reason = UNAVAILABLE_REASON,
            );
            return Self::Unavailable;
        };
        Self::File(
            directory
                .join(APP_DIRECTORY)
                .join(DESKTOP_DIRECTORY)
                .join(channel.as_str())
                .join(STATE_FILE),
        )
    }

    #[cfg(test)]
    pub const fn at(path: PathBuf) -> Self {
        Self::File(path)
    }

    pub fn load(&self, now: SystemTime) -> Option<Activation> {
        let (path, raw) = self.read_raw()?;
        let Some(activation) = parse_activation(&raw) else {
            tracing::warn!(
                event = "supershare.storage_corrupt",
                session = std::process::id(),
                ?path,
            );
            return None;
        };
        if !activation.is_active(now) {
            tracing::info!(
                event = "supershare.storage_expired_cleared",
                session = std::process::id(),
                plan = activation.plan().code(),
                ?path,
            );
            self.clear();
            return None;
        }
        tracing::info!(
            event = "supershare.storage_loaded",
            session = std::process::id(),
            plan = activation.plan().code(),
            ?path,
        );
        Some(activation)
    }

    fn read_raw(&self) -> Option<(&Path, String)> {
        let path = match self {
            Self::Ephemeral => return None,
            Self::Unavailable => {
                tracing::warn!(
                    event = "supershare.storage_load_failed",
                    session = std::process::id(),
                    reason = UNAVAILABLE_REASON,
                );
                return None;
            }
            Self::File(path) => path.as_path(),
        };
        match fs::read_to_string(path) {
            Ok(raw) => Some((path, raw)),
            Err(error) if error.kind() == io::ErrorKind::NotFound => None,
            Err(error) => {
                tracing::warn!(
                    event = "supershare.storage_load_failed",
                    session = std::process::id(),
                    ?path,
                    %error,
                );
                None
            }
        }
    }

    pub fn save(&self, activation: Activation) {
        let path = match self {
            Self::Ephemeral => return,
            Self::Unavailable => {
                tracing::warn!(
                    event = "supershare.storage_save_failed",
                    session = std::process::id(),
                    plan = activation.plan().code(),
                    reason = UNAVAILABLE_REASON,
                );
                return;
            }
            Self::File(path) => path.as_path(),
        };
        match write_atomic(path, &format_activation(activation)) {
            Ok(()) => tracing::info!(
                event = "supershare.storage_saved",
                session = std::process::id(),
                plan = activation.plan().code(),
                ?path,
            ),
            Err(error) => tracing::warn!(
                event = "supershare.storage_save_failed",
                session = std::process::id(),
                plan = activation.plan().code(),
                ?path,
                %error,
            ),
        }
    }

    pub fn clear(&self) {
        let path = match self {
            Self::Ephemeral => return,
            Self::Unavailable => {
                tracing::warn!(
                    event = "supershare.storage_clear_failed",
                    session = std::process::id(),
                    reason = UNAVAILABLE_REASON,
                );
                return;
            }
            Self::File(path) => path.as_path(),
        };
        if let Err(error) = fs::remove_file(path)
            && error.kind() != io::ErrorKind::NotFound
        {
            tracing::warn!(
                event = "supershare.storage_clear_failed",
                session = std::process::id(),
                ?path,
                %error,
            );
        }
    }
}

fn format_activation(activation: Activation) -> String {
    let expires = match activation.entitlement() {
        Entitlement::LongTerm => EXPIRES_NEVER.to_owned(),
        Entitlement::Month { expires } => expires
            .duration_since(UNIX_EPOCH)
            .unwrap_or(Duration::ZERO)
            .as_secs()
            .to_string(),
    };
    let source = match activation {
        Activation::Purchased { payment, .. } => {
            format!(
                "{KEY_SOURCE}={SOURCE_PURCHASED}\n{KEY_PAYMENT}={}",
                payment.code()
            )
        }
        Activation::Redeemed { .. } => format!("{KEY_SOURCE}={SOURCE_REDEEMED}"),
    };
    format!(
        "{FORMAT_VERSION}\n{source}\n{KEY_PLAN}={}\n{KEY_EXPIRES}={expires}\n",
        activation.plan().code()
    )
}

fn parse_activation(raw: &str) -> Option<Activation> {
    let mut lines = raw.lines().map(str::trim).filter(|line| !line.is_empty());
    if lines.next()? != FORMAT_VERSION {
        return None;
    }
    let mut source = None;
    let mut plan = None;
    let mut payment = None;
    let mut expires_raw = None;
    for line in lines {
        let (key, value) = line.split_once('=')?;
        match key {
            KEY_SOURCE => set_once(&mut source, value)?,
            KEY_PLAN => set_once(&mut plan, Plan::parse(value)?)?,
            KEY_PAYMENT => set_once(&mut payment, Payment::parse(value)?)?,
            KEY_EXPIRES => set_once(&mut expires_raw, value)?,
            _ => return None,
        }
    }
    let plan = plan?;
    let entitlement = match (plan, expires_raw?) {
        (Plan::LongTerm, EXPIRES_NEVER) => Entitlement::LongTerm,
        (Plan::Month, seconds) => {
            let secs = seconds.parse::<u64>().ok()?;
            Entitlement::Month {
                expires: UNIX_EPOCH.checked_add(Duration::from_secs(secs))?,
            }
        }
        _ => return None,
    };
    match (source?, payment) {
        (SOURCE_PURCHASED, Some(payment)) => Some(Activation::Purchased {
            entitlement,
            payment,
        }),
        (SOURCE_REDEEMED, None) => Some(Activation::Redeemed { entitlement }),
        _ => None,
    }
}

fn set_once<T>(slot: &mut Option<T>, value: T) -> Option<()> {
    // Duplicate keys indicate a malformed or tampered state file rather than an override.
    if slot.is_some() {
        return None;
    }
    *slot = Some(value);
    Some(())
}

fn write_atomic(path: &Path, content: &str) -> io::Result<()> {
    let parent = path.parent().ok_or_else(|| {
        io::Error::new(
            io::ErrorKind::InvalidInput,
            "SuperShare state file needs a parent directory",
        )
    })?;
    crate::private_fs::create_dir_all(parent)?;
    let mut pending = tempfile::NamedTempFile::new_in(parent)?;
    pending.write_all(content.as_bytes())?;
    pending.as_file().sync_all()?;
    pending.persist(path).map_err(|error| error.error)?;
    Ok(())
}

#[cfg(test)]
#[path = "storage_tests.rs"]
mod tests;
