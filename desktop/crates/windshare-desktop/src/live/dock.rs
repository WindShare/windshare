//! A burst of Dock events during teardown must preserve drop boundaries and order.
use std::collections::VecDeque;
use windshare_activation::{macos::DockRequest, protocol::PRESENTATION_CAPACITY};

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
    fn submit(&mut self, request: DockRequest) -> Result<(), super::SubmissionError> {
        if self.closed {
            return Err(super::SubmissionError::ApplicationClosing);
        }
        let reopen = matches!(request, DockRequest::Reopen);
        if reopen && self.reopened {
            return Ok(());
        }
        if self.pending.len() == PRESENTATION_CAPACITY {
            return Err(super::SubmissionError::TooManyRequests);
        }
        self.reopened |= reopen;
        self.pending.push_back(request);
        Ok(())
    }

    fn next(&mut self) -> Option<DockRequest> {
        // Once the worker observes an empty queue it cannot receive a later drop.
        // Explicitly reject events during the last turn of the AppKit run loop.
        let next = self.pending.pop_front();
        self.closed = next.is_none();
        next
    }
}

#[cfg(test)]
#[path = "dock/queue_tests.rs"]
mod tests;
