use super::*;
use crate::live::quit::termination::{Completion, Request};
use windshare_host::{Model, Operation, OperationState};

fn active() -> UnfinishedWork {
    let mut model = Model::default();
    model.operations.push(Operation {
        id: "pending".into(),
        state: OperationState::Submitting,
        paths: vec![],
    });
    model.unfinished_work()
}

fn never_commit(_: u64) -> bool {
    panic!("shutdown must not be committed")
}

fn prompt(quit: &QuitCoordinator, generation: u64, epoch: u64) -> Confirmation {
    let Action::Prompt(prompt, _) =
        quit.request(generation, generation, epoch, active(), never_commit)
    else {
        panic!("expected a confirmation");
    };
    prompt
}

#[test]
fn idle_exit_commits_once_and_an_old_request_cannot_stop_a_new_share() {
    let quit = QuitCoordinator::default();
    let idle = UnfinishedWork::default();
    assert_eq!(quit.request(1, 2, 0, idle, never_commit), Action::Decline);
    assert_eq!(quit.request(2, 2, 0, idle, |_| false), Action::Decline);
    assert!(!quit.exiting());
    assert_eq!(quit.request(3, 3, 0, idle, |g| g == 3), Action::Close);
    assert!(quit.exiting());
    assert_eq!(quit.request(3, 3, 0, idle, never_commit), Action::Ignore);
}

#[test]
fn overlapping_window_and_native_quit_share_one_prompt_and_one_commit() {
    let quit = QuitCoordinator::default();
    let first = prompt(&quit, 1, 0);
    *quit.native.borrow_mut() = Termination::Running;
    assert_eq!(quit.native.borrow_mut().request(1), Request::Notify);
    assert_eq!(
        quit.request(1, 1, 0, active(), never_commit),
        Action::Ignore
    );
    assert_eq!(quit.confirm(first, 0, |g| g == 1), Action::Close);
    assert_eq!(quit.confirm(first, 0, never_commit), Action::Ignore);
    assert!(quit.window_closed());
    assert!(!quit.window_closed());
    assert_eq!(
        quit.native.borrow_mut().finish_join(),
        Some(Completion::Reply)
    );
}

#[test]
fn cancelling_without_window_access_allows_another_quit() {
    let quit = QuitCoordinator::default();
    *quit.native.borrow_mut() = Termination::Running;
    assert_eq!(quit.native.borrow_mut().request(1), Request::Notify);
    let first = prompt(&quit, 1, 0);
    assert!(quit.cancel(first));
    assert!(!quit.unavailable(WindowRequest::Confirm(first)));
    assert!(quit.native.borrow_mut().cancel(first.generation));
    assert!(quit.native.borrow_mut().finish_cancel());
    assert!(!quit.native.borrow_mut().finish_cancel());
    assert!(!quit.exiting());
    assert_eq!(quit.confirm(first, 0, never_commit), Action::Ignore);
    prompt(&quit, 1, 0);
}

#[test]
fn unavailable_window_declines_only_the_matching_request_without_starting_cleanup() {
    let quit = QuitCoordinator::default();
    *quit.native.borrow_mut() = Termination::Running;
    assert_eq!(quit.native.borrow_mut().request(1), Request::Notify);
    assert!(!quit.unavailable(WindowRequest::Menu(1)));
    assert!(!quit.unavailable(WindowRequest::Native(0)));
    assert!(quit.unavailable(WindowRequest::Native(1)));
    assert!(quit.native.borrow_mut().cancel(1));
    assert!(quit.native.borrow_mut().finish_cancel());

    let first = prompt(&quit, 1, 0);
    assert!(quit.unavailable(WindowRequest::Confirm(first)));
    assert!(quit.pending().is_none());
    assert!(!quit.exiting());
    assert_eq!(quit.native.borrow_mut().finish_join(), None);
    assert!(quit.window_closed());
    assert_eq!(
        quit.native.borrow_mut().finish_join(),
        Some(Completion::Quit)
    );
}

#[test]
fn superseded_prompt_cannot_cancel_or_confirm_a_later_decision() {
    let quit = QuitCoordinator::default();
    let first = prompt(&quit, 1, 0);
    assert!(quit.cancel(first));
    let second = prompt(&quit, 2, 1);
    assert!(!quit.cancel(first));
    assert_eq!(quit.confirm(first, 0, never_commit), Action::Ignore);
    assert_eq!(quit.pending(), Some(second));
    assert_eq!(quit.confirm(second, 2, never_commit), Action::Decline);
    assert!(quit.pending().is_none());
}

#[test]
fn share_admitted_before_presentation_can_still_veto_confirmation() {
    let quit = QuitCoordinator::default();
    let first = prompt(&quit, 1, 0);
    assert_eq!(quit.confirm(first, 0, |g| g == 2), Action::Decline);
    assert!(!quit.exiting());
    prompt(&quit, 2, 1);
}

#[test]
fn real_window_loss_retires_the_prompt_even_if_its_answer_arrives_late() {
    let quit = QuitCoordinator::default();
    *quit.native.borrow_mut() = Termination::Running;
    let first = prompt(&quit, 1, 0);
    assert!(quit.window_closed());
    assert!(!quit.cancel(first));
    assert_eq!(quit.confirm(first, 0, never_commit), Action::Ignore);
    assert_eq!(
        quit.native.borrow_mut().finish_join(),
        Some(Completion::Quit)
    );
}
