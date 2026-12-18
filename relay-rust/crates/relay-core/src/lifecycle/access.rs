use super::{Observer, ShareLifecycle, State};
use crate::{access::Attribution, clock::UnixMillis};

/// Admission may run before the host delivers a timer or finishes a storage write.
/// A stopped route refuses registration without consuming a resident slot.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum RouteAccess {
    Vacant,
    Resident(Attribution),
    Fenced,
}

impl RouteAccess {
    pub const fn attribution(self) -> Option<Attribution> {
        match self {
            Self::Resident(owner) => Some(owner),
            Self::Vacant | Self::Fenced => None,
        }
    }
}

impl<O: Observer> ShareLifecycle<O> {
    pub fn access_at(&self, now: UnixMillis) -> RouteAccess {
        use RouteAccess::{Fenced, Resident, Vacant};
        match &self.state {
            State::Reserved(pending) if now < pending.deadline => Resident(pending.attribution),
            State::Published(published) => Resident(published.route.attribution()),
            // Activation timeout detaches the writer into grace, retaining its slot.
            State::Activating(commit) => Resident(commit.route.route.attribution()),
            State::Grace(grace) if now < grace.deadline => Resident(grace.route.attribution()),
            State::Stopping(_) => Fenced,
            State::Stopped(receipt) if now < receipt.expires_at() => Fenced,
            State::Vacant | State::Reserved(_) | State::Grace(_) | State::Stopped(_) => Vacant,
        }
    }
}
