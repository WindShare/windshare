use crate::{
    config::limits,
    connection::Outbox,
    environment::Environment,
    generation::{Generation, Recovery},
    node::{NodeTrace, Runtime, access::Residency},
    storage::Persistence,
};
use anyhow::{Result, anyhow};
use std::{
    collections::BTreeMap,
    future::pending,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};
use tokio::{
    sync::{mpsc, oneshot, watch},
    task::JoinHandle,
    time::Instant,
};
use windshare_relay_core::{
    authority::StoredAuthority,
    lifecycle::ConnectionRef,
    share::{Identity, Input, RelayStep, ShareRelay, WorkId, WorkResult},
};

mod access;
mod capacity;
mod ingress;
mod outputs;
mod windows;
use windows::Windows;

pub enum Event {
    Connected(ConnectionRef, Box<Outbox>),
    Control(ConnectionRef, Vec<u8>),
    Frame(ConnectionRef, Vec<u8>),
    Unsupported(ConnectionRef),
    CapacityRefused(ConnectionRef),
    Writable(ConnectionRef),
    Disconnected(ConnectionRef),
    Closed(ConnectionRef, oneshot::Sender<()>),
}

type Committed = (WorkId, Result<Option<StoredAuthority>>);
type Commit = JoinHandle<Committed>;

pub struct Actor<S, E> {
    relay: ShareRelay<NodeTrace>,
    identity: Identity,
    store: S,
    authority: Option<StoredAuthority>,
    environment: E,
    ports: BTreeMap<ConnectionRef, Outbox>,
    windows: Windows,
    inbox: mpsc::Receiver<Event>,
    commit: Option<Commit>,
    retry: Option<(Instant, WorkId)>,
    idle: Arc<AtomicBool>,
    generation: Generation,
    node: Runtime,
    access_changes: watch::Receiver<u64>,
    residency: Option<Residency>,
    scheduling: Arc<tokio::sync::Notify>,
}

impl<S: Persistence, E: Environment> Actor<S, E> {
    pub async fn start(
        store: S,
        environment: E,
        inbox: mpsc::Receiver<Event>,
        idle: Arc<AtomicBool>,
        generation: Generation,
        recovery: Recovery,
        node: Runtime,
    ) -> Result<()> {
        let identity = generation.identity();
        let reader = store.clone();
        let authority = generation
            .spawn_blocking(move || reader.load(identity.share))
            .await??;
        let restored =
            recovery.restore(identity, authority.as_ref().map(StoredAuthority::record))?;
        let (relay, initial) = ShareRelay::restore(
            identity,
            limits(),
            restored,
            NodeTrace::new(node.metrics.clone()),
            environment.now(),
        )
        .map_err(|error| anyhow!("restore refused: {error:?}"))?;
        let access_changes = node.access.changes();
        let mut actor = Self {
            relay,
            identity,
            store,
            authority,
            environment,
            ports: BTreeMap::new(),
            windows: Windows::default(),
            inbox,
            commit: None,
            retry: None,
            idle,
            generation,
            node,
            access_changes,
            residency: None,
            scheduling: Arc::new(tokio::sync::Notify::new()),
        };
        actor.restore_residency()?;
        actor.outputs(initial)?;
        actor.run().await
    }

    async fn run(&mut self) -> Result<()> {
        let mut capacity_tick = tokio::time::interval(Duration::from_secs(1));
        capacity_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        let _ = self.access_changes.borrow_and_update();
        self.enforce_access()?;
        loop {
            self.enforce_access_if_changed()?;
            self.sync_residency();
            self.idle.store(
                self.ports.is_empty()
                    && self.commit.is_none()
                    && self.retry.is_none()
                    && self.relay.deadline().is_none()
                    && self.inbox.is_empty(),
                Ordering::Release,
            );
            let wake = self.wake();
            let scheduling = Arc::clone(&self.scheduling);
            let step = tokio::select! {
                _ = capacity_tick.tick(), if !self.ports.is_empty() => {
                    self.report_capacity();
                    continue;
                }
                () = scheduling.notified() => {
                    let connections: Vec<_> = self.ports.keys().copied().collect();
                    for connection in connections { self.pump(connection)?; }
                    continue;
                }
                changed = self.access_changes.changed() => {
                    if changed.is_err() { return Err(anyhow!("node access service ended")); }
                    self.enforce_access()?;
                    continue;
                }
                event = self.inbox.recv() => {
                    let Some(event) = event else {
                        return self.drain_commits().await;
                    };
                    self.event(event)?;
                    continue;
                }
                result = complete(&mut self.commit) => {
                    self.commit = None;
                    self.finish_commit(result?)
                }
                () = wait(wake) => {
                    let input = if self.retry.is_some_and(|(at, _)| at <= Instant::now()) {
                        Input::Retry(self.retry.take().expect("due retry").1)
                    } else { Input::Tick };
                    self.relay.handle(input, self.environment.now())
                }
            };
            self.outputs(step)?;
        }
    }

    async fn drain_commits(&mut self) -> Result<()> {
        if self.commit.is_some() {
            tracing::debug!(
                event = "actor_draining_commits",
                share = ?self.identity.share,
                incarnation = ?self.identity.incarnation
            );
        }
        // Graceful mailbox closure must not abandon an already-issued SQLite
        // transaction; finish any queued persistence before returning Ok(()).
        while let Some(commit) = self.commit.take() {
            let step = self.finish_commit(commit.await?);
            self.outputs(step)?;
            self.sync_residency();
        }
        Ok(())
    }

    fn finish_commit(&mut self, committed: Committed) -> RelayStep {
        let (id, result) = committed;
        let outcome = match result {
            Ok(authority) => {
                // A JOIN can use descriptor bytes only from a confirmed
                // transaction, including after a lost receipt is retried.
                self.authority = authority;
                self.sync_residency();
                WorkResult::Complete
            }
            Err(error) => {
                tracing::error!(event = "storage_uncertain", share = ?self.identity.share,
                    incarnation = ?id.incarnation(), work = id.sequence(), %error);
                WorkResult::Uncertain
            }
        };
        self.relay.handle(
            Input::Completed {
                id,
                result: outcome,
            },
            self.environment.now(),
        )
    }

    fn wake(&self) -> Option<Instant> {
        let kernel = self.relay.deadline().map(|deadline| {
            Instant::now()
                + Duration::from_millis(deadline.0.saturating_sub(self.environment.now().0))
        });
        match (kernel, self.retry.map(|(at, _)| at)) {
            (Some(a), Some(b)) => Some(a.min(b)),
            (value, None) | (None, value) => value,
        }
    }
}

async fn complete(commit: &mut Option<Commit>) -> Result<Committed> {
    match commit {
        Some(task) => Ok(task.await?),
        None => pending().await,
    }
}

async fn wait(at: Option<Instant>) {
    match at {
        Some(at) => tokio::time::sleep_until(at).await,
        None => pending().await,
    }
}

#[cfg(test)]
#[path = "actor_tests.rs"]
mod tests;
