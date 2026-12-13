use std::{
    ffi::{OsStr, OsString},
    fs, io,
    os::windows::ffi::OsStringExt,
    path::{Path, PathBuf},
};

const VERSIONS: &str = "versions";
const GENERATION_MODES: [&str; 4] = ["classic", "manifest", "msix", "none"];
const ACTIVE: &str = "windshare-active";

pub const REPAIR_MESSAGE: &str = "Could not start WindShare. Run Setup to repair the installation.";

/// Only failures resolving or loading installed components are evidence for repair.
/// A sharing violation or denied access can also prevent a healthy build from starting.
pub fn needs_repair(error: &io::Error) -> bool {
    use windows::Win32::Foundation::{
        ERROR_BAD_EXE_FORMAT, ERROR_DLL_NOT_FOUND, ERROR_INVALID_DLL, ERROR_MOD_NOT_FOUND,
        ERROR_PROC_NOT_FOUND, WIN32_ERROR,
    };

    const BROKEN_BINARY: &[WIN32_ERROR] = &[
        ERROR_MOD_NOT_FOUND,
        ERROR_DLL_NOT_FOUND,
        ERROR_PROC_NOT_FOUND,
        ERROR_BAD_EXE_FORMAT,
        ERROR_INVALID_DLL,
    ];
    matches!(
        error.kind(),
        io::ErrorKind::NotFound | io::ErrorKind::InvalidData
    ) || error
        .raw_os_error()
        .is_some_and(|code| BROKEN_BINARY.contains(&WIN32_ERROR(code.cast_unsigned())))
}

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
    generation_mode(name).is_some_and(|mode| GENERATION_MODES.contains(&mode))
}

fn generation_mode(name: &str) -> Option<&str> {
    let (version, rest) = name.split_once('-')?;
    let (id, mode) = rest.split_once('-')?;
    (version.split('.').count() == 4
        && version.split('.').all(|n| {
            (n.len() == 1 || !n.starts_with('0'))
                && n.bytes().all(|b| b.is_ascii_digit())
                && n.parse::<u16>().is_ok()
        })
        && !id.is_empty()
        && id.bytes().all(|b| b.is_ascii_digit()))
    .then_some(mode)
}

/// An installed shell extension can stay mapped across publications. Share targets
/// also run under the package's versioned identity. Neither owns the network session.
fn installation_root(module: &Path) -> Option<&Path> {
    let directory = module.parent()?;
    let versions = directory.parent()?;
    // The loader can change ASCII casing. Only paths get this latitude, never
    // the installer's published selector.
    if !versions
        .file_name()?
        .eq_ignore_ascii_case(OsStr::new(VERSIONS))
    {
        return None;
    }
    let mode = generation_mode(directory.file_name()?.to_str()?)?;
    if !GENERATION_MODES
        .iter()
        .any(|known| mode.eq_ignore_ascii_case(known))
    {
        return None;
    }
    versions.parent()
}

pub enum EntryPoint {
    Runtime(PathBuf),
    ShareTarget { owner: PathBuf },
}

/// A selector commits a runtime independently of the installer's ownership
/// receipt. Losing the receipt must not stop an otherwise healthy installation.
///
/// # Errors
/// A broken installation must never fall back to loading an adjacent DLL.
pub fn entry_point(executable: &Path, diagnostic: bool) -> io::Result<EntryPoint> {
    let directory = executable.parent().ok_or(io::ErrorKind::InvalidInput)?;
    match active_payload(directory) {
        Ok(payload) => Ok(EntryPoint::Runtime(payload)),
        Err(error)
            if error.kind() == io::ErrorKind::NotFound
                && !directory.join("desktop.id").try_exists()? =>
        {
            // Both packaging and Setup have to probe an unpublished build.
            if diagnostic && directory.join("windshare-probe.exe").is_file() {
                Ok(EntryPoint::Runtime(directory.to_owned()))
            } else if !diagnostic && installation_root(executable).is_some() {
                Ok(EntryPoint::ShareTarget {
                    owner: application_executable(executable)?,
                })
            } else {
                Err(error)
            }
        }
        Err(error) => Err(error),
    }
}

/// Launch the owner directly. Explorer authenticates the dispatcher by child PID.
///
/// # Errors
/// Returns an error if the module has no directory or the installation was removed.
pub fn application_executable(module: &Path) -> io::Result<PathBuf> {
    let directory = if let Some(root) = installation_root(module) {
        active_payload(root)?;
        root
    } else {
        // Cargo builds register their extension beside the development binary.
        module.parent().ok_or(io::ErrorKind::InvalidInput)?
    };
    Ok(directory.join("windshare.exe"))
}

/// Share entry points can offer repair advice. Setup uses [`application_executable`]
/// directly because its diagnostics need the original OS status.
///
/// # Errors
/// Preserves the OS reason as the local fallback for temporary failures.
pub fn share_owner_executable(module: &Path) -> anyhow::Result<PathBuf> {
    application_executable(module).map_err(|error| {
        if needs_repair(&error) {
            anyhow::Error::new(error).context(REPAIR_MESSAGE)
        } else {
            error.into()
        }
    })
}

/// # Errors
/// Returns an error if neither the Explorer artwork nor the application icon is available.
pub fn shell_icon_resource(module: &Path) -> io::Result<OsString> {
    let directory = if let Some(root) = installation_root(module) {
        active_payload(root)?
    } else {
        module
            .parent()
            .ok_or(io::ErrorKind::InvalidInput)?
            .to_owned()
    };
    let icon = directory.join("windshare.ico");
    if icon.is_file() {
        return Ok(icon.into_os_string());
    }

    // The current launcher embeds its own icon, even when an older DLL serves the command.
    let launcher = directory.join("windshare.exe");
    if !launcher.is_file() {
        return Err(io::ErrorKind::NotFound.into());
    }
    let mut resource = launcher.into_os_string();
    resource.push(",0");
    Ok(resource)
}

/// Resolve the module containing this statically linked copy of the activation crate.
/// This pins dependent files to the same build, even if Setup changes the selector.
///
/// # Errors
/// Returns the Windows loader error if the module cannot be located.
pub fn module_path() -> windows::core::Result<PathBuf> {
    use windows::{
        Win32::{
            Foundation::HMODULE,
            System::LibraryLoader::{
                GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS,
                GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, GetModuleFileNameW,
                GetModuleHandleExW,
            },
        },
        core::PCWSTR,
    };
    const MAX_WINDOWS_PATH_UNITS: usize = 32_768;
    let mut module = HMODULE::default();
    // SAFETY: FROM_ADDRESS treats the function pointer as an address within this module,
    // not a string; UNCHANGED_REFCOUNT leaves ownership with the loader.
    unsafe {
        GetModuleHandleExW(
            GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS | GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,
            PCWSTR((module_path as *const ()).cast::<u16>()),
            &raw mut module,
        )?;
    }
    let mut buffer = vec![0; MAX_WINDOWS_PATH_UNITS];
    // SAFETY: the buffer is writable and the module handle belongs to this module.
    let length = unsafe { GetModuleFileNameW(Some(module), &mut buffer) } as usize;
    if length == 0 || length == buffer.len() {
        return Err(windows::core::Error::from_thread());
    }
    Ok(PathBuf::from(OsString::from_wide(&buffer[..length])))
}

#[cfg(test)]
#[path = "installation_tests.rs"]
mod tests;
