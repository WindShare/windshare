use std::{
    collections::{HashSet, VecDeque},
    sync::{Arc, Mutex},
};
use windshare_activation::{
    Activation, ActivationToken, ForegroundPresentation, IntentId, Phase, Reply, Request,
    ShareIntent, protocol::PRESENTATION_CAPACITY,
};
use windshare_host::{AdmissionError, Controller};

const TOO_MANY_REQUESTS_MESSAGE: &str =
    "WindShare is handling too many requests. Try again shortly.";

/// Structured admission rejection for in-process share and OS activation submissions.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SubmissionError {
    Starting,
    Closing,
    TooManyRequests,
    HostClosed,
    IntentConflict,
    ShareLimitReached,
}

impl SubmissionError {
    #[cfg_attr(
        not(any(target_os = "macos", test)),
        expect(
            dead_code,
            reason = "logged only by macOS in-process activation handlers today"
        )
    )]
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Starting => "application_starting",
            Self::Closing => "application_closing",
            Self::TooManyRequests => "too_many_requests",
            Self::HostClosed => "host_closed",
            Self::IntentConflict => "intent_conflict",
            Self::ShareLimitReached => "share_limit_reached",
        }
    }
}

impl std::fmt::Display for SubmissionError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Starting => formatter.write_str("WindShare is starting"),
            Self::Closing => AdmissionError::Closing.fmt(formatter),
            Self::TooManyRequests => formatter.write_str(TOO_MANY_REQUESTS_MESSAGE),
            Self::HostClosed => AdmissionError::HostClosed.fmt(formatter),
            Self::IntentConflict => AdmissionError::IntentConflict.fmt(formatter),
            Self::ShareLimitReached => AdmissionError::ShareLimitReached.fmt(formatter),
        }
    }
}

impl std::error::Error for SubmissionError {}

/// Structured error queued from an in-process OS activation (such as macOS `openURLs`)
/// so the desktop UI renders it using the active language preference.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[cfg_attr(
    not(any(target_os = "macos", test)),
    expect(
        dead_code,
        reason = "constructed only by macOS in-process activation handlers today; kept cross-platform so State, PendingPresentations, and ErrorMessage share one layout"
    )
)]
pub enum ActivationError {
    SelectionUrl(windshare_activation::macos::SelectionUrlError),
    Submission(SubmissionError),
}

enum AdmitOutcome {
    Accepted,
    Starting,
    Closing,
    TooManyRequests,
    Rejected(AdmissionError),
}

impl AdmitOutcome {
    fn into_reply(self, instance: IntentId) -> Reply {
        match self {
            Self::Accepted => Reply::Accepted { instance },
            Self::Starting => Reply::Starting,
            Self::Closing | Self::Rejected(AdmissionError::Closing) => Reply::Closing,
            Self::TooManyRequests => Reply::Rejected {
                message: TOO_MANY_REQUESTS_MESSAGE.into(),
            },
            // HostClosed must reject immediately rather than returning Reply::Closing:
            // the window stays open with Lifetime::Running, so Reply::Closing would
            // trap external IPC delivery in a 30-second Probe/Activate retry loop.
            Self::Rejected(error) => Reply::Rejected {
                message: error.to_string(),
            },
        }
    }

    const fn into_submission_result(self) -> Result<(), SubmissionError> {
        match self {
            Self::Accepted => Ok(()),
            Self::Starting => Err(SubmissionError::Starting),
            Self::Closing | Self::Rejected(AdmissionError::Closing) => {
                Err(SubmissionError::Closing)
            }
            Self::TooManyRequests => Err(SubmissionError::TooManyRequests),
            Self::Rejected(AdmissionError::HostClosed) => Err(SubmissionError::HostClosed),
            Self::Rejected(AdmissionError::IntentConflict) => Err(SubmissionError::IntentConflict),
            Self::Rejected(AdmissionError::ShareLimitReached) => {
                Err(SubmissionError::ShareLimitReached)
            }
        }
    }
}

pub trait ShareOwner: Clone {
    fn create(&self, intent: ShareIntent) -> Result<String, AdmissionError>;
    fn begin_shutdown(&self);
}
impl ShareOwner for Controller {
    fn create(&self, intent: ShareIntent) -> Result<String, AdmissionError> {
        self.create(intent)
    }
    fn begin_shutdown(&self) {
        self.begin_shutdown();
    }
}

#[derive(Clone)]
pub struct Application<Owner = Controller> {
    instance: IntentId,
    state: Arc<Mutex<State<Owner>>>,
    wake: async_channel::Sender<()>,
    updates: async_channel::Receiver<()>,
}

