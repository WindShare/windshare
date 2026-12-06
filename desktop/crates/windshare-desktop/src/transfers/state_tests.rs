use super::{
    ActiveReceiveSummary, TransferCounts, TransferFilter, TransferSection, discard_action_tooltip,
    partition_receives, summarize_active_receives, transfer_status_presentation,
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text},
};
use windshare_host::{
    Failure, ReceiveContentPath, ReceiveContinuation, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState,
};
use windshare_ui::Tone;

fn sample_transfer(op_id: &str, state: ReceiveTransferState) -> ReceiveTransfer {
    ReceiveTransfer {
        operation_id: op_id.into(),
        receive_operation_id: String::new(),
        session_id: String::new(),
        share_instance: String::new(),
        retained: false,
        continuation: ReceiveContinuation::Ready,
        external_running: false,
        attention: String::new(),
        name: format!("{op_id}.bin"),
        kind: ReceiveTransferKind::File,
        target_path: String::new(),
        destination: String::new(),
        destination_root: "C:/Downloads".into(),
        destination_adjusted: false,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 1_000,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        restart_reusable_bytes: 0,
        bytes_per_second: 0,
        discovery_complete: true,
        counters_exact: true,
        source_omitted_entries: 0,
        has_source_drift: false,
        can_pause: state.is_active(),
        can_resume: false,
        can_redownload: false,
        can_discard: false,
        can_dismiss: matches!(state, ReceiveTransferState::Completed),
        error: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        name_adjustments_count: 0,
    }
}

#[test]
fn counts_hide_filters_for_single_section_and_collapse_selected_filter() {
    let only_done = vec![
        sample_transfer("done-1", ReceiveTransferState::Completed),
        sample_transfer("done-2", ReceiveTransferState::Completed),
    ];
    let counts = TransferCounts::from_receives(&only_done);
    assert_eq!(counts.total, 2);
    assert_eq!(counts.completed, 2);
    assert_eq!(counts.clearable_completed, 2);
    assert!(!counts.show_filters());
    assert_eq!(
        counts.effective_filter(TransferFilter::Active),
        TransferFilter::All
    );

    let mut mixed = only_done;
    mixed.push(sample_transfer(
        "active-1",
        ReceiveTransferState::Downloading,
    ));
    let mixed_counts = TransferCounts::from_receives(&mixed);
    assert!(mixed_counts.show_filters());
    assert_eq!(
        mixed_counts.effective_filter(TransferFilter::Active),
        TransferFilter::Active
    );
}

#[test]
fn partition_groups_in_priority_order_and_respects_filter() {
    let mut external = sample_transfer("ext-1", ReceiveTransferState::Downloading);
    external.external_running = true;
    let list = vec![
        sample_transfer("done-1", ReceiveTransferState::Completed),
        sample_transfer("paused-1", ReceiveTransferState::Paused),
        external,
        sample_transfer("dl-1", ReceiveTransferState::Downloading),
    ];

    let all = partition_receives(&list, TransferFilter::All);
    assert_eq!(all.len(), 3);
    assert_eq!(all[0].0, TransferSection::Active);
    assert_eq!(all[0].1.len(), 1);
    assert_eq!(all[0].1[0].operation_id, "dl-1");
    assert_eq!(all[1].0, TransferSection::Pending);
    assert_eq!(all[1].1.len(), 2);
    assert_eq!(all[2].0, TransferSection::Completed);
    assert_eq!(all[2].1.len(), 1);

    let pending_only = partition_receives(&list, TransferFilter::Pending);
    assert_eq!(pending_only.len(), 1);
    assert_eq!(pending_only[0].0, TransferSection::Pending);
    assert_eq!(pending_only[0].1.len(), 2);
}

