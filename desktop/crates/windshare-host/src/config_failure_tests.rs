use super::{ConfigFailure, ConfigFailureReason};

#[test]
fn deserializes_relay_and_frontend_port_reasons() {
    for (kind, raw, want) in [
        (
            "invalid_relay",
            "relay_empty_port",
            ConfigFailureReason::RelayEmptyPort,
        ),
        (
            "invalid_relay",
            "relay_invalid_port",
            ConfigFailureReason::RelayInvalidPort,
        ),
        (
            "invalid_frontend",
            "frontend_empty_port",
            ConfigFailureReason::FrontendEmptyPort,
        ),
        (
            "invalid_frontend",
            "frontend_invalid_port",
            ConfigFailureReason::FrontendInvalidPort,
        ),
    ] {
        let parsed: ConfigFailure = serde_json::from_value(serde_json::json!({
            "operation": "load",
            "kind": kind,
            "origin": "default",
            "reason": raw
        }))
        .unwrap();
        assert_eq!(parsed.reason, Some(want), "{raw}");
    }
}
