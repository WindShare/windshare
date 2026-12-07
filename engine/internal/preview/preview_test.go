package preview

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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

func TestSniffJPEGRejectsMalformedMarkersAndPreservesFillBytes(t *testing.T) {
	realBombSOFAndSOS := []byte{
		0xff, 0xc0, 0x00, 0x11, 0x08, 0xff, 0xff, 0xff, 0xff,
		0x03, 0x01, 0x11, 0x00, 0x02, 0x11, 0x00, 0x03, 0x11, 0x00,
		0xff, 0xda, 0x00, 0x0c, 0x03, 0x01, 0x00, 0x02, 0x00, 0x03, 0x00, 0x00, 0x3f, 0x00,
	}
	fake1x1SOF := []byte{0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x01, 0x00, 0x01, 0x01, 0x01, 0x11, 0x00}

	// 1. Missing 0xFF prefix directly after SOI (47-byte crafted 1x1-vs-65535x65535 bomb).
	missingPrefix := append(append([]byte{0xff, 0xd8}, fake1x1SOF[1:]...), realBombSOFAndSOS...)
	if len(missingPrefix) != 47 {
		t.Fatalf("expected 47-byte missing-prefix JPEG bomb fixture, got %d", len(missingPrefix))
	}
	if _, matched, err := SniffImageHeader(missingPrefix, uint64(len(missingPrefix)), nil); !matched || !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected missing 0xFF prefix JPEG ErrCorrupt, got matched=%v err=%v", matched, err)
	}

	// 2. Missing 0xFF prefix after a valid APP1 segment.
	afterApp1 := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0x00, 0x04, 'O', 'K'}, fake1x1SOF[1:]...)
	if _, _, err := SniffImageHeader(afterApp1, uint64(len(afterApp1)), nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected missing 0xFF prefix after APP1 ErrCorrupt, got %v", err)
	}

	// 3. 0xFF 0x00 byte-stuffing masquerading as a length-prefixed segment hiding the real SOF+SOS.
	stuffed := make([]byte, 0, 2+2+2+len(realBombSOFAndSOS)+len(fake1x1SOF))
	stuffed = append(stuffed, 0xff, 0xd8, 0xff, 0x00)
	var stuffedLen [2]byte
	binary.BigEndian.PutUint16(stuffedLen[:], uint16(2+len(realBombSOFAndSOS)))
	stuffed = append(stuffed, stuffedLen[:]...)
	stuffed = append(stuffed, realBombSOFAndSOS...)
	stuffed = append(stuffed, fake1x1SOF...)
	if _, _, err := SniffImageHeader(stuffed, uint64(len(stuffed)), nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected 0xFF 0x00 byte-stuffing marker ErrCorrupt, got %v", err)
	}

	// 4. Duplicate SOI (0xFF 0xD8), TEM (0xFF 0x01), and RST0..RST7 (0xFF 0xD0..0xD7) before SOF.
	for _, marker := range []byte{0xd8, 0x01, 0xd0, 0xd4, 0xd7} {
		var bad []byte
		if marker == 0xd8 {
			// Give duplicate SOI a valid-looking 2-byte length so the old scanner would have skipped it.
			bad = append([]byte{0xff, 0xd8, 0xff, 0xd8, 0x00, 0x02}, fake1x1SOF...)
		} else {
			bad = append([]byte{0xff, 0xd8, 0xff, marker}, fake1x1SOF...)
		}
		if _, _, err := SniffImageHeader(bad, uint64(len(bad)), nil); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("expected marker 0xFF%02X before SOF ErrCorrupt, got %v", marker, err)
		}
	}

	// 5. Truncated 2-byte SOI-only JPEG still fails cleanly as ErrCorrupt.
	if _, _, err := SniffImageHeader([]byte{0xff, 0xd8}, 2, nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected 2-byte SOI-only JPEG ErrCorrupt, got %v", err)
	}

	// 6. Valid multi-0xFF fill bytes straddling the 64 KiB window boundary and exact window-end segment stay accepted.
	for _, fillLen := range []int{0, 1, 8, 16} {
		var buf bytes.Buffer
		buf.Write(jpegStart)
		// End APP1 right at or just before HeaderWindowBytes so the fill bytes / SOF cross the boundary.
		// Offset before APP1 payload is 2 (SOI) + 2 (FF E1) + 2 (len) = 6; APP1 segLen = payload + 2.
		payloadLen := int(HeaderWindowBytes) - 6 - min(fillLen, 4)
		buf.Write([]byte{0xff, 0xe1})
		var appLen [2]byte
		binary.BigEndian.PutUint16(appLen[:], uint16(payloadLen+2))
		buf.Write(appLen[:])
		buf.Write(make([]byte, payloadLen))
		buf.Write(bytes.Repeat([]byte{0xff}, fillLen))
		buf.Write([]byte{0xff, 0xc0, 0x00, 0x0b, 0x08})
		var dims [4]byte
		binary.BigEndian.PutUint16(dims[0:2], 480)
		binary.BigEndian.PutUint16(dims[2:4], 640)
		buf.Write(dims[:])
		buf.Write([]byte{1, 1, 0x11, 0, 0xff, 0xd9})
		raw := buf.Bytes()

		header, matched, err := SniffImageHeader(raw[:HeaderWindowBytes], uint64(len(raw)), sliceReader(raw))
		if err != nil || !matched || header.Width != 640 || header.Height != 480 {
			t.Fatalf("fillLen=%d: expected valid JPEG across window boundary, got (%+v, matched=%v, err=%v)", fillLen, header, matched, err)
		}
	}
}

