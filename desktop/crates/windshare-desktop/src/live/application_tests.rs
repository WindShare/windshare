use super::*;
use std::{collections::HashMap, path::PathBuf, sync::Barrier};
use windshare_activation::{EntrySource, macos::SelectionUrlError};
use windshare_host::SelectionError;

#[derive(Clone, Default)]
struct Owner(Arc<Mutex<Owned>>);
#[derive(Default)]
struct Owned {
    selections: HashMap<IntentId, Vec<PathBuf>>,
    closing: bool,
    forced_error: Option<AdmissionError>,
}
impl ShareOwner for Owner {
    fn create(&self, intent: ShareIntent) -> Result<String, AdmissionError> {
        let mut owned = self.0.lock().unwrap();
        assert!(!owned.closing, "admission must serialize with shutdown");
        if let Some(error) = owned.forced_error {
            return Err(error);
        }
        if let Some(paths) = owned.selections.get(&intent.id) {
            if paths != &intent.roots {
                return Err(AdmissionError::IntentConflict);
            }
        } else {
            owned.selections.insert(intent.id, intent.roots);
        }
        drop(owned);
        Ok(intent.id.to_string())
    }
    fn begin_shutdown(&self) {
        self.0.lock().unwrap().closing = true;
    }
}

fn running_application() -> (Application<Owner>, Owner) {
    let app = Application::new();
    let owner = Owner::default();
    app.attach_owner(owner.clone());
    app.window_opened();
    (app, owner)
}

fn selected_paths() -> Vec<PathBuf> {
    vec![std::env::temp_dir().join("fixture")]
}

fn intent() -> ShareIntent {
    ShareIntent::new(EntrySource::FileManager, selected_paths())
}

fn request(app: &Application<Owner>, intent: ShareIntent) -> Request {
    request_with_foreground(app, intent, ForegroundPresentation::Focus)
}

fn request_with_foreground(
    app: &Application<Owner>,
    intent: ShareIntent,
    foreground: ForegroundPresentation,
) -> Request {
    Request::Activate {
        selection_feedback: SelectionFeedback::Window,
        config: windshare_activation::ConfigRequirement::Unspecified,
        instance: app.instance,
        activation: Activation::ShareSelection(intent),
        foreground,
    }
}

#[test]
fn config_conflicts_leave_existing_shares_and_foreground_untouched() {
    let (app, owner) = running_application();
    let existing = intent();
    app.submit_share(existing.clone()).unwrap();
    app.drain_pending();
    let generation = app.generation();
    let conflicting = |activation| Request::Activate {
        selection_feedback: SelectionFeedback::Window,
        instance: app.instance,
        activation,
        config: windshare_activation::ConfigRequirement::File(
            std::env::temp_dir()
                .join(IntentId::new().to_string())
                .to_string_lossy()
                .into_owned(),
        ),
        foreground: ForegroundPresentation::Focus,
    };
    for activation in [Activation::ShowWindow, Activation::ShareSelection(intent())] {
        assert!(matches!(
            app.receive(conflicting(activation)),
            Reply::Rejected { .. }
        ));
    }
    assert_eq!(app.generation(), generation);
    assert_eq!(app.drain_pending(), PendingPresentations::default());
    let state = owner.0.lock().unwrap();
    assert!(!state.closing);
    assert_eq!(state.selections.len(), 1);
    assert!(state.selections.contains_key(&existing.id));
    drop(state);
    assert!(matches!(
        app.receive(request(&app, intent())),
        Reply::Accepted { .. }
    ));
    app.begin_shutdown();
    assert!(matches!(
        app.receive(conflicting(Activation::ShowWindow)),
        Reply::Closing
    ));
}

