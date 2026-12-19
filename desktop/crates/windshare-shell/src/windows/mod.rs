mod command;
mod factory;

use windshare_activation::InstallChannel;

// The DLL and installer must publish the same command, including direct Cargo builds.
const DEVELOPMENT_COMMAND_CLSID: u128 = parse_clsid(include_str!(
    "../../../../install/windows/contract/development.clsid"
));
const RELEASE_COMMAND_CLSID: u128 = parse_clsid(include_str!(
    "../../../../install/windows/contract/release.clsid"
));

const fn parse_clsid(text: &str) -> u128 {
    match uuid::Uuid::try_parse(text.trim_ascii()) {
        Ok(id) => id.as_u128(),
        Err(_) => panic!("invalid Windows Explorer command CLSID"),
    }
}

pub const fn command_clsid() -> u128 {
    command_clsid_for(InstallChannel::current())
}

const fn command_clsid_for(channel: InstallChannel) -> u128 {
    match channel {
        InstallChannel::Development => DEVELOPMENT_COMMAND_CLSID,
        InstallChannel::Release => RELEASE_COMMAND_CLSID,
    }
}

#[cfg(test)]
#[path = "clsid_tests.rs"]
mod tests;
