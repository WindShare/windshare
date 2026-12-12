use super::*;

#[test]
fn authorization_must_settle_before_retirement_and_survives_reconstruction() {
    let index = Index::Empty(0).begin().unwrap();
    assert_eq!(index.retirement(1, None), None);
    assert_eq!(index.retirement(0, Some([1; 16])), None);
    let restored: Index = serde_json::from_str(&serde_json::to_string(&index).unwrap()).unwrap();
    let release = restored.retirement(0, None).unwrap();
    assert_eq!(
        release,
        Retirement {
            through: 1,
            retain: None
        }
    );
    assert_eq!(restored.acknowledged(release), Index::Empty(1));
}

#[test]
fn competing_attempts_retain_the_winner_until_it_too_is_retired() {
    let owner = Some([3; 16]);
    let overlapping = Index::Empty(0).begin().unwrap().begin().unwrap();
    assert_eq!(overlapping.retirement(1, owner), None);
    let prune = overlapping.retirement(0, owner).unwrap();
    assert_eq!(
        prune,
        Retirement {
            through: 2,
            retain: owner
        }
    );
    let tracked = overlapping.acknowledged(prune);
    assert_eq!(tracked.retirement(0, owner), None);
    let release = tracked.retirement(0, None).unwrap();
    assert_eq!(tracked.acknowledged(release), Index::Empty(2));
}

#[test]
fn late_receipt_cannot_clear_a_new_attempt() {
    let first = Index::Empty(0).begin().unwrap();
    let release = first.retirement(0, None).unwrap();
    let newer = first.begin().unwrap();
    assert_eq!(newer.acknowledged(release), newer);
    assert_eq!(newer.generation(), 2);
    assert!(Index::Tracked(i64::MAX).begin().is_err());
}
