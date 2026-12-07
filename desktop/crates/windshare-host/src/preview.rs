use crate::{Controller, Failure, abi::Endpoint};
use std::{
    collections::HashMap,
    fmt::Write as _,
    io::{self, BufRead, BufReader, Read, Write},
    net::{Shutdown, SocketAddr, TcpStream},
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};

#[cfg(test)]
#[path = "preview_tests.rs"]
mod tests;

const CONNECT_TIMEOUT: Duration = Duration::from_secs(2);
const WRITE_TIMEOUT: Duration = Duration::from_secs(2);
const AUTO_PHOTO_READ_TIMEOUT: Duration = Duration::from_secs(6);
const MANUAL_READ_TIMEOUT: Duration = Duration::from_secs(30);
const MAX_HEADER_LINES: usize = 64;
const MAX_HEADER_BYTES: usize = 16 * 1024;
const MAX_CHUNK_LINE_BYTES: usize = 64;
const MAX_IMAGE_BODY_BYTES: usize = 64 * 1024 * 1024;
const MAX_TEXT_BODY_BYTES: usize = 256 * 1024;
const MAX_ERROR_BODY_BYTES: usize = 64 * 1024;
const PREVIEW_PAYLOAD_SIZE_HEADER: &str = "x-windshare-preview-payload-size";
const PREVIEW_ERROR_TRAILER_HEADER: &str = "x-windshare-preview-error";

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ReceivePreviewMode {
    Manual,
    AutoPhoto,
}

