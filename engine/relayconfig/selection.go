package relayconfig

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

var (
	// ErrDuplicateRelayIdentity reports that two selected relay URLs resolve
	// to the same relay identity (for example, differing only by query parameters).
	ErrDuplicateRelayIdentity = relayset.ErrDuplicateRelayIdentity
	// ErrReservedRelayQuery reports that a relay URL includes the share_id
	// query parameter reserved for per-share routing.
	ErrReservedRelayQuery = relayset.ErrReservedRelayQuery
	// ErrTooManyRelays reports that a share selected more than the maximum
	// number of relay endpoints.
	ErrTooManyRelays = fmt.Errorf("select at most %d relays", relayset.MaximumEndpoints)

	errEmptyRelayPort = errors.New(`port cannot be empty; remove the trailing ":" or specify a port`)
	errDiscoveryQuery = errors.New("relay discovery does not accept query parameters; use the relay base URL")
)

func ShareIntent(config Config, override []string) (relayprofile.Intent, error) {
	var candidates []relayprofile.Candidate
	if len(override) > 0 || len(config.ActiveRelays) > 0 {
		var err error
		candidates, err = SelectRelays(config, override)
		if err != nil {
			return relayprofile.Intent{}, err
		}
	}
	var intent relayprofile.Intent
	switch {
	case len(override) > 0:
		intent = relayprofile.UseExplicit(candidates)
	case config.ConfiguredOnly:
		intent = relayprofile.OnlyConfigured(candidates)
	default:
		intent = relayprofile.Plan(candidates)
	}
	if !config.CommunityEnabled() {
		intent = intent.WithoutCommunity()
	}
	if err := intent.Validate(); err != nil {
		return relayprofile.Intent{}, errors.Join(ErrConfig, err)
	}
	return intent, nil
}

// SelectRelays treats a saved list or explicit override as the complete allowed
// set. No infrastructure is added implicitly, including development listeners.
func SelectRelays(config Config, override []string) ([]relayprofile.Candidate, error) {
	saved := config.Profiles
	if len(override) == 0 {
		override = config.ActiveRelays
	}
	if len(override) == 0 {
		return nil, errors.Join(ErrConfig, relayprofile.ErrCandidatesRequired)
	}
	profiles := make(map[string]relayprofile.Candidate, len(saved))
	for _, candidate := range saved {
		endpoint, err := validateRelayAddress(candidate.PublicURL)
		if err != nil {
			return nil, err
		}
		profiles[endpoint.DialURL] = candidate
	}
	candidates := make([]relayprofile.Candidate, 0, len(override))
	seen := make(map[string]bool, len(override))
	for _, address := range override {
		endpoint, err := validateRelayAddress(address)
		if err != nil {
			return nil, err
		}
		if seen[endpoint.DialURL] {
			continue
		}
		seen[endpoint.DialURL] = true
		// Identity excludes queries for protocol proofs. Credential matching must
		// retain those queries so another routing target cannot inherit authority.
		profile := profiles[endpoint.DialURL]
		profile.PublicURL = address
		candidates = append(candidates, profile)
	}
	if _, err := relayprofile.PublicURLs(candidates); err != nil {
		if errors.Is(err, ErrDuplicateRelayIdentity) {
			return nil, duplicateRelayIdentityError()
		}
		return nil, ErrConfig
	}
	if len(candidates) > relayset.MaximumEndpoints {
		return nil, tooManyActiveRelaysError()
	}
	return candidates, nil
}

// ValidateRelayURL applies the saved profile rules without requiring a saved
// relay. Invalid addresses, empty ports, and reserved share_id parameters match
// ErrRelayURL.
func ValidateRelayURL(address string) error {
	_, err := validateRelayAddress(address)
	return err
}

