use super::Language;
use windshare_host::{Failure, ReceivePageError};

#[test]
fn host_failure_codes_localize_in_english_and_chinese() {
    for code in [
        "receive_requires_attention",
        "receive_needs_new_link",
        "share_stopped",
        Failure::CODE_SHARE_SELECTION_TOO_LARGE,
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
            let cleanup_msg = locale.cleanup_failure_message(&cleanup_err);
            let discard_msg = locale.failure_message(&discard_err);
            let secondary = locale.secondary_cleanup_failure_message(&cleanup_err);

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

    // Runtime connection teardown failures stay localized, distinct from local
    // cleanup timeouts, and do not gain the local-cleanup secondary prefix.
    let mut local_deadline = Failure::new("receive_cleanup_failed", "context deadline exceeded");
    local_deadline.engine_code = Some("deadline".into());
    let mut teardown_deadline =
        Failure::new("receive_teardown_failed", "context deadline exceeded");
    teardown_deadline.engine_code = Some("deadline".into());

    let teardown_en = Language::English.cleanup_failure_message(&teardown_deadline);
    let teardown_zh = Language::SimplifiedChinese.cleanup_failure_message(&teardown_deadline);
    assert_ne!(teardown_en, "");
    assert_ne!(teardown_zh, "");
    assert_ne!(teardown_en, teardown_zh);
    for locale in [Language::English, Language::SimplifiedChinese] {
        let local_msg = locale.cleanup_failure_message(&local_deadline);
        let teardown_msg = locale.cleanup_failure_message(&teardown_deadline);
        assert_ne!(teardown_msg, local_msg);
        assert_eq!(
            locale.secondary_cleanup_failure_message(&teardown_deadline),
            teardown_msg
        );
    }

    // Empty raw messages still produce localized cleanup fallback copy.
    let blank = Failure::new("receive_cleanup_failed", "   ");
    assert_ne!(Language::English.cleanup_failure_message(&blank), "");
    assert_ne!(
        Language::SimplifiedChinese.cleanup_failure_message(&blank),
        ""
    );
}
