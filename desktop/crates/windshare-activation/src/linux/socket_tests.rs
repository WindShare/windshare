use super::*;
use crate::{
    Activation, ActivationToken, DispatchAck, EntrySource, ForegroundPresentation, InstallChannel,
    IntentId, Phase, Reply, Request, Server, ShareIntent, unix::socket,
};
use std::{
    ffi::{OsStr, OsString},
    os::unix::ffi::OsStringExt,
    path::PathBuf,
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

fn isolated_scope() -> (tempfile::TempDir, Scope) {
    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "test").unwrap();
    (dir, scope)
}

#[test]
fn graphical_scopes_unify_wayland_and_x11_per_channel_and_isolate_channels() {
    let dir = tempfile::tempdir().unwrap();
    let resolve = |channel, wayland: Option<&OsStr>, x11: Option<&OsStr>| {
        Scope::resolve(channel, wayland, x11, || Ok(dir.path().to_path_buf())).unwrap()
    };

    let dev = resolve(
        InstallChannel::Development,
        Some(OsStr::new("wayland-0")),
        Some(OsStr::new(":0")),
    );
    let rel_wayland_xwayland = resolve(
        InstallChannel::Release,
        Some(OsStr::new("wayland-0")),
        Some(OsStr::new(":0")),
    );
    assert_eq!(dev.namespace, "development");
    assert_eq!(rel_wayland_xwayland.namespace, "release");
    assert_ne!(dev.socket, rel_wayland_xwayland.socket);

    // Development and Release maintain independent exclusive locks in the same runtime dir.
    let _dev_owner = dev.elect().unwrap().expect("development owner");
    let _rel_owner = rel_wayland_xwayland
        .elect()
        .unwrap()
        .expect("release owner");

    // Wayland, XWayland, and plain X11 callers on the same channel converge on one owner.
    for (wayland, x11) in [
        (Some("wayland-0"), None),
        (Some("wayland-1"), Some(":1")),
        (None, Some(":0")),
        (None, Some(":0.0")),
        (None, Some(":1")),
    ] {
        let resolved = resolve(
            InstallChannel::Release,
            wayland.map(OsStr::new),
            x11.map(OsStr::new),
        );
        assert_eq!(resolved.namespace, rel_wayland_xwayland.namespace);
        assert_eq!(resolved.socket, rel_wayland_xwayland.socket);
        assert!(resolved.elect().unwrap().is_none());
    }

    let non_utf8_display = OsString::from_vec(vec![b'w', 0xff]);
    let non_utf8 = resolve(InstallChannel::Release, Some(&non_utf8_display), None);
    assert_eq!(non_utf8.socket, rel_wayland_xwayland.socket);
}

#[test]
fn scope_resolution_rejects_headless_sessions_before_touching_runtime_dir() {
    for (wayland, x11) in [
        (None, None),
        (Some(""), None),
        (None, Some("")),
        (Some("   "), Some("\t ")),
    ] {
        let error = Scope::resolve(
            InstallChannel::Release,
            wayland.map(OsStr::new),
            x11.map(OsStr::new),
            || panic!("runtime dir must not be resolved without a graphical session"),
        )
        .unwrap_err();
        assert!(
            error.to_string().contains("graphical session"),
            "unexpected error: {error:#}"
        );
    }
}

#[test]
fn dialog_candidates_respect_desktop_environment_wrapping_and_dash_safety() {
    let message = "-bad & <script>";
    let gnome = notify::dialog_candidates(Some("ubuntu:GNOME"), message);
    assert_eq!(gnome[0].program, "zenity");
    assert!(!gnome[0].args.iter().any(|arg| arg == "--no-wrap"));
    assert!(gnome[0].args.iter().any(|arg| arg == "--no-markup"));
    assert!(
        gnome[0]
            .args
            .iter()
            .any(|arg| arg == "--text=-bad & <script>")
    );
    assert_eq!(gnome[1].program, "kdialog");
    assert!(
        gnome[1]
            .args
            .iter()
            .any(|arg| arg == "--error=-bad & <script>")
    );
    assert_eq!(gnome[2].program, "notify-send");
    assert_eq!(
        gnome[2].args,
        vec!["-u", "critical", "--", "WindShare", message]
    );

    let kde = notify::dialog_candidates(Some("KDE"), message);
    assert_eq!(kde[0].program, "kdialog");
    assert_eq!(kde[1].program, "zenity");
    assert_eq!(kde[2].program, "notify-send");
}

