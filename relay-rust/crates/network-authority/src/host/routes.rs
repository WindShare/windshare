use super::{
    Instance, WorkerEnvironment,
    api::Reply,
    endpoint::{Admin, Api, Endpoint},
    failure,
    storage::Database,
};
use crate::{
    Authority, Block, Fault, NodePolicyChange, PasswordVerifier, Registration, RegistrationOutcome,
    SettingsChanges,
};
use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::Deserialize;
use worker::{Env, Method, Request, Response};

pub struct Context {
    pub(super) path: String,
    admin_after: Option<String>,
    account_query: Option<String>,
    known_block_version: Option<String>,
    history: Option<super::history::Query>,
    pub(super) method: Method,
    pub(super) source: String,
    pub(super) bearer: String,
    pub(super) session: String,
    device_session: String,
    pub(super) csrf: String,
    pub(super) initialization: String,
    env: Env,
}
pub(super) fn admin_session(cookie: &str) -> &str {
    cookie
        .split(';')
        .find_map(|part| part.trim().strip_prefix("authority_session="))
        .unwrap_or_default()
}

impl Context {
    pub fn new(request: &Request, env: &Env, endpoint: Endpoint) -> worker::Result<Self> {
        let cookie = request.headers().get("Cookie")?.unwrap_or_default();
        let session = admin_session(&cookie).to_owned();
        let path = request.path();
        let parameter = |name: &str| -> worker::Result<Option<String>> {
            Ok(request
                .url()?
                .query_pairs()
                .find_map(|(key, value)| (key == name).then(|| value.into_owned())))
        };
        let admin_after = match endpoint {
            Endpoint::Admin(Admin::Nodes | Admin::Accounts) => parameter("after")?,
            _ => None,
        };
        let account_query = if endpoint == Endpoint::Admin(Admin::Lookup) {
            parameter("q")?
        } else {
            None
        };
        let known_block_version = if endpoint == Endpoint::Admin(Admin::Blocks) {
            parameter("version")?
        } else {
            None
        };
        Ok(Self {
            path,
            history: if endpoint == Endpoint::Admin(Admin::History) {
                Some(super::history::Query {
                    range: parameter("range")?,
                    node: parameter("node")?,
                    start: parameter("start")?,
                })
            } else {
                None
            },
            known_block_version,
            admin_after,
            account_query,
            method: request.method(),
            source: request
                .headers()
                .get("X-Authority-Source")?
                .unwrap_or_default(),
            bearer: bearer(request)?,
            session,
            device_session: cookie
                .split(';')
                .find_map(|part| part.trim().strip_prefix(super::device_login::COOKIE))
                .unwrap_or_default()
                .to_owned(),
            csrf: request.headers().get("X-CSRF-Token")?.unwrap_or_default(),
            initialization: env
                .secret("INITIALIZATION_TOKEN")
                .map_or_else(|_| String::new(), |value| value.to_string()),
            env: env.clone(),
        })
    }
}
pub(super) fn bearer(request: &Request) -> worker::Result<String> {
    Ok(request
        .headers()
        .get("Authorization")?
        .and_then(|value| value.strip_prefix("Bearer ").map(str::to_owned))
        .unwrap_or_default())
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SetNickname {
    nickname: String,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ConfirmEmail {
    email: String,
    challenge: String,
    code: String,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct NodePolicyRequest {
    key: [u8; 32],
    change: NodePolicyChange,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Revoke {
    credential: [u8; 16],
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct DismissReview {
    count: u64,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PasswordLoginRequest {
    username: String,
    password_verifier: PasswordVerifier,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct AdminInitializeRequest {
    token: String,
    username: String,
    password_verifier: PasswordVerifier,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct AdminPasswordChangeRequest {
    current_password_verifier: PasswordVerifier,
    new_password_verifier: PasswordVerifier,
}
pub(super) fn parse<T: serde::de::DeserializeOwned>(bytes: &[u8]) -> Result<T> {
    serde_json::from_slice(bytes).map_err(|_| Fault::Invalid.into())
}
pub fn csrf(session: &str) -> String {
    URL_SAFE_NO_PAD.encode(crate::registration::digest(&format!("csrf/{session}")))
}
pub(super) fn verify_admin_csrf(session: &str, provided: &str) -> Result<(), Fault> {
    if session.is_empty() {
        return Err(Fault::administrator_session_required());
    }
    if provided != csrf(session) {
        return Err(Fault::Denied {
            reason: "csrf".into(),
        });
    }
    Ok(())
}

pub fn dispatch(
    endpoint: Endpoint,
    authority: &mut Authority<Database, WorkerEnvironment>,
    context: Context,
    bytes: &[u8],
    instance: &Instance,
) -> Result<Reply> {
    let api = match endpoint {
        Endpoint::Admin(admin) => {
            return admin_routes(admin, authority, context, bytes, instance).map(Reply::Standard);
        }
        Endpoint::Api(api) => api,
        _ => return Err(Fault::Invalid.into()),
    };
    let Context {
        source,
        bearer,
        device_session,
        env,
        ..
    } = &context;
    let value = match api {
        Api::Prune => {
            authority.prune_revocation_log()?;
            serde_json::json!({})
        }
        Api::Device(action) => {
            return super::device_login::handle(authority, action, source, device_session, bytes)
                .map(Reply::Standard);
        }
        Api::Register => {
            let result = authority.register_account(
                source,
                parse::<Registration>(bytes)?,
                &mut instance.work_issuance.borrow_mut(),
            )?;
            return match result {
                RegistrationOutcome::Created(session) => {
                    Response::from_json(&session).map(Reply::AccountCreated)
                }
                RegistrationOutcome::Existing(session) => {
                    Response::from_json(&session).map(Reply::Standard)
                }
            }
            .map_err(|error| anyhow::anyhow!("{error}"));
        }
        Api::Login => {
            let input: PasswordLoginRequest = parse(bytes)?;
            serde_json::to_value(authority.login(
                source,
                &input.username,
                &input.password_verifier,
            )?)?
        }
        Api::Password => {
            let input: PasswordLoginRequest = parse(bytes)?;
            serde_json::to_value(authority.set_password(
                source,
                bearer,
                &input.username,
                &input.password_verifier,
            )?)?
        }
        Api::Ticket => serde_json::to_value(authority.refresh(bearer)?)?,
        Api::PairingTicket => {
            let parameters = parse::<serde_json::Map<String, serde_json::Value>>(bytes)?;
            ensure!(parameters.is_empty(), Fault::Invalid);
            serde_json::to_value(authority.pairing_ticket(bearer)?)?
        }
        Api::Nickname => {
            let input: SetNickname = parse(bytes)?;
            serde_json::to_value(authority.set_nickname(bearer, &input.nickname)?)?
        }
        Api::VerifyEmail => {
            let input: ConfirmEmail = parse(bytes)?;
            serde_json::to_value(authority.confirm_email(
                bearer,
                &input.email,
                &input.challenge,
                &input.code,
                &super::mail::extra_email_domains(env),
            )?)?
        }
        Api::Revoke => {
            let value: Revoke = parse(bytes)?;
            authority.revoke_credential(source, bearer, value.credential)?;
            serde_json::json!({})
        }
        Api::Revocations => serde_json::to_value(authority.revocations(bytes)?)?,
        Api::Usage => {
            let outcome = authority.usage(bytes)?;
            let response = Response::from_json(&outcome.reply).map_err(failure)?;
            return Ok(match outcome.relay {
                Some(receipt) => Reply::RelayStatus(response, receipt),
                None => Reply::Standard(response),
            });
        }
        Api::NodeBlocks => serde_json::to_value(authority.block_page(bytes)?)?,
    };
    Ok(Reply::Standard(
        Response::from_json(&value).map_err(failure)?,
    ))
}

fn admin_routes(
    admin: Admin,
    authority: &mut Authority<Database, WorkerEnvironment>,
    context: Context,
    bytes: &[u8],
    instance: &Instance,
) -> Result<Response> {
    let Context {
        path,
        admin_after,
        account_query,
        known_block_version,
        method,
        source,
        session,
        csrf: provided,
        initialization,
        env,
        ..
    } = context;
    if method != Method::Get && !matches!(admin, Admin::Initialize | Admin::Login) {
        verify_admin_csrf(&session, &provided)?;
    }
    let mut value = match admin {
        Admin::Seeds => {
            return Response::from_json(&authority.community_seeds(&session)?)
                .map_err(|error| anyhow::anyhow!("{error}"));
        }
        Admin::Initialize => {
            let input: AdminInitializeRequest = parse(bytes)?;
            return signed_in(&authority.initialize_admin(
                &input.token,
                &initialization,
                &input.username,
                &input.password_verifier,
            )?);
        }
        Admin::Login => {
            let input: PasswordLoginRequest = parse(bytes)?;
            return signed_in(&authority.admin_login(
                &source,
                &input.username,
                &input.password_verifier,
            )?);
        }
        Admin::Logout => {
            authority.logout(&session)?;
            return signed_in("");
        }
        Admin::Password => {
            let input: AdminPasswordChangeRequest = parse(bytes)?;
            return signed_in(&authority.change_admin_password(
                &source,
                &session,
                &input.current_password_verifier,
                &input.new_password_verifier,
            )?);
        }
        Admin::Console => {
            authority.require_admin(&session)?;
            let directory = super::fleet::console(authority, &env)?;
            let mut value = authority.console(&session)?;
            value["csrf"] = csrf(&session).into();
            value["directory"] = directory;
            instance.add_metrics(&mut value, &authority.store);
            value
        }
        Admin::History => {
            authority.require_admin(&session)?;
            instance.history_report(
                &authority.store,
                context.history.as_ref().ok_or(Fault::Invalid)?,
            )?
        }
        Admin::VerifyPublicMail => {
            let input: ConfirmEmail = parse(bytes)?;
            serde_json::to_value(authority.confirm_public_mail(
                &session,
                &input.email,
                &input.challenge,
                &input.code,
            )?)?
        }
        Admin::Settings => serde_json::to_value(
            authority.update_settings(&session, &parse::<SettingsChanges>(bytes)?)?,
        )?,
        Admin::Accounts => {
            serde_json::to_value(authority.accounts(&session, admin_after.as_deref())?)?
        }
        Admin::Lookup => serde_json::to_value(
            authority.lookup_account(&session, account_query.as_deref().unwrap_or_default())?,
        )?,
        Admin::Account => serde_json::to_value(
            authority.account_by_id(&session, path.rsplit('/').next().unwrap_or_default())?,
        )?,
        Admin::Nodes => admin_nodes(authority, &env, &session, admin_after.as_deref(), instance)?,
        Admin::Node => {
            let key = node_key(path.rsplit('/').next().unwrap_or_default())?;
            match authority.node_by_key(&session, &key) {
                Ok(details) => super::fleet::node_snapshot(authority, &env, &details)?,
                Err(error)
                    if matches!(error.downcast_ref::<Fault>(), Some(Fault::NodeNotFound)) =>
                {
                    // A missing node is a successful observation of absence. An old
                    // miss must not erase a later enrollment of the same key.
                    let mut missing = serde_json::to_value(Fault::NodeNotFound)?;
                    instance
                        .observations
                        .stamp(&mut authority.store, &mut missing)?;
                    return Ok(Response::from_json(&missing)
                        .map_err(failure)?
                        .with_status(404));
                }
                Err(error) => return Err(error),
            }
        }
        Admin::Policy => {
            let update = parse::<NodePolicyRequest>(bytes)?;
            let node = authority.set_node_policy(&session, &update.key, update.change)?;
            let details = authority.node_details(node)?;
            super::fleet::node_snapshot(authority, &env, &details)?
        }
        Admin::Blocks => {
            authority.require_admin(&session)?;
            let known = known_block_version
                .map(|version| version.parse::<u64>())
                .transpose()
                .map_err(|_| Fault::Invalid)?;
            if known == Some(authority.block_version()?) {
                serde_json::Value::Null
            } else {
                serde_json::to_value(authority.blocks()?)?
            }
        }
        Admin::Block => {
            authority.block(&session, parse::<Block>(bytes)?)?;
            serde_json::to_value(authority.blocks()?)?
        }
        Admin::Dismiss => {
            let input: DismissReview = parse(bytes)?;
            serde_json::to_value(authority.dismiss_review(&session, input.count)?)?
        }
    };
    if matches!(
        admin,
        Admin::Console | Admin::Nodes | Admin::Node | Admin::Policy
    ) {
        instance
            .observations
            .stamp(&mut authority.store, &mut value)?;
    }
    Response::from_json(&value).map_err(|error| anyhow::anyhow!("{error}"))
}
fn admin_nodes(
    authority: &mut Authority<Database, WorkerEnvironment>,
    env: &Env,
    session: &str,
    after: Option<&str>,
    instance: &Instance,
) -> Result<serde_json::Value> {
    if let Some(cursor) = after {
        return Ok(serde_json::to_value(
            authority.nodes(session, Some(node_key(cursor)?))?,
        )?);
    }
    // The first page owns the overview. Keep it in the same transaction as the
    // nodes without scanning reviews or blocks on every refresh.
    authority.require_admin(session)?;
    let directory = super::fleet::console(authority, env)?;
    let mut page = serde_json::to_value(authority.node_page(None)?)?;
    page["directory"] = directory;
    instance.add_metrics(&mut page, &authority.store);
    page["account_count"] = authority.account_count()?.into();
    Ok(page)
}

pub(super) fn node_key(text: &str) -> Result<[u8; 32]> {
    if text.len() != 43 {
        return Err(Fault::Invalid.into());
    }
    let key: [u8; 32] = URL_SAFE_NO_PAD
        .decode(text)
        .map_err(|_| Fault::Invalid)?
        .try_into()
        .map_err(|_| Fault::Invalid)?;
    ensure!(key != [0; 32], Fault::Invalid);
    Ok(key)
}

pub(super) fn signed_in(session: &str) -> Result<Response> {
    let mut response =
        Response::from_json(&serde_json::json!({"csrf":csrf(session)})).map_err(failure)?;
    response.headers_mut().set("Set-Cookie",&format!("authority_session={session}; HttpOnly; Secure; SameSite=Strict; Path=/v1/admin; Max-Age={}",
        if session.is_empty(){0}else{43200})).map_err(failure)?;
    Ok(response)
}
pub fn fault(fault: &Fault) -> Result<Response> {
    let status = match fault {
        Fault::Invalid
        | Fault::InvalidNickname
        | Fault::InvalidEmail
        | Fault::UnsupportedEmail
        | Fault::EmailDeliveryRefused
        | Fault::PublicMailRequired
        | Fault::EmailCodeIncorrect
        | Fault::EmailCodeRejected => 400,
        Fault::Conflict { .. }
        | Fault::RegistrationIssued
        | Fault::RegistrationChanged
        | Fault::RegistrationSending => 409,
        Fault::Denied { .. } => 403,
        Fault::NodeDiscovery { failure } => failure.http_status(),
        Fault::NodeNotFound | Fault::AccountNotFound => 404,
        Fault::RateLimited { .. } | Fault::NicknameCooldown { .. } => 429,
        Fault::Verification { .. } | Fault::RegistrationAvailable => 428,
        Fault::EmailDeliveryUnavailable | Fault::RegistrationUnavailable => 503,
        Fault::EmailDeliveryTimeout => 504,
    };
    let mut response = Response::from_json(fault)
        .map_err(failure)?
        .with_status(status);
    if let Fault::RateLimited { retry_after } = fault {
        response
            .headers_mut()
            .set("Retry-After", &retry_after.to_string())
            .map_err(failure)?;
    }
    Ok(response)
}
