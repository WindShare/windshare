//! Double-forked orphan process launching for Linux in-process file-manager extensions.
//!
//! Spawning via a short-lived intermediate process that immediately exits lets the
//! caller reap it synchronously in microseconds—leaving neither zombie children nor
//! long-lived reaper threads inside a host process such as GNOME Nautilus—while still:
//! - reporting the exact grandchild PID for `SO_PEERCRED` verification,
//! - pinning a kernel `pidfd` before the intermediate helper exits so termination can
//!   never signal a recycled PID after PID 1 reaps the orphan, and
//! - verifying `execve` via an `O_CLOEXEC` status pipe so exec failures return
//!   immediately instead of causing callers to blind-wait on timeouts.

use std::{
    ffi::{CString, OsString, c_char},
    io,
    os::{
        fd::{AsRawFd, FromRawFd, OwnedFd},
        unix::ffi::OsStrExt,
    },
    path::Path,
};

#[cfg(test)]
#[path = "process_tests.rs"]
mod tests;

const CHILD_EXEC_FAILED_EXIT: i32 = 127;
const PID_PAYLOAD_BYTES: usize = std::mem::size_of::<i32>();
const FD_SIZE_BYTES: usize = std::mem::size_of::<i32>();
const FD_SIZE_U32: u32 = {
    assert!(FD_SIZE_BYTES == 4);
    4
};
// `CMSG_SPACE(sizeof(int))` is 24 bytes on 64-bit Linux and 16 bytes on 32-bit Linux.
const CONTROL_BUFFER_SIZE: usize = 64;
const CONTROL_BUFFER_SIZE_U32: u32 = {
    assert!(CONTROL_BUFFER_SIZE == 64);
    64
};

/// Properly aligned stack storage for a single `SCM_RIGHTS` control message.
#[repr(C)]
union ControlBuffer {
    _align: libc::cmsghdr,
    bytes: [u8; CONTROL_BUFFER_SIZE],
}

/// Handle to a detached double-forked orphan process.
///
/// Dropping this handle only closes its `pidfd`; it does not signal the process.
pub(super) struct OrphanProcess {
    pid: u32,
    pidfd: Option<OwnedFd>,
}

impl OrphanProcess {
    pub(super) const fn pid(&self) -> u32 {
        self.pid
    }

    /// Sends `SIGKILL` to this exact orphan process if it is still alive.
    ///
    /// Uses `pidfd_send_signal` so an already-reaped orphan whose numeric PID has
    /// been recycled by the kernel returns `Ok(false)` (`ESRCH`) and can never
    /// signal an unrelated process. On kernels without `pidfd` support, returns
    /// `Ok(false)` rather than falling back to unsafe raw-PID `kill(2)`.
    pub(super) fn terminate(&self) -> io::Result<bool> {
        let Some(pidfd) = self.pidfd.as_ref() else {
            return Ok(false);
        };
        // SAFETY: `pidfd` is an owned Linux process descriptor pinned to this grandchild.
        let rc = unsafe {
            libc::syscall(
                libc::SYS_pidfd_send_signal,
                pidfd.as_raw_fd(),
                libc::SIGKILL,
                std::ptr::null::<libc::siginfo_t>(),
                0_u32,
            )
        };
        if rc == 0 {
            return Ok(true);
        }
        let error = io::Error::last_os_error();
        if matches!(error.raw_os_error(), Some(libc::ESRCH | libc::ENOSYS)) {
            return Ok(false);
        }
        Err(error)
    }
}

#[derive(Clone, Copy)]
struct IntermediateChannels {
    report_read: i32,
    report_write: i32,
    exec_read: i32,
    exec_write: i32,
}

