use super::*;
#[path = "account_admin_tests.rs"]
mod account_admin;
#[path = "block_sync_tests.rs"]
mod block_sync;
#[path = "contract_vectors_tests.rs"]
mod contract_vectors;
#[path = "monitoring/history_tests.rs"]
mod monitoring_history;

#[path = "usage/daily_tests.rs"]
mod daily_relay_usage;
#[path = "device_login_tests.rs"]
mod device_login;
#[path = "entitlement_snapshot_tests.rs"]
mod entitlement_snapshot;
#[path = "fleet/workflow_tests.rs"]
mod fleet_workflow;
#[path = "governance_tests.rs"]
mod governance;
#[path = "node_load_tests.rs"]
mod node_load;
#[path = "observability_tests.rs"]
mod observability;
#[path = "password_flow_tests.rs"]
mod password_flow;
#[path = "accounts/priority_tests.rs"]
mod priority;
#[path = "profile_tests.rs"]
mod profile;
#[path = "governance/public_mail_tests.rs"]
mod public_mail;
#[path = "registration_policy_tests.rs"]
mod registration_policy;
#[path = "revocation_tests.rs"]
mod revocations;
#[path = "work_registration_tests.rs"]
mod work_registration;
use crate::{
    accounts::DailyUsageRecord,
    store::{key, load, save},
};
use anyhow::Result;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use ed25519_dalek::SigningKey;
use std::{
    cell::{Cell, RefCell},
    collections::BTreeMap,
    num::NonZeroU64,
    path::PathBuf,
};
use windshare_relay_access::{
    entitlement::{DAY_SECONDS, ENTITLEMENT_LIFETIME},
    ticket::Ticket,
    trust::{self, Generation, TrustStore},
    usage::{
        Batch, Load, RESPONSE_DOMAIN, Reply, ReportBody, ReportResult, USAGE_DOMAIN, UsageRecord,
    },
};

fn manifest_dir() -> PathBuf {
    // Prefer Cargo's runtime CARGO_MANIFEST_DIR so cached test binaries reused
    // across worktrees resolve fixtures in the active checkout.
    std::env::var_os("CARGO_MANIFEST_DIR")
        .map_or_else(|| PathBuf::from(env!("CARGO_MANIFEST_DIR")), PathBuf::from)
}

#[derive(Clone, Default)]
struct Memory {
    records: BTreeMap<String, String>,
    put_count: usize,
    range_deletes: usize,
    revocation_scans: Cell<usize>,
    read_counts: RefCell<BTreeMap<String, usize>>,
    scans: RefCell<Vec<(String, Option<usize>)>>,
}
impl Memory {
    fn reset_reads(&self) {
        self.read_counts.borrow_mut().clear();
        self.scans.borrow_mut().clear();
    }

    fn key_reads(&self, key: &str) -> usize {
        self.read_counts.borrow().get(key).copied().unwrap_or(0)
    }
}
impl Store for Memory {
    fn get(&self, key: &str) -> Result<Option<String>> {
        *self.read_counts.borrow_mut().entry(key.into()).or_default() += 1;
        Ok(self.records.get(key).cloned())
    }
    fn put(&mut self, key: &str, value: &str) -> Result<()> {
        self.records.insert(key.into(), value.into());
        self.put_count += 1;
        Ok(())
    }
    fn delete(&mut self, key: &str) -> Result<()> {
        self.records.remove(key);
        Ok(())
    }
    fn delete_range(&mut self, start: &str, end: &str) -> Result<()> {
        if start <= end {
            self.records
                .retain(|key, _| key.as_str() < start || key.as_str() > end);
            self.range_deletes += 1;
        }
        Ok(())
    }
    fn prune_registration_emails(&mut self, now: u64) -> Result<()> {
        let prefix = format!("{}/", challenges::REGISTRATION_EMAIL_PREFIX);
        for (key, value) in self.scan(&prefix, None)? {
            let proof: serde_json::Value = serde_json::from_str(&value)?;
            if proof["expires_at"]
                .as_u64()
                .is_some_and(|expiry| expiry <= now)
            {
                self.delete(&key)?;
            }
        }
        Ok(())
    }
    fn prune_rate_limits(&mut self, now: u64) -> Result<()> {
        for prefix in ["throttle/", "creation-source/"] {
            for (key, value) in self.scan(prefix, None)? {
                let record: serde_json::Value = serde_json::from_str(&value)?;
                if record["expires_at"].as_u64().unwrap_or(0) <= now {
                    self.delete(&key)?;
                }
            }
        }
        Ok(())
    }
    fn scan_after(
        &self,
        prefix: &str,
        after: Option<&str>,
        limit: Option<usize>,
    ) -> Result<Vec<(String, String)>> {
        self.scans.borrow_mut().push((prefix.into(), limit));
        if prefix == "revocation/" {
            self.revocation_scans.set(self.revocation_scans.get() + 1);
        }
        Ok(self
            .records
            .iter()
            .filter(|(key, _)| {
                key.starts_with(prefix) && after.is_none_or(|after| key.as_str() > after)
            })
            .take(limit.unwrap_or(usize::MAX))
            .map(|(key, value)| (key.clone(), value.clone()))
            .collect())
    }
}
struct Clock {
    now: u64,
    now_count: Cell<usize>,
    next: u64,
    mail_sender: Option<&'static str>,
    peppers: PepperRing,
    work_issuance: WorkIssuance,
}
impl Clock {
    fn reset_now_count(&self) {
        self.now_count.set(0);
    }

