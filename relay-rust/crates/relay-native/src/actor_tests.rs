use super::*;
use crate::{
    storage::Database,
    test_support::{Fixture, connection},
};
use anyhow::bail;
use std::{
    collections::VecDeque,
    sync::{
        Condvar, Mutex, PoisonError,
        atomic::{AtomicU64, Ordering},
    },
};
use tokio::time::timeout;
use windshare_relay_core::{
    challenge::ChallengeSeed, clock::UnixMillis, lifecycle::Record, share::Storage,
};

const TEST_TIMEOUT: Duration = Duration::from_secs(3);

#[path = "actor_access_tests.rs"]
mod access;
#[path = "actor_delivery_tests.rs"]
mod delivery;
#[path = "actor_role_tests.rs"]
mod role;

#[derive(Clone)]
struct Frozen {
    now: Arc<AtomicU64>,
    seeds: Arc<Mutex<VecDeque<ChallengeSeed>>>,
}
impl Environment for Frozen {
    fn now(&self) -> UnixMillis {
        UnixMillis(self.now.load(Ordering::Acquire))
    }
    fn challenge(&self) -> Result<ChallengeSeed> {
        self.seeds
            .lock()
            .unwrap()
            .pop_front()
            .ok_or_else(|| anyhow!("injected entropy failure"))
    }
}

enum Receipt {
    Commit,
    FailedBeforeCommit,
    LostAfterCommit,
}

enum Decision {
    Pending,
    Resolved(Receipt),
    Closed,
}

struct PendingAttempt {
    state: Mutex<Decision>,
    ready: Condvar,
}

impl PendingAttempt {
    fn new() -> Self {
        Self {
            state: Mutex::new(Decision::Pending),
            ready: Condvar::new(),
        }
    }

    fn resolve(&self, decision: Decision) -> bool {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        if matches!(*state, Decision::Pending) {
            *state = decision;
            drop(state);
            self.ready.notify_all();
            true
        } else {
            false
        }
    }

    fn wait(&self) -> Result<Receipt> {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        while matches!(*state, Decision::Pending) {
            state = self
                .ready
                .wait(state)
                .unwrap_or_else(PoisonError::into_inner);
        }
        let decision = std::mem::replace(&mut *state, Decision::Closed);
        drop(state);
        match decision {
            Decision::Resolved(receipt) => Ok(receipt),
            Decision::Closed => bail!("controlled storage closed"),
            Decision::Pending => unreachable!("loop exits only when resolved or closed"),
        }
    }
}

struct Release(Arc<PendingAttempt>);

impl Release {
    fn send(self, receipt: Receipt) {
        let resolved = self.0.resolve(Decision::Resolved(receipt));
        debug_assert!(resolved, "exclusive release handle resolved twice");
    }
}

impl Drop for Release {
    fn drop(&mut self) {
        let _ = self.0.resolve(Decision::Closed);
    }
}

struct Attempt {
    operation: Storage,
    release: Release,
}

#[derive(Default)]
struct AttemptQueue {
    closed: bool,
    pending: VecDeque<Attempt>,
}

struct AttemptChannel {
    queue: Mutex<AttemptQueue>,
    notify: tokio::sync::Notify,
}

// Keep publish and teardown mutually exclusive under one lock. A lock-free
// mpsc channel lets a concurrent send finish after Rx::drop drains, trapping
// `Release` inside the channel's `Arc` while `execute` still holds the sender
// and blocks `tokio::test` runtime teardown on `spawn_blocking`.
struct Attempts(Arc<AttemptChannel>);

impl Attempts {
    async fn recv(&self) -> Attempt {
        loop {
            let notified = self.0.notify.notified();
            tokio::pin!(notified);
            // Register before inspecting the queue so a push after unlock cannot lose its wakeup.
            notified.as_mut().enable();
            if let Some(attempt) = self.try_recv() {
                return attempt;
            }
            notified.await;
        }
    }

    fn try_recv(&self) -> Option<Attempt> {
        self.0
            .queue
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .pending
            .pop_front()
    }
}

impl Drop for Attempts {
    fn drop(&mut self) {
        let drained = {
            let mut queue = self.0.queue.lock().unwrap_or_else(PoisonError::into_inner);
            queue.closed = true;
            std::mem::take(&mut queue.pending)
        };
        drop(drained);
    }
}

#[derive(Clone)]
struct Controlled {
    database: Database,
    attempts: Arc<AttemptChannel>,
}

