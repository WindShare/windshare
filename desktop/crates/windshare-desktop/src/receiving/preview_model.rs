use std::path::Path;
use windshare_host::{ReceiveEntry, ReceiveEntryKind};

#[cfg(test)]
#[path = "preview_model_tests.rs"]
mod tests;

pub const MAX_PREVIEW_STILL_IMAGE_BYTES: u64 = 64 * 1024 * 1024;
pub const MAX_PREVIEW_IMAGE_DIMENSION: u32 = 16_384;
pub const MAX_PREVIEW_IMAGE_DECODED_BYTES: u64 = 128 * 1024 * 1024;
pub const MAX_PREVIEW_GIF_BYTES: u64 = 16 * 1024 * 1024;
pub const AUTO_PREVIEW_PHOTO_BYTES: u64 = 4 * 1024 * 1024;
pub const AUTO_PREVIEW_TIMEOUT_MS: u64 = 5_000;
const MAX_RENDERED_TEXT_BYTES: usize = 256 * 1024;
const MAX_DISPLAY_LINE_CHARS: usize = 240;

const WEBP_RIFF_HEADER_BYTES: usize = 12;
const WEBP_CHUNK_HEADER_BYTES: usize = 8;
const WEBP_VP8X_MIN_PAYLOAD: usize = 10;
const WEBP_VP8_MIN_PAYLOAD: usize = 10;
const WEBP_VP8L_MIN_PAYLOAD: usize = 5;
const WEBP_VP8X_ANIM_FLAG: u8 = 0x02;
const WEBP_VP8_KEYFRAME_MASK: u8 = 0x01;
const WEBP_VP8_MAGIC: [u8; 3] = [0x9d, 0x01, 0x2a];
const WEBP_VP8_DIM_MASK: u16 = 0x3fff;
const WEBP_VP8L_SIGNATURE: u8 = 0x2f;
const WEBP_VP8L_DIM_MASK: u32 = 0x3fff;
const WEBP_VP8L_VERSION_SHIFT: u32 = 29;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PreviewOrigin {
    /// Embedded on the single-file Receive card; may also be temporarily expanded
    /// into `Overlay::ReceivePreview` while ready and survives lightbox dismissal.
    InlineSingleFile,
    /// Owned exclusively by the Explorer `Overlay::ReceivePreview` lightbox;
    /// closing the overlay tears down the preview and clearing the preview closes it.
    ExplorerModal,
}

