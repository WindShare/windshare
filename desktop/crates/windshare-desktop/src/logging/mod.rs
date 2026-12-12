mod segments;

use std::{
    io::{self, Write},
    path::{Path, PathBuf},
    sync::OnceLock,
};
use tracing_appender::non_blocking::{ErrorCounter, WorkerGuard};

const LOG_QUEUE_CAPACITY: usize = 1024;
pub const DEFAULT_FILTER: &str = "windshare=info";

static DIRECTORY: OnceLock<PathBuf> = OnceLock::new();

pub fn directory() -> Option<&'static Path> {
    DIRECTORY.get().map(PathBuf::as_path)
}

pub struct Logging {
    worker: Option<WorkerGuard>,
    dropped: ErrorCounter,
}

impl Drop for Logging {
    fn drop(&mut self) {
        let dropped = self.dropped.dropped_lines();
        if dropped != 0 {
            tracing::warn!(event = "desktop.log_dropped", dropped);
            eprintln!("desktop.log_dropped count={dropped}");
        }
        drop(self.worker.take());
    }
}

enum Writer {
    File(segments::Segments),
    Stderr,
}

impl Write for Writer {
    fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
        if let Self::File(file) = self {
            match file.write(bytes) {
                Ok(written) => return Ok(written),
                Err(error) => {
                    eprintln!("desktop.log_unavailable error={error}");
                    *self = Self::Stderr;
                }
            }
        }
        // Diagnostics remain best effort, including a detached Windows process
        // whose stderr is unavailable. The bounded queue isolates slow sinks.
        let _ = io::stderr().write_all(bytes);
        Ok(bytes.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        if let Self::File(file) = self {
            let _ = file.flush();
        }
        Ok(())
    }
}

pub fn start() -> Logging {
    let filter = tracing_subscriber::EnvFilter::try_from_default_env()
        .unwrap_or_else(|_| DEFAULT_FILTER.into());
    start_with(dirs::cache_dir(), filter)
}

pub fn start_with(cache: Option<PathBuf>, filter: tracing_subscriber::EnvFilter) -> Logging {
    let file = cache
        .ok_or_else(|| io::Error::other("user cache directory unavailable"))
        .and_then(|cache| {
            let directory = cache.join("WindShare").join("logs");
            let segments = segments::Segments::open(directory.clone())?;
            let _ = DIRECTORY.set(directory);
            Ok(segments)
        });
    let writer = match file {
        Ok(file) => Writer::File(file),
        Err(error) => {
            eprintln!("desktop.log_unavailable error={error}");
            Writer::Stderr
        }
    };
    let (writer, guard) = tracing_appender::non_blocking::NonBlockingBuilder::default()
        .buffered_lines_limit(LOG_QUEUE_CAPACITY)
        .lossy(true)
        .finish(writer);
    let dropped = writer.error_counter();
    if let Err(error) = tracing_subscriber::fmt()
        .with_env_filter(filter)
        .with_writer(writer)
        .with_ansi(false)
        .with_target(false)
        .try_init()
    {
        eprintln!("desktop.log_unavailable error={error}");
    } else {
        tracing::debug!(
            event = "desktop.logging_started",
            pid = std::process::id(),
            file_logging = directory().is_some(),
        );
    }
    Logging {
        worker: Some(guard),
        dropped,
    }
}
