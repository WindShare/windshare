use crate::{Activation, EntrySource, ShareIntent};
use std::{
    ffi::{OsStr, OsString},
    path::{Path, PathBuf},
};

pub enum Launch {
    Application {
        activation: Activation,
        compact: bool,
    },
    Dispatch {
        endpoint: String,
    },
    Preview {
        compact: bool,
        delay_ms: u64,
    },
    HostCheck,
    IdentityCheck,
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
            Self::Application { .. } | Self::Dispatch { .. } | Self::Preview { .. } => {
                LaunchKind::UserFacing
            }
        }
    }
}

const DEFAULT_PREVIEW_DELAY_MS: u64 = 1_900;
const SHARE_DELAY_FLAG_PREFIX: &str = "--share-delay-ms=";

/// Classifies leading flags before full argument parsing so platform startup
/// hooks and pre-parse errors skip user-facing handling for diagnostic probes
/// without treating positional file paths as flags.
pub fn classify(arguments: &[OsString]) -> LaunchKind {
    for argument in arguments {
        match argument.to_str() {
            Some("--host-check" | "--identity-check") => return LaunchKind::Diagnostic,
            Some("--compact" | "--preview") => {}
            Some(value) if matches!(parse_share_delay(value), Some(Ok(_))) => {}
            _ => return LaunchKind::UserFacing,
        }
    }
    LaunchKind::UserFacing
}

/// Extracts the `--dispatch <endpoint>` identifier when `arguments` select
/// shell handoff mode, without touching the filesystem or current directory.
pub fn dispatch_endpoint(arguments: &[OsString]) -> Option<String> {
    if !arguments.iter().any(|arg| arg == "--dispatch") {
        return None;
    }
    match parse(arguments.iter().cloned(), Path::new("/")) {
        Ok(Launch::Dispatch { endpoint }) => Some(endpoint),
        _ => None,
    }
}

/// # Errors
/// Returns an actionable argument error tagged with whether the caller invoked a
/// diagnostic probe, without converting native paths to text.
pub fn parse(
    arguments: impl IntoIterator<Item = OsString>,
    cwd: &Path,
) -> Result<Launch, ParseError> {
    let mut arguments = arguments.into_iter();
    let mut compact = false;
    let mut preview = false;
    let mut delay_ms = DEFAULT_PREVIEW_DELAY_MS;
    while let Some(argument) = arguments.next() {
        match argument.to_str() {
            Some("--host-check") => {
                return exclusive(arguments, Launch::HostCheck).map_err(ParseError::diagnostic);
            }
            Some("--identity-check") => {
                return exclusive(arguments, Launch::IdentityCheck).map_err(ParseError::diagnostic);
            }
            Some("--dispatch") => {
                let endpoint = arguments
                    .next()
                    .ok_or_else(|| ParseError::user_facing("Missing dispatcher endpoint".into()))?
                    .into_string()
                    .map_err(|_| ParseError::user_facing("Invalid dispatcher endpoint".into()))?;
                uuid::Uuid::parse_str(&endpoint)
                    .map_err(|_| ParseError::user_facing("Invalid dispatcher endpoint".into()))?;
                return exclusive(arguments, Launch::Dispatch { endpoint })
                    .map_err(ParseError::user_facing);
            }
            Some("--compact") => compact = true,
            Some("--preview") => preview = true,
            Some("--live-share") if !preview => {
                return share_launch(arguments, cwd, EntrySource::CommandLine, compact)
                    .map_err(ParseError::user_facing);
            }
            Some("--file-manager-share") if !preview => {
                return share_launch(arguments, cwd, EntrySource::FileManager, compact)
                    .map_err(ParseError::user_facing);
            }
            Some(value) => match parse_share_delay(value) {
                Some(Ok(parsed)) => delay_ms = parsed,
                Some(Err(message)) => return Err(ParseError::user_facing(message.into())),
                None => return Err(unsupported_argument(argument.as_os_str())),
            },
            None => return Err(unsupported_argument(argument.as_os_str())),
        }
    }
    Ok(if preview {
        Launch::Preview { compact, delay_ms }
    } else {
        Launch::Application {
            activation: Activation::ShowWindow,
            compact,
        }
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
    compact: bool,
) -> Result<Launch, String> {
    let roots = arguments
        .map(|path| absolute(PathBuf::from(path), cwd))
        .collect::<Result<Vec<_>, _>>()?;
    let intent = ShareIntent::new(source, roots);
    intent.validate()?;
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

fn absolute(path: PathBuf, cwd: &Path) -> Result<PathBuf, String> {
    if path.as_os_str().is_empty() {
        return Err("A selected path is empty".into());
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
