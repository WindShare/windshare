use super::build_windows::{
    APP_ICO_SIZES, SYMBOL_MAX_SIDE, WindowsVersion, encode_ico, find_sdk_rc_in_dir,
    parse_sdk_version, render_resource_script, resolve_install_channel, resolve_windows_version,
    select_newest_sdk_rc, windows_sdk_arch_candidates,
};
use std::path::PathBuf;

#[test]
fn resolves_windows_version_and_rejects_conflicts() {
    assert_eq!(
        resolve_windows_version("development", Some("1.2.3.4"), None, "0.1.0"),
        Ok(WindowsVersion {
            major: 1,
            minor: 2,
            patch: 3,
            build: 4,
        })
    );
    assert_eq!(
        resolve_windows_version("release", Some("1.2.3.4"), None, "0.1.0"),
        Ok(WindowsVersion {
            major: 1,
            minor: 2,
            patch: 3,
            build: 4,
        })
    );
    assert_eq!(
        resolve_windows_version("release", Some("0.2.15.0"), Some("v0.2.15"), "0.1.0"),
        Ok(WindowsVersion {
            major: 0,
            minor: 2,
            patch: 15,
            build: 0,
        })
    );
    assert_eq!(
        resolve_windows_version("release", None, Some("v0.2.15"), "0.1.0"),
        Ok(WindowsVersion {
            major: 0,
            minor: 2,
            patch: 15,
            build: 0,
        })
    );
    assert_eq!(
        resolve_windows_version("development", Some("  "), Some(""), "0.1.0"),
        Ok(WindowsVersion {
            major: 0,
            minor: 1,
            patch: 0,
            build: 0,
        })
    );
    for invalid in [
        resolve_windows_version("development", None, Some("v0.2.15"), "0.1.0"),
        resolve_windows_version("development", Some("0.2.15.0"), Some("v0.2.15"), "0.1.0"),
        resolve_windows_version("staging", Some("1.2.3.4"), None, "0.1.0"),
        resolve_windows_version("release", Some("1.2.3.4"), Some("v9.9.9"), "0.1.0"),
        resolve_windows_version("release", Some("1.2.3"), None, "0.1.0"),
        resolve_windows_version("release", Some("1.2.65536.0"), None, "0.1.0"),
        resolve_windows_version("release", Some("01.2.3.4"), None, "0.1.0"),
        resolve_windows_version("release", None, Some("1.2.3"), "0.1.0"),
        resolve_windows_version("release", None, Some("v01.2.3"), "0.1.0"),
        resolve_windows_version("release", None, Some("v1.2.3.4"), "0.1.0"),
    ] {
        assert!(invalid.is_err(), "expected error, got {invalid:?}");
    }
}

#[test]
fn resolves_install_channel_strictly() {
    assert_eq!(resolve_install_channel(None), Ok("development"));
    assert_eq!(
        resolve_install_channel(Some("development")),
        Ok("development")
    );
    assert_eq!(resolve_install_channel(Some("release")), Ok("release"));
    assert!(resolve_install_channel(Some("")).is_err());
    assert!(resolve_install_channel(Some("staging")).is_err());
}

#[test]
fn renders_rc_script_with_icon_and_version_metadata() {
    let version = WindowsVersion {
        major: 0,
        minor: 4,
        patch: 1,
        build: 0,
    };
    let release = render_resource_script("windshare-app.ico", version, "release").unwrap();
    assert!(release.contains("1 ICON \"windshare-app.ico\""));
    assert!(release.contains("FILEVERSION 0,4,1,0"));
    assert!(release.contains("PRODUCTVERSION 0,4,1,0"));
    assert!(release.contains("VALUE \"FileDescription\", \"WindShare\""));
    assert!(release.contains("VALUE \"FileVersion\", \"0.4.1.0\""));
    assert!(release.contains("VALUE \"OriginalFilename\", \"windshare.exe\""));
    assert!(!release.contains("RT_MANIFEST"));

    let dev = render_resource_script("dir\\app.ico", version, "development").unwrap();
    assert!(dev.contains("1 ICON \"dir\\\\app.ico\""));
    assert!(dev.contains("VALUE \"FileDescription\", \"WindShare (Development)\""));

    assert!(render_resource_script("bad\nicon.ico", version, "release").is_err());
    assert!(render_resource_script("windshare-app.ico", version, "staging").is_err());
}