#[test]
fn ipc_waits_for_the_window_without_taking_ownership_or_focus() {
    let app = Application::new();
    let owner = Owner::default();
    let intent = intent();
    assert!(matches!(
        app.receive(request(&app, intent.clone())),
        Reply::Starting
    ));
    app.attach_owner(owner.clone());
    assert!(matches!(
        app.receive(Request::Probe),
        Reply::Status {
            phase: Phase::Starting,
            ..
        }
    ));
    let show = || {
        app.receive(Request::Activate {
            selection_feedback: SelectionFeedback::Window,
            instance: app.instance,
            activation: Activation::ShowWindow,
            foreground: ForegroundPresentation::Focus,
            config: windshare_activation::ConfigRequirement::Unspecified,
        })
    };
    assert!(matches!(show(), Reply::Starting));
    assert!(matches!(
        app.receive(request(&app, intent.clone())),
        Reply::Starting
    ));
    assert_eq!(app.generation(), 0);
    assert!(owner.0.lock().unwrap().selections.is_empty());
    assert_eq!(app.drain_pending(), PendingPresentations::default());

    app.window_opened();
    assert!(matches!(
        app.receive(Request::Probe),
        Reply::Status {
            phase: Phase::Running,
            ..
        }
    ));
    assert!(matches!(show(), Reply::Accepted { .. }));
    assert!(matches!(
        app.receive(request(&app, intent.clone())),
        Reply::Accepted { .. }
    ));
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: vec![intent.id.to_string()],
            error: None,
            foreground: Some(ForegroundRequest::Focus),
        }
    );
    assert_eq!(owner.0.lock().unwrap().selections.len(), 1);
}

#[test]
fn startup_shutdown_seals_the_attached_owner_even_if_the_window_later_opens() {
    let app = Application::new();
    let owner = Owner::default();
    app.attach_owner(owner.clone());
    app.begin_shutdown();
    app.window_opened();
    assert!(owner.0.lock().unwrap().closing);
    assert!(matches!(
        app.receive(Request::Probe),
        Reply::Status {
            phase: Phase::Closing,
            ..
        }
    ));
    assert!(matches!(
        app.receive(request(&app, intent())),
        Reply::Closing
    ));
    assert_eq!(
        app.submit_share(intent()),
        Err(SubmissionError::ApplicationClosing)
    );
}

#[test]
fn retries_reuse_owned_selection_without_replaying_presentation() {
    let (app, owner) = running_application();
    let intent = intent();
    assert!(matches!(
        app.receive(request(&app, intent.clone())),
        Reply::Accepted { .. }
    ));
    app.drain_pending();
    let generation = app.generation();
    // A tokenless retry of an already-presented intent must neither re-queue the
    // share nor leave a stale foreground request behind.
    assert!(matches!(
        app.receive(request(&app, intent.clone())),
        Reply::Accepted { .. }
    ));
    assert_eq!(app.drain_pending(), PendingPresentations::default());
    assert_eq!(app.generation(), generation);
    // A retry carrying a fresh compositor activation token still surfaces the
    // token so Wayland launch feedback finishes cleanly.
    let retry_token = ActivationToken::parse("tok-retry").unwrap();
    assert!(matches!(
        app.receive(request_with_foreground(
            &app,
            intent.clone(),
            ForegroundPresentation::WithToken(retry_token.clone()),
        )),
        Reply::Accepted { .. }
    ));
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: Vec::new(),
            error: None,
            foreground: Some(ForegroundRequest::WithToken(retry_token)),
        }
    );
    let mut conflicting = intent;
    conflicting.roots.push(PathBuf::from("different"));
    assert!(matches!(
        app.receive(request(&app, conflicting)),
        Reply::Rejected { .. }
    ));
    assert_eq!(app.generation(), generation);
    assert_eq!(owner.0.lock().unwrap().selections.len(), 1);
}

#[test]
fn bounded_presentation_queue_rejects_before_ownership_but_accepts_retries_and_show_window() {
    let (app, owner) = running_application();
    let first = intent();
    app.submit_share(first.clone()).unwrap();
    for _ in 1..PRESENTATION_CAPACITY {
        app.submit_share(intent()).unwrap();
    }
    assert_eq!(
        app.submit_share(intent()),
        Err(SubmissionError::TooManyRequests)
    );
    assert!(matches!(
        app.receive(request(&app, intent())),
        Reply::Rejected { message } if message == SubmissionError::TooManyRequests.to_string()
    ));
    app.submit_share(first).unwrap();
    // ShowWindow does not occupy a share slot, so bringing the window forward
    // remains available even when the share queue is full.
    assert!(matches!(
        app.receive(Request::Activate {
            selection_feedback: SelectionFeedback::Window,
            config: windshare_activation::ConfigRequirement::Unspecified,
            instance: app.instance,
            activation: Activation::ShowWindow,
            foreground: ForegroundPresentation::Focus,
        }),
        Reply::Accepted { .. }
    ));
    assert_eq!(
        owner.0.lock().unwrap().selections.len(),
        PRESENTATION_CAPACITY
    );
    let drained = app.drain_pending();
    assert_eq!(drained.shares.len(), PRESENTATION_CAPACITY);
    assert_eq!(drained.foreground, Some(ForegroundRequest::Focus));
    app.submit_share(intent()).unwrap();
}