impl ReceivePreviewMode {
    const fn as_query_str(self) -> &'static str {
        match self {
            Self::Manual => "manual",
            Self::AutoPhoto => "auto",
        }
    }

    const fn read_timeout(self) -> Duration {
        match self {
            Self::Manual => MANUAL_READ_TIMEOUT,
            Self::AutoPhoto => AUTO_PHOTO_READ_TIMEOUT,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ReceivePreviewRequest {
    pub session_id: String,
    pub file_id: String,
    pub expected_size: Option<u64>,
    pub mode: ReceivePreviewMode,
    pub allow_text: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ReceivePreviewImageFormat {
    Png,
    Jpeg,
    Webp,
    Gif,
}

impl ReceivePreviewImageFormat {
    fn from_mime(mime: &str) -> Option<Self> {
        let base = mime.split(';').next().unwrap_or("").trim();
        match base {
            "image/png" => Some(Self::Png),
            "image/jpeg" => Some(Self::Jpeg),
            "image/webp" => Some(Self::Webp),
            "image/gif" => Some(Self::Gif),
            _ => None,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ReceivePreviewData {
    Image {
        format: ReceivePreviewImageFormat,
        file_size: u64,
        width: u32,
        height: u32,
        bytes: Vec<u8>,
    },
    Text {
        file_size: u64,
        truncated: bool,
        text: String,
    },
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ReceivePreviewError {
    Cancelled,
    Deferred,
    Unsupported,
    TooLarge,
    RevisionChanged,
    Corrupt,
    SessionUnavailable,
    Failed(Box<Failure>),
}

struct CancelState {
    cancelled: AtomicBool,
    stream: Mutex<Option<TcpStream>>,
}

/// Cancels an in-flight loopback preview fetch immediately by closing its TCP
/// socket so the local Go host observes `r.Context()` cancellation without waiting.
#[derive(Clone)]
pub struct PreviewCancelToken {
    inner: Arc<CancelState>,
}

impl Default for PreviewCancelToken {
    fn default() -> Self {
        Self::new()
    }
}

impl PreviewCancelToken {
    pub fn new() -> Self {
        Self {
            inner: Arc::new(CancelState {
                cancelled: AtomicBool::new(false),
                stream: Mutex::new(None),
            }),
        }
    }

    pub fn is_cancelled(&self) -> bool {
        self.inner.cancelled.load(Ordering::Acquire)
    }

    /// # Panics
    /// Panics if the internal cancellation mutex is poisoned.
    pub fn cancel(&self) {
        self.inner.cancelled.store(true, Ordering::Release);
        let stream = self
            .inner
            .stream
            .lock()
            .expect("preview cancel lock")
            .take();
        if let Some(stream) = stream {
            let _ = stream.shutdown(Shutdown::Both);
        }
    }

    fn attach(&self, stream: &TcpStream) -> io::Result<bool> {
        let cloned = stream.try_clone()?;
        let mut guard = self.inner.stream.lock().expect("preview cancel lock");
        if self.inner.cancelled.load(Ordering::Acquire) {
            drop(guard);
            let _ = cloned.shutdown(Shutdown::Both);
            return Ok(false);
        }
        *guard = Some(cloned);
        drop(guard);
        Ok(true)
    }

    fn detach(&self) {
        let _ = self
            .inner
            .stream
            .lock()
            .expect("preview cancel lock")
            .take();
    }
}

struct DetachGuard<'a>(&'a PreviewCancelToken);

impl Drop for DetachGuard<'_> {
    fn drop(&mut self) {
        self.0.detach();
    }
}

impl Controller {
    /// Fetches a bounded file preview over the host's authenticated loopback HTTP
    /// data endpoint. Must be called off the UI thread.
    ///
    /// # Errors
    /// Returns a typed preview error when the request is cancelled, rejected by
    /// preview safety bounds, or fails over the local/remote transport.
    ///
    /// # Panics
    /// Panics if the internal endpoint mutex is poisoned.
    pub fn fetch_receive_preview(
        &self,
        request: &ReceivePreviewRequest,
        cancel: &PreviewCancelToken,
    ) -> Result<ReceivePreviewData, ReceivePreviewError> {
        if cancel.is_cancelled() {
            return Err(ReceivePreviewError::Cancelled);
        }
        let endpoint = self
            .shared
            .endpoint
            .lock()
            .expect("endpoint lock")
            .clone()
            .ok_or(ReceivePreviewError::SessionUnavailable)?;
        fetch_over_loopback(&endpoint, request, cancel)
    }
}

fn fetch_over_loopback(
    endpoint: &Endpoint,
    request: &ReceivePreviewRequest,
    cancel: &PreviewCancelToken,
) -> Result<ReceivePreviewData, ReceivePreviewError> {
    if cancel.is_cancelled() {
        return Err(ReceivePreviewError::Cancelled);
    }
    let address: SocketAddr = endpoint
        .address
        .parse()
        .map_err(|err| failed_message(format!("invalid host preview address: {err}")))?;
    let mut stream = TcpStream::connect_timeout(&address, CONNECT_TIMEOUT)
        .map_err(|err| io_or_cancelled(cancel, &err))?;
    if !cancel
        .attach(&stream)
        .map_err(|err| io_or_cancelled(cancel, &err))?
    {
        return Err(ReceivePreviewError::Cancelled);
    }
    let _detach = DetachGuard(cancel);
    stream
        .set_write_timeout(Some(WRITE_TIMEOUT))
        .map_err(|err| io_or_cancelled(cancel, &err))?;
    stream
        .set_read_timeout(Some(request.mode.read_timeout()))
        .map_err(|err| io_or_cancelled(cancel, &err))?;

    let raw_request = build_http_request(endpoint, request);
    stream
        .write_all(raw_request.as_bytes())
        .map_err(|err| io_or_cancelled(cancel, &err))?;
    stream
        .flush()
        .map_err(|err| io_or_cancelled(cancel, &err))?;

    let mut reader = BufReader::new(stream);
    let (status, headers) = read_http_head(&mut reader, cancel)?;
    if status != 200 {
        return Err(read_error_response(&mut reader, status, &headers, cancel));
    }
    read_success_response(&mut reader, &headers, cancel)
}

fn build_http_request(endpoint: &Endpoint, request: &ReceivePreviewRequest) -> String {
    let mut query = format!(
        "session_id={}&file_id={}&mode={}&allow_text={}",
        percent_encode(&request.session_id),
        percent_encode(&request.file_id),
        request.mode.as_query_str(),
        if request.allow_text { "1" } else { "0" },
    );
    if let Some(size) = request.expected_size {
        let _ = write!(query, "&expected_size={size}");
    }
    format!(
        "GET /receive/preview?{query} HTTP/1.1\r\nHost: {}\r\nAuthorization: Bearer {}\r\nConnection: close\r\n\r\n",
        endpoint.address, endpoint.token
    )
}

fn percent_encode(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for byte in input.bytes() {
        if byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_' | b'.' | b'~') {
            out.push(char::from(byte));
        } else {
            let _ = write!(out, "%{byte:02X}");
        }
    }
    out
}

fn read_http_head(
    reader: &mut BufReader<TcpStream>,
    cancel: &PreviewCancelToken,
) -> Result<(u16, HashMap<String, String>), ReceivePreviewError> {
    let status_line = read_bounded_line(
        reader,
        MAX_HEADER_BYTES,
        cancel,
        "preview connection closed before response",
        "preview response headers too large",
    )?;
    let status = parse_status_code(&status_line)?;
    let headers = read_header_lines(reader, status_line.len(), cancel)?;
    Ok((status, headers))
}

fn read_header_lines(
    reader: &mut BufReader<TcpStream>,
    initial_bytes: usize,
    cancel: &PreviewCancelToken,
) -> Result<HashMap<String, String>, ReceivePreviewError> {
    let mut headers = HashMap::new();
    let mut total_bytes = initial_bytes;
    for _ in 0..MAX_HEADER_LINES {
        let remaining = MAX_HEADER_BYTES.saturating_sub(total_bytes);
        if remaining == 0 {
            return Err(failed_message("preview response headers too large"));
        }
        let line = read_bounded_line(
            reader,
            remaining,
            cancel,
            "preview response headers truncated",
            "preview response headers too large",
        )?;
        total_bytes += line.len();
        let trimmed = line.trim_end_matches(['\r', '\n']);
        if trimmed.is_empty() {
            return Ok(headers);
        }
        if let Some((name, value)) = trimmed.split_once(':') {
            headers.insert(name.trim().to_ascii_lowercase(), value.trim().to_owned());
        }
    }
    Err(failed_message("preview response exceeded header limit"))
}

fn read_bounded_line(
    reader: &mut BufReader<TcpStream>,
    max_bytes: usize,
    cancel: &PreviewCancelToken,
    eof_message: &str,
    too_large_message: &str,
) -> Result<String, ReceivePreviewError> {
    let mut raw = Vec::new();
    loop {
        let buf = match reader.fill_buf() {
            Ok(buf) => buf,
            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
            Err(err) => return Err(io_or_cancelled(cancel, &err)),
        };
        if buf.is_empty() {
            return Err(if cancel.is_cancelled() {
                ReceivePreviewError::Cancelled
            } else {
                failed_message(eof_message)
            });
        }
        let newline = buf.iter().position(|&byte| byte == b'\n');
        let take = newline.map_or(buf.len(), |idx| idx + 1);
        if raw.len().saturating_add(take) > max_bytes {
            return Err(failed_message(too_large_message));
        }
        raw.extend_from_slice(&buf[..take]);
        reader.consume(take);
        if newline.is_some() {
            break;
        }
    }
    String::from_utf8(raw).map_err(|_| failed_message("invalid preview HTTP framing"))
}

fn parse_status_code(line: &str) -> Result<u16, ReceivePreviewError> {
    let mut parts = line.split_whitespace();
    let version = parts.next().unwrap_or("");
    let code = parts.next().unwrap_or("");
    if !version.starts_with("HTTP/1.") {
        return Err(failed_message("invalid preview HTTP response"));
    }
    code.parse::<u16>()
        .map_err(|_| failed_message("invalid preview HTTP status code"))
}

fn has_chunked_encoding(headers: &HashMap<String, String>) -> bool {
    headers.get("transfer-encoding").is_some_and(|value| {
        value
            .split(',')
            .any(|token| token.trim().eq_ignore_ascii_case("chunked"))
    })
}

fn read_success_response(
    reader: &mut BufReader<TcpStream>,
    headers: &HashMap<String, String>,
    cancel: &PreviewCancelToken,
) -> Result<ReceivePreviewData, ReceivePreviewError> {
    if !has_chunked_encoding(headers) {
        return Err(failed_message("preview response missing chunked encoding"));
    }
    let kind = headers
        .get("x-windshare-preview-kind")
        .map_or("", String::as_str);
    let file_size = headers
        .get("x-windshare-preview-file-size")
        .and_then(|value| value.parse::<u64>().ok())
        .ok_or_else(|| failed_message("missing preview file size header"))?;
    let payload_size = headers
        .get(PREVIEW_PAYLOAD_SIZE_HEADER)
        .and_then(|value| value.parse::<usize>().ok())
        .ok_or_else(|| failed_message("missing preview payload size header"))?;

    match kind {
        "image" => {
            if payload_size > MAX_IMAGE_BODY_BYTES {
                return Err(ReceivePreviewError::TooLarge);
            }
            let format = headers
                .get("content-type")
                .and_then(|mime| ReceivePreviewImageFormat::from_mime(mime))
                .ok_or(ReceivePreviewError::Unsupported)?;
            let width = headers
                .get("x-windshare-preview-width")
                .and_then(|value| value.parse::<u32>().ok())
                .filter(|&value| value > 0)
                .ok_or(ReceivePreviewError::Corrupt)?;
            let height = headers
                .get("x-windshare-preview-height")
                .and_then(|value| value.parse::<u32>().ok())
                .filter(|&value| value > 0)
                .ok_or(ReceivePreviewError::Corrupt)?;
            let bytes = read_chunked_body(reader, payload_size, cancel)?;
            Ok(ReceivePreviewData::Image {
                format,
                file_size,
                width,
                height,
                bytes,
            })
        }
        "text" => {
            if payload_size > MAX_TEXT_BODY_BYTES {
                return Err(ReceivePreviewError::TooLarge);
            }
            let truncated = headers
                .get("x-windshare-preview-truncated")
                .is_some_and(|value| value == "true");
            let bytes = read_chunked_body(reader, payload_size, cancel)?;
            let text = String::from_utf8(bytes).map_err(|_| ReceivePreviewError::Unsupported)?;
            Ok(ReceivePreviewData::Text {
                file_size,
                truncated,
                text,
            })
        }
        _ => Err(ReceivePreviewError::Unsupported),
    }
}

fn read_chunked_body(
    reader: &mut BufReader<TcpStream>,
    expected: usize,
    cancel: &PreviewCancelToken,
) -> Result<Vec<u8>, ReceivePreviewError> {
    let mut body = Vec::with_capacity(expected);
    loop {
        let chunk_size = read_chunk_size(reader, cancel)?;
        if chunk_size == 0 {
            break;
        }
        if chunk_size > expected.saturating_sub(body.len()) {
            return Err(failed_message(
                "preview response exceeded declared payload size",
            ));
        }
        let start = body.len();
        body.resize(start + chunk_size, 0);
        reader
            .read_exact(&mut body[start..])
            .map_err(|err| io_or_cancelled(cancel, &err))?;
        let mut crlf = [0_u8; 2];
        reader
            .read_exact(&mut crlf)
            .map_err(|err| io_or_cancelled(cancel, &err))?;
        if crlf != *b"\r\n" {
            return Err(failed_message("invalid preview chunk framing"));
        }
    }
    let trailers = read_header_lines(reader, 0, cancel)?;
    if cancel.is_cancelled() {
        return Err(ReceivePreviewError::Cancelled);
    }
    if let Some(encoded) = trailers.get(PREVIEW_ERROR_TRAILER_HEADER) {
        return Err(decode_trailer_error(encoded));
    }
    if body.len() != expected {
        return Err(failed_message("preview response body truncated"));
    }
    Ok(body)
}

fn read_chunk_size(
    reader: &mut BufReader<TcpStream>,
    cancel: &PreviewCancelToken,
) -> Result<usize, ReceivePreviewError> {
    let line = read_bounded_line(
        reader,
        MAX_CHUNK_LINE_BYTES,
        cancel,
        "preview chunked body truncated",
        "preview chunk size line too large",
    )?;
    let stripped = line
        .strip_suffix("\r\n")
        .ok_or_else(|| failed_message("invalid preview chunk framing"))?;
    let hex_len = stripped.split(';').next().unwrap_or("").trim();
    if hex_len.is_empty() {
        return Err(failed_message("invalid preview chunk size"));
    }
    usize::from_str_radix(hex_len, 16).map_err(|_| failed_message("invalid preview chunk size"))
}

fn decode_trailer_error(encoded: &str) -> ReceivePreviewError {
    decode_hex(encoded)
        .and_then(|bytes| serde_json::from_slice::<Failure>(&bytes).ok())
        .map_or_else(
            || failed_message("invalid preview trailer error"),
            classify_failure_error,
        )
}

fn decode_hex(encoded: &str) -> Option<Vec<u8>> {
    if encoded.is_empty() || encoded.len() > MAX_ERROR_BODY_BYTES * 2 {
        return None;
    }
    let (pairs, remainder) = encoded.as_bytes().as_chunks::<2>();
    if !remainder.is_empty() {
        return None;
    }
    let mut out = Vec::with_capacity(pairs.len());
    for &[hi, lo] in pairs {
        out.push((hex_nibble(hi)? << 4) | hex_nibble(lo)?);
    }
    Some(out)
}

const fn hex_nibble(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

fn read_error_response(
    reader: &mut BufReader<TcpStream>,
    status: u16,
    headers: &HashMap<String, String>,
    cancel: &PreviewCancelToken,
) -> ReceivePreviewError {
    if cancel.is_cancelled() {
        return ReceivePreviewError::Cancelled;
    }
    let body_limit = headers
        .get("content-length")
        .and_then(|value| value.parse::<usize>().ok())
        .map_or(MAX_ERROR_BODY_BYTES, |len| len.min(MAX_ERROR_BODY_BYTES));
    let mut body = Vec::new();
    let _ = reader.take(body_limit as u64).read_to_end(&mut body);
    if cancel.is_cancelled() {
        return ReceivePreviewError::Cancelled;
    }
    if let Ok(failure) = serde_json::from_slice::<Failure>(&body) {
        return classify_failure_error(failure);
    }
    match status {
        413 => ReceivePreviewError::TooLarge,
        415 => ReceivePreviewError::Unsupported,
        422 => ReceivePreviewError::Corrupt,
        503 => ReceivePreviewError::SessionUnavailable,
        _ => failed_message(format!("preview request failed with status {status}")),
    }
}

fn classify_failure_error(failure: Failure) -> ReceivePreviewError {
    match failure.code.as_str() {
        "preview_deferred" => ReceivePreviewError::Deferred,
        "preview_unsupported" => ReceivePreviewError::Unsupported,
        "preview_too_large" => ReceivePreviewError::TooLarge,
        "preview_revision_changed" => ReceivePreviewError::RevisionChanged,
        "preview_corrupt" => ReceivePreviewError::Corrupt,
        "preview_session_unavailable" => ReceivePreviewError::SessionUnavailable,
        _ => ReceivePreviewError::Failed(Box::new(failure)),
    }
}

fn io_or_cancelled(cancel: &PreviewCancelToken, err: &io::Error) -> ReceivePreviewError {
    if cancel.is_cancelled() {
        ReceivePreviewError::Cancelled
    } else {
        failed_message(err.to_string())
    }
}

fn failed_message(message: impl Into<String>) -> ReceivePreviewError {
    ReceivePreviewError::Failed(Box::new(Failure::new("preview_failed", message)))
}
