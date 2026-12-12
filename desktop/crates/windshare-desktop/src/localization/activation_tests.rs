use super::Language;
use crate::{feedback::ErrorMessage, live::SubmissionError, localization::Text};
use windshare_activation::{IntentValidationError, macos::SelectionUrlError};
use windshare_host::{AdmissionError, RepeatError, SelectionError};

#[test]
fn selection_url_and_intent_validation_errors_localize_and_share_canonical_too_large_copy() {
    for error in [
        SelectionUrlError::Empty,
        SelectionUrlError::TooManyItems,
        SelectionUrlError::NonLocal,
        SelectionUrlError::Unresolvable,
        SelectionUrlError::Malformed,
    ] {
        let en = Language::English.selection_url_error(error);
        let zh = Language::SimplifiedChinese.selection_url_error(error);
        assert_ne!(en, "");
        assert_ne!(zh, "");
        assert_ne!(en, zh);
    }

    for error in [
        IntentValidationError::Empty,
        IntentValidationError::TooManyRoots,
        IntentValidationError::RelativePath,
    ] {
        let en = Language::English.intent_validation_error(error);
        let zh = Language::SimplifiedChinese.intent_validation_error(error);
        assert_ne!(en, "");
        assert_ne!(zh, "");
        assert_ne!(en, zh);
        assert_eq!(
            Language::English.error_message(&ErrorMessage::IntentValidation(error)),
            en
        );
        assert_eq!(
            Language::SimplifiedChinese.error_message(&ErrorMessage::IntentValidation(error)),
            zh
        );
    }

    for language in [Language::English, Language::SimplifiedChinese] {
        let canonical = language.admission_error(AdmissionError::InvalidSelection(
            SelectionError::RequestTooLarge,
        ));
        assert_eq!(
            language.selection_url_error(SelectionUrlError::TooManyItems),
            canonical
        );
        let too_many = SelectionError::Intent(IntentValidationError::TooManyRoots);
        assert_eq!(
            language.admission_error(AdmissionError::InvalidSelection(too_many)),
            canonical
        );
    }
}

#[test]
fn admission_repeat_and_submission_errors_localize_for_english_and_simplified_chinese() {
    for error in [
        SubmissionError::Starting,
        SubmissionError::ApplicationClosing,
        SubmissionError::TooManyRequests,
    ] {
        let en = Language::English.submission_error(error);
        let zh = Language::SimplifiedChinese.submission_error(error);
        assert_ne!(en, "");
        assert_ne!(zh, "");
        assert_ne!(en, zh);
        assert_eq!(
            Language::English.error_message(&ErrorMessage::Submission(error)),
            en
        );
        assert_eq!(
            Language::SimplifiedChinese.error_message(&ErrorMessage::Submission(error)),
            zh
        );
    }

    for cause in [
        AdmissionError::Closing,
        AdmissionError::HostClosed,
        AdmissionError::IntentConflict,
        AdmissionError::ShareLimitReached,
        AdmissionError::InvalidSelection(SelectionError::RequestTooLarge),
        AdmissionError::InvalidSelection(SelectionError::NonUnicodePath),
    ] {
        let submission = ErrorMessage::Submission(SubmissionError::Admission(cause));
        let repeat = ErrorMessage::Repeat(RepeatError::Admission(cause));
        assert_ne!(
            Language::English.admission_error(cause),
            Language::SimplifiedChinese.admission_error(cause)
        );
        for language in [Language::English, Language::SimplifiedChinese] {
            let expected = language.admission_error(cause);
            assert_ne!(expected, "");
            assert_eq!(language.error_message(&submission), expected);
            assert_eq!(language.error_message(&repeat), expected);
        }
    }

    let missing = RepeatError::SourceNotFound;
    assert_ne!(
        Language::English.repeat_error(missing),
        Language::SimplifiedChinese.repeat_error(missing)
    );
    for language in [Language::English, Language::SimplifiedChinese] {
        let expected = language.repeat_error(missing);
        assert_ne!(expected, "");
        assert_eq!(
            language.error_message(&ErrorMessage::Repeat(missing)),
            expected
        );
        assert_eq!(
            language.submission_error(SubmissionError::ApplicationClosing),
            language.admission_error(AdmissionError::Closing)
        );
    }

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
