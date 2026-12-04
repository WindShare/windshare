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

#[test]
fn fetches_authenticated_image_and_text_previews() {
    let payload = vec![137_u8, 80, 78, 71, 1, 2, 3, 4];
    let expected = payload.clone();
    let (endpoint, server) = spawn_mock_server(move |req, stream| {
        assert!(req.contains("GET /receive/preview?session_id=rs%3A1&file_id=abcd&mode=auto&allow_text=0&expected_size=8 HTTP/1.1"));
        assert!(req.contains("Authorization: Bearer secret-token"));
        let response = format!(
            "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nContent-Length: {}\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: {}\r\nX-WindShare-Preview-Width: 64\r\nX-WindShare-Preview-Height: 48\r\n\r\n",
            payload.len(),
            payload.len()
        );
        stream.write_all(response.as_bytes()).expect("write head");
        stream.write_all(&payload).expect("write body");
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
            "HTTP/1.1 200 OK\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: {}\r\nX-WindShare-Preview-Kind: text\r\nX-WindShare-Preview-File-Size: 999999\r\nX-WindShare-Preview-Truncated: true\r\n\r\n{body}",
            body.len()
        );
        stream.write_all(response.as_bytes()).expect("write text");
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

    // Mid-stream truncation (Content-Length 100, only 4 bytes sent) must fail.
    let (trunc_endpoint, trunc_server) = spawn_mock_server(move |_req, stream| {
        let response = "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nContent-Length: 100\r\nX-WindShare-Preview-Kind: image\r\nX-WindShare-Preview-File-Size: 100\r\nX-WindShare-Preview-Width: 10\r\nX-WindShare-Preview-Height: 10\r\n\r\n1234";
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
