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
	_, err := candidate.validatedEndpoint()
	return err
}

func (candidate Candidate) validatedEndpoint() (v2.RelayEndpoint, error) {
	endpoint, err := v2.NormalizeRelayEndpoint(candidate.PublicURL)
	if err != nil {
		return v2.RelayEndpoint{}, errors.Join(ErrCandidate, err)
	}
	if err := ValidateRegistrationQuery(endpoint.DialURL); err != nil {
		return v2.RelayEndpoint{}, err
	}
	// Dynamic authorization is acquired only for a registration attempt.
	if key, ok := candidate.Authorization.(StaticKey); ok && !key.Valid() {
		return v2.RelayEndpoint{}, ErrCandidate
	}
	return endpoint, nil
}

// ValidateRegistrationQuery accepts a normalized dial URL. The sender owns
// the share routing parameter even when its name is percent-encoded.
func ValidateRegistrationQuery(dialURL string) error {
	_, query, ok := strings.Cut(dialURL, "?")
	if !ok {
		return nil
	}
	for pair := range strings.SplitSeq(query, "&") {
		key, _, _ := strings.Cut(pair, "=")
		decoded, err := url.QueryUnescape(key)
		if err != nil {
			return ErrCandidate
		}
		if decoded == v2.ShareRouteQuery {
			return errors.Join(ErrCandidate, ErrReservedRelayQuery)
		}
	}
	return nil
}

// DuplicateRelayError locates both entries without exposing admission queries.
type DuplicateRelayError struct {
	First, Second int
}

func (*DuplicateRelayError) Error() string { return ErrDuplicateRelayIdentity.Error() }
func (*DuplicateRelayError) Unwrap() error { return ErrDuplicateRelayIdentity }

// PublicURLs validates the entire publication before any candidate can register.
// Aliases of the same relay identity would compete for one share's ownership.
func PublicURLs(candidates []Candidate) ([]string, error) {
	urls := make([]string, 0, len(candidates))
	seen := make(map[v2.RelayIdentity]int, len(candidates))
	for i, candidate := range candidates {
		endpoint, err := candidate.validatedEndpoint()
		if err != nil {
			return nil, err
		}
		if previous, duplicate := seen[endpoint.Identity]; duplicate {
			return nil, errors.Join(ErrCandidate, &DuplicateRelayError{First: previous, Second: i})
		}
		seen[endpoint.Identity] = i
		urls = append(urls, candidate.PublicURL)
	}
	return urls, nil
}

func (lifecycle *SenderLifecycle) dialOptions() relayv2.DialOptions {
	options := relayv2.DialOptions{
		HTTPClient:                   lifecycle.config.HTTPClient,
		LifecycleObservationCapacity: lifecycle.config.LifecycleObservationCapacity,
	}
	if origin := lifecycle.config.Origin; origin != "" {
		options.Header = http.Header{"Origin": {origin}}
	}
	return options
}

// Account tickets and anonymous attribution reservations belong to fresh
// registration. Only a configured local key can qualify for owner headroom.
func (lifecycle *SenderLifecycle) controlDialOptions() relayv2.DialOptions {
	key, _ := lifecycle.config.Candidate.Authorization.(StaticKey)
	return lifecycle.dialOptions().WithOwnerReserve(string(key))
}

func (lifecycle *SenderLifecycle) registrationDialOptions(authorization Authorization) relayv2.DialOptions {
	return lifecycle.dialOptions().WithBearer(authorization.Bearer)
}
