use super::*;

#[test]
fn migrates_v6_with_or_without_control_and_keeps_the_watermark() {
    for configured in [false, true] {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("node.db");
        let db = open(&path);
        let old = entitlement(4, 7, NOW + 50);
        {
            let conn = db.0.connection.lock().unwrap();
            conn.execute("UPDATE host SET format=6", []).unwrap();
            if configured {
                conn.execute_batch("CREATE TABLE access_quotas(issuer BLOB,account BLOB,day BLOB,version BLOB,valid_until BLOB,remaining_bytes BLOB,PRIMARY KEY(issuer,account)) STRICT, WITHOUT ROWID;
                    CREATE INDEX access_quota_days ON access_quotas(day);
                    CREATE INDEX access_quota_expiries ON access_quotas(valid_until) WHERE remaining_bytes IS NOT NULL;").unwrap();
                conn.execute(
                    "INSERT INTO access_quotas VALUES(?1,?2,?3,?4,?5,?6)",
                    params![
                        ISSUER,
                        old.account,
                        old.entitlement.day.to_be_bytes(),
                        old.entitlement.version.to_be_bytes(),
                        old.entitlement.valid_until.to_be_bytes(),
                        old.entitlement.remaining_bytes.to_be_bytes()
                    ],
                )
                .unwrap();
            }
        }
        drop(db);
        let db = open(&path);
        let restored = db.initialize_control(NOW).unwrap();
        if configured {
            let (_, quota) = restored.quotas[0];
            assert_eq!(
                (quota.day, quota.version, quota.valid_until, quota.balance),
                (old.entitlement.day, 7, NOW + 50, None)
            );
            assert_eq!(
                db.save_access_report(generation(1), AccessReport::Entitlements, vec![old], NOW)
                    .unwrap()
                    .update
                    .quotas,
                []
            );
        } else {
            assert_eq!(restored.quotas, []);
        }
        let fresh = entitlement(4, 8, NOW + 100);
        let refreshed = db
            .save_access_report(generation(1), AccessReport::Entitlements, vec![fresh], NOW)
            .unwrap();
        assert_eq!(
            refreshed.update.quotas[0].1,
            Quota::from_snapshot(fresh.entitlement, NOW)
        );
        let conn = db.0.connection.lock().unwrap();
        assert_eq!(
            conn.query_row("SELECT format FROM host", [], |r| r.get::<_, i64>(0))
                .unwrap(),
            7
        );
        assert_eq!(conn.query_row("SELECT count(*) FROM pragma_index_list('access_quotas') WHERE name IN ('access_quota_days','access_quota_expiries')",[],|r|r.get::<_,i64>(0)).unwrap(),2);
        for column in ["remaining_bytes", "remaining_priority_seconds"] {
            assert!(
                conn.execute(&format!("UPDATE access_quotas SET {column}=NULL"), [])
                    .is_err()
            );
        }
        drop(conn);
        assert!(!db.has_usage_cursor(ISSUER).unwrap());
    }
}
