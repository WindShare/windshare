use super::{
    CollisionMembers, Outcome, Share, ShareState, SiblingConflictKind, SourceOmission,
    SourceOmissionCause, SourceOmissionReason as Reason, SourceOmissions, StopReason,
};

#[test]
fn pickup_readability_and_registration_failure_are_local_to_the_offer() {
    use crate::{PickupPhase, PickupProblem};
    let mut wire = serde_json::json!({
        "operation_id": "op", "state": "sharing", "task_id": "task",
        "url": "https://front.example/id#key",
        "pickup": {
            "generation": 1, "mode": "single", "phase": "active",
            "page_url": "https://front.example/p", "repeat_access": "account",
            "expires_at_ms": 5000, "confirmed": 0
        }
    });
    let offer = |value: &serde_json::Value| {
        let share: Share = serde_json::from_value(value.clone()).unwrap();
        assert!(share.error().is_none());
        let ShareState::Sharing {
            pickup: Some(p), ..
        } = share.state
        else {
            panic!("missing published share or pickup");
        };
        p
    };
    let active = offer(&wire);
    assert!(active.readable(4999));
    assert!(!active.readable(5000));
    wire["pickup"]["suspended"] = true.into();
    assert!(!offer(&wire).readable(4999));
    wire["pickup"] = serde_json::json!({
        "generation": 2, "mode": "single", "phase": "registration_failed",
        "page_url": "https://front.example/p", "repeat_access": "account",
        "confirmed": 0, "problem": "busy"
    });
    let failed = offer(&wire);
    assert_eq!(
        failed.phase,
        PickupPhase::RegistrationFailed {
            problem: PickupProblem::Busy
        }
    );
    assert!(!failed.running());
}

#[test]
fn idle_expiration_ends_the_share_without_a_failure() {
    let share: Share = serde_json::from_value(serde_json::json!({
        "operation_id": "expired",
        "state": "finished",
        "result": { "outcome": "stopped", "stop_reason": "share_idle_expired" }
    }))
    .unwrap();
    assert!(share.is_ended());
    assert!(share.error().is_none());
    let ShareState::Finished { result, .. } = share.state else {
        panic!("expected a finished share");
    };
    assert_eq!(result.outcome, Outcome::Stopped);
    assert_eq!(result.stop_reason, StopReason::ShareIdleExpired);
}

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
            "examples": [
                { "name": "File", "reason": "name_collision", "conflicting_names": ["file"], "member_count": 2, "conflict_kind": "case_fold" },
                { "name": "remote.docx", "reason": "cloud_placeholder" }
            ]
        }
    }))
    .unwrap();
    let omissions = sharing_with_omissions.omissions.unwrap();
    assert_eq!(omissions.count, 5);
    assert_eq!(omissions.reason_counts[&Reason::CloudPlaceholder], 3);
    assert_eq!(omissions.preview().len(), 2);
    assert_eq!(
        omissions.preview()[0].cause,
        SourceOmissionCause::NameCollision {
            members: CollisionMembers::Pair("file".into()),
            conflict_kind: SiblingConflictKind::CaseFold,
        }
    );
    assert_eq!(omissions.preview()[1].name, "remote.docx");
    assert_eq!(omissions.remaining_count, 2);
}

