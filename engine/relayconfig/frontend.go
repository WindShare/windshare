package relayconfig

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/windshare/windshare/core/urlhost"
)

var ErrFrontURL = errors.New("invalid frontend URL")

const maximumPort = 65535

// frontURLError marks a frontend validation diagnostic authored by relayconfig
// so external wrappers around ErrFrontURL cannot inject arbitrary text.
type frontURLError struct {
	detail string
	reason FailureReason
}

func (err frontURLError) Error() string        { return ErrFrontURL.Error() + ": " + err.detail }
func (err frontURLError) Is(target error) bool { return target == ErrFrontURL }

// Reject literal whitespace rather than rewriting the saved address: capability
// construction trims some copied characters and encodes others into the path.
// Explicitly escaped path characters remain part of the configured address.
func ValidateFrontURL(raw string) error {
	if strings.IndexFunc(raw, forbiddenFrontURLRune) >= 0 {
		return frontURLError{
			detail: "contains whitespace or invisible spacing; remove it from the address",
			reason: ReasonFrontendWhitespace,
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		strings.ContainsAny(raw, `#\`) || strings.HasSuffix(u.Host, ":") {
		return frontURLError{
			detail: "expected an absolute HTTP(S) base URL without credentials, query or fragment",
			reason: ReasonFrontendURLFormat,
		}
	}
	if err := urlhost.Normalize(u); err != nil {
		return frontURLError{
			detail: "invalid host",
			reason: ReasonFrontendInvalidHost,
		}
	}
	if port := u.Port(); port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value <= 0 || value > maximumPort {
			return frontURLError{
				detail: fmt.Sprintf("port must be between 1 and %d", maximumPort),
				reason: ReasonFrontendInvalidPort,
			}
		}
	}
	return nil
}

func forbiddenFrontURLRune(r rune) bool {
	// Copied-link parsing trims BOM even though Unicode does not classify it as whitespace.
	return unicode.IsSpace(r) || r == '\ufeff'
}
