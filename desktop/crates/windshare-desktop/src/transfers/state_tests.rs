use super::{
    ActiveReceiveSummary, TransferCounts, TransferDetailsExpansion, TransferFilter, TransferNotice,
    TransferSection, discard_action_tooltip, partition_receives, should_promote_retry_cleanup,
    summarize_active_receives, transfer_details_notices, transfer_primary_notice,
    transfer_secondary_notice, transfer_status_presentation,
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text},
};
use windshare_host::{
    Failure, ReceiveCleanupScope, ReceiveContentPath, ReceiveContinuation, ReceiveTransfer,
    ReceiveTransferKind, ReceiveTransferState,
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
        attempt: 1,
        started_attempt: 1,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 1_000,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        pending_resume_bytes: 0,
        restart_reusable_bytes: 0,
        unverified_bytes: 0,
        checkpoint_progress: windshare_host::ReceiveCheckpointProgress::Unknown,
        discard_prompt: None,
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
        cleanup_scope: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        conflict_pages: None,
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

    // Pending cleanup promotes to an explicit labeled Retry cleanup button only when
    // it is the sole actionable remediation and discard is available.
    let mut active_cleanup = sample_transfer("dl-clean", ReceiveTransferState::Failed);
    active_cleanup.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    active_cleanup.can_discard = true;
    assert!(matches!(
        discard_action_tooltip(&active_cleanup),
        Text::RetryCleanup
    ));
    assert!(should_promote_retry_cleanup(&active_cleanup));

    let mut discarding_cleanup = active_cleanup;
    discarding_cleanup.can_discard = false;
    assert!(!should_promote_retry_cleanup(&discarding_cleanup));

    let mut normal_paused = sample_transfer("dl-paused-discard", ReceiveTransferState::Paused);
    normal_paused.can_discard = true;
    normal_paused.can_resume = true;
    assert!(!should_promote_retry_cleanup(&normal_paused));

    share_stopped.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    share_stopped.can_discard = true;
    assert!(matches!(
        discard_action_tooltip(&share_stopped),
        Text::RetryCleanup
    ));
    assert!(should_promote_retry_cleanup(&share_stopped));
}

#[test]
fn primary_notice_prefers_explicit_action_error_over_source_changed_fallback() {
    let mut drift = sample_transfer("dl-drift", ReceiveTransferState::Partial);
    drift.has_source_drift = true;
    drift.continuation = ReceiveContinuation::SourceChanged;
    assert_eq!(
        transfer_primary_notice(&drift),
        Some(TransferNotice::SourceChanged)
    );

    let cleanup_error = Failure::new("discard_cleanup_pending", "partial files remain on disk");
    drift.cleanup_error = Some(cleanup_error.clone());
    drift.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert_eq!(
        transfer_primary_notice(&drift),
        Some(TransferNotice::CleanupError(
            &cleanup_error,
            ReceiveCleanupScope::Output
        ))
    );
}

