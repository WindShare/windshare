use super::*;
use crate::{connection::ConnectionLimits, test_support::connection};
use futures_util::StreamExt;
use std::time::Duration;
use tokio::io::{AsyncReadExt, DuplexStream};
use tokio_tungstenite::{
    WebSocketStream,
    tungstenite::{Message, protocol::Role},
};
use windshare_relay_core::share::AttemptRate;

const TEST_PIPE_BYTES: usize = MAX_HTTP_HEADER_BYTES * 4;
const UPGRADE_REQUEST: &str = "GET /base/v2/ws?share_id=AQEBAQEBAQEBAQEB HTTP/1.1\r\nHost: relay.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n";
const HEALTH_REQUEST: &str = "GET /healthz HTTP/1.1\r\nHost: relay.test\r\n\r\n";

fn pickup(path: &str, headers: &str) -> String {
    let request = UPGRADE_REQUEST.replace("/base/v2/ws?share_id=AQEBAQEBAQEBAQEB", path);
    format!("{request}{headers}\r\n")
}

#[tokio::test]
async fn pairing_requires_the_exact_mount_and_shares_origin_and_source_validation() {
    const JOIN: &str = "/base/v2/pairing/join";
    const SENDER: &str = "/base/v2/pairing/sender";
    let mut ingress = ingress(1);
    for (path, headers, status) in [
        (JOIN, "Origin: https://app.example\r\n", 101),
        (SENDER, "", 101),
        (SENDER, "Origin: null\r\n", 403),
        (JOIN, "Origin: https://other.example\r\n", 403),
        (JOIN, "Authorization: Bearer private\r\n", 400),
        (SENDER, "Authorization: Bearer unknown\r\n", 403),
        (
            SENDER,
            "Authorization: Bearer x\r\nAuthorization: Bearer y\r\n",
            400,
        ),
        ("/v2/pairing/join", "", 404),
        ("/base/v2/pairing/join?share_id=AQEBAQEBAQEBAQEB", "", 400),
        ("/base/v2/pairing/sender/", "", 404),
        (JOIN, "Content-Length: 1\r\n", 400),
    ] {
        let (response, upgrade) = exchange(&ingress, &pickup(path, headers)).await;
        assert!(
            response.starts_with(&format!("HTTP/1.1 {status} ")),
            "{response}"
        );
        assert_eq!(upgrade.unwrap().is_some(), status == 101);
    }
    ingress.sources = SourcePolicy::trusted_proxy([peer().ip()], "cf-connecting-ip").unwrap();
    for path in [SENDER, JOIN] {
        let (response, _) = exchange(&ingress, &pickup(path, "")).await;
        assert!(response.starts_with("HTTP/1.1 400 "));
        let (response, _) =
            exchange(&ingress, &pickup(path, "CF-Connecting-IP: 192.0.2.1\r\n")).await;
        assert!(response.starts_with("HTTP/1.1 101 "));
    }
    assert!(admission(&ingress).is_ok());
}

#[tokio::test]
async fn saturated_pairing_pools_leave_the_last_relay_control_slot_available() {
    use windshare_relay_pairing::Socket;
    let mut ingress = ingress(1);
    ingress.pairing = pairing::Host::new(1);
    let held = [pairing::Endpoint::Sender(None), pairing::Endpoint::Join]
        .into_iter()
        .enumerate()
        .map(|(n, endpoint)| {
            ingress
                .pairing
                .open(
                    Socket(n as u64 + 2),
                    endpoint,
                    peer().ip(),
                    &ingress.node.access,
                )
                .unwrap()
        })
        .collect::<Vec<_>>();
    for path in ["/base/v2/pairing/join", "/base/v2/pairing/sender"] {
        let (response, upgrade) = exchange(&ingress, &pickup(path, "")).await;
        assert!(response.starts_with("HTTP/1.1 503 "));
        assert!(!response.contains("owner-reserve"));
        assert!(upgrade.unwrap().is_none());
    }
    let (response, relay) = exchange(&ingress, &format!("{UPGRADE_REQUEST}\r\n")).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    assert!(matches!(
        relay.unwrap().unwrap().session,
        Session::Relay { .. }
    ));
    drop(held);
}

