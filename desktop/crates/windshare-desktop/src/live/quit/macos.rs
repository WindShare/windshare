use super::termination::{Completion, Request, Termination};
use crate::{
    desktop::Desktop,
    live::{Runtime, application::Application, dock::Dock, session::QuitState},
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

struct AppTermination {
    phase: Rc<RefCell<Termination>>,
    application: Application,
    controller: Controller,
    dock: Dock,
}
impl Global for AppTermination {}

pub(in crate::live) struct Registration {
    phase: Rc<RefCell<Termination>>,
    application: Application,
    requests: async_channel::Receiver<()>,
}

impl Registration {
    pub(in crate::live) fn install(application: Application) -> Self {
        let (wake, requests) = async_channel::bounded(1);
        let phase = Rc::new(RefCell::new(Termination::Starting));
        let delegate = phase.clone();
        let owner = application.clone();
        if let Err(error) = termination::install(move || {
            let generation = owner.generation();
            let request = delegate.borrow_mut().request(generation);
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
                        *delegate.borrow_mut() = Termination::Running;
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
        Self {
            phase,
            application,
            requests,
        }
    }

    pub(in crate::live) fn bind(
        self,
        window: WindowHandle<Desktop>,
        controller: Controller,
        dock: Dock,
        cx: &mut App,
    ) {
        *self.phase.borrow_mut() = Termination::Running;
        cx.set_global(AppTermination {
            phase: self.phase.clone(),
            application: self.application,
            controller,
            dock,
        });
        let id = gpui::AnyWindowHandle::from(window).window_id();
        cx.on_window_closed(move |cx, closed| {
            if closed == id {
                window_closed(cx);
            }
        })
        .detach();
        cx.bind_keys([KeyBinding::new("cmd-q", Quit, None)]);
        cx.on_action(move |_: &Quit, cx| {
            cx.defer(move |cx| {
                if window
                    .update(cx, |desktop, window, cx| {
                        desktop.request_quit(window, cx);
                        reveal_confirmation(desktop, window, cx);
                    })
                    .is_err()
                {
                    window_closed(cx);
                }
            });
        });
        update_menu(cx);
        cx.observe_global::<LanguageSettings>(update_menu).detach();
        cx.spawn(async move |cx| {
            while self.requests.recv().await.is_ok() {
                let Termination::Requested(generation) = *self.phase.borrow() else {
                    continue;
                };
                let result = window.update(cx, |desktop, window, cx| {
                    desktop.request_quit_at(generation, window, cx);
                    reveal_confirmation(desktop, window, cx);
                });
                if result.is_err() {
                    cx.update(window_closed);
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
    let phase = cx.global::<AppTermination>().phase.clone();
    if phase.borrow_mut().cancel(generation) {
        cx.foreground_executor()
            .spawn(async move {
                if phase.borrow_mut().finish_cancel() {
                    termination::reply(false);
                }
            })
            .detach();
    }
}

// Explicit quit mode keeps GPUI alive without a window. Even an unexpected
// native close must seal admission and settle any outstanding AppKit reply.
pub(super) fn window_closed(cx: &mut App) {
    let state = cx.global::<AppTermination>();
    let phase = state.phase.clone();
    if !phase.borrow_mut().window_closed() {
        return;
    }
    state.application.begin_shutdown();
    let controller = state.controller.clone();
    let dock = state.dock.clone();
    dock.begin_shutdown(language(cx).dock_handoff_unconfirmed());
    let background = cx.background_executor().clone();
    let join = background.spawn(async move { controller.join() });
    let app = cx.to_async();
    cx.foreground_executor()
        .spawn(async move {
            let session = std::process::id();
            let joined = join.with_timeout(HOST_JOIN_LIMIT, &background).await;
            match &joined {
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
            dock.finish(joined.is_ok(), &background).await;
            let completion = phase.borrow_mut().finish_join();
            match completion {
                Some(Completion::Reply) => termination::reply(true),
                Some(Completion::Quit) => app.update(|cx| cx.quit()),
                None => {}
            }
        })
        .detach();
}
