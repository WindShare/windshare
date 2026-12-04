use super::Language;
use windshare_host::Failure;

#[test]
fn host_failure_codes_localize_in_english_and_chinese() {
    for code in ["receive_requires_attention", "share_stopped"] {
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