/// Spawns `executable` detached from the caller's session and parent process,
/// returning an [`OrphanProcess`] handle only after `execve` succeeds and the
/// intermediate helper has been reaped.
pub(super) fn spawn_orphan(
    executable: &Path,
    args: &[&str],
    remove_env: &[&str],
) -> io::Result<OrphanProcess> {
    let program = path_cstring(executable)?;
    let argv_owned = build_argv(&program, args)?;
    let exec_argv = cstring_ptrs(&argv_owned);
    let env_owned = build_environment(remove_env);
    let envp = cstring_ptrs(&env_owned);

    let (report_read, report_write) = create_cloexec_socketpair()?;
    let (exec_read, exec_write) = create_cloexec_pipe()?;
    let channels = IntermediateChannels {
        report_read: report_read.as_raw_fd(),
        report_write: report_write.as_raw_fd(),
        exec_read: exec_read.as_raw_fd(),
        exec_write: exec_write.as_raw_fd(),
    };

    // SAFETY: Only async-signal-safe syscalls execute in the forked children; all
    // buffers (`program`, `exec_argv`, `envp`) were pre-allocated in the parent.
    let middle_pid = unsafe { libc::fork() };
    if middle_pid < 0 {
        return Err(io::Error::last_os_error());
    }
    if middle_pid == 0 {
        // SAFETY: Runs exclusively in the forked intermediate child before `_exit`.
        // Parent `OwnedFd` values never run `Drop` because `run_intermediate` diverges.
        unsafe { run_intermediate(channels, &program, &exec_argv, &envp) };
    }

    // Close child-owned write ends immediately so parent reads observe EOF promptly.
    drop(report_write);
    drop(exec_write);

    let report_result = recv_spawn_report(report_read.as_raw_fd());
    drop(report_read);
    wait_reap(middle_pid);

    let (grandchild, pidfd) = report_result?;
    let pid = decode_grandchild_pid(grandchild)?;
    read_exec_status(exec_read.as_raw_fd())?;
    drop(exec_read);
    Ok(OrphanProcess { pid, pidfd })
}

fn decode_grandchild_pid(grandchild: i32) -> io::Result<u32> {
    if grandchild < 0 {
        return Err(io::Error::from_raw_os_error(
            grandchild.checked_neg().unwrap_or(libc::EIO),
        ));
    }
    u32::try_from(grandchild)
        .ok()
        .filter(|&pid| pid > 0)
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "invalid orphan pid"))
}

fn create_cloexec_socketpair() -> io::Result<(OwnedFd, OwnedFd)> {
    let mut fds = [-1_i32; 2];
    // SAFETY: `fds` is a valid 2-element output buffer for `socketpair`.
    if unsafe {
        libc::socketpair(
            libc::AF_UNIX,
            libc::SOCK_SEQPACKET | libc::SOCK_CLOEXEC,
            0,
            fds.as_mut_ptr(),
        )
    } != 0
    {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: Both descriptors were freshly created by `socketpair`.
    Ok(unsafe { (OwnedFd::from_raw_fd(fds[0]), OwnedFd::from_raw_fd(fds[1])) })
}

fn create_cloexec_pipe() -> io::Result<(OwnedFd, OwnedFd)> {
    let mut fds = [-1_i32; 2];
    // SAFETY: `fds` is a valid 2-element output buffer for `pipe2`.
    if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC) } != 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: Both descriptors were freshly created by `pipe2`.
    Ok(unsafe { (OwnedFd::from_raw_fd(fds[0]), OwnedFd::from_raw_fd(fds[1])) })
}