    fn now_calls(&self) -> usize {
        self.now_count.get()
    }
}
impl Environment for Clock {
    fn now(&self) -> u64 {
        self.now_count.set(self.now_count.get() + 1);
        self.now
    }
    fn mail_sender(&self) -> Result<&str, MailDisabled> {
        self.mail_sender.ok_or(MailDisabled::MissingSender)
    }
    fn password_peppers(&self) -> &PepperRing {
        &self.peppers
    }

    fn random<const N: usize>(&mut self) -> Result<[u8; N]> {
        self.next += 1;
        let fill = u8::try_from(self.next & 0xff).unwrap();
        let mut out = [fill; N];
        if self.next > u64::from(u8::MAX) {
            let counter = self.next.to_le_bytes();
            let len = N.min(counter.len());
            out[..len].copy_from_slice(&counter[..len]);
        }
        Ok(out)
    }
}
fn listed_node(key: [u8; 32], zone: Zone, region: &str) -> Node {
    let alias = format!("n{:02x}{:02x}", key[0], key[1]);
    let spec = crate::fleet::topology::Spec {
        alias: alias.clone(),
        node_key: URL_SAFE_NO_PAD.encode(key),
        relay: format!("https://{alias}.example"),
        stun: Vec::new(),
        roles: vec![crate::fleet::topology::Role::Relay],
        zone,
        region: region.into(),
        provider: "test".into(),
        operator: "official".into(),
        capacity_mbps: 100,
    };
    Node::new(spec, crate::fleet::NodeState::Active, 1).unwrap()
}

impl Authority<Memory, Clock> {
    fn throttle(
        &mut self,
        source: &str,
        scope: &str,
        burst: u64,
        refill_seconds: u64,
    ) -> Result<()> {
        self.throttle_all([(
            scope,
            admission::ThrottleTarget::Source(source),
            Rate {
                burst,
                refill_seconds,
            },
        )])
    }

    fn register(&mut self, source: &str, request: Registration) -> Result<Session> {
        let mut issuance = std::mem::take(&mut self.environment.work_issuance);
        let outcome = self.register_account(source, request, &mut issuance);
        self.environment.work_issuance = issuance;
        outcome.map(|result| match result {
            RegistrationOutcome::Created(session) | RegistrationOutcome::Existing(session) => {
                session
            }
        })
    }

    fn seed_node(&mut self, id: [u8; 32], zone: Zone, region: &str) -> Node {
        let node = listed_node(id, zone, region);
        save(&mut self.store, &key("node", &id), &node).unwrap();
        node
    }
}

fn signing_fixture_for_root(root_seed: [u8; 32], number: u64) -> Signing {
    let root = SigningKey::from_bytes(&root_seed);
    let key = SigningKey::from_bytes(&[42; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        number,
        key: key.verifying_key().to_bytes(),
        not_before: DAY_SECONDS,
        expires_at: DAY_SECONDS * 30,
    };
    let certificate = URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap());
    Signing {
        generation,
        key,
        certificate,
    }
}
fn signing_fixture(number: u64) -> Signing {
    signing_fixture_for_root([41; 32], number)
}
fn test_peppers() -> PepperRing {
    PepperRing::parse(&format!("v1:{}", URL_SAFE_NO_PAD.encode([0x5a_u8; 32]))).unwrap()
}

