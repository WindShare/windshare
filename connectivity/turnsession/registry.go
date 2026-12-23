package turnsession

import (
	"crypto/rand"
	"slices"
	"sync"
	"time"

	diag "github.com/windshare/windshare/core/diagnostics"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
)

const refreshInterval = 2 * time.Second

// The registry owns an authenticated session's credentials and the grant IDs
// that authorize offers. No issuer I/O holds its lock.
type grantRegistry struct {
	mu       sync.Mutex
	now      func() time.Time
	trace    turngrant.Trace
	issued   map[p.TURNGrantID]OfferGrant
	services map[string]*serviceGrants
}

type serviceGrants struct {
	latest, previous p.TURNGrantID
	refresh          time.Time
	pending          *credentialCall
	negotiation      negotiationHistory
}

func newGrantRegistry(trace turngrant.Trace, now func() time.Time) *grantRegistry {
	return &grantRegistry{
		now: now, trace: trace,
		issued:   make(map[p.TURNGrantID]OfferGrant),
		services: make(map[string]*serviceGrants),
	}
}

func (s *grantRegistry) service(id string) *serviceGrants {
	if s.services[id] == nil {
		s.services[id] = &serviceGrants{}
	}
	return s.services[id]
}

func (s *grantRegistry) lookup(id p.TURNGrantID) (p.TURNGrant, bool) {
	offer := s.issued[id]
	now := s.now()
	if !offer.validAt(now) {
		delete(s.issued, id)
		return p.TURNGrant{}, false
	}
	return offer.wireAt(now)
}

// A new negotiation needs enough remaining lifetime to finish before expiry.
// Offers already carrying this ID keep their authorization until actual expiry.
func (s *grantRegistry) reusable(id p.TURNGrantID) (p.TURNGrant, bool) {
	grant, ok := s.lookup(id)
	if !ok || grant.ValidForMS == 0 {
		return grant, ok
	}
	return grant, grant.RenewAfterMS > 0 && s.services[grant.ServiceID].negotiation.replace != id
}

func recheckDelay(deadline, now time.Time) uint64 {
	if deadline.IsZero() {
		return 0
	}
	return uint64(max(1, (deadline.Sub(now) + time.Millisecond - 1).Milliseconds()))
}

func (s *grantRegistry) publish(d p.TURNDemand, batch *issueBatch, result turngrant.IssueResult) p.TURNGrants {
	reply := p.TURNGrants{RequestID: d.RequestID}
	reply.Status, reply.HasFallback = result.Status, result.HasFallback
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	reply.Recheck = p.TURNRecheck{
		ParallelMS: recheckDelay(result.Recheck.Parallel, now),
		FallbackMS: recheckDelay(result.Recheck.Fallback, now),
	}
	// A quota window can reopen before the local duplicate-request guard.
	if len(d.ServiceIDs) == 1 && len(result.Credentials)+len(result.Retained) == 0 {
		id := d.ServiceIDs[0]
		state := s.services[id]
		for _, deadline := range []time.Time{result.Recheck.Parallel, result.Recheck.Fallback} {
			if !deadline.IsZero() && state.latest == batch.prior[id] && deadline.Before(state.refresh) {
				state.refresh = deadline
			}
		}
	}
	for _, service := range result.Retained {
		id := s.service(service).latest
		grant, ok := s.reusable(id)
		// A live predecessor on the same path requires a distinct grant.
		if ok && len(d.ServiceIDs) != 0 && id == batch.prior[service] {
			grant, ok = s.authorize(s.issued[id])
		}
		if ok {
			reply.Grants = append(reply.Grants, grant)
		}
	}
	for _, credential := range result.Credentials {
		if grant, ok := s.install(credential, batch); ok {
			reply.Grants = append(reply.Grants, grant)
		}
	}
	// Retire any pending call this batch started that was not consumed by install
	// (e.g. a provider omitted it from result.Credentials or returned an invalid
	// ServiceID) so later acquisitions never replay a stale completed call.
	for service, call := range batch.owned {
		if state := s.services[service]; state != nil && state.pending == call {
			state.pending = nil
		}
	}
	if len(reply.Grants) < len(result.Retained)+len(result.Credentials) {
		reply.Status = p.TURNRetryStatus(len(reply.Grants))
	}
	return reply
}

