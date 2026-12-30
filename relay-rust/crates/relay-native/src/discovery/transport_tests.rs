use super::*;
use http_body_util::Full;
use hyper::{Response as HyperResponse, StatusCode, body::Bytes, service::service_fn};
use hyper_util::rt::TokioIo;
use std::net::{Ipv4Addr, Ipv6Addr};
use tokio::net::TcpListener;

#[test]
fn select_public_addrs_balances_dual_stack_filters_private_and_caps_fanout() {
    let v6: Vec<SocketAddr> = (1..=6)
        .map(|n| {
            SocketAddr::new(
                IpAddr::V6(Ipv6Addr::new(0x2606, 0x4700, 0x4700, 0, 0, 0, 0, n)),
                443,
            )
        })
        .collect();
    let v4: Vec<SocketAddr> = (1..=5)
        .map(|n| SocketAddr::new(IpAddr::V4(Ipv4Addr::new(1, 1, 1, n)), 443))
        .collect();
    let mapped_v4_0 = SocketAddr::new(IpAddr::V6(Ipv4Addr::new(1, 1, 1, 1).to_ipv6_mapped()), 443);

    let input = vec![
        SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), 443),
        SocketAddr::new(IpAddr::V4(Ipv4Addr::new(100, 64, 0, 1)), 443),
        SocketAddr::new(
            IpAddr::V6(Ipv6Addr::new(0x2001, 0xdb8, 0, 0, 0, 0, 0, 1)),
            443,
        ),
        v6[0],
        v6[0],
        v6[1],
        v6[2],
        v6[3],
        v6[4],
        v6[5],
        mapped_v4_0,
        v4[0],
        v4[1],
        v4[2],
        v4[3],
        v4[4],
    ];

    let selected = select_public_addrs(input);
    assert_eq!(
        selected,
        vec![v6[0], v4[0], v6[1], v4[1], v6[2], v4[2], v6[3], v4[3]]
    );

    let v4_first = select_public_addrs([v4[0], v4[1], v6[0]]);
    assert_eq!(v4_first, vec![v4[0], v6[0], v4[1]]);

    let none = select_public_addrs([
        SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), 443),
        SocketAddr::new(IpAddr::V4(Ipv4Addr::new(192, 168, 1, 1)), 443),
    ]);
    assert_eq!(none, Vec::<SocketAddr>::new());
}

#[test]
fn relay_origin_and_seed_origin_enforce_dns_reserved_suffix_and_root_path_rules() {
    for raw in [
        "https://relay.example",
        "https://relay.example/",
        "https://relay.example./",
        "https://relay.example:8443/",
        "https://1.1.1.1",
        "https://[2606:4700:4700::1111]:8443",
    ] {
        assert!(relay_origin(raw).is_ok(), "relay_origin({raw})");
        assert!(seed_origin(raw).is_ok(), "seed_origin({raw})");
    }

    // Relay base URLs may carry subpath mounts while bootstrap seeds must be root origins.
    assert!(relay_origin("https://relay.example/mount").is_ok());
    assert!(seed_origin("https://relay.example/mount").is_err());

    for raw in [
        "http://relay.example",
        "https://localhost",
        "https://sub.localhost",
        "https://sub.localhost.",
        "https://printer.local",
        "https://printer.local.",
        "https://metadata.google.internal",
        "https://node.invalid",
        "https://hidden.onion",
        "https://router.home.arpa",
        "https://1.0.0.127.in-addr.arpa",
        "https://..",
        "https://.example",
        "https://a..b",
        "https://-bad.example",
        "https://127.1",
        "https://relay.example?",
        "https://relay.example#",
        "https://relay.example:0",
        "https://relay.example:65536",
    ] {
        assert!(relay_origin(raw).is_err(), "relay_origin({raw})");
        assert!(seed_origin(raw).is_err(), "seed_origin({raw})");
    }
}

#[tokio::test]
async fn resolve_to_addrs_falls_back_from_ipv6_to_ipv4_and_reports_connected_ip() {
    let live_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let live_addr = live_listener.local_addr().unwrap();
    let unreachable_v6 = SocketAddr::new(IpAddr::V6(Ipv6Addr::LOCALHOST), live_addr.port());
    let server = tokio::spawn(async move {
        if let Ok((stream, _)) = live_listener.accept().await {
            let io = TokioIo::new(stream);
            let _ = hyper::server::conn::http1::Builder::new()
                .serve_connection(
                    io,
                    service_fn(|_| async {
                        Ok::<_, std::io::Error>(
                            HyperResponse::builder()
                                .status(StatusCode::OK)
                                .header("connection", "close")
                                .body(Full::new(Bytes::from_static(b"ok")))
                                .unwrap(),
                        )
                    }),
                )
                .await;
        }
    });

    let client = Client::builder()
        .no_proxy()
        .timeout(TIMEOUT)
        .redirect(Policy::none())
        .resolve_to_addrs("peer.example", &[unreachable_v6, live_addr])
        .build()
        .unwrap();
    let response = client
        .get(format!("http://peer.example:{}/", live_addr.port()))
        .send()
        .await
        .unwrap();
    assert_eq!(response.remote_addr(), Some(live_addr));
    // The connected address is loopback, so verified_remote_ip must reject it.
    assert!(verified_remote_ip(&response).is_err());

    server.abort();
}

