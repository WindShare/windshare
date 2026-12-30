package relayconfig

import (
	"errors"
	"fmt"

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

// NeedsMountReview distinguishes a blocked selection from an unrelated
// suspended entry, which must not change ordinary missing-relay guidance.
func NeedsMountReview(err error) bool {
	failure, ok := DescribeError(err)
	return ok && failure.Detail().Reason == ReasonAmbiguousRelayMount
}

func ShareIntent(config Config, override []string) (relayprofile.Intent, error) {
	candidates, reserved, err := config.shareCandidates(override)
	if err != nil {
		return relayprofile.Intent{}, err
	}
	if len(candidates) == 0 && reserved > 0 && (config.ConfiguredOnly || reserved == relayprofile.MaximumEndpoints) {
		return relayprofile.Intent{}, errors.Join(ambiguousMountError("active_relays"), relayprofile.ErrCandidatesRequired)
	}
	var intent relayprofile.Intent
	switch {
	case len(override) > 0:
		intent = relayprofile.UseExplicit(candidates)
	case config.ConfiguredOnly:
		intent = relayprofile.OnlyConfigured(candidates)
	default:
		intent = relayprofile.PlanWithReservations(candidates, reserved)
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
	candidates, _, err := config.shareCandidates(override)
	if err == nil && len(candidates) == 0 {
		return nil, errors.Join(ErrConfig, relayprofile.ErrCandidatesRequired)
	}
	return candidates, err
}

func (c Config) shareCandidates(override []string) ([]relayprofile.Candidate, int, error) {
	// An explicit caller can supply dial addresses without a saved settings
	// document. In that case there is no saved authority to attach.
	if len(override) == 0 && c.Profiles == nil {
		override = c.SelectionOrder
	}
	if len(override) == 0 && len(c.SelectionOrder) == 0 {
		return nil, 0, nil
	}
	var candidates []relayprofile.Candidate
	var reserved int
	var err error
	if len(override) > 0 {
		candidates, err = c.explicitCandidates(override)
	} else {
		candidates, reserved, err = c.savedCandidates()
	}
	if err != nil {
		if address, ok := errors.AsType[relayAddressError](err); ok {
			return nil, 0, address
		}
		return nil, 0, err
	}
	if _, err := relayprofile.PublicURLs(candidates); err != nil {
		if errors.Is(err, ErrDuplicateRelayIdentity) {
			return nil, 0, duplicateRelayIdentityError()
		}
		return nil, 0, ErrConfig
	}
	if len(candidates) > relayset.MaximumEndpoints {
		return nil, 0, tooManyActiveRelaysError()
	}
	return candidates, reserved, nil
}

func (c Config) savedCandidates() ([]relayprofile.Candidate, int, error) {
	v, err := c.mounts()
	if err != nil {
		return nil, 0, err
	}
	var candidates []relayprofile.Candidate
	for i, b := range v.bindings[:len(v.selections)] {
		if !b.ready {
			continue
		}
		p := c.Profiles[b.profile]
		p.PublicURL = c.SelectionOrder[i]
		candidates = append(candidates, p)
	}
	return candidates, v.reserved, nil
}

func (c Config) explicitCandidates(override []string) ([]relayprofile.Candidate, error) {
	t, err := c.profileMounts()
	if err != nil {
		return nil, err
	}
	candidates := make([]relayprofile.Candidate, 0, len(override))
	seen := make(map[string]bool, len(override))
	for _, ref := range override {
		ep, err := t.resolveTarget(ref)
		if err != nil {
			return nil, err
		}
		if seen[ep.dial] {
			continue
		}
		seen[ep.dial] = true
		var p relayprofile.Candidate
		if i := t.readyProfile(ep.dial); i >= 0 {
			p = c.Profiles[i]
		} else {
			for j, m := range t.profiles {
				if m.paused() && m.matches(ep.dial) && !addressOnly(c.Profiles[j]) {
					return nil, ambiguousMountError(fmt.Sprintf("profiles[%d].url", j))
				}
			}
		}
		p.PublicURL = ep.base
		candidates = append(candidates, p)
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
	if err := relayset.ValidateRegistrationQuery(endpoint.DialURL); err != nil {
		return networkendpoint.Relay{}, relayAddressError{cause: err}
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
