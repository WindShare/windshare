use super::{CollisionMembers, Share, SiblingConflictKind, SourceOmission, SourceOmissionCause};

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
                { "name": "File", "reason": "name_collision", "conflicting_names": ["file"], "member_count": 2, "conflict_kind": "case_fold" },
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
            members: CollisionMembers::Pair("file".into()),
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
            {"name": "files", "parent_hint": "photos/…/may", "reason": "path_too_deep"},
            {"name": "café", "reason": "name_collision", "conflict_kind": "normalization", "conflicting_names": ["cafe\u{0301}"], "member_count": 2}
        ]
    })).unwrap();
    assert_eq!(omissions.preview[0].parent_hint, "photos/…/may");
    assert_eq!(omissions.preview[0].cause, SourceOmissionCause::PathTooDeep);
    assert_eq!(omissions.preview[1].name, "café");
    assert_eq!(
        omissions.preview[1].cause,
        SourceOmissionCause::NameCollision {
            members: CollisionMembers::Pair("cafe\u{0301}".into()),
            conflict_kind: SiblingConflictKind::Normalization,
        }
    );
}

#[test]
fn collision_preview_preserves_counts_beyond_its_spelling_limit() {
    let mut data = serde_json::json!({
        "name": "CAFÉ", "reason": "name_collision", "conflict_kind": "mixed",
        "conflicting_names": ["Café", "cafe\u{0301}"], "member_count": 12
    });
    let item: SourceOmission = serde_json::from_value(data.clone()).unwrap();
    assert_eq!(
        item.cause,
        SourceOmissionCause::NameCollision {
            conflict_kind: SiblingConflictKind::Mixed,
            members: CollisionMembers::Group {
                others: ["Café".into(), "cafe\u{0301}".into()],
                count: 12
            },
        }
    );
    data["member_count"] = serde_json::json!(2);
    assert!(serde_json::from_value::<SourceOmission>(data).is_err());
}

#[test]
fn collision_preview_requires_the_partner_spelling() {
    let incomplete = serde_json::json!({ "name": "File", "reason": "name_collision", "conflict_kind": "case_fold", "member_count": 2 });
    assert!(serde_json::from_value::<SourceOmission>(incomplete).is_err());
}

#[test]
fn path_recovery_survives_a_full_access_denied_preview() {
    for reason in ["path_too_deep", "path_too_long", "native_path_too_long"] {
        let mut omissions: super::SourceOmissions = serde_json::from_value(serde_json::json!({
            "count": 3, "remaining_count": 1,
            "reason_counts": { "access_denied": 2, (reason): 1 },
            "preview": [
                { "name": "contracts", "reason": "access_denied" },
                { "name": "finance", "reason": "access_denied" }
            ]
        }))
        .unwrap();
        assert!(omissions.has_path_limit());
        omissions.reason_counts.remove(reason);
        assert!(!omissions.has_path_limit());
    }
}
