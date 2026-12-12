//! One outstanding `AppKit` termination request can overlap a window-initiated quit.
//! A window may disappear before the host joins, so the reply belongs to the app.

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(super) enum Termination {
    #[default]
    Running,
    Requested(u64),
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
    Notify,
    Defer,
    Allow,
}

impl Termination {
    pub(super) const fn request(&mut self, generation: u64) -> Request {
        match self {
            Self::Running => {
                *self = Self::Requested(generation);
                Request::Notify
            }
            Self::Requested(_) => Request::Defer,
            Self::Joining(_) => {
                *self = Self::Joining(Completion::Reply);
                Request::Defer
            }
            Self::Approved => Request::Allow,
        }
    }

    pub(super) const fn cancel(&mut self, generation: u64) -> bool {
        if matches!(*self, Self::Requested(pending) if pending == generation) {
            *self = Self::Running;
            true
        } else {
            false
        }
    }

    pub(super) const fn begin_join(&mut self) -> bool {
        let completion = match self {
            Self::Running => Completion::Quit,
            Self::Requested(_) => Completion::Reply,
            Self::Joining(_) | Self::Approved => return false,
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
