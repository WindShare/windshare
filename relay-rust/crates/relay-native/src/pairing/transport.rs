use super::{Endpoint, Session};
use crate::{config::SOCKET_TIMEOUT, node::access};
use anyhow::{Result, anyhow, bail, ensure};
use futures_util::{SinkExt, StreamExt};
use std::time::Duration;
use tokio::{
    io::{AsyncRead, AsyncWrite},
    time::{Instant, timeout},
};
use tokio_tungstenite::{
    WebSocketStream,
    tungstenite::{
        Message,
        protocol::{Role, WebSocketConfig},
    },
};
use windshare_relay_pairing::{MAX_JOIN_COMMAND, MAX_SENDER_COMMAND};

const READ_BUFFER: usize = 1024;
const COMMANDS_PER_SEC: u32 = 128;
const BYTES_PER_SEC: u32 = 256 << 10;
const BURST: Duration = Duration::from_secs(1);

// Charge even stale commands and WebSocket controls, which consume no
// routing budget. The reader never stages another command behind this one.
struct Input(Instant);

impl Input {
    fn admit(&mut self, bytes: usize) -> bool {
        let now = Instant::now();
        let cost = (BURST / COMMANDS_PER_SEC).max(
            (BURST / BYTES_PER_SEC) * u32::try_from(bytes).expect("bounded WebSocket message"),
        );
        self.0 = self.0.max(now) + cost;
        self.0 <= now + BURST
    }
}

impl Session {
    pub(crate) async fn run(
        mut self,
        stream: impl AsyncRead + AsyncWrite + Unpin,
        buffered: Vec<u8>,
        access: &access::Service,
    ) -> Result<()> {
        let limit = match self.endpoint {
            Endpoint::Join => MAX_JOIN_COMMAND,
            Endpoint::Sender(_) => MAX_SENDER_COMMAND,
        };
        let config = WebSocketConfig::default()
            .read_buffer_size(READ_BUFFER)
            .max_message_size(Some(limit))
            .max_frame_size(Some(limit))
            .write_buffer_size(0)
            .max_write_buffer_size(2 * MAX_SENDER_COMMAND);
        let mut ws =
            WebSocketStream::from_partially_read(stream, buffered, Role::Server, Some(config))
                .await;
        let mut changes = access.changes();
        self.check_access(access)?;
        let mut input = Input(Instant::now());
        loop {
            tokio::select! {
                biased;
                update = changes.changed(), if matches!(self.endpoint, Endpoint::Sender(_)) => {
                    update?;
                    self.check_access(access)?;
                }
                frame = self.inbox.recv() => {
                    let Some(frame) = frame else {
                        let _ = timeout(SOCKET_TIMEOUT, ws.close(None)).await;
                        return Ok(());
                    };
                    let data = Message::binary(frame.bytes().to_vec());
                    timeout(SOCKET_TIMEOUT, ws.send(data)).await?
                        .map_err(|_| anyhow!("pairing write failed"))?;
                    self.written(frame);
                }
                message = ws.next() => {
                    let Some(message) = message else { return Ok(()) };
                    // Do not propagate parser diagnostics containing peer-controlled data.
                    let message = message.map_err(|_| anyhow!("pairing read failed"))?;
                    ensure!(input.admit(message.len()), "pairing input rate exceeded");
                    match message {
                        Message::Binary(data) => self.command(&data, access)?,
                        Message::Ping(_) => timeout(SOCKET_TIMEOUT, ws.flush()).await?
                            .map_err(|_| anyhow!("pairing pong failed"))?,
                        Message::Pong(_) => {}
                        Message::Close(_) => {
                            let _ = timeout(SOCKET_TIMEOUT, ws.flush()).await;
                            return Ok(());
                        }
                        _ => bail!("expected pairing binary message"),
                    }
                }
            }
        }
    }
}
