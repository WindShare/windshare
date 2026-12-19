//! One outstanding `AppKit` termination request can overlap a window-initiated quit.
//! A window may disappear before the host joins, so the reply belongs to the app.

use windshare_host::HostFailure;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(super) enum Termination {
    #[default]
    Starting,
    Running,
    Requested(u64),
    Cancelling,
    Joining(Completion),
    Approved,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Completion {
    Quit,
    Reply,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Request {
    Cancel,
    Notify,
    Defer,
    Allow,
}

#[derive(Debug, PartialEq, Eq)]
pub(in crate::live) enum HostCleanup {
    Clean,
    Failed(HostFailure),
    TimedOut,
}

impl From<Result<Result<(), HostFailure>, gpui::Timeout>> for HostCleanup {
    fn from(result: Result<Result<(), HostFailure>, gpui::Timeout>) -> Self {
        match result {
            Ok(Ok(())) => Self::Clean,
            Ok(Err(error)) => Self::Failed(error),
            Err(_) => Self::TimedOut,
        }
    }
}

impl HostCleanup {
    // A worker can finish without a valid Stop receipt. Only the host can
    // attest that a cleanup failure left no local resources in use.
    pub(in crate::live) const fn release_confirmed(&self) -> bool {
        matches!(
            self,
            Self::Clean | Self::Failed(HostFailure::AfterRelease(_))
        )
    }
}

impl Termination {
    pub(super) const fn request(&mut self, generation: u64) -> Request {
        match self {
            // The foreground receiver cannot answer until the window is bound.
            Self::Starting => Request::Cancel,
            Self::Running => {
                *self = Self::Requested(generation);
                Request::Notify
            }
            Self::Requested(_) | Self::Cancelling => Request::Defer,
            Self::Joining(_) => {
                *self = Self::Joining(Completion::Reply);
                Request::Defer
            }
            Self::Approved => Request::Allow,
        }
    }

    pub(super) const fn cancel(&mut self, generation: u64) -> bool {
        if matches!(*self, Self::Requested(pending) if pending == generation) {
            *self = Self::Cancelling;
            true
        } else {
            false
        }
    }

    // The deferred reply must not cancel a newer request, or a committed
    // window quit that took over the same outstanding AppKit decision.
    pub(super) const fn finish_cancel(&mut self) -> bool {
        if matches!(*self, Self::Cancelling) {
            *self = Self::Running;
            true
        } else {
            false
        }
    }

    pub(super) const fn window_closed(&mut self) -> bool {
        let completion = match self {
            Self::Running => Completion::Quit,
            Self::Requested(_) | Self::Cancelling => Completion::Reply,
            Self::Starting | Self::Joining(_) | Self::Approved => return false,
        };
        *self = Self::Joining(completion);
        true
    }

    pub(super) const fn finish_join(&mut self) -> Option<Completion> {
        if let Self::Joining(completion) = *self {
            *self = Self::Approved;
            Some(completion)
        } else {
            None
        }
    }
}

#[cfg(test)]
#[path = "termination_tests.rs"]
mod tests;
