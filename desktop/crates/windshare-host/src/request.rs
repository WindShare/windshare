use serde::Serialize;

#[cfg(test)]
#[path = "request_tests.rs"]
mod tests;

pub enum ReloadOrigin {
    Automatic,
    UserRetry,
}

#[derive(Clone, Copy, Debug, Serialize, PartialEq, Eq)]
pub struct ConflictPageRequest {
    pub revision: u64,
    pub offset: usize,
}

#[derive(Serialize)]
#[serde(tag = "command", rename_all = "snake_case")]
pub enum Command {
    Preferences,
    RelayRecovery {
        #[serde(skip_serializing)]
        reply: async_channel::Sender<crate::RelayRecovery>,
    },
    RetryRelayRevocations {
        relay_url: String,
        #[serde(skip_serializing)]
        reply: async_channel::Sender<()>,
    },
    SetSenderTrace {
        sender_trace: bool,
    },
    ReloadAccountSelection {
        #[serde(skip_serializing)]
        origin: ReloadOrigin,
    },
    SetAccountView {
        account_view_visible: bool,
    },
    Account {
        operation_id: String,
        account: crate::AccountCommand,
    },
    RedeemSupershareCode {
        operation_id: String,
        supershare: crate::supershare::SuperShareInput,
    },
    Create {
        operation_id: String,
        paths: Vec<String>,
    },
    Repeat {
        operation_id: String,
        source_operation_id: String,
    },
    Cancel {
        operation_id: String,
    },
    Pickup {
        operation_id: String,
        task_id: String,
        pickup: crate::PickupAction,
        #[serde(skip_serializing)]
        reply: async_channel::Sender<crate::PickupReply>,
    },
    ExtendIdleTimeout {
        #[serde(skip_serializing)]
        operation_id: String,
        task_id: String,
        idle_hours: u8,
    },
    Stop {
        /// Retained locally to release the stop fence and correlate logs
        /// without altering the host's task-scoped wire contract.
        #[serde(skip_serializing)]
        operation_id: String,
        task_id: String,
    },
    Configure {
        operation_id: String,
        setup: SetupInput,
    },
    ConfirmConsole {
        setup_id: String,
    },
    GuestSetup {
        setup_id: String,
    },
    CancelSetup {
        setup_id: String,
    },
    Resume {
        operation_id: String,
    },
    UseSavedSettings {
        operation_id: String,
    },
    SwitchRelay {
        operation_id: String,
        relay_url: String,
    },
    ReceiveOpen {
        receive: crate::model::ReceiveWireInput,
        /// Retained locally to correlate in-flight open replies and ignore stale
        /// acknowledgements or errors without altering the wire contract.
        #[serde(skip_serializing)]
        pending_id: u64,
    },
    ReceiveRetrySession {
        receive: crate::model::ReceiveWireInput,
        #[serde(skip_serializing)]
        pending_id: u64,
    },
    ReceiveBrowse {
        receive: crate::model::ReceiveWireInput,
    },
    ReceiveDismissPageError {
        receive: crate::model::ReceiveWireInput,
    },
    ReceiveCloseSession,
    ReceiveDownload {
        operation_id: String,
        #[serde(skip_serializing)]
        origin: crate::DownloadOrigin,
        receive: crate::model::ReceiveWireInput,
        /// Retained locally to release the optimistic launch fence when this
        /// exact command settles without altering the wire contract.
        #[serde(skip_serializing)]
        pending_id: u64,
    },
    ReceiveConflictPage {
        operation_id: String,
        conflict_page: ConflictPageRequest,
        #[serde(skip_serializing)]
        reply: async_channel::Sender<Vec<crate::ReceiveItemFailure>>,
    },
    ReceivePause {
        operation_id: String,
    },
    ReceiveResume {
        #[serde(flatten)]
        launch: crate::TransferLaunch,
        #[serde(skip_serializing_if = "Option::is_none")]
        restart_checkpoint: Option<String>,
        #[serde(skip_serializing_if = "Option::is_none")]
        receive: Option<crate::model::ReceiveWireInput>,
        #[serde(skip_serializing)]
        pending_id: u64,
    },
    ReceiveRedownload {
        #[serde(flatten)]
        launch: crate::TransferLaunch,
        discard: crate::DiscardIntent,
        #[serde(skip_serializing_if = "Option::is_none")]
        receive: Option<crate::model::ReceiveWireInput>,
        #[serde(skip_serializing)]
        pending_id: u64,
    },
    ReceiveDiscard {
        operation_id: String,
        discard: crate::DiscardIntent,
    },
    ReceiveDismiss {
        operation_id: String,
    },
    ReceiveClearCompleted,
    ReceiveRefreshRetained {
        receive: crate::model::ReceiveWireInput,
    },
}

#[derive(Default, Serialize)]
#[serde(untagged)]
pub enum RelayAccess {
    #[default]
    Pair,
    Installation(InstallationDecision),
    Key {
        access_key: String,
    },
}

