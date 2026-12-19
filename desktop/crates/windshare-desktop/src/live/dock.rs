//! A burst of Dock events during teardown must preserve drop boundaries and order.
use super::SubmissionError;
use std::collections::VecDeque;
use windshare_activation::{
    DeliveryError, SelectionError,
    launch::StartupFailure,
    macos::{DockRequest, SelectionUrlError},
    protocol::{EncodeError, PRESENTATION_CAPACITY},
};

#[derive(Debug, PartialEq, Eq)]
enum Failure {
    Selection(SelectionUrlError),
    InvalidSelection {
        request: usize,
        error: SelectionError,
    },
    TooLarge,
    Submission(SubmissionError),
    Rejected(String),
    Startup(StartupFailure),
    NotSubmitted,
    Unconfirmed,
}

impl Failure {
    fn from_delivery(request: usize, error: DeliveryError) -> Self {
        match error {
            DeliveryError::Unconfirmed(_) => Self::Unconfirmed,
            DeliveryError::Rejected(message) => Self::Rejected(message),
            DeliveryError::InvalidSelection(error) => Self::InvalidSelection { request, error },
            DeliveryError::NotSubmitted(error) => {
                match (
                    error.downcast_ref::<SelectionUrlError>(),
                    error.downcast_ref::<EncodeError>(),
                ) {
                    (Some(reason), _) => Self::Selection(*reason),
                    (_, Some(EncodeError::TooLarge { .. })) => Self::TooLarge,
                    _ => error
                        .downcast::<StartupFailure>()
                        .map_or(Self::NotSubmitted, Self::Startup),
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
                // Receipts arrive in order. The request number identifies the failed
                // selection without exposing its paths in the system notice.
                let request = self.accepted + self.failed + 1;
                tracing::warn!(
                    event = "activation.macos_handoff_failed",
                    session = std::process::id(),
                    request,
                    ?error
                );
                self.fail(Failure::from_delivery(request, error));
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
