use super::{ETA_MIN_DOWNLOAD_DURATION, TransferPresentationState};
use std::time::{Duration, Instant};
use windshare_host::{
    ReceiveContinuation, ReceiveTransfer, ReceiveTransferKind, ReceiveTransferState,
};
use windshare_ui::ProgressMotion;

fn sample_transfer(op_id: &str, state: ReceiveTransferState) -> ReceiveTransfer {
    ReceiveTransfer {
        operation_id: op_id.into(),
        receive_operation_id: String::new(),
        session_id: "sess-1".into(),
        share_instance: "inst-a".into(),
        retained: false,
        continuation: ReceiveContinuation::Ready,
        external_running: false,
        attention: String::new(),
        name: "project".into(),
        kind: ReceiveTransferKind::Directory,
        target_path: String::new(),
        destination: String::new(),
        destination_root: "/tmp".into(),
        destination_adjusted: false,
        attempt: 1,
        started_attempt: 1,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 0,
        discovered_bytes: 0,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        pending_resume_bytes: 0,
        restart_reusable_bytes: 0,
        unverified_bytes: 0,
        checkpoint_progress: windshare_host::ReceiveCheckpointProgress::Unknown,
        discard_prompt: None,
        bytes_per_second: 0,
        discovery_complete: false,
        counters_exact: true,
        source_omitted_entries: 0,
        has_source_drift: false,
        can_pause: state.is_active(),
        can_resume: false,
        can_redownload: false,
        can_discard: false,
        can_dismiss: !state.is_active(),
        error: None,
        cleanup_error: None,
        cleanup_scope: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        conflict_pages: None,
        name_adjustments_count: 0,
    }
}

#[test]
fn indeterminate_clock_stays_stable_then_sweeps_smoothly_on_completion() {
    let mut tracker = TransferPresentationState::default();
    let t0 = Instant::now();

    let mut tr = sample_transfer("op-1", ReceiveTransferState::Preparing);
    tracker.sync(std::slice::from_ref(&tr), t0);
    assert_eq!(
        tracker.progress_motion(&tr),
        Some(ProgressMotion::Indeterminate {
            started_at: Some(t0),
        })
    );

    // Subsequent indeterminate snapshots preserve the original start clock so
    // the sweeping pill never jumps backward.
    tr.state = ReceiveTransferState::Downloading;
    tr.completed_bytes = 2_000_000;
    tracker.sync(std::slice::from_ref(&tr), t0 + Duration::from_millis(400));
    assert_eq!(
        tracker.progress_motion(&tr),
        Some(ProgressMotion::Indeterminate {
            started_at: Some(t0),
        })
    );

    // Settling to Completed starts a smooth sweep toward 1.0 instead of snapping.
    tr.state = ReceiveTransferState::Completed;
    tr.discovery_complete = true;
    tr.discovered_bytes = 6_400_000;
    tr.completed_bytes = 6_400_000;
    let t_done = t0 + Duration::from_millis(900);
    tracker.sync(std::slice::from_ref(&tr), t_done);
    assert!(matches!(
        tracker.progress_motion(&tr),
        Some(ProgressMotion::Smooth {
            from,
            to,
            started_at,
            ..
        }) if (from - 0.0).abs() < 1e-4 && (to - 1.0).abs() < 1e-4 && started_at == t_done
    ));
}

#[test]
fn completed_transfer_seen_for_first_time_renders_statically() {
    let mut tracker = TransferPresentationState::default();
    let t0 = Instant::now();
    let tr = sample_transfer("op-old", ReceiveTransferState::Completed);
    tracker.sync(std::slice::from_ref(&tr), t0);
    assert_eq!(
        tracker.progress_motion(&tr),
        Some(ProgressMotion::Static(1.0))
    );
}

#[test]
fn eta_waits_for_stability_window_and_hides_tail_seconds() {
    let mut tracker = TransferPresentationState::default();
    let t0 = Instant::now();
    let mut tr = sample_transfer("op-2", ReceiveTransferState::Downloading);
    tr.discovery_complete = true;
    tr.discovered_bytes = 10_000;
    tr.completed_bytes = 1_000;
    tr.bytes_per_second = 1_000; // 9s remaining

    tracker.sync(std::slice::from_ref(&tr), t0);
    assert!(!tracker.should_show_eta(&tr, t0 + Duration::from_secs(1)));

    let steady = t0 + ETA_MIN_DOWNLOAD_DURATION;
    tracker.sync(std::slice::from_ref(&tr), steady);
    assert!(tracker.should_show_eta(&tr, steady));

    // Only 2 seconds left -> suppress ETA so the tail does not flash right before completion.
    tr.completed_bytes = 8_500;
    tracker.sync(
        std::slice::from_ref(&tr),
        steady + Duration::from_millis(250),
    );
    assert!(!tracker.should_show_eta(&tr, steady + Duration::from_millis(250)));
}

#[test]
fn sequential_determinate_updates_chain_from_current_interpolated_position() {
    let mut tracker = TransferPresentationState::default();
    let t0 = Instant::now();
    let mut tr = sample_transfer("op-3", ReceiveTransferState::Downloading);
    tr.discovery_complete = true;
    tr.discovered_bytes = 1_000;
    tr.completed_bytes = 200;
    tracker.sync(std::slice::from_ref(&tr), t0);

    tr.completed_bytes = 600;
    let t1 = t0 + Duration::from_millis(100);
    tracker.sync(std::slice::from_ref(&tr), t1);
    let Some(ProgressMotion::Smooth { from, to, .. }) = tracker.progress_motion(&tr) else {
        panic!("expected smooth progress motion");
    };
    assert!(from > 0.1 && from < 0.21, "unexpected midpoint from={from}");
    assert!((to - 0.6).abs() < 1e-4);
}

#[test]
fn share_stopped_retirement_clears_progress_motion_without_animating_backwards() {
    let mut tracker = TransferPresentationState::default();
    let t0 = Instant::now();
    let mut tr = sample_transfer("op-stop", ReceiveTransferState::Paused);
    tr.discovery_complete = true;
    tr.discovered_bytes = 10_000;
    tr.completed_bytes = 4_000;
    tracker.sync(std::slice::from_ref(&tr), t0);
    assert_eq!(
        tracker.progress_motion(&tr),
        Some(ProgressMotion::Static(0.4))
    );

    // Once the share stops and scratch is retired (completed_bytes -> 0), motion clears
    // immediately instead of sweeping backward from 40% to 0%.
    tr.state = ReceiveTransferState::Failed;
    tr.continuation = ReceiveContinuation::ShareStopped;
    tr.completed_bytes = 0;
    tracker.sync(std::slice::from_ref(&tr), t0 + Duration::from_millis(200));
    assert_eq!(tracker.progress_motion(&tr), None);
}
