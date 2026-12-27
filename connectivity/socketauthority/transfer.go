package socketauthority

// Shortage is zero when retiring other paths cannot help. A previously
// observed release must get a chance to satisfy the queue via normal reuse.
func (r *Request) Shortage(observed <-chan struct{}) int {
	a := r.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	return r.shortageLocked(observed)
}

func (r *Request) shortageLocked(observed <-chan struct{}) int {
	a := r.authority
	if a.changed != observed || a.closing != nil || r.key.generation <= a.retiredThrough || a.reservations[r.key] != nil {
		return 0
	}
	if entry := a.paths[r.key]; entry != nil && (entry.closing != nil || entry.successor != nil || entry.owner == nil) {
		return 0
	}
	return max(0, a.udpCount+a.udpReserved+r.plan.admissionCost()-a.config.UDPCapacity)
}

// ReleasableUDP counts successful binds, including a bound LAN standby.
// Failed addresses and TCP listeners cannot fund a UDP admission.
func (l *Lease) ReleasableUDP() int {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	return l.releasableLocked()
}

func (l *Lease) releasableLocked() int {
	if !l.Optional() || l.unavailableLocked() != nil || l.authority.paths[l.entry.key] != l.entry {
		return 0
	}
	return len(l.entry.mux.endpoints)
}

// ReserveFrom commits the free portion and all required future releases
// atomically. The caller retires the donors only after a successful commit.
func (r *Request) ReserveFrom(observed <-chan struct{}, donors []*Lease) *Reservation {
	a := r.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	missing := r.shortageLocked(observed)
	if missing == 0 {
		return nil
	}
	next := &Reservation{request: r, udpSlots: r.plan.admissionCost() - missing}
	if !next.transferLocked(missing, donors) {
		return nil
	}
	return next
}

func (r *Reservation) transferLocked(missing int, donors []*Lease) bool {
	a := r.request.authority
	entries := make(map[*pathSockets]bool, len(donors))
	total := 0
	for _, l := range donors {
		// A retained donor can predate the latest observation. Its physical
		// slots still belong to this ledger, and retirement is checked below.
		if l == nil || l.authority != a || entries[l.entry] ||
			(l.entry.key.session == r.request.key.session && l.entry.key.path == r.request.key.path) {
			return false
		}
		count := l.releasableLocked()
		if count == 0 || total >= missing {
			return false
		}
		entries[l.entry] = true
		total += count
	}
	if total < missing {
		return false
	}
	for entry := range entries {
		entry.successor = r
	}
	r.pendingUDP = missing
	a.reservations[r.request.key] = r
	a.udpReserved += r.udpSlots
	return true
}

// Ready keeps a transfer off the application attempt budget until physical
// teardown has finished. Shutdown and network retirement interrupt that wait.
func (r *Reservation) Ready() error {
	a := r.request.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.closing != nil:
		return ErrClosed
	case r.request.key.generation <= a.retiredThrough:
		return ErrRetired
	case r.settled:
		return ErrInvalid
	case r.pendingUDP > 0:
		return a.udpCapacityLocked(r.pendingUDP)
	default:
		return nil
	}
}
