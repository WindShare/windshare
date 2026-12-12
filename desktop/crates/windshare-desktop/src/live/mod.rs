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
use windshare_activation::{Activation, ActivationToken, InstanceOwner, OwnerLaunch, Scope};
use windshare_host::Controller;

#[cfg(test)]
#[path = "mod_tests.rs"]
mod tests;

#[derive(Debug, PartialEq, Eq)]
pub enum RunError {
    Launch(String),
    /// The installed CLI must exit even when a script redirects stderr.
    CliHandoff(String),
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

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum StartupOwnership {
    ElectInPlace,
    #[cfg_attr(
        not(any(target_os = "macos", test)),
        expect(
            dead_code,
            reason = "only macOS bundle handoffs construct DeliverOnly outside tests"
        )
    )]
    DeliverOnly,
}

pub fn run_in_scope(
    scope: Scope,
    activation: Activation,
    activation_token: Option<ActivationToken>,
    compact: bool,
) -> Result<(), RunError> {
    let ownership = startup_ownership(&activation, compact)?;
    run_with_ownership(
        ownership,
        scope,
        activation,
        activation_token,
        Scope::elect,
        |scope, activation, token| deliver_to_owner(scope, activation, token, compact),
        |scope, owner, activation, token| {
            run_owner(scope, owner, activation, token.as_ref(), compact)
        },
    )
}

// On macOS this inspects the current executable and can fail; keep one
// uniform startup-ownership helper across platforms.
#[cfg_attr(
    not(target_os = "macos"),
    allow(clippy::missing_const_for_fn, clippy::unnecessary_wraps)
)]
fn startup_ownership(activation: &Activation, compact: bool) -> Result<StartupOwnership, RunError> {
    #[cfg(target_os = "macos")]
    {
        let raw = std::env::current_exe().map_err(|error| RunError::Launch(error.to_string()))?;
        let canonical = std::fs::canonicalize(&raw).unwrap_or_else(|_| raw.clone());
        let cli_wrapper_launch =
            std::env::var_os(windshare_activation::macos::bundle::CLI_LAUNCH_ENV)
                .is_some_and(|value| !value.is_empty());
        match windshare_activation::macos::bundle::plan_bundle_handoff(
            &raw,
            &canonical,
            cli_wrapper_launch,
        ) {
            windshare_activation::macos::bundle::BundleHandoffPlan::ElectInPlace => {
                Ok(StartupOwnership::ElectInPlace)
            }
            windshare_activation::macos::bundle::BundleHandoffPlan::DeliverToBundle {
                bundle,
                reason,
            } => {
                tracing::info!(
                    event = "activation.macos_cli_bundle_handoff",
                    bundle = %bundle.display(),
                    reason = reason.as_str(),
                    source = ?activation.source(),
                    compact
                );
                Ok(StartupOwnership::DeliverOnly)
            }
        }
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = (activation, compact);
        Ok(StartupOwnership::ElectInPlace)
    }
}

fn deliver_to_owner(
    scope: &Scope,
    activation: &Activation,
    token: Option<ActivationToken>,
    compact: bool,
) -> Result<(), String> {
    let executable = current_executable_for_handoff()?;
    windshare_activation::deliver(
        scope,
        activation,
        token,
        OwnerLaunch::new(&executable).with_compact(compact),
    )
    .map_err(|error| error.to_string())
}

fn current_executable_for_handoff() -> Result<std::path::PathBuf, String> {
    let executable = std::env::current_exe().map_err(|error| error.to_string())?;
    #[cfg(target_os = "macos")]
    {
        // On macOS `_NSGetExecutablePath` keeps symlink paths (such as a manual or Homebrew
        // symlink); canonicalize so owner handoffs resolve the real `.app` bundle.
        Ok(std::fs::canonicalize(&executable).unwrap_or(executable))
    }
    #[cfg(not(target_os = "macos"))]
    {
        Ok(executable)
    }
}

