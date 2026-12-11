use super::{Runtime, presentation::FallbackPresentation};
use crate::{
    desktop::Desktop,
    feedback::ErrorScope,
    localization::{Text, language},
};
#[cfg(not(windows))]
use gpui::PathPromptOptions;
use gpui::{Context, Window};
use std::path::PathBuf;
#[cfg(windows)]
use windshare_activation::IntentValidationError;
use windshare_activation::{EntrySource, ShareIntent};

#[cfg(windows)]
pub type NativePickerHandle = windshare_activation::windows::picker::Picker;
#[cfg(not(windows))]
pub type NativePickerHandle = ();

pub type NativePickerSlot = PickerSlot<NativePickerHandle>;

#[derive(Debug, PartialEq, Eq)]
enum PickerFailure {
    #[cfg(windows)]
    TooManyItems,
    Message(String),
}

type PickerResult = Result<Option<Vec<PathBuf>>, PickerFailure>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct PickerToken(u64);

impl PickerToken {
    pub const fn as_u64(self) -> u64 {
        self.0
    }
}

struct ActivePicker<H> {
    token: PickerToken,
    _handle: H,
}

/// Owns the single modal OS file/folder dialog attached to a desktop window.
///
/// Pairing occupancy with the OS cancellation handle makes it impossible to
/// drop a Windows dialog early in `--preview` mode or let a late callback from
/// a preempted dialog clear or drop a newer picker.
pub struct PickerSlot<H> {
    next_token: u64,
    active: Option<ActivePicker<H>>,
}

impl<H> PickerSlot<H> {
    pub const fn new() -> Self {
        Self {
            next_token: 0,
            active: None,
        }
    }

    #[cfg(test)]
    pub const fn is_active(&self) -> bool {
        self.active.is_some()
    }

    /// Starts a picker only while the slot is idle, atomically retaining its OS
    /// handle alongside a unique token.
    pub fn open<R, E>(
        &mut self,
        start: impl FnOnce() -> Result<(H, R), E>,
    ) -> Result<Option<(PickerToken, R)>, E> {
        if self.active.is_some() {
            return Ok(None);
        }
        let (handle, receiver) = start()?;
        self.next_token += 1;
        let token = PickerToken(self.next_token);
        self.active = Some(ActivePicker {
            token,
            _handle: handle,
        });
        Ok(Some((token, receiver)))
    }

    /// Releases the slot only when `token` still owns it, returning whether
    /// this completion may apply its outcome.
    pub fn finish(&mut self, token: PickerToken) -> bool {
        if self
            .active
            .as_ref()
            .is_some_and(|active| active.token == token)
        {
            self.active = None;
            true
        } else {
            false
        }
    }

    /// Preempts any active picker, dropping its OS handle so a modal dialog
    /// cannot block foreground presentation, and returns the invalidated token.
    pub fn cancel(&mut self) -> Option<PickerToken> {
        self.active.take().map(|active| active.token)
    }
}

impl<H> Default for PickerSlot<H> {
    fn default() -> Self {
        Self::new()
    }
}

#[derive(Clone, Copy, Debug)]
enum PickerKind {
    ShareFiles,
    ShareFolders,
    SaveDirectory,
}

const fn share_selection_still_current(
    opened_epoch: u64,
    current_epoch: u64,
    opened_generation: u64,
    current_generation: u64,
) -> bool {
    current_epoch == opened_epoch && current_generation == opened_generation
}

const fn save_directory_still_current(opened_epoch: Option<u64>, current_epoch: u64) -> bool {
    match opened_epoch {
        Some(expected) => current_epoch == expected,
        None => true,
    }
}

#[cfg(windows)]
fn open_platform_picker(
    kind: PickerKind,
    title: String,
    window: &Window,
    _cx: &Context<Desktop>,
) -> Result<
    (
        NativePickerHandle,
        impl Future<Output = PickerResult> + use<>,
    ),
    String,
