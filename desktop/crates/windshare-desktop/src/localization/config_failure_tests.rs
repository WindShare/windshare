use super::super::Text;
use super::Language;
use std::collections::HashSet;
use windshare_host::{Failure, Setup, SetupConnectionProblem, SetupContext, SetupRecovery};

fn setup_context(id: &str) -> SetupContext {
    SetupContext {
        id: id.into(),
        operation_id: String::new(),
        frontend_saved: false,
        relay_url: "https://relay.example".into(),
        relay_operation: None,
        relay_saved: false,
        relay_removed: false,
        isolated_records: 0,
    }
}

fn revocation_failure(problem: Option<SetupConnectionProblem>) -> Failure {
    let mut failure = Failure::new(
        Failure::CODE_SETUP_REVOCATION_PENDING,
        "setup cancelled locally, credential revocation still pending: raw detail",
    );
    failure.connection_problem = problem;
    failure
}

#[test]
fn revocation_pending_preserves_primary_semantics_and_appends_proxy_guidance() {
    let problems = [
        SetupConnectionProblem::ProxyAuth,
        SetupConnectionProblem::ProxyConfig,
        SetupConnectionProblem::Proxy,
    ];
    for locale in [Language::English, Language::SimplifiedChinese] {
        let primary = locale.text(Text::RevocationPending);
        let mut distinct = HashSet::new();
        for problem in problems {
            let error = revocation_failure(Some(problem));
            let setup = Setup::Failed {
                context: setup_context("setup:1"),
                recovery: Some(SetupRecovery::Revoke),
                suggest_access_key: false,
                error: error.clone(),
            };

            let rendered = locale.setup_failure_message(&setup, &error);
            let guidance = locale
                .proxy_guidance(&error)
                .expect("proxy problem should provide guidance");
            assert!(rendered.starts_with(primary));
            assert!(rendered.ends_with(guidance));
            assert_ne!(rendered, primary);
            assert!(!rendered.contains("raw detail"));
            assert_eq!(locale.failure_message(&error), rendered);
            if locale == Language::SimplifiedChinese {
                assert!(
                    !rendered.contains("。 "),
                    "unexpected ASCII space in Chinese: {rendered}"
                );
            }
            assert!(
                distinct.insert(rendered),
                "proxy problem {problem:?} collided with another guidance message"
            );
        }
    }

    let sample = revocation_failure(Some(SetupConnectionProblem::ProxyAuth));
    assert_ne!(
        Language::English.failure_message(&sample),
        Language::SimplifiedChinese.failure_message(&sample)
    );
}

#[test]
fn revocation_pending_never_yields_to_timeout_or_raw_fallback() {
    for problem in [
        Some(SetupConnectionProblem::Timeout),
        Some(SetupConnectionProblem::Unreachable),
        Some(SetupConnectionProblem::Unknown),
        None,
    ] {
        let error = revocation_failure(problem);
        let setup = Setup::Failed {
            context: setup_context("setup:1"),
            recovery: Some(SetupRecovery::Revoke),
            suggest_access_key: false,
            error: error.clone(),
        };

        for locale in [Language::English, Language::SimplifiedChinese] {
            let primary = locale.text(Text::RevocationPending);
            assert_eq!(locale.setup_failure_message(&setup, &error), primary);
            assert_eq!(locale.failure_message(&error), primary);
        }
    }
}

#[test]
fn rejected_command_is_not_misformatted_as_previous_revocation_pending() {
    let previous = Setup::Failed {
        context: setup_context("setup:1"),
        recovery: Some(SetupRecovery::Revoke),
        suggest_access_key: false,
        error: revocation_failure(Some(SetupConnectionProblem::ProxyAuth)),
    };
    let rejected = Failure::new("request_rejected", "application setup limit reached");

    for locale in [Language::English, Language::SimplifiedChinese] {
        assert_eq!(
            locale.setup_failure_message(&previous, &rejected),
            rejected.message
        );
    }
}

#[test]
fn non_revocation_proxy_failure_keeps_proxy_headline_and_access_key_advice() {
    let mut with_problem = Failure::new("setup_proxy_auth", "proxy auth failed");
    with_problem.connection_problem = Some(SetupConnectionProblem::ProxyAuth);
    let code_only = Failure::new("setup_proxy_auth", "proxy auth failed");

    for locale in [Language::English, Language::SimplifiedChinese] {
        let base = locale.failure_message(&with_problem);
        let guidance = locale
            .proxy_guidance(&with_problem)
            .expect("setup_proxy_auth should resolve proxy guidance");
        assert_eq!(base, locale.failure_message(&code_only));
        assert!(!base.starts_with(locale.text(Text::RevocationPending)));
        assert!(base.ends_with(guidance));
        assert_ne!(base, guidance);
        assert_ne!(base, with_problem.message);

        for error in [&with_problem, &code_only] {
            let setup_with_advice = Setup::Failed {
                context: setup_context("setup:2"),
                recovery: Some(SetupRecovery::Continue),
                suggest_access_key: true,
                error: error.clone(),
            };
            let setup_without_advice = Setup::Failed {
                context: setup_context("setup:2"),
                recovery: Some(SetupRecovery::Continue),
                suggest_access_key: false,
                error: error.clone(),
            };

            let with_advice = locale.setup_failure_message(&setup_with_advice, error);
            assert!(with_advice.starts_with(&base));
            assert_ne!(with_advice, base);
            assert_eq!(
                locale.setup_failure_message(&setup_without_advice, error),
                base
            );
            if locale == Language::SimplifiedChinese {
                assert!(
                    !with_advice.contains("。 "),
                    "unexpected ASCII space in Chinese: {with_advice}"
                );
            }
        }
    }

    assert_ne!(
        Language::English.failure_message(&with_problem),
        Language::SimplifiedChinese.failure_message(&with_problem)
    );
}

#[test]
fn settings_changed_setup_failures_localize_in_chinese_and_stay_distinct() {
    let pending = Failure::new(
        "setup_settings_changed_pending",
        "sharing settings changed during relay setup; cancel this setup and start again",
    );
    let restart = Failure::new(
        "setup_settings_changed",
        "sharing settings changed during relay setup; start again",
    );

    let zh_pending = Language::SimplifiedChinese.failure_message(&pending);
    let zh_restart = Language::SimplifiedChinese.failure_message(&restart);
    assert_ne!(zh_pending, pending.message);
    assert_ne!(zh_restart, restart.message);
    assert_ne!(zh_pending, zh_restart);
    assert_eq!(Language::English.failure_message(&pending), pending.message);
    assert_eq!(Language::English.failure_message(&restart), restart.message);
}