#[test]
fn relay_origin_and_seed_origin_unmap_ipv4_mapped_ipv6_literals() {
    for (raw, expected) in [
        ("https://[::ffff:1.1.1.1]", "https://1.1.1.1"),
        ("https://[::ffff:1.1.1.1]/", "https://1.1.1.1"),
        ("https://[::ffff:1.1.1.1]:8443/", "https://1.1.1.1:8443"),
        ("https://[::ffff:0101:0101]", "https://1.1.1.1"),
    ] {
        let relay = relay_origin(raw).unwrap_or_else(|e| panic!("relay_origin({raw}): {e}"));
        assert_eq!(
            relay.host(),
            Some(url::Host::Ipv4(Ipv4Addr::new(1, 1, 1, 1)))
        );
        assert_eq!(canonical_origin(&relay), expected);

        let seed = seed_origin(raw).unwrap_or_else(|e| panic!("seed_origin({raw}): {e}"));
        assert_eq!(
            seed.host(),
            Some(url::Host::Ipv4(Ipv4Addr::new(1, 1, 1, 1)))
        );
        assert_eq!(canonical_origin(&seed), expected);
    }

    let mounted = relay_origin("https://[::ffff:0101:0101]/mount").unwrap();
    assert_eq!(canonical_origin(&mounted), "https://1.1.1.1");
    assert!(seed_origin("https://[::ffff:0101:0101]/mount").is_err());

    for raw in [
        "https://[::ffff:127.0.0.1]",
        "https://[::ffff:10.0.0.1]",
        "https://[::ffff:198.51.100.1]",
    ] {
        assert!(relay_origin(raw).is_err(), "relay_origin({raw})");
        assert!(seed_origin(raw).is_err(), "seed_origin({raw})");
    }
}

#[test]
fn relay_origin_and_seed_origin_reject_noncanonical_authorities_and_dot_segments() {
    for raw in [
        // Public IPv4 numeric aliases and trailing dot.
        "https://1.1",
        "https://1.1:8443",
        "https://01.1.1.1",
        "https://0x01010101",
        "https://16843009",
        "https://1.1.1.1.",
        "https://1\u{3002}1",
        "https://1%E3%80%821",
        // Empty or present userinfo and trailing empty port delimiter.
        "https://@relay.example",
        "https://:@relay.example",
        "https://user@relay.example",
        "https://relay.example:",
        "https://1.1.1.1:",
        "https://[2606:4700:4700::1111]:",
        // Backslashes, control bytes, whitespace, and BOM.
        "https://relay.example\\",
        "https://relay.example\\mount",
        " https://relay.example",
        "https://relay.example ",
        "https://relay.\texample",
        "https://relay.\nexample",
        "\u{feff}https://relay.example",
        // Percent-encoded ASCII hosts and IPv6 zone IDs.
        "https://%72elay.example",
        "https://1.1.1.%31",
        "https://[2606:4700:4700::1111%25eth0]",
        // Dot-segment and malformed percent-escape paths before URL normalization.
        "https://relay.example/mount/..",
        "https://relay.example/a/../b",
        "https://relay.example/./a",
        "https://relay.example/.",
        "https://relay.example/%2e%2e",
        "https://relay.example/%zz",
        "https://relay.example/%ff",
    ] {
        assert!(
            relay_origin(raw).is_err(),
            "relay_origin({raw:?}) should fail"
        );
        assert!(
            seed_origin(raw).is_err(),
            "seed_origin({raw:?}) should fail"
        );
    }

    // Valid uppercase scheme, IDN, escaped UTF-8 host, IDNA dotted-quad, and leading-zero port.
    for (raw, expected) in [
        ("HTTPS://relay.example", "https://relay.example"),
        (
            "https://b\u{fc}cher.example",
            "https://xn--bcher-kva.example",
        ),
        ("https://%c3%bc.example", "https://xn--tda.example"),
        ("https://1\u{3002}1\u{3002}1\u{3002}1", "https://1.1.1.1"),
        ("https://1%E3%80%821.1.1", "https://1.1.1.1"),
        ("https://relay.example:0443/", "https://relay.example"),
        ("https://relay.example:08443/", "https://relay.example:8443"),
    ] {
        assert_eq!(
            canonical_origin_str(raw).unwrap(),
            expected,
            "relay_origin({raw:?})"
        );
        assert_eq!(
            canonical_origin(&seed_origin(raw).unwrap()),
            expected,
            "seed_origin({raw:?})"
        );
    }
    assert_eq!(
        canonical_origin(&relay_origin("https://relay.example/mount/v1").unwrap()),
        "https://relay.example"
    );
    assert!(seed_origin("https://relay.example/mount/v1").is_err());
}
