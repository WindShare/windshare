use super::*;
use std::{net::TcpListener, sync::mpsc, thread};

fn spawn_mock_server(
    handler: impl FnOnce(String, &mut TcpStream) + Send + 'static,
) -> (Endpoint, thread::JoinHandle<()>) {
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind loopback");
    let address = listener.local_addr().expect("local addr").to_string();
    let handle = thread::spawn(move || {
        let (mut stream, _) = listener.accept().expect("accept");
        let mut reader = BufReader::new(stream.try_clone().expect("clone"));
        let mut request = String::new();
        loop {
            let mut line = String::new();
            let n = reader.read_line(&mut line).expect("read request");
            if n == 0 || line == "\r\n" {
                break;
            }
            request.push_str(&line);
        }
        handler(request, &mut stream);
    });
    (
        Endpoint {
            session_id: "test-session".into(),
            address,
            token: "secret-token".into(),
            log_directory: String::new(),
        },
        handle,
    )
}

fn write_chunked_body(stream: &mut TcpStream, chunks: &[&[u8]], trailer: Option<&str>) {
    for chunk in chunks {
        let header = format!("{:x}\r\n", chunk.len());
        stream
            .write_all(header.as_bytes())
            .expect("write chunk len");
        stream.write_all(chunk).expect("write chunk data");
        stream.write_all(b"\r\n").expect("write chunk crlf");
    }
    stream.write_all(b"0\r\n").expect("write final chunk");
    if let Some(error_hex) = trailer {
        let line = format!("X-WindShare-Preview-Error: {error_hex}\r\n");
        stream.write_all(line.as_bytes()).expect("write trailer");
    }
    stream.write_all(b"\r\n").expect("write trailer end");
}

fn hex_encode(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len() * 2);
    for byte in bytes {
        let _ = write!(out, "{byte:02x}");
    }
    out
}

#[test]
fn fetches_authenticated_image_and_text_previews() {
    let payload = vec![137_u8, 80, 78, 71, 1, 2, 3, 4];
    let expected = payload.clone();
    let (endpoint, server) = spawn_mock_server(move |req, stream| {
        assert!(req.contains("GET /receive/preview?session_id=rs%3A1&file_id=abcd&mode=auto&allow_text=0&expected_size=8 HTTP/1.1"));
        assert!(req.contains("Authorization: Bearer secret-token"));
        let response = format!(
            "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: {}\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: {}\r\nX-WindShare-Preview-Width: 64\r\nX-WindShare-Preview-Height: 48\r\n\r\n",
            payload.len(),
            payload.len()
        );
        stream.write_all(response.as_bytes()).expect("write head");
        write_chunked_body(stream, &[&payload[..4], &payload[4..]], None);
    });

    let result = fetch_over_loopback(
        &endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:1".into(),
            file_id: "abcd".into(),
            expected_size: Some(8),
            mode: ReceivePreviewMode::AutoPhoto,
            allow_text: false,
        },
        &PreviewCancelToken::new(),
    )
    .expect("image preview");
    server.join().expect("server join");

    assert_eq!(
        result,
        ReceivePreviewData::Image {
            format: ReceivePreviewImageFormat::Png,
            file_size: 8,
            width: 64,
            height: 48,
            bytes: expected,
        }
    );

    let (text_endpoint, text_server) = spawn_mock_server(move |_req, stream| {
        let body = "hello 中文";
        let response = format!(
            "HTTP/1.1 200 OK\r\nContent-Type: text/plain; charset=utf-8\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: {}\r\nX-WindShare-Preview-Kind: text\r\nX-WindShare-Preview-File-Size: 999999\r\nX-WindShare-Preview-Truncated: true\r\n\r\n",
            body.len()
        );
        stream
            .write_all(response.as_bytes())
            .expect("write text head");
        write_chunked_body(stream, &[body.as_bytes()], None);
    });

    let text_res = fetch_over_loopback(
        &text_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:2".into(),
            file_id: "beef".into(),
            expected_size: None,
            mode: ReceivePreviewMode::Manual,
            allow_text: true,
        },
        &PreviewCancelToken::new(),
    )
    .expect("text preview");
    text_server.join().expect("server join");

    assert_eq!(
        text_res,
        ReceivePreviewData::Text {
            file_size: 999_999,
            truncated: true,
            text: "hello 中文".into(),
        }
    );

    let (empty_endpoint, empty_server) = spawn_mock_server(move |_req, stream| {
        let response = "HTTP/1.1 200 OK\r\nContent-Type: text/plain; charset=utf-8\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: 0\r\nX-WindShare-Preview-Kind: text\r\nX-WindShare-Preview-File-Size: 0\r\nX-WindShare-Preview-Truncated: false\r\n\r\n";
        stream
            .write_all(response.as_bytes())
            .expect("write empty head");
        write_chunked_body(stream, &[], None);
    });
    let empty_res = fetch_over_loopback(
        &empty_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:3".into(),
            file_id: "0000".into(),
            expected_size: Some(0),
            mode: ReceivePreviewMode::Manual,
            allow_text: true,
        },
        &PreviewCancelToken::new(),
    )
    .expect("empty text preview");
    empty_server.join().expect("server join");
    assert_eq!(
        empty_res,
        ReceivePreviewData::Text {
            file_size: 0,
            truncated: false,
            text: String::new(),
        }
    );
}

