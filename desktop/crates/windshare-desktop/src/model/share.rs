use super::{Action, ShareAge, ShareContents};
use crate::{
    localization::{Language, Text},
    sharing::{ShareLink, SharePublication},
};
use std::sync::Arc;
use windshare_host::{ConfigFailureKind, CreationBlock, RecoveryAction};
use windshare_ui::{Icon, Tone};

/// How a share blocked in [`ShareState::AwaitingConfiguration`] can recover.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ConfigurationRecovery {
    /// Process environment prevents reading or writing settings until restart.
    RestartRequired,
    /// Path-shape or pending-commit failure outside the settings file itself;
    /// fix the filesystem externally, then retry with saved settings.
    RetryAfterFilesystemRepair,
    /// Existing settings file cannot be loaded (and therefore cannot be updated
    /// through read-modify-write setup); repair it externally, then retry.
    RetryAfterSettingsRepair,
    /// Missing explicit settings file can be created through the setup form or
    /// loaded by retrying after external creation.
    ConfigureOrRetrySettings,
    /// Relay or receiver-website setup can resolve or bypass the block.
    Configure,
}

impl ConfigurationRecovery {
    pub const fn can_configure(self) -> bool {
        matches!(self, Self::ConfigureOrRetrySettings | Self::Configure)
    }

    pub const fn can_retry_saved_settings(self) -> bool {
        matches!(
            self,
            Self::RetryAfterFilesystemRepair
                | Self::RetryAfterSettingsRepair
                | Self::ConfigureOrRetrySettings
        )
    }

    pub const fn uses_reason_caption(self) -> bool {
        matches!(
            self,
            Self::RetryAfterSettingsRepair | Self::ConfigureOrRetrySettings | Self::Configure
        )
    }
}

