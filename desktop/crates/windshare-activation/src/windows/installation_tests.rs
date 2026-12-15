use super::*;

#[test]
fn retained_extension_follows_the_icon_but_always_dispatches_to_the_stable_owner() {
    let root = tempfile::tempdir().unwrap();
    let old = "1.0.0.0-123-classic";
    let new = "1.0.0.0-456-classic";
    let module = root
        .path()
        .join(VERSIONS)
        .join(old)
        .join("windshare_shell.dll");
    for generation in [old, new] {
        fs::write(root.path().join(ACTIVE), generation).unwrap();
        let payload = root.path().join(VERSIONS).join(generation);
        fs::create_dir_all(&payload).unwrap();
        assert!(shell_icon_resource(&module).is_err());
        fs::write(payload.join("windshare.exe"), "").unwrap();
        assert_eq!(
            shell_icon_resource(&module).unwrap(),
            payload.join("windshare.exe,0").as_os_str()
        );
        let icon = payload.join("windshare.ico");
        fs::write(&icon, "").unwrap();
        assert_eq!(shell_icon_resource(&module).unwrap(), icon.as_os_str());
        assert_eq!(
            application_executable(&module).unwrap(),
            root.path().join("windshare.exe")
        );
    }
    fs::remove_file(root.path().join(ACTIVE)).unwrap();
    assert!(application_executable(&module).is_err());
    assert!(shell_icon_resource(&module).is_err());
}

#[test]
fn loader_path_casing_does_not_change_the_owner_or_selected_icon() {
    let root = tempfile::tempdir().unwrap();
    let active = "2.0.0.0-456-classic";
    let payload = root.path().join(VERSIONS).join(active);
    fs::create_dir_all(&payload).unwrap();
    fs::write(root.path().join(ACTIVE), active).unwrap();
    let icon = payload.join("windshare.ico");
    fs::write(&icon, "").unwrap();

    let launcher = root.path().join("windshare.exe");
    for (versions, generation) in [
        ("Versions", "1.0.0.0-123-classic"),
        ("versions", "1.0.0.0-123-CLASSIC"),
        ("VERSIONS", "1.0.0.0-123-Msix"),
    ] {
        let directory = root.path().join(versions).join(generation);
        let module = directory.join("windshare_shell.dll");
        assert_eq!(application_executable(&module).unwrap(), launcher);
        assert_eq!(shell_icon_resource(&module).unwrap(), icon.as_os_str());
        assert!(matches!(
            entry_point(&directory.join("windshare.exe"), false),
            Ok(EntryPoint::ShareTarget { owner }) if owner == launcher
        ));
    }

    fs::write(root.path().join(ACTIVE), active.to_ascii_uppercase()).unwrap();
    assert_eq!(
        active_payload(root.path()).unwrap_err().kind(),
        io::ErrorKind::InvalidData
    );
}

#[test]
fn cargo_and_sparse_activation_locate_their_respective_owners() {
    let root = tempfile::tempdir().unwrap();
    let cargo = root.path().join("debug");
    assert_eq!(
        application_executable(&cargo.join("windshare_shell.dll")).unwrap(),
        cargo.join("windshare.exe")
    );
    let published = "1.0.0.0-123-msix";
    fs::write(root.path().join(ACTIVE), published).unwrap();
    let target = root
        .path()
        .join(VERSIONS)
        .join(published)
        .join("windshare.exe");
    assert_eq!(
        application_executable(&target).unwrap(),
        root.path().join("windshare.exe")
    );
}

