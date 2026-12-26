package nativepeer

import (
	"context"
	"log/slog"

	"github.com/windshare/windshare/connectivity/socketauthority"
)

// Gateway demand can outlive the provider. Capacity decisions require the
// particular ICE claim that was admitted, even across same-port retries.
func (n *NativePeerConnectivity) setDirectLocked(path *pathResources, direct bool) {
	var claim *socketauthority.ICEClaim
	if direct {
		claim = path.lease.ActiveClaim()
	}
	path.direct = direct
	if path.directClaim != claim {
		path.directClaim = claim
		n.recheckPressureLocked()
	}
}

func (path *pathResources) connected() bool {
	return path.directClaim != nil && path.lease.ActiveClaim() == path.directClaim
}

// A predecessor can still own ICE after the receiver loses the path.
// Only a different path can keep the session connected during replacement.
func (n *NativePeerConnectivity) hasOtherDirectLocked(subject pathKey) bool {
	for key, path := range n.paths {
		if key.session == subject.session && key.path != subject.path && path.connected() {
			return true
		}
	}
	return false
}

// Admission must never acquire the native lock while dispatching. The waiter
// can check current connections after dispatch without reversing lock order.
func (w *admissionWaiter) signalPressure() {
	if w.capacity == nil {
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
	if n.closed || n.yielding || p.ctx.Err() != nil || n.paths[p.key] != p.path ||
		p.generation != n.generation || n.hasOtherDirectLocked(p.key) {
		return
	}
	key, spare := n.sparePathLocked(p.path)
	if spare == nil {
		return
	}
	// A release may already have satisfied the waiter, or made its warm
	// sockets reusable. Let dispatch retry before giving up any provider.
	g := n.config.Admission
	g.mu.Lock()
	blocked := ctx.Err() == nil && w.permit == nil && w.err == nil && w.sockets.NeedsRelease(changed)
	g.mu.Unlock()
	if !blocked {
		return
	}
	slog.Debug("direct_capacity_yield", "generation", p.generation, "waiting_session", p.key.session,
		"waiting_path", p.key.path, "yielding_session", key.session, "yielding_path", key.path, "admitted", spare.direct)
	n.yielding = true
	attempts := n.detachPathLocked(key, spare)
	// Physical close may need the native lock. Join outside it and allow at
	// most one retirement until the released capacity has been accounted for.
	n.operations.Go(func() {
		abortAttempts(attempts)
		n.mu.Lock()
		defer n.mu.Unlock()
		n.yielding = false
		n.recheckPressureLocked()
	})
}

func (n *NativePeerConnectivity) sparePathLocked(requester *pathResources) (pathKey, *pathResources) {
	var candidate pathKey
	var spare *pathResources
	for key, path := range n.paths {
		if path == requester || path.retired || path.lease == nil || !path.lease.Optional() {
			continue
		}
		if !path.connected() {
			return key, path
		}
		if spare == nil && n.hasOtherDirectLocked(key) {
			candidate, spare = key, path
		}
	}
	return candidate, spare
}