impl Controlled {
    fn new(database: Database) -> (Self, Attempts) {
        let attempts = Arc::new(AttemptChannel {
            queue: Mutex::default(),
            notify: tokio::sync::Notify::new(),
        });
        (
            Self {
                database,
                attempts: Arc::clone(&attempts),
            },
            Attempts(attempts),
        )
    }
}

impl Persistence for Controlled {
    fn load(
        &self,
        share: windshare_relay_core::identifiers::ShareId,
    ) -> Result<Option<StoredAuthority>> {
        self.database.load(share)
    }
    fn execute(
        &self,
        share: windshare_relay_core::identifiers::ShareId,
        operation: &Storage,
    ) -> Result<Option<StoredAuthority>> {
        let pending = Arc::new(PendingAttempt::new());
        {
            let mut queue = self
                .attempts
                .queue
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            if queue.closed {
                bail!("controlled storage closed");
            }
            queue.pending.push_back(Attempt {
                operation: operation.clone(),
                release: Release(Arc::clone(&pending)),
            });
        }
        self.attempts.notify.notify_one();
        match pending.wait()? {
            Receipt::Commit => self.database.execute(share, operation),
            Receipt::FailedBeforeCommit => bail!("write failed before commit"),
            Receipt::LostAfterCommit => {
                self.database.execute(share, operation)?;
                bail!("lost commit receipt");
            }
        }
    }
}

struct Harness {
    node: Runtime,
    recovery: oneshot::Receiver<Recovery>,
    tx: mpsc::Sender<Event>,
    sender: crate::connection::Writer,
    stopper: crate::connection::Writer,
    attempts: Attempts,
    task: tokio::task::AbortHandle,
    generation: Generation,
    store: Database,
    fixture: Fixture,
    _directory: tempfile::TempDir,
}
impl Drop for Harness {
    fn drop(&mut self) {
        self.task.abort();
    }
}

impl Harness {
    async fn new() -> Self {
        let fixture = Fixture::new();
        let identity = fixture.identity();
        let directory = tempfile::tempdir().unwrap();
        let store =
            Database::open(&directory.path().join("authority.sqlite"), identity.relay).unwrap();
        let (controlled, attempts) = Controlled::new(store.clone());
        let environment = Frozen {
            now: Arc::new(AtomicU64::new(fixture.now(true).0)),
            seeds: Arc::new(Mutex::new(VecDeque::from([
                fixture.seed(true),
                fixture.seed(false),
            ]))),
        };
        let (tx, inbox) = mpsc::channel(32);
        let generation = Generation::new(identity, store.clone());
        let node = Runtime::default();
        node.access
            .configure(crate::node::access::Policy {
                max_resident_shares: 1,
                owner_reserved_shares: 0,
                ..Default::default()
            })
            .unwrap();
        let task = tokio::spawn(
            generation.track(
                ActorStartup {
                    store: controlled,
                    environment: environment.clone(),
                    inbox,
                    attachments: Arc::new(Attachments::with_first_socket()),
                    generation: generation.clone(),
                    recovery: Recovery::vacant(&store),
                    node: node.clone(),
                }
                .load(),
            ),
        );
        let (report, recovery) = oneshot::channel();
        let task = generation.supervise(task, move |exit| async move {
            if let crate::generation::Exit::Failed(proof) = exit {
                let _ = report.send(proof);
            }
        });
        let (stop_tx, mut stopper, _stop_closure) =
            crate::connection::test_channel(connection(2), crate::node::Runtime::default());
        tx.send(Event::Connected(connection(2), Box::new(stop_tx)))
            .await
            .unwrap();
        tx.send(Event::Control(connection(2), fixture.bytes("stopInitB64")))
            .await
            .unwrap();
        assert_eq!(&read(&mut stopper).await[..4], b"WS2Q");
        environment
            .now
            .store(fixture.now(false).0, Ordering::Release);
        let (sender_tx, mut sender, _sender_closure) =
            crate::connection::test_channel(connection(1), crate::node::Runtime::default());
        tx.send(Event::Connected(connection(1), Box::new(sender_tx)))
            .await
            .unwrap();
        tx.send(Event::Control(
            connection(1),
            fixture.bytes("registerInitB64"),
        ))
        .await
        .unwrap();
        assert_eq!(&read(&mut sender).await[..4], b"WS2Q");
        tx.send(Event::Control(
            connection(1),
            fixture.bytes("registerProofB64"),
        ))
        .await
        .unwrap();
        tx.send(Event::Control(
            connection(1),
            fixture.bytes("descriptorUploadB64"),
        ))
        .await
        .unwrap();
        Self {
            node,
            recovery,
            tx,
            sender,
            stopper,
            attempts,
            task,
            generation,
            store,
            fixture,
            _directory: directory,
        }
    }
    async fn attempt(&self) -> Attempt {
        timeout(TEST_TIMEOUT, self.attempts.recv()).await.unwrap()
    }