#[tokio::test]
async fn stalled_fragmented_pairing_headers_cannot_borrow_relay_http_capacity() {
    use crate::config::MAX_HTTP_REQUESTS;
    let ingress = ingress(1);
    let mut pending = Vec::new();
    for id in 1..=MAX_HTTP_REQUESTS {
        let (stream, mut peer_io) = tokio::io::duplex(TEST_PIPE_BYTES);
        let mut request = Box::pin(ingress.accept(
            stream,
            peer(),
            connection(id as u64),
            ingress.try_preface().unwrap(),
        ));
        peer_io.write_all(b"GET /base/v2/pa").await.unwrap();
        assert!(futures_util::poll!(&mut request).is_pending());
        peer_io
            .write_all(b"iring/join HTTP/1.1\r\nHost: example\r\n")
            .await
            .unwrap();
        match futures_util::poll!(&mut request) {
            std::task::Poll::Ready(result) => assert!(result.is_err()),
            std::task::Poll::Pending => pending.push((request, peer_io)),
        }
    }
    assert!(!pending.is_empty() && pending.len() < MAX_HTTP_REQUESTS);
    let held = (1..MAX_HTTP_REQUESTS)
        .map(|_| ingress.capacity.try_http().unwrap())
        .collect::<Vec<_>>();
    let (response, ready) = exchange(&ingress, &format!("{UPGRADE_REQUEST}\r\n")).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    assert!(matches!(
        ready.unwrap().unwrap().session,
        Session::Relay { .. }
    ));
    drop(held);
    drop(pending);
    let (response, _) = exchange(&ingress, &pickup("/base/v2/pairing/join", "")).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
}

fn peer() -> SocketAddr {
    "127.0.0.1:12345".parse().unwrap()
}

fn admission(ingress: &Ingress) -> Result<Arc<Admission>> {
    Ok(ingress.capacity.accept(
        peer().ip(),
        crate::test_support::Fixture::new().identity().share,
        connection(1),
        ingress.environment.now(),
        crate::connection::CapacityTier::Standard,
    )?)
}

fn ingress(burst: u32) -> Ingress {
    ingress_with_limits(
        burst,
        ConnectionLimits {
            senders: 1,
            receivers: 1,
            controls: 1,
            senders_per_source: 1,
            receivers_per_source: 1,
            controls_per_source: 1,
        },
    )
}

fn ingress_with_limits(burst: u32, limits: ConnectionLimits) -> Ingress {
    let environment = NativeEnvironment::new().unwrap();
    let capacity = Capacity::new(
        limits,
        AttemptRate {
            burst,
            refill: Duration::from_secs(3600),
        },
        environment.now(),
    )
    .unwrap();
    Ingress::new(
        Endpoint::parse("ws://relay.test/base/v2/ws").unwrap(),
        OriginPolicy::new(["https://app.example"], false).unwrap(),
        SourcePolicy::default(),
        capacity,
        environment,
    )
}

async fn exchange(
    ingress: &Ingress,
    request: &str,
) -> (String, Result<Option<Upgrade<DuplexStream>>>) {
    exchange_from(ingress, peer(), request).await
}

async fn exchange_from(
    ingress: &Ingress,
    peer: SocketAddr,
    request: &str,
) -> (String, Result<Option<Upgrade<DuplexStream>>>) {
    exchange_bytes(ingress, peer, request.as_bytes()).await
}

async fn exchange_bytes(
    ingress: &Ingress,
    peer: SocketAddr,
    request: &[u8],
) -> (String, Result<Option<Upgrade<DuplexStream>>>) {
    let (server, mut client) = tokio::io::duplex(TEST_PIPE_BYTES);
    client.write_all(request).await.unwrap();
    let reader = async {
        let mut bytes = Vec::new();
        while !bytes.ends_with(b"\r\n\r\n") {
            bytes.push(client.read_u8().await.unwrap());
        }
        let mut response = String::from_utf8(bytes).unwrap();
        if response.starts_with("HTTP/1.1 101 ") {
            assert!(response.contains("connection: Upgrade\r\n"), "{response}");
            assert!(response.contains("upgrade: websocket\r\n"), "{response}");
        }
        if !request.starts_with(b"HEAD ") && !response.starts_with("HTTP/1.1 101 ") {
            let mut body = String::new();
            client.read_to_string(&mut body).await.unwrap();
            response.push_str(&body);
        }
        response
    };
    let (response, upgraded) = tokio::join!(
        reader,
        ingress.accept(server, peer, connection(1), ingress.try_preface().unwrap())
    );
    (response, upgraded)
}

