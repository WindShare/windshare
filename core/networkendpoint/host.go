package networkendpoint

import (
	"fmt"
	"strings"

	"github.com/windshare/windshare/core/urlhost"
)

// NumericHostError preserves the host that WHATWG attempts to parse as IPv4
// rather than DNS. Callers can explain the rejection without parsing
// an error message or exposing the URL's credentials.
type NumericHostError struct {
	Host string
}

func (err *NumericHostError) Error() string {
	return fmt.Sprintf("%s: host %q ends in a number", ErrInvalid, err.Host)
}

func (err *NumericHostError) Unwrap() error { return ErrInvalid }

// ValidateDNSHost enforces WindShare's shared ASCII DNS and WHATWG numeric-host
// contract across relay, STUN, and discovery origins.
func ValidateDNSHost(hostname string) error {
	if !validDNSName(hostname) {
		return fmt.Errorf("%w: invalid DNS host", ErrInvalid)
	}
	if urlhost.EndsInNumber(hostname) {
		return &NumericHostError{Host: hostname}
	}
	return nil
}

func validDNSName(hostname string) bool {
	name := strings.TrimSuffix(hostname, ".")
	if name == "" || len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") ||
			strings.HasSuffix(label, "-") ||
			len(label) > 3 && label[2:4] == "--" && !strings.HasPrefix(label, "xn--") {
			return false
		}
		for index := range len(label) {
			if !asciiAlphaNumeric(label[index]) && label[index] != '-' {
				return false
			}
		}
	}
	return true
}