#[derive(Serialize)]
#[serde(tag = "installation_action", rename_all = "snake_case")]
pub enum InstallationDecision {
    Resume { attempt: String },
    Restart { attempt: String },
    Replace { attempt: String, access_key: String },
    Abandon { attempt: String },
}

#[derive(Default, Serialize)]
pub struct SetupInput {
    pub id: String,
    pub relay_url: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub relay_operation: Option<crate::RelayOperation>,
    pub front_url: String,
    #[serde(flatten)]
    pub access: RelayAccess,
    pub preference: Option<crate::PreferenceEdit>,
}

#[derive(Serialize)]
pub struct Request<C = Command> {
    pub id: String,
    #[serde(flatten)]
    pub command: C,
}

#[cfg_attr(test, derive(Debug))]
#[derive(Default)]
struct CommandLog<'a> {
    command: &'static str,
    action: Option<&'static str>,
    operation_id: Option<&'a str>,
    source_operation_id: Option<&'a str>,
    task_id: Option<&'a str>,
    setup_id: Option<&'a str>,
    path_count: Option<usize>,
}

impl Request {
    pub fn log_submission(&self, session_id: &str) {
        // The wire command carries credentials. Keep each diagnostic field explicit
        // so adding a wire field cannot silently put it in a support log.
        let fields = self.command.log_fields();
        tracing::info!(
            event = "desktop.host_request",
            %session_id,
            request_id = %self.id,
            command = fields.command,
            action = fields.action,
            operation_id = fields.operation_id,
            source_operation_id = fields.source_operation_id,
            task_id = fields.task_id,
            setup_id = fields.setup_id,
            path_count = fields.path_count,
        );
    }
}

impl Command {
    fn log_fields(&self) -> CommandLog<'_> {
        let mut fields = CommandLog::default();
        let command = match self {
            Self::Preferences => "preferences",
            Self::RelayRecovery { .. } => "relay_recovery",
            Self::RetryRelayRevocations { .. } => "retry_relay_revocations",
            Self::SetSenderTrace { sender_trace } => {
                fields.action = Some(if *sender_trace { "enable" } else { "disable" });
                "set_sender_trace"
            }
            Self::ReloadAccountSelection { .. } => "reload_account_selection",
            Self::SetAccountView {
                account_view_visible,
            } => {
                fields.action = Some(if *account_view_visible {
                    "show"
                } else {
                    "hide"
                });
                "set_account_view"
            }
            Self::Account {
                operation_id,
                account,
            } => {
                fields.operation_id = Some(operation_id);
                fields.action = Some(account.action());
                "account"
            }
            Self::RedeemSupershareCode { operation_id, .. } => {
                fields.operation_id = Some(operation_id);
                "redeem_supershare_code"
            }
            Self::Create {
                operation_id,
                paths,
            } => {
                fields.operation_id = Some(operation_id);
                fields.path_count = Some(paths.len());
                "create"
            }
            Self::Repeat {
                operation_id,
                source_operation_id,
            } => {
                fields.operation_id = Some(operation_id);
                fields.source_operation_id = Some(source_operation_id);
                "repeat"
            }
            Self::Cancel { operation_id } => {
                fields.operation_id = Some(operation_id);
                "cancel"
            }
            Self::Pickup {
                operation_id,
                task_id,
                pickup,
                ..
            } => {
                fields.operation_id = Some(operation_id);
                fields.task_id = Some(task_id);
                fields.action = Some(pickup.name());
                "pickup"
            }
            Self::ExtendIdleTimeout {
                operation_id,
                task_id,
                ..
            } => {
                fields.operation_id = Some(operation_id);
                fields.task_id = Some(task_id);
                "extend_idle_timeout"
            }
            Self::Stop {
                operation_id,
                task_id,
            } => {
                fields.operation_id = Some(operation_id);
                fields.task_id = Some(task_id);
                "stop"
            }
            Self::Configure {
                operation_id,
                setup,
            } => {
                fields.operation_id = (!operation_id.is_empty()).then_some(operation_id.as_str());
                fields.setup_id = Some(&setup.id);
                fields.action = setup.preference.as_ref().map(crate::PreferenceEdit::action);
                "configure"
            }
            Self::ConfirmConsole { setup_id } => {
                fields.setup_id = Some(setup_id);
                "confirm_console"
            }
            Self::GuestSetup { setup_id } => {
                fields.setup_id = Some(setup_id);
                "guest_setup"
            }
            Self::CancelSetup { setup_id } => {
                fields.setup_id = Some(setup_id);
                "cancel_setup"
            }
            Self::Resume { operation_id } => {
                fields.operation_id = Some(operation_id);
                "resume"
            }
            Self::UseSavedSettings { operation_id } => {
                fields.operation_id = Some(operation_id);
                "use_saved_settings"
            }
            Self::SwitchRelay { operation_id, .. } => {
                fields.operation_id = Some(operation_id);
                "switch_relay"
            }
            Self::ReceiveOpen { receive, .. } => {
                // Never log share URLs or decryption keys.
                fields.action = receive.connectivity.map(crate::ReceiveConnectivity::as_str);
                "receive_open"
            }
            Self::ReceiveRetrySession { .. } => "receive_retry_session",
            Self::ReceiveBrowse { .. } => "receive_browse",
            Self::ReceiveDismissPageError { .. } => "receive_dismiss_page_error",
            Self::ReceiveCloseSession => "receive_close_session",
            Self::ReceiveDownload {
                operation_id,
                receive,
                ..
            } => {
                // Never log destination paths, share URLs, or selected file names.
                fields.operation_id = Some(operation_id);
                fields.action = match receive.selection_mode.as_str() {
                    "all" => Some("all"),
                    "paths" => Some("paths"),
                    "nodes" => Some("nodes"),
                    _ => None,
                };
                let count = if receive.paths.is_empty() {
                    receive.include_directory_ids.len()
                        + receive.include_file_ids.len()
                        + receive.exclude_directory_ids.len()
                        + receive.exclude_file_ids.len()
                } else {
                    receive.paths.len()
                };
                fields.path_count = (count > 0).then_some(count);
                "receive_download"
            }
            Self::ReceiveConflictPage { operation_id, .. } => {
                fields.operation_id = Some(operation_id);
                "receive_conflict_page"
            }
            Self::ReceivePause { operation_id } => {
                fields.operation_id = Some(operation_id);
                "receive_pause"
            }
            Self::ReceiveResume {
                launch, receive, ..
            } => {
                fields.operation_id = Some(&launch.transfer_id);
                fields.action = receive
                    .as_ref()
                    .and_then(|input| input.connectivity)
                    .map(crate::ReceiveConnectivity::as_str);
                "receive_resume"
            }
            Self::ReceiveRedownload {
                launch, receive, ..
            } => {
                fields.operation_id = Some(&launch.transfer_id);
                fields.action = receive
                    .as_ref()
                    .and_then(|input| input.connectivity)
                    .map(crate::ReceiveConnectivity::as_str);
                "receive_redownload"
            }
            Self::ReceiveDiscard { operation_id, .. } => {
                fields.operation_id = Some(operation_id);
                "receive_discard"
            }
            Self::ReceiveDismiss { operation_id } => {
                fields.operation_id = Some(operation_id);
                "receive_dismiss"
            }
            Self::ReceiveClearCompleted => "receive_clear_completed",
            Self::ReceiveRefreshRetained { .. } => {
                // Never log the local download directory path.
                "receive_refresh_retained"
            }
        };
        CommandLog { command, ..fields }
    }
}

