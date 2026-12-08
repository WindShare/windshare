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