> {
    use raw_window_handle::{HasWindowHandle, RawWindowHandle};
    use windshare_activation::windows::picker::{Picker, PickerError, PickerMode};

    let owner = match HasWindowHandle::window_handle(window).map(|handle| handle.as_raw()) {
        Ok(RawWindowHandle::Win32(handle)) => handle.hwnd.get(),
        _ => 0,
    };
    let mode = match kind {
        PickerKind::ShareFiles => PickerMode::ShareFiles,
        PickerKind::ShareFolders => PickerMode::ShareFolders,
        PickerKind::SaveDirectory => PickerMode::SaveDirectory,
    };
    let (picker, receiver) =
        Picker::start(owner, mode, title).map_err(|error| error.to_string())?;
    Ok((picker, async move {
        match receiver.recv().await {
            Ok(Ok(paths)) => Ok(paths),
            Ok(Err(PickerError::TooManyItems)) => Err(PickerFailure::TooManyItems),
            Ok(Err(PickerError::Dialog(message))) => Err(PickerFailure::Message(message)),
            Err(error) => Err(PickerFailure::Message(error.to_string())),
        }
    }))
}

#[cfg(not(windows))]
// Keep the same fallible signature as Windows `Picker::start`.
#[allow(clippy::unnecessary_wraps)]
fn open_platform_picker(
    kind: PickerKind,
    title: String,
    _window: &Window,
    cx: &Context<Desktop>,
) -> Result<
    (
        NativePickerHandle,
        impl Future<Output = PickerResult> + use<>,
    ),
    String,
> {
    let options = match kind {
        PickerKind::ShareFiles => PathPromptOptions {
            files: true,
            directories: false,
            multiple: true,
            prompt: Some(title.into()),
        },
        PickerKind::ShareFolders => PathPromptOptions {
            files: false,
            directories: true,
            multiple: true,
            prompt: Some(title.into()),
        },
        PickerKind::SaveDirectory => PathPromptOptions {
            files: false,
            directories: true,
            multiple: false,
            prompt: Some(title.into()),
        },
    };
    let selection = cx.prompt_for_paths(options);
    Ok(((), async move {
        selection
            .await
            .map_err(|error| PickerFailure::Message(error.to_string()))
            .and_then(|value| value.map_err(|error| PickerFailure::Message(error.to_string())))
    }))
}

impl Desktop {
    fn open_picker(
        &mut self,
        kind: PickerKind,
        title: String,
        window: &Window,
        cx: &mut Context<Self>,
    ) -> Option<(PickerToken, impl Future<Output = PickerResult> + use<>)> {
        match self
            .picker
            .open(|| open_platform_picker(kind, title, window, cx))
        {
            Ok(opened) => opened,
            Err(error) => {
                tracing::warn!(event = "desktop.picker_open_failed", ?kind, %error);
                let scope = match kind {
                    PickerKind::ShareFiles | PickerKind::ShareFolders => ErrorScope::Share,
                    PickerKind::SaveDirectory => ErrorScope::DownloadDirectory,
                };
                self.report_error(scope, "picker_open", error, cx);
                None
            }
        }
    }

    pub fn choose_native(&mut self, folders: bool, window: &Window, cx: &mut Context<Self>) {
        if self.runtime.selection_disabled(cx) || !matches!(self.runtime, Runtime::Native(_)) {
            return;
        }
        let kind = if folders {
            PickerKind::ShareFolders
        } else {
            PickerKind::ShareFiles
        };
        let title = language(cx)
            .text(if folders {
                Text::ChooseFolder
            } else {
                Text::ChooseFiles
            })
            .to_owned();
        let Some((token, selection)) = self.open_picker(kind, title, window, cx) else {
            return;
        };
        self.clear_error_for(ErrorScope::Share, "share_picker_opened", cx);
        let Runtime::Native(session) = &mut self.runtime else {
            self.picker.finish(token);
            return;
        };
        session.interaction_epoch += 1;
        let epoch = session.interaction_epoch;
        let generation = session.application.generation();
        tracing::info!(
            event = "desktop.selection_opened",
            folders,
            epoch,
            picker_token = token.as_u64()
        );
        cx.spawn_in(window, async move |view, cx| {
            let result = selection.await;
            let _ = view.update_in(cx, |this, window, cx| {
                this.finish_native_selection(token, epoch, generation, result, window, cx);
            });
        })
        .detach();
    }

