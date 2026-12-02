package relayset

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

const MaxAccessKeyBytes = 4096

var (
	ErrCandidate              = errors.New("invalid sender relay candidate")
	ErrDuplicateRelayIdentity = errors.New("multiple relay addresses target the same relay identity")
	ErrReservedRelayQuery     = errors.New(`relay URL cannot include reserved "` + v2.ShareRouteQuery + `" query parameter`)
)

// Candidate binds deployment registration authority to one public relay address.
// Only PublicURL may enter a capability; the token is not session/STOP authority.
type Candidate struct {
	PublicURL     string
	Authorization AuthorizationSource `json:"-"`
}

func (candidate Candidate) Validate() error {
	endpoint, err := v2.NormalizeRelayEndpoint(candidate.PublicURL)
	if err != nil {
		return errors.Join(ErrCandidate, err)
	}
	parsed, err := url.Parse(endpoint.DialURL)
	if err != nil {
		return ErrCandidate
	}
	for pair := range strings.SplitSeq(parsed.RawQuery, "&") {
		key, _, _ := strings.Cut(pair, "=")
		decoded, err := url.QueryUnescape(key)
		if err != nil {
			return ErrCandidate
		}
		if decoded == v2.ShareRouteQuery {
			return errors.Join(ErrCandidate, ErrReservedRelayQuery)
		}
	}
	// Dynamic authorization is acquired only for a registration attempt.
	if key, ok := candidate.Authorization.(StaticKey); ok && !validBearer(string(key)) {
		return ErrCandidate
	}
	return nil
}

// PublicURLs validates the entire publication before any candidate can register.
// Aliases of the same relay identity would compete for one share's ownership.
func PublicURLs(candidates []Candidate) ([]string, error) {
	urls := make([]string, 0, len(candidates))
	seen := make(map[v2.RelayIdentity]bool, len(candidates))
	for _, candidate := range candidates {
		if err := candidate.Validate(); err != nil {
			return nil, err
		}
		endpoint, _ := v2.NormalizeRelayEndpoint(candidate.PublicURL)
		if seen[endpoint.Identity] {
			return nil, errors.Join(ErrCandidate, ErrDuplicateRelayIdentity)
		}
		seen[endpoint.Identity] = true
		urls = append(urls, candidate.PublicURL)
	}
	return urls, nil
}

func (lifecycle *SenderLifecycle) dialOptions(resume bool, auth Authorization) relayv2.DialOptions {
	options := registrationDialOptions(lifecycle.config.LifecycleObservationCapacity, resume, auth)
	if lifecycle.config.HTTPClient != nil {
		options.HTTPClient = lifecycle.config.HTTPClient
	}
	if origin := lifecycle.config.Origin; origin != "" {
		if options.Header == nil {
			options.Header = make(http.Header)
		}
		options.Header.Set("Origin", origin)
	}
	return options
}

func registrationDialOptions(capacity int, resume bool, authorization Authorization) relayv2.DialOptions {
	options := relayv2.DialOptions{LifecycleObservationCapacity: capacity}
	if !resume && authorization.Bearer != "" {
		options.Header = http.Header{"Authorization": {"Bearer " + authorization.Bearer}}
		// Even same-host redirects can target another relay deployment. Credentials
		// authorize the configured candidate, never a redirect-selected endpoint.
		options.HTTPClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	return options
}
