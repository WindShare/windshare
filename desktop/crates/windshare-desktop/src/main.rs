#![cfg_attr(all(target_os = "windows", not(test)), windows_subsystem = "windows")]

mod account;
mod artwork;
mod commands;
mod desktop;
mod feedback;
mod flow_state;
mod layout;
mod live;
mod localization;
mod logging;
mod model;
mod motion;
mod network;
mod overlays;
mod pages;
mod preferences;
mod private_fs;
#[cfg(feature = "motion-profile")]
mod profiling;
mod receiving;
mod share_views;
mod sharing;
mod shell;
mod supershare;
mod transfers;

use desktop::Desktop;
use gpui::{AppContext, Bounds, TitlebarOptions, WindowBounds, WindowOptions, px, size};
use std::{ffi::OsStr, io::IsTerminal, time::Duration};
use windshare_activation::launch::{
    self, Invocation, Launch, LaunchKind, LaunchOrigin, StandardArgs, StartupMode, StartupReporter,
};
use windshare_ui::Assets as DesktopAssets;

#[cfg(test)]
#[path = "main_tests.rs"]
mod tests;

fn is_ci_env(value: Option<&OsStr>) -> bool {
    let Some(value) = value else {
        return false;
    };
    let Some(text) = value.to_str() else {
        return !value.is_empty();
    };
    let trimmed = text.trim();
    !trimmed.is_empty() && !trimmed.eq_ignore_ascii_case("false") && trimmed != "0"
}

#[derive(Debug, PartialEq, Eq)]
enum MainError {
    /// Pre-handoff `--dispatch` receipt failed while the invoking file manager
    /// still owns user-visible error reporting.
    PreHandoff(String),
    /// The reporter is selected before startup, even if the IPC listener never binds.
    Run {
        error: live::RunError,
        reporter: StartupReporter,
        kind: LaunchKind,
    },
}

impl MainError {
    const fn should_show_dialog(&self, stderr_is_terminal: bool, running_in_ci: bool) -> bool {
        // A pipe or file is still the CLI caller's error channel. Only a
        // desktop launch can need a native alert before a window exists.
        matches!(
            self,
            Self::Run {
                error: live::RunError::Launch(_),
                reporter: StartupReporter::Local(LaunchOrigin::Desktop),
                kind: LaunchKind::UserFacing,
            }
        ) && !running_in_ci
            // The Windows GUI subsystem detaches from the parent's console.
            && (cfg!(windows) || !stderr_is_terminal)
    }
}

fn main() -> std::process::ExitCode {
    let invocation = Invocation::current();
    let origin = invocation.origin();
    match launch::inspect(std::env::args_os().skip(1)) {
        StartupMode::Dispatch { endpoint } => {
            // Linux self-detaches during receipt and must remain single-threaded
            // until then. The file manager owns errors up to acknowledgement.
            let handoff = windshare_activation::receive_dispatch(&endpoint);
            let _logs = logging::start();
            let handoff = match handoff {
                Ok(handoff) => handoff,
                Err(error) => {
                    return report_main_error(&MainError::PreHandoff(format!("{error:#}")));
                }
            };
            handoff.log_received();
            let result = live::run_in_scope(
                invocation,
                handoff.scope,
                handoff.envelope.activation,
                handoff.envelope.activation_token,
                false,
            );
            finish_launch(
                StartupReporter::Local(origin),
                LaunchKind::UserFacing,
                result,
            )
        }
        StartupMode::Standard(arguments) => {
            let kind = arguments.kind();
            let reporter = arguments.reporter(origin);
            #[cfg(target_os = "macos")]
            if let Err(error) = invocation.prepare_cli(&arguments) {
                return finish_launch(
                    reporter,
                    kind,
                    Err(live::RunError::Launch(error.to_string())),
                );
            }
            let _logs = logging::start();
            finish_launch(reporter, kind, run(invocation, arguments))
        }
    }
}

fn finish_launch(
    reporter: StartupReporter,
    kind: LaunchKind,
    result: Result<(), live::RunError>,
) -> std::process::ExitCode {
    match result {
        Ok(()) => std::process::ExitCode::SUCCESS,
        Err(error) => report_main_error(&MainError::Run {
            error,
            reporter,
            kind,
        }),
    }
}

