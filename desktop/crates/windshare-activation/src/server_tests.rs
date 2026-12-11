use super::*;
use crate::{
    ActivationToken, ForegroundPresentation, IntentId, OwnerLaunch, Phase, Reply, Request,
    transport::{AcceptOutcome, Channel, ExitOutcome, OwnerProcess, Transport},
};
use serde::{Serialize, de::DeserializeOwned};
use std::{
    collections::VecDeque,
    sync::{
        Arc, Mutex,
        atomic::{AtomicUsize, Ordering},
        mpsc,
    },
    time::{Duration, Instant},
};

const TEST_TIMEOUT: Duration = Duration::from_secs(2);
const FAKE_TIMEOUT_SLICE: Duration = Duration::from_millis(10);

struct FakeProcess;

impl OwnerProcess for FakeProcess {
    fn poll_exit(&mut self) -> anyhow::Result<Option<ExitOutcome>> {
        Ok(None)
    }
}

struct FakeListener {
    dropped: mpsc::SyncSender<()>,
}

impl Drop for FakeListener {
    fn drop(&mut self) {
        let _ = self.dropped.send(());
    }
}

struct FakeConnection {
    incoming: Mutex<VecDeque<Vec<u8>>>,
}

impl FakeConnection {
    fn probe() -> Self {
        let mut incoming = VecDeque::new();
        incoming.push_back(crate::protocol::encode(&Request::Probe).unwrap());
        incoming.push_back(crate::protocol::encode(&()).unwrap());
        Self {
            incoming: Mutex::new(incoming),
        }
    }
}

impl Channel for FakeConnection {
    fn send<T: Serialize>(&self, value: &T, _deadline: Instant) -> anyhow::Result<()> {
        let _ = crate::protocol::encode(value).map_err(anyhow::Error::msg)?;
        Ok(())
    }

    fn receive<T: DeserializeOwned>(&self, _deadline: Instant) -> anyhow::Result<T> {
        let bytes = self
            .incoming
            .lock()
            .unwrap()
            .pop_front()
            .ok_or_else(|| anyhow::anyhow!("unexpected fake receive"))?;
        crate::protocol::decode(&bytes).map_err(anyhow::Error::msg)
    }
}

enum FakeStep {
    Retryable(&'static str),
    Fatal(&'static str),
    AcceptProbe,
}

#[derive(Clone)]
struct FakeTransport {
    steps: Arc<Mutex<VecDeque<FakeStep>>>,
    accept_times: Arc<Mutex<Vec<Instant>>>,
}

impl FakeTransport {
    fn new(steps: Vec<FakeStep>) -> Self {
        Self {
            steps: Arc::new(Mutex::new(VecDeque::from(steps))),
            accept_times: Arc::new(Mutex::new(Vec::new())),
        }
    }
}

impl Transport for FakeTransport {
    type Owner = ();
    type Listener = FakeListener;
    type Conn = FakeConnection;
    type Process = FakeProcess;

    fn endpoint_label(&self) -> String {
        "fake-server".into()
    }

    fn elect(&self) -> anyhow::Result<Option<Self::Owner>> {
        Ok(Some(()))
    }

    fn bind_owner(&self) -> anyhow::Result<Self::Listener> {
        anyhow::bail!("bind_owner is unused in Server::spawn_with_listener tests")
    }

    fn accept(
        &self,
        _listener: &mut Self::Listener,
        deadline: Instant,
    ) -> AcceptOutcome<Self::Conn> {
        self.accept_times.lock().unwrap().push(Instant::now());
        let step = self.steps.lock().unwrap().pop_front();
        match step {
            Some(FakeStep::Retryable(message)) => {
                AcceptOutcome::Retryable(anyhow::anyhow!(message))
            }
            Some(FakeStep::Fatal(message)) => AcceptOutcome::Fatal(anyhow::anyhow!(message)),
            Some(FakeStep::AcceptProbe) => AcceptOutcome::Accepted(FakeConnection::probe()),
            None => {
                let wait = deadline
                    .saturating_duration_since(Instant::now())
                    .min(FAKE_TIMEOUT_SLICE);
                std::thread::sleep(wait);
                AcceptOutcome::TimedOut
            }
        }
    }

    fn connect_owner(&self, _allow_foreground: bool) -> anyhow::Result<Self::Conn> {
        anyhow::bail!("connect_owner is unused in server loop tests")
    }

    fn spawn_owner(
        &self,
        _launch: OwnerLaunch<'_>,
        _activation_token: Option<&ActivationToken>,
    ) -> anyhow::Result<Self::Process> {
        Ok(FakeProcess)
    }

    fn foreground_after_spawn(&self) -> ForegroundPresentation {
        ForegroundPresentation::AlreadyHandled
    }
}

#[test]
fn fatal_accept_error_stops_listener_without_retrying() {
    let transport = FakeTransport::new(vec![
        FakeStep::Fatal("listener descriptor invalid"),
        FakeStep::Retryable("must not retry after fatal"),
    ]);
    let (dropped_tx, dropped_rx) = mpsc::sync_channel(1);
    let server = Server::spawn_with_listener(
        transport.clone(),
        FakeListener {
            dropped: dropped_tx,
        },
        |_| unreachable!("no client connection is accepted"),
    )
    .unwrap();
    // Listener drop proves the worker exited on its own while Server is still live.
    dropped_rx
        .recv_timeout(TEST_TIMEOUT)
        .expect("worker should terminate immediately after fatal accept error");
    assert_eq!(transport.accept_times.lock().unwrap().len(), 1);
    drop(server);
}

#[test]
fn retryable_accept_error_backs_off_before_retrying_and_recovers() {
    let transport = FakeTransport::new(vec![
        FakeStep::Retryable("emfile 1"),
        FakeStep::Retryable("emfile 2"),
        FakeStep::AcceptProbe,
    ]);
    let (dropped_tx, _dropped_rx) = mpsc::sync_channel(1);
    let (served_tx, served_rx) = mpsc::sync_channel(1);
    let served_count = Arc::new(AtomicUsize::new(0));
    let count_for_cb = served_count.clone();
    let instance = IntentId::new();
    let server = Server::spawn_with_listener(
        transport.clone(),
        FakeListener {
            dropped: dropped_tx,
        },
        move |request| {
            assert!(matches!(request, Request::Probe));
            count_for_cb.fetch_add(1, Ordering::Release);
            let _ = served_tx.send(());
            Reply::Status {
                instance,
                phase: Phase::Running,
            }
        },
    )
    .unwrap();
    served_rx
        .recv_timeout(TEST_TIMEOUT)
        .expect("listener should recover and serve after retryable errors");
    drop(server);

    let times = transport.accept_times.lock().unwrap().clone();
    assert!(times.len() >= 3, "expected at least 3 accept calls");
    assert_eq!(served_count.load(Ordering::Acquire), 1);
    let min_single_gap = ACCEPT_RETRY_BACKOFF / 2;
    assert!(
        times[1].duration_since(times[0]) >= min_single_gap,
        "first retryable error did not back off: {:?}",
        times[1].duration_since(times[0])
    );
    assert!(
        times[2].duration_since(times[1]) >= min_single_gap,
        "second retryable error did not back off: {:?}",
        times[2].duration_since(times[1])
    );
    assert!(
        times[2].duration_since(times[0]) >= ACCEPT_RETRY_BACKOFF,
        "consecutive retryable errors ran too quickly: {:?}",
        times[2].duration_since(times[0])
    );
}
