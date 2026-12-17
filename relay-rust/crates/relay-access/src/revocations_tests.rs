use super::*;
use alloc::vec;

#[test]
fn checks_require_a_canonical_bounded_set() {
    let valid = |credentials| {
        RevocationRequest {
            id: [1; 16],
            node: [2; 32],
            issuer: [3; 32],
            body: RevocationBody::Check { credentials },
        }
        .valid()
    };
    assert!(!valid(vec![]));
    assert!(!valid(vec![[0; 16]]));
    assert!(!valid(vec![[2; 16], [1; 16]]));
    assert!(!valid(vec![[2; 16], [2; 16]]));
    let ids = |len| {
        (1..=len)
            .map(|id: usize| (id as u128).to_be_bytes())
            .collect()
    };
    assert!(valid(ids(STATUS_BATCH_ENTRIES)));
    assert!(!valid(ids(STATUS_BATCH_ENTRIES + 1)));
}
