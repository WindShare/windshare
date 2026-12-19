use super::{
    ACTION_TOAST_DURATION_SECS, ErrorAlert, ErrorMessage, ErrorScope, ShellFeedback,
    TOAST_DURATION_SECS, ToastAction,
};
use crate::{
    live::{ActivationError, SubmissionError},
    localization::{Language, Text},
    model::{Action, Page},
};
use std::time::Duration;
use windshare_activation::{IntentValidationError, macos::SelectionUrlError};
use windshare_host::{AdmissionError, RepeatError};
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
            Some(ToastAction::Dispatch(
                Text::ShareAgain,
                Icon::Refresh,
                Action::ShareAgain(1),
            )),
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
fn muted_completions_cannot_retarget_a_visible_download_or_revive_a_cleared_one() {
    let mut feedback = ShellFeedback::default();
    let complete = |feedback: &mut ShellFeedback, target: &str, enabled| {
        feedback.show_toast(
            Text::DownloadCompletedToast,
            Some(ToastAction::RevealReceived(target.into())),
            enabled,
        )
    };

    let (first_id, _) = complete(&mut feedback, "first", true).unwrap();
    assert!(complete(&mut feedback, "muted", false).is_none());
    let first = feedback.toast().expect("first completion is still visible");
    assert_eq!(first.id, first_id);

    let (next_id, _) = complete(&mut feedback, "next", true).unwrap();
    assert!(!feedback.expire_toast(first_id));
    let next = feedback.toast().expect("new completion replaced the first");
    assert_eq!(next.id, next_id);
    for (toast, expected) in [(first, "first"), (next, "next")] {
        let Some(ToastAction::RevealReceived(target)) = toast.action else {
            panic!("missing download target");
        };
        assert_eq!(&*target, expected);
    }

    assert!(feedback.clear_toast());
    assert!(complete(&mut feedback, "silent", false).is_none());
    assert!(feedback.toast().is_none());
}

#[test]
fn error_alert_coexists_with_toast_and_guards_stale_dismissal() {
    let mut feedback = ShellFeedback::default();

    assert_eq!(feedback.show_error(ErrorScope::Share, "   "), None);
    assert_eq!(
        feedback.show_error(ErrorScope::Share, ErrorMessage::Raw("  ".into())),
        None
    );
    assert!(feedback.is_empty());

    let first_error = feedback
        .show_error(ErrorScope::Share, "Not a local file")
        .expect("non-empty error");
    assert_eq!(
        feedback.local_error(),
        Some(&ErrorAlert {
            id: first_error,
            scope: ErrorScope::Share,
            message: ErrorMessage::Raw("Not a local file".into()),
        })
    );

    // Optional completion notifications remain independent of active errors:
    // muted toasts do not hide errors, and expiring toasts leave errors intact.
    assert_eq!(feedback.show_toast(Text::LinkCopied, None, false), None);
    assert_eq!(
        feedback.local_error().map(|alert| alert.id),
        Some(first_error)
    );

    let (toast_id, _) = feedback
        .show_toast(Text::DownloadCompletedToast, None, true)
        .expect("toast alongside error");
    assert_eq!(
        feedback.local_error().map(|alert| alert.id),
        Some(first_error)
    );
    assert!(feedback.expire_toast(toast_id));
    assert_eq!(
        feedback.local_error().map(|alert| alert.id),
        Some(first_error)
    );

    let second_error = feedback
        .show_error(ErrorScope::Share, "Too many selected paths")
        .expect("replacement error");
    assert!(second_error > first_error);
    assert!(!feedback.dismiss_error(first_error));
    assert_eq!(
        feedback.local_error(),
        Some(&ErrorAlert {
            id: second_error,
            scope: ErrorScope::Share,
            message: ErrorMessage::Raw("Too many selected paths".into()),
        })
    );

    assert!(feedback.dismiss_error(second_error));
    assert!(!feedback.dismiss_error(second_error));
    assert!(feedback.is_empty());

    let escape_error = feedback
        .show_error(ErrorScope::Share, "Share limit reached")
        .expect("error for escape dismissal");
    assert_eq!(feedback.dismiss_active_error(), Some(escape_error));
    assert_eq!(feedback.dismiss_active_error(), None);
    assert!(feedback.is_empty());
}

#[test]
fn scoped_error_cleanup_only_clears_matching_workflow() {
    let mut feedback = ShellFeedback::default();

    let share_error = feedback
        .show_error(ErrorScope::Share, "Share limit reached")
        .expect("share error");
    assert_eq!(
        feedback.clear_error_for(ErrorScope::DownloadDirectory),
        None
    );
    assert_eq!(
        feedback.local_error().map(|alert| alert.id),
        Some(share_error)
    );
    assert_eq!(
        feedback.clear_error_for(ErrorScope::Share),
        Some(share_error)
    );
    assert!(feedback.is_empty());

    let folder_error = feedback
        .show_error(
            ErrorScope::DownloadDirectory,
            Text::DownloadFolderInvalidPath,
        )
        .expect("download directory error");
    assert_eq!(feedback.clear_error_for(ErrorScope::Share), None);
    assert_eq!(
        feedback.local_error().map(|alert| alert.id),
        Some(folder_error)
    );
    assert_eq!(
        feedback.clear_error_for(ErrorScope::DownloadDirectory),
        Some(folder_error)
    );
    assert!(feedback.is_empty());
}

