use crate::{
    Command, CommandValidationError, Connection, Controller, Failure, MAXIMUM_OPERATIONS,
    Operation, OperationState,
};
use std::{
    path::PathBuf,
    sync::{Arc, atomic::Ordering},
};
use windshare_activation::{IntentId, IntentValidationError, ShareIntent};

/// Structured rejection returned when the host refuses to admit a share operation.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum AdmissionError {
    Closing,
    HostClosed,
    InvalidSelection(SelectionError),
    IntentConflict,
    ShareLimitReached,
}

impl AdmissionError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Closing => "closing",
            Self::HostClosed => "host_closed",
            Self::InvalidSelection(error) => error.reason(),
            Self::IntentConflict => "intent_conflict",
            Self::ShareLimitReached => "share_limit_reached",
        }
    }
}

impl std::fmt::Display for AdmissionError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Closing => formatter.write_str("WindShare is closing"),
            Self::HostClosed => {
                formatter.write_str("WindShare has stopped. Restart WindShare and try again.")
            }
            Self::InvalidSelection(error) => error.fmt(formatter),
            Self::IntentConflict => {
                formatter.write_str("This share intent was already used for a different selection")
            }
            Self::ShareLimitReached => {
                formatter.write_str("Share limit reached; restart after stopping shares")
            }
        }
    }
}

impl std::error::Error for AdmissionError {}

/// Structured rejection returned when repeating a retained share selection.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RepeatError {
    SourceNotFound,
    Admission(AdmissionError),
}

impl RepeatError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::SourceNotFound => "source_not_found",
            Self::Admission(error) => error.reason(),
        }
    }
}

impl From<AdmissionError> for RepeatError {
    fn from(error: AdmissionError) -> Self {
        Self::Admission(error)
    }
}

impl std::fmt::Display for RepeatError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::SourceNotFound => formatter.write_str("Source selection not found"),
            Self::Admission(error) => error.fmt(formatter),
        }
    }
}

impl std::error::Error for RepeatError {}

/// Repeating these paths cannot succeed. No share operation owns them.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SelectionError {
    Intent(IntentValidationError),
    NonUnicodePath,
    RequestTooLarge,
}

impl SelectionError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Intent(error) => error.reason(),
            Self::NonUnicodePath => "non_unicode_path",
            Self::RequestTooLarge => "share_selection_too_large",
        }
    }
}

impl std::fmt::Display for SelectionError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Intent(error) => error.fmt(formatter),
            Self::NonUnicodePath => formatter.write_str(
                "A selected path cannot be represented as Unicode. Rename the file or folder and try again.",
            ),
            Self::RequestTooLarge => formatter.write_str(
                "The share request is too large. Select fewer files or folders and try again.",
            ),
        }
    }
}

impl Controller {
    /// Owns each valid selection once, even if a full queue requires a later retry.
    /// # Errors
    /// Returns an invalid selection, identity conflict, closed application/host, or capacity error.
    /// # Panics
    /// Panics if the application model mutex is poisoned.
    pub fn create(&self, intent: ShareIntent) -> Result<String, AdmissionError> {
        let id = intent.id.to_string();
        let source = intent.source;
        let count = intent.roots.len();
        let validation = intent.validate();
        let result = self.submit(id, intent.roots, |operation_id, paths| {
            validation.map_err(SelectionError::Intent)?;
            let paths = paths
                .iter()
                .map(|path| {
                    path.to_str()
                        .map(str::to_owned)
                        .ok_or(SelectionError::NonUnicodePath)
                })
                .collect::<Result<_, _>>()?;
            Ok(Command::Create {
                operation_id,
                paths,
            })
        });
        tracing::info!(
            event = "desktop.share_admission",
            intent_id = %intent.id,
            ?source,
            count,
            owned = result.is_ok(),
            rejection = result.as_ref().err().copied().map(AdmissionError::reason)
        );
        result
    }

    /// Repeats the retained selection while preserving the host's authorization context.
    /// # Errors
    /// Returns a missing selection, application/host lifetime, or capacity error.
    /// # Panics
    /// Panics if the application model mutex is poisoned.
    pub fn repeat(&self, source_operation_id: &str) -> Result<String, RepeatError> {
        let model = self.model();
        let source = model
            .operations
            .iter()
            .find(|operation| operation.id == source_operation_id)
            .ok_or(RepeatError::SourceNotFound)?;
        let paths = source.paths.clone();
        if matches!(source.state, OperationState::Rejected(_)) {
            // A rejected command has no host-side selection to repeat.
            return self
                .create(ShareIntent::new(
                    windshare_activation::EntrySource::Repeat,
                    paths,
                ))
                .map_err(RepeatError::from);
        }
        self.submit(IntentId::new().to_string(), paths, |operation_id, _| {
            Ok(Command::Repeat {
                operation_id,
                source_operation_id: source_operation_id.into(),
            })
        })
        .map_err(RepeatError::from)
    }

    fn submit(
        &self,
        id: String,
        paths: Vec<PathBuf>,
        make_command: impl FnOnce(String, &[PathBuf]) -> Result<Command, SelectionError>,
    ) -> Result<String, AdmissionError> {
        let mut slot = self.shared.model.lock().expect("model lock");
        if self.shared.closing.load(Ordering::Acquire)
            || matches!(slot.connection, Connection::Closing)
        {
            return Err(AdmissionError::Closing);
        }
        if matches!(slot.connection, Connection::Closed(_)) {
            return Err(AdmissionError::HostClosed);
        }
        if let Some(existing) = slot.operations.iter().find(|op| op.id == id) {
            return if existing.paths == paths {
                Ok(id)
            } else {
                Err(AdmissionError::IntentConflict)
            };
        }
        if slot.operations.len() >= MAXIMUM_OPERATIONS {
            return Err(AdmissionError::ShareLimitReached);
        }
        let command = make_command(id.clone(), &paths).map_err(AdmissionError::InvalidSelection)?;
        // Only Create carries the selection. Repeat refers to an existing host operation.
        let state = match command.validate() {
            Err(CommandValidationError::RequestTooLarge)
                if matches!(command, Command::Create { .. }) =>
            {
                return Err(AdmissionError::InvalidSelection(
                    SelectionError::RequestTooLarge,
                ));
            }
            Err(error) => OperationState::Rejected(error.into_failure()),
            Ok(()) => match self.commands.try_send(command) {
                Ok(()) => OperationState::Submitting,
                Err(error) => OperationState::Rejected(Failure::new(
                    "submission_failed",
                    format!("Share queue unavailable: {error}"),
                )),
            },
        };
        let submitted = matches!(state, OperationState::Submitting);
        if let OperationState::Rejected(failure) = &state {
            tracing::warn!(event = "desktop.share_submission_rejected", operation_id = %id,
                code = %failure.code, message = %failure.message);
        }
        // Reconciliation takes the same lock; a reply cannot outrun ownership.
        let model = Arc::make_mut(&mut slot);
        model.operations.push(Operation {
            id: id.clone(),
            paths,
            state,
        });
        model.command_error = None;
        drop(slot);
        self.shared.notify();
        if submitted {
            tracing::info!(event = "desktop.share_submitted", operation_id = %id);
        }
        Ok(id)
    }
}
