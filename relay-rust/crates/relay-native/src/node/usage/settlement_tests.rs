use super::*;
use crate::node::access::Residency;
use std::ops::Range;
use windshare_relay_access::entitlement::Class;
use windshare_relay_core::identifiers::ShareId;

const LIMIT_MS: u64 = 90_000;
const FIRST_MS: u64 = 50_000;
const REMAINING_SECONDS: u64 = (LIMIT_MS - FIRST_MS) / MILLIS_PER_SECOND;

#[tokio::test]
async fn a_status_covering_a_lost_receipt_never_charges_twice() {
    let (fixture, _share) = Settlement::with_share().await;
    fixture.lose_first_receipt().await;
    fixture.reporter.refresh().await.unwrap();
    assert_eq!(fixture.class(), Class::Priority);
    fixture.retry_and_check_balance().await;
}

#[tokio::test]
async fn a_retry_can_settle_a_lost_receipt_before_the_next_status() {
    let (fixture, _share) = Settlement::with_share().await;
    fixture.lose_first_receipt().await;
    fixture.retry_and_check_balance().await;
}

#[tokio::test]
async fn a_stopped_share_preserves_in_flight_spend_across_empty_status() {
    let (fixture, share) = Settlement::with_share().await;
    fixture.spend_ms(0..FIRST_MS);
    drop(share);
    fixture.flush_first_batch().await;
    fixture.acknowledge().await;

    // A stopped account is absent from Status, so an empty Status heartbeat must
    // not advance its per-account settled_epoch or clear its in-flight local spend.
    fixture.reporter.refresh().await.unwrap();
    let _new_share = fixture.reserve(8);
    assert_eq!(fixture.class(), Class::Priority);
    fixture.spend_ms(FIRST_MS..LIMIT_MS - 1);
    fixture.assert_last_millisecond();

    // Once Status queries the reconnected account, the authority snapshot reconciles
    // the prior in-flight batch while preserving the newly earned spend.
    fixture.reporter.refresh().await.unwrap();
    assert_eq!(fixture.class(), Class::Standard);
}

#[tokio::test]
async fn stopped_exhausted_share_stays_standard_across_empty_status_and_heals_via_lookup() {
    let (fixture, share) = Settlement::with_share().await;
    fixture.spend_ms(0..LIMIT_MS);
    assert_eq!(fixture.class(), Class::Standard);
    drop(share);
    fixture
        .reporter
        .flush(FlushMode::Due, fixture.now, crate::node::now)
        .await
        .unwrap();
    assert!(matches!(
        fixture.reporter.retry().await.unwrap(),
        outbox::BatchDelivery::Acknowledged { has_more: false }
    ));

    // Empty Status must not falsely revive the exhausted account to Priority.
    fixture.reporter.refresh().await.unwrap();
    let _new_share = fixture.reserve(9);
    assert_eq!(fixture.class(), Class::Standard);

    // An explicit EntitlementLookup (e.g. after an admin limit boost keeping 90s remaining)
    // updates this specific account's settled_epoch and heals it cleanly.
    fixture.reporter.lookup(&[fixture.account]).await.unwrap();
    assert_eq!(fixture.class(), Class::Priority);
}

#[tokio::test]
async fn overlapping_service_does_not_leave_a_phantom_debit() {
    let (fixture, _share) = Settlement::with_share().await;
    fixture.spend_ms(0..30_000);
    fixture.spend_ms(22_000..FIRST_MS);
    fixture.flush_first_batch().await;
    fixture.acknowledge().await;
    let pending = || {
        fixture
            .reporter
            .status_demand(fixture.issuer, fixture.now)
            .pending
            .contains(&fixture.account)
    };
    assert!(pending());
    fixture.reporter.refresh().await.unwrap();
    assert!(!pending());
    fixture.spend_ms(FIRST_MS..LIMIT_MS - 1);
    assert!(pending());
    fixture.assert_last_millisecond();
}

