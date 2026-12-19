use super::{NetworkAuthority, failure, now_seconds, storage};
use crate::{
    ConfigurationFault, EmailDelivery, EmailVerification, Fault, MailDisabled, MailFailure,
    MailFailureReason, Mailbox, challenges::CHALLENGE_SECONDS, governance::public_mail, profile,
};
use futures_util::future::{Either, select};
use serde::Deserialize;
use std::{pin::pin, rc::Rc};
use wasm_bindgen::prelude::wasm_bindgen;
use worker::{Env, Method, Response, Result, SendEmail, SendEmailBuilder};

// worker::Delay assumes numeric timer handles, but this Workers runtime returns objects.
// AbortController supplies the signal property required by scheduler.wait's options.
#[wasm_bindgen]
extern "C" {
    #[wasm_bindgen(js_namespace = scheduler, js_name = wait)]
    fn wait_ms(delay: u32, options: &web_sys::AbortController) -> js_sys::Promise;
}

const DELIVERY_TIMEOUT_MS: u32 = 15_000;
const VERIFICATION_SUBJECT: &str = "Your WindShare verification code";

pub(super) struct VerificationMailer {
    binding: SendEmail,
    from: Rc<str>,
}

enum SendFailure {
    Rejected(String),
    Timeout,
}

impl SendFailure {
    fn category(&self) -> MailFailureReason {
        let Self::Rejected(code) = self else {
            return MailFailureReason::Timeout;
        };
        // The binding supplies no reliable reset time or shared scope for quota
        // refusals. Let the next real send try again, without probing the provider.
        match code.as_str() {
            "E_SENDER_NOT_VERIFIED" => MailFailureReason::Configuration(ConfigurationFault::Sender),
            "E_SENDER_DOMAIN_NOT_AVAILABLE" => {
                MailFailureReason::Configuration(ConfigurationFault::DomainUnavailable)
            }
            "E_SENDER_DOMAIN_NOT_CONFIGURED" => {
                MailFailureReason::Configuration(ConfigurationFault::DomainNotConfigured)
            }
            "E_ACCOUNT_SUSPENDED" => {
                MailFailureReason::Configuration(ConfigurationFault::AccountSuspended)
            }
            "E_RECIPIENT_PLAN_RESTRICTED" => {
                MailFailureReason::Configuration(ConfigurationFault::Plan)
            }
            "E_EMAIL_SENDING_NOT_READY" => MailFailureReason::NotReady,
            "E_DAILY_LIMIT_EXCEEDED" => MailFailureReason::DailyLimit,
            "E_RATE_LIMIT_EXCEEDED" => MailFailureReason::RateLimit,
            // The binding can restrict destinations and suppression can apply to the
            // sender. Neither code identifies a bad inbox or proves a global outage.
            "E_RECIPIENT_NOT_ALLOWED" => MailFailureReason::DeliveryNotAllowed,
            "E_RECIPIENT_SUPPRESSED" => MailFailureReason::AddressSuppressed,
            "E_INTERNAL_SERVER_ERROR" => MailFailureReason::ServiceUnavailable,
            _ => MailFailureReason::Rejected,
        }
    }
}

impl VerificationMailer {
    pub(super) fn sender(&self) -> Rc<str> {
        Rc::clone(&self.from)
    }

    pub(super) fn from_env(env: &Env) -> std::result::Result<Self, MailDisabled> {
        let from = env
            .var("EMAIL_FROM")
            .map_err(|_| MailDisabled::MissingSender)?
            .to_string();
        // The sender belongs to our onboarded domain, outside the recipient allowlist.
        let Ok((local, domain)) = profile::parse_syntax(&from) else {
            tracing::warn!(event = "email_delivery_disabled", reason = "invalid_sender");
            return Err(MailDisabled::InvalidSender);
        };
        // The SDK casts any defined value to SendEmail. A text variable with the
        // same name must not enable email registration in the console.
        let Some(binding) = env.send_email("EMAIL").ok().filter(|binding| {
            binding.is_object()
                && js_sys::Reflect::get(binding, &"send".into())
                    .is_ok_and(|send| send.is_function())
        }) else {
            tracing::warn!(
                event = "email_delivery_disabled",
                reason = "invalid_binding"
            );
            return Err(MailDisabled::InvalidBinding);
        };
        Ok(Self {
            binding,
            from: format!("{local}@{domain}").into(),
        })
    }

    async fn send(
        &self,
        to: &str,
        delivery: &EmailDelivery,
    ) -> std::result::Result<(), SendFailure> {
        let message = SendEmailBuilder::builder(&self.from, to, VERIFICATION_SUBJECT)
            .text(&format!(
                "Verification code: {}\nThis code expires in {} minutes.",
                delivery.code(),
                CHALLENGE_SECONDS / 60,
            ))
            .build();
        // The binding has no cancellation API. A late result must never replace the
        // previous proof after the client has already seen a delivery failure.
        let send = pin!(self.binding.send_with_builder(&message));
        let timer = web_sys::AbortController::new()
            .map_err(|_| SendFailure::Rejected("timer_unavailable".into()))?;
        let deadline = js_sys::futures::JsFuture::from(wait_ms(DELIVERY_TIMEOUT_MS, &timer));
        let result = select(send, deadline).await;
        timer.abort();
        match result {
            Either::Left((Ok(_), _)) => Ok(()),
            Either::Left((Err(error), _)) => {
                // Provider messages can contain the recipient. Log only the service code.
                let code = js_sys::Reflect::get(&error, &"code".into())
                    .ok()
                    .and_then(|value| value.as_string())
                    .unwrap_or_else(|| "binding_error".into());
                Err(SendFailure::Rejected(code))
            }
            Either::Right((Ok(_), _)) => Err(SendFailure::Timeout),
            Either::Right((Err(_), _)) => Err(SendFailure::Rejected("timer_unavailable".into())),
        }
    }
}

