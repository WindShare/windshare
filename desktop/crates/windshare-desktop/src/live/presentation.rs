use super::{
    Runtime,
    application::{Application, ForegroundRequest},
    session::QuitState,
};
use crate::{
    desktop::Desktop,
    flow_state::ShareRun,
    model::{Page, Share, ShareAge, ShareContents, ShareSource, ShareState},
    sharing::LinkDisclosure,
};
use gpui::{Context, Window};
use std::time::{Instant, SystemTime};
use windshare_ui::{Icon, Tone};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum ForegroundDisposition {
    Scheduled,
    Unchanged,
}

pub(super) const fn should_present_cold_start_window(
    foreground: ForegroundDisposition,
    needs_cold_start_presentation: bool,
) -> bool {
    matches!(foreground, ForegroundDisposition::Unchanged) && needs_cold_start_presentation
}

impl Desktop {
    pub fn observe_activations(application: Application, window: &Window, cx: &Context<Self>) {
        cx.spawn_in(window, async move |view, cx| {
            loop {
                application.changed().await;
                if view.update_in(cx, Self::consume_activations).is_err() {
                    break;
                }
            }
        })
        .detach();
    }

    /// Drains queued shares and external foreground requests.
    ///
    /// Reports whether foreground presentation was scheduled so callers can avoid
    /// issuing a competing fallback activation request.
    pub(super) fn consume_activations(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> ForegroundDisposition {
        let Runtime::Native(session) = &mut self.runtime else {
            return ForegroundDisposition::Unchanged;
        };
        let pending = session.application.drain_pending();
        if pending.is_empty() {
            return ForegroundDisposition::Unchanged;
        }
        for operation_id in pending.shares {
            self.present_native_operation(&operation_id, window, cx);
        }
        let Some(foreground) = pending.foreground else {
            return ForegroundDisposition::Unchanged;
        };
        Self::present_window_foreground(foreground, window, cx)
    }

    pub(super) fn present_cold_start_if_needed(
        foreground: ForegroundDisposition,
        window: &Window,
        cx: &mut Context<Self>,
    ) {
        if !should_present_cold_start_window(
            foreground,
            windshare_activation::needs_cold_start_presentation(),
        ) {
            return;
        }
        // Defer directly to `present_window` so Windows asserts `SetForegroundWindow`
        // and records `activation.window_presented` without falling back to GPUI's
        // `window.activate_window()` (which injects synthetic `SendInput(VK_MENU)`).
        window.defer(cx, |window, _| {
            let _ = windshare_activation::present_window(window, None);
        });
    }

    pub(super) fn window_is_foreground(window: &Window) -> bool {
        window.is_visible() && window.is_window_active()
    }

    pub(super) fn present_window_foreground(
        foreground: ForegroundRequest,
        window: &Window,
        cx: &mut Context<Self>,
    ) -> ForegroundDisposition {
        let token = foreground.into_token();
        // Always consume a compositor activation token (to end Wayland launch
        // feedback even if focused), but skip redundant tokenless activation
        // when the window is already visible and focused.
        if token.is_none() && Self::window_is_foreground(window) {
            tracing::debug!(event = "desktop.foreground_skipped_already_active");
            return ForegroundDisposition::Unchanged;
        }
        window.defer(cx, move |window, _| {
            if token.is_none() && Self::window_is_foreground(window) {
                tracing::debug!(event = "desktop.foreground_skipped_already_active_deferred");
                return;
            }
            if !windshare_activation::present_window(window, token.as_ref()) {
                window.activate_window();
            }
        });
        // Activates the `NSApplication` on macOS; GPUI's Windows and Linux backends
        // treat `App::activate` as a no-op.
        cx.activate(true);
        ForegroundDisposition::Scheduled
    }

    pub(super) fn present_native_operation(
        &mut self,
        operation_id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Option<usize> {
        let Runtime::Native(session) = &mut self.runtime else {
            return None;
        };
        let model = session.controller(cx).model();
        let operation = model.operations.iter().find(|op| op.id == operation_id)?;
        session.interaction_epoch += 1;
        let epoch = session.interaction_epoch;
        session.quit_state = QuitState::Running;
        session.error = None;
        if let Some(token) = self.picker.cancel() {
            tracing::info!(
                event = "desktop.picker_preempted",
                picker_token = token.as_u64(),
                epoch,
                operation = operation_id
            );
        }
        windshare_ui::dismiss_prompts(cx);
        let existing = self.shares.iter().position(|share| matches!(&share.source, ShareSource::Native { operation_id: id } if id == operation_id));
        let index = if let Some(index) = existing {
            index
        } else {
            let name = operation.paths.first().map_or_else(String::new, |path| {
                path.file_name()
                    .unwrap_or(path.as_os_str())
                    .to_string_lossy()
                    .into_owned()
            });
            let count = operation.paths.len();
            self.operation_sequence += 1;
            self.shares.insert(
                0,
                Share {
                    id: self.operation_sequence,
                    source: ShareSource::Native {
                        operation_id: operation_id.into(),
                    },
                    name: if count > 1 {
                        format!("{name} + {}", count - 1)
                    } else {
                        name
                    },
                    contents: ShareContents::Selected(count),
                    size: None,
                    age: ShareAge::CreatedAt(SystemTime::now()),
                    tone: Tone::Mint,
                    symbol: Icon::Folder,
                    omissions: None,
                    state: ShareState::Preparing { error: None },
                },
            );
            0
        };
        let has_account = super::projection::has_official_account(&model);
        let locally_stopping = model.is_operation_stopping(&operation.id);
        let share = &mut self.shares[index];
        super::projection::update_share(share, operation, has_account, locally_stopping);
        let id = share.id;
        let perch = self.intro_anchors.perch.get();
        let animation = cx
            .global::<crate::preferences::ShareAnimationSettings>()
            .choice;
        // Reopening an existing operation keeps its original run, so an
        // entrance that already played is not staged a second time.
        let run = *session
            .presentations
            .entry(operation_id.into())
            .or_insert_with(|| ShareRun::new(id, Instant::now(), perch, animation));
        self.link_disclosure = LinkDisclosure::Summary;
        self.navigate(Page::Share, window, cx);
        self.present_share(run, window, cx);
        cx.notify();
        Some(id)
    }
}
