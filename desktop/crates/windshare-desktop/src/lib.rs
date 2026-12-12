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
#[path = "../build_windows.rs"]
mod build_windows;
#[cfg(test)]
#[path = "../build_windows_tests.rs"]
mod build_windows_tests;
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
                result.map(|()| std::process::ExitCode::SUCCESS),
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
    result: Result<std::process::ExitCode, live::RunError>,
) -> std::process::ExitCode {
    match result {
        Ok(status) => status,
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

fn run(
    invocation: Invocation,
    arguments: StandardArgs,
) -> Result<std::process::ExitCode, live::RunError> {
    #[cfg(windows)]
    if arguments.kind() != LaunchKind::Diagnostic
        && let Some(status) = windshare_activation::windows::share_target::handle_activation()
            .map_err(|error| {
                live::RunError::Launch(localization::activation_failure(error.as_ref()))
            })?
    {
        return Ok(status);
    }
    let cwd = std::env::current_dir().map_err(|error| live::RunError::Launch(error.to_string()))?;
    match arguments
        .parse(&cwd)
        .map_err(|error| live::RunError::Launch(error.message))?
    {
        Launch::HostCheck => {
            windshare_host::check_host()
                .map_err(|error| live::RunError::Launch(error.to_string()))?;
            #[cfg(all(windows, feature = "windows-installer"))]
            report_host_identity();
            Ok(())
        }
        Launch::IdentityCheck => {
            #[cfg(windows)]
            {
                windshare_activation::windows::identity_check()
                    .map_err(|error| live::RunError::Launch(error.to_string()))
            }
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
    }?;
    Ok(std::process::ExitCode::SUCCESS)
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
