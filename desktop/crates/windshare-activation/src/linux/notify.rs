use super::{ACTIVATION_TOKEN_ENV, is_executable_file};
use std::{
    ffi::OsStr,
    io,
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
};

#[cfg(test)]
#[path = "notify_tests.rs"]
mod tests;

const TITLE: &str = "WindShare";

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
        super::has_graphical_session(),
        desktop.as_deref(),
        path_var.as_deref(),
    )
    .ok()
    .flatten()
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
) -> Result<Option<Child>, Vec<(PathBuf, io::Error)>> {
    if !graphical_session {
        tracing::debug!(
            event = "activation.notify_skipped",
            reason = "no_graphical_session"
        );
        return Ok(None);
    }
    let mut failures = Vec::new();
    for candidate in dialog_candidates(desktop_env, message) {
        for path in
            helper_paths(candidate.program, path_var).filter(|path| is_executable_file(path))
        {
            match spawn_dialog_candidate(&candidate, &path) {
                Ok(child) => return Ok(Some(child)),
                Err(error) => failures.push((path, error)),
            }
        }
    }
    tracing::debug!(
        event = "activation.notify_unavailable",
        desktop = desktop_env.unwrap_or(""),
        failed_attempts = failures.len()
    );
    if failures.is_empty() {
        Ok(None)
    } else {
        Err(failures)
    }
}

fn helper_paths(program: &'static str, path_var: Option<&OsStr>) -> impl Iterator<Item = PathBuf> {
    path_var
        .into_iter()
        .flat_map(std::env::split_paths)
        // Empty and relative entries would let the host's working directory
        // influence which program displays an error.
        .filter(|dir| dir.is_absolute())
        .map(move |dir| dir.join(program))
}

fn spawn_dialog_candidate(candidate: &DialogCommand, executable: &Path) -> io::Result<Child> {
    match Command::new(executable)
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
            Ok(child)
        }
        Err(error) => {
            tracing::debug!(
                event = "activation.notify_helper_failed",
                program = candidate.program,
                path = %executable.display(),
                %error
            );
            Err(error)
        }
    }
}

/// Orders desktop dialog helpers according to the active environment, disables Pango
/// markup on `zenity` while letting dialogs wrap long lines natively, and isolates
/// leading-dash messages via `--flag=value` or `--`.
pub(super) fn dialog_candidates(desktop_env: Option<&str>, message: &str) -> Vec<DialogCommand> {
    let zenity = DialogCommand {
        program: "zenity",
        args: vec![
            "--error".into(),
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
