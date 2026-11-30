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
    assert_eq!(
        expired.verify(Purpose::Gossip, NOW).unwrap_err(),
        VerificationError::Expired
    );

    let skewed = signed(7, Purpose::Gossip, |p| {
        p["issued_at"] = json!(NOW + trust::CLOCK_SKEW + 1);
        p["expires_at"] = json!(NOW + trust::CLOCK_SKEW + 100);
    });
    assert_eq!(
        skewed.verify(Purpose::Gossip, NOW).unwrap_err(),
        VerificationError::IssuedInFuture
    );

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
fn decode_public_key_rejects_zero_and_noncanonical_encodings() {
    assert!(decode_public_key(&B64.encode([0u8; 32])).is_none());
    assert!(decode_public_key("too-short").is_none());
    let key = [7u8; 32];
    let encoded = B64.encode(key);
    assert_eq!(decode_public_key(&encoded), Some(key));
}