#[test]
fn maps_structured_errors_and_rejects_truncated_body() {
    let (err_endpoint, err_server) = spawn_mock_server(move |_req, stream| {
        let body = r#"{"code":"preview_too_large","message":"too big"}"#;
        let response = format!(
            "HTTP/1.1 413 Payload Too Large\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}",
            body.len()
        );
        stream.write_all(response.as_bytes()).expect("write err");
    });
    let err = fetch_over_loopback(
        &err_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:1".into(),
            file_id: "abcd".into(),
            expected_size: None,
            mode: ReceivePreviewMode::Manual,
            allow_text: true,
        },
        &PreviewCancelToken::new(),
    )
    .expect_err("expected error");
    err_server.join().expect("server join");
    assert_eq!(err, ReceivePreviewError::TooLarge);

    // Abrupt mid-stream EOF without chunk terminator must fail.
    let (trunc_endpoint, trunc_server) = spawn_mock_server(move |_req, stream| {
        let response = "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: 100\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: 100\r\nX-WindShare-Preview-Width: 10\r\nX-WindShare-Preview-Height: 10\r\n\r\n4\r\n1234\r\n";
        stream.write_all(response.as_bytes()).expect("write trunc");
    });
    let trunc_err = fetch_over_loopback(
        &trunc_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:1".into(),
            file_id: "abcd".into(),
            expected_size: None,
            mode: ReceivePreviewMode::Manual,
            allow_text: false,
        },
        &PreviewCancelToken::new(),
    )
    .expect_err("expected truncation error");
    trunc_server.join().expect("server join");
    assert!(matches!(trunc_err, ReceivePreviewError::Failed(_)));

    // Clean chunked termination with fewer bytes than declared payload size and no error trailer must fail.
    let (short_endpoint, short_server) = spawn_mock_server(move |_req, stream| {
        let response = "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: 100\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: 100\r\nX-WindShare-Preview-Width: 10\r\nX-WindShare-Preview-Height: 10\r\n\r\n";
        stream
            .write_all(response.as_bytes())
            .expect("write short head");
        write_chunked_body(stream, &[b"1234"], None);
    });
    let short_err = fetch_over_loopback(
        &short_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:1".into(),
            file_id: "abcd".into(),
            expected_size: None,
            mode: ReceivePreviewMode::Manual,
            allow_text: false,
        },
        &PreviewCancelToken::new(),
    )
    .expect_err("expected short body error");
    short_server.join().expect("server join");
    assert!(matches!(short_err, ReceivePreviewError::Failed(_)));

    // Oversized chunk exceeding declared payload size must be rejected before reading past limit.
    let (over_endpoint, over_server) = spawn_mock_server(move |_req, stream| {
        let response = "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: 4\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: 4\r\nX-WindShare-Preview-Width: 10\r\nX-WindShare-Preview-Height: 10\r\n\r\n";
        stream
            .write_all(response.as_bytes())
            .expect("write over head");
        let _ = stream.write_all(b"8\r\n12345678\r\n0\r\n\r\n");
    });
    let over_err = fetch_over_loopback(
        &over_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:1".into(),
            file_id: "abcd".into(),
            expected_size: None,
            mode: ReceivePreviewMode::Manual,
            allow_text: false,
        },
        &PreviewCancelToken::new(),
    )
    .expect_err("expected oversized chunk error");
    over_server.join().expect("server join");
    assert!(matches!(over_err, ReceivePreviewError::Failed(_)));
}

