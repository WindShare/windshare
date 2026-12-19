use super::*;
use crate::{
    Activation, ActivationToken, EntrySource, ForegroundPresentation, IntentId, Phase, Reply,
    Request, ShareIntent,
    protocol::{EncodeError, EncodedMessage, MAX_MESSAGE_BYTES},
    transport::{AcceptOutcome, Channel, ExitOutcome, OwnerProcess, Transport},
};
use serde::de::DeserializeOwned;
use std::{
    collections::VecDeque,
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

struct FakeChannel {
    incoming: Mutex<VecDeque<EncodedMessage>>,
    on_request: Arc<dyn Fn(Request) -> Option<Reply> + Send + Sync>,
}

impl Channel for FakeChannel {
    fn send_encoded(&self, bytes: EncodedMessage, _deadline: Instant) -> anyhow::Result<()> {
        if let Ok(request) = crate::protocol::decode::<Request>(&bytes)
            && let Some(reply) = (self.on_request)(request)
        {
            let encoded = crate::protocol::encode(&reply)?;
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

enum OwnerBehavior {
    Accept,
    RequireConfig(crate::ConfigRequirement),
    DropAndExitOwner,
    DropThenRestartOwner(IntentId),
    StartingThenReady,
    ExitWhileStarting,
    CloseOnProbe(IntentId),
    CloseOnActivate(IntentId),
    ExitOnActivate(Reply),
}

struct FakeState {
    owner_running: bool,
    instance: IntentId,
    spawned_launches: Vec<(PathBuf, bool)>,
    spawned_tokens: Vec<Option<ActivationToken>>,
    activate_foregrounds: Vec<ForegroundPresentation>,
    selection_feedback: Vec<SelectionFeedback>,
    connect_allow_foreground: Vec<bool>,
    foreground_after_spawn: ForegroundPresentation,
    spawn_outcomes: VecDeque<VecDeque<Option<ExitOutcome>>>,
    make_running_after_spawn: bool,
    make_running_after_connect_failures: Option<u32>,
    connect_failures_after_spawn: u32,
    owner_behavior: OwnerBehavior,
    activate_attempts: u32,
    lost_receipts: u32,
    accepted: Vec<(IntentId, Activation)>,
}

#[derive(Clone)]
struct FakeTransport {
    state: Arc<Mutex<FakeState>>,
}

impl Transport for FakeTransport {
    type Owner = ();
    type Listener = ();
    type Conn = FakeChannel;
    type Session<'a> = Self::Conn;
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
                    let mut state = state_arc.lock().unwrap();
                    let instance = state.instance;
                    let phase = match state.owner_behavior {
                        OwnerBehavior::StartingThenReady => {
                            state.owner_behavior = OwnerBehavior::Accept;
                            Phase::Starting
                        }
                        OwnerBehavior::ExitWhileStarting => {
                            state.owner_running = false;
                            Phase::Starting
                        }
                        OwnerBehavior::CloseOnProbe(replacement) => {
                            state.instance = replacement;
                            state.owner_behavior = OwnerBehavior::Accept;
                            Phase::Closing
                        }
                        _ => Phase::Running,
                    };
                    drop(state);
                    Some(Reply::Status { instance, phase })
                }
                Request::Activate {
                    instance,
                    foreground,
                    config,
                    activation,
                    selection_feedback,
                } => {
                    let mut state = state_arc.lock().unwrap();
                    state.selection_feedback.push(selection_feedback);
                    state.activate_foregrounds.push(foreground);
                    state.activate_attempts += 1;
                    assert_eq!(instance, state.instance, "must probe the new owner");
                    if state.activate_attempts <= state.lost_receipts {
                        state.accepted.push((instance, activation));
                        return None;
                    }
                    let reply = match state.owner_behavior {
                        OwnerBehavior::Accept => Some(Reply::Accepted { instance }),
                        OwnerBehavior::StartingThenReady
                        | OwnerBehavior::ExitWhileStarting
                        | OwnerBehavior::CloseOnProbe(_) => panic!("activation before probe"),
                        OwnerBehavior::CloseOnActivate(replacement) => {
                            state.instance = replacement;
                            state.owner_behavior = OwnerBehavior::Accept;
                            Some(Reply::Closing)
                        }
                        OwnerBehavior::RequireConfig(ref expected) => {
                            if &config == expected {
                                Some(Reply::Accepted { instance })
                            } else {
                                Some(Reply::Rejected {
                                    message: "configuration conflict".into(),
                                })
                            }
                        }
                        OwnerBehavior::ExitOnActivate(ref reply) => {
                            let reply = reply.clone();
                            state.owner_running = false;
                            state.instance = IntentId::new();
                            state.owner_behavior = OwnerBehavior::Accept;
                            Some(reply)
                        }
                        OwnerBehavior::DropAndExitOwner => {
                            state.owner_running = false;
                            None
                        }
                        OwnerBehavior::DropThenRestartOwner(replacement) => {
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
                    if matches!(reply, Some(Reply::Accepted { .. })) {
                        state.accepted.push((instance, activation));
                    }
                    drop(state);
                    reply
                }
            }),
        })
    }

    fn spawn_owner(
        &self,
        launch: OwnerLaunch<'_>,
        activation_token: Option<&ActivationToken>,
    ) -> anyhow::Result<Self::Process> {
        let mut state = self.state.lock().unwrap();
        state
            .spawned_launches
            .push((launch.executable.to_path_buf(), launch.compact));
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
        spawned_launches: Vec::new(),
        spawned_tokens: Vec::new(),
        activate_foregrounds: Vec::new(),
        selection_feedback: Vec::new(),
        connect_allow_foreground: Vec::new(),
        foreground_after_spawn: ForegroundPresentation::AlreadyHandled,
        spawn_outcomes: VecDeque::new(),
        make_running_after_spawn: false,
        make_running_after_connect_failures: None,
        connect_failures_after_spawn: 0,
        owner_behavior: OwnerBehavior::Accept,
        activate_attempts: 0,
        lost_receipts: 0,
        accepted: Vec::new(),
    }
}