type webpTestChunk struct {
	fourCC string
	body   []byte
	noPad  bool
}

func buildWebP(chunks ...webpTestChunk) []byte {
	var payload bytes.Buffer
	payload.WriteString("WEBP")
	for _, chunk := range chunks {
		payload.WriteString(chunk.fourCC)
		var lenBuf [4]byte
		binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(chunk.body)))
		payload.Write(lenBuf[:])
		payload.Write(chunk.body)
		if !chunk.noPad && len(chunk.body)%2 == 1 {
			payload.WriteByte(0)
		}
	}
	var out bytes.Buffer
	out.WriteString("RIFF")
	var riffLen [4]byte
	binary.LittleEndian.PutUint32(riffLen[:], uint32(payload.Len()))
	out.Write(riffLen[:])
	out.Write(payload.Bytes())
	return out.Bytes()
}

func vp8xBody(width, height uint32, flags byte) []byte {
	var body [10]byte
	body[0] = flags
	body[4] = byte(width - 1)
	body[5] = byte((width - 1) >> 8)
	body[6] = byte((width - 1) >> 16)
	body[7] = byte(height - 1)
	body[8] = byte((height - 1) >> 8)
	body[9] = byte((height - 1) >> 16)
	return body[:]
}

func vp8Body(width, height uint16, keyframe bool, extraLen int) []byte {
	body := make([]byte, 10+extraLen)
	if !keyframe {
		body[0] = 0x01
	}
	body[3] = 0x9d
	body[4] = 0x01
	body[5] = 0x2a
	binary.LittleEndian.PutUint16(body[6:8], width&0x3fff)
	binary.LittleEndian.PutUint16(body[8:10], height&0x3fff)
	return body
}

func vp8lBody(width, height uint32) []byte {
	var body [10]byte
	body[0] = 0x2f
	bits := (width - 1) | ((height - 1) << 14)
	binary.LittleEndian.PutUint32(body[1:5], bits)
	return body[:]
}

