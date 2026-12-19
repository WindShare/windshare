use crate::{Activation, EntrySource, ShareIntent};
use std::{
    ffi::{OsStr, OsString},
    path::{Path, PathBuf},
};

mod invocation;
pub use invocation::{Invocation, LaunchOrigin};

/// Chosen before spawning, even if the diagnostic inbox cannot be opened.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum StartupFeedback {
    Application,
    Launcher,
}

/// The launcher can report a failure without changing the new application's
/// eligibility to become the desktop owner.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum StartupReporter {
    Local(LaunchOrigin),
    #[cfg(any(target_os = "macos", test))]
    Launcher(crate::macos::FailureEndpoint),
}

/// A desktop notice can describe the failed step without exposing paths from
/// the diagnostic that the CLI and logs need.
#[derive(Debug, PartialEq, Eq)]
pub enum StartupFailure {
    Application(String),
    Listener(String),
    Controller(String),
}

impl StartupFailure {
    pub fn message(&self) -> &str {
        match self {
            Self::Application(message) | Self::Listener(message) | Self::Controller(message) => {
                message
            }
        }
    }
}

impl std::fmt::Display for StartupFailure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(self.message())
    }
}

impl std::error::Error for StartupFailure {}

pub enum Launch {
    Application {
        activation: Activation,
        compact: bool,
    },
    Preview {
        compact: bool,
        delay_ms: u64,
    },
    HostCheck,
    IdentityCheck,
}

/// Pre-logging startup classification separating valid `--dispatch <endpoint>`
/// shell handoffs from standard command-line or OS-activated launches.
pub enum StartupMode {
    Dispatch { endpoint: String },
    Standard(StandardArgs),
}

/// Command-line arguments verified not to select a valid `--dispatch <endpoint>`
/// shell handoff, ready for post-logging classification and full parsing.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StandardArgs {
    state: StandardArgsState,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum StandardArgsState {
    // Leading `--dispatch` already failed validation during `inspect`; retain the
    // error so the standard path reports it after logging without re-parsing
    // `--dispatch` or leaving an unreachable `Ok` branch in `parse_standard`.
    MalformedDispatch(ParseError),
    Arguments(Vec<OsString>),
    #[cfg(any(target_os = "macos", test))]
    Bundle {
        launcher: crate::macos::FailureEndpoint,
        compact: bool,
    },
}

impl StandardArgs {
    pub const fn reporter(&self, origin: LaunchOrigin) -> StartupReporter {
        #[cfg(any(target_os = "macos", test))]
        if matches!(origin, LaunchOrigin::Desktop)
            && let StandardArgsState::Bundle { launcher, .. } = self.state
        {
            return StartupReporter::Launcher(launcher);
        }
        StartupReporter::Local(origin)
    }

    pub fn kind(&self) -> LaunchKind {
        match &self.state {
            StandardArgsState::MalformedDispatch(error) => error.kind,
            StandardArgsState::Arguments(arguments) => classify(arguments),
            #[cfg(any(target_os = "macos", test))]
            StandardArgsState::Bundle { .. } => LaunchKind::UserFacing,
        }
    }

    /// # Errors
    /// Returns an actionable argument error tagged with whether the caller invoked a
    /// diagnostic probe, without converting native paths to text.
    pub fn parse(self, cwd: &Path) -> Result<Launch, ParseError> {
        match self.state {
            StandardArgsState::MalformedDispatch(error) => Err(error),
            StandardArgsState::Arguments(arguments) => parse_standard(arguments, cwd),
            #[cfg(any(target_os = "macos", test))]
            StandardArgsState::Bundle { compact, .. } => Ok(Launch::Application {
                activation: Activation::ShowWindow,
                compact,
            }),
        }
    }
}

/// Distinguishes headless diagnostic probes (`--host-check`, `--identity-check`)
/// from user-facing launches (application windows, share intents, and shell handoffs).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum LaunchKind {
    UserFacing,
    Diagnostic,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ParseError {
    pub message: String,
    pub kind: LaunchKind,
}

impl ParseError {
    const fn user_facing(message: String) -> Self {
        Self {
            message,
            kind: LaunchKind::UserFacing,
        }
    }