#[tokio::test]
async fn http_routes_health_methods_and_canonical_upgrade_path() {
    let ingress = ingress(32);
    for (request, status) in [
        (HEALTH_REQUEST.to_owned(), 200),
        (
            "HEAD /healthz HTTP/1.1\r\nHost: relay.test\r\n\r\n".to_owned(),
            200,
        ),
        (
            "POST /healthz HTTP/1.1\r\nHost: relay.test\r\n\r\n".to_owned(),
            405,
        ),
        (
            "GET /missing HTTP/1.1\r\nHost: relay.test\r\n\r\n".to_owned(),
            404,
        ),
        (
            "GET /base/healthz HTTP/1.1\r\nHost: relay.test\r\n\r\n".to_owned(),
            404,
        ),
        (
            "GET /base/v2/ws?share_id=AQEBAQEBAQEBAQEB HTTP/1.1\r\nHost: relay.test\r\n\r\n"
                .to_owned(),
            400,
        ),
        (format!("{UPGRADE_REQUEST}Content-Length: 1\r\n\r\nx"), 400),
        (
            format!("{UPGRADE_REQUEST}Transfer-Encoding: chunked\r\n\r\n"),
            400,
        ),
        (
            format!("{}\r\n", UPGRADE_REQUEST.replace("/base/v2/ws", "/v2/ws")),
            404,
        ),
        (
            format!("{}\r\n", UPGRADE_REQUEST.replace("GET ", "HEAD ")),
            405,
        ),
        (
            format!(
                "{}\r\n",
                UPGRADE_REQUEST.replace("?share_id=AQEBAQEBAQEBAQEB", "")
            ),
            400,
        ),
    ] {
        let (response, upgraded) = exchange(&ingress, &request).await;
        assert!(
            response.starts_with(&format!("HTTP/1.1 {status} ")),
            "{response}"
        );
        assert!(upgraded.unwrap().is_none());
        if request.starts_with("HEAD ") {
            assert!(response.ends_with("\r\n\r\n"));
        } else if status == 200 {
            assert!(response.ends_with("ok\n"));
        }
        if status == 405 && request.contains("/healthz ") {
            assert!(response.contains("allow: GET, HEAD\r\n"));
        }
    }
}

fn open_console(ingress: &Ingress, directory: &tempfile::TempDir) {
    let store = crate::Database::open(
        &directory.path().join("node.sqlite"),
        ingress.endpoint.identity,
    )
    .unwrap();
    ingress
        .node
        .identify(crate::node::Identity::generate().unwrap())
        .unwrap();
    ingress
        .node
        .open_console(&ingress.endpoint, &store)
        .unwrap();
}

#[tokio::test]
async fn console_rejects_ambiguous_headers_before_parsing_json() {
    let directory = tempfile::tempdir().unwrap();
    let ingress = Ingress {
        endpoint: Endpoint::parse("wss://relay.test/v2/ws").unwrap(),
        ..ingress(32)
    };
    open_console(&ingress, &directory);

    for (fields, status, code) in [
        (
            &b"Origin: https://relay.test\r\nOrigin: https://other.example"[..],
            403,
            "cross_site_request",
        ),
        (
            b"Sec-Fetch-Site: same-origin\r\nSec-Fetch-Site: cross-site",
            403,
            "cross_site_request",
        ),
        (b"Origin: \xff", 403, "cross_site_request"),
        (b"Sec-Fetch-Site: \xff", 403, "cross_site_request"),
        (b"Content-Type: text/plain", 415, "json_required"),
    ] {
        let request = [
            &b"POST /api/enrollments HTTP/1.1\r\nHost: relay.test\r\nContent-Type: application/json\r\n"[..],
            fields,
            b"\r\nContent-Length: 1\r\n\r\n{",
        ].concat();
        let (response, upgrade) = exchange_bytes(&ingress, peer(), &request).await;
        assert!(upgrade.unwrap().is_none());
        assert!(
            response.starts_with(&format!("HTTP/1.1 {status} ")),
            "{response}"
        );
        let body = response.split_once("\r\n\r\n").unwrap().1;
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(body).unwrap()["error"],
            code
        );
    }
}

#[tokio::test]
async fn configured_relay_endpoint_takes_precedence_over_console_api_prefix() {
    let directory = tempfile::tempdir().unwrap();
    let ingress = Ingress {
        endpoint: Endpoint::parse("wss://relay.test/api/sharing/v2/ws").unwrap(),
        ..ingress(32)
    };
    open_console(&ingress, &directory);

    let (response, upgraded) = exchange(
        &ingress,
        "GET /api/session HTTP/1.1\r\nHost: relay.test\r\n\r\n",
    )
    .await;
    assert!(response.starts_with("HTTP/1.1 401 "), "{response}");
    assert!(upgraded.unwrap().is_none());

    let request = UPGRADE_REQUEST.replace("/base/v2/ws", &ingress.endpoint.path);
    let (response, upgraded) = exchange(&ingress, &format!("{request}\r\n")).await;
    assert!(response.starts_with("HTTP/1.1 101 "), "{response}");
    assert!(upgraded.unwrap().is_some());
}

