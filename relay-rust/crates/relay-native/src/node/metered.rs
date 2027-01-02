use super::{
    Runtime,
    budget::{Egress, WriteAttempt},
};
use std::{
    future::Future,
    io,
    pin::Pin,
    task::{Context, Poll, ready},
};
use tokio::{
    io::{AsyncRead, AsyncWrite, ReadBuf},
    task::JoinHandle,
};

pub struct Metered<S, O> {
    stream: S,
    origin: O,
    node: Runtime,
    epoch: u64,
    refill: Option<JoinHandle<anyhow::Result<()>>>,
}

impl<S, O> Metered<S, O> {
    pub(crate) const fn new(stream: S, node: Runtime, epoch: u64, origin: O) -> Self {
        Self {
            stream,
            origin,
            node,
            epoch,
            refill: None,
        }
    }
}

impl<S: AsyncRead + Unpin, O: Unpin> AsyncRead for Metered<S, O> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        context: &mut Context<'_>,
        buffer: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_read(context, buffer)
    }
}

impl<S: AsyncWrite + Unpin, O: Egress> AsyncWrite for Metered<S, O> {
    fn poll_write(
        self: Pin<&mut Self>,
        context: &mut Context<'_>,
        buffer: &[u8],
    ) -> Poll<io::Result<usize>> {
        let this = self.get_mut();
        loop {
            if let Some(refill) = this.refill.as_mut() {
                let result = ready!(Pin::new(refill).poll(context));
                this.refill = None;
                result
                    .map_err(io::Error::other)?
                    .map_err(io::Error::other)?;
            }
            let timestamp = super::now();
            let attempt = this.node.write_egress(
                this.epoch,
                &this.origin,
                buffer.len(),
                timestamp,
                |length| Pin::new(&mut this.stream).poll_write(context, &buffer[..length]),
            )?;
            match attempt {
                WriteAttempt::Socket(result) => {
                    if let Poll::Ready(Ok(written)) = result {
                        this.node.metrics.wire(written);
                        let Some(origin) = this.origin.relay() else {
                            return result;
                        };
                        this.node.governor.record_egress(
                            || {
                                this.node.access.egress_owner(
                                    origin.share,
                                    origin.bearer.as_ref(),
                                    origin
                                        .usage
                                        .attribution()
                                        .or_else(|| origin.share_attribution.get().copied()),
                                ) == Some(true)
                            },
                            written as u64,
                        );
                        if this.node.usage.is_configured() {
                            origin.usage.record(
                                &this.node.usage,
                                written,
                                timestamp.unsigned_abs(),
                            );
                        }
                    }
                    return result;
                }
                WriteAttempt::Refill => {
                    let node = this.node.clone();
                    let origin = this.origin.clone();
                    let requested = buffer.len() as u64;
                    this.refill = Some(tokio::task::spawn_blocking(move || {
                        node.refill_budgets(&origin, requested, super::now())
                    }));
                }
            }
        }
    }

    fn poll_flush(mut self: Pin<&mut Self>, context: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_flush(context)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, context: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_shutdown(context)
    }
}