#[test]
fn share_owner_only_recommends_repair_for_a_missing_or_invalid_selector() {
    use std::os::windows::fs::OpenOptionsExt;
    use windows::Win32::Foundation::ERROR_SHARING_VIOLATION;

    let root = tempfile::tempdir().unwrap();
    let generation = "1.0.0.0-123-msix";
    let selector = root.path().join(ACTIVE);
    let target = root
        .path()
        .join(VERSIONS)
        .join(generation)
        .join("windshare.exe");
    fs::write(&selector, generation).unwrap();
    let owner = share_owner_executable(&target).unwrap();

    // A selector can become inaccessible while Windows acquires the selection.
    let lock = fs::File::options()
        .read(true)
        .share_mode(0)
        .open(&selector)
        .unwrap();
    let busy = share_owner_executable(&target).unwrap_err();
    let cause = busy.downcast_ref::<io::Error>().unwrap();
    assert_eq!(
        cause.raw_os_error(),
        Some(ERROR_SHARING_VIOLATION.0.cast_signed())
    );
    assert_eq!(busy.to_string(), cause.to_string());
    drop(lock);
    assert_eq!(share_owner_executable(&target).unwrap(), owner);

    let assert_repair = |kind| {
        let error = share_owner_executable(&target).unwrap_err();
        assert_eq!(error.to_string(), REPAIR_MESSAGE);
        assert_eq!(error.downcast_ref::<io::Error>().unwrap().kind(), kind);
    };
    fs::write(&selector, "invalid").unwrap();
    assert_repair(io::ErrorKind::InvalidData);
    fs::remove_file(&selector).unwrap();
    assert_repair(io::ErrorKind::NotFound);
}

#[test]
fn repair_requires_evidence_of_a_missing_or_invalid_component() {
    use windows::Win32::Foundation::{
        ERROR_ACCESS_DENIED, ERROR_BAD_EXE_FORMAT, ERROR_MOD_NOT_FOUND, ERROR_PROC_NOT_FOUND,
        ERROR_SHARING_VIOLATION,
    };

    for code in [
        ERROR_MOD_NOT_FOUND,
        ERROR_PROC_NOT_FOUND,
        ERROR_BAD_EXE_FORMAT,
    ] {
        assert!(needs_repair(&io::Error::from_raw_os_error(
            code.0.cast_signed()
        )));
    }
    for code in [ERROR_ACCESS_DENIED, ERROR_SHARING_VIOLATION] {
        assert!(!needs_repair(&io::Error::from_raw_os_error(
            code.0.cast_signed()
        )));
    }
}

#[test]
fn selector_only_accepts_a_single_installed_generation() {
    for invalid in [
        "",
        "..",
        "1.0.0.0-1-classic/..",
        "1.0.0.0-1-msix:stream",
        "9.9.9.9-1-none-extra",
        r"C:\other",
        "1.0.0.0-1-manifest\n",
    ] {
        assert!(!valid_generation(invalid), "{invalid:?}");
    }
}

#[test]
fn diagnostics_probe_only_unpublished_builds_and_follow_the_installed_selector() {
    let root = tempfile::tempdir().unwrap();
    let exe = root.path().join("windshare.exe");
    fs::write(root.path().join("windshare-probe.exe"), "").unwrap();
    assert!(matches!(entry_point(&exe, true), Ok(EntryPoint::Runtime(dir)) if dir == root.path()));
    assert!(entry_point(&exe, false).is_err());

    let generation = "2.1.0.0-123-manifest";
    let payload = root.path().join(VERSIONS).join(generation);
    fs::write(root.path().join(ACTIVE), generation).unwrap();
    for diagnostic in [true, false] {
        assert!(
            matches!(entry_point(&exe, diagnostic), Ok(EntryPoint::Runtime(dir)) if dir == payload)
        );
    }
    let registered = payload.join("windshare.exe");
    assert!(
        matches!(entry_point(&registered, false), Ok(EntryPoint::ShareTarget { owner }) if owner == exe)
    );

    fs::write(root.path().join(ACTIVE), "corrupt").unwrap();
    assert!(entry_point(&exe, true).is_err());
    fs::remove_file(root.path().join(ACTIVE)).unwrap();
    fs::write(root.path().join("desktop.id"), "installed").unwrap();
    assert!(entry_point(&exe, true).is_err());
}

#[test]
fn generation_names_match_setup() {
    let vectors: serde_json::Value = serde_json::from_str(include_str!(
        "../../../../install/windows/contract/vectors.json"
    ))
    .unwrap();
    for case in vectors["generations"].as_array().unwrap() {
        let name = case[0].as_str().unwrap();
        assert_eq!(valid_generation(name), case[1].as_bool().unwrap(), "{name}");
    }
}
