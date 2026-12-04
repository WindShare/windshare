use super::{Preference, PreferenceChoice};
use gpui::{App, BorrowAppContext, Global};
use windshare_host::ReceiveConnectivity;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum ReceiveConnectivityPreference {
    #[default]
    Auto,
    RelayOnly,
    P2pOnly,
}

impl ReceiveConnectivityPreference {
    pub const ALL: [Self; 3] = [Self::Auto, Self::RelayOnly, Self::P2pOnly];

    pub const fn to_host(self) -> ReceiveConnectivity {
        match self {
            Self::Auto => ReceiveConnectivity::Auto,
            Self::RelayOnly => ReceiveConnectivity::RelayOnly,
            Self::P2pOnly => ReceiveConnectivity::P2pOnly,
        }
    }
}

pub type ReceiveConnectivitySettings = Preference<ReceiveConnectivityPreference>;

impl Global for ReceiveConnectivitySettings {}

impl PreferenceChoice for ReceiveConnectivityPreference {
    const KEY: &'static str = "receive_connectivity";

    fn code(self) -> &'static str {
        match self {
            Self::Auto => "auto",
            Self::RelayOnly => "relay-only",
            Self::P2pOnly => "p2p-only",
        }
    }

    fn parse(value: &str) -> Option<Self> {
        match value {
            "auto" => Some(Self::Auto),
            "relay-only" => Some(Self::RelayOnly),
            "p2p-only" => Some(Self::P2pOnly),
            _ => None,
        }
    }
}

pub fn select_receive_connectivity(choice: ReceiveConnectivityPreference, cx: &mut App) {
    cx.update_global::<ReceiveConnectivitySettings, _>(|settings, _| settings.select(choice));
}