#[test]
fn navigation_cleanup_preserves_same_page_and_related_repair_routes() {
    let mut feedback = ShellFeedback::default();

    // Share rejections survive re-selecting the current page, and clear once the
    // user navigates to a different workspace page.
    let share_error = feedback
        .show_error(ErrorScope::Share, "Not a local file")
        .expect("share error");
    assert_eq!(
        feedback.clear_error_on_navigate(Page::SuperShare, Page::SuperShare),
        None
    );
    assert_eq!(
        feedback.local_error().map(|alert| alert.id),
        Some(share_error)
    );
    assert_eq!(
        feedback.clear_error_on_navigate(Page::SuperShare, Page::Share),
        Some((share_error, ErrorScope::Share))
    );
    assert!(feedback.is_empty());

    // Download-folder rejections survive moving between Receive and Settings so
    // the user can inspect or reset the folder without losing the error reason,
    // while navigating to unrelated pages clears the stale alert.
    let folder_error = feedback
        .show_error(
            ErrorScope::DownloadDirectory,
            Text::DownloadFolderInvalidPath,
        )
        .expect("download directory error");
    assert_eq!(
        feedback.clear_error_on_navigate(Page::Receive, Page::Settings),
        None
    );
    assert_eq!(
        feedback.clear_error_on_navigate(Page::Settings, Page::Receive),
        None
    );
    assert_eq!(
        feedback.local_error().map(|alert| alert.id),
        Some(folder_error)
    );
    assert_eq!(
        feedback.clear_error_on_navigate(Page::Settings, Page::Shares),
        Some((folder_error, ErrorScope::DownloadDirectory))
    );
    assert!(feedback.is_empty());

    for (scope, message, from, to) in [
        (
            ErrorScope::ClipboardPaste,
            Text::ClipboardEmpty,
            Page::Receive,
            Page::Settings,
        ),
        (
            ErrorScope::OpenDownloadDirectory,
            Text::SavedFolderUnavailable,
            Page::Settings,
            Page::Receive,
        ),
        (
            ErrorScope::RevealReceivedOutput,
            Text::SavedFolderUnavailable,
            Page::Transfers,
            Page::Receive,
        ),
        (
            ErrorScope::OpenLogDirectory,
            Text::LogFolderUnavailable,
            Page::Settings,
            Page::Receive,
        ),
    ] {
        let id = feedback.show_error(scope, message).expect("action error");
        assert_eq!(feedback.clear_error_on_navigate(from, from), None);
        assert_eq!(
            feedback.clear_error_on_navigate(from, to),
            Some((id, scope))
        );
        assert!(feedback.is_empty());
    }
}

#[test]
fn recovery_is_independent_of_shared_or_changed_error_messages() {
    let mut feedback = ShellFeedback::default();
    let operations = [
        (ErrorScope::ClipboardPaste, Text::ClipboardEmpty),
        (ErrorScope::OpenLogDirectory, Text::LogFolderUnavailable),
        (
            ErrorScope::OpenDownloadDirectory,
            Text::SavedFolderUnavailable,
        ),
        (
            ErrorScope::RevealReceivedOutput,
            Text::SavedFolderUnavailable,
        ),
    ];
    for (scope, message) in operations {
        let id = feedback.show_error(scope, message).expect("action error");
        for (other, _) in operations {
            if scope != other {
                assert_eq!(feedback.clear_error_for(other), None);
            }
        }
        assert_eq!(
            feedback.clear_error_for(ErrorScope::DownloadDirectory),
            None
        );
        assert_eq!(feedback.clear_error_for(scope), Some(id));
    }

    let id = feedback
        .show_error(ErrorScope::ClipboardPaste, "Clipboard access denied")
        .expect("another paste failure");
    assert_eq!(
        feedback.clear_error_for(ErrorScope::ClipboardPaste),
        Some(id)
    );
    assert!(feedback.is_empty());
}

#[test]
fn typed_error_alerts_render_in_active_language() {
    let mut feedback = ShellFeedback::default();
    for (scope, message) in [
        (
            ErrorScope::Share,
            ErrorMessage::from(ActivationError::SelectionUrl(SelectionUrlError::NonLocal)),
        ),
        (
            ErrorScope::Share,
            ErrorMessage::from(IntentValidationError::TooManyRoots),
        ),
        (
            ErrorScope::Share,
            ErrorMessage::from(SubmissionError::TooManyRequests),
        ),
        (
            ErrorScope::Share,
            ErrorMessage::from(SubmissionError::Admission(
                AdmissionError::ShareLimitReached,
            )),
        ),
        (
            ErrorScope::Share,
            ErrorMessage::from(RepeatError::SourceNotFound),
        ),
        (
            ErrorScope::Share,
            ErrorMessage::from(RepeatError::Admission(AdmissionError::HostClosed)),
        ),
        (
            ErrorScope::DownloadDirectory,
            ErrorMessage::from(Text::DownloadFolderInvalidPath),
        ),
        (
            ErrorScope::OpenLogDirectory,
            ErrorMessage::from(Text::LogFolderUnavailable),
        ),
        (
            ErrorScope::OpenDownloadDirectory,
            ErrorMessage::from(Text::SavedFolderUnavailable),
        ),
        (
            ErrorScope::RevealReceivedOutput,
            ErrorMessage::from(Text::SavedFolderUnavailable),
        ),
        (
            ErrorScope::ClipboardPaste,
            ErrorMessage::from(Text::ClipboardEmpty),
        ),
    ] {
        assert!(feedback.show_error(scope, message.clone()).is_some());
        let alert = feedback.local_error().expect("active alert");
        assert_eq!(alert.scope, scope);
        assert_eq!(alert.message, message);
        assert_ne!(
            Language::English.error_message(&alert.message),
            Language::SimplifiedChinese.error_message(&alert.message),
        );
    }
}
