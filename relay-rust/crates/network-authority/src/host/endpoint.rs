use super::{api::RequestOperation, fleet, mail, maintenance};
use crate::monitoring::Operation;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use windshare_relay_access::bursts::BurstRoute;
use worker::{Method, Request};

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Endpoint {
    Api(Api),
    Admin(Admin),
    Mail(mail::Route),
    Community,
    Quota,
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
    PairingTicket,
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
    History,
    VerifyPublicMail,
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

#[derive(Clone, Copy)]
pub(super) enum BurstBudget {
    Registration,
    Authority(&'static str),
}

pub(super) struct Admission {
    pub(super) access: Access,
    pub(super) budget: BurstBudget,
    operation: &'static str,
}

impl Admission {
    pub(super) const fn burst_route(&self) -> BurstRoute {
        BurstRoute {
            operation: self.operation,
            bucket: match self.budget {
                BurstBudget::Registration => "register",
                BurstBudget::Authority(bucket) => bucket,
            },
        }
    }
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
            (Method::Post, "/v1/accounts/password") => Self::Api(Api::Password),
            (Method::Post, "/v1/accounts/ticket") => Self::Api(Api::Ticket),
            (Method::Post, "/v1/accounts/pairing-ticket") => Self::Api(Api::PairingTicket),
            (Method::Post, "/v1/accounts/profile/nickname") => Self::Api(Api::Nickname),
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
            (Method::Get, "/v1/admin/quota") => Self::Quota,
            (Method::Get, "/v1/admin/history") => Self::Admin(Admin::History),
            (Method::Post, "/v1/admin/public-mail/verify") => Self::Admin(Admin::VerifyPublicMail),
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
            (Method::Post, p) => match mail::Route::parse(p) {
                Some(route) => Self::Mail(route),
                None => Self::Fleet(fleet::Route::parse(p)?),
            },
            _ => return None,
        })
    }

    // Registration has its own binding. All other operations choose a bucket
    // in the general binding, including the shared budget for mail delivery.
    pub(super) const fn admission(self) -> Admission {
        use BurstBudget::{Authority, Registration};
        let (access, budget) = match self {
            Self::Api(Api::Register) => (Access::Public, Registration),
            Self::Api(Api::Login) => (Access::Public, Authority("login")),
            Self::Api(Api::PairingTicket) => (Access::Bearer, Authority("pairing_ticket")),
            Self::Api(Api::Device(_)) => (Access::Browser, Authority("device")),
            Self::Api(Api::Usage) => (Access::NodeReport, Authority("usage")),
            Self::Api(Api::NodeBlocks | Api::Revocations) => {
                (Access::NodeReport, Authority("sync"))
            }
            Self::Api(
                Api::Password | Api::Ticket | Api::Nickname | Api::VerifyEmail | Api::Revoke,
            ) => (Access::Bearer, Authority("account")),
            Self::Mail(mail::Route::Registration) => (Access::Public, Authority("mail")),
            Self::Mail(mail::Route::Profile) => (Access::Bearer, Authority("mail")),
            Self::Mail(mail::Route::PublicTest) => (Access::AdminSession, Authority("mail")),
            Self::Admin(Admin::Initialize | Admin::Login) => {
                (Access::Browser, Authority("admin_login"))
            }
            Self::Admin(Admin::Logout) => (Access::AdminSession, Authority("admin_logout")),
            Self::Quota
            | Self::Admin(
                Admin::Password
                | Admin::Console
                | Admin::History
                | Admin::VerifyPublicMail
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
            | Self::Fleet(fleet::Route::Manage) => (Access::AdminSession, Authority("admin")),
            Self::Api(Api::Prune)
            | Self::Admin(Admin::Seeds)
            | Self::Fleet(fleet::Route::Tick | fleet::Route::Prepare | fleet::Route::Enroll) => {
                (Access::Internal, Authority("internal"))
            }
        };
        Admission {
            access,
            budget,
            operation: self.operation().name(),
        }
    }

    pub(super) const fn operation(self) -> RequestOperation {
        use RequestOperation::{Monitored, TraceOnly};
        match self {
            Self::Api(Api::Device(DeviceAction::Preview)) => Monitored(Operation::PreviewDevice),
            Self::Api(Api::Device(DeviceAction::Approve)) => Monitored(Operation::ApproveDevice),
            Self::Api(Api::Register) => Monitored(Operation::Register),
            Self::Api(Api::Login) => Monitored(Operation::Login),
            Self::Api(Api::Password) => Monitored(Operation::SetPassword),
            Self::Api(Api::Ticket) => Monitored(Operation::RefreshTicket),
            Self::Api(Api::PairingTicket) => Monitored(Operation::PairingTicket),
            Self::Api(Api::Nickname) => Monitored(Operation::SetNickname),
            Self::Api(Api::VerifyEmail) => Monitored(Operation::VerifyEmail),
            Self::Api(Api::Revoke) => Monitored(Operation::RevokeCredential),
            Self::Api(Api::Usage) => Monitored(Operation::ReportUsage),
            Self::Api(Api::NodeBlocks) => Monitored(Operation::SyncBlocks),
            Self::Api(Api::Revocations) => Monitored(Operation::SyncRevocations),
            Self::Mail(mail::Route::Registration) => Monitored(Operation::SendRegistrationEmail),
            Self::Mail(mail::Route::Profile) => Monitored(Operation::SendProfileEmail),
            Self::Api(Api::Prune) => TraceOnly("prune_revocations"),
            Self::Mail(mail::Route::PublicTest) => TraceOnly("admin_send_public_mail"),
            Self::Admin(Admin::Initialize) => TraceOnly("admin_initialize"),
            Self::Admin(Admin::Login) => TraceOnly("admin_login"),
            Self::Admin(Admin::Logout) => TraceOnly("admin_logout"),
            Self::Admin(Admin::Password) => TraceOnly("admin_change_password"),
            Self::Admin(Admin::Console) => TraceOnly("admin_console"),
            Self::Quota => TraceOnly("admin_quota"),
            Self::Admin(Admin::History) => TraceOnly("admin_history"),
            Self::Admin(Admin::VerifyPublicMail) => TraceOnly("admin_verify_public_mail"),
            Self::Admin(Admin::Settings) => TraceOnly("admin_update_settings"),
            Self::Admin(Admin::Accounts) => TraceOnly("admin_list_accounts"),
            Self::Admin(Admin::Lookup) => TraceOnly("admin_lookup_account"),
            Self::Admin(Admin::Account) => TraceOnly("admin_get_account"),
            Self::Admin(Admin::Nodes) => TraceOnly("admin_list_nodes"),
            Self::Admin(Admin::Node) => TraceOnly("admin_get_node"),
            Self::Admin(Admin::Policy) => TraceOnly("admin_set_node_policy"),
            Self::Admin(Admin::Blocks) => TraceOnly("admin_list_blocks"),
            Self::Admin(Admin::Block) => TraceOnly("admin_update_block"),
            Self::Admin(Admin::Dismiss) => TraceOnly("admin_dismiss_review"),
            Self::Admin(Admin::Seeds) => TraceOnly("community_seeds"),
            Self::Community => TraceOnly("admin_community"),
            Self::Discovery(Discovery::Preview) => TraceOnly("admin_preview_node"),
            Self::Discovery(Discovery::Enroll) => TraceOnly("admin_enroll_node"),
            Self::Fleet(fleet::Route::Manage) => TraceOnly("admin_manage_node"),
            Self::Fleet(fleet::Route::Prepare) => TraceOnly("fleet_prepare"),
            Self::Fleet(fleet::Route::Enroll) => TraceOnly("fleet_enroll"),
            Self::Fleet(fleet::Route::Tick) => TraceOnly("fleet_tick"),
        }
    }
}

pub(super) fn encoded_id<const N: usize>(value: &str) -> bool {
    URL_SAFE_NO_PAD.decode_slice(value, &mut [0; N]).ok() == Some(N)
}
