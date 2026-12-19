use super::{NetworkAuthority, failure, now_seconds, storage};
use crate::{
    EmailDelivery, EmailVerification, Fault, Mailbox, challenges::CHALLENGE_SECONDS, profile,
};
use futures_util::future::{Either, select};
use serde::Deserialize;
use std::pin::pin;
use wasm_bindgen::prelude::wasm_bindgen;
use worker::{Env, Method, Request, Response, Result, SendEmail, SendEmailBuilder};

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
    from: String,
}

impl VerificationMailer {
    pub(super) fn from_env(env: &Env) -> Option<Self> {
        let from = env.var("EMAIL_FROM").ok()?.to_string();
        // The sender belongs to our onboarded domain, outside the recipient allowlist.
        let Ok((local, domain)) = profile::parse_syntax(&from) else {
            tracing::warn!(event = "email_delivery_disabled", reason = "invalid_sender");
            return None;
        };
        // The SDK casts any defined value to SendEmail. A text variable with the
        // same name must not enable email registration in the console.
        let Some(binding) = env.send_email("EMAIL").ok().filter(|binding| {
            js_sys::Reflect::get(binding, &"send".into()).is_ok_and(|send| send.is_function())
        }) else {
            tracing::warn!(
                event = "email_delivery_disabled",
                reason = "invalid_binding"
            );
            return None;
        };
        Some(Self {
            binding,
            from: format!("{local}@{domain}"),
        })
    }

    async fn send(&self, to: &str, delivery: &EmailDelivery) -> std::result::Result<(), String> {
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
        let timer = web_sys::AbortController::new().map_err(|_| "timer_unavailable")?;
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
                Err(code)
            }
            Either::Right(_) => Err("timeout".into()),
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
struct ProfileEmail {
    email: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RegistrationEmail {
    email: String,
    client_secret: String,
}
fn parse_request(
    bytes: &[u8],
    bearer: Option<String>,
) -> std::result::Result<(String, EmailVerification), Fault> {
    if let Some(bearer) = bearer {
        let input: ProfileEmail = serde_json::from_slice(bytes).map_err(|_| Fault::InvalidEmail)?;
        Ok((input.email, EmailVerification::Profile { bearer }))
    } else {
        let input: RegistrationEmail = serde_json::from_slice(bytes).map_err(|_| Fault::Invalid)?;
        Ok((
            input.email,
            EmailVerification::Registration {
                client_secret: input.client_secret,
            },
        ))
    }
}

fn unavailable() -> Result<Response> {
    super::routes::fault(&Fault::EmailDeliveryUnavailable).map_err(failure)
}
impl NetworkAuthority {
    pub(super) async fn email(
        &self,
        request: &Request,
        bytes: &[u8],
        bearer: Option<String>,
    ) -> Result<Response> {
        if request.method() != Method::Post {
            return Response::error("POST required", 405);
        }
        let (email, verification) = match parse_request(bytes, bearer) {
            Ok(input) => input,
            Err(fault) => return super::routes::fault(&fault).map_err(failure),
        };
        let profile_change = matches!(&verification, EmailVerification::Profile { .. });
        let source = request
            .headers()
            .get("X-Authority-Source")?
            .unwrap_or_default();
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
        let Some(mailer) = &self.mailer else {
            return unavailable();
        };
        if let Err(reason) = mailer.send(&recipient, &delivery).await {
            tracing::warn!(
                event = "email_delivery_failed",
                challenge_fingerprint = %delivery.challenge_fingerprint(),
                %reason,
            );
            return unavailable();
        }
        let mut database = self.database().map_err(failure)?;
        let challenge = storage::transaction(&self.state, move || {
            delivery.accepted(&mut database, now_seconds())
        })
        .map_err(failure)?;
        if profile_change {
            Response::from_json(&serde_json::json!({"address":recipient,"challenge":challenge}))
        } else {
            Response::from_json(&challenge)
        }
    }
}
