use crate::{EntrySource, IntentId, ShareIntent};
use serde::{Deserialize, Deserializer, Serialize};

// Native path units cost more than UTF-8 on the wire. Host request validation
// separately enforces its 256 KiB JSON envelope before any engine submission.
pub const MAX_MESSAGE_BYTES: usize = 2 * 1024 * 1024;
pub const MAX_ACTIVATION_TOKEN_BYTES: usize = 512;
pub const PRESENTATION_CAPACITY: usize = 32;

/// Validated Wayland/compositor foreground activation token (`XDG_ACTIVATION_TOKEN`).
///
/// Enforces non-empty, bounded, control-character-free invariants at construction and
/// deserialization so malformed tokens never cross IPC or reach compositor calls.
#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
#[serde(transparent)]
pub struct ActivationToken(String);

impl ActivationToken {
    pub fn parse(raw: impl Into<String>) -> Option<Self> {
        let token = raw.into();
        if Self::is_valid(&token) {
            Some(Self(token))
        } else {
            None
        }
    }

    pub fn as_str(&self) -> &str {
        &self.0
    }

    fn is_valid(token: &str) -> bool {
        !token.is_empty()
            && token.len() <= MAX_ACTIVATION_TOKEN_BYTES
            && !token.chars().any(char::is_control)
    }
}

impl<'de> Deserialize<'de> for ActivationToken {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let raw = String::deserialize(deserializer)?;
        Self::parse(raw).ok_or_else(|| serde::de::Error::custom("invalid activation token"))
    }
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(
    tag = "kind",
    content = "intent",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum Activation {
    ShowWindow,
    ShareSelection(ShareIntent),
}

impl Activation {
    pub const fn source(&self) -> Option<EntrySource> {
        match self {
            Self::ShowWindow => None,
            Self::ShareSelection(intent) => Some(intent.source),
        }
    }
}

/// Payload exchanged between a shell handoff (`--dispatch`) and its invoker.
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct DispatchEnvelope {
    pub activation: Activation,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub activation_token: Option<ActivationToken>,
}

/// Explicit receipt confirmation returned by a `--dispatch` process before taking
/// ownership of a shell handoff.
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(
    tag = "status",
    content = "message",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum DispatchAck {
    Accepted,
    Rejected(String),
}

impl DispatchAck {
    pub const DEFAULT_REJECTION: &str = "Dispatcher rejected the selection";

    pub fn rejected(message: impl Into<String>) -> Self {
        Self::Rejected(Self::normalize_rejection_message(message.into()))
    }

    pub fn normalize_rejection_message(message: String) -> String {
        if message.trim().is_empty() {
            Self::DEFAULT_REJECTION.to_owned()
        } else {
            message
        }
    }
}

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Phase {
    Starting,
    Running,
    Closing,
}

/// How the running instance should handle window foregrounding for an IPC activation.
#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(
    tag = "mode",
    content = "token",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum ForegroundPresentation {
    /// Initial window creation already handled foreground activation (for example,
    /// GPUI consuming `XDG_ACTIVATION_TOKEN` when a cold-started Linux owner opens).
    AlreadyHandled,
    /// Bring the window to the foreground using platform defaults.
    #[default]
    Focus,
    /// Activate the window using a compositor-issued `XDG_ACTIVATION_TOKEN`.
    WithToken(ActivationToken),
}

impl ForegroundPresentation {
    pub fn from_token(token: Option<ActivationToken>) -> Self {
        token.map_or(Self::Focus, Self::WithToken)
    }

    pub const fn token(&self) -> Option<&ActivationToken> {
        match self {
            Self::WithToken(token) => Some(token),
            Self::AlreadyHandled | Self::Focus => None,
        }
    }

    pub const fn needs_present(&self) -> bool {
        !matches!(self, Self::AlreadyHandled)
    }

    pub const fn mode_label(&self) -> &'static str {
        match self {
            Self::AlreadyHandled => "already_handled",
            Self::Focus => "focus",
            Self::WithToken(_) => "with_token",
        }
    }
}

/// Only one side should present a rejected selection. A sender forwarding
/// independent requests can aggregate failures even if the next share succeeds.
#[derive(Clone, Copy, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum SelectionFeedback {
    #[default]
    Window,
    Sender,
}

impl SelectionFeedback {
    #[expect(
        clippy::trivially_copy_pass_by_ref,
        reason = "Serde borrows fields for skip_serializing_if"
    )]
    const fn is_window(&self) -> bool {
        matches!(self, Self::Window)
    }
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(tag = "request", rename_all = "snake_case", deny_unknown_fields)]
pub enum Request {
    Probe,
    Activate {
        instance: IntentId,
        activation: Activation,
        #[serde(
            default,
            skip_serializing_if = "crate::ConfigRequirement::is_unspecified"
        )]
        config: crate::ConfigRequirement,
        #[serde(default)]
        foreground: ForegroundPresentation,
        #[serde(default, skip_serializing_if = "SelectionFeedback::is_window")]
        selection_feedback: SelectionFeedback,
    },
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(tag = "reply", rename_all = "snake_case", deny_unknown_fields)]
pub enum Reply {
    Status { instance: IntentId, phase: Phase },
    Accepted { instance: IntentId },
    Closing,
    Starting,
    InvalidSelection { error: crate::SelectionError },
    Rejected { message: String },
}

#[derive(Debug)]
pub enum EncodeError {
    Serialize(serde_json::Error),
    TooLarge { bytes: usize },
}

impl std::fmt::Display for EncodeError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Serialize(error) => write!(formatter, "Could not encode the request: {error}"),
            Self::TooLarge { .. } => formatter.write_str(
                "The selected paths are too long to send together. Select fewer files or folders and try again.",
            ),
        }
    }
}

impl std::error::Error for EncodeError {}

/// Only payloads that passed the IPC size check can reach a channel writer.
pub struct EncodedMessage(Vec<u8>);

impl std::ops::Deref for EncodedMessage {
    type Target = [u8];

    fn deref(&self) -> &[u8] {
        &self.0
    }
}

/// # Errors
/// Rejects serialization failures and messages larger than the IPC bound.
pub fn encode<T: Serialize>(value: &T) -> Result<EncodedMessage, EncodeError> {
    let bytes = serde_json::to_vec(value).map_err(EncodeError::Serialize)?;
    if bytes.len() > MAX_MESSAGE_BYTES {
        return Err(EncodeError::TooLarge { bytes: bytes.len() });
    }
    Ok(EncodedMessage(bytes))
}

/// # Errors
/// Rejects invalid or oversized activation messages.
pub fn decode<T: serde::de::DeserializeOwned>(bytes: &[u8]) -> Result<T, String> {
    if bytes.len() > MAX_MESSAGE_BYTES {
        return Err("Activation message exceeds the local transport limit".into());
    }
    serde_json::from_slice(bytes).map_err(|error| error.to_string())
}