/// # Safety
/// Must only be invoked inside the forked intermediate child. Calls strictly
/// async-signal-safe POSIX/Linux functions and never unwinds.
unsafe fn run_intermediate(
    channels: IntermediateChannels,
    program: &CString,
    argv: &[*const c_char],
    envp: &[*const c_char],
) -> ! {
    // SAFETY: Every syscall invoked here (`close`, `setsid`, `fork`, `pidfd_open`,
    // `sendmsg`, `fcntl`, `open`, `dup2`, `execve`, `write`, `_exit`) is
    // async-signal-safe and operates only on pre-allocated buffers and owned fds.
    unsafe {
        libc::close(channels.report_read);
        libc::close(channels.exec_read);
        let _ = libc::setsid();
        let grandchild = libc::fork();
        if grandchild < 0 {
            let err_code = raw_errno().checked_neg().unwrap_or(-libc::EIO);
            send_spawn_report(channels.report_write, err_code, -1);
            libc::close(channels.report_write);
            libc::close(channels.exec_write);
            libc::_exit(1);
        }
        if grandchild > 0 {
            // Pin a `pidfd` while this intermediate process is still the direct parent,
            // so PID 1 cannot reap or recycle `grandchild` before the fd is opened.
            let pidfd = open_pidfd(grandchild);
            send_spawn_report(channels.report_write, grandchild, pidfd);
            if pidfd >= 0 {
                libc::close(pidfd);
            }
            libc::close(channels.report_write);
            libc::close(channels.exec_write);
            libc::_exit(0);
        }
        // Grandchild: close parent report socket, protect exec-status fd, detach stdio, `execve`.
        libc::close(channels.report_write);
        let exec_write = ensure_fd_above_stdio(channels.exec_write);
        redirect_stdio_null();
        libc::execve(program.as_ptr(), argv.as_ptr(), envp.as_ptr());
        let exec_err = raw_errno();
        write_i32_raw(exec_write, exec_err);
        libc::close(exec_write);
        libc::_exit(CHILD_EXEC_FAILED_EXIT);
    }
}

/// # Safety
/// Must only be invoked in the intermediate process while `pid` is its direct child.
unsafe fn open_pidfd(pid: libc::pid_t) -> i32 {
    // SAFETY: Raw Linux syscall `pidfd_open(pid, 0)` is async-signal-safe and sets `O_CLOEXEC`.
    let fd = unsafe { libc::syscall(libc::SYS_pidfd_open, pid, 0_u32) };
    i32::try_from(fd).unwrap_or(-1)
}

/// Moves `fd` above `STDERR_FILENO` so `redirect_stdio_null` cannot overwrite it if
/// the host process happened to close stdin, stdout, or stderr.
///
/// # Safety
/// Must only be called in the forked grandchild with an open `O_CLOEXEC` descriptor.
unsafe fn ensure_fd_above_stdio(fd: i32) -> i32 {
    if fd > libc::STDERR_FILENO {
        return fd;
    }
    // SAFETY: `F_DUPFD_CLOEXEC` is async-signal-safe and preserves `O_CLOEXEC`.
    let moved = unsafe { libc::fcntl(fd, libc::F_DUPFD_CLOEXEC, libc::STDERR_FILENO + 1) };
    if moved < 0 {
        let err = raw_errno();
        // SAFETY: `fd` is still open and reports the error before immediate `_exit`.
        unsafe {
            write_i32_raw(fd, err);
            libc::close(fd);
            libc::_exit(CHILD_EXEC_FAILED_EXIT);
        }
    }
    // SAFETY: `fd` was duplicated to `moved` and is no longer needed.
    unsafe { libc::close(fd) };
    moved
}

unsafe fn redirect_stdio_null() {
    // SAFETY: `open`, `dup2`, and `close` are async-signal-safe and `/dev/null` is a static C string.
    unsafe {
        let dev_null = libc::open(c"/dev/null".as_ptr(), libc::O_RDWR);
        if dev_null >= 0 {
            let _ = libc::dup2(dev_null, libc::STDIN_FILENO);
            let _ = libc::dup2(dev_null, libc::STDOUT_FILENO);
            let _ = libc::dup2(dev_null, libc::STDERR_FILENO);
            if dev_null > libc::STDERR_FILENO {
                libc::close(dev_null);
            }
        }
    }
}