impl FakeTransport {
    fn forward(
        &self,
        session: &mut DeliverySession<FakeProcess>,
        activation: &Activation,
    ) -> Result<(), DeliveryError> {
        session.deliver(
            self,
            activation,
            None,
            OwnerLaunch::new(Path::new("windshare")),
            &ConfigRequirement::Unspecified,
        )
    }
}

#[test]
fn one_session_preserves_separate_drop_receipts_and_a_shared_deadline() {
    let transport = FakeTransport {
        state: Arc::new(Mutex::new(FakeState {
            make_running_after_spawn: true,
            ..base_state(false)
        })),
    };
    let mut session = DeliverySession::new(
        Instant::now() + Duration::from_secs(1),
        Duration::ZERO,
        SelectionFeedback::Sender,
    );
    let requests = [
        sample_activation(),
        sample_activation(),
        Activation::ShowWindow,
    ];
    for request in &requests {
        transport.forward(&mut session, request).unwrap();
    }
    session.deadline = Instant::now();
    assert!(
        transport
            .forward(&mut session, &sample_activation())
            .is_err()
    );
    let state = transport.state.lock().unwrap();
    assert_eq!(state.spawned_launches.len(), 1);
    assert_eq!(
        state.accepted,
        requests.map(|request| (state.instance, request))
    );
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
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap_err();
    assert!(error.to_string().contains("exit code 1"), "{error:#}");
    assert_eq!(state.lock().unwrap().spawned_tokens.len(), 1);
}

