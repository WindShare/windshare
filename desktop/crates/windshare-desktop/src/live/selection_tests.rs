use super::{PickerSlot, save_directory_still_current, share_selection_still_current};
use std::sync::{Arc, Mutex};

struct TrackedHandle {
    id: usize,
    dropped: Arc<Mutex<Vec<usize>>>,
}

impl TrackedHandle {
    fn new(id: usize, dropped: &Arc<Mutex<Vec<usize>>>) -> Self {
        Self {
            id,
            dropped: Arc::clone(dropped),
        }
    }
}

impl Drop for TrackedHandle {
    fn drop(&mut self) {
        self.dropped.lock().expect("drop log").push(self.id);
    }
}

#[test]
fn open_retains_handle_blocks_reentry_and_releases_on_finish() {
    let dropped = Arc::new(Mutex::new(Vec::new()));
    let mut slot = PickerSlot::new();

    let (token, payload) = slot
        .open(|| Ok::<_, &str>((TrackedHandle::new(1, &dropped), "first")))
        .expect("open first")
        .expect("slot idle");
    assert_eq!(payload, "first");
    assert!(slot.is_active());
    assert!(dropped.lock().expect("drop log").is_empty());

    let mut called_while_active = false;
    let duplicate = slot
        .open(|| {
            called_while_active = true;
            Ok::<_, &str>((TrackedHandle::new(2, &dropped), "second"))
        })
        .expect("duplicate attempt");
    assert!(duplicate.is_none());
    assert!(!called_while_active);
    assert!(dropped.lock().expect("drop log").is_empty());

    assert!(slot.finish(token));
    assert!(!slot.is_active());
    assert_eq!(*dropped.lock().expect("drop log"), vec![1]);
}

#[test]
fn failed_open_keeps_slot_idle() {
    let mut slot = PickerSlot::<TrackedHandle>::new();

    let error = slot
        .open(|| Err::<(TrackedHandle, ()), _>("boom"))
        .expect_err("propagate start failure");
    assert_eq!(error, "boom");
    assert!(!slot.is_active());
}

#[test]
fn stale_completion_after_preemption_does_not_drop_new_picker() {
    let dropped = Arc::new(Mutex::new(Vec::new()));
    let mut slot = PickerSlot::new();

    let (token_1, ()) = slot
        .open(|| Ok::<_, &str>((TrackedHandle::new(1, &dropped), ())))
        .expect("open first")
        .expect("slot idle");

    assert_eq!(slot.cancel(), Some(token_1));
    assert!(!slot.is_active());
    assert_eq!(*dropped.lock().expect("drop log"), vec![1]);

    let (token_2, ()) = slot
        .open(|| Ok::<_, &str>((TrackedHandle::new(2, &dropped), ())))
        .expect("open second")
        .expect("slot idle after cancel");
    assert_ne!(token_1, token_2);

    // Late completion of the cancelled picker must neither clear nor drop picker_2.
    assert!(!slot.finish(token_1));
    assert!(slot.is_active());
    assert_eq!(*dropped.lock().expect("drop log"), vec![1]);

    assert!(slot.finish(token_2));
    assert!(!slot.is_active());
    assert_eq!(*dropped.lock().expect("drop log"), vec![1, 2]);
}

#[test]
fn stale_completion_without_replacement_is_rejected() {
    let dropped = Arc::new(Mutex::new(Vec::new()));
    let mut slot = PickerSlot::new();

    let (token_1, ()) = slot
        .open(|| Ok::<_, &str>((TrackedHandle::new(1, &dropped), ())))
        .expect("open first")
        .expect("slot idle");
    assert_eq!(slot.cancel(), Some(token_1));
    assert_eq!(slot.cancel(), None);
    assert!(!slot.finish(token_1));
    assert!(!slot.is_active());
}

#[test]
fn dropping_slot_cancels_active_handle() {
    let dropped = Arc::new(Mutex::new(Vec::new()));
    {
        let mut slot = PickerSlot::new();
        let _ = slot
            .open(|| Ok::<_, &str>((TrackedHandle::new(7, &dropped), ())))
            .expect("open");
        assert!(dropped.lock().expect("drop log").is_empty());
    }
    assert_eq!(*dropped.lock().expect("drop log"), vec![7]);
}

#[test]
fn completion_gates_match_share_and_save_directory_semantics() {
    assert!(share_selection_still_current(3, 3, 5, 5));
    assert!(!share_selection_still_current(3, 4, 5, 5));
    assert!(!share_selection_still_current(3, 3, 5, 6));

    assert!(save_directory_still_current(Some(3), 3));
    assert!(!save_directory_still_current(Some(3), 4));
    assert!(save_directory_still_current(None, 0));
    assert!(save_directory_still_current(None, 9));
}