#[test]
fn status_presentation_eliminates_duplicate_attention_labels() {
    let mut cleanup = sample_transfer("ret-clean", ReceiveTransferState::Failed);
    cleanup.attention = "cleanup_pending".into();
    let p_clean = transfer_status_presentation(&cleanup);
    assert!(p_clean.caption.is_none());
    assert!(matches!(
        p_clean.status_badge,
        Some((Text::NeedsCleanup, Tone::Peach))
    ));

    let mut attention = sample_transfer("ret-attn", ReceiveTransferState::Failed);
    attention.attention = "destination-ownership-unknown".into();
    let p_attn = transfer_status_presentation(&attention);
    assert!(p_attn.caption.is_none());
    assert!(matches!(
        p_attn.status_badge,
        Some((Text::NeedsAttention, Tone::Rose))
    ));

    let mut active = sample_transfer("dl-1", ReceiveTransferState::Downloading);
    active.content_path = Some(ReceiveContentPath::Direct);
    let p_active = transfer_status_presentation(&active);
    assert!(matches!(p_active.caption, Some(Text::Transferring)));
    assert_eq!(p_active.route, Some(ReceiveContentPath::Direct));
    assert!(p_active.status_badge.is_none());
    assert!(p_active.continuation_badge.is_none());

    let mut drift_stopped = sample_transfer("dl-drift", ReceiveTransferState::Partial);
    drift_stopped.has_source_drift = true;
    drift_stopped.continuation = ReceiveContinuation::SourceChanged;
    let p_drift = transfer_status_presentation(&drift_stopped);
    assert!(matches!(p_drift.caption, Some(Text::PartialTransfer)));
    assert!(matches!(
        p_drift.continuation_badge,
        Some((Text::NewLinkNeeded, Tone::Peach))
    ));

    // Cleanup attention outranks the secondary source-changed badge so two peach badges do not stack.
    let mut drift_cleanup = drift_stopped.clone();
    drift_cleanup.attention = "cleanup_pending".into();
    let p_drift_cleanup = transfer_status_presentation(&drift_cleanup);
    assert!(matches!(
        p_drift_cleanup.status_badge,
        Some((Text::NeedsCleanup, Tone::Peach))
    ));
    assert!(p_drift_cleanup.continuation_badge.is_none());

    // When the share itself ended, surface ShareEnded instead of NewLinkNeeded.
    drift_stopped.continuation = ReceiveContinuation::ShareStopped;
    let p_ended = transfer_status_presentation(&drift_stopped);
    assert!(matches!(
        p_ended.continuation_badge,
        Some((Text::ShareEnded, Tone::Neutral))
    ));
}

#[test]
fn discard_action_tooltip_distinguishes_cleanup_pending_from_discardable_data() {
    let paused = sample_transfer("dl-paused", ReceiveTransferState::Paused);
    assert!(matches!(
        discard_action_tooltip(&paused),
        Text::DiscardPartial
    ));

    // Any uncontinuable record that still exposes can_discard still owns unretired
    // disk scratch data, so the Trash button must describe cleanup rather than Dismiss.
    let mut source_changed = sample_transfer("dl-drift", ReceiveTransferState::Partial);
    source_changed.continuation = ReceiveContinuation::SourceChanged;
    assert!(matches!(
        discard_action_tooltip(&source_changed),
        Text::DiscardPartial
    ));

    let mut share_stopped = sample_transfer("dl-stopped", ReceiveTransferState::Failed);
    share_stopped.continuation = ReceiveContinuation::ShareStopped;
    assert!(matches!(
        discard_action_tooltip(&share_stopped),
        Text::DiscardPartial
    ));

    // Pending cleanup always presents Retry cleanup across both resumable and stopped transfers.
    let mut active_cleanup = sample_transfer("dl-clean", ReceiveTransferState::Failed);
    active_cleanup.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert!(matches!(
        discard_action_tooltip(&active_cleanup),
        Text::RetryCleanup
    ));

    share_stopped.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert!(matches!(
        discard_action_tooltip(&share_stopped),
        Text::RetryCleanup
    ));
}

#[test]
fn primary_notice_prefers_explicit_action_error_over_source_changed_fallback() {
    let mut drift = sample_transfer("dl-drift", ReceiveTransferState::Partial);
    drift.has_source_drift = true;
    drift.continuation = ReceiveContinuation::SourceChanged;
    assert_eq!(
        Desktop::transfer_primary_notice(&drift, Language::English),
        Some((
            Language::English
                .text(Text::SourceChangedNeedsNewLink)
                .to_owned(),
            Tone::Rose,
        ))
    );

    let cleanup_error = Failure::new("discard_cleanup_pending", "partial files remain on disk");
    let expected_error = Language::English.failure_message(&cleanup_error);
    assert_ne!(
        expected_error,
        Language::English.text(Text::SourceChangedNeedsNewLink)
    );
    drift.error = Some(cleanup_error);
    assert_eq!(
        Desktop::transfer_primary_notice(&drift, Language::English),
        Some((expected_error, Tone::Rose))
    );
}

#[test]
fn active_summary_aggregates_speed_and_skips_external_running() {
    let mut dl1 = sample_transfer("dl-1", ReceiveTransferState::Downloading);
    dl1.bytes_per_second = 1_500_000;
    let mut dl2 = sample_transfer("dl-2", ReceiveTransferState::Preparing);
    dl2.bytes_per_second = 999; // Preparing must not inflate download rate.
    let mut ext = sample_transfer("ext-1", ReceiveTransferState::Downloading);
    ext.external_running = true;
    ext.bytes_per_second = 5_000_000;
    let done = sample_transfer("done-1", ReceiveTransferState::Completed);

    assert_eq!(
        summarize_active_receives(&[dl1, dl2, ext, done]),
        Some(ActiveReceiveSummary {
            count: 2,
            bytes_per_second: 1_500_000,
        })
    );
    assert_eq!(
        summarize_active_receives(&[sample_transfer("done", ReceiveTransferState::Completed)]),
        None
    );
}
