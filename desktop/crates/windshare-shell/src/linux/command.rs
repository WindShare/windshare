use std::{
    ffi::{CStr, OsString},
    fs,
    os::unix::{ffi::OsStringExt, fs::PermissionsExt},
    path::{Path, PathBuf},
};
use windshare_activation::{
    Activation, ActivationToken, EntrySource, InstallChannel, MAX_SELECTED_ROOTS, ShareIntent,
};

#[cfg(test)]
#[path = "command_tests.rs"]
mod tests;

const EXECUTABLE_OVERRIDE_ENV: &str = "WINDSHARE_DESKTOP_EXECUTABLE";
const EXECUTABLE_NAME: &str = "windshare";
const EXECUTABLE_BIT_MASK: u32 = 0o111;

pub const fn menu_item_name(channel: InstallChannel) -> &'static CStr {
    match channel {
        InstallChannel::Development => c"WindShareDev::ShareSelection",
        InstallChannel::Release => c"WindShare::ShareSelection",
    }
}

pub const fn provider_type_name(channel: InstallChannel) -> &'static CStr {
    match channel {
        InstallChannel::Development => c"WindShareDevMenuProvider",
        InstallChannel::Release => c"WindShareMenuProvider",
    }
}

pub const fn icon_name(channel: InstallChannel) -> &'static CStr {
    match channel {
        InstallChannel::Development => c"top.ourworld.WindShare.Development",
        InstallChannel::Release => c"top.ourworld.WindShare",
    }
}

pub fn localized_label(channel: InstallChannel) -> &'static CStr {
    let lc_all = env_non_empty("LC_ALL");
    let language = env_non_empty("LANGUAGE");
    let lc_messages = env_non_empty("LC_MESSAGES");
    let lang = env_non_empty("LANG");
    let locale = preferred_locale(
        lc_all.as_deref(),
        language.as_deref(),
        lc_messages.as_deref(),
        lang.as_deref(),
    );
    localized_label_for(channel, locale)
}

pub fn localized_label_for(channel: InstallChannel, locale: Option<&str>) -> &'static CStr {
    let chinese = locale.is_some_and(is_chinese_locale);
    match (channel, chinese) {
        (InstallChannel::Release, true) => c"用 WindShare 分享",
        (InstallChannel::Release, false) => c"Share with WindShare",
        (InstallChannel::Development, true) => c"用 WindShare 分享 (Dev)",
        (InstallChannel::Development, false) => c"Share with WindShare (Dev)",
    }
}

/// Follows GNU gettext precedence so GNOME/Ubuntu setups with `LANG=en_US.UTF-8`
/// and `LANGUAGE=zh_CN:zh` resolve to the user's actual desktop UI language.
pub(super) fn preferred_locale<'a>(
    lc_all: Option<&'a str>,
    language: Option<&'a str>,
    lc_messages: Option<&'a str>,
    lang: Option<&'a str>,
) -> Option<&'a str> {
    let primary = lc_all.or(lc_messages).or(lang);
    if primary.is_some_and(is_posix_locale) {
        return primary;
    }
    if let Some(first) = language
        .into_iter()
        .flat_map(|list| list.split(':'))
        .map(str::trim)
        .find(|entry| !entry.is_empty())
    {
        return Some(first);
    }
    primary
}

fn env_non_empty(name: &str) -> Option<String> {
    std::env::var(name)
        .ok()
        .filter(|value| !value.trim().is_empty())
}

fn is_posix_locale(locale: &str) -> bool {
    let trimmed = locale.trim();
    trimmed == "C" || trimmed == "POSIX" || trimmed.starts_with("C.")
}

fn is_chinese_locale(locale: &str) -> bool {
    let lower = locale.trim().to_ascii_lowercase();
    lower == "zh" || lower.starts_with("zh_") || lower.starts_with("zh-")
}

/// Validates the selection and dispatches it to the matching desktop application.
pub fn invoke_selection(roots: Vec<PathBuf>, activation_token: Option<ActivationToken>) {
    if let Err(error) = dispatch_selection(roots, activation_token) {
        windshare_activation::linux::notify::show_failure_detached(&format!("{error:#}"));
    }
}

