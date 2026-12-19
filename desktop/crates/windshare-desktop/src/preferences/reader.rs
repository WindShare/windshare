use std::{
    fs, io,
    path::{Path, PathBuf},
};

// Match relayconfig's lowercase "windshare" config root so desktop UI settings
// and shared CLI/host configuration stay in one folder on case-sensitive OSes.
pub const CONFIG_DIRECTORY: &str = "windshare";
pub const PREFERENCES_DIRECTORY: &str = "desktop";

pub trait PreferenceChoice: Copy + Default {
    const KEY: &'static str;
    fn code(self) -> &'static str;
    fn parse(value: &str) -> Option<Self>;
}

pub fn preference_path(key: &str) -> Option<PathBuf> {
    dirs::config_dir().map(|directory| {
        directory
            .join(CONFIG_DIRECTORY)
            .join(PREFERENCES_DIRECTORY)
            .join(key)
    })
}

pub fn read_choice<C: PreferenceChoice>(path: Option<&Path>) -> io::Result<C> {
    let result = path.ok_or_else(storage_unavailable).and_then(read::<C>);
    if let Err(error) = &result {
        tracing::warn!(
            operation = "desktop.preference.load_failed",
            session = std::process::id(), key = C::KEY, ?path, %error
        );
    }
    tracing::info!(
        operation = "desktop.preference.loaded",
        session = std::process::id(),
        key = C::KEY,
        choice = result.as_ref().copied().unwrap_or_default().code(),
        ?path,
    );
    result
}

fn read<C: PreferenceChoice>(path: &Path) -> io::Result<C> {
    match fs::read_to_string(path) {
        Ok(value) => C::parse(value.trim()).ok_or_else(|| {
            io::Error::new(io::ErrorKind::InvalidData, "unknown desktop preference")
        }),
        Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(C::default()),
        Err(error) => Err(error),
    }
}

pub fn storage_unavailable() -> io::Error {
    io::Error::new(
        io::ErrorKind::NotFound,
        "user configuration directory unavailable",
    )
}
