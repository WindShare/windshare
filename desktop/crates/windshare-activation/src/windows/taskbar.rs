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
}
