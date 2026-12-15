use super::{
    Cause, Language, OmissionExample, Reason, SourceOmission, SourceOmissions, heading_count,
};

#[test]
fn compact_locations_preserve_distinct_branches_and_native_leaf_spellings() {
    let mut omissions = SourceOmissions {
        count: 2,
        reason_counts: [(Reason::PathTooDeep, 2)].into(),
        remaining_count: 0,
        examples: [("team-a", "caf\u{e9}.pdf"), ("team-b", "cafe\u{301}.pdf")]
            .map(|(team, name)| SourceOmission {
                name: name.into(),
                parent_hint: format!("{team}/…/2026/May"),
                cause: Cause::PathTooDeep,
            })
            .into(),
    };
    let summary = Language::English.source_omissions_summary(&omissions);
    assert_eq!(summary.examples.len(), omissions.preview().len());
    for (preview, source) in summary.examples.iter().zip(omissions.preview()) {
        let OmissionExample::Path { parent, name, .. } = preview else {
            panic!("missing location");
        };
        assert_eq!(name, &source.name);
        assert!(parent.contains(source.parent_hint.split('/').next().unwrap()));
    }
    omissions.examples[1].parent_hint = "team-b/…/2026/June".into();
    for source in omissions.preview() {
        let nearest = source.parent_hint.rsplit('/').next().unwrap();
        assert!(super::preview_parent(source, &omissions).contains(nearest));
    }
}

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
