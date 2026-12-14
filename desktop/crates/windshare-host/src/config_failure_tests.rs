use super::{ConfigFailure, ConfigFailureReason};

#[test]
fn deserializes_relay_empty_port_and_discovery_query_reasons() {
    for (raw, expected) in [
        ("relay_empty_port", ConfigFailureReason::RelayEmptyPort),
        (
            "relay_discovery_query",
            ConfigFailureReason::RelayDiscoveryQuery,
        ),
    ] {
        let parsed: ConfigFailure = serde_json::from_value(serde_json::json!({
            "operation": "load",
            "kind": "invalid_relay",
            "origin": "default",
            "reason": raw
        }))
        .unwrap();
        assert_eq!(parsed.reason, Some(expected));
    }
}
