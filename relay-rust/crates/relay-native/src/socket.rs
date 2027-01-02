use crate::{
    config::MAX_MESSAGE_BYTES,
    connection,
    http::{Ingress, Session},
    registry::Registry,
};
use anyhow::Result;
use socket2::SockRef;
use std::{sync::Arc, time::Duration};
use tokio::{
    net::TcpStream,
    sync::{OwnedSemaphorePermit, watch},
};
use tokio_tungstenite::{
    WebSocketStream,
    tungstenite::protocol::{Role, WebSocketConfig},
};
use windshare_relay_core::lifecycle::ConnectionRef;

// Tungstenite eagerly allocates and zero-fills this scratch size per read on
// idle sockets. Keeping it at 16 KiB saves tens of MiB across hundreds of
// waiting senders while larger frames grow the input buffer on demand.
const SOCKET_READ_BYTES: usize = 16 * 1024;

pub async fn serve(
    stream: TcpStream,
    ingress: Arc<Ingress>,
    registry: Arc<Registry>,
    connection: ConnectionRef,
    mut shutdown: watch::Receiver<bool>,
    http_permit: OwnedSemaphorePermit,
) -> Result<()> {
    stream.set_nodelay(true)?;
    let peer = stream.peer_addr()?;
    let Some(upgrade) = (tokio::select! {
        result = ingress.accept(stream, peer, connection, http_permit) => result?,
        () = connection::stopped(&mut shutdown) => return Ok(()),
    }) else {
        return Ok(());
    };
    let node = ingress.node.clone();
    let epoch = node.epoch();
    anyhow::ensure!(node.available(), "relay temporarily unavailable");
    let (share, admission) = match upgrade.session {
        Session::Pairing(session) => {
            let stream = crate::node::Metered::new(
                upgrade.stream,
                node.clone(),
                epoch,
                crate::node::PairingOrigin,
            );
            return tokio::select! {
                result = session.run(stream, upgrade.buffered, &node.access) => result,
                () = node.revoked(epoch) => Ok(()),
                () = connection::stopped(&mut shutdown) => Ok(()),
            };
        }
        Session::Relay { share, admission } => (share, admission),
    };
    let report =
        connection::observation::Report::upgraded(connection, ingress.node.metrics.clone());
    // Default TCP close may retain and transmit queued bytes after the application
    // drops its handles. Abortive close makes joined transport teardown a release fact.
    SockRef::from(&upgrade.stream).set_linger(Some(Duration::ZERO))?;
    let config = WebSocketConfig::default()
        .read_buffer_size(SOCKET_READ_BYTES)
        .max_message_size(Some(MAX_MESSAGE_BYTES))
        .max_frame_size(Some(MAX_MESSAGE_BYTES))
        .write_buffer_size(0)
        .max_write_buffer_size(MAX_MESSAGE_BYTES * 2);
    let socket = WebSocketStream::from_partially_read(
        crate::node::Metered::new(
            upgrade.stream,
            node.clone(),
            epoch,
            crate::node::WriteOrigin {
                share,
                bearer: admission.bearer().cloned(),
                usage: admission.usage.clone(),
                share_attribution: admission.share_attribution(),
            },
        ),
        upgrade.buffered,
        Role::Server,
        Some(config),
    )
    .await;
    let handle = registry.attach(share, admission.tier())?;
    tracing::debug!(event = "socket_connected", ?share, ?connection);
    let (stop, stopping) = watch::channel(false);
    let running = handle.generation.admit(
        &handle.tx,
        connection::run(
            socket,
            handle.tx.clone(),
            report,
            stopping,
            handle.generation.clone(),
            admission,
            node.clone(),
        ),
    )?;
    tokio::pin!(running);
    tokio::select! {
        result = &mut running => return result,
        () = node.revoked(epoch) => {},
        () = connection::stopped(&mut shutdown) => {},
    }
    stop.send_replace(true);
    let result = running.await;
    drop(handle);
    result
}
