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

// RelayBaseForms keeps the authority and query verbatim. Stored preserves
// readable input for native settings. Published also accounts for browser
// URL parsers. Legacy is only for receipts issued by the old native dialer.
type RelayBaseForms struct {
	Stored    string
	Published string
	Legacy    string
}

func (forms RelayBaseForms) Ambiguous() bool { return forms.Stored != forms.Legacy }

// RelayBasePaths leaves readable paths alone whenever parsers agree. It does
// not validate the endpoint or add the WebSocket suffix.
func RelayBasePaths(base string) RelayBaseForms {
	forms := RelayBaseForms{Stored: base, Published: base, Legacy: base}
	_, rest, ok := strings.Cut(base, "://")
	if !ok {
		return forms
	}
	start := strings.IndexAny(rest, "/?#")
	if start < 0 || rest[start] != '/' {
		return forms
	}
	start += len(base) - len(rest)
	end := len(base)
	if i := strings.IndexAny(base[start:], "?#"); i >= 0 {
		end = start + i
	}
	path := base[start:end]
	escaped := escapeRelayPath(path)
	if escaped == path || validateRelaySpelling(base) != nil {
		return forms
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return forms
	}
	legacy := u.EscapedPath()
	if legacy != escaped {
		forms.Stored = base[:start] + escaped + base[end:]
		forms.Legacy = base[:start] + legacy + base[end:]
		forms.Published = forms.Stored
	} else if strings.ContainsAny(path, "|^") {
		// Only browsers disagree on these literals. Native clients can
		// retain the original spelling without retargeting existing keys.
		forms.Published = base[:start] + escaped + base[end:]
	}
	return forms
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