#[test]
fn new_share_invalidates_pending_quit_but_committed_shutdown_seals_admission() {
    let (app, owner) = running_application();
    let generation = app.generation();
    app.submit_share(intent()).unwrap();
    assert!(!app.commit_shutdown(generation));
    assert!(!owner.0.lock().unwrap().closing);
    assert!(app.commit_shutdown(app.generation()));
    assert!(matches!(
        app.receive(request(&app, intent())),
        Reply::Closing
    ));
    assert_eq!(owner.0.lock().unwrap().selections.len(), 1);
    assert!(matches!(
        app.receive(Request::Activate {
            selection_feedback: SelectionFeedback::Window,
            config: windshare_activation::ConfigRequirement::Unspecified,
            instance: IntentId::new(),
            activation: Activation::ShowWindow,
            foreground: ForegroundPresentation::Focus,
        }),
        Reply::Rejected { message }
            if message == "The application session changed. Try opening WindShare again."
    ));
    assert!(matches!(
        app.receive(Request::Activate {
            selection_feedback: SelectionFeedback::Window,
            config: windshare_activation::ConfigRequirement::Unspecified,
            instance: IntentId::new(),
            activation: Activation::ShareSelection(intent()),
            foreground: ForegroundPresentation::Focus,
        }),
        Reply::Rejected { message }
            if message == "The application session changed. Retry the share."
    ));
}

#[test]
fn foreground_requests_skip_in_process_and_cold_handoffs_while_preserving_and_upgrading_tokens() {
    let app = Application::new();
    let owner = Owner::default();
    app.attach_owner(owner);

    // Cold-start/in-process share submission and Linux post-spawn AlreadyHandled
    // handoffs enqueue shares without requesting a competing foreground activation.
    let initial = intent();
    let cold_ipc = intent();
    app.submit_initial_share(initial.clone()).unwrap();
    app.window_opened();
    assert!(matches!(
        app.receive(request_with_foreground(
            &app,
            cold_ipc.clone(),
            ForegroundPresentation::AlreadyHandled,
        )),
        Reply::Accepted { .. }
    ));
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: vec![initial.id.to_string(), cold_ipc.id.to_string()],
            error: None,
            foreground: None,
        }
    );

    // Focus upgrades to WithToken, WithToken survives tokenless Focus/AlreadyHandled/in-process
    // submissions, and a newer token replaces an older pending token.
    let focus_share = intent();
    let tok1_share = intent();
    let local_share = intent();
    let tok2_share = intent();
    let tok1 = ActivationToken::parse("tok-1").unwrap();
    let tok2 = ActivationToken::parse("tok-2").unwrap();

    assert!(matches!(
        app.receive(request(&app, focus_share.clone())),
        Reply::Accepted { .. }
    ));
    assert!(matches!(
        app.receive(request_with_foreground(
            &app,
            tok1_share.clone(),
            ForegroundPresentation::WithToken(tok1.clone()),
        )),
        Reply::Accepted { .. }
    ));
    assert!(matches!(
        app.receive(Request::Activate {
            selection_feedback: SelectionFeedback::Window,
            config: windshare_activation::ConfigRequirement::Unspecified,
            instance: app.instance,
            activation: Activation::ShowWindow,
            foreground: ForegroundPresentation::Focus,
        }),
        Reply::Accepted { .. }
    ));
    assert!(matches!(
        app.receive(Request::Activate {
            selection_feedback: SelectionFeedback::Window,
            config: windshare_activation::ConfigRequirement::Unspecified,
            instance: app.instance,
            activation: Activation::ShowWindow,
            foreground: ForegroundPresentation::AlreadyHandled,
        }),
        Reply::Accepted { .. }
    ));
    app.submit_share(local_share.clone()).unwrap();

    // Confirm tok-1 survived tokenless Focus, AlreadyHandled, and in-process submit.
    let mid = app.drain_pending();
    assert_eq!(
        mid,
        PendingPresentations {
            shares: vec![
                focus_share.id.to_string(),
                tok1_share.id.to_string(),
                local_share.id.to_string(),
            ],
            error: None,
            foreground: Some(ForegroundRequest::WithToken(tok1)),
        }
    );

    let tok1_again = ActivationToken::parse("tok-1b").unwrap();
    assert!(matches!(
        app.receive(Request::Activate {
            selection_feedback: SelectionFeedback::Window,
            config: windshare_activation::ConfigRequirement::Unspecified,
            instance: app.instance,
            activation: Activation::ShowWindow,
            foreground: ForegroundPresentation::WithToken(tok1_again),
        }),
        Reply::Accepted { .. }
    ));
    assert!(matches!(
        app.receive(request_with_foreground(
            &app,
            tok2_share.clone(),
            ForegroundPresentation::WithToken(tok2.clone()),
        )),
        Reply::Accepted { .. }
    ));
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: vec![tok2_share.id.to_string()],
            error: None,
            foreground: Some(ForegroundRequest::WithToken(tok2)),
        }
    );
    assert_eq!(app.drain_pending(), PendingPresentations::default());
}