#[tokio::test]
async fn console_enrollment_isolates_proxy_sources_and_recovers_without_spending() {
    let directory = tempfile::tempdir().unwrap();
    let ingress = Ingress {
        endpoint: Endpoint::parse("wss://relay.test/v2/ws").unwrap(),
        sources: SourcePolicy::trusted_proxy([peer().ip()], "x-windshare-source-ip").unwrap(),
        ..ingress(32)
    };
    open_console(&ingress, &directory);

    let enroll = async |socket, address: &str, id: u8, status| {
        let body = serde_json::json!({
            "device_name": "Laptop",
            "claim_digest": windshare_relay_console::text_id(&[id; 32]),
        })
        .to_string();
        let request = format!(
            "POST /api/enrollments HTTP/1.1\r\nHost: relay.test\r\nContent-Type: application/json\r\nX-Windshare-Source-Ip: {address}\r\nContent-Length: {}\r\n\r\n{body}",
            body.len()
        );
        let (response, _) = exchange_from(&ingress, socket, &request).await;
        assert!(
            response.starts_with(&format!("HTTP/1.1 {status} ")),
            "{response}"
        );
        serde_json::from_str::<serde_json::Value>(response.split_once("\r\n\r\n").unwrap().1)
            .unwrap()
    };
    let office = "192.0.2.10";
    let other = "192.0.2.11";
    let malformed = enroll(peer(), "malformed", 1, 400).await;
    assert_eq!(malformed["error"], "invalid_proxy_source");
    let first = enroll(peer(), office, 1, 200).await;
    for id in 2..=30 {
        enroll(peer(), office, id, 200).await;
    }
    let limited = enroll(peer(), office, 31, 429).await;
    assert_eq!(limited["error"], "slow_down");
    assert!(limited["retry_after_ms"].as_u64().unwrap() > 0);
    assert_eq!(enroll(peer(), office, 1, 200).await, first);
    // Existing enrollment recovery succeeds even when a proxy header is malformed.
    assert_eq!(enroll(peer(), "malformed", 1, 200).await, first);
    // A direct connection from the same office cannot substitute a forwarded address.
    enroll("192.0.2.10:4321".parse().unwrap(), other, 31, 429).await;
    enroll(peer(), other, 31, 200).await;
}

#[tokio::test]
async fn console_static_assets_cache_only_hashed_bundles() {
    let directory = tempfile::tempdir().unwrap();
    let ingress = Ingress {
        endpoint: Endpoint::parse("wss://relay.test/v2/ws").unwrap(),
        ..ingress(32)
    };
    open_console(&ingress, &directory);

    let (page, upgraded) = exchange(&ingress, "GET / HTTP/1.1\r\nHost: relay.test\r\n\r\n").await;
    assert!(page.starts_with("HTTP/1.1 200 "), "{page}");
    assert!(page.contains("cache-control: no-store\r\n"), "{page}");
    assert!(page.contains("connection: close\r\n"), "{page}");
    assert!(upgraded.unwrap().is_none());

    let asset_path = page
        .split("src=\"")
        .nth(1)
        .and_then(|rest| rest.split('"').next())
        .expect("console entry script");
    assert!(asset_path.starts_with("/assets/"), "{asset_path}");
    let (bundle, upgraded) = exchange(
        &ingress,
        &format!("GET {asset_path} HTTP/1.1\r\nHost: relay.test\r\n\r\n"),
    )
    .await;
    assert!(bundle.starts_with("HTTP/1.1 200 "), "{bundle}");
    assert!(
        bundle.contains("cache-control: public, max-age=31536000, immutable\r\n"),
        "{bundle}"
    );
    assert!(bundle.contains("connection: close\r\n"), "{bundle}");
    assert!(upgraded.unwrap().is_none());

    let (api, upgraded) = exchange(
        &ingress,
        "GET /api/session HTTP/1.1\r\nHost: relay.test\r\n\r\n",
    )
    .await;
    assert!(api.starts_with("HTTP/1.1 401 "), "{api}");
    assert!(api.contains("cache-control: no-store\r\n"), "{api}");
    assert!(upgraded.unwrap().is_none());
}

