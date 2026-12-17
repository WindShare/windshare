use super::*;
use crate::{Endpoint, node::access::Quota};
use std::path::Path;
use windshare_relay_access::{
    blocks::BlockEntry,
    entitlement::{DAY_SECONDS, Entitlement},
    usage::NodePolicy,
};

const ISSUER: Issuer = [1; 32];
const NOW: u64 = 20 * DAY_SECONDS + 120;

fn open(path: &Path) -> Database {
    let relay = Endpoint::parse("ws://localhost:8787/v2/ws")
        .unwrap()
        .identity;
    Database::open(path, relay).unwrap()
}

fn generation(number: u64) -> Generation {
    Generation {
        issuer: ISSUER,
        number,
        key: [2; 32],
        not_before: NOW - 120,
        expires_at: NOW + 60,
    }
}

fn policy() -> NodePolicy {
    NodePolicy {
        version: 5,
        admission: windshare_relay_access::usage::Admission::Disabled,
        anonymous: false,
    }
}

fn status_report() -> AccessReport {
    AccessReport::Status {
        policy: policy(),
        acknowledged_seq: 0,
    }
}

fn entitlement(account: u8, version: u64, valid_until: u64) -> AccountEntitlement {
    AccountEntitlement {
        account: [account; 16],
        entitlement: Entitlement {
            version,
            day: NOW / DAY_SECONDS,
            valid_until,
            remaining_bytes: u64::MAX,
            remaining_priority_seconds: 600,
        },
    }
}

#[test]
fn startup_restores_durable_access_state_and_rejects_unknown_schema() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("node.db");
    let db = open(&path);
    db.initialize_control(NOW).unwrap();
    let authority = AuthorityState {
        generation: generation(2),
        policy: Some(policy()),
    };
    let mut blocks = Blocks {
        version: 255,
        ..Blocks::default()
    };
    blocks.insert(BlockEntry::Account([3; 16]));
    let live = entitlement(4, 7, NOW + 50);
    let expired = entitlement(5, 8, NOW);
    let mut yesterday = entitlement(6, 9, NOW - 120);
    yesterday.entitlement.day -= 1;
    db.save_access_report(
        authority.generation,
        status_report(),
        vec![live, expired, yesterday],
        NOW,
    )
    .unwrap();
    db.save_blocks(ISSUER, &blocks).unwrap();

    drop(db);
    let db = open(&path);
    let restored = db.initialize_control(NOW).unwrap();
    assert_eq!(restored.authorities, [authority]);
    assert_eq!(restored.blocks, [(ISSUER, blocks.clone())]);
    let live = (
        (ISSUER, live.account),
        Quota::from_snapshot(live.entitlement, NOW),
    );
    let expired = (
        (ISSUER, expired.account),
        Quota::from_snapshot(expired.entitlement, NOW),
    );
    assert_eq!(restored.quotas.len(), 2);
    assert!(restored.quotas.contains(&live));
    assert!(restored.quotas.contains(&expired));
    assert_eq!(
        db.save_authority(generation(1)).unwrap().generation.number,
        2
    );

    let mut latest = blocks.clone();
    latest.version += 1;
    latest.insert(BlockEntry::Share([4; 12]));
    db.save_blocks(ISSUER, &latest).unwrap();
    db.save_blocks(ISSUER, &blocks).unwrap();
    drop(db);

    let db = open(&path);
    let restored = db.initialize_control(NOW + DAY_SECONDS).unwrap();
    assert_eq!(restored.authorities[0].generation, generation(2));
    assert_eq!(restored.authorities[0].policy, Some(policy()));
    assert_eq!(restored.blocks, [(ISSUER, latest)]);
    assert_eq!(restored.quotas, []);

    db.0.connection
        .lock()
        .unwrap()
        .execute(
            "UPDATE host SET format=?1",
            [crate::storage::SCHEMA_VERSION + 1],
        )
        .unwrap();
    drop(db);

    let relay = Endpoint::parse("ws://localhost:8787/v2/ws")
        .unwrap()
        .identity;
    assert!(Database::open(&path, relay).is_err());
}

#[test]
fn status_returns_only_advanced_quotas_and_expiry_survives_restart() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("node.db");
    let db = open(&path);
    db.initialize_control(NOW).unwrap();
    let authority = AuthorityState {
        generation: generation(2),
        policy: Some(policy()),
    };
    let old = entitlement(4, 1_u64 << 63, NOW + 200);
    let newer = entitlement(4, u64::MAX, NOW + 100);
    let other = entitlement(5, 1, NOW + 240);
    assert_eq!(
        db.save_access_report(authority.generation, status_report(), vec![old, other], NOW)
            .unwrap()
            .update
            .quotas
            .len(),
        2
    );
    let saved = db
        .save_access_report(authority.generation, status_report(), vec![newer], NOW + 10)
        .unwrap();
    assert_eq!(
        saved.update.quotas,
        [(
            (ISSUER, newer.account),
            Quota::from_snapshot(newer.entitlement, NOW + 10)
        )]
    );
    let expired_at = NOW + 100;
    db.prune_quotas(expired_at).unwrap();
    drop(db);

    let db = open(&path);
    let restored = db.initialize_control(NOW + 25).unwrap();
    assert_eq!(restored.quotas.len(), 2);
    assert!(restored.quotas.contains(&(
        (ISSUER, newer.account),
        Quota::from_snapshot(newer.entitlement, expired_at)
    )));
    assert_eq!(
        db.save_access_report(
            authority.generation,
            status_report(),
            vec![old, newer],
            expired_at
        )
        .unwrap()
        .update
        .quotas,
        []
    );
    let renewed = entitlement(4, u64::MAX, expired_at + 60);
    assert_eq!(
        db.save_access_report(
            authority.generation,
            status_report(),
            vec![renewed],
            expired_at
        )
        .unwrap()
        .update
        .quotas,
        [(
            (ISSUER, renewed.account),
            Quota::from_snapshot(renewed.entitlement, expired_at)
        )]
    );
    let mut tomorrow = entitlement(4, 1, NOW + DAY_SECONDS + 60);
    tomorrow.entitlement.day += 1;
    assert_eq!(
        db.save_access_report(
            authority.generation,
            status_report(),
            vec![tomorrow],
            expired_at
        )
        .unwrap()
        .update
        .quotas,
        [(
            (ISSUER, tomorrow.account),
            Quota::from_snapshot(tomorrow.entitlement, expired_at)
        )]
    );

    db.prune_quotas(NOW + DAY_SECONDS).unwrap();
    drop(db);
    let db = open(&path);
    let restored = db.initialize_control(NOW).unwrap();
    assert_eq!(restored.quota_day_floor, NOW / DAY_SECONDS + 1);
    assert_eq!(
        restored.quotas,
        [(
            (ISSUER, tomorrow.account),
            Quota::from_snapshot(tomorrow.entitlement, NOW)
        )]
    );
    assert_eq!(
        db.save_access_report(authority.generation, status_report(), vec![old], NOW)
            .unwrap()
            .update
            .quotas,
        []
    );
}

