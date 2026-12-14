use super::bundle::{CONFIG_FILE_ENV, resolve_forwarded_env_value};
use serde::{Deserialize, Serialize};
use std::{
    ffi::OsString,
    path::{Path, PathBuf},
};

const DEFAULT_CONFIG: &str = "Library/Application Support/windshare/config.json";

/// Only a caller that explicitly chose settings constrains the receiving instance.
#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ConfigRequirement {
    #[default]
    Unspecified,
    Empty,
    File(String),
}

impl ConfigRequirement {
    pub(crate) const fn is_unspecified(&self) -> bool {
        matches!(self, Self::Unspecified)
    }

    pub(crate) fn current() -> anyhow::Result<Self> {
        if cfg!(target_os = "macos") {
            return Self::from_env(std::env::var_os(CONFIG_FILE_ENV), std::env::current_dir);
        }
        Ok(Self::Unspecified)
    }

    fn from_env(
        value: Option<OsString>,
        cwd: impl FnOnce() -> std::io::Result<PathBuf>,
    ) -> anyhow::Result<Self> {
        let Some(value) = value else {
            return Ok(Self::Unspecified);
        };
        if value.is_empty() {
            return Ok(Self::Empty);
        }
        let base = Path::new(&value).is_relative().then(cwd).transpose()?;
        let absolute = resolve_forwarded_env_value(CONFIG_FILE_ENV, value, base.as_deref());
        Self::file(Path::new(&absolute))
    }

    fn file(path: &Path) -> anyhow::Result<Self> {
        let original = path.to_str().ok_or_else(|| {
            anyhow::anyhow!("{CONFIG_FILE_ENV} must be UTF-8 for macOS Launch Services")
        })?;
        // Path::file_name strips trailing separators and dots. Preserve invalid
        // directory-only requests so they cannot match a valid settings file.
        if original.ends_with('/') || original.ends_with("/.") {
            return Ok(Self::File(original.to_owned()));
        }
        // Go derives .account.json and .state from the configured name. Resolve
        // directory aliases but retain the leaf, even across atomic replacements,
        // symlinks and hard links. Missing settings remain repairable by the host.
        let resolved = match (path.parent(), path.file_name()) {
            (Some(parent), Some(name)) => parent.canonicalize().ok().map(|dir| dir.join(name)),
            _ => None,
        };
        Ok(Self::File(
            resolved
                .as_deref()
                .and_then(Path::to_str)
                .unwrap_or(original)
                .to_owned(),
        ))
    }

    /// # Errors
    /// Fails before admission if this process cannot honor the requested settings.
    pub fn verify(&self) -> Result<(), ConfigConflict> {
        self.verify_with(Self::current, || std::env::var_os("HOME"))
    }

    fn verify_with(
        &self,
        owner: impl FnOnce() -> anyhow::Result<Self>,
        home: impl FnOnce() -> Option<OsString>,
    ) -> Result<(), ConfigConflict> {
        if self.is_unspecified() {
            return Ok(());
        }
        let active = owner().map_err(|_| ConfigConflict::Unavailable)?;
        if self == &active {
            return Ok(());
        }
        if matches!(self, Self::Empty) {
            return Err(ConfigConflict::Empty);
        }
        if active.is_unspecified() {
            // Match relayconfig.Path and Go's os.UserConfigDir on Darwin. A
            // missing default permits built-in settings; an explicit file never does.
            let home = home()
                .filter(|v| !v.is_empty())
                .ok_or(ConfigConflict::Unavailable)?;
            let default = PathBuf::from(home).join(DEFAULT_CONFIG);
            if self == &Self::file(&default).map_err(|_| ConfigConflict::Unavailable)? {
                return match default.try_exists() {
                    Ok(true) => Ok(()),
                    Ok(false) => Err(ConfigConflict::Missing),
                    Err(_) => Err(ConfigConflict::Unavailable),
                };
            }
        }
        Err(ConfigConflict::Different)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ConfigConflict {
    Different,
    Empty,
    Missing,
    Unavailable,
}

impl std::fmt::Display for ConfigConflict {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Different => write!(
                f,
                "WindShare is running with a different configuration than {CONFIG_FILE_ENV}. Use 'wind share' independently, unset {CONFIG_FILE_ENV} to use the running instance, or quit WindShare after current tasks finish and retry."
            ),
            Self::Empty => write!(
                f,
                "{CONFIG_FILE_ENV} is set but empty. Set a file path or unset it to use the running instance."
            ),
            Self::Missing => write!(
                f,
                "The file specified by {CONFIG_FILE_ENV} does not exist. Create it or unset the variable to use the running instance."
            ),
            Self::Unavailable => write!(
                f,
                "Cannot verify the running WindShare configuration. Check {CONFIG_FILE_ENV} or use 'wind share' independently."
            ),
        }
    }
}

#[cfg(test)]
#[path = "config_tests.rs"]
mod tests;
