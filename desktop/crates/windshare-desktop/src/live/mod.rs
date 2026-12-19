mod application;
mod blocking;
mod host_store;
mod presentation;
mod projection;
mod quit;
mod selection;
mod session;

pub use application::{ActivationError, SubmissionError};
pub use host_store::{HostChange, HostStore, host_share_running, host_share_state};
pub use selection::NativePickerSlot;
pub use session::{PREVIEW_DEFAULT_FRONTEND, Runtime};

use crate::desktop::Desktop;
use gpui::{AppContext, Bounds, TitlebarOptions, WindowBounds, WindowOptions, px, size};
#[cfg(windows)]
use windshare_activation::windows::TaskbarIdentity;
use windshare_activation::{
    Activation, ActivationToken, InstanceOwner, OwnerLaunch, Scope,
    launch::{Invocation, LaunchOrigin},
};
use windshare_host::Controller;

#[cfg(test)]
#[path = "mod_tests.rs"]
mod tests;

#[derive(Debug, PartialEq, Eq)]
pub enum RunError {
    Launch(String),
    Shutdown(String),
}

pub fn run(invocation: Invocation, activation: Activation, compact: bool) -> Result<(), RunError> {
    let scope = Scope::current().map_err(|error| RunError::Launch(error.to_string()))?;
    run_in_scope(
        invocation,
        scope,
        activation,
        windshare_activation::startup_activation_token(),
        compact,
    )
}

pub fn run_in_scope(
    invocation: Invocation,
    scope: Scope,
    activation: Activation,
    activation_token: Option<ActivationToken>,
    compact: bool,
) -> Result<(), RunError> {
    let origin = invocation.origin();
    run_or_deliver(
        origin,
        scope,
        activation,
        activation_token,
        Scope::elect,
        |scope, activation, token| {
            let executable = invocation
                .into_executable()
                .map_err(|error| error.to_string())?;
            if let LaunchOrigin::InstalledCli(reason) = origin {
                tracing::info!(
                    event = "activation.macos_cli_bundle_handoff",
                    executable = %executable.display(),
                    reason = reason.as_str(),
                    source = ?activation.source(),
                    compact
                );
            }
            let launch = OwnerLaunch {
                executable: &executable,
                origin,
                compact,
            };
            // Launch Services sends documents independently of argv. Only a secondary
            // bundle without an explicit request needs AppKit to disambiguate startup.
            #[cfg(target_os = "macos")]
            if origin == LaunchOrigin::Desktop
                && matches!(activation, Activation::ShowWindow)
                && windshare_activation::macos::bundle::app_bundle_root(&executable).is_some()
            {
                return windshare_activation::macos::forward_bundle_launch(scope, launch)
                    .map_err(|error| crate::localization::activation_failure(error.as_ref()));
            }
            windshare_activation::deliver(scope, activation, token, launch)
                .map_err(|error| crate::localization::activation_failure(error.as_ref()))
        },
        |scope, owner, activation, token| {
            run_owner(scope, owner, activation, token.as_ref(), compact)
        },
    )
}

