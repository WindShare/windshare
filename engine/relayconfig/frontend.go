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

const (
	maximumPort         = 65535
	urlWhitespaceDetail = "contains whitespace or invisible spacing; remove it from the address"
	emptyPortDetail     = `port cannot be empty; remove the trailing ":" or specify a port`
)

var invalidPortDetail = fmt.Sprintf("port must be between 1 and %d", maximumPort)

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
	if strings.ContainsFunc(raw, forbiddenFrontURLRune) {
		return frontURLError{
			detail: urlWhitespaceDetail,
			reason: ReasonFrontendWhitespace,
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		strings.ContainsAny(raw, `#\`) {
		return frontURLError{
			detail: "expected an absolute HTTP(S) base URL without credentials, query or fragment",
			reason: ReasonFrontendURLFormat,
		}
	}
	if port := u.Port(); port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		if err != nil || value == 0 {
			return frontURLError{
				detail: invalidPortDetail,
				reason: ReasonFrontendInvalidPort,
			}
		}
	}
	// Require the exact canonical browser origin that Runtime.Plan derives so
	// admission and community-relay scope never disagree on ASCII hosts or
	// IPv6 zone literals. Checked after port validation so out-of-range ports
	// retain ReasonFrontendInvalidPort instead of collapsing into invalid host,
	// and before empty-port reporting so broken hosts keep ReasonFrontendInvalidHost.
	emptyPort := strings.HasSuffix(u.Host, ":")
	originCandidate := *u
	if emptyPort {
		originCandidate.Host = strings.TrimSuffix(originCandidate.Host, ":")
	}
	if _, err := urlhost.Origin(&originCandidate); err != nil {
		return frontURLError{
			detail: "invalid host",
			reason: ReasonFrontendInvalidHost,
		}
	}
	if emptyPort {
		return frontURLError{
			detail: emptyPortDetail,
			reason: ReasonFrontendEmptyPort,
		}
	}
	return nil
}

func forbiddenFrontURLRune(r rune) bool {
	// Copied-link parsing trims BOM even though Unicode does not classify it as whitespace.
	return unicode.IsSpace(r) || r == '\ufeff'
}