    fn finish_native_selection(
        &mut self,
        token: PickerToken,
        epoch: u64,
        generation: u64,
        result: PickerResult,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !self.picker.finish(token) {
            tracing::debug!(
                event = "desktop.selection_stale_ignored",
                picker_token = token.as_u64(),
                epoch
            );
            return;
        }
        let Runtime::Native(session) = &mut self.runtime else {
            return;
        };
        if !share_selection_still_current(
            epoch,
            session.interaction_epoch,
            generation,
            session.application.generation(),
        ) {
            tracing::debug!(
                event = "desktop.selection_superseded_ignored",
                picker_token = token.as_u64(),
                epoch,
                current_epoch = session.interaction_epoch,
                generation,
                current_generation = session.application.generation()
            );
            return;
        }
        self.apply_native_selection_result(token, result, window, cx);
        cx.notify();
    }

    fn apply_native_selection_result(
        &mut self,
        token: PickerToken,
        result: PickerResult,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        match result {
            Ok(Some(paths)) if !paths.is_empty() => {
                self.submit_native_share(paths, EntrySource::Picker, window, cx);
            }
            Ok(_) => tracing::info!(
                event = "desktop.selection_cancelled",
                picker_token = token.as_u64()
            ),
            #[cfg(windows)]
            Err(PickerFailure::TooManyItems) => {
                tracing::warn!(
                    event = "desktop.selection_rejected",
                    picker_token = token.as_u64(),
                    reason = IntentValidationError::TooManyRoots.reason()
                );
                self.report_error(
                    ErrorScope::Share,
                    "share_picker",
                    IntentValidationError::TooManyRoots,
                    cx,
                );
            }
            Err(PickerFailure::Message(error)) => {
                tracing::warn!(
                    event = "desktop.selection_failed",
                    picker_token = token.as_u64(),
                    %error
                );
                self.report_error(ErrorScope::Share, "share_picker", error, cx);
            }
        }
    }

    pub fn choose_save_directory(&mut self, window: &Window, cx: &mut Context<Self>) {
        if self.runtime.selection_disabled(cx) {
            return;
        }
        let title = language(cx).text(Text::ChooseSaveFolder).to_owned();
        let Some((token, selection)) =
            self.open_picker(PickerKind::SaveDirectory, title, window, cx)
        else {
            return;
        };
        self.clear_error_for(
            ErrorScope::DownloadDirectory,
            "save_directory_picker_opened",
            cx,
        );
        let epoch = if let Runtime::Native(session) = &mut self.runtime {
            session.interaction_epoch += 1;
            Some(session.interaction_epoch)
        } else {
            None
        };
        tracing::info!(
            event = "desktop.save_directory_picker_opened",
            picker_token = token.as_u64(),
            ?epoch,
            preview = self.runtime.is_preview()
        );
        cx.spawn_in(window, async move |view, cx| {
            let result = selection.await;
            let _ = view.update_in(cx, |this, _, cx| {
                this.finish_save_directory_selection(token, epoch, result, cx);
            });
        })
        .detach();
    }

    fn finish_save_directory_selection(
        &mut self,
        token: PickerToken,
        epoch: Option<u64>,
        result: PickerResult,
        cx: &mut Context<Self>,
    ) {
        if !self.picker.finish(token) {
            tracing::debug!(
                event = "desktop.save_directory_picker_stale_ignored",
                picker_token = token.as_u64(),
                ?epoch
            );
            return;
        }
        if let Runtime::Native(session) = &self.runtime {
            // Interaction epoch guards against preemption that superseded the
            // modal dialog; unlike `choose_native`, an unrelated incoming share
            // generation does not discard a folder choice confirmed before
            // preemption cancelled the dialog.
            if !save_directory_still_current(epoch, session.interaction_epoch) {
                tracing::debug!(
                    event = "desktop.save_directory_picker_superseded_ignored",
                    picker_token = token.as_u64(),
                    ?epoch,
                    current_epoch = session.interaction_epoch
                );
                return;
            }
        }
        self.apply_save_directory_result(token, result, cx);
        cx.notify();
    }

