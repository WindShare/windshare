use super::*;
use crate::test_support::Fixture;

#[test]
fn upgrade_reads_committed_wal_while_the_host_owns_the_lease_and_writer() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("authority.sqlite");
    let relay = Fixture::new().identity().relay;
    let host = Database::open(&path, relay).unwrap();
    let generation = host.generation();
    let mut writer = host.0.connection.lock().unwrap();
    let previous_schema = SCHEMA_VERSION - 1;
    let pending = writer.transaction().unwrap();
    pending
        .execute("UPDATE host SET format=?1", [previous_schema])
        .unwrap();
    check_upgrade(&path, Some(relay)).unwrap();
    pending.commit().unwrap();
    let error = check_upgrade(&path, Some(relay)).unwrap_err();
    assert!(error.root_cause().to_string().contains(&format!(
        "current={previous_schema}, target={SCHEMA_VERSION}"
    )));
    writer
        .execute("UPDATE host SET format=?1", [SCHEMA_VERSION])
        .unwrap();
    drop(writer);
    drop(host);
    let reopened = Database::open(&path, relay).unwrap();
    assert_eq!(reopened.generation().get(), generation.get() + 1);
}

#[test]
fn upgrade_leaves_a_checkpointed_database_alone() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("relay #1 100%.sqlite");
    let relay = Fixture::new().identity().relay;
    drop(Database::open(&path, relay).unwrap());
    let before = std::fs::read(&path).unwrap();
    let count = || std::fs::read_dir(directory.path()).unwrap().count();
    let files = count();
    check_upgrade(&path, Some(relay)).unwrap();
    assert_eq!(count(), files);
    assert_eq!(std::fs::read(&path).unwrap(), before);
}

#[test]
fn upgrade_and_startup_reject_the_same_incompatible_ledgers() {
    let relay = Fixture::new().identity().relay;
    for change in [
        "UPDATE host SET format=format+1",
        "UPDATE host SET relay=zeroblob(32)",
        "UPDATE host SET generation=9223372036854775807",
        "DELETE FROM host",
        "DROP TABLE shares",
    ] {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("authority.sqlite");
        let host = Database::open(&path, relay).unwrap();
        host.0
            .connection
            .lock()
            .unwrap()
            .execute_batch(change)
            .unwrap();
        drop(host);
        let preflight = check_upgrade(&path, Some(relay)).expect_err(change);
        let startup = Database::open(&path, relay).err().expect(change);
        assert_eq!(
            preflight.root_cause().to_string(),
            startup.root_cause().to_string(),
            "{change}"
        );
    }
}

#[test]
fn upgrade_distinguishes_empty_storage_from_broken_paths_and_foreign_data() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("authority.sqlite");
    check_upgrade(&path, None).unwrap();
    assert_eq!(std::fs::read_dir(directory.path()).unwrap().count(), 0);
    assert!(check_upgrade(directory.path(), None).is_err());
    assert!(check_upgrade(&directory.path().join("absent/authority.sqlite"), None).is_err());
    let missing = directory.path().join("incomplete.sqlite");
    std::fs::write(directory.path().join("incomplete.sqlite-wal"), b"pending").unwrap();
    assert!(check_upgrade(&missing, None).is_err());
    assert!(Database::open(&missing, Fixture::new().identity().relay).is_err());
    assert!(!missing.exists());
    std::fs::File::create(&path).unwrap();
    check_upgrade(&path, None).unwrap();
    assert_eq!(std::fs::metadata(&path).unwrap().len(), 0);
    let other = Connection::open(&path).unwrap();
    other.execute("CREATE TABLE foreign_data(x)", []).unwrap();
    assert!(check_upgrade(&path, None).is_err());
    drop(other);
    std::fs::write(&path, b"invalid database").unwrap();
    assert!(check_upgrade(&path, None).is_err());
    assert_eq!(std::fs::read(path).unwrap(), b"invalid database");
}

#[test]
fn durable_transactions_replay_without_overwriting_other_authority() {
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("authority.sqlite");
    let works = fixture.works();
    let database = Database::open(&path, identity.relay).unwrap();
    assert!(Database::open(&path, identity.relay).is_err());
    assert!(database.load(identity.share).unwrap().is_none());
    database.execute(identity.share, &works[0]).unwrap();
    database.execute(identity.share, &works[0]).unwrap();
    assert!(matches!(
        database
            .load(identity.share)
            .unwrap()
            .map(|stored| stored.record()),
        Some(Record::Published(_))
    ));
    let first_generation = database.generation();
    drop(database);

    let database = Database::open(&path, identity.relay).unwrap();
    assert!(database.generation() > first_generation);
    let recovered = database.recoverable_authorities().unwrap();
    assert_eq!(recovered, [database.load(identity.share).unwrap().unwrap()]);
    assert!(matches!(recovered[0].record(), Record::Published(_)));
    for work in &works[1..] {
        database.execute(identity.share, work).unwrap();
        database.execute(identity.share, work).unwrap();
    }
    assert!(database.execute(identity.share, &works[0]).is_err());
    assert!(database.execute(identity.share, &works[1]).is_err());
    drop(database);

    let database = Database::open(&path, identity.relay).unwrap();
    assert!(matches!(
        database
            .load(identity.share)
            .unwrap()
            .map(|stored| stored.record()),
        Some(Record::Stopped(_))
    ));
    let connection = database.0.connection.lock().unwrap();
    let empty: bool = connection
        .query_row("SELECT descriptor IS NULL FROM shares", [], |row| {
            row.get(0)
        })
        .unwrap();
    drop(connection);
    assert!(empty);
}

