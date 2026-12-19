use super::*;

#[test]
fn unknown_outer_error_keeps_its_guidance_without_a_preference_read() {
    let error = std::io::Error::other(IntentValidationError::Empty);
    assert_eq!(localize_with(&error, || unreachable!()), None);
}

#[test]
fn startup_distinguishes_item_count_from_encoded_size() {
    let count = IntentValidationError::TooManyRoots;
    let size = EncodeError::TooLarge {
        bytes: windshare_activation::protocol::MAX_MESSAGE_BYTES + 1,
    };
    for language in [Language::English, Language::SimplifiedChinese] {
        let count_message = localize_with(&count, || language).unwrap();
        let size_message = localize_with(&size, || language).unwrap();
        assert!(count_message.contains(&MAX_SELECTED_ROOTS.to_string()));
        assert_ne!(count_message, size_message);
        for reason in [
            IntentValidationError::Empty,
            IntentValidationError::RelativePath,
        ] {
            assert_eq!(
                localize_with(&reason, || language).unwrap(),
                language.intent_validation_error(reason)
            );
        }
    }
}

#[cfg(windows)]
#[test]
fn windows_recovery_actions_remain_distinct_in_both_languages() {
    let reasons = [
        AcquisitionError::SaveLocally,
        AcquisitionError::CloudPlaceholder,
        AcquisitionError::SourceTimeout,
    ];
    let mut translated = std::collections::HashSet::new();
    for reason in reasons {
        let english = localize_with(&reason, || Language::English).unwrap();
        let chinese = localize_with(&reason, || Language::SimplifiedChinese).unwrap();
        assert_eq!(english, reason.to_string());
        assert_ne!(chinese, english);
        assert!(translated.insert(chinese));
    }
}
