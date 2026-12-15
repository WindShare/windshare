use super::{Reason, SourceOmissions, heading_count};

#[test]
fn partial_conflicts_compete_by_full_item_count_with_unseen_reasons() {
    for (conflicts, links, expected) in [
        (10_000, 1, (Reason::NameCollision, 10_000)),
        (4, 3, (Reason::NameCollision, 4)),
        (4, 10_000, (Reason::SymbolicLink, 10_000)),
        (2, 1, (Reason::SymbolicLink, 1)),
    ] {
        let omissions: SourceOmissions = serde_json::from_value(serde_json::json!({
            "count": conflicts + links + 1, "remaining_count": conflicts + links - 3,
            "reason_counts": { "access_denied": 1, "name_collision": conflicts, "symbolic_link": links },
            "examples": [
                { "name": "contracts", "reason": "access_denied" },
                { "name": "README", "reason": "name_collision", "conflict_kind": "case_fold",
                  "conflicting_names": ["readme"], "member_count": 2 },
                { "name": "link", "reason": "symbolic_link" }
            ]
        })).unwrap();
        assert_eq!(heading_count(&omissions), Some(expected));
    }
}

#[test]
fn coverage_includes_all_members_but_only_groups_in_the_preview() {
    let mut omissions: SourceOmissions = serde_json::from_value(serde_json::json!({
        "count": 8, "remaining_count": 0,
        "reason_counts": { "access_denied": 1, "name_collision": 6, "symbolic_link": 1 },
        "examples": [
            { "name": "docs", "reason": "access_denied" },
            { "name": "ABC", "reason": "name_collision", "conflict_kind": "case_fold",
              "conflicting_names": ["Abc", "abc"], "member_count": 4 },
            { "name": "DOC", "reason": "name_collision", "conflict_kind": "case_fold",
              "conflicting_names": ["doc"], "member_count": 2 },
            { "name": "link", "reason": "symbolic_link" }
        ]
    }))
    .unwrap();
    assert_eq!(heading_count(&omissions), Some((Reason::NameCollision, 6)));

    omissions.examples.remove(0);
    omissions.reason_counts.remove(&Reason::AccessDenied);
    omissions.count -= 1;
    assert_eq!(heading_count(&omissions), Some((Reason::SymbolicLink, 1)));
}

#[test]
fn a_sole_reason_is_already_counted_by_the_overall_total() {
    let omissions: SourceOmissions = serde_json::from_value(serde_json::json!({
        "count": 6, "remaining_count": 4, "reason_counts": { "name_collision": 6 },
        "examples": [
            { "name": "DOC", "reason": "name_collision", "conflict_kind": "case_fold",
              "conflicting_names": ["doc"], "member_count": 2 }
        ]
    }))
    .unwrap();
    assert_eq!(heading_count(&omissions), None);
}
