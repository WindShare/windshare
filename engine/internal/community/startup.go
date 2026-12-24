package community

import (
	"context"
	"sync/atomic"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/engine/relayprofile"
)

// Startup belongs to one share. A seed never owns credentials, a registration
// or a link hint. Publish the actual endpoint and its dial policy together so
// every consumer observes the same verified identity.
type Startup struct {
	Lookup   func(context.Context) (relayplan.Candidate, relayprofile.Registration)
	resolved atomic.Pointer[Relay]
}

type Relay struct {
	Candidate    relayplan.Candidate
	Registration relayprofile.Registration
}

func (s *Startup) Resolve(ctx context.Context) (relayplan.Candidate, bool) {
	c, reg := s.Lookup(ctx)
	if ctx.Err() != nil || c.Source != relayplan.Community || !c.Verified || c.URL != reg.PublicURL || reg.Community == nil {
		return relayplan.Candidate{}, false
	}
	if _, err := relayprofile.RegistrationURLs([]relayprofile.Registration{reg}); err != nil {
		return relayplan.Candidate{}, false
	}
	return c, s.resolved.CompareAndSwap(nil, &Relay{c, reg})
}

// Resolved returns an immutable binding. Only the sender's frozen registration
// snapshot determines whether that binding made it into the published link.
func (s *Startup) Resolved() *Relay {
	if s == nil {
		return nil
	}
	return s.resolved.Load()
}
