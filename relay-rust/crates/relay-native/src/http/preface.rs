//! The TCP listener cannot know the service until it sees the request
//! target. Bound all HTTP exchanges, then charge the right pool *before*
//! waiting for the rest of the headers.
use super::Ingress;
use crate::config::{MAX_HTTP_REQUESTS, WEBSOCKET_PATH};
use std::{
    io,
    pin::Pin,
    sync::Arc,
    task::{Context, Poll, ready},
};
use tokio::{
    io::{AsyncRead, AsyncWrite, ReadBuf},
    sync::{OwnedSemaphorePermit, Semaphore, TryAcquireError},
};

const PAIRING_REQUESTS: usize = 16;
pub(super) const HTTP_SOCKETS: usize = MAX_HTTP_REQUESTS + PAIRING_REQUESTS;
const PREFIX: &str = "/v2/pairing/";

pub(super) struct Gates {
    total: Arc<Semaphore>,
    pairing: Arc<Semaphore>,
    pub(super) prefix: String,
}

impl Gates {
    pub(super) fn new(path: &str) -> Self {
        let mount = path
            .strip_suffix(WEBSOCKET_PATH)
            .expect("validated relay mount");
        Self {
            total: Arc::new(Semaphore::new(HTTP_SOCKETS)),
            pairing: Arc::new(Semaphore::new(PAIRING_REQUESTS)),
            prefix: format!("{mount}{PREFIX}"),
        }
    }
}

impl Ingress {
    pub(crate) fn try_preface(&self) -> Result<OwnedSemaphorePermit, TryAcquireError> {
        Arc::clone(&self.gates.total).try_acquire_owned()
    }
}

pub(super) struct Gated<'a, S> {
    stream: S,
    ingress: &'a Ingress,
    _total: OwnedSemaphorePermit,
    progress: Progress,
}

enum Progress {
    Method,
    Path(usize),
    Classified { _permit: OwnedSemaphorePermit },
}

impl<'a, S> Gated<'a, S> {
    pub(super) fn release(self) -> S {
        self.stream
    }

    pub(super) fn new(stream: S, ingress: &'a Ingress, permit: OwnedSemaphorePermit) -> Self {
        Self {
            stream,
            ingress,
            _total: permit,
            progress: Progress::Method,
        }
    }

    // A scheduling hint only. Hyper still owns parsing and upgrade validation.
    // Compare in-place over arbitrarily fragmented reads, with no extra read,
    // allocation, or copy on the normal link path.
    fn observe(&mut self, mut bytes: &[u8]) -> io::Result<()> {
        if matches!(self.progress, Progress::Method) {
            let Some(end) = bytes.iter().position(|&b| b == b' ') else {
                return Ok(());
            };
            bytes = &bytes[end + 1..];
            self.progress = Progress::Path(0);
        }
        if let Progress::Path(offset) = &mut self.progress {
            let expected = &self.ingress.gates.prefix.as_bytes()[*offset..];
            let n = expected.len().min(bytes.len());
            let pairing = expected[..n] == bytes[..n];
            if pairing && n < expected.len() {
                *offset += n;
                return Ok(());
            }
            let permit = if pairing {
                Arc::clone(&self.ingress.gates.pairing).try_acquire_owned()
            } else {
                self.ingress.capacity.try_http()
            }
            .map_err(io::Error::other)?;
            self.progress = Progress::Classified { _permit: permit };
        }
        Ok(())
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for Gated<'_, S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let start = buf.filled().len();
        ready!(Pin::new(&mut self.stream).poll_read(cx, buf))?;
        if let Err(error) = self.observe(&buf.filled()[start..]) {
            buf.set_filled(start);
            return Poll::Ready(Err(error));
        }
        Poll::Ready(Ok(()))
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for Gated<'_, S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bytes: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.stream).poll_write(cx, bytes)
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_shutdown(cx)
    }
}