    const fn diagnostic(message: String) -> Self {
        Self {
            message,
            kind: LaunchKind::Diagnostic,
        }
    }
}

impl std::fmt::Display for ParseError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.message)
    }
}

impl std::error::Error for ParseError {}

impl Launch {
    pub const fn kind(&self) -> LaunchKind {
        match self {
            Self::HostCheck | Self::IdentityCheck => LaunchKind::Diagnostic,
            Self::Application { .. } | Self::Preview { .. } => LaunchKind::UserFacing,
        }
    }
}

pub(crate) const COMPACT_FLAG: &str = "--compact";
const DEFAULT_PREVIEW_DELAY_MS: u64 = 1_900;
const SHARE_DELAY_FLAG_PREFIX: &str = "--share-delay-ms=";
const SHARE_DELAY_PREVIEW_ONLY_ERROR: &str = "--share-delay-ms can only be used with --preview";
const FILE_MANAGER_EMPTY_SELECTION_ERROR: &str =
    "No local files or folders were received. Please select local files or folders and try again.";
const FILE_MANAGER_NON_LOCAL_ERROR: &str = "One or more selected items are not local files or folders. Please select local files or folders and try again.";

/// Inspects raw arguments without touching the filesystem or current directory.
///
/// Only standalone `["--dispatch", <valid-uuid>]` invocations are split out up
/// front so callers can complete single-threaded pre-handoff work before starting
/// background threads (such as async logging). Malformed `--dispatch` invocations
/// stay on [`StartupMode::Standard`] so they receive normal logged error reporting.
pub fn inspect(arguments: impl IntoIterator<Item = OsString>) -> StartupMode {
    let arguments = filter_platform_args(arguments);
    #[cfg(any(target_os = "macos", test))]
    if let Some((launcher, compact)) = crate::macos::FailureEndpoint::parse(&arguments) {
        return StartupMode::Standard(StandardArgs {
            state: StandardArgsState::Bundle { launcher, compact },
        });
    }
    if let Some((first, rest)) = arguments.split_first()
        && first == "--dispatch"
    {
        return match parse_dispatch_args(rest.iter().map(OsString::as_os_str)) {
            Ok(endpoint) => StartupMode::Dispatch { endpoint },
            Err(error) => StartupMode::Standard(StandardArgs {
                state: StandardArgsState::MalformedDispatch(error),
            }),
        };
    }
    StartupMode::Standard(StandardArgs {
        state: StandardArgsState::Arguments(arguments),
    })
}

fn filter_platform_args(arguments: impl IntoIterator<Item = OsString>) -> Vec<OsString> {
    #[cfg(target_os = "macos")]
    {
        strip_macos_psn_args(arguments)
    }
    #[cfg(not(target_os = "macos"))]
    {
        arguments.into_iter().collect()
    }
}

#[cfg(any(target_os = "macos", test))]
pub(crate) fn strip_macos_psn_args(arguments: impl IntoIterator<Item = OsString>) -> Vec<OsString> {
    let mut filtered = Vec::new();
    let mut passthrough_paths = false;
    for argument in arguments {
        if passthrough_paths {
            filtered.push(argument);
            continue;
        }
        if let Some(text) = argument.to_str() {
            if is_macos_psn_arg(text) {
                continue;
            }
            if matches!(text, "--live-share" | "--file-manager-share") {
                passthrough_paths = true;
            }
        }
        filtered.push(argument);
    }
    filtered
}

/// Recognizes macOS Launch Services Process Serial Number arguments (`-psn_0_12345`).
#[cfg(any(target_os = "macos", test))]
pub(crate) fn is_macos_psn_arg(argument: &str) -> bool {
    argument.strip_prefix("-psn_").is_some_and(|rest| {
        !rest.is_empty()
            && rest
                .bytes()
                .all(|byte| byte.is_ascii_digit() || byte == b'_')
    })
}

/// Extracts the `--dispatch <endpoint>` identifier when `arguments` strictly match
/// `["--dispatch", <valid-uuid>]`, without touching the filesystem or current directory.
pub fn dispatch_endpoint(arguments: &[OsString]) -> Option<String> {
    let (first, rest) = arguments.split_first()?;
    if first != "--dispatch" {
        return None;
    }
    parse_dispatch_args(rest.iter().map(OsString::as_os_str)).ok()
}

