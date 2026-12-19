use super::{fleet, maintenance};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use worker::{Method, Request};

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Endpoint {
    Api(Api),
    Admin(Admin),
    Mail,
    ProfileMail,
    Community,
    Discovery(Discovery),
    Fleet(fleet::Route),
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Discovery {
    Preview,
    Enroll,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum DeviceAction {
    Preview,
    Approve,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Api {
    Device(DeviceAction),
    Register,
    Login,
    Password,
    Ticket,
    Nickname,
    VerifyEmail,
    Revoke,
    Usage,
    NodeBlocks,
    Revocations,
    Prune,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Admin {
    Initialize,
    Login,
    Logout,
    Password,
    Console,
    Settings,
    Accounts,
    Lookup,
    Account,
    Nodes,
    Node,
    Policy,
    Blocks,
    Block,
    Dismiss,
    Seeds,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Access {
    Public,
    Browser,
    AdminSession,
    Bearer,
    NodeReport,
    Internal,
}

pub(super) struct Admission {
    pub(super) access: Access,
    pub(super) bucket: &'static str,
}

impl Endpoint {
    // Both hosts classify the actual method and URL. No client-supplied dispatch
    // header can change the operation that runs inside the transaction.
    pub(super) fn parse(req: &Request) -> Option<Self> {
        let path = req.path();
        Some(match (req.method(), path.as_str()) {
            (Method::Post, "/v1/device/preview") => Self::Api(Api::Device(DeviceAction::Preview)),
            (Method::Post, "/v1/device/approve") => Self::Api(Api::Device(DeviceAction::Approve)),
            (Method::Post, "/v1/accounts") => Self::Api(Api::Register),
            (Method::Post, "/v1/accounts/login") => Self::Api(Api::Login),
            (Method::Post, "/v1/accounts/email") => Self::Mail,
            (Method::Post, "/v1/accounts/password") => Self::Api(Api::Password),
            (Method::Post, "/v1/accounts/ticket") => Self::Api(Api::Ticket),
            (Method::Post, "/v1/accounts/profile/nickname") => Self::Api(Api::Nickname),
            (Method::Post, "/v1/accounts/profile/email") => Self::ProfileMail,
            (Method::Post, "/v1/accounts/profile/email/verify") => Self::Api(Api::VerifyEmail),
            (Method::Post, "/v1/accounts/credentials/revoke") => Self::Api(Api::Revoke),
            (Method::Post, "/v1/node/usage") => Self::Api(Api::Usage),
            (Method::Post, "/v1/node/blocks") => Self::Api(Api::NodeBlocks),
            (Method::Post, "/v1/node/revocations") => Self::Api(Api::Revocations),
            (Method::Post, maintenance::PRUNE_PATH) => Self::Api(Api::Prune),
            (Method::Get, "/internal/community/seeds") => Self::Admin(Admin::Seeds),
            (Method::Post, "/v1/admin/initialize") => Self::Admin(Admin::Initialize),
            (Method::Post, "/v1/admin/login") => Self::Admin(Admin::Login),
            (Method::Post, "/v1/admin/logout") => Self::Admin(Admin::Logout),
            (Method::Post, "/v1/admin/password") => Self::Admin(Admin::Password),
            (Method::Get, "/v1/admin/console") => Self::Admin(Admin::Console),
            (Method::Patch, "/v1/admin/settings") => Self::Admin(Admin::Settings),
            (Method::Get, "/v1/admin/community") => Self::Community,
            (Method::Get, "/v1/admin/accounts") => Self::Admin(Admin::Accounts),
            (Method::Get, "/v1/admin/accounts/lookup") => Self::Admin(Admin::Lookup),
            (Method::Get, "/v1/admin/nodes") => Self::Admin(Admin::Nodes),
            (Method::Post, "/v1/admin/nodes") => Self::Discovery(Discovery::Enroll),
            (Method::Post, "/v1/admin/nodes/discover") => Self::Discovery(Discovery::Preview),
            (Method::Put, "/v1/admin/nodes/policy") => Self::Admin(Admin::Policy),
            (Method::Get, "/v1/admin/blocks") => Self::Admin(Admin::Blocks),
            (Method::Post, "/v1/admin/blocks") => Self::Admin(Admin::Block),
            (Method::Post, "/v1/admin/reviews/dismiss") => Self::Admin(Admin::Dismiss),
            (Method::Get, p)
                if p.strip_prefix("/v1/admin/accounts/")
                    .is_some_and(encoded_id::<16>) =>
            {
                Self::Admin(Admin::Account)
            }
            (Method::Get, p)
                if p.strip_prefix("/v1/admin/nodes/")
                    .is_some_and(encoded_id::<32>) =>
            {
                Self::Admin(Admin::Node)
            }
            (Method::Post, p) => Self::Fleet(fleet::Route::parse(p)?),
            _ => return None,
        })
    }

    // New endpoints must choose both an admission rule and a shared source
    // budget. Public and authenticated mail intentionally share one budget.
    pub(super) const fn admission(self) -> Admission {
        let (access, bucket) = match self {
            Self::Api(Api::Register) => (Access::Public, "register"),
            Self::Api(Api::Login) => (Access::Public, "login"),
            Self::Api(Api::Device(_)) => (Access::Browser, "device"),
            Self::Api(Api::Usage) => (Access::NodeReport, "usage"),
            Self::Api(Api::NodeBlocks | Api::Revocations) => (Access::NodeReport, "sync"),
            Self::Api(
                Api::Password | Api::Ticket | Api::Nickname | Api::VerifyEmail | Api::Revoke,
            ) => (Access::Bearer, "account"),
            Self::Mail => (Access::Public, "mail"),
            Self::ProfileMail => (Access::Bearer, "mail"),
            Self::Admin(Admin::Initialize | Admin::Login) => (Access::Browser, "admin_login"),
            Self::Admin(Admin::Logout) => (Access::AdminSession, "admin_logout"),
            Self::Admin(
                Admin::Password
                | Admin::Console
                | Admin::Settings
                | Admin::Accounts
                | Admin::Lookup
                | Admin::Account
                | Admin::Nodes
                | Admin::Node
                | Admin::Policy
                | Admin::Blocks
                | Admin::Block
                | Admin::Dismiss,
            )
            | Self::Community
            | Self::Discovery(_)
            | Self::Fleet(fleet::Route::Manage) => (Access::AdminSession, "admin"),
            Self::Api(Api::Prune)
            | Self::Admin(Admin::Seeds)
            | Self::Fleet(fleet::Route::Tick | fleet::Route::Prepare | fleet::Route::Enroll) => {
                (Access::Internal, "internal")
            }
        };
        Admission { access, bucket }
    }
}

pub(super) fn encoded_id<const N: usize>(value: &str) -> bool {
    URL_SAFE_NO_PAD.decode_slice(value, &mut [0; N]).ok() == Some(N)
}
