pub struct TaskbarIdentity {
    pub unpackaged_id: &'static str,
    pub display_name: &'static str,
}

impl TaskbarIdentity {
    /// Cargo builds outside the installer must not claim an installed channel's shortcuts.
    pub const INSTALLED: Option<Self> = match (
        option_env!("WINDSHARE_WINDOWS_APP_USER_MODEL_ID"),
        option_env!("WINDSHARE_WINDOWS_DISPLAY_NAME"),
    ) {
        (Some(unpackaged_id), Some(display_name)) => Some(Self {
            unpackaged_id,
            display_name,
        }),
        (None, None) => None,
        _ => panic!("Incomplete Windows taskbar identity"),
    };

    /// The launcher has no package manifest. Only the running payload can tell us
    /// whether Windows granted it the optional sparse package identity.
    ///
    /// # Errors
    /// Returns an error if the Shell rejects the process identity.
    pub fn associate_launcher(&self, child: &std::process::Child) -> windows::core::Result<()> {
        use std::os::windows::io::AsRawHandle;
        use windows::{
            Win32::{
                Foundation::HANDLE,
                Storage::Packaging::Appx::{
                    APPLICATION_USER_MODEL_ID_MAX_LENGTH, GetApplicationUserModelId,
                },
                UI::Shell::SetCurrentProcessExplicitAppUserModelID,
            },
            core::{HSTRING, PCWSTR, PWSTR},
        };

        let mut length = APPLICATION_USER_MODEL_ID_MAX_LENGTH + 1;
        let mut id = [0u16; APPLICATION_USER_MODEL_ID_MAX_LENGTH as usize + 1];
        // SAFETY: The borrowed child owns the handle and length covers the writable buffer.
        let status = unsafe {
            GetApplicationUserModelId(
                HANDLE(child.as_raw_handle()),
                &raw mut length,
                Some(PWSTR(id.as_mut_ptr())),
            )
        };
        let fallback;
        let value = if status.is_ok() {
            PCWSTR(id.as_ptr())
        } else {
            fallback = HSTRING::from(self.unpackaged_id);
            PCWSTR(fallback.as_ptr())
        };
        // SAFETY: Both sources are null-terminated and live through the call.
        unsafe { SetCurrentProcessExplicitAppUserModelID(value) }
    }
}
