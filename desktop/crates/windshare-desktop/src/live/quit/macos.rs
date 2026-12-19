use super::{
    handoffs::Handoffs,
    termination::{Completion, Request, Termination},
};
use crate::{
    desktop::Desktop,
    live::{
        ActivationError, Runtime, SubmissionError, application::Application,
        handle_macos_open_urls_result, session::QuitState,
    },
    localization::{LanguageSettings, Text, language},
};
use gpui::{App, Context, FutureExt, Global, KeyBinding, Menu, MenuItem, Window, WindowHandle};
use std::{cell::RefCell, rc::Rc, time::Duration};
use windshare_activation::{
    PresentAction, PresentTrigger,
    macos::{
        self, DockRequest,
        termination::{self, Decision},
    },
};
use windshare_host::Controller;

// Allow the engine's 20s task cleanup budget plus control and log teardown,
// without holding a logout or a new single-instance launch indefinitely.
const HOST_JOIN_LIMIT: Duration = Duration::from_secs(25);

#[derive(Clone, Debug, Default, PartialEq, Eq, gpui::Action)]
#[action(namespace = windshare)]
struct Quit;

#[derive(Clone, Default)]
pub(super) struct AppTermination {
    phase: Rc<RefCell<Termination>>,
    handoffs: Rc<Handoffs<gpui::Task<Result<(), ActivationError>>>>,
}
impl Global for AppTermination {}

impl AppTermination {
    pub(super) fn window_unavailable(&self, generation: u64) {
        tracing::warn!(
            event = "desktop.macos_quit_window_unavailable",
            session = std::process::id(),
            generation
        );
        if self.phase.borrow_mut().cancel(generation) {
            self.reply_cancel();
        }
    }

    fn reply_cancel(&self) {
        if self.phase.borrow_mut().finish_cancel() {
            termination::reply(false);
        }
    }
}

pub(in crate::live) struct Registration {
    state: AppTermination,
    requests: async_channel::Receiver<()>,
}

impl Registration {
    pub(in crate::live) fn install(application: Application) -> Self {
        let (wake, requests) = async_channel::bounded(1);
        let state = AppTermination::default();
        let delegate = state.clone();
        if let Err(error) = termination::install(move || {
            let generation = application.generation();
            let request = delegate.phase.borrow_mut().request(generation);
            tracing::info!(
                event = "desktop.macos_quit_requested",
                session = std::process::id(),
                generation,
                ?request
            );
            match request {
                Request::Cancel => Decision::Cancel,
                Request::Allow => Decision::Allow,
                Request::Defer => Decision::Defer,
                Request::Notify => {
                    // AppKit can enter during a GPUI update. Only wake the foreground
                    // task here, never re-enter GPUI while it holds the app borrow.
                    if matches!(
                        wake.try_send(()),
                        Err(async_channel::TrySendError::Closed(()))
                    ) {
                        *delegate.phase.borrow_mut() = Termination::Running;
                        return Decision::Cancel;
                    }
                    Decision::Defer
                }
            }
        }) {
            // The package smoke check enforces this GPUI contract. Keep the
            // window, menu and keyboard quit paths usable if it drifts at runtime.
            tracing::error!(
                event = "desktop.macos_native_quit_unavailable",
                session = std::process::id(),
                %error
            );
        }
        Self { state, requests }
    }

    pub(in crate::live) fn register_activations(
        &self,
        app: &gpui::Application,
        application: &Application,
        compact: bool,
    ) {
        let open = application.clone();
        let state = self.state.clone();
        let background = app.background_executor();
        app.on_open_urls(move |urls| {
            if matches!(*state.phase.borrow(), Termination::Joining(_)) {
                state
                    .handoffs
                    .submit(DockRequest::OpenUrls(urls), |request| {
                        launch(&background, request, compact)
                    });
            } else {
                handle_macos_open_urls_result(&open, macos::parse_open_urls(&urls), urls.len());
            }
        });
        let reopen = application.clone();
        let handoffs = self.state.handoffs.clone();
        app.on_reopen(move |cx| match reopen.reopen() {
            Ok(()) => {}
            Err(SubmissionError::ApplicationClosing) => {
                handoffs.submit(DockRequest::Reopen, |request| {
                    launch(cx.background_executor(), request, compact)
                });
            }
            Err(error) => tracing::warn!(
                event = "activation.macos_reopen_rejected",
                reason = error.reason()
            ),
        });
    }

