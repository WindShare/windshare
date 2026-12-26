package nativepeer

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"github.com/windshare/windshare/connectivity/socketauthority"
)

// A predecessor can still own ICE after the receiver loses the path.
// Only a different path can keep the session connected during replacement.
func (n *NativePeerConnectivity) hasOtherDirectLocked(subject pathKey) bool {
	for key, path := range n.paths {
		if key.session == subject.session && key.path != subject.path && path.coversReceiver() {
			return true
		}
	}
	return false
}

// Admission must never acquire the native lock while dispatching. The waiter
// can check current connections after dispatch without reversing lock order.
func (w *admissionWaiter) signalPressure() {
	if w.capacity == nil || w.transfer != nil {
		return
	}
	select {
	case w.pressure <- struct{}{}:
	default:
	}
}

// Admission or loss of a direct lane can change eligibility even when socket
// counts stay constant.
func (n *NativePeerConnectivity) recheckPressureLocked() {
	g := n.config.Admission
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, w := range g.queue {
		if w.owner == n {
			w.signalPressure()
		}
	}
}

func (p *PreparedAttempt) reclaimSpare(ctx context.Context, w *admissionWaiter, changed <-chan struct{}) {
	n := p.native
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.yielding || !p.canStartLocked(ctx) || n.hasOtherDirectLocked(p.key) {
		return
	}
	missing := w.sockets.Shortage(changed)
	if missing == 0 {
		return
	}
	spares := n.planYieldLocked(p.path, missing, true)
	if len(spares) == 0 {
		return
	}
	donors := make([]*socketauthority.Lease, len(spares))
	for i, spare := range spares {
		donors[i] = spare.path.lease
	}
	// Dispatch may already have granted this waiter. Bind the release to
	// this request before making any irreversible changes to other paths.
	g := n.config.Admission
	g.mu.Lock()
	if ctx.Err() != nil || p.ctx.Err() != nil || w.permit != nil || w.err != nil || w.transfer != nil {
		g.mu.Unlock()
		return
	}
	w.transfer = w.sockets.ReserveFrom(changed, donors)
	committed := w.transfer != nil
	g.mu.Unlock()
	if committed {
		p.yieldLocked(spares, "admission")
	}
}

// A warm retry already has a usable LAN fallback. Never queue it for a
// hypothetical release, or disturb a working download for a browse probe.
// A persistent bind failure gets one retirement per session and generation,
// even if the receiver changes path IDs or starts another recovery wave.
func (p *PreparedAttempt) reclaimPrimaryLocked(ctx context.Context) <-chan struct{} {
	n := p.native
	if p.path.lease == nil || n.yielding || n.primaryYieldedIn[p.key.session] == p.generation ||
		!p.permit.sockets.NeedsPrimarySlot() || n.hasOtherDirectLocked(p.key) {
		return nil
	}
	spares := n.planYieldLocked(p.path, 1, p.path.activeContent(n.config.Now()))
	if len(spares) == 0 || ctx.Err() != nil || p.ctx.Err() != nil || !p.permit.sockets.ReservePrimaryFrom(spares[0].path.lease) {
		return nil
	}
	n.primaryYieldedIn[p.key.session] = p.generation
	return p.yieldLocked(spares, "first_primary")
}

func (p *PreparedAttempt) yieldLocked(spares []sparePath, reason string) <-chan struct{} {
	n := p.native
	n.yielding = true
	attempts := make([]*PreparedAttempt, 0, len(spares))
	for _, spare := range spares {
		slog.Debug("direct_capacity_yield", "generation", p.generation, "waiting_session", p.key.session,
			"waiting_path", p.key.path, "attempt", p.request.Binding.AttemptID, "yielding_session", spare.key.session,
			"yielding_path", spare.key.path, "admitted", spare.direct, "udp_slots", spare.slots, "reason", reason)
		attempts = append(attempts, n.detachPathLocked(spare.key, spare.path)...)
	}
	done := make(chan struct{})
	// Provider close may need the native lock. Let all donors close before
	// deciding whether the remaining queue needs another retirement.
	n.operations.Go(func() {
		abortAttempts(attempts)
		n.mu.Lock()
		defer n.mu.Unlock()
		n.yielding = false
		n.recheckPressureLocked()
		close(done)
	})
	return done
}

type sparePath struct {
	key    pathKey
	path   *pathResources
	slots  int
	direct bool
}

// A batch can include several optional paths from one session. Count the
// surviving lanes across the entire decision, including earlier selections.
func (n *NativePeerConnectivity) planYieldLocked(requester *pathResources, missing int, allowDirect bool) []sparePath {
	remaining := make(map[[16]byte]int)
	var candidates []sparePath
	for key, path := range n.paths {
		if path.retired || path.lease == nil || path.generation != n.generation {
			continue
		}
		direct := path.coversReceiver()
		if direct {
			remaining[key.session]++
		}
		if path == requester || !path.lease.Optional() || path.replacingProvider() || (direct && !allowDirect) {
			continue
		}
		if slots := path.lease.ReleasableUDP(); slots > 0 {
			candidates = append(candidates, sparePath{key, path, slots, direct})
		}
	}
	return selectSpares(candidates, remaining, missing)
}

func selectSpares(candidates []sparePath, remaining map[[16]byte]int, missing int) []sparePath {
	slices.SortFunc(candidates, func(a, b sparePath) int {
		if a.direct != b.direct {
			if a.direct {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.slots, a.slots)
	})
	selected := candidates[:0]
	total := 0
	for _, spare := range candidates {
		if spare.direct {
			if remaining[spare.key.session] <= 1 {
				continue
			}
			remaining[spare.key.session]--
		}
		selected = append(selected, spare)
		total += spare.slots
		if total >= missing {
			// A large donor may make some probes unnecessary. Drop the
			// smallest ones first so fewer paths have to restart.
			slices.Reverse(selected)
			return slices.DeleteFunc(selected, func(s sparePath) bool {
				if total-s.slots < missing {
					return false
				}
				total -= s.slots
				return true
			})
		}
	}
	return nil
}
