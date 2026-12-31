use super::api::Service;
use crate::RelayReceipt;

// One closed vocabulary gives each operation a dense recovery slot, its
// existing trace name and exactly one service for historical aggregation.
macro_rules! operations {
    ($($variant:ident => ($service:ident, $name:literal)),+ $(,)?) => {
        #[derive(Clone, Copy, Debug, Eq, PartialEq)]
        pub enum Operation { $($variant),+ }

        impl Operation {
            pub(super) const COUNT: usize = [$(Self::$variant),+].len();

            pub const fn name(self) -> &'static str {
                match self { $(Self::$variant => $name),+ }
            }

            pub(super) const fn service(self) -> Service {
                match self { $(Self::$variant => Service::$service),+ }
            }
        }
    };
}

operations! {
    SendRegistrationEmail => (Registration, "registration_send_email"),
    Register => (Registration, "account_register"),
    Login => (Login, "account_login"),
    RefreshTicket => (Tickets, "account_refresh_ticket"),
    SendProfileEmail => (Accounts, "profile_send_email"),
    SetPassword => (Accounts, "account_set_password"),
    SetNickname => (Accounts, "account_set_nickname"),
    VerifyEmail => (Accounts, "account_verify_email"),
    RevokeCredential => (Accounts, "account_revoke_credential"),
    PreviewDevice => (Devices, "device_preview"),
    ApproveDevice => (Devices, "device_approve"),
    ReportUsage => (Nodes, "node_report_usage"),
    SyncBlocks => (Nodes, "node_sync_blocks"),
    SyncRevocations => (Nodes, "node_sync_revocations"),
}

#[derive(Clone, Copy)]
pub enum Outcome {
    AccountCreated,
    RelayStatus(RelayReceipt),
    Response(Operation, u16),
    HandlerError(Operation),
}

impl From<crate::RelaySample> for Outcome {
    fn from(sample: crate::RelaySample) -> Self {
        Self::RelayStatus(RelayReceipt::Sample(sample))
    }
}

impl Outcome {
    pub(super) fn operation(&self) -> Operation {
        match self {
            Self::AccountCreated => Operation::Register,
            Self::RelayStatus(_) => Operation::ReportUsage,
            Self::Response(operation, _) | Self::HandlerError(operation) => *operation,
        }
    }

    pub(super) fn is_server_error(&self) -> bool {
        matches!(self, Self::Response(_, 500..=599) | Self::HandlerError(_))
    }

    pub(super) fn is_success(&self) -> bool {
        matches!(
            self,
            Self::AccountCreated | Self::RelayStatus(_) | Self::Response(_, 200..=299)
        )
    }
}
