use super::*;
use crate::{
    Activation, ActivationToken, EntrySource, InstallChannel, IntentId, Phase, Reply, Request,
    Server, ShareIntent,
};
use std::{
    ffi::OsString,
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
fn channel_and_display_scopes_isolate_channels_and_remote_sessions() {
    let dev_wayland =
        scope::channel_namespace(InstallChannel::Development, Some("wayland-0"), Some(":0"));
    let rel_wayland =
        scope::channel_namespace(InstallChannel::Release, Some("wayland-0"), Some(":0"));
    assert_ne!(dev_wayland, rel_wayland);
    assert!(dev_wayland.starts_with("development-"));
    assert!(rel_wayland.starts_with("release-"));

    // Wayland apps on the same compositor share one owner whether or not XWayland DISPLAY is set.
    assert_eq!(
        scope::channel_namespace(InstallChannel::Release, Some("wayland-0"), Some(":0")),
        scope::channel_namespace(InstallChannel::Release, Some("wayland-0"), None)
    );

    // X11 screen suffixes on the same server normalize to the same owner.
    assert_eq!(
        scope::channel_namespace(InstallChannel::Release, None, Some(":0")),
        scope::channel_namespace(InstallChannel::Release, None, Some(":0.0"))
    );

    // SSH-forwarded X11 / VNC sessions stay isolated from a local desktop session.
    assert_ne!(
        scope::channel_namespace(InstallChannel::Release, Some("wayland-0"), Some(":0")),
        scope::channel_namespace(InstallChannel::Release, None, Some("localhost:10.0"))
    );
    assert_ne!(
        scope::channel_namespace(InstallChannel::Release, None, Some(":0")),
        scope::channel_namespace(InstallChannel::Release, None, Some(":2"))
    );
}

#[test]
fn dialog_candidates_respect_desktop_environment_and_escape_markup_and_dashes() {
    let message = "-bad & <script>";
    let gnome = notify::dialog_candidates(Some("ubuntu:GNOME"), message);
    assert_eq!(gnome[0].program, "zenity");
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
            activation_token,
        } => {
            assert_eq!(target, instance);
            capture.lock().unwrap().push((activation, activation_token));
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
                std::path::Path::new("must-not-launch"),
            )
        })
        .join()
        .unwrap()
        .unwrap();
    }
    assert_eq!(
        *received.lock().unwrap(),
        vec![(activation.clone(), Some(tok1)), (activation, Some(tok2)),]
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
        let received: bool = conn.receive(deadline).unwrap();
        assert!(received);
        conn.send(&(), deadline).unwrap();
    });
    let actual = dispatch::receive_in_scope(&scope, &endpoint).unwrap();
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
