use super::Language;
use crate::{feedback::ErrorMessage, live::SubmissionError, localization::Text};
use windshare_activation::SelectionUrlError;
use windshare_host::Failure;

#[test]
fn selection_url_errors_localize_for_english_and_simplified_chinese() {
    for error in [
        SelectionUrlError::Empty,
        SelectionUrlError::TooManyItems,
        SelectionUrlError::NonLocal,
        SelectionUrlError::Malformed,
    ] {
        let en = Language::English.selection_url_error(error);
        let zh = Language::SimplifiedChinese.selection_url_error(error);
        assert_ne!(en, "");
        assert_ne!(zh, "");
        assert_ne!(en, zh);
    }

    // TooManyItems must share the single canonical selection-too-large copy with host failures.
    let host_too_large = Failure::new(Failure::CODE_SHARE_SELECTION_TOO_LARGE, "raw");
    for language in [Language::English, Language::SimplifiedChinese] {
        assert_eq!(
            language.selection_url_error(SelectionUrlError::TooManyItems),
            language.failure_message(&host_too_large),
        );
    }
}

#[test]
fn submission_and_error_messages_localize_and_preserve_raw_rejections() {
    for error in [
        SubmissionError::Starting,
        SubmissionError::Closing,
        SubmissionError::TooManyRequests,
    ] {
        let en = Language::English.submission_error(&error);
        let zh = Language::SimplifiedChinese.submission_error(&error);
        assert_ne!(en, "");
        assert_ne!(zh, "");
        assert_ne!(en, zh);
        assert_eq!(
            Language::English.error_message(&ErrorMessage::Submission(error.clone())),
            en
        );
        assert_eq!(
            Language::SimplifiedChinese.error_message(&ErrorMessage::Submission(error)),
            zh
        );
    }

    let rejected = SubmissionError::Rejected("Share limit reached".into());
    assert_eq!(
        Language::English.submission_error(&rejected),
        "Share limit reached"
    );
    assert_eq!(
        Language::SimplifiedChinese.submission_error(&rejected),
        "Share limit reached"
    );

    let text_error = ErrorMessage::Text(Text::DownloadFolderInvalidPath);
    assert_ne!(
        Language::English.error_message(&text_error),
        Language::SimplifiedChinese.error_message(&text_error),
    );
    assert_eq!(
        Language::SimplifiedChinese.error_message(&ErrorMessage::Raw("picker failed".into())),
        "picker failed"
    );
}