    fn has_free_slot(&self) -> bool {
        use crate::node::access::RefusalReason;
        use windshare_relay_core::{access::Attribution, identifiers::ShareId};

        match self.node.access.reserve(
            ShareId::new([1; 12]).unwrap(),
            Attribution::Anonymous,
            crate::test_support::LOCAL_SOURCE,
        ) {
            Ok(_) => true,
            Err(refusal) => {
                assert_eq!(refusal.reason, RefusalReason::ResidentShareCapacity);
                false
            }
        }
    }
    async fn stop(&self) {
        self.tx
            .send(Event::Control(
                connection(2),
                self.fixture.bytes("stopProofB64"),
            ))
            .await
            .unwrap();
    }
}

async fn read(rx: &mut crate::connection::Writer) -> Vec<u8> {
    timeout(TEST_TIMEOUT, rx.recv()).await.unwrap().unwrap()
}

async fn assert_closed(rx: &mut crate::connection::Writer) {
    assert!(timeout(TEST_TIMEOUT, rx.recv()).await.unwrap().is_none());
}

#[tokio::test]
async fn acknowledgements_wait_for_atomic_registration_receipts_and_exact_retries() {
    for committed in [false, true] {
        let mut host = Harness::new().await;
        let ownership = host.attempt().await;
        assert!(matches!(ownership.operation, Storage::Register { .. }));
        assert!(
            host.store
                .load(host.fixture.identity().share)
                .unwrap()
                .is_none()
        );
        assert!(host.sender.try_recv().is_err());
        let expected_retry = ownership.operation.clone();
        ownership.release.send(if committed {
            Receipt::LostAfterCommit
        } else {
            Receipt::FailedBeforeCommit
        });

        let retry = host.attempt().await;
        assert_eq!(retry.operation, expected_retry);
        assert_eq!(
            matches!(
                host.store
                    .load(host.fixture.identity().share)
                    .unwrap()
                    .map(|stored| stored.record()),
                Some(Record::Published(_))
            ),
            committed
        );
        assert!(host.sender.try_recv().is_err());
        retry.release.send(Receipt::Commit);
        assert_eq!(&read(&mut host.sender).await[..4], b"WS2K");

        host.stop().await;
        let stopping = host.attempt().await;
        assert!(host.stopper.try_recv().is_err());
        stopping.release.send(Receipt::Commit);
        let stopped = host.attempt().await;
        assert!(matches!(
            host.store
                .load(host.fixture.identity().share)
                .unwrap()
                .map(|stored| stored.record()),
            Some(Record::Stopping(_))
        ));
        assert!(host.stopper.try_recv().is_err());
        stopped.release.send(Receipt::Commit);
        assert_eq!(&read(&mut host.stopper).await[..4], b"WS2Y");
        assert!(matches!(
            host.store
                .load(host.fixture.identity().share)
                .unwrap()
                .map(|stored| stored.record()),
            Some(Record::Stopped(_))
        ));
        drop(host);
    }
}

