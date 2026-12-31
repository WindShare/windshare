use super::{Client, ClientSource, Console, Reply, Result, Route, now_ms};
use http_body_util::{BodyExt, Full, Limited};
use hyper::{
    Method, Request, Response, StatusCode,
    body::{Bytes, Incoming},
    header,
};
use serde_json::{Value, json};
use windshare_relay_console::{
    MAX_BODY_BYTES, NO_STORE_CACHE_CONTROL, POLICY, asset, asset_cache_control,
    http::{ConsoleError, check_mutation_headers, extract_cookie, format_session_cookie},
};

#[cfg(test)]
#[path = "http_tests.rs"]
mod tests;

const COOKIE: &str = "windshare_node_admin";

fn single_header(
    headers: &hyper::HeaderMap,
    name: impl hyper::header::AsHeaderName,
) -> std::result::Result<Option<&str>, ()> {
    let mut values = headers.get_all(name).iter();
    let Some(value) = values.next() else {
        return Ok(None);
    };
    if values.next().is_some() {
        return Err(());
    }
    value.to_str().map(Some).map_err(|_| ())
}
type HttpResponse = Response<Full<Bytes>>;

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
            let headers = (|| -> std::result::Result<(), ConsoleError> {
                let origin = single_header(h, header::ORIGIN)
                    .map_err(|()| ConsoleError::forbidden("cross_site_request"))?;
                let sec_fetch_site = single_header(h, "sec-fetch-site")
                    .map_err(|()| ConsoleError::forbidden("cross_site_request"))?;
                let content_type = single_header(h, header::CONTENT_TYPE).ok().flatten();
                check_mutation_headers(path, self.origin(), origin, sec_fetch_site, content_type)
            })();
            if let Err(error) = headers {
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
        let session = h
            .get_all(header::COOKIE)
            .iter()
            .filter_map(|v| v.to_str().ok())
            .find_map(|v| extract_cookie(v, COOKIE))
            .unwrap_or("")
            .to_owned();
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
