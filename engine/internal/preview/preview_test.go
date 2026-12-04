package preview

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

func buildMinimalPNG(width, height uint32, extraChunks ...struct {
	kind string
	body []byte
}) []byte {
	var buf bytes.Buffer
	buf.Write(pngSignature)
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8
	ihdr[9] = 6
	writePNGChunk(&buf, "IHDR", ihdr[:])
	for _, c := range extraChunks {
		writePNGChunk(&buf, c.kind, c.body)
	}
	writePNGChunk(&buf, "IDAT", []byte{0x08, 0xd7, 0x63, 0x00, 0x00})
	writePNGChunk(&buf, "IEND", nil)
	return buf.Bytes()
}

func writePNGChunk(buf *bytes.Buffer, kind string, body []byte) {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(body)))
	buf.Write(lenBuf[:])
	buf.WriteString(kind)
	buf.Write(body)
	buf.Write([]byte{0, 0, 0, 0}) // CRC ignored by bounded sniff
}

func buildMinimalJPEG(width, height uint16, appPayloadLen int) []byte {
	var buf bytes.Buffer
	buf.Write(jpegStart)
	if appPayloadLen > 0 {
		remaining := appPayloadLen
		for remaining > 0 {
			chunk := min(remaining, 32*1024)
			buf.Write([]byte{0xff, 0xe1})
			var l [2]byte
			binary.BigEndian.PutUint16(l[:], uint16(chunk+2))
			buf.Write(l[:])
			buf.Write(bytes.Repeat([]byte{'X'}, chunk))
			remaining -= chunk
		}
	}
	// SOF0 marker
	buf.Write([]byte{0xff, 0xc0})
	var sofLen [2]byte
	binary.BigEndian.PutUint16(sofLen[:], 11)
	buf.Write(sofLen[:])
	buf.WriteByte(8) // precision
	var dims [4]byte
	binary.BigEndian.PutUint16(dims[0:2], height)
	binary.BigEndian.PutUint16(dims[2:4], width)
	buf.Write(dims[:])
	buf.Write([]byte{1, 1, 0x11, 0})
	buf.Write([]byte{0xff, 0xd9})
	return buf.Bytes()
}

func buildMinimalWebP(width, height uint32, animated bool) []byte {
	var payload bytes.Buffer
	payload.WriteString("WEBP")
	if animated {
		payload.WriteString("VP8X")
		var chunkLen [4]byte
		binary.LittleEndian.PutUint32(chunkLen[:], 10)
		payload.Write(chunkLen[:])
		var body [10]byte
		body[0] = 0x02 // animation bit
		body[4] = byte(width - 1)
		body[5] = byte((width - 1) >> 8)
		body[6] = byte((width - 1) >> 16)
		body[7] = byte(height - 1)
		body[8] = byte((height - 1) >> 8)
		body[9] = byte((height - 1) >> 16)
		payload.Write(body[:])
	} else {
		payload.WriteString("VP8L")
		var chunkLen [4]byte
		binary.LittleEndian.PutUint32(chunkLen[:], 10)
		payload.Write(chunkLen[:])
		payload.WriteByte(0x2f)
		bits := (width - 1) | ((height - 1) << 14)
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], bits)
		payload.Write(b[:])
		payload.Write([]byte{0, 0, 0, 0, 0})
	}
	var out bytes.Buffer
	out.WriteString("RIFF")
	var riffLen [4]byte
	binary.LittleEndian.PutUint32(riffLen[:], uint32(payload.Len()))
	out.Write(riffLen[:])
	out.Write(payload.Bytes())
	return out.Bytes()
}

func buildMinimalGIF(width, height uint16, frameCount int) []byte {
	var buf bytes.Buffer
	buf.WriteString("GIF89a")
	var dims [4]byte
	binary.LittleEndian.PutUint16(dims[0:2], width)
	binary.LittleEndian.PutUint16(dims[2:4], height)
	buf.Write(dims[:])
	buf.Write([]byte{0x00, 0x00, 0x00}) // no GCT
	for range frameCount {
		buf.WriteByte(0x2c)
		var img [9]byte
		binary.LittleEndian.PutUint16(img[4:6], width)
		binary.LittleEndian.PutUint16(img[6:8], height)
		buf.Write(img[:])
		buf.WriteByte(0x02) // LZW min code size
		buf.Write([]byte{0x01, 0x00, 0x00})
	}
	buf.WriteByte(0x3b)
	return buf.Bytes()
}

func sliceReader(data []byte) WindowReader {
	return func(offset, maxLen uint64) ([]byte, error) {
		if offset >= uint64(len(data)) {
			return nil, nil
		}
		end := min(offset+maxLen, uint64(len(data)))
		return data[offset:end], nil
	}
}