#[test]
fn registration_rollback_leaves_no_partial_row_and_retry_commits_the_complete_authority() {
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let directory = tempfile::tempdir().unwrap();
    let database =
        Database::open(&directory.path().join("authority.sqlite"), identity.relay).unwrap();
    let works = fixture.works();
    let Storage::Register {
        ownership,
        descriptor,
    } = &works[0]
    else {
        panic!("registration");
    };
    database.0.connection.lock().unwrap().execute_batch(
        "CREATE TRIGGER fail_registration AFTER INSERT ON shares BEGIN SELECT RAISE(ABORT, 'injected'); END;"
    ).unwrap();
    assert!(database.execute(identity.share, &works[0]).is_err());
    assert!(database.load(identity.share).unwrap().is_none());
    database
        .0
        .connection
        .lock()
        .unwrap()
        .execute_batch("DROP TRIGGER fail_registration")
        .unwrap();
    database.execute(identity.share, &works[0]).unwrap();
    database.execute(identity.share, &works[0]).unwrap();
    let stored = read(
        &database.0.connection.lock().unwrap(),
        identity.relay,
        identity.share,
    )
    .unwrap()
    .unwrap();
    assert_eq!(stored.record(), Record::Published(**ownership));
    assert_eq!(stored.descriptor(), Some(descriptor.as_slice()));
    let mut corrupt = descriptor.clone();
    corrupt[0] ^= 1;
    assert!(
        database
            .execute(
                identity.share,
                &Storage::Register {
                    ownership: ownership.clone(),
                    descriptor: corrupt,
                }
            )
            .is_err()
    );
    assert_eq!(
        read(
            &database.0.connection.lock().unwrap(),
            identity.relay,
            identity.share
        )
        .unwrap(),
        Some(stored)
    );
}

#[test]
fn unknown_or_corrupt_authority_is_not_absence() {
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("authority.sqlite");
    let database = Database::open(&path, identity.relay).unwrap();
    database
        .execute(identity.share, &fixture.works()[0])
        .unwrap();
    database
        .0
        .connection
        .lock()
        .unwrap()
        .execute("UPDATE shares SET descriptor=x'00'", [])
        .unwrap();
    assert!(database.load(identity.share).is_err());
    assert!(database.recoverable_authorities().is_err());
    drop(database);
    assert!(Database::open(&path, RelayIdentity::new([1; 32]).unwrap()).is_err());
}

#[test]
fn resident_inventory_tracks_live_attributions_across_recovery_and_stop() {
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("inventory.sqlite");
    let works = fixture.works();

    let database = Database::open(&path, identity.relay).unwrap();
    assert!(database.resident_inventory().is_empty());

    let published = database
        .execute(identity.share, &works[0])
        .unwrap()
        .unwrap();
    let attribution = published.record().live_attribution().unwrap();
    assert_eq!(
        database.resident_inventory(),
        BTreeMap::from([(identity.share, attribution)])
    );
    drop(database);

    let database = Database::open(&path, identity.relay).unwrap();
    assert!(database.resident_inventory().is_empty());
    let records = database.recoverable_authorities().unwrap();
    assert_eq!(records.len(), 1);
    assert_eq!(
        database.resident_inventory(),
        BTreeMap::from([(identity.share, attribution)])
    );

    for work in &works[1..] {
        database.execute(identity.share, work).unwrap();
    }
    assert!(database.resident_inventory().is_empty());
}

#[test]
fn indexed_expiry_is_inclusive_and_stale_deletes_never_erase_republication() {
    use windshare_relay_core::clock::UnixMillis;
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let directory = tempfile::tempdir().unwrap();
    let db = Database::open(&directory.path().join("expiry.sqlite"), identity.relay).unwrap();
    let works = fixture.works();
    for operation in &works {
        db.execute(identity.share, operation).unwrap();
    }
    let record = db.load(identity.share).unwrap().unwrap().record();
    let Record::Stopped(receipt) = record else {
        panic!("receipt")
    };
    let expiry = receipt.expires_at();
    assert_eq!(db.recoverable_authorities().unwrap(), []);
    assert_eq!(db.expire_stopped(UnixMillis(expiry.0 - 1)).unwrap(), 0);
    assert_eq!(db.expire_stopped(expiry).unwrap(), 1);
    let lazy = Storage::CompareExchange {
        expected: Some(Box::new(record)),
        next: None,
    };
    assert!(db.execute(identity.share, &lazy).unwrap().is_none());
    let published = db.execute(identity.share, &works[0]).unwrap();
    assert!(db.execute(identity.share, &lazy).is_err());
    assert_eq!(retention::timestamp(UnixMillis(u64::MAX)), i64::MAX);
    assert_eq!(db.expire_stopped(UnixMillis(u64::MAX)).unwrap(), 0);
    assert_eq!(db.load(identity.share).unwrap(), published);
}
