use super::*;

fn drop_urls(name: &str) -> DockRequest {
    DockRequest::OpenUrls(vec![format!("file:///tmp/{name}")])
}

#[test]
fn drops_stay_separate_and_ordered_during_delivery() {
    let mut queue = Queue::default();
    queue.submit(DockRequest::Reopen).unwrap();
    queue.submit(DockRequest::Reopen).unwrap();
    queue.submit(drop_urls("a")).unwrap();
    queue.submit(drop_urls("b")).unwrap();
    assert_eq!(queue.next(), Some(DockRequest::Reopen));
    queue.submit(DockRequest::Reopen).unwrap();
    queue.submit(drop_urls("b")).unwrap();
    assert_eq!(queue.next(), Some(drop_urls("a")));
    assert_eq!(queue.next(), Some(drop_urls("b")));
    assert_eq!(queue.next(), Some(drop_urls("b")));
    assert_eq!(queue.next(), None);
    assert_eq!(
        queue.submit(drop_urls("late")),
        Err(crate::live::SubmissionError::ApplicationClosing)
    );
}

#[test]
fn overflow_does_not_evict_an_earlier_drop_or_consume_a_reopen() {
    let mut queue = Queue::default();
    for _ in 0..PRESENTATION_CAPACITY {
        queue.submit(drop_urls("item")).unwrap();
    }
    assert_eq!(
        queue.submit(DockRequest::Reopen),
        Err(crate::live::SubmissionError::TooManyRequests)
    );
    assert_eq!(queue.next(), Some(drop_urls("item")));
    queue.submit(DockRequest::Reopen).unwrap();
    assert_eq!(queue.pending.back(), Some(&DockRequest::Reopen));
}

#[test]
fn later_acceptance_does_not_hide_a_rejected_selection() {
    for earlier in [0, 1] {
        let mut report = Report::default();
        for _ in 0..earlier {
            report.record(Ok(()));
        }
        let error = SelectionError::RequestTooLarge;
        report.record(Err(DeliveryError::InvalidSelection(error)));
        report.record(Ok(()));
        assert_eq!((report.accepted, report.failed), (earlier + 1, 1));
        assert_eq!(
            report.failure,
            Some(Failure::InvalidSelection {
                request: earlier + 1,
                error
            })
        );
    }
}

#[test]
fn mixed_receipts_preserve_successes_and_prioritize_duplicate_prevention() {
    let mut report = Report::default();
    report.record(Ok(()));
    report.record(Err(DeliveryError::NotSubmitted(
        SelectionUrlError::Unresolvable.into(),
    )));
    assert_eq!(
        report.failure,
        Some(Failure::Selection(SelectionUrlError::Unresolvable))
    );
    report.fail(Failure::Submission(SubmissionError::TooManyRequests));
    report.record(Err(DeliveryError::Unconfirmed(
        windshare_activation::MissingReceipt::Share,
    )));
    report.record(Err(DeliveryError::Rejected("queue full".into())));
    report.record(Ok(()));
    assert_eq!(report.accepted, 2);
    assert_eq!(report.failed, 4);
    assert_eq!(report.failure, Some(Failure::Unconfirmed));
}

#[test]
fn successor_failure_survives_later_success_but_never_overrides_a_missing_receipt() {
    let mut report = Report::default();
    let failure = || StartupFailure::Listener("failed to bind local listener".into());
    report.record(Err(DeliveryError::NotSubmitted(failure().into())));
    report.record(Ok(()));
    assert_eq!(report.failure, Some(Failure::Startup(failure())));
    report.record(Err(DeliveryError::Unconfirmed(
        windshare_activation::MissingReceipt::Share,
    )));
    assert_eq!(report.failure, Some(Failure::Unconfirmed));
    assert_eq!((report.accepted, report.failed), (1, 2));
}

#[test]
fn invalid_selections_are_distinct_from_unsent_or_rejected_requests() {
    for reason in [
        SelectionUrlError::TooManyItems,
        SelectionUrlError::Unresolvable,
    ] {
        assert_eq!(
            Failure::from_delivery(1, DeliveryError::NotSubmitted(reason.into())),
            Failure::Selection(reason)
        );
    }
    assert_eq!(
        Failure::from_delivery(
            1,
            DeliveryError::NotSubmitted(EncodeError::TooLarge { bytes: usize::MAX }.into())
        ),
        Failure::TooLarge
    );
    assert_eq!(
        Failure::from_delivery(1, DeliveryError::Rejected("limit".into())),
        Failure::Rejected("limit".into())
    );
    assert_eq!(
        Failure::from_delivery(
            1,
            DeliveryError::NotSubmitted(std::io::Error::other("launch").into())
        ),
        Failure::NotSubmitted
    );
}