func (s *grantRegistry) prepareIssue(d p.TURNDemand) (turngrant.IssueRequest, *issueBatch, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	request := turngrant.IssueRequest{Trace: s.trace, Mode: d.Mode, ServiceIDs: d.ServiceIDs}
	if len(d.ServiceIDs) != 0 {
		now := s.now()
		for _, id := range d.ServiceIDs {
			// A targeted refresh can spend only an already issued service's budget.
			state := s.services[id]
			if state == nil || state.latest == (p.TURNGrantID{}) || now.Before(state.refresh) {
				return request, nil, false
			}
		}
		for _, id := range d.ServiceIDs {
			s.services[id].refresh = now.Add(refreshInterval)
		}
	}
	batch := &issueBatch{
		registry: s,
		reusable: make(map[string]bool, len(s.services)),
		prior:    make(map[string]p.TURNGrantID, len(s.services)),
		calls:    make(map[string]*credentialCall),
		owned:    make(map[string]*credentialCall),
	}
	for service, state := range s.services {
		batch.prior[service] = state.latest
		if _, ok := s.reusable(state.latest); ok {
			batch.reusable[service] = true
		}
	}
	request.Session = batch
	return request, batch, true
}

func (s *grantRegistry) install(c turngrant.Credential, batch *issueBatch) (p.TURNGrant, bool) {
	// An overlapping renewal may already have installed the shared credential.
	// Preserve the winner and its predecessor for offers still negotiating.
	state := s.service(c.ServiceID)
	call := batch.calls[c.ServiceID]
	prior := batch.prior[c.ServiceID]
	if call != nil {
		prior = call.prior
		if state.pending == call {
			state.pending = nil
		}
	}
	if current := state.latest; current != prior {
		return s.reusable(current)
	}
	c.URLs = slices.Clone(c.URLs)
	return s.authorize(OfferGrant{credential: c})
}

func (s *grantRegistry) authorize(offer OfferGrant) (p.TURNGrant, bool) {
	now := s.now()
	reused := offer.id != (p.TURNGrantID{})
	rand.Read(offer.id[:])
	if expires := offer.credential.ExpiresAt; !reused && !expires.IsZero() {
		offer.renewAt = expires.Add(-turngrant.RenewalLead(expires.Sub(now)))
	}
	grant, ok := offer.wireAt(now)
	if !ok || !grant.Valid() || (grant.ValidForMS > 0 && grant.RenewAfterMS == 0) {
		return p.TURNGrant{}, false
	}

	service := grant.ServiceID
	state := s.service(service)
	delete(s.issued, state.previous)
	state.previous, state.latest = state.latest, grant.GrantID
	s.issued[grant.GrantID] = offer
	state.refresh = now.Add(refreshInterval)
	if !reused {
		state.negotiation.clearSuspicion()
	}
	// Recovery just before renewal must not throttle the scheduled refresh.
	if !offer.renewAt.IsZero() && offer.renewAt.Before(state.refresh) {
		state.refresh = now.Add(time.Duration(grant.RenewAfterMS) * time.Millisecond)
	}
	s.trace.Event("turn_grant_issued", service, diag.Fields{
		"grant_id": diag.Identity(grant.GrantID[:]), "credential_reused": diag.Bool(reused),
		"ttl_ms": diag.Uint(grant.ValidForMS), "renew_after_ms": diag.Uint(grant.RenewAfterMS), "url_count": diag.Uint(uint64(len(grant.URLs))),
	})
	return grant, true
}