#[test]
fn instance_election_is_exclusive_until_owner_drops() {
    let (_dir, scope) = isolated_scope();
    let owner = scope.elect().unwrap().unwrap();
    let contender = scope.clone();
    assert!(
        !std::thread::spawn(move || contender.elect().unwrap().is_some())
            .join()
            .unwrap()
    );
    drop(owner);
    assert!(
        std::thread::spawn(move || scope.elect().unwrap().is_some())
            .join()
            .unwrap()
    );
}

#[test]
fn socket_exchanges_preserve_retried_intent_non_utf8_paths_and_activation_token() {
    let (_dir, scope) = isolated_scope();
    let _owner = scope.elect().unwrap().unwrap();
    let instance = IntentId::new();
    let received = Arc::new(Mutex::new(Vec::new()));
    let capture = received.clone();
    let _server = Server::start(scope.clone(), move |request| match request {
        Request::Probe => Reply::Status {
            instance,
            phase: Phase::Running,
        },
        Request::Activate {
            instance: target,
            activation,
            foreground,
            ..
        } => {
            assert_eq!(target, instance);
            capture.lock().unwrap().push((activation, foreground));
            Reply::Accepted { instance }
        }
    })
    .unwrap();
    let deadline = Instant::now() + Duration::from_secs(3);
    assert!(matches!(
        crate::server::exchange(&scope, &Request::Probe, deadline).unwrap(),
        Reply::Status { instance: id, .. } if id == instance
    ));
    let non_utf8 = PathBuf::from("/tmp").join(OsString::from_vec(vec![b'a', 0xff, b'b']));
    let activation = Activation::ShareSelection(ShareIntent::new(
        EntrySource::FileManager,
        vec![PathBuf::from("/tmp/资料.txt"), non_utf8],
    ));
    let tok1 = ActivationToken::parse("xdg-tok-1").unwrap();
    let tok2 = ActivationToken::parse("xdg-tok-2").unwrap();
    for token in [Some(tok1.clone()), Some(tok2.clone())] {
        let scope = scope.clone();
        let activation = activation.clone();
        std::thread::spawn(move || {
            crate::deliver(
                &scope,
                &activation,
                token,
                crate::OwnerLaunch::new(std::path::Path::new("must-not-launch")),
            )
        })
        .join()
        .unwrap()
        .unwrap();
    }
    assert_eq!(
        *received.lock().unwrap(),
        vec![
            (activation.clone(), ForegroundPresentation::WithToken(tok1)),
            (activation, ForegroundPresentation::WithToken(tok2)),
        ]
    );
}

#[test]
fn accept_timeouts_preserve_the_listener_for_a_later_client() {
    let (_dir, scope) = isolated_scope();
    let listener = socket::Listener::bind(&scope.socket).unwrap();
    for _ in 0..3 {
        assert!(listener.accept_until(Instant::now()).unwrap().is_none());
    }
    let client = socket::Connection::connect(&scope.socket).unwrap();
    let deadline = Instant::now() + crate::server::EXCHANGE_TIMEOUT;
    let accepted = listener.accept_until(deadline).unwrap().unwrap();
    assert_eq!(accepted.peer.pid, std::process::id());
    client.send(&Request::Probe, deadline).unwrap();
    assert!(matches!(
        accepted.receive(deadline).unwrap(),
        Request::Probe
    ));
}