enum Lifetime<Owner> {
    Starting,
    Running(Owner),
    Closing,
}
struct State<Owner> {
    lifetime: Lifetime<Owner>,
    pending_shares: VecDeque<String>,
    pending_error: Option<ActivationError>,
    foreground: Option<ForegroundRequest>,
    presented: HashSet<IntentId>,
    generation: u64,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ForegroundRequest {
    Focus,
    WithToken(ActivationToken),
}

impl ForegroundRequest {
    fn from_presentation(presentation: ForegroundPresentation) -> Option<Self> {
        match presentation {
            ForegroundPresentation::AlreadyHandled => None,
            ForegroundPresentation::Focus => Some(Self::Focus),
            ForegroundPresentation::WithToken(token) => Some(Self::WithToken(token)),
        }
    }

    pub fn into_token(self) -> Option<ActivationToken> {
        match self {
            Self::Focus => None,
            Self::WithToken(token) => Some(token),
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct PendingPresentations {
    pub shares: Vec<String>,
    pub error: Option<ActivationError>,
    pub foreground: Option<ForegroundRequest>,
}

fn merge_foreground(
    current: &mut Option<ForegroundRequest>,
    incoming: Option<ForegroundRequest>,
) -> bool {
    match (current.as_ref(), incoming) {
        (_, None) | (Some(_), Some(ForegroundRequest::Focus)) => false,
        (None, Some(request)) | (Some(_), Some(request @ ForegroundRequest::WithToken(_))) => {
            *current = Some(request);
            true
        }
    }
}

impl<Owner: ShareOwner> Application<Owner> {
    pub fn new() -> Self {
        let (wake, updates) = async_channel::bounded(1);
        Self {
            instance: IntentId::new(),
            state: Arc::new(Mutex::new(State {
                lifetime: Lifetime::Starting,
                pending_shares: VecDeque::new(),
                pending_error: None,
                foreground: None,
                presented: HashSet::new(),
                generation: 0,
            })),
            wake,
            updates,
        }
    }

    pub fn start(&self, controller: Owner) {
        let mut state = self.state.lock().expect("activation state");
        assert!(matches!(state.lifetime, Lifetime::Starting));
        state.lifetime = Lifetime::Running(controller);
        drop(state);
        tracing::info!(event = "activation.owner_running", instance = %self.instance);
    }

    pub fn receive(&self, request: Request) -> Reply {
        let mut state = self.state.lock().expect("activation state");
        match request {
            Request::Probe => Reply::Status {
                instance: self.instance,
                phase: match state.lifetime {
                    Lifetime::Starting => Phase::Starting,
                    Lifetime::Running(_) => Phase::Running,
                    Lifetime::Closing => Phase::Closing,
                },
            },
            Request::Activate {
                instance,
                activation,
                foreground,
            } => {
                if instance != self.instance {
                    let message = match activation {
                        Activation::ShowWindow => {
                            "The application session changed. Try opening WindShare again."
                        }
                        Activation::ShareSelection(_) => {
                            "The application session changed. Retry the share."
                        }
                    };
                    return Reply::Rejected {
                        message: message.into(),
                    };
                }
                self.accept_external_locked(&mut state, activation, foreground)
                    .into_reply(self.instance)
            }
        }
    }

    pub fn submit_share(&self, intent: ShareIntent) -> Result<(), SubmissionError> {
        let mut state = self.state.lock().expect("activation state");
        self.admit_share_locked(&mut state, intent, None, "in_process")
            .into_submission_result()
    }

    /// Admits an OS-delivered in-process activation (such as macOS `openURLs`,
    /// Services, or Dock reopen) and requests foreground presentation.
    #[cfg_attr(
        not(any(target_os = "macos", test)),
        expect(
            dead_code,
            reason = "called only by macOS in-process OS callbacks today"
        )
    )]
    pub fn submit_os_activation(&self, activation: Activation) -> Result<(), SubmissionError> {
        let mut state = self.state.lock().expect("activation state");
        self.accept_external_locked(&mut state, activation, ForegroundPresentation::Focus)
            .into_submission_result()
    }

    /// Queues an actionable error from an OS-delivered in-process activation so the
    /// shell feedback layer surfaces it without forcing a page switch.
    #[cfg_attr(
        not(any(target_os = "macos", test)),
        expect(
            dead_code,
            reason = "called only by macOS in-process OS callbacks today"
        )
    )]
    pub fn record_os_activation_error(&self, error: ActivationError) {
        let mut state = self.state.lock().expect("activation state");
        if !matches!(state.lifetime, Lifetime::Running(_)) {
            return;
        }
        state.pending_error = Some(error);
        let _ = merge_foreground(&mut state.foreground, Some(ForegroundRequest::Focus));
        drop(state);
        let _ = self.wake.try_send(());
    }