func TestSniffWebPRejectsCraftedVP8XMismatchAndAnimation(t *testing.T) {
	// Crafted 48-byte VP8X(1x1, flags=0) + VP8 (16383x16383) bypasses naive VP8X-only sniffing.
	crafted := buildWebP(
		webpTestChunk{fourCC: "VP8X", body: vp8xBody(1, 1, 0)},
		webpTestChunk{fourCC: "VP8 ", body: vp8Body(16383, 16383, true, 0)},
	)
	if len(crafted) != 48 {
		t.Fatalf("expected 48-byte crafted WebP fixture, got %d bytes", len(crafted))
	}
	if _, matched, err := SniffImageHeader(crafted, uint64(len(crafted)), nil); !matched || !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected crafted VP8X/VP8 mismatch to fail with ErrCorrupt, got matched=%v err=%v", matched, err)
	}

	// Mismatched VP8X vs VP8L dimensions must also be rejected.
	mismatchLossless := buildWebP(
		webpTestChunk{fourCC: "VP8X", body: vp8xBody(64, 64, 0)},
		webpTestChunk{fourCC: "VP8L", body: vp8lBody(128, 128)},
	)
	if _, _, err := SniffImageHeader(mismatchLossless, uint64(len(mismatchLossless)), nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected VP8X/VP8L mismatch ErrCorrupt, got %v", err)
	}

	// ANIM or ANMF with cleared VP8X anim bit must still be rejected unconditionally.
	for _, animChunk := range []string{"ANIM", "ANMF"} {
		sneakyAnim := buildWebP(
			webpTestChunk{fourCC: "VP8X", body: vp8xBody(64, 64, 0)},
			webpTestChunk{fourCC: animChunk, body: make([]byte, 24)},
			webpTestChunk{fourCC: "VP8 ", body: vp8Body(64, 64, true, 0)},
		)
		if _, _, err := SniffImageHeader(sneakyAnim, uint64(len(sneakyAnim)), nil); !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("expected %s chunk to fail with ErrUnsupportedFormat, got %v", animChunk, err)
		}
	}

	// Non-keyframe VP8 and VP8X-only files are corrupt.
	nonKeyframe := buildWebP(
		webpTestChunk{fourCC: "VP8X", body: vp8xBody(64, 64, 0)},
		webpTestChunk{fourCC: "VP8 ", body: vp8Body(64, 64, false, 0)},
	)
	if _, _, err := SniffImageHeader(nonKeyframe, uint64(len(nonKeyframe)), nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected non-keyframe VP8 ErrCorrupt, got %v", err)
	}

	vp8xOnly := buildWebP(webpTestChunk{fourCC: "VP8X", body: vp8xBody(64, 64, 0)})
	if _, _, err := SniffImageHeader(vp8xOnly, uint64(len(vp8xOnly)), nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected VP8X without bitstream ErrCorrupt, got %v", err)
	}
}

