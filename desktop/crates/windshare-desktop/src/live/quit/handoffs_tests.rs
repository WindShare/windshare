use super::*;
use windshare_activation::macos::SelectionUrlError;

fn documents() -> DockRequest {
    DockRequest::OpenUrls(vec!["file:///tmp/item".into()])
}

#[test]
fn dock_clicks_reuse_a_launch_but_separate_selections_survive() {
    let handoffs = Handoffs::default();
    handoffs.submit(DockRequest::Reopen, |_| "show");
    handoffs.submit(DockRequest::Reopen, |_| panic!("duplicate window"));
    handoffs.submit(documents(), |_| "first");
    handoffs.submit(documents(), |_| "second");
    let mut launches = std::iter::from_fn(|| handoffs.next()).collect::<Vec<_>>();
    launches.sort_unstable();
    assert_eq!(launches, ["first", "second", "show"]);
    handoffs.submit(DockRequest::Reopen, |_| panic!("already launched"));
    assert_eq!(handoffs.failure(), None);
}

#[test]
fn a_rejected_selection_does_not_mask_a_later_click() {
    let handoffs = Handoffs::default();
    let error = ActivationError::SelectionUrl(SelectionUrlError::Malformed);
    handoffs.submit(documents(), |request| request);
    assert_eq!(handoffs.next(), Some(documents()));
    handoffs.reject(error);
    handoffs.submit(DockRequest::Reopen, |request| request);
    assert_eq!(handoffs.next(), Some(DockRequest::Reopen));
    assert_eq!(handoffs.failure(), Some(error));
}

#[test]
fn completing_launches_does_not_reset_the_shutdown_limit() {
    let handoffs = Handoffs::default();
    for _ in 0..PRESENTATION_CAPACITY {
        handoffs.submit(documents(), |_| ());
        assert_eq!(handoffs.next(), Some(()));
    }
    handoffs.submit(documents(), |_| panic!("exceeded launch bound"));
    assert_eq!(
        handoffs.failure(),
        Some(ActivationError::Submission(
            SubmissionError::TooManyRequests
        ))
    );
}
