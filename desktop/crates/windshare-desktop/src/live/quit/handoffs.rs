//! Dock clicks can coalesce, but each file selection is a separate user request.
//! Bound the whole shutdown, including launches that have already completed.

use crate::live::{ActivationError, SubmissionError};
use std::cell::{Cell, RefCell};
use windshare_activation::{macos::DockRequest, protocol::PRESENTATION_CAPACITY};

pub(super) struct Handoffs<T> {
    reopen: Cell<bool>,
    count: Cell<usize>,
    pending: RefCell<Vec<T>>,
    failure: Cell<Option<ActivationError>>,
}

impl<T> Default for Handoffs<T> {
    fn default() -> Self {
        Self {
            reopen: Cell::new(false),
            count: Cell::new(0),
            pending: RefCell::default(),
            failure: Cell::new(None),
        }
    }
}

impl<T> Handoffs<T> {
    pub(super) fn submit(&self, request: DockRequest, launch: impl FnOnce(DockRequest) -> T) {
        let count = self.count.get();
        if matches!(request, DockRequest::Reopen) && self.reopen.replace(true) {
            return;
        }
        if count >= PRESENTATION_CAPACITY {
            return self.reject(ActivationError::Submission(
                SubmissionError::TooManyRequests,
            ));
        }
        self.count.set(count + 1);
        let started = launch(request);
        self.pending.borrow_mut().push(started);
    }

    pub(super) fn next(&self) -> Option<T> {
        self.pending.borrow_mut().pop()
    }

    pub(super) fn reject(&self, error: ActivationError) {
        tracing::warn!(
            event = "activation.macos_handoff_rejected",
            session = std::process::id(),
            reason = error.reason()
        );
        self.failure.set(Some(error));
    }

    pub(super) const fn failure(&self) -> Option<ActivationError> {
        self.failure.get()
    }
}

#[cfg(test)]
#[path = "handoffs_tests.rs"]
mod tests;
