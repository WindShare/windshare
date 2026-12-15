use super::*;
use std::os::unix::fs::{MetadataExt, PermissionsExt, symlink};

#[test]
fn locale_matching_selects_chinese_english_and_channel_suffix() {
    assert_eq!(
        localized_label_for(InstallChannel::Release, Some("zh_CN.UTF-8")),
        c"用 WindShare 分享"
    );
    assert_eq!(
        localized_label_for(InstallChannel::Release, Some("ZH-tw")),
        c"用 WindShare 分享"
    );
    assert_eq!(
        localized_label_for(InstallChannel::Release, Some("en_US.UTF-8")),
        c"Share with WindShare"
    );
    assert_eq!(
        localized_label_for(InstallChannel::Release, None),
        c"Share with WindShare"
    );
    assert_eq!(
        localized_label_for(InstallChannel::Development, Some("zh_CN.UTF-8")),
        c"用 WindShare 分享 (Dev)"
    );
    assert_eq!(
        localized_label_for(InstallChannel::Development, Some("en_US.UTF-8")),
        c"Share with WindShare (Dev)"
    );
}

#[test]
fn preferred_locale_respects_gnu_gettext_language_precedence() {
    assert_eq!(
        preferred_locale(None, Some("zh_CN:zh:en_US"), None, Some("en_US.UTF-8")),
        Some("zh_CN")
    );
    assert_eq!(
        preferred_locale(Some("C"), Some("zh_CN:zh"), None, Some("zh_CN.UTF-8")),
        Some("C")
    );
    assert_eq!(
        preferred_locale(None, None, Some("zh_TW.UTF-8"), Some("en_US.UTF-8")),
        Some("zh_TW.UTF-8")
    );
}

#[test]
fn channel_identifiers_stay_distinct_and_match_desktop_app_id() {
    assert_ne!(
        menu_item_name(InstallChannel::Development),
        menu_item_name(InstallChannel::Release)
    );
    assert_ne!(
        provider_type_name(InstallChannel::Development),
        provider_type_name(InstallChannel::Release)
    );
    assert_eq!(
        icon_name(InstallChannel::Development).to_str().unwrap(),
        InstallChannel::Development.desktop_app_id()
    );
    assert_eq!(
        icon_name(InstallChannel::Release).to_str().unwrap(),
        InstallChannel::Release.desktop_app_id()
    );
}

#[test]
fn symlinked_extension_resolves_sibling_executable_in_package_directory() {
    let dir = tempfile::tempdir().unwrap();
    let app_dir = dir.path().join("windshare-pkg");
    let ext_dir = dir.path().join("nautilus-ext");
    fs::create_dir_all(&app_dir).unwrap();
    fs::create_dir_all(&ext_dir).unwrap();
    let exe = app_dir.join("windshare");
    let target_so = app_dir.join("libwindshare_shell.so");
    let link_so = ext_dir.join("libwindshare-nautilus.so");
    fs::write(&exe, b"bin").unwrap();
    fs::set_permissions(&exe, fs::Permissions::from_mode(0o755)).unwrap();
    fs::write(&target_so, b"so").unwrap();
    symlink(&target_so, &link_so).unwrap();

    let resolved = resolve_executable(InstallChannel::Release, None, Some(&link_so), None).unwrap();
    assert_eq!(resolved, fs::canonicalize(&exe).unwrap());
}

#[test]
fn inaccessible_sibling_is_skipped_only_for_automatic_lookup() {
    let dir = tempfile::tempdir().unwrap();
    let sibling = dir.path().join(EXECUTABLE_NAME);
    fs::write(&sibling, b"bin").unwrap();
    // The owner lacks execute permission even though others have it. Root can
    // bypass that distinction when any execute bit is set.
    if fs::metadata(&sibling).unwrap().uid() == 0 {
        return;
    }
    fs::set_permissions(&sibling, fs::Permissions::from_mode(0o601)).unwrap();
    let module = dir.path().join("libwindshare_shell.so");
    let install = dir.path().join(".local/lib/windshare/development");
    fs::create_dir_all(&install).unwrap();
    let fallback = install.join(EXECUTABLE_NAME);
    fs::write(&fallback, b"bin").unwrap();
    fs::set_permissions(&fallback, fs::Permissions::from_mode(0o700)).unwrap();

    let resolve = |explicit| {
        resolve_executable(
            InstallChannel::Development,
            explicit,
            Some(&module),
            Some(dir.path()),
        )
    };
    assert_eq!(resolve(None).unwrap(), fallback);
    assert!(resolve(Some(sibling)).is_err());
}

#[test]
fn executable_override_fails_loudly_when_missing_or_non_executable() {
    let dir = tempfile::tempdir().unwrap();
    let missing = dir.path().join("missing-windshare");
    assert!(resolve_executable(InstallChannel::Development, Some(missing), None, None).is_err());

    let non_exec = dir.path().join("windshare-non-exec");
    fs::write(&non_exec, b"bin").unwrap();
    fs::set_permissions(&non_exec, fs::Permissions::from_mode(0o644)).unwrap();
    assert!(resolve_executable(InstallChannel::Development, Some(non_exec), None, None).is_err());
}

#[test]
fn gobject_and_nautilus_abi_layouts_match_linux_headers() {
    use super::super::ffi::{
        GBoolean, GInterfaceInfo, GList, GPid, GType, GTypeInfo, GTypeInterface,
        NautilusMenuProviderInterface,
    };
    use std::mem::{offset_of, size_of};
    assert_eq!(size_of::<GPid>(), size_of::<libc::pid_t>());
    assert_eq!(size_of::<GBoolean>(), size_of::<libc::c_int>());
    #[cfg(target_pointer_width = "64")]
    {
        assert_eq!(size_of::<GType>(), 8);
        assert_eq!(size_of::<GTypeInfo>(), 72);
        assert_eq!(offset_of!(GTypeInfo, class_size), 0);
        assert_eq!(offset_of!(GTypeInfo, class_init), 24);
        assert_eq!(offset_of!(GTypeInfo, instance_size), 48);
        assert_eq!(offset_of!(GTypeInfo, instance_init), 56);
        assert_eq!(size_of::<GInterfaceInfo>(), 24);
        assert_eq!(size_of::<GTypeInterface>(), 16);
        assert_eq!(size_of::<NautilusMenuProviderInterface>(), 32);
        assert_eq!(
            offset_of!(NautilusMenuProviderInterface, get_file_items),
            16
        );
        assert_eq!(
            offset_of!(NautilusMenuProviderInterface, get_background_items),
            24
        );
        assert_eq!(size_of::<GList>(), 24);
        assert_eq!(offset_of!(GList, data), 0);
        assert_eq!(offset_of!(GList, next), 8);
    }
}
