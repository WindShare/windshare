package nativepeer

import (
	"context"
	"time"

	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
)

// A speculative opportunity belongs to the authenticated session, even when
// its receiver constructs another PeerSet after the first path finishes.
func (n *NativePeerConnectivity) ClaimPrewarm(session [16]byte) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || n.prewarmed[session] || len(n.prewarmed) >= MaximumPaths {
		return false
	}
	n.prewarmed[session] = true
	return true
}

func (n *NativePeerConnectivity) SetAdmitted(session [16]byte, pathID v2signal.PeerPathID, direct bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	key := pathKey{session, pathID}
	path := n.paths[key]
	if path == nil {
		return
	}
	changed := path.direct != direct
	n.setDirectLocked(path, direct)
	for attempt := range path.attempts {
		attempt.release()
	}
	if changed {
		n.observeLifecycleLocked(key, path, DemandChanged, 0)
	}
	n.publishEndpointsLocked(key, path)
}

// graceCleanupScope owns the cancellation scope for delayed grace-period
// reconciliation timers belonging to the active reachability.Authority.
// Reset via takeCancel whenever n.config.Reachability is replaced in
// applySnapshot or closed in Close. Methods require NativePeerConnectivity.mu;
// returned CancelFuncs must be invoked after releasing the lock.
type graceCleanupScope struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (s *graceCleanupScope) context() context.Context {
	if s.ctx == nil {
		s.ctx, s.cancel = context.WithCancel(context.Background())
	}
	return s.ctx
}

func (s *graceCleanupScope) takeCancel() context.CancelFunc {
	cancel := s.cancel
	s.ctx = nil
	s.cancel = nil
	return cancel
}

// scheduleGraceReconcileLocked schedules one delayed reconciliation pass for
// the current authority after its grace window so a closed path's lease remains
// briefly reusable and is still revoked if maintenance stops. The timer is
// canceled once its authority is retired or Close takes over direct revocation.
func (n *NativePeerConnectivity) scheduleGraceReconcileLocked() {
	authority := n.config.Reachability
	if authority == nil {
		return
	}
	parent := n.graceCleanup.context()
	grace := authority.Grace()
	timeout := grace + authority.OperationTimeout()
	n.cleanup.Go(func() {
		if parent.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			if authority.Reconcile(ctx, n.mappingAvailable).FallbackPending && ctx.Err() == nil {
				n.wakeMaintenance()
			}
		}
	})
}

// scheduleRetiredAuthorityCloseLocked revokes leases owned by a superseded
// authority in one bounded pass without waiting for any mapping grace period.
func (n *NativePeerConnectivity) scheduleRetiredAuthorityCloseLocked(authority *reachability.Authority) {
	if authority == nil {
		return
	}
	timeout := authority.OperationTimeout()
	n.cleanup.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		authority.Close(ctx)
	})
}
func (n *NativePeerConnectivity) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	n.closed = true
	cancelMaint := n.maintCancel
	n.maintCancel = nil
	n.maintDone = nil
	cancelGrace := n.graceCleanup.takeCancel()
	var paths []pathKey
	for key := range n.paths {
		paths = append(paths, key)
	}
	authority := n.config.Reachability
	n.mu.Unlock()
	if cancelMaint != nil {
		cancelMaint()
	}
	if cancelGrace != nil {
		cancelGrace()
	}
	n.maintWG.Wait()
	for _, key := range paths {
		n.ClosePath(key.session, key.path)
	}
	n.operations.Wait()
	n.config.Discovery.Close()
	if authority != nil {
		authority.Close(ctx)
	}
	n.cleanup.Wait()
	// Close synchronously joins every local worker, bounded best-effort gateway
	// revocation, and OS socket before returning. Only a socket close error
	// indicates unreleased local resources; an expired caller deadline must not
	// poison an already completed local teardown.
	return n.config.Sockets.Close()
}

func (n *NativePeerConnectivity) Retired(session [16]byte, pathID v2signal.PeerPathID) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	path := n.paths[pathKey{session, pathID}]
	return path != nil && path.retired
}
