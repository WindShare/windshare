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
        std::io::Error::other("lost receipt").into(),
    )));
    report.record(Err(DeliveryError::Rejected("queue full".into())));
    report.record(Ok(()));
    assert_eq!(report.accepted, 2);
    assert_eq!(report.failed, 4);
    assert_eq!(report.failure, Some(Failure::Unconfirmed));
}

#[test]
fn invalid_selections_are_distinct_from_unsent_or_rejected_requests() {
    for reason in [
        SelectionUrlError::TooManyItems,
        SelectionUrlError::Unresolvable,
    ] {
        assert_eq!(
            Failure::from(DeliveryError::NotSubmitted(reason.into())),
            Failure::Selection(reason)
        );
    }
    assert_eq!(
        Failure::from(DeliveryError::NotSubmitted(
            EncodeError::TooLarge { bytes: usize::MAX }.into()
        )),
        Failure::TooLarge
    );
    assert_eq!(
        Failure::from(DeliveryError::Rejected("limit".into())),
        Failure::Rejected("limit".into())
    );
    assert_eq!(
        Failure::from(DeliveryError::NotSubmitted(
            std::io::Error::other("launch").into()
        )),
        Failure::NotSubmitted
    );
}
