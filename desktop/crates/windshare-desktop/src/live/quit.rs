#[cfg(any(target_os = "macos", test))]
mod handoffs;
#[cfg(target_os = "macos")]
pub(super) mod macos;
#[cfg(any(target_os = "macos", test))]
mod termination;

use super::{
    Runtime,
    session::{QuitState, Session},
};
use crate::{
    desktop::Desktop,
    localization::{Text, language},
};
use gpui::{Context, PromptButton, PromptLevel, Window};

const CONFIRM_QUIT: usize = 1;

impl Session {
    pub(super) fn cancel_quit(&mut self, generation: u64, cx: &mut Context<Desktop>) {
        self.quit_state = QuitState::Running;
        tracing::info!(
            event = "desktop.quit_cancelled",
            session = std::process::id(),
            generation
        );
        #[cfg(target_os = "macos")]
        macos::cancel(generation, cx);
        cx.notify();
    }
}

impl Desktop {
    fn quit(&mut self, generation: u64, window: &mut Window, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &mut self.runtime {
            if !session.application.commit_shutdown(generation) {
                session.cancel_quit(generation, cx);
                return;
            }
            session.quit_state = QuitState::Exiting;
            session
                .host
                .update(cx, |host, cx| host.set_exiting(true, cx));
            #[cfg(target_os = "macos")]
            macos::join_host(session.controller(cx).clone(), cx);
        }
        tracing::info!(
            event = "desktop.window_close_requested",
            session = std::process::id()
        );
        // Keep the event loop alive for queued Windows destruction. On macOS
        // the independent join task owns termination after the window disappears.
        window.remove_window();
    }

    pub fn request_quit(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let Runtime::Native(session) = &mut self.runtime else {
            self.quit(0, window, cx);
            return;
        };
        let generation = session.application.generation();
        self.request_quit_at(generation, window, cx);
    }

    fn request_quit_at(&mut self, generation: u64, window: &mut Window, cx: &mut Context<Self>) {
        let Runtime::Native(session) = &mut self.runtime else {
            return;
        };
        // A native request can race both IPC admission and presentation of the
        // newly admitted share. Never attach it to a different generation's prompt.
        if generation != session.application.generation()
            || matches!(session.quit_state, QuitState::Confirming { generation: prior } if prior != generation)
        {
            #[cfg(target_os = "macos")]
            macos::cancel(generation, cx);
            return;
        }
        if session.quit_state != QuitState::Running {
            return;
        }
        // Read application ownership, including queued selections and setup,
        // rather than the currently visible page or a possibly stale projection.
        let work = session.controller(cx).model().unfinished_work();
        if work.is_empty() {
            self.quit(generation, window, cx);
            return;
        }
        let confirmation = QuitState::Confirming { generation };
        session.quit_state = confirmation;
        let epoch = session.interaction_epoch;
        tracing::info!(
            event = "desktop.quit_confirmation_opened",
            session = std::process::id(),
            has_shares = work.has_shares(),
            has_receives = work.has_receives(),
            has_setup = work.has_setup(),
            has_account = work.has_account(),
        );
        let locale = language(cx);
        // Non-empty work without active shares or receives represents in-flight
        // setup or account work; preserve transfer-specific copy for transfer paths.
        let (detail, confirm_label) = match (work.has_shares(), work.has_receives()) {
            (true, true) => (Text::QuitWithBothDetail, Text::QuitNow),
            (true, false) => (Text::QuitWithSharesDetail, Text::QuitAndStopShares),
            (false, true) => (Text::QuitWithReceivesDetail, Text::QuitNow),
            (false, false) => (Text::QuitWithPendingWorkDetail, Text::QuitNow),
        };
        let answer = window.prompt(
            PromptLevel::Warning,
            locale.text(Text::QuitTitle),
            Some(locale.text(detail)),
            &[
                PromptButton::Cancel(locale.text(Text::KeepRunning).into()),
                PromptButton::Other(locale.text(confirm_label).into()),
            ],
            cx,
        );
        #[cfg(target_os = "macos")]
        let termination = cx.global::<macos::AppTermination>().clone();
        cx.spawn_in(window, async move |view, cx| {
            let confirmed = answer.await == Ok(CONFIRM_QUIT);
            if let Err(error) = view.update_in(cx, |this, window, cx| {
                let Runtime::Native(session) = &mut this.runtime else {
                    return;
                };
                if session.quit_state != confirmation {
                    return;
                }
                let confirmed = confirmed && session.interaction_epoch == epoch;
                tracing::info!(
                    event = "desktop.quit_decision",
                    session = std::process::id(),
                    confirmed
                );
                if confirmed {
                    this.quit(generation, window, cx);
                } else {
                    session.cancel_quit(generation, cx);
                }
            }) {
                tracing::warn!(
                    event = "desktop.quit_confirmation_unavailable",
                    session = std::process::id(),
                    generation,
                    %error
                );
                #[cfg(target_os = "macos")]
                termination.window_unavailable(generation);
            }
        })
        .detach();
    }
}
