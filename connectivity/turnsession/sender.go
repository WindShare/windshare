package turnsession

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	diag "github.com/windshare/windshare/core/diagnostics"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
)

const maxPending = 8

type Sender struct {
	mu       sync.Mutex
	provider Provider
	trace    turngrant.Trace
	grants   *grantRegistry
	retries  turngrant.IssuerRetries
	full     map[p.TURNMode][]uint64
	active   int
	closed   bool
	work     sync.WaitGroup
}

func NewSender(trace turngrant.Trace, provider Provider, now func() time.Time) *Sender {
	return &Sender{
		trace: trace, provider: provider,
		grants: newGrantRegistry(trace, now),
		full:   make(map[p.TURNMode][]uint64),
	}
}

func (s *Sender) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.work.Wait()
}

// Lookup returns the remaining lifetime representable on the wire.
func (s *Sender) Lookup(id p.TURNGrantID) (p.TURNGrant, bool) {
	return s.grants.snapshot(id)
}

func (s *grantRegistry) snapshot(id p.TURNGrantID) (p.TURNGrant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	grant, ok := s.lookup(id)
	grant.URLs = slices.Clone(grant.URLs)
	return grant, ok
}

type Send func(context.Context, []byte) error

func (s *Sender) Handle(ctx context.Context, body []byte, send Send) error {
	d, err := p.DecodeTURNDemand(body)
	if err != nil {
		return err
	}
	s.trace.Event("turn_demand_received", "", diag.Fields{"mode": diag.Uint(uint64(d.Mode)), "request_id": diag.Uint(d.RequestID)})
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	full := len(d.ServiceIDs) == 0
	if waiting := s.full[d.Mode]; full && len(waiting) > 0 {
		if len(waiting) < maxPending {
			s.full[d.Mode] = append(waiting, d.RequestID)
		}
		s.mu.Unlock()
		return nil
	}
	if s.active >= maxPending {
		s.mu.Unlock()
		return nil
	}
	if full {
		s.full[d.Mode] = []uint64{d.RequestID}
	}
	s.active++
	s.work.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.work.Done()
		reply := s.resolve(ctx, d)
		ids := []uint64{d.RequestID}
		s.mu.Lock()
		if full {
			ids = s.full[d.Mode]
			delete(s.full, d.Mode)
		}
		s.mu.Unlock()
		defer func() { s.mu.Lock(); s.active--; s.mu.Unlock() }()
		for _, id := range ids {
			if send(ctx, s.encodeReply(id, reply)) != nil {
				return
			}
		}
	}()
	return nil
}

// A coalesced caller can wait behind another write. Compute its wire lifetime
// when it is sent, while the cache can still authorize a new offer for this ID.
func (s *Sender) encodeReply(id uint64, issued p.TURNGrants) []byte {
	reply := issued
	reply.RequestID = id
	if len(issued.Grants) != 0 {
		reply.Grants = s.grants.forDelivery(issued.Grants)
		if len(reply.Grants) != len(issued.Grants) {
			reply.Status = p.TURNRetryStatus(len(reply.Grants))
		}
	}
	data, err := p.EncodeTURNGrants(reply)
	if err != nil {
		data, _ = p.EncodeTURNGrants(p.TURNGrants{RequestID: id, Status: p.TURNRetryLater, HasFallback: reply.HasFallback})
	}
	return data
}

func (s *grantRegistry) forDelivery(issued []p.TURNGrant) []p.TURNGrant {
	result := make([]p.TURNGrant, 0, len(issued))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range issued {
		if grant, ok := s.reusable(g.GrantID); ok {
			result = append(result, grant)
		}
	}
	return result
}

func (s *Sender) resolve(ctx context.Context, d p.TURNDemand) p.TURNGrants {
	reply := p.TURNGrants{RequestID: d.RequestID, Status: p.TURNUnconfigured}
	if s.provider == nil {
		return reply
	}
	request, prior, admitted := s.grants.prepareIssue(d)
	if !admitted {
		reply.Status = p.TURNRetryLater
		return reply
	}
	if len(d.ServiceIDs) == 0 {
		request.Retries = &s.retries
	}
	result := s.provider.Issue(ctx, request)
	return s.grants.publish(d, prior, result)
}

var ErrUnknownGrant = errors.New("TURN grant is missing or expired")