#[test]
fn new_instance_exit_without_status_fails_once_without_claiming_a_signal() {
    let state = Arc::new(Mutex::new(FakeState {
        spawn_outcomes: VecDeque::from([VecDeque::from([
            None,
            Some(ExitOutcome::StatusUnavailable { preexisting: false }),
        ])]),
        ..base_state(false)
    }));
    let error = deliver_with_options(
        &FakeTransport {
            state: state.clone(),
        },
        &share_activation(EntrySource::CommandLine),
        None,
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
        Duration::from_secs(1),
        Duration::ZERO,
    )
    .unwrap_err();
    assert!(
        error.to_string().contains("exit status unavailable"),
        "{error:#}"
    );
    assert!(!error.to_string().contains("signal"), "{error:#}");
    assert_eq!(state.lock().unwrap().spawned_launches.len(), 1);
}

#[test]
fn owner_exiting_after_a_starting_probe_fails_without_transferring_the_selection() {
    let transport = FakeTransport {
        state: Arc::new(Mutex::new(FakeState {
            make_running_after_spawn: true,
            owner_behavior: OwnerBehavior::ExitWhileStarting,
            spawn_outcomes: VecDeque::from([VecDeque::from([Some(
                ExitOutcome::StatusUnavailable { preexisting: false },
            )])]),
            ..base_state(false)
        })),
    };
    let error = deliver_with_options(
        &transport,
        &share_activation(EntrySource::CommandLine),
        None,
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
        Duration::from_secs(1),
        Duration::ZERO,
    )
    .unwrap_err();
    assert!(
        error.to_string().contains("exit status unavailable"),
        "{error:#}"
    );
    let state = transport.state.lock().unwrap();
    assert_eq!(state.spawned_launches.len(), 1);
    assert_eq!(state.connect_allow_foreground, [false]);
    assert_eq!(state.activate_attempts, 0);
}

#[test]
fn reused_instance_closing_during_launch_allows_one_replacement() {
    let state = Arc::new(Mutex::new(FakeState {
        spawn_outcomes: VecDeque::from([VecDeque::from([Some(ExitOutcome::StatusUnavailable {
            preexisting: true,
        })])]),
        make_running_after_connect_failures: Some(1),
        ..base_state(false)
    }));
    deliver_with_options(
        &FakeTransport {
            state: state.clone(),
        },
        &sample_activation(),
        None,
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
        Duration::from_secs(1),
        Duration::ZERO,
    )
    .unwrap();
    let state = state.lock().unwrap();
    assert_eq!(state.spawned_launches.len(), 2);
    assert_eq!(state.activate_attempts, 1);
}

#[test]
fn closing_before_acceptance_reprobes_and_delivers_the_original_share_once() {
    let replacement = IntentId::new();
    for (owner_behavior, attempts) in [
        (OwnerBehavior::CloseOnProbe(replacement), 1),
        (OwnerBehavior::CloseOnActivate(replacement), 2),
    ] {
        let share = share_activation(EntrySource::CommandLine);
        let transport = FakeTransport {
            state: Arc::new(Mutex::new(FakeState {
                owner_behavior,
                ..base_state(true)
            })),
        };
        deliver_with_options(
            &transport,
            &share,
            None,
            OwnerLaunch::new(Path::new("windshare")),
            &crate::ConfigRequirement::Unspecified,
            Duration::from_secs(1),
            Duration::ZERO,
        )
        .unwrap();
        let state = transport.state.lock().unwrap();
        assert_eq!(state.activate_attempts, attempts);
        assert_eq!(state.accepted, [(replacement, share)]);
        assert_eq!(state.spawned_launches, vec![]);
        drop(state);
    }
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
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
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
        owner_behavior: OwnerBehavior::StartingThenReady,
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
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
        Duration::from_secs(5),
        Duration::from_millis(1),
    )
    .unwrap();
    let locked = state.lock().unwrap();
    assert_eq!(locked.spawned_tokens.len(), 1);
    assert_eq!(locked.connect_allow_foreground, [false, false, true]);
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
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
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
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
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