#[tokio::test]
async fn health_and_rejections_do_not_consume_upgrade_attempts() {
    let ingress = ingress(1);
    for request in [
        HEALTH_REQUEST.to_owned(),
        format!("{UPGRADE_REQUEST}Origin: https://evil.example\r\n\r\n"),
        format!("{UPGRADE_REQUEST}Origin: \r\n\r\n"),
        format!(
            "{UPGRADE_REQUEST}Origin: https://app.example\r\nOrigin: https://app.example\r\n\r\n"
        ),
        format!(
            "{}\r\n",
            UPGRADE_REQUEST.replace("Sec-WebSocket-Version: 13", "Sec-WebSocket-Version: 12")
        ),
    ] {
        let (response, upgraded) = exchange(&ingress, &request).await;
        assert!(!response.starts_with("HTTP/1.1 101 "));
        assert!(upgraded.unwrap().is_none());
    }
    let (response, upgraded) = exchange(
        &ingress,
        &format!("{UPGRADE_REQUEST}Origin: https://app.example\r\n\r\n"),
    )
    .await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    drop(upgraded.unwrap().unwrap());
    let (response, upgraded) = exchange(&ingress, &format!("{UPGRADE_REQUEST}\r\n")).await;
    assert!(response.starts_with("HTTP/1.1 503 "));
    assert!(upgraded.unwrap().is_none());
    let (response, _) = exchange(&ingress, HEALTH_REQUEST).await;
    assert!(response.starts_with("HTTP/1.1 200 "));
}

#[tokio::test]
async fn health_survives_full_business_and_control_budgets_and_upgrade_owns_its_slot() {
    let ingress = ingress(16);
    let business = admission(&ingress).unwrap();
    let init = windshare_relay_core::registration::RegisterInit::decode(
        &crate::test_support::Fixture::new().bytes("registerInitB64"),
    )
    .unwrap();
    business
        .promote_role(
            windshare_relay_core::share::RoleRequest::Sender {
                mode: windshare_relay_core::registration::RegistrationMode::Fresh,
                registration: init.registration(),
            },
            crate::connection::CapacityTier::Standard,
        )
        .unwrap();
    let (response, upgraded) = exchange(&ingress, &format!("{UPGRADE_REQUEST}\r\n")).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    let upgraded = upgraded.unwrap().unwrap();
    assert!(admission(&ingress).is_err());
    let (response, _) = exchange(&ingress, HEALTH_REQUEST).await;
    assert!(response.starts_with("HTTP/1.1 200 "));
    let (response, refused) = exchange(&ingress, &format!("{UPGRADE_REQUEST}\r\n")).await;
    assert!(response.starts_with("HTTP/1.1 503 "));
    assert!(refused.unwrap().is_none());
    assert!(!response.contains("retry-after:"));
    assert!(!response.contains("windshare-admission:"));
    drop(upgraded);
    assert!(admission(&ingress).is_ok());
    drop(business);
}

#[tokio::test]
async fn owner_reserve_hint_tracks_resident_ownership_under_control_pressure() {
    use crate::node::{Identity, access::Policy};
    use windshare_relay_access::{Attribution, Credential, CredentialSource, Digest};

    let ingress = ingress_with_limits(32, ConnectionLimits::default());
    let access = &ingress.node.access;
    let key = Credential {
        source: CredentialSource::Configuration,
        digest: Digest::of(b"configured-key"),
        ..Identity::generate().unwrap().owner()
    };
    let principal = key.principal;
    let local = key.active_attribution().unwrap();
    let mut policy = Policy::default();
    policy.credentials.push(key);
    access.configure(policy.clone()).unwrap();

    let request = format!("{UPGRADE_REQUEST}\r\n");
    let (_, first) = exchange(&ingress, &request).await;
    let Session::Relay { share, .. } = first.unwrap().unwrap().session else {
        panic!("expected relay")
    };
    let _held: Vec<_> = std::iter::from_fn(|| admission(&ingress).ok()).collect();
    let check_hint = async |expected| {
        let (response, upgrade) = exchange(&ingress, &request).await;
        assert!(upgrade.unwrap().is_none());
        assert!(response.starts_with("HTTP/1.1 503 "), "{response}");
        assert_eq!(
            response.contains("windshare-admission: owner-reserve\r\n"),
            expected,
            "{response}"
        );
    };

    check_hint(true).await;
    let anonymous = access
        .reserve(share, Attribution::Anonymous, peer().ip())
        .unwrap();
    check_hint(false).await;
    drop(anonymous);

    let _resident = access.reserve(share, local, peer().ip()).unwrap();
    check_hint(false).await;
    // Both requests use Standard capacity. Only the share's ownership changes.
    policy.owner_principals.push(principal);
    access.configure(policy).unwrap();
    check_hint(true).await;
    let retry = format!("{UPGRADE_REQUEST}Authorization: Bearer configured-key\r\n\r\n");
    let (response, upgrade) = exchange(&ingress, &retry).await;
    assert!(response.starts_with("HTTP/1.1 101 "), "{response}");
    assert!(upgrade.unwrap().is_some());
}

