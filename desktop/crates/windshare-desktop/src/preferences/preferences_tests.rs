use super::*;
use crate::localization::LanguageChoice;
use crate::motion::ShareAnimation;
use gpui::WindowAppearance;
use windshare_ui::{Theme, ThemePreference};

#[test]
fn appearance_follows_system_only_without_an_explicit_choice() {
    for (appearance, expected) in [
        (WindowAppearance::Light, Theme::Light),
        (WindowAppearance::VibrantLight, Theme::Light),
        (WindowAppearance::Dark, Theme::Dark),
        (WindowAppearance::VibrantDark, Theme::Dark),
    ] {
        assert_eq!(ThemePreference::System.resolve(appearance), expected);
        for theme in [Theme::Light, Theme::Dark] {
            assert_eq!(ThemePreference::Explicit(theme).resolve(appearance), theme);
        }
    }
}

fn assert_round_trip<C: PreferenceChoice + PartialEq + std::fmt::Debug>(choices: &[C]) {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("desktop").join(C::KEY);
    let mut settings = Preference::<C>::load_from(Some(path.clone()));
    assert_eq!(settings.choice, C::default());
    assert_eq!(settings.persistence, Persistence::Saved);
    assert!(!path.exists());
    for &choice in choices {
        settings.select(choice);
        assert_eq!(settings.persistence, Persistence::Saved);
        let reopened = Preference::<C>::load_from(Some(path.clone()));
        assert_eq!(reopened.choice, choice);
        assert_eq!(reopened.persistence, Persistence::Saved);
    }
    assert_eq!(fs::read_dir(path.parent().unwrap()).unwrap().count(), 1);
}

#[test]
fn preferences_default_to_system_and_survive_restart() {
    assert_round_trip(&LanguageChoice::ALL);
    assert_round_trip(&ThemePreference::ALL);
}

#[test]
fn share_animation_defaults_to_whirl_and_survives_restart() {
    assert_eq!(ShareAnimation::default(), ShareAnimation::Whirl);
    assert_round_trip(&ShareAnimation::ALL);
}

#[test]
fn notifications_default_to_enabled_and_survive_restart() {
    assert_eq!(
        NotificationsPreference::default(),
        NotificationsPreference::Enabled
    );
    assert_round_trip(&[
        NotificationsPreference::Enabled,
        NotificationsPreference::Disabled,
    ]);
}

#[test]
fn receive_connectivity_defaults_to_auto_and_survives_restart() {
    assert_eq!(
        ReceiveConnectivityPreference::default(),
        ReceiveConnectivityPreference::Auto
    );
    assert_round_trip(&ReceiveConnectivityPreference::ALL);
}

#[test]
fn download_directory_persists_custom_path_and_resets_cleanly() {
    let directory = tempfile::tempdir().unwrap();
    let pref_path = directory.path().join("desktop").join("download_directory");
    let custom_dir = directory.path().join("SavedFiles");

    let mut settings = DownloadDirectorySettings::load_from(Some(pref_path.clone()));
    assert_eq!(settings.custom, None);
    assert_eq!(settings.persistence, Persistence::Saved);

    settings.select(custom_dir.clone());
    assert_eq!(settings.persistence, Persistence::Saved);
    assert_eq!(settings.effective_path(), custom_dir);
    assert_eq!(settings.display_name(), "SavedFiles");

    let reopened = DownloadDirectorySettings::load_from(Some(pref_path.clone()));
    assert_eq!(reopened.custom, Some(custom_dir));

    settings.reset_to_default();
    assert_eq!(settings.persistence, Persistence::Saved);
    assert_eq!(settings.custom, None);
    assert!(!pref_path.exists());
}

#[test]
fn download_directory_preserves_exact_whitespace_and_rejects_corrupt_storage() {
    let directory = tempfile::tempdir().unwrap();
    let pref_path = directory.path().join("desktop").join("download_directory");

    for leaf in [
        "Saved\u{00A0}",
        "Saved\u{3000}",
        "Saved ",
        " Saved",
        "\u{00A0}",
    ] {
        let custom_dir = directory.path().join(leaf);
        let mut settings = DownloadDirectorySettings::load_from(Some(pref_path.clone()));
        settings.select(custom_dir.clone());
        assert_eq!(settings.persistence, Persistence::Saved);
        assert_eq!(settings.effective_path(), custom_dir);
        assert_eq!(settings.destination_path(), custom_dir.to_str().unwrap());

        let reopened = DownloadDirectorySettings::load_from(Some(pref_path.clone()));
        assert_eq!(reopened.persistence, Persistence::Saved);
        assert_eq!(reopened.custom, Some(custom_dir.clone()));
        assert_eq!(reopened.destination_path(), custom_dir.to_str().unwrap());

        // Appending a trailing newline outside the JSON string must not alter
        // the encoded path.
        let mut raw = fs::read_to_string(&pref_path).unwrap();
        raw.push_str("\r\n");
        fs::write(&pref_path, raw).unwrap();
        let edited = DownloadDirectorySettings::load_from(Some(pref_path.clone()));
        assert_eq!(edited.persistence, Persistence::Saved);
        assert_eq!(edited.custom, Some(custom_dir));
    }

    for invalid in [
        b"".as_slice(),
        b"\"\"",
        b"\"   \"",
        b"C:\\plain-unquoted",
        &[0xff],
    ] {
        fs::write(&pref_path, invalid).unwrap();
        let mut settings = DownloadDirectorySettings::load_from(Some(pref_path.clone()));
        assert_eq!(settings.custom, None);
        assert_eq!(settings.persistence, Persistence::LoadFailed);

        let replacement = directory.path().join("Recovered\u{00A0}");
        settings.select(replacement.clone());
        assert_eq!(settings.persistence, Persistence::Saved);
        let reopened = DownloadDirectorySettings::load_from(Some(pref_path.clone()));
        assert_eq!(reopened.custom, Some(replacement));
    }
}

