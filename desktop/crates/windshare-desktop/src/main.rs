#![cfg_attr(all(target_os = "windows", not(test)), windows_subsystem = "windows")]

mod account;
mod artwork;
mod commands;
mod desktop;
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
use std::{io::IsTerminal, time::Duration};
use windshare_activation::launch::{self, FailureSurface, Launch};
use windshare_ui::Assets as DesktopAssets;

#[cfg(test)]
#[path = "main_tests.rs"]
mod tests;

fn should_show_failure_dialog(
    error: &live::RunError,
    surface: FailureSurface,
    stderr_is_terminal: bool,
    running_in_ci: bool,
) -> bool {
    // Only pre-window launch errors from graphical entry points need a native modal
    // dialog; shutdown failures, CLI invocations, interactive terminals, and CI runs
    // must never block exit waiting for human dismissal.
    if !matches!(error, live::RunError::Launch(_)) || surface != FailureSurface::Graphical {
        return false;
    }
    #[cfg(windows)]
    {
        let _ = (stderr_is_terminal, running_in_ci);
        true
    }
    #[cfg(not(windows))]
    {
        !stderr_is_terminal && !running_in_ci
    }
}

fn main() -> std::process::ExitCode {
    let _logs = logging::start();
    #[cfg(feature = "motion-profile")]
    let _capture = profiling::start();
    match run() {
        Ok(()) => std::process::ExitCode::SUCCESS,
        Err((error, surface)) => {
            match &error {
                live::RunError::Launch(message) => {
                    tracing::error!(event = "desktop.launch_failed", error = %message);
                    eprintln!("windshare: {message}");
                }
                live::RunError::Shutdown(message) => {
                    tracing::error!(event = "desktop.shutdown_failed", error = %message);
                }
            }
            let running_in_ci = std::env::var_os("CI").is_some_and(|v| !v.is_empty());
            if should_show_failure_dialog(
                &error,
                surface,
                std::io::stderr().is_terminal(),
                running_in_ci,
            ) && let live::RunError::Launch(message) = &error
            {
                windshare_activation::show_failure(message);
            }
            std::process::ExitCode::FAILURE
        }
    }
}

fn run() -> Result<(), (live::RunError, FailureSurface)> {
    let arguments: Vec<_> = std::env::args_os().skip(1).collect();
    let diagnostic = arguments.len() == 1
        && (arguments[0] == "--host-check" || arguments[0] == "--identity-check");
    #[cfg(windows)]
    if !diagnostic
        && windshare_activation::windows::share_target::handle_activation().map_err(|error| {
            (
                live::RunError::Launch(error.to_string()),
                FailureSurface::Graphical,
            )
        })?
    {
        return Ok(());
    }
    #[cfg(not(windows))]
    let _ = diagnostic;
    let cwd = std::env::current_dir().map_err(|error| {
        (
            live::RunError::Launch(error.to_string()),
            FailureSurface::Graphical,
        )
    })?;
    let parse_error_surface = if arguments
        .first()
        .is_some_and(|arg| arg == "--file-manager-share" || arg == "--dispatch")
    {
        FailureSurface::Graphical
    } else {
        FailureSurface::TerminalOnly
    };
    let launch = launch::parse(arguments, &cwd)
        .map_err(|message| (live::RunError::Launch(message), parse_error_surface))?;
    let surface = launch.failure_surface();
    match launch {
        Launch::HostCheck => windshare_host::check_host()
            .map_err(|error| (live::RunError::Launch(error.to_string()), surface)),
        Launch::IdentityCheck => {
            #[cfg(windows)]
            return windshare_activation::windows::identity_check()
                .map_err(|error| (live::RunError::Launch(error.to_string()), surface));
            #[cfg(not(windows))]
            Err((
                live::RunError::Launch("Package identity is only supported on Windows".into()),
                surface,
            ))
        }
        Launch::Dispatch { endpoint } => windshare_activation::receive_dispatch(&endpoint)
            .map_err(|error| (live::RunError::Launch(error.to_string()), surface)),
        Launch::Application {
            activation,
            compact,
        } => live::run(activation, compact).map_err(|error| (error, surface)),
        Launch::Preview { compact, delay_ms } => {
            run_preview(compact, delay_ms);
            Ok(())
        }
    }
}

fn run_preview(compact: bool, share_delay_ms: u64) {
    let preview_share_delay = Duration::from_millis(share_delay_ms);
    gpui_platform::application()
        .with_assets(DesktopAssets)
        .run(move |cx| {
            windshare_ui::init(cx);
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
