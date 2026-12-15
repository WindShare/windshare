use crate::{
    Reply, Request,
    protocol::{self, EncodeError},
    transport::{AcceptOutcome, Channel, Transport},
};
use std::{
    borrow::Borrow as _,
    ops::ControlFlow,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    thread::JoinHandle,
    time::{Duration, Instant},
};

const ACCEPT_POLL: Duration = Duration::from_millis(100);
// Bound retry backoff within ACCEPT_POLL so transient accept errors (such as
// EMFILE) cannot hot-spin CPU or flood logs without delaying recovery or exit.
const ACCEPT_RETRY_BACKOFF: Duration = Duration::from_millis(50);
pub const EXCHANGE_TIMEOUT: Duration = Duration::from_secs(2);

pub struct Server {
    closing: Arc<AtomicBool>,
    worker: Option<JoinHandle<()>>,
}

impl Server {
    /// Starts the background single-instance listener for the active platform scope.
    /// # Errors
    /// Returns listener binding or worker thread creation errors before accepting connections.
    pub fn start_transport<T: Transport>(
        transport: T,
        receive: impl Fn(Request) -> Reply + Send + 'static,
    ) -> anyhow::Result<Self> {
        let listener = transport.bind_owner()?;
        Self::spawn_with_listener(transport, listener, receive)
    }

    pub fn spawn_with_listener<T: Transport>(
        transport: T,
        mut listener: T::Listener,
        receive: impl Fn(Request) -> Reply + Send + 'static,
    ) -> anyhow::Result<Self> {
        let closing = Arc::new(AtomicBool::new(false));
        let stop = closing.clone();
        let worker = std::thread::Builder::new()
            .name("windshare-activation".into())
            .spawn(move || run(&transport, &mut listener, &stop, &receive))?;
        Ok(Self {
            closing,
            worker: Some(worker),
        })
    }
}

fn run<T: Transport>(
    transport: &T,
    listener: &mut T::Listener,
    stop: &AtomicBool,
    receive: &impl Fn(Request) -> Reply,
) {
    let endpoint = transport.endpoint_label();
    let span = tracing::info_span!(
        "activation.listener",
        session = std::process::id(),
        endpoint = %endpoint
    );
    let _entered = span.enter();
    while !stop.load(Ordering::Acquire) {
        if poll_once(transport, listener, stop, receive).is_break() {
            break;
        }
    }
}

fn poll_once<T: Transport>(
    transport: &T,
    listener: &mut T::Listener,
    stop: &AtomicBool,
    receive: &impl Fn(Request) -> Reply,
) -> ControlFlow<()> {
    match transport.accept(listener, Instant::now() + ACCEPT_POLL) {
        AcceptOutcome::Accepted(session) => handle_accepted(transport, session, receive),
        AcceptOutcome::TimedOut => ControlFlow::Continue(()),
        AcceptOutcome::Retryable(error) => {
            tracing::warn!(
                event = "activation.accept_failed",
                backoff_ms = ACCEPT_RETRY_BACKOFF.as_millis(),
                %error
            );
            if !stop.load(Ordering::Acquire) {
                std::thread::sleep(ACCEPT_RETRY_BACKOFF);
            }
            ControlFlow::Continue(())
        }
        AcceptOutcome::Fatal(error) => {
            tracing::error!(
                event = "activation.listener_failed",
                stage = "accept",
                error = %format_args!("{error:#}")
            );
            ControlFlow::Break(())
        }
    }
}

fn handle_accepted<T: Transport>(
    transport: &T,
    session: T::Session<'_>,
    receive: &impl Fn(Request) -> Reply,
) -> ControlFlow<()> {
    let deadline = Instant::now() + EXCHANGE_TIMEOUT;
    if let Err(error) = serve(session.borrow(), deadline, receive) {
        tracing::warn!(event = "activation.connection_failed", %error);
    }
    if let Err(error) = transport.end_session(session) {
        tracing::error!(
            event = "activation.listener_failed",
            stage = "end_session",
            error = %format_args!("{error:#}")
        );
        return ControlFlow::Break(());
    }
    ControlFlow::Continue(())
}

fn serve<C: Channel>(
    connection: &C,
    deadline: Instant,
    receive: &impl Fn(Request) -> Reply,
) -> anyhow::Result<()> {
    let request = connection.receive(deadline)?;
    connection.send(&receive(request), deadline)?;
    // Wait within this exchange's deadline so closing the server side cannot
    // race the client's read of the acceptance reply.
    let _: () = connection.receive(deadline)?;
    Ok(())
}

impl Drop for Server {
    fn drop(&mut self) {
        self.closing.store(true, Ordering::Release);
        if let Some(worker) = self.worker.take() {
            let _ = worker.join();
        }
    }
}

#[derive(Debug)]
pub enum ExchangeFailure {
    Encode(EncodeError),
    NotConnected(anyhow::Error),
    DeliveryUncertain(anyhow::Error),
}

pub fn exchange<T: Transport>(
    transport: &T,
    request: &Request,
    deadline: Instant,
) -> Result<Reply, ExchangeFailure> {
    // Never open a connection or grant foreground access for an unsendable request.
    let message = protocol::encode(request).map_err(ExchangeFailure::Encode)?;
    let allow_foreground = matches!(
        request,
        Request::Activate { foreground, .. } if foreground.needs_present()
    );
    let connection = transport
        .connect_owner(allow_foreground)
        .map_err(ExchangeFailure::NotConnected)?;
    let deadline = deadline.min(Instant::now() + EXCHANGE_TIMEOUT);
    connection
        .send_encoded(message, deadline)
        .map_err(ExchangeFailure::DeliveryUncertain)?;
    let reply = connection
        .receive(deadline)
        .map_err(ExchangeFailure::DeliveryUncertain)?;
    let _ = connection.send(&(), deadline);
    Ok(reply)
}

#[cfg(test)]
#[path = "server_tests.rs"]
mod tests;
