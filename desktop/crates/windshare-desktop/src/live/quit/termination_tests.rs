use super::*;

#[test]
fn native_requests_share_one_decision_and_can_be_cancelled() {
    let mut state = Termination::default();
    assert_eq!(state.request(1), Request::Notify);
    assert_eq!(state.request(1), Request::Defer);
    assert!(state.cancel(1));
    assert!(!state.cancel(1));
    assert_eq!(state, Termination::Running);
    assert_eq!(state.request(2), Request::Notify);
    assert!(!state.cancel(1));
    assert_eq!(state, Termination::Requested(2));
}

#[test]
fn native_confirmation_commits_one_join_before_replying() {
    let mut state = Termination::default();
    assert_eq!(state.request(1), Request::Notify);
    assert_eq!(state.finish_join(), None);
    assert!(state.begin_join());
    assert!(!state.cancel(1));
    assert!(!state.begin_join());
    assert_eq!(state.request(1), Request::Defer);
    assert_eq!(state.finish_join(), Some(Completion::Reply));
    assert_eq!(state.finish_join(), None);
    assert_eq!(state.request(1), Request::Allow);
}

#[test]
fn window_quit_only_initiates_termination_if_appkit_is_not_already_waiting() {
    let mut window = Termination::default();
    assert!(window.begin_join());
    let mut overlapping = window;
    assert_eq!(window.finish_join(), Some(Completion::Quit));
    assert_eq!(window.request(0), Request::Allow);
    assert_eq!(overlapping.request(0), Request::Defer);
    assert_eq!(overlapping.finish_join(), Some(Completion::Reply));
    assert!(!overlapping.begin_join());
}
