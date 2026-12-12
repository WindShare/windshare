mod application;
mod blocking;
mod host_store;
mod presentation;
mod projection;
mod quit;
mod selection;
mod session;

pub use host_store::{HostChange, HostStore, host_share_running, host_share_state};
pub use selection::NativePickerSlot;
pub use session::{PREVIEW_DEFAULT_FRONTEND, Runtime};

use crate::desktop::Desktop;
use gpui::{AppContext, Bounds, TitlebarOptions, WindowBounds, WindowOptions, px, size};
#[cfg(windows)]
use windshare_activation::windows::TaskbarIdentity;
use windshare_activation::{Activation, ActivationToken, InstanceOwner, Scope};
use windshare_host::Controller;

#[cfg(test)]
#[path = "mod_tests.rs"]
mod tests;

#[derive(Debug, PartialEq, Eq)]
pub enum RunError {
    Launch(String),
    Shutdown(String),
}

pub fn run(activation: Activation, compact: bool) -> Result<(), RunError> {
    let scope = Scope::current().map_err(|error| RunError::Launch(error.to_string()))?;
    run_in_scope(
        scope,
        activation,
        windshare_activation::startup_activation_token(),
        compact,
    )
}

pub fn run_in_scope(
    scope: Scope,
    activation: Activation,
    activation_token: Option<ActivationToken>,
    compact: bool,
) -> Result<(), RunError> {
    run_or_forward(
        scope,
        activation,
        activation_token,
        Scope::elect,
        |scope, activation, token| {
            let executable = std::env::current_exe().map_err(|error| error.to_string())?;
            windshare_activation::deliver(scope, activation, token, &executable)
                .map_err(|error| error.to_string())
        },
        |scope, owner, activation, token| {
            run_owner(scope, owner, activation, token.as_ref(), compact)
        },
    )
}

fn run_or_forward<S, Owner, ElectErr, ForwardErr, Elect, Forward, RunOwner>(
    scope: S,
    activation: Activation,
    activation_token: Option<ActivationToken>,
    elect: Elect,
    forward: Forward,
    run_owner: RunOwner,
) -> Result<(), RunError>
where
    ElectErr: std::fmt::Display,
    ForwardErr: std::fmt::Display,
    Elect: FnOnce(&S) -> Result<Option<Owner>, ElectErr>,
    Forward: FnOnce(&S, &Activation, Option<ActivationToken>) -> Result<(), ForwardErr>,
    RunOwner: FnOnce(S, Owner, Activation, Option<ActivationToken>) -> Result<(), RunError>,
{
    let Some(owner) = elect(&scope).map_err(|error| RunError::Launch(error.to_string()))? else {
        tracing::info!(
            event = "activation.forwarding_to_existing_owner",
            source = ?activation.source(),
            has_token = activation_token.is_some()
        );
        return forward(&scope, &activation, activation_token)
            .map_err(|error| RunError::Launch(error.to_string()));
    };
    tracing::info!(
        event = "activation.claimed_in_place_owner",
        source = ?activation.source(),
        has_token = activation_token.is_some()
    );
    run_owner(scope, owner, activation, activation_token)
}

// On Linux this configures `GraphicalEnvironment` for Wayland startup activation;
// keep a uniform non-const helper across platforms.
#[allow(clippy::missing_const_for_fn)]
fn apply_startup_activation_token(
    app: gpui::Application,
    activation_token: Option<&ActivationToken>,
) -> gpui::Application {
    #[cfg(target_os = "linux")]
    if let Some(token) = activation_token {
        // `--dispatch` strips `XDG_ACTIVATION_TOKEN` from the child's environment
        // and carries the fresh compositor token in the handoff envelope. Passing it
        // via `GraphicalEnvironment` lets GPUI consume it on initial Wayland window
        // creation without mutating process-wide environment variables.
        let mut environment = gpui::GraphicalEnvironment::detect();
        environment.activation_token = Some(token.as_str().to_owned());
        return app.with_windowing(gpui::WindowingRequest::Windowed(environment));
    }
    #[cfg(not(target_os = "linux"))]
    let _ = activation_token;
    app
}

