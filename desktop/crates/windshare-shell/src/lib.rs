#[cfg(target_os = "linux")]
pub mod linux;
#[cfg(windows)]
mod windows;

use windshare_activation::InstallChannel;

const DEVELOPMENT_COMMAND_CLSID: u128 = 0xe09c97a5_7670_4317_877f_d14dbf33c9ab;
const RELEASE_COMMAND_CLSID: u128 = 0xc4c39339_1ade_4a87_ae3f_20db91eac9a1;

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
#[path = "lib_tests.rs"]
mod tests;
