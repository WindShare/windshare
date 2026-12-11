use super::{
    ACTION_TOAST_DURATION_SECS, ErrorAlert, ErrorMessage, ShellFeedback, TOAST_DURATION_SECS,
};
use crate::{
    live::{ActivationError, SubmissionError},
    localization::{Language, Text},
    model::Action,
};
use std::time::Duration;
use windshare_activation::SelectionUrlError;
use windshare_ui::Icon;

#[test]
fn toast_respects_notifications_setting_and_ignores_stale_expiry() {
    let mut feedback = ShellFeedback::default();
    assert!(feedback.is_empty());

    assert_eq!(feedback.show_toast(Text::LinkCopied, None, false), None);
    assert!(feedback.is_empty());

    let (first_id, first_duration) = feedback
        .show_toast(Text::LinkCopied, None, true)
        .expect("enabled toast");
    assert_eq!(first_duration, Duration::from_secs(TOAST_DURATION_SECS));
    assert!(!feedback.is_empty());
    assert_eq!(feedback.toast().map(|toast| toast.id), Some(first_id));

    let (second_id, second_duration) = feedback
        .show_toast(
            Text::SharingStoppedToast,
            Some((Text::ShareAgain, Icon::Refresh, Action::ShareAgain(1))),
            true,
        )
        .expect("action toast");
    assert!(second_id > first_id);
    assert_eq!(
        second_duration,
        Duration::from_secs(ACTION_TOAST_DURATION_SECS)
    );

    assert!(!feedback.expire_toast(first_id));
    assert_eq!(feedback.toast().map(|toast| toast.id), Some(second_id));

    assert!(feedback.expire_toast(second_id));
    assert!(feedback.toast().is_none());
    assert!(feedback.is_empty());
}

#[test]
fn error_alert_coexists_with_toast_and_guards_stale_dismissal() {
    let mut feedback = ShellFeedback::default();

    assert_eq!(feedback.show_error("   "), None);
    assert_eq!(
        feedback.show_error(SubmissionError::Rejected("  ".into())),
        None
    );
    assert!(feedback.is_empty());

    let first_error = feedback
        .show_error("Not a local file")
        .expect("non-empty error");
    assert_eq!(
        feedback.error(),
        Some(&ErrorAlert {
            id: first_error,
            message: ErrorMessage::Raw("Not a local file".into()),
        })
    );

    // Optional completion notifications remain independent of active errors:
    // muted toasts do not hide errors, and expiring toasts leave errors intact.
    assert_eq!(feedback.show_toast(Text::LinkCopied, None, false), None);
    assert_eq!(feedback.error().map(|alert| alert.id), Some(first_error));

    let (toast_id, _) = feedback
        .show_toast(Text::DownloadCompletedToast, None, true)
        .expect("toast alongside error");
    assert_eq!(feedback.error().map(|alert| alert.id), Some(first_error));
    assert!(feedback.expire_toast(toast_id));
    assert_eq!(feedback.error().map(|alert| alert.id), Some(first_error));

    let second_error = feedback
        .show_error("Too many selected paths")
        .expect("replacement error");
    assert!(second_error > first_error);
    assert!(!feedback.dismiss_error(first_error));
    assert_eq!(
        feedback.error(),
        Some(&ErrorAlert {
            id: second_error,
            message: ErrorMessage::Raw("Too many selected paths".into()),
        })
    );

    assert!(feedback.dismiss_error(second_error));
    assert!(!feedback.dismiss_error(second_error));
    assert!(feedback.is_empty());

    assert!(feedback.show_error("Share limit reached").is_some());
    assert!(feedback.clear_error());
    assert!(!feedback.clear_error());
    assert!(feedback.is_empty());
}

#[test]
fn clear_error_matching_only_removes_matching_error() {
    let mut feedback = ShellFeedback::default();
    assert!(!feedback.clear_error_matching(&ErrorMessage::from(Text::LogFolderUnavailable)));

    let id = feedback
        .show_error(Text::LogFolderUnavailable)
        .expect("log folder error");
    assert!(!feedback.clear_error_matching(&ErrorMessage::from(Text::SavedFolderUnavailable)));
    assert_eq!(feedback.error().map(|alert| alert.id), Some(id));

    assert!(feedback.clear_error_matching(&ErrorMessage::from(Text::LogFolderUnavailable)));
    assert!(feedback.is_empty());
}

#[test]
fn typed_error_alerts_render_in_active_language() {
    let mut feedback = ShellFeedback::default();
    for message in [
        ErrorMessage::from(ActivationError::SelectionUrl(SelectionUrlError::NonLocal)),
        ErrorMessage::from(SubmissionError::TooManyRequests),
        ErrorMessage::from(Text::DownloadFolderInvalidPath),
        ErrorMessage::from(Text::LogFolderUnavailable),
        ErrorMessage::from(Text::SavedFolderUnavailable),
        ErrorMessage::from(Text::ClipboardEmpty),
    ] {
        assert!(feedback.show_error(message.clone()).is_some());
        let alert = feedback.error().expect("active alert");
        assert_eq!(alert.message, message);
        assert_ne!(
            Language::English.error_message(&alert.message),
            Language::SimplifiedChinese.error_message(&alert.message),
        );
    }
}
