mod appearance;
mod diagnostics;
mod download_directory;
mod notifications;
mod reader;
mod receive_connectivity;
mod share_animation;
mod share_animation_view;
mod view;

pub use appearance::{AppearanceSettings, select_appearance};
pub use download_directory::{
    DownloadDirectoryError, DownloadDirectorySettings, reset_download_directory,
    retry_download_directory_save, select_download_directory,
};
pub use notifications::{NotificationsPreference, NotificationsSettings, select_notifications};
pub use receive_connectivity::{
    ReceiveConnectivityPreference, ReceiveConnectivitySettings, select_receive_connectivity,
};
pub use share_animation::{ShareAnimationSettings, select_share_animation};

use reader::{CONFIG_DIRECTORY, PREFERENCES_DIRECTORY, storage_unavailable};
pub use reader::{PreferenceChoice, preference_path, read_choice};
use std::{
    io::{self, Write},
    path::PathBuf,
};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Persistence {
    Saved,
    LoadFailed,
    SaveFailed,
}

pub struct Preference<C> {
    pub choice: C,
    pub persistence: Persistence,
    path: Option<PathBuf>,
}

impl<C: PreferenceChoice> Preference<C> {
    pub fn load() -> Self {
        Self::load_from(preference_path(C::KEY))
    }

    fn load_from(path: Option<PathBuf>) -> Self {
        let (choice, persistence) = read_choice(path.as_deref()).map_or_else(
            |_| (C::default(), Persistence::LoadFailed),
            |choice| (choice, Persistence::Saved),
        );
        Self {
            choice,
            persistence,
            path,
        }
    }

    pub fn select(&mut self, choice: C) {
        let previous = self.choice;
        // A storage failure must not prevent a live preference change. The view
        // retains the failure so choosing the same value can retry the save.
        self.choice = choice;
        self.persistence = match self.save() {
            Ok(()) => Persistence::Saved,
            Err(error) => {
                tracing::warn!(
                    operation = "desktop.preference.save_failed",
                    session = std::process::id(), key = C::KEY,
                    choice = choice.code(), path = ?self.path, %error
                );
                Persistence::SaveFailed
            }
        };
        tracing::info!(
            operation = "desktop.preference.changed",
            session = std::process::id(),
            key = C::KEY,
            previous = previous.code(),
            choice = choice.code(),
            saved = self.persistence == Persistence::Saved,
        );
    }

    fn save(&self) -> io::Result<()> {
        let path = self.path.as_deref().ok_or_else(storage_unavailable)?;
        let parent = path.parent().ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::InvalidInput,
                "preference file needs a parent directory",
            )
        })?;
        // Keep a shared config root owner-only on Unix even when desktop writes
        // a UI preference before Go initializes config.json or account state.
        crate::private_fs::create_dir_all(parent)?;
        // Replace atomically so interruption cannot truncate the previous choice.
        let mut pending = tempfile::NamedTempFile::new_in(parent)?;
        pending.write_all(self.choice.code().as_bytes())?;
        pending.as_file().sync_all()?;
        pending.persist(path).map_err(|error| error.error)?;
        Ok(())
    }
}

pub fn init(cx: &mut gpui::App) {
    cx.set_global(crate::localization::LanguageSettings::load());
    let appearance = AppearanceSettings::load();
    cx.set_global(appearance.choice);
    cx.set_global(appearance);
    cx.set_global(ShareAnimationSettings::load());
    cx.set_global(NotificationsSettings::load());
    cx.set_global(DownloadDirectorySettings::load());
    cx.set_global(ReceiveConnectivitySettings::load());
}

#[cfg(test)]
#[path = "preferences_tests.rs"]
mod tests;
