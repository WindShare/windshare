use super::{DEVELOPMENT, INVALID_CHANNEL_MESSAGE, InstallChannel, RELEASE};

#[test]
fn unset_and_known_install_channels_resolve_strictly() {
    assert_eq!(
        InstallChannel::from_env(None),
        Ok(InstallChannel::Development)
    );
    assert_eq!(
        InstallChannel::from_env(Some(DEVELOPMENT)),
        Ok(InstallChannel::Development)
    );
    assert_eq!(
        InstallChannel::from_env(Some(RELEASE)),
        Ok(InstallChannel::Release)
    );
    assert_eq!(InstallChannel::Development.as_str(), DEVELOPMENT);
    assert_eq!(InstallChannel::Release.as_str(), RELEASE);
    assert_eq!(InstallChannel::Development.to_string(), DEVELOPMENT);
    assert_eq!(InstallChannel::Release.to_string(), RELEASE);
    assert_eq!(
        InstallChannel::Development.desktop_app_id(),
        "top.ourworld.WindShare.Development"
    );
    assert_eq!(
        InstallChannel::Release.desktop_app_id(),
        "top.ourworld.WindShare"
    );
    assert_ne!(
        InstallChannel::Development.desktop_app_id(),
        InstallChannel::Release.desktop_app_id()
    );
}

#[test]
fn empty_and_unknown_install_channels_are_rejected() {
    for invalid in [
        "",
        " ",
        "development ",
        " development",
        "Development",
        "Release",
        "RELEASE",
        "prod",
        "canary",
        "../release",
        "release\\extra",
        "C:\\temp",
    ] {
        assert_eq!(
            InstallChannel::from_env(Some(invalid)),
            Err(INVALID_CHANNEL_MESSAGE),
            "expected rejection for {invalid:?}"
        );
    }
}

#[test]
fn current_channel_matches_compiled_env_contract() {
    assert_eq!(
        Ok(InstallChannel::current()),
        InstallChannel::from_env(option_env!("WINDSHARE_INSTALL_CHANNEL"))
    );
}