#[test]
fn share_preview_preserves_path_context_and_unicode_conflict_kind() {
    let omissions: SourceOmissions = serde_json::from_value(serde_json::json!({
        "count": 3, "remaining_count": 0,
        "reason_counts": {"name_collision": 2, "path_too_deep": 1},
        "examples": [
            {"name": "files", "parent_hint": "photos/…/may", "reason": "path_too_deep"},
            {"name": "café", "reason": "name_collision", "conflict_kind": "normalization", "conflicting_names": ["cafe\u{0301}"], "member_count": 2}
        ]
    })).unwrap();
    assert_eq!(omissions.preview()[0].parent_hint, "photos/…/may");
    assert_eq!(
        omissions.preview()[0].cause,
        SourceOmissionCause::PathTooDeep
    );
    assert_eq!(omissions.preview()[1].name, "café");
    assert_eq!(
        omissions.preview()[1].cause,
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
    for (tag, reason) in [
        ("path_too_deep", Reason::PathTooDeep),
        ("path_too_long", Reason::PathTooLong),
        ("native_path_too_long", Reason::NativePathTooLong),
    ] {
        let mut omissions: SourceOmissions = serde_json::from_value(serde_json::json!({
            "count": 3, "remaining_count": 0,
            "reason_counts": { "access_denied": 2, (tag): 1 },
            "examples": [
                { "name": "contracts", "reason": "access_denied" },
                { "name": "finance", "reason": "access_denied" },
                { "name": "report.pdf", "parent_hint": "docs/2026", "reason": tag }
            ]
        }))
        .unwrap();
        assert_eq!(omissions.preview(), &omissions.examples[..2]);
        assert!(
            omissions
                .preview()
                .iter()
                .all(|item| item.cause.reason() == Reason::AccessDenied)
        );
        assert_eq!(omissions.examples[2].cause.reason(), reason);
        assert!(omissions.has_path_limit());
        omissions.reason_counts.remove(&reason);
        assert!(!omissions.has_path_limit());
    }
}

#[test]
fn source_repairs_include_unlisted_items_and_coexist_with_path_limits() {
    let mut omissions: SourceOmissions = serde_json::from_value(serde_json::json!({
        "count": 2, "remaining_count": 1,
        "reason_counts": { "path_too_deep": 1, "symbolic_link": 1, "access_denied": 0 },
        "examples": [{ "name": "docs", "reason": "path_too_deep" }]
    }))
    .unwrap();
    assert!(omissions.has_path_limit());
    assert!(!omissions.has_source_repairs());

    omissions.reason_counts.insert(Reason::NameCollision, 2);
    omissions.count += 2;
    omissions.remaining_count += 2;
    assert!(omissions.has_source_repairs());
    assert!(omissions.has_path_limit());
}

#[test]
fn unknown_reasons_share_a_fallback_without_losing_items_or_the_share() {
    let share: Share = serde_json::from_str(
        r#"{
        "operation_id": "mixed-op", "state": "sharing",
        "task_id": "engine:1", "url": "https://ws.example/id#key",
        "omissions": {
            "count": 9, "remaining_count": 7,
            "reason_counts": {"future_a": 3, "access_denied": 2, "future_b": 4},
            "examples": [
                {"name": "private", "reason": "access_denied"},
                {"name": "item", "reason": "future_b"}
            ]
        }
    }"#,
    )
    .unwrap();
    let omissions = share.omissions.unwrap();
    assert_eq!(omissions.preview()[1].cause.reason(), Reason::Unknown);
    assert_eq!(omissions.reason_counts[&Reason::Unknown], 7);
    assert_eq!(omissions.reason_counts[&Reason::AccessDenied], 2);
    assert_eq!(
        omissions.reason_counts.values().sum::<u64>(),
        omissions.count
    );
    assert!(!omissions.has_path_limit());
}

#[test]
fn go_examples_preserve_card_priority_and_cover_whole_groups_in_details() {
    let omissions: SourceOmissions = serde_json::from_str(include_str!(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../../host/desktop/internal/omissions/testdata/details.json"
    )))
    .unwrap();
    let card: Vec<_> = omissions
        .preview()
        .iter()
        .map(|item| item.name.as_str())
        .collect();
    assert_eq!(card, ["contracts", "finance"]);
    assert_eq!(omissions.examples.len(), 6);
    let path = &omissions.examples[2];
    assert_eq!(path.cause.reason(), Reason::PathTooLong);
    assert_eq!(path.name, "report.pdf");
    assert_eq!(path.parent_hint, "docs/…/2026/May");
    assert!(matches!(
        omissions.examples[3].cause,
        SourceOmissionCause::NameCollision {
            members: CollisionMembers::Group { count: 4, .. },
            ..
        }
    ));
    // Two denied items, a path, a four-entry conflict and two cloud items.
    assert_eq!(omissions.count, 11);
    assert_eq!(omissions.remaining_count, 2);
}

#[test]
fn go_reason_counts_match_example_tags_in_wire_name_order() {
    let snapshots: Vec<SourceOmissions> = serde_json::from_str(include_str!(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../../host/desktop/internal/omissions/testdata/reasons.json"
    )))
    .unwrap();
    let mut reasons = Vec::new();
    for snapshot in snapshots {
        let reason = snapshot.preview()[0].cause.reason();
        assert_ne!(reason, Reason::Unknown);
        assert_eq!(snapshot.reason_counts[&reason], snapshot.count);
        reasons.push(reason);
    }
    // The summary and details both use map order to break equal-count ties.
    let known: Vec<_> = <Reason as strum::VariantArray>::VARIANTS
        .iter()
        .copied()
        .filter(|reason| *reason != Reason::Unknown)
        .collect();
    assert_eq!(reasons, known);
}