#[test]
fn status_report_tracks_durable_usage_cursor_transitions() {
    let directory = tempfile::tempdir().unwrap();
    let db = open(&directory.path().join("cursor.db"));
    db.initialize_control(NOW).unwrap();
    let authority_gen = generation(1);

    let entitlements = db
        .save_access_report(authority_gen, AccessReport::Entitlements, vec![], NOW)
        .unwrap();
    assert_eq!(entitlements.usage_cursor, None);

    let status_at = |acknowledged_seq| AccessReport::Status {
        policy: policy(),
        acknowledged_seq,
    };
    assert_eq!(
        db.save_access_report(authority_gen, status_at(0), vec![], NOW)
            .unwrap()
            .usage_cursor,
        Some(UsageCursorUpdate::Initialized)
    );
    assert_eq!(
        db.save_access_report(authority_gen, status_at(0), vec![], NOW)
            .unwrap()
            .usage_cursor,
        Some(UsageCursorUpdate::Unchanged)
    );
    assert_eq!(
        db.save_access_report(authority_gen, status_at(5), vec![], NOW)
            .unwrap()
            .usage_cursor,
        Some(UsageCursorUpdate::Advanced)
    );
    // Authority regressions below the durable watermark must neither roll it back nor report an advance.
    assert_eq!(
        db.save_access_report(authority_gen, status_at(3), vec![], NOW)
            .unwrap()
            .usage_cursor,
        Some(UsageCursorUpdate::Unchanged)
    );
    assert_eq!(
        db.save_access_report(authority_gen, status_at(4), vec![], NOW)
            .unwrap()
            .usage_cursor,
        Some(UsageCursorUpdate::Unchanged)
    );
    assert_eq!(
        db.save_access_report(authority_gen, status_at(6), vec![], NOW)
            .unwrap()
            .usage_cursor,
        Some(UsageCursorUpdate::Advanced)
    );
}

#[test]
fn revocation_cursor_is_atomic_and_expiry_cannot_regress_or_be_pruned_after_renewal() {
    use crate::node::access::RevocationState;
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("revocations.db");
    let db = open(&path);
    db.initialize_control(NOW).unwrap();
    let first = RevocationState {
        seq: 255,
        credentials: [([3; 16], NOW), ([4; 16], NOW), ([5; 16], NOW + 60)].into(),
    };
    db.save_revocations(ISSUER, &first).unwrap();
    let next = RevocationState {
        seq: 256,
        credentials: [([3; 16], u64::MAX), ([5; 16], NOW), ([6; 16], NOW + 1)].into(),
    };
    db.0.connection
        .lock()
        .unwrap()
        .execute_batch(
            "CREATE TRIGGER interrupt_page BEFORE INSERT ON access_revocations
         BEGIN SELECT RAISE(ABORT, 'interrupted'); END;",
        )
        .unwrap();
    assert!(db.save_revocations(ISSUER, &next).is_err());
    assert_eq!(
        db.initialize_control(NOW).unwrap().revocations[&ISSUER],
        first
    );
    db.0.connection
        .lock()
        .unwrap()
        .execute_batch("DROP TRIGGER interrupt_page")
        .unwrap();
    db.save_revocations(ISSUER, &next).unwrap();
    assert!(db.save_revocations(ISSUER, &first).is_err());
    drop(db);
    let db = open(&path);
    let snapshot = db.initialize_control(NOW + 30).unwrap();
    let restored = &snapshot.revocations[&ISSUER];
    assert_eq!(restored.seq, 256);
    assert_eq!(restored.credentials[&[4; 16]], NOW);
    assert_eq!(restored.credentials[&[5; 16]], NOW + 60);
    db.delete_revocations(&[(ISSUER, [3; 16]), (ISSUER, [4; 16])], NOW + 30)
        .unwrap();
    let snapshot = db.initialize_control(NOW + 30).unwrap();
    let log = &snapshot.revocations[&ISSUER];
    assert_eq!(log.seq, 256);
    assert_eq!(
        log.credentials,
        [([3; 16], u64::MAX), ([5; 16], NOW + 60), ([6; 16], NOW + 1)].into()
    );
}
