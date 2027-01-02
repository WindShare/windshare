//! One in-memory shard per listener. The lock orders kernel transitions and
//! delivery into bounded mailboxes, never network reads or writes.
mod command;
mod transport;

#[cfg(test)]
#[path = "host_tests.rs"]
mod tests;

use crate::node::access;
use std::{
    collections::BTreeMap,
    net::IpAddr,
    sync::{Arc, Mutex, OnceLock},
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::{
    sync::{Notify, OwnedSemaphorePermit, Semaphore, mpsc},
    time::Instant,
};
use windshare_relay_access::Digest;
use windshare_relay_pairing::{
    Anonymous, Denial, Error, Frame, Grant, Policy, Quotas, SOCKET_FRAMES, Service, Socket,
    SourceBucket,
};

const REAP_INTERVAL: Duration = Duration::from_secs(1);

pub struct Host {
    shard: OnceLock<Arc<Mutex<Shard>>>,
    started: Notify,
    senders: Arc<Semaphore>,
    joins: Arc<Semaphore>,
}

#[derive(Clone, Copy)]
pub enum Endpoint {
    Sender(Option<Digest>),
    Join,
}

pub struct Session {
    shard: Arc<Mutex<Shard>>,
    id: Socket,
    endpoint: Endpoint,
    inbox: mpsc::Receiver<Frame>,
    _socket: OwnedSemaphorePermit,
}

struct Shard {
    service: Service,
    writers: BTreeMap<Socket, mpsc::Sender<Frame>>,
    clock: Clock,
}

struct Clock {
    last: Duration,
    observed: Instant,
}

impl Clock {
    fn now(&mut self) -> Duration {
        // Instant can stop during sleep. Wall time can jump backwards.
        // Never give an expired lease a second lifetime in either case.
        let observed = Instant::now();
        let wall = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default();
        self.last = wall.max(
            self.last
                .saturating_add(observed.duration_since(self.observed)),
        );
        self.observed = observed;
        self.last
    }
}

impl Shard {
    fn new() -> Self {
        Self {
            // The live node policy gates anonymous access before admission
            // and on refresh. Self-hosted anonymous access covers both modes.
            service: Service::new(
                Policy::SelfHosted {
                    anonymous: Anonymous::Both,
                },
                Quotas::default(),
            ),
            writers: BTreeMap::new(),
            clock: Clock {
                last: Duration::ZERO,
                observed: Instant::now(),
            },
        }
    }

    fn dispatch(&mut self, frame: Frame) {
        let target = frame.socket();
        let event = frame.event();
        // The kernel counts even the in-flight write against SOCKET_FRAMES.
        // A dropped receiver will refund the whole queue via Session::drop.
        if let Some(writer) = self.writers.get(&target) {
            if writer.try_send(frame).is_ok() {
                tracing::debug!(event = "pairing_queued", ?target, decision = ?event);
            } else {
                tracing::warn!(event = "pairing_writer_unavailable", ?target);
                self.writers.remove(&target);
            }
        }
    }

    fn close_pending(&mut self) {
        // Dropping the only producer puts EOF *after* frames already queued.
        for socket in self.service.drain_closed() {
            self.writers.remove(&socket);
            tracing::debug!(event = "pairing_closing", ?socket);
        }
    }
}

impl Host {
    pub(crate) fn new(per_role: usize) -> Self {
        tracing::info!(event = "pairing_capacity", per_role);
        Self {
            shard: OnceLock::new(),
            started: Notify::new(),
            senders: Arc::new(Semaphore::new(per_role)),
            joins: Arc::new(Semaphore::new(per_role)),
        }
    }

    pub(crate) fn open(
        &self,
        id: Socket,
        endpoint: Endpoint,
        ip: IpAddr,
        access: &access::Service,
    ) -> Result<Session, Error> {
        let source = SourceBucket::from_ip(ip);
        let pool = match endpoint {
            Endpoint::Sender(_) => &self.senders,
            Endpoint::Join => &self.joins,
        };
        let permit = Arc::clone(pool)
            .try_acquire_owned()
            .map_err(|_| Error::Connection(Denial::Capacity))?;
        let shard = self
            .shard
            .get_or_init(|| Arc::new(Mutex::new(Shard::new())));
        let mut state = shard.lock().expect("pairing shard");
        let now = state.clock.now();
        let idle = state.service.is_idle();
        let role = match endpoint {
            Endpoint::Sender(key) => {
                let grant = grant(access, key, now, id)?;
                state.service.open_sender(now, id, source, grant)?;
                "sender"
            }
            Endpoint::Join => {
                state.service.open_receiver(now, id, source)?;
                "join"
            }
        };
        let (writer, inbox) = mpsc::channel(SOCKET_FRAMES);
        state.writers.insert(id, writer);
        drop(state);
        if idle {
            self.started.notify_one();
        }
        tracing::debug!(event = "pairing_open", ?id, role, %source);
        Ok(Session {
            shard: Arc::clone(shard),
            id,
            endpoint,
            inbox,
            _socket: permit,
        })
    }

    pub(crate) async fn maintain(&self) {
        loop {
            self.started.notified().await;
            let shard = self.shard.get().expect("opened pairing shard");
            loop {
                tokio::time::sleep(REAP_INTERVAL).await;
                // This future shares the listener supervisor. Commands also
                // enforce deadlines, so cleanup can yield under contention.
                if let Ok(mut state) = shard.try_lock() {
                    let now = state.clock.now();
                    state.service.reap(now);
                    state.close_pending();
                    if state.service.is_idle() {
                        break;
                    }
                }
            }
        }
    }
}

fn grant(
    access: &access::Service,
    key: Option<Digest>,
    now: Duration,
    id: Socket,
) -> Result<Grant, Error> {
    access.pairing_grant(key, now).map_err(|reason| {
        tracing::debug!(event = "pairing_access_denied", ?id, ?reason);
        Error::Forbidden
    })
}

impl Session {
    fn written(&self, frame: Frame) {
        let mut state = self.shard.lock().expect("pairing shard");
        state.service.written(frame);
        state.close_pending();
    }
}

impl Drop for Session {
    fn drop(&mut self) {
        // Includes cancelled handshakes, failed 101 writes and server shutdown.
        let mut state = self.shard.lock().expect("pairing shard");
        state.writers.remove(&self.id);
        let now = state.clock.now();
        match state.service.disconnect(now, self.id) {
            Ok(Some(frame)) => state.dispatch(frame),
            Ok(None) => {}
            Err(reason) => {
                tracing::debug!(event = "pairing_departure_dropped", id = ?self.id, ?reason);
            }
        }
        state.close_pending();
        drop(state);
        tracing::debug!(event = "pairing_disconnect", id = ?self.id);
    }
}
