mod origin;
mod preface;
mod route;
mod source;

pub use origin::OriginPolicy;
pub use source::SourcePolicy;

use crate::{
    config::{Endpoint, HTTP_REQUEST_TIMEOUT},
    connection::{Admission, Capacity},
    environment::{Environment, NativeEnvironment},
    node::access::Bearer,
    pairing,
};
use anyhow::Result;
use http_body_util::Full;
use hyper::{
    Request, Response, StatusCode,
    body::{Bytes, Incoming},
    server::conn::http1,
    service::service_fn,
};
use hyper_util::rt::TokioIo;
use route::{Route, Target, reply};
use std::{
    convert::Infallible,
    net::SocketAddr,
    sync::{Arc, Mutex},
};
use tokio::{
    io::{AsyncRead, AsyncWrite, AsyncWriteExt},
    sync::OwnedSemaphorePermit,
};
use windshare_relay_access::Digest;
use windshare_relay_core::{identifiers::ShareId, lifecycle::ConnectionRef};

const MAX_HTTP_HEADER_BYTES: usize = 16 * 1024;
const MAX_HTTP_HEADERS: usize = 64;
const MAX_BEARER_BYTES: usize = 4096;
type ResponseBody = Full<Bytes>;

pub struct Ingress {
    pub(crate) discovery: Option<crate::discovery::Discovery>,
    endpoint: Endpoint,
    origins: OriginPolicy,
    sources: SourcePolicy,
    capacity: Arc<Capacity>,
    environment: NativeEnvironment,
    pub(crate) node: crate::node::Runtime,
    pub(crate) pairing: pairing::Host,
    gates: preface::Gates,
}

pub struct Upgrade<S> {
    pub stream: S,
    pub buffered: Vec<u8>,
    pub session: Session,
}

pub enum Session {
    Relay {
        share: ShareId,
        admission: Arc<Admission>,
    },
    Pairing(pairing::Session),
}

impl Ingress {
    pub fn new(
        endpoint: Endpoint,
        origins: OriginPolicy,
        sources: SourcePolicy,
        capacity: Arc<Capacity>,
        environment: NativeEnvironment,
    ) -> Self {
        Self {
            discovery: None,
            gates: preface::Gates::new(&endpoint.path),
            pairing: pairing::Host::new(crate::node::CapacityDefaults::pairing_per_role(
                capacity
                    .socket_limit()
                    .saturating_add(preface::HTTP_SOCKETS),
            )),
            endpoint,
            origins,
            sources,
            capacity,
            environment,
            node: crate::node::Runtime::default(),
        }
    }

    pub(crate) fn with_node(mut self, node: crate::node::Runtime) -> Self {
        let _ = self.capacity.access.set(node.access.clone());
        node.metrics.observe_capacity(&self.capacity);
        self.node = node;
        self
    }

    pub async fn accept<S>(
        &self,
        stream: S,
        peer: SocketAddr,
        connection: ConnectionRef,
        permit: OwnedSemaphorePermit,
    ) -> Result<Option<Upgrade<S>>>
    where
        S: AsyncRead + AsyncWrite + Unpin,
    {
        // The absolute budget covers both request reads and response writes.
        // A slow reader cannot keep HTTP or upgrade admission alive indefinitely.
        tokio::time::timeout(
            HTTP_REQUEST_TIMEOUT,
            self.exchange(preface::Gated::new(stream, self, permit), peer, connection),
        )
        .await?
    }

    async fn exchange<S>(
        &self,
        stream: preface::Gated<'_, S>,
        peer: SocketAddr,
        connection: ConnectionRef,
    ) -> Result<Option<Upgrade<S>>>
    where
        S: AsyncRead + AsyncWrite + Unpin,
    {
        let service = RequestService {
            ingress: self,
            peer,
            connection,
            upgrade: Mutex::new(None),
        };
        // One bounded HTTP exchange precedes ownership by the connection runtime.
        // Taking the transport back avoids detached upgrade tasks and preserves
        // every byte read ahead of the 101 response under the existing supervisor.
        let http1::Parts {
            io,
            read_buf: buffered,
            ..
        } = http1::Builder::new()
            // Ordinary replies carry Connection: close. Disabling persistence
            // globally would also strip Connection: Upgrade from the 101 reply.
            .keep_alive(true)
            .header_read_timeout(None)
            .max_headers(MAX_HTTP_HEADERS)
            .max_buf_size(MAX_HTTP_HEADER_BYTES)
            .serve_connection(
                TokioIo::new(stream),
                service_fn(|request| service.handle(request)),
            )
            .without_shutdown()
            .await?;
        let mut stream = io.into_inner().release();
        if let Some(session) = service
            .upgrade
            .into_inner()
            .expect("HTTP exchange finished")
        {
            return Ok(Some(Upgrade {
                stream,
                buffered: buffered.to_vec(),
                session,
            }));
        }
        stream.shutdown().await?;
        Ok(None)
    }
}

struct RequestService<'a> {
    ingress: &'a Ingress,
    peer: SocketAddr,
    connection: ConnectionRef,
    upgrade: Mutex<Option<Session>>,
}

fn credential(headers: &hyper::HeaderMap) -> Result<Option<&str>, &'static str> {
    let mut values = headers.get_all(hyper::header::AUTHORIZATION).iter();
    let Some(header) = values.next() else {
        return Ok(None);
    };
    if values.next().is_some() {
        return Err("duplicate authorization header\n");
    }
    header
        .to_str()
        .ok()
        .and_then(|value| value.strip_prefix("Bearer "))
        .filter(|value| {
            (1..=MAX_BEARER_BYTES).contains(&value.len())
                && value.bytes().all(|byte| (b'!'..=b'~').contains(&byte))
        })
        .map(Some)
        .ok_or("invalid authorization header\n")
}