fn test_verifier(label: &str) -> PasswordVerifier {
    PasswordVerifier::from_bytes(crate::registration::digest(label))
}

const TEST_SENDER: &str = "noreply@windshare.test";

fn fixture() -> Authority<Memory, Clock> {
    let mut store = Memory::default();
    crate::governance::public_mail::save_check(&mut store, TEST_SENDER, DAY_SECONDS).unwrap();
    store.put_count = 0;
    Authority::new(
        store,
        Clock {
            now: DAY_SECONDS * 2,
            now_count: Cell::new(0),
            next: 10,
            mail_sender: Some(TEST_SENDER),
            peppers: test_peppers(),
            work_issuance: WorkIssuance::default(),
        },
        signing_fixture(1),
    )
    .unwrap()
}
fn setup_secret(secret: u8) -> String {
    URL_SAFE_NO_PAD.encode([secret; 32])
}

fn registration(secret: u8) -> Registration {
    Registration::Apply {
        client_secret: setup_secret(secret),
    }
}

fn inspection(secret: u8) -> Registration {
    Registration::Inspect {
        client_secret: setup_secret(secret),
    }
}

impl Registration {
    fn answer(&mut self, challenge: String, solution: String) {
        *self = Self::Verify {
            client_secret: self.client_secret().to_owned(),
            challenge,
            solution,
        };
    }

    fn change_solution(&mut self, next: String) {
        let Self::Verify { solution, .. } = self else {
            panic!("expected a verification request")
        };
        *solution = next;
    }
}

fn registration_email(request: &Registration) -> EmailVerification {
    EmailVerification::Registration {
        client_secret: request.client_secret().to_owned(),
    }
}

fn profile_email(bearer: &str) -> EmailVerification {
    EmailVerification::Profile {
        bearer: bearer.into(),
    }
}

impl Authority<Memory, Clock> {
    fn deliver_email(
        &mut self,
        source: &str,
        verification: EmailVerification,
        address: &Mailbox,
    ) -> Result<(Challenge, String)> {
        let (_, delivery) = self.prepare_email(source, verification, address.as_str(), &[])?;
        let code = delivery.code().to_owned();
        Ok((
            delivery.accepted(&mut self.store, self.environment.now())?,
            code,
        ))
    }

    fn initialize(
        &mut self,
        provided: &str,
        expected: &str,
        name: &str,
        password: &str,
    ) -> Result<String> {
        self.initialize_admin(provided, expected, name, &test_verifier(password))
    }

    fn register_with_password(
        &mut self,
        source: &str,
        request: Registration,
        name: &str,
        password: &str,
    ) -> Result<Session> {
        let secret = request.client_secret().to_owned();
        self.register(source, request)?;
        self.set_password(source, &secret, name, &test_verifier(password))
    }
}
fn usage_batch(
    authority: &Authority<Memory, Clock>,
    node: &SigningKey,
    account: [u8; 16],
    id: u8,
    seq: u64,
    day: u64,
    bytes: u64,
) -> Vec<u8> {
    let batch = Batch {
        id: [id; 16],
        node: node.verifying_key().to_bytes(),
        issuer: authority.signing.generation.issuer,
        created_at: authority.environment.now(),
        body: ReportBody::Usage {
            seq: NonZeroU64::new(seq).unwrap(),
            records: vec![UsageRecord {
                priority_intervals: Vec::new(),
                account,
                day,
                bytes,
            }],
        },
    };
    trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&batch).unwrap(), node)
}

fn status_batch(
    authority: &Authority<Memory, Clock>,
    node: &SigningKey,
    account: [u8; 16],
    id: u8,
) -> Vec<u8> {
    let batch = Batch {
        id: [id; 16],
        node: node.verifying_key().to_bytes(),
        issuer: authority.signing.generation.issuer,
        created_at: authority.environment.now(),
        body: ReportBody::Status {
            peak_5s_egress_bps: None,
            resident_accounts: vec![account],
            build: None,
            load: Box::new(Load {
                relay_budget: None,
                applied_policy_version: 0,
                resident_shares: 0,
                active_sessions: 1,
                wire_bytes: 0,
                forwarded_bytes: 0,
                admission_refusals: 0,
                connections: None,
            }),
        },
    };
    trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&batch).unwrap(), node)
}
fn reply(authority: &mut Authority<Memory, Clock>, bytes: &[u8]) -> ReportResult {
    let response = authority.usage(bytes).unwrap().reply;
    let body = URL_SAFE_NO_PAD.decode(response.body).unwrap();
    serde_json::from_slice::<Reply<ReportResult>>(
        trust::verify(RESPONSE_DOMAIN, &body, &authority.signing.generation.key).unwrap(),
    )
    .unwrap()
    .result
}