#[test]
fn maps_mid_stream_trailer_errors() {
    // Mid-stream revision drift arrives via chunked error trailer and maps directly to RevisionChanged.
    let (drift_endpoint, drift_server) = spawn_mock_server(move |_req, stream| {
        let response = "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: 100\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: 100\r\nX-WindShare-Preview-Width: 10\r\nX-WindShare-Preview-Height: 10\r\n\r\n";
        stream
            .write_all(response.as_bytes())
            .expect("write drift head");
        let encoded = hex_encode(br#"{"code":"preview_revision_changed","message":"changed"}"#);
        write_chunked_body(stream, &[b"1234"], Some(&encoded));
    });
    let drift_err = fetch_over_loopback(
        &drift_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:1".into(),
            file_id: "abcd".into(),
            expected_size: Some(100),
            mode: ReceivePreviewMode::Manual,
            allow_text: false,
        },
        &PreviewCancelToken::new(),
    )
    .expect_err("expected mid-stream revision changed");
    drift_server.join().expect("server join");
    assert_eq!(drift_err, ReceivePreviewError::RevisionChanged);

    // Mid-stream engine failure trailer preserves engine_code for localized UI display.
    let (engine_endpoint, engine_server) = spawn_mock_server(move |_req, stream| {
        let response = "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: 100\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: 100\r\nX-WindShare-Preview-Width: 10\r\nX-WindShare-Preview-Height: 10\r\n\r\n";
        stream
            .write_all(response.as_bytes())
            .expect("write engine head");
        let encoded = hex_encode(
            br#"{"code":"preview_failed","engine_code":"session_failed","message":"connection lost"}"#,
        );
        write_chunked_body(stream, &[b"1234"], Some(&encoded));
    });
    let engine_err = fetch_over_loopback(
        &engine_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:1".into(),
            file_id: "abcd".into(),
            expected_size: Some(100),
            mode: ReceivePreviewMode::Manual,
            allow_text: false,
        },
        &PreviewCancelToken::new(),
    )
    .expect_err("expected mid-stream engine failure");
    engine_server.join().expect("server join");
    match engine_err {
        ReceivePreviewError::Failed(failure) => {
            assert_eq!(failure.code, "preview_failed");
            assert_eq!(failure.engine_code.as_deref(), Some("session_failed"));
        }
        other => panic!("expected Failed with session_failed, got {other:?}"),
    }

    // Malformed trailer hex fails closed instead of silently accepting partial bytes.
    let (bad_endpoint, bad_server) = spawn_mock_server(move |_req, stream| {
        let response = "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nTransfer-Encoding: chunked\r\nTrailer: X-WindShare-Preview-Error\r\nX-WindShare-Preview-Payload-Size: 4\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: 4\r\nX-WindShare-Preview-Width: 10\r\nX-WindShare-Preview-Height: 10\r\n\r\n";
        stream
            .write_all(response.as_bytes())
            .expect("write bad trailer head");
        write_chunked_body(stream, &[b"1234"], Some("not-valid-hex!"));
    });
    let bad_err = fetch_over_loopback(
        &bad_endpoint,
        &ReceivePreviewRequest {
            session_id: "rs:1".into(),
            file_id: "abcd".into(),
            expected_size: Some(4),
            mode: ReceivePreviewMode::Manual,
            allow_text: false,
        },
        &PreviewCancelToken::new(),
    )
    .expect_err("expected invalid trailer error");
    bad_server.join().expect("server join");
    assert!(matches!(bad_err, ReceivePreviewError::Failed(_)));
}

#[test]
fn cancel_token_interrupts_stalled_preview_immediately() {
    let (accepted_tx, accepted_rx) = mpsc::channel();
    let (release_tx, release_rx) = mpsc::channel();
    let (endpoint, server) = spawn_mock_server(move |_req, _stream| {
        let _ = accepted_tx.send(());
        let _ = release_rx.recv_timeout(Duration::from_secs(5));
    });

    let cancel = PreviewCancelToken::new();
    let worker_cancel = cancel.clone();
    let worker = thread::spawn(move || {
        fetch_over_loopback(
            &endpoint,
            &ReceivePreviewRequest {
                session_id: "rs:1".into(),
                file_id: "abcd".into(),
                expected_size: None,
                mode: ReceivePreviewMode::Manual,
                allow_text: true,
            },
            &worker_cancel,
        )
    });

    accepted_rx
        .recv_timeout(Duration::from_secs(2))
        .expect("server accepted request");
    cancel.cancel();

    let result = worker.join().expect("worker join");
    let _ = release_tx.send(());
    server.join().expect("server join");
    assert_eq!(result, Err(ReceivePreviewError::Cancelled));
}