#[test]
fn an_incomplete_client_cannot_hold_the_listener_forever() {
    let (_dir, scope) = isolated_scope();
    let listener = socket::Listener::bind(&scope.socket).unwrap();
    let path = scope.socket;
    let client = std::thread::spawn(move || socket::Connection::connect(&path).unwrap());
    let accepted = listener
        .accept_until(Instant::now() + Duration::from_secs(1))
        .unwrap()
        .unwrap();
    let _client = client.join().unwrap();
    let started = Instant::now();
    assert!(
        accepted
            .receive::<Request>(started + Duration::from_millis(40))
            .is_err()
    );
    assert!(started.elapsed() < Duration::from_secs(1));
}

#[test]
fn dispatch_endpoint_transfers_envelope_and_verifies_same_user() {
    let (_dir, scope) = isolated_scope();
    let endpoint = uuid::Uuid::new_v4().to_string();
    let listener = socket::Listener::bind(&scope.dispatch_socket(&endpoint).unwrap()).unwrap();
    let expected = crate::DispatchEnvelope {
        activation: Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![PathBuf::from("/tmp/example")],
        )),
        activation_token: ActivationToken::parse("tok-abc"),
    };
    let sender_envelope = expected.clone();
    let server = std::thread::spawn(move || {
        let deadline = Instant::now() + Duration::from_secs(2);
        let conn = listener.accept_until(deadline).unwrap().unwrap();
        conn.send(&sender_envelope, deadline).unwrap();
        let ack: DispatchAck = conn.receive(deadline).unwrap();
        assert_eq!(ack, DispatchAck::Accepted);
        conn.send(&(), deadline).unwrap();
    });
    let actual = dispatch::receive_and_detach_with(&scope, &endpoint, || Ok(())).unwrap();
    server.join().unwrap();
    assert_eq!(actual, expected);
}

#[test]
fn runtime_scope_rejects_symlink_directories() {
    let dir = tempfile::tempdir().unwrap();
    let real = dir.path().join("real");
    let link = dir.path().join("link");
    std::fs::create_dir(&real).unwrap();
    std::os::unix::fs::symlink(&real, &link).unwrap();
    assert!(Scope::in_dir(link, "test").is_err());
}

#[test]
fn accept_and_poll_errno_classification_only_marks_unrecoverable_listener_errors_fatal() {
    for errno in [libc::EBADF, libc::EINVAL, libc::ENOTSOCK, libc::EOPNOTSUPP] {
        assert!(
            socket::is_fatal_accept_errno(errno),
            "expected accept errno {errno} to be fatal"
        );
    }
    for errno in [
        libc::EMFILE,
        libc::ENFILE,
        libc::ENOMEM,
        libc::ENOBUFS,
        libc::ECONNABORTED,
        libc::ECONNRESET,
        libc::EPROTO,
        libc::EPERM,
        libc::EACCES,
        9999,
    ] {
        assert!(
            !socket::is_fatal_accept_errno(errno),
            "expected accept errno {errno} to remain retryable"
        );
    }
    assert!(socket::is_fatal_poll_errno(libc::EBADF));
    for errno in [libc::ENOMEM, libc::EINVAL, libc::EMFILE, libc::ENFILE, 9999] {
        assert!(
            !socket::is_fatal_poll_errno(errno),
            "expected poll errno {errno} to remain retryable"
        );
    }
}

#[test]
fn owner_command_passes_compact_flag_only_when_requested() {
    let executable = std::path::Path::new("/usr/lib/windshare/windshare");
    let regular = dispatch::owner_command(crate::OwnerLaunch::new(executable), None);
    assert_eq!(regular.get_program(), executable.as_os_str());
    assert!(regular.get_args().next().is_none());

    let compact =
        dispatch::owner_command(crate::OwnerLaunch::new(executable).with_compact(true), None);
    assert_eq!(compact.get_program(), executable.as_os_str());
    let args: Vec<_> = compact.get_args().collect();
    assert_eq!(args, vec![std::ffi::OsStr::new("--compact")]);
}
