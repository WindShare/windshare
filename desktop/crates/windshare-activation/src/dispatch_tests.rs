use super::*;
use crate::{
    Activation, ActivationToken, EntrySource, ForegroundPresentation, IntentId, Phase, Reply,
    Request, ShareIntent,
    transport::{AcceptOutcome, Channel, ExitOutcome, OwnerProcess, Transport},
};
use serde::{Serialize, de::DeserializeOwned};
use std::{
    collections::VecDeque,
    path::{Path, PathBuf},
    sync::{Arc, Mutex, mpsc},
    time::{Duration, Instant},
};

struct FakeChannel {
    incoming: Mutex<VecDeque<Vec<u8>>>,
    on_request: Arc<dyn Fn(Request) -> Option<Reply> + Send + Sync>,
}

impl Channel for FakeChannel {
    fn send<T: Serialize>(&self, value: &T, _deadline: Instant) -> anyhow::Result<()> {
        let bytes = crate::protocol::encode(value).map_err(anyhow::Error::msg)?;
        if let Ok(request) = crate::protocol::decode::<Request>(&bytes)
            && let Some(reply) = (self.on_request)(request)
        {
            let encoded = crate::protocol::encode(&reply).map_err(anyhow::Error::msg)?;
            self.incoming.lock().unwrap().push_back(encoded);
        }
        Ok(())
    }

    fn receive<T: DeserializeOwned>(&self, _deadline: Instant) -> anyhow::Result<T> {
        let bytes = self
            .incoming
            .lock()
            .unwrap()
            .pop_front()
            .ok_or_else(|| anyhow::anyhow!("no fake reply queued"))?;
        crate::protocol::decode(&bytes).map_err(anyhow::Error::msg)
    }
}

struct FakeProcess {
    outcomes: VecDeque<Option<ExitOutcome>>,
}

impl OwnerProcess for FakeProcess {
    fn poll_exit(&mut self) -> anyhow::Result<Option<ExitOutcome>> {
        Ok(self.outcomes.pop_front().flatten())
    }
}

enum ActivateBehavior {
    Accept,
    DropAndExitOwner,
    DropThenRestartOwner(IntentId),
}

struct FakeState {
    owner_running: bool,
    instance: IntentId,
    spawned_tokens: Vec<Option<ActivationToken>>,
    activate_foregrounds: Vec<ForegroundPresentation>,
    connect_allow_foreground: Vec<bool>,
    foreground_after_spawn: ForegroundPresentation,
    spawn_outcomes: VecDeque<VecDeque<Option<ExitOutcome>>>,
    make_running_after_spawn: bool,
    make_running_after_connect_failures: Option<u32>,
    connect_failures_after_spawn: u32,
    activate_behavior: ActivateBehavior,
    activate_attempts: u32,
}

#[derive(Clone)]
struct FakeTransport {
    state: Arc<Mutex<FakeState>>,
}

impl Transport for FakeTransport {
    type Owner = ();
    type Listener = ();
    type Conn = FakeChannel;
    type Process = FakeProcess;

    fn endpoint_label(&self) -> String {
        "fake".into()
    }

    fn elect(&self) -> anyhow::Result<Option<Self::Owner>> {
        let state = self.state.lock().unwrap();
        Ok((!state.owner_running).then_some(()))
    }

    fn bind_owner(&self) -> anyhow::Result<Self::Listener> {
        Ok(())
    }

    fn accept(
        &self,
        _listener: &mut Self::Listener,
        _deadline: Instant,
    ) -> AcceptOutcome<Self::Conn> {
        AcceptOutcome::TimedOut
    }

