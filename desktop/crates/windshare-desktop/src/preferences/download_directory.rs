use super::{CONFIG_DIRECTORY, PREFERENCES_DIRECTORY, Persistence, storage_unavailable};
use gpui::{App, BorrowAppContext, Global};
use std::{
    fmt, fs,
    io::{self, Write},
    path::{Path, PathBuf},
};

const DOWNLOAD_DIRECTORY_KEY: &str = "download_directory";

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum DownloadDirectoryError {
    NonUtf8Path,
    EmptyPath,
}

impl DownloadDirectoryError {
    const fn reason(self) -> &'static str {
        match self {
            Self::NonUtf8Path => "non_utf8_path",
            Self::EmptyPath => "empty_path",
        }
    }
}

impl fmt::Display for DownloadDirectoryError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::NonUtf8Path => f.write_str("download directory path must be valid UTF-8"),
            Self::EmptyPath => f.write_str("download directory path cannot be empty"),
        }
    }
}

pub struct DownloadDirectorySettings {
    // Store only UTF-8-validated custom paths so both the preference file and
    // the JSON host control protocol stay lossless without silent U+FFFD drift.
    custom: Option<String>,
    pub persistence: Persistence,
    path: Option<PathBuf>,
}

impl Global for DownloadDirectorySettings {}

pub fn default_download_directory() -> PathBuf {
    dirs::download_dir()
        .or_else(dirs::home_dir)
        .unwrap_or_else(|| PathBuf::from("."))
}

fn validate_destination_path(path: &Path) -> Result<String, DownloadDirectoryError> {
    let raw = path.to_str().ok_or(DownloadDirectoryError::NonUtf8Path)?;
    if raw.trim().is_empty() {
        return Err(DownloadDirectoryError::EmptyPath);
    }
    Ok(raw.to_owned())
}

impl DownloadDirectorySettings {
    pub fn load() -> Self {
        Self::load_from(dirs::config_dir().map(|directory| {
            directory
                .join(CONFIG_DIRECTORY)
                .join(PREFERENCES_DIRECTORY)
                .join(DOWNLOAD_DIRECTORY_KEY)
        }))
    }

    pub(super) fn load_from(path: Option<PathBuf>) -> Self {
        let loaded = path
            .as_deref()
            .ok_or_else(storage_unavailable)
            .and_then(Self::read);
        let (custom, persistence) = match loaded {
            Ok(custom) => (custom, Persistence::Saved),
            Err(error) => {
                tracing::warn!(
                    operation = "desktop.preference.load_failed",
                    session = std::process::id(),
                    key = DOWNLOAD_DIRECTORY_KEY,
                    ?path,
                    %error
                );
                (None, Persistence::LoadFailed)
            }
        };
        Self {
            custom,
            persistence,
            path,
        }
    }

    pub const fn has_custom(&self) -> bool {
        self.custom.is_some()
    }

    #[cfg(test)]
    pub(super) fn custom_path(&self) -> Option<&Path> {
        self.custom.as_deref().map(Path::new)
    }

    /// Native filesystem path for in-process OS actions such as revealing the folder.
    pub fn effective_path(&self) -> PathBuf {
        self.custom
            .as_deref()
            .map_or_else(default_download_directory, PathBuf::from)
    }

    /// Lossless UTF-8 destination path required by the Go host JSON protocol.
    ///
    /// Never falls back to lossy conversion, so non-UTF-8 OS defaults cannot be
    /// silently rewritten into replacement-character directories on disk.
    pub fn destination_path(&self) -> Result<String, DownloadDirectoryError> {
        self.destination_path_with_default(default_download_directory)
    }

    pub(super) fn destination_path_with_default(
        &self,
        default: impl FnOnce() -> PathBuf,
    ) -> Result<String, DownloadDirectoryError> {
        if let Some(custom) = &self.custom {
            return Ok(custom.clone());
        }
        validate_destination_path(&default())
    }

    pub fn display_name(&self) -> String {
        let target = self.effective_path();
        target
            .file_name()
            .and_then(|name| name.to_str())
            .filter(|name| !name.is_empty())
            .map_or_else(|| target.to_string_lossy().into_owned(), str::to_owned)
    }

