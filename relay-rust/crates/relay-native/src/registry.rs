use crate::{
    actor::{ActorStartup, Attachments, Event},
    config::{CONNECTION_ATTEMPTS, Endpoint, MAILBOX_CAPACITY, MAX_HTTP_REQUESTS},
    connection::{Capacity, CapacityTier, ConnectionLimits},
    environment::{Environment, NativeEnvironment, incarnation},
    generation::{Generation, Recovery, Releases},
    http::{Ingress, OriginPolicy, SourcePolicy},
    socket,
    storage::Database,
};
use anyhow::{Result, anyhow};
use std::{
    collections::BTreeMap,
    future::Future,
    num::NonZeroU64,
    path::Path,
    sync::{Arc, Mutex},
};
use tokio::{
    net::TcpListener,
    sync::{Semaphore, mpsc, watch},
    task::{AbortHandle, JoinSet},
};
use windshare_relay_core::{identifiers::ShareId, lifecycle::ConnectionRef, share::Identity};

pub struct Handle {
    pub tx: mpsc::Sender<Event>,
    pub generation: Generation,
    attachments: Arc<Attachments>,
    task: AbortHandle,
}

pub struct Attachment(Arc<Handle>);

impl std::ops::Deref for Attachment {
    type Target = Handle;

    fn deref(&self) -> &Handle {
        &self.0
    }
}

impl Drop for Attachment {
    fn drop(&mut self) {
        self.attachments.release(&self.tx);
    }
}

impl Drop for Handle {
    fn drop(&mut self) {
        self.retire();
    }
}

impl Handle {
    fn retire(&self) {
        self.generation.retire();
        self.task.abort();
    }
}

pub struct Registry {
    node: crate::node::Runtime,
    actors: Mutex<BTreeMap<ShareId, Arc<Handle>>>,
    releases: Releases,
    store: Database,
    endpoint: Endpoint,
    environment: NativeEnvironment,
}

impl Registry {
    fn restore(&mut self) -> Result<()> {
        let authorities = self.store.recoverable_authorities()?;
        let limit = self.node.access.share_limit(CapacityTier::Owner);
        let mut actors = BTreeMap::new();
        // The host lease fences every predecessor. Only new shares compete for
        // capacity; a smaller policy must still honour grace and unfinished STOP.
        for authority in authorities {
            let share = authority.record().share();
            let handle = self.spawn(
                share,
                Recovery::vacant(&self.store),
                Attachments::default(),
                |startup| startup.restore(Some(authority)),
            )?;
            actors.insert(share, handle);
        }
        tracing::info!(
            event = "share_inventory_restored",
            host_generation = %self.store.generation(),
            actors = actors.len(),
            max_resident_shares = limit,
            over_limit = actors.len().saturating_sub(limit),
        );
        self.actors = Mutex::new(actors);
        Ok(())
    }

    pub fn attach(&self, share: ShareId, tier: CapacityTier) -> Result<Attachment> {
        let mut actors = self
            .actors
            .lock()
            .map_err(|_| anyhow!("registry poisoned"))?;
        let recovery = if let Some(handle) = actors.get(&share) {
            if handle.attachments.acquire(&handle.tx) {
                return Ok(Attachment(Arc::clone(handle)));
            }
            handle.generation.recovery().inspect_err(|error| {
                tracing::debug!(event = "share_rebuild_deferred", ?share,
                    incarnation = ?handle.generation.identity().incarnation, %error);
            })?
        } else {
            Recovery::vacant(&self.store)
        };
        // Unfinished generations still fence their slot until transport and
        // blocking storage work have both crossed the cleanup barrier.
        for released in self.releases.take() {
            if actors
                .get(&released.share)
                .is_some_and(|handle| handle.generation.identity() == released)
            {
                actors.remove(&released.share);
            }
        }
        let limit = self.node.access.share_limit(tier);
        // A failed actor can leave committed ownership behind. Its replacement
        // must still process RESUME and STOP after a shrink. A retained STOP
        // receipt alone cannot grant this exception.
        if actors.len() >= limit && !self.store.has_resident(share) {
            tracing::debug!(
                event = "share_actor_capacity_reached",
                ?share,
                ?tier,
                occupied = actors.len(),
                limit
            );
            return Err(anyhow!("resident share capacity exhausted"));
        }
        let handle = self.spawn(
            share,
            recovery,
            Attachments::with_first_socket(),
            |startup| Ok(startup.load()),
        )?;
        actors.insert(share, Arc::clone(&handle));
        drop(actors);
        Ok(Attachment(handle))
    }

