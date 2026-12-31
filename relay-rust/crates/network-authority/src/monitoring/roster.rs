use super::{MINUTE, Range, bucket_key};
use crate::{
    Node, Store,
    fleet::topology::{MAX_NODES, public_key},
    store::save,
};
use anyhow::Result;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

const ACTIVE: &str = "monitor/roster";
const CLOSED: &str = "monitor/closed/";

type Active = BTreeMap<String, Membership>;

#[derive(Serialize, Deserialize)]
struct Membership {
    alias: String,
    since: u64,
}

#[derive(Serialize, Deserialize)]
struct Span {
    membership: Membership,
    until: u64,
}

#[derive(Default)]
pub(super) struct Roster(BTreeMap<[u8; 32], Vec<Span>>);

// A damaged projection must not prevent enrollment or discard other
// relays' samples. Storage errors still propagate to the transaction owner.
fn read_active(store: &impl Store) -> Result<Option<Active>> {
    let Some(raw) = store.get(ACTIVE)? else {
        return Ok(None);
    };
    match serde_json::from_str::<Active>(&raw) {
        Ok(active)
            if active.iter().all(|(id, entry)| {
                entry.since.is_multiple_of(MINUTE) && public_key(id).is_ok()
            }) =>
        {
            Ok(Some(active))
        }
        _ => {
            tracing::warn!(event = "monitor_roster_discarded", key = ACTIVE);
            Ok(None)
        }
    }
}

// Start with the first *known* roster. Backdating today's inventory to the
// beginning of retention would turn new enrollments into historical incidents.
pub fn initialize(store: &mut impl Store, now: u64) -> Result<()> {
    if !store.exists(ACTIVE)? {
        reconcile(store, now)?;
    }
    Ok(())
}

// Only directory import and administrative node changes can alter membership.
// The caller owns the transaction, including both sides of a closed interval.
pub fn reconcile(store: &mut impl Store, now: u64) -> Result<()> {
    let previous = read_active(store)?;
    let mut changed = previous.is_none();
    let mut active = previous.unwrap_or_default();
    let mut current = BTreeMap::new();
    for (_, raw) in store.scan("node/", Some(MAX_NODES))? {
        let node: Node = serde_json::from_str(&raw)?;
        if node.reporting_capacity().is_some() {
            current.insert(node.spec.node_key, node.spec.alias);
        }
    }
    // Neither partial edge minute is owed a heartbeat. Canary and draining
    // relays remain eligible for precisely as long as status accepts samples.
    let until = now / MINUTE * MINUTE;
    let since = now.div_ceil(MINUTE) * MINUTE;
    let mut next = Active::new();
    for (id, alias) in current {
        let member = active.remove(&id).unwrap_or_else(|| {
            changed = true;
            tracing::info!(event = "monitor_relay_started", node = %id, since);
            Membership { alias, since }
        });
        next.insert(id, member);
    }
    for (id, membership) in active {
        changed = true;
        if membership.since < until {
            let key = format!("{}/{id}", bucket_key(CLOSED, until));
            save(store, &key, &Span { membership, until })?;
        }
        tracing::info!(event = "monitor_relay_stopped", node = %id, until);
    }
    if changed {
        save(store, ACTIVE, &next)?;
    }
    Ok(())
}

pub(super) fn prune(store: &mut impl Store, now: u64) -> Result<()> {
    store.delete_range(CLOSED, &bucket_key(CLOSED, Range::Days.first(now) + 1))
}

impl Roster {
    pub fn read(store: &impl Store) -> Result<Self> {
        let mut roster = Self::default();
        for (key, raw) in store.scan(CLOSED, None)? {
            let id = key.rsplit_once('/').and_then(|(_, id)| public_key(id).ok());
            match (id, serde_json::from_str::<Span>(&raw)) {
                (Some(id), Ok(span))
                    if span.membership.since < span.until
                        && span.membership.since.is_multiple_of(MINUTE)
                        && span.until.is_multiple_of(MINUTE) =>
                {
                    roster.0.entry(id).or_default().push(span);
                }
                _ => tracing::warn!(event = "monitor_membership_discarded", key),
            }
        }
        for (id, membership) in read_active(store)?.unwrap_or_default() {
            roster.0.entry(public_key(&id)?).or_default().push(Span {
                membership,
                until: u64::MAX,
            });
        }
        Ok(roster)
    }

    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    pub fn expected(&self, node: &[u8; 32], at: u64) -> bool {
        self.0.get(node).is_some_and(|spans| {
            spans
                .iter()
                .rev()
                .any(|span| span.membership.since <= at && at < span.until)
        })
    }

    pub fn active(&self, at: u64) -> impl Iterator<Item = (&[u8; 32], u64)> {
        self.0.iter().filter_map(move |(id, spans)| {
            let span = spans
                .iter()
                .rev()
                .find(|span| span.membership.since <= at)?;
            (at < span.until).then_some((id, span.membership.since))
        })
    }

    pub fn during(
        &self,
        node: Option<&[u8; 32]>,
        start: u64,
        end: u64,
    ) -> impl Iterator<Item = (&[u8; 32], &str, u64, u64)> {
        use std::ops::Bound::{Included, Unbounded};
        let bound = node.copied().map_or(Unbounded, Included);
        self.0.range((bound, bound)).flat_map(move |(id, periods)| {
            periods.iter().filter_map(move |period| {
                let from = period.membership.since.max(start);
                let to = period.until.min(end);
                (from < to).then_some((id, period.membership.alias.as_str(), from, to))
            })
        })
    }
}
