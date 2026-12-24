//! Local receiver activity cannot establish whether a link is idle on other routes.

use crate::connection::CapacityTier;
use std::{
    collections::BTreeMap,
    sync::{Mutex, MutexGuard},
    time::Duration,
};
use tokio::time::Instant;
use windshare_relay_core::identifiers::ShareId;

const SIX_MINUTES: Duration = Duration::from_mins(6);
const TEN_MINUTES: Duration = Duration::from_mins(10);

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
        self.m6 += u64::from(elapsed >= SIX_MINUTES);
        self.m10 += u64::from(elapsed >= TEN_MINUTES);
        self.h1 += u64::from(elapsed >= Duration::from_hours(1));
        self.h6 += u64::from(elapsed >= Duration::from_hours(6));
        self.h24 += u64::from(elapsed >= Duration::from_hours(24));
        self.h72 += u64::from(elapsed >= Duration::from_hours(72));
        self.h96 += u64::from(elapsed >= Duration::from_hours(96));
    }
}

#[derive(Default)]
pub(super) struct Summary {
    pub published: u64,
    pub idle: Thresholds,
    pub first_activations: Thresholds,
    pub repeat_activations: Thresholds,
    idle_routes: Vec<(ShareId, Duration)>,
}

impl Summary {
    // The registration scan preserves ShareId order. Lookups run after both
    // locks are released and need no second index or per-route identity cache.
    fn idle_duration(&self, share: ShareId) -> Option<Duration> {
        let index = self
            .idle_routes
            .binary_search_by_key(&share, |&(id, _)| id)
            .ok()?;
        Some(self.idle_routes[index].1)
    }
}

#[derive(Default)]
pub(super) struct IdleByTier {
    pub anonymous_m6: u64,
    pub anonymous_m10: u64,
    pub standard_m10: u64,
    pub owner_m10: u64,
}

impl IdleByTier {
    pub fn observe(&mut self, summary: &Summary, share: ShareId, tier: CapacityTier) {
        let Some(elapsed) = summary.idle_duration(share) else {
            return;
        };
        let m10 = u64::from(elapsed >= TEN_MINUTES);
        match tier {
            CapacityTier::Anonymous => {
                self.anonymous_m6 += u64::from(elapsed >= SIX_MINUTES);
                self.anonymous_m10 += m10;
            }
            CapacityTier::Standard => self.standard_m10 += m10,
            CapacityTier::Owner => self.owner_m10 += m10,
        }
    }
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
            idle_routes: Vec::with_capacity(state.routes.len()),
            ..Summary::default()
        };
        for (&share, route) in state.routes.iter().filter(|(_, route)| route.published) {
            summary.published += 1;
            if let Activity::AwaitingFirst(since) | Activity::BetweenSessions(since) =
                route.activity
            {
                summary.idle_routes.push((share, now.duration_since(since)));
            }
        }
        drop(state);
        for &(_, elapsed) in &summary.idle_routes {
            summary.idle.count(elapsed);
        }
        summary
    }
}
