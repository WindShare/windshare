use anyhow::{Context as _, ensure};
use std::{
    fs::{self, DirBuilder, File, OpenOptions},
    io,
    os::unix::{
        ffi::OsStrExt,
        fs::{DirBuilderExt, MetadataExt, OpenOptionsExt, PermissionsExt},
        io::AsRawFd,
    },
    path::Path,
};

const DIR_MODE: u32 = 0o700;
const LOCK_MODE: u32 = 0o600;
const GROUP_AND_OTHER_MASK: u32 = 0o077;

/// Holds the open `flock` descriptor for the lifetime of the primary application.
///
/// The lock file is deliberately never unlinked while owned: unlinking an `flock`ed
/// inode allows a contending process to create and lock a separate inode.
pub struct InstanceOwner {
    _lock: File,
}

pub fn current_euid() -> u32 {
    // SAFETY: `geteuid` has no arguments and cannot fail.
    unsafe { libc::geteuid() }
}

/// Attempts a non-blocking exclusive `flock` on `lock_path`.
/// # Errors
/// Returns filesystem or OS locking failures other than contention.
pub fn try_lock_exclusive(lock_path: &Path) -> anyhow::Result<Option<InstanceOwner>> {
    let file = OpenOptions::new()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .mode(LOCK_MODE)
        .open(lock_path)
        .with_context(|| format!("open instance lock {}", lock_path.display()))?;
    // SAFETY: `file` owns a live descriptor; `LOCK_EX | LOCK_NB` never blocks.
    let rc = unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
    if rc == 0 {
        return Ok(Some(InstanceOwner { _lock: file }));
    }
    let error = io::Error::last_os_error();
    if error.kind() == io::ErrorKind::WouldBlock {
        return Ok(None);
    }
    Err(error).with_context(|| format!("lock instance file {}", lock_path.display()))
}

pub fn ensure_private_directory(path: &Path) -> anyhow::Result<()> {
    let uid = current_euid();
    match DirBuilder::new().mode(DIR_MODE).create(path) {
        Ok(()) => {}
        Err(error) if error.kind() == io::ErrorKind::AlreadyExists => {
            let metadata = fs::symlink_metadata(path)
                .with_context(|| format!("inspect runtime directory {}", path.display()))?;
            ensure!(
                !metadata.file_type().is_symlink() && metadata.is_dir(),
                "runtime path {} is not a real directory",
                path.display()
            );
            ensure!(
                metadata.uid() == uid,
                "runtime directory {} is not owned by current user",
                path.display()
            );
            if metadata.mode() & GROUP_AND_OTHER_MASK != 0 {
                fs::set_permissions(path, fs::Permissions::from_mode(DIR_MODE))
                    .with_context(|| format!("restrict runtime directory {}", path.display()))?;
            }
        }
        Err(error) => {
            DirBuilder::new()
                .recursive(true)
                .mode(DIR_MODE)
                .create(path)
                .with_context(|| {
                    format!("create runtime directory {} ({error})", path.display())
                })?;
        }
    }
    verify_private_dir(path, uid)
}

pub fn verify_private_dir(path: &Path, expected_uid: u32) -> anyhow::Result<()> {
    let metadata = fs::symlink_metadata(path)
        .with_context(|| format!("inspect runtime directory {}", path.display()))?;
    ensure!(
        !metadata.file_type().is_symlink() && metadata.is_dir(),
        "runtime path {} is not a real directory",
        path.display()
    );
    ensure!(
        metadata.uid() == expected_uid,
        "runtime directory {} is not owned by current user",
        path.display()
    );
    ensure!(
        metadata.mode() & GROUP_AND_OTHER_MASK == 0,
        "runtime directory {} must not be accessible to other users",
        path.display()
    );
    Ok(())
}

pub fn ensure_socket_path_fits(path: &Path, max_bytes: usize) -> anyhow::Result<()> {
    ensure!(
        path.as_os_str().as_bytes().len() <= max_bytes,
        "local activation socket path exceeds Unix sun_path limit ({max_bytes} bytes): {}",
        path.display()
    );
    Ok(())
}
