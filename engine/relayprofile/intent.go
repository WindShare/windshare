package relayprofile

import (
	"errors"
	"slices"
)

var ErrCandidatesRequired = errors.New("relay intent excludes the built-in network but has no candidates")

type IntentMode uint8

const (
	Planned IntentMode = iota
	ConfiguredOnly
	Explicit
)

// Intent separates a user's complete explicit set from configured candidates
// supplemented by the application network. The zero value requests planning.
type Intent struct {
	communityOff  bool
	reservedSlots int
	mode          IntentMode
	candidates    []Candidate
}

func Plan(candidates []Candidate) Intent {
	return PlanWithReservations(candidates, 0)
}

// Suspending an enabled relay does not grant its slot to the built-in network.
func PlanWithReservations(candidates []Candidate, reserved int) Intent {
	return Intent{mode: Planned, candidates: slices.Clone(candidates), reservedSlots: reserved}
}
func (i Intent) ReservedSlots() int { return i.reservedSlots }
func OnlyConfigured(candidates []Candidate) Intent {
	return Intent{mode: ConfiguredOnly, candidates: slices.Clone(candidates)}
}
func UseExplicit(candidates []Candidate) Intent {
	return Intent{mode: Explicit, candidates: slices.Clone(candidates)}
}
func (i Intent) WithoutCommunity() Intent { i.communityOff = true; return i }
func (i Intent) CommunityAllowed() bool   { return !i.communityOff && i.mode == Planned }
func (i Intent) Mode() IntentMode         { return i.mode }
func (i Intent) Candidates() []Candidate  { return slices.Clone(i.candidates) }

// Validate distinguishes an impossible selection from unavailable infrastructure:
// retrying cannot supply candidates when the caller excludes the built-in network.
func (i Intent) Validate() error {
	if len(i.candidates) == 0 {
		if i.mode != Planned {
			return ErrCandidatesRequired
		}
		return nil
	}
	_, err := PublicURLs(i.candidates)
	return err
}