/// # Safety
/// Must only be invoked inside the forked intermediate child with an open Unix socket.
unsafe fn send_spawn_report(sock: i32, value: i32, pidfd: i32) {
    let mut payload = value.to_ne_bytes();
    let mut iov = libc::iovec {
        iov_base: payload.as_mut_ptr().cast::<libc::c_void>(),
        iov_len: payload.len(),
    };
    let mut control = ControlBuffer {
        bytes: [0_u8; CONTROL_BUFFER_SIZE],
    };
    // SAFETY: Zeroed `msghdr` is valid on Linux before populating POSIX fields.
    let mut msg: libc::msghdr = unsafe { std::mem::zeroed() };
    msg.msg_iov = &raw mut iov;
    msg.msg_iovlen = 1;

    // SAFETY: `msg` and `control` are aligned stack buffers valid for this `sendmsg`.
    let attached_fd = unsafe { attach_pidfd_control(&mut msg, &mut control, pidfd) };
    // SAFETY: `sock` is an open Unix socketpair descriptor and `msg` is initialized.
    if unsafe { sendmsg_retry(sock, &raw const msg) } < 0 && attached_fd {
        // Retry without ancillary data if FD passing is blocked by a sandbox so
        // spawning still reports the grandchild PID cleanly.
        msg.msg_control = std::ptr::null_mut();
        msg.msg_controllen = 0;
        // SAFETY: `sock` and `msg` remain valid for a plain payload retry.
        let _ = unsafe { sendmsg_retry(sock, &raw const msg) };
    }
}

/// # Safety
/// `msg` and `control` must remain pinned in place for the subsequent `sendmsg` call.
unsafe fn attach_pidfd_control(
    msg: &mut libc::msghdr,
    control: &mut ControlBuffer,
    pidfd: i32,
) -> bool {
    if pidfd < 0 {
        return false;
    }
    // SAFETY: `CMSG_SPACE` and `CMSG_LEN` perform pure size calculations.
    let (space, len) = unsafe { (libc::CMSG_SPACE(FD_SIZE_U32), libc::CMSG_LEN(FD_SIZE_U32)) };
    let Ok(space_usize) = usize::try_from(space) else {
        return false;
    };
    if space_usize > CONTROL_BUFFER_SIZE {
        return false;
    }
    // SAFETY: `control.bytes` is aligned to `cmsghdr` via the union.
    msg.msg_control = unsafe { control.bytes.as_mut_ptr() }.cast::<libc::c_void>();
    msg.msg_controllen = cmsg_len_from_u32(space);
    // SAFETY: `msg_control` and `msg_controllen` describe `control`.
    let cmsg = unsafe { libc::CMSG_FIRSTHDR(msg) };
    if cmsg.is_null() {
        msg.msg_control = std::ptr::null_mut();
        msg.msg_controllen = 0;
        return false;
    }
    // SAFETY: `cmsg` points into `control`, which holds at least `CMSG_SPACE(sizeof(int))`.
    unsafe {
        (*cmsg).cmsg_level = libc::SOL_SOCKET;
        (*cmsg).cmsg_type = libc::SCM_RIGHTS;
        (*cmsg).cmsg_len = cmsg_len_from_u32(len);
        std::ptr::copy_nonoverlapping(
            (&raw const pidfd).cast::<u8>(),
            libc::CMSG_DATA(cmsg),
            FD_SIZE_BYTES,
        );
    }
    true
}

/// # Safety
/// `sock` must be an open socket descriptor and `msg` must point to a valid `msghdr`.
unsafe fn sendmsg_retry(sock: i32, msg: *const libc::msghdr) -> isize {
    loop {
        // SAFETY: Caller guarantees `sock` and `msg` are valid.
        let rc = unsafe { libc::sendmsg(sock, msg, libc::MSG_NOSIGNAL) };
        if rc >= 0 || raw_errno() != libc::EINTR {
            return rc;
        }
    }
}

