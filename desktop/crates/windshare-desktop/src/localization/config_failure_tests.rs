use super::Language;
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
    for (problem, en_guidance, zh_guidance) in [
        (
            SetupConnectionProblem::ProxyAuth,
            "Check your proxy credentials.",
            "请检查代理认证方式和账号密码。",
        ),
        (
            SetupConnectionProblem::ProxyConfig,
            "Check the proxy protocol, address and port.",
            "请检查代理协议、地址和端口。",
        ),
        (
            SetupConnectionProblem::Proxy,
            "Check your network and proxy settings.",
            "请检查网络和代理设置。",
        ),
    ] {
        let error = revocation_failure(Some(problem));
        let setup = Setup::Failed {
            context: setup_context("setup:1"),
            recovery: Some(SetupRecovery::Revoke),
            suggest_access_key: false,
            error: error.clone(),
        };

        let en = Language::English.setup_failure_message(&setup, &error);
        assert_eq!(
            en,
            format!("Pairing cancelled locally. Credential revocation is pending. {en_guidance}")
        );
        assert_eq!(Language::English.failure_message(&error), en);

        let zh = Language::SimplifiedChinese.setup_failure_message(&setup, &error);
        assert_eq!(
            zh,
            format!("已在本机取消配对，远端凭据仍待撤销。{zh_guidance}")
        );
        assert!(
            !zh.contains("。 "),
            "unexpected ASCII space in Chinese: {zh}"
        );
        assert_eq!(Language::SimplifiedChinese.failure_message(&error), zh);
    }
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

        assert_eq!(
            Language::English.setup_failure_message(&setup, &error),
            "Pairing cancelled locally. Credential revocation is pending."
        );
        assert_eq!(
            Language::SimplifiedChinese.setup_failure_message(&setup, &error),
            "已在本机取消配对，远端凭据仍待撤销。"
        );
        assert_eq!(
            Language::SimplifiedChinese.failure_message(&error),
            "已在本机取消配对，远端凭据仍待撤销。"
        );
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

    assert_eq!(
        Language::English.setup_failure_message(&previous, &rejected),
        "application setup limit reached"
    );
    assert_eq!(
        Language::SimplifiedChinese.setup_failure_message(&previous, &rejected),
        "application setup limit reached"
    );
}

#[test]
fn non_revocation_proxy_failure_keeps_proxy_headline_and_access_key_advice() {
    for problem in [Some(SetupConnectionProblem::ProxyAuth), None] {
        let mut error = Failure::new("setup_proxy_auth", "proxy auth failed");
        error.connection_problem = problem;
        let setup = Setup::Failed {
            context: setup_context("setup:2"),
            recovery: Some(SetupRecovery::Continue),
            suggest_access_key: true,
            error: error.clone(),
        };

        assert_eq!(
            Language::English.setup_failure_message(&setup, &error),
            "Proxy connection failed. Check your proxy credentials. You can also add the relay with an existing access key."
        );
        assert_eq!(
            Language::SimplifiedChinese.setup_failure_message(&setup, &error),
            "代理连接失败。请检查代理认证方式和账号密码。也可使用已有访问密钥添加中转。"
        );
    }
}
