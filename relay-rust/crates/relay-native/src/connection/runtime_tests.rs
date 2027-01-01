use super::*;
use crate::{config::CONTROL_QUEUE_FRAMES, connection::Outbox, test_support::connection};
use futures_util::SinkExt;
use std::{
    io,
    pin::Pin,
    sync::atomic::{AtomicBool, Ordering},
    task::{Context, Poll},
};
use tokio::io::{DuplexStream, ReadBuf};
use tokio_tungstenite::tungstenite::protocol::{Role, WebSocketConfig};

const PIPE_BYTES: usize = 64;
const BLOCKED_FRAME_BYTES: usize = 256;

struct TrackedIo {
    stream: DuplexStream,
    blocked: Arc<Notify>,
    dropped: Arc<AtomicBool>,
}
impl Drop for TrackedIo {
    fn drop(&mut self) {
        self.dropped.store(true, Ordering::Release);
    }
}
impl AsyncRead for TrackedIo {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_read(cx, buf)
    }
}
impl AsyncWrite for TrackedIo {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        let result = Pin::new(&mut self.stream).poll_write(cx, buf);
        if result.is_pending() {
            self.blocked.notify_one();
        }
        result
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_shutdown(cx)
    }
}

struct Harness {
    client: WebSocketStream<DuplexStream>,
    events: mpsc::Receiver<Event>,
    shutdown: watch::Sender<bool>,
    task: tokio::task::JoinHandle<Result<()>>,
    metrics: crate::node::Metrics,
    blocked: Arc<Notify>,
    dropped: Arc<AtomicBool>,
    _directory: tempfile::TempDir,
}

impl Harness {
    async fn new() -> (Self, Outbox) {
        let (server, client) = tokio::io::duplex(PIPE_BYTES);
        let blocked = Arc::new(Notify::new());
        let dropped = Arc::new(AtomicBool::new(false));
        let server = WebSocketStream::from_raw_socket(
            TrackedIo {
                stream: server,
                blocked: Arc::clone(&blocked),
                dropped: Arc::clone(&dropped),
            },
            Role::Server,
            Some(WebSocketConfig::default().write_buffer_size(0)),
        )
        .await;
        let client = WebSocketStream::from_raw_socket(client, Role::Client, None).await;
        let (tx, mut events) = mpsc::channel(16);
        let (shutdown, stopping) = watch::channel(false);
        let fixture = crate::test_support::Fixture::new();
        let directory = tempfile::tempdir().unwrap();
        let database = crate::storage::Database::open(
            &directory.path().join("authority.sqlite"),
            fixture.identity().relay,
        )
        .unwrap();
        let generation = Generation::new(fixture.identity(), database);
        let node = crate::node::Runtime::default();
        let metrics = node.metrics.clone();
        let task = tokio::spawn(generation.track(run(
            server,
            tx,
            Report::upgraded(connection(1), metrics.clone()),
            stopping,
            generation.clone(),
            crate::test_support::socket_admission(),
            node,
        )));
        let Event::Connected(_, port) = events.recv().await.unwrap() else {
            panic!("connection admission")
        };
        (
            Self {
                client,
                events,
                shutdown,
                task,
                metrics,
                blocked,
                dropped,
                _directory: directory,
            },
            *port,
        )
    }

    async fn released(&mut self) -> Result<()> {
        let mut disconnected = false;
        loop {
            match self.events.recv().await.unwrap() {
                Event::Disconnected(_) => disconnected = true,
                Event::Closed(_, applied) => {
                    assert!(disconnected);
                    assert!(
                        self.dropped.load(Ordering::Acquire),
                        "transport outlived release receipt"
                    );
                    assert!(
                        !self.task.is_finished(),
                        "supervisor did not wait for the kernel receipt"
                    );
                    applied
                        .send(crate::connection::observation::Protocol::default())
                        .unwrap();
                    break;
                }
                Event::Writable(_) => {}
                _ => panic!("unexpected lifecycle event"),
            }
        }
        (&mut self.task).await.unwrap()
    }
}

