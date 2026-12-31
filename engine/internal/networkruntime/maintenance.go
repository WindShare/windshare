package networkruntime

import (
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/core/diagnostics"
)

type Activity uint8

const (
	Idle Activity = iota
	Active

	activeRefreshInterval = 2 * time.Minute
	idleRefreshInterval   = 30 * time.Minute
)

func (a Activity) interval() time.Duration {
	if a == Active {
		return activeRefreshInterval
	}
	return idleRefreshInterval
}

// SetActivity publishes the latest demand under the engine's task lock. No
// network operation or worker acknowledgement is on the task admission path.
func (r *Runtime) SetActivity(activity Activity) {
	if r.activityChanged == nil || r.ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	changed := r.activity != activity
	r.activity = activity
	r.mu.Unlock()
	if !changed {
		return
	}
	wake(r.activityChanged)
	if r.diagnostics.Enabled() {
		r.diagnostics.Emit(diagnostics.New("network_activity_changed", diagnostics.Fields{
			"active":              diagnostics.Bool(activity == Active),
			"refresh_interval_ms": diagnostics.Millis(activity.interval()),
		}).At(r.now()))
	}
}

func (r *Runtime) startMaintenance() {
	r.activityChanged = make(chan struct{}, 1)
	changes, unsubscribe := r.watcher.SubscribeEgress()
	r.startCommunity()
	r.workers.Go(func() {
		defer unsubscribe()
		_, _ = r.watcher.Snapshot(r.ctx)
		r.scheduleMaintenance(changes)
	})
}

func (r *Runtime) refreshRelays() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshRelaysLocked(r.generation())
}

func (r *Runtime) refreshRelaysLocked(generation uint64) {
	r.lastRelayRefresh, r.relayGeneration = time.Now(), generation
	wake(r.communityKick)
	wake(r.ownerKick)
}

// Count startup and settings changes towards the same deadline. Short tasks
// then neither repeat a recent refresh nor keep delaying the next one.
func (r *Runtime) scheduleRelaysLocked(generation uint64) time.Duration {
	remaining := r.activity.interval() - time.Since(r.lastRelayRefresh)
	if remaining > 0 && (r.activity == Idle || generation == r.relayGeneration) {
		return remaining
	}
	r.refreshRelaysLocked(generation)
	return r.activity.interval()
}

func (r *Runtime) scheduleMaintenance(changes <-chan networkstate.Snapshot) {
	var frontendKick chan struct{}
	if !r.config.SkipFrontendProbes && r.config.LinkHost != "" {
		frontendKick = r.startWorker(r.checkFrontends)
	}
	var frontendGeneration uint64
	var tick <-chan time.Time
	var timer *time.Timer
	if r.communityKick != nil {
		timer = time.NewTimer(idleRefreshInterval)
		defer timer.Stop()
		tick = timer.C
	}
	for r.ctx.Err() == nil {
		r.mu.Lock()
		generation := r.generation()
		if frontendGeneration == 0 || (r.activity == Active && generation != frontendGeneration) {
			frontendGeneration = generation
			wake(frontendKick)
		}
		if timer != nil {
			timer.Reset(r.scheduleRelaysLocked(generation))
		}
		r.mu.Unlock()
		select {
		case <-r.ctx.Done():
			return
		case <-tick:
		case <-r.activityChanged:
		case _, ok := <-changes:
			if !ok {
				return
			}
			// A new egress invalidates directory backoff even when optional
			// discovery and frontend probes can wait for foreground demand.
			if r.directory != nil {
				r.directory.NetworkChanged()
			}
			if r.community != nil {
				// Cached sockets may refer to mappings owned by the previous TUN.
				r.community.Transport().CloseIdleConnections()
			}
		}
	}
}

// A single pending wake preserves settings changes during a slow probe without
// queuing an unbounded number of passes or blocking the other workers.
func (r *Runtime) startWorker(refresh func()) chan struct{} {
	kick := make(chan struct{}, 1)
	r.workers.Go(func() {
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-kick:
				if r.ctx.Err() == nil {
					refresh()
				}
			}
		}
	})
	return kick
}

func wake(kick chan<- struct{}) {
	select {
	case kick <- struct{}{}:
	default:
	}
}