fn dispatch_selection(
    roots: Vec<PathBuf>,
    activation_token: Option<ActivationToken>,
) -> anyhow::Result<()> {
    anyhow::ensure!(
        !roots.is_empty() && roots.len() <= MAX_SELECTED_ROOTS,
        "Select between 1 and {MAX_SELECTED_ROOTS} items"
    );
    let intent = ShareIntent::new(EntrySource::FileManager, roots);
    intent.validate().map_err(|message| {
        anyhow::anyhow!("{message}\nPlease select local files or folders and try again.")
    })?;
    let executable = resolve_executable(
        InstallChannel::current(),
        std::env::var_os(EXECUTABLE_OVERRIDE_ENV).map(PathBuf::from),
        module_path().as_deref(),
        std::env::var_os("HOME").map(PathBuf::from).as_deref(),
    )?;
    windshare_activation::linux::dispatch::from_shell(
        &executable,
        &Activation::ShareSelection(intent),
        activation_token,
    )
}

pub fn resolve_executable(
    channel: InstallChannel,
    override_path: Option<PathBuf>,
    module_file: Option<&Path>,
    home_dir: Option<&Path>,
) -> anyhow::Result<PathBuf> {
    if let Some(path) = override_path.filter(|path| !path.as_os_str().is_empty()) {
        if is_executable_file(&path) {
            return Ok(path);
        }
        anyhow::bail!(
            "{EXECUTABLE_OVERRIDE_ENV} points to a missing or non-executable binary: {}",
            path.display()
        );
    }
    let mut candidates = Vec::new();
    if let Some(module) = module_file {
        // Following a symlink in Nautilus's system extensions directory lands
        // directly beside the installed WindShare binary in its package dir.
        if let Ok(canonical) = fs::canonicalize(module) {
            candidates.push(canonical.with_file_name(EXECUTABLE_NAME));
        }
        candidates.push(module.with_file_name(EXECUTABLE_NAME));
    }
    match channel {
        InstallChannel::Release => {
            candidates.push(PathBuf::from("/usr/lib/windshare").join(EXECUTABLE_NAME));
            candidates.push(PathBuf::from("/usr/local/lib/windshare").join(EXECUTABLE_NAME));
            if let Some(home) = home_dir {
                candidates.push(
                    home.join(".local/lib/windshare/release")
                        .join(EXECUTABLE_NAME),
                );
            }
        }
        InstallChannel::Development => {
            if let Some(home) = home_dir {
                candidates.push(
                    home.join(".local/lib/windshare/development")
                        .join(EXECUTABLE_NAME),
                );
            }
            candidates.push(PathBuf::from("/usr/lib/windshare-dev").join(EXECUTABLE_NAME));
            candidates.push(PathBuf::from("/usr/local/lib/windshare-dev").join(EXECUTABLE_NAME));
        }
    }
    candidates
        .into_iter()
        .find(|candidate| is_executable_file(candidate))
        .ok_or_else(|| {
            anyhow::anyhow!("Could not locate the installed WindShare desktop executable")
        })
}

fn is_executable_file(path: &Path) -> bool {
    fs::metadata(path).is_ok_and(|metadata| {
        metadata.is_file() && metadata.permissions().mode() & EXECUTABLE_BIT_MASK != 0
    })
}

fn module_path() -> Option<PathBuf> {
    let mut info = libc::Dl_info {
        dli_fname: std::ptr::null(),
        dli_fbase: std::ptr::null_mut(),
        dli_sname: std::ptr::null(),
        dli_saddr: std::ptr::null_mut(),
    };
    // SAFETY: `module_path as *const ()` is a valid code address inside this shared library.
    let ok = unsafe { libc::dladdr((module_path as *const ()).cast(), &raw mut info) };
    if ok == 0 || info.dli_fname.is_null() {
        return None;
    }
    // SAFETY: `dladdr` returns a NUL-terminated library path owned by the dynamic linker.
    let bytes = unsafe { CStr::from_ptr(info.dli_fname) }
        .to_bytes()
        .to_vec();
    (!bytes.is_empty()).then(|| PathBuf::from(OsString::from_vec(bytes)))
}
