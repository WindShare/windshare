package networkendpoint

import (
	"net/url"
	"strings"
)

// URL.RawPath is only a hint. Callers reversing a WebSocket endpoint can
// supply a URL whose Path has changed since parsing.
func relayPath(u url.URL) string {
	u.RawPath = escapeRelayPath(u.RawPath)
	return u.EscapedPath()
}

// ExplicitRelayBase makes a validated address safe to persist with a new
// authorization. Keep readable paths when net/url already agrees on the route.
// Rewriting an existing grant would silently authorize a different service.
func ExplicitRelayBase(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.RawPath == "" {
		return raw
	}
	path := relayPath(*u)
	if path == u.EscapedPath() {
		return raw
	}
	base, _, _ := strings.Cut(raw, "?")
	return strings.TrimSuffix(base, u.RawPath) + path + raw[len(base):]
}

// The signed path retains RFC 3986 path characters and literal brackets.
// Encoding literal bytes before net/url can discard RawPath prevents a %2F
// from becoming a separator. Percent escapes are validated by url.Parse.
func escapeRelayPath(path string) string {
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