fn report_main_error(error: &MainError) -> std::process::ExitCode {
    let ci = std::env::var_os("CI");
    let running_in_ci = is_ci_env(ci.as_deref());
    let stderr_is_terminal = std::io::stderr().is_terminal();
    let show_dialog = error.should_show_dialog(stderr_is_terminal, running_in_ci);
    match error {
        MainError::PreHandoff(message) => {
            tracing::error!(
                event = "desktop.dispatch_receipt_failed",
                error = %message
            );
            eprintln!("windshare: {message}");
        }
        MainError::Run {
            error: live::RunError::Launch(message),
            reporter,
            kind,
        } => {
            tracing::error!(
                event = "desktop.launch_failed",
                session = std::process::id(),
                ?reporter,
                ?kind,
                show_dialog,
                stderr_is_terminal,
                running_in_ci,
                error = %message
            );
            match reporter {
                StartupReporter::Local(_) => {
                    eprintln!("windshare: {message}");
                    if show_dialog {
                        windshare_activation::show_failure_before_exit(message);
                    }
                }
                #[cfg(target_os = "macos")]
                StartupReporter::Launcher(endpoint) => endpoint.report(message),
            }
        }
        MainError::Run {
            error: live::RunError::Shutdown(message),
            ..
        } => {
            tracing::error!(event = "desktop.shutdown_failed", error = %message);
        }
    }
    std::process::ExitCode::FAILURE
}

fn run(invocation: Invocation, arguments: StandardArgs) -> Result<(), live::RunError> {
    #[cfg(windows)]
    if arguments.kind() != LaunchKind::Diagnostic
        && windshare_activation::windows::share_target::handle_activation().map_err(|error| {
            live::RunError::Launch(localization::activation_failure(error.as_ref()))
        })?
    {
        return Ok(());
    }
    let cwd = std::env::current_dir().map_err(|error| live::RunError::Launch(error.to_string()))?;
    match arguments
        .parse(&cwd)
        .map_err(|error| live::RunError::Launch(error.message))?
    {
        Launch::HostCheck => {
            windshare_host::check_host().map_err(|error| live::RunError::Launch(error.to_string()))
        }
        Launch::IdentityCheck => {
            #[cfg(windows)]
            return windshare_activation::windows::identity_check()
                .map_err(|error| live::RunError::Launch(error.to_string()));
            #[cfg(not(windows))]
            Err(live::RunError::Launch(
                "Package identity is only supported on Windows".into(),
            ))
        }
        Launch::Application {
            activation,
            compact,
        } => live::run(invocation, activation, compact),
        Launch::Preview { compact, delay_ms } => {
            run_preview(compact, delay_ms);
            Ok(())
        }
    }
}

fn run_preview(compact: bool, share_delay_ms: u64) {
    #[cfg(feature = "motion-profile")]
    let _capture = profiling::start();
    let preview_share_delay = Duration::from_millis(share_delay_ms);
    gpui_platform::application()
        .with_assets(DesktopAssets)
        .run(move |cx| {
            windshare_ui::init::<Desktop>(cx);
            preferences::init(cx);
            artwork::Artwork::preload();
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
                    title: Some(
                        localization::language(cx)
                            .text(localization::Text::WindowTitle)
                            .into(),
                    ),
                    appears_transparent: true,
                    ..Default::default()
                }),
                window_min_size: Some(size(px(820.), px(620.))),
                app_id: Some("top.ourworld.WindShare.Preview".into()),
                ..Default::default()
            };
            cx.open_window(options, |window, cx| {
                cx.new(|cx| Desktop::new(window, live::Runtime::preview(preview_share_delay), cx))
            })
            .expect("WindShare needs an available native GPU window");
            tracing::info!(
                operation = "desktop.started",
                session = std::process::id(),
                share_delay_ms,
                preview = true
            );
            cx.on_window_closed(|cx, _| {
                if cx.windows().is_empty() {
                    cx.quit();
                }
            })
            .detach();
            cx.activate(true);
        });
}