#[test]
fn concurrent_shutdown_and_admission_have_one_order() {
    for _ in 0..16 {
        let (app, owner) = running_application();
        let barrier = Arc::new(Barrier::new(2));
        let closing = app.clone();
        let ready = barrier.clone();
        let thread = std::thread::spawn(move || {
            ready.wait();
            closing.commit_shutdown(0)
        });
        barrier.wait();
        let accepted = app.submit_share(intent()).is_ok();
        let closed = thread.join().unwrap();
        assert_ne!(accepted, closed);
        assert_eq!(
            owner.0.lock().unwrap().selections.len(),
            usize::from(accepted)
        );
    }
}

#[test]
fn in_process_os_activations_and_errors_request_foreground_and_clear_stale_errors() {
    let app = Application::new();
    assert_eq!(app.submit_share(intent()), Err(SubmissionError::Starting));
    assert_eq!(app.reopen(), Err(SubmissionError::Starting));

    let owner = Owner::default();
    app.attach_owner(owner);

    let non_local = ActivationError::SelectionUrl(SelectionUrlError::NonLocal);
    assert_eq!(
        app.submit_os_selection(Err(SelectionUrlError::NonLocal)),
        Err(non_local)
    );
    app.updates.try_recv().expect("rejection wakes the desktop");
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: Vec::new(),
            error: Some(non_local),
            foreground: Some(ForegroundRequest::Focus),
        }
    );

    // A newer valid OS share supersedes any queued external error.
    app.submit_os_selection(Err(SelectionUrlError::TooManyItems))
        .unwrap_err();
    let share = app.submit_os_selection(Ok(selected_paths())).unwrap();
    app.updates.try_recv().expect("pending retry");
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: vec![share.to_string()],
            error: None,
            foreground: Some(ForegroundRequest::Focus),
        }
    );

    // An error arriving after a queued share in the same wakeup batch is preserved
    // alongside the share so presentation can show both in order.
    let earlier_share = app.submit_os_selection(Ok(selected_paths())).unwrap();
    let later_rejection = app
        .submit_os_selection(Err(SelectionUrlError::Malformed))
        .unwrap_err();
    app.window_opened();
    app.updates.try_recv().expect("pending share and rejection");
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: vec![earlier_share.to_string()],
            error: Some(later_rejection),
            foreground: Some(ForegroundRequest::Focus),
        }
    );

    app.reopen().unwrap();
    app.updates.try_recv().expect("pending presentation");
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: Vec::new(),
            error: None,
            foreground: Some(ForegroundRequest::Focus),
        }
    );

    app.begin_shutdown();
    assert_eq!(
        app.submit_share(intent()),
        Err(SubmissionError::ApplicationClosing)
    );
    assert_eq!(app.reopen(), Err(SubmissionError::ApplicationClosing));
    assert_eq!(
        app.submit_os_selection(Ok(selected_paths())),
        Err(ActivationError::Submission(
            SubmissionError::ApplicationClosing
        ))
    );
    assert_eq!(
        app.submit_os_selection(Err(SelectionUrlError::NonLocal)),
        Err(non_local)
    );
    assert!(app.updates.is_empty());
    assert_eq!(app.drain_pending(), PendingPresentations::default());
}

