package relayset

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

// Fit the native relay's default per-source anonymous budget even after a
// restart loses residency. Leave room to withdraw while reconnects stall.
const (
	controlCapacity = 6
	resumeCapacity  = controlCapacity - 1
)

// SenderControls coordinates the live handshakes of all shares in one engine.
// The zero value is ready to use. Distinct relay identities never wait on one another.
type SenderControls struct {
	mu      sync.Mutex
	windows map[v2.RelayIdentity]*controlWindow
}

type controlWindow struct {
	active       int
	resuming     int
	waitingStops int
	changed      chan struct{}
}

func (controls *SenderControls) windowLocked(relay v2.RelayIdentity) *controlWindow {
	if controls.windows == nil {
		controls.windows = make(map[v2.RelayIdentity]*controlWindow)
	}
	window := controls.windows[relay]
	if window == nil {
		window = &controlWindow{}
		controls.windows[relay] = window
	}
	return window
}

func (window *controlWindow) waitLocked() <-chan struct{} {
	if window.changed == nil {
		window.changed = make(chan struct{})
	}
	return window.changed
}

func (controls *SenderControls) notifyLocked(relay v2.RelayIdentity, window *controlWindow) {
	if window.changed != nil {
		close(window.changed)
		window.changed = nil
	}
	if window.active == 0 && window.waitingStops == 0 {
		delete(controls.windows, relay)
	}
}

// A resume waiter owns neither a relay slot nor a network permit. It competes
// again after a wake, so the window can disappear while it is asleep.
func (controls *SenderControls) tryResume(relay v2.RelayIdentity) (func(), <-chan struct{}) {
	controls.mu.Lock()
	defer controls.mu.Unlock()
	window := controls.windowLocked(relay)
	if window.waitingStops > 0 || window.resuming >= resumeCapacity || window.active >= controlCapacity {
		return nil, window.waitLocked()
	}
	window.active++
	window.resuming++
	return func() {
		controls.mu.Lock()
		window.resuming--
		window.active--
		controls.notifyLocked(relay, window)
		controls.mu.Unlock()
	}, nil
}

// Neither gate may sleep holding the other. Begin rechecks route eligibility
// and any shared Retry-After whenever the control window changes.
func (lifecycle *SenderLifecycle) acquireResume(ctx context.Context) (dialAdmission, error) {
	var queued time.Time
	for {
		if err := ctx.Err(); err != nil {
			return dialAdmission{}, err
		}
		permit, err := lifecycle.beginAttempt(ctx)
		if err != nil {
			return dialAdmission{}, err
		}
		if lifecycle.config.Controls == nil {
			return dialAdmission{permit: permit}, nil
		}
		release, changed := lifecycle.config.Controls.tryResume(lifecycle.relay)
		if changed == nil {
			lifecycle.traceControlWait(ctx, "resume", queued)
			return dialAdmission{permit: permit, releaseControl: release}, nil
		}
		if permit != nil {
			permit.Release()
		}
		if queued.IsZero() {
			queued = lifecycle.config.Clock.Now()
		}
		select {
		case <-ctx.Done():
			return dialAdmission{}, ctx.Err()
		case <-changed:
		}
	}
}

func (lifecycle *SenderLifecycle) acquireStop(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	controls := lifecycle.config.Controls
	if controls == nil {
		return func() {}, nil
	}
	controls.mu.Lock()
	window := controls.windowLocked(lifecycle.relay)
	window.waitingStops++
	var queued time.Time
	for window.active >= controlCapacity && ctx.Err() == nil {
		changed := window.waitLocked()
		controls.mu.Unlock()
		if queued.IsZero() {
			queued = lifecycle.config.Clock.Now()
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
		controls.mu.Lock()
	}
	window.waitingStops--
	if err := ctx.Err(); err != nil {
		controls.notifyLocked(lifecycle.relay, window)
		controls.mu.Unlock()
		if !queued.IsZero() && errors.Is(err, context.DeadlineExceeded) {
			slog.DebugContext(ctx, "relay_stop_queue_timeout",
				"share_instance_id", lifecycle.config.Fresh.ShareInstance, "stop_id", lifecycle.stopID,
				"relay", lifecycle.relay, "wait", lifecycle.config.Clock.Now().Sub(queued))
		}
		return nil, err
	}
	window.active++
	// Several releases can coalesce before the last queued STOP runs.
	// Wake any resumes that yielded to it while other slots became free.
	if window.waitingStops == 0 && window.active < controlCapacity {
		controls.notifyLocked(lifecycle.relay, window)
	}
	controls.mu.Unlock()
	lifecycle.traceControlWait(ctx, "stop", queued)
	return func() {
		controls.mu.Lock()
		window.active--
		controls.notifyLocked(lifecycle.relay, window)
		controls.mu.Unlock()
	}, nil
}

func (lifecycle *SenderLifecycle) traceControlWait(ctx context.Context, operation string, queued time.Time) {
	if !queued.IsZero() {
		slog.DebugContext(ctx, "relay_control_dequeued", "share_instance_id", lifecycle.config.Fresh.ShareInstance,
			"relay", lifecycle.relay, "operation", operation, "wait", lifecycle.config.Clock.Now().Sub(queued))
	}
}
