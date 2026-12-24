use super::*;
use crate::node::usage::Collector;

impl Collector {
    pub(crate) fn take_entitlement_requests(&self) -> Vec<AccountId> {
        let batch = self.lookups.checkout();
        let accounts = batch.accounts.clone();
        batch.complete();
        accounts
    }
}

const ISSUER: Issuer = [7; 32];

fn account(id: usize) -> AccountId {
    (id as u128).to_be_bytes()
}

#[test]
fn concurrent_arrivals_cannot_displace_a_retry_or_consume_duplicate_slots() {
    let requests = Requests::default();
    let first = [account(2), account(1)];
    for id in first {
        requests.enqueue(ISSUER, id);
    }
    let batch = requests.checkout();
    assert_eq!(batch.accounts, first);
    requests.enqueue(ISSUER, first[0]);
    assert!(!requests.has_pending());
    for id in 3..=MAX_OUTSTANDING_ACCOUNTS {
        requests.enqueue(ISSUER, account(id));
    }
    let overflow = account(MAX_OUTSTANDING_ACCOUNTS + 1);
    let events = crate::test_support::capture_events(|| {
        requests.enqueue(ISSUER, first[1]);
        requests.enqueue(ISSUER, account(3));
        requests.enqueue(ISSUER, overflow);
        requests.enqueue(ISSUER, overflow);
    });
    let warnings: Vec<_> = events
        .iter()
        .map(|event| &event["fields"])
        .filter(|fields| fields["event"] == "entitlement_lookup_queue_full")
        .collect();
    assert_eq!(warnings.len(), 1);
    assert_eq!(warnings[0]["in_flight"], first.len());

    drop(batch);
    let mut drained = Vec::new();
    while requests.has_pending() {
        let batch = requests.checkout();
        assert!(batch.accounts.len() <= STATUS_BATCH_ENTRIES);
        drained.extend_from_slice(&batch.accounts);
        batch.complete();
    }
    assert!(
        drained
            .into_iter()
            .eq((3..=MAX_OUTSTANDING_ACCOUNTS).map(account).chain(first))
    );
    requests.enqueue(ISSUER, overflow);
    requests.enqueue(ISSUER, first[0]);
    assert_eq!(requests.checkout().accounts, [overflow, first[0]]);
}

#[test]
fn cache_hits_can_expire_again_while_the_rest_of_the_batch_is_in_flight() {
    let requests = Requests::default();
    let cached = account(1);
    let stale = account(2);
    requests.enqueue(ISSUER, cached);
    requests.enqueue(ISSUER, stale);
    let mut batch = requests.checkout();
    batch.retain_stale(|id| id == stale);
    assert_eq!(batch.accounts, [stale]);
    requests.enqueue(ISSUER, cached);
    requests.enqueue(ISSUER, stale);
    batch.complete();
    assert_eq!(requests.checkout().accounts, [cached]);
}
