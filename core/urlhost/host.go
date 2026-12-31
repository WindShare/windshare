// Package urlhost normalizes URL domain names without acquiring network capabilities.
package urlhost

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

var ErrInvalidHost = errors.New("invalid URL host")

const (
	punycodePrefix            = "xn--"
	hexNumberPrefix           = "0x"
	forbiddenDomainCodePoints = " #/:<>?@[\\]^|%"
)

// URL lookup uses compatibility mapping without DNS registration's hyphen or
// length restrictions. Relay endpoints apply their DNS limits after conversion.
// Go's BidiRule additionally refuses mixed-direction names some browsers accept.
var lookupProfile = idna.New(
	idna.MapForLookup(),
	idna.Transitional(false),
	idna.StrictDomainName(false),
	idna.CheckHyphens(false),
	idna.CheckJoiners(true),
	idna.BidiRule(),
	idna.VerifyDNSLength(false),
)

// NormalizeBrowserHost normalizes the host of a copied URL. A browser can
// expand IPv4 shorthand before deriving an implicit relay. Configured endpoints
// use Normalize instead so their validators can reject ambiguous spellings.
func NormalizeBrowserHost(u *url.URL) error {
	// IDNA can turn Unicode into a numeric host. Do not commit that change
	// until the resulting IPv4 spelling has also passed validation.
	normalized := *u
	if err := Normalize(&normalized); err != nil {
		return err
	}
	hostname := normalized.Hostname()
	if isSpecialScheme(u.Scheme) && !strings.HasPrefix(normalized.Host, "[") && EndsInNumber(hostname) {
		if ip, err := netip.ParseAddr(hostname); err == nil && ip.Is4() {
			u.Host = strings.TrimSuffix(normalized.Host, ":")
			return nil
		}
		ip, err := parseIPv4(hostname)
		if err != nil {
			return err
		}
		normalized.Host = unbracketedHost(ip.String(), normalized.Port())
	}
	u.Host = normalized.Host
	return nil
}

// Only WHATWG special schemes interpret numeric labels as IPv4. In a
// non-special URL such as custom://relay.123 the host is opaque.
func isSpecialScheme(scheme string) bool {
	switch strings.ToLower(scheme) {
	case "ftp", "file", "http", "https", "ws", "wss":
		return true
	default:
		return false
	}
}

// Normalize gives Unicode and Punycode spellings one domain representation.
// It changes only the host: paths and query credentials retain their exact bytes.
// ASCII hosts without A-labels, including IP literals, need no IDNA processing.
func Normalize(u *url.URL) error {
	hostname := u.Hostname()
	if hostname == "" {
		return ErrInvalidHost
	}
	if strings.HasPrefix(u.Host, "[") {
		// Brackets enclose IP literals (RFC 3986 / WHATWG IPv6), never IDNA
		// domains. Returning before IDNA also ensures Normalize never strips
		// brackets from u.Host and bypasses downstream bracket checks.
		if needsIDNA(hostname) {
			return ErrInvalidHost
		}
		return nil
	}
	if !needsIDNA(hostname) {
		return nil
	}
	// A trailing Punycode delimiter represents only ASCII (or an empty label).
	// Reject it even beside a Unicode label, before conversion can erase it.
	for label := range strings.SplitSeq(hostname, ".") {
		if len(label) >= len(punycodePrefix) && strings.EqualFold(label[:len(punycodePrefix)], punycodePrefix) &&
			strings.HasSuffix(label, "-") {
			return ErrInvalidHost
		}
	}
	converted, err := lookupProfile.ToASCII(hostname)
	if err != nil {
		return err
	}
	// An A-label must encode an actual Unicode label. The library accepts an
	// empty Punycode suffix and can erase it; accepting that would rename a host.
	if isASCII(hostname) && !strings.EqualFold(hostname, converted) {
		return ErrInvalidHost
	}
	// Ignored characters can erase the entire domain; compatibility characters
	// can become URL delimiters. Neither may change the URL's authority structure.
	if converted == "" || strings.ContainsFunc(converted, func(r rune) bool {
		return r <= 0x20 || r == 0x7f || strings.ContainsRune(forbiddenDomainCodePoints, r)
	}) {
		return ErrInvalidHost
	}
	u.Host = unbracketedHost(converted, u.Port())
	return nil
}

func unbracketedHost(hostname, port string) string {
	if port == "" {
		return hostname
	}
	return hostname + ":" + port
}

func isASCII(value string) bool {
	for index := range len(value) {
		if value[index] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func needsIDNA(host string) bool {
	for index := range len(host) {
		if host[index] >= utf8.RuneSelf {
			return true
		}
		if (index == 0 || host[index-1] == '.') &&
			len(host)-index >= len(punycodePrefix) &&
			strings.EqualFold(host[index:index+len(punycodePrefix)], punycodePrefix) {
			return true
		}
	}
	return false
}

// EndsInNumber applies the WHATWG URL host rule: a host whose last label
// (ignoring a single trailing dot) is a decimal or 0x-prefixed hex number is
// parsed as IPv4 by browsers and Rust's url crate, so they either rewrite it
// (127.1 -> 127.0.0.1, 0x7f.0.0.1 -> 127.0.0.1, 192.0.2.1. -> 192.0.2.1) or
// reject it (relay.123, 192.0.2.256). Go would instead treat it as a DNS name
// under an identity no other runtime produces. Callers should handle canonical
// IPv4 literals before applying this check.
func EndsInNumber(hostname string) bool {
	name := strings.TrimSuffix(hostname, ".")
	last := name[strings.LastIndexByte(name, '.')+1:]
	if last == "" {
		return false
	}
	if len(last) >= len(hexNumberPrefix) && strings.EqualFold(last[:len(hexNumberPrefix)], hexNumberPrefix) {
		digits := last[len(hexNumberPrefix):]
		for index := range len(digits) {
			if !isASCIIHex(digits[index]) {
				return false
			}
		}
		return true
	}
	for index := range len(last) {
		if last[index] < '0' || last[index] > '9' {
			return false
		}
	}
	return true
}

func isASCIIHex(character byte) bool {
	return character >= '0' && character <= '9' || character >= 'a' && character <= 'f' ||
		character >= 'A' && character <= 'F'
}