#[test]
fn encodes_ico_header_and_256px_zero_dimension() {
    let bytes = encode_ico(&[(16, vec![1, 2, 3]), (256, vec![4, 5])]).unwrap();
    assert_eq!(&bytes[0..6], &[0, 0, 1, 0, 2, 0]);
    // Entry 0: 16x16, size=3, offset=6 + 32 = 38
    assert_eq!(bytes[6], 16);
    assert_eq!(bytes[7], 16);
    assert_eq!(u32::from_le_bytes(bytes[14..18].try_into().unwrap()), 3);
    assert_eq!(u32::from_le_bytes(bytes[18..22].try_into().unwrap()), 38);
    // Entry 1: 256x256 encoded as 0x0, size=2, offset=41
    assert_eq!(bytes[22], 0);
    assert_eq!(bytes[23], 0);
    assert_eq!(u32::from_le_bytes(bytes[30..34].try_into().unwrap()), 2);
    assert_eq!(u32::from_le_bytes(bytes[34..38].try_into().unwrap()), 41);
    assert_eq!(&bytes[38..], &[1, 2, 3, 4, 5]);

    assert!(encode_ico(&[]).is_err());
    assert!(encode_ico(&[(0, vec![1])]).is_err());
    assert!(encode_ico(&[(512, vec![1])]).is_err());
}

#[test]
fn selects_newest_windows_sdk_rc_and_arch() {
    assert_eq!(windows_sdk_arch_candidates("x86_64"), Ok(&["x64"][..]));
    assert_eq!(
        windows_sdk_arch_candidates("aarch64"),
        Ok(&["arm64", "x64"][..])
    );
    assert!(windows_sdk_arch_candidates("riscv64").is_err());
    assert_eq!(parse_sdk_version("10.0.26100.0"), Some((10, 0, 26100, 0)));
    assert_eq!(parse_sdk_version("not-a-version"), None);

    let chosen = select_newest_sdk_rc([
        ("10.0.19041.0", PathBuf::from("old/rc.exe")),
        ("invalid", PathBuf::from("bad/rc.exe")),
        ("10.0.26100.0", PathBuf::from("new/rc.exe")),
        ("10.0.22621.0", PathBuf::from("mid/rc.exe")),
    ]);
    assert_eq!(chosen, Some(PathBuf::from("new/rc.exe")));
    assert!(APP_ICO_SIZES.contains(&SYMBOL_MAX_SIDE));
    assert!(APP_ICO_SIZES.contains(&256));

    let temp = tempfile::tempdir().unwrap();
    let old_rc = temp.path().join("10.0.19041.0/x64/rc.exe");
    let new_rc = temp.path().join("10.0.26100.0/x64/rc.exe");
    std::fs::create_dir_all(old_rc.parent().unwrap()).unwrap();
    std::fs::create_dir_all(new_rc.parent().unwrap()).unwrap();
    std::fs::write(&old_rc, b"old").unwrap();
    std::fs::write(&new_rc, b"new").unwrap();
    assert_eq!(
        find_sdk_rc_in_dir(temp.path(), &["x64"]),
        Some(new_rc.clone())
    );
    assert_eq!(find_sdk_rc_in_dir(temp.path(), &["arm64"]), None);
    // ARM64 host falls back to x64 when arm64 SDK tools are absent.
    assert_eq!(
        find_sdk_rc_in_dir(temp.path(), &["arm64", "x64"]),
        Some(new_rc)
    );
}