    fn connect_owner(&self, allow_foreground: bool) -> anyhow::Result<Self::Conn> {
        let state_arc = self.state.clone();
        let running = {
            let mut state = state_arc.lock().unwrap();
            if !state.owner_running
                && !state.spawned_tokens.is_empty()
                && let Some(threshold) = state.make_running_after_connect_failures
            {
                if state.connect_failures_after_spawn >= threshold {
                    state.owner_running = true;
                } else {
                    state.connect_failures_after_spawn += 1;
                }
            }
            if state.owner_running {
                state.connect_allow_foreground.push(allow_foreground);
            }
            state.owner_running
        };
        anyhow::ensure!(running, "owner offline");
        Ok(FakeChannel {
            incoming: Mutex::new(VecDeque::new()),
            on_request: Arc::new(move |request| match request {
                Request::Probe => {
                    let instance = state_arc.lock().unwrap().instance;
                    Some(Reply::Status {
                        instance,
                        phase: Phase::Running,
                    })
                }
                Request::Activate {
                    instance,
                    foreground,
                    ..
                } => {
                    let mut state = state_arc.lock().unwrap();
                    state.activate_foregrounds.push(foreground);
                    state.activate_attempts += 1;
                    let reply = match state.activate_behavior {
                        ActivateBehavior::Accept => Some(Reply::Accepted { instance }),
                        ActivateBehavior::DropAndExitOwner => {
                            state.owner_running = false;
                            None
                        }
                        ActivateBehavior::DropThenRestartOwner(replacement) => {
                            if state.activate_attempts == 1 {
                                None
                            } else {
                                state.instance = replacement;
                                Some(Reply::Status {
                                    instance: replacement,
                                    phase: Phase::Running,
                                })
                            }
                        }
                    };
                    drop(state);
                    reply
                }
            }),
        })
    }

    fn spawn_owner(
        &self,
        _executable: &Path,
        activation_token: Option<&ActivationToken>,
    ) -> anyhow::Result<Self::Process> {
        let mut state = self.state.lock().unwrap();
        state.spawned_tokens.push(activation_token.cloned());
        if state.make_running_after_spawn {
            state.owner_running = true;
        }
        let outcomes = state.spawn_outcomes.pop_front().unwrap_or_default();
        drop(state);
        Ok(FakeProcess { outcomes })
    }

    fn foreground_after_spawn(&self) -> ForegroundPresentation {
        self.state.lock().unwrap().foreground_after_spawn.clone()
    }
}

fn sample_activation() -> Activation {
    share_activation(EntrySource::FileManager)
}

fn share_activation(source: EntrySource) -> Activation {
    Activation::ShareSelection(ShareIntent::new(
        source,
        vec![PathBuf::from("/tmp/example.txt")],
    ))
}

fn base_state(owner_running: bool) -> FakeState {
    FakeState {
        owner_running,
        instance: IntentId::new(),
        spawned_tokens: Vec::new(),
        activate_foregrounds: Vec::new(),
        connect_allow_foreground: Vec::new(),
        foreground_after_spawn: ForegroundPresentation::AlreadyHandled,
        spawn_outcomes: VecDeque::new(),
        make_running_after_spawn: false,
        make_running_after_connect_failures: None,
        connect_failures_after_spawn: 0,
        activate_behavior: ActivateBehavior::Accept,
        activate_attempts: 0,
    }
}