impl PreviewOrigin {
    pub const fn is_inline(self) -> bool {
        matches!(self, Self::InlineSingleFile)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PreviewLoadState {
    Loading { automatic: bool },
    Ready,
    Failed { source_changed: bool },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum DownloadPreviewAction {
    Keep,
    ClearAndCloseOverlay,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum OverlayDismissAction {
    KeepPreview,
    ClearPreview,
}

pub const fn download_preview_action(state: PreviewLoadState) -> DownloadPreviewAction {
    match state {
        // Yield in-flight preview reads so explicit downloads do not fetch the
        // same file twice over P2P/relay; decoded media and failure cards stay put.
        PreviewLoadState::Loading { .. } => DownloadPreviewAction::ClearAndCloseOverlay,
        PreviewLoadState::Ready | PreviewLoadState::Failed { .. } => DownloadPreviewAction::Keep,
    }
}

pub const fn preview_overlay_dismiss_action(origin: PreviewOrigin) -> OverlayDismissAction {
    match origin {
        PreviewOrigin::InlineSingleFile => OverlayDismissAction::KeepPreview,
        PreviewOrigin::ExplorerModal => OverlayDismissAction::ClearPreview,
    }
}

pub const fn can_expand_inline_preview(origin: PreviewOrigin, state: PreviewLoadState) -> bool {
    matches!(
        (origin, state),
        (PreviewOrigin::InlineSingleFile, PreviewLoadState::Ready)
    )
}

pub const fn should_clear_inline_preview_on_source_drift(
    origin: PreviewOrigin,
    state: PreviewLoadState,
    clear_loading: bool,
) -> bool {
    match (origin, state) {
        (PreviewOrigin::InlineSingleFile, PreviewLoadState::Loading { .. }) => clear_loading,
        (PreviewOrigin::InlineSingleFile, PreviewLoadState::Failed { source_changed }) => {
            !source_changed
        }
        _ => false,
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PreviewCapability {
    Image { auto_photo: bool },
    Text,
    Unsupported,
}

impl PreviewCapability {
    pub const fn is_supported(self) -> bool {
        !matches!(self, Self::Unsupported)
    }

    pub const fn allows_text(self) -> bool {
        matches!(self, Self::Text)
    }

    pub const fn is_auto_photo(self) -> bool {
        matches!(self, Self::Image { auto_photo: true })
    }
}

/// Classifies whether a catalog file can be previewed in-app based on its
/// filename and known size bounds. The Go host still validates magic bytes,
/// pixel dimensions, GIF frame budgets, and UTF-8 text strictly on read.
pub fn file_preview_capability(name: &str, expected_size: Option<u64>) -> PreviewCapability {
    let ext = Path::new(name)
        .extension()
        .and_then(|value| value.to_str())
        .map(str::to_ascii_lowercase);
    match ext.as_deref() {
        Some("png" | "jpg" | "jpeg" | "webp") => {
            if expected_size.is_some_and(|size| size == 0 || size > MAX_PREVIEW_STILL_IMAGE_BYTES) {
                return PreviewCapability::Unsupported;
            }
            let auto_photo =
                expected_size.is_some_and(|size| size > 0 && size <= AUTO_PREVIEW_PHOTO_BYTES);
            PreviewCapability::Image { auto_photo }
        }
        Some("gif") => {
            if expected_size.is_some_and(|size| size == 0 || size > MAX_PREVIEW_GIF_BYTES) {
                return PreviewCapability::Unsupported;
            }
            PreviewCapability::Image { auto_photo: false }
        }
        Some(ext) if is_previewable_text_extension(ext) => PreviewCapability::Text,
        _ if is_known_text_filename(name) => PreviewCapability::Text,
        _ => PreviewCapability::Unsupported,
    }
}

pub fn can_preview_entry(entry: &ReceiveEntry) -> bool {
    entry.kind == ReceiveEntryKind::File
        && file_preview_capability(&entry.name, entry.size).is_supported()
}

fn is_previewable_text_extension(ext: &str) -> bool {
    matches!(
        ext,
        "txt"
            | "md"
            | "markdown"
            | "log"
            | "json"
            | "jsonl"
            | "yaml"
            | "yml"
            | "toml"
            | "xml"
            | "csv"
            | "tsv"
            | "ini"
            | "cfg"
            | "conf"
            | "env"
            | "properties"
            | "rs"
            | "go"
            | "ts"
            | "tsx"
            | "js"
            | "jsx"
            | "mjs"
            | "cjs"
            | "py"
            | "rb"
            | "java"
            | "kt"
            | "swift"
            | "c"
            | "cc"
            | "cpp"
            | "cxx"
            | "h"
            | "hpp"
            | "cs"
            | "php"
            | "sh"
            | "bash"
            | "zsh"
            | "ps1"
            | "bat"
            | "cmd"
            | "sql"
            | "html"
            | "htm"
            | "css"
            | "scss"
            | "less"
            | "vue"
            | "svelte"
            | "graphql"
            | "proto"
            | "makefile"
            | "cmake"
            | "dockerfile"
            | "gitignore"
            | "gitattributes"
            | "editorconfig"
    )
}

fn is_known_text_filename(name: &str) -> bool {
    let base = Path::new(name)
        .file_name()
        .and_then(|value| value.to_str())
        .unwrap_or(name);
    matches!(
        base.to_ascii_lowercase().as_str(),
        "readme"
            | "license"
            | "licence"
            | "copying"
            | "changelog"
            | "makefile"
            | "dockerfile"
            | "justfile"
            | "procfile"
            | ".gitignore"
            | ".gitattributes"
            | ".editorconfig"
            | ".env"
    )
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SanitizedPreviewText {
    pub text: String,
    pub line_count: usize,
}

/// Prepares validated UTF-8 preview text for safe, responsive GPUI rendering.
/// Normalizes line endings, expands tabs, strips unsafe control/BiDi characters,
/// and soft-breaks ultra-long single lines (such as minified JSON/JS) so text
/// shaping never stalls the UI thread.
pub fn sanitize_preview_text(raw: &str) -> SanitizedPreviewText {
    let mut out = String::with_capacity(raw.len().min(MAX_RENDERED_TEXT_BYTES));
    let mut col = 0_usize;
    let mut lines = usize::from(!raw.is_empty());
    let mut chars = raw.chars().peekable();

    while let Some(ch) = chars.next() {
        if out.len() >= MAX_RENDERED_TEXT_BYTES {
            break;
        }
        match ch {
            '\r' => {
                if chars.peek() == Some(&'\n') {
                    let _ = chars.next();
                }
                out.push('\n');
                col = 0;
                lines += 1;
            }
            '\n' => {
                out.push('\n');
                col = 0;
                lines += 1;
            }
            '\t' => {
                for _ in 0..4 {
                    if col >= MAX_DISPLAY_LINE_CHARS {
                        out.push('\n');
                        col = 0;
                        lines += 1;
                    }
                    out.push(' ');
                    col += 1;
                }
            }
            c if c.is_control()
                || matches!(
                    c,
                    '\u{061C}'
                        | '\u{200E}'..='\u{200F}'
                        | '\u{2028}'..='\u{202E}'
                        | '\u{2066}'..='\u{2069}'
                ) => {}
            c => {
                if col >= MAX_DISPLAY_LINE_CHARS {
                    out.push('\n');
                    col = 0;
                    lines += 1;
                }
                out.push(c);
                col += 1;
            }
        }
    }

    SanitizedPreviewText {
        text: out,
        line_count: lines,
    }
}

/// Normalizes line endings and strips unsafe control/BiDi characters for clipboard
/// copy without inserting artificial soft-wraps or expanding tabs.
pub fn sanitize_copy_text(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len().min(MAX_RENDERED_TEXT_BYTES));
    let mut chars = raw.chars().peekable();
    while let Some(ch) = chars.next() {
        if out.len() >= MAX_RENDERED_TEXT_BYTES {
            break;
        }
        match ch {
            '\r' => {
                if chars.peek() == Some(&'\n') {
                    let _ = chars.next();
                }
                out.push('\n');
            }
            '\n' | '\t' => out.push(ch),
            c if c.is_control()
                || matches!(
                    c,
                    '\u{061C}'
                        | '\u{200E}'..='\u{200F}'
                        | '\u{2028}'..='\u{202E}'
                        | '\u{2066}'..='\u{2069}'
                ) => {}
            c => out.push(c),
        }
    }
    out
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct PreviewPosition {
    pub index: usize,
    pub total: usize,
}

/// Finds the active entry's position among previewable entries on the current page.
pub fn preview_position(entries: &[ReceiveEntry], file_id: &str) -> Option<PreviewPosition> {
    let mut index = None;
    let mut total = 0_usize;
    for entry in entries {
        if can_preview_entry(entry) {
            if entry.node_id == file_id {
                index = Some(total);
            }
            total += 1;
        }
    }
    index.map(|idx| PreviewPosition { index: idx, total })
}

/// Returns the adjacent previewable entry on the current page (`delta = -1` or `+1`).
pub fn adjacent_preview_entry<'a>(
    entries: &'a [ReceiveEntry],
    file_id: &str,
    delta: isize,
) -> Option<&'a ReceiveEntry> {
    let previewable: Vec<&ReceiveEntry> = entries
        .iter()
        .filter(|entry| can_preview_entry(entry))
        .collect();
    let current = previewable
        .iter()
        .position(|entry| entry.node_id == file_id)?;
    let target = current.checked_add_signed(delta)?;
    previewable.get(target).copied()
}

pub const fn oriented_dimensions_match(
    decoded_w: u32,
    decoded_h: u32,
    header_w: u32,
    header_h: u32,
) -> bool {
    (decoded_w == header_w && decoded_h == header_h)
        || (decoded_w == header_h && decoded_h == header_w)
}

/// Validates WebP RIFF container and bitstream frame dimensions before passing
/// untrusted bytes to GPUI/`image-webp`.
///
/// `image-webp 0.2.4` decodes `VP8 ` keyframes (allocating full YUV frame
/// buffers up to 384+ MiB for `16383x16383`) before checking that bitstream
/// dimensions match `VP8X`, and `image 0.25.10` does not forward `Limits` into
/// the WebP decoder. Verifying the complete in-memory payload here isolates
/// that decoder bug and closes any sniff-vs-stream mismatch across range reads.
///
/// # Errors
/// Returns a static diagnostic reason when the WebP container is malformed,
/// animated, oversized, or disagrees with its bitstream or host header dimensions.
pub fn validate_webp_payload_dimensions(
    bytes: &[u8],
    expected_w: u32,
    expected_h: u32,
) -> Result<(), &'static str> {
    if bytes.len() as u64 > MAX_PREVIEW_STILL_IMAGE_BYTES {
        return Err("payload_exceeds_limit");
    }
    if bytes.len() < WEBP_RIFF_HEADER_BYTES + WEBP_CHUNK_HEADER_BYTES
        || bytes.get(0..4) != Some(b"RIFF")
        || bytes.get(8..12) != Some(b"WEBP")
    {
        return Err("invalid_riff_header");
    }
    let declared = u64::from(read_u32_le(bytes, 4).ok_or("invalid_riff_header")?) + 8;
    if declared != bytes.len() as u64 {
        return Err("riff_length_mismatch");
    }

    let scan = scan_webp_chunks(bytes)?;
    let (bw, bh) = scan.bitstream.ok_or("missing_bitstream_chunk")?;
    if let Some((cw, ch)) = scan.canvas
        && (cw != bw || ch != bh)
    {
        return Err("vp8x_bitstream_dimension_mismatch");
    }
    if bw != expected_w || bh != expected_h {
        return Err("header_bitstream_dimension_mismatch");
    }
    Ok(())
}

#[derive(Default)]
struct WebpChunkScan {
    canvas: Option<(u32, u32)>,
    bitstream: Option<(u32, u32)>,
}

fn scan_webp_chunks(bytes: &[u8]) -> Result<WebpChunkScan, &'static str> {
    let mut scan = WebpChunkScan::default();
    let mut offset = WEBP_RIFF_HEADER_BYTES;

    while offset < bytes.len() {
        let Some(chunk_type) = bytes.get(offset..offset + 4) else {
            return Err("truncated_chunk_header");
        };
        let chunk_len_u32 = read_u32_le(bytes, offset + 4).ok_or("truncated_chunk_header")?;
        let chunk_len = usize::try_from(chunk_len_u32).map_err(|_| "chunk_overflow")?;
        let payload = offset
            .checked_add(WEBP_CHUNK_HEADER_BYTES)
            .ok_or("chunk_overflow")?;
        let payload_end = payload.checked_add(chunk_len).ok_or("chunk_overflow")?;
        if payload_end > bytes.len() {
            return Err("chunk_out_of_bounds");
        }

        inspect_webp_chunk(&mut scan, offset, chunk_type, &bytes[payload..payload_end])?;

        let padded_end = payload_end
            .checked_add(chunk_len & 1)
            .ok_or("chunk_overflow")?;
        if padded_end >= bytes.len() {
            break;
        }
        offset = padded_end;
    }

    Ok(scan)
}

fn inspect_webp_chunk(
    scan: &mut WebpChunkScan,
    offset: usize,
    chunk_type: &[u8],
    payload: &[u8],
) -> Result<(), &'static str> {
    match chunk_type {
        b"ANIM" | b"ANMF" => Err("animated_webp_chunk"),
        b"VP8X" => {
            if offset != WEBP_RIFF_HEADER_BYTES || scan.canvas.is_some() {
                return Err("unexpected_vp8x_chunk");
            }
            scan.canvas = Some(parse_vp8x_dimensions(payload)?);
            Ok(())
        }
        b"VP8 " => {
            if scan.bitstream.is_some() {
                return Err("duplicate_bitstream_chunk");
            }
            scan.bitstream = Some(parse_vp8_dimensions(payload)?);
            Ok(())
        }
        b"VP8L" => {
            if scan.bitstream.is_some() {
                return Err("duplicate_bitstream_chunk");
            }
            scan.bitstream = Some(parse_vp8l_dimensions(payload)?);
            Ok(())
        }
        _ if offset == WEBP_RIFF_HEADER_BYTES => Err("unexpected_initial_chunk"),
        _ => Ok(()),
    }
}

fn parse_vp8x_dimensions(payload: &[u8]) -> Result<(u32, u32), &'static str> {
    if payload.len() < WEBP_VP8X_MIN_PAYLOAD {
        return Err("truncated_vp8x_chunk");
    }
    if (payload[0] & WEBP_VP8X_ANIM_FLAG) != 0 {
        return Err("animated_webp_flag");
    }
    let w = read_u24_le(payload, 4).ok_or("truncated_vp8x_chunk")? + 1;
    let h = read_u24_le(payload, 7).ok_or("truncated_vp8x_chunk")? + 1;
    if !check_still_image_dimensions(w, h) {
        return Err("vp8x_dimensions_exceed_limit");
    }
    Ok((w, h))
}

fn parse_vp8_dimensions(payload: &[u8]) -> Result<(u32, u32), &'static str> {
    if payload.len() < WEBP_VP8_MIN_PAYLOAD {
        return Err("truncated_vp8_header");
    }
    if (payload[0] & WEBP_VP8_KEYFRAME_MASK) != 0 {
        return Err("vp8_not_keyframe");
    }
    if payload.get(3..6) != Some(&WEBP_VP8_MAGIC) {
        return Err("vp8_invalid_magic");
    }
    let w = u32::from(read_u16_le(payload, 6).ok_or("truncated_vp8_header")? & WEBP_VP8_DIM_MASK);
    let h = u32::from(read_u16_le(payload, 8).ok_or("truncated_vp8_header")? & WEBP_VP8_DIM_MASK);
    if !check_still_image_dimensions(w, h) {
        return Err("vp8_dimensions_exceed_limit");
    }
    Ok((w, h))
}