    fn accept_external_locked(
        &self,
        state: &mut State<Owner>,
        activation: Activation,
        foreground: ForegroundPresentation,
    ) -> AdmitOutcome {
        let foreground_mode = foreground.mode_label();
        let incoming_foreground = ForegroundRequest::from_presentation(foreground);
        match activation {
            Activation::ShowWindow => {
                match &state.lifetime {
                    Lifetime::Starting => return AdmitOutcome::Starting,
                    Lifetime::Closing => return AdmitOutcome::Closing,
                    Lifetime::Running(_) => {}
                }
                tracing::info!(
                    event = "activation.accepting_window",
                    instance = %self.instance,
                    foreground = foreground_mode
                );
                if merge_foreground(&mut state.foreground, incoming_foreground) {
                    let _ = self.wake.try_send(());
                }
                AdmitOutcome::Accepted
            }
            Activation::ShareSelection(intent) => {
                self.admit_share_locked(state, intent, incoming_foreground, foreground_mode)
            }
        }
    }

    fn admit_share_locked(
        &self,
        state: &mut State<Owner>,
        intent: ShareIntent,
        incoming_foreground: Option<ForegroundRequest>,
        foreground_mode: &'static str,
    ) -> AdmitOutcome {
        let controller = match &state.lifetime {
            Lifetime::Starting => return AdmitOutcome::Starting,
            Lifetime::Closing => return AdmitOutcome::Closing,
            Lifetime::Running(controller) => controller,
        };
        let id = intent.id;
        let duplicate = state.presented.contains(&id);
        if !duplicate && state.pending_shares.len() >= PRESENTATION_CAPACITY {
            return AdmitOutcome::TooManyRequests;
        }
        tracing::info!(
            event = "activation.accepting",
            instance = %self.instance,
            intent_id = %id,
            source = ?intent.source,
            count = intent.roots.len(),
            duplicate,
            foreground = foreground_mode
        );
        // The owner verifies the selection even for a retry, so reusing an ID
        // cannot conceal different content. Only new ownership invalidates UI callbacks.
        if let Err(message) = controller.create(intent) {
            return AdmitOutcome::Rejected(message);
        }
        if state.presented.insert(id) {
            state.generation += 1;
        }
        // Silent retries of an already-presented intent must not re-pop the window
        // unless the caller supplied a fresh compositor token that needs consuming.
        let foreground_for_merge = if duplicate {
            incoming_foreground.filter(|request| matches!(request, ForegroundRequest::WithToken(_)))
        } else {
            incoming_foreground
        };
        let foreground_updated = merge_foreground(&mut state.foreground, foreground_for_merge);
        if !duplicate {
            state.pending_error = None;
            state.pending_shares.push_back(id.to_string());
        }
        if !duplicate || foreground_updated {
            let _ = self.wake.try_send(());
        }
        AdmitOutcome::Accepted
    }

    pub fn drain_pending(&self) -> PendingPresentations {
        let mut state = self.state.lock().expect("activation state");
        PendingPresentations {
            shares: state.pending_shares.drain(..).collect(),
            error: state.pending_error.take(),
            foreground: state.foreground.take(),
        }
    }

    pub async fn changed(&self) {
        let _ = self.updates.recv().await;
    }

    pub fn generation(&self) -> u64 {
        self.state.lock().expect("activation state").generation
    }

    pub fn commit_shutdown(&self, generation: u64) -> bool {
        let mut state = self.state.lock().expect("activation state");
        if state.generation != generation {
            return false;
        }
        self.close_locked(&mut state);
        drop(state);
        true
    }

    pub fn begin_shutdown(&self) {
        self.close_locked(&mut self.state.lock().expect("activation state"));
    }

    fn close_locked(&self, state: &mut State<Owner>) {
        if let Lifetime::Running(controller) = &state.lifetime {
            controller.begin_shutdown();
        }
        state.lifetime = Lifetime::Closing;
        tracing::info!(event = "activation.owner_closing", instance = %self.instance);
    }
}

#[cfg(test)]
#[path = "application_tests.rs"]
mod tests;