/// Classifies standalone diagnostic probes before full argument parsing so platform
/// startup hooks and pre-parse errors skip user-facing handling without treating
/// positional file paths or combined UI flags as diagnostic probes.
fn classify(arguments: &[OsString]) -> LaunchKind {
    if arguments
        .first()
        .and_then(|argument| standalone_diagnostic(argument.as_os_str()))
        .is_some()
    {
        LaunchKind::Diagnostic
    } else {
        LaunchKind::UserFacing
    }
}

fn standalone_diagnostic(argument: &OsStr) -> Option<Launch> {
    match argument.to_str()? {
        "--host-check" => Some(Launch::HostCheck),
        "--identity-check" => Some(Launch::IdentityCheck),
        _ => None,
    }
}

fn parse_dispatch_args<'a>(
    mut arguments: impl Iterator<Item = &'a OsStr>,
) -> Result<String, ParseError> {
    let endpoint = arguments
        .next()
        .ok_or_else(|| ParseError::user_facing("Missing dispatcher endpoint".into()))?
        .to_str()
        .ok_or_else(|| ParseError::user_facing("Invalid dispatcher endpoint".into()))?;
    uuid::Uuid::parse_str(endpoint)
        .map_err(|_| ParseError::user_facing("Invalid dispatcher endpoint".into()))?;
    if arguments.next().is_some() {
        return Err(ParseError::user_facing(
            "Unexpected arguments after the launch mode".into(),
        ));
    }
    Ok(endpoint.to_owned())
}

#[derive(Default)]
struct UiFlags {
    compact: bool,
    preview: bool,
    delay_ms: Option<u64>,
}

fn parse_standard(arguments: Vec<OsString>, cwd: &Path) -> Result<Launch, ParseError> {
    #[cfg(target_os = "linux")]
    if let [mode, selection @ ..] = arguments.as_slice()
        && mode == "--nautilus-share"
    {
        return nautilus_share(selection).map_err(ParseError::user_facing);
    }
    let mut arguments = arguments.into_iter().peekable();
    if let Some(diagnostic) = arguments
        .peek()
        .and_then(|argument| standalone_diagnostic(argument.as_os_str()))
    {
        let _ = arguments.next();
        return exclusive(arguments, diagnostic).map_err(ParseError::diagnostic);
    }

    let mut flags = UiFlags::default();
    while let Some(argument) = arguments.next() {
        match argument.to_str() {
            Some(flag @ ("--dispatch" | "--host-check" | "--identity-check")) => {
                return Err(ParseError::user_facing(format!(
                    "{flag} cannot be combined with other launch flags"
                )));
            }
            Some(COMPACT_FLAG) => flags.compact = true,
            Some("--preview") => flags.preview = true,
            Some(flag @ ("--live-share" | "--file-manager-share")) => {
                let source = if flag == "--live-share" {
                    EntrySource::CommandLine
                } else {
                    EntrySource::FileManager
                };
                return share_launch(arguments, cwd, source, flag, &flags)
                    .map_err(ParseError::user_facing);
            }
            Some(value) => match parse_share_delay(value) {
                Some(Ok(parsed)) => flags.delay_ms = Some(parsed),
                Some(Err(message)) => return Err(ParseError::user_facing(message.into())),
                None => return Err(unsupported_argument(argument.as_os_str())),
            },
            None => return Err(unsupported_argument(argument.as_os_str())),
        }
    }
    finish_window_launch(&flags)
}

fn finish_window_launch(flags: &UiFlags) -> Result<Launch, ParseError> {
    if flags.preview {
        return Ok(Launch::Preview {
            compact: flags.compact,
            delay_ms: flags.delay_ms.unwrap_or(DEFAULT_PREVIEW_DELAY_MS),
        });
    }
    if flags.delay_ms.is_some() {
        return Err(ParseError::user_facing(
            SHARE_DELAY_PREVIEW_ONLY_ERROR.into(),
        ));
    }
    Ok(Launch::Application {
        activation: Activation::ShowWindow,
        compact: flags.compact,
    })
}

