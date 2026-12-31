use super::{reply_error, sessions};
use windshare_relay_access::bursts::BurstRoute;
use windshare_relay_console::{
    MAX_BODY_BYTES,
    http::{ConsoleError, STATUS_PAYLOAD_TOO_LARGE, check_mutation_headers},
    parse_id,
};
use worker::{Method, Request, Response, Result};

#[derive(Clone, Copy)]
pub(in crate::platform) enum Route {
    Login,
    Claim(Claim),
    Manage(Management),
}

#[derive(Clone, Copy)]
pub(in crate::platform) enum Claim {
    Enroll,
    Poll,
    Install,
    Cancel,
}

#[derive(Clone, Copy)]
pub(in crate::platform) enum Management {
    Session,
    TurnStatus,
    TurnToggle,
    TurnLimits,
    Logout,
    Credentials,
    History,
    Create,
    Revoke,
    Enrollments,
    Approve,
}

impl Route {
    pub(in crate::platform) fn parse(req: &Request) -> Option<Self> {
        Some(match (req.method(), req.path().as_str()) {
            (Method::Post, "/api/login") => Self::Login,
            (Method::Post, "/api/enrollments") => Self::Claim(Claim::Enroll),
            (Method::Post, "/api/enrollments/claim") => Self::Claim(Claim::Poll),
            (Method::Post, "/api/enrollments/installed") => Self::Claim(Claim::Install),
            (Method::Post, "/api/enrollments/cancel") => Self::Claim(Claim::Cancel),
            (Method::Get, "/api/session") => Self::Manage(Management::Session),
            (Method::Get, "/api/turn/status") => Self::Manage(Management::TurnStatus),
            (Method::Post, "/api/turn/toggle") => Self::Manage(Management::TurnToggle),
            (Method::Post, "/api/turn/limits") => Self::Manage(Management::TurnLimits),
            (Method::Post, "/api/logout") => Self::Manage(Management::Logout),
            (Method::Get, "/api/credentials") => Self::Manage(Management::Credentials),
            (Method::Get, "/api/credentials/revoked") => Self::Manage(Management::History),
            (Method::Post, "/api/credentials") => Self::Manage(Management::Create),
            (Method::Post, "/api/credentials/revoke") => Self::Manage(Management::Revoke),
            (Method::Get, "/api/enrollments") => Self::Manage(Management::Enrollments),
            (Method::Post, "/api/enrollments/approve") => Self::Manage(Management::Approve),
            _ => return None,
        })
    }

    pub(in crate::platform) const fn burst(self) -> BurstRoute {
        let bucket = match self {
            Self::Login => "login",
            Self::Claim(_) => "enrollment",
            Self::Manage(Management::Logout) => "logout",
            Self::Manage(_) => "console",
        };
        let operation = match self {
            Self::Login => "admin_login",
            Self::Claim(Claim::Enroll) => "enrollment_start",
            Self::Claim(Claim::Poll) => "enrollment_poll",
            Self::Claim(Claim::Install) => "enrollment_confirm_install",
            Self::Claim(Claim::Cancel) => "enrollment_cancel",
            Self::Manage(Management::Session) => "admin_session",
            Self::Manage(Management::TurnStatus) => "turn_status",
            Self::Manage(Management::TurnToggle) => "turn_toggle",
            Self::Manage(Management::TurnLimits) => "turn_limits",
            Self::Manage(Management::Logout) => "admin_logout",
            Self::Manage(Management::Credentials) => "list_credentials",
            Self::Manage(Management::History) => "list_revoked_credentials",
            Self::Manage(Management::Create) => "create_credential",
            Self::Manage(Management::Revoke) => "revoke_credential",
            Self::Manage(Management::Enrollments) => "list_enrollments",
            Self::Manage(Management::Approve) => "approve_enrollment",
        };
        BurstRoute { operation, bucket }
    }

    pub(in crate::platform) fn reject(
        self,
        req: &Request,
        origin: &str,
    ) -> Result<Option<Response>> {
        if req.method() == Method::Post {
            let headers = req.headers();
            if let Err(error) = check_mutation_headers(
                &req.path(),
                origin,
                headers.get("Origin")?.as_deref(),
                headers.get("Sec-Fetch-Site")?.as_deref(),
                headers.get("Content-Type")?.as_deref(),
            ) {
                super::trace(
                    "node_console_mutation_refused",
                    &serde_json::json!({
                        "operation": self.burst().operation,
                        "path": req.path(),
                        "status": error.status,
                        "reason": error.code,
                    }),
                );
                return reply_error(error).map(Some);
            }
            if headers
                .get("Content-Length")?
                .and_then(|v| v.parse::<u64>().ok())
                .is_some_and(|n| n > MAX_BODY_BYTES as u64)
            {
                return reply_error(ConsoleError::new(
                    STATUS_PAYLOAD_TOO_LARGE,
                    "body_too_large",
                ))
                .map(Some);
            }
        }
        if matches!(self, Self::Manage(_))
            && sessions::cookie(req)?.is_none_or(|value| parse_id::<32>(&value).is_none())
        {
            return reply_error(ConsoleError::unauthorized("login_required")).map(Some);
        }
        Ok(None)
    }
}
