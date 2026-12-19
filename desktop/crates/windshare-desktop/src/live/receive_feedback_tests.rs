use super::{DownloadFeedback, DownloadNotice, DownloadSummary};

#[test]
fn mixed_results_are_counted_once_regardless_of_host_order() {
    let notices = [
        DownloadNotice::Started,
        DownloadNotice::Failed,
        DownloadNotice::Partial,
        DownloadNotice::Completed("one"),
        DownloadNotice::Completed("two"),
    ];
    let mut reversed = notices;
    reversed.reverse();
    for order in [notices, reversed] {
        let mut feedback = DownloadFeedback::default();
        for notice in order {
            feedback.include(notice);
        }
        assert_eq!(
            feedback,
            DownloadFeedback::Summary(DownloadSummary {
                completed: 2,
                partial: 1,
                failed: 1,
            })
        );
    }
}

#[test]
fn only_one_success_keeps_a_reveal_target_even_with_concurrent_starts() {
    let mut feedback = DownloadFeedback::default();
    feedback.include(DownloadNotice::Started);
    feedback.include(DownloadNotice::Started);
    assert_eq!(feedback, DownloadFeedback::Single(DownloadNotice::Started));

    feedback.include(DownloadNotice::Completed("actual-output"));
    feedback.include(DownloadNotice::Started);
    assert_eq!(
        feedback,
        DownloadFeedback::Single(DownloadNotice::Completed("actual-output"))
    );

    feedback.include(DownloadNotice::Completed("another-output"));
    assert_eq!(
        feedback,
        DownloadFeedback::Summary(DownloadSummary {
            completed: 2,
            ..DownloadSummary::default()
        })
    );
}

#[test]
fn a_start_never_displaces_a_terminal_failure_or_partial_result() {
    for result in [DownloadNotice::Failed, DownloadNotice::Partial] {
        let mut feedback = DownloadFeedback::default();
        feedback.include(result);
        feedback.include(DownloadNotice::Started);
        assert_eq!(feedback, DownloadFeedback::Single(result));
        feedback.include(DownloadNotice::Completed("output"));
        assert_eq!(
            feedback,
            DownloadFeedback::Summary(DownloadSummary {
                completed: 1,
                partial: usize::from(result == DownloadNotice::Partial),
                failed: usize::from(result == DownloadNotice::Failed),
            })
        );
    }
}