fn parse_share_delay(value: &str) -> Option<Result<u64, &'static str>> {
    let raw = value.strip_prefix(SHARE_DELAY_FLAG_PREFIX)?;
    Some(
        raw.parse()
            .map_err(|_| "--share-delay-ms requires an unsigned integer"),
    )
}

fn unsupported_argument(argument: &OsStr) -> ParseError {
    ParseError::user_facing(format!(
        "Unsupported launch argument: {}",
        argument.display()
    ))
}

fn share_launch(
    arguments: impl Iterator<Item = OsString>,
    cwd: &Path,
    source: EntrySource,
    flag: &str,
    flags: &UiFlags,
) -> Result<Launch, String> {
    if flags.preview {
        return Err(format!("{flag} cannot be combined with --preview"));
    }
    if flags.delay_ms.is_some() {
        return Err(SHARE_DELAY_PREVIEW_ONLY_ERROR.into());
    }
    let roots = arguments
        .map(|path| absolute(PathBuf::from(path), cwd, source))
        .collect::<Result<Vec<_>, _>>()?;
    selection_launch(source, roots, flags.compact)
}

#[cfg(target_os = "linux")]
fn nautilus_share(arguments: &[OsString]) -> Result<Launch, String> {
    use crate::file_url::{SelectionUrlError, local_file_path};

    const INVALID_SELECTION: &str =
        "Could not read the selection from Files. Select local files or folders and try again.";
    let [list] = arguments else {
        return Err(INVALID_SELECTION.into());
    };
    let list = list.to_str().ok_or(INVALID_SELECTION)?;
    // Only the URI list escapes embedded newlines. Split before decoding and
    // consume just the final delimiter so a missing item rejects the whole batch.
    let roots = list
        .split_terminator('\n')
        .enumerate()
        .map(|(index, uri)| {
            local_file_path(uri).map_err(|error| {
                tracing::warn!(
                    event = "activation.nautilus_selection_rejected",
                    session = std::process::id(),
                    index,
                    reason = error.reason(),
                );
                match error {
                    SelectionUrlError::NonLocal => FILE_MANAGER_NON_LOCAL_ERROR,
                    _ => INVALID_SELECTION,
                }
            })
        })
        .collect::<Result<Vec<_>, _>>()?;
    selection_launch(EntrySource::FileManager, roots, false)
}

fn selection_launch(
    source: EntrySource,
    roots: Vec<PathBuf>,
    compact: bool,
) -> Result<Launch, String> {
    // File managers using unquoted `%F` (such as Thunar) expand to zero arguments
    // when none of the selected items resolve to a local filesystem path.
    if roots.is_empty() && source == EntrySource::FileManager {
        return Err(FILE_MANAGER_EMPTY_SELECTION_ERROR.into());
    }
    let intent = ShareIntent::new(source, roots);
    intent.validate().map_err(|error| error.to_string())?;
    Ok(Launch::Application {
        activation: Activation::ShareSelection(intent),
        compact,
    })
}

fn exclusive(
    mut arguments: impl Iterator<Item = OsString>,
    launch: Launch,
) -> Result<Launch, String> {
    if arguments.next().is_some() {
        Err("Unexpected arguments after the launch mode".into())
    } else {
        Ok(launch)
    }
}

fn absolute(path: PathBuf, cwd: &Path, source: EntrySource) -> Result<PathBuf, String> {
    if path.as_os_str().is_empty() {
        // Nemo actions with `Quote=double` expand non-local `%F` entries to `""`
        // (empty arguments) rather than omitting them.
        return Err(match source {
            EntrySource::FileManager => FILE_MANAGER_NON_LOCAL_ERROR,
            _ => "A selected path is empty",
        }
        .into());
    }
    #[cfg(windows)]
    if !path.is_absolute()
        && (path.has_root()
            || path
                .components()
                .any(|part| matches!(part, std::path::Component::Prefix(_))))
    {
        // Drive-relative paths depend on per-drive process state, not just cwd.
        return std::path::absolute(path).map_err(|error| error.to_string());
    }
    Ok(if path.is_absolute() {
        path
    } else {
        cwd.join(path)
    })
}
