use super::*;
use crate::EntrySource;

#[test]
fn ordinary_launch_only_requests_foreground() {
    let mut sent = Vec::new();
    forward(vec![], |request| {
        sent.push(request.clone());
        Ok(())
    })
    .unwrap();
    assert_eq!(sent, [Activation::ShowWindow]);
}

#[test]
fn rejected_selection_is_reported_without_activating_the_window() {
    let error = forward(vec![Err(SelectionUrlError::NonLocal)], |_| {
        panic!("a rejected selection cannot become a window request")
    })
    .unwrap_err();
    let cause: &dyn std::error::Error = error.as_ref();
    assert_eq!(
        cause.downcast_ref::<SelectionUrlError>(),
        Some(&SelectionUrlError::NonLocal)
    );
}

#[test]
fn missing_share_receipt_takes_priority_without_skipping_later_selections() {
    let selection = || {
        Ok(ShareIntent::new(
            EntrySource::FileManager,
            vec!["/one".into()],
        ))
    };
    let mut sent = 0;
    let error = forward(
        vec![Err(SelectionUrlError::NonLocal), selection(), selection()],
        |_| {
            sent += 1;
            if sent == 1 {
                return Err(MissingReceipt::Share.into());
            }
            Ok(())
        },
    )
    .unwrap_err();
    assert_eq!(sent, 2);
    assert_eq!(
        error.downcast_ref::<MissingReceipt>(),
        Some(&MissingReceipt::Share)
    );
}

#[test]
fn independent_selections_keep_their_ids_and_report_a_failed_handoff() {
    let first = ShareIntent::new(EntrySource::FileManager, vec!["/one".into(), "/two".into()]);
    let second = ShareIntent::new(EntrySource::FileManager, vec!["/three".into()]);
    let mut sent = Vec::new();
    let error = forward(vec![Ok(first.clone()), Ok(second.clone())], |request| {
        sent.push(request.clone());
        anyhow::ensure!(sent.len() != 1, "owner refused");
        Ok(())
    })
    .unwrap_err();
    assert_eq!(error.to_string(), "owner refused");
    assert_eq!(sent, [first, second].map(Activation::ShareSelection));
}
