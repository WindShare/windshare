use crate::{
    Command, Connection, Controller, Failure, MAXIMUM_OPERATIONS, Operation, OperationState,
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
    IntentConflict,
    ShareLimitReached,
}

impl AdmissionError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Closing => "closing",
            Self::HostClosed => "host_closed",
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

#[derive(Clone, Copy)]
enum LocalSubmissionFailure {
    Intent(IntentValidationError),
    NonUnicodePath,
}

impl LocalSubmissionFailure {
    fn into_failure(self) -> Failure {
        match self {
            Self::Intent(IntentValidationError::TooManyRoots) => Failure::new(
                Failure::CODE_SHARE_SELECTION_TOO_LARGE,
                IntentValidationError::TooManyRoots.to_string(),
            ),
            Self::Intent(error) => Failure::new("submission_failed", error.to_string()),
            Self::NonUnicodePath => Failure::new(
                "submission_failed",
                "A selected path cannot be represented as Unicode",
            ),
        }
    }
}

impl Controller {
    /// Owns a selection once per deliberate user action, including local failures.
    /// # Errors
    /// Returns an identity conflict, closed application/host, or operation capacity error.
    /// # Panics
    /// Panics if the application model mutex is poisoned.
    pub fn create(&self, intent: ShareIntent) -> Result<String, AdmissionError> {
        let id = intent.id.to_string();
        let source = intent.source;
        let count = intent.roots.len();
        let validation = intent.validate();
        let result = self.submit(id, intent.roots, |operation_id, paths| {
            validation.map_err(LocalSubmissionFailure::Intent)?;
            let paths = paths
                .iter()
                .map(|path| {
                    path.to_str()
                        .map(str::to_owned)
                        .ok_or(LocalSubmissionFailure::NonUnicodePath)
                })
                .collect::<Result<_, _>>()?;
            Ok(Command::Create {
                operation_id,
                paths,
            })
        });
        tracing::info!(
            event = "desktop.intent_owned",
            intent_id = %intent.id,
            ?source,
            count,
            accepted = result.is_ok(),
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
            // Local validation or queue failure never created a host-side selection.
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
        make_command: impl FnOnce(String, &[PathBuf]) -> Result<Command, LocalSubmissionFailure>,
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
        let state = match make_command(id.clone(), &paths) {
            Err(failure) => OperationState::Rejected(failure.into_failure()),
            Ok(command) => match command.validate() {
                Err(error) => OperationState::Rejected(error.into_failure()),
                Ok(()) => match self.commands.try_send(command) {
                    Ok(()) => OperationState::Submitting,
                    Err(error) => OperationState::Rejected(Failure::new(
                        "submission_failed",
                        format!("Share queue unavailable: {error}"),
                    )),
                },
            },
        };
        let submitted = matches!(state, OperationState::Submitting);
        if let OperationState::Rejected(failure) = &state {
            tracing::warn!(event = "desktop.share_submission_rejected", operation_id = %id,
                code = %failure.code, message = %failure.message);
        }
        // Reconciliation takes the same lock; a reply cannot outrun ownership.
        // Even an unsupported path remains visible, without lossy conversion.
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
