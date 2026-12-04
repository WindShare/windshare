use super::{CONFIG_DIRECTORY, PREFERENCES_DIRECTORY, Persistence, storage_unavailable};
use gpui::{App, BorrowAppContext, Global};
use std::{
    fs,
    io::{self, Write},
    path::{Path, PathBuf},
};

const DOWNLOAD_DIRECTORY_KEY: &str = "download_directory";

pub struct DownloadDirectorySettings {
    pub custom: Option<PathBuf>,
    pub persistence: Persistence,
    path: Option<PathBuf>,
}

impl Global for DownloadDirectorySettings {}

pub fn default_download_directory() -> PathBuf {
    dirs::download_dir()
        .or_else(dirs::home_dir)
        .unwrap_or_else(|| PathBuf::from("."))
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

    pub fn effective_path(&self) -> PathBuf {
        self.custom
            .clone()
            .unwrap_or_else(default_download_directory)
    }

    pub fn display_name(&self) -> String {
        let target = self.effective_path();
        target
            .file_name()
            .and_then(|name| name.to_str())
            .filter(|name| !name.is_empty())
            .map_or_else(|| target.to_string_lossy().into_owned(), str::to_owned)
    }

    pub fn display_path(&self) -> String {
        self.effective_path().to_string_lossy().into_owned()
    }

    pub fn select(&mut self, directory: PathBuf) {
        self.custom = Some(directory);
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

    fn read(path: &Path) -> io::Result<Option<PathBuf>> {
        match fs::read_to_string(path) {
            Ok(value) => {
                let trimmed = value.trim();
                if trimmed.is_empty() {
                    Ok(None)
                } else {
                    Ok(Some(PathBuf::from(trimmed)))
                }
            }
            Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(None),
            Err(error) => Err(error),
        }
    }

    fn save(&self) -> io::Result<()> {
        let path = self.path.as_deref().ok_or_else(storage_unavailable)?;
        let Some(directory) = self.custom.as_deref() else {
            return match fs::remove_file(path) {
                Ok(()) => Ok(()),
                Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(()),
                Err(error) => Err(error),
            };
        };
        let encoded = directory.to_str().ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::InvalidInput,
                "download directory path must be valid UTF-8",
            )
        })?;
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

pub fn select_download_directory(directory: PathBuf, cx: &mut App) {
    cx.update_global::<DownloadDirectorySettings, _>(|settings, _| settings.select(directory));
}

pub fn reset_download_directory(cx: &mut App) {
    cx.update_global::<DownloadDirectorySettings, _>(|settings, _| settings.reset_to_default());
}

pub fn retry_download_directory_save(cx: &mut App) {
    cx.update_global::<DownloadDirectorySettings, _>(|settings, _| settings.retry_save());
}
