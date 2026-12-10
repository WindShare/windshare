//! Double-forked orphan process launching for Linux in-process file-manager extensions.
//!
//! Spawning via a short-lived intermediate process that immediately exits lets the
//! caller reap it synchronously in microseconds—leaving neither zombie children nor
//! long-lived reaper threads inside a host process such as GNOME Nautilus—while still
//! reporting the exact grandchild PID for `SO_PEERCRED` verification.

use std::{
    ffi::{CString, OsString, c_char},
    io,
    os::unix::ffi::OsStrExt,
    path::Path,
};

const CHILD_EXEC_FAILED_EXIT: i32 = 127;

/// Spawns `executable` detached from the caller's session and parent process,
/// returning the grandchild's PID after reaping the intermediate helper.
pub(super) fn spawn_orphan(
    executable: &Path,
    args: &[&str],
    remove_env: &[&str],
) -> io::Result<u32> {
    let program = path_cstring(executable)?;
    let mut argv_owned = Vec::with_capacity(args.len() + 1);
    argv_owned.push(program.clone());
    for arg in args {
        argv_owned
            .push(CString::new(*arg).map_err(|_| {
                io::Error::new(io::ErrorKind::InvalidInput, "NUL byte in argument")
            })?);
    }
    let exec_argv: Vec<*const c_char> = argv_owned
        .iter()
        .map(|s| s.as_ptr())
        .chain(std::iter::once(std::ptr::null()))
        .collect();

    let env_owned = build_environment(remove_env);
    let envp: Vec<*const c_char> = env_owned
        .iter()
        .map(|s| s.as_ptr())
        .chain(std::iter::once(std::ptr::null()))
        .collect();

    let mut pipe_fds = [-1_i32; 2];
    // SAFETY: `pipe_fds` is a valid 2-element output buffer.
    if unsafe { libc::pipe2(pipe_fds.as_mut_ptr(), libc::O_CLOEXEC) } != 0 {
        return Err(io::Error::last_os_error());
    }
    let [read_fd, write_fd] = pipe_fds;

    // SAFETY: Only async-signal-safe syscalls execute in the forked children; all
    // buffers (`program`, `exec_argv`, `envp`) were pre-allocated in the parent.
    let middle_pid = unsafe { libc::fork() };
    if middle_pid < 0 {
        let error = io::Error::last_os_error();
        // SAFETY: Both pipe descriptors were created by `pipe2` above and have not been closed.
        unsafe {
            libc::close(read_fd);
            libc::close(write_fd);
        }
        return Err(error);
    }
    if middle_pid == 0 {
        // SAFETY: Runs exclusively in the forked intermediate child before `_exit`.
        unsafe { run_intermediate(read_fd, write_fd, &program, &exec_argv, &envp) };
    }

    // SAFETY: `write_fd` is a valid descriptor owned by the parent.
    unsafe { libc::close(write_fd) };
    let pid_result = read_pid_pipe(read_fd);
    // SAFETY: `read_fd` is a valid descriptor owned by the parent.
    unsafe { libc::close(read_fd) };
    wait_reap(middle_pid);

    let grandchild = pid_result?;
    u32::try_from(grandchild).map_err(|_| io::Error::from_raw_os_error(-grandchild))
}

/// # Safety
/// Must only be invoked inside the forked intermediate child. Calls strictly
/// async-signal-safe POSIX functions and never unwinds.
unsafe fn run_intermediate(
    read_fd: i32,
    write_fd: i32,
    program: &CString,
    argv: &[*const c_char],
    envp: &[*const c_char],
) -> ! {
    // SAFETY: Every syscall invoked here (`close`, `setsid`, `fork`, `write`, `open`,
    // `dup2`, `execve`, `_exit`) is POSIX async-signal-safe and operates only on
    // pre-allocated NUL-terminated arrays and owned descriptors.
    unsafe {
        libc::close(read_fd);
        let _ = libc::setsid();
        let grandchild = libc::fork();
        if grandchild < 0 {
            let err_code = -io::Error::last_os_error()
                .raw_os_error()
                .unwrap_or(libc::EIO);
            write_i32_raw(write_fd, err_code);
            libc::close(write_fd);
            libc::_exit(1);
        }
        if grandchild > 0 {
            write_i32_raw(write_fd, grandchild);
            libc::close(write_fd);
            libc::_exit(0);
        }
        // Grandchild: detach stdio to `/dev/null` and `execve`.
        libc::close(write_fd);
        redirect_stdio_null();
        libc::execve(program.as_ptr(), argv.as_ptr(), envp.as_ptr());
        libc::_exit(CHILD_EXEC_FAILED_EXIT);
    }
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
        if rc <= 0 {
            break;
        }
        written += rc.cast_unsigned();
    }
}

fn read_pid_pipe(fd: i32) -> io::Result<i32> {
    let mut bytes = [0_u8; 4];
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
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "intermediate launcher exited without reporting child pid",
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
    Ok(i32::from_ne_bytes(bytes))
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

fn path_cstring(path: &Path) -> io::Result<CString> {
    CString::new(path.as_os_str().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL byte in executable path"))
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

/// Sends `SIGKILL` to an orphan process spawned earlier in the same UID session.
pub(super) fn kill_pid(pid: u32) {
    if let Ok(raw) = i32::try_from(pid)
        && raw > 0
    {
        // SAFETY: `raw` is a positive PID belonging to the child just spawned by this process.
        unsafe {
            let _ = libc::kill(raw, libc::SIGKILL);
        }
    }
}
