use std::{
    collections::{HashSet, VecDeque},
    sync::{Arc, Mutex},
};
use windshare_activation::{
    Activation, ActivationToken, ForegroundPresentation, IntentId, Phase, Reply, Request,
    ShareIntent,
    protocol::{PRESENTATION_CAPACITY, SelectionFeedback},
};
use windshare_host::{AdmissionError, Controller};

/// Window activations can fail before a share ever reaches the host.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SubmissionError {
    Starting,
    ApplicationClosing,
    TooManyRequests,
    Admission(AdmissionError),
}

impl SubmissionError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Starting => "application_starting",
            Self::ApplicationClosing => "application_closing",
            Self::TooManyRequests => "too_many_requests",
            Self::Admission(error) => error.reason(),
        }
    }
}

impl From<AdmissionError> for SubmissionError {
    fn from(error: AdmissionError) -> Self {
        Self::Admission(error)
    }
}

impl std::fmt::Display for SubmissionError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Starting => formatter.write_str("WindShare is starting"),
            Self::ApplicationClosing => AdmissionError::Closing.fmt(formatter),
            Self::TooManyRequests => {
                formatter.write_str("WindShare is handling too many requests. Try again shortly.")
            }
            Self::Admission(error) => error.fmt(formatter),
        }
    }
}

impl std::error::Error for SubmissionError {}

/// Keep activation errors typed until the window knows its language.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ActivationError {
    #[cfg_attr(
        not(any(target_os = "macos", test)),
        expect(dead_code, reason = "only macOS receives file URLs")
    )]
    SelectionUrl(windshare_activation::macos::SelectionUrlError),
    Submission(SubmissionError),
}

#[cfg(any(target_os = "macos", test))]
impl ActivationError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::SelectionUrl(error) => error.reason(),
            Self::Submission(error) => error.reason(),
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
    Initializing(Owner),
    Running(Owner),
    Closing,
}

impl<Owner> Lifetime<Owner> {
    const fn ipc_phase(&self) -> Phase {
        match self {
            Self::Starting | Self::Initializing(_) => Phase::Starting,
            Self::Running(_) => Phase::Running,
            Self::Closing => Phase::Closing,
        }
    }

    // Initial selections and OS callbacks have no IPC caller to retry them.
    // They can prepare shares and queue presentations while the window opens.
    const fn local_owner(&self) -> Result<&Owner, SubmissionError> {
        match self {
            Self::Starting => Err(SubmissionError::Starting),
            Self::Initializing(owner) | Self::Running(owner) => Ok(owner),
            Self::Closing => Err(SubmissionError::ApplicationClosing),
        }
    }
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

    pub fn attach_owner(&self, owner: Owner) {
        let mut state = self.state.lock().expect("activation state");
        assert!(matches!(state.lifetime, Lifetime::Starting));
        state.lifetime = Lifetime::Initializing(owner);
        drop(state);
        tracing::info!(event = "activation.owner_initializing", instance = %self.instance);
    }

    pub fn window_opened(&self) {
        let mut state = self.state.lock().expect("activation state");
        let Lifetime::Initializing(owner) = &state.lifetime else {
            // A quit during startup permanently seals admission.
            debug_assert!(matches!(state.lifetime, Lifetime::Closing));
            return;
        };
        state.lifetime = Lifetime::Running(owner.clone());
        drop(state);
        tracing::info!(event = "activation.owner_running", instance = %self.instance);
    }

    pub fn receive(&self, request: Request) -> Reply {
        match request {
            Request::Probe => Reply::Status {
                instance: self.instance,
                phase: self
                    .state
                    .lock()
                    .expect("activation state")
                    .lifetime
                    .ipc_phase(),
            },
            Request::Activate {
                instance,
                activation,
                config,
                foreground,
                selection_feedback,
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
                // Resolving directory aliases can block. Never hold the application
                // lock across filesystem work, and let a closing owner hand off normally.
                let verification = config.verify();
                let mut state = self.state.lock().expect("activation state");
                // Starting promises the caller still owns the request. Check under
                // the admission lock before changing focus or submitting a share.
                match state.lifetime.ipc_phase() {
                    Phase::Starting => return Reply::Starting,
                    Phase::Closing => return Reply::Closing,
                    Phase::Running => {}
                }
                if let Err(conflict) = verification {
                    drop(state);
                    tracing::warn!(
                        event = "activation.config_rejected",
                        %instance,
                        source = ?activation.source(),
                        reason = ?conflict,
                    );
                    return Reply::Rejected {
                        message: conflict.to_string(),
                    };
                }
                let admission = self.accept_external_locked(
                    &mut state,
                    activation,
                    foreground,
                    selection_feedback,
                );
                drop(state);
                match admission {
                    Ok(()) => Reply::Accepted { instance },
                    Err(SubmissionError::Starting) => Reply::Starting,
                    Err(
                        SubmissionError::ApplicationClosing
                        | SubmissionError::Admission(AdmissionError::Closing),
                    ) => Reply::Closing,
                    Err(SubmissionError::Admission(AdmissionError::InvalidSelection(error))) => {
                        Reply::InvalidSelection { error }
                    }
                    // With HostClosed the window can still advertise Running. Retrying
                    // would keep probing the same instance until the delivery timeout.
                    Err(error) => Reply::Rejected {
                        message: error.to_string(),
                    },
                }
            }
        }
    }

    pub fn submit_share(&self, intent: ShareIntent) -> Result<(), SubmissionError> {
        let mut state = self.state.lock().expect("activation state");
        self.admit_share_locked(&mut state, intent, None)
    }

