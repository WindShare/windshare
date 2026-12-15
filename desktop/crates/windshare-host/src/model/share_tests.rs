use super::{Share, SourceOmission, SourceOmissionCause};

#[test]
fn omission_counts_include_unlisted_entries_and_both_collision_members() {
    let sharing_with_omissions: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "mixed-op",
        "state": "sharing",
        "task_id": "engine:1",
        "url": "https://ws.example/id#key",
        "omissions": {
            "count": 5,
            "reason_counts": { "cloud_placeholder": 3, "name_collision": 2 },
            "preview": [
                { "name": "File", "reason": "name_collision", "conflicting_name": "file" },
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
        }
    );
    assert_eq!(omissions.preview[1].name, "remote.docx");
    assert_eq!(omissions.remaining_count(), 2);
}

#[test]
fn collision_preview_requires_the_partner_spelling() {
    let incomplete = serde_json::json!({ "name": "File", "reason": "name_collision" });
    assert!(serde_json::from_value::<SourceOmission>(incomplete).is_err());
}
