package networkendpoint

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

const (
	WebSocketPath       = "/v2/ws"
	ShareRouteQuery     = "share_id"
	relayIdentityDomain = "windshare/v2 relay-identity\x00"
)

type Relay struct {
	DialURL     string
	IdentityURL string
	Identity    [sha256.Size]byte
}

// NormalizeRelay is the single production implementation of the
// endpoint bytes signed by registration and stop. Query credentials remain on
// DialURL but are deliberately excluded from the long-lived relay identity.
func NormalizeRelay(raw string) (Relay, error) {
	parsed, err := parseWebSocketBase(raw)
	if err != nil {
		return Relay{}, err
	}
	escapedPath := escapedServicePath(*parsed)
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

// HasShareRoute checks a normalized relay URL before a share selects its own
// route. ParseQuery would discard pairs containing literal semicolons, which
// are valid in opaque admission credentials.
func HasShareRoute(dialURL string) bool {
	_, query, ok := strings.Cut(dialURL, "?")
	if !ok {
		return false
	}
	for pair := range strings.SplitSeq(query, "&") {
		key, _, _ := strings.Cut(pair, "=")
		if decoded, err := url.QueryUnescape(key); err != nil || decoded == ShareRouteQuery {
			return true
		}
	}
	return false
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

func asciiHex(character byte) bool {
	return character >= '0' && character <= '9' || character >= 'a' && character <= 'f' ||
		character >= 'A' && character <= 'F'
}
