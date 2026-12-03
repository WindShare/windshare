use super::{DEVELOPMENT_COMMAND_CLSID, RELEASE_COMMAND_CLSID, command_clsid, command_clsid_for};
use windshare_activation::InstallChannel;

#[test]
fn command_clsid_matches_install_channel_contract() {
    assert_ne!(DEVELOPMENT_COMMAND_CLSID, RELEASE_COMMAND_CLSID);
    assert_eq!(
        command_clsid_for(InstallChannel::Development),
        DEVELOPMENT_COMMAND_CLSID
    );
    assert_eq!(
        command_clsid_for(InstallChannel::Release),
        RELEASE_COMMAND_CLSID
    );
    assert_eq!(
        command_clsid(),
        command_clsid_for(InstallChannel::current())
    );
}
