package preview

import (
	"encoding/binary"
	"fmt"
)

const (
	webpRIFFHeaderBytes = 12
	webpChunkHeader     = 8
	webpVP8XMinPayload  = 10
	webpVP8MinPayload   = 10
	webpVP8LMinPayload  = 5

	webpVP8XAnimFlag  = 0x02
	webpVP8FrameMask  = 0x01
	webpVP8DimMask    = 0x3fff
	webpVP8LSig       = 0x2f
	webpVP8LVersionOp = 29
)

type webpScanner struct {
	window      []byte
	windowStart uint64
	offset      uint64
	exactSize   uint64
	windows     int
	readWindow  WindowReader
	hasCanvas   bool
	canvas      ImageHeader
}

// sniffWebP walks RIFF chunks past VP8X until the actual VP8 or VP8L bitstream
// header is verified. Trusting VP8X alone allows a tiny crafted file to bypass
// decoded-memory caps because image-webp decodes VP8 frames before checking
// that bitstream dimensions match the VP8X canvas.
func sniffWebP(initial []byte, exactSize uint64, readWindow WindowReader) (ImageHeader, error) {
	if len(initial) < webpRIFFHeaderBytes+webpChunkHeader {
		return ImageHeader{}, fmt.Errorf("%w: WebP header is truncated", ErrCorrupt)
	}
	declared := uint64(binary.LittleEndian.Uint32(initial[4:8])) + 8
	if declared != exactSize {
		return ImageHeader{}, fmt.Errorf("%w: WebP RIFF length %d does not match file size %d", ErrCorrupt, declared, exactSize)
	}
	if exactSize == 0 || exactSize > MaxImageFileBytes {
		return ImageHeader{}, fmt.Errorf("%w: WebP file size %d exceeds preview limit", ErrTooLarge, exactSize)
	}

	scanner := webpScanner{
		window:     initial,
		offset:     webpRIFFHeaderBytes,
		exactSize:  exactSize,
		windows:    1,
		readWindow: readWindow,
	}
	for {
		header, done, err := scanner.step()
		if err != nil {
			return ImageHeader{}, err
		}
		if done {
			return header, nil
		}
	}
}

func (s *webpScanner) advanceTo(nextOffset uint64) error {
	nextWin, nextStart, err := advanceHeaderWindow(
		nextOffset, s.windowStart, uint64(len(s.window)), s.exactSize, s.windows, s.readWindow, "WebP",
	)
	if err != nil {
		return err
	}
	s.window = nextWin
	s.windowStart = nextStart
	s.offset = 0
	s.windows++
	return nil
}

func (s *webpScanner) step() (ImageHeader, bool, error) {
	chunkAbs := s.windowStart + s.offset
	if chunkAbs >= s.exactSize {
		return ImageHeader{}, false, fmt.Errorf("%w: WebP ended before image bitstream", ErrCorrupt)
	}
	if s.offset+webpChunkHeader > uint64(len(s.window)) {
		if chunkAbs+webpChunkHeader > s.exactSize {
			return ImageHeader{}, false, fmt.Errorf("%w: WebP chunk header is truncated", ErrCorrupt)
		}
		return ImageHeader{}, false, s.advanceTo(chunkAbs)
	}

	chunkType := string(s.window[s.offset : s.offset+4])
	chunkLen := uint64(binary.LittleEndian.Uint32(s.window[s.offset+4 : s.offset+8]))
	payloadRel := s.offset + webpChunkHeader
	payloadAbs := chunkAbs + webpChunkHeader
	payloadEnd := payloadAbs + chunkLen
	// Check unpadded payloadEnd here so an odd-length final bitstream chunk
	// omitting its trailing RIFF pad byte is still accepted; even-byte padding
	// is applied only when advancing to a subsequent chunk.
	if payloadEnd < payloadAbs || payloadEnd > s.exactSize {
		return ImageHeader{}, false, fmt.Errorf("%w: WebP chunk extends past file end", ErrCorrupt)
	}

	switch chunkType {
	case "ANIM", "ANMF":
		return ImageHeader{}, false, fmt.Errorf("%w: animated WebP preview is not supported", ErrUnsupportedFormat)
	case "VP8X":
		return s.handleVP8X(chunkAbs, payloadRel, chunkLen, payloadEnd)
	case "VP8 ":
		return s.handleVP8(chunkAbs, payloadRel, chunkLen)
	case "VP8L":
		return s.handleVP8L(chunkAbs, payloadRel, chunkLen)
	default:
		if chunkAbs == webpRIFFHeaderBytes {
			return ImageHeader{}, false, fmt.Errorf("%w: unexpected initial WebP chunk %q", ErrCorrupt, chunkType)
		}
		return ImageHeader{}, false, s.skipChunk(chunkLen, payloadEnd)
	}
}

