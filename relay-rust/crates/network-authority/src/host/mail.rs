use super::{NetworkAuthority, WorkerEnvironment, failure, storage};
use crate::{
    Authority, EmailVerification, Environment, Fault, Mailbox, challenges::CHALLENGE_SECONDS,
};
use serde::Deserialize;
use worker::{
    AbortSignal, Env, Fetch, Method, Request, RequestInit, RequestRedirect, Response, Result,
    web_sys,
};

const DELIVERY_TIMEOUT_MS: u32 = 15_000;

pub(super) struct Webhook {
    url: url::Url,
    token: String,
}

impl Webhook {
    pub(super) fn configured(env: &Env) -> Option<Self> {
        let url = url::Url::parse(&env.var("EMAIL_WEBHOOK_URL").ok()?.to_string()).ok()?;
        let token = env.secret("EMAIL_WEBHOOK_TOKEN").ok()?.to_string();
        (url.scheme() == "https" && !token.trim().is_empty()).then_some(Self { url, token })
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
        let extra_domains = extra_email_domains(&self.env);
        let webhook = Webhook::configured(&self.env);
        let profile_change = matches!(&verification, EmailVerification::Profile { .. });
        let source = request
            .headers()
            .get("X-Authority-Source")?
            .unwrap_or_default();
        let signing = self.signing().map_err(failure)?;
        let peppers = self.peppers().map_err(failure)?;
        let mut database = self.database().map_err(failure)?;
        let admission_store = database.clone();
        let environment = WorkerEnvironment {
            email_delivery_configured: webhook.is_some(),
            peppers,
        };
        let admission_env = environment.clone();
        let outcome = storage::transaction(&self.state, move || {
            let mut authority = Authority::new(admission_store, admission_env, signing)?;
            // Expected admission refusals commit their limiter state.
            match authority.prepare_email(&source, verification, &email, &extra_domains) {
                Ok(value) => Ok(Ok(value)),
                Err(error) => error.downcast::<Fault>().map(Err),
            }
        })
        .map_err(failure)?;
        let (recipient, delivery) = match outcome {
            Ok(value) => value,
            Err(fault) => return super::routes::fault(&fault).map_err(failure),
        };
        let Some(Webhook { url, token }) = webhook else {
            return unavailable();
        };
        let body = serde_json::json!({
            "to": recipient,
            "subject": "Your WindShare verification code",
            "text": format!("Verification code: {}\nThis code expires in {} minutes.", delivery.code(), CHALLENGE_SECONDS / 60),
        })
        .to_string();
        let mut request = Request::new_with_init(
            url.as_str(),
            RequestInit::new()
                .with_method(Method::Post)
                // Workers exposes redirects in manual mode so only the configured provider receives the bearer.
                .with_redirect(RequestRedirect::Manual)
                .with_body(Some(body.into())),
        )?;
        request
            .headers_mut()?
            .set("Authorization", &format!("Bearer {token}"))?;
        request
            .headers_mut()?
            .set("Content-Type", "application/json")?;
        let signal = AbortSignal::from(web_sys::AbortSignal::timeout_with_u32(DELIVERY_TIMEOUT_MS));
        let response = match Fetch::Request(request).send_with_signal(&signal).await {
            Ok(response) => response,
            Err(error) => {
                tracing::warn!(
                    event = "email_delivery_failed",
                    challenge_fingerprint = %delivery.challenge_fingerprint(),
                    %error,
                );
                return unavailable();
            }
        };
        if !(200..300).contains(&response.status_code()) {
            tracing::warn!(
                event = "email_delivery_rejected",
                challenge_fingerprint = %delivery.challenge_fingerprint(),
                status = response.status_code()
            );
            return unavailable();
        }
        let challenge = storage::transaction(&self.state, move || {
            delivery.accepted(&mut database, environment.now())
        })
        .map_err(failure)?;
        if profile_change {
            Response::from_json(&serde_json::json!({"address":recipient,"challenge":challenge}))
        } else {
            Response::from_json(&challenge)
        }
    }
}
