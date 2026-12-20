use super::*;
use crate::fleet_observation::Observations;

#[test]
fn observations_survive_eviction_without_writing_per_read() {
    let mut store = Memory::default();
    let clock = Observations::default();
    let mut snapshot = serde_json::json!({});
    clock.stamp(&mut store, &mut snapshot).unwrap();
    let first = snapshot["observation"].as_u64().unwrap();
    clock.stamp(&mut store, &mut snapshot).unwrap();
    let second = snapshot["observation"].as_u64().unwrap();
    assert!(second > first);
    assert_eq!(store.put_count, 1);

    let restarted = Observations::default();
    restarted.stamp(&mut store, &mut snapshot).unwrap();
    assert!(snapshot["observation"].as_u64().unwrap() > second);
    assert_eq!(store.put_count, 2);
}

#[test]
fn a_rolled_back_reservation_cannot_escape_into_a_later_response() {
    let mut store = Memory::default();
    let clock = Observations::default();
    let mut snapshot = serde_json::json!({});
    let failed: Result<()> = clock.transaction(|| {
        clock.stamp(&mut store.clone(), &mut snapshot)?;
        anyhow::bail!("commit failed")
    });
    assert!(failed.is_err());
    clock
        .transaction(|| clock.stamp(&mut store, &mut snapshot))
        .unwrap();
    let committed = snapshot["observation"].as_u64().unwrap();
    Observations::default()
        .stamp(&mut store, &mut snapshot)
        .unwrap();
    assert!(snapshot["observation"].as_u64().unwrap() > committed);
}
