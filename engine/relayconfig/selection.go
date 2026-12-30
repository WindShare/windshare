package relayconfig

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/relayprofile"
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
)

// An unescaped address in a saved file can name two different deployments.
// Disable it like any other deselected relay. Keep the profile intact for
// removal or fresh authorization, including across unrelated settings edits.
func (c *Config) disableUnboundRelays() []int {
	if len(c.ActiveRelays) == 0 {
		return nil
	}
	blocked := make(map[string]bool)
	for _, p := range c.Profiles {
		if ambiguousRelayPath(p.PublicURL) {
			endpoint, _ := networkendpoint.NormalizeRelay(p.PublicURL) // validated on decode
			blocked[endpoint.DialURL] = true
		}
	}
	var skipped []int
	enabled := c.ActiveRelays[:0]
	for index, address := range c.ActiveRelays {
		ambiguous := ambiguousRelayPath(address)
		if !ambiguous && len(blocked) != 0 {
			endpoint, _ := networkendpoint.NormalizeRelay(address)
			ambiguous = blocked[endpoint.DialURL]
		}
		if !ambiguous {
			enabled = append(enabled, address)
			continue
		}
		skipped = append(skipped, index)
		slog.Debug("relay_disabled", "reason", "ambiguous_saved_path", "selection_index", index)
	}
	clear(c.ActiveRelays[len(enabled):])
	c.ActiveRelays = enabled
	return skipped
}

func ambiguousRelayPath(address string) bool {
	return networkendpoint.ExplicitRelayBase(address) != address
}

// ErrRelayReauthorization requires a fresh grant for a path whose saved
// spelling no longer establishes which deployment the user authorized.
var ErrRelayReauthorization = preferenceError{message: "saved relay path is ambiguous. Remove the relay and add it again with the intended address"}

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
		if errors.Is(err, relayprofile.ErrCandidatesRequired) && config.AllRelaysNeedReauthorization() {
			return relayprofile.Intent{}, errors.Join(ErrConfig, ErrRelayReauthorization, err)
		}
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
		profile, found := profiles[endpoint.DialURL]
		if found && ambiguousRelayPath(profile.PublicURL) {
			return nil, ErrRelayReauthorization
		}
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

// NormalizeRelayURL validates address with the saved profile rules and returns
// its canonical endpoint. Invalid addresses, invalid or empty ports, whitespace,
// and reserved share_id parameters match ErrRelayURL.
func NormalizeRelayURL(address string) (networkendpoint.Relay, error) {
	return validateRelayAddress(address)
}

// ValidateRelayURL applies the saved profile rules without requiring a saved
// relay. Invalid addresses, invalid or empty ports, whitespace, and reserved
// share_id parameters match ErrRelayURL.
func ValidateRelayURL(address string) error {
	_, err := validateRelayAddress(address)
	return err
}

func validateRelayAddress(address string) (networkendpoint.Relay, error) {
	endpoint, err := networkendpoint.NormalizeRelay(address)
	if err != nil {
		return networkendpoint.Relay{}, relayAddressError{cause: err}
	}
	if err := (relayset.Candidate{PublicURL: address}).Validate(); errors.Is(err, ErrReservedRelayQuery) {
		return networkendpoint.Relay{}, relayAddressError{cause: ErrReservedRelayQuery}
	}
	return endpoint, nil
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
	if host, ok := errors.AsType[*networkendpoint.NumericHostError](err.cause); ok {
		detail = fmt.Sprintf("host %q ends in a number; use a DNS name or a canonical IP address", host.Host)
	} else {
		switch {
		case errors.Is(err.cause, networkendpoint.ErrWhitespace):
			detail = urlWhitespaceDetail
		case errors.Is(err.cause, networkendpoint.ErrEmptyPort):
			detail = emptyPortDetail
		case errors.Is(err.cause, networkendpoint.ErrInvalidPort):
			detail = invalidPortDetail
		case errors.Is(err.cause, ErrReservedRelayQuery):
			detail = `cannot include reserved "` + networkendpoint.ShareRouteQuery + `" query parameter`
		default:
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
	case errors.Is(err.cause, networkendpoint.ErrWhitespace):
		return ReasonRelayWhitespace, ""
	case errors.Is(err.cause, networkendpoint.ErrEmptyPort):
		return ReasonRelayEmptyPort, ""
	case errors.Is(err.cause, networkendpoint.ErrInvalidPort):
		return ReasonRelayInvalidPort, ""
	case errors.Is(err.cause, ErrReservedRelayQuery):
		return ReasonRelayReservedQuery, ""
	default:
		return ReasonRelayURLFormat, ""
	}
}

func (err relayAddressError) Is(target error) bool { return target == ErrRelayURL }
func (err relayAddressError) Unwrap() error        { return err.cause }
