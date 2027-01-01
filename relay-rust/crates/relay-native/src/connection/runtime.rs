use super::{
    Admission, Closure, channel,
    observation::{Cleanup, PeerClose, Report, Trigger},
    transport::AdmittedSocket,
};
use crate::{
    actor::Event,
    config::{REFUSAL_DRAIN_TIMEOUT, SOCKET_TIMEOUT},
    generation::Generation,
};
use anyhow::{Result, anyhow};
use futures_util::{Stream, StreamExt};
use std::{future::Future, sync::Arc};
use tokio::{
    io::{AsyncRead, AsyncWrite},
    sync::{Notify, mpsc, oneshot, watch},
    task::JoinSet,
};
use tokio_tungstenite::{WebSocketStream, tungstenite::Message};
use windshare_relay_core::{ingress::FrameKind, lifecycle::ConnectionRef};

mod tasks;
use tasks::{Completion, ReaderExit};

/// The caller must configure the transport so dropping both halves also releases
/// its send buffers. TCP uses abortive close; a close request alone is not evidence.
pub fn run<I>(
    socket: WebSocketStream<I>,
    events: mpsc::Sender<Event>,
    report: Report,
    shutdown: watch::Receiver<bool>,
    generation: Generation,
    admission: Arc<Admission>,
    node: crate::node::Runtime,
) -> impl Future<Output = Result<()>>
where
    I: AsyncRead + AsyncWrite + Unpin + Send + 'static,
{
    let socket = AdmittedSocket::new(socket, Arc::clone(&admission));
    supervise(
        socket, events, report, shutdown, generation, admission, node,
    )
}

async fn supervise<I>(
    socket: AdmittedSocket<WebSocketStream<I>>,
    events: mpsc::Sender<Event>,
    mut report: Report,
    mut shutdown: watch::Receiver<bool>,
    generation: Generation,
    admission: Arc<Admission>,
    node: crate::node::Runtime,
) -> Result<()>
where
    I: AsyncRead + AsyncWrite + Unpin + Send + 'static,
{
    let connection = report.connection;
    let (outbox, writer, mut closure) = channel(connection, Arc::clone(&admission), node.clone());
    let writer = writer.with_usage(admission.usage.clone(), node.clone());
    tokio::select! {
        result = events.send(Event::Connected(connection, Box::new(outbox))) => {
            // SendError owns the rejected event. Do not let an Outbox escape
            // tracked cleanup inside a task's returned error value.
            result.map_err(|_| {
                report.before_tasks(Trigger::ActorUnavailable);
                anyhow!("share actor unavailable")
            })?;
        }
        () = stopped(&mut shutdown) => {
            report.before_tasks(Trigger::Shutdown);
            return Ok(());
        }
        () = generation.cancelled() => {
            report.before_tasks(Trigger::GenerationRetired);
            return Ok(());
        }
    }
    report.running();
    let (sink, source) = socket.split();
    let flush = Arc::new(Notify::new());
    let mut tasks = JoinSet::new();
    let read_events = events.clone();
    let read_flush = Arc::clone(&flush);
    let read_closure = closure.clone();
    let reader = tasks.spawn(generation.track(async move {
        Completion::Read(read(source, read_events, connection, read_flush, read_closure).await)
    }));
    let write_events = events.clone();
    let writer = tasks.spawn(generation.track(async move {
        Completion::Write(
            writer
                .run(sink, flush, write_events, connection, node.metrics.clone())
                .await,
        )
    }));
    tracing::debug!(event = "connection_tasks_started", ?connection);
    let (mode, trigger, result) = tokio::select! {
        biased;
        () = stopped(&mut shutdown) => (Closure::Abort, Trigger::Shutdown, Ok(())),
        () = generation.cancelled() => (Closure::Abort, Trigger::GenerationRetired, Ok(())),
        changed = closure.changed() => {
            let mode = if changed.is_ok() { *closure.borrow_and_update() } else { Closure::Abort };
            let trigger = if mode == Closure::Abort { Trigger::OutboxDropped } else { Trigger::Local };
            (mode, trigger, Ok(()))
        }
        completed = tasks.join_next() => tasks::observe(completed.expect("two owned connection tasks"), &mut report),
    };
    report.closing(trigger, mode);
    tracing::debug!(event = "connection_closing", ?connection, ?mode);
    if !matches!(mode, Closure::Drain | Closure::Refuse) {
        reader.abort();
        writer.abort();
    }
    let _ = events.send(Event::Disconnected(connection)).await;
    let drain_budget = if mode == Closure::Refuse {
        REFUSAL_DRAIN_TIMEOUT
    } else {
        SOCKET_TIMEOUT
    };
    let cleanup = drain(
        &mut tasks,
        &mut shutdown,
        &generation,
        &mut report,
        drain_budget,
    )
    .await;
    // Joining, rather than dropping JoinHandles, proves the split transport,
    // in-flight frame and writer mailboxes have actually been destroyed.
    tracing::debug!(event = "connection_transport_released", ?connection);
    let (receipt, applied) = oneshot::channel();
    if events
        .send(Event::Closed(connection, receipt))
        .await
        .is_ok()
    {
        // Server shutdown retains actors until they have consumed socket release,
        // not merely until the receipt has entered a mailbox.
        report.protocol = applied.await.ok();
    }
    drop(admission);
    result.and(cleanup)
}

