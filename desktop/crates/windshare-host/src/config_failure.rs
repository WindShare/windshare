use serde::Deserialize;

#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ConfigAccessOp {
    #[default]
    Load,
    Save,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ConfigFailureKind {
    EmptyEnvPath,
    NotFound,
    PermissionDenied,
    ParentNotDirectory,
    NotRegularFile,
    CorruptCommit,
    CommitPending,
    CommitUnknown,
    StorageIo,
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

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ConfigFailureReason {
    RepeatedCaseInsensitive,
    RelayNumericHost,
    RelayWhitespace,
    RelayEmptyPort,
    RelayInvalidPort,
    RelayUrlFormat,
    RelayReservedQuery,
    DuplicateRelayIdentity,
    AmbiguousRelayMount,
    ActiveRelaySelection,
    TooManyActiveRelays,
    FrontendWhitespace,
    FrontendEmptyPort,
    FrontendUrlFormat,
    FrontendInvalidHost,
    FrontendInvalidPort,
    TooManyBootstrapNodes,
    InvalidBootstrapNode,
    InvalidRelayMetadataUrl,
    DiskFull,
    ReadOnlyFilesystem,
    FileInUse,
    InvalidPath,
    SymlinkLoop,
    StorageUnavailable,
    #[serde(other)]
    Unknown,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ConfigFailure {
    #[serde(default)]
    pub operation: ConfigAccessOp,
    pub kind: ConfigFailureKind,
    #[serde(default)]
    pub origin: ConfigPathOrigin,
    #[serde(default)]
    pub path: Option<String>,
    #[serde(default)]
    pub field: Option<String>,
    #[serde(default)]
    pub member: Option<String>,
    #[serde(default)]
    pub reason: Option<ConfigFailureReason>,
    #[serde(default)]
    pub reason_arg: Option<String>,
}

#[cfg(test)]
#[path = "config_failure_tests.rs"]
mod tests;
