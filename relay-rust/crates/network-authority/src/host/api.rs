use super::{
    endpoint::{Api, Endpoint},
    mail,
};
use crate::monitoring::Service;
use worker::Response;

pub(super) enum Reply {
    Standard(Response),
    AccountCreated(Response),
    RelayStatus(Response, crate::RelayReceipt),
}

impl Endpoint {
    // The dispatch table defines the entire monitored surface. Never retain
    // caller-supplied paths or let admin refreshes generate their own traffic.
    pub(super) const fn service(self) -> Option<Service> {
        Some(match self {
            Self::Mail(mail::Route::Registration) | Self::Api(Api::Register) => {
                Service::Registration
            }
            Self::Api(Api::Login) => Service::Login,
            Self::Api(Api::Ticket) => Service::Tickets,
            Self::Mail(mail::Route::Profile)
            | Self::Api(Api::Password | Api::Nickname | Api::VerifyEmail | Api::Revoke) => {
                Service::Accounts
            }
            Self::Api(Api::Device(_)) => Service::Devices,
            Self::Api(Api::Revocations | Api::Usage | Api::NodeBlocks) => Service::Nodes,
            Self::Admin(_)
            | Self::Api(Api::Prune)
            | Self::Mail(mail::Route::PublicTest)
            | Self::Fleet(_)
            | Self::Community
            | Self::Discovery(_) => return None,
        })
    }
}
