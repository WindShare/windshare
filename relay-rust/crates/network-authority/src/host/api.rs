use super::{activity::Service, fleet, maintenance};
use worker::{Method, Response};

pub(super) enum Reply {
    Standard(Response),
    AccountCreated(Response),
}

#[derive(Clone, Copy, Debug)]
pub(super) enum Route {
    RegistrationEmail,
    ProfileEmail,
    Transaction(Action),
    Fleet(fleet::Route),
    PostRequired,
    NotFound,
}

#[derive(Clone, Copy, Debug)]
pub(super) enum Action {
    Device,
    Register,
    Login,
    Password,
    Ticket,
    Nickname,
    VerifyEmail,
    Revoke,
    Revocations,
    Usage,
    Blocks,
    Admin,
    CommunitySeeds,
    Prune,
}

impl Route {
    pub fn parse(method: &Method, path: &str) -> Self {
        if let Some(route) = fleet::Route::parse(path) {
            return Self::Fleet(route);
        }
        Self::Transaction(match (method, path) {
            (Method::Post, "/v1/accounts/email") => return Self::RegistrationEmail,
            (Method::Post, "/v1/accounts/profile/email") => return Self::ProfileEmail,
            (_, "/v1/accounts/email" | "/v1/accounts/profile/email") => return Self::PostRequired,
            (Method::Get, "/internal/community/seeds") => Action::CommunitySeeds,
            (Method::Post, maintenance::PRUNE_PATH) => Action::Prune,
            (_, path) if path.starts_with("/v1/admin/") => Action::Admin,
            (Method::Post, "/v1/device/preview" | "/v1/device/approve") => Action::Device,
            (Method::Post, "/v1/accounts") => Action::Register,
            (Method::Post, "/v1/accounts/login") => Action::Login,
            (Method::Post, "/v1/accounts/password") => Action::Password,
            (Method::Post, "/v1/accounts/ticket") => Action::Ticket,
            (Method::Post, "/v1/accounts/profile/nickname") => Action::Nickname,
            (Method::Post, "/v1/accounts/profile/email/verify") => Action::VerifyEmail,
            (Method::Post, "/v1/accounts/credentials/revoke") => Action::Revoke,
            (Method::Post, "/v1/node/revocations") => Action::Revocations,
            (Method::Post, "/v1/node/usage") => Action::Usage,
            (Method::Post, "/v1/node/blocks") => Action::Blocks,
            _ => return Self::NotFound,
        })
    }

    // The dispatch table defines the entire monitored surface. Never retain
    // caller-supplied paths or let admin refreshes generate their own traffic.
    pub const fn service(self) -> Option<Service> {
        Some(match self {
            Self::RegistrationEmail | Self::Transaction(Action::Register) => Service::Registration,
            Self::Transaction(Action::Login) => Service::Login,
            Self::Transaction(Action::Ticket) => Service::Tickets,
            Self::ProfileEmail
            | Self::Transaction(
                Action::Password | Action::Nickname | Action::VerifyEmail | Action::Revoke,
            ) => Service::Accounts,
            Self::Transaction(Action::Device) => Service::Devices,
            Self::Transaction(Action::Revocations | Action::Usage | Action::Blocks) => {
                Service::Nodes
            }
            Self::Transaction(Action::Admin | Action::CommunitySeeds | Action::Prune)
            | Self::Fleet(_)
            | Self::NotFound
            | Self::PostRequired => return None,
        })
    }
}