    fn apply_save_directory_result(
        &mut self,
        token: PickerToken,
        result: PickerResult,
        cx: &mut Context<Self>,
    ) {
        match result {
            Ok(Some(paths)) => {
                if let Some(folder) = paths.into_iter().next() {
                    match crate::preferences::select_download_directory(&folder, cx) {
                        Ok(()) => {
                            self.clear_error_for(
                                ErrorScope::DownloadDirectory,
                                "download_directory_selected",
                                cx,
                            );
                            self.refresh_retained_receives(cx);
                        }
                        Err(error) => {
                            tracing::warn!(
                                event = "desktop.save_directory_picker_rejected",
                                picker_token = token.as_u64(),
                                %error,
                            );
                            self.report_download_directory_error(error, cx);
                        }
                    }
                }
            }
            Ok(None) => tracing::info!(
                event = "desktop.save_directory_picker_cancelled",
                picker_token = token.as_u64()
            ),
            #[cfg(windows)]
            Err(PickerFailure::TooManyItems) => {
                tracing::warn!(
                    event = "desktop.save_directory_picker_rejected",
                    picker_token = token.as_u64(),
                    reason = IntentValidationError::TooManyRoots.reason()
                );
                self.report_error(
                    ErrorScope::DownloadDirectory,
                    "save_directory_picker",
                    IntentValidationError::TooManyRoots,
                    cx,
                );
            }
            Err(PickerFailure::Message(error)) => {
                tracing::warn!(
                    event = "desktop.save_directory_picker_failed",
                    picker_token = token.as_u64(),
                    %error
                );
                self.report_error(
                    ErrorScope::DownloadDirectory,
                    "save_directory_picker",
                    error,
                    cx,
                );
            }
        }
    }

    pub fn submit_native_share(
        &mut self,
        paths: Vec<PathBuf>,
        source: EntrySource,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if paths.is_empty() || !matches!(self.runtime, Runtime::Native(_)) {
            return;
        }
        let intent = ShareIntent::new(source, paths);
        // Validate in-app selections before admission so oversized drops/picks surface
        // the same localized shell alert as Dock openURLs instead of switching pages
        // to a non-retryable failed share card.
        if let Err(error) = intent.validate() {
            tracing::warn!(
                event = "desktop.share_selection_rejected",
                session = std::process::id(),
                ?source,
                count = intent.roots.len(),
                reason = error.reason()
            );
            self.report_error(ErrorScope::Share, "share_selection", error, cx);
            return;
        }
        let submitted = {
            let Runtime::Native(session) = &self.runtime else {
                return;
            };
            session.application.submit_share(intent)
        };
        if let Err(error) = submitted {
            self.report_error(ErrorScope::Share, "share_submission", error, cx);
            return;
        }
        self.consume_activations_or_present(FallbackPresentation::InAppRecovery, window, cx);
    }

    pub fn repeat_native_share(
        &mut self,
        id: usize,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Option<usize> {
        if self.runtime.selection_disabled(cx) {
            return None;
        }
        let repeated = {
            let Runtime::Native(session) = &self.runtime else {
                return None;
            };
            let share = self.shares.iter().find(|share| share.id == id)?;
            let crate::model::ShareSource::Native { operation_id } = &share.source else {
                return None;
            };
            session.controller(cx).repeat(operation_id)
        };
        match repeated {
            Ok(operation_id) => self.present_native_operation(&operation_id, window, cx),
            Err(error) => {
                self.report_error(ErrorScope::Share, "share_repeat", error, cx);
                None
            }
        }
    }
}

#[cfg(test)]
#[path = "selection_tests.rs"]
mod tests;
