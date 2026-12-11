use super::ACTIVATION_TOKEN_ENV;
use std::{
    ffi::OsStr,
    fs,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
};

#[cfg(test)]
#[path = "notify_tests.rs"]
mod tests;

const TITLE: &str = "WindShare";
const EXECUTABLE_BIT_MASK: u32 = 0o111;

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct DialogCommand {
    pub program: &'static str,
    pub args: Vec<String>,
}

/// Spawns the first available Linux desktop dialog or notification helper without
/// blocking on dismissal and returns the direct [`Child`] handle.
///
/// Uses standard [`Command::spawn`] without `pre_exec` so glibc/musl execute via
/// `posix_spawn` (avoiding `fork()` inside multithreaded hosts) and report `execve`
/// failures immediately for fallback to the next candidate.
///
/// Long-lived callers (such as in-process file-manager extensions) must reap the
/// returned [`Child`]—for example via `GLib`'s `g_child_watch_add`—to prevent zombie
/// processes. Callers exiting immediately may drop the handle so PID 1 / the user
/// subreaper adopts and reaps the helper.
pub fn spawn_failure_dialog(message: &str) -> Option<Child> {
    let desktop = std::env::var("XDG_CURRENT_DESKTOP").ok();
    let path_var = std::env::var_os("PATH");
    spawn_failure_dialog_with(
        message,
        has_graphical_session(),
        desktop.as_deref(),
        path_var.as_deref(),
    )
}

/// Displays a visible failure dialog right before the current process exits.
///
/// Because the process exits immediately after this call, the spawned dialog helper
/// is reparented to PID 1 / the user subreaper without leaving a zombie child.
pub(crate) fn show_failure_before_exit(message: &str) {
    let _ = spawn_failure_dialog(message);
}

fn spawn_failure_dialog_with(
    message: &str,
    graphical_session: bool,
    desktop_env: Option<&str>,
    path_var: Option<&OsStr>,
) -> Option<Child> {
    if !graphical_session {
        tracing::debug!(
            event = "activation.notify_skipped",
            reason = "no_graphical_session"
        );
        return None;
    }
    for candidate in dialog_candidates(desktop_env, message) {
        if let Some(child) = spawn_dialog_candidate(&candidate, path_var) {
            return Some(child);
        }
    }
    tracing::debug!(
        event = "activation.notify_unavailable",
        desktop = desktop_env.unwrap_or("")
    );
    None
}

fn spawn_dialog_candidate(candidate: &DialogCommand, path_var: Option<&OsStr>) -> Option<Child> {
    let executable = find_executable_in_path(candidate.program, path_var)?;
    match Command::new(&executable)
        .args(&candidate.args)
        .env_remove(ACTIVATION_TOKEN_ENV)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
    {
        Ok(child) => {
            tracing::debug!(
                event = "activation.notify_spawned",
                program = candidate.program,
                pid = child.id()
            );
            Some(child)
        }
        Err(error) => {
            tracing::debug!(
                event = "activation.notify_helper_failed",
                program = candidate.program,
                %error
            );
            None
        }
    }
}

pub fn has_graphical_session() -> bool {
    has_non_empty_env("WAYLAND_DISPLAY") || has_non_empty_env("DISPLAY")
}

/// Orders desktop dialog helpers according to the active environment and constructs
/// argument vectors immune to Pango markup interpretation and leading-dash messages.
pub(super) fn dialog_candidates(desktop_env: Option<&str>, message: &str) -> Vec<DialogCommand> {
    let zenity = DialogCommand {
        program: "zenity",
        args: vec![
            "--error".into(),
            "--no-wrap".into(),
            "--no-markup".into(),
            format!("--title={TITLE}"),
            format!("--text={message}"),
        ],
    };
    let kdialog = DialogCommand {
        program: "kdialog",
        args: vec![format!("--title={TITLE}"), format!("--error={message}")],
    };
    let notify_send = DialogCommand {
        program: "notify-send",
        args: vec![
            "-u".into(),
            "critical".into(),
            "--".into(),
            TITLE.into(),
            message.into(),
        ],
    };
    if prefers_kde_dialog(desktop_env) {
        vec![kdialog, zenity, notify_send]
    } else {
        vec![zenity, kdialog, notify_send]
    }
}

fn prefers_kde_dialog(desktop_env: Option<&str>) -> bool {
    desktop_env.is_some_and(|value| {
        value
            .split(':')
            .any(|segment| segment.trim().eq_ignore_ascii_case("kde"))
    })
}

fn find_executable_in_path(program: &str, path_var: Option<&OsStr>) -> Option<PathBuf> {
    let path_var = path_var?;
    std::env::split_paths(path_var)
        .map(|dir| dir.join(program))
        .find(|candidate| is_executable_file(candidate))
}

fn is_executable_file(path: &Path) -> bool {
    fs::metadata(path).is_ok_and(|metadata| {
        metadata.is_file() && metadata.permissions().mode() & EXECUTABLE_BIT_MASK != 0
    })
}

fn has_non_empty_env(name: &str) -> bool {
    std::env::var_os(name).is_some_and(|value| !value.is_empty())
}
