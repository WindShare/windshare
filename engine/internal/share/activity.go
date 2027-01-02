package share

import (
	"context"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/internal/task"
)

const (
	shareIdleThreshold = 3 * time.Hour
	// A monotonic timer can pause during suspend. Bound wall-time rechecks
	// independently of discovery and check synchronously at admission too.
	maxIdleCheckDelay      = 2 * time.Minute
	clockRollbackTolerance = time.Minute
)

// One lock serializes read admission, expiry and extension across all sessions.
// Only changes to the next deadline need to wake the scheduler. Ordinary reads
// push the deadline out, so their completion never needs to reset a timer.
type shareActivity struct {
	mu          sync.Mutex
	ctx         context.Context
	control     task.Control
	setDemand   func(bool)
	policy      IdlePolicy
	status      IdleStatus
	attribution attributionReader
	changed     <-chan struct{}
	lastAccess  time.Time
	inFlight    int
	idle        bool
	waiting     bool
	stopped     bool
	wake        chan struct{}
	pairing     *pairingState

	pairingWorkers sync.WaitGroup
}

func (a *shareActivity) publish(ctx context.Context, d Dependencies, request Request, frozen []string) <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ctx, a.control, a.setDemand = ctx, d.Control, d.SetRefreshDemand
	a.policy, a.attribution = request.IdlePolicy, request.Attribution
	request.Network = request.Discovery.AppendCandidates(request.Network)
	a.status, a.changed = a.policy.freeze(request.Network, frozen, a.attribution)
	a.lastAccess = a.control.Now().Round(0)
	a.wake = make(chan struct{}, 1)
	a.traceLocked("published")
	return a.changed
}

func (a *shareActivity) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pairing.retire(PairingClosed)
	a.stopped = true
	a.setDemand, a.attribution, a.changed = nil, nil, nil
	a.ctx, a.control = nil, task.Control{}
}

func (a *shareActivity) watch(ctx context.Context, clock relayset.Clock) {
	if clock == nil {
		clock = relayset.SystemClock{}
	}
	for {
		delay, ok := a.nextCheck()
		if !ok {
			return
		}
		if delay == 0 {
			select {
			case <-ctx.Done():
				return
			case <-a.wake:
			}
		} else if clock.Wait(ctx, delay, a.wake) != nil {
			return
		}
	}
}

func (a *shareActivity) nextCheck() (time.Duration, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	elapsed, ok := a.checkLocked()
	if !ok {
		return 0, false
	}
	delay := a.nextIdleCheckLocked(elapsed)
	if s := a.pairing; s != nil && s.live() {
		now := a.control.Now().Round(0)
		before := s.status
		s.advance(now)
		if before != s.status {
			a.control.NotifyStateChanged()
		}
		if deadline := s.deadline(); !deadline.IsZero() {
			if wait := deadline.Sub(now); delay == 0 || wait < delay {
				delay = wait
			}
		}
	}
	return delay, true
}

func (a *shareActivity) nextIdleCheckLocked(elapsed time.Duration) time.Duration {
	a.waiting = a.inFlight > 0
	if a.waiting {
		return 0
	}
	var delay time.Duration
	if a.status.Timeout > 0 {
		delay = min(a.status.Timeout-elapsed, maxIdleCheckDelay)
	}
	if a.setDemand != nil && !a.idle {
		switch {
		case elapsed >= shareIdleThreshold:
			a.transitionLocked(true)
		case delay == 0:
			delay = min(shareIdleThreshold-elapsed, maxIdleCheckDelay)
		default:
			delay = min(delay, shareIdleThreshold-elapsed)
		}
	}
	a.waiting = delay == 0
	return delay
}

func (a *shareActivity) allowRecovery() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx == nil {
		return !a.stopped
	}
	_, ok := a.checkLocked()
	return ok
}

func (a *shareActivity) checkLocked() (time.Duration, bool) {
	if a.stopped || a.ctx == nil || a.ctx.Err() != nil {
		return 0, false
	}
	var elapsed time.Duration
	if a.inFlight == 0 {
		now := a.control.Now().Round(0)
		if now.Sub(a.lastAccess) < -clockRollbackTolerance {
			a.lastAccess = now
		}
		elapsed = max(now.Sub(a.lastAccess), 0)
		// A registration completing on wake cannot revive a share that
		// already expired under the pending identity's limit.
		if a.expireLocked(elapsed) {
			return elapsed, false
		}
	}
	select {
	case <-a.changed:
		identity, _ := a.attribution()
		a.attribution, a.changed = nil, nil
		a.status = a.policy.publicStatus(identity)
		if a.expireLocked(elapsed) {
			return elapsed, false
		}
		a.notifyLocked("attributed")
	default:
	}
	return elapsed, true
}

func (a *shareActivity) expireLocked(elapsed time.Duration) bool {
	if a.status.Timeout == 0 || elapsed < a.status.Timeout {
		return false
	}
	a.stopped = true
	a.pairing.retire(PairingClosed)
	a.traceLocked("expired")
	a.control.Stop(task.ShareIdleExpired)
	return true
}

func (a *shareActivity) BeginRequest() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.checkLocked(); !ok {
		return false
	}
	a.inFlight++
	if a.idle {
		a.transitionLocked(false)
	}
	return true
}

func (a *shareActivity) EndRequest()                   { a.finishRequest(true) }
func (a *shareActivity) EndRootPreload(delivered bool) { a.finishRequest(delivered) }

func (a *shareActivity) finishRequest(renew bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inFlight--
	if a.stopped {
		return
	}
	if renew {
		a.lastAccess = a.control.Now().Round(0)
	}
	if a.inFlight == 0 && a.waiting && (a.setDemand != nil || a.status.Timeout != 0) {
		a.waiting = false
		a.signalLocked()
	}
}

func (a *shareActivity) transitionLocked(idle bool) {
	a.idle = idle
	a.setDemand(!idle)
	a.traceLocked("discovery")
}

func (a *shareActivity) signalLocked() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *shareActivity) notifyLocked(reason string) {
	a.traceLocked(reason)
	a.signalLocked()
	a.control.NotifyStateChanged()
}

func (a *shareActivity) traceLocked(reason string) {
	if sink := a.control.Diagnostics; sink.Enabled() {
		sink.Emit(diagnostics.New("share_activity_changed", diagnostics.Fields{
			"task_id":           diagnostics.Text(string(a.control.ID)),
			"idle":              diagnostics.Bool(a.idle),
			"reason":            diagnostics.Text(reason),
			"idle_threshold_ms": diagnostics.Millis(shareIdleThreshold),
			"timeout_ms":        diagnostics.Millis(a.status.Timeout),
			"can_extend":        diagnostics.Bool(a.status.CanExtend),
		}))
	}
}

func (c *Controller) IdleStatus() IdleStatus {
	a := &c.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status
}

func (c *Controller) ExtendIdleTimeout(timeout time.Duration) error {
	a := &c.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx == nil || (timeout != extendedTimeout && timeout != MaximumPublicTimeout) {
		return ErrIdleTimeout
	}
	if _, ok := a.checkLocked(); !ok || !a.status.CanExtend || timeout <= a.status.Timeout {
		return ErrIdleTimeout
	}
	// Extension changes the limit, never the time of the last real visit.
	a.status = IdleStatus{Timeout: timeout, CanExtend: timeout < MaximumPublicTimeout}
	a.notifyLocked("extended")
	return nil
}
