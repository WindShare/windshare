use super::ffi::{ChildWatchSymbols, GPid, symbols};
use std::{
    ffi::{c_int, c_uint, c_void},
    io::Write,
    panic::catch_unwind,
    sync::{Mutex, MutexGuard, PoisonError},
};
use windshare_activation::linux::notify;

#[cfg(test)]
#[path = "dialog_tests.rs"]
mod tests;

static PENDING: Mutex<Vec<(GPid, c_uint)>> = Mutex::new(Vec::new());

fn pending() -> MutexGuard<'static, Vec<(GPid, c_uint)>> {
    // The list only contains complete registrations. A previous panic must not
    // prevent GLib from taking ownership of a new child or detaching old sources.
    PENDING.lock().unwrap_or_else(PoisonError::into_inner)
}

pub(super) fn show_failure(message: &str) {
    spawn_watched(symbols().and_then(|syms| syms.watch.as_ref()), || {
        // Linux returns a positive pid_t. Child::id exposes the same bits as u32.
        notify::spawn_failure_dialog(message).map(|child| child.id().cast_signed())
    });
}

fn spawn_watched(watch: Option<&ChildWatchSymbols>, spawn: impl FnOnce() -> Option<GPid>) {
    let Some(watch) = watch else {
        // The extension has no tracing subscriber and must not install one in Nautilus.
        let _ = writeln!(
            std::io::stderr(),
            "event=activation.notify_skipped reason=glib_child_watch_unavailable"
        );
        return;
    };
    let Some(pid) = spawn() else { return };

    // Keep helper lookup and process creation outside the lock. An immediate
    // exit can race registration on the GTK thread, so publish the ID under it.
    let mut watches = pending();
    // SAFETY: This is an unreaped direct child with no other waiter. GLib returns
    // a positive source ID and invokes this GChildWatchFunc once after reaping.
    let source = unsafe { (watch.child_watch_add)(pid, on_child_exit, std::ptr::null_mut()) };
    watches.push((pid, source));
}

unsafe extern "C" fn on_child_exit(pid: GPid, _status: c_int, _data: *mut c_void) {
    let _ = catch_unwind(|| {
        let mut watches = pending();
        if let Some(index) = watches.iter().position(|&(child, _)| child == pid) {
            watches.swap_remove(index);
        }
    });
}

pub(super) fn detach_pending() {
    if let Some(watch) = symbols().and_then(|syms| syms.watch.as_ref()) {
        detach(watch);
    }
}

fn detach(watch: &ChildWatchSymbols) {
    let sources = std::mem::take(&mut *pending());
    for (_, source) in sources {
        // SAFETY: Shutdown runs on the main thread after dispatch workers have
        // joined. Fired sources already removed themselves from the list.
        unsafe { (watch.source_remove)(source) };
    }
}