fn run_or_deliver<S, Owner, ElectErr, DeliverErr, Elect, Deliver, RunOwner>(
    origin: LaunchOrigin,
    scope: S,
    activation: Activation,
    activation_token: Option<ActivationToken>,
    elect: Elect,
    deliver: Deliver,
    run_owner: RunOwner,
) -> Result<(), RunError>
where
    ElectErr: std::fmt::Display,
    DeliverErr: std::fmt::Display,
    Elect: FnOnce(&S) -> Result<Option<Owner>, ElectErr>,
    Deliver: FnOnce(&S, &Activation, Option<ActivationToken>) -> Result<(), DeliverErr>,
    RunOwner: FnOnce(S, Owner, Activation, Option<ActivationToken>) -> Result<(), RunError>,
{
    if origin == LaunchOrigin::Desktop {
        if let Some(owner) = elect(&scope).map_err(|error| RunError::Launch(error.to_string()))? {
            tracing::info!(
                event = "activation.claimed_in_place_owner",
                source = ?activation.source(),
                has_token = activation_token.is_some()
            );
            return run_owner(scope, owner, activation, activation_token);
        }
        tracing::info!(
            event = "activation.forwarding_to_existing_owner",
            source = ?activation.source(),
            has_token = activation_token.is_some()
        );
    }
    deliver(&scope, &activation, activation_token)
        .map_err(|error| RunError::Launch(error.to_string()))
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
            .map_err(|error| RunError::Launch(format!("{error:#}")))?
    };
    let controller = Controller::start().map_err(|error| RunError::Launch(error.to_string()))?;
    application.attach_owner(controller.clone());
    // Cold-start `ShowWindow` opens the initial window directly via `cx.open_window`
    // (which also consumes Wayland's `XDG_ACTIVATION_TOKEN` on Linux). Only an
    // initial share selection needs admission before the window opens.
    if let Activation::ShareSelection(intent) = activation
        && let Err(error) = application.submit_initial_share(intent)
    {
        application.begin_shutdown();
        let _ = controller.join();
        return Err(RunError::Launch(error.to_string()));
    }
    #[cfg(target_os = "macos")]
    let termination = quit::macos::Registration::install(application.clone()).map_err(|error| {
        application.begin_shutdown();
        let _ = controller.join();
        RunError::Launch(error)
    })?;
    // A forwarding process can inherit the owner's CSV path. Open it only
    // once this process is ready to run GPUI, before the first frame.
    #[cfg(feature = "motion-profile")]
    let _capture = crate::profiling::start();
    let application_controller = controller.clone();
    let event_application = application.clone();
    let app = apply_startup_activation_token(
        gpui_platform::application()
            .with_assets(crate::DesktopAssets)
            .with_quit_mode(if cfg!(target_os = "macos") {
                // Keep the event loop available until the host join resolves.
                gpui::QuitMode::Explicit
            } else {
                gpui::QuitMode::LastWindowClosed
            }),
        activation_token,
    );
    #[cfg(target_os = "macos")]
    register_macos_app_callbacks(&app, &application);
    app.run(move |cx| {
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
        windshare_ui::init::<Desktop>(cx);
        crate::preferences::init(cx);
        crate::artwork::Artwork::preload();
        #[cfg(target_os = "macos")]
        let mut macos_services = install_macos_services(
            &event_application,
            cx.global::<crate::localization::LanguageSettings>()
                .active(),
        );
        let quit_application = event_application.clone();
        cx.on_app_quit(move |_| {
            #[cfg(target_os = "macos")]
            drop(macos_services.take());
            // Final notification only. The decision and any AppKit reply must
            // precede this callback, which cannot veto termination.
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
        let window = cx
            .open_window(options, |window, cx| {
                cx.new(|cx| {
                    let runtime = Runtime::native(
                        application_controller,
                        event_application.clone(),
                        window,
                        cx,
                    );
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
        #[cfg(target_os = "macos")]
        termination.bind(window, cx);
        #[cfg(not(target_os = "macos"))]
        let _ = window;
        // Activates the `NSApplication` on macOS; GPUI's Windows and Linux backends
        // treat `App::activate` as a no-op and rely on native window presentation above.
        cx.activate(true);
        // The launcher stops observing early exits as soon as we accept its request.
        event_application.window_opened();
    });
    tracing::info!(
        event = "desktop.event_loop_stopped",
        session = std::process::id()
    );
    // Windows and Linux return here. AppKit normally terminates the process
    // directly, so the macOS quit path already waited for the host.
    application.begin_shutdown();
    controller.join().map_err(RunError::Shutdown)
}

#[cfg(target_os = "macos")]
fn register_macos_app_callbacks(app: &gpui::Application, application: &application::Application) {
    let open_application = application.clone();
    app.on_open_urls(move |urls| {
        handle_macos_open_urls_result(
            &open_application,
            windshare_activation::macos::parse_open_urls(&urls),
            urls.len(),
        );
    });
    let reopen_application = application.clone();
    app.on_reopen(move |_cx| {
        let _ = reopen_application.reopen();
    });
}

#[cfg(target_os = "macos")]
fn install_macos_services(
    application: &application::Application,
    active_language: crate::localization::ActiveLanguage,
) -> Option<windshare_activation::macos::services::ServicesRegistration> {
    let services_application = application.clone();
    windshare_activation::macos::services::install(move |selection| {
        handle_macos_service_selection(&services_application, &active_language, selection)
    })
}

#[cfg(any(target_os = "macos", test))]
fn handle_macos_open_urls_result<Owner: application::ShareOwner>(
    application: &application::Application<Owner>,
    selection: windshare_activation::macos::ParsedSelection,
    url_count: usize,
) {
    let session = std::process::id();
    match application.submit_os_selection(selection) {
        Ok(id) => tracing::info!(
            event = "activation.macos_open_urls_accepted",
            session,
            intent_id = %id,
            count = url_count,
        ),
        Err(error) => tracing::warn!(
            event = "activation.macos_open_urls_rejected",
            session,
            reason = error.reason(),
            count = url_count,
        ),
    }
}

#[cfg(any(target_os = "macos", test))]
fn handle_macos_service_selection<Owner: application::ShareOwner>(
    application: &application::Application<Owner>,
    active_language: &crate::localization::ActiveLanguage,
    selection: windshare_activation::macos::ParsedSelection,
) -> Result<(), String> {
    let session = std::process::id();
    match application.submit_os_selection(selection) {
        Ok(id) => {
            tracing::info!(event = "activation.macos_service_accepted", session, intent_id = %id);
            Ok(())
        }
        Err(error) => {
            tracing::warn!(
                event = "activation.macos_service_rejected",
                session,
                reason = error.reason(),
            );
            Err(active_language.get().error_message(&error.into()))
        }
    }
}
