package socketauthority

import (
	"fmt"
	"net/netip"
)

// CapacityError preserves the accounting decision across admission and tracing.
type CapacityError struct {
	Protocol                         string
	Used, Reserved, Requested, Limit int
}

func (e *CapacityError) Error() string {
	if e.Protocol != "" {
		return fmt.Sprintf("%s (%s): used=%d reserved=%d requested=%d limit=%d", ErrCapacity, e.Protocol, e.Used, e.Reserved, e.Requested, e.Limit)
	}
	return fmt.Sprintf("%s: used=%d reserved=%d requested=%d limit=%d", ErrCapacity, e.Used, e.Reserved, e.Requested, e.Limit)
}
func (*CapacityError) Unwrap() error { return ErrCapacity }

func (a *Authority) udpCapacityLocked(requested int) *CapacityError {
	return &CapacityError{Protocol: "udp", Used: a.udpCount, Reserved: a.udpReserved, Requested: requested, Limit: a.config.UDPCapacity}
}
func (a *Authority) tcpCapacityLocked(requested int) *CapacityError {
	return &CapacityError{Protocol: "tcp", Used: a.tcpCount, Requested: requested, Limit: a.config.TCPCapacity}
}
func (a *Authority) notifyLocked() { close(a.changed); a.changed = make(chan struct{}) }

// Request is immutable and can be retried by the single process admission queue.
type Request struct {
	authority *Authority
	key       pathKey
	plan      AddressPlan
}

// Changes must be sampled before Reserve so a concurrent release cannot be lost.
func (r *Request) Changes() <-chan struct{} {
	r.authority.mu.Lock()
	defer r.authority.mu.Unlock()
	return r.authority.changed
}

// NeedsRelease revalidates an ordinary admission failure before sacrificing a
// provider. A competing reservation or shutdown of this same path can only be
// resolved by its owner. Any intervening release deserves a dispatch first.
func (r *Request) NeedsRelease(observed <-chan struct{}) bool {
	a := r.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.changed != observed || a.reservations[r.key] != nil {
		return false
	}
	if entry := a.paths[r.key]; entry != nil && (entry.closing != nil || entry.owner == nil) {
		return false
	}
	return a.udpCount+a.udpReserved+r.plan.admissionCost() > a.config.UDPCapacity
}

// Reserve performs no network I/O and accounts exclusively against the mandatory
// UDP ledger. Optional passive TCP listeners use an independent capacity pool.
func (r *Request) Reserve() (*Reservation, error) {
	return r.reserve(false)
}

// ReserveOptional leaves a complete mandatory socket opportunity for a new
// receiver. The reserve uses the frozen address cost, not a guessed path count.
func (r *Request) ReserveOptional() (*Reservation, error) { return r.reserve(true) }

func (a *Authority) essentialReserveLocked() int {
	reserve := 0
	for path := range a.entries {
		if path.optional {
			// The next receiver may bind addresses this path could not.
			reserve = max(reserve, path.requested.admissionCost())
		}
	}
	for _, reservation := range a.reservations {
		if reservation.optional {
			reserve = max(reserve, reservation.request.plan.admissionCost())
		}
	}
	return reserve
}
func (r *Request) reserve(optional bool) (*Reservation, error) {
	a := r.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing != nil {
		return nil, ErrClosed
	}
	if r.key.generation <= a.retiredThrough {
		return nil, ErrRetired
	}
	if entry := a.paths[r.key]; entry != nil {
		if entry.closing != nil {
			return nil, a.udpCapacityLocked(r.plan.admissionCost())
		}
		if !entry.requested.sameRequest(r.plan) {
			return nil, ErrInvalid
		}
		// Reuse the warm local endpoints across serialized retries once the
		// prior ICE owner has released its claim. If an active ICE owner still
		// holds this allocation, reserve a fresh replacement allocation below.
		if entry.owner == nil && a.reservations[r.key] == nil {
			entry.refs++
			return &Reservation{optional: optional, request: r, lease: &Lease{authority: a, entry: entry}}, nil
		}
	}
	reserve := 0
	if optional {
		reserve = max(r.plan.admissionCost(), a.essentialReserveLocked())
	}
	if a.reservations[r.key] != nil || a.udpCount+a.udpReserved+r.plan.admissionCost()+reserve > a.config.UDPCapacity {
		return nil, a.udpCapacityLocked(r.plan.admissionCost())
	}
	reservation := &Reservation{request: r, optional: optional, udpSlots: r.plan.admissionCost()}
	a.reservations[r.key] = reservation
	a.udpReserved += reservation.udpSlots
	return reservation, nil
}

