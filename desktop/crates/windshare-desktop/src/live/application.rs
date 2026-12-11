use std::{
    collections::{HashSet, VecDeque},
    sync::{Arc, Mutex},
};
use windshare_activation::{
    Activation, ActivationToken, ForegroundPresentation, IntentId, Phase, Reply, Request,
    ShareIntent, protocol::PRESENTATION_CAPACITY,
};
use windshare_host::Controller;

pub trait ShareOwner: Clone {
    fn create(&self, intent: ShareIntent) -> Result<String, String>;
    fn begin_shutdown(&self);
}
impl ShareOwner for Controller {
    fn create(&self, intent: ShareIntent) -> Result<String, String> {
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
    pending_error: Option<String>,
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
    pub error: Option<String>,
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
            }
        }
    }

    pub fn submit_share(&self, intent: ShareIntent) -> Result<(), String> {
        let mut state = self.state.lock().expect("activation state");
        match self.admit_share_locked(&mut state, intent, None, "in_process") {
            Reply::Accepted { .. } => Ok(()),
            Reply::Rejected { message } => Err(message),
            Reply::Starting => Err("WindShare is starting".into()),
            _ => Err("WindShare is closing".into()),
        }
    }

    /// Admits an OS-delivered in-process activation (such as macOS `openURLs`,
    /// Services, or Dock reopen) and requests foreground presentation.
    #[cfg(any(target_os = "macos", test))]
    pub fn submit_os_activation(&self, activation: Activation) -> Result<(), String> {
        let mut state = self.state.lock().expect("activation state");
        let language =
            crate::localization::Language::from_system_locale(sys_locale::get_locale().as_deref());
        match self.accept_external_locked(&mut state, activation, ForegroundPresentation::Focus) {
            Reply::Accepted { .. } => Ok(()),
            Reply::Rejected { message } => Err(message),
            Reply::Starting => Err(os_activation_unavailable_message(true, language).into()),
            _ => Err(os_activation_unavailable_message(false, language).into()),
        }
    }

    /// Queues an actionable error from an OS-delivered in-process activation so the
    /// workspace notice banner surfaces it without forcing a page switch.
    #[cfg(any(target_os = "macos", test))]
    pub fn record_os_activation_error(&self, message: String) {
        let mut state = self.state.lock().expect("activation state");
        if !matches!(state.lifetime, Lifetime::Running(_)) {
            return;
        }
        state.pending_error = Some(message);
        let _ = merge_foreground(&mut state.foreground, Some(ForegroundRequest::Focus));
        drop(state);
        let _ = self.wake.try_send(());
    }

    fn accept_external_locked(
        &self,
        state: &mut State<Owner>,
        activation: Activation,
        foreground: ForegroundPresentation,
    ) -> Reply {
        let foreground_mode = foreground.mode_label();
        let incoming_foreground = ForegroundRequest::from_presentation(foreground);
        match activation {
            Activation::ShowWindow => {
                match &state.lifetime {
                    Lifetime::Starting => return Reply::Starting,
                    Lifetime::Closing => return Reply::Closing,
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
                Reply::Accepted {
                    instance: self.instance,
                }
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
    ) -> Reply {
        let controller = match &state.lifetime {
            Lifetime::Starting => return Reply::Starting,
            Lifetime::Closing => return Reply::Closing,
            Lifetime::Running(controller) => controller,
        };
        let id = intent.id;
        let duplicate = state.presented.contains(&id);
        if !duplicate && state.pending_shares.len() >= PRESENTATION_CAPACITY {
            return Reply::Rejected {
                message: "WindShare is handling too many requests. Try again shortly.".into(),
            };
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
            return Reply::Rejected { message };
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
        Reply::Accepted {
            instance: self.instance,
        }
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

#[cfg(any(target_os = "macos", test))]
const fn os_activation_unavailable_message(
    starting: bool,
    language: crate::localization::Language,
) -> &'static str {
    match (language, starting) {
        (crate::localization::Language::English, true) => "WindShare is starting",
        (crate::localization::Language::English, false) => "WindShare is closing",
        (crate::localization::Language::SimplifiedChinese, true) => "WindShare 正在启动",
        (crate::localization::Language::SimplifiedChinese, false) => "WindShare 正在关闭",
    }
}

#[cfg(test)]
#[path = "application_tests.rs"]
mod tests;
