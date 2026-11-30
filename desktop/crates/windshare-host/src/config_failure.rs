use serde::Deserialize;

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ConfigFailureKind {
    EmptyEnvPath,
    NotFound,
    PermissionDenied,
    ParentNotDirectory,
    DestinationNotRegular,
    CorruptCommit,
    Unreadable,
    Oversized,
    RepeatedMember,
    InvalidRelay,
    InvalidFrontend,
    InvalidContent,
}

#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ConfigPathOrigin {
    #[default]
    Default,
    Environment,
    Explicit,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ConfigFailure {
    pub kind: ConfigFailureKind,
    #[serde(default)]
    pub origin: ConfigPathOrigin,
    #[serde(default)]
    pub path: Option<String>,
    #[serde(default)]
    pub detail: Option<String>,
}
