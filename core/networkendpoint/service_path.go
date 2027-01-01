package networkendpoint

import (
	"net/url"
	"strings"
)

func asciiAlphaNumeric(character byte) bool {
	return character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
		character >= '0' && character <= '9'
}

// URL.RawPath is only a hint. Callers reversing a WebSocket endpoint can
// supply a URL whose Path has changed since parsing.
func escapedServicePath(u url.URL) string {
	u.RawPath = escapeServicePath(u.RawPath)
	return u.EscapedPath()
}

// Both services retain RFC 3986 path characters and literal brackets.
// Encoding literal bytes before net/url can discard RawPath prevents a %2F
// from becoming a separator. Percent escapes are validated by url.Parse.
func escapeServicePath(path string) string {
	const hex = "0123456789ABCDEF"
	const literals = "/%-._~!$&'()*+,;=:@[]"
	var out strings.Builder
	start := 0
	for i := range len(path) {
		b := path[i]
		if asciiAlphaNumeric(b) || strings.IndexByte(literals, b) >= 0 {
			continue
		}
		if start == 0 {
			out.Grow(len(path) + 2)
		}
		out.WriteString(path[start:i])
		out.WriteByte('%')
		out.WriteByte(hex[b>>4])
		out.WriteByte(hex[b&15])
		start = i + 1
	}
	if start == 0 {
		return path
	}
	out.WriteString(path[start:])
	return out.String()
}