fn run_with_ownership<S, Owner, ElectErr, DeliverErr, Elect, Deliver, RunOwner>(
    ownership: StartupOwnership,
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
    match ownership {
        StartupOwnership::DeliverOnly => deliver(&scope, &activation, activation_token)
            .map_err(|error| RunError::CliHandoff(error.to_string())),
        StartupOwnership::ElectInPlace => run_or_deliver(
            scope,
            activation,
            activation_token,
            elect,
            deliver,
            run_owner,
        ),
    }
}

fn run_or_deliver<S, Owner, ElectErr, DeliverErr, Elect, Deliver, RunOwner>(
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
    let Some(owner) = elect(&scope).map_err(|error| RunError::Launch(error.to_string()))? else {
        tracing::info!(
            event = "activation.forwarding_to_existing_owner",
            source = ?activation.source(),
            has_token = activation_token.is_some()
        );
        return deliver(&scope, &activation, activation_token)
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
        return Err(RunError::Launch(error.to_string()));
    }
    let application_controller = controller.clone();
    let event_application = application.clone();
    let app = apply_startup_activation_token(
        gpui_platform::application()
            .with_assets(crate::DesktopAssets)
            .with_quit_mode(gpui::QuitMode::LastWindowClosed),
        activation_token,
    );
    #[cfg(target_os = "macos")]
    register_macos_app_callbacks(&app, &application);
    app.run(move |cx| {
        windshare_ui::init(cx);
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
        let _ = reopen_application.submit_os_activation(Activation::ShowWindow);
    });
}

#[cfg(target_os = "macos")]
fn install_macos_services(
    application: &application::Application,
    active_language: crate::localization::ActiveLanguage,
) -> Option<windshare_activation::macos::services::ServicesRegistration> {
    let services_application = application.clone();
    let submit_language = active_language.clone();
    windshare_activation::macos::services::install(
        move |roots| handle_macos_service_selection(&services_application, &submit_language, roots),
        move |error| format_macos_service_selection_error(&active_language, error),
    )
}

#[cfg(any(target_os = "macos", test))]
fn handle_macos_open_urls_result<Owner: application::ShareOwner>(
    application: &application::Application<Owner>,
    parsed: Result<Vec<std::path::PathBuf>, windshare_activation::macos::SelectionUrlError>,
    url_count: usize,
) {
    match parsed {
        Ok(roots) => {
            let intent = windshare_activation::ShareIntent::new(
                windshare_activation::EntrySource::FileManager,
                roots,
            );
            match application.submit_os_activation(Activation::ShareSelection(intent)) {
                Ok(()) => {
                    tracing::info!(
                        event = "activation.macos_open_urls_accepted",
                        count = url_count
                    );
                }
                Err(error) => {
                    tracing::warn!(
                        event = "activation.macos_open_urls_rejected",
                        reason = error.reason(),
                        count = url_count,
                        detail = %error
                    );
                    application.record_os_activation_error(
                        application::ActivationError::Submission(error),
                    );
                }
            }
        }
        Err(error) => {
            tracing::warn!(
                event = "activation.macos_open_urls_rejected",
                reason = error.reason(),
                count = url_count
            );
            application
                .record_os_activation_error(application::ActivationError::SelectionUrl(error));
        }
    }
}

#[cfg(any(target_os = "macos", test))]
fn handle_macos_service_selection<Owner: application::ShareOwner>(
    application: &application::Application<Owner>,
    active_language: &crate::localization::ActiveLanguage,
    roots: Vec<std::path::PathBuf>,
) -> Result<(), String> {
    let intent = windshare_activation::ShareIntent::new(
        windshare_activation::EntrySource::FileManager,
        roots,
    );
    application
        .submit_os_activation(Activation::ShareSelection(intent))
        .map_err(|error| active_language.get().submission_error(error).to_owned())
}

#[cfg(any(target_os = "macos", test))]
fn format_macos_service_selection_error(
    active_language: &crate::localization::ActiveLanguage,
    error: windshare_activation::macos::SelectionUrlError,
) -> String {
    active_language.get().selection_url_error(error).to_owned()
}
