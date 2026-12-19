use super::*;
use windshare_relay_access::{
    blocks::BlockEntry,
    revocations::{PAGE_ENTRIES, RevocationBody, RevocationResult},
};

type Service = Authority<Memory, Clock>;

fn sibling(service: &mut Service, account: [u8; 16], id: [u8; 16]) -> String {
    let secret = URL_SAFE_NO_PAD.encode(id);
    let digest = crate::registration::digest(&secret);
    let credential = Credential {
        id,
        account,
        secret_digest: digest,
        created_at: service.environment.now,
        revoked: false,
    };
    save(&mut service.store, &key("credential", &digest), &credential).unwrap();
    save(&mut service.store, &key("credential-id", &id), &digest).unwrap();
    secret
}

fn limited(result: Result<()>, wait: u64) {
    assert!(matches!(result.unwrap_err().downcast::<Fault>().unwrap(),
        Fault::RateLimited { retry_after } if retry_after == wait));
}

#[test]
fn invalid_callers_and_targets_spend_only_source_credit() {
    let mut service = fixture();
    let caller = registration(1);
    let account = service.register("a", caller.clone()).unwrap().account;
    let other = service.register("b", registration(2)).unwrap();
    let id = [42; 16];
    sibling(&mut service, account, id);
    for _ in 0..8 {
        assert!(service.revoke_credential("a", "invalid", id).is_err());
    }
    assert!(
        service
            .revoke_credential("a", caller.client_secret(), [0; 16])
            .is_err()
    );
    assert!(
        service
            .revoke_credential("a", caller.client_secret(), other.credential)
            .is_err()
    );
    limited(
        service.revoke_credential("a", caller.client_secret(), id),
        60,
    );
    assert_eq!(
        service
            .store
            .scan("throttle/revoke-account/", None)
            .unwrap(),
        [] as [(String, String); 0]
    );
    assert_eq!(
        service.store.scan("throttle/revoke-global/", None).unwrap(),
        [] as [(String, String); 0]
    );
    assert_eq!(service.revocation_seq().unwrap(), 0);
    service
        .revoke_credential("b", caller.client_secret(), id)
        .unwrap();
}

#[test]
fn changing_sources_cannot_bypass_account_or_global_budgets() {
    let mut service = fixture();
    for user in 1..=7 {
        let source = format!("user-{user}");
        let caller = registration(user);
        let account = service.register(&source, caller.clone()).unwrap().account;
        for device in 1..=11 {
            let mut id = [user; 16];
            id[0] = device + 100;
            sibling(&mut service, account, id);
            let result = service.revoke_credential(
                &format!("{source}-{device}"),
                caller.client_secret(),
                id,
            );
            if user == 7 {
                limited(result, 1);
                break;
            } else if device == 11 {
                limited(result, 60);
            } else {
                result.unwrap();
            }
        }
    }
    assert_eq!(service.revocation_seq().unwrap(), 60);
}

#[test]
fn replay_is_read_only_even_when_history_has_expired() {
    let mut service = fixture();
    let caller = registration(1);
    let account = service.register("a", caller.clone()).unwrap().account;
    let id = [71; 16];
    let secret = sibling(&mut service, account, id);
    let revoke = |service: &mut Service| {
        service
            .revoke_credential("a", caller.client_secret(), id)
            .unwrap();
    };
    revoke(&mut service);
    assert_eq!(service.block_version().unwrap(), 0);
    for blocked in [true, false] {
        service
            .set_block(BlockEntry::Share([1; 12]), blocked)
            .unwrap();
        let before = (service.store.put_count, service.store.records.clone());
        revoke(&mut service);
        assert_eq!(
            before,
            (service.store.put_count, service.store.records.clone())
        );
        assert_eq!(service.revocation_seq().unwrap(), 1);
        service.environment.now += 2 * DAY_SECONDS;
        service.prune_revocation_log().unwrap();
    }
    assert!(service.refresh(&secret).is_err());
    assert!(service.refresh(caller.client_secret()).is_ok());
    assert_eq!(
        pull(&service, 0),
        RevocationResult::Gap {
            floor_seq: 1,
            head_seq: 1
        }
    );
    let mut credentials = vec![
        id,
        [99; 16],
        service.refresh(caller.client_secret()).unwrap().credential,
    ];
    credentials.sort_unstable();
    assert_eq!(
        service
            .revocation_result([1; 32], RevocationBody::Check { credentials })
            .unwrap(),
        RevocationResult::Checked { revoked: vec![id] }
    );
}

