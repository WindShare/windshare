package preview

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// HeaderWindowBytes bounds each serial sniff window for JPEG segments and PNG chunks.
	HeaderWindowBytes uint64 = 64 * 1024
	// MaxHeaderWindows caps total metadata walk reads (at most 4 MiB), matching the browser previewer.
	MaxHeaderWindows = 64

	MaxImageFileBytes    uint64 = 64 * 1024 * 1024
	MaxImageDimension    uint32 = 16_384
	MaxImageDecodedBytes uint64 = 128 * 1024 * 1024

	// GIF decodes every frame eagerly in GPUI's RenderImage, so enforce a tighter
	// encoded cap and bound total decoded RGBA memory across all frames.
	MaxGifFileBytes    uint64 = 16 * 1024 * 1024
	MaxGifFrames              = 240
	MaxGifDecodedBytes uint64 = 64 * 1024 * 1024

	// Automatic speculative preview uses conservative caps so opening a link never
	// competes heavily with the user's primary download or relay priority quota.
	AutoPhotoMaxFileBytes    uint64 = 4 * 1024 * 1024
	AutoPhotoMaxDecodedBytes uint64 = 32 * 1024 * 1024

	pngIHDREnd       = 33
	pngChunkHeader   = 8
	pngChunkFraming  = 12
	webpMinHeader    = 30
	gifHeaderBytes   = 13
	gifImageDescSize = 10
)

var (
	ErrUnsupportedFormat = errors.New("unsupported preview format")
	ErrTooLarge          = errors.New("file exceeds preview limits")
	ErrRevisionChanged   = errors.New("file changed since directory listing")
	ErrAutoDeferred      = errors.New("automatic preview deferred")
	ErrCorrupt           = errors.New("preview file header is malformed")
)

var (
	pngSignature = []byte{137, 80, 78, 71, 13, 10, 26, 10}
	jpegStart    = []byte{0xff, 0xd8}
	gif87a       = []byte("GIF87a")
	gif89a       = []byte("GIF89a")
)

type ImageHeader struct {
	MIMEType string
	Width    uint32
	Height   uint32
}

// WindowReader reads up to maxLen bytes starting at offset from the remote file.
type WindowReader func(offset, maxLen uint64) ([]byte, error)

// SniffImageHeader inspects initial (covering offset 0..len(initial)) and, when
// needed for JPEG/PNG metadata before image data, walks bounded subsequent windows.
// It returns matched=false when the file does not begin with a supported image magic.
func SniffImageHeader(initial []byte, exactSize uint64, readWindow WindowReader) (ImageHeader, bool, error) {
	switch {
	case bytes.HasPrefix(initial, pngSignature):
		header, err := sniffPNG(initial, exactSize, readWindow)
		return header, true, err
	case bytes.HasPrefix(initial, jpegStart):
		header, err := sniffJPEG(initial, exactSize, readWindow)
		return header, true, err
	case len(initial) >= 12 && string(initial[0:4]) == "RIFF" && string(initial[8:12]) == "WEBP":
		header, err := parseWebP(initial, exactSize)
		return header, true, err
	case bytes.HasPrefix(initial, gif87a) || bytes.HasPrefix(initial, gif89a):
		header, err := parseGIFHeader(initial, exactSize)
		return header, true, err
	default:
		return ImageHeader{}, false, nil
	}
}

// RequireAutoPhoto verifies that an already-sniffed image fits the tighter
// speculative single-photo preview budget (still PNG/JPEG/WebP only).
func RequireAutoPhoto(header ImageHeader, exactSize uint64) error {
	switch header.MIMEType {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return fmt.Errorf("%w: %s is not eligible for automatic preview", ErrAutoDeferred, header.MIMEType)
	}
	if exactSize == 0 || exactSize > AutoPhotoMaxFileBytes {
		return fmt.Errorf("%w: file size %d exceeds automatic preview cap", ErrAutoDeferred, exactSize)
	}
	if decodedRGBABytes(header.Width, header.Height) > AutoPhotoMaxDecodedBytes {
		return fmt.Errorf("%w: decoded dimensions %dx%d exceed automatic preview cap", ErrAutoDeferred, header.Width, header.Height)
	}
	return nil
}

