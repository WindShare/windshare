use std::{
    fs, io,
    path::{Path, PathBuf},
};

const VERSIONS: &str = "versions";
const ACTIVE: &str = "windshare-active";

/// Resolve the installer's single published generation without enumerating old builds.
///
/// # Errors
/// Returns an error for an absent or invalid installation record.
pub fn active_payload(root: &Path) -> io::Result<PathBuf> {
    let name = fs::read_to_string(root.join(ACTIVE))?;
    if !valid_generation(&name) {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "Invalid WindShare installation",
        ));
    }
    Ok(root.join(VERSIONS).join(name))
}

fn valid_generation(name: &str) -> bool {
    let mut parts = name.split('-');
    let Some(version) = parts.next() else {
        return false;
    };
    version.split('.').count() == 4
        && version
            .split('.')
            .all(|n| n.bytes().all(|b| b.is_ascii_digit()) && n.parse::<u16>().is_ok())
        && parts
            .next()
            .is_some_and(|id| !id.is_empty() && id.bytes().all(|b| b.is_ascii_digit()))
        && matches!(parts.next(), Some("classic" | "manifest" | "msix" | "none"))
        && parts.next().is_none()
}

/// Explorer can retain an old COM object across several upgrades. Resolve at invocation
/// time and spawn the dispatcher directly because its pipe authenticates the child PID.
///
/// # Errors
/// Returns an error if the extension cannot locate the current installation.
pub fn shell_payload(module: &Path) -> io::Result<PathBuf> {
    let parent = module.parent().ok_or(io::ErrorKind::InvalidInput)?;
    if let Some(versions) = parent.parent()
        && versions.ends_with(VERSIONS)
        && parent
            .file_name()
            .and_then(|v| v.to_str())
            .is_some_and(valid_generation)
    {
        return active_payload(versions.parent().ok_or(io::ErrorKind::InvalidInput)?);
    }
    // Cargo builds can also be registered directly for local shell development.
    Ok(parent.to_path_buf())
}

#[cfg(test)]
#[path = "installation_tests.rs"]
mod tests;
