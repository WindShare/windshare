use super::{ConfigFailure, ConfigFailureReason};

#[test]
fn deserializes_relay_empty_port_reason() {
    let parsed: ConfigFailure = serde_json::from_value(serde_json::json!({
        "operation": "load",
        "kind": "invalid_relay",
        "origin": "default",
        "reason": "relay_empty_port"
    }))
    .unwrap();
    assert_eq!(parsed.reason, Some(ConfigFailureReason::RelayEmptyPort));
}