#[tokio::test]
async fn startup_recovers_committed_registration_and_interrupted_stop_from_sqlite() {
    let fixture = Fixture::new();
    let identity = Identity {
        incarnation: crate::environment::incarnation().unwrap(),
        ..fixture.identity()
    };
    for committed in [1, 2] {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("authority.sqlite");
        let store = Database::open(&path, identity.relay).unwrap();
        for work in &fixture.works()[..committed] {
            store.execute(identity.share, work).unwrap();
        }
        drop(store);
        let store = Database::open(&path, identity.relay).unwrap();
        let (_tx, inbox) = mpsc::channel(8);
        let environment = Frozen {
            now: Arc::new(AtomicU64::new(fixture.now(false).0)),
            seeds: Arc::new(Mutex::new(VecDeque::new())),
        };
        let generation = Generation::new(identity, store.clone());
        let task = tokio::spawn(
            generation.track(
                ActorStartup {
                    store: store.clone(),
                    environment,
                    inbox,
                    attachments: Arc::new(Attachments::with_first_socket()),
                    generation: generation.clone(),
                    recovery: Recovery::vacant(&store),
                    node: Runtime::default(),
                }
                .load(),
            ),
        );
        timeout(Duration::from_secs(3), async {
            while !matches!(
                store
                    .load(identity.share)
                    .unwrap()
                    .map(|stored| stored.record()),
                Some(Record::Grace(_) | Record::Stopped(_))
            ) && !task.is_finished()
            {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        assert!(
            !task.is_finished(),
            "recovery task exited before reconciliation: {:?}",
            task.await
        );
        let record = store
            .load(identity.share)
            .unwrap()
            .map(|stored| stored.record());
        if committed == 1 {
            assert!(matches!(record, Some(Record::Grace(_))));
        } else {
            assert!(matches!(record, Some(Record::Stopped(_))));
        }
        task.abort();
        assert!(task.await.unwrap_err().is_cancelled());
    }
}

#[tokio::test]
async fn failed_actor_closes_mailbox_but_storage_still_fences_recovery() {
    let mut host = Harness::new().await;
    let publication = host.attempt().await;
    let (port, mut incoming, _) =
        crate::connection::test_channel(connection(3), crate::node::Runtime::default());
    host.tx
        .send(Event::Connected(connection(3), Box::new(port)))
        .await
        .unwrap();
    host.tx
        .send(Event::Control(
            connection(3),
            host.fixture.bytes("stopInitB64"),
        ))
        .await
        .unwrap();
    assert_closed(&mut incoming).await;
    assert_closed(&mut host.sender).await;
    timeout(TEST_TIMEOUT, host.tx.closed()).await.unwrap();
    assert!(host.recovery.try_recv().is_err());
    publication.release.send(Receipt::Commit);
    timeout(TEST_TIMEOUT, host.generation.wait_released())
        .await
        .unwrap();
    assert!(host.recovery.try_recv().is_ok());
    assert!(matches!(
        host.store
            .load(host.fixture.identity().share)
            .unwrap()
            .map(|stored| stored.record()),
        Some(Record::Published(_))
    ));
    drop(host);
}

#[tokio::test]
async fn cancelled_actor_cannot_lose_a_blocking_commit() {
    let mut host = Harness::new().await;
    let publication = host.attempt().await;
    host.task.abort();
    timeout(TEST_TIMEOUT, host.tx.closed()).await.unwrap();
    assert!(host.recovery.try_recv().is_err());
    assert!(!host.has_free_slot());
    publication.release.send(Receipt::LostAfterCommit);
    timeout(TEST_TIMEOUT, host.generation.wait_released())
        .await
        .unwrap();
    let identity = Identity {
        incarnation: crate::environment::incarnation().unwrap(),
        ..host.fixture.identity()
    };
    let generation = Generation::new(identity, host.store.clone());
    let (_tx, inbox) = mpsc::channel(8);
    let task = tokio::spawn(
        generation.track(
            ActorStartup {
                store: host.store.clone(),
                environment: Frozen {
                    now: Arc::new(AtomicU64::new(host.fixture.now(false).0)),
                    seeds: Arc::new(Mutex::new(VecDeque::new())),
                },
                inbox,
                attachments: Arc::new(Attachments::with_first_socket()),
                generation: generation.clone(),
                recovery: host.recovery.try_recv().unwrap(),
                node: Runtime::default(),
            }
            .load(),
        ),
    );
    let abort = generation.supervise(task, |_| async {});
    timeout(Duration::from_secs(3), async {
        while !matches!(
            host.store
                .load(identity.share)
                .unwrap()
                .map(|stored| stored.record()),
            Some(Record::Grace(_))
        ) {
            assert!(!abort.is_finished());
            tokio::task::yield_now().await;
        }
    })
    .await
    .unwrap();
    assert!(matches!(
        host.store
            .load(identity.share)
            .unwrap()
            .map(|stored| stored.record()),
        Some(Record::Grace(_))
    ));
    abort.abort();
    timeout(TEST_TIMEOUT, generation.wait_released())
        .await
        .unwrap();
    drop(host);
}

#[tokio::test]
async fn stop_supersedes_an_ownership_write_already_in_flight() {
    let mut host = Harness::new().await;
    let ownership = host.attempt().await;
    host.stop().await;
    // A same-mailbox marker proves STOP was processed while the write remains
    // blocked, without relying on a scheduling sleep or pretending it failed.
    host.tx
        .send(Event::Closed(connection(1), oneshot::channel().0))
        .await
        .unwrap();
    assert_closed(&mut host.sender).await;
    ownership.release.send(Receipt::Commit);
    let stopping = host.attempt().await;
    assert!(!host.has_free_slot());
    stopping.release.send(Receipt::Commit);
    let stopped = host.attempt().await;
    assert!(host.has_free_slot());
    stopped.release.send(Receipt::Commit);
    assert_eq!(&read(&mut host.stopper).await[..4], b"WS2Y");
    assert!(matches!(
        host.store
            .load(host.fixture.identity().share)
            .unwrap()
            .map(|stored| stored.record()),
        Some(Record::Stopped(_))
    ));
    drop(host);
}

#[tokio::test]
async fn graceful_mailbox_close_drains_in_flight_commit_before_returning() {
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let directory = tempfile::tempdir().unwrap();
    let store = Database::open(&directory.path().join("authority.sqlite"), identity.relay).unwrap();
    let (controlled, attempts) = Controlled::new(store.clone());
    let environment = Frozen {
        now: Arc::new(AtomicU64::new(fixture.now(false).0)),
        seeds: Arc::new(Mutex::new(VecDeque::from([fixture.seed(false)]))),
    };
    let (tx, inbox) = mpsc::channel(16);
    let generation = Generation::new(identity, store.clone());
    let actor = tokio::spawn(
        generation.track(
            ActorStartup {
                store: controlled,
                environment,
                inbox,
                attachments: Arc::new(Attachments::with_first_socket()),
                generation: generation.clone(),
                recovery: Recovery::vacant(&store),
                node: Runtime::default(),
            }
            .load(),
        ),
    );
    let (sender_tx, mut sender, _closure) =
        crate::connection::test_channel(connection(1), Runtime::default());
    tx.send(Event::Connected(connection(1), Box::new(sender_tx)))
        .await
        .unwrap();
    tx.send(Event::Control(
        connection(1),
        fixture.bytes("registerInitB64"),
    ))
    .await
    .unwrap();
    assert_eq!(&read(&mut sender).await[..4], b"WS2Q");
    tx.send(Event::Control(
        connection(1),
        fixture.bytes("registerProofB64"),
    ))
    .await
    .unwrap();
    tx.send(Event::Control(
        connection(1),
        fixture.bytes("descriptorUploadB64"),
    ))
    .await
    .unwrap();
    let publish = timeout(TEST_TIMEOUT, attempts.recv()).await.unwrap();
    publish.release.send(Receipt::Commit);
    assert_eq!(&read(&mut sender).await[..4], b"WS2K");

    tx.send(Event::Disconnected(connection(1))).await.unwrap();
    let grace = timeout(TEST_TIMEOUT, attempts.recv()).await.unwrap();
    assert!(matches!(grace.operation, Storage::CompareExchange { .. }));

    // Closing the mailbox while Grace persistence is still blocked must wait
    // for the in-flight commit instead of returning with Published still on disk.
    drop(tx);
    for _ in 0..8 {
        tokio::task::yield_now().await;
    }
    assert!(!actor.is_finished());

    grace.release.send(Receipt::Commit);
    timeout(TEST_TIMEOUT, actor)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(matches!(
        store
            .load(identity.share)
            .unwrap()
            .map(|stored| stored.record()),
        Some(Record::Grace(_))
    ));
}

#[test]
fn dropping_controlled_attempts_concurrently_with_execute_never_deadlocks() {
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let directory = tempfile::tempdir().unwrap();
    let store = Database::open(&directory.path().join("authority.sqlite"), identity.relay).unwrap();
    let operation = fixture.works().into_iter().next().unwrap();
    let (work_tx, work_rx) = std::sync::mpsc::channel::<(Controlled, Arc<std::sync::Barrier>)>();
    let (done_tx, done_rx) = std::sync::mpsc::channel();
    let worker = std::thread::spawn(move || {
        while let Ok((controlled, barrier)) = work_rx.recv() {
            barrier.wait();
            let _ = controlled.execute(identity.share, &operation);
            let _ = done_tx.send(());
        }
    });
    for _ in 0..256 {
        let (controlled, attempts) = Controlled::new(store.clone());
        let barrier = Arc::new(std::sync::Barrier::new(2));
        work_tx.send((controlled, Arc::clone(&barrier))).unwrap();
        barrier.wait();
        drop(attempts);
        done_rx
            .recv_timeout(TEST_TIMEOUT)
            .expect("Controlled::execute deadlocked after Attempts dropped");
    }
    drop(work_tx);
    worker.join().unwrap();
}
