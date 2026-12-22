use super::{HostResult, Loaded, ShareRelayObject, access, failure, io, recovery::Ready};
use crate::{
    persistence,
    revocation::{Authorizations, Retirement},
    runtime::Host,
};
use serde_json::json;
use std::cell::Cell;
use windshare_relay_console::text_id;
use windshare_relay_core::{
    access::{Attribution, RegistrationDecision, RegistrationRequest},
    share::Input,
};
use worker::{Method, Request, RequestInit, Result, WebSocket};

const RETIREMENT_RETRY_MS: u64 = 5_000;

#[derive(Default)]
pub(super) struct Maintenance {
    authorizations: Authorizations,
    retry_at: Cell<u64>,
}

impl Maintenance {
    pub(super) const fn idle(&self, ready: &Ready) -> bool {
        ready.image.revocation.is_idle(&self.authorizations)
    }

    fn retirement(&self, ready: &Ready) -> Option<Retirement> {
        ready.image.revocation.retirement(
            &self.authorizations,
            ready.runtime.registration_credential(io::now()),
        )
    }

    pub(super) fn deadline(&self, ready: &Ready) -> Option<u64> {
        self.retirement(ready)
            .map(|_| self.retry_at.get().max(io::now().0))
    }
}

impl ShareRelayObject {
    pub(super) async fn register(
        &self,
        ws: &WebSocket,
        request: RegistrationRequest,
    ) -> HostResult<()> {
        if !self.with_runtime(|runtime, host| runtime.begin_registration(host, &request))? {
            return Ok(());
        }
        let _pending = self.registrations.authorizations.begin();
        let decision = self.registration_access(ws, &request).await;
        self.with_runtime(|runtime, host| {
            let decision = match decision {
                RegistrationDecision::Granted(Attribution::Credential { credential, .. })
                    if host
                        .database
                        .get::<bool>(&format!("access-stop:{}", text_id(&credential)))?
                        .unwrap_or(false) =>
                {
                    RegistrationDecision::Denied
                }
                decision => decision,
            };
            let authorization = request.resolve(decision, host.now());
            runtime.event(host, Input::Register(authorization))
        })
    }

    async fn registration_access(
        &self,
        ws: &WebSocket,
        request: &RegistrationRequest,
    ) -> RegistrationDecision {
        let connection = request.connection();
        // Authorization records drive revocation. Bind their target before any
        // remote side effect, using the object's restored identity as authority.
        let route = request.registration().route();
        let matches_object = matches!(&*self.loaded.borrow(), Loaded::Ready(ready)
            if route.share_id() == ready.identity.share);
        if !matches_object {
            worker::console_log!(
                "{}",
                json!({"event":"registration_route_refused",
                "operation_id":persistence::tag(connection),
                "share_id":text_id(route.share_id().as_bytes())})
            );
            return RegistrationDecision::Denied;
        }
        let digest = self
            .state
            .get_tags(ws)
            .iter()
            .find_map(|tag| tag.strip_prefix(access::CREDENTIAL_TAG).map(str::to_string));
        let Some(digest) = digest else {
            return RegistrationDecision::Denied;
        };
        let resolve = async {
            let (epoch, generation) = self
                .with_runtime(|_, host| {
                    let next = host.image.revocation.begin()?;
                    host.save_index(next)?;
                    Ok((host.image.epoch.to_string(), next.generation()))
                })
                .map_err(failure)?;
            let body = json!({
                "digest": digest,
                "share_id": text_id(route.share_id().as_bytes()),
                "epoch": epoch,
                "generation": generation,
                "operation_id": persistence::tag(connection),
            });
            let request = Request::new_with_init(
                "https://internal/internal/authorize",
                RequestInit::new()
                    .with_method(Method::Post)
                    .with_body(Some(body.to_string().into())),
            )?;
            let mut response = access::fetch(
                &self.env,
                request,
                super::edge::Operation::Unmetered("authorize_registration"),
            )
            .await?;
            if response.status_code() == 403 {
                return Ok(RegistrationDecision::Denied);
            }
            if response.status_code() != 200 {
                return Ok(RegistrationDecision::SERVICE_UNAVAILABLE);
            }
            let value: serde_json::Value = response.json().await?;
            let attribution =
                serde_json::from_value(value["attribution"].clone()).map_err(failure)?;
            Ok::<_, worker::Error>(RegistrationDecision::Granted(attribution))
        };
        match resolve.await {
            Ok(access) => access,
            Err(error) => {
                worker::console_log!(
                    "{}",
                    json!({"event":"registration_access_unavailable",
                    "operation_id": persistence::tag(connection), "share_id": text_id(route.share_id().as_bytes()),
                    "reason": error.to_string()})
                );
                RegistrationDecision::SERVICE_UNAVAILABLE
            }
        }
    }

    pub(super) async fn retire_registrations(&self) -> Result<()> {
        let (share, epoch, retirement, kernel_deadline) = {
            let loaded = self.loaded.borrow();
            let Loaded::Ready(ready) = &*loaded else {
                return Ok(());
            };
            let Some(retirement) = self.registrations.retirement(ready) else {
                return Ok(());
            };
            (
                *ready.identity.share.as_bytes(),
                ready.image.epoch.to_string(),
                retirement,
                ready.runtime.live_deadline(),
            )
        };
        let now = io::now().0;
        if self.registrations.retry_at.get() > now {
            return Ok(());
        }
        // Access may be unavailable. Preserve any nearer kernel deadline and
        // keep failure of this housekeeping request out of socket recovery.
        self.registrations
            .retry_at
            .set(now.saturating_add(RETIREMENT_RETRY_MS));
        // Only live work needs protection while Access is in flight. Scheduling
        // receipt cleanup here would also arm the speculative retry on success.
        if let Some(deadline) = kernel_deadline {
            self.schedule().await.inspect_err(|error| {
                worker::console_log!(
                    "{}",
                    json!({
                        "platform": "cloudflare", "event": "registration_retirement_schedule_failed",
                        "share_id": text_id(&share), "through": retirement.through,
                        "kernel_deadline_ms": deadline.0, "retry_at": self.registrations.retry_at.get(),
                        "reason": error.to_string(),
                    })
                );
            })?;
        }
        let result = async {
            let body = access::RetireRegistrations {
                share_id: share,
                epoch: epoch.clone(),
                retirement,
            };
            let request = Request::new_with_init(
                "https://internal/internal/retire",
                RequestInit::new()
                    .with_method(Method::Post)
                    .with_body(Some(serde_json::to_string(&body)?.into())),
            )?;
            let response = access::fetch(
                &self.env,
                request,
                super::edge::Operation::Unmetered("retire_registrations"),
            )
            .await?;
            if response.status_code() != 200 {
                return Err(failure(format!(
                    "retirement HTTP {}",
                    response.status_code()
                )));
            }
            self.with_runtime(|_, host| {
                if host.image.epoch.to_string() != epoch {
                    return Ok(());
                }
                let acknowledged = host.image.revocation.acknowledged(retirement);
                if host.image.revocation != acknowledged {
                    host.save_index(acknowledged)?;
                }
                Ok(())
            })
            .map_err(failure)
        }
        .await;
        match result {
            Ok(()) => self.registrations.retry_at.set(0),
            Err(error) => worker::console_log!(
                "{}",
                json!({
                    "platform": "cloudflare", "event": "registration_retirement_retry",
                    "share_id": text_id(&share), "through": retirement.through,
                    "retry_at": self.registrations.retry_at.get(), "reason": error.to_string(),
                })
            ),
        }
        Ok(())
    }
}
