use super::*;
use windshare_host::{
    ConfigAccessOp, ConfigFailure, ConfigFailureKind, ConfigFailureReason, ConfigPathOrigin,
    Failure, SelectionCollision, SourceInvalidName, SourceOmissionReason as Reason,
};

#[test]
fn sanitize_display_text_borrows_safe_names_and_escapes_controls_and_bidi() {
    let normal = sanitize_display_text("季度报告 2026 🎉.pdf");
    assert!(matches!(normal, Cow::Borrowed("季度报告 2026 🎉.pdf")));

    let joined = sanitize_display_text("family\u{200D}photo.png");
    assert!(matches!(joined, Cow::Borrowed("family\u{200D}photo.png")));

    assert_eq!(
        sanitize_display_text("line1\nline2\r\t\0\u{2028}\u{2029}"),
        r"line1\nline2\r\t\u{0000}\u{2028}\u{2029}"
    );
    assert_eq!(
        sanitize_display_text("report\u{202E}fdp.exe"),
        r"report\u{202E}fdp.exe"
    );
    assert_eq!(
        sanitize_display_text("\u{061C}\u{200E}\u{200F}\u{202A}\u{2066}\u{2069}"),
        r"\u{061C}\u{200E}\u{200F}\u{202A}\u{2066}\u{2069}"
    );
    // General display sanitization preserves emoji subdivision flag tags
    // (U+E0020..=U+E007F), textual joiners, and soft hyphen in local paths.
    let england_flag = "🏴\u{E0067}\u{E0062}\u{E0065}\u{E006E}\u{E0067}\u{E007F}";
    assert!(matches!(
        sanitize_display_text(england_flag),
        Cow::Borrowed(text) if text == england_flag
    ));
    assert!(matches!(
        sanitize_display_text("soft\u{00AD}hyphen-\u{200C}join"),
        Cow::Borrowed("soft\u{00AD}hyphen-\u{200C}join")
    ));
    // Catalog-rejected format characters are escaped explicitly when formatting
    // invalid catalog names and unrepresentable-name omissions.
    assert_eq!(
        sanitize_invalid_catalog_name("invoice\u{200B}\u{FEFF}\u{2060}\u{E0001}.pdf"),
        r"invoice\u{200B}\u{FEFF}\u{2060}\u{E0001}.pdf"
    );
    assert!(matches!(
        sanitize_invalid_catalog_name("soft\u{00AD}hyphen-\u{200C}\u{200D}join"),
        Cow::Borrowed("soft\u{00AD}hyphen-\u{200C}\u{200D}join")
    ));
}

#[test]
fn catalog_rejected_format_table_matches_shared_path_policy_vector() {
    use super::super::display_text::is_catalog_rejected_format_char;

    let raw = include_str!(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../../core/testvectors/path-policy.json"
    ));
    let doc: serde_json::Value =
        serde_json::from_str(raw).expect("decode core/testvectors/path-policy.json");
    let cases = doc["cases"]
        .as_array()
        .expect("cases array in path-policy.json");
    let ranges_case = cases
        .iter()
        .find(|case| case["name"].as_str() == Some("rejected-format-ranges"))
        .expect("rejected-format-ranges case in path-policy.json");
    let parse_scalar = |raw: &str| {
        let hex = raw
            .strip_prefix("U+")
            .unwrap_or_else(|| panic!("invalid scalar notation {raw:?}"));
        u32::from_str_radix(hex, 16).unwrap_or_else(|err| panic!("parse scalar {raw:?}: {err}"))
    };
    let vector_ranges: Vec<(u32, u32)> = ranges_case["rejectedFormatRanges"]
        .as_array()
        .expect("rejectedFormatRanges array")
        .iter()
        .map(|pair| {
            let pair = pair.as_array().expect("range pair");
            assert_eq!(pair.len(), 2, "range pair must have 2 bounds");
            let first = parse_scalar(pair[0].as_str().expect("range start"));
            let last = parse_scalar(pair[1].as_str().expect("range end"));
            assert!(first <= last, "inverted range {first:#X}..={last:#X}");
            (first, last)
        })
        .collect();
    assert!(
        !vector_ranges.is_empty(),
        "rejectedFormatRanges in path-policy.json must not be empty"
    );

    let vector_rejects = |ch: char| {
        let scalar = u32::from(ch);
        vector_ranges
            .iter()
            .any(|&(first, last)| scalar >= first && scalar <= last)
    };
    for ch in '\0'..=char::MAX {
        assert_eq!(
            is_catalog_rejected_format_char(ch),
            vector_rejects(ch),
            "mismatch at U+{:04X}",
            u32::from(ch)
        );
    }
}

