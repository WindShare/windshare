use super::*;

#[test]
fn account_block_is_issuer_scoped_and_only_newer_snapshots_can_lift_it() {
    let mut blocks = Blocks {
        version: 3,
        ..Blocks::default()
    };
    blocks.insert(BlockEntry::Account([1; 16]));
    let attribution = Attribution::Account {
        issuer: [1; 32],
        account: [1; 16],
        credential: [2; 16],
    };
    assert!(blocks.denied([1; 32], [1; 12], attribution));
    assert!(!blocks.denied([9; 32], [1; 12], attribution));
    assert!(blocks.denied(
        [1; 32],
        [1; 12],
        Attribution::Account {
            issuer: [1; 32],
            account: [1; 16],
            credential: [3; 16]
        }
    ));
    assert!(!blocks.advance(Blocks {
        version: 2,
        ..Blocks::default()
    }));
    assert!(blocks.denied([1; 32], [1; 12], attribution));
    assert!(blocks.advance(Blocks {
        version: 4,
        ..Blocks::default()
    }));
    assert!(!blocks.denied([1; 32], [1; 12], attribution));
}