    /// Lossy human-readable path for UI labels and tooltips only.
    pub fn display_path(&self) -> String {
        self.effective_path().to_string_lossy().into_owned()
    }

    pub fn select(&mut self, directory: &Path) -> Result<(), DownloadDirectoryError> {
        // Reject unrepresentable or blank paths before mutating live state so an
        // invalid folder neither masquerades as a retryable storage error nor
        // reaches the Go host via lossy conversion. Valid paths still take effect
        // live even if writing the preference file fails.
        let validated = match validate_destination_path(directory) {
            Ok(validated) => validated,
            Err(error) => {
                tracing::warn!(
                    operation = "desktop.preference.rejected",
                    session = std::process::id(),
                    key = DOWNLOAD_DIRECTORY_KEY,
                    reason = error.reason(),
                    has_previous_custom = self.custom.is_some(),
                    persistence = ?self.persistence,
                );
                return Err(error);
            }
        };
        self.custom = Some(validated);
        self.persistence = match self.save() {
            Ok(()) => Persistence::Saved,
            Err(error) => {
                tracing::warn!(
                    operation = "desktop.preference.save_failed",
                    session = std::process::id(),
                    key = DOWNLOAD_DIRECTORY_KEY,
                    path = ?self.path,
                    %error
                );
                Persistence::SaveFailed
            }
        };
        Ok(())
    }

    pub fn reset_to_default(&mut self) {
        self.custom = None;
        self.retry_save();
    }

    pub fn retry_save(&mut self) {
        self.persistence = match self.save() {
            Ok(()) => Persistence::Saved,
            Err(error) => {
                tracing::warn!(
                    operation = "desktop.preference.save_failed",
                    session = std::process::id(),
                    key = DOWNLOAD_DIRECTORY_KEY,
                    path = ?self.path,
                    %error
                );
                Persistence::SaveFailed
            }
        };
    }

    fn read(path: &Path) -> io::Result<Option<String>> {
        match fs::read_to_string(path) {
            Ok(raw) => {
                let decoded: String = serde_json::from_str(&raw)
                    .map_err(|error| io::Error::new(io::ErrorKind::InvalidData, error))?;
                // Preserve leading/trailing whitespace inside the JSON string verbatim
                // because OS filesystems distinguish trailing Unicode spaces on Windows
                // and ASCII spaces on POSIX, while still rejecting blank entries.
                if decoded.trim().is_empty() {
                    return Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        "download directory preference is empty",
                    ));
                }
                Ok(Some(decoded))
            }
            Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(None),
            Err(error) => Err(error),
        }
    }

    fn save(&self) -> io::Result<()> {
        let path = self.path.as_deref().ok_or_else(storage_unavailable)?;
        let Some(raw_path) = self.custom.as_deref() else {
            return match fs::remove_file(path) {
                Ok(()) => Ok(()),
                Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(()),
                Err(error) => Err(error),
            };
        };
        // Encode as a JSON string so significant leading/trailing whitespace
        // survives round-trips even when an editor appends a trailing newline.
        let encoded = serde_json::to_string(raw_path)
            .map_err(|error| io::Error::new(io::ErrorKind::InvalidInput, error))?;
        let parent = path.parent().ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::InvalidInput,
                "preference file needs a parent directory",
            )
        })?;
        crate::private_fs::create_dir_all(parent)?;
        let mut pending = tempfile::NamedTempFile::new_in(parent)?;
        pending.write_all(encoded.as_bytes())?;
        pending.as_file().sync_all()?;
        pending.persist(path).map_err(|error| error.error)?;
        Ok(())
    }
}

pub fn select_download_directory(
    directory: &Path,
    cx: &mut App,
) -> Result<(), DownloadDirectoryError> {
    cx.update_global::<DownloadDirectorySettings, _>(|settings, _| settings.select(directory))
}

pub fn reset_download_directory(cx: &mut App) {
    cx.update_global::<DownloadDirectorySettings, _>(|settings, _| settings.reset_to_default());
}

pub fn retry_download_directory_save(cx: &mut App) {
    cx.update_global::<DownloadDirectorySettings, _>(|settings, _| settings.retry_save());
}