    fn spawn<F: Future<Output = Result<()>> + Send + 'static>(
        &self,
        share: ShareId,
        recovery: Recovery,
        attachments: Attachments,
        start: impl FnOnce(ActorStartup<Database, NativeEnvironment>) -> Result<F>,
    ) -> Result<Arc<Handle>> {
        let identity = Identity {
            relay: self.endpoint.identity,
            share,
            incarnation: incarnation()?,
        };
        let (tx, inbox) = mpsc::channel(MAILBOX_CAPACITY);
        let attachments = Arc::new(attachments);
        let generation = Generation::new(identity, self.store.clone());
        let actor = start(ActorStartup {
            store: self.store.clone(),
            environment: self.environment.clone(),
            inbox,
            attachments: Arc::clone(&attachments),
            generation: generation.clone(),
            recovery,
            node: self.node.clone(),
        })?;
        let task = tokio::spawn(generation.track(actor));
        let task = generation.supervise(task, self.releases.clone());
        Ok(Arc::new(Handle {
            tx,
            generation,
            attachments,
            task,
        }))
    }

    async fn shutdown(&self) -> Result<()> {
        let actors = std::mem::take(
            &mut *self
                .actors
                .lock()
                .map_err(|_| anyhow!("registry poisoned"))?,
        );
        for handle in actors.values() {
            handle.retire();
        }
        for handle in actors.values() {
            handle.generation.wait_released().await;
        }
        Ok(())
    }
}

/// Holds the database lease while node identity and policy are installed.
pub struct ServerSetup {
    registry: Registry,
    origins: OriginPolicy,
    sources: SourcePolicy,
    limits: ConnectionLimits,
}

impl ServerSetup {
    pub fn node(&self) -> crate::node::Runtime {
        self.registry.node.clone()
    }

    /// # Errors
    /// Refuses invalid node settings, console state or durable share authority.
    pub fn configure(
        mut self,
        settings: crate::node::Settings,
        path: Option<std::path::PathBuf>,
    ) -> Result<Server> {
        let node = &self.registry.node;
        node.configure(settings, self.registry.store.clone())?;
        node.open_console(&self.registry.endpoint, &self.registry.store)?;
        self.registry.restore()?;
        Ok(Server {
            registry: Arc::new(self.registry),
            origins: self.origins,
            sources: self.sources,
            limits: self.limits,
            settings_path: path,
        })
    }
}

/// Owns one native listener's configured authority and recovered share actors.
pub struct Server {
    registry: Arc<Registry>,
    origins: OriginPolicy,
    sources: SourcePolicy,
    limits: ConnectionLimits,
    settings_path: Option<std::path::PathBuf>,
}

impl Server {
    /// # Errors
    /// Refuses invalid connection limits, unknown authority or incompatible storage.
    pub fn open(
        endpoint: Endpoint,
        origins: OriginPolicy,
        sources: SourcePolicy,
        limits: ConnectionLimits,
        database: &Path,
    ) -> Result<ServerSetup> {
        limits.validate()?;
        let store = Database::open(database, endpoint.identity)?;
        let registry = Registry {
            node: crate::node::Runtime::with_connection_limits(limits),
            actors: Mutex::new(BTreeMap::new()),
            releases: Releases::default(),
            store,
            endpoint,
            environment: NativeEnvironment::new()?,
        };
        Ok(ServerSetup {
            registry,
            origins,
            sources,
            limits,
        })
    }

    pub fn node(&self) -> crate::node::Runtime {
        self.registry.node.clone()
    }

