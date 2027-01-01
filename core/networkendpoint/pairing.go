package networkendpoint

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Pairing binds both WebSocket roles to the same HTTP service identity.
// A normalized address alone never authorizes forwarding device credentials.
type Pairing struct {
	BaseURL   string
	SenderURL string
	JoinURL   string
}

func NormalizePairing(raw string) (Pairing, error) {
	u, err := parseWebSocketBase(raw)
	if err != nil {
		return Pairing{}, err
	}
	// Queries can carry credentials or select another deployment. Silently
	// dropping them would authenticate a different service from the dial target.
	if u.ForceQuery || u.RawQuery != "" {
		return Pairing{}, fmt.Errorf("%w: pairing query", ErrInvalid)
	}
	baseScheme := "https"
	if u.Scheme == "ws" {
		addr, _ := netip.ParseAddr(u.Hostname())
		if u.Hostname() != "localhost" && !addr.IsLoopback() {
			return Pairing{}, fmt.Errorf("%w: pairing requires TLS", ErrInvalid)
		}
		baseScheme = "http"
	}
	mount, err := pairingMount(u)
	if err != nil {
		return Pairing{}, err
	}
	address := "://" + u.Host + mount
	return Pairing{
		BaseURL:   baseScheme + address,
		SenderURL: u.Scheme + address + "/sender",
		JoinURL:   u.Scheme + address + "/join",
	}, nil
}

func pairingMount(u *url.URL) (string, error) {
	// A second proxy decode must not introduce a separator.
	if !utf8.ValidString(u.Path) || strings.ContainsFunc(u.Path, unicode.IsControl) ||
		strings.ContainsAny(u.Path, "\\%?#") || strings.Contains(u.Path, "//") {
		return "", fmt.Errorf("%w: pairing mount", ErrInvalid)
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return "", fmt.Errorf("%w: pairing dot segment", ErrInvalid)
		}
	}
	return canonicalMountEscapes(strings.TrimSuffix(escapedServicePath(*u), "/"))
}

// RFC 3986 unreserved bytes have one spelling. Reserved bytes such as ';'
// can change routing when decoded, so keep their escapes in the identity.
func canonicalMountEscapes(path string) (string, error) {
	if !strings.Contains(path, "%") {
		return path, nil
	}
	var out strings.Builder
	out.Grow(len(path))
	for i := 0; i < len(path); {
		if path[i] != '%' {
			out.WriteByte(path[i])
			i++
			continue
		}
		// EscapedPath guarantees a complete, valid triplet.
		triplet := path[i : i+3]
		decoded, _ := url.PathUnescape(triplet)
		if decoded == "/" {
			return "", fmt.Errorf("%w: pairing path separator", ErrInvalid)
		}
		if asciiAlphaNumeric(decoded[0]) || strings.IndexByte("-._~", decoded[0]) >= 0 {
			out.WriteString(decoded)
		} else {
			out.WriteString(strings.ToUpper(triplet))
		}
		i += len(triplet)
	}
	return out.String(), nil
}