fn run_owner(
    scope: Scope,
    _owner: InstanceOwner,
    activation: Activation,
    activation_token: Option<&ActivationToken>,
    compact: bool,
) -> Result<(), RunError> {
    let application = application::Application::new();
    let _server = {
        let receiver = application.clone();
        windshare_activation::Server::start(scope, move |request| receiver.receive(request))
            .map_err(|error| RunError::Launch(error.to_string()))?
    };
    let controller = Controller::start().map_err(|error| RunError::Launch(error.to_string()))?;
    application.start(controller.clone());
    // Cold-start `ShowWindow` opens the initial window directly via `cx.open_window`
    // (which also consumes Wayland's `XDG_ACTIVATION_TOKEN` on Linux). Only an
    // initial share selection needs admission before the window opens.
    if let Activation::ShareSelection(intent) = activation
        && let Err(error) = application.submit_share(intent)
    {
        application.begin_shutdown();
        let _ = controller.join();
        return Err(RunError::Launch(error));
    }
    let application_controller = controller.clone();
    let event_application = application.clone();
    apply_startup_activation_token(
        gpui_platform::application()
            .with_assets(crate::DesktopAssets)
            .with_quit_mode(gpui::QuitMode::LastWindowClosed),
        activation_token,
    )
    .run(move |cx| {
        // GPUI preserves a Windows-granted package identity and applies this
        // fallback only to unpackaged processes, including Explorer cold starts.
        #[cfg(windows)]
        if let Some(identity) = TaskbarIdentity::INSTALLED {
            cx.set_app_identity(identity.unpackaged_id, identity.display_name);
            tracing::info!(
                event = "desktop.taskbar_identity",
                session = std::process::id(),
                unpackaged_id = identity.unpackaged_id,
            );
        }
        windshare_ui::init(cx);
        crate::preferences::init(cx);
        crate::artwork::Artwork::preload();
        let quit_application = event_application.clone();
        cx.on_app_quit(move |_| {
            // OS quit paths also seal admission. Joining belongs after the event
            // loop so network cleanup cannot exhaust GPUI's short quit budget.
            quit_application.begin_shutdown();
            std::future::ready(())
        })
        .detach();
        let dimensions = if compact {
            size(px(960.), px(760.))
        } else {
            size(px(1360.), px(900.))
        };
        let options = WindowOptions {
            window_bounds: Some(WindowBounds::Windowed(Bounds::centered(
                None, dimensions, cx,
            ))),
            titlebar: Some(TitlebarOptions {
                title: Some("WindShare".into()),
                appears_transparent: true,
                ..Default::default()
            }),
            window_min_size: Some(size(px(820.), px(620.))),
            app_id: Some(
                windshare_activation::InstallChannel::current()
                    .desktop_app_id()
                    .into(),
            ),
            ..Default::default()
        };
        cx.open_window(options, |window, cx| {
            cx.new(|cx| {
                let runtime =
                    Runtime::native(application_controller, event_application, window, cx);
                let mut desktop = Desktop::new(window, runtime, cx);
                desktop.consume_activations_or_present(
                    presentation::FallbackPresentation::ColdStart,
                    window,
                    cx,
                );
                desktop
            })
        })
        .expect("open WindShare window");
        // Activates the `NSApplication` on macOS; GPUI's Windows and Linux backends
        // treat `App::activate` as a no-op and rely on native window presentation above.
        cx.activate(true);
    });
    tracing::info!(
        event = "desktop.event_loop_stopped",
        session = std::process::id()
    );
    // Keep process ownership until cleanup settles, without keeping a window open.
    application.begin_shutdown();
    controller.join().map_err(RunError::Shutdown)
}