const MAXIMUM_REQUEST_BYTES: usize = 256 * 1024;

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum CommandValidationError {
    ReceiveSelectionTooLarge,
    RequestTooLarge,
    Serialize(String),
}

impl CommandValidationError {
    #[must_use]
    pub fn into_failure(self) -> crate::Failure {
        match self {
            Self::ReceiveSelectionTooLarge => crate::Failure::new(
                crate::Failure::CODE_RECEIVE_SELECTION_TOO_LARGE,
                "Too many selected items; download their containing folder instead",
            ),
            Self::RequestTooLarge => crate::Failure::new(
                crate::Failure::CODE_REQUEST_TOO_LARGE,
                "Request is too large",
            ),
            Self::Serialize(message) => crate::Failure::from(message),
        }
    }
}

impl Command {
    // Closing the panel withdraws the need for digits. Mutations belong to
    // the share and must still reach the host even if their caller has gone.
    pub(crate) fn abandoned_pickup_read(&self) -> bool {
        matches!(self, Self::Pickup {
            pickup: crate::PickupAction::Read { .. }, reply, ..
        } if reply.is_closed())
    }

    pub(crate) const fn pending_receive_id(&self) -> Option<u64> {
        match self {
            Self::ReceiveDownload { pending_id, .. }
            | Self::ReceiveResume { pending_id, .. }
            | Self::ReceiveRedownload { pending_id, .. } => Some(*pending_id),
            _ => None,
        }
    }

    pub fn validate(&self) -> Result<(), CommandValidationError> {
        // Reserve the longest possible request ID before the worker assigns one.
        // An oversized request must fail locally, not reconnect forever after
        // the host rejects the WebSocket frame.
        let request = Request {
            id: u64::MAX.to_string(),
            command: self,
        };
        let bytes = serde_json::to_vec(&request)
            .map_err(|error| CommandValidationError::Serialize(error.to_string()))?;
        if bytes.len() > MAXIMUM_REQUEST_BYTES {
            return Err(self.oversized_error());
        }
        Ok(())
    }

    const fn oversized_error(&self) -> CommandValidationError {
        match self {
            Self::ReceiveDownload { .. } => CommandValidationError::ReceiveSelectionTooLarge,
            _ => CommandValidationError::RequestTooLarge,
        }
    }
}
