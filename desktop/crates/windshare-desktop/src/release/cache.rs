use super::version::ReleaseVersion;
use serde::{Deserialize, Serialize};
use std::{
    fs::File,
    io::{self, Read},
    path::{Path, PathBuf},
    time::{Duration, SystemTime, UNIX_EPOCH},
};

pub const CHECK_INTERVAL: Duration = Duration::from_hours(24);
pub const RETRY_INTERVAL: Duration = Duration::from_hours(1);
const MAX_CACHE_BYTES: u64 = 1024;

#[derive(Serialize, Deserialize)]
struct Record {
    attempted_at: u64,
    latest: Option<String>,
}

pub struct Recent {
    pub latest: Option<ReleaseVersion>,
    pub remaining: Duration,
}

impl Record {
    fn recent(&self, now: u64) -> Option<Recent> {
        // A failed attempt only throttles retries. It cannot certify an up-to-date build.
        let (latest, interval) = match self.latest.as_deref() {
            Some(tag) => (Some(ReleaseVersion::parse(tag)?), CHECK_INTERVAL),
            None => (None, RETRY_INTERVAL),
        };
        let age = Duration::from_secs(now.checked_sub(self.attempted_at)?);
        let remaining = interval.checked_sub(age)?;
        (!remaining.is_zero()).then_some(Recent { latest, remaining })
    }
}

fn path() -> Option<PathBuf> {
    Some(dirs::cache_dir()?.join("WindShare").join("release.json"))
}

fn now() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs()
}

pub fn load() -> Option<Recent> {
    let file = File::open(path()?).ok()?;
    let record: Record = serde_json::from_reader(file.take(MAX_CACHE_BYTES)).ok()?;
    record.recent(now())
}

pub fn save(latest: Option<ReleaseVersion>) {
    if let Some(path) = path()
        && let Err(error) = write(&path, latest)
    {
        tracing::warn!(event = "desktop.update_cache_write_failed", session = std::process::id(), %error);
    }
}

fn write(path: &Path, latest: Option<ReleaseVersion>) -> io::Result<()> {
    let directory = path
        .parent()
        .ok_or_else(|| io::Error::other("missing cache directory"))?;
    crate::private_fs::create_dir_all(directory)?;
    let pending = tempfile::NamedTempFile::new_in(directory)?;
    serde_json::to_writer(
        &pending,
        &Record {
            attempted_at: now(),
            latest: latest.map(|version| version.to_string()),
        },
    )?;
    pending.persist(path)?;
    Ok(())
}

#[cfg(test)]
#[path = "cache_tests.rs"]
mod tests;
