package preview

import (
	"bytes"
	"fmt"
	"unicode/utf8"
)

const (
	// MaxTextBytes caps how much of a text or code file is fetched for preview.
	MaxTextBytes uint64 = 256 * 1024
	TextMIMEType        = "text/plain; charset=utf-8"
)

var utf8BOM = []byte{0xef, 0xbb, 0xbf}

type TextPayload struct {
	Bytes     []byte
	Truncated bool
}

// ValidateText verifies that a bounded prefix represents non-binary UTF-8 text.
// When exactSize exceeds len(raw), trailing bytes of a split multi-byte UTF-8
// rune at the truncation boundary are trimmed before validating UTF-8 so CJK
// and emoji text files are not falsely rejected.
func ValidateText(raw []byte, exactSize uint64) (TextPayload, error) {
	if exactSize == 0 {
		return TextPayload{}, nil
	}
	truncated := exactSize > uint64(len(raw))
	data := bytes.TrimPrefix(raw, utf8BOM)
	if truncated {
		data = trimIncompleteTrailingUTF8(data)
	}
	if !utf8.Valid(data) {
		return TextPayload{}, fmt.Errorf("%w: file is not valid UTF-8 text", ErrUnsupportedFormat)
	}
	controlCount := 0
	for _, b := range data {
		if b == 0x00 {
			return TextPayload{}, fmt.Errorf("%w: binary NUL byte detected", ErrUnsupportedFormat)
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' && b != '\v' {
			controlCount++
		}
	}
	if len(data) > 0 && controlCount*50 > len(data) {
		return TextPayload{}, fmt.Errorf("%w: binary control bytes detected", ErrUnsupportedFormat)
	}
	return TextPayload{
		Bytes:     data,
		Truncated: truncated,
	}, nil
}

func trimIncompleteTrailingUTF8(data []byte) []byte {
	n := len(data)
	if n == 0 {
		return data
	}
	// Walk back past at most 3 continuation bytes (0x80..0xBF) to locate the
	// start byte of the final sequence.
	start := n - 1
	for i := 0; i < 3 && start > 0 && (data[start]&0xc0) == 0x80; i++ {
		start--
	}
	// Only trim a genuine multi-byte leading byte (>= 0xC2) whose rune was cut off.
	// Standalone invalid bytes (0x80..0xC1, 0xF5..0xFF) are preserved so utf8.Valid rejects them.
	if data[start] >= 0xc2 && data[start] <= 0xf4 && !utf8.FullRune(data[start:]) {
		return data[:start]
	}
	return data
}
