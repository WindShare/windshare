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