fn status(
    authority: &mut Authority<Memory, Clock>,
    bytes: &[u8],
) -> (
    Vec<windshare_relay_access::usage::AccountEntitlement>,
    windshare_relay_access::usage::NodePolicy,
) {
    let ReportResult::Status {
        entitlements,
        policy,
        ..
    } = reply(authority, bytes)
    else {
        panic!("expected status");
    };
    (entitlements, policy)
}

#[test]
fn setup_retry_reuses_principal_and_refresh_reuses_credential() {
    let mut authority = fixture();
    let first = authority.register("source", registration(1)).unwrap();
    let writes_after_register = authority.store.put_count;
    let retry = authority.register("source", registration(1)).unwrap();
    assert_eq!(authority.store.put_count, writes_after_register);
    assert_eq!(first.account, retry.account);
    assert_eq!(first.credential, retry.credential);
    assert_eq!(
        load::<u64>(&authority.store, "account-count").unwrap(),
        Some(1)
    );
    let mut trusted = TrustStore::default();
    trusted
        .accept(authority.signing.generation, authority.environment.now())
        .unwrap();
    let ticket = Ticket::verify(
        &URL_SAFE_NO_PAD.decode(retry.ticket).unwrap(),
        &trusted,
        authority.environment.now(),
    )
    .unwrap();
    assert_eq!(ticket.credential, first.credential);
    assert_eq!(retry.entitlement, first.entitlement);
}
#[test]
fn late_reports_charge_the_original_day_and_restart_retries_do_not_double_charge() {
    let mut authority = fixture();
    let admin = authority
        .initialize("once", "once", "admin", "correct horse battery")
        .unwrap();
    let session = authority.register("source", registration(1)).unwrap();
    let node = SigningKey::from_bytes(&[3; 32]);
    let node_key = node.verifying_key().to_bytes();
    authority.seed_node(node_key, Zone::Global, "test");
    let settings = Settings {
        daily_bytes: 1000,
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
    let report = usage_batch(&authority, &node, session.account, 1, 1, 1, 700);
    assert_eq!(
        reply(&mut authority, &report),
        ReportResult::UsageReceived {
            acknowledged_seq: 1,
        }
    );
    let refresh = status_batch(&authority, &node, session.account, 2);
    let writes_before_idle = authority.store.put_count;
    let ReportResult::Status {
        entitlements: before,
        acknowledged_seq,
        ..
    } = reply(&mut authority, &refresh)
    else {
        panic!("expected status");
    };
    assert_eq!(acknowledged_seq, 1);
    assert_eq!(before[0].entitlement.remaining_bytes, 1000);
    assert_eq!(before[0].entitlement.version, session.entitlement.version);
    // Queued usage cannot confirm admission; each status heartbeat persists only its node-load row.
    assert_eq!(authority.store.put_count, writes_before_idle + 1);
    let writes_after_status = authority.store.put_count;
    status(&mut authority, &refresh);
    assert_eq!(authority.store.put_count, writes_after_status + 1);
    let store = authority.store.clone();
    authority = Authority::new(store, authority.environment, authority.signing).unwrap();
    let writes_before_retry = authority.store.put_count;
    assert_eq!(
        reply(&mut authority, &report),
        ReportResult::UsageReceived {
            acknowledged_seq: 1,
        }
    );
    // Exact head-of-line retries must be read-only without rewriting the cursor or usage.
    assert_eq!(authority.store.put_count, writes_before_retry);
    assert_eq!(
        load::<DailyUsageRecord>(
            &authority.store,
            &format!("{}/1", key("usage", &session.account))
        )
        .unwrap(),
        Some(DailyUsageRecord {
            bytes: 700,
            version: 1,
            ..Default::default()
        })
    );
    let current = usage_batch(&authority, &node, session.account, 3, 2, 2, 300);
    assert_eq!(
        reply(&mut authority, &current),
        ReportResult::UsageReceived {
            acknowledged_seq: 2,
        }
    );
    let (current, _) = status(&mut authority, &refresh);
    assert_eq!(current[0].entitlement.remaining_bytes, 700);
    assert!(current[0].entitlement.version > before[0].entitlement.version);
    let writes_after_charge = authority.store.put_count;
    authority.environment.now += ENTITLEMENT_LIFETIME - 1;
    let refresh = status_batch(&authority, &node, session.account, 4);
    let (fresh, _) = status(&mut authority, &refresh);
    // Entitlement refreshes stay read-only; the single write persists the node-load heartbeat.
    assert_eq!(authority.store.put_count, writes_after_charge + 1);
    assert_eq!(fresh[0].entitlement.version, current[0].entitlement.version);
    assert!(fresh[0].entitlement.valid_until > current[0].entitlement.valid_until);
    assert_eq!(
        authority
            .node_by_key(&admin, &node_key)
            .unwrap()
            .report
            .unwrap()
            .heartbeat
            .reported_at,
        authority.environment.now
    );

    // Changing the daily allowance limit advances every account's state version immediately.
    authority
        .update_settings(
            &admin,
            &SettingsChanges {
                daily_bytes: Some(2000),
                ..SettingsChanges::default()
            },
        )
        .unwrap();
    let refresh = status_batch(&authority, &node, session.account, 5);
    let (raised, _) = status(&mut authority, &refresh);
    assert_eq!(raised[0].entitlement.remaining_bytes, 1700);
    assert!(raised[0].entitlement.version > fresh[0].entitlement.version);
}

#[test]
fn usage_cursor_bounds_storage_to_one_row_per_node_and_rejects_sequence_anomalies() {
    let mut authority = fixture();
    let session = authority.register("source", registration(1)).unwrap();
    let node = SigningKey::from_bytes(&[13; 32]);
    let node_key = node.verifying_key().to_bytes();
    authority.seed_node(node_key, Zone::Global, "cursor-test");

    let initial_status = status_batch(&authority, &node, session.account, 1);
    assert!(matches!(
        reply(&mut authority, &initial_status),
        ReportResult::Status {
            acknowledged_seq: 0,
            ..
        }
    ));

    let gap = usage_batch(&authority, &node, session.account, 2, 2, 2, 100);
    let events = observability::capture_events(|| {
        let fault = authority
            .usage(&gap)
            .unwrap_err()
            .downcast::<Fault>()
            .unwrap();
        assert!(matches!(fault, Fault::Invalid));
    });
    let rejected = observability::events_named(&events, "node_usage_sequence_rejected");
    assert_eq!(rejected.len(), 1);
    assert_eq!(rejected[0]["fields"]["reason"], "sequence_gap");
    assert_eq!(rejected[0]["fields"]["acknowledged_seq"], 0);

    let first = usage_batch(&authority, &node, session.account, 3, 1, 2, 100);
    assert_eq!(
        reply(&mut authority, &first),
        ReportResult::UsageReceived {
            acknowledged_seq: 1,
        }
    );
    let conflicting = usage_batch(&authority, &node, session.account, 4, 1, 2, 200);
    let events = observability::capture_events(|| {
        assert_eq!(
            reply(&mut authority, &conflicting),
            ReportResult::UsageConflict {
                acknowledged_seq: 1,
            }
        );
    });
    assert_eq!(
        observability::events_named(&events, "node_usage_sequence_conflict").len(),
        1
    );
    // Original batch at seq=1 must still be recognized as an idempotent duplicate after a conflict.
    assert_eq!(
        reply(&mut authority, &first),
        ReportResult::UsageReceived {
            acknowledged_seq: 1,
        }
    );

    let second = usage_batch(&authority, &node, session.account, 5, 2, 2, 250);
    assert_eq!(
        reply(&mut authority, &second),
        ReportResult::UsageReceived {
            acknowledged_seq: 2,
        }
    );

    let stale_events = observability::capture_events(|| {
        let fault = authority
            .usage(&first)
            .unwrap_err()
            .downcast::<Fault>()
            .unwrap();
        assert!(matches!(fault, Fault::Invalid));
    });
    let stale = observability::events_named(&stale_events, "node_usage_sequence_rejected");
    assert_eq!(stale.len(), 1);
    assert_eq!(stale[0]["fields"]["reason"], "stale_sequence");
    assert_eq!(stale[0]["fields"]["acknowledged_seq"], 2);

    assert_eq!(authority.store.scan("batch/", None).unwrap().len(), 0);
    assert_eq!(
        authority.store.scan("usage-cursor/", None).unwrap().len(),
        1
    );
    assert_eq!(
        authority.daily_usage_bytes(&session.account, 2).unwrap(),
        350
    );
}
#[test]
fn credential_revocation_preserves_siblings_and_is_not_reset_by_new_days() {
    let mut authority = fixture();
    let first = authority.register("source", registration(1)).unwrap();
    let second = Credential {
        id: [97; 16],
        account: first.account,
        secret_digest: crate::registration::digest("second"),
        created_at: authority.environment.now(),
        revoked: false,
    };
    save(
        &mut authority.store,
        &key("credential", &second.secret_digest),
        &second,
    )
    .unwrap();
    save(
        &mut authority.store,
        &key("credential-id", &second.id),
        &second.secret_digest,
    )
    .unwrap();
    authority
        .revoke_credential("source", &URL_SAFE_NO_PAD.encode([1; 32]), second.id)
        .unwrap();
    authority.environment.now += DAY_SECONDS;
    assert!(authority.refresh("second").is_err());
    assert!(authority.refresh(&URL_SAFE_NO_PAD.encode([1; 32])).is_ok());
    assert_eq!(authority.revocation_seq().unwrap(), 1);
}
#[test]
fn creation_bursts_do_not_limit_existing_accounts_and_a_fixed_mode_survives_a_milestone() {
    let mut authority = fixture();
    let settings = Settings {
        registration: RegistrationPolicy::Automatic,
        source_rate: Rate {
            burst: 1,
            refill_seconds: 60,
        },
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
    save(&mut authority.store, "account-count", &999u64).unwrap();
    authority.register("source", registration(1)).unwrap();
    assert_eq!(
        authority.settings().unwrap().registration,
        RegistrationPolicy::Automatic
    );
    assert!(authority.store.get("review/1000").unwrap().is_some());
    assert!(
        authority
            .register("source", registration(2))
            .unwrap_err()
            .downcast_ref::<Fault>()
            .is_some_and(|fault| matches!(fault, Fault::RateLimited { .. }))
    );
    assert!(authority.refresh(&URL_SAFE_NO_PAD.encode([1; 32])).is_ok());
    authority.environment.now += 60;
    assert!(authority.register("source", registration(2)).is_ok());
}
#[test]
fn new_account_requirements_follow_milestones_and_available_email_delivery() {
    let mut authority = fixture();
    save(&mut authority.store, "account-count", &999u64).unwrap();
    let first = authority.register("source", registration(1)).unwrap();
    assert_eq!(authority.account_count().unwrap(), 1_000);

    let attempt = |expected, authority: &mut Authority<Memory, Clock>| {
        let error = authority.register("source", registration(2)).unwrap_err();
        let Fault::Verification { challenge } = error.downcast::<Fault>().unwrap() else {
            panic!("expected a registration challenge");
        };
        assert_eq!(challenge.mode, expected);
    };
    attempt(RegistrationMode::ProofOfWork, &mut authority);
    assert_eq!(authority.account_count().unwrap(), 1_000);

    save(&mut authority.store, "account-count", &4_000u64).unwrap();
    for sender in [None, Some("new@windshare.test")] {
        authority.environment.mail_sender = sender;
        let failure = authority.register("source", registration(2)).unwrap_err();
        assert!(matches!(
            failure.downcast_ref::<Fault>(),
            Some(Fault::RegistrationUnavailable)
        ));
    }
    authority.environment.mail_sender = Some(TEST_SENDER);
    assert!(authority.registration_sender().unwrap().is_none());
    crate::governance::public_mail::save_check(
        &mut authority.store,
        TEST_SENDER,
        authority.environment.now,
    )
    .unwrap();
    attempt(RegistrationMode::Email, &mut authority);
    assert_eq!(authority.account_count().unwrap(), 4_000);

    let retry = authority.register("source", registration(1)).unwrap();
    assert_eq!(retry.credential, first.credential);
    assert_eq!(authority.account_count().unwrap(), 4_000);
}
#[test]
fn signing_activation_writes_only_when_generation_changes() {
    let mut authority = fixture();
    let now = authority.environment.now();
    let signing = &authority.signing;
    let store = &mut authority.store;
    assert_eq!(store.put_count, 1);

    signing.activate(store, now).unwrap();
    assert_eq!(store.put_count, 1);
    assert!(
        signing
            .activate(store, signing.generation.expires_at)
            .is_err()
    );
    assert_eq!(store.put_count, 1);

    let next = signing_fixture(2);
    next.activate(store, now).unwrap();
    assert_eq!(store.put_count, 2);
    assert!(signing.activate(store, now).is_err());
    assert_eq!(store.put_count, 2);
}

#[test]
fn signing_activation_refuses_different_root_without_overwriting_generation() {
    let mut authority = fixture();
    let now = authority.environment.now();
    let store = &mut authority.store;
    let second = signing_fixture(2);
    second.activate(store, now).unwrap();
    assert_eq!(store.put_count, 2);

    let foreign = signing_fixture_for_root([99; 32], 3);
    assert!(foreign.activate(store, now).is_err());
    assert_eq!(store.put_count, 2);

    assert!(signing_fixture(1).activate(store, now).is_err());
    second.activate(store, now).unwrap();
    assert_eq!(store.put_count, 2);
}

#[test]
fn initialization_is_consumed_and_signing_rollback_is_refused_after_expiry() {
    let mut authority = fixture();
    let session = authority
        .initialize("init", "init", "administrator", "unique-password-example")
        .unwrap();
    authority.require_admin(&session).unwrap();
    assert!(
        authority
            .initialize("init", "init", "other", "unique-password-example")
            .is_err()
    );
    let mut higher = authority.signing.generation;
    higher.number = 2;
    save(&mut authority.store, "signing-generation", &higher).unwrap();
    assert!(
        authority
            .signing
            .activate(&mut authority.store, authority.environment.now())
            .is_err()
    );
}

#[test]
fn global_creation_rate_limit_preserves_innocent_source_state_and_reports_remaining_wait() {
    let mut authority = fixture();
    let settings = Settings {
        registration: RegistrationPolicy::Automatic,
        source_rate: Rate {
            burst: 1,
            refill_seconds: 600,
        },
        global_rate: Rate {
            burst: 1,
            refill_seconds: 2,
        },
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();

    authority.register("noisy", registration(1)).unwrap();
    authority.environment.now += 1;
    let writes_before = authority.store.put_count;
    for attempt in 0..2 {
        let fault = authority
            .register("innocent", registration(2))
            .unwrap_err()
            .downcast::<Fault>()
            .unwrap();
        assert!(
            matches!(fault, Fault::RateLimited { retry_after: 1 }),
            "attempt {attempt} returned {fault:?}"
        );
    }
    assert_eq!(authority.store.put_count, writes_before);

    authority.environment.now += 1;
    // Prior global-only refusals must not escalate an innocent source to PoW.
    authority.register("innocent", registration(2)).unwrap();

    authority.environment.now += 98;
    let fault = authority
        .register("noisy", registration(3))
        .unwrap_err()
        .downcast::<Fault>()
        .unwrap();
    assert!(matches!(fault, Fault::RateLimited { retry_after: 500 }));
}

#[test]
fn usage_report_rejects_invalid_monthly_relay_budget() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[9; 32]);
    let node_key = node.verifying_key().to_bytes();
    authority.seed_node(node_key, Zone::Global, "test");
    for budget in [
        windshare_relay_access::usage::MonthlyBudget {
            bytes: 1024,
            reset_day_utc: 0,
        },
        windshare_relay_access::usage::MonthlyBudget {
            bytes: windshare_relay_access::usage::MonthlyBudget::MAX_BYTES + 1,
            reset_day_utc: 15,
        },
    ] {
        let invalid = Batch {
            id: [5; 16],
            node: node_key,
            issuer: authority.signing.generation.issuer,
            created_at: authority.environment.now(),
            body: ReportBody::Status {
                peak_5s_egress_bps: None,
                resident_accounts: vec![],
                build: None,
                load: Box::new(Load {
                    relay_budget: Some(budget),
                    applied_policy_version: 0,
                    resident_shares: 0,
                    active_sessions: 0,
                    wire_bytes: 0,
                    forwarded_bytes: 0,
                    admission_refusals: 0,
                    connections: None,
                }),
            },
        };
        let signed = trust::sign(USAGE_DOMAIN, &serde_json::to_vec(&invalid).unwrap(), &node);
        let fault = authority
            .usage(&signed)
            .unwrap_err()
            .downcast::<Fault>()
            .unwrap();
        assert!(matches!(fault, Fault::Invalid));
    }
}