pub(super) fn extra_email_domains(env: &Env) -> Vec<String> {
    env.var("EXTRA_EMAIL_DOMAINS").map_or_else(
        |_| Vec::new(),
        |value| Mailbox::parse_extra_domains(&value.to_string()),
    )
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct EmailAddress {
    email: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RegistrationEmail {
    email: String,
    client_secret: String,
}

pub(super) enum Route {
    Registration,
    Profile,
    PublicTest,
}

impl Route {
    pub(super) fn parse(path: &str) -> Option<Self> {
        match path {
            "/v1/accounts/email" => Some(Self::Registration),
            "/v1/accounts/profile/email" => Some(Self::Profile),
            "/v1/admin/public-mail" => Some(Self::PublicTest),
            _ => None,
        }
    }

    fn parse_request(
        &self,
        bytes: &[u8],
        context: &super::routes::Context,
    ) -> anyhow::Result<(String, EmailVerification)> {
        let verification = match self {
            Self::Registration => {
                let input: RegistrationEmail = super::routes::parse(bytes)?;
                return Ok((
                    input.email,
                    EmailVerification::Registration {
                        client_secret: input.client_secret,
                    },
                ));
            }
            Self::PublicTest => {
                super::routes::verify_admin_csrf(&context.session, &context.csrf)?;
                EmailVerification::PublicTest {
                    session: context.session.clone(),
                }
            }
            Self::Profile => EmailVerification::Profile {
                bearer: context.bearer.clone(),
            },
        };
        let input: EmailAddress = serde_json::from_slice(bytes).map_err(|_| Fault::InvalidEmail)?;
        Ok((input.email, verification))
    }
}

impl NetworkAuthority {
    pub(super) async fn email(
        &self,
        route: Route,
        context: super::routes::Context,
        bytes: &[u8],
    ) -> Result<Response> {
        if context.method != Method::Post {
            return Response::error("POST required", 405);
        }
        let (email, verification) = match route.parse_request(bytes, &context) {
            Ok(input) => input,
            Err(error) => {
                return super::routes::fault(&error.downcast::<Fault>().map_err(failure)?)
                    .map_err(failure);
            }
        };
        let source = context.source;
        let outcome = self
            .transact(move |authority, env| {
                // Expected admission refusals commit their limiter state. An already
                // issued registration also takes precedence over missing mail configuration.
                match authority.prepare_email(
                    &source,
                    verification,
                    &email,
                    &extra_email_domains(env),
                ) {
                    Ok(value) => Ok(Ok(value)),
                    Err(error) => error.downcast::<Fault>().map(Err),
                }
            })
            .map_err(failure)?;
        let (recipient, delivery) = match outcome {
            Ok(value) => value,
            Err(fault) => return super::routes::fault(&fault).map_err(failure),
        };
        let Ok(mailer) = &self.mailer else {
            let fault = match route {
                Route::Registration => Fault::RegistrationUnavailable,
                Route::Profile | Route::PublicTest => Fault::EmailDeliveryUnavailable,
            };
            return super::routes::fault(&fault).map_err(failure);
        };
        if let Err(error) = mailer.send(&recipient, &delivery).await {
            // Commit the block and its diagnostic together. A storage failure
            // must not turn a definitive provider refusal into a lost reply.
            let status = MailFailure {
                at: now_seconds(),
                reason: error.category(),
            };
            let generation = delivery.mail_generation;
            let sender = mailer.sender();
            let applied_block = self
                .database()
                .and_then(|mut db| {
                    storage::transaction(&self.state, move || {
                        public_mail::save_failure(&mut db, &sender, generation, status)
                    })
                })
                .unwrap_or_else(|cause| {
                    tracing::warn!(event = "mail_failure_record_failed",
                    challenge_fingerprint = %delivery.challenge_fingerprint(), %cause);
                    None
                });
            // A late refusal from an old sender must not pause a newly verified one.
            let fault = match (&route, status.reason) {
                (Route::Registration, _) if applied_block.is_some() => {
                    Fault::RegistrationUnavailable
                }
                (
                    Route::Registration | Route::Profile,
                    MailFailureReason::DeliveryNotAllowed | MailFailureReason::AddressSuppressed,
                ) => Fault::EmailDeliveryRefused,
                (_, MailFailureReason::Timeout) => Fault::EmailDeliveryTimeout,
                _ => Fault::EmailDeliveryUnavailable,
            };
            let reason = match &error {
                SendFailure::Timeout => "timeout",
                SendFailure::Rejected(code) => code.as_str(),
            };
            tracing::warn!(
                event = "email_delivery_failed",
                challenge_fingerprint = %delivery.challenge_fingerprint(),
                generation, %reason, registration_blocked = applied_block.is_some(),
            );
            return super::routes::fault(&fault).map_err(failure);
        }
        let mut database = self.database().map_err(failure)?;
        let challenge = match storage::transaction(&self.state, move || {
            delivery.accepted(&mut database, now_seconds())
        }) {
            Ok(challenge) => challenge,
            Err(error) => {
                return super::routes::fault(&error.downcast::<Fault>().map_err(failure)?)
                    .map_err(failure);
            }
        };
        if matches!(route, Route::Registration) {
            Response::from_json(&challenge)
        } else {
            Response::from_json(&serde_json::json!({"address":recipient,"challenge":challenge}))
        }
    }
}
