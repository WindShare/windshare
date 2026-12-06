use super::Language;
use windshare_host::Failure;

#[test]
fn host_failure_codes_localize_in_english_and_chinese() {
    for code in [
        "receive_requires_attention",
        "receive_needs_new_link",
        "share_stopped",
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
