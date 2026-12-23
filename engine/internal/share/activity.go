package share

import (
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

const (
	shareIdleThreshold = 3 * time.Hour
	// A monotonic timer may pause across system sleep. Recheck wall time
	// within one normal discovery interval, without polling an idle share.
	maxIdleCheckDelay      = 2 * time.Minute
	clockRollbackTolerance = time.Minute
)

// shareActivity belongs to the published link, across receiver sessions and
// route changes. Only transitions reach the engine, never individual blocks.
type shareActivity struct {
	now         func() time.Time
	setDemand   func(active bool)
	diagnostics diagnostics.Sink

	mu         sync.Mutex
	timer      *time.Timer
	lastAccess time.Time
	inFlight   int
	idle       bool
}

func (a *shareActivity) published() <-chan time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastAccess = a.now().Round(0)
	a.timer = time.NewTimer(maxIdleCheckDelay)
	return a.timer.C
}

func (a *shareActivity) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.timer.Stop()
	a.timer = nil
}

func (a *shareActivity) BeginRequest() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inFlight++
	a.resumeLocked("request")
}

func (a *shareActivity) EndRequest() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inFlight--
	if a.inFlight == 0 {
		a.lastAccess = a.now().Round(0)
	}
}

func (a *shareActivity) RootPreloaded() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastAccess = a.now().Round(0)
	a.resumeLocked("root_preload")
}

func (a *shareActivity) resumeLocked(reason string) {
	if !a.idle || a.timer == nil {
		return
	}
	a.timer.Reset(maxIdleCheckDelay)
	a.transitionLocked(false, reason)
}

func (a *shareActivity) checkIdle() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inFlight != 0 {
		a.timer.Reset(maxIdleCheckDelay)
		return
	}
	now := a.now().Round(0)
	if now.Sub(a.lastAccess) < -clockRollbackTolerance {
		a.lastAccess = now
	}
	remaining := shareIdleThreshold - now.Sub(a.lastAccess)
	if remaining > 0 {
		a.timer.Reset(min(remaining, maxIdleCheckDelay))
		return
	}
	a.transitionLocked(true, "idle_threshold")
}

// Serializing the nonblocking demand update with the timer decision prevents
// a stale idle notification overtaking a concurrent receiver's first read.
func (a *shareActivity) transitionLocked(idle bool, reason string) {
	a.idle = idle
	a.setDemand(!idle)
	if a.diagnostics.Enabled() {
		a.diagnostics.Emit(diagnostics.New("share_activity_changed", diagnostics.Fields{
			"idle":              diagnostics.Bool(idle),
			"reason":            diagnostics.Text(reason),
			"idle_threshold_ms": diagnostics.Millis(shareIdleThreshold),
		}))
	}
}
