use super::preview_model::{
    MAX_PREVIEW_IMAGE_DECODED_BYTES, MAX_PREVIEW_IMAGE_DIMENSION, MAX_PREVIEW_STILL_IMAGE_BYTES,
};
use windshare_host::ReceivePreviewImageFormat;

#[cfg(test)]
#[path = "preview_payload_guard_tests.rs"]
mod tests;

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

const JPEG_SOI: [u8; 2] = [0xff, 0xd8];
const JPEG_MARKER_PREFIX: u8 = 0xff;
const JPEG_BYTE_STUFFING: u8 = 0x00;
const JPEG_MARKER_TEM: u8 = 0x01;
const JPEG_MARKER_RST0: u8 = 0xd0;
const JPEG_MARKER_RST7: u8 = 0xd7;
const JPEG_MARKER_SOI: u8 = 0xd8;
const JPEG_MARKER_EOI: u8 = 0xd9;
const JPEG_MARKER_SOS: u8 = 0xda;
const JPEG_MARKER_APP0: u8 = 0xe0;
const JPEG_MIN_SEGMENT_LEN: usize = 2;
const JPEG_MIN_FRAME_LEN: usize = 8;
// zune-jpeg 0.5.15 reads 5 payload bytes whenever APP0 length > 5 (decoder.rs:580-589),
// over-reading by 1 byte when length == 6 (4 payload bytes) and swallowing the next
// marker's 0xFF prefix.
const ZUNE_JPEG_OVERREAD_APP0_LEN: usize = 6;

/// Verifies untrusted still-image payloads before handing them to GPUI/`image`.
///
/// GPUI's `Image::to_image_data` invokes `ImageReader::into_decoder()` and
/// `DynamicImage::from_decoder()` without enforcing decoded-memory caps, and
/// upstream decoders (`image-webp 0.2.4`, `zune-jpeg 0.5.15`) have parser quirks
/// that can allocate hundreds of MiB to 12 GiB before post-decode checks run.
/// Validating the complete in-memory payload here also closes any sniff-vs-stream
/// TOCTOU across remote range reads.
///
/// # Errors
/// Returns a static diagnostic reason when the container/bitstream is malformed,
/// unsupported, exceeds decoded-memory caps, or disagrees with host header dimensions.
pub fn validate_image_payload_before_decode(
    format: ReceivePreviewImageFormat,
    bytes: &[u8],
    expected_w: u32,
    expected_h: u32,
) -> Result<(), &'static str> {
    match format {
        ReceivePreviewImageFormat::Webp => {
            validate_webp_payload_dimensions(bytes, expected_w, expected_h)
        }
        ReceivePreviewImageFormat::Jpeg => {
            validate_jpeg_payload_dimensions(bytes, expected_w, expected_h)
        }
        ReceivePreviewImageFormat::Png | ReceivePreviewImageFormat::Gif => Ok(()),
    }
}

/// Validates WebP RIFF container and bitstream frame dimensions before passing
/// untrusted bytes to GPUI/`image-webp`.
///
/// `image-webp 0.2.4` decodes `VP8 ` keyframes (allocating full YUV frame
/// buffers up to 384+ MiB for `16383x16383`) before checking that bitstream
/// dimensions match `VP8X`, and `image 0.25.10` does not forward `Limits` into
/// the WebP decoder.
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

/// Validates JPEG segment framing and `SOF0..2` dimensions before passing
/// untrusted bytes to GPUI/`zune-jpeg`.
///
/// `image 0.25.10` runs `zune-jpeg 0.5.15` in non-strict mode without `max_width`,
/// `max_height`, or `max_alloc` enforcement under GPUI's `into_decoder()` path.
/// Without strict framing validation here, extraneous non-`0xFF` bytes, `0xFF 0x00`
/// stuffing, `RST`/`TEM` markers, `SOF3..15` markers skipped as `UNKNOWN`, or
/// `APP0` segments of length 6 can desync `zune-jpeg` onto a trailing `65535x65535`
/// `SOF0` and trigger a 12 GiB allocation before post-decode checks execute.
///
/// # Errors
/// Returns a static diagnostic reason when the JPEG header stream is malformed,
/// uses an unsupported `SOF` or ambiguous `APP0` length, exceeds preview limits,
/// or disagrees with host header dimensions.
pub fn validate_jpeg_payload_dimensions(
    bytes: &[u8],
    expected_w: u32,
    expected_h: u32,
) -> Result<(), &'static str> {
    if bytes.len() as u64 > MAX_PREVIEW_STILL_IMAGE_BYTES {
        return Err("payload_exceeds_limit");
    }
    if bytes.get(0..2) != Some(&JPEG_SOI) {
        return Err("invalid_jpeg_soi");
    }

    let (width, height) = scan_jpeg_frame_dimensions(bytes)?;
    if width != expected_w || height != expected_h {
        return Err("header_bitstream_dimension_mismatch");
    }
    Ok(())
}