#[tokio::test(start_paused = true)]
async fn blocked_write_does_not_block_inbound_and_abort_joins_both_halves() {
    let (mut host, port) = Harness::new().await;
    let slots = Arc::clone(&port.control_slots);
    port.control(vec![7; BLOCKED_FRAME_BYTES]).unwrap();
    host.blocked.notified().await;
    assert_eq!(slots.available_permits(), CONTROL_QUEUE_FRAMES - 1);
    port.control(vec![8; BLOCKED_FRAME_BYTES]).unwrap();
    tokio::time::advance(SOCKET_TIMEOUT * 2).await;
    assert!(
        !host.task.is_finished(),
        "socket backpressure cannot replace kernel liveness policy"
    );
    host.client
        .send(Message::Binary(b"WS2H-inbound".to_vec().into()))
        .await
        .unwrap();
    let event = tokio::time::timeout(SOCKET_TIMEOUT, host.events.recv())
        .await
        .unwrap()
        .unwrap();
    assert!(matches!(&event, Event::Control(_, bytes) if bytes == b"WS2H-inbound"));
    drop(event);
    for magic in [b"WS2J", b"WS2M", b"WS2B", b"WS2S"] {
        host.client
            .send(Message::Binary(magic.to_vec().into()))
            .await
            .unwrap();
        assert!(
            matches!(host.events.recv().await, Some(Event::Control(_, bytes)) if bytes == magic)
        );
    }
    // The actor validates the opaque header; the reader preserves its full bytes.
    let payload = b"WS2O-opaque";
    host.client
        .send(Message::Binary(payload.to_vec().into()))
        .await
        .unwrap();
    assert!(matches!(host.events.recv().await, Some(Event::Frame(_, bytes)) if bytes == payload));
    assert!(!host.dropped.load(Ordering::Acquire));
    drop(port);
    host.released().await.unwrap();
    assert_eq!(slots.available_permits(), CONTROL_QUEUE_FRAMES);
}

#[tokio::test]
async fn unsupported_ingress_and_terminal_reply_drain_before_release() {
    let (mut host, port) = Harness::new().await;
    host.client
        .send(Message::Binary(b"WS2Z".to_vec().into()))
        .await
        .unwrap();
    assert!(matches!(
        host.events.recv().await,
        Some(Event::Unsupported(_))
    ));
    let bytes = windshare_relay_core::error_frame::ErrorFrame::UnsupportedMode
        .encode()
        .to_vec();
    port.control(bytes.clone()).unwrap();
    port.finish();
    assert_eq!(
        host.client.next().await.unwrap().unwrap(),
        Message::Binary(bytes.into())
    );
    assert!(!host.dropped.load(Ordering::Acquire));
    assert!(matches!(
        host.client.next().await.unwrap().unwrap(),
        Message::Close(_)
    ));
    assert!(
        !host.dropped.load(Ordering::Acquire),
        "TCP must survive until the close reply"
    );
    host.client.flush().await.unwrap();
    host.released().await.unwrap();
}

#[tokio::test]
async fn server_shutdown_interrupts_a_blocked_writer() {
    let (mut host, port) = Harness::new().await;
    port.control(vec![1; BLOCKED_FRAME_BYTES]).unwrap();
    host.blocked.notified().await;
    host.shutdown.send_replace(true);
    // The actor normally drops the port on Disconnected; an extra producer must
    // not keep the transport tasks or their mailboxes alive during shutdown.
    host.released().await.unwrap();
    assert!(port.control(vec![1]).is_err());
}

#[tokio::test(start_paused = true)]
async fn terminal_drain_has_one_deadline_and_releases_pending_messages() {
    let (mut host, port) = Harness::new().await;
    let slots = Arc::clone(&port.control_slots);
    port.control(vec![1; BLOCKED_FRAME_BYTES]).unwrap();
    host.blocked.notified().await;
    port.control(vec![2; BLOCKED_FRAME_BYTES]).unwrap();
    let started = tokio::time::Instant::now();
    port.finish();
    host.released().await.unwrap();
    assert_eq!(started.elapsed(), SOCKET_TIMEOUT);
    assert_eq!(host.metrics.lifecycle().drain_expired.get(), 1);
    assert_eq!(host.metrics.lifecycle().ended.get(), 1);
    assert_eq!(slots.available_permits(), CONTROL_QUEUE_FRAMES);
}

#[tokio::test(start_paused = true)]
async fn capacity_refusal_drain_uses_shorter_deadline_than_normal_drain() {
    let (mut host, port) = Harness::new().await;
    let bytes =
        windshare_relay_core::error_frame::ErrorFrame::Admission(crate::config::ADMISSION_RETRY)
            .encode()
            .to_vec();
    port.control(bytes.clone()).unwrap();
    let started = tokio::time::Instant::now();
    port.finish_refusal();
    // Stalled peer never reads or completes the WS close handshake; the
    // supervisor must reclaim the control slot after REFUSAL_DRAIN_TIMEOUT.
    host.released().await.unwrap();
    assert_eq!(started.elapsed(), REFUSAL_DRAIN_TIMEOUT);
    assert_eq!(host.metrics.lifecycle().drain_expired.get(), 1);
    assert!(REFUSAL_DRAIN_TIMEOUT < SOCKET_TIMEOUT);
    assert_eq!(
        host.client.next().await.unwrap().unwrap(),
        Message::Binary(bytes.into())
    );
}

#[tokio::test]
async fn websocket_ping_flushes_without_an_outbound_application_message() {
    let (mut host, port) = Harness::new().await;
    host.client
        .send(Message::Ping(vec![9].into()))
        .await
        .unwrap();
    assert_eq!(
        host.client.next().await.unwrap().unwrap(),
        Message::Pong(vec![9].into())
    );
    drop(port);
    host.released().await.unwrap();
}

