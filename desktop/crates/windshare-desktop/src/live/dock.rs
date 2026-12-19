//! A burst of Dock events during teardown must preserve drop boundaries and order.
use super::SubmissionError;
use std::collections::VecDeque;
use windshare_activation::{
    DeliveryError,
    macos::{DockRequest, SelectionUrlError},
    protocol::{EncodeError, PRESENTATION_CAPACITY},
};

#[derive(Debug, PartialEq, Eq)]
enum Failure {
    Selection(SelectionUrlError),
    TooLarge,
    Submission(SubmissionError),
    Rejected(String),
    NotSubmitted,
    Unconfirmed,
}

impl From<DeliveryError> for Failure {
    fn from(error: DeliveryError) -> Self {
        match error {
            DeliveryError::Unconfirmed(_) => Self::Unconfirmed,
            DeliveryError::Rejected(message) => Self::Rejected(message),
            DeliveryError::NotSubmitted(error) => {
                match (
                    error.downcast_ref::<SelectionUrlError>(),
                    error.downcast_ref::<EncodeError>(),
                ) {
                    (Some(reason), _) => Self::Selection(*reason),
                    (_, Some(EncodeError::TooLarge { .. })) => Self::TooLarge,
                    _ => Self::NotSubmitted,
                }
            }
        }
    }
}

#[derive(Default)]
struct Report {
    accepted: usize,
    failed: usize,
    failure: Option<Failure>,
}

impl Report {
    fn record(&mut self, result: Result<(), DeliveryError>) {
        match result {
            Ok(()) => self.accepted += 1,
            Err(error) => {
                tracing::warn!(
                    event = "activation.macos_handoff_failed",
                    session = std::process::id(),
                    ?error
                );
                self.fail(error.into());
            }
        }
    }

    fn fail(&mut self, failure: Failure) {
        self.failed += 1;
        // One notice per burst. A lost receipt always takes precedence because
        // retrying the entire selection might duplicate an accepted share.
        if self.failure.is_none() || failure == Failure::Unconfirmed {
            self.failure = Some(failure);
        }
    }
}

#[cfg(target_os = "macos")]
mod macos;
#[cfg(target_os = "macos")]
pub(super) use macos::Dock;

#[derive(Default)]
struct Queue {
    reopened: bool,
    closed: bool,
    pending: VecDeque<DockRequest>,
}

impl Queue {
    fn submit(&mut self, request: DockRequest) -> Result<(), SubmissionError> {
        if self.closed {
            return Err(SubmissionError::ApplicationClosing);
        }
        let reopen = matches!(request, DockRequest::Reopen);
        if reopen && self.reopened {
            return Ok(());
        }
        if self.pending.len() == PRESENTATION_CAPACITY {
            return Err(SubmissionError::TooManyRequests);
        }
        self.reopened |= reopen;
        self.pending.push_back(request);
        Ok(())
    }

    fn next(&mut self) -> Option<DockRequest> {
        // Explicitly reject events after the final foreground drain.
        let next = self.pending.pop_front();
        self.closed = next.is_none();
        next
    }
}

#[cfg(test)]
#[path = "dock/queue_tests.rs"]
mod tests;
