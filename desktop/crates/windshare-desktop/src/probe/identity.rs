use std::{
    ffi::{OsStr, OsString},
    io,
    os::windows::{ffi::OsStringExt, io::AsRawHandle},
    path::Path,
    process::{Child, Command},
    time::Duration,
};
use windows::{
    Win32::{
        Foundation::{
            APPMODEL_ERROR_NO_PACKAGE, ERROR_INSUFFICIENT_BUFFER, ERROR_INVALID_DATA, HANDLE,
        },
        Storage::Packaging::Appx::{
            APPLICATION_USER_MODEL_ID_MAX_LENGTH, GetApplicationUserModelId, GetPackageFullName,
        },
    },
    core::PWSTR,
};

pub fn check(launcher: &Path, expected: &OsStr) -> io::Result<i32> {
    const TIMEOUT: Duration = Duration::from_secs(3);
    const CHECK_FAILED: i32 = 1;

    // The published launcher owns the windows. The probe and the retained
    // Explorer provider can both have a different package identity.
    let child = Command::new(launcher).arg("--identity-check").spawn()?;
    let identity = package_identity(&child);
    let status = super::wait_for_diagnostic(child, TIMEOUT)?;
    // The existing identity diagnostic fails for unpackaged processes. Only
    // Windows can distinguish that case from an actual diagnostic failure.
    Ok(match (identity?, status) {
        (None, CHECK_FAILED) => APPMODEL_ERROR_NO_PACKAGE.0.cast_signed(),
        (Some(actual), 0) if actual == expected => 0,
        _ => ERROR_INVALID_DATA.0.cast_signed(),
    })
}

fn package_identity(child: &Child) -> io::Result<Option<OsString>> {
    let handle = HANDLE(child.as_raw_handle());
    let mut length = 0;
    // SAFETY: The child owns the process handle. A null buffer requests the size.
    match unsafe { GetPackageFullName(handle, &raw mut length, None) } {
        APPMODEL_ERROR_NO_PACKAGE => return Ok(None),
        ERROR_INSUFFICIENT_BUFFER => {}
        error => return Err(io::Error::from_raw_os_error(error.0.cast_signed())),
    }

    let mut id = [0; APPLICATION_USER_MODEL_ID_MAX_LENGTH as usize];
    length = APPLICATION_USER_MODEL_ID_MAX_LENGTH;
    // SAFETY: The process handle remains live and the buffer holds length UTF-16 units.
    unsafe { GetApplicationUserModelId(handle, &raw mut length, Some(PWSTR(id.as_mut_ptr()))) }
        .ok()?;
    Ok(Some(OsString::from_wide(&id[..length as usize - 1])))
}
