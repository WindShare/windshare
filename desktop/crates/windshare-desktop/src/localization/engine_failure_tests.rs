use super::Language;
use windshare_host::{Failure, ReceiveCleanupScope, ReceivePageError};

#[test]
fn host_failure_codes_localize_in_english_and_chinese() {
    for code in [
        "receive_requires_attention",
        "receive_needs_new_link",
        "share_stopped",
        Failure::CODE_OUTPUT_OPERATION_ALREADY_RUNNING,
        Failure::CODE_RECEIVE_SELECTION_TOO_LARGE,
        Failure::CODE_REQUEST_TOO_LARGE,
    ] {
        let failure = Failure::new(code, "raw english fallback");
        let en = Language::English
            .engine_failure_message(&failure)
            .expect("English host failure text");
        let zh = Language::SimplifiedChinese
            .engine_failure_message(&failure)
            .expect("Chinese host failure text");
        assert_ne!(en, "");
        assert_ne!(zh, "");
        assert_ne!(en, zh);
        assert_ne!(zh, failure.message);
    }
}

#[test]
fn retained_attention_wire_reasons_resolve_specific_messages() {
    let fallback_en = Language::English.retained_attention_detail("operation-ownership-unknown");
    let fallback_zh =
        Language::SimplifiedChinese.retained_attention_detail("operation-ownership-unknown");
    for reason in [
        "cleanup_pending",
        "destination-ownership-unknown",
        "lease-ownership-unknown",
    ] {
        let en = Language::English.retained_attention_detail(reason);
        let zh = Language::SimplifiedChinese.retained_attention_detail(reason);
        assert_ne!(en, fallback_en, "attention {reason} fell back in English");
        assert_ne!(zh, fallback_zh, "attention {reason} fell back in Chinese");
    }
}

#[test]
fn unavailable_directory_item_failure_uses_specific_label() {
    for locale in [Language::English, Language::SimplifiedChinese] {
        assert_eq!(
            locale.item_failure_kind_label("unavailable"),
            locale.item_failure_kind_label("source_unavailable")
        );
        assert_ne!(
            locale.item_failure_kind_label("unavailable"),
            locale.item_failure_kind_label("unknown-kind")
        );
    }
}

#[test]
fn browse_source_changed_messages_distinguish_root_scope_and_dedicate_browse_copy() {
    let mut failure = Failure::new("browse_failed", "stale");
    failure.engine_code = Some("source_changed".into());
    let page_error = ReceivePageError::new(failure.clone(), false);

    let en_root = Language::English.browse_page_error_detail(&page_error, true);
    let zh_root = Language::SimplifiedChinese.browse_page_error_detail(&page_error, true);
    assert_ne!(en_root, zh_root);

    let en_subdir = Language::English.browse_page_error_detail(&page_error, false);
    let zh_subdir = Language::SimplifiedChinese.browse_page_error_detail(&page_error, false);
    assert_ne!(en_subdir, zh_subdir);

    for locale in [Language::English, Language::SimplifiedChinese] {
        let generic = locale
            .engine_failure_message(&failure)
            .expect("source_changed engine message");
        let root_detail = locale.browse_page_error_detail(&page_error, true);
        let subdir_detail = locale.browse_page_error_detail(&page_error, false);
        let banner = locale.browse_page_error_banner(&page_error);

        assert_ne!(root_detail, "");
        assert_ne!(subdir_detail, "");
        assert_ne!(root_detail, generic);
        assert_ne!(subdir_detail, generic);
        assert_ne!(root_detail, subdir_detail);
        assert_eq!(banner, subdir_detail);
    }
}

#[test]
fn cleanup_failure_messages_use_cleanup_context_instead_of_network_or_write_copy() {
    for engine_code in ["deadline", "canceled", "output_failed", "output_busy"] {
        let mut transfer_err = Failure::new("receive_failed", "raw");
        transfer_err.engine_code = Some(engine_code.into());

        let mut cleanup_err = Failure::new("receive_cleanup_failed", "raw");
        cleanup_err.engine_code = Some(engine_code.into());

        let mut discard_err = Failure::new("discard_failed", "raw");
        discard_err.engine_code = Some(engine_code.into());

        for locale in [Language::English, Language::SimplifiedChinese] {
            let transfer_msg = locale.failure_message(&transfer_err);
            let cleanup_msg =
                locale.cleanup_failure_message(&cleanup_err, ReceiveCleanupScope::Output);
            let discard_msg = locale.failure_message(&discard_err);
            let secondary =
                locale.secondary_cleanup_failure_message(&cleanup_err, ReceiveCleanupScope::Output);

            assert_ne!(cleanup_msg, "");
            assert_ne!(
                cleanup_msg, transfer_msg,
                "cleanup {engine_code} should not reuse transfer copy"
            );
            assert_eq!(discard_msg, cleanup_msg);
            assert!(secondary.ends_with(&cleanup_msg));
            assert_ne!(secondary, cleanup_msg);
        }
    }

    // Explicit ReceiveCleanupScope drives routing regardless of wire failure.code
    // so runtime teardown errors never fall back to temporary-file copy.
    let mut shared_deadline = Failure::new("receive_cleanup_failed", "context deadline exceeded");
    shared_deadline.engine_code = Some("deadline".into());

    let teardown_en =
        Language::English.cleanup_failure_message(&shared_deadline, ReceiveCleanupScope::Runtime);
    let teardown_zh = Language::SimplifiedChinese
        .cleanup_failure_message(&shared_deadline, ReceiveCleanupScope::Runtime);
    assert_ne!(teardown_en, "");
    assert_ne!(teardown_zh, "");
    assert_ne!(teardown_en, teardown_zh);
    for locale in [Language::English, Language::SimplifiedChinese] {
        let output_msg =
            locale.cleanup_failure_message(&shared_deadline, ReceiveCleanupScope::Output);
        let runtime_msg =
            locale.cleanup_failure_message(&shared_deadline, ReceiveCleanupScope::Runtime);
        assert_ne!(runtime_msg, output_msg);
        assert_eq!(
            locale
                .secondary_cleanup_failure_message(&shared_deadline, ReceiveCleanupScope::Runtime),
            runtime_msg
        );
    }

    // Runtime teardown copy omits meaningless retry_after countdowns while Output preserves them.
    let mut with_retry_after = shared_deadline.clone();
    with_retry_after.retry_after_ms = Some(5_000);
    for locale in [Language::English, Language::SimplifiedChinese] {
        assert_eq!(
            locale.cleanup_failure_message(&with_retry_after, ReceiveCleanupScope::Runtime),
            locale.cleanup_failure_message(&shared_deadline, ReceiveCleanupScope::Runtime)
        );
        assert_ne!(
            locale.cleanup_failure_message(&with_retry_after, ReceiveCleanupScope::Output),
            locale.cleanup_failure_message(&shared_deadline, ReceiveCleanupScope::Output)
        );
    }

    // Empty raw messages still produce localized scope-specific fallback copy.
    let blank = Failure::new("receive_cleanup_failed", "   ");
    for locale in [Language::English, Language::SimplifiedChinese] {
        let blank_output = locale.cleanup_failure_message(&blank, ReceiveCleanupScope::Output);
        let blank_runtime = locale.cleanup_failure_message(&blank, ReceiveCleanupScope::Runtime);
        assert_ne!(blank_output, "");
        assert_ne!(blank_runtime, "");
        assert_ne!(blank_output, blank_runtime);
    }
}
