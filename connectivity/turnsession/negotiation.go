package turnsession

import (
	"time"

	diag "github.com/windshare/windshare/core/diagnostics"
	p "github.com/windshare/windshare/core/session/protocolsession"
)

type negotiationHistory struct {
	failed, replace p.TURNGrantID
	replaceAfter    time.Time
}

// A successful negotiation or an ambiguous issuance ends the suspicion,
// but cannot move the one-rotation-per-renewal-window guard.
func (h *negotiationHistory) clearSuspicion() {
	h.failed, h.replace = p.TURNGrantID{}, p.TURNGrantID{}
}

// A lost lane alone is no evidence against its password. Two distinct grants
// failing ICE in succession warrant one early rotation per renewal window.
func (s *Sender) RecordNegotiation(id p.TURNGrantID, admitted bool) {
	r := s.grants
	r.mu.Lock()
	defer r.mu.Unlock()
	offer, ok := r.issued[id]
	if !ok || offer.renewAt.IsZero() {
		return
	}
	state := r.services[offer.ServiceID()]
	if state.latest != id {
		return
	}
	h := &state.negotiation
	if admitted {
		h.clearSuspicion()
		return
	}
	now := r.now()
	if !now.Before(offer.renewAt) || now.Before(h.replaceAfter) {
		return
	}
	if h.failed == (p.TURNGrantID{}) || h.failed == id {
		h.failed = id
		return
	}
	// Only the next acquisition changes. An outstanding offer retains both deadlines.
	h.replace, h.replaceAfter = id, offer.renewAt
	r.trace.Event("turn_credential_replacement_requested", offer.ServiceID(), diag.Fields{
		"grant_id": diag.Identity(id[:]), "previous_grant_id": diag.Identity(h.failed[:]),
		"reason": diag.Text("repeated_negotiation_failure"),
	})
}
