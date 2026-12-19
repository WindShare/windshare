mod decision;
#[cfg(target_os = "macos")]
pub(super) mod macos;
#[cfg(any(target_os = "macos", test))]
mod termination;
#[cfg(target_os = "macos")]
pub(super) use termination::HostCleanup;

use super::{Runtime, session::Session};
use crate::{
    desktop::Desktop,
    localization::{Text, language},
};
pub(super) use decision::QuitCoordinator;
use decision::{Action, Confirmation, WindowRequest};
use gpui::{
    AsyncApp, Context, ForegroundExecutor, PromptButton, PromptLevel, Window, WindowHandle,
};
use std::rc::Rc;
use windshare_host::UnfinishedWork;

const CONFIRM_QUIT: usize = 1;

impl QuitCoordinator {
    fn dispatch(
        self: &Rc<Self>,
        window: WindowHandle<Desktop>,
        request: WindowRequest,
        cx: &mut AsyncApp,
    ) {
        let quit = self.clone();
        let generation = request.generation();
        let update = move |cx: &mut AsyncApp| {
            window.update(cx, |desktop, window, cx| {
                let Runtime::Native(session) = &desktop.runtime else {
                    return;
                };
                match request {
                    WindowRequest::Confirm(prompt) => {
                        let action =
                            quit.confirm(prompt, session.interaction_epoch, |generation| {
                                session.application.commit_shutdown(generation)
                            });
                        session.apply_quit(generation, action, window, cx);
                    }
                    #[cfg(any(target_os = "macos", test))]
                    WindowRequest::Menu(_) | WindowRequest::Native(_) => {
                        if matches!(request, WindowRequest::Native(_))
                            && *quit.native.borrow()
                                != termination::Termination::Requested(generation)
                        {
                            return;
                        }
                        desktop.request_quit_at(generation, window, cx);
                        #[cfg(target_os = "macos")]
                        if quit.pending().is_some() {
                            macos::reveal_confirmation(window, cx);
                        }
                    }
                }
            })
        };
        if let Err(error) = update(cx) {
            tracing::debug!(
                event = "desktop.quit_window_deferred",
                session = std::process::id(),
                ?request,
                %error
            );
            // AppKit can re-enter while GPUI holds the app borrow. One more
            // foreground turn gives it a chance to unwind without polling.
            let quit = self.clone();
            cx.spawn(async move |cx| {
                if let Err(error) = update(cx) {
                    tracing::warn!(
                        event = "desktop.quit_window_unavailable",
                        session = std::process::id(),
                        ?request,
                        %error
                    );
                    if quit.unavailable(request) {
                        quit.decline(generation, cx.foreground_executor());
                    }
                }
            })
            .detach();
        }
    }

    fn decline(self: &Rc<Self>, generation: u64, executor: &ForegroundExecutor) {
        tracing::info!(
            event = "desktop.quit_cancelled",
            session = std::process::id(),
            generation,
            pending = ?self.pending()
        );
        #[cfg(target_os = "macos")]
        self.cancel_native(generation, executor);
        #[cfg(not(target_os = "macos"))]
        let _ = executor;
    }

    fn dismiss(self: &Rc<Self>, prompt: Confirmation, executor: &ForegroundExecutor) {
        if self.cancel(prompt) {
            self.decline(prompt.generation, executor);
        }
    }

    pub(super) fn share_presented(self: &Rc<Self>, executor: &ForegroundExecutor) {
        if let Some(prompt) = self.pending() {
            self.dismiss(prompt, executor);
        }
    }
}

impl Desktop {
    pub fn request_quit(&self, window: &mut Window, cx: &mut Context<Self>) {
        let Runtime::Native(session) = &self.runtime else {
            window.remove_window();
            return;
        };
        self.request_quit_at(session.application.generation(), window, cx);
    }

    fn request_quit_at(&self, generation: u64, window: &mut Window, cx: &mut Context<Self>) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        // Include queued selections and setup even when their page isn't visible yet.
        let action = session.quit.request(
            generation,
            session.application.generation(),
            session.interaction_epoch,
            session.controller(cx).model().unfinished_work(),
            |generation| session.application.commit_shutdown(generation),
        );
        session.apply_quit(generation, action, window, cx);
    }
}

impl Session {
    fn apply_quit(
        &self,
        generation: u64,
        action: Action,
        window: &mut Window,
        cx: &mut Context<Desktop>,
    ) {
        match action {
            Action::Ignore => {}
            Action::Decline => self.quit.decline(generation, cx.foreground_executor()),
            Action::Prompt(prompt, work) => self.prompt_quit(prompt, work, window, cx),
            Action::Close => {
                self.host.update(cx, |host, cx| host.set_exiting(true, cx));
                tracing::info!(
                    event = "desktop.window_close_requested",
                    session = std::process::id(),
                    generation
                );
                window.remove_window();
            }
        }
    }

    fn prompt_quit(
        &self,
        prompt: Confirmation,
        work: UnfinishedWork,
        window: &mut Window,
        cx: &mut Context<Desktop>,
    ) {
        let generation = prompt.generation;
        tracing::info!(
            event = "desktop.quit_confirmation_opened",
            session = std::process::id(),
            generation,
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
        let quit = self.quit.clone();
        let window = WindowHandle::new(window.window_handle().window_id());
        cx.spawn(async move |_, cx| {
            let confirmed = answer.await == Ok(CONFIRM_QUIT);
            if quit.pending() != Some(prompt) {
                return;
            }
            tracing::info!(
                event = "desktop.quit_decision",
                session = std::process::id(),
                generation,
                confirmed
            );
            if !confirmed {
                quit.dismiss(prompt, cx.foreground_executor());
                return;
            }
            quit.dispatch(window, WindowRequest::Confirm(prompt), cx);
        })
        .detach();
    }
}