fn parse_vp8l_dimensions(payload: &[u8]) -> Result<(u32, u32), &'static str> {
    if payload.len() < WEBP_VP8L_MIN_PAYLOAD {
        return Err("truncated_vp8l_header");
    }
    if payload[0] != WEBP_VP8L_SIGNATURE {
        return Err("vp8l_invalid_signature");
    }
    let bits = read_u32_le(payload, 1).ok_or("truncated_vp8l_header")?;
    if (bits >> WEBP_VP8L_VERSION_SHIFT) != 0 {
        return Err("vp8l_invalid_version");
    }
    let w = (bits & WEBP_VP8L_DIM_MASK) + 1;
    let h = ((bits >> 14) & WEBP_VP8L_DIM_MASK) + 1;
    if !check_still_image_dimensions(w, h) {
        return Err("vp8l_dimensions_exceed_limit");
    }
    Ok((w, h))
}

fn check_still_image_dimensions(width: u32, height: u32) -> bool {
    width > 0
        && height > 0
        && width <= MAX_PREVIEW_IMAGE_DIMENSION
        && height <= MAX_PREVIEW_IMAGE_DIMENSION
        && u64::from(width) * u64::from(height) * 4 <= MAX_PREVIEW_IMAGE_DECODED_BYTES
}

fn read_u16_le(bytes: &[u8], offset: usize) -> Option<u16> {
    let slice: [u8; 2] = bytes.get(offset..offset + 2)?.try_into().ok()?;
    Some(u16::from_le_bytes(slice))
}

fn read_u24_le(bytes: &[u8], offset: usize) -> Option<u32> {
    let slice = bytes.get(offset..offset + 3)?;
    Some(u32::from(slice[0]) | (u32::from(slice[1]) << 8) | (u32::from(slice[2]) << 16))
}

fn read_u32_le(bytes: &[u8], offset: usize) -> Option<u32> {
    let slice: [u8; 4] = bytes.get(offset..offset + 4)?.try_into().ok()?;
    Some(u32::from_le_bytes(slice))
}
