package networkendpoint

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/windshare/windshare/core/urlhost"
)

var ErrInvalid = errors.New("invalid network endpoint")

// ErrWhitespace identifies rejected literal whitespace or BOM spacing at the
// validation source so callers can report spacing problems without guessing.
var ErrWhitespace = fmt.Errorf("%w: literal whitespace", ErrInvalid)

// ErrEmptyPort identifies an authority with a trailing ":" and no port digits
// (for example, "https://relay.example:" or "https://[::1]:").
var ErrEmptyPort = fmt.Errorf("%w: empty port", ErrInvalid)

// ErrInvalidPort identifies an explicit port outside 1..65535 (for example,
// ":0" or ":65536").
var ErrInvalidPort = fmt.Errorf("%w: invalid port", ErrInvalid)

// The two services share authority spelling. Each caller owns its mount,
// query policy and authenticated identity.
func parseWebSocketBase(raw string) (*url.URL, error) {
	if raw == "" || !utf8.ValidString(raw) {
		return nil, fmt.Errorf("%w: service base spelling", ErrInvalid)
	}
	// Reject literal whitespace and BOMs anywhere in the address rather than
	// percent-encoding them into paths or failing with generic parse errors;
	// callers that need spaces in a mount path must percent-encode them (%20).
	if strings.ContainsFunc(raw, forbiddenWhitespace) {
		return nil, ErrWhitespace
	}
	if strings.ContainsRune(raw, '\\') {
		return nil, fmt.Errorf("%w: service base spelling", ErrInvalid)
	}
	for index := range len(raw) {
		if raw[index] <= 0x1f || raw[index] == 0x7f {
			return nil, fmt.Errorf("%w: service base control byte", ErrInvalid)
		}
	}
	if strings.ContainsRune(raw, '#') {
		return nil, fmt.Errorf("%w: service fragment", ErrInvalid)
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" || parsed.User != nil {
		return nil, fmt.Errorf("%w: service base URL", ErrInvalid)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "ws":
		parsed.Scheme = "ws"
	case "https", "wss":
		parsed.Scheme = "wss"
	default:
		return nil, fmt.Errorf("%w: service scheme", ErrInvalid)
	}
	if err := canonicalizeAuthority(parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

func forbiddenWhitespace(character rune) bool {
	// Copied URLs can carry BOM even though Unicode does not classify it as space.
	return unicode.IsSpace(character) || character == '\ufeff'
}

func canonicalizeAuthority(parsed *url.URL) error {
	// Capture an empty trailing-colon port before urlhost.Normalize rewrites
	// Unicode hosts (which omits empty ports when reassembling u.Host).
	emptyPort := strings.HasSuffix(parsed.Host, ":")
	if err := urlhost.Normalize(parsed); err != nil {
		return fmt.Errorf("%w: service host", ErrInvalid)
	}
	hostname := parsed.Hostname()
	port := parsed.Port()
	if port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		if err != nil || value == 0 {
			return ErrInvalidPort
		}
		port = strconv.FormatUint(value, 10)
	}
	bracketed := strings.HasPrefix(parsed.Host, "[")
	host := strings.ToLower(hostname)
	if ip, err := netip.ParseAddr(hostname); err == nil && ip.Zone() == "" && bracketed == ip.Is6() {
		host = ip.Unmap().String()
	} else if bracketed {
		return fmt.Errorf("%w: bracketed service host must be an IPv6 literal", ErrInvalid)
	} else if err := ValidateDNSHost(host); err != nil {
		return err
	}
	if emptyPort {
		return ErrEmptyPort
	}
	if parsed.Scheme == "ws" && port == "80" || parsed.Scheme == "wss" && port == "443" {
		port = ""
	}
	if strings.ContainsRune(host, ':') {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	parsed.Host = host
	return nil
}