func TestSniffPNGMultiWindowAndRejectsAPNGAndBomb(t *testing.T) {
	// PNG with 96 KiB metadata chunk before IDAT requires walking into a second window.
	largeMeta := buildMinimalPNG(800, 600, struct {
		kind string
		body []byte
	}{kind: "iCCP", body: bytes.Repeat([]byte{0x01}, 96*1024)})
	firstWin := largeMeta[:HeaderWindowBytes]
	header, matched, err := SniffImageHeader(firstWin, uint64(len(largeMeta)), sliceReader(largeMeta))
	if err != nil || !matched || header.MIMEType != "image/png" || header.Width != 800 || header.Height != 600 {
		t.Fatalf("expected valid multi-window PNG, got (%+v, matched=%v, err=%v)", header, matched, err)
	}

	apng := buildMinimalPNG(64, 64, struct {
		kind string
		body []byte
	}{kind: "acTL", body: make([]byte, 8)})
	if _, _, err := SniffImageHeader(apng, uint64(len(apng)), nil); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("expected APNG ErrUnsupportedFormat, got %v", err)
	}

	// Pixel bomb: 12000x12000x4 = 576 MiB > 128 MiB cap.
	bomb := buildMinimalPNG(12_000, 12_000)
	if _, _, err := SniffImageHeader(bomb, uint64(len(bomb)), nil); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected PNG pixel bomb ErrTooLarge, got %v", err)
	}
}

func TestSniffJPEGMultiWindowEXIFAndWebP(t *testing.T) {
	// Camera JPEG with 150 KiB EXIF/XMP metadata before SOF0.
	jpeg := buildMinimalJPEG(4032, 3024, 150*1024)
	header, matched, err := SniffImageHeader(jpeg[:HeaderWindowBytes], uint64(len(jpeg)), sliceReader(jpeg))
	if err != nil || !matched || header.MIMEType != "image/jpeg" || header.Width != 4032 || header.Height != 3024 {
		t.Fatalf("expected valid multi-window JPEG, got (%+v, matched=%v, err=%v)", header, matched, err)
	}
	// 4032 * 3024 * 4 = ~48.8 MiB > 32 MiB auto-photo decoded cap -> deferred for auto mode!
	if err := RequireAutoPhoto(header, uint64(len(jpeg))); !errors.Is(err, ErrAutoDeferred) {
		t.Fatalf("expected large camera JPEG to defer auto-photo, got %v", err)
	}

	webp := buildMinimalWebP(1280, 720, false)
	header, matched, err = SniffImageHeader(webp, uint64(len(webp)), nil)
	if err != nil || !matched || header.MIMEType != "image/webp" || header.Width != 1280 || header.Height != 720 {
		t.Fatalf("expected valid still WebP, got (%+v, matched=%v, err=%v)", header, matched, err)
	}
	if err := RequireAutoPhoto(header, uint64(len(webp))); err != nil {
		t.Fatalf("expected small still WebP eligible for auto-photo, got %v", err)
	}

	animWebP := buildMinimalWebP(320, 240, true)
	if _, _, err := SniffImageHeader(animWebP, uint64(len(animWebP)), nil); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("expected animated WebP ErrUnsupportedFormat, got %v", err)
	}
}

func TestGifValidationDefeatsFrameBomb(t *testing.T) {
	okGif := buildMinimalGIF(256, 256, 10)
	header, matched, err := SniffImageHeader(okGif, uint64(len(okGif)), nil)
	if err != nil || !matched || header.MIMEType != "image/gif" {
		t.Fatalf("expected valid GIF header, got (%+v, matched=%v, err=%v)", header, matched, err)
	}
	if err := ValidateGifPayload(okGif, header); err != nil {
		t.Fatalf("expected small animated GIF valid, got %v", err)
	}
	// GIFs never auto-preview.
	if err := RequireAutoPhoto(header, uint64(len(okGif))); !errors.Is(err, ErrAutoDeferred) {
		t.Fatalf("expected GIF auto-photo deferral, got %v", err)
	}

	// Adversarial frame bomb: 2000x2000 single frame (16 MiB <= 64 MiB), but 10 frames = 160 MiB > 64 MiB!
	bombGif := buildMinimalGIF(2000, 2000, 10)
	bombHeader, matched, err := SniffImageHeader(bombGif, uint64(len(bombGif)), nil)
	if err != nil || !matched {
		t.Fatalf("expected bomb GIF header pass before payload check, got (%+v, %v, %v)", bombHeader, matched, err)
	}
	if err := ValidateGifPayload(bombGif, bombHeader); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected GIF frame bomb ErrTooLarge, got %v", err)
	}
}

func TestValidateTextHandlesTruncatedMultibyteUTF8AndRejectsBinary(t *testing.T) {
	// Empty file is valid empty text.
	empty, err := ValidateText(nil, 0)
	if err != nil || empty.Truncated || len(empty.Bytes) != 0 {
		t.Fatalf("unexpected empty text result: %+v, err=%v", empty, err)
	}

	// Cut right in the middle of a 3-byte Chinese character when truncated.
	chinese := append(append([]byte(nil), utf8BOM...), []byte(strings.Repeat("中文日志", 10))...)
	cut := chinese[:len(chinese)-1] // leaves 2 of 3 bytes of '志'
	res, err := ValidateText(cut, uint64(len(chinese)+100))
	if err != nil {
		t.Fatalf("truncated CJK UTF-8 should trim incomplete trailing rune, got err=%v", err)
	}
	if !res.Truncated || !strings.HasSuffix(string(res.Bytes), "中文日") {
		t.Fatalf("unexpected trimmed CJK result: truncated=%v text=%q", res.Truncated, string(res.Bytes))
	}

	// Full (non-truncated) invalid UTF-8 must still be rejected.
	if _, err := ValidateText(cut, uint64(len(cut))); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("expected non-truncated invalid UTF-8 to fail, got %v", err)
	}

	// Binary NUL byte must be rejected.
	if _, err := ValidateText([]byte("hello\x00world"), 11); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("expected NUL binary payload to fail, got %v", err)
	}
}