#[test]
fn appearance_and_language_save_independently() {
    let directory = tempfile::tempdir().unwrap();
    let language_path = directory.path().join(LanguageChoice::KEY);
    let appearance_path = directory.path().join(ThemePreference::KEY);
    let mut language = Preference::<LanguageChoice>::load_from(Some(language_path.clone()));
    let mut appearance = AppearanceSettings::load_from(Some(appearance_path.clone()));
    language.select(LanguageChoice::Language(
        crate::localization::Language::English,
    ));
    appearance.select(ThemePreference::Explicit(Theme::Dark));
    assert_eq!(
        Preference::<LanguageChoice>::read(&language_path).unwrap(),
        language.choice
    );
    assert_eq!(
        AppearanceSettings::read(&appearance_path).unwrap(),
        appearance.choice
    );
}

#[test]
fn corrupt_preference_falls_back_and_can_be_replaced() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join(ThemePreference::KEY);
    for invalid in [b"unsupported-theme".as_slice(), b"", &[0xff]] {
        fs::write(&path, invalid).unwrap();
        let mut settings = AppearanceSettings::load_from(Some(path.clone()));
        assert_eq!(settings.choice, ThemePreference::System);
        assert_eq!(settings.persistence, Persistence::LoadFailed);
        let choice = ThemePreference::Explicit(Theme::Dark);
        settings.select(choice);
        assert_eq!(settings.persistence, Persistence::Saved);
        assert_eq!(AppearanceSettings::read(&path).unwrap(), choice);
    }
}

#[test]
fn failed_save_keeps_live_choice_and_can_be_retried() {
    let directory = tempfile::tempdir().unwrap();
    let parent = directory.path().join("blocked");
    fs::write(&parent, "not a directory").unwrap();
    let path = parent.join(ThemePreference::KEY);
    let mut settings = AppearanceSettings::load_from(Some(path.clone()));
    let choice = ThemePreference::Explicit(Theme::Dark);
    settings.select(choice);
    assert_eq!(settings.choice, choice);
    assert_eq!(settings.persistence, Persistence::SaveFailed);
    fs::remove_file(&parent).unwrap();
    settings.select(choice);
    assert_eq!(settings.persistence, Persistence::Saved);
    assert_eq!(AppearanceSettings::read(&path).unwrap(), choice);
}

#[test]
fn unavailable_storage_does_not_prevent_preference_changes() {
    let mut settings = AppearanceSettings::load_from(None);
    assert_eq!(settings.choice, ThemePreference::System);
    assert_eq!(settings.persistence, Persistence::LoadFailed);
    settings.select(ThemePreference::Explicit(Theme::Light));
    assert_eq!(settings.choice, ThemePreference::Explicit(Theme::Light));
    assert_eq!(settings.persistence, Persistence::SaveFailed);
}

#[cfg(unix)]
#[test]
fn unix_save_creates_private_config_directories_without_changing_existing_root() {
    use std::os::unix::fs::PermissionsExt;

    let base = tempfile::tempdir().unwrap();
    fs::set_permissions(base.path(), fs::Permissions::from_mode(0o755)).unwrap();
    let config_root = base.path().join(CONFIG_DIRECTORY);
    let desktop_dir = config_root.join(PREFERENCES_DIRECTORY);
    let path = desktop_dir.join(ThemePreference::KEY);

    let mut settings = AppearanceSettings::load_from(Some(path.clone()));
    settings.select(ThemePreference::Explicit(Theme::Dark));
    assert_eq!(settings.persistence, Persistence::Saved);

    assert_eq!(
        fs::metadata(base.path()).unwrap().permissions().mode() & 0o777,
        0o755
    );
    assert_eq!(
        fs::metadata(&config_root).unwrap().permissions().mode() & 0o777,
        0o700
    );
    assert_eq!(
        fs::metadata(&desktop_dir).unwrap().permissions().mode() & 0o777,
        0o700
    );
    assert_eq!(
        fs::metadata(&path).unwrap().permissions().mode() & 0o777,
        0o600
    );
}
