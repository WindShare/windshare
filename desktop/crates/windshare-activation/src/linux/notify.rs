use super::{ACTIVATION_TOKEN_ENV, process::spawn_orphan};
use std::{
    fs,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    process::{Command, Stdio},
};

const TITLE: &str = "WindShare";
const EXECUTABLE_BIT_MASK: u32 = 0o111;

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct DialogCommand {
    pub program: &'static str,
    pub args: Vec<String>,
}

/// Displays a visible error on desktop sessions without a terminal, blocking until dismissed
/// when a modal dialog helper is available.
pub fn show_failure(message: &str) {
    if !has_graphical_session() {
        return;
    }
    let desktop = std::env::var("XDG_CURRENT_DESKTOP").ok();
    let path_var = std::env::var_os("PATH");
    for candidate in dialog_candidates(desktop.as_deref(), message) {
        let Some(executable) = find_executable_in_path(candidate.program, path_var.as_deref())
        else {
            continue;
        };
        if Command::new(executable)
            .args(&candidate.args)
            .env_remove(ACTIVATION_TOKEN_ENV)
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .status()
            .is_ok()
        {
            return;
        }
    }
}

/// Non-blocking variant for in-process file manager extensions that must neither
/// freeze the host UI nor leave threads or zombie children inside the file manager.
pub fn show_failure_detached(message: &str) {
    if !has_graphical_session() {
        return;
    }
    let desktop = std::env::var("XDG_CURRENT_DESKTOP").ok();
    let path_var = std::env::var_os("PATH");
    for candidate in dialog_candidates(desktop.as_deref(), message) {
        let Some(executable) = find_executable_in_path(candidate.program, path_var.as_deref())
        else {
            continue;
        };
        let args: Vec<&str> = candidate.args.iter().map(String::as_str).collect();
        if spawn_orphan(&executable, &args, &[ACTIVATION_TOKEN_ENV]).is_ok() {
            return;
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

fn find_executable_in_path(program: &str, path_var: Option<&std::ffi::OsStr>) -> Option<PathBuf> {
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
