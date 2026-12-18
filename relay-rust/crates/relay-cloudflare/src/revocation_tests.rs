use super::*;
use std::task::{Context, Waker};

#[test]
fn cancelling_an_authorization_releases_only_its_own_hold_on_retirement() {
    let authorizations = Authorizations::default();
    let index = Index::Empty(0).begin().unwrap().begin().unwrap();
    let mut cancelled = Box::pin(async {
        let _pending = authorizations.begin();
        std::future::pending::<()>().await;
    });
    let mut context = Context::from_waker(Waker::noop());
    assert!(cancelled.as_mut().poll(&mut context).is_pending());
    assert_eq!(index.retirement(&authorizations, None), None);

    let remaining = authorizations.begin();
    drop(cancelled);
    assert_eq!(index.retirement(&authorizations, None), None);
    drop(remaining);
    assert_eq!(
        index.retirement(&authorizations, None),
        Some(Retirement {
            through: 2,
            retain: None
        })
    );
}

#[test]
fn authorization_must_settle_before_retirement_and_survives_reconstruction() {
    let authorizations = Authorizations::default();
    assert!(Index::Empty(0).is_idle(&authorizations));
    let pending = authorizations.begin();
    assert!(!Index::Empty(0).is_idle(&authorizations));
    let index = Index::Empty(0).begin().unwrap();
    assert_eq!(index.retirement(&authorizations, None), None);
    drop(pending);
    assert_eq!(index.retirement(&authorizations, Some([1; 16])), None);
    let restored: Index = serde_json::from_str(&serde_json::to_string(&index).unwrap()).unwrap();
    let release = restored
        .retirement(&Authorizations::default(), None)
        .unwrap();
    assert_eq!(
        release,
        Retirement {
            through: 1,
            retain: None
        }
    );
    assert!(!restored.is_idle(&authorizations));
    assert_eq!(restored.acknowledged(release), Index::Empty(1));
    assert!(restored.acknowledged(release).is_idle(&authorizations));
}

#[test]
fn competing_attempts_retain_the_winner_until_it_too_is_retired() {
    let authorizations = Authorizations::default();
    let owner = Some([3; 16]);
    let pending = authorizations.begin();
    let overlapping = Index::Empty(0).begin().unwrap().begin().unwrap();
    assert_eq!(overlapping.retirement(&authorizations, owner), None);
    drop(pending);
    let prune = overlapping.retirement(&authorizations, owner).unwrap();
    assert_eq!(
        prune,
        Retirement {
            through: 2,
            retain: owner
        }
    );
    let tracked = overlapping.acknowledged(prune);
    assert_eq!(tracked.retirement(&authorizations, owner), None);
    let release = tracked.retirement(&authorizations, None).unwrap();
    assert_eq!(tracked.acknowledged(release), Index::Empty(2));
}

#[test]
fn late_receipt_cannot_clear_a_new_attempt() {
    let authorizations = Authorizations::default();
    let first = Index::Empty(0).begin().unwrap();
    let release = first.retirement(&authorizations, None).unwrap();
    let newer = first.begin().unwrap();
    assert_eq!(newer.acknowledged(release), newer);
    assert_eq!(newer.generation(), 2);
    assert!(Index::Tracked(i64::MAX).begin().is_err());
}
