use super::{ReleaseVersion, history::History};
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use std::{
    fs::File,
    io::{self, Read},
    path::{Path, PathBuf},
};

const MAX_CACHE_BYTES: u64 = 1024;

// The same version parser also compiles in the Windows build script, which
// has no serialization dependency.
impl Serialize for ReleaseVersion {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(self)
    }
}

impl<'de> Deserialize<'de> for ReleaseVersion {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let tag = String::deserialize(deserializer)?;
        Self::parse(&tag).ok_or_else(|| serde::de::Error::custom("invalid release tag"))
    }
}

fn path() -> Option<PathBuf> {
    Some(dirs::cache_dir()?.join("WindShare").join("release.json"))
}

pub(super) fn load() -> History {
    path().as_deref().map_or(History::Empty, |path| {
        read(path).unwrap_or_else(|error| {
            if error.kind() != io::ErrorKind::NotFound {
                tracing::warn!(event = "desktop.update_cache_read_failed", session = std::process::id(), %error);
            }
            History::Empty
        })
    })
}

fn read(path: &Path) -> io::Result<History> {
    let file = File::open(path)?;
    Ok(serde_json::from_reader(file.take(MAX_CACHE_BYTES))?)
}

pub(super) fn save(history: History) {
    if let Some(path) = path()
        && let Err(error) = write(&path, history)
    {
        tracing::warn!(event = "desktop.update_cache_write_failed", session = std::process::id(), %error);
    }
}

fn write(path: &Path, history: History) -> io::Result<()> {
    let directory = path
        .parent()
        .ok_or_else(|| io::Error::other("missing cache directory"))?;
    crate::private_fs::create_dir_all(directory)?;
    let pending = tempfile::NamedTempFile::new_in(directory)?;
    serde_json::to_writer(&pending, &history)?;
    pending.persist(path)?;
    Ok(())
}

#[cfg(test)]
#[path = "cache_tests.rs"]
mod tests;
