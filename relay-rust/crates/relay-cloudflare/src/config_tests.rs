use super::*;
use crate::persistence::{Image, parse_tag, tag};
use windshare_relay_core::lifecycle::Incarnation;

#[test]
fn routing_and_durable_identity_are_bound_without_credentials() {
    let hint = URL_SAFE_NO_PAD.encode([7; 12]);
    let route = Route::parse(&format!("https://relay.example/v2/ws?share_id={hint}")).unwrap();
    assert_eq!(route.endpoint, "wss://relay.example/v2/ws");
    assert_eq!(route.object_name(), hint);
    let mut image = Image::new(&route, std::num::NonZeroU64::MIN);
    let first = image.allocate().unwrap();
    let mut restored: Image = serde_json::from_slice(&serde_json::to_vec(&image).unwrap()).unwrap();
    let second = restored.allocate().unwrap();
    assert_ne!(first, second);
    let mut recreated = Image::new(&route, std::num::NonZeroU64::new(2).unwrap());
    assert_ne!(first, recreated.allocate().unwrap());
    assert_eq!(parse_tag(&tag(second)), Some(second));
    assert_eq!(
        restored
            .identity(Incarnation::new([1; 16]).unwrap())
            .unwrap()
            .share,
        route.share
    );
    let other = Route::parse(&format!("https://other.example/v2/ws?share_id={hint}")).unwrap();
    assert!(restored.check_route(&other).is_err());
    for raw in [
        "https://relay.example/v2/ws".to_owned(),
        format!("https://relay.example/v2/ws?share_id={hint}&share_id={hint}"),
        format!("https://relay.example/v2/ws?share_id={hint}&token=secret"),
        "https://relay.example/v2/ws?share_id=AAAAAAAAAAAAAAAA".to_owned(),
        "https://relay.example/v2/ws?share_id=short".to_owned(),
        format!("https://relay.example/wrong?share_id={hint}"),
    ] {
        assert!(Route::parse(&raw).is_err(), "{raw}");
    }
    for invalid in ["c-0-1", "c-1-0", "c-1-1-extra", "role-sender"] {
        assert!(parse_tag(invalid).is_none());
    }
}

#[test]
fn alarms_only_move_earlier_and_profile_fits_binary_attachments() {
    assert_eq!(earlier_alarm(None, Some(10)), Some(10));
    assert_eq!(earlier_alarm(Some(20), Some(10)), Some(10));
    assert_eq!(earlier_alarm(Some(10), Some(20)), None);
    assert_eq!(earlier_alarm(Some(10), Some(10)), None);
    assert_eq!(earlier_alarm(Some(10), None), None);
    budget()
        .check(limits().retained_flows_per_connection)
        .unwrap();
}

#[test]
fn delivery_window_clamps_to_sender_fair_share_across_boundaries() {
    let full_regular = Counts::new(
        CONNECTION_DATA_FRAMES - STARTUP_RESERVE_FRAMES,
        CONNECTION_DATA_BYTES - STARTUP_RESERVE_FRAMES * MAX_DATA_BYTES,
    );
    let to_receiver = delivery_window(Direction::ToReceiver, full_regular);
    let to_sender = delivery_window(Direction::ToSender, full_regular);
    assert_eq!(to_receiver, TO_RECEIVER_DELIVERY_WINDOW);
    assert_eq!(to_sender, TO_SENDER_DELIVERY_WINDOW);
    assert!(to_receiver.frames > to_sender.frames);
    assert_eq!(
        delivery_window(Direction::ToReceiver, Counts::new(1, MAX_DATA_BYTES)),
        TO_RECEIVER_DELIVERY_WINDOW
    );

    let cap_threshold = TO_SENDER_DELIVERY_WINDOW.frames * MAX_RECEIVERS_U64;
    for (regular_frames, expected_frames) in [
        (0, 1),
        (1, 1),
        (MAX_RECEIVERS_U64 - 1, 1),
        (MAX_RECEIVERS_U64, 1),
        (2 * MAX_RECEIVERS_U64 - 1, 1),
        (2 * MAX_RECEIVERS_U64, 2),
        (cap_threshold - 1, TO_SENDER_DELIVERY_WINDOW.frames - 1),
        (cap_threshold, TO_SENDER_DELIVERY_WINDOW.frames),
        (
            cap_threshold + MAX_RECEIVERS_U64,
            TO_SENDER_DELIVERY_WINDOW.frames,
        ),
    ] {
        let regular = Counts::new(regular_frames, regular_frames * MAX_DATA_BYTES);
        assert_eq!(
            delivery_window(Direction::ToSender, regular),
            Counts::new(expected_frames, TO_SENDER_DELIVERY_WINDOW.encoded_bytes),
            "regular_frames={regular_frames}"
        );
    }
}

#[test]
fn route_unmaps_ipv4_mapped_ipv6_for_canonical_relay_identity() {
    let hint = URL_SAFE_NO_PAD.encode([7; 12]);
    for (origin, canonical) in [
        ("https://[::ffff:c000:201]", "https://192.0.2.1"),
        ("http://[::ffff:192.0.2.1]:8484", "http://192.0.2.1:8484"),
    ] {
        let parse = |base| Route::parse(&format!("{base}/v2/ws?share_id={hint}")).unwrap();
        let mapped = parse(origin);
        let canonical = parse(canonical);
        assert_eq!(mapped, canonical);
        let image = Image::new(&mapped, std::num::NonZeroU64::MIN);
        assert_eq!(
            image
                .identity(Incarnation::new([1; 16]).unwrap())
                .unwrap()
                .relay,
            canonical.relay
        );
    }
}
