use super::*;

#[test]
fn handoff_requires_release_even_when_the_worker_has_joined() {
    let clean = HostCleanup::from(Ok(Ok(())));
    let warning = HostCleanup::from(Ok(Err(HostFailure::AfterRelease("enrollment".into()))));
    let failed = HostCleanup::from(Ok(Err(HostFailure::ReleaseUnconfirmed("cleanup".into()))));
    let timed_out = HostCleanup::from(Err(gpui::Timeout));
    assert_eq!(clean, HostCleanup::Clean);
    assert!(matches!(
        failed,
        HostCleanup::Failed(HostFailure::ReleaseUnconfirmed(_))
    ));
    assert_eq!(timed_out, HostCleanup::TimedOut);
    assert!(clean.release_confirmed());
    assert!(warning.release_confirmed());
    assert!(!failed.release_confirmed());
    assert!(!timed_out.release_confirmed());
}

#[test]
fn startup_never_defers_to_an_unbound_window() {
    let mut state = Termination::default();
    assert_eq!(state.request(0), Request::Cancel);
    assert!(!state.window_closed());
}

#[test]
fn window_quit_takes_over_an_unsent_native_cancellation() {
    let mut state = Termination::Running;
    assert_eq!(state.request(1), Request::Notify);
    assert!(state.cancel(1));
    assert!(state.window_closed());
    assert!(!state.finish_cancel());
    assert_eq!(state.finish_join(), Some(Completion::Reply));
}

#[test]
fn native_requests_share_one_decision_and_can_be_cancelled() {
    let mut state = Termination::Running;
    assert_eq!(state.request(1), Request::Notify);
    assert_eq!(state.request(1), Request::Defer);
    assert!(state.cancel(1));
    assert!(!state.cancel(1));
    assert_eq!(state.request(2), Request::Defer);
    assert!(state.finish_cancel());
    assert!(!state.finish_cancel());
    assert_eq!(state, Termination::Running);
    assert_eq!(state.request(2), Request::Notify);
    assert!(!state.cancel(1));
    assert_eq!(state, Termination::Requested(2));
}

#[test]
fn losing_the_window_during_confirmation_joins_once_before_replying() {
    let mut state = Termination::Running;
    assert_eq!(state.request(1), Request::Notify);
    assert_eq!(state.finish_join(), None);
    assert!(state.window_closed());
    assert!(!state.cancel(1));
    assert!(!state.window_closed());
    assert_eq!(state.request(1), Request::Defer);
    assert_eq!(state.finish_join(), Some(Completion::Reply));
    assert_eq!(state.finish_join(), None);
    assert_eq!(state.request(1), Request::Allow);
}

#[test]
fn window_quit_only_initiates_termination_if_appkit_is_not_already_waiting() {
    let mut window = Termination::Running;
    assert!(window.window_closed());
    let mut overlapping = window;
    assert_eq!(window.finish_join(), Some(Completion::Quit));
    assert_eq!(window.request(0), Request::Allow);
    assert_eq!(overlapping.request(0), Request::Defer);
    assert_eq!(overlapping.finish_join(), Some(Completion::Reply));
    assert!(!overlapping.window_closed());
}