#[tokio::test]
async fn upgrade_preserves_frames_read_with_request_headers() {
    let ingress = ingress(16);
    let (server, mut client) = tokio::io::duplex(TEST_PIPE_BYTES);
    let mut bytes = format!("{UPGRADE_REQUEST}\r\n").into_bytes();
    // Masked binary "ab" arrives in the same write as the HTTP request.
    bytes.extend_from_slice(&[0x82, 0x82, 1, 2, 3, 4, b'a' ^ 1, b'b' ^ 2]);
    client.write_all(&bytes).await.unwrap();
    let Upgrade {
        stream,
        buffered,
        session,
        ..
    } = ingress
        .accept(
            server,
            peer(),
            connection(1),
            ingress.try_preface().unwrap(),
        )
        .await
        .unwrap()
        .unwrap();
    let mut socket =
        WebSocketStream::from_partially_read(stream, buffered, Role::Server, None).await;
    assert_eq!(
        socket.next().await.unwrap().unwrap(),
        Message::Binary(b"ab".to_vec().into())
    );
    drop(socket);
    drop(session);
}

#[tokio::test]
async fn oversized_and_excessive_headers_are_bounded_before_admission() {
    let ingress = ingress(1);
    for headers in [
        format!("X-Padding: {}\r\n", "x".repeat(MAX_HTTP_HEADER_BYTES)),
        "X-Padding: x\r\n".repeat(MAX_HTTP_HEADERS),
    ] {
        let (response, upgraded) =
            exchange(&ingress, &format!("{UPGRADE_REQUEST}{headers}\r\n")).await;
        assert!(response.starts_with("HTTP/1.1 431 "), "{response}");
        assert!(upgraded.is_err());
    }
    assert!(admission(&ingress).is_ok());
}

#[tokio::test(start_paused = true)]
async fn incomplete_request_expires_on_the_http_deadline() {
    let ingress = ingress(1);
    let (server, mut client) = tokio::io::duplex(TEST_PIPE_BYTES);
    client
        .write_all(b"GET /healthz HTTP/1.1\r\n")
        .await
        .unwrap();
    let started = tokio::time::Instant::now();
    assert!(
        ingress
            .accept(
                server,
                peer(),
                connection(1),
                ingress.try_preface().unwrap()
            )
            .await
            .is_err()
    );
    assert_eq!(started.elapsed(), HTTP_REQUEST_TIMEOUT);
    assert_eq!(
        client.read_u8().await.unwrap_err().kind(),
        std::io::ErrorKind::UnexpectedEof
    );
    assert!(admission(&ingress).is_ok());
}

#[tokio::test(start_paused = true)]
async fn blocked_response_expires_and_releases_pending_upgrade_admission() {
    let ingress = ingress(16);
    for request in [HEALTH_REQUEST.to_owned(), format!("{UPGRADE_REQUEST}\r\n")] {
        let (server, mut client) = tokio::io::duplex(1);
        let started = tokio::time::Instant::now();
        let (upgraded, written) = tokio::join!(
            ingress.accept(
                server,
                peer(),
                connection(1),
                ingress.try_preface().unwrap()
            ),
            client.write_all(request.as_bytes()),
        );
        written.unwrap();
        assert!(upgraded.is_err());
        assert_eq!(started.elapsed(), HTTP_REQUEST_TIMEOUT);
        assert!(admission(&ingress).is_ok());
    }
}

