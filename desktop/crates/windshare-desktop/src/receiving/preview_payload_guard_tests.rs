use super::*;

fn build_webp(chunks: &[(&[u8; 4], &[u8], bool)]) -> Vec<u8> {
    let mut payload = Vec::new();
    payload.extend_from_slice(b"WEBP");
    for (fourcc, body, pad) in chunks {
        payload.extend_from_slice(*fourcc);
        let len = u32::try_from(body.len()).expect("test chunk fits u32");
        payload.extend_from_slice(&len.to_le_bytes());
        payload.extend_from_slice(body);
        if *pad && body.len() % 2 == 1 {
            payload.push(0);
        }
    }
    let mut out = Vec::with_capacity(8 + payload.len());
    out.extend_from_slice(b"RIFF");
    let riff_len = u32::try_from(payload.len()).expect("test RIFF fits u32");
    out.extend_from_slice(&riff_len.to_le_bytes());
    out.extend_from_slice(&payload);
    out
}

fn vp8x_body(width: u32, height: u32, flags: u8) -> [u8; 10] {
    let w = width - 1;
    let h = height - 1;
    [
        flags,
        0,
        0,
        0,
        (w & 0xff) as u8,
        ((w >> 8) & 0xff) as u8,
        ((w >> 16) & 0xff) as u8,
        (h & 0xff) as u8,
        ((h >> 8) & 0xff) as u8,
        ((h >> 16) & 0xff) as u8,
    ]
}

fn vp8_body(width: u16, height: u16, keyframe: bool, extra_len: usize) -> Vec<u8> {
    let mut body = vec![0u8; 10 + extra_len];
    if !keyframe {
        body[0] = 0x01;
    }
    body[3] = 0x9d;
    body[4] = 0x01;
    body[5] = 0x2a;
    body[6..8].copy_from_slice(&(width & 0x3fff).to_le_bytes());
    body[8..10].copy_from_slice(&(height & 0x3fff).to_le_bytes());
    body
}

fn vp8l_body(width: u32, height: u32) -> [u8; 10] {
    let mut body = [0u8; 10];
    body[0] = 0x2f;
    let bits = (width - 1) | ((height - 1) << 14);
    body[1..5].copy_from_slice(&bits.to_le_bytes());
    body
}

fn jpeg_sof(marker: u8, width: u16, height: u16) -> Vec<u8> {
    let mut out = vec![0xff, marker, 0x00, 0x0b, 0x08];
    out.extend_from_slice(&height.to_be_bytes());
    out.extend_from_slice(&width.to_be_bytes());
    out.extend_from_slice(&[0x01, 0x01, 0x11, 0x00]);
    out
}

fn jpeg_bomb_tail() -> Vec<u8> {
    vec![
        0xff, 0xc0, 0x00, 0x11, 0x08, 0xff, 0xff, 0xff, 0xff, 0x03, 0x01, 0x11, 0x00, 0x02, 0x11,
        0x00, 0x03, 0x11, 0x00, 0xff, 0xda, 0x00, 0x0c, 0x03, 0x01, 0x00, 0x02, 0x00, 0x03, 0x00,
        0x00, 0x3f, 0x00,
    ]
}

#[test]
fn validates_webp_payload_dimensions_and_rejects_crafted_vp8x_bombs() {
    // Crafted 48-byte VP8X(1x1, flags=0) + VP8 (16383x16383) bomb.
    let canvas_tiny = vp8x_body(1, 1, 0);
    let lossy_bomb = vp8_body(16383, 16383, true, 0);
    let crafted = build_webp(&[(b"VP8X", &canvas_tiny, true), (b"VP8 ", &lossy_bomb, true)]);
    assert_eq!(crafted.len(), 48);
    assert_eq!(
        validate_webp_payload_dimensions(&crafted, 1, 1),
        Err("vp8_dimensions_exceed_limit")
    );

    // Smaller inconsistent VP8X vs VP8 dimensions are still rejected.
    let canvas_small = vp8x_body(100, 100, 0);
    let lossy_medium = vp8_body(200, 200, true, 0);
    let mismatched = build_webp(&[
        (b"VP8X", &canvas_small, true),
        (b"VP8 ", &lossy_medium, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&mismatched, 100, 100),
        Err("vp8x_bitstream_dimension_mismatch")
    );

    // Header vs stream mismatch (e.g. TOCTOU across range reads) is rejected.
    let canvas_medium = vp8x_body(200, 200, 0);
    let valid_medium = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"VP8 ", &lossy_medium, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&valid_medium, 100, 100),
        Err("header_bitstream_dimension_mismatch")
    );

    // Trailing or leading ANIM/ANMF chunks with cleared anim flag are rejected.
    let dummy_anmf = [0u8; 24];
    let trailing_anmf = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"VP8 ", &lossy_medium, true),
        (b"ANMF", &dummy_anmf, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&trailing_anmf, 200, 200),
        Err("animated_webp_chunk")
    );

    // Mixed VP8 + VP8L bitstreams and VP8X without bitstream are rejected.
    let lossless_medium = vp8l_body(200, 200);
    let duplicate = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"VP8 ", &lossy_medium, true),
        (b"VP8L", &lossless_medium, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&duplicate, 200, 200),
        Err("duplicate_bitstream_chunk")
    );

    let vp8x_only = build_webp(&[(b"VP8X", &canvas_medium, true)]);
    assert_eq!(
        validate_webp_payload_dimensions(&vp8x_only, 200, 200),
        Err("missing_bitstream_chunk")
    );

    // Valid extended VP8X + ICCP + ALPH + VP8 + EXIF and unpadded odd-length final VP8 pass.
    let iccp = [0x01; 64];
    let alph = [0x02; 128];
    let exif = [0x03; 32];
    let valid_extended = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"ICCP", &iccp, true),
        (b"ALPH", &alph, true),
        (b"VP8 ", &lossy_medium, true),
        (b"EXIF", &exif, true),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&valid_extended, 200, 200),
        Ok(())
    );

    let lossy_odd = vp8_body(200, 200, true, 1);
    let odd_unpadded = build_webp(&[
        (b"VP8X", &canvas_medium, true),
        (b"VP8 ", &lossy_odd, false),
    ]);
    assert_eq!(
        validate_webp_payload_dimensions(&odd_unpadded, 200, 200),
        Ok(())
    );

    let simple_lossless = build_webp(&[(b"VP8L", &lossless_medium, true)]);
    assert_eq!(
        validate_webp_payload_dimensions(&simple_lossless, 200, 200),
        Ok(())
    );
}

