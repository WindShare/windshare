use super::termination::{Completion, Request, Termination};
use crate::{
    desktop::Desktop,
    live::{Runtime, application::Application, session::QuitState},
    localization::{LanguageSettings, Text, language},
};
use gpui::{App, Context, FutureExt, Global, KeyBinding, Menu, MenuItem, Window, WindowHandle};
use std::{cell::RefCell, rc::Rc, time::Duration};
use windshare_activation::{
    PresentAction, PresentTrigger,
    macos::termination::{self, Decision},
};
use windshare_host::Controller;

// Allow the engine's 20s task cleanup budget plus control and log teardown,
// without holding a logout or a new single-instance launch indefinitely.
const HOST_JOIN_LIMIT: Duration = Duration::from_secs(25);

#[derive(Clone, Debug, Default, PartialEq, Eq, gpui::Action)]
#[action(namespace = windshare)]
struct Quit;

#[derive(Clone, Default)]
struct AppTermination(Rc<RefCell<Termination>>);
impl Global for AppTermination {}

pub(in crate::live) struct Registration {
    state: AppTermination,
    requests: async_channel::Receiver<()>,
}

impl Registration {
    pub(in crate::live) fn install(application: Application) -> Result<Self, String> {
        let (wake, requests) = async_channel::bounded(1);
        let state = AppTermination::default();
        let delegate = state.clone();
        termination::install(move || {
            let generation = application.generation();
            let request = delegate.0.borrow_mut().request(generation);
            tracing::info!(
                event = "desktop.macos_quit_requested",
                session = std::process::id(),
                generation,
                ?request
            );
            match request {
                Request::Allow => Decision::Allow,
                Request::Defer => Decision::Defer,
                Request::Notify => {
                    // AppKit can enter during a GPUI update. Only wake the foreground
                    // task here, never re-enter GPUI while it holds the app borrow.
                    if matches!(
                        wake.try_send(()),
                        Err(async_channel::TrySendError::Closed(()))
                    ) {
                        delegate.0.borrow_mut().cancel(generation);
                        return Decision::Cancel;
                    }
                    Decision::Defer
                }
            }
        })
        .map_err(|error| error.to_string())?;
        Ok(Self { state, requests })
    }

    pub(in crate::live) fn bind(self, window: WindowHandle<Desktop>, cx: &mut App) {
        cx.set_global(self.state.clone());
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
                let Termination::Requested(generation) = *self.state.0.borrow() else {
                    continue;
                };
                let result = window.update(cx, |desktop, window, cx| {
                    desktop.request_quit_at(generation, window, cx);
                    reveal_confirmation(desktop, window, cx);
                });
                if result.is_err() && self.state.0.borrow_mut().cancel(generation) {
                    tracing::warn!(
                        event = "desktop.macos_quit_window_unavailable",
                        session = std::process::id(),
                        generation
                    );
                    termination::reply(false);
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
    if cx
        .global::<AppTermination>()
        .0
        .borrow_mut()
        .cancel(generation)
    {
        cx.foreground_executor()
            .spawn(async { termination::reply(false) })
            .detach();
    }
}

pub(super) fn join_host(controller: Controller, cx: &App) {
    let state = cx.global::<AppTermination>().clone();
    if !state.0.borrow_mut().begin_join() {
        return;
    }
    let background = cx.background_executor().clone();
    let join = background.spawn(async move { controller.join() });
    let app = cx.to_async();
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
            let completion = state.0.borrow_mut().finish_join();
            match completion {
                Some(Completion::Reply) => termination::reply(true),
                Some(Completion::Quit) => app.update(|cx| cx.quit()),
                None => {}
            }
        })
        .detach();
}