// ValidateDiscoveryRelayURL validates a relay base URL for /.well-known/windshare
// discovery. It layers discovery-specific rules (no literal whitespace or BOMs
// anywhere in the address, and no query parameters) on top of ValidateRelayURL
// so every ErrRelayURL diagnostic shares the same structured taxonomy.
func ValidateDiscoveryRelayURL(address string) error {
	if strings.ContainsFunc(address, forbiddenURLWhitespaceRune) {
		return relayAddressError{cause: v2.ErrRelayEndpointWhitespace}
	}
	base, query, hasQuery := strings.Cut(address, "?")
	if hasQuery && (!utf8.ValidString(query) || strings.ContainsAny(query, `#\`) || containsASCIIControl(query)) {
		// Preserve fragment, backslash, control-byte, and invalid-UTF-8
		// diagnostics even when they appear after "?".
		if _, err := validateRelayAddress(address); err != nil {
			return err
		}
	}
	if _, err := validateRelayAddress(base); err != nil {
		return err
	}
	if hasQuery {
		return relayAddressError{cause: errDiscoveryQuery}
	}
	return nil
}

func validateRelayAddress(address string) (v2.RelayEndpoint, error) {
	endpoint, err := v2.NormalizeRelayEndpoint(address)
	if err != nil {
		return v2.RelayEndpoint{}, relayAddressError{cause: err}
	}
	// Go's url.URL.Port returns "" for trailing-colon hosts like "https://host:"
	// and "https://[::1]:"; reject them across all relay commands and saved configs.
	if parsed, err := url.Parse(address); err == nil && strings.HasSuffix(parsed.Host, ":") {
		return v2.RelayEndpoint{}, relayAddressError{cause: errEmptyRelayPort}
	}
	if err := (relayset.Candidate{PublicURL: address}).Validate(); errors.Is(err, ErrReservedRelayQuery) {
		return v2.RelayEndpoint{}, relayAddressError{cause: ErrReservedRelayQuery}
	}
	return endpoint, nil
}

func containsASCIIControl(raw string) bool {
	for index := range len(raw) {
		if raw[index] <= 0x1f || raw[index] == 0x7f {
			return true
		}
	}
	return false
}

func duplicateRelayIdentityError() error {
	return configDiagnosticError{
		detail: ErrDuplicateRelayIdentity.Error(),
		reason: ReasonDuplicateRelayIdentity,
		cause:  ErrDuplicateRelayIdentity,
	}
}

func tooManyActiveRelaysError() error {
	return configDiagnosticError{
		detail: ErrTooManyRelays.Error(),
		reason: ReasonTooManyActiveRelays,
		cause:  ErrTooManyRelays,
	}
}

// RelayRouteGuidance applies to an observed HTTP failure. The same spelling can
// still name a working mount or an unused profile.
func RelayRouteGuidance(hint networkendpoint.RelayBaseHint) string {
	message := "WebSocket upgrade returned HTTP 404. Use the advertised relay_url"
	if hint.URL() != "" {
		message += fmt.Sprintf(" (check base %q)", hint.URL())
	}
	return message + ". Keep any routing query. For saved settings, update the matching profiles[].url and active_relays[] together."
}

// Preserve the domain cause while presenting only the address detail relevant
// to repair; protocol wrapper errors are not useful configuration instructions.
type relayAddressError struct{ cause error }

func (err relayAddressError) Error() string {
	var detail string
	switch {
	case errors.Is(err.cause, v2.ErrRelayEndpointWhitespace):
		detail = urlWhitespaceDetail
	case errors.Is(err.cause, errEmptyRelayPort):
		detail = errEmptyRelayPort.Error()
	case errors.Is(err.cause, errDiscoveryQuery):
		detail = errDiscoveryQuery.Error()
	case errors.Is(err.cause, ErrReservedRelayQuery):
		detail = `cannot include reserved "` + v2.ShareRouteQuery + `" query parameter`
	default:
		if host, ok := errors.AsType[*networkendpoint.NumericHostError](err.cause); ok {
			detail = fmt.Sprintf("host %q ends in a number; use a DNS name or a canonical IP address", host.Host)
		} else {
			detail = "not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"
		}
	}
	return ErrRelayURL.Error() + ": " + detail
}

func (err relayAddressError) structuredReason() (FailureReason, string) {
	if host, ok := errors.AsType[*networkendpoint.NumericHostError](err.cause); ok {
		return ReasonRelayNumericHost, host.Host
	}
	switch {
	case errors.Is(err.cause, v2.ErrRelayEndpointWhitespace):
		return ReasonRelayWhitespace, ""
	case errors.Is(err.cause, errEmptyRelayPort):
		return ReasonRelayEmptyPort, ""
	case errors.Is(err.cause, errDiscoveryQuery):
		return ReasonRelayDiscoveryQuery, ""
	case errors.Is(err.cause, ErrReservedRelayQuery):
		return ReasonRelayReservedQuery, ""
	default:
		return ReasonRelayURLFormat, ""
	}
}

func (err relayAddressError) Is(target error) bool { return target == ErrRelayURL }
func (err relayAddressError) Unwrap() error        { return err.cause }