impl RequestService<'_> {
    async fn upgrade(
        &self,
        request: &Request<Incoming>,
        target: Target,
        response: Response<ResponseBody>,
    ) -> Response<ResponseBody> {
        let source = match self
            .ingress
            .sources
            .resolve(self.peer.ip(), request.headers())
        {
            Ok(source) => source,
            Err(error) => {
                tracing::debug!(event = "source_identity_refused", connection = ?self.connection,
                    peer = %self.peer, %error);
                return reply(StatusCode::BAD_REQUEST, "invalid proxy source identity\n");
            }
        };
        let credential = match credential(request.headers()) {
            Ok(value) => value,
            Err(reason) => return reply(StatusCode::BAD_REQUEST, reason),
        };
        let share = match target {
            Target::Relay(share) => share,
            Target::Sender => {
                let key = credential.map(|key| Digest::of(key.as_bytes()));
                return self.pairing(pairing::Endpoint::Sender(key), source, response);
            }
            Target::Join if credential.is_some() => {
                return reply(StatusCode::BAD_REQUEST, "unexpected join credential\n");
            }
            Target::Join => return self.pairing(pairing::Endpoint::Join, source, response),
        };
        let mut bearer = credential.map(Bearer::new);
        match self
            .ingress
            .node
            .public_budget_refuses(share, bearer.as_ref())
            .await
        {
            Ok(false) => {}
            Ok(true) => {
                tracing::debug!(event = "public_relay_admission_refused", ?share, connection = ?self.connection);
                return route::unavailable("public daily relay budget exhausted\n");
            }
            Err(error) => {
                tracing::warn!(event = "public_relay_attribution_unavailable", ?share, connection = ?self.connection, %error);
                return route::unavailable("relay attribution unavailable\n");
            }
        }
        let now = self.ingress.environment.now();
        let tier = self
            .ingress
            .node
            .access
            .control_tier(share, bearer.as_mut(), now.0 / 1000);
        let has_bearer = bearer.is_some();
        self.ingress
            .capacity
            .accept(source, share, self.connection, now, tier)
            .map_or_else(
                |_| {
                    self.ingress.node.metrics.admission_refused();
                    if has_bearer || !self.ingress.capacity.owner_reserve_available(source, now) {
                        return route::capacity_refusal(false);
                    }
                    let offered = self.ingress.node.access.may_offer_owner_reserve(share);
                    tracing::debug!(event = "owner_reserve_hint", ?share,
                        connection = ?self.connection, %source, ?tier, offered);
                    route::capacity_refusal(offered)
                },
                |admission| {
                    if let Some(bearer) = bearer {
                        admission.set_bearer(bearer);
                    }
                    *self.upgrade.lock().expect("HTTP upgrade") =
                        Some(Session::Relay { share, admission });
                    response
                },
            )
    }
}

impl RequestService<'_> {
    fn pairing(
        &self,
        endpoint: pairing::Endpoint,
        source: std::net::IpAddr,
        response: Response<ResponseBody>,
    ) -> Response<ResponseBody> {
        use windshare_relay_pairing::{Denial, Error, Socket};
        let id = Socket(self.connection.id.get());
        match self
            .ingress
            .pairing
            .open(id, endpoint, source, &self.ingress.node.access)
        {
            Ok(session) => {
                *self.upgrade.lock().expect("HTTP upgrade") = Some(Session::Pairing(session));
                response
            }
            Err(reason) => {
                tracing::debug!(event = "pairing_admission_refused", ?id, ?reason);
                match reason {
                    Error::Forbidden => reply(StatusCode::FORBIDDEN, "pairing access denied\n"),
                    Error::Connection(Denial::SourceCapacity | Denial::SourceRate) => {
                        reply(StatusCode::TOO_MANY_REQUESTS, "pairing limit exceeded\n")
                    }
                    _ => route::unavailable("pairing busy\n"),
                }
            }
        }
    }

    async fn handle(
        &self,
        request: Request<Incoming>,
    ) -> Result<Response<ResponseBody>, Infallible> {
        let path = request.uri().path();
        if path == crate::discovery::PATH
            && let Some(discovery) = &self.ingress.discovery
        {
            let Ok(source) = self
                .ingress
                .sources
                .resolve(self.peer.ip(), request.headers())
            else {
                return Ok(reply(StatusCode::BAD_REQUEST, "invalid source\n"));
            };
            return Ok(discovery
                .handle(request, source, &self.ingress.node, &self.ingress.endpoint)
                .await);
        }
        // A configured relay mount can share the console's /api/ prefix.
        if let Some(console) = self.ingress.node.console.get()
            && path != self.ingress.endpoint.path
            && !path.starts_with(&self.ingress.gates.prefix)
            && crate::console::Console::handles(path)
        {
            let source = match self
                .ingress
                .sources
                .resolve(self.peer.ip(), request.headers())
            {
                Ok(ip) => crate::console::ClientSource::Resolved(ip),
                Err(error) => crate::console::ClientSource::InvalidProxyHeader {
                    peer: self.peer.ip(),
                    reason: error.to_string(),
                },
            };
            return Ok(console
                .handle(request, self.connection, source, &self.ingress.node)
                .await);
        }
        let response = match self.ingress.route(&request) {
            Route::Reply(response) => response,
            Route::Upgrade { target, response } => self.upgrade(&request, target, response).await,
        };
        tracing::debug!(event = "http_request", connection = ?self.connection, peer = %self.peer,
            method = %request.method(), path,
            origin = ?request.headers().get_all(hyper::header::ORIGIN), status = response.status().as_u16());
        Ok(response)
    }
}

#[cfg(test)]
#[path = "ingress_tests.rs"]
mod tests;