// ValidateGifPayload walks the GIF block structure without LZW decompression to
// bound total frame count and decoded RGBA memory before GPUI allocates frames.
func ValidateGifPayload(data []byte, header ImageHeader) error {
	if uint64(len(data)) > MaxGifFileBytes || len(data) < gifHeaderBytes {
		return fmt.Errorf("%w: GIF payload size %d is out of bounds", ErrTooLarge, len(data))
	}
	pos, err := skipGifColorTable(data, gifHeaderBytes, data[10], "global")
	if err != nil {
		return err
	}

	canvasW := uint64(header.Width)
	canvasH := uint64(header.Height)
	frames := 0
	for pos < len(data) {
		switch data[pos] {
		case 0x3b: // GIF Trailer
			pos = len(data)
		case 0x00:
			pos++
		case 0x21: // Extension block
			pos, err = skipGifExtension(data, pos)
		case 0x2c: // Image descriptor
			pos, err = parseGifFrame(data, pos, &canvasW, &canvasH, &frames)
		default:
			return fmt.Errorf("%w: unknown GIF block introducer 0x%02x", ErrCorrupt, data[pos])
		}
		if err != nil {
			return err
		}
	}
	if frames == 0 {
		return fmt.Errorf("%w: GIF contains no image frames", ErrCorrupt)
	}
	return nil
}

func skipGifColorTable(data []byte, pos int, flags byte, kind string) (int, error) {
	if flags&0x80 == 0 {
		return pos, nil
	}
	pos += 3 * (1 << ((flags & 0x07) + 1))
	if pos > len(data) {
		return 0, fmt.Errorf("%w: truncated GIF %s color table", ErrCorrupt, kind)
	}
	return pos, nil
}

func skipGifExtension(data []byte, pos int) (int, error) {
	if pos+2 > len(data) {
		return 0, fmt.Errorf("%w: truncated GIF extension", ErrCorrupt)
	}
	return skipGifSubBlocks(data, pos+2)
}

func parseGifFrame(data []byte, pos int, canvasW, canvasH *uint64, frames *int) (int, error) {
	if pos+gifImageDescSize > len(data) {
		return 0, fmt.Errorf("%w: truncated GIF image descriptor", ErrCorrupt)
	}
	left := uint64(binary.LittleEndian.Uint16(data[pos+1 : pos+3]))
	top := uint64(binary.LittleEndian.Uint16(data[pos+3 : pos+5]))
	subW := uint64(binary.LittleEndian.Uint16(data[pos+5 : pos+7]))
	subH := uint64(binary.LittleEndian.Uint16(data[pos+7 : pos+9]))
	if subW == 0 || subH == 0 {
		return 0, fmt.Errorf("%w: GIF frame has empty dimensions", ErrCorrupt)
	}
	*canvasW = max(*canvasW, left+subW)
	*canvasH = max(*canvasH, top+subH)
	if *canvasW > uint64(MaxImageDimension) || *canvasH > uint64(MaxImageDimension) {
		return 0, fmt.Errorf("%w: GIF canvas exceeds maximum dimension", ErrTooLarge)
	}
	*frames++
	if *frames > MaxGifFrames {
		return 0, fmt.Errorf("%w: GIF exceeds %d-frame preview limit", ErrTooLarge, MaxGifFrames)
	}
	if (*canvasW)*(*canvasH)*4*uint64(*frames) > MaxGifDecodedBytes {
		return 0, fmt.Errorf("%w: animated GIF decoded memory exceeds preview limit", ErrTooLarge)
	}
	next, err := skipGifColorTable(data, pos+gifImageDescSize, data[pos+9], "local")
	if err != nil {
		return 0, err
	}
	if next >= len(data) {
		return 0, fmt.Errorf("%w: truncated GIF image data", ErrCorrupt)
	}
	// Skip LZW minimum code size byte, then sub-blocks.
	return skipGifSubBlocks(data, next+1)
}

func skipGifSubBlocks(data []byte, pos int) (int, error) {
	for {
		if pos >= len(data) {
			return 0, fmt.Errorf("%w: unterminated GIF sub-block stream", ErrCorrupt)
		}
		blockLen := int(data[pos])
		pos++
		if blockLen == 0 {
			return pos, nil
		}
		if pos+blockLen > len(data) {
			return 0, fmt.Errorf("%w: truncated GIF sub-block", ErrCorrupt)
		}
		pos += blockLen
	}
}