#[tokio::test]
async fn a_receipt_cannot_forgive_service_earned_after_flush() {
    let (fixture, _share) = Settlement::with_share().await;
    fixture.spend_ms(0..FIRST_MS);
    fixture.flush_first_batch().await;
    fixture.spend_ms(FIRST_MS..LIMIT_MS);
    fixture.acknowledge().await;
    assert_eq!(fixture.class(), Class::Standard);
    fixture.reporter.refresh().await.unwrap();
    assert_eq!(fixture.class(), Class::Standard);
}

#[tokio::test]
async fn a_peer_balance_before_dispatch_preserves_later_debits() {
    let (fixture, _share) = Settlement::with_share().await;
    fixture.spend_ms(0..FIRST_MS);
    fixture.flush_first_batch().await;
    // The other node already reported the same 50s. This status covers
    // none of our outbox, even though its balance reflects that service.
    fixture.reporter.refresh().await.unwrap();
    assert_eq!(fixture.authority.lock().unwrap().acknowledged_seq, 0);
    assert_eq!(fixture.class(), Class::Priority);
    fixture.spend_ms(FIRST_MS..LIMIT_MS - 1);
    fixture.acknowledge().await;
    fixture.reporter.refresh().await.unwrap();
    fixture.assert_last_millisecond();
}

#[tokio::test]
async fn conflict_quarantine_and_limit_increase_self_heal_local_estimate() {
    let (fixture, _share) = Settlement::with_share().await;
    // Spend the full 90s locally so the account drops to Standard.
    fixture.spend_ms(0..LIMIT_MS);
    assert_eq!(fixture.class(), Class::Standard);
    fixture
        .reporter
        .flush(FlushMode::Due, fixture.now, crate::node::now)
        .await
        .unwrap();

    // Simulate a sequence conflict that quarantines the batch (authority never charges it).
    fixture.authority.lock().unwrap().acknowledged_seq = 1;
    fixture.authority.lock().unwrap().last_digest = Some([99; 32]);
    assert!(matches!(
        fixture.reporter.retry().await.unwrap(),
        outbox::BatchDelivery::QuarantinedConflict { has_more: false }
    ));
    // Once Status confirms the fresh authority balance after the outbox drains,
    // the quarantined in-flight estimate self-heals instead of trapping the account.
    fixture.reporter.refresh().await.unwrap();
    assert_eq!(fixture.class(), Class::Priority);

    // Spend 50s again, flush, and simulate an admin limit boost keeping remaining == 90s.
    fixture.spend_ms(LIMIT_MS..LIMIT_MS + FIRST_MS);
    fixture
        .reporter
        .flush(FlushMode::Due, fixture.now, crate::node::now)
        .await
        .unwrap();
    // Earn 10s after flush; settling epoch2 must clear the 50s in-flight drift
    // while keeping the newly earned 10s reserved.
    fixture.spend_ms(LIMIT_MS + FIRST_MS..LIMIT_MS + FIRST_MS + 10_000);
    assert!(matches!(
        fixture.reporter.retry().await.unwrap(),
        outbox::BatchDelivery::Acknowledged { has_more: false }
    ));
    fixture.reporter.refresh().await.unwrap();
    assert_eq!(fixture.class(), Class::Priority);
    fixture.spend_ms(LIMIT_MS + FIRST_MS + 10_000..LIMIT_MS + FIRST_MS + LIMIT_MS - 1);
    assert_eq!(fixture.class(), Class::Priority);
    fixture.spend_ms(LIMIT_MS + FIRST_MS + LIMIT_MS - 1..LIMIT_MS + FIRST_MS + LIMIT_MS);
    assert_eq!(fixture.class(), Class::Standard);
}

struct Settlement {
    reporter: Reporter,
    authority: Arc<Mutex<FakeAuthority>>,
    attribution: Attribution,
    issuer: Issuer,
    account: AccountId,
    now: u64,
    server: tokio::task::JoinHandle<()>,
    _dir: tempfile::TempDir,
}

impl Drop for Settlement {
    fn drop(&mut self) {
        self.server.abort();
    }
}

