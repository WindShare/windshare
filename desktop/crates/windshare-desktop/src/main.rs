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
use std::{ffi::OsStr, io::IsTerminal, time::Duration};
use windshare_activation::launch::{self, Launch, LaunchKind};
use windshare_ui::Assets as DesktopAssets;

#[cfg(test)]
#[path = "main_tests.rs"]
mod tests;

#[derive(Clone, Copy, Debug)]
struct FailureDialogContext {
    kind: LaunchKind,
    stderr_is_terminal: bool,
    running_in_ci: bool,
}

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

const fn should_show_failure_dialog(error: &live::RunError, context: FailureDialogContext) -> bool {
    // Only pre-window interactive launch failures need a native modal dialog;
    // post-close shutdown failures, diagnostic probes, and CI runs must never
    // block exit waiting for human dismissal.
    if !matches!(error, live::RunError::Launch(_))
        || matches!(context.kind, LaunchKind::Diagnostic)
        || context.running_in_ci
    {
        return false;
    }
    #[cfg(windows)]
    {
        // `windows_subsystem = "windows"` detaches from any parent console, so
        // `eprintln!` is invisible in interactive terminals and `MessageBoxW`
        // remains the only visible failure surface outside CI.
        let _ = context.stderr_is_terminal;
        true
    }
    #[cfg(not(windows))]
    {
        !context.stderr_is_terminal
    }
}

fn main() -> std::process::ExitCode {
    #[cfg(target_os = "linux")]
    {
        let arguments: Vec<_> = std::env::args_os().skip(1).collect();
        if let Some(endpoint) = launch::dispatch_endpoint(&arguments) {
            return run_linux_dispatch(&endpoint);
        }
    }
    let _logs = logging::start();
    #[cfg(feature = "motion-profile")]
    let _capture = profiling::start();
    match run() {
        Ok(()) => std::process::ExitCode::SUCCESS,
        Err((error, kind)) => report_run_error(&error, kind),
    }
}

#[cfg(target_os = "linux")]
fn run_linux_dispatch(endpoint: &str) -> std::process::ExitCode {
    // Self-detach while single-threaded, before `logging::start()` spawns its
    // background writer thread. Pre-handoff failures exit without a dialog because
    // the invoking file manager still owns error reporting until receipt succeeds.
    let handoff = match windshare_activation::linux::dispatch::receive_and_detach(endpoint) {
        Ok(handoff) => handoff,
        Err(error) => {
            eprintln!("windshare: {error}");
            return std::process::ExitCode::FAILURE;
        }
    };
    let _logs = logging::start();
    #[cfg(feature = "motion-profile")]
    let _capture = profiling::start();
    match handoff.deliver() {
        Ok(()) => std::process::ExitCode::SUCCESS,
        Err(error) => report_run_error(
            &live::RunError::Launch(error.to_string()),
            LaunchKind::Interactive,
        ),
    }
}

fn report_run_error(error: &live::RunError, kind: LaunchKind) -> std::process::ExitCode {
    let ci = std::env::var_os("CI");
    let running_in_ci = is_ci_env(ci.as_deref());
    let stderr_is_terminal = std::io::stderr().is_terminal();
    let show_dialog = should_show_failure_dialog(
        error,
        FailureDialogContext {
            kind,
            stderr_is_terminal,
            running_in_ci,
        },
    );
    match error {
        live::RunError::Launch(message) => {
            tracing::error!(
                event = "desktop.launch_failed",
                ?kind,
                show_dialog,
                stderr_is_terminal,
                running_in_ci,
                error = %message
            );
            eprintln!("windshare: {message}");
            if show_dialog {
                windshare_activation::show_failure_before_exit(message);
            }
        }
        live::RunError::Shutdown(message) => {
            tracing::error!(event = "desktop.shutdown_failed", error = %message);
        }
    }
    std::process::ExitCode::FAILURE
}

fn run() -> Result<(), (live::RunError, LaunchKind)> {
    let arguments: Vec<_> = std::env::args_os().skip(1).collect();
    let pre_parse_kind = launch::classify(&arguments);
    #[cfg(windows)]
    if pre_parse_kind != LaunchKind::Diagnostic
        && windshare_activation::windows::share_target::handle_activation()
            .map_err(|error| (live::RunError::Launch(error.to_string()), pre_parse_kind))?
    {
        return Ok(());
    }
    let cwd = std::env::current_dir()
        .map_err(|error| (live::RunError::Launch(error.to_string()), pre_parse_kind))?;
    let launch = launch::parse(arguments, &cwd)
        .map_err(|error| (live::RunError::Launch(error.message), error.kind))?;
    let kind = launch.kind();
    match launch {
        Launch::HostCheck => windshare_host::check_host()
            .map_err(|error| (live::RunError::Launch(error.to_string()), kind)),
        Launch::IdentityCheck => {
            #[cfg(windows)]
            return windshare_activation::windows::identity_check()
                .map_err(|error| (live::RunError::Launch(error.to_string()), kind));
            #[cfg(not(windows))]
            Err((
                live::RunError::Launch("Package identity is only supported on Windows".into()),
                kind,
            ))
        }
        Launch::Dispatch { endpoint } => {
            #[cfg(target_os = "linux")]
            {
                let _ = endpoint;
                Err((
                    live::RunError::Launch(
                        "Linux --dispatch handoffs must detach before background threads start"
                            .into(),
                    ),
                    kind,
                ))
            }
            #[cfg(not(target_os = "linux"))]
            windshare_activation::receive_dispatch(&endpoint)
                .map_err(|error| (live::RunError::Launch(error.to_string()), kind))
        }
        Launch::Application {
            activation,
            compact,
        } => live::run(activation, compact).map_err(|error| (error, kind)),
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
