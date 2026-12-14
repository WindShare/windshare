use rustix::{
    event::kqueue::{Event, EventFilter, EventFlags, ProcessEvents, kevent, kqueue},
    io::Errno,
    process::Pid,
};
use std::{mem::MaybeUninit, os::fd::OwnedFd, ptr, time::Duration};

/// A kernel subscription stays bound to the original process across PID reuse.
/// Polling `AppKit` properties instead would require advancing the GUI run loop
/// from inside a synchronous CLI handoff.
pub(super) enum ExitWatch {
    Watching { pid: Pid, queue: OwnedFd },
    Exited,
    Unavailable,
}

impl ExitWatch {
    pub(super) fn attach(raw_pid: libc::pid_t) -> Self {
        // NSRunningApplication returns -1 for applications without a PID.
        let Some(pid) = Pid::from_raw(raw_pid.max(0)) else {
            tracing::warn!(event = "activation.macos_missing_launch_pid", raw_pid);
            return Self::Unavailable;
        };
        match subscribe(pid) {
            Ok(queue) => Self::Watching { pid, queue },
            // A short-lived process can disappear before the completion runs.
            Err(Errno::SRCH) => Self::Exited,
            Err(error) => Self::unavailable(pid, error),
        }
    }

    pub(super) fn exited(&mut self) -> bool {
        if let Self::Watching { pid, queue } = self {
            match poll_exit(queue, *pid) {
                Ok(true) => *self = Self::Exited,
                Ok(false) | Err(Errno::INTR) => return false,
                Err(error) => *self = Self::unavailable(*pid, error),
            }
        }
        matches!(self, Self::Exited)
    }

    fn unavailable(pid: Pid, error: Errno) -> Self {
        // Losing observation is not proof of an exit. IPC and its original
        // deadline remain authoritative even when process access is denied.
        tracing::warn!(
            event = "activation.macos_exit_watch_unavailable",
            pid = pid.as_raw_pid(),
            %error
        );
        Self::Unavailable
    }
}

fn subscribe(pid: Pid) -> rustix::io::Result<OwnedFd> {
    let queue = kqueue()?;
    let event = Event::new(
        EventFilter::Proc {
            pid,
            flags: ProcessEvents::EXIT,
        },
        EventFlags::ADD | EventFlags::ONESHOT,
        ptr::null_mut(),
    );
    // SAFETY: The sole filter refers to a process, never a borrowed descriptor.
    // An empty output list makes registration failures surface as errno.
    unsafe {
        kevent(
            &queue,
            &[event],
            &mut [] as &mut [Event],
            Some(Duration::ZERO),
        )?
    };
    Ok(queue)
}

fn poll_exit(queue: &OwnedFd, pid: Pid) -> rustix::io::Result<bool> {
    let mut buffer = [MaybeUninit::<Event>::uninit()];
    // SAFETY: No filters are added and the queue owns only a process subscription.
    let (events, _) = unsafe { kevent(queue, &[], &mut buffer, Some(Duration::ZERO))? };
    Ok(events.iter().any(|event| {
        !event.flags().contains(EventFlags::ERROR)
            && matches!(event.filter(), EventFilter::Proc { pid: target, flags }
                if target == pid && flags.contains(ProcessEvents::EXIT))
    }))
}
