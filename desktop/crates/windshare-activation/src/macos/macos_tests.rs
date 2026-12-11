use super::*;
use crate::{
    Activation, EntrySource, ForegroundPresentation, InstallChannel, IntentId, Phase, Reply,
    Request, Server, ShareIntent,
    macos_urls::{CLOUD_PLACEHOLDER_ERROR, EMPTY_SELECTION_ERROR, NON_LOCAL_ERROR},
    unix::socket,
};
use objc2::runtime::ProtocolObject;
use objc2_app_kit::{NSPasteboard, NSPasteboardItem, NSPasteboardTypeFileURL, NSPasteboardWriting};
use objc2_foundation::{NSArray, NSString, NSURL};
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
fn scopes_isolate_channels_and_reject_symlinks_and_overlong_socket_paths() {
    let dir = tempfile::tempdir().unwrap();
    let development = Scope::in_dir(
        dir.path().to_path_buf(),
        InstallChannel::Development.as_str(),
    )
    .unwrap();
    let release =
        Scope::in_dir(dir.path().to_path_buf(), InstallChannel::Release.as_str()).unwrap();
    assert_ne!(development.socket, release.socket);

    let _dev_owner = development.elect().unwrap().expect("development owner");
    let _rel_owner = release.elect().unwrap().expect("release owner");
    assert!(development.elect().unwrap().is_none());

    let target_dir = dir.path().join("real");
    let link = dir.path().join("link");
    std::fs::create_dir(&target_dir).unwrap();
    std::os::unix::fs::symlink(&target_dir, &link).unwrap();
    assert!(Scope::in_dir(link, "test").is_err());

    let overlong = dir.path().join("a".repeat(120));
    std::fs::create_dir_all(&overlong).unwrap();
    assert!(Scope::in_dir(overlong, "development").is_err());
}

#[test]
fn scope_resolve_falls_back_when_preferred_temp_dir_exceeds_sun_path_limit() {
    let dir = tempfile::tempdir().unwrap();
    let long_temp = dir.path().join("t".repeat(110));
    std::fs::create_dir_all(&long_temp).unwrap();
    let scope = Scope::resolve(InstallChannel::Development, &long_temp).unwrap();
    assert_eq!(
        scope.directory.parent(),
        Some(std::path::Path::new("/private/tmp"))
    );
    assert!(
        scope
            .directory
            .file_name()
            .and_then(|name| name.to_str())
            .is_some_and(|name| name.starts_with("windshare-runtime-")),
        "expected /private/tmp/windshare-runtime-* fallback, got {}",
        scope.socket.display()
    );
}

#[test]
fn single_instance_socket_exchange_verifies_peer_and_preserves_native_paths() {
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
        } => {
            assert_eq!(target, instance);
            capture.lock().unwrap().push((activation, foreground));
            Reply::Accepted { instance }
        }
    })
    .unwrap();

    let non_utf8 = PathBuf::from("/tmp").join(OsString::from_vec(vec![b'a', 0xff, b'b']));
    let activation = Activation::ShareSelection(ShareIntent::new(
        EntrySource::CommandLine,
        vec![PathBuf::from("/tmp/资料.txt"), non_utf8],
    ));
    let expected = activation.clone();
    std::thread::spawn(move || {
        crate::deliver(
            &scope,
            &expected,
            None,
            std::path::Path::new("must-not-launch"),
        )
    })
    .join()
    .unwrap()
    .unwrap();

    assert_eq!(
        *received.lock().unwrap(),
        vec![(activation, ForegroundPresentation::Focus)]
    );
}

#[test]
fn peer_credentials_report_current_process_pid_and_euid() {
    let (_dir, scope) = isolated_scope();
    let listener = socket::Listener::bind(&scope.socket).unwrap();
    let client = socket::Connection::connect(&scope.socket).unwrap();
    let deadline = Instant::now() + Duration::from_secs(2);
    let accepted = listener.accept_until(deadline).unwrap().unwrap();
    assert_eq!(accepted.peer.pid, std::process::id());
    assert_eq!(client.peer.pid, std::process::id());
}

#[test]
fn parse_open_urls_accepts_real_files_and_folders_and_rejects_icloud_placeholders() {
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("report 1.txt");
    let folder = dir.path().join("资料目录");
    let icloud = dir.path().join(".evicted.pdf.icloud");
    std::fs::write(&file, b"hello").unwrap();
    std::fs::create_dir(&folder).unwrap();
    std::fs::write(&icloud, b"stub").unwrap();

    let file_url = NSURL::fileURLWithPath(&NSString::from_str(file.to_str().unwrap()))
        .absoluteString()
        .unwrap()
        .to_string();
    let folder_url =
        NSURL::fileURLWithPath_isDirectory(&NSString::from_str(folder.to_str().unwrap()), true)
            .absoluteString()
            .unwrap()
            .to_string();
    let parsed = parse_open_urls(&[file_url, folder_url]).unwrap();
    assert_eq!(parsed, vec![file, folder]);

    let icloud_url = NSURL::fileURLWithPath(&NSString::from_str(icloud.to_str().unwrap()))
        .absoluteString()
        .unwrap()
        .to_string();
    assert_eq!(
        parse_open_urls(&[icloud_url]),
        Err(CLOUD_PLACEHOLDER_ERROR.into())
    );
    assert_eq!(parse_open_urls(&[]), Err(EMPTY_SELECTION_ERROR.into()));
    assert_eq!(
        parse_open_urls(&["https://example.com/a.txt".into()]),
        Err(NON_LOCAL_ERROR.into())
    );
}

#[test]
fn services_pasteboard_resolves_standard_and_file_reference_urls() {
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("service item.txt");
    let folder = dir.path().join("分享目录");
    std::fs::write(&file, b"payload").unwrap();
    std::fs::create_dir(&folder).unwrap();

    let canonical_file = std::fs::canonicalize(&file).unwrap();
    let canonical_folder = std::fs::canonicalize(&folder).unwrap();

    let file_url = NSURL::fileURLWithPath(&NSString::from_str(canonical_file.to_str().unwrap()));
    let ref_url = file_url.fileReferenceURL().expect("fileReferenceURL");
    let folder_url = NSURL::fileURLWithPath_isDirectory(
        &NSString::from_str(canonical_folder.to_str().unwrap()),
        true,
    );

    let pasteboard = NSPasteboard::pasteboardWithUniqueName();
    pasteboard.clearContents();
    // SAFETY: `NSPasteboardTypeFileURL` is an immutable AppKit static constant.
    let file_url_type = unsafe { NSPasteboardTypeFileURL };
    let first = NSPasteboardItem::new();
    assert!(first.setString_forType(&ref_url.absoluteString().unwrap(), file_url_type));
    let second = NSPasteboardItem::new();
    assert!(second.setString_forType(&folder_url.absoluteString().unwrap(), file_url_type));
    let items: [&ProtocolObject<dyn NSPasteboardWriting>; 2] = [
        ProtocolObject::from_ref(&*first),
        ProtocolObject::from_ref(&*second),
    ];
    assert!(pasteboard.writeObjects(&NSArray::from_slice(&items)));

    let extracted = services::extract_pasteboard_file_paths(&pasteboard).unwrap();
    assert_eq!(extracted, vec![canonical_file, canonical_folder]);

    let empty = NSPasteboard::pasteboardWithUniqueName();
    empty.clearContents();
    assert_eq!(
        services::extract_pasteboard_file_paths(&empty),
        Err(EMPTY_SELECTION_ERROR.into())
    );
}