const fn classify_configuration_recovery(
    blocking: CreationBlock,
    error: Option<&ShareError>,
) -> ConfigurationRecovery {
    match blocking.recovery {
        RecoveryAction::RepairSettings => match error {
            Some(ShareError::Config(config)) => match config.kind {
                ConfigFailureKind::EmptyEnvPath => ConfigurationRecovery::RestartRequired,
                // FileStore transactions treat a missing explicit settings file
                // as an empty document on write, so setup can create it directly.
                ConfigFailureKind::NotFound => ConfigurationRecovery::ConfigureOrRetrySettings,
                // Path-shape and pending-commit failures are not edits to the
                // settings file itself, so omit the generic "repair the
                // settings file" prefix while keeping Retry available once the
                // filesystem is fixed outside WindShare.
                ConfigFailureKind::NotRegularFile
                | ConfigFailureKind::ParentNotDirectory
                | ConfigFailureKind::CommitPending
                | ConfigFailureKind::CommitUnknown
                | ConfigFailureKind::CorruptCommit => {
                    ConfigurationRecovery::RetryAfterFilesystemRepair
                }
                // Settings transactions re-read existing files before writing,
                // so the setup form cannot overwrite unreadable, oversized, or
                // invalid files.
                ConfigFailureKind::PermissionDenied
                | ConfigFailureKind::StorageIo
                | ConfigFailureKind::Oversized
                | ConfigFailureKind::RepeatedMember
                | ConfigFailureKind::InvalidRelay
                | ConfigFailureKind::InvalidFrontend
                | ConfigFailureKind::InvalidContent => {
                    ConfigurationRecovery::RetryAfterSettingsRepair
                }
            },
            _ => ConfigurationRecovery::RetryAfterSettingsRepair,
        },
        RecoveryAction::Configure
        | RecoveryAction::CheckProxySettings
        | RecoveryAction::RepairTrustState
        | RecoveryAction::ReplaceBuild
        | RecoveryAction::Retry => ConfigurationRecovery::Configure,
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ShareError {
    CloudPlaceholder {
        path: Option<String>,
    },
    SourceUnsupported {
        path: Option<String>,
    },
    SourceMissing {
        path: Option<String>,
    },
    SourceAccessDenied {
        path: Option<String>,
    },
    SourceChanged {
        path: Option<String>,
    },
    SourceUnavailable {
        path: Option<String>,
    },
    SourceInvalidName {
        path: Option<String>,
        detail: Option<windshare_host::SourceInvalidName>,
    },
    SourceFilesystemRoot {
        path: Option<String>,
    },
    SelectionCollision {
        first_path: String,
        second_path: String,
    },
    RelayAnonymousDisallowed {
        has_account: bool,
    },
    Config(windshare_host::ConfigFailure),
    Message(String),
}

impl ShareError {
    pub fn from_failure(failure: &windshare_host::Failure, has_account: bool) -> Self {
        if let Some(config) = failure.config_failure.as_deref() {
            return Self::Config(config.clone());
        }
        let source_path = || {
            failure
                .source_path
                .as_deref()
                .filter(|path| !path.is_empty())
                .map(str::to_owned)
        };
        match failure.engine_code.as_deref() {
            Some("source_cloud_placeholder") => Self::CloudPlaceholder {
                path: source_path(),
            },
            Some("source_unsupported") => Self::SourceUnsupported {
                path: source_path(),
            },
            Some("source_missing") => Self::SourceMissing {
                path: source_path(),
            },
            Some("source_access_denied") => Self::SourceAccessDenied {
                path: source_path(),
            },
            Some("source_changed") => Self::SourceChanged {
                path: source_path(),
            },
            Some("source_unavailable") => Self::SourceUnavailable {
                path: source_path(),
            },
            Some("source_invalid_name") => Self::SourceInvalidName {
                path: source_path(),
                detail: failure.source_invalid_name.as_deref().cloned(),
            },
            Some("source_filesystem_root") => Self::SourceFilesystemRoot {
                path: source_path(),
            },
            Some("selection_collision") => failure
                .selection_collision
                .as_ref()
                .filter(|collision| {
                    !collision.first_path.is_empty() && !collision.second_path.is_empty()
                })
                .map_or_else(
                    || Self::Message(failure.message.clone()),
                    |collision| Self::SelectionCollision {
                        first_path: collision.first_path.clone(),
                        second_path: collision.second_path.clone(),
                    },
                ),
            Some("relay_anonymous_disallowed") => Self::RelayAnonymousDisallowed { has_account },
            _ => Self::Message(failure.message.clone()),
        }
    }

    pub fn message(&self, locale: Language) -> String {
        locale.share_error(self)
    }

    /// True when retrying the exact same selected path(s) cannot succeed even
    /// after following the error guidance (renaming or selecting different items).
    pub const fn requires_new_selection(&self) -> bool {
        matches!(
            self,
            Self::SourceInvalidName { .. }
                | Self::SourceFilesystemRoot { .. }
                | Self::SelectionCollision { .. }
                | Self::SourceUnsupported { .. }
        )
    }
}

#[derive(Clone, Debug)]
pub enum ShareSource {
    Preview,
    Native { operation_id: String },
}

#[derive(Clone, Copy)]
pub enum StartupWait {
    RetryAt(u64),
    Proxy(windshare_host::ProxyProblem),
}

#[derive(Clone)]
pub enum ShareState {
    AwaitingAuthorization {
        authorization: windshare_host::ShareAuthorization,
        relay_alternatives: Option<windshare_host::RelayAlternatives>,
    },
    AwaitingConfiguration {
        blocking: windshare_host::CreationBlock,
        error: Option<ShareError>,
    },
    AwaitingNetwork {
        blocking: windshare_host::CreationBlock,
        error: Option<ShareError>,
    },
    Preparing {
        wait: Option<StartupWait>,
        error: Option<ShareError>,
    },
    Live {
        publication: SharePublication,
        idle: Option<windshare_host::ShareIdle>,
        relay_status: Option<windshare_host::RelayStatus>,
    },
    /// Stop or cancel has been requested and local serving is closed while
    /// background relay deregistration completes.
    Stopping {
        cancelled: bool,
    },
    Stopped {
        reason: windshare_host::StopReason,
        error: Option<ShareError>,
    },
    Cancelled {
        error: Option<ShareError>,
    },
    Failed {
        error: Option<ShareError>,
        authorization: Option<windshare_host::ShareAuthorization>,
    },
}

#[derive(Clone)]
pub struct Share {
    pub id: usize,
    pub source: ShareSource,
    pub name: String,
    pub contents: ShareContents,
    pub size: Option<String>,
    pub age: ShareAge,
    pub tone: Tone,
    pub symbol: Icon,
    pub omissions: Option<Arc<windshare_host::SourceOmissions>>,
    pub state: ShareState,
}

impl Share {
    pub const fn relay_notice(&self) -> Option<Text> {
        match self.state {
            ShareState::Live {
                relay_status: Some(windshare_host::RelayStatus::Recovering),
                ..
            } => Some(Text::RelayReconnecting),
            ShareState::Preparing {
                wait: Some(StartupWait::Proxy(problem)),
                ..
            }
            | ShareState::Live {
                relay_status: Some(windshare_host::RelayStatus::WaitingForProxy(problem)),
                ..
            } => Some(match problem {
                windshare_host::ProxyProblem::Connection => Text::ProxyRetrying,
                windshare_host::ProxyProblem::Authentication => Text::ProxyAuth,
                windshare_host::ProxyProblem::Certificate => Text::ProxyCertificate,
            }),
            ShareState::Live {
                relay_status: Some(windshare_host::RelayStatus::Unavailable),
                ..
            } => Some(Text::RelayUnavailable),
            _ => None,
        }
    }

    pub const fn error(&self) -> Option<&ShareError> {
        match &self.state {
            ShareState::AwaitingConfiguration { error, .. }
            | ShareState::AwaitingNetwork { error, .. }
            | ShareState::Preparing { error, .. }
            | ShareState::Stopped { error, .. }
            | ShareState::Cancelled { error }
            | ShareState::Failed { error, .. } => error.as_ref(),
            ShareState::AwaitingAuthorization { .. }
            | ShareState::Live { .. }
            | ShareState::Stopping { .. } => None,
        }
    }

    pub fn error_message(&self, locale: Language) -> Option<String> {
        self.error().map(|error| error.message(locale))
    }

    pub fn reported_omissions(&self) -> Option<&Arc<windshare_host::SourceOmissions>> {
        self.omissions
            .as_ref()
            .filter(|omissions| omissions.count > 0)
    }

    pub const fn authorization(&self) -> Option<&windshare_host::ShareAuthorization> {
        match &self.state {
            ShareState::AwaitingAuthorization { authorization, .. } => Some(authorization),
            ShareState::Failed { authorization, .. } => authorization.as_ref(),
            _ => None,
        }
    }

    pub const fn live(&self) -> bool {
        matches!(self.state, ShareState::Live { .. })
    }

    pub const fn has_link_stage(&self) -> bool {
        matches!(
            self.state,
            ShareState::Preparing { .. } | ShareState::Live { .. }
        )
    }

    pub const fn finished(&self) -> bool {
        matches!(
            self.state,
            ShareState::Stopping { .. }
                | ShareState::Stopped { .. }
                | ShareState::Cancelled { .. }
                | ShareState::Failed { .. }
        )
    }

    pub const fn live_publication(&self) -> Option<&SharePublication> {
        match &self.state {
            ShareState::Live { publication, .. } => Some(publication),
            _ => None,
        }
    }

    pub fn usable_link(&self, browser_trace: bool) -> Option<&ShareLink> {
        self.live_publication()
            .map(|publication| publication.primary(browser_trace))
    }

    pub fn is_traced(&self, browser_trace: bool) -> bool {
        self.live_publication()
            .is_some_and(|publication| publication.is_traced(browser_trace))
    }

    pub fn display_name(&self) -> String {
        if matches!(self.error(), Some(ShareError::SourceInvalidName { .. })) {
            Language::safe_invalid_catalog_name(&self.name)
        } else {
            Language::safe_display_name(&self.name)
        }
    }

    pub const fn requires_new_selection(&self) -> bool {
        matches!(
            &self.state,
            ShareState::Failed {
                error: Some(error),
                authorization: None,
            } if error.requires_new_selection()
        )
    }

    pub fn description(&self, locale: Language) -> String {
        match (self.contents, &self.size) {
            (ShareContents::Selected(1), Some(size)) => size.clone(),
            (contents, Some(size)) => format!("{} · {size}", contents.description(locale)),
            (contents, None) => contents.description(locale),
        }
    }

    pub const fn visual_tone(&self) -> Tone {
        match self.state {
            ShareState::Failed { .. } => Tone::Rose,
            ShareState::Stopping { .. }
            | ShareState::Stopped { .. }
            | ShareState::Cancelled { .. } => Tone::Neutral,
            _ => self.tone,
        }
    }

    pub const fn status(&self) -> (Text, Tone) {
        match self.state {
            ShareState::AwaitingAuthorization {
                relay_alternatives: Some(_),
                ..
            }
            | ShareState::Preparing { .. } => (Text::PreparingLink, Tone::Peach),
            ShareState::AwaitingAuthorization { .. } => (Text::AuthorizationRequired, Tone::Peach),
            ShareState::AwaitingConfiguration { .. } => (Text::SharingSetup, Tone::Peach),
            ShareState::AwaitingNetwork { blocking, .. } => match blocking.recovery {
                RecoveryAction::CheckProxySettings => (Text::CheckProxySettings, Tone::Peach),
                _ => (Text::NetworkUnavailable, Tone::Peach),
            },
            ShareState::Live { .. } => (Text::Sharing, Tone::Mint),
            ShareState::Stopped {
                reason: windshare_host::StopReason::ShareIdleExpired,
                ..
            } => (Text::ShareIdleExpired, Tone::Neutral),
            ShareState::Stopping { cancelled: false } | ShareState::Stopped { .. } => {
                (Text::ShareStopped, Tone::Neutral)
            }
            ShareState::Stopping { cancelled: true } | ShareState::Cancelled { .. } => {
                (Text::ShareCancelled, Tone::Neutral)
            }
            ShareState::Failed { .. } => (Text::ShareFailed, Tone::Rose),
        }
    }

    pub const fn configuration_recovery(&self) -> Option<ConfigurationRecovery> {
        match &self.state {
            ShareState::AwaitingConfiguration { blocking, error } => {
                Some(classify_configuration_recovery(*blocking, error.as_ref()))
            }
            _ => None,
        }
    }

    pub const fn control(&self) -> (Text, Icon, Action) {
        match &self.state {
            ShareState::AwaitingAuthorization {
                relay_alternatives: Some(_),
                ..
            } => (
                Text::SettingsAccount,
                Icon::Settings,
                Action::ConfigureShare(self.id),
            ),
            ShareState::AwaitingAuthorization { authorization, .. }
            | ShareState::Failed {
                authorization: Some(authorization),
                ..
            } => {
                let (label, icon) = match authorization {
                    windshare_host::ShareAuthorization::SelfHosted { .. } => {
                        (Text::ApproveDevice, Icon::Shield)
                    }
                    windshare_host::ShareAuthorization::Official => {
                        (Text::AuthorizationRequired, Icon::Settings)
                    }
                };
                (label, icon, Action::ConfigureShare(self.id))
            }
            ShareState::AwaitingConfiguration { blocking, error } => {
                match classify_configuration_recovery(*blocking, error.as_ref()) {
                    ConfigurationRecovery::RestartRequired => {
                        (Text::Cancel, Icon::Close, Action::StopShare(self.id))
                    }
                    ConfigurationRecovery::RetryAfterFilesystemRepair
                    | ConfigurationRecovery::RetryAfterSettingsRepair => (
                        Text::RetryConnection,
                        Icon::Refresh,
                        Action::UseSavedSettings(self.id),
                    ),
                    ConfigurationRecovery::ConfigureOrRetrySettings
                    | ConfigurationRecovery::Configure => (
                        Text::SharingSetup,
                        Icon::Settings,
                        Action::ConfigureShare(self.id),
                    ),
                }
            }
            ShareState::AwaitingNetwork { .. } => (
                Text::RetryConnection,
                Icon::Refresh,
                Action::ResumeShare(self.id),
            ),
            ShareState::Preparing { .. } => (Text::Cancel, Icon::Close, Action::StopShare(self.id)),
            ShareState::Live { .. } => (Text::StopSharing, Icon::Close, Action::StopShare(self.id)),
            ShareState::Failed {
                error: Some(error),
                authorization: None,
            } if error.requires_new_selection() => (Text::NewShare, Icon::Plus, Action::NewShare),
            ShareState::Stopping { .. }
            | ShareState::Stopped { .. }
            | ShareState::Cancelled { .. }
            | ShareState::Failed {
                authorization: None,
                ..
            } => (Text::ShareAgain, Icon::Refresh, Action::ShareAgain(self.id)),
        }
    }
}

#[cfg(test)]
#[path = "share_tests.rs"]
mod tests;