#[test]
fn failed_cold_start_bails_immediately_instead_of_respawning_until_timeout() {
    let state = Arc::new(Mutex::new(FakeState {
        spawn_outcomes: VecDeque::from([VecDeque::from([Some(ExitOutcome::Failed(Some(1)))])]),
        ..base_state(false)
    }));
    let transport = FakeTransport {
        state: state.clone(),
    };
    let error = deliver_with_options(
        &transport,
        &sample_activation(),
        ActivationToken::parse("tok-cold"),
        Path::new("windshare"),
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap_err();
    assert!(error.to_string().contains("exit code 1"), "{error:#}");
    assert_eq!(state.lock().unwrap().spawned_tokens.len(), 1);
}

#[test]
fn repeated_clean_exits_without_owner_are_bounded_by_max_owner_launches() {
    let state = Arc::new(Mutex::new(FakeState {
        spawn_outcomes: VecDeque::from([
            VecDeque::from([Some(ExitOutcome::Success)]),
            VecDeque::from([Some(ExitOutcome::Success)]),
        ]),
        ..base_state(false)
    }));
    let transport = FakeTransport {
        state: state.clone(),
    };
    let error = deliver_with_options(
        &transport,
        &sample_activation(),
        None,
        Path::new("windshare"),
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap_err();
    assert!(error.to_string().contains("exited repeatedly"), "{error:#}");
    assert_eq!(
        state.lock().unwrap().spawned_tokens.len(),
        MAX_OWNER_LAUNCHES as usize
    );
}

#[test]
fn pending_async_launcher_waits_for_delayed_owner_without_double_spawning() {
    let state = Arc::new(Mutex::new(FakeState {
        make_running_after_connect_failures: Some(3),
        foreground_after_spawn: ForegroundPresentation::Focus,
        ..base_state(false)
    }));
    let transport = FakeTransport {
        state: state.clone(),
    };
    deliver_with_options(
        &transport,
        &sample_activation(),
        None,
        Path::new("windshare"),
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap();
    let locked = state.lock().unwrap();
    assert_eq!(locked.spawned_tokens.len(), 1);
    assert_eq!(
        locked.activate_foregrounds,
        vec![ForegroundPresentation::Focus]
    );
}

#[test]
fn cold_start_hands_token_to_spawned_owner_once_without_replaying_on_activate() {
    let state = Arc::new(Mutex::new(FakeState {
        make_running_after_spawn: true,
        ..base_state(false)
    }));
    let transport = FakeTransport {
        state: state.clone(),
    };
    let token = ActivationToken::parse("tok-single-use").unwrap();
    deliver_with_options(
        &transport,
        &sample_activation(),
        Some(token.clone()),
        Path::new("windshare"),
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap();
    let locked = state.lock().unwrap();
    assert_eq!(locked.spawned_tokens, vec![Some(token)]);
    assert_eq!(
        locked.activate_foregrounds,
        vec![ForegroundPresentation::AlreadyHandled]
    );
    assert_eq!(locked.connect_allow_foreground, vec![false, false]);
}

#[test]
fn cold_start_preserves_ipc_focus_when_transport_grants_foreground_on_activate() {
    let state = Arc::new(Mutex::new(FakeState {
        make_running_after_spawn: true,
        foreground_after_spawn: ForegroundPresentation::Focus,
        ..base_state(false)
    }));
    let transport = FakeTransport {
        state: state.clone(),
    };
    deliver_with_options(
        &transport,
        &sample_activation(),
        None,
        Path::new("windshare"),
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap();
    let locked = state.lock().unwrap();
    assert_eq!(locked.spawned_tokens, vec![None]);
    assert_eq!(
        locked.activate_foregrounds,
        vec![ForegroundPresentation::Focus]
    );
    assert_eq!(locked.connect_allow_foreground, vec![false, true]);
}

#[test]
fn warm_handoff_skips_retry_backoff_and_forwards_token_on_activate() {
    let state = Arc::new(Mutex::new(base_state(true)));
    let transport = FakeTransport {
        state: state.clone(),
    };
    let token = ActivationToken::parse("tok-warm").unwrap();
    let started = Instant::now();
    deliver_with_options(
        &transport,
        &sample_activation(),
        Some(token.clone()),
        Path::new("windshare"),
        Duration::from_secs(5),
        // Large retry interval ensures a regression to sleeping between Probe
        // and Activate fails immediately.
        Duration::from_secs(2),
    )
    .unwrap();
    assert!(started.elapsed() < Duration::from_millis(500));
    let locked = state.lock().unwrap();
    assert_eq!(locked.spawned_tokens, vec![]);
    assert_eq!(
        locked.activate_foregrounds,
        vec![ForegroundPresentation::WithToken(token)]
    );
    assert_eq!(locked.connect_allow_foreground, vec![false, true]);
}

#[test]
fn delivery_errors_match_activation_kind_and_source() {
    assert_eq!(
        format_delivery_error(
            &Activation::ShowWindow,
            DeliveryFailure::TimedOut,
            "your file manager"
        ),
        "WindShare did not respond in time. Try opening it again."
    );
    assert_eq!(
        format_delivery_error(
            &Activation::ShowWindow,
            DeliveryFailure::Restarted,
            "Explorer"
        ),
        "WindShare restarted before responding. Try opening it again."
    );
    assert_eq!(
        format_delivery_error(
            &Activation::ShowWindow,
            DeliveryFailure::Exited,
            "your file manager"
        ),
        "WindShare exited before responding. Try opening it again."
    );

    let file_manager = share_activation(EntrySource::FileManager);
    assert_eq!(
        format_delivery_error(&file_manager, DeliveryFailure::TimedOut, "Explorer"),
        "WindShare did not accept the selection in time. Retry from Explorer."
    );
    assert_eq!(
        format_delivery_error(
            &file_manager,
            DeliveryFailure::Restarted,
            "your file manager"
        ),
        "WindShare restarted before confirming the selection. Retry from your file manager."
    );
    assert_eq!(
        format_delivery_error(&file_manager, DeliveryFailure::Exited, "your file manager"),
        "WindShare exited before confirming the selection. Retry from your file manager."
    );

    let cli = share_activation(EntrySource::CommandLine);
    assert_eq!(
        format_delivery_error(&cli, DeliveryFailure::TimedOut, "your file manager"),
        "WindShare did not accept the selection in time. Run the command again."
    );
    assert_eq!(
        format_delivery_error(&cli, DeliveryFailure::Restarted, "Explorer"),
        "WindShare restarted before confirming the selection. Run the command again."
    );
    assert_eq!(
        format_delivery_error(&cli, DeliveryFailure::Exited, "your file manager"),
        "WindShare exited before confirming the selection. Run the command again."
    );

    let share_target = share_activation(EntrySource::ShareTarget);
    assert_eq!(
        format_delivery_error(&share_target, DeliveryFailure::TimedOut, "Explorer"),
        "WindShare did not accept the selection in time. Retry the share."
    );
    assert_eq!(
        format_delivery_error(&share_target, DeliveryFailure::Restarted, "Explorer"),
        "WindShare restarted before confirming the selection. Retry the share."
    );
    assert_eq!(
        format_delivery_error(&share_target, DeliveryFailure::Exited, "Explorer"),
        "WindShare exited before confirming the selection. Retry the share."
    );
}

#[test]
fn deliver_reports_activation_specific_errors_for_timeout_exit_and_restart() {
    let timeout_transport = FakeTransport {
        state: Arc::new(Mutex::new(base_state(true))),
    };
    let timeout_error = deliver_with_options(
        &timeout_transport,
        &Activation::ShowWindow,
        None,
        Path::new("windshare"),
        Duration::ZERO,
        Duration::from_millis(1),
    )
    .unwrap_err();
    assert_eq!(
        timeout_error.to_string(),
        "WindShare did not respond in time. Try opening it again."
    );

    let exit_transport = FakeTransport {
        state: Arc::new(Mutex::new(FakeState {
            activate_behavior: ActivateBehavior::DropAndExitOwner,
            ..base_state(true)
        })),
    };
    let exit_error = deliver_with_options(
        &exit_transport,
        &share_activation(EntrySource::CommandLine),
        None,
        Path::new("windshare"),
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap_err();
    assert_eq!(
        exit_error.to_string(),
        "WindShare exited before confirming the selection. Run the command again."
    );

    let restart_transport = FakeTransport {
        state: Arc::new(Mutex::new(FakeState {
            activate_behavior: ActivateBehavior::DropThenRestartOwner(IntentId::new()),
            ..base_state(true)
        })),
    };
    let restart_error = deliver_with_options(
        &restart_transport,
        &share_activation(EntrySource::FileManager),
        None,
        Path::new("windshare"),
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap_err();
    assert_eq!(
        restart_error.to_string(),
        format!(
            "WindShare restarted before confirming the selection. Retry from {FILE_MANAGER_LABEL}."
        )
    );
}

struct MemoryChannel {
    tx: mpsc::Sender<Vec<u8>>,
    rx: Mutex<mpsc::Receiver<Vec<u8>>>,
}

impl MemoryChannel {
    fn pair() -> (Self, Self) {
        let (a_tx, b_rx) = mpsc::channel();
        let (b_tx, a_rx) = mpsc::channel();
        (
            Self {
                tx: a_tx,
                rx: Mutex::new(a_rx),
            },
            Self {
                tx: b_tx,
                rx: Mutex::new(b_rx),
            },
        )
    }
}

impl Channel for MemoryChannel {
    fn send<T: Serialize>(&self, value: &T, _deadline: Instant) -> anyhow::Result<()> {
        let bytes = crate::protocol::encode(value).map_err(anyhow::Error::msg)?;
        self.tx
            .send(bytes)
            .map_err(|_| anyhow::anyhow!("memory channel closed"))
    }

    fn receive<T: DeserializeOwned>(&self, deadline: Instant) -> anyhow::Result<T> {
        let remaining = deadline.saturating_duration_since(Instant::now());
        let bytes = self
            .rx
            .lock()
            .unwrap()
            .recv_timeout(remaining)
            .map_err(|error| anyhow::anyhow!("memory channel receive: {error}"))?;
        crate::protocol::decode(&bytes).map_err(anyhow::Error::msg)
    }
}

#[test]
fn handoff_exchange_accepts_valid_envelope_and_propagates_post_connect_rejections() {
    let deadline = Instant::now() + Duration::from_secs(2);
    let valid_path = std::env::current_dir().unwrap().join("handoff.txt");

    // Case 1: Happy path -> Accepted + final confirmation.
    let (host_ch, child_ch) = MemoryChannel::pair();
    let expected = DispatchEnvelope {
        activation: Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![valid_path.clone()],
        )),
        activation_token: ActivationToken::parse("tok-handoff"),
    };
    let receiver = std::thread::spawn(move || receive_handoff(&child_ch, deadline, || Ok(())));
    assert!(send_handoff(&host_ch, &expected, deadline).is_ok());
    assert_eq!(receiver.join().unwrap().unwrap(), expected);

    // Case 2: Validation fails -> before_ack skipped, concrete error returned via Rejected.
    let (host_ch, child_ch) = MemoryChannel::pair();
    let invalid = DispatchEnvelope {
        activation: Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![PathBuf::from("relative-only")],
        )),
        activation_token: None,
    };
    let before_ack_ran = Arc::new(Mutex::new(false));
    let flag = before_ack_ran.clone();
    let receiver = std::thread::spawn(move || {
        receive_handoff(&child_ch, deadline, move || {
            *flag.lock().unwrap() = true;
            Ok(())
        })
    });
    match send_handoff(&host_ch, &invalid, deadline) {
        Err(HandoffSendError::Rejected(message)) => {
            assert!(
                message.contains("absolute"),
                "unexpected message: {message}"
            );
        }
        other => panic!(
            "expected cooperative rejection, got {:?}",
            other.err().map(|_| "err")
        ),
    }
    assert!(receiver.join().unwrap().is_err());
    assert!(!*before_ack_ran.lock().unwrap());

    // Case 3: before_ack (e.g. self-detach) fails -> concrete error returned via Rejected.
    let (host_ch, child_ch) = MemoryChannel::pair();
    let valid = DispatchEnvelope {
        activation: Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![valid_path],
        )),
        activation_token: None,
    };
    let receiver = std::thread::spawn(move || {
        receive_handoff(&child_ch, deadline, || {
            anyhow::bail!("cannot self-detach after background threads started (threads=2)")
        })
    });
    match send_handoff(&host_ch, &valid, deadline) {
        Err(HandoffSendError::Rejected(message)) => {
            assert!(
                message.contains("background threads"),
                "unexpected message: {message}"
            );
        }
        other => panic!(
            "expected cooperative rejection, got {:?}",
            other.err().map(|_| "err")
        ),
    }
    assert!(receiver.join().unwrap().is_err());

    // Case 4: Malformed envelope bytes -> decode error returned via Rejected.
    let (host_ch, child_ch) = MemoryChannel::pair();
    let receiver = std::thread::spawn(move || receive_handoff(&child_ch, deadline, || Ok(())));
    host_ch
        .tx
        .send(b"{\"not\":\"an envelope\"}".to_vec())
        .unwrap();
    let ack: DispatchAck = host_ch.receive(deadline).unwrap();
    match ack {
        DispatchAck::Rejected(message) => assert_ne!(message.trim(), ""),
        DispatchAck::Accepted => panic!("malformed envelope must be rejected"),
    }
    assert!(receiver.join().unwrap().is_err());

    // Case 5: Broken peer channel surfaces a Transport error with cause details.
    let (host_ch, child_ch) = MemoryChannel::pair();
    drop(child_ch);
    match send_handoff(&host_ch, &valid, deadline) {
        Err(HandoffSendError::Transport(error)) => {
            assert!(
                error.to_string().contains("closed"),
                "unexpected transport error: {error:#}"
            );
        }
        other => panic!(
            "expected transport error, got {:?}",
            other.err().map(|_| "err")
        ),
    }
}