#[tokio::test]
async fn newest_probe_precedes_queued_ordinary_output() {
    let (mut host, port) = Harness::new().await;
    port.control(b"ordered".to_vec()).unwrap();
    port.probe(b"probe-1".to_vec()).unwrap();
    port.probe(b"probe-2".to_vec()).unwrap();
    assert_eq!(
        host.client.next().await.unwrap().unwrap(),
        Message::Binary(b"probe-2".to_vec().into())
    );
    assert_eq!(
        host.client.next().await.unwrap().unwrap(),
        Message::Binary(b"ordered".to_vec().into())
    );
    drop(port);
    host.released().await.unwrap();
}

#[tokio::test]
async fn invalid_input_cancels_writer_and_releases_transport() {
    let (mut host, port) = Harness::new().await;
    host.client
        .send(Message::Text("invalid".into()))
        .await
        .unwrap();
    assert!(host.released().await.is_err());
    assert!(port.control(vec![1]).is_err());
}

#[tokio::test(start_paused = true)]
async fn peer_close_code_survives_drain_timeout_without_recording_close_text() {
    use tokio_tungstenite::tungstenite::protocol::{CloseFrame, frame::coding::CloseCode};
    let (mut host, port) = Harness::new().await;
    let events = crate::test_support::capture_events_async(async {
        host.client
            .send(Message::Close(Some(CloseFrame {
                code: CloseCode::Away,
                reason: "must-not-appear".into(),
            })))
            .await
            .unwrap();
        // Holding the port prevents the writer from settling, even though the
        // reader has already completed the peer side of the handshake.
        host.released().await.unwrap();
    })
    .await;
    drop(port);
    let ends: Vec<_> = events
        .iter()
        .filter(|event| event["fields"]["event"] == "connection_ended")
        .collect();
    assert_eq!(ends.len(), 1);
    let fields = &ends[0]["fields"];
    assert_eq!(fields["connection_id"], 1);
    assert_eq!(fields["generation"], 1);
    assert_eq!(fields["peer_close_code"], 1001);
    assert_eq!(fields["trigger_source"], "peer");
    assert_eq!(fields["cleanup"], "DeadlineExpired");
    assert_eq!(fields["release_confirmed"], true);
    assert!(!fields.to_string().contains("must-not-appear"));
    assert_eq!(host.metrics.lifecycle().read_errors.get(), 0);
}

#[tokio::test]
async fn abrupt_eof_is_a_read_failure_not_a_close_frame() {
    use tokio::io::AsyncWriteExt;
    let (mut host, _port) = Harness::new().await;
    host.client.get_mut().shutdown().await.unwrap();
    assert!(host.released().await.is_err());
    assert_eq!(host.metrics.lifecycle().read_errors.get(), 1);
    assert_eq!(host.metrics.lifecycle().write_errors.get(), 0);
    assert_eq!(host.metrics.lifecycle().ended.get(), 1);
}

#[test]
fn drain_evidence_preserves_local_trigger_and_distinguishes_task_errors() {
    use crate::connection::observation::{Decision, Operation, Protocol};
    use tokio_tungstenite::tungstenite::Error;
    let metrics = crate::node::Metrics::default();
    let events = crate::test_support::capture_events(|| {
        let mut report = Report::upgraded(connection(4), metrics.clone());
        report.closing(Trigger::Local, Closure::Drain);
        let _ = tasks::observe(
            Ok(Completion::Read(Ok(ReaderExit::Close(None)))),
            &mut report,
        );
        let error = Error::Io(io::Error::from(io::ErrorKind::BrokenPipe));
        let (_, trigger, result) =
            tasks::observe(Ok(Completion::Write(Err(error.into()))), &mut report);
        assert!(result.is_err());
        assert_eq!(trigger, Trigger::WriteError);
        report.cleanup = Cleanup::Completed;
        report.protocol = Some(Protocol {
            operation: Some(Operation::Join),
            decision: Decision::Refused(windshare_relay_core::error_frame::ErrorFrame::NotFound),
            ..Protocol::default()
        });
    });
    let fields = &events[0]["fields"];
    assert_eq!(fields["operation"], "join");
    assert_eq!(fields["admitted_role"], "control");
    assert_eq!(fields["outcome"], "not_found");
    assert_eq!(fields["trigger_source"], "local");
    assert_eq!(fields["peer_close_seen"], true);
    assert!(fields.get("peer_close_code").is_none());
    assert_eq!(fields["write_error"], "broken_pipe");
    assert_eq!(metrics.lifecycle().write_errors.get(), 1);
    assert_eq!(metrics.lifecycle().read_errors.get(), 0);
}
