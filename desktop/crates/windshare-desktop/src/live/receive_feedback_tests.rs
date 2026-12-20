use super::{DownloadBatch, DownloadFeedback, DownloadNotice, DownloadSummary};
use crate::{
    feedback::ToastAction,
    model::{Action, Page},
    transfers::TransferFilter,
};
use windshare_host::{
    Model, ReceiveChange, ReceiveTransfer, ReceiveTransferState, ReceiveTransitions,
};

fn task(id: &str, share: &str, state: &str) -> ReceiveTransfer {
    serde_json::from_value(serde_json::json!({
        "operation_id": id, "share_instance": share, "state": state,
        "destination_root": "folder", "name": id
    }))
    .unwrap()
}

fn update(model: &Model) -> DownloadBatch<'_> {
    let mut previous = model.clone();
    for task in &mut previous.receives {
        task.state = ReceiveTransferState::Downloading;
    }
    let mut batch = DownloadBatch::default();
    ReceiveTransitions::default().observe(&previous, model, |task, change| {
        if let ReceiveChange::Download(notice) = change {
            batch.include(task, notice);
        }
    });
    batch
}

#[test]
fn a_visible_failure_and_a_hidden_success_still_report_both_shares() {
    let model = Model {
        receives: vec![task("a", "one", "failed"), task("b", "two", "completed")],
        ..Default::default()
    };
    let feedback = update(&model)
        .notification(|results| results.iter().all(|task| task.share_instance == "one"));
    assert_eq!(
        feedback,
        DownloadFeedback::Summary(DownloadSummary {
            completed: 1,
            partial: 0,
            failed: 1
        })
    );
    assert_eq!(
        update(&model).notification(|_| true),
        DownloadFeedback::None
    );
}

#[test]
fn the_effective_filter_must_cover_every_result_before_suppressing_a_batch() {
    let model = Model {
        receives: vec![
            task("a", "one", "failed"),
            task("b", "one", "partial"),
            task("c", "one", "completed"),
        ],
        ..Default::default()
    };
    let notify = |filter: TransferFilter| {
        update(&model).notification(|results| filter.shows_results(&model.receives, results))
    };
    for filter in [
        TransferFilter::Active,
        TransferFilter::Completed,
        TransferFilter::Pending,
    ] {
        assert_eq!(
            notify(filter),
            DownloadFeedback::Summary(DownloadSummary {
                completed: 1,
                partial: 1,
                failed: 1
            })
        );
    }
    assert_eq!(notify(TransferFilter::All), DownloadFeedback::None);
}

#[test]
fn hidden_single_success_keeps_its_target_until_the_filter_collapses() {
    let mut model = Model {
        receives: vec![
            task("done", "one", "completed"),
            task("busy", "one", "downloading"),
        ],
        ..Default::default()
    };
    let filtered = |results: &[&ReceiveTransfer]| {
        TransferFilter::Active.shows_results(&model.receives, results)
    };
    assert_eq!(
        update(&model).notification(filtered),
        DownloadFeedback::Single(DownloadNotice::Completed("folder"))
    );
    model.receives.pop();
    assert_eq!(
        update(&model)
            .notification(|results| TransferFilter::Active.shows_results(&model.receives, results)),
        DownloadFeedback::None
    );
}

#[test]
fn only_result_links_request_all_transfers_and_a_single_success_opens_its_folder() {
    for feedback in [
        DownloadFeedback::Single(DownloadNotice::Failed),
        DownloadFeedback::Single(DownloadNotice::Partial),
        DownloadFeedback::Summary(DownloadSummary {
            completed: 2,
            ..Default::default()
        }),
    ] {
        assert!(matches!(
            feedback.toast(),
            Some((_, ToastAction::Dispatch(_, _, Action::ViewDownloadResults)))
        ));
    }
    assert!(matches!(
        DownloadFeedback::Single(DownloadNotice::Started).toast(),
        Some((
            _,
            ToastAction::Dispatch(_, _, Action::Navigate(Page::Transfers))
        ))
    ));
    assert!(
        matches!(DownloadFeedback::Single(DownloadNotice::Completed("output")).toast(),
        Some((_, ToastAction::RevealReceived(target))) if &*target == "output")
    );
}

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
