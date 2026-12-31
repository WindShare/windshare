package relayprofile

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/serviceauthority"
)

type AuthorizationSource interface {
	ReserveRegistrationAuthorization() serviceauthority.RegistrationAuthorization
	ReserveRecoveryAuthorization() serviceauthority.RegistrationAuthorization
	InvalidateAnonymous()
	EligibleForShare() bool
}

// ReserveSource is nonblocking even when a network change needs a fresh proof.
type ReserveSource func() SourceReservation

// A held source stays reserved until the connection retires. Quota changes
// can be unbounded, unlike a shared proof or a timed verification retry.
type SourceReservation struct {
	Release    func()
	Changed    <-chan struct{}
	CheckDone  <-chan struct{}
	Failure    error
	RetryAfter time.Duration
}

type CommunityRoute struct {
	Client *http.Client
	Origin string
	Check  func(context.Context) (ReserveSource, error)
	Ready  atomic.Bool
}

type Registration struct {
	Community     *CommunityRoute `json:"-"`
	PublicURL     string
	Authorization AuthorizationSource `json:"-"`
}

func (candidate Candidate) Registration() Registration {
	return Registration{PublicURL: candidate.PublicURL, Authorization: relayset.StaticKey(candidate.AccessKey)}
}

func Registrations(profiles []Candidate) []Registration {
	candidates := make([]Registration, len(profiles))
	for i, profile := range profiles {
		candidates[i] = profile.Registration()
	}
	return candidates
}

func RegistrationURLs(candidates []Registration) ([]string, error) {
	native := make([]relayset.Candidate, len(candidates))
	for i, candidate := range candidates {
		// A community route owns its dial policy and uses anonymous admission.
		// Keep that invariant at the final boundary shared by all sender factories.
		if route := candidate.Community; route != nil && (candidate.Authorization != nil || route.Client == nil || route.Check == nil || route.Origin == "") {
			return nil, relayset.ErrCandidate
		}
		native[i] = relayset.Candidate{PublicURL: candidate.PublicURL, Authorization: candidate.Authorization}
	}
	return relayset.PublicURLs(native)
}