#[tokio::test]
async fn proxy_sources_are_isolated_and_invalid_identity_does_not_spend_admission() {
    let mut ingress = ingress_with_limits(
        3,
        ConnectionLimits {
            senders: 2,
            receivers: 2,
            controls: 2,
            senders_per_source: 1,
            receivers_per_source: 1,
            controls_per_source: 1,
        },
    );
    ingress.sources = SourcePolicy::trusted_proxy([peer().ip()], "cf-connecting-ip").unwrap();
    for headers in [
        "",
        "CF-Connecting-IP: invalid\r\n",
        "CF-Connecting-IP: 192.0.2.1, 192.0.2.2\r\n",
        "CF-Connecting-IP: 192.0.2.1\r\nCF-Connecting-IP: 192.0.2.2\r\n",
    ] {
        let (response, upgraded) =
            exchange(&ingress, &format!("{UPGRADE_REQUEST}{headers}\r\n")).await;
        assert!(response.starts_with("HTTP/1.1 400 "), "{response}");
        assert!(upgraded.unwrap().is_none());
    }
    let first_request = format!("{UPGRADE_REQUEST}CF-Connecting-IP: 192.0.2.1\r\n\r\n");
    let second_request = format!("{UPGRADE_REQUEST}CF-Connecting-IP: 2001:db8::1\r\n\r\n");
    let (response, first) = exchange(&ingress, &first_request).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    let (response, rejected) = exchange(&ingress, &first_request).await;
    assert!(response.starts_with("HTTP/1.1 503 "));
    assert!(rejected.unwrap().is_none());
    let (response, second) = exchange(&ingress, &second_request).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    let (response, _) = exchange(&ingress, HEALTH_REQUEST).await;
    assert!(response.starts_with("HTTP/1.1 200 "));
    drop(first.unwrap().unwrap());
    let (response, replacement) = exchange(&ingress, &first_request).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    drop(second.unwrap().unwrap());
    drop(replacement.unwrap().unwrap());
}

#[tokio::test]
async fn direct_upgrade_uses_socket_ip_without_port_or_forwarded_header_bypass() {
    let ingress = ingress_with_limits(
        8,
        ConnectionLimits {
            senders: 2,
            receivers: 2,
            controls: 2,
            senders_per_source: 1,
            receivers_per_source: 1,
            controls_per_source: 1,
        },
    );
    let (response, first) = exchange(&ingress, &format!("{UPGRADE_REQUEST}\r\n")).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    let forged = format!(
        "{UPGRADE_REQUEST}CF-Connecting-IP: 192.0.2.1\r\nX-Forwarded-For: 192.0.2.2\r\n\r\n"
    );
    let (response, rejected) =
        exchange_from(&ingress, "127.0.0.1:54321".parse().unwrap(), &forged).await;
    assert!(response.starts_with("HTTP/1.1 503 "));
    assert!(rejected.unwrap().is_none());
    let (response, other) =
        exchange_from(&ingress, "127.0.0.2:54321".parse().unwrap(), &forged).await;
    assert!(response.starts_with("HTTP/1.1 101 "));
    drop(first.unwrap().unwrap());
    drop(other.unwrap().unwrap());
}

#[tokio::test]
async fn exhausted_public_budget_refuses_unowned_upgrades() {
    use crate::node::{Ceiling, Settings};
    let ingress = ingress(16);
    let directory = tempfile::tempdir().unwrap();
    let store = crate::Database::open(
        &directory.path().join("node.sqlite"),
        ingress.endpoint.identity,
    )
    .unwrap();
    let settings = Settings {
        ceiling: Ceiling {
            daily_bytes: Some(0),
            ..Default::default()
        },
        ..Default::default()
    };
    ingress.node.configure(settings, store).unwrap();
    let (response, refused) = exchange(
        &ingress,
        &format!("{UPGRADE_REQUEST}Authorization: Bearer public-ticket\r\n\r\n"),
    )
    .await;
    assert!(response.starts_with("HTTP/1.1 503 "), "{response}");
    assert!(response.contains("retry-after: 30\r\n"), "{response}");
    assert!(refused.unwrap().is_none());
    let (response, unknown) = exchange(&ingress, &format!("{UPGRADE_REQUEST}\r\n")).await;
    assert!(response.starts_with("HTTP/1.1 503 "), "{response}");
    assert!(response.contains("retry-after: 30\r\n"), "{response}");
    assert!(!response.contains("windshare-admission:"));
    assert!(unknown.unwrap().is_none());
}