    /// Runs until shutdown, isolating each socket's waits from share decisions.
    ///
    /// # Errors
    /// Returns listener errors or connection-identity exhaustion.
    pub async fn serve(
        self,
        listener: TcpListener,
        shutdown: impl Future<Output = ()>,
    ) -> Result<()> {
        let node = &self.registry.node;
        let slots = Capacity::new(
            self.limits,
            CONNECTION_ATTEMPTS,
            self.registry.environment.now(),
        )?;
        let (discovery, receiver) = crate::discovery::Discovery::new();
        let mut ingress = Ingress::new(
            self.registry.endpoint.clone(),
            self.origins,
            self.sources,
            slots,
            self.registry.environment.clone(),
        )
        .with_node(node.clone());
        ingress.discovery = Some(discovery.clone());
        let ingress = Arc::new(ingress);
        let gossip = discovery.run(
            receiver,
            node,
            &self.registry.endpoint,
            &self.registry.store,
        );
        tokio::pin!(gossip);
        let http_requests = Arc::new(Semaphore::new(MAX_HTTP_REQUESTS));
        let mut tasks = JoinSet::new();
        let (stop_connections, stopping) = watch::channel(false);
        let retention = self
            .registry
            .store
            .maintain_stops(&self.registry.environment, stopping.clone());
        tokio::pin!(retention);
        let mut next_connection = NonZeroU64::MIN;
        tokio::pin!(shutdown);
        let maintenance = node.maintain(self.settings_path);
        tokio::pin!(maintenance);
        let scheduling = node.governor.run();
        tokio::pin!(scheduling);
        let reporter = node.reporter()?;
        let reporting = async {
            if let Some(reporter) = &reporter {
                reporter.run().await;
            } else {
                std::future::pending::<()>().await;
            }
        };
        tokio::pin!(reporting);
        let result = loop {
            tokio::select! {
                () = &mut retention => unreachable!("retention lives with ingress"),
                () = &mut gossip => unreachable!("discovery lives with ingress"),
                () = &mut shutdown => break Ok(()),
                () = &mut maintenance => unreachable!("node maintenance runs until server shutdown"),
                () = &mut scheduling => unreachable!("node scheduler runs until server shutdown"),
                () = &mut reporting => unreachable!("authority reporting runs until server shutdown"),
                result = tasks.join_next(), if !tasks.is_empty() => {
                    if let Some(Err(error)) = result {
                        tracing::error!(event = "socket_task_failed", %error);
                    }
                }
                accepted = listener.accept() => {
                    let (stream, peer) = match accepted { Ok(value) => value, Err(error) => break Err(error.into()) };
                    let http_permit = match Arc::clone(&http_requests).try_acquire_owned() {
                        Ok(permit) => permit,
                        Err(error) => {
                            tracing::warn!(event = "http_connection_refused", %peer, %error);
                            continue;
                        }
                    };
                    let id = next_connection;
                    let Some(next) = next_connection.checked_add(1) else {
                        break Err(anyhow!("connection identity exhausted"));
                    };
                    next_connection = next;
                    let connection = ConnectionRef {
                        id,
                        generation: self.registry.store.generation(),
                    };
                    let ingress = Arc::clone(&ingress);
                    let registry = Arc::clone(&self.registry);
                    let stopping = stopping.clone();
                    tasks.spawn(async move {
                        if let Err(error) = socket::serve(stream, ingress, registry, connection, stopping, http_permit).await {
                            tracing::debug!(event = "socket_ended", ?connection, %peer, %error);
                        }
                    });
                }
            }
        };
        // Supervisors must join their own reader/writer tasks and return release
        // receipts before actors disappear. Aborting supervisors would skip that work.
        stop_connections.send_replace(true);
        retention.await;
        while tasks.join_next().await.is_some() {}
        self.registry.shutdown().await?;
        if let Some(reporter) = &reporter {
            reporter.shutdown().await?;
        }
        result
    }
}

#[cfg(test)]
#[path = "registry_tests.rs"]
mod tests;
