use crate::monitoring::{Operation, Outcome};
use worker::Response;

pub(super) enum Reply {
    Standard(Response),
    AccountCreated(Response),
    RelayStatus(Response, crate::RelayReceipt),
}

// Console refreshes and maintenance still need trace names, but must not
// contribute traffic or recovery evidence to the dashboard they read.
pub(super) enum RequestOperation {
    Monitored(Operation),
    TraceOnly(&'static str),
}

impl RequestOperation {
    pub(super) const fn name(self) -> &'static str {
        match self {
            Self::Monitored(operation) => operation.name(),
            Self::TraceOnly(name) => name,
        }
    }

    pub(super) fn outcome(self, result: &worker::Result<Reply>) -> Option<Outcome> {
        let Self::Monitored(operation) = self else {
            return None;
        };
        Some(match result {
            Ok(Reply::AccountCreated(_)) => Outcome::AccountCreated,
            Ok(Reply::RelayStatus(_, receipt)) => Outcome::RelayStatus(*receipt),
            Ok(Reply::Standard(response)) => Outcome::Response(operation, response.status_code()),
            Err(_) => Outcome::HandlerError(operation),
        })
    }
}
