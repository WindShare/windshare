package community

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/engine/relayprofile"
)

// Startup belongs to one share. A seed never owns credentials, a registration
// or a link hint. Publish the actual endpoint and its dial policy together so
// every consumer observes the same verified identity.
type Startup struct {
	Lookup   func(context.Context) (relayplan.Candidate, relayprofile.Registration)
	Standbys func(relayplan.Candidate) []Relay
	resolved atomic.Pointer[[]Relay]
}

type Relay struct {
	Candidate    relayplan.Candidate
	Registration relayprofile.Registration
}

func (r Relay) valid() bool {
	c, reg := r.Candidate, r.Registration
	if c.Source != relayplan.Community || !c.Verified || c.URL != reg.PublicURL || reg.Community == nil {
		return false
	}
	_, err := relayprofile.RegistrationURLs([]relayprofile.Registration{reg})
	return err == nil
}

func (s *Startup) Resolve(ctx context.Context) (relayplan.Candidate, bool) {
	c, reg := s.Lookup(ctx)
	first := []Relay{{c, reg}}
	if ctx.Err() != nil || !first[0].valid() {
		return relayplan.Candidate{}, false
	}
	return c, s.resolved.CompareAndSwap(nil, &first)
}

// Registration, health and publication can read bindings concurrently. Extend
// the immutable snapshot before any standby is handed to the sender.
func (s *Startup) ResolveStandbys(ctx context.Context) []relayplan.Candidate {
	first := s.resolved.Load()
	if first == nil || len(*first) != 1 || s.Standbys == nil || ctx.Err() != nil {
		return nil
	}
	bindings := slices.Clone(*first)
	var candidates []relayplan.Candidate
	for _, relay := range s.Standbys(bindings[0].Candidate) {
		if !relay.valid() || slices.ContainsFunc(bindings, func(r Relay) bool {
			return r.Candidate.Identity == relay.Candidate.Identity || r.Candidate.URL == relay.Candidate.URL
		}) {
			continue
		}
		bindings = append(bindings, relay)
		candidates = append(candidates, relay.Candidate)
	}
	if ctx.Err() != nil || !s.resolved.CompareAndSwap(first, &bindings) {
		return nil
	}
	return candidates
}

func (s *Startup) bindings() []Relay {
	if s == nil {
		return nil
	}
	if relays := s.resolved.Load(); relays != nil {
		return *relays
	}
	return nil
}

func (s *Startup) Resolved(url string) *Relay {
	relays := s.bindings()
	for i := range relays {
		if relays[i].Candidate.URL == url {
			return &relays[i]
		}
	}
	return nil
}

// Only the sender's frozen selection determines which bindings were published.
func (s *Startup) AppendCandidates(network []relayplan.Candidate) []relayplan.Candidate {
	for _, relay := range s.bindings() {
		network = append(network, relay.Candidate)
	}
	return network
}