fn recv_spawn_report(sock: i32) -> io::Result<(i32, Option<OwnedFd>)> {
    let mut payload = [0_u8; PID_PAYLOAD_BYTES];
    let mut iov = libc::iovec {
        iov_base: payload.as_mut_ptr().cast::<libc::c_void>(),
        iov_len: payload.len(),
    };
    let mut control = ControlBuffer {
        bytes: [0_u8; CONTROL_BUFFER_SIZE],
    };
    // SAFETY: Zeroed `msghdr` is valid on Linux before populating POSIX fields.
    let mut msg: libc::msghdr = unsafe { std::mem::zeroed() };
    msg.msg_iov = &raw mut iov;
    msg.msg_iovlen = 1;
    // SAFETY: `control.bytes` is an aligned writable stack buffer.
    msg.msg_control = unsafe { control.bytes.as_mut_ptr() }.cast::<libc::c_void>();
    msg.msg_controllen = cmsg_len_from_u32(CONTROL_BUFFER_SIZE_U32);

    let received = loop {
        // SAFETY: `sock` is our open `SOCK_SEQPACKET` peer and `msg` points to stack buffers.
        let rc = unsafe { libc::recvmsg(sock, &raw mut msg, libc::MSG_CMSG_CLOEXEC) };
        if rc >= 0 {
            break rc.cast_unsigned();
        }
        let error = io::Error::last_os_error();
        if error.kind() != io::ErrorKind::Interrupted {
            return Err(error);
        }
    };

    // Always claim any received `SCM_RIGHTS` descriptor before validating the payload
    // so early error returns never leak an installed file descriptor.
    let pidfd = extract_pidfd(&msg);
    if received == 0 {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "intermediate launcher exited without reporting child pid",
        ));
    }
    if received != payload.len() {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "intermediate launcher returned a truncated child pid",
        ));
    }
    Ok((i32::from_ne_bytes(payload), pidfd))
}

fn extract_pidfd(msg: &libc::msghdr) -> Option<OwnedFd> {
    let mut result: Option<OwnedFd> = None;
    // SAFETY: `msg` was populated by a successful `recvmsg` on our stack control buffer.
    let mut cmsg = unsafe { libc::CMSG_FIRSTHDR(msg) };
    while !cmsg.is_null() {
        // SAFETY: `cmsg` is a valid control header returned by `CMSG_FIRSTHDR`/`CMSG_NXTHDR`.
        let (level, kind, cmsg_len, data) = unsafe {
            (
                (*cmsg).cmsg_level,
                (*cmsg).cmsg_type,
                (*cmsg).cmsg_len,
                libc::CMSG_DATA(cmsg),
            )
        };
        if level == libc::SOL_SOCKET && kind == libc::SCM_RIGHTS {
            // SAFETY: `CMSG_LEN(0)` computes the control header size without memory access.
            let header_len = usize::try_from(unsafe { libc::CMSG_LEN(0) }).unwrap_or(0);
            let total_len = cmsg_len_to_usize(cmsg_len);
            let fd_count = total_len.saturating_sub(header_len) / FD_SIZE_BYTES;
            for index in 0..fd_count {
                // SAFETY: `index` stays within the kernel-reported `SCM_RIGHTS` payload.
                let raw_fd = unsafe {
                    std::ptr::read_unaligned(data.add(index * FD_SIZE_BYTES).cast::<i32>())
                };
                if raw_fd >= 0 {
                    // SAFETY: Each descriptor in `SCM_RIGHTS` was freshly installed by `recvmsg`.
                    let owned = unsafe { OwnedFd::from_raw_fd(raw_fd) };
                    if result.is_none() {
                        result = Some(owned);
                    }
                }
            }
        }
        // SAFETY: Advancing through control headers within the same `recvmsg` buffer.
        cmsg = unsafe { libc::CMSG_NXTHDR(msg, cmsg) };
    }
    result
}