#[test]
fn item_display_name_rejects_empty_or_slash_only_and_sanitizes_leaf() {
    for empty in ["", "/", "///", r"\", r"\\\"] {
        assert_eq!(item_display_name(empty), None);
    }
    assert_eq!(
        item_display_name(r"C:\Users\alice\deck.pptx").as_deref(),
        Some("deck.pptx")
    );
    assert_eq!(
        item_display_name(r"C:\Users\alice\folder\").as_deref(),
        Some("folder")
    );
    assert_eq!(item_display_name(r"C:\").as_deref(), Some("C:"));
    assert_eq!(
        item_display_name("/tmp/bad\u{202E}name.txt").as_deref(),
        Some(r"bad\u{202E}name.txt")
    );
}

#[test]
fn distinguishing_display_names_expands_only_diverging_parent_suffix() {
    assert_eq!(
        distinguishing_display_names(r"C:\work\notes.txt", r"D:\backup\notes.txt"),
        Some((r"work\notes.txt".into(), r"backup\notes.txt".into()))
    );
    assert_eq!(
        distinguishing_display_names(r"C:\a\shared\notes.txt", r"C:\b\shared\notes.txt"),
        Some((r"a\shared\notes.txt".into(), r"b\shared\notes.txt".into()))
    );
    assert_eq!(
        distinguishing_display_names(r"C:\work\notes.txt", r"D:\work\notes.txt"),
        Some((r"C:\work\notes.txt".into(), r"D:\work\notes.txt".into()))
    );
    assert_eq!(
        distinguishing_display_names(r"C:\work\Report.pdf", r"C:\work\report.pdf"),
        Some(("Report.pdf".into(), "report.pdf".into()))
    );
    assert_eq!(
        distinguishing_display_names(r"C:\work\notes.txt", r"C:\work\notes.txt"),
        Some(("notes.txt".into(), "notes.txt".into()))
    );
    assert_eq!(
        distinguishing_display_names(r"C:\notes.txt", r"C:\sub\notes.txt"),
        Some((r"C:\notes.txt".into(), r"sub\notes.txt".into()))
    );
    assert_eq!(
        distinguishing_display_names("/a/notes.txt", "/x/a/notes.txt"),
        Some(("a/notes.txt".into(), "x/a/notes.txt".into()))
    );
    assert_eq!(
        distinguishing_display_names(r"\\?\C:\work\notes.txt", r"\\?\D:\backup\notes.txt"),
        Some((r"work\notes.txt".into(), r"backup\notes.txt".into()))
    );
    assert_eq!(
        distinguishing_display_names("C:\\work\\caf\u{00E9}.txt", "D:\\backup\\cafe\u{0301}.txt"),
        Some((
            "work\\caf\u{00E9}.txt".into(),
            "backup\\cafe\u{0301}.txt".into()
        ))
    );
    assert_eq!(distinguishing_display_names("", r"C:\work\notes.txt"), None);
    assert_eq!(distinguishing_display_names("///", r"\\\"), None);
}

#[test]
fn share_error_from_failure_drops_empty_paths() {
    let empty_source = Failure {
        code: "startup_failed".into(),
        message: "raw fallback".into(),
        engine_code: Some("source_cloud_placeholder".into()),
        connection_problem: None,
        destination_binding: None,
        retry_after_ms: None,
        source_path: Some(String::new()),
        source_invalid_name: None,
        selection_collision: None,
        config_failure: None,
    };
    assert_eq!(
        ShareError::from_failure(&empty_source, false),
        ShareError::CloudPlaceholder { path: None }
    );

    let empty_collision = Failure {
        code: "startup_failed".into(),
        message: "collision fallback".into(),
        engine_code: Some("selection_collision".into()),
        connection_problem: None,
        destination_binding: None,
        retry_after_ms: None,
        source_path: None,
        source_invalid_name: None,
        selection_collision: Some(Box::new(SelectionCollision {
            first_path: String::new(),
            second_path: r"C:\work\notes.txt".into(),
        })),
        config_failure: None,
    };
    assert_eq!(
        ShareError::from_failure(&empty_collision, false),
        ShareError::Message("collision fallback".into())
    );

    let anon_disallowed = Failure {
        code: "startup_failed".into(),
        message: "raw fallback".into(),
        engine_code: Some("relay_anonymous_disallowed".into()),
        connection_problem: None,
        destination_binding: None,
        retry_after_ms: None,
        source_path: None,
        source_invalid_name: None,
        selection_collision: None,
        config_failure: None,
    };
    let parsed_guest = ShareError::from_failure(&anon_disallowed, false);
    assert_eq!(
        parsed_guest,
        ShareError::RelayAnonymousDisallowed { has_account: false }
    );
    assert!(
        Language::English
            .share_error(&parsed_guest)
            .contains("Create an account or sign in")
    );
    assert!(
        Language::SimplifiedChinese
            .share_error(&parsed_guest)
            .contains("创建或登录账号")
    );
    let parsed_signed_in = ShareError::from_failure(&anon_disallowed, true);
    assert_eq!(
        parsed_signed_in,
        ShareError::RelayAnonymousDisallowed { has_account: true }
    );
    let signed_in_en = Language::English.share_error(&parsed_signed_in);
    assert!(signed_in_en.contains("Refresh your account"));
    assert!(!signed_in_en.to_lowercase().contains("anonymous fallback"));
    let signed_in_zh = Language::SimplifiedChinese.share_error(&parsed_signed_in);
    assert!(signed_in_zh.contains("刷新账号"));
    assert!(!signed_in_zh.contains("匿名回退"));
}

#[test]
fn config_failure_localizes_load_and_save_operations() {
    let empty_env = Failure {
        code: "settings_unavailable".into(),
        message: "raw".into(),
        engine_code: None,
        connection_problem: None,
        destination_binding: None,
        retry_after_ms: None,
        source_path: None,
        source_invalid_name: None,
        selection_collision: None,
        config_failure: Some(Box::new(ConfigFailure {
            operation: ConfigAccessOp::Load,
            kind: ConfigFailureKind::EmptyEnvPath,
            origin: ConfigPathOrigin::Environment,
            path: None,
            field: None,
            member: None,
            reason: None,
            reason_arg: None,
        })),
    };
    let en_empty = Language::English.failure_message(&empty_env);
    let zh_empty = Language::SimplifiedChinese.failure_message(&empty_env);
    assert!(en_empty.contains("WINDSHARE_CONFIG_FILE is set but empty"));
    assert!(en_empty.contains("restart WindShare"));
    assert!(zh_empty.contains("环境变量 WINDSHARE_CONFIG_FILE 已设置但为空"));
    assert!(zh_empty.contains("重启 WindShare"));

    let save_perm = ConfigFailure {
        operation: ConfigAccessOp::Save,
        kind: ConfigFailureKind::PermissionDenied,
        origin: ConfigPathOrigin::Default,
        path: Some(r"C:\Users\张三\AppData\Roaming\windshare\config.json".into()),
        field: None,
        member: None,
        reason: None,
        reason_arg: None,
    };
    let en_save_perm = Language::English.config_failure_error(&save_perm);
    let zh_save_perm = Language::SimplifiedChinese.config_failure_error(&save_perm);
    assert!(en_save_perm.contains("saving configuration file"));
    assert!(!en_save_perm.contains("reading"));
    assert!(zh_save_perm.contains("没有权限保存配置文件"));
    assert!(!zh_save_perm.contains("读取"));

    let save_disk_full = ConfigFailure {
        operation: ConfigAccessOp::Save,
        kind: ConfigFailureKind::StorageIo,
        origin: ConfigPathOrigin::Default,
        path: Some(r"C:\Users\张三\AppData\Roaming\windshare\config.json".into()),
        field: None,
        member: None,
        reason: Some(ConfigFailureReason::DiskFull),
        reason_arg: None,
    };
    let zh_disk_full = Language::SimplifiedChinese.config_failure_error(&save_disk_full);
    assert!(zh_disk_full.contains("无法保存配置文件"));
    assert!(zh_disk_full.contains("磁盘空间不足"));

    let share_error = ShareError::from_failure(&empty_env, false);
    assert_eq!(
        share_error.message(Language::SimplifiedChinese),
        Language::SimplifiedChinese.failure_message(&empty_env)
    );
}

#[test]
fn config_failure_localizes_validation_reasons_and_sanitizes_paths() {
    let relay_numeric = ConfigFailure {
        operation: ConfigAccessOp::Load,
        kind: ConfigFailureKind::InvalidRelay,
        origin: ConfigPathOrigin::Default,
        path: Some(r"C:\Users\张三\config.json".into()),
        field: Some("profiles[0].url".into()),
        member: None,
        reason: Some(ConfigFailureReason::RelayNumericHost),
        reason_arg: Some("relay.123".into()),
    };
    let en_relay = Language::English.config_failure_error(&relay_numeric);
    let zh_relay = Language::SimplifiedChinese.config_failure_error(&relay_numeric);
    assert!(en_relay.contains("(profiles[0].url)"));
    assert!(en_relay.contains("relay.123"));
    assert_eq!(en_relay.matches("invalid relay URL").count(), 1);
    assert!(zh_relay.contains("（profiles[0].url）"));
    assert!(zh_relay.contains("主机名“relay.123”以数字结尾"));
    assert!(!zh_relay.contains("invalid relay URL"));

    let repeated = ConfigFailure {
        operation: ConfigAccessOp::Load,
        kind: ConfigFailureKind::RepeatedMember,
        origin: ConfigPathOrigin::Default,
        path: Some(r"C:\Users\张三\config.json".into()),
        field: Some("profiles[0]".into()),
        member: Some("URL".into()),
        reason: Some(ConfigFailureReason::RepeatedCaseInsensitive),
        reason_arg: None,
    };
    let zh_repeated = Language::SimplifiedChinese.config_failure_error(&repeated);
    assert!(zh_repeated.contains("profiles[0]"));
    assert!(zh_repeated.contains("重复字段“URL”"));
    assert!(zh_repeated.contains("不区分大小写"));
    assert!(!zh_repeated.contains("repeated configuration member"));

    let oversized = ConfigFailure {
        operation: ConfigAccessOp::Save,
        kind: ConfigFailureKind::Oversized,
        origin: ConfigPathOrigin::Default,
        path: Some(r"C:\Users\张三\AppData\Roaming\windshare\config.json".into()),
        field: None,
        member: None,
        reason: None,
        reason_arg: Some("64".into()),
    };
    let zh_oversized = Language::SimplifiedChinese.config_failure_error(&oversized);
    assert!(zh_oversized.contains("更新后的配置超过 64 KiB 限制"));
    assert!(zh_oversized.contains(r"C:\Users\张三\AppData\Roaming\windshare\config.json"));
    assert!(!zh_oversized.contains("WINDSHARE_CONFIG_FILE"));

    let injected = ConfigFailure {
        operation: ConfigAccessOp::Load,
        kind: ConfigFailureKind::NotFound,
        origin: ConfigPathOrigin::Environment,
        path: Some("/tmp/bad\u{202E}config.json".into()),
        field: None,
        member: None,
        reason: None,
        reason_arg: None,
    };
    let en_injected = Language::English.config_failure_error(&injected);
    assert!(en_injected.contains("WINDSHARE_CONFIG_FILE"));
    assert!(en_injected.contains(r"\u{202E}"));
    assert!(!en_injected.contains('\u{202E}'));

    let save_not_found = ConfigFailure {
        operation: ConfigAccessOp::Save,
        kind: ConfigFailureKind::NotFound,
        origin: ConfigPathOrigin::Environment,
        path: Some("/tmp/missing/config.json".into()),
        field: None,
        member: None,
        reason: None,
        reason_arg: None,
    };
    let en_save_not_found = Language::English.config_failure_error(&save_not_found);
    let zh_save_not_found = Language::SimplifiedChinese.config_failure_error(&save_not_found);
    assert!(en_save_not_found.contains("Could not save configuration file"));
    assert!(zh_save_not_found.contains("无法保存"));

    let symlink_loop = ConfigFailure {
        operation: ConfigAccessOp::Load,
        kind: ConfigFailureKind::StorageIo,
        origin: ConfigPathOrigin::Default,
        path: Some("/tmp/loop.json".into()),
        field: None,
        member: None,
        reason: Some(ConfigFailureReason::SymlinkLoop),
        reason_arg: None,
    };
    assert!(
        Language::SimplifiedChinese
            .config_failure_error(&symlink_loop)
            .contains("符号链接存在循环嵌套")
    );
    assert!(
        Language::English
            .config_failure_error(&symlink_loop)
            .contains("symbolic links")
    );

    let storage_unavailable = ConfigFailure {
        reason: Some(ConfigFailureReason::StorageUnavailable),
        ..symlink_loop
    };
    assert!(
        Language::SimplifiedChinese
            .config_failure_error(&storage_unavailable)
            .contains("存储设备或网络路径不可用")
    );
    assert!(
        Language::English
            .config_failure_error(&storage_unavailable)
            .contains("storage device or network path is unavailable")
    );
}

#[test]
fn config_failure_localizes_relay_and_frontend_port_reasons() {
    for (kind, field, reason, en_want, zh_want) in [
        (
            ConfigFailureKind::InvalidRelay,
            Some("profiles[0].url"),
            ConfigFailureReason::RelayEmptyPort,
            "Port cannot be empty",
            "端口不能为空",
        ),
        (
            ConfigFailureKind::InvalidFrontend,
            None,
            ConfigFailureReason::FrontendEmptyPort,
            "Port cannot be empty",
            "端口不能为空",
        ),
        (
            ConfigFailureKind::InvalidRelay,
            Some("profiles[0].url"),
            ConfigFailureReason::RelayInvalidPort,
            "Port must be between 1 and 65535",
            "端口号必须在 1 到 65535 之间",
        ),
        (
            ConfigFailureKind::InvalidFrontend,
            None,
            ConfigFailureReason::FrontendInvalidPort,
            "Port must be between 1 and 65535",
            "端口号必须在 1 到 65535 之间",
        ),
    ] {
        let failure = ConfigFailure {
            operation: ConfigAccessOp::Load,
            kind,
            origin: ConfigPathOrigin::Default,
            path: Some(r"C:\Users\张三\config.json".into()),
            field: field.map(str::to_owned),
            member: None,
            reason: Some(reason),
            reason_arg: None,
        };
        assert!(
            Language::English
                .config_failure_error(&failure)
                .contains(en_want),
            "{reason:?}"
        );
        assert!(
            Language::SimplifiedChinese
                .config_failure_error(&failure)
                .contains(zh_want),
            "{reason:?}"
        );
    }
}

#[test]
fn retry_deadline_rounds_up_before_comparing_local_dates() {
    let now = DateTime::parse_from_rfc3339("2026-12-31T23:59:50+08:00").unwrap();
    let start = u64::try_from(now.timestamp_millis()).unwrap();
    for (delay_ms, expected) in [
        (1, "23:59:51"),
        (9_000, "23:59:59"),
        (9_001, "2027-01-01 00:00:00"),
        (30_000, "2027-01-01 00:00:20"),
    ] {
        assert_eq!(
            local_retry_time(start + delay_ms, &now).as_deref(),
            Some(expected)
        );
    }
    assert_eq!(local_retry_time(u64::MAX, &now), None);
}

#[test]
fn priority_time_formats_hours_minutes_and_seconds() {
    for (seconds, english, chinese) in [
        (0, "0s", "0 秒"),
        (1, "1s", "1 秒"),
        (59, "59s", "59 秒"),
        (60, "1m", "1 分钟"),
        (65, "1m 5s", "1 分 5 秒"),
        (600, "10m", "10 分钟"),
        (3599, "59m 59s", "59 分 59 秒"),
        (3600, "1h", "1 小时"),
        (3605, "1h 5s", "1 小时 5 秒"),
        (3660, "1h 1m", "1 小时 1 分"),
        (3665, "1h 1m 5s", "1 小时 1 分 5 秒"),
        (86_400, "24h", "24 小时"),
    ] {
        assert_eq!(Language::English.priority_time(seconds), english);
        assert_eq!(Language::SimplifiedChinese.priority_time(seconds), chinese);
    }
}

#[test]
fn relative_age_formats_units_and_boundaries() {
    for (elapsed, english, chinese) in [
        (Duration::ZERO, "just now", "刚刚"),
        (
            Duration::from_secs(SECONDS_PER_MINUTE - 1),
            "just now",
            "刚刚",
        ),
        (
            Duration::from_secs(SECONDS_PER_MINUTE),
            "1 minute ago",
            "1 分钟前",
        ),
        (
            Duration::from_secs(2 * SECONDS_PER_MINUTE),
            "2 minutes ago",
            "2 分钟前",
        ),
        (
            Duration::from_secs(SECONDS_PER_HOUR - 1),
            "59 minutes ago",
            "59 分钟前",
        ),
        (
            Duration::from_secs(SECONDS_PER_HOUR),
            "1 hour ago",
            "1 小时前",
        ),
        (
            Duration::from_secs(2 * SECONDS_PER_HOUR),
            "2 hours ago",
            "2 小时前",
        ),
        (
            Duration::from_secs(SECONDS_PER_DAY - 1),
            "23 hours ago",
            "23 小时前",
        ),
        (Duration::from_secs(SECONDS_PER_DAY), "1 day ago", "1 天前"),
        (
            Duration::from_secs(3 * SECONDS_PER_DAY),
            "3 days ago",
            "3 天前",
        ),
    ] {
        assert_eq!(Language::English.relative_age(elapsed), english);
        assert_eq!(Language::SimplifiedChinese.relative_age(elapsed), chinese);
    }
}

#[test]
fn relative_age_handles_maximum_durations_without_overflow() {
    let max_days = u64::MAX / SECONDS_PER_DAY;
    let expected_en = format!("{max_days} days ago");
    let expected_zh = format!("{max_days} 天前");
    for elapsed in [Duration::from_secs(u64::MAX), Duration::MAX] {
        assert_eq!(Language::English.relative_age(elapsed), expected_en);
        assert_eq!(
            Language::SimplifiedChinese.relative_age(elapsed),
            expected_zh
        );
    }
}

#[test]
fn eta_formatting_is_readable() {
    assert_eq!(Language::English.format_eta(0, 100), None);
    assert_eq!(Language::English.format_eta(100, 0), None);
    assert_eq!(
        Language::English.format_eta(125, 10).as_deref(),
        Some("13s left")
    );
    assert_eq!(
        Language::SimplifiedChinese.format_eta(120, 2).as_deref(),
        Some("剩余 1 分钟")
    );
}

#[test]
fn engine_receive_failures_localize_without_leaking_raw_internal_codes() {
    let bind_no_space = Failure {
        code: "receive_failed".into(),
        message: "receive failure code 10".into(),
        engine_code: Some("destination_binding_failed".into()),
        connection_problem: None,
        destination_binding: Some("no_space".into()),
        retry_after_ms: None,
        source_path: None,
        source_invalid_name: None,
        selection_collision: None,
        config_failure: None,
    };
    let en = Language::English.failure_message(&bind_no_space);
    let zh = Language::SimplifiedChinese.failure_message(&bind_no_space);
    assert!(en.contains("Not enough disk space"));
    assert!(!en.contains("receive failure code"));
    assert!(zh.contains("磁盘空间不足"));
    assert!(!zh.contains("receive failure code"));

    let mid_transfer_no_space = Failure {
        code: "receive_failed".into(),
        message: "receive fault: output/output-pause/no-space".into(),
        engine_code: Some("output_no_space".into()),
        connection_problem: None,
        destination_binding: None,
        retry_after_ms: None,
        source_path: None,
        source_invalid_name: None,
        selection_collision: None,
        config_failure: None,
    };
    let mid_en = Language::English.failure_message(&mid_transfer_no_space);
    let mid_zh = Language::SimplifiedChinese.failure_message(&mid_transfer_no_space);
    assert!(mid_en.contains("Not enough disk space"));
    assert!(!mid_en.contains("receive fault"));
    assert!(mid_zh.contains("磁盘空间不足"));
    assert!(!mid_zh.contains("receive fault"));

    let generic_bind_en = Language::English.failure_message(&Failure {
        destination_binding: None,
        ..bind_no_space.clone()
    });
    let generic_bind_zh = Language::SimplifiedChinese.failure_message(&Failure {
        destination_binding: None,
        ..bind_no_space.clone()
    });
    for reason in [
        "no_space",
        "access_denied",
        "read_only",
        "not_found",
        "not_a_directory",
        "unsupported_filesystem",
        "in_use",
        "io",
        "changed",
        "invalid_path",
    ] {
        let failure = Failure {
            destination_binding: Some(reason.into()),
            ..bind_no_space.clone()
        };
        assert_ne!(
            Language::English.failure_message(&failure),
            generic_bind_en,
            "destination_binding {reason} fell back to generic English text"
        );
        assert_ne!(
            Language::SimplifiedChinese.failure_message(&failure),
            generic_bind_zh,
            "destination_binding {reason} fell back to generic Chinese text"
        );
    }

    let share_not_ready = Failure {
        code: "receive_session_failed".into(),
        message: "raw".into(),
        engine_code: Some("share_not_ready".into()),
        connection_problem: None,
        destination_binding: None,
        retry_after_ms: Some(15_000),
        source_path: None,
        source_invalid_name: None,
        selection_collision: None,
        config_failure: None,
    };
    assert!(
        Language::English
            .failure_message(&share_not_ready)
            .contains("15s")
    );
    assert!(
        Language::SimplifiedChinese
            .failure_message(&share_not_ready)
            .contains("15 秒")
    );
}

#[test]
fn receive_selection_and_loading_formatters_render_en_and_zh() {
    assert_eq!(
        Language::English.selection_summary(1, 2, 1, None),
        "1 folder · 2 files · 1 excluded"
    );
    assert_eq!(
        Language::SimplifiedChinese.selection_summary(1, 2, 1, None),
        "1 个文件夹 · 2 个文件 · 排除 1 项"
    );
    assert_eq!(
        Language::English.selection_summary(0, 2, 0, Some(2_048)),
        "2 files · 2.0 KB"
    );
    assert_eq!(
        Language::English.saved_bytes_label(1_048_575),
        "1023.9 KB saved"
    );
    assert_eq!(
        Language::SimplifiedChinese.resume_guide_banner("archive.bin", 1_048_575),
        "粘贴链接以继续「archive.bin」（已保存 1023.9 KB）"
    );
    assert_eq!(
        Language::SimplifiedChinese.directory_item_count(12, false),
        "12 项"
    );
    assert_eq!(
        Language::English.directory_item_count(256, true),
        "256 on page"
    );
    assert_eq!(
        Language::English.receive_selection_action(1, 0, 2),
        "Receive 1 folder (2 excluded)"
    );
    assert_eq!(
        Language::SimplifiedChinese.receive_selection_action(1, 0, 2),
        "接收 1 个文件夹（排除 2 项）"
    );
    assert_eq!(
        Language::English.browse_loading_label(&windshare_host::BrowseLoading {
            directory_name: "Photos".into(),
            discovered_entries: Some(1),
        }),
        "Opening Photos…"
    );
    assert_eq!(
        Language::SimplifiedChinese.browse_loading_label(&windshare_host::BrowseLoading {
            directory_name: "Photos".into(),
            discovered_entries: Some(256),
        }),
        "正在扫描 Photos · 已发现 256 项…"
    );
    assert_eq!(
        Language::SimplifiedChinese.browse_loading_label(&windshare_host::BrowseLoading::default()),
        "正在加载文件夹…"
    );
    assert_eq!(
        Language::English.browse_loading_label(&windshare_host::BrowseLoading {
            directory_name: "   ".into(),
            discovered_entries: None,
        }),
        "Loading folder…"
    );
    assert_eq!(
        Language::SimplifiedChinese.browse_loading_label(&windshare_host::BrowseLoading {
            directory_name: "\u{3000}".into(),
            discovered_entries: Some(256),
        }),
        "正在扫描文件夹 · 已发现 256 项…"
    );
    assert_eq!(
        Language::English.unfinished_downloads_found(3),
        "3 unfinished downloads found"
    );
    assert_eq!(
        Language::SimplifiedChinese.save_folder_tooltip(r"C:\Downloads"),
        r"选择保存位置 · C:\Downloads"
    );
    assert_eq!(
        Language::English.save_folder_tooltip("C:\\Downloads\\Inbox\u{00A0}"),
        "Choose save folder · C:\\Downloads\\Inbox\u{00A0}"
    );
    assert_eq!(
        Language::English.save_folder_tooltip("   "),
        "Choose save folder"
    );
}

#[test]
fn share_error_invalid_name_and_filesystem_root_map_structured_causes() {
    let invalid_name = Failure {
        code: "startup_failed".into(),
        message: "select source: invalid catalog name".into(),
        engine_code: Some("source_invalid_name".into()),
        connection_problem: None,
        destination_binding: None,
        retry_after_ms: None,
        source_path: Some("C:\\work\\invoice\u{200B}.pdf".into()),
        source_invalid_name: Some(Box::new(SourceInvalidName::ControlOrFormat {
            code_point: Some("U+200B".into()),
        })),
        selection_collision: None,
        config_failure: None,
    };
    let parsed = ShareError::from_failure(&invalid_name, false);
    assert_eq!(
        parsed,
        ShareError::SourceInvalidName {
            path: Some("C:\\work\\invoice\u{200B}.pdf".into()),
            detail: Some(SourceInvalidName::ControlOrFormat {
                code_point: Some("U+200B".into()),
            }),
        }
    );
    let en = Language::English.share_error(&parsed);
    assert!(en.contains(r"invoice\u{200B}.pdf") && en.contains("U+200B"));
    assert!(!en.contains("unavailable") && !en.contains("invalid catalog name"));
    let zh = Language::SimplifiedChinese.share_error(&parsed);
    assert!(zh.contains(r"invoice\u{200B}.pdf") && zh.contains("U+200B"));
    assert!(zh.contains("隐藏字符或控制字符"));

    for (raw_root, expected_label) in [
        (r"D:\", Some(r"D:\")),
        ("/", Some("/")),
        ("///", Some("/")),
        (r"\\server\share", Some(r"\\server\share")),
        (r"\\server\share\", Some(r"\\server\share")),
        (r"\\?\C:\", Some(r"C:\")),
        (r"\\?\UNC\server\share\", Some(r"\\server\share")),
        (".", None),
        ("..", None),
    ] {
        let root_failure = Failure {
            code: "startup_failed".into(),
            message: "select source: filesystem root cannot be shared directly".into(),
            engine_code: Some("source_filesystem_root".into()),
            connection_problem: None,
            destination_binding: None,
            retry_after_ms: None,
            source_path: Some(raw_root.into()),
            source_invalid_name: None,
            selection_collision: None,
            config_failure: None,
        };
        let parsed_root = ShareError::from_failure(&root_failure, false);
        assert_eq!(
            parsed_root,
            ShareError::SourceFilesystemRoot {
                path: Some(raw_root.into()),
            }
        );
        let root_en = Language::English.share_error(&parsed_root);
        let root_zh = Language::SimplifiedChinese.share_error(&parsed_root);
        if let Some(label) = expected_label {
            assert!(
                root_en.contains(&format!("“{label}”")) && !root_en.contains("Rename"),
                "root {raw_root:?} EN = {root_en:?}"
            );
            assert!(
                root_zh.contains(&format!("“{label}”")) && !root_zh.contains("重命名"),
                "root {raw_root:?} ZH = {root_zh:?}"
            );
        } else {
            assert!(
                root_en.starts_with("A filesystem or drive root") && !root_en.contains("“.”"),
                "relative root {raw_root:?} EN = {root_en:?}"
            );
            assert!(
                root_zh.starts_with("无法直接分享磁盘或文件系统根目录") && !root_zh.contains("“.”"),
                "relative root {raw_root:?} ZH = {root_zh:?}"
            );
        }
    }

    let omissions = windshare_host::SourceOmissions {
        count: 2,
        remaining_count: 0,
        reason_counts: [(Reason::UnrepresentableName, 1), (Reason::SymbolicLink, 1)].into(),
        examples: vec![
            windshare_host::SourceOmission {
                parent_hint: String::new(),
                name: "hidden\u{200B}.txt".into(),
                cause: windshare_host::SourceOmissionCause::UnrepresentableName,
            },
            windshare_host::SourceOmission {
                parent_hint: String::new(),
                name: "🏴\u{E0067}\u{E0062}\u{E0065}\u{E006E}\u{E0067}\u{E007F}".into(),
                cause: windshare_host::SourceOmissionCause::SymbolicLink,
            },
        ],
    };
    let summary = Language::English.source_omissions_summary(&omissions);
    for notice in [
        summary
            .examples
            .into_iter()
            .map(|example| match example {
                crate::localization::OmissionExample::Text(text) => text,
                crate::localization::OmissionExample::Path { name, .. } => name,
            })
            .collect::<Vec<_>>()
            .join("\n"),
        Language::English.source_omissions_details(&omissions),
    ] {
        assert!(
            notice.contains(r"hidden\u{200B}.txt")
                && notice.contains("🏴\u{E0067}\u{E0062}\u{E0065}\u{E006E}\u{E0067}\u{E007F}"),
            "omissions notice = {notice:?}"
        );
    }
}

#[test]
fn path_omission_reasons_are_distinct_in_each_language() {
    for locale in [Language::English, Language::SimplifiedChinese] {
        let fallback = locale.omission_reason_label(Reason::Unknown);
        let depth = locale.omission_reason_label(Reason::PathTooDeep);
        let length = locale.omission_reason_label(Reason::PathTooLong);
        let native = locale.omission_reason_label(Reason::NativePathTooLong);
        assert_ne!(native, length);
        assert_ne!(native, fallback);
        assert_ne!(depth, fallback);
        assert_ne!(length, fallback);
        assert_ne!(depth, length);
    }
}

#[test]
fn invalid_name_error_preserves_posix_backslashes_and_omits_relative_dots() {
    for (raw_path, expected_name) in [
        (r"/tmp/dir/a\b.txt", r"a\b.txt"),
        (r"/tmp/dir/foo\", r"foo\"),
        (r"/tmp/dir/foo\/", r"foo\"),
        (r"dir/a\b.txt", r"a\b.txt"),
        (r"a\b.txt", r"a\b.txt"),
        (r"\", r"\"),
    ] {
        let error = ShareError::SourceInvalidName {
            path: Some(raw_path.into()),
            detail: Some(SourceInvalidName::PathSeparator),
        };
        let en = Language::English.share_error(&error);
        let zh = Language::SimplifiedChinese.share_error(&error);
        assert!(
            en.starts_with(&format!(
                "The name “{expected_name}” contains a slash or backslash."
            )),
            "path {raw_path:?} EN = {en:?}"
        );
        assert!(
            zh.starts_with(&format!("名称“{expected_name}”包含斜杠或反斜杠。")),
            "path {raw_path:?} ZH = {zh:?}"
        );
    }

    for relative in [".", "..", "/tmp/."] {
        let error = ShareError::SourceInvalidName {
            path: Some(relative.into()),
            detail: Some(SourceInvalidName::ControlOrFormat {
                code_point: Some("U+200B".into()),
            }),
        };
        let en = Language::English.share_error(&error);
        let zh = Language::SimplifiedChinese.share_error(&error);
        assert!(
            en.starts_with("This item’s name contains") && en.contains("U+200B"),
            "relative {relative:?} EN = {en:?}"
        );
        assert!(
            zh.starts_with("所选项目的名称包含") && zh.contains("U+200B"),
            "relative {relative:?} ZH = {zh:?}"
        );
    }
}