    pub fn submit_initial_share(&self, intent: ShareIntent) -> Result<(), SubmissionError> {
        let mut state = self.state.lock().expect("activation state");
        self.accept_external_locked(
            &mut state,
            Activation::ShareSelection(intent),
            ForegroundPresentation::AlreadyHandled,
            SelectionFeedback::Window,
        )
    }

    #[cfg(any(target_os = "macos", test))]
    pub fn reopen(&self) -> Result<(), SubmissionError> {
        let mut state = self.state.lock().expect("activation state");
        self.accept_external_locked(
            &mut state,
            Activation::ShowWindow,
            ForegroundPresentation::Focus,
            SelectionFeedback::Window,
        )
    }

    /// Dock and Services share one presentation policy. Services also needs the
    /// original error to report the rejection synchronously to `AppKit`.
    #[cfg(any(target_os = "macos", test))]
    pub fn submit_os_selection(
        &self,
        selection: windshare_activation::macos::ParsedSelection,
    ) -> Result<IntentId, ActivationError> {
        let intent = selection
            .map(|roots| ShareIntent::new(windshare_activation::EntrySource::FileManager, roots));
        let mut state = self.state.lock().expect("activation state");
        let result = intent
            .map_err(ActivationError::SelectionUrl)
            .and_then(|intent| {
                let id = intent.id;
                self.admit_share_locked(&mut state, intent, Some(&ForegroundPresentation::Focus))
                    .map_err(ActivationError::Submission)?;
                Ok(id)
            });
        if let Err(error) = result
            && state.lifetime.local_owner().is_ok()
        {
            self.queue_error_locked(&mut state, error, ForegroundPresentation::Focus);
        }
        drop(state);
        result
    }

    fn queue_error_locked(
        &self,
        state: &mut State<Owner>,
        error: ActivationError,
        foreground: ForegroundPresentation,
    ) {
        // A later valid share must be able to clear this error in admission order.
        state.pending_error = Some(error);
        let _ = merge_foreground(
            &mut state.foreground,
            ForegroundRequest::from_presentation(foreground),
        );
        let _ = self.wake.try_send(());
    }

    fn accept_external_locked(
        &self,
        state: &mut State<Owner>,
        activation: Activation,
        foreground: ForegroundPresentation,
        selection_feedback: SelectionFeedback,
    ) -> Result<(), SubmissionError> {
        match activation {
            Activation::ShowWindow => {
                state.lifetime.local_owner()?;
                tracing::info!(
                    event = "activation.accepting_window",
                    instance = %self.instance,
                    foreground = foreground.mode_label()
                );
                if merge_foreground(
                    &mut state.foreground,
                    ForegroundRequest::from_presentation(foreground),
                ) {
                    let _ = self.wake.try_send(());
                }
                Ok(())
            }
            Activation::ShareSelection(intent) => {
                let id = intent.id;
                let result = self.admit_share_locked(state, intent, Some(&foreground));
                let Err(error @ SubmissionError::Admission(AdmissionError::InvalidSelection(_))) =
                    result
                else {
                    return result;
                };
                tracing::info!(
                    event = "activation.selection_rejected",
                    instance = %self.instance,
                    intent_id = %id,
                    reason = error.reason(),
                    feedback = ?selection_feedback
                );
                match selection_feedback {
                    // Normal launches must stay open and present the error exactly once.
                    SelectionFeedback::Window => {
                        self.queue_error_locked(
                            state,
                            ActivationError::Submission(error),
                            foreground,
                        );
                        Ok(())
                    }
                    // The next independent request can clear a window error before it is drawn.
                    SelectionFeedback::Sender => Err(error),
                }
            }
        }
    }

    fn admit_share_locked(
        &self,
        state: &mut State<Owner>,
        intent: ShareIntent,
        foreground: Option<&ForegroundPresentation>,
    ) -> Result<(), SubmissionError> {
        let controller = state.lifetime.local_owner()?;
        let id = intent.id;
        let duplicate = state.presented.contains(&id);
        if !duplicate && state.pending_shares.len() >= PRESENTATION_CAPACITY {
            return Err(SubmissionError::TooManyRequests);
        }
        tracing::info!(
            event = "activation.accepting",
            instance = %self.instance,
            intent_id = %id,
            source = ?intent.source,
            count = intent.roots.len(),
            duplicate,
            foreground = foreground.map_or("in_process", ForegroundPresentation::mode_label)
        );
        // The owner verifies the selection even for a retry, so reusing an ID
        // cannot conceal different content. Only new ownership invalidates UI callbacks.
        controller.create(intent)?;
        if state.presented.insert(id) {
            state.generation += 1;
        }
        // Silent retries of an already-presented intent must not re-pop the window
        // unless the caller supplied a fresh compositor token that needs consuming.
        let incoming_foreground = foreground
            .cloned()
            .and_then(ForegroundRequest::from_presentation);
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
        Ok(())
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

    #[cfg(target_os = "macos")]
    pub fn is_closing(&self) -> bool {
        matches!(
            self.state.lock().expect("activation state").lifetime,
            Lifetime::Closing
        )
    }

    pub fn begin_shutdown(&self) {
        self.close_locked(&mut self.state.lock().expect("activation state"));
    }

    fn close_locked(&self, state: &mut State<Owner>) {
        if matches!(state.lifetime, Lifetime::Closing) {
            return;
        }
        if let Ok(controller) = state.lifetime.local_owner() {
            controller.begin_shutdown();
        }
        state.lifetime = Lifetime::Closing;
        tracing::info!(event = "activation.owner_closing", instance = %self.instance);
    }
}

#[cfg(test)]
#[path = "application_tests.rs"]
mod tests;
