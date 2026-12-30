package community

import (
	"context"
	"iter"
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
	Standbys func(context.Context) iter.Seq[[]relayplan.Candidate]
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
	return c, len(s.Bind(ctx, []Relay{{c, reg}})) != 0
}

// Registration, health and publication can read bindings concurrently. Extend
// the immutable snapshot before any standby is handed to the sender.
func (s *Startup) Bind(ctx context.Context, peers []Relay) []relayplan.Candidate {
	bindings := slices.Clone(s.bindings())
	var candidates []relayplan.Candidate
	for _, relay := range peers {
		if !relay.valid() || slices.ContainsFunc(bindings, func(r Relay) bool {
			return r.Candidate.Identity == relay.Candidate.Identity || r.Candidate.URL == relay.Candidate.URL
		}) {
			continue
		}
		bindings = append(bindings, relay)
		candidates = append(candidates, relay.Candidate)
	}
	if ctx.Err() != nil || len(candidates) == 0 {
		return nil
	}
	s.resolved.Store(&bindings)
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
