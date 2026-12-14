use super::handles::wide;
use std::{
    ffi::OsString,
    os::windows::ffi::OsStringExt,
    path::PathBuf,
    sync::{Arc, Mutex},
};
use windows::{
    Win32::{
        Foundation::{ERROR_CANCELLED, HWND, LPARAM, WPARAM},
        System::Com::{CLSCTX_INPROC_SERVER, CoCreateInstance, CoTaskMemFree},
        UI::{
            Shell::{
                FOS_ALLOWMULTISELECT, FOS_FORCEFILESYSTEM, FOS_PICKFOLDERS, FileOpenDialog,
                IFileOpenDialog, SIGDN_FILESYSPATH,
            },
            WindowsAndMessaging::PostMessageW,
        },
    },
    core::{Interface, PCWSTR},
};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PickerMode {
    ShareFiles,
    ShareFolders,
    SaveDirectory,
}

#[derive(Default)]
pub(super) struct State {
    pub id: crate::IntentId,
    pub window: Option<isize>,
    pub cancelled: bool,
    pub completed: bool,
}
pub struct Picker {
    state: Arc<Mutex<State>>,
}
/// Categorized failure from the native Windows file/folder dialog.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum PickerError {
    TooManyItems,
    Dialog(String),
}

impl std::fmt::Display for PickerError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::TooManyItems => crate::IntentValidationError::TooManyRoots.fmt(formatter),
            Self::Dialog(message) => formatter.write_str(message),
        }
    }
}

impl std::error::Error for PickerError {}

impl From<windows::core::Error> for PickerError {
    fn from(error: windows::core::Error) -> Self {
        Self::Dialog(error.to_string())
    }
}

impl From<anyhow::Error> for PickerError {
    fn from(error: anyhow::Error) -> Self {
        Self::Dialog(error.to_string())
    }
}

pub type PickerResult = Result<Option<Vec<PathBuf>>, PickerError>;

impl Picker {
    /// # Errors
    /// Returns a native dialog thread creation failure.
    /// # Panics
    /// The worker panics if its dialog state mutex is poisoned.
    pub fn start(
        owner: isize,
        mode: PickerMode,
        title: String,
    ) -> std::io::Result<(Self, async_channel::Receiver<PickerResult>)> {
        let state = Arc::new(Mutex::new(State::default()));
        let dialog_state = state.clone();
        let (sender, receiver) = async_channel::bounded(1);
        std::thread::Builder::new()
            .name("windshare-picker".into())
            .spawn(move || {
                let result = choose(owner, mode, &title, &dialog_state);
                {
                    let mut state = dialog_state.lock().expect("picker state");
                    state.window = None;
                    state.completed = true;
                }
                let _ = sender.send_blocking(result);
            })?;
        Ok((Self { state }, receiver))
    }
}

impl Drop for Picker {
    fn drop(&mut self) {
        let mut state = self.state.lock().expect("picker state");
        if state.completed {
            return;
        }
        state.cancelled = true;
        tracing::info!(event = "activation.picker_cancel_requested", picker_id = %state.id, window = ?state.window);
        if let Some(window) = state.window {
            // SAFETY: only the owned cancellation window is targeted, while the
            // state lock prevents racing destruction and handle reuse.
            unsafe {
                let _ = PostMessageW(
                    Some(HWND(window as *mut _)),
                    super::picker_cancel::CANCEL,
                    WPARAM(0),
                    LPARAM(0),
                );
            }
        }
    }
}

fn choose(owner: isize, mode: PickerMode, title: &str, state: &Arc<Mutex<State>>) -> PickerResult {
    let _apartment =
        super::handles::Apartment::new(windows::Win32::System::WinRT::RO_INIT_SINGLETHREADED)?;
    // SAFETY: FileOpenDialog is an OS COM class; all access remains on this STA.
    let dialog: IFileOpenDialog =
        unsafe { CoCreateInstance(&FileOpenDialog, None, CLSCTX_INPROC_SERVER)? };
    let _cancellation = super::picker_cancel::Cancellation::new(dialog.cast()?, state.clone())?;
    let title = wide(title);
    // SAFETY: the dialog and cancellation window remain alive through Show.
    unsafe {
        let options = match mode {
            PickerMode::ShareFiles => FOS_FORCEFILESYSTEM | FOS_ALLOWMULTISELECT,
            PickerMode::ShareFolders => {
                FOS_FORCEFILESYSTEM | FOS_ALLOWMULTISELECT | FOS_PICKFOLDERS
            }
            PickerMode::SaveDirectory => FOS_FORCEFILESYSTEM | FOS_PICKFOLDERS,
        };
        dialog.SetOptions(options)?;
        dialog.SetTitle(PCWSTR(title.as_ptr()))?;
        if state.lock().expect("picker state").cancelled {
            return Ok(None);
        }
        let events: windows::Win32::UI::Shell::IFileDialogEvents =
            super::picker_events::Events(state.clone()).into();
        let cookie = dialog.Advise(&events)?;
        let id = state.lock().expect("picker state").id;
        tracing::info!(event = "activation.picker_showing", picker_id = %id);
        let result = dialog.Show(Some(HWND(owner as *mut _)));
        let _ = dialog.Unadvise(cookie);
        tracing::info!(event = "activation.picker_closed", picker_id = %id, result = ?result);
        if result
            .as_ref()
            .is_err_and(|error| error.code() == ERROR_CANCELLED.to_hresult())
        {
            return Ok(None);
        }
        result?;
        let items = dialog.GetResults()?;
        let count = items.GetCount()?;
        if count as usize > crate::MAX_SELECTED_ROOTS {
            return Err(PickerError::TooManyItems);
        }
        let mut paths = Vec::with_capacity(count as usize);
        for index in 0..count {
            let text = items.GetItemAt(index)?.GetDisplayName(SIGDN_FILESYSPATH)?;
            paths.push(PathBuf::from(OsString::from_wide(text.as_wide())));
            CoTaskMemFree(Some(text.0.cast()));
        }
        Ok(Some(paths))
    }
}
