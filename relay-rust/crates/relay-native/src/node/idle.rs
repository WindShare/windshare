//! Local receiver activity cannot establish whether a link is idle on other routes.

use std::{
    collections::BTreeMap,
    sync::{Mutex, MutexGuard},
    time::Duration,
};
use tokio::time::Instant;
use windshare_relay_core::identifiers::ShareId;

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub(super) struct Thresholds {
    pub total: u64,
    pub m6: u64,
    pub m10: u64,
    pub h1: u64,
    pub h6: u64,
    pub h24: u64,
    pub h72: u64,
    pub h96: u64,
}

impl Thresholds {
    fn count(&mut self, elapsed: Duration) {
        // Include short waits in the denominator. Each cutoff overlaps all longer waits.
        self.total += 1;
        self.m6 += u64::from(elapsed >= Duration::from_mins(6));
        self.m10 += u64::from(elapsed >= Duration::from_mins(10));
        self.h1 += u64::from(elapsed >= Duration::from_hours(1));
        self.h6 += u64::from(elapsed >= Duration::from_hours(6));
        self.h24 += u64::from(elapsed >= Duration::from_hours(24));
        self.h72 += u64::from(elapsed >= Duration::from_hours(72));
        self.h96 += u64::from(elapsed >= Duration::from_hours(96));
    }
}

#[derive(Debug, Default)]
pub(super) struct Summary {
    pub published: u64,
    pub idle: Thresholds,
    pub first_activations: Thresholds,
    pub repeat_activations: Thresholds,
}

enum Activity {
    AwaitingFirst(Instant),
    Active,
    BetweenSessions(Instant),
}

struct Registration {
    published: bool,
    activity: Activity,
}

#[derive(Default)]
struct State {
    routes: BTreeMap<ShareId, Registration>,
    first_activations: Thresholds,
    repeat_activations: Thresholds,
}

// Independent of the forwarding handle table: a minute scan must never block a
// writer resolving its first session handle or run during authority reporting.
#[derive(Default)]
pub(super) struct Registrations(Mutex<State>);

impl Registrations {
    fn state(&self) -> MutexGuard<'_, State> {
        self.0.lock().expect("registration metrics")
    }

    pub fn publish(&self, share: ShareId) {
        self.state()
            .routes
            .entry(share)
            .and_modify(|route| route.published = true)
            .or_insert_with(|| Registration {
                published: true,
                activity: Activity::AwaitingFirst(Instant::now()),
            });
    }

    pub fn suspend(&self, share: ShareId) {
        // Grace and ownership replacement hide the route, but a successful
        // RESUME still belongs to the same registration and idle interval.
        if let Some(route) = self.state().routes.get_mut(&share) {
            route.published = false;
        }
    }

    pub fn remove(&self, share: ShareId) {
        self.state().routes.remove(&share);
    }

    pub fn activate(&self, share: ShareId) {
        let mut state = self.state();
        let Some(route) = state.routes.get_mut(&share).filter(|route| route.published) else {
            return;
        };
        match std::mem::replace(&mut route.activity, Activity::Active) {
            Activity::AwaitingFirst(since) => state.first_activations.count(since.elapsed()),
            Activity::BetweenSessions(since) => state.repeat_activations.count(since.elapsed()),
            Activity::Active => {}
        }
    }

    pub fn last_session_ended(&self, share: ShareId) {
        if let Some(route) = self.state().routes.get_mut(&share)
            && matches!(route.activity, Activity::Active)
        {
            route.activity = Activity::BetweenSessions(Instant::now());
        }
    }

    pub fn summary(&self) -> Summary {
        let state = self.state();
        let now = Instant::now();
        let mut summary = Summary {
            first_activations: state.first_activations,
            repeat_activations: state.repeat_activations,
            ..Summary::default()
        };
        for route in state.routes.values().filter(|route| route.published) {
            summary.published += 1;
            if let Activity::AwaitingFirst(since) | Activity::BetweenSessions(since) =
                route.activity
            {
                summary.idle.count(now.duration_since(since));
            }
        }
        drop(state);
        summary
    }
}
