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
use windshare_activation::launch::{self, Launch, LaunchKind, StandardArgs, StartupMode};
use windshare_ui::Assets as DesktopAssets;

#[cfg(test)]
#[path = "../build_windows.rs"]
mod build_windows;
#[cfg(test)]
#[path = "../build_windows_tests.rs"]
mod build_windows_tests;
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
    // Only pre-window user-facing launch failures need a native modal dialog;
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

#[derive(Debug, PartialEq, Eq)]
enum MainError {
    /// Pre-handoff `--dispatch` receipt failed while the invoking file manager
    /// still owns user-visible error reporting.
    PreHandoff(String),
    /// Launch or shutdown failure owned by this process.
    Owned {
        error: live::RunError,
        kind: LaunchKind,
    },
}

impl MainError {
    const fn should_show_dialog(&self, stderr_is_terminal: bool, running_in_ci: bool) -> bool {
        match self {
            Self::PreHandoff(_) => false,
            Self::Owned { error, kind } => should_show_failure_dialog(
                error,
                FailureDialogContext {
                    kind: *kind,
                    stderr_is_terminal,
                    running_in_ci,
                },
            ),
        }
    }
}

// The selector can change independently of the bootstrap executable. Keep the
// boundary to a single versioned symbol and a process status, with no Rust-owned
// allocations or unwinding crossing the module boundary.
#[cfg(all(windows, feature = "windows-installer"))]
#[unsafe(no_mangle)]
pub extern "C" fn WindShareDesktopMainV1() -> i32 {
    match std::panic::catch_unwind(run_desktop) {
        Ok(status) if status == std::process::ExitCode::SUCCESS => 0,
        _ => 1,
    }
}

pub fn run_desktop() -> std::process::ExitCode {
    let arguments: Vec<_> = std::env::args_os().skip(1).collect();
    match launch::inspect(arguments) {
        StartupMode::Dispatch { endpoint } => run_dispatch(&endpoint),
        StartupMode::Standard(arguments) => {
            let _logs = logging::start();
            #[cfg(feature = "motion-profile")]
            let _capture = profiling::start();
            match run(arguments) {
                Ok(()) => std::process::ExitCode::SUCCESS,
                Err(error) => report_main_error(&error),
            }
        }
    }
}

fn run_dispatch(endpoint: &str) -> std::process::ExitCode {
    // Receive the shell handoff before starting background threads (such as async
    // logging) so Linux can safely self-detach while single-threaded and every
    // platform shares one uniform pre-handoff lifecycle.
    let handoff = windshare_activation::receive_dispatch(endpoint);
    let _logs = logging::start();
    let handoff = match handoff {
        Ok(handoff) => handoff,
        Err(error) => return report_main_error(&MainError::PreHandoff(format!("{error:#}"))),
    };
    #[cfg(feature = "motion-profile")]
    let _capture = profiling::start();
    match run_dispatch_handoff(handoff) {
        Ok(()) => std::process::ExitCode::SUCCESS,
        Err(error) => report_main_error(&MainError::Owned {
            error,
            kind: LaunchKind::UserFacing,
        }),
    }
}

fn run_dispatch_handoff(
    handoff: windshare_activation::DispatchHandoff,
) -> Result<(), live::RunError> {
    handoff.log_received();
    live::run_in_scope(
        handoff.scope,
        handoff.envelope.activation,
        handoff.envelope.activation_token,
        false,
    )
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
        MainError::Owned {
            error: live::RunError::Launch(message),
            kind,
        } => {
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
        MainError::Owned {
            error: live::RunError::Shutdown(message),
            ..
        } => {
            tracing::error!(event = "desktop.shutdown_failed", error = %message);
        }
    }
    std::process::ExitCode::FAILURE
}

#[cfg(all(windows, feature = "windows-installer"))]
fn report_host_identity() {
    use std::io::Write as _;
    // The PID of the process that completed the host round trip distinguishes
    // an in-process launch from a bootstrapper that waits for a versioned child.
    let report = serde_json::json!({
        "event": "desktop.host_verified",
        "pid": std::process::id(),
        "executable": std::env::current_exe().ok(),
        "runtime": windshare_activation::windows::installation::module_path().ok(),
    });
    let _ = writeln!(std::io::stdout(), "{report}");
}

fn run(arguments: StandardArgs) -> Result<(), MainError> {
    let pre_parse_kind = arguments.kind();
    #[cfg(windows)]
    if pre_parse_kind != LaunchKind::Diagnostic
        && windshare_activation::windows::share_target::handle_activation().map_err(|error| {
            MainError::Owned {
                error: live::RunError::Launch(error.to_string()),
                kind: pre_parse_kind,
            }
        })?
    {
        return Ok(());
    }
    let cwd = std::env::current_dir().map_err(|error| MainError::Owned {
        error: live::RunError::Launch(error.to_string()),
        kind: pre_parse_kind,
    })?;
    let launch = arguments.parse(&cwd).map_err(|error| MainError::Owned {
        error: live::RunError::Launch(error.message),
        kind: error.kind,
    })?;
    let kind = launch.kind();
    match launch {
        Launch::HostCheck => {
            windshare_host::check_host().map_err(|error| MainError::Owned {
                error: live::RunError::Launch(error.to_string()),
                kind,
            })?;
            #[cfg(all(windows, feature = "windows-installer"))]
            report_host_identity();
            Ok(())
        }
        Launch::IdentityCheck => {
            #[cfg(windows)]
            return windshare_activation::windows::identity_check().map_err(|error| {
                MainError::Owned {
                    error: live::RunError::Launch(error.to_string()),
                    kind,
                }
            });
            #[cfg(not(windows))]
            Err(MainError::Owned {
                error: live::RunError::Launch(
                    "Package identity is only supported on Windows".into(),
                ),
                kind,
            })
        }
        Launch::Application {
            activation,
            compact,
        } => live::run(activation, compact).map_err(|error| MainError::Owned { error, kind }),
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