impl Settlement {
    async fn with_share() -> (Self, Residency) {
        let now = crate::node::now().unsigned_abs();
        let mut authority = FakeAuthority::new(now, 1_024, false);
        authority.priority_seconds = LIMIT_MS / MILLIS_PER_SECOND;
        let authority = Arc::new(Mutex::new(authority));
        let (url, server) = spawn_fake_authority(Arc::clone(&authority)).await;
        let dir = tempfile::tempdir().unwrap();
        let (reporter, _, attribution) =
            cycle_reporter(dir.path(), &authority.lock().unwrap(), url, None);
        let Attribution::Account {
            issuer, account, ..
        } = attribution
        else {
            unreachable!()
        };
        let fixture = Self {
            reporter,
            authority,
            attribution,
            issuer,
            account,
            now,
            server,
            _dir: dir,
        };
        let share = fixture.reserve(7);
        fixture.reporter.refresh().await.unwrap();
        assert_eq!(fixture.class(), Class::Priority);
        (fixture, share)
    }

    fn reserve(&self, id: u8) -> Residency {
        self.reporter
            .node
            .access
            .reserve(
                ShareId::new([id; 12]).unwrap(),
                self.attribution,
                crate::test_support::LOCAL_SOURCE,
            )
            .unwrap()
    }

    fn class(&self) -> Class {
        self.reporter
            .node
            .governor
            .test_class(self.attribution, self.now)
    }

    fn spend_ms(&self, range: Range<u64>) {
        let midnight = self.now / DAY_SECONDS * DAY_MILLIS;
        self.reporter
            .node
            .governor
            .test_record_service(PrioritySpan {
                account: self.account,
                start_ms: midnight + range.start,
                end_ms: midnight + range.end,
            });
    }

    async fn flush_first_batch(&self) {
        self.reporter
            .flush(FlushMode::Due, self.now, crate::node::now)
            .await
            .unwrap();
        let node = self.reporter.signing_key.verifying_key().to_bytes();
        let NextUsageBatch::Ready(pending) = self
            .reporter
            .store
            .next_usage_batch(self.issuer, node)
            .unwrap()
        else {
            panic!("missing priority report")
        };
        let ReportBody::Usage { records, .. } = &pending.batch.body else {
            unreachable!()
        };
        assert_eq!(
            records[0].priority_intervals,
            [DayIntervalMs(0, u32::try_from(FIRST_MS).unwrap())]
        );
        self.authority.lock().unwrap().priority_seconds = REMAINING_SECONDS;
    }

    async fn acknowledge(&self) {
        assert!(matches!(
            self.reporter.retry().await.unwrap(),
            outbox::BatchDelivery::Acknowledged { has_more: false }
        ));
        assert!(!self.reporter.store.has_pending_usage(self.issuer).unwrap());
        let authority = self.authority.lock().unwrap();
        assert_eq!(authority.acknowledged_seq, 1);
        assert_eq!(authority.received_priority_ms[&self.account], FIRST_MS);
    }

    async fn lose_first_receipt(&self) {
        self.spend_ms(0..FIRST_MS);
        self.flush_first_batch().await;
        self.authority.lock().unwrap().lose_receipt = true;
        assert!(self.reporter.retry().await.is_err());
        assert_eq!(self.authority.lock().unwrap().acknowledged_seq, 1);
        // Retrying the first report must preserve service earned in the meantime.
        self.spend_ms(FIRST_MS..LIMIT_MS - 1);
    }

    async fn retry_and_check_balance(&self) {
        self.acknowledge().await;
        assert_eq!(self.authority.lock().unwrap().seen_seqs, [1, 1]);
        self.assert_last_millisecond();
        self.reporter.refresh().await.unwrap();
        assert_eq!(self.class(), Class::Standard);
    }

    fn assert_last_millisecond(&self) {
        assert_eq!(self.class(), Class::Priority);
        self.spend_ms(LIMIT_MS - 1..LIMIT_MS);
        assert_eq!(self.class(), Class::Standard);
    }
}