async fn drain(
    tasks: &mut JoinSet<Completion>,
    shutdown: &mut watch::Receiver<bool>,
    generation: &Generation,
    report: &mut Report,
    budget: std::time::Duration,
) -> Result<()> {
    // One total deadline prevents terminal draining from being prolonged by
    // trickling progress; a server shutdown interrupts it immediately.
    report.cleanup = tokio::select! {
        result = tokio::time::timeout(budget, join(tasks, report)) => {
            if let Ok(result) = result {
                report.cleanup = Cleanup::Completed;
                return result;
            }
            tracing::debug!(event = "connection_drain_expired", connection = ?report.connection);
            Cleanup::DeadlineExpired
        }
        () = stopped(shutdown) => Cleanup::Shutdown,
        () = generation.cancelled() => Cleanup::GenerationRetired,
    };
    tasks.abort_all();
    join(tasks, report).await
}

async fn join(tasks: &mut JoinSet<Completion>, report: &mut Report) -> Result<()> {
    let mut result = Ok(());
    while let Some(completed) = tasks.join_next().await {
        if completed
            .as_ref()
            .is_err_and(tokio::task::JoinError::is_cancelled)
        {
            continue;
        }
        if let Err(error) = tasks::observe(completed, report).2 {
            result = Err(error);
        }
    }
    result
}

pub async fn stopped(shutdown: &mut watch::Receiver<bool>) {
    while !*shutdown.borrow_and_update() {
        if shutdown.changed().await.is_err() {
            return;
        }
    }
}

async fn read<S>(
    mut source: S,
    events: mpsc::Sender<Event>,
    connection: ConnectionRef,
    flush: Arc<Notify>,
    closure: watch::Receiver<Closure>,
) -> Result<ReaderExit>
where
    S: Stream<Item = std::result::Result<Message, tokio_tungstenite::tungstenite::Error>> + Unpin,
{
    let mut accepting = true;
    while let Some(message) = source.next().await {
        match message? {
            Message::Binary(bytes) if accepting && *closure.borrow() == Closure::Open => {
                let kind = FrameKind::classify(&bytes);
                if kind == FrameKind::Opaque {
                    events
                        .send(Event::Frame(connection, bytes.to_vec()))
                        .await
                        .map_err(|_| anyhow!("share actor unavailable"))?;
                } else if kind != FrameKind::Unsupported {
                    events
                        .send(Event::Control(connection, bytes.to_vec()))
                        .await
                        .map_err(|_| anyhow!("share actor unavailable"))?;
                } else {
                    events
                        .send(Event::Unsupported(connection))
                        .await
                        .map_err(|_| anyhow!("share actor unavailable"))?;
                    // Continue driving the close handshake without accepting more
                    // commands after this connection's capability refusal.
                    accepting = false;
                }
            }
            Message::Ping(_) => flush.notify_one(),
            Message::Pong(_) | Message::Binary(_) => {}
            Message::Close(frame) => {
                flush.notify_one();
                return Ok(ReaderExit::Close(frame.map(|value| value.code)));
            }
            _ => return Ok(ReaderExit::InvalidFrame),
        }
    }
    Ok(ReaderExit::EndOfStream)
}

#[cfg(test)]
#[path = "runtime_tests.rs"]
mod tests;