func sniffPNG(initial []byte, exactSize uint64, readWindow WindowReader) (ImageHeader, error) {
	if len(initial) < pngIHDREnd || string(initial[12:16]) != "IHDR" || binary.BigEndian.Uint32(initial[8:12]) != 13 {
		return ImageHeader{}, fmt.Errorf("%w: PNG missing canonical IHDR chunk", ErrCorrupt)
	}
	header, err := validateStillImage(ImageHeader{
		MIMEType: "image/png",
		Width:    binary.BigEndian.Uint32(initial[16:20]),
		Height:   binary.BigEndian.Uint32(initial[20:24]),
	}, exactSize)
	if err != nil {
		return ImageHeader{}, err
	}

	window := initial
	windowStart := uint64(0)
	offset := uint64(pngIHDREnd)
	for windows := 1; windows <= MaxHeaderWindows; windows++ {
		for offset+pngChunkHeader <= uint64(len(window)) {
			chunkLen := uint64(binary.BigEndian.Uint32(window[offset : offset+4]))
			chunkType := string(window[offset+4 : offset+8])
			switch chunkType {
			case "acTL":
				return ImageHeader{}, fmt.Errorf("%w: animated PNG preview is not supported", ErrUnsupportedFormat)
			case "IDAT":
				return header, nil
			case "IEND":
				return ImageHeader{}, fmt.Errorf("%w: PNG ended before image data", ErrCorrupt)
			}
			nextAbs := windowStart + offset + pngChunkFraming + chunkLen
			if nextAbs < windowStart+offset || nextAbs >= exactSize {
				return ImageHeader{}, fmt.Errorf("%w: PNG chunk extends past file end", ErrCorrupt)
			}
			if nextAbs >= windowStart+uint64(len(window)) {
				offset = nextAbs - windowStart
				break
			}
			offset = nextAbs - windowStart
		}
		nextOffset := windowStart + offset
		if windowStart+uint64(len(window)) >= exactSize || nextOffset >= exactSize {
			return ImageHeader{}, fmt.Errorf("%w: PNG ended before image data", ErrCorrupt)
		}
		if windows >= MaxHeaderWindows || readWindow == nil {
			return ImageHeader{}, fmt.Errorf("%w: PNG metadata exceeds preview limit", ErrTooLarge)
		}
		if nextOffset <= windowStart {
			return ImageHeader{}, fmt.Errorf("%w: PNG header walk did not advance", ErrCorrupt)
		}
		nextLen := min(HeaderWindowBytes, exactSize-nextOffset)
		nextWindow, err := readWindow(nextOffset, nextLen)
		if err != nil {
			return ImageHeader{}, err
		}
		if len(nextWindow) == 0 {
			return ImageHeader{}, fmt.Errorf("%w: unexpected empty PNG header window", ErrCorrupt)
		}
		window = nextWindow
		windowStart = nextOffset
		offset = 0
	}
	return ImageHeader{}, fmt.Errorf("%w: PNG metadata exceeds preview limit", ErrTooLarge)
}

type jpegScanner struct {
	window      []byte
	windowStart uint64
	offset      uint64
	exactSize   uint64
	windows     int
	readWindow  WindowReader
}