fn oversized_selection() -> Activation {
    // Each 'x' costs four bytes ("120,") in the native path array on both platforms.
    const PATH_PADDING: usize = MAX_MESSAGE_BYTES / crate::MAX_SELECTED_ROOTS / 4;
    let directory = std::env::current_dir()
        .unwrap()
        .join("x".repeat(PATH_PADDING));
    let roots = (0..crate::MAX_SELECTED_ROOTS)
        .map(|index| directory.join(index.to_string()))
        .collect();
    let intent = ShareIntent::new(EntrySource::FileManager, roots);
    intent.validate().unwrap();
    Activation::ShareSelection(intent)
}

#[test]
fn oversized_selection_fails_before_launching_an_owner_or_handing_off_its_token() {
    let transport = FakeTransport {
        state: Arc::new(Mutex::new(FakeState {
            make_running_after_spawn: true,
            ..base_state(false)
        })),
    };
    let activation = oversized_selection();
    let config = crate::ConfigRequirement::File("/tmp/settings.json".into());
    let error = deliver_with_options(
        &transport,
        &activation,
        Some(ActivationToken::parse("tok-single-use").unwrap()),
        OwnerLaunch::new(Path::new("windshare")),
        &config,
        Duration::from_secs(2),
        Duration::from_millis(1),
    )
    .unwrap_err();

    let state = transport.state.lock().unwrap();
    assert_eq!(state.spawned_launches, vec![]);
    assert_eq!(state.spawned_tokens, vec![]);
    assert_eq!(state.activate_attempts, 0);
    let instance = state.instance;
    drop(state);

    // The token belongs to the child's environment, not to the follow-up request.
    let expected = serde_json::to_vec(&Request::Activate {
        instance,
        activation,
        config,
        selection_feedback: SelectionFeedback::Window,
        foreground: ForegroundPresentation::AlreadyHandled,
    })
    .unwrap();
    assert!(matches!(
        error.downcast_ref::<EncodeError>(),
        Some(EncodeError::TooLarge { bytes }) if *bytes == expected.len()
    ));
}

#[test]
fn oversized_selection_fails_after_probe_without_contacting_the_owner_again() {
    let transport = FakeTransport {
        state: Arc::new(Mutex::new(base_state(true))),
    };
    let error = deliver_with_options(
        &transport,
        &oversized_selection(),
        None,
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
        Duration::from_secs(2),
        RETRY_INTERVAL,
    )
    .unwrap_err();

    let cause: &dyn std::error::Error = error.as_ref();
    assert!(matches!(
        cause.downcast_ref::<EncodeError>(),
        Some(EncodeError::TooLarge { bytes }) if *bytes > MAX_MESSAGE_BYTES
    ));
    let state = transport.state.lock().unwrap();
    assert_eq!(state.connect_allow_foreground, [false]);
    assert_eq!(state.activate_attempts, 0);
    assert_eq!(state.spawned_launches, vec![]);
    drop(state);
}

fn deliver_without_backoff(
    transport: &FakeTransport,
    activation: &Activation,
) -> anyhow::Result<()> {
    deliver_with_options(
        transport,
        activation,
        None,
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
        Duration::from_secs(1),
        Duration::ZERO,
    )
}

#[test]
fn lost_receipt_retries_the_same_intent_in_the_same_session() {
    let transport = FakeTransport {
        state: Arc::new(Mutex::new(FakeState {
            lost_receipts: 1,
            ..base_state(true)
        })),
    };
    let activation = sample_activation();
    deliver_without_backoff(&transport, &activation).unwrap();

    let state = transport.state.lock().unwrap();
    assert_eq!(state.selection_feedback, [SelectionFeedback::Window; 2]);
    assert_eq!(
        state.accepted,
        [
            (state.instance, activation.clone()),
            (state.instance, activation)
        ]
    );
    assert_eq!(state.spawned_launches, vec![]);
    drop(state);
}