#[test]
fn details_notices_preserve_source_changed_alongside_cleanup_without_duplication() {
    let mut drift = sample_transfer("dl-drift", ReceiveTransferState::Partial);
    drift.has_source_drift = true;
    drift.continuation = ReceiveContinuation::SourceChanged;
    assert_eq!(
        transfer_details_notices(&drift),
        vec![TransferNotice::SourceChanged]
    );

    let mut attention_only = drift.clone();
    attention_only.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert_eq!(
        transfer_details_notices(&attention_only),
        vec![
            TransferNotice::Attention(ReceiveTransfer::ATTENTION_CLEANUP_PENDING),
            TransferNotice::SourceChanged,
        ]
    );

    let cleanup_error = Failure::new("discard_cleanup_pending", "partial files remain on disk");
    let mut cleanup_with_error = attention_only;
    cleanup_with_error.cleanup_error = Some(cleanup_error.clone());
    cleanup_with_error.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert_eq!(
        transfer_details_notices(&cleanup_with_error),
        vec![
            TransferNotice::CleanupError(&cleanup_error, ReceiveCleanupScope::Output),
            TransferNotice::SourceChanged,
        ]
    );

    let needs_new_link = Failure::new("receive_needs_new_link", "source changed");
    let mut same_intent_error = drift;
    same_intent_error.error = Some(needs_new_link.clone());
    assert_eq!(
        transfer_details_notices(&same_intent_error),
        vec![TransferNotice::PrimaryError(&needs_new_link)]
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
    legacy_paused_partial.cleanup_error = Some(Failure::new("receive_teardown_failed", "socket"));
    legacy_paused_partial.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert!(matches!(
        transfer_status_presentation(&legacy_paused_partial).caption,
        Some(Text::PartialTransfer)
    ));
    legacy_paused_partial.cleanup_error = Some(Failure::new("receive_cleanup_failed", "timed out"));
    legacy_paused_partial.cleanup_scope = Some(ReceiveCleanupScope::Output);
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

    // Cleanup-only failure takes the primary slot without a secondary prefix.
    let mut cleanup_only = sample_transfer("dl-clean-only", ReceiveTransferState::Failed);
    cleanup_only.cleanup_error = Some(cleanup_timeout.clone());
    cleanup_only.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert_eq!(
        transfer_primary_notice(&cleanup_only),
        Some(TransferNotice::CleanupError(
            &cleanup_timeout,
            ReceiveCleanupScope::Output
        ))
    );
    assert_eq!(transfer_secondary_notice(&cleanup_only), None);
    assert_eq!(
        transfer_details_notices(&cleanup_only),
        vec![TransferNotice::CleanupError(
            &cleanup_timeout,
            ReceiveCleanupScope::Output
        )]
    );

    // Completed transfer with runtime teardown carries Runtime scope while staying Completed.
    let runtime_teardown = Failure::new("receive_teardown_failed", "socket close");
    let mut completed_runtime = sample_transfer("dl-done-rt", ReceiveTransferState::Completed);
    completed_runtime.cleanup_error = Some(runtime_teardown.clone());
    completed_runtime.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert_eq!(
        transfer_primary_notice(&completed_runtime),
        Some(TransferNotice::CleanupError(
            &runtime_teardown,
            ReceiveCleanupScope::Runtime
        ))
    );
    assert_eq!(transfer_secondary_notice(&completed_runtime), None);
    assert!(matches!(
        transfer_status_presentation(&completed_runtime).caption,
        Some(Text::Complete)
    ));

    // Primary + cleanup error preserves both with typed scope for drawerless surfaces and details.
    let mut dual_fault = sample_transfer("dl-dual", ReceiveTransferState::Failed);
    dual_fault.error = Some(disk_full.clone());
    dual_fault.cleanup_error = Some(cleanup_timeout.clone());
    dual_fault.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert_eq!(
        transfer_primary_notice(&dual_fault),
        Some(TransferNotice::PrimaryError(&disk_full))
    );
    assert_eq!(
        transfer_secondary_notice(&dual_fault),
        Some(TransferNotice::SecondaryCleanupError(
            &cleanup_timeout,
            ReceiveCleanupScope::Output
        ))
    );
    assert_eq!(
        transfer_details_notices(&dual_fault),
        vec![
            TransferNotice::PrimaryError(&disk_full),
            TransferNotice::SecondaryCleanupError(&cleanup_timeout, ReceiveCleanupScope::Output),
        ]
    );

    // Explicit cleanup_error supersedes static cleanup_pending fallback while keeping SourceChanged.
    let mut drift_cleanup = sample_transfer("dl-drift-clean", ReceiveTransferState::Failed);
    drift_cleanup.continuation = ReceiveContinuation::SourceChanged;
    drift_cleanup.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    drift_cleanup.cleanup_error = Some(cleanup_timeout.clone());
    drift_cleanup.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert_eq!(
        transfer_details_notices(&drift_cleanup),
        vec![
            TransferNotice::CleanupError(&cleanup_timeout, ReceiveCleanupScope::Output),
            TransferNotice::SourceChanged,
        ]
    );

    // Primary error + cleanup_pending + explicit cleanup_error avoids duplicating cleanup_pending.
    let mut disk_full_cleanup_pending = dual_fault;
    disk_full_cleanup_pending.continuation = ReceiveContinuation::ShareStopped;
    disk_full_cleanup_pending.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    let pending_failure = Failure::new("discard_cleanup_pending", "files in use");
    disk_full_cleanup_pending.cleanup_error = Some(pending_failure.clone());
    disk_full_cleanup_pending.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert_eq!(
        transfer_details_notices(&disk_full_cleanup_pending),
        vec![
            TransferNotice::PrimaryError(&disk_full),
            TransferNotice::SecondaryCleanupError(&pending_failure, ReceiveCleanupScope::Output),
        ]
    );

    // Generic output_needs_attention deduplicates generic needs_attention while
    // preserving specific actionable attention reasons (e.g. external modification).
    let mut output_needs_attention = Failure::new("receive_failed", "unfinished data");
    output_needs_attention.engine_code = Some("output_needs_attention".into());
    let mut generic_attention = sample_transfer("dl-gen-attn", ReceiveTransferState::Failed);
    generic_attention.error = Some(output_needs_attention.clone());
    generic_attention.attention = "needs_attention".into();
    assert_eq!(transfer_secondary_notice(&generic_attention), None);
    assert_eq!(
        transfer_details_notices(&generic_attention),
        vec![TransferNotice::PrimaryError(&output_needs_attention)]
    );

    let mut specific_attention = generic_attention;
    specific_attention.attention = "destination-ownership-unknown".into();
    assert_eq!(
        transfer_secondary_notice(&specific_attention),
        Some(TransferNotice::Attention("destination-ownership-unknown"))
    );
    assert_eq!(
        transfer_details_notices(&specific_attention),
        vec![
            TransferNotice::PrimaryError(&output_needs_attention),
            TransferNotice::Attention("destination-ownership-unknown"),
        ]
    );

    // Distinct non-cleanup attention stays visible alongside primary and cleanup errors.
    let mut ownership_fault = sample_transfer("dl-owner", ReceiveTransferState::Failed);
    ownership_fault.error = Some(disk_full.clone());
    ownership_fault.cleanup_error = Some(cleanup_timeout.clone());
    ownership_fault.cleanup_scope = Some(ReceiveCleanupScope::Output);
    ownership_fault.attention = "destination-ownership-unknown".into();
    assert_eq!(
        transfer_details_notices(&ownership_fault),
        vec![
            TransferNotice::PrimaryError(&disk_full),
            TransferNotice::SecondaryCleanupError(&cleanup_timeout, ReceiveCleanupScope::Output),
            TransferNotice::Attention("destination-ownership-unknown"),
        ]
    );

    // High-frequency single error keeps secondary notice empty.
    let mut simple_failed = sample_transfer("dl-simple", ReceiveTransferState::Failed);
    simple_failed.error = Some(Failure::new("receive_failed", "connection lost"));
    assert_eq!(transfer_secondary_notice(&simple_failed), None);
}

#[test]
fn persistent_attention_beats_runtime_cleanup_and_surfaces_alongside_output_cleanup() {
    let runtime_teardown = Failure::new("receive_teardown_failed", "socket close");
    let mut disk_full = Failure::new("receive_failed", "no space");
    disk_full.engine_code = Some("output_no_space".into());
    let mut discard_needs_attention =
        Failure::new("discard_needs_attention", "retained data needs attention");
    discard_needs_attention.engine_code = Some("output_needs_attention".into());

    // Persistent disk attention (cleanup_pending or ownership) takes priority over Runtime
    // teardown errors and is never swallowed in compact or details views.
    for attention in [
        ReceiveTransfer::ATTENTION_CLEANUP_PENDING,
        ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN,
    ] {
        let mut runtime_and_attention = sample_transfer("dl-rt-attn", ReceiveTransferState::Failed);
        runtime_and_attention.cleanup_error = Some(runtime_teardown.clone());
        runtime_and_attention.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
        runtime_and_attention.attention = attention.into();

        assert_eq!(
            transfer_primary_notice(&runtime_and_attention),
            Some(TransferNotice::Attention(attention))
        );
        assert_eq!(
            transfer_secondary_notice(&runtime_and_attention),
            Some(TransferNotice::SecondaryCleanupError(
                &runtime_teardown,
                ReceiveCleanupScope::Runtime
            ))
        );
        assert_eq!(
            transfer_details_notices(&runtime_and_attention),
            vec![
                TransferNotice::Attention(attention),
                TransferNotice::SecondaryCleanupError(
                    &runtime_teardown,
                    ReceiveCleanupScope::Runtime
                ),
            ]
        );
    }

    // Three-way PrimaryError + Runtime teardown + cleanup_pending surfaces blocking
    // cleanup_pending in the secondary compact slot ahead of Runtime and preserves all three in details.
    let mut triple = sample_transfer("dl-triple", ReceiveTransferState::Failed);
    triple.error = Some(disk_full.clone());
    triple.cleanup_error = Some(runtime_teardown.clone());
    triple.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    triple.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert_eq!(
        transfer_primary_notice(&triple),
        Some(TransferNotice::PrimaryError(&disk_full))
    );
    assert_eq!(
        transfer_secondary_notice(&triple),
        Some(TransferNotice::Attention(
            ReceiveTransfer::ATTENTION_CLEANUP_PENDING
        ))
    );
    assert_eq!(
        transfer_details_notices(&triple),
        vec![
            TransferNotice::PrimaryError(&disk_full),
            TransferNotice::Attention(ReceiveTransfer::ATTENTION_CLEANUP_PENDING),
            TransferNotice::SecondaryCleanupError(&runtime_teardown, ReceiveCleanupScope::Runtime),
        ]
    );

    // Output cleanup error without primary error still surfaces specific attention in the
    // secondary compact slot, while deduplicating generic needs_attention.
    let mut output_specific = sample_transfer("dl-out-spec", ReceiveTransferState::Failed);
    output_specific.cleanup_error = Some(discard_needs_attention.clone());
    output_specific.cleanup_scope = Some(ReceiveCleanupScope::Output);
    output_specific.attention = ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN.into();
    assert_eq!(
        transfer_primary_notice(&output_specific),
        Some(TransferNotice::CleanupError(
            &discard_needs_attention,
            ReceiveCleanupScope::Output
        ))
    );
    assert_eq!(
        transfer_secondary_notice(&output_specific),
        Some(TransferNotice::Attention(
            ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN
        ))
    );
    assert_eq!(
        transfer_details_notices(&output_specific),
        vec![
            TransferNotice::CleanupError(&discard_needs_attention, ReceiveCleanupScope::Output),
            TransferNotice::Attention(ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN),
        ]
    );

    let mut output_generic = output_specific;
    output_generic.attention = "needs_attention".into();
    assert_eq!(transfer_secondary_notice(&output_generic), None);
    assert_eq!(
        transfer_details_notices(&output_generic),
        vec![TransferNotice::CleanupError(
            &discard_needs_attention,
            ReceiveCleanupScope::Output
        )]
    );
}

#[test]
fn source_guidance_outranks_runtime_cleanup_without_duplicating_covered_errors() {
    let runtime_teardown = Failure::new("receive_teardown_failed", "socket close");

    // Cleanly paused partial-drift folder with concurrent Runtime teardown must
    // surface SourceDrift first and keep Runtime teardown as a secondary note.
    let mut paused_drift = sample_transfer("dl-paused-drift", ReceiveTransferState::Paused);
    paused_drift.has_source_drift = true;
    paused_drift.cleanup_error = Some(runtime_teardown.clone());
    paused_drift.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert_eq!(
        transfer_primary_notice(&paused_drift),
        Some(TransferNotice::SourceDrift)
    );
    assert_eq!(
        transfer_secondary_notice(&paused_drift),
        Some(TransferNotice::SecondaryCleanupError(
            &runtime_teardown,
            ReceiveCleanupScope::Runtime
        ))
    );
    assert_eq!(
        transfer_details_notices(&paused_drift),
        vec![
            TransferNotice::SourceDrift,
            TransferNotice::SecondaryCleanupError(&runtime_teardown, ReceiveCleanupScope::Runtime),
        ]
    );

    // Exhausted SourceChanged with concurrent Runtime teardown must keep
    // link-exhaustion guidance ahead of non-blocking teardown in every surface.
    let mut exhausted_runtime = sample_transfer("dl-exhausted-rt", ReceiveTransferState::Partial);
    exhausted_runtime.has_source_drift = true;
    exhausted_runtime.continuation = ReceiveContinuation::SourceChanged;
    exhausted_runtime.cleanup_error = Some(runtime_teardown.clone());
    exhausted_runtime.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert_eq!(
        transfer_primary_notice(&exhausted_runtime),
        Some(TransferNotice::SourceChanged)
    );
    assert_eq!(
        transfer_secondary_notice(&exhausted_runtime),
        Some(TransferNotice::SecondaryCleanupError(
            &runtime_teardown,
            ReceiveCleanupScope::Runtime
        ))
    );
    assert_eq!(
        transfer_details_notices(&exhausted_runtime),
        vec![
            TransferNotice::SourceChanged,
            TransferNotice::SecondaryCleanupError(&runtime_teardown, ReceiveCleanupScope::Runtime),
        ]
    );

    // Non-paused partial source drift already carrying a `source_changed`
    // primary error must never emit a duplicate SourceDrift hint.
    let mut source_changed_err = Failure::new("receive_failed", "source changed");
    source_changed_err.engine_code = Some("source_changed".into());
    let mut partial_drift = sample_transfer("dl-partial-drift", ReceiveTransferState::Partial);
    partial_drift.has_source_drift = true;
    partial_drift.error = Some(source_changed_err.clone());
    assert_eq!(
        transfer_primary_notice(&partial_drift),
        Some(TransferNotice::PrimaryError(&source_changed_err))
    );
    assert_eq!(transfer_secondary_notice(&partial_drift), None);
    assert_eq!(
        transfer_details_notices(&partial_drift),
        vec![TransferNotice::PrimaryError(&source_changed_err)]
    );

    partial_drift.cleanup_error = Some(runtime_teardown.clone());
    partial_drift.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert_eq!(
        transfer_secondary_notice(&partial_drift),
        Some(TransferNotice::SecondaryCleanupError(
            &runtime_teardown,
            ReceiveCleanupScope::Runtime
        ))
    );
    assert_eq!(
        transfer_details_notices(&partial_drift),
        vec![
            TransferNotice::PrimaryError(&source_changed_err),
            TransferNotice::SecondaryCleanupError(&runtime_teardown, ReceiveCleanupScope::Runtime),
        ]
    );

    // ShareStopped keeps SourceDrift when no error is present, but suppresses
    // redundant SourceDrift when an explicit share_stopped primary error exists.
    let mut stopped_drift = sample_transfer("dl-stopped-drift", ReceiveTransferState::Partial);
    stopped_drift.continuation = ReceiveContinuation::ShareStopped;
    stopped_drift.has_source_drift = true;
    stopped_drift.cleanup_error = Some(runtime_teardown.clone());
    stopped_drift.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert_eq!(
        transfer_details_notices(&stopped_drift),
        vec![
            TransferNotice::SourceDrift,
            TransferNotice::SecondaryCleanupError(&runtime_teardown, ReceiveCleanupScope::Runtime),
        ]
    );

    let mut share_stopped_err = Failure::new("share_stopped", "share ended");
    share_stopped_err.engine_code = Some("share_stopped".into());
    stopped_drift.error = Some(share_stopped_err.clone());
    stopped_drift.cleanup_error = None;
    stopped_drift.cleanup_scope = None;
    assert_eq!(transfer_secondary_notice(&stopped_drift), None);
    assert_eq!(
        transfer_details_notices(&stopped_drift),
        vec![TransferNotice::PrimaryError(&share_stopped_err)]
    );
}

#[test]
fn four_way_notices_preserve_strict_priority_without_overflow() {
    let mut disk_full = Failure::new("receive_failed", "no space");
    disk_full.engine_code = Some("output_no_space".into());
    let mut cleanup_timeout = Failure::new("receive_cleanup_failed", "context deadline exceeded");
    cleanup_timeout.engine_code = Some("deadline".into());
    let runtime_teardown = Failure::new("receive_teardown_failed", "socket close");

    let mut quad_output = sample_transfer("dl-quad-out", ReceiveTransferState::Failed);
    quad_output.error = Some(disk_full.clone());
    quad_output.cleanup_error = Some(cleanup_timeout.clone());
    quad_output.cleanup_scope = Some(ReceiveCleanupScope::Output);
    quad_output.attention = ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN.into();
    quad_output.continuation = ReceiveContinuation::SourceChanged;
    assert_eq!(
        transfer_primary_notice(&quad_output),
        Some(TransferNotice::PrimaryError(&disk_full))
    );
    assert_eq!(
        transfer_secondary_notice(&quad_output),
        Some(TransferNotice::SecondaryCleanupError(
            &cleanup_timeout,
            ReceiveCleanupScope::Output
        ))
    );
    assert_eq!(
        transfer_details_notices(&quad_output),
        vec![
            TransferNotice::PrimaryError(&disk_full),
            TransferNotice::SecondaryCleanupError(&cleanup_timeout, ReceiveCleanupScope::Output),
            TransferNotice::Attention(ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN),
            TransferNotice::SourceChanged,
        ]
    );

    let mut quad_runtime = sample_transfer("dl-quad-rt", ReceiveTransferState::Failed);
    quad_runtime.error = Some(disk_full.clone());
    quad_runtime.cleanup_error = Some(runtime_teardown.clone());
    quad_runtime.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    quad_runtime.attention = ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN.into();
    quad_runtime.continuation = ReceiveContinuation::SourceChanged;
    assert_eq!(
        transfer_primary_notice(&quad_runtime),
        Some(TransferNotice::PrimaryError(&disk_full))
    );
    assert_eq!(
        transfer_secondary_notice(&quad_runtime),
        Some(TransferNotice::Attention(
            ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN
        ))
    );
    assert_eq!(
        transfer_details_notices(&quad_runtime),
        vec![
            TransferNotice::PrimaryError(&disk_full),
            TransferNotice::Attention(ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN),
            TransferNotice::SourceChanged,
            TransferNotice::SecondaryCleanupError(&runtime_teardown, ReceiveCleanupScope::Runtime),
        ]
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

#[test]
fn transfer_progress_facts_floors_incomplete_bytes_without_misaligning_at_total() {
    const MIB: u64 = 1024 * 1024;
    const GIB: u64 = 1024 * MIB;

    let mut active = sample_transfer("dl-big", ReceiveTransferState::Downloading);
    active.discovered_bytes = 2 * GIB;
    active.completed_bytes = 2 * GIB - 5 * MIB;
    assert_eq!(
        Desktop::transfer_progress_facts(&active, Language::English),
        "1.99 GB / 2.00 GB"
    );

    // Once completed_bytes reaches discovered_bytes before transitioning to Completed,
    // both sides use the same rounded formatter so 1 MiB - 1 B aligns as 1.0 MB / 1.0 MB.
    let mut finalizing = sample_transfer("dl-edge", ReceiveTransferState::Downloading);
    finalizing.discovered_bytes = MIB - 1;
    finalizing.completed_bytes = MIB - 1;
    assert_eq!(
        Desktop::transfer_progress_facts(&finalizing, Language::English),
        "1.0 MB / 1.0 MB"
    );

    // Streaming discovery and retained incomplete transfers floor completed_bytes.
    let mut streaming = sample_transfer("dl-stream", ReceiveTransferState::Downloading);
    streaming.discovery_complete = false;
    streaming.completed_bytes = MIB - 1;
    assert_eq!(
        Desktop::transfer_progress_facts(&streaming, Language::English),
        "1023.9 KB"
    );

    let mut retained = sample_transfer("dl-retained", ReceiveTransferState::Paused);
    retained.retained = true;
    retained.discovered_bytes = 2 * GIB;
    retained.completed_bytes = 2 * GIB - 5 * MIB;
    assert_eq!(
        Desktop::transfer_progress_facts(&retained, Language::English),
        "1.99 GB / 2.00 GB"
    );

    let mut completed = sample_transfer("dl-done", ReceiveTransferState::Completed);
    completed.discovered_bytes = MIB - 1;
    completed.completed_bytes = MIB - 1;
    assert_eq!(
        Desktop::transfer_progress_facts(&completed, Language::English),
        "1.0 MB"
    );
}
