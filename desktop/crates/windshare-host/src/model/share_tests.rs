use super::{Share, SiblingConflictKind, SourceOmission, SourceOmissionCause};

#[test]
fn omission_counts_include_unlisted_entries_and_both_collision_members() {
    let sharing_with_omissions: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "mixed-op",
        "state": "sharing",
        "task_id": "engine:1",
        "url": "https://ws.example/id#key",
        "omissions": {
            "count": 5,
            "remaining_count": 2,
            "reason_counts": { "cloud_placeholder": 3, "name_collision": 2 },
            "preview": [
                { "name": "File", "reason": "name_collision", "conflicting_name": "file", "conflict_kind": "case_fold" },
                { "name": "remote.docx", "reason": "cloud_placeholder" }
            ]
        }
    }))
    .unwrap();
    let omissions = sharing_with_omissions.omissions.unwrap();
    assert_eq!(omissions.count, 5);
    assert_eq!(omissions.reason_counts["cloud_placeholder"], 3);
    assert_eq!(omissions.preview.len(), 2);
    assert_eq!(
        omissions.preview[0].cause,
        SourceOmissionCause::NameCollision {
            conflicting_name: "file".into(),
            conflict_kind: SiblingConflictKind::CaseFold,
        }
    );
    assert_eq!(omissions.preview[1].name, "remote.docx");
    assert_eq!(omissions.remaining_count, 2);
}

#[test]
fn share_preview_preserves_path_context_and_unicode_conflict_kind() {
    let omissions: super::SourceOmissions = serde_json::from_value(serde_json::json!({
        "count": 3, "remaining_count": 0,
        "reason_counts": {"name_collision": 2, "path_too_deep": 1},
        "preview": [
            {"name": "files", "parent_hint": "photos/?/may", "reason": "path_too_deep"},
            {"name": "caf?", "reason": "name_collision", "conflict_kind": "normalization", "conflicting_name": "cafe\u{0301}"}
        ]
    })).unwrap();
    assert_eq!(omissions.preview[0].parent_hint, "photos/?/may");
    assert_eq!(omissions.preview[0].cause, SourceOmissionCause::PathTooDeep);
    assert_eq!(
        omissions.preview[1].cause,
        SourceOmissionCause::NameCollision {
            conflicting_name: "cafe\u{0301}".into(),
            conflict_kind: SiblingConflictKind::Normalization,
        }
    );
}

#[test]
fn collision_preview_requires_the_partner_spelling() {
    let incomplete = serde_json::json!({ "name": "File", "reason": "name_collision", "conflict_kind": "case_fold" });
    assert!(serde_json::from_value::<SourceOmission>(incomplete).is_err());
}