#[test]
fn selection_errors_preserve_interactions_and_follow_the_activation_owner() {
    let app = Application::new();
    let owner = Owner::default();
    let cause = AdmissionError::InvalidSelection(SelectionError::RequestTooLarge);
    owner.0.lock().unwrap().forced_error = Some(cause);
    app.attach_owner(owner.clone());
    let submission = SubmissionError::Admission(cause);
    let feedback = ActivationError::Submission(submission);

    app.submit_initial_share(intent()).unwrap();
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            error: Some(feedback),
            ..PendingPresentations::default()
        }
    );
    app.window_opened();
    app.updates.try_recv().unwrap();

    // The in-app caller reports its own error immediately.
    assert_eq!(app.submit_share(intent()), Err(submission));
    assert!(app.updates.is_empty());
    assert_eq!(app.drain_pending(), PendingPresentations::default());

    assert_eq!(app.submit_os_selection(Ok(selected_paths())), Err(feedback));
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: vec![],
            error: Some(feedback),
            foreground: Some(ForegroundRequest::Focus),
        }
    );
    app.updates.try_recv().unwrap();

    let token = ActivationToken::parse("selection-error").unwrap();
    let request = request_with_foreground(
        &app,
        intent(),
        ForegroundPresentation::WithToken(token.clone()),
    );
    assert!(matches!(app.receive(request), Reply::Accepted { .. }));
    app.updates.try_recv().unwrap();
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: vec![],
            error: Some(feedback),
            foreground: Some(ForegroundRequest::WithToken(token)),
        }
    );
    assert_eq!(app.generation(), 0);
    assert!(app.state.lock().unwrap().presented.is_empty());
    assert!(owner.0.lock().unwrap().selections.is_empty());
    assert!(app.commit_shutdown(0));
}

#[test]
fn handoff_returns_selection_failure_before_the_next_share_can_clear_it() {
    let (app, owner) = running_application();
    let handoff = |intent| Request::Activate {
        instance: app.instance,
        config: windshare_activation::ConfigRequirement::Unspecified,
        activation: Activation::ShareSelection(intent),
        foreground: ForegroundPresentation::Focus,
        selection_feedback: SelectionFeedback::Sender,
    };
    let error = SelectionError::RequestTooLarge;
    owner.0.lock().unwrap().forced_error = Some(AdmissionError::InvalidSelection(error));
    let rejected = app.receive(handoff(intent()));
    assert!(app.updates.is_empty());
    assert_eq!(app.generation(), 0);

    // Simulate consecutive IPC calls before the window can drain either request.
    owner.0.lock().unwrap().forced_error = None;
    let valid = intent();
    let id = valid.id;
    let accepted = app.receive(handoff(valid));
    assert!(matches!(rejected, Reply::InvalidSelection { error: reason } if reason == error));
    assert!(matches!(accepted, Reply::Accepted { instance } if instance == app.instance));
    assert_eq!(app.generation(), 1);
    assert_eq!(
        app.drain_pending(),
        PendingPresentations {
            shares: vec![id.to_string()],
            error: None,
            foreground: Some(ForegroundRequest::Focus),
        }
    );
}

#[test]
fn host_admission_errors_preserve_typed_submission_and_ipc_reply_semantics() {
    let (app, owner) = running_application();

    for cause in [
        AdmissionError::Closing,
        AdmissionError::HostClosed,
        AdmissionError::ShareLimitReached,
        AdmissionError::IntentConflict,
    ] {
        owner.0.lock().unwrap().forced_error = Some(cause);
        let error = app.submit_share(intent()).unwrap_err();
        assert_eq!(error, SubmissionError::Admission(cause));
        assert_eq!(error.reason(), cause.reason());
        assert_eq!(
            app.submit_os_selection(Ok(selected_paths())),
            Err(ActivationError::Submission(error))
        );
        app.updates
            .try_recv()
            .expect("admission rejection wakes the desktop");
        assert_eq!(
            app.drain_pending(),
            PendingPresentations {
                shares: Vec::new(),
                error: Some(ActivationError::Submission(error)),
                foreground: Some(ForegroundRequest::Focus),
            }
        );

        let reply = app.receive(request(&app, intent()));
        if cause == AdmissionError::Closing {
            assert!(matches!(reply, Reply::Closing));
        } else {
            assert!(matches!(reply, Reply::Rejected { message } if message == cause.to_string()));
        }
        assert!(matches!(
            app.receive(Request::Probe),
            Reply::Status {
                phase: Phase::Running,
                ..
            }
        ));
        assert_eq!(app.drain_pending(), PendingPresentations::default());
    }
}
