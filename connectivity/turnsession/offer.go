package turnsession

import (
	"slices"
	"time"

	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
)

// OfferGrant authorizes one accepted offer while it waits for local ICE capacity.
// Later rotations change what a new offer can bind without revoking this one.
type OfferGrant struct {
	id         p.TURNGrantID
	credential turngrant.Credential
	// Recovery can rebind a credential without moving its renewal threshold.
	renewAt time.Time
}

func (s *Sender) BindOffer(id p.TURNGrantID) (OfferGrant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return OfferGrant{}, false
	}
	return s.grants.bindOffer(id)
}

func (s *grantRegistry) bindOffer(id p.TURNGrantID) (OfferGrant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.issued[id]
	if !g.validAt(s.now()) {
		return OfferGrant{}, false
	}
	return g, true
}

func (g OfferGrant) ServiceID() string { return g.credential.ServiceID }

func (g OfferGrant) validAt(now time.Time) bool {
	expires := g.credential.ExpiresAt
	return g.ServiceID() != "" && (expires.IsZero() || now.Before(expires))
}

func (g OfferGrant) grant(remainingMS uint64) p.TURNGrant {
	c := g.credential
	return p.TURNGrant{
		GrantID: g.id, ServiceID: c.ServiceID, Role: c.Role, URLs: c.URLs,
		Username: c.Username, Password: c.Password, ValidForMS: remainingMS,
	}
}

// Only explicitly static credentials may advertise zero lifetime on the wire.
func (g OfferGrant) wireAt(now time.Time) (p.TURNGrant, bool) {
	if !g.validAt(now) {
		return p.TURNGrant{}, false
	}
	if g.credential.ExpiresAt.IsZero() {
		return g.grant(0), true
	}
	ms := g.credential.ExpiresAt.Sub(now).Milliseconds()
	if ms < 1 {
		return p.TURNGrant{}, false
	}
	grant := g.grant(uint64(ms))
	grant.RenewAfterMS = uint64(max(0, g.renewAt.Sub(now).Milliseconds()))
	return grant, true
}

// GrantAt supplies local ICE credentials. Wire TTL rounding does not shorten
// an offer already in flight, even during the last fraction of a millisecond.
func (g OfferGrant) GrantAt(now time.Time) (p.TURNGrant, bool) {
	if !g.validAt(now) {
		return p.TURNGrant{}, false
	}
	var remaining uint64
	if expires := g.credential.ExpiresAt; !expires.IsZero() {
		remaining = uint64(max(1, expires.Sub(now).Milliseconds()))
	}
	grant := g.grant(remaining)
	grant.URLs = slices.Clone(grant.URLs)
	return grant, true
}
