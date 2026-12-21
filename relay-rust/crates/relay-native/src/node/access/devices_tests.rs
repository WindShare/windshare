use super::*;

use windshare_relay_access::CredentialSource;

fn key(source: CredentialSource) -> Credential {
    Credential {
        source,
        principal: [1; 16],
        id: [2; 16],
        name: "device".into(),
        digest: Digest::of(b"device-key"),
        created_at: 1,
        last_used_at: None,
        state: CredentialState::Active,
    }
}

#[test]
fn replacement_index_observes_uses_after_preparation() {
    let key = key(CredentialSource::Configuration);
    let keys = [key.clone()];
    let devices = DeviceKeys::default();
    let previous = CredentialIndex::build(&keys, &devices, &CredentialIndex::default());
    let replacement = CredentialIndex::build(&keys, &devices, &previous);
    previous.get(key.digest).unwrap().record_use(2);
    assert_eq!(
        replacement.by_id(key.id).unwrap().snapshot().last_used_at,
        Some(2)
    );
}

fn stored(keys: impl IntoIterator<Item = Credential>) -> DeviceKeys {
    DeviceKeys(
        keys.into_iter()
            .map(|key| DeviceCredential { key, account: None })
            .collect(),
    )
}

#[test]
fn inventory_tracks_use_across_aliases_but_not_different_material_with_the_same_id() {
    let issued = key(CredentialSource::OwnerDevice);
    let devices = stored([issued.clone()]);
    let initial = CredentialIndex::build(&[], &devices, &CredentialIndex::default());
    let mut alias = key(CredentialSource::Configuration);
    alias.id = [3; 16];
    let aliased = CredentialIndex::build(&[alias.clone()], &devices, &initial);
    initial.get(issued.digest).unwrap().record_use(2);
    assert_eq!(
        aliased.managed(issued.id).unwrap().snapshot().last_used_at,
        Some(2)
    );
    assert!(aliased.managed(alias.id).is_none());
    assert!(aliased.by_id(issued.id).is_none());
    assert_eq!(aliased.get(issued.digest).unwrap().value.id, alias.id);

    let mut rotated = key(CredentialSource::Configuration);
    rotated.digest = Digest::of(b"replacement");
    let replaced = CredentialIndex::build(&[rotated.clone()], &devices, &aliased);
    let replacement = replaced.get(rotated.digest).unwrap();
    assert_eq!(replacement.snapshot().last_used_at, None);
    replacement.record_use(3);
    let original = replaced.managed(issued.id).unwrap().snapshot();
    assert_eq!(original.last_used_at, Some(2));
    assert_eq!(original.digest, issued.digest);
    let restored = CredentialIndex::build(&[], &devices, &replaced);
    assert_eq!(restored.by_id(issued.id).unwrap().snapshot(), original);
}

#[test]
fn a_revoked_configuration_copy_cannot_hide_an_occupied_slot() {
    let issued = key(CredentialSource::AccountDevice);
    let mut revoked = key(CredentialSource::Configuration);
    revoked.id = [3; 16];
    revoked.revoke(5);
    let devices = stored([issued.clone(), revoked.clone()]);
    let index = CredentialIndex::build(&[], &devices, &CredentialIndex::default());

    // The administrator must still be able to release a durable slot even
    // after the configuration copy that disabled its key has been removed.
    assert!(!index.active(issued.id));
    assert_eq!(index.managed(issued.id).unwrap().snapshot(), issued);
    assert_eq!(index.active_inventory().count(), 1);
    assert_eq!(
        index.revoked_before(None).next().unwrap().snapshot(),
        revoked
    );
    assert!(index.revoked_before(Some((5, revoked.id))).next().is_none());
}
