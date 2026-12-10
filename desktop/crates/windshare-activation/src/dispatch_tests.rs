use super::*;
use crate::{
    Activation, ActivationToken, EntrySource, IntentId, Phase, Reply, Request, ShareIntent,
    transport::{AcceptOutcome, Channel, ExitOutcome, OwnerProcess, Transport},
};
use serde::{Serialize, de::DeserializeOwned};
use std::{
    collections::VecDeque,
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

struct FakeChannel {
    incoming: Mutex<VecDeque<Vec<u8>>>,
    on_request: Arc<dyn Fn(Request) -> Reply + Send + Sync>,
}

impl Channel for FakeChannel {
    fn send<T: Serialize>(&self, value: &T, _deadline: Instant) -> anyhow::Result<()> {
        let bytes = crate::protocol::encode(value).map_err(anyhow::Error::msg)?;
        if let Ok(request) = crate::protocol::decode::<Request>(&bytes) {
            let reply = (self.on_request)(request);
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

struct FakeState {
    owner_running: bool,
    instance: IntentId,
    spawned_tokens: Vec<Option<ActivationToken>>,
    activate_tokens: Vec<Option<ActivationToken>>,
    spawn_outcomes: VecDeque<VecDeque<Option<ExitOutcome>>>,
    make_running_after_spawn: bool,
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

    fn retry_target(&self) -> &'static str {
        "your file manager"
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

    fn connect_owner(&self, _allow_foreground: bool) -> anyhow::Result<Self::Conn> {
        let state_arc = self.state.clone();
        let running = state_arc.lock().unwrap().owner_running;
        anyhow::ensure!(running, "owner offline");
        Ok(FakeChannel {
            incoming: Mutex::new(VecDeque::new()),
            on_request: Arc::new(move |request| match request {
                Request::Probe => {
                    let instance = state_arc.lock().unwrap().instance;
                    Reply::Status {
                        instance,
                        phase: Phase::Running,
                    }
                }
                Request::Activate {
                    instance,
                    activation_token,
                    ..
                } => {
                    state_arc
                        .lock()
                        .unwrap()
                        .activate_tokens
                        .push(activation_token);
                    Reply::Accepted { instance }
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
}

fn sample_activation() -> Activation {
    Activation::ShareSelection(ShareIntent::new(
        EntrySource::FileManager,
        vec![PathBuf::from("/tmp/example.txt")],
    ))
}

#[test]
fn failed_cold_start_bails_immediately_instead_of_respawning_until_timeout() {
    let state = Arc::new(Mutex::new(FakeState {
        owner_running: false,
        instance: IntentId::new(),
        spawned_tokens: Vec::new(),
        activate_tokens: Vec::new(),
        spawn_outcomes: VecDeque::from([VecDeque::from([Some(ExitOutcome::Failed(Some(1)))])]),
        make_running_after_spawn: false,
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
        owner_running: false,
        instance: IntentId::new(),
        spawned_tokens: Vec::new(),
        activate_tokens: Vec::new(),
        spawn_outcomes: VecDeque::from([
            VecDeque::from([Some(ExitOutcome::Success)]),
            VecDeque::from([Some(ExitOutcome::Success)]),
        ]),
        make_running_after_spawn: false,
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
fn cold_start_hands_token_to_spawned_owner_once_without_replaying_on_activate() {
    let state = Arc::new(Mutex::new(FakeState {
        owner_running: false,
        instance: IntentId::new(),
        spawned_tokens: Vec::new(),
        activate_tokens: Vec::new(),
        spawn_outcomes: VecDeque::new(),
        make_running_after_spawn: true,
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
    assert_eq!(locked.activate_tokens, vec![None]);
}

#[test]
fn warm_handoff_skips_retry_backoff_and_forwards_token_on_activate() {
    let state = Arc::new(Mutex::new(FakeState {
        owner_running: true,
        instance: IntentId::new(),
        spawned_tokens: Vec::new(),
        activate_tokens: Vec::new(),
        spawn_outcomes: VecDeque::new(),
        make_running_after_spawn: false,
    }));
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
    assert_eq!(locked.activate_tokens, vec![Some(token)]);
}