#[test]
fn validates_jpeg_payload_dimensions_and_rejects_zune_differential_bombs() {
    let fake_1x1 = jpeg_sof(0xc0, 1, 1);
    let bomb_tail = jpeg_bomb_tail();

    // 1. Missing 0xFF prefix directly after SOI.
    let mut missing_prefix = vec![0xff, 0xd8];
    missing_prefix.extend_from_slice(&fake_1x1[1..]);
    missing_prefix.extend_from_slice(&bomb_tail);
    assert_eq!(
        validate_jpeg_payload_dimensions(&missing_prefix, 1, 1),
        Err("jpeg_missing_marker_prefix")
    );

    // 2. 0xFF 0x00 byte-stuffing ahead of SOF.
    let mut stuffed = vec![0xff, 0xd8, 0xff, 0x00];
    let stuffed_len = u16::try_from(2 + bomb_tail.len()).expect("fits u16");
    stuffed.extend_from_slice(&stuffed_len.to_be_bytes());
    stuffed.extend_from_slice(&bomb_tail);
    stuffed.extend_from_slice(&fake_1x1);
    assert_eq!(
        validate_jpeg_payload_dimensions(&stuffed, 1, 1),
        Err("jpeg_unexpected_marker_before_sof")
    );

    // 3. Duplicate SOI, TEM, and RST0..7 before SOF.
    for marker in [0xd8_u8, 0x01, 0xd0, 0xd7] {
        let mut bad = vec![0xff, 0xd8, 0xff, marker];
        if marker == 0xd8 {
            bad.extend_from_slice(&[0x00, 0x02]);
        }
        bad.extend_from_slice(&fake_1x1);
        assert_eq!(
            validate_jpeg_payload_dimensions(&bad, 1, 1),
            Err("jpeg_unexpected_marker_before_sof")
        );
    }

    // 4. APP0 length == 6 triggers zune-jpeg 0.5.15's 1-byte over-read bug.
    let mut app0_len6 = vec![0xff, 0xd8, 0xff, 0xe0, 0x00, 0x06, 0, 0, 0, 0];
    app0_len6.extend_from_slice(&fake_1x1);
    app0_len6.extend_from_slice(&bomb_tail);
    assert_eq!(
        validate_jpeg_payload_dimensions(&app0_len6, 1, 1),
        Err("jpeg_ambiguous_app0_length")
    );

    // 5. Unsupported SOF3 (0xC3) is skipped as UNKNOWN by zune-jpeg 0.5.15.
    let mut sof3_mask = vec![0xff, 0xd8];
    sof3_mask.extend_from_slice(&jpeg_sof(0xc3, 1, 1));
    sof3_mask.extend_from_slice(&bomb_tail);
    assert_eq!(
        validate_jpeg_payload_dimensions(&sof3_mask, 1, 1),
        Err("jpeg_unsupported_sof_marker")
    );

    // 6. Header-vs-stream dimension mismatch (multi-window TOCTOU) is rejected.
    let mut valid_progressive = vec![
        0xff, 0xd8, 0xff, 0xff, 0xff, 0xe0, 0x00, 0x07, 0, 0, 0, 0, 0,
    ];
    valid_progressive.extend_from_slice(&jpeg_sof(0xc2, 640, 480));
    valid_progressive.extend_from_slice(&[0xff, 0xd9]);
    assert_eq!(
        validate_jpeg_payload_dimensions(&valid_progressive, 320, 240),
        Err("header_bitstream_dimension_mismatch")
    );
    assert_eq!(
        validate_jpeg_payload_dimensions(&valid_progressive, 640, 480),
        Ok(())
    );
}
