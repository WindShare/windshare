package networkendpoint

import (
	"crypto/sha256"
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

const (
	WebSocketPath       = "/v2/ws"
	ShareRouteQuery     = "share_id"
	relayIdentityDomain = "windshare/v2 relay-identity\x00"
)

var ErrInvalid = errors.New("invalid network endpoint")

// ErrWhitespace identifies rejected literal whitespace or BOM spacing at the
// validation source so callers can report spacing problems without guessing.
var ErrWhitespace = fmt.Errorf("%w: relay whitespace", ErrInvalid)

// ErrEmptyPort identifies an authority with a trailing ":" and no port digits
// (for example, "https://relay.example:" or "https://[::1]:").
var ErrEmptyPort = fmt.Errorf("%w: relay empty port", ErrInvalid)

// ErrInvalidPort identifies an explicit port outside 1..65535 (for example,
// ":0" or ":65536").
var ErrInvalidPort = fmt.Errorf("%w: relay port", ErrInvalid)

type Relay struct {
	DialURL     string
	IdentityURL string
	Identity    [sha256.Size]byte
}

// NormalizeRelay is the single production implementation of the
// endpoint bytes signed by registration and stop. Query credentials remain on
// DialURL but are deliberately excluded from the long-lived relay identity.
func NormalizeRelay(raw string) (Relay, error) {
	if raw == "" || !utf8.ValidString(raw) {
		return Relay{}, fmt.Errorf("%w: relay base spelling", ErrInvalid)
	}
	// Reject literal whitespace and BOMs anywhere in the address rather than
	// percent-encoding them into paths or failing with generic parse errors;
	// callers that need spaces in a mount path must percent-encode them (%20).
	if strings.ContainsFunc(raw, forbiddenWhitespace) {
		return Relay{}, ErrWhitespace
	}
	if strings.ContainsRune(raw, '\\') {
		return Relay{}, fmt.Errorf("%w: relay base spelling", ErrInvalid)
	}
	for index := range len(raw) {
		if raw[index] <= 0x1f || raw[index] == 0x7f {
			return Relay{}, fmt.Errorf("%w: relay base control byte", ErrInvalid)
		}
	}
	if strings.ContainsRune(raw, '#') {
		return Relay{}, fmt.Errorf("%w: relay fragment", ErrInvalid)
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" || parsed.User != nil {
		return Relay{}, fmt.Errorf("%w: relay base URL", ErrInvalid)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "ws":
		parsed.Scheme = "ws"
	case "https", "wss":
		parsed.Scheme = "wss"
	default:
		return Relay{}, fmt.Errorf("%w: relay scheme", ErrInvalid)
	}
	if err := canonicalizeRelayAuthority(parsed); err != nil {
		return Relay{}, err
	}
	escapedPath := spelledEscapedPath(parsed)
	for segment := range strings.SplitSeq(escapedPath, "/") {
		decoded, decodeErr := url.PathUnescape(segment)
		if decodeErr != nil || !utf8.ValidString(decoded) || decoded == "." || decoded == ".." {
			return Relay{}, fmt.Errorf("%w: relay base path", ErrInvalid)
		}
	}
	if parsed.ForceQuery || !validRelayQuery(parsed.RawQuery) {
		return Relay{}, fmt.Errorf("%w: relay query", ErrInvalid)
	}
	path := parsed.Path
	if trimmedEscapedPath, ok := strings.CutSuffix(escapedPath, "/"); ok {
		escapedPath = trimmedEscapedPath
		path = strings.TrimSuffix(path, "/")
	}
	parsed.Path = path + WebSocketPath
	parsed.RawPath = escapedPath + WebSocketPath
	parsed.Fragment, parsed.RawFragment = "", ""

	identityURL := *parsed
	identityURL.RawQuery = ""
	identityURL.ForceQuery = false
	identityASCII := identityURL.String()
	digest := sha256.Sum256(append([]byte(relayIdentityDomain), identityASCII...))
	return Relay{DialURL: parsed.String(), IdentityURL: identityASCII, Identity: digest}, nil
}

// spelledEscapedPath escapes only the bytes the caller left literal. Go's
// EscapedPath decodes and re-escapes the whole path once any byte (such as a
// raw non-ASCII letter) is outside its valid set, which turns %2F into a
// separator and drops other escapes that Web, the native relay and the network
// authority keep verbatim in the signed identity.
func spelledEscapedPath(parsed *url.URL) string {
	raw := parsed.RawPath
	if raw == "" {
		// url.Parse leaves RawPath empty only when Go's escaping equals the input.
		return parsed.EscapedPath()
	}
	var escaped strings.Builder
	for index := range len(raw) {
		character := raw[index]
		if character == '%' || character == '/' || asciiAlphaNumeric(character) ||
			strings.IndexByte(literalPathBytes, character) >= 0 {
			escaped.WriteByte(character)
			continue
		}
		fmt.Fprintf(&escaped, "%%%02X", character)
	}
	return escaped.String()
}

// literalPathBytes are the punctuation bytes Go's net/url validEncoded (in
// encodePath mode) keeps unescaped in a raw path. This set must stay identical
// to Go's validEncoded so the rebuilt RawPath is accepted by url.URL.EscapedPath
// and round-trips verbatim through URL.String.
const literalPathBytes = "-._~!$&'()*+,;=:@[]"

func forbiddenWhitespace(character rune) bool {
	// Copied URLs can carry BOM even though Unicode does not classify it as space.
	return unicode.IsSpace(character) || character == '\ufeff'
}

func canonicalizeRelayAuthority(parsed *url.URL) error {
	// Capture an empty trailing-colon port before urlhost.Normalize rewrites
	// Unicode hosts (which omits empty ports when reassembling u.Host).
	emptyPort := strings.HasSuffix(parsed.Host, ":")
	if err := urlhost.Normalize(parsed); err != nil {
		return fmt.Errorf("%w: relay host", ErrInvalid)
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
		return fmt.Errorf("%w: bracketed relay host must be an IPv6 literal", ErrInvalid)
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

func validRelayQuery(query string) bool {
	for index := 0; index < len(query); index++ {
		character := query[index]
		if character >= utf8.RuneSelf {
			return false
		}
		if character == '%' {
			if index+2 >= len(query) || !asciiHex(query[index+1]) || !asciiHex(query[index+2]) {
				return false
			}
			index += 2
			continue
		}
		if !asciiAlphaNumeric(character) && !strings.ContainsRune("-._~!$&()*+,;=:@/?", rune(character)) {
			return false
		}
	}
	return true
}

func asciiAlphaNumeric(character byte) bool {
	return character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
		character >= '0' && character <= '9'
}

func asciiHex(character byte) bool {
	return character >= '0' && character <= '9' || character >= 'a' && character <= 'f' ||
		character >= 'A' && character <= 'F'
}
