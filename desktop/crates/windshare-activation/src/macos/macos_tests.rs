use super::*;
use crate::{
    Activation, EntrySource, ForegroundPresentation, InstallChannel, IntentId, MAX_SELECTED_ROOTS,
    Phase, Reply, Request, Server, ShareIntent, unix::socket,
};
use objc2::runtime::ProtocolObject;
use objc2_app_kit::{NSPasteboard, NSPasteboardItem, NSPasteboardTypeFileURL, NSPasteboardWriting};
use objc2_foundation::{NSArray, NSString, NSURL};
use std::{
    ffi::OsString,
    os::unix::ffi::OsStringExt,
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

fn isolated_scope() -> (tempfile::TempDir, Scope) {
    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "test").unwrap();
    (dir, scope)
}

fn pasteboard_with_urls(urls: &[&str]) -> objc2::rc::Retained<NSPasteboard> {
    let pasteboard = NSPasteboard::pasteboardWithUniqueName();
    pasteboard.clearContents();
    // SAFETY: `NSPasteboardTypeFileURL` is an immutable AppKit static constant.
    let file_url_type = unsafe { NSPasteboardTypeFileURL };
    let owned: Vec<_> = urls
        .iter()
        .map(|raw| {
            let item = NSPasteboardItem::new();
            assert!(item.setString_forType(&NSString::from_str(raw), file_url_type));
            item
        })
        .collect();
    let refs: Vec<&ProtocolObject<dyn NSPasteboardWriting>> = owned
        .iter()
        .map(|item| ProtocolObject::from_ref(&**item))
        .collect();
    assert!(pasteboard.writeObjects(&NSArray::from_slice(&refs)));
    pasteboard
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
fn scope_resolve_uses_darwin_user_temp_dir_and_falls_back_when_missing_or_overlong() {
    let darwin_temp = scope::darwin_user_temp_dir().expect("_CS_DARWIN_USER_TEMP_DIR");
    assert!(darwin_temp.is_absolute());
    let current = Scope::current().unwrap();
    assert!(
        current.directory.starts_with(&darwin_temp)
            || current.directory.parent() == Some(Path::new("/private/tmp")),
        "unexpected macOS scope directory: {}",
        current.directory.display()
    );

    let dir = tempfile::tempdir().unwrap();
    let long_temp = dir.path().join("t".repeat(110));
    std::fs::create_dir_all(&long_temp).unwrap();
    for preferred in [Some(long_temp.as_path()), None] {
        let scope = Scope::resolve(InstallChannel::Development, preferred).unwrap();
        assert_eq!(scope.directory.parent(), Some(Path::new("/private/tmp")));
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
            ..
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
            crate::OwnerLaunch::new(Path::new("must-not-launch")),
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

fn sample_finder_urls(dir: &Path) -> (PathBuf, PathBuf, String, String) {
    let file = dir.join("service item.txt");
    let folder = dir.join("分享目录");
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

    let ref_str = ref_url.absoluteString().unwrap().to_string();
    let folder_str = folder_url.absoluteString().unwrap().to_string();
    (canonical_file, canonical_folder, ref_str, folder_str)
}

#[test]
fn dock_handoff_requires_an_owner_receipt_and_never_splits_a_drop() {
    let (dir, scope) = isolated_scope();
    let _owner = scope.elect().unwrap().unwrap();
    let instance = IntentId::new();
    let (sent, received) = std::sync::mpsc::channel();
    let _server = Server::start(scope.clone(), move |request| match request {
        Request::Probe => Reply::Status {
            instance,
            phase: Phase::Running,
        },
        Request::Activate {
            activation: Activation::ShowWindow,
            ..
        } => Reply::Rejected {
            message: "busy".into(),
        },
        Request::Activate {
            activation: Activation::ShareSelection(intent),
            selection_feedback,
            ..
        } => {
            assert_eq!(
                selection_feedback,
                crate::protocol::SelectionFeedback::Sender
            );
            sent.send(intent).unwrap();
            Reply::Accepted { instance }
        }
    })
    .unwrap();
    let (file, folder, url, folder_url) = sample_finder_urls(dir.path());
    let mut handoff =
        DockHandoff::new(scope, false, Instant::now() + Duration::from_secs(2)).unwrap();
    assert!(matches!(
        handoff.deliver(DockRequest::Reopen),
        Err(crate::DeliveryError::Rejected(reason)) if reason == "busy"
    ));
    let invalid = DockRequest::OpenUrls(vec![url.clone(), "https://example.com/a".into()]);
    let Err(crate::DeliveryError::NotSubmitted(error)) = handoff.deliver(invalid) else {
        panic!("invalid selection reached the owner");
    };
    assert_eq!(
        error.downcast_ref::<SelectionUrlError>(),
        Some(&SelectionUrlError::NonLocal)
    );
    handoff
        .deliver(DockRequest::OpenUrls(vec![url, folder_url]))
        .unwrap();
    let intent = received.try_recv().unwrap();
    assert_eq!(intent.source, EntrySource::FileManager);
    assert_eq!(intent.roots, [file, folder]);
    assert!(received.try_recv().is_err());
}

#[test]
fn open_urls_resolves_local_and_file_reference_urls_and_categorizes_rejections() {
    let dir = tempfile::tempdir().unwrap();
    let (canonical_file, canonical_folder, ref_str, folder_str) = sample_finder_urls(dir.path());

    assert_eq!(
        parse_open_urls(&[ref_str, folder_str]),
        Ok(vec![canonical_file, canonical_folder])
    );
    assert_eq!(parse_open_urls(&[]), Err(SelectionUrlError::Empty));
    let too_many = vec!["file:///tmp/item.txt".to_owned(); MAX_SELECTED_ROOTS + 1];
    assert_eq!(
        parse_open_urls(&too_many),
        Err(SelectionUrlError::TooManyItems)
    );

    for non_local in [
        "https://example.com/a.txt",
        "mailto:alice@example.com",
        "file://fileserver.local/share/a.txt",
        "file://fileserver.local",
    ] {
        assert_eq!(
            parse_open_urls(&[non_local.to_owned()]),
            Err(SelectionUrlError::NonLocal),
            "expected open_urls to reject {non_local:?} as non-local"
        );
    }

    assert_eq!(
        parse_open_urls(&["file:///.file/id=0.0".to_owned()]),
        Err(SelectionUrlError::Unresolvable),
        "expected open_urls to reject unresolvable local file reference distinctly from non-local"
    );

    for malformed in [
        "file:///tmp/a.txt?query=1",
        "file:///tmp/a.txt#frag",
        "file:///tmp/%00null",
        "file:///tmp/../etc/passwd",
        "file:///tmp/%2e%2e/etc/passwd",
    ] {
        assert_eq!(
            parse_open_urls(&[malformed.to_owned()]),
            Err(SelectionUrlError::Malformed),
            "expected open_urls to reject {malformed:?} as malformed"
        );
    }
}

#[test]
fn services_pasteboard_resolves_local_and_file_reference_urls_and_categorizes_rejections() {
    let dir = tempfile::tempdir().unwrap();
    let (canonical_file, canonical_folder, ref_str, folder_str) = sample_finder_urls(dir.path());

    let pasteboard = pasteboard_with_urls(&[&ref_str, &folder_str]);
    assert_eq!(
        services::extract_pasteboard_file_paths(&pasteboard),
        Ok(vec![canonical_file, canonical_folder])
    );

    let localhost = pasteboard_with_urls(&["file://localhost/tmp/example.txt"]);
    assert_eq!(
        services::extract_pasteboard_file_paths(&localhost),
        Ok(vec![PathBuf::from("/tmp/example.txt")])
    );

    let empty = NSPasteboard::pasteboardWithUniqueName();
    empty.clearContents();
    assert_eq!(
        services::extract_pasteboard_file_paths(&empty),
        Err(SelectionUrlError::Empty)
    );

    for non_local in [
        "https://example.com/a.txt",
        "mailto:alice@example.com",
        "file://fileserver.local/share/a.txt",
        "file://fileserver.local",
    ] {
        let pb = pasteboard_with_urls(&[non_local]);
        assert_eq!(
            services::extract_pasteboard_file_paths(&pb),
            Err(SelectionUrlError::NonLocal),
            "expected services to reject {non_local:?} as non-local"
        );
    }

    let unresolvable = pasteboard_with_urls(&["file:///.file/id=0.0"]);
    assert_eq!(
        services::extract_pasteboard_file_paths(&unresolvable),
        Err(SelectionUrlError::Unresolvable),
        "expected services to reject unresolvable local file reference distinctly from non-local"
    );

    for malformed in [
        "file:///tmp/a.txt?query=1",
        "file:///tmp/a.txt#frag",
        "file:///tmp/%00null",
        "file:///tmp/../etc/passwd",
        "file:///tmp/%2e%2e/etc/passwd",
    ] {
        let pb = pasteboard_with_urls(&[malformed]);
        assert_eq!(
            services::extract_pasteboard_file_paths(&pb),
            Err(SelectionUrlError::Malformed),
            "expected services to reject {malformed:?} as malformed"
        );
    }
}