    pub(in crate::live) fn bind(self, window: WindowHandle<Desktop>, cx: &mut App) {
        *self.state.phase.borrow_mut() = Termination::Running;
        cx.set_global(self.state.clone());
        let id = gpui::AnyWindowHandle::from(window).window_id();
        cx.on_window_closed(move |cx, closed| {
            if closed == id {
                // A native window can disappear without completing its prompt.
                let phase = *cx.global::<AppTermination>().phase.borrow();
                if let Termination::Requested(generation) = phase {
                    cancel(generation, cx);
                }
            }
        })
        .detach();
        cx.bind_keys([KeyBinding::new("cmd-q", Quit, None)]);
        cx.on_action(move |_: &Quit, cx| {
            cx.defer(move |cx| {
                let _ = window.update(cx, |desktop, window, cx| {
                    desktop.request_quit(window, cx);
                    reveal_confirmation(desktop, window, cx);
                });
            });
        });
        update_menu(cx);
        cx.observe_global::<LanguageSettings>(update_menu).detach();
        cx.spawn(async move |cx| {
            while self.requests.recv().await.is_ok() {
                let Termination::Requested(generation) = *self.state.phase.borrow() else {
                    continue;
                };
                let result = window.update(cx, |desktop, window, cx| {
                    desktop.request_quit_at(generation, window, cx);
                    reveal_confirmation(desktop, window, cx);
                });
                if result.is_err() {
                    self.state.window_unavailable(generation);
                }
            }
        })
        .detach();
    }
}

fn update_menu(cx: &mut App) {
    cx.set_menus([
        Menu::new("WindShare").items([MenuItem::action(language(cx).text(Text::QuitNow), Quit)])
    ]);
}

fn reveal_confirmation(desktop: &Desktop, window: &Window, cx: &Context<Desktop>) {
    let Runtime::Native(session) = &desktop.runtime else {
        return;
    };
    if !matches!(session.quit_state, QuitState::Confirming { .. }) {
        return;
    }
    let foreground = window.is_visible() && window.is_window_active();
    if windshare_activation::present_window(window, PresentTrigger::External(None), foreground)
        == PresentAction::FallbackActivate
    {
        window.activate_window();
        cx.activate(true);
    }
}

pub(super) fn cancel(generation: u64, cx: &App) {
    let state = cx.global::<AppTermination>().clone();
    if state.phase.borrow_mut().cancel(generation) {
        cx.foreground_executor()
            .spawn(async move { state.reply_cancel() })
            .detach();
    }
}

fn launch(
    background: &gpui::BackgroundExecutor,
    request: DockRequest,
    compact: bool,
) -> gpui::Task<Result<(), ActivationError>> {
    background.spawn(async move {
        let session = std::process::id();
        let count = match &request {
            DockRequest::Reopen => 0,
            DockRequest::OpenUrls(urls) => urls.len(),
        };
        macos::handoff_during_shutdown(&request, compact).map_err(|error| {
            tracing::warn!(event = "activation.macos_handoff_failed", session, count, %error);
            error
                .downcast_ref::<macos::SelectionUrlError>()
                .copied()
                .map_or(
                    ActivationError::Submission(SubmissionError::ApplicationClosing),
                    ActivationError::SelectionUrl,
                )
        })?;
        tracing::info!(event = "activation.macos_handoff_launched", session, count);
        Ok(())
    })
}

pub(super) fn join_host(controller: Controller, cx: &App) {
    let state = cx.global::<AppTermination>().clone();
    if !state.phase.borrow_mut().begin_join() {
        return;
    }
    let background = cx.background_executor().clone();
    let join = background.spawn(async move { controller.join() });
    let app = cx.to_async();
    let locale = language(cx);
    // This task must outlive the window. AppKit's terminate: normally exits the
    // process without unwinding app.run(), even on a window-initiated quit.
    cx.foreground_executor()
        .spawn(async move {
            let session = std::process::id();
            match join.with_timeout(HOST_JOIN_LIMIT, &background).await {
                Ok(Ok(())) => tracing::info!(event = "desktop.macos_host_joined", session),
                Ok(Err(error)) => {
                    tracing::error!(event = "desktop.macos_host_join_failed", session, %error);
                }
                Err(_) => tracing::error!(
                    event = "desktop.macos_host_join_timeout",
                    session,
                    limit_s = HOST_JOIN_LIMIT.as_secs()
                ),
            }
            let handoffs = &state.handoffs;
            if let Some(first) = handoffs.next() {
                let closing = ActivationError::Submission(SubmissionError::ApplicationClosing);
                // AppKit can deliver more files while we await a launch. One
                // shared deadline covers them all, and idle quits never wait.
                let drain = async {
                    let mut pending = Some(first);
                    while let Some(launch) = pending {
                        if let Err(error) = launch.await {
                            handoffs.reject(error);
                        }
                        pending = handoffs.next();
                    }
                };
                if drain
                    .with_timeout(macos::HANDOFF_LIMIT, &background)
                    .await
                    .is_err()
                {
                    handoffs.reject(closing);
                }
            }
            if let Some(error) = handoffs.failure() {
                windshare_activation::show_failure_before_exit(
                    &locale.error_message(&error.into()),
                );
            }
            let completion = state.phase.borrow_mut().finish_join();
            match completion {
                Some(Completion::Reply) => termination::reply(true),
                Some(Completion::Quit) => app.update(|cx| cx.quit()),
                None => {}
            }
        })
        .detach();
}
