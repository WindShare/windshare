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

const FORMAT_VERSION: &str = "v1";
const APP_DIRECTORY: &str = "windshare";
const DESKTOP_DIRECTORY: &str = "desktop";
const STATE_FILE: &str = "supershare";
const EXPIRES_NEVER: &str = "never";

pub struct Storage {
    path: Option<PathBuf>,
}

impl Storage {
    pub const fn in_memory() -> Self {
        Self { path: None }
    }

    pub fn local_install() -> Self {
        // Keep SuperShare activation scoped to the local install channel (separate from
        // roaming sharing settings) so development and release installs stay isolated and
        // uninstallation cleanly resets SuperShare without deleting user relay configs.
        let channel = option_env!("WINDSHARE_INSTALL_CHANNEL").unwrap_or("development");
        Self {
            path: dirs::data_local_dir().map(|directory| {
                directory
                    .join(APP_DIRECTORY)
                    .join(DESKTOP_DIRECTORY)
                    .join(channel)
                    .join(STATE_FILE)
            }),
        }
    }

    #[cfg(test)]
    pub const fn at(path: PathBuf) -> Self {
        Self { path: Some(path) }
    }

    pub fn load(&self, now: SystemTime) -> Option<Activation> {
        let path = self.path.as_deref()?;
        let raw = match fs::read_to_string(path) {
            Ok(raw) => raw,
            Err(error) if error.kind() == io::ErrorKind::NotFound => return None,
            Err(error) => {
                tracing::warn!(
                    event = "supershare.storage_load_failed",
                    session = std::process::id(),
                    ?path,
                    %error,
                );
                return None;
            }
        };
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

    pub fn save(&self, activation: Activation) {
        let Some(path) = self.path.as_deref() else {
            return;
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
        let Some(path) = self.path.as_deref() else {
            return;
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
    let expires = match activation.entitlement {
        Entitlement::LongTerm => EXPIRES_NEVER.to_owned(),
        Entitlement::Month { expires } => expires
            .duration_since(UNIX_EPOCH)
            .unwrap_or(Duration::ZERO)
            .as_secs()
            .to_string(),
    };
    format!(
        "{FORMAT_VERSION}\nplan={}\npayment={}\nexpires={expires}\n",
        activation.plan().code(),
        activation.payment.code(),
    )
}

fn parse_activation(raw: &str) -> Option<Activation> {
    let mut lines = raw.lines().map(str::trim).filter(|line| !line.is_empty());
    if lines.next()? != FORMAT_VERSION {
        return None;
    }
    let mut plan = None;
    let mut payment = None;
    let mut expires_raw = None;
    for line in lines {
        let (key, value) = line.split_once('=')?;
        match key {
            "plan" => plan = Plan::parse(value),
            "payment" => payment = Payment::parse(value),
            "expires" => expires_raw = Some(value),
            _ => return None,
        }
    }
    let plan = plan?;
    let payment = payment?;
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
    Some(Activation {
        entitlement,
        payment,
    })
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
