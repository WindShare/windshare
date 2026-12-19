use super::{ChildWatchSymbols, GPid, detach, spawn_watched};
use crate::linux::ffi::GChildWatchFunc;
use std::{
    cell::{Cell, RefCell},
    ffi::{c_int, c_uint, c_void},
};

#[test]
fn missing_watch_skips_spawn() {
    spawn_watched(None, || panic!("started a helper without a reaper"));
}

thread_local! {
    static LAST_WATCH: Cell<Option<(GPid, GChildWatchFunc)>> = const { Cell::new(None) };
    static DETACHED: RefCell<Vec<c_uint>> = const { RefCell::new(Vec::new()) };
}

fn source_id(pid: GPid) -> c_uint {
    // GLib source IDs and Linux PIDs belong to different namespaces.
    const SOURCE_BASE: c_uint = 100;
    SOURCE_BASE + pid.cast_unsigned()
}

unsafe extern "C" fn add(pid: GPid, callback: GChildWatchFunc, _: *mut c_void) -> c_uint {
    LAST_WATCH.set(Some((pid, callback)));
    source_id(pid)
}

unsafe extern "C" fn remove(source: c_uint) -> c_int {
    DETACHED.with_borrow_mut(|removed| removed.push(source));
    1
}

#[test]
fn shutdown_detaches_only_helpers_that_have_not_exited() {
    const OPEN: GPid = 41;
    const EXITED: GPid = 42;
    let watch = ChildWatchSymbols {
        child_watch_add: add,
        source_remove: remove,
    };
    spawn_watched(Some(&watch), || Some(OPEN));
    spawn_watched(Some(&watch), || Some(EXITED));
    let (pid, exited) = LAST_WATCH.take().expect("missing GLib child watch");
    assert_eq!(pid, EXITED);
    // SAFETY: Matches the one-shot callback registered for this child.
    unsafe { exited(pid, 0, std::ptr::null_mut()) };
    detach(&watch);
    detach(&watch);
    assert_eq!(DETACHED.take(), [source_id(OPEN)]);
}