fn pull(service: &Service, since_seq: u64) -> RevocationResult {
    service
        .revocation_result([1; 32], RevocationBody::Pull { since_seq })
        .unwrap()
}

#[test]
fn monotone_expiries_allow_bounded_prefix_pruning_and_stable_incremental_pages() {
    let mut service = fixture();
    let start = service.environment.now;
    service.prune_revocation_log().unwrap();
    let first = service.append_revocation([1; 16]).unwrap();
    service.environment.now -= 1;
    let second = service.append_revocation([2; 16]).unwrap();
    assert_eq!(first.expires_at, start + 2 * DAY_SECONDS);
    assert_eq!(second.expires_at, first.expires_at);
    for id in 3..=2113_u128 {
        service.append_revocation(id.to_be_bytes()).unwrap();
    }
    service.prune_revocation_log().unwrap();
    assert_eq!(service.store.revocation_scans.get(), 0);
    assert!(
        matches!(pull(&service, 0), RevocationResult::Page { entries, more: true } if entries.len() == PAGE_ENTRIES && entries.last().unwrap().seq == 1024)
    );
    service.environment.now = first.expires_at;
    let last = service.append_revocation([99; 16]).unwrap();
    assert_eq!(service.store.range_deletes, 1);
    assert_eq!(
        pull(&service, 63),
        RevocationResult::Gap {
            floor_seq: 64,
            head_seq: last.seq
        }
    );
    assert!(
        matches!(pull(&service, 64), RevocationResult::Page { entries, more: true } if entries[0].seq == 65)
    );
    service.prune_revocation_log().unwrap();
    assert_eq!(
        pull(&service, 64),
        RevocationResult::Gap {
            floor_seq: 2112,
            head_seq: last.seq
        }
    );
    service.prune_revocation_log().unwrap();
    assert_eq!(
        pull(&service, 2113),
        RevocationResult::Page {
            entries: vec![last],
            more: false
        }
    );
    assert_eq!(service.store.range_deletes, 3);
    let scans = service.store.revocation_scans.get();
    service.prune_revocation_log().unwrap();
    assert_eq!(service.store.revocation_scans.get(), scans);
    service.environment.now = last.expires_at;
    service.prune_revocation_log().unwrap();
    service.prune_revocation_log().unwrap();
    assert_eq!(service.store.revocation_scans.get(), scans + 1);
    assert_eq!(
        pull(&service, 2113),
        RevocationResult::Gap {
            floor_seq: last.seq,
            head_seq: last.seq
        }
    );
}

#[test]
fn self_revocation_retries_cannot_authorize_sibling_changes() {
    let mut service = fixture();
    let caller = registration(1);
    let session = service.register("a", caller.clone()).unwrap();
    let id = [77; 16];
    let secret = sibling(&mut service, session.account, id);
    let revoke = |service: &mut Service, target| {
        service.revoke_credential("a", caller.client_secret(), target)
    };
    revoke(&mut service, session.credential).unwrap();
    let writes = service.store.put_count;
    revoke(&mut service, session.credential).unwrap();
    assert_eq!(service.store.put_count, writes);
    assert!(revoke(&mut service, id).is_err());
    assert_eq!(service.store.put_count, writes + 1);
    assert_eq!(service.revocation_seq().unwrap(), 1);
    assert!(service.refresh(&secret).is_ok());
    assert!(service.refresh(caller.client_secret()).is_err());
}
