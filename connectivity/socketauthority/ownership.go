package socketauthority

import "sync"

// ICEClaim identifies one provider lifetime. A later provider sharing all
// the same warm ports must establish its own direct admission.
type ICEClaim struct {
	release         sync.Once
	retireOnRelease bool // protected by the socket authority
}

func (l *Lease) ActiveClaim() *ICEClaim {
	if l == nil {
		return nil
	}
	a := l.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	if l.unavailableLocked() != nil {
		return nil
	}
	return l.entry.owner
}

func (l *Lease) Optional() bool { return l.entry.optional }

// unavailableLocked rejects new work on released, closing, or retired leases.
func (l *Lease) unavailableLocked() error {
	if l.released || l.authority.closing != nil || l.entry.closing != nil || l.entry.successor != nil {
		return ErrClosed
	}
	if l.entry.retired || l.entry.key.generation <= l.authority.retiredThrough {
		return ErrRetired
	}
	return nil
}

// Claim transfers exclusive ICE ownership for this path lease. The returned
// release must run after PeerConnection.Close completes, before replacement.
func (l *Lease) Claim() (*Mux, func(), error) {
	if l == nil {
		return nil, nil, ErrInvalid
	}
	a := l.authority
	a.mu.Lock()
	if err := l.unavailableLocked(); err != nil {
		a.mu.Unlock()
		return nil, nil, err
	}
	if l.entry.owner != nil {
		a.mu.Unlock()
		return nil, nil, ErrActive
	}
	claim := &ICEClaim{}
	l.entry.owner = claim
	// A later route change can publish a narrower mux for the next owner.
	mux := l.entry.mux
	a.mu.Unlock()
	return mux, func() {
		claim.release.Do(func() {
			a.mu.Lock()
			l.entry.owner = nil
			if claim.retireOnRelease {
				l.entry.retired = true
			}
			// Wake queued retries for either warm reuse or fresh admission.
			a.notifyLocked()
			a.mu.Unlock()
		})
	}, nil
}
