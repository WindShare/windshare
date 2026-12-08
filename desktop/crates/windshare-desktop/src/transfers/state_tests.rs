use super::{
    ActiveReceiveSummary, TransferCounts, TransferDetailsExpansion, TransferFilter,
    TransferSection, discard_action_tooltip, partition_receives, summarize_active_receives,
    transfer_status_presentation,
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
        cleanup_error: None,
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

    // When the share itself ended, surface ShareEnded instead of NewLinkNeeded.
    drift_stopped.continuation = ReceiveContinuation::ShareStopped;
    let p_ended = transfer_status_presentation(&drift_stopped);
    assert!(matches!(
        p_ended.continuation_badge,
        Some((Text::ShareEnded, Tone::Neutral))
    ));
}

#[test]
fn status_presentation_keeps_new_link_badge_neutral_under_attention() {
    let mut drift_cleanup = sample_transfer("dl-drift-clean", ReceiveTransferState::Failed);
    drift_cleanup.has_source_drift = true;
    drift_cleanup.continuation = ReceiveContinuation::SourceChanged;
    drift_cleanup.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    let p_cleanup = transfer_status_presentation(&drift_cleanup);
    assert!(p_cleanup.caption.is_none());
    assert!(matches!(
        p_cleanup.status_badge,
        Some((Text::NeedsCleanup, Tone::Peach))
    ));
    assert!(matches!(
        p_cleanup.continuation_badge,
        Some((Text::NewLinkNeeded, Tone::Neutral))
    ));

    let mut drift_attention = drift_cleanup;
    drift_attention.attention = "destination-ownership-unknown".into();
    let p_attention = transfer_status_presentation(&drift_attention);
    assert!(p_attention.caption.is_none());
    assert!(matches!(
        p_attention.status_badge,
        Some((Text::NeedsAttention, Tone::Rose))
    ));
    assert!(matches!(
        p_attention.continuation_badge,
        Some((Text::NewLinkNeeded, Tone::Neutral))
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
fn details_notices_preserve_source_changed_alongside_cleanup_without_duplication() {
    let new_link = Language::English
        .text(Text::SourceChangedNeedsNewLink)
        .to_owned();

    let mut drift = sample_transfer("dl-drift", ReceiveTransferState::Partial);
    drift.has_source_drift = true;
    drift.continuation = ReceiveContinuation::SourceChanged;
    assert_eq!(
        Desktop::transfer_details_notices(&drift, Language::English),
        vec![(new_link.clone(), Tone::Rose)]
    );

    let mut attention_only = drift.clone();
    attention_only.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert_eq!(
        Desktop::transfer_details_notices(&attention_only, Language::English),
        vec![
            (
                Language::English
                    .retained_attention_detail(ReceiveTransfer::ATTENTION_CLEANUP_PENDING)
                    .to_owned(),
                Tone::Rose,
            ),
            (new_link.clone(), Tone::Peach),
        ]
    );

    let cleanup_error = Failure::new("discard_cleanup_pending", "partial files remain on disk");
    let expected_error = Language::English.failure_message(&cleanup_error);
    let mut cleanup_with_error = attention_only;
    cleanup_with_error.error = Some(cleanup_error);
    assert_eq!(
        Desktop::transfer_details_notices(&cleanup_with_error, Language::English),
        vec![
            (expected_error, Tone::Rose),
            (new_link.clone(), Tone::Peach)
        ]
    );

    let mut same_message_error = drift;
    same_message_error.error = Some(Failure::new("receive_needs_new_link", "source changed"));
    assert_eq!(
        Desktop::transfer_details_notices(&same_message_error, Language::English),
        vec![(new_link, Tone::Rose)]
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

#[test]
fn share_stopped_presentation_and_facts_never_show_paused_or_zero_denominator() {
    let mut stopped_zero = sample_transfer("dl-zero", ReceiveTransferState::Failed);
    stopped_zero.continuation = ReceiveContinuation::ShareStopped;
    stopped_zero.completed_bytes = 0;
    stopped_zero.discovered_bytes = 10_000;
    stopped_zero.discovery_complete = true;
    let p_zero = transfer_status_presentation(&stopped_zero);
    assert!(matches!(p_zero.caption, Some(Text::TransferFailed)));
    assert!(matches!(
        p_zero.continuation_badge,
        Some((Text::ShareEnded, Tone::Neutral))
    ));
    assert_eq!(
        Desktop::transfer_progress_facts(&stopped_zero, Language::English),
        ""
    );

    let mut stopped_partial = sample_transfer("dl-partial", ReceiveTransferState::Partial);
    stopped_partial.continuation = ReceiveContinuation::ShareStopped;
    stopped_partial.retained = true;
    stopped_partial.published_files = 12;
    stopped_partial.published_bytes = 48_000;
    stopped_partial.completed_bytes = 48_000;
    stopped_partial.discovery_complete = false;
    let p_partial = transfer_status_presentation(&stopped_partial);
    assert!(matches!(p_partial.caption, Some(Text::PartialTransfer)));
    assert!(matches!(
        p_partial.continuation_badge,
        Some((Text::ShareEnded, Tone::Neutral))
    ));
    let facts = Desktop::transfer_progress_facts(&stopped_partial, Language::English);
    assert!(facts.contains("12 files"), "unexpected facts: {facts}");

    // Defensive check: a legacy Paused + ShareStopped snapshot still never prints "Paused".
    let mut legacy_paused_zero = sample_transfer("dl-legacy-0", ReceiveTransferState::Paused);
    legacy_paused_zero.continuation = ReceiveContinuation::ShareStopped;
    assert!(matches!(
        transfer_status_presentation(&legacy_paused_zero).caption,
        Some(Text::TransferFailed)
    ));
    let mut legacy_paused_partial = legacy_paused_zero;
    legacy_paused_partial.published_files = 3;
    assert!(matches!(
        transfer_status_presentation(&legacy_paused_partial).caption,
        Some(Text::PartialTransfer)
    ));
    legacy_paused_partial.cleanup_error = Some(Failure::new("receive_cleanup_failed", "timed out"));
    assert!(matches!(
        transfer_status_presentation(&legacy_paused_partial).caption,
        Some(Text::TransferFailed)
    ));
}

#[test]
fn cleanup_error_and_attention_notices_preserve_primary_and_secondary_faults_without_masking() {
    let mut cleanup_timeout = Failure::new("receive_cleanup_failed", "context deadline exceeded");
    cleanup_timeout.engine_code = Some("deadline".into());
    let mut disk_full = Failure::new("receive_failed", "no space");
    disk_full.engine_code = Some("output_no_space".into());
    let mut share_stopped_err = Failure::new("receive_failed", "share stopped");
    share_stopped_err.engine_code = Some("share_stopped".into());
    let mut source_changed_err = Failure::new("receive_failed", "source changed");
    source_changed_err.engine_code = Some("source_changed".into());

    // 1. Cleanup-only failure renders directly as primary notice without a secondary prefix.
    let mut cleanup_only = sample_transfer("dl-clean-only", ReceiveTransferState::Failed);
    cleanup_only.cleanup_error = Some(cleanup_timeout.clone());
    let expected_cleanup = Language::English.cleanup_failure_message(&cleanup_timeout);
    assert_eq!(
        Desktop::transfer_primary_notice(&cleanup_only, Language::English),
        Some((expected_cleanup.clone(), Tone::Rose))
    );
    assert_eq!(
        Desktop::transfer_secondary_notice(&cleanup_only, Language::English),
        None
    );
    assert_eq!(
        Desktop::transfer_details_notices(&cleanup_only, Language::English),
        vec![(expected_cleanup.clone(), Tone::Rose)]
    );

    // 2. Primary error + cleanup_error preserves primary and surfaces secondary cleanup notice
    //    for both details panels and drawerless surfaces (single-file / dock / collapsed row).
    let mut dual_fault = sample_transfer("dl-dual", ReceiveTransferState::Failed);
    dual_fault.error = Some(disk_full.clone());
    dual_fault.cleanup_error = Some(cleanup_timeout.clone());
    let expected_disk_full = Language::English.failure_message(&disk_full);
    let expected_secondary = Language::English.secondary_cleanup_failure_message(&cleanup_timeout);
    assert_eq!(
        Desktop::transfer_primary_notice(&dual_fault, Language::English),
        Some((expected_disk_full.clone(), Tone::Rose))
    );
    assert_eq!(
        Desktop::transfer_secondary_notice(&dual_fault, Language::English),
        Some((expected_secondary.clone(), Tone::Rose))
    );
    assert_eq!(
        Desktop::transfer_details_notices(&dual_fault, Language::English),
        vec![
            (expected_disk_full.clone(), Tone::Rose),
            (expected_secondary.clone(), Tone::Rose),
        ]
    );

    // 3. Redundant share_stopped / source_changed primary errors never mask cleanup_pending.
    let mut stopped_cleanup = sample_transfer("dl-stop-clean", ReceiveTransferState::Failed);
    stopped_cleanup.continuation = ReceiveContinuation::ShareStopped;
    stopped_cleanup.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    stopped_cleanup.error = Some(share_stopped_err);
    assert_eq!(
        Desktop::transfer_primary_notice(&stopped_cleanup, Language::English),
        Some((
            Language::English
                .retained_attention_detail(ReceiveTransfer::ATTENTION_CLEANUP_PENDING)
                .to_owned(),
            Tone::Rose,
        ))
    );

    let mut drift_cleanup = sample_transfer("dl-drift-clean", ReceiveTransferState::Failed);
    drift_cleanup.continuation = ReceiveContinuation::SourceChanged;
    drift_cleanup.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    drift_cleanup.error = Some(source_changed_err);
    drift_cleanup.cleanup_error = Some(cleanup_timeout.clone());
    let new_link = Language::English
        .text(Text::SourceChangedNeedsNewLink)
        .to_owned();
    assert_eq!(
        Desktop::transfer_primary_notice(&drift_cleanup, Language::English),
        Some((expected_cleanup.clone(), Tone::Rose))
    );
    assert_eq!(
        Desktop::transfer_details_notices(&drift_cleanup, Language::English),
        vec![(expected_cleanup, Tone::Rose), (new_link, Tone::Peach)]
    );

    // 4. Real local fault + cleanup_pending + discard_cleanup_pending surfaces primary and
    //    secondary cleanup without duplicating the static cleanup_pending fallback.
    let mut disk_full_cleanup_pending = dual_fault;
    disk_full_cleanup_pending.continuation = ReceiveContinuation::ShareStopped;
    disk_full_cleanup_pending.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    let pending_failure = Failure::new("discard_cleanup_pending", "files in use");
    disk_full_cleanup_pending.cleanup_error = Some(pending_failure.clone());
    let expected_pending_secondary =
        Language::English.secondary_cleanup_failure_message(&pending_failure);
    assert_eq!(
        Desktop::transfer_details_notices(&disk_full_cleanup_pending, Language::English),
        vec![
            (expected_disk_full.clone(), Tone::Rose),
            (expected_pending_secondary, Tone::Rose),
        ]
    );

    // 5. Distinct non-cleanup attention (e.g. external tampering) stays visible alongside errors.
    let mut ownership_fault = sample_transfer("dl-owner", ReceiveTransferState::Failed);
    ownership_fault.error = Some(disk_full);
    ownership_fault.cleanup_error = Some(cleanup_timeout);
    ownership_fault.attention = "destination-ownership-unknown".into();
    assert_eq!(
        Desktop::transfer_details_notices(&ownership_fault, Language::English),
        vec![
            (expected_disk_full, Tone::Rose),
            (expected_secondary, Tone::Rose),
            (
                Language::English
                    .retained_attention_detail("destination-ownership-unknown")
                    .to_owned(),
                Tone::Rose,
            ),
        ]
    );

    // 6. High-frequency single error keeps secondary notice empty.
    let mut simple_failed = sample_transfer("dl-simple", ReceiveTransferState::Failed);
    simple_failed.error = Some(Failure::new("receive_failed", "connection lost"));
    assert_eq!(
        Desktop::transfer_secondary_notice(&simple_failed, Language::English),
        None
    );
}

#[test]
fn transfer_details_expansion_gates_and_prunes_stale_ids() {
    let mut failed = sample_transfer("dl-failed", ReceiveTransferState::Failed);
    failed.error = Some(Failure::new("receive_failed", "connection dropped"));
    let healthy = sample_transfer("dl-healthy", ReceiveTransferState::Downloading);
    let mut drifted = sample_transfer("dl-drift", ReceiveTransferState::Partial);
    drifted.has_source_drift = true;

    let mut expansion = TransferDetailsExpansion::default();
    let list = vec![failed.clone(), healthy.clone(), drifted.clone()];

    // Toggling a transfer without details is ignored; toggling one with details opens it.
    expansion.toggle("dl-healthy", &list);
    assert!(!expansion.is_expanded(&healthy));

    expansion.toggle("dl-failed", &list);
    assert!(expansion.is_expanded(&failed));
    assert!(!expansion.is_expanded(&drifted));

    // A stale click on a transfer without details does not collapse another expanded row.
    expansion.toggle("dl-healthy", &list);
    assert!(expansion.is_expanded(&failed));

    // Clicking the active row collapses it cleanly, and clicking again re-expands it.
    expansion.toggle("dl-failed", &list);
    assert!(!expansion.is_expanded(&failed));
    expansion.toggle("dl-failed", &list);
    assert!(expansion.is_expanded(&failed));

    // Keeping details across ordinary host updates preserves the open drawer.
    assert_eq!(expansion.prune(&list), None);
    assert!(expansion.is_expanded(&failed));

    // Once Retry/Resume clears details, rendering gates immediately and prune drops the ID so
    // a subsequent failure does not unexpectedly pop the drawer back open.
    let restarted = sample_transfer("dl-failed", ReceiveTransferState::Preparing);
    assert!(!expansion.is_expanded(&restarted));
    assert_eq!(
        expansion.prune(&[restarted, healthy.clone(), drifted.clone()]),
        Some("dl-failed".into())
    );
    assert!(!expansion.is_expanded(&failed));

    // Switching to another expandable transfer and then removing it prunes the stale ID.
    expansion.toggle("dl-drift", &list);
    assert!(expansion.is_expanded(&drifted));
    assert_eq!(expansion.prune(&[healthy]), Some("dl-drift".into()));
    assert!(!expansion.is_expanded(&drifted));
}