#[test]
fn lost_share_receipt_prevents_handoff_when_the_original_owner_stops_accepting() {
    for owner_behavior in [
        OwnerBehavior::CloseOnActivate(IntentId::new()),
        OwnerBehavior::ExitOnActivate(Reply::Closing),
        OwnerBehavior::ExitOnActivate(Reply::Starting),
    ] {
        let original = IntentId::new();
        let share = sample_activation();
        let transport = FakeTransport {
            state: Arc::new(Mutex::new(FakeState {
                instance: original,
                lost_receipts: 1,
                owner_behavior,
                make_running_after_spawn: true,
                ..base_state(true)
            })),
        };
        let result = deliver_without_backoff(&transport, &share);
        assert_eq!(
            result.unwrap_err().downcast_ref::<MissingReceipt>(),
            Some(&MissingReceipt::Share)
        );
        let state = transport.state.lock().unwrap();
        assert_eq!(state.accepted, [(original, share)]);
        assert_eq!(state.activate_attempts, 2);
        assert_eq!(state.spawned_launches, vec![]);
        drop(state);
    }
}

#[test]
fn lost_window_receipt_still_allows_reopening_after_closing() {
    let replacement = IntentId::new();
    let transport = FakeTransport {
        state: Arc::new(Mutex::new(FakeState {
            lost_receipts: 1,
            owner_behavior: OwnerBehavior::CloseOnActivate(replacement),
            ..base_state(true)
        })),
    };
    deliver_without_backoff(&transport, &Activation::ShowWindow).unwrap();
    let state = transport.state.lock().unwrap();
    assert_eq!(
        state.accepted.last(),
        Some(&(replacement, Activation::ShowWindow))
    );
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
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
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
fn explicit_config_travels_on_activate_and_rejection_is_terminal() {
    use crate::ConfigRequirement;
    let config = ConfigRequirement::File("/Users/alice/work.json".into());
    for (running, expected, accepted) in [
        (true, config.clone(), true),
        (false, config.clone(), true),
        (
            true,
            ConfigRequirement::File("/Users/alice/home.json".into()),
            false,
        ),
    ] {
        let state = Arc::new(Mutex::new(FakeState {
            owner_behavior: OwnerBehavior::RequireConfig(expected),
            make_running_after_spawn: true,
            ..base_state(running)
        }));
        let result = deliver_with_options(
            &FakeTransport {
                state: state.clone(),
            },
            &share_activation(EntrySource::CommandLine),
            None,
            OwnerLaunch::new(Path::new("windshare")),
            &config,
            Duration::from_secs(1),
            Duration::ZERO,
        );
        assert_eq!(result.is_ok(), accepted, "running={running}: {result:?}");
        let state = state.lock().unwrap();
        assert_eq!(state.connect_allow_foreground.len(), 2);
        assert_eq!(state.spawned_launches.len(), usize::from(!running));
        assert_eq!(state.activate_attempts, 1);
    }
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
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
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
            owner_behavior: OwnerBehavior::DropAndExitOwner,
            ..base_state(true)
        })),
    };
    let exit_error = deliver_with_options(
        &exit_transport,
        &share_activation(EntrySource::CommandLine),
        None,
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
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
            owner_behavior: OwnerBehavior::DropThenRestartOwner(IntentId::new()),
            ..base_state(true)
        })),
    };
    let restart_error = deliver_with_options(
        &restart_transport,
        &share_activation(EntrySource::FileManager),
        None,
        OwnerLaunch::new(Path::new("windshare")),
        &crate::ConfigRequirement::Unspecified,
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

#[test]
fn cold_start_forwards_owner_launch_executable_and_compact_flag() {
    for compact in [false, true] {
        let state = Arc::new(Mutex::new(FakeState {
            make_running_after_spawn: true,
            ..base_state(false)
        }));
        let transport = FakeTransport {
            state: state.clone(),
        };
        deliver_with_options(
            &transport,
            &sample_activation(),
            None,
            OwnerLaunch::new(Path::new("/opt/windshare")).with_compact(compact),
            &crate::ConfigRequirement::Unspecified,
            Duration::from_secs(5),
            Duration::from_millis(1),
        )
        .unwrap();
        assert_eq!(
            state.lock().unwrap().spawned_launches,
            vec![(PathBuf::from("/opt/windshare"), compact)]
        );
    }
}

#[test]
fn rejection_of_a_retry_cannot_disprove_earlier_acceptance() {
    let error = crate::SelectionError::RequestTooLarge;
    for reply in [
        Reply::Rejected {
            message: "owner changed".into(),
        },
        Reply::InvalidSelection { error },
    ] {
        for lost_receipts in [0, 1] {
            let transport = FakeTransport {
                state: Arc::new(Mutex::new(FakeState {
                    lost_receipts,
                    owner_behavior: OwnerBehavior::ExitOnActivate(reply.clone()),
                    ..base_state(true)
                })),
            };
            let mut session = DeliverySession::new(
                Instant::now() + Duration::from_secs(1),
                Duration::ZERO,
                SelectionFeedback::Sender,
            );
            let failure = transport
                .forward(&mut session, &sample_activation())
                .unwrap_err();
            match (&reply, lost_receipts, failure) {
                (_, 1, DeliveryError::Unconfirmed(MissingReceipt::Share))
                | (Reply::Rejected { .. }, 0, DeliveryError::Rejected(_)) => {}
                (Reply::InvalidSelection { .. }, 0, DeliveryError::InvalidSelection(reason)) => {
                    assert_eq!(reason, error);
                }
                other => panic!("unexpected delivery outcome: {other:?}"),
            }
            let state = transport.state.lock().unwrap();
            assert_eq!(
                state.selection_feedback,
                vec![SelectionFeedback::Sender; lost_receipts as usize + 1]
            );
            assert_eq!(state.accepted.len(), lost_receipts as usize);
            assert_eq!(state.spawned_launches, vec![]);
            drop(state);
        }
    }
}

#[test]
fn lost_receipt_timeout_preserves_the_recovery_action_at_launch() {
    for (activation, expected) in [
        (
            share_activation(EntrySource::CommandLine),
            MissingReceipt::Share,
        ),
        (
            share_activation(EntrySource::FileManager),
            MissingReceipt::Share,
        ),
        (
            share_activation(EntrySource::ShareTarget),
            MissingReceipt::Share,
        ),
        (Activation::ShowWindow, MissingReceipt::Window),
    ] {
        let transport = FakeTransport {
            state: Arc::new(Mutex::new(FakeState {
                lost_receipts: 1,
                ..base_state(true)
            })),
        };
        // Exhaust the budget at the first backoff without sleeping or stopping the owner.
        let budget = Duration::from_secs(1);
        let error = deliver_with_options(
            &transport,
            &activation,
            None,
            OwnerLaunch::new(Path::new("windshare")),
            &ConfigRequirement::Unspecified,
            budget,
            budget,
        )
        .unwrap_err();
        let presented: &dyn std::error::Error = error.as_ref();
        assert_eq!(presented.downcast_ref::<MissingReceipt>(), Some(&expected));
        let state = transport.state.lock().unwrap();
        assert!(state.owner_running);
        assert_eq!(state.accepted, [(state.instance, activation)]);
    }
}

#[test]
fn timeout_before_delivery_is_safe_to_retry() {
    let transport = FakeTransport {
        state: Arc::new(Mutex::new(base_state(true))),
    };
    let mut session =
        DeliverySession::new(Instant::now(), Duration::ZERO, SelectionFeedback::Sender);
    let result = transport.forward(&mut session, &sample_activation());
    assert!(matches!(result, Err(DeliveryError::NotSubmitted(_))));
    assert_eq!(transport.state.lock().unwrap().activate_attempts, 0);
}
