use super::{
    AccessObject, Database, reply, reply_error,
    route::{Claim, Management},
    store::CloudflareAccessStore,
    trace,
};
use serde_json::{Value, json};
use windshare_relay_access::{Digest, Refusal};
use windshare_relay_console::{
    access::{self, AccessError},
    enrollment_response,
    http::{ConsoleError, required_id, required_str},
    text_id,
};
use worker::{Request, Response, Result};

fn finish<T>(
    result: std::result::Result<T, AccessError<worker::Error>>,
    render: impl FnOnce(T) -> Result<Response>,
) -> Result<Response> {
    match result {
        Ok(value) => render(value),
        Err(AccessError::Rejected(error)) => reply_error(error),
        Err(AccessError::Store(error)) => Err(error),
    }
}

impl AccessObject {
    pub(super) fn claimant(
        &self,
        db: &Database,
        req: &Request,
        route: Claim,
        body: &Value,
        now: u64,
    ) -> Result<Response> {
        let raw_ip = req.headers().get("CF-Connecting-IP")?;
        let source_scope = self.source_bucket_scope(db, "enroll", raw_ip.as_deref(), now)?;
        let mut store = CloudflareAccessStore::new(db, Some(source_scope));
        match route {
            Claim::Enroll => finish(access::enroll(&mut store, body, now), |outcome| {
                if outcome.created {
                    trace(
                        "enrollment_requested",
                        &json!({
                            "enrollment_id": text_id(&outcome.enrollment.id),
                            "device_name": outcome.enrollment.device_name,
                        }),
                    );
                }
                reply(
                    &enrollment_response(&outcome.enrollment, &self.console_origin()?),
                    200,
                )
            }),
            Claim::Poll => finish(
                access::claim(&mut store, body, now),
                |outcome| match outcome {
                    access::ClaimOutcome::Pending { body } => {
                        reply(&body, windshare_relay_console::http::STATUS_ACCEPTED)
                    }
                    access::ClaimOutcome::Issued {
                        enrollment_id,
                        credential_id,
                        mut body,
                    } => {
                        body["role"] = "owner".into();
                        trace(
                            "enrollment_claimed",
                            &json!({
                                "enrollment_id": text_id(&enrollment_id),
                                "credential_id": text_id(&credential_id),
                            }),
                        );
                        reply(&body, 200)
                    }
                },
            ),
            Claim::Install => finish(access::installed(&mut store, body, now), |outcome| {
                if outcome.newly_installed {
                    trace(
                        "enrollment_installed",
                        &json!({
                            "enrollment_id": text_id(&outcome.enrollment_id),
                            "credential_id": text_id(&outcome.credential_id),
                        }),
                    );
                }
                reply(&json!({"ok": true}), 200)
            }),
            Claim::Cancel => finish(access::cancel(&mut store, body, now), |outcome| {
                if outcome.found {
                    trace(
                        "enrollment_cancelled",
                        &json!({"enrollment_id": text_id(&outcome.enrollment_id)}),
                    );
                }
                reply(&json!({"ok": true}), 200)
            }),
        }
    }

    pub(super) fn manage(
        &self,
        route: Management,
        db: &Database,
        req: &Request,
        body: &Value,
        now: u64,
    ) -> Result<Response> {
        let mut store = CloudflareAccessStore::new(db, None);
        match route {
            Management::Session => reply(&json!({"authenticated": true}), 200),
            Management::TurnStatus => Self::turn_status(db, now),
            Management::TurnToggle => Self::toggle_turn(db, body, now),
            Management::TurnLimits => Self::set_turn_limits(db, body, now),
            Management::Logout => Self::logout(db, req),
            Management::Credentials => finish(access::list_active_credentials(&store), |value| {
                reply(&value, 200)
            }),
            Management::History => {
                let cursor = req
                    .url()?
                    .query_pairs()
                    .find_map(|(name, value)| (name == "after").then(|| value.into_owned()));
                finish(
                    access::list_revoked_credentials(&store, cursor.as_deref()),
                    |history| {
                        trace(
                            "credential_history_listed",
                            &json!({"continued": history.continued, "has_more": history.has_more}),
                        );
                        reply(&history.body, 200)
                    },
                )
            }
            Management::Create => {
                let relay = self.env.var("RELAY_URL")?.to_string();
                finish(
                    access::create_service_key(&mut store, body, &relay, now),
                    |created| {
                        trace(
                            "credential_created",
                            &json!({
                                "credential_id": text_id(&created.credential.id),
                                "principal_id": text_id(&created.credential.principal),
                            }),
                        );
                        reply(&created.body, 201)
                    },
                )
            }
            Management::Revoke => finish(
                access::revoke_credential(&mut store, body, now),
                |revoked| {
                    let credential_id = text_id(&revoked.credential.id);
                    if revoked.terminate_shares {
                        db.queue_termination(&credential_id)?;
                    }
                    trace(
                        "credential_revoked",
                        &json!({
                            "credential_id": credential_id,
                            "principal_id": text_id(&revoked.credential.principal),
                            "terminate_shares": revoked.terminate_shares,
                        }),
                    );
                    reply(
                        &json!({"ok": true, "termination_pending": revoked.terminate_shares, "usage": revoked.usage.view()}),
                        200,
                    )
                },
            ),
            Management::Enrollments => finish(access::list_pending_enrollments(&store), |value| {
                reply(&value, 200)
            }),
            Management::Approve => {
                finish(access::approve_owner(&mut store, body, now), |outcome| {
                    trace(
                        "enrollment_approved",
                        &json!({
                            "enrollment_id": text_id(&outcome.enrollment_id),
                            "principal_id": text_id(&CloudflareAccessStore::owner_principal(db)?),
                        }),
                    );
                    reply(&json!({"ok": true}), 200)
                })
            }
        }
    }

    pub(super) fn authorize(db: &Database, body: &Value, now: u64) -> Result<Response> {
        let Ok(digest) = required_id::<32>(body, "digest").map(Digest) else {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        };
        let Ok(share) = required_str(body, "share_id") else {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        };
        if windshare_relay_console::parse_id::<12>(share).is_none() {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        }
        let Some(epoch) = body["epoch"]
            .as_str()
            .filter(|value| value.parse::<std::num::NonZeroU64>().is_ok())
        else {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        };
        let Some(generation) = body["generation"].as_i64().filter(|n| *n >= 0) else {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        };
        let Some(mut credential) = db.credential(digest)? else {
            trace(
                "registration_refused",
                &json!({
                    "share_id": share,
                    "operation_id": body.get("operation_id"),
                    "reason": "unknown_credential",
                }),
            );
            return reply_error(ConsoleError::from_refusal(Refusal::AccessDenied));
        };
        let attribution = match credential.authorize(digest, now) {
            Ok(value) => value,
            Err(error) => {
                trace(
                    "registration_refused",
                    &json!({
                        "share_id": share,
                        "operation_id": body.get("operation_id"),
                        "credential_id": text_id(&credential.id),
                        "principal_id": text_id(&credential.principal),
                        "reason": "revoked_credential",
                    }),
                );
                return reply_error(ConsoleError::from_refusal(error));
            }
        };
        db.save_credential(&credential)?;
        db.track_share(&text_id(&credential.id), share, epoch, generation)?;
        trace(
            "registration_authorized",
            &json!({
                "credential_id": text_id(&credential.id),
                "principal_id": text_id(&credential.principal),
                "share_id": share,
                "generation": generation,
                "operation_id": body.get("operation_id"),
            }),
        );
        reply(&json!({"attribution": attribution}), 200)
    }
}
