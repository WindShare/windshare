use std::cell::Cell;
use windshare_host::UnfinishedWork;

#[cfg(any(target_os = "macos", test))]
use {super::termination::Termination, std::cell::RefCell};

/// Prompt callbacks and native requests can outlive access to the desktop view.
/// Keeping their decision on the foreground thread lets cancellation finish
/// without looking up a window or borrowing GPUI again.
#[derive(Default)]
pub(in crate::live) struct QuitCoordinator {
    state: Cell<State>,
    #[cfg(any(target_os = "macos", test))]
    pub(super) native: RefCell<Termination>,
}

#[derive(Clone, Copy, Default, PartialEq, Eq)]
enum State {
    #[default]
    Running,
    Confirming(Confirmation),
    Exiting,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct Confirmation {
    pub(super) generation: u64,
    epoch: u64,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum WindowRequest {
    Confirm(Confirmation),
    #[cfg(any(target_os = "macos", test))]
    Menu(u64),
    #[cfg(any(target_os = "macos", test))]
    Native(u64),
}

impl WindowRequest {
    pub(super) const fn generation(self) -> u64 {
        match self {
            Self::Confirm(prompt) => prompt.generation,
            #[cfg(any(target_os = "macos", test))]
            Self::Menu(generation) | Self::Native(generation) => generation,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Action {
    Ignore,
    Decline,
    Prompt(Confirmation, UnfinishedWork),
    Close,
}

impl QuitCoordinator {
    pub(in crate::live) fn exiting(&self) -> bool {
        self.state.get() == State::Exiting
    }

    pub(super) const fn pending(&self) -> Option<Confirmation> {
        match self.state.get() {
            State::Confirming(prompt) => Some(prompt),
            State::Running | State::Exiting => None,
        }
    }

    pub(super) fn request(
        &self,
        generation: u64,
        current_generation: u64,
        epoch: u64,
        work: UnfinishedWork,
        commit: impl FnOnce(u64) -> bool,
    ) -> Action {
        if self.exiting() {
            return Action::Ignore;
        }
        if generation != current_generation
            || self
                .pending()
                .is_some_and(|prompt| prompt.generation != generation)
        {
            return Action::Decline;
        }
        if self.pending().is_some() {
            return Action::Ignore;
        }
        if work.is_empty() {
            return self.commit(generation, commit);
        }
        let prompt = Confirmation { generation, epoch };
        self.state.set(State::Confirming(prompt));
        Action::Prompt(prompt, work)
    }

    pub(super) fn cancel(&self, prompt: Confirmation) -> bool {
        if self.pending() != Some(prompt) {
            return false;
        }
        self.state.set(State::Running);
        true
    }

    // An inaccessible window can't authorize shutdown. Only withdraw the
    // decision owned by this callback. A menu request owns no AppKit reply.
    pub(super) fn unavailable(&self, request: WindowRequest) -> bool {
        match request {
            WindowRequest::Confirm(prompt) => self.cancel(prompt),
            #[cfg(any(target_os = "macos", test))]
            WindowRequest::Menu(_) => false,
            #[cfg(any(target_os = "macos", test))]
            WindowRequest::Native(generation) => {
                *self.native.borrow() == Termination::Requested(generation)
            }
        }
    }

    pub(super) fn confirm(
        &self,
        prompt: Confirmation,
        epoch: u64,
        commit: impl FnOnce(u64) -> bool,
    ) -> Action {
        if self.pending() != Some(prompt) {
            return Action::Ignore;
        }
        if epoch != prompt.epoch {
            self.state.set(State::Running);
            return Action::Decline;
        }
        self.commit(prompt.generation, commit)
    }

    // Only the admission lock can decide whether a new share won the race.
    fn commit(&self, generation: u64, commit: impl FnOnce(u64) -> bool) -> Action {
        if commit(generation) {
            self.state.set(State::Exiting);
            Action::Close
        } else {
            self.state.set(State::Running);
            Action::Decline
        }
    }

    #[cfg(any(target_os = "macos", test))]
    pub(super) fn window_closed(&self) -> bool {
        if !self.native.borrow_mut().window_closed() {
            return false;
        }
        self.state.set(State::Exiting);
        true
    }
}

#[cfg(test)]
#[path = "decision_tests.rs"]
mod tests;
