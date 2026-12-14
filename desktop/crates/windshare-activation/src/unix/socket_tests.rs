use super::Listener;
use std::{
    fs,
    os::unix::{
        fs::symlink,
        net::{UnixListener, UnixStream},
    },
};

#[test]
fn dropping_old_listener_preserves_rebound_socket() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("owner.sock");
    let old = Listener::bind_owner(&path).unwrap();
    fs::rename(&path, dir.path().join("old.sock")).unwrap();
    let new = Listener::bind_owner(&path).unwrap();

    drop(old);
    UnixStream::connect(&path).unwrap();
    drop(new);
    assert!(!path.try_exists().unwrap());
}

#[test]
fn cleanup_does_not_follow_a_symlink_to_the_original_socket() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("owner.sock");
    let moved = dir.path().join("moved.sock");
    let listener = Listener::bind_owner(&path).unwrap();
    fs::rename(&path, &moved).unwrap();
    symlink(&moved, &path).unwrap();

    drop(listener);
    assert_eq!(fs::read_link(&path).unwrap(), moved);
    assert!(Listener::bind_owner(&path).is_err());
    assert_eq!(fs::read_link(&path).unwrap(), moved);
}

#[test]
fn ordinary_files_survive_cleanup_and_owner_startup() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("owner.sock");
    let listener = Listener::bind_owner(&path).unwrap();
    fs::remove_file(&path).unwrap();
    fs::write(&path, b"unrelated").unwrap();

    drop(listener);
    assert!(Listener::bind_owner(&path).is_err());
    assert_eq!(fs::read(&path).unwrap(), b"unrelated");
}

#[test]
fn only_owner_binding_reclaims_a_stale_socket() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("owner.sock");
    drop(UnixListener::bind(&path).unwrap());

    assert!(Listener::bind(&path).is_err());
    let owner = Listener::bind_owner(&path).unwrap();
    UnixStream::connect(&path).unwrap();
    drop(owner);
    assert!(!path.try_exists().unwrap());
}
