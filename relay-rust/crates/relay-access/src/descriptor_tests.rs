use super::*;
use alloc::string::ToString;
use ed25519_dalek::{Signer, SigningKey};
use serde_json::{Value, json};

const NOW: u64 = 1_800_000_000;

fn signed(seed: u8, purpose: Purpose, mutate: impl FnOnce(&mut Value)) -> Envelope {
    let signing = SigningKey::from_bytes(&[seed; 32]);
    let raw_key = signing.verifying_key().to_bytes();
    let mut payload = json!({
        "version": DESCRIPTOR_VERSION,
        "platform": NODE_PLATFORM_NATIVE,
        "node_id": node_identity(&raw_key),
        "node_key": B64.encode(raw_key),
        "relay_endpoint": "wss://peer.example/v2/ws",
        "services": { "relay": true, "stun": false },
        "public_relay": { "state": "enabled", "anonymous": true },
        "stun": [],
        "zone": "global",
        "region": "jp-tokyo",
        "provider": "volunteer",
        "operator": "alice",
        "public_capacity_bytes_per_second": 3_125_000u64,
        "issued_at": NOW,
        "expires_at": NOW + purpose.lifetime(),
    });
    mutate(&mut payload);
    let bytes = serde_json::to_vec(&payload).unwrap();
    let sig = signing.sign(&[purpose.domain(), &bytes].concat());
    Envelope {
        version: DESCRIPTOR_VERSION,
        descriptor: B64.encode(bytes),
        signature: B64.encode(sig.to_bytes()),
    }
}

#[test]
fn verifies_live_and_gossip_envelopes_with_distinct_domains() {
    let live = signed(1, Purpose::Live, |_| {});
    let verified_live = live.verify(Purpose::Live, NOW).unwrap();
    assert_eq!(verified_live.relay_endpoint, "wss://peer.example/v2/ws");
    assert!(verified_live.offers_community_service());
    assert_eq!(
        live.verify(Purpose::Gossip, NOW).unwrap_err(),
        VerificationError::InvalidSignature
    );

    let gossip = signed(2, Purpose::Gossip, |_| {});
    assert!(gossip.verify(Purpose::Gossip, NOW).is_ok());
    assert_eq!(
        gossip.verify(Purpose::Live, NOW).unwrap_err(),
        VerificationError::InvalidSignature
    );
}

#[test]
fn optional_version_formats_do_not_gate_discovery_but_remain_signed() {
    for purpose in [Purpose::Live, Purpose::Gossip] {
        let mut envelope = signed(1, purpose, |p| {
            p["build"] = json!({ "channel": "custom" });
            p["software_version"] = json!({ "revision": "custom" });
        });
        let (peer, bytes) = envelope.verify_with_payload(purpose, NOW).unwrap();
        assert!(peer.offers_community_service());
        let mut changed: Value = serde_json::from_slice(&bytes).unwrap();
        changed["software_version"] = json!("v0.1.7");
        envelope.descriptor = B64.encode(serde_json::to_vec(&changed).unwrap());
        assert_eq!(
            envelope.verify(purpose, NOW),
            Err(VerificationError::InvalidSignature)
        );
    }
}

#[test]
fn rejects_identity_freshness_size_and_service_violations() {
    let mut wrong_version = signed(3, Purpose::Gossip, |_| {});
    wrong_version.version = 1;
    assert_eq!(
        wrong_version.verify(Purpose::Gossip, NOW).unwrap_err(),
        VerificationError::UnsupportedEnvelopeVersion(1)
    );

    let mut short_sig = signed(4, Purpose::Gossip, |_| {});
    short_sig.signature = "abc".to_string();
    assert_eq!(
        short_sig.verify(Purpose::Gossip, NOW).unwrap_err(),
        VerificationError::InvalidSignatureWidth
    );

    let bad_node_id = signed(5, Purpose::Gossip, |p| p["node_id"] = json!("wrong"));
    assert_eq!(
        bad_node_id.verify(Purpose::Gossip, NOW).unwrap_err(),
        VerificationError::NodeIdMismatch
    );

    let expired = signed(6, Purpose::Gossip, |p| p["expires_at"] = json!(NOW));
    let expired_err = expired.verify(Purpose::Gossip, NOW).unwrap_err();
    assert_eq!(
        expired_err,
        VerificationError::Expired {
            expires_at: NOW,
            now: NOW,
        }
    );
    assert!(expired_err.to_string().contains(&NOW.to_string()));

    let skewed_issued = NOW + trust::CLOCK_SKEW + 1;
    let skewed = signed(7, Purpose::Gossip, |p| {
        p["issued_at"] = json!(skewed_issued);
        p["expires_at"] = json!(NOW + trust::CLOCK_SKEW + 100);
    });
    let skewed_err = skewed.verify(Purpose::Gossip, NOW).unwrap_err();
    assert_eq!(
        skewed_err,
        VerificationError::IssuedInFuture {
            issued_at: skewed_issued,
            now: NOW,
        }
    );
    assert!(skewed_err.to_string().contains(&skewed_issued.to_string()));

    let bad_service = signed(8, Purpose::Gossip, |p| {
        p["services"] = json!({ "relay": false, "stun": true });
        p["public_relay"] = json!({ "state": "enabled", "anonymous": true });
        p["stun"] = json!(["stun:peer.example:3478"]);
    });
    assert_eq!(
        bad_service.verify(Purpose::Gossip, NOW).unwrap_err(),
        VerificationError::ServiceInvariant(InvariantError::EnabledWithoutRelayService)
    );
}

#[test]
fn null_optional_hint_fields_deserialize_as_empty_strings() {
    let envelope = signed(9, Purpose::Gossip, |p| {
        p["zone"] = Value::Null;
        p["region"] = Value::Null;
        p["provider"] = Value::Null;
        p["operator"] = Value::Null;
    });
    let verified = envelope.verify(Purpose::Gossip, NOW).unwrap();
    assert_eq!(verified.zone, "");
    assert_eq!(verified.region, "");
    assert_eq!(verified.provider, "");
    assert_eq!(verified.operator, "");
}

#[test]
fn decode_public_key_rejects_zero_and_noncanonical_encodings() {
    assert!(decode_public_key(&B64.encode([0u8; 32])).is_none());
    assert!(decode_public_key("too-short").is_none());
    let key = [7u8; 32];
    let encoded = B64.encode(key);
    assert_eq!(decode_public_key(&encoded), Some(key));
}
