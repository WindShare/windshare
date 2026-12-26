package socketauthority

// Exploration must leave room for a complete direct attempt, even when
// some of its own requested addresses failed to bind.
func (a *Authority) reserveAgainstExplorationLocked() int {
	reserve := 0
	for path := range a.entries {
		if path.optional {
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

// Count demand by session. Retiring sockets still consume physical capacity
// but no longer signal demand in this generation.
func (a *Authority) hasOtherSessionLocked(key pathKey) bool {
	for other, path := range a.paths {
		if other.generation == key.generation && other.session != key.session && path.closing == nil && path.successor == nil {
			return true
		}
	}
	for other := range a.reservations {
		if other.generation == key.generation && other.session != key.session {
			return true
		}
	}
	return false
}

type udpBindBudget struct {
	free          int
	limit         int
	reserve       int
	nextAdmission int
}

func (a *Authority) udpBudgetLocked(entry *pathSockets, priority RecoveryPriority, needsStandby bool) udpBindBudget {
	free := a.config.UDPCapacity - a.udpCount - a.udpReserved
	b := udpBindBudget{free: free, limit: free}
	restricted := entry.mux != nil && (entry.optional || priority != OrdinaryRecovery)
	if !restricted && !needsStandby {
		return b
	}
	b.reserve = a.reserveAgainstExplorationLocked()
	if entry.optional && entry.mux == nil {
		// A fresh allocation is not in the ledger yet.
		b.reserve = max(b.reserve, entry.requested.admissionCost())
	}
	if restricted {
		// Fresh allocations already own their primary slots. Only an uncovered
		// ordinary retry can spend the reserve when adding missing primaries.
		b.limit = max(0, b.free-b.reserve)
	}
	if needsStandby && a.hasOtherSessionLocked(entry.key) {
		// Receivers in one generation share the same frozen primary plan.
		b.nextAdmission = entry.requested.admissionCost()
	}
	return b
}

func (b udpBindBudget) allowStandby(fresh bool, missing, added int) bool {
	if fresh && added == 0 {
		// The LAN socket is the only way to start ICE.
		return true
	}
	if b.free-b.reserve <= missing {
		return false
	}
	// Only successful binds consume slots. Defer the single extra socket
	// exactly when it would turn a possible admission into a blocked one.
	return b.free-added != b.nextAdmission
}