unsafe fn write_i32_raw(fd: i32, value: i32) {
    let bytes = value.to_ne_bytes();
    let mut written = 0;
    while written < bytes.len() {
        // SAFETY: `bytes.as_ptr().add(written)` stays within the 4-byte `bytes` slice.
        let rc = unsafe {
            libc::write(
                fd,
                bytes.as_ptr().add(written).cast::<libc::c_void>(),
                bytes.len() - written,
            )
        };
        if rc < 0 {
            if raw_errno() == libc::EINTR {
                continue;
            }
            break;
        }
        if rc == 0 {
            break;
        }
        written += rc.cast_unsigned();
    }
}

fn read_exec_status(fd: i32) -> io::Result<()> {
    let mut bytes = [0_u8; PID_PAYLOAD_BYTES];
    let mut total = 0;
    while total < bytes.len() {
        // SAFETY: `bytes[total..]` is a valid writable slice of the requested length.
        let rc = unsafe {
            libc::read(
                fd,
                bytes.as_mut_ptr().add(total).cast::<libc::c_void>(),
                bytes.len() - total,
            )
        };
        if rc == 0 {
            if total == 0 {
                // `O_CLOEXEC` closed the write end atomically upon successful `execve`.
                return Ok(());
            }
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "child closed exec-status pipe after a partial errno write",
            ));
        }
        if rc < 0 {
            let error = io::Error::last_os_error();
            if error.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(error);
        }
        total += rc.cast_unsigned();
    }
    Err(io::Error::from_raw_os_error(i32::from_ne_bytes(bytes)))
}

fn wait_reap(pid: libc::pid_t) {
    let mut status = 0_i32;
    loop {
        // SAFETY: `pid` is our direct child process and `status` is writable.
        let rc = unsafe { libc::waitpid(pid, &raw mut status, 0) };
        if rc >= 0 {
            break;
        }
        if io::Error::last_os_error().kind() != io::ErrorKind::Interrupted {
            break;
        }
    }
}

fn raw_errno() -> i32 {
    io::Error::last_os_error()
        .raw_os_error()
        .unwrap_or(libc::EIO)
}

#[cfg(target_env = "musl")]
const fn cmsg_len_from_u32(len: u32) -> libc::socklen_t {
    len
}

#[cfg(not(target_env = "musl"))]
fn cmsg_len_from_u32(len: u32) -> usize {
    usize::try_from(len).unwrap_or(0)
}

#[cfg(target_env = "musl")]
fn cmsg_len_to_usize(len: libc::socklen_t) -> usize {
    usize::try_from(len).unwrap_or(0)
}

#[cfg(not(target_env = "musl"))]
const fn cmsg_len_to_usize(len: usize) -> usize {
    len
}

fn path_cstring(path: &Path) -> io::Result<CString> {
    CString::new(path.as_os_str().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL byte in executable path"))
}

fn build_argv(program: &CString, args: &[&str]) -> io::Result<Vec<CString>> {
    let mut entries = Vec::with_capacity(args.len() + 1);
    entries.push(program.clone());
    for arg in args {
        entries
            .push(CString::new(*arg).map_err(|_| {
                io::Error::new(io::ErrorKind::InvalidInput, "NUL byte in argument")
            })?);
    }
    Ok(entries)
}

fn cstring_ptrs(values: &[CString]) -> Vec<*const c_char> {
    values
        .iter()
        .map(|value| value.as_ptr())
        .chain(std::iter::once(std::ptr::null()))
        .collect()
}

fn build_environment(remove_env: &[&str]) -> Vec<CString> {
    let mut env = Vec::new();
    for (key, value) in std::env::vars_os() {
        if remove_env
            .iter()
            .any(|excluded| key.as_bytes() == excluded.as_bytes())
        {
            continue;
        }
        let mut entry = OsString::with_capacity(key.len() + 1 + value.len());
        entry.push(&key);
        entry.push("=");
        entry.push(&value);
        if let Ok(cstring) = CString::new(entry.as_bytes()) {
            env.push(cstring);
        }
    }
    env
}