fn scan_jpeg_frame_dimensions(bytes: &[u8]) -> Result<(u32, u32), &'static str> {
    let mut offset = JPEG_SOI.len();

    while offset < bytes.len() {
        let mut marker_pos = offset;
        while bytes.get(marker_pos) == Some(&JPEG_MARKER_PREFIX) {
            marker_pos += 1;
        }
        if marker_pos == offset {
            return Err("jpeg_missing_marker_prefix");
        }
        let Some(&marker) = bytes.get(marker_pos) else {
            return Err("jpeg_truncated_marker");
        };
        let body_pos = marker_pos + 1;
        let kind = classify_jpeg_marker(marker)?;

        let seg_len =
            usize::from(read_u16_be(bytes, body_pos).ok_or("jpeg_truncated_segment_length")?);
        if seg_len < JPEG_MIN_SEGMENT_LEN {
            return Err("jpeg_invalid_segment_length");
        }
        let next_offset = body_pos
            .checked_add(seg_len)
            .ok_or("jpeg_segment_overflow")?;
        if next_offset > bytes.len() {
            return Err("jpeg_segment_out_of_bounds");
        }
        if marker == JPEG_MARKER_APP0 && seg_len == ZUNE_JPEG_OVERREAD_APP0_LEN {
            return Err("jpeg_ambiguous_app0_length");
        }

        match kind {
            JpegMarkerKind::SupportedFrame => {
                return parse_jpeg_sof_dimensions(&bytes[body_pos..next_offset]);
            }
            JpegMarkerKind::Segment => offset = next_offset,
        }
    }

    Err("jpeg_ended_before_sof")
}

#[derive(Clone, Copy)]
enum JpegMarkerKind {
    SupportedFrame,
    Segment,
}

const fn classify_jpeg_marker(marker: u8) -> Result<JpegMarkerKind, &'static str> {
    match marker {
        JPEG_MARKER_EOI | JPEG_MARKER_SOS => Err("jpeg_ended_before_sof"),
        JPEG_BYTE_STUFFING
        | JPEG_MARKER_SOI
        | JPEG_MARKER_TEM
        | JPEG_MARKER_RST0..=JPEG_MARKER_RST7 => Err("jpeg_unexpected_marker_before_sof"),
        // zune-jpeg 0.5.15 only recognizes SOF0..2 as Marker::SOF; SOF3..15 fall
        // into Marker::UNKNOWN and are skipped without setting seen_sof, which
        // lets a crafted unsupported SOF mask a trailing oversized SOF0.
        0xc0..=0xc2 => Ok(JpegMarkerKind::SupportedFrame),
        0xc3 | 0xc5..=0xc7 | 0xc9..=0xcb | 0xcd..=0xcf => Err("jpeg_unsupported_sof_marker"),
        _ => Ok(JpegMarkerKind::Segment),
    }
}

fn parse_jpeg_sof_dimensions(segment: &[u8]) -> Result<(u32, u32), &'static str> {
    if segment.len() < JPEG_MIN_FRAME_LEN {
        return Err("jpeg_truncated_sof");
    }
    let height = u32::from(read_u16_be(segment, 3).ok_or("jpeg_truncated_sof")?);
    let width = u32::from(read_u16_be(segment, 5).ok_or("jpeg_truncated_sof")?);
    if !check_still_image_dimensions(width, height) {
        return Err("jpeg_dimensions_exceed_limit");
    }
    Ok((width, height))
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

const fn check_still_image_dimensions(width: u32, height: u32) -> bool {
    width > 0
        && height > 0
        && width <= MAX_PREVIEW_IMAGE_DIMENSION
        && height <= MAX_PREVIEW_IMAGE_DIMENSION
        && (width as u64) * (height as u64) * 4 <= MAX_PREVIEW_IMAGE_DECODED_BYTES
}

fn read_u16_be(bytes: &[u8], offset: usize) -> Option<u16> {
    let slice: [u8; 2] = bytes.get(offset..offset + 2)?.try_into().ok()?;
    Some(u16::from_be_bytes(slice))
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