#[tokio::test]
async fn console_contribution_post_updates_discovery_synchronously_without_retaining_lease() {
    use crate::node::{Ceiling, Identity, Settings};
    use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};

    let directory = tempfile::tempdir().unwrap();
    let db_path = directory.path().join("node.sqlite");
    let ingress = Ingress {
        endpoint: Endpoint::parse("wss://relay.test/v2/ws").unwrap(),
        ..ingress(32)
    };
    let identity = Identity::generate().unwrap();
    let token = identity.initialization_token();
    let store = crate::Database::open(&db_path, ingress.endpoint.identity).unwrap();
    ingress.node.identify(identity).unwrap();
    ingress
        .node
        .configure(
            Settings {
                ceiling: Ceiling {
                    bytes_per_second: Some(4_000_000),
                    connections: Some(12),
                    ..Default::default()
                },
                ..Settings::default()
            },
            store.clone(),
        )
        .unwrap();
    ingress
        .node
        .open_console(&ingress.endpoint, &store)
        .unwrap();
    drop(store);

    let init_body = serde_json::json!({
        "token": token,
        "password": "development-password",
    })
    .to_string();
    let init_request = format!(
        "POST /api/initialize HTTP/1.1\r\nHost: relay.test\r\nOrigin: https://relay.test\r\nContent-Type: Application/JSON; charset=utf-8\r\nContent-Length: {}\r\n\r\n{init_body}",
        init_body.len()
    );
    let (init_response, upgraded) = exchange(&ingress, &init_request).await;
    assert!(
        init_response.starts_with("HTTP/1.1 200 "),
        "{init_response}"
    );
    assert!(upgraded.unwrap().is_none());
    let cookie = init_response
        .lines()
        .find_map(|line| {
            let (name, value) = line.split_once(':')?;
            name.eq_ignore_ascii_case("set-cookie")
                .then(|| value.trim().split(';').next().unwrap().to_owned())
        })
        .expect("admin session cookie");

    let (session_response, _) = exchange(
        &ingress,
        &format!("GET /api/session HTTP/1.1\r\nHost: relay.test\r\nCookie: other=1\r\nCookie: {cookie}\r\n\r\n"),
    )
    .await;
    assert!(
        session_response.starts_with("HTTP/1.1 200 "),
        "{session_response}"
    );
    let session_body: serde_json::Value =
        serde_json::from_str(session_response.split("\r\n\r\n").nth(1).unwrap()).unwrap();
    assert_eq!(session_body["capabilities"]["contribution"], true);

    let update_body = serde_json::json!({
        "enabled": false,
        "daily_bytes": 1_048_576,
        "bytes_per_second": 2_000_000,
        "connections": 64,
        "host_uplink": 20_000_000,
    })
    .to_string();
    let update_request = format!(
        "POST /api/contribution HTTP/1.1\r\nHost: relay.test\r\nOrigin: https://relay.test\r\nCookie: {cookie}\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{update_body}",
        update_body.len()
    );
    let (update_response, _) = exchange(&ingress, &update_request).await;
    assert!(
        update_response.starts_with("HTTP/1.1 200 "),
        "{update_response}"
    );
    let receipt: serde_json::Value =
        serde_json::from_str(update_response.split("\r\n\r\n").nth(1).unwrap()).unwrap();
    assert_eq!(
        receipt["policy"],
        serde_json::json!({
                "enabled": false,
                "daily_bytes": 1_048_576,
                "bytes_per_second": 2_000_000,
                "connections": 64,
                "host_uplink": 20_000_000,
        })
    );

    // Without running Runtime::maintain, discovery must reflect the update immediately.
    let (discovery_response, _) = exchange(
        &ingress,
        "GET /.well-known/windshare HTTP/1.1\r\nHost: relay.test\r\n\r\n",
    )
    .await;
    assert!(
        discovery_response.starts_with("HTTP/1.1 200 "),
        "{discovery_response}"
    );
    let envelope: serde_json::Value =
        serde_json::from_str(discovery_response.split("\r\n\r\n").nth(1).unwrap()).unwrap();
    let payload = URL_SAFE_NO_PAD
        .decode(envelope["descriptor"].as_str().unwrap())
        .unwrap();
    let descriptor: serde_json::Value = serde_json::from_slice(&payload).unwrap();
    assert_eq!(descriptor["public_relay"]["state"], "disabled");
    assert_eq!(descriptor["public_capacity_bytes_per_second"], 4_000_000);
    assert_eq!(ingress.node.access.public_connections(), 12);

    // Dropping Ingress must release Runtime and Console cleanly with no Arc cycle leaking the DB lease.
    let identity = ingress.endpoint.identity;
    drop(ingress);
    assert!(crate::Database::open(&db_path, identity).is_ok());
}