func (s *webpScanner) handleVP8X(chunkAbs, payloadRel, chunkLen, payloadEnd uint64) (ImageHeader, bool, error) {
	if chunkAbs != webpRIFFHeaderBytes || s.hasCanvas {
		return ImageHeader{}, false, fmt.Errorf("%w: unexpected WebP VP8X chunk position", ErrCorrupt)
	}
	if chunkLen < webpVP8XMinPayload {
		return ImageHeader{}, false, fmt.Errorf("%w: truncated WebP VP8X chunk", ErrCorrupt)
	}
	if payloadRel+webpVP8XMinPayload > uint64(len(s.window)) {
		return ImageHeader{}, false, s.advanceTo(chunkAbs)
	}
	if s.window[payloadRel]&webpVP8XAnimFlag != 0 {
		return ImageHeader{}, false, fmt.Errorf("%w: animated WebP preview is not supported", ErrUnsupportedFormat)
	}
	w := uint32(s.window[payloadRel+4]) | uint32(s.window[payloadRel+5])<<8 | uint32(s.window[payloadRel+6])<<16
	h := uint32(s.window[payloadRel+7]) | uint32(s.window[payloadRel+8])<<8 | uint32(s.window[payloadRel+9])<<16
	// Validate VP8X bounds before spending readWindow calls walking past ICCP/ALPH.
	validated, err := validateStillImage(ImageHeader{
		MIMEType: "image/webp",
		Width:    w + 1,
		Height:   h + 1,
	}, s.exactSize)
	if err != nil {
		return ImageHeader{}, false, err
	}
	s.hasCanvas = true
	s.canvas = validated
	return ImageHeader{}, false, s.skipChunk(chunkLen, payloadEnd)
}

func (s *webpScanner) handleVP8(chunkAbs, payloadRel, chunkLen uint64) (ImageHeader, bool, error) {
	if chunkLen < webpVP8MinPayload {
		return ImageHeader{}, false, fmt.Errorf("%w: truncated WebP VP8 bitstream header", ErrCorrupt)
	}
	if payloadRel+webpVP8MinPayload > uint64(len(s.window)) {
		return ImageHeader{}, false, s.advanceTo(chunkAbs)
	}
	if s.window[payloadRel]&webpVP8FrameMask != 0 {
		return ImageHeader{}, false, fmt.Errorf("%w: WebP VP8 frame is not a keyframe", ErrCorrupt)
	}
	if s.window[payloadRel+3] != 0x9d || s.window[payloadRel+4] != 0x01 || s.window[payloadRel+5] != 0x2a {
		return ImageHeader{}, false, fmt.Errorf("%w: invalid WebP VP8 frame signature", ErrCorrupt)
	}
	w := uint32(binary.LittleEndian.Uint16(s.window[payloadRel+6:payloadRel+8]) & webpVP8DimMask)
	h := uint32(binary.LittleEndian.Uint16(s.window[payloadRel+8:payloadRel+10]) & webpVP8DimMask)
	return s.finishBitstream(w, h)
}

func (s *webpScanner) handleVP8L(chunkAbs, payloadRel, chunkLen uint64) (ImageHeader, bool, error) {
	if chunkLen < webpVP8LMinPayload {
		return ImageHeader{}, false, fmt.Errorf("%w: truncated WebP VP8L bitstream header", ErrCorrupt)
	}
	if payloadRel+webpVP8LMinPayload > uint64(len(s.window)) {
		return ImageHeader{}, false, s.advanceTo(chunkAbs)
	}
	if s.window[payloadRel] != webpVP8LSig {
		return ImageHeader{}, false, fmt.Errorf("%w: invalid WebP VP8L signature", ErrCorrupt)
	}
	bits := binary.LittleEndian.Uint32(s.window[payloadRel+1 : payloadRel+5])
	if bits>>webpVP8LVersionOp != 0 {
		return ImageHeader{}, false, fmt.Errorf("%w: unsupported WebP VP8L version", ErrCorrupt)
	}
	w := (bits & webpVP8DimMask) + 1
	h := ((bits >> 14) & webpVP8DimMask) + 1
	return s.finishBitstream(w, h)
}

func (s *webpScanner) finishBitstream(width, height uint32) (ImageHeader, bool, error) {
	if s.hasCanvas {
		if width != s.canvas.Width || height != s.canvas.Height {
			return ImageHeader{}, false, fmt.Errorf(
				"%w: WebP VP8X dimensions %dx%d do not match bitstream %dx%d",
				ErrCorrupt, s.canvas.Width, s.canvas.Height, width, height,
			)
		}
		return s.canvas, true, nil
	}
	header, err := validateStillImage(ImageHeader{
		MIMEType: "image/webp",
		Width:    width,
		Height:   height,
	}, s.exactSize)
	return header, err == nil, err
}

func (s *webpScanner) skipChunk(chunkLen, payloadEnd uint64) error {
	nextAbs := payloadEnd + (chunkLen & 1)
	if nextAbs < payloadEnd || nextAbs >= s.exactSize {
		return fmt.Errorf("%w: WebP ended before image bitstream", ErrCorrupt)
	}
	if nextAbs >= s.windowStart+uint64(len(s.window)) {
		return s.advanceTo(nextAbs)
	}
	s.offset = nextAbs - s.windowStart
	return nil
}