func TestSniffWebPMultiWindowAndEdgeCases(t *testing.T) {
	// Extended transparent lossy WebP with >64 KiB ALPH before VP8 walks via readWindow in one jump.
	extended := buildWebP(
		webpTestChunk{fourCC: "VP8X", body: vp8xBody(1000, 800, 0x10)},
		webpTestChunk{fourCC: "ICCP", body: bytes.Repeat([]byte{0x02}, 4*1024)},
		webpTestChunk{fourCC: "ALPH", body: bytes.Repeat([]byte{0x03}, 128*1024)},
		webpTestChunk{fourCC: "VP8 ", body: vp8Body(1000, 800, true, 32)},
	)
	reads := 0
	countingReader := func(offset, maxLen uint64) ([]byte, error) {
		reads++
		return sliceReader(extended)(offset, maxLen)
	}
	header, matched, err := SniffImageHeader(extended[:HeaderWindowBytes], uint64(len(extended)), countingReader)
	if err != nil || !matched || header.MIMEType != "image/webp" || header.Width != 1000 || header.Height != 800 {
		t.Fatalf("expected valid multi-window VP8X WebP, got (%+v, matched=%v, err=%v)", header, matched, err)
	}
	if reads != 1 {
		t.Fatalf("expected ALPH skip to cost exactly 1 extra window read, got %d", reads)
	}

	// Chunk header straddling the 64 KiB window boundary (4 bytes in window 1, 4 bytes in window 2).
	// Offset before ALPH payload is 12 (RIFF) + 18 (VP8X) + 8 (ALPH hdr) = 38.
	straddleHeader := buildWebP(
		webpTestChunk{fourCC: "VP8X", body: vp8xBody(320, 240, 0x10)},
		webpTestChunk{fourCC: "ALPH", body: make([]byte, int(HeaderWindowBytes)-38-4)},
		webpTestChunk{fourCC: "VP8 ", body: vp8Body(320, 240, true, 8)},
	)
	header, matched, err = SniffImageHeader(straddleHeader[:HeaderWindowBytes], uint64(len(straddleHeader)), sliceReader(straddleHeader))
	if err != nil || !matched || header.Width != 320 || header.Height != 240 {
		t.Fatalf("expected chunk-header straddle WebP to succeed, got (%+v, matched=%v, err=%v)", header, matched, err)
	}

	// VP8 payload header straddling the 64 KiB boundary (8-byte chunk header fits, only 2 payload bytes fit).
	straddlePayload := buildWebP(
		webpTestChunk{fourCC: "VP8X", body: vp8xBody(320, 240, 0x10)},
		webpTestChunk{fourCC: "ALPH", body: make([]byte, int(HeaderWindowBytes)-38-10)},
		webpTestChunk{fourCC: "VP8 ", body: vp8Body(320, 240, true, 8)},
	)
	header, matched, err = SniffImageHeader(straddlePayload[:HeaderWindowBytes], uint64(len(straddlePayload)), sliceReader(straddlePayload))
	if err != nil || !matched || header.Width != 320 || header.Height != 240 {
		t.Fatalf("expected VP8-payload straddle WebP to succeed, got (%+v, matched=%v, err=%v)", header, matched, err)
	}

	// Unpadded odd-length final VP8 chunk must remain accepted.
	oddFinal := buildWebP(
		webpTestChunk{fourCC: "VP8X", body: vp8xBody(200, 100, 0)},
		webpTestChunk{fourCC: "VP8 ", body: vp8Body(200, 100, true, 1), noPad: true},
	)
	header, matched, err = SniffImageHeader(oddFinal, uint64(len(oddFinal)), nil)
	if err != nil || !matched || header.Width != 200 || header.Height != 100 {
		t.Fatalf("expected unpadded odd-length final VP8 to succeed, got (%+v, matched=%v, err=%v)", header, matched, err)
	}

	// Oversized VP8X rejects immediately before spending any window reads.
	oversized := buildWebP(
		webpTestChunk{fourCC: "VP8X", body: vp8xBody(12_000, 12_000, 0x10)},
		webpTestChunk{fourCC: "ALPH", body: make([]byte, 128*1024)},
		webpTestChunk{fourCC: "VP8 ", body: vp8Body(12_000, 12_000, true, 0)},
	)
	oversizedReads := 0
	_, _, err = SniffImageHeader(oversized[:HeaderWindowBytes], uint64(len(oversized)), func(offset, maxLen uint64) ([]byte, error) {
		oversizedReads++
		return sliceReader(oversized)(offset, maxLen)
	})
	if !errors.Is(err, ErrTooLarge) || oversizedReads != 0 {
		t.Fatalf("expected oversized VP8X ErrTooLarge with 0 window reads, got err=%v reads=%d", err, oversizedReads)
	}

	// Excessive window-spanning metadata chunks before VP8 hit MaxHeaderWindows.
	chunks := make([]webpTestChunk, 0, MaxHeaderWindows+3)
	chunks = append(chunks, webpTestChunk{fourCC: "VP8X", body: vp8xBody(64, 64, 0)})
	for range MaxHeaderWindows + 1 {
		chunks = append(chunks, webpTestChunk{fourCC: "JUNK", body: make([]byte, HeaderWindowBytes)})
	}
	chunks = append(chunks, webpTestChunk{fourCC: "VP8 ", body: vp8Body(64, 64, true, 0)})
	tooManyChunks := buildWebP(chunks...)
	if _, _, err := SniffImageHeader(tooManyChunks[:HeaderWindowBytes], uint64(len(tooManyChunks)), sliceReader(tooManyChunks)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected >MaxHeaderWindows WebP metadata ErrTooLarge, got %v", err)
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

func TestIsContentRejectionDistinguishesPolicyFromRuntimeErrors(t *testing.T) {
	for _, err := range []error{
		ErrUnsupportedFormat,
		ErrTooLarge,
		ErrCorrupt,
		fmt.Errorf("wrapped: %w", ErrCorrupt),
	} {
		if !IsContentRejection(err) {
			t.Fatalf("IsContentRejection(%v) = false, want true", err)
		}
	}

	for _, err := range []error{
		nil,
		ErrRevisionChanged,
		ErrAutoDeferred,
		context.Canceled,
		context.DeadlineExceeded,
		errors.New("transport reset"),
	} {
		if IsContentRejection(err) {
			t.Fatalf("IsContentRejection(%v) = true, want false", err)
		}
	}
}