// Reservation owns either a future allocation or a retained existing lease.
// Activate transfers ownership once; abandonment returns only this reservation.
type Reservation struct {
	optional bool
	request  *Request
	lease    *Lease
	udpSlots int
	settled  bool
}

// A retained LAN socket can always start ICE. Only a missing first primary
// justifies asking another path to yield, never an incomplete candidate set.
func (r *Reservation) NeedsPrimarySlot() bool {
	a := r.request.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	return r.needsPrimarySlotLocked()
}

func (r *Reservation) needsPrimarySlotLocked() bool {
	a := r.request.authority
	if a.udpCount+a.udpReserved < a.config.UDPCapacity || r.settled || r.optional ||
		r.lease == nil || r.lease.Optional() || r.lease.unavailableLocked() != nil {
		return false
	}
	entry := r.lease.entry
	return entry.owner == nil && a.paths[entry.key] == entry && a.reservations[entry.key] == nil &&
		len(entry.requested.Primary) > 0 && entry.primaryUDPCount() == 0
}

// ReservePrimaryFrom rechecks the shortage at the point of retirement.
// Claim the request identity now, but only charge the slot once its previous
// owner physically closes. Other waiters may take the rest of that allocation.
func (r *Reservation) ReservePrimaryFrom(spare *Lease) bool {
	a := r.request.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	if !r.needsPrimarySlotLocked() || spare == nil || spare.authority != a ||
		!spare.Optional() || spare.unavailableLocked() != nil || spare.entry.primarySuccessor != nil {
		return false
	}
	a.reservations[r.request.key] = r
	spare.entry.primarySuccessor = r
	return true
}

func (r *Reservation) settleLocked() bool {
	if r.settled {
		return false
	}
	r.settled = true
	a := r.request.authority
	if a.reservations[r.request.key] == r {
		delete(a.reservations, r.request.key)
		a.udpReserved -= r.udpSlots
		a.notifyLocked()
	}
	return true
}

// RecoveryPriority applies only to extra sockets on a retained allocation.
// A fresh admission already owns its full mandatory address budget.
type RecoveryPriority uint8

const (
	OrdinaryRecovery RecoveryPriority = iota
	SpareCapacity
)

func (r *Reservation) Activate(hostOnly netip.Addr) (*Lease, error) {
	return r.ActivateWithRecovery(hostOnly, OrdinaryRecovery)
}

// ActivateWithRecovery accepts the current standby and recovery priority:
// both can change while the frozen primary request is waiting to start.
func (r *Reservation) ActivateWithRecovery(hostOnly netip.Addr, priority RecoveryPriority) (*Lease, error) {
	plan, err := r.request.plan.withHostOnly(hostOnly)
	if err != nil || !plan.sameRequest(r.request.plan) {
		r.Close()
		return nil, ErrInvalid
	}
	a := r.request.authority
	a.mu.Lock()
	if !r.settleLocked() {
		a.mu.Unlock()
		return nil, ErrInvalid
	}
	if r.optional {
		priority = SpareCapacity
	}
	if r.lease != nil {
		err := r.lease.unavailableLocked()
		if err == nil {
			err = a.bindUDPLocked(r.lease.entry, plan.HostOnly, priority)
		}
		a.mu.Unlock()
		if err != nil {
			_ = r.lease.Close()
			return nil, err
		}
		return r.lease, nil
	}
	lease, err := a.acquireLocked(r.request.key, plan, r.optional, priority)
	a.mu.Unlock()
	return lease, err
}

func (r *Reservation) Close() {
	if r == nil {
		return
	}
	a := r.request.authority
	a.mu.Lock()
	abandoned := r.settleLocked()
	a.mu.Unlock()
	if abandoned && r.lease != nil {
		_ = r.lease.Close()
	}
}
