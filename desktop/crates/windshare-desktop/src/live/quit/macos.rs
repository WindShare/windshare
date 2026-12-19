use super::{
    QuitCoordinator, WindowRequest,
    termination::{Completion, HostCleanup, Request, Termination},
};
use crate::{
    desktop::Desktop,
    live::{application::Application, dock::Dock},
    localization::{LanguageSettings, Text, language},
};
use gpui::{
    App, Context, ForegroundExecutor, FutureExt, KeyBinding, Menu, MenuItem, Window, WindowHandle,
};
use std::{rc::Rc, time::Duration};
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

pub(in crate::live) struct Registration {
    quit: Rc<QuitCoordinator>,
    application: Application,
    requests: async_channel::Receiver<()>,
}

impl Registration {
    pub(in crate::live) fn install(application: Application, quit: Rc<QuitCoordinator>) -> Self {
        let (wake, requests) = async_channel::bounded(1);
        let delegate = quit.clone();
        let owner = application.clone();
        if let Err(error) = termination::install(move || {
            let generation = owner.generation();
            let request = delegate.native.borrow_mut().request(generation);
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
                        *delegate.native.borrow_mut() = Termination::Running;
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
            quit,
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
        *self.quit.native.borrow_mut() = Termination::Running;
        let id = gpui::AnyWindowHandle::from(window).window_id();
        let quit = self.quit.clone();
        let application = self.application.clone();
        cx.on_window_closed(move |cx, closed| {
            if closed == id && quit.window_closed() {
                // Explicit quit mode keeps GPUI alive after unexpected native
                // destruction. Only this notification can start the join.
                application.begin_shutdown();
                join_host(quit.clone(), controller.clone(), dock.clone(), cx);
            }
        })
        .detach();
        cx.bind_keys([KeyBinding::new("cmd-q", Quit, None)]);
        let quit = self.quit.clone();
        cx.on_action(move |_: &Quit, cx| {
            let generation = self.application.generation();
            let quit = quit.clone();
            cx.spawn(async move |cx| {
                quit.dispatch(window, WindowRequest::Menu(generation), cx);
            })
            .detach();
        });
        update_menu(cx);
        cx.observe_global::<LanguageSettings>(update_menu).detach();
        cx.spawn(async move |cx| {
            while self.requests.recv().await.is_ok() {
                let Termination::Requested(generation) = *self.quit.native.borrow() else {
                    continue;
                };
                self.quit
                    .dispatch(window, WindowRequest::Native(generation), cx);
            }
        })
        .detach();
    }
}

impl QuitCoordinator {
    pub(super) fn cancel_native(self: &Rc<Self>, generation: u64, executor: &ForegroundExecutor) {
        if self.native.borrow_mut().cancel(generation) {
            let quit = self.clone();
            executor
                .spawn(async move {
                    if quit.native.borrow_mut().finish_cancel() {
                        termination::reply(false);
                    }
                })
                .detach();
        }
    }
}

fn update_menu(cx: &mut App) {
    cx.set_menus([
        Menu::new("WindShare").items([MenuItem::action(language(cx).text(Text::QuitNow), Quit)])
    ]);
}

pub(super) fn reveal_confirmation(window: &Window, cx: &Context<Desktop>) {
    let foreground = window.is_visible() && window.is_window_active();
    if windshare_activation::present_window(window, PresentTrigger::External(None), foreground)
        == PresentAction::FallbackActivate
    {
        window.activate_window();
        cx.activate(true);
    }
}

fn join_host(quit: Rc<QuitCoordinator>, controller: Controller, dock: Dock, cx: &App) {
    dock.begin_shutdown(language(cx));
    let background = cx.background_executor().clone();
    let join = background.spawn(async move { controller.join() });
    let app = cx.to_async();
    cx.foreground_executor()
        .spawn(async move {
            let session = std::process::id();
            let cleanup = HostCleanup::from(join.with_timeout(HOST_JOIN_LIMIT, &background).await);
            match &cleanup {
                HostCleanup::Clean => tracing::info!(event = "desktop.macos_host_joined", session),
                HostCleanup::Failed(windshare_host::HostFailure::AfterRelease(error)) => {
                    tracing::warn!(event = "desktop.macos_host_released_with_error", session, %error);
                }
                HostCleanup::Failed(error) => {
                    tracing::error!(event = "desktop.macos_host_join_failed", session, %error);
                }
                HostCleanup::TimedOut => tracing::error!(
                    event = "desktop.macos_host_join_timeout",
                    session,
                    limit_s = HOST_JOIN_LIMIT.as_secs()
                ),
            }
            dock.finish(cleanup).await;
            let completion = quit.native.borrow_mut().finish_join();
            match completion {
                Some(Completion::Reply) => termination::reply(true),
                Some(Completion::Quit) => app.update(|cx| cx.quit()),
                None => {}
            }
        })
        .detach();
}