func (s *jpegScanner) advanceTo(nextOffset uint64) error {
	nextWin, nextStart, err := advanceHeaderWindow(
		nextOffset, s.windowStart, uint64(len(s.window)), s.exactSize, s.windows, s.readWindow, "JPEG",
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

func (s *jpegScanner) resumeFillOffset(markerPos uint64) uint64 {
	if markerPos > s.offset {
		return s.windowStart + markerPos - 1
	}
	return s.windowStart + s.offset
}

func (s *jpegScanner) step() (ImageHeader, bool, error) {
	winLen := uint64(len(s.window))
	markerPos := s.offset
	for markerPos < winLen && s.window[markerPos] == 0xff {
		markerPos++
	}
	if markerPos >= winLen {
		return ImageHeader{}, false, s.advanceTo(s.resumeFillOffset(markerPos))
	}
	marker := s.window[markerPos]
	bodyPos := markerPos + 1
	if marker == 0xd9 || marker == 0xda {
		return ImageHeader{}, false, fmt.Errorf("%w: JPEG ended before frame header", ErrCorrupt)
	}
	if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
		s.offset = bodyPos
		return ImageHeader{}, false, nil
	}
	if bodyPos+2 > winLen {
		return ImageHeader{}, false, s.advanceTo(s.resumeFillOffset(markerPos))
	}
	segLen := uint64(binary.BigEndian.Uint16(s.window[bodyPos : bodyPos+2]))
	if segLen < 2 || s.windowStart+bodyPos+segLen > s.exactSize {
		return ImageHeader{}, false, fmt.Errorf("%w: invalid JPEG segment length", ErrCorrupt)
	}
	if isJPEGFrameMarker(marker) {
		return s.decodeFrameHeader(markerPos, bodyPos, segLen)
	}
	nextRel := bodyPos + segLen
	if nextRel >= winLen {
		return ImageHeader{}, false, s.advanceTo(s.windowStart + nextRel)
	}
	s.offset = nextRel
	return ImageHeader{}, false, nil
}

func (s *jpegScanner) decodeFrameHeader(markerPos, bodyPos, segLen uint64) (ImageHeader, bool, error) {
	if segLen < 8 {
		return ImageHeader{}, false, fmt.Errorf("%w: truncated JPEG frame header", ErrCorrupt)
	}
	if bodyPos+8 > uint64(len(s.window)) {
		return ImageHeader{}, false, s.advanceTo(s.resumeFillOffset(markerPos))
	}
	header, err := validateStillImage(ImageHeader{
		MIMEType: "image/jpeg",
		Width:    uint32(binary.BigEndian.Uint16(s.window[bodyPos+5 : bodyPos+7])),
		Height:   uint32(binary.BigEndian.Uint16(s.window[bodyPos+3 : bodyPos+5])),
	}, s.exactSize)
	return header, err == nil, err
}

func sniffJPEG(initial []byte, exactSize uint64, readWindow WindowReader) (ImageHeader, error) {
	if exactSize == 0 || exactSize > MaxImageFileBytes {
		return ImageHeader{}, fmt.Errorf("%w: JPEG file size %d exceeds preview limit", ErrTooLarge, exactSize)
	}
	scanner := jpegScanner{
		window:     initial,
		offset:     uint64(len(jpegStart)),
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

func advanceHeaderWindow(
	nextOffset, prevStart, prevLen, exactSize uint64,
	windows int,
	readWindow WindowReader,
	format string,
) ([]byte, uint64, error) {
	if prevStart+prevLen >= exactSize || nextOffset >= exactSize {
		return nil, 0, fmt.Errorf("%w: %s ended before frame header", ErrCorrupt, format)
	}
	if windows >= MaxHeaderWindows || readWindow == nil {
		return nil, 0, fmt.Errorf("%w: %s metadata exceeds preview limit", ErrTooLarge, format)
	}
	if nextOffset <= prevStart {
		return nil, 0, fmt.Errorf("%w: %s header walk did not advance", ErrCorrupt, format)
	}
	nextLen := min(HeaderWindowBytes, exactSize-nextOffset)
	nextWindow, err := readWindow(nextOffset, nextLen)
	if err != nil {
		return nil, 0, err
	}
	if len(nextWindow) == 0 {
		return nil, 0, fmt.Errorf("%w: unexpected empty %s header window", ErrCorrupt, format)
	}
	return nextWindow, nextOffset, nil
}

func isJPEGFrameMarker(marker byte) bool {
	return (marker >= 0xc0 && marker <= 0xc3) ||
		(marker >= 0xc5 && marker <= 0xc7) ||
		(marker >= 0xc9 && marker <= 0xcb) ||
		(marker >= 0xcd && marker <= 0xcf)
}

func parseWebP(data []byte, exactSize uint64) (ImageHeader, error) {
	if len(data) < webpMinHeader {
		return ImageHeader{}, fmt.Errorf("%w: WebP header is truncated", ErrCorrupt)
	}
	declared := uint64(binary.LittleEndian.Uint32(data[4:8])) + 8
	if declared != exactSize {
		return ImageHeader{}, fmt.Errorf("%w: WebP RIFF length %d does not match file size %d", ErrCorrupt, declared, exactSize)
	}
	offset := uint64(12)
	for offset+8 <= uint64(len(data)) {
		chunkType := string(data[offset : offset+4])
		chunkLen := uint64(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		payload := offset + 8
		next := payload + chunkLen + (chunkLen & 1)
		if next < payload || next > exactSize {
			break
		}
		if chunkType == "ANIM" || chunkType == "ANMF" {
			return ImageHeader{}, fmt.Errorf("%w: animated WebP preview is not supported", ErrUnsupportedFormat)
		}
		if header, ok, err := decodeWebPChunk(data, chunkType, payload, chunkLen); err != nil {
			return ImageHeader{}, err
		} else if ok {
			return validateStillImage(header, exactSize)
		}
		if next >= uint64(len(data)) {
			break
		}
		offset = next
	}
	return ImageHeader{}, fmt.Errorf("%w: WebP dimensions not found within bounded header", ErrCorrupt)
}

func decodeWebPChunk(data []byte, chunkType string, payload, chunkLen uint64) (ImageHeader, bool, error) {
	switch chunkType {
	case "VP8X":
		if chunkLen < 10 || payload+10 > uint64(len(data)) {
			return ImageHeader{}, false, nil
		}
		if data[payload]&0x02 != 0 {
			return ImageHeader{}, false, fmt.Errorf("%w: animated WebP preview is not supported", ErrUnsupportedFormat)
		}
		w := uint32(data[payload+4]) | uint32(data[payload+5])<<8 | uint32(data[payload+6])<<16
		h := uint32(data[payload+7]) | uint32(data[payload+8])<<8 | uint32(data[payload+9])<<16
		return ImageHeader{MIMEType: "image/webp", Width: w + 1, Height: h + 1}, true, nil
	case "VP8 ":
		if chunkLen < 10 || payload+10 > uint64(len(data)) ||
			data[payload+3] != 0x9d || data[payload+4] != 0x01 || data[payload+5] != 0x2a {
			return ImageHeader{}, false, nil
		}
		w := uint32(binary.LittleEndian.Uint16(data[payload+6:payload+8]) & 0x3fff)
		h := uint32(binary.LittleEndian.Uint16(data[payload+8:payload+10]) & 0x3fff)
		return ImageHeader{MIMEType: "image/webp", Width: w, Height: h}, true, nil
	case "VP8L":
		if chunkLen < 5 || payload+5 > uint64(len(data)) || data[payload] != 0x2f {
			return ImageHeader{}, false, nil
		}
		bits := binary.LittleEndian.Uint32(data[payload+1 : payload+5])
		w := (bits & 0x3fff) + 1
		h := ((bits >> 14) & 0x3fff) + 1
		return ImageHeader{MIMEType: "image/webp", Width: w, Height: h}, true, nil
	default:
		return ImageHeader{}, false, nil
	}
}

func parseGIFHeader(data []byte, exactSize uint64) (ImageHeader, error) {
	if len(data) < gifHeaderBytes {
		return ImageHeader{}, fmt.Errorf("%w: GIF header is truncated", ErrCorrupt)
	}
	if exactSize == 0 || exactSize > MaxGifFileBytes {
		return ImageHeader{}, fmt.Errorf("%w: GIF file size %d exceeds preview limit", ErrTooLarge, exactSize)
	}
	width := uint32(binary.LittleEndian.Uint16(data[6:8]))
	height := uint32(binary.LittleEndian.Uint16(data[8:10]))
	if width == 0 || height == 0 || width > MaxImageDimension || height > MaxImageDimension {
		return ImageHeader{}, fmt.Errorf("%w: GIF dimensions %dx%d exceed preview limit", ErrTooLarge, width, height)
	}
	if decodedRGBABytes(width, height) > MaxGifDecodedBytes {
		return ImageHeader{}, fmt.Errorf("%w: GIF dimensions %dx%d exceed decoded memory limit", ErrTooLarge, width, height)
	}
	return ImageHeader{MIMEType: "image/gif", Width: width, Height: height}, nil
}

func validateStillImage(header ImageHeader, exactSize uint64) (ImageHeader, error) {
	if exactSize == 0 || exactSize > MaxImageFileBytes {
		return ImageHeader{}, fmt.Errorf("%w: image file size %d exceeds preview limit", ErrTooLarge, exactSize)
	}
	if header.Width == 0 || header.Height == 0 ||
		header.Width > MaxImageDimension || header.Height > MaxImageDimension ||
		decodedRGBABytes(header.Width, header.Height) > MaxImageDecodedBytes {
		return ImageHeader{}, fmt.Errorf("%w: image dimensions %dx%d exceed decoded memory limit", ErrTooLarge, header.Width, header.Height)
	}
	return header, nil
}

func decodedRGBABytes(width, height uint32) uint64 {
	return uint64(width) * uint64(height) * 4
}
