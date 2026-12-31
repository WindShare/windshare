use super::{Client, ClientSource, Console, Reply, Result, Route, now_ms};
use http_body_util::{BodyExt, Full, Limited};
use hyper::{
    HeaderMap, Method, Request, Response, StatusCode,
    body::{Bytes, Incoming},
    header,
};
use serde_json::{Value, json};
use windshare_relay_console::{
    MAX_BODY_BYTES, NO_STORE_CACHE_CONTROL, POLICY, asset, asset_cache_control,
    http::{ConsoleError, check_mutation_headers, extract_cookie, format_session_cookie},
};
use windshare_relay_core::lifecycle::ConnectionRef;

#[cfg(test)]
#[path = "http_tests.rs"]
mod tests;

const COOKIE: &str = "windshare_node_admin";
type HttpResponse = Response<Full<Bytes>>;

#[derive(Debug, PartialEq, Eq)]
enum InvalidHeader {
    Duplicate,
    InvalidText,
}

fn single_header<'a>(
    headers: &'a HeaderMap,
    name: &'static str,
) -> Result<Option<&'a str>, InvalidHeader> {
    let mut values = headers.get_all(name).iter();
    let Some(value) = values.next() else {
        return Ok(None);
    };
    if values.next().is_some() {
        return Err(InvalidHeader::Duplicate);
    }
    value
        .to_str()
        .map(Some)
        .map_err(|_| InvalidHeader::InvalidText)
}

fn validate_mutation(
    headers: &HeaderMap,
    path: &str,
    expected_origin: &str,
    connection: ConnectionRef,
) -> Result<(), ConsoleError> {
    let read = |name| {
        single_header(headers, name).inspect_err(|reason| {
            tracing::debug!(
                event = "node_console_invalid_header",
                ?connection,
                path,
                header = name,
                ?reason
            );
        })
    };
    let invalid_source = |_| ConsoleError::forbidden("cross_site_request");
    let origin = read("origin").map_err(invalid_source)?;
    let site = read("sec-fetch-site").map_err(invalid_source)?;
    // An unusable media type and a missing one both require 415, but the
    // shared guard must still give origin and site refusals precedence.
    let content_type = read("content-type").unwrap_or(None);
    check_mutation_headers(path, expected_origin, origin, site, content_type)
}

fn session_cookie(headers: &HeaderMap) -> Option<&str> {
    headers
        .get_all(header::COOKIE)
        .iter()
        .filter_map(|value| value.to_str().ok())
        .find_map(|value| extract_cookie(value, COOKIE))
}

fn response(status: StatusCode, kind: &str, cache_control: &str, body: Bytes) -> HttpResponse {
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, kind)
        .header(header::CACHE_CONTROL, cache_control)
        .header(header::CONTENT_SECURITY_POLICY, POLICY)
        .header(header::X_CONTENT_TYPE_OPTIONS, "nosniff")
        .header(header::REFERRER_POLICY, "no-referrer")
        .header(header::CONNECTION, "close")
        .body(Full::new(body))
        .expect("static response headers")
}

impl Console {
    async fn run(
        &self,
        route: Route,
        body: Value,
        session: String,
        source: ClientSource,
        node: &crate::node::Runtime,
    ) -> Result<Reply> {
        match route {
            Route::Password(action) => self.run_password(action, body, session, source).await,
            Route::Direct(method, uri) => {
                let console = self.clone();
                let node = node.clone();
                tokio::task::spawn_blocking(move || {
                    console.direct(
                        &method,
                        &uri,
                        &body,
                        Client {
                            session: &session,
                            source: &source,
                        },
                        now_ms()?,
                        Some(&node),
                    )
                })
                .await?
            }
        }
    }

    pub(crate) fn handles(path: &str) -> bool {
        asset(path).is_some() || path.starts_with("/api/")
    }

    pub(super) fn render(&self, reply: Reply) -> HttpResponse {
        let mut res = response(
            reply.status,
            "application/json",
            NO_STORE_CACHE_CONTROL,
            Bytes::from(reply.body.to_string()),
        );
        if let Some(secret) = reply.cookie {
            let value = format_session_cookie(
                COOKIE,
                &secret,
                "/api",
                self.origin().starts_with("https://"),
            );
            res.headers_mut()
                .insert(header::SET_COOKIE, value.parse().expect("base64url cookie"));
        }
        res
    }

    pub(crate) async fn handle(
        &self,
        request: Request<Incoming>,
        connection: ConnectionRef,
        source: ClientSource,
        node: &crate::node::Runtime,
    ) -> HttpResponse {
        let (parts, body) = request.into_parts();
        let path = parts.uri.path();
        if parts.method == Method::GET
            && let Some((body, kind)) = asset(path)
        {
            return response(
                StatusCode::OK,
                kind,
                asset_cache_control(path),
                Bytes::from_static(body.as_bytes()),
            );
        }
        let h = &parts.headers;
        let value = if parts.method == Method::POST {
            if let Err(error) = validate_mutation(h, path, self.origin(), connection) {
                tracing::debug!(
                    event = "node_console_mutation_refused",
                    ?connection,
                    path,
                    status = error.status,
                    reason = error.code
                );
                return self.render(Reply::from_console_error(error));
            }
            let Ok(data) = Limited::new(body, MAX_BODY_BYTES).collect().await else {
                return self.render(Reply::error(
                    StatusCode::PAYLOAD_TOO_LARGE,
                    "body_too_large",
                ));
            };
            let Ok(value) = serde_json::from_slice::<Value>(&data.to_bytes()) else {
                return self.render(Reply::error(StatusCode::BAD_REQUEST, "invalid_json"));
            };
            value
        } else if parts.method == Method::GET {
            json!({})
        } else {
            return self.render(Reply::error(
                StatusCode::METHOD_NOT_ALLOWED,
                "method_not_allowed",
            ));
        };
        let session = session_cookie(h).unwrap_or_default().to_owned();
        let route = Route::new(parts.method, parts.uri);
        match self.run(route, value, session, source, node).await {
            Ok(reply) => self.render(reply),
            Err(reason) => {
                tracing::warn!(event = "node_console_failure", %reason);
                self.render(Reply::error(
                    StatusCode::SERVICE_UNAVAILABLE,
                    "temporarily_unavailable",
                ))
            }
        }
    }
}
