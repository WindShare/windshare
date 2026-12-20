package networkdirectory

import (
	"context"
	"time"

	"github.com/windshare/windshare/core/nodedirectory"
)

// The origin determines scheduling and HTTP cache policy once. Joining a
// pass can add aliases to look for, but cannot invalidate accepted snapshots.
type refreshOrigin string

const (
	periodicRefresh  refreshOrigin = "periodic"
	triggeredRefresh refreshOrigin = "triggered"
	explicitRefresh  refreshOrigin = "explicit"
)

type refreshCycle struct {
	done              chan struct{}
	searches          []aliasDemand
	maintenance       bool
	networkGeneration uint64
	initialCursor     nodedirectory.Cursor
	origin            refreshOrigin
	err               error
}

// Demand ends when a caller connects, even if it still wants to consume
// the current read. Each link owns its interest in a shared alias.
type aliasDemand struct {
	aliases             []string
	canceled, satisfied <-chan struct{}
}

func (d aliasDemand) active() bool {
	select {
	case <-d.canceled:
		return false
	case <-d.satisfied:
		return false
	default:
		return true
	}
}

func (cycle *refreshCycle) targets() map[string]struct{} {
	targets := make(map[string]struct{})
	for _, demand := range cycle.searches {
		if demand.active() {
			for _, alias := range demand.aliases {
				targets[alias] = struct{}{}
			}
		}
	}
	return targets
}

// RefreshAliases waits for this caller's aliases or the end of a shared pass.
// A nil error allows unresolved targets. LookupAliases reports usable nodes
// and the earliest retry without starting another read.
func (directory *Directory) RefreshAliases(ctx context.Context, aliases []string, satisfied <-chan struct{}) error {
	if len(aliases) == 0 {
		return directory.Refresh(ctx)
	}
	return directory.requestRefresh(ctx, explicitRefresh, aliasDemand{aliases: aliases, canceled: ctx.Done(), satisfied: satisfied})
}

func (directory *Directory) requestRefresh(ctx context.Context, origin refreshOrigin, demand aliasDemand) error {
	aliases := demand.aliases
	if err := ctx.Err(); err != nil {
		return err
	}
	directory.mu.Lock()
	if err := directory.ctx.Err(); err != nil {
		directory.mu.Unlock()
		return err
	}
	if !directory.hasRefreshSource() {
		directory.mu.Unlock()
		return blocked(Unprovisioned, nil)
	}
	if !demand.active() {
		directory.mu.Unlock()
		return ctx.Err()
	}
	now := directory.config.Now()
	// Installation can race the gap between a link lookup and its refresh.
	plan := directory.planAliasesLocked(aliases, now)
	if len(aliases) > 0 && len(plan.unresolved) == 0 {
		directory.mu.Unlock()
		return nil
	}
	scheduled := origin == periodicRefresh
	// Return before inspecting an in-flight pass so bounded early wakes before
	// nextRefresh neither start network I/O nor promote an abandonable
	// alias-only pass to maintenance.
	if scheduled && now.Before(directory.nextRefresh) {
		directory.mu.Unlock()
		return nil
	}
	cycle := directory.refreshing
	if cycle == nil {
		if !scheduled && !directory.retryAtLocked(now).IsZero() {
			err := directory.unavailableLocked(now)
			directory.mu.Unlock()
			directory.emitRefreshDeferred(now, err)
			return err
		}
		if plan.retryAfter > 0 {
			directory.mu.Unlock()
			return nil
		}
		if scheduled && directory.triggerPending {
			origin = triggeredRefresh
		}
		directory.triggerPending = false
		cycle = &refreshCycle{
			done:              make(chan struct{}),
			networkGeneration: directory.networkGeneration,
			initialCursor:     directory.highest,
			origin:            origin,
		}
		directory.refreshID++
		directory.refreshing = cycle
		go directory.refresh(cycle)
	}
	var changed <-chan struct{}
	if len(aliases) > 0 {
		demand.aliases = plan.unresolved
		cycle.searches = append(cycle.searches, demand)
		changed = directory.changed
	} else {
		cycle.maintenance = true
	}
	directory.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-directory.ctx.Done():
			return directory.ctx.Err()
		case <-cycle.done:
			return cycle.err
		case <-changed:
			lookup := directory.LookupAliases(aliases)
			if resolvesAll(lookup.Snapshot, aliases) {
				return nil
			}
			changed = lookup.Changed
		}
	}
}

// finishLocked makes completion and the decision about outstanding aliases atomic.
func (directory *Directory) finishLocked(cycle *refreshCycle, err error) {
	directory.lastError = err
	now := directory.config.Now()
	switch {
	case err == nil:
		directory.failures = 0
		directory.triggerPending = false
		if cycle.origin == triggeredRefresh && cycle.networkGeneration == directory.networkGeneration && directory.highest == cycle.initialCursor {
			directory.unchangedTriggers = min(directory.unchangedTriggers+1, maxBackoffShift)
		} else {
			directory.unchangedTriggers = 0
		}
		triggerCooldown := min(MinimumBackoff<<directory.unchangedTriggers, MaximumTriggerBackoff)
		directory.nextRefresh = directory.nextPeriodicRefreshLocked(now)
		directory.earliestTrigger = now.Add(triggerCooldown)
		directory.explicitRetryAt = time.Time{}
	case cycle.networkGeneration != directory.networkGeneration:
		// A network transition occurred while this pass was in flight, so its
		// failure reflects the previous network rather than the current one.
		directory.failures = 0
		directory.unchangedTriggers = 0
		directory.triggerPending = false
		directory.explicitRetryAt = time.Time{}
		if directory.backgroundMaintenanceActiveLocked(now) {
			directory.nextRefresh = now
		} else {
			directory.nextRefresh = directory.nextPeriodicRefreshLocked(now)
		}
	default:
		directory.triggerPending = false
		if directory.backgroundMaintenanceActiveLocked(now) {
			directory.failures = min(directory.failures+1, maxBackoffShift)
			backoff := min(MinimumBackoff*time.Duration(1<<(directory.failures-1)), MaximumBackoff)
			directory.nextRefresh = now.Add(backoff)
			directory.explicitRetryAt = now.Add(min(backoff, ExplicitRetryCooldown))
		} else {
			directory.failures = 0
			directory.nextRefresh = directory.nextPeriodicRefreshLocked(now)
			directory.explicitRetryAt = now.Add(ExplicitRetryCooldown)
		}
	}
	// Sink.Emit is strictly nonblocking; emitting before clearing refreshing and
	// closing done keeps both Refresh callers and Close ordered after publication.
	directory.emitRefreshCompleted(now, directory.highest, directory.failures, directory.unchangedTriggers, directory.nextRefresh, directory.earliestTrigger, directory.explicitRetryAt, err)
	directory.refreshing = nil
	directory.notifySchedule()
	if err != nil {
		cycle.err = directory.unavailableLocked(now)
	}
	close(cycle.done)
}

func (directory *Directory) refresh(cycle *refreshCycle) {
	ctx, cancel := context.WithTimeout(directory.ctx, RefreshTimeout)
	defer cancel()
	err := directory.tryMirrors(ctx, cycle)
	if err != nil {
		directory.mu.Lock()
		directory.finishLocked(cycle, err)
		directory.mu.Unlock()
	}
}

func resolvesAll(snapshot nodedirectory.Snapshot, aliases []string) bool {
	for _, alias := range aliases {
		if _, ok := snapshot.Resolve(alias); !ok {
			return false
		}
	}
	return true
}

func (directory *Directory) finishIfIdle(cycle *refreshCycle, snapshot nodedirectory.Snapshot) bool {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	// A read can outlast a deadline or install a revision that clears it.
	// Never hold the shared pass open just to wait for a future deadline.
	now := directory.config.Now()
	due := false
	for alias := range cycle.targets() {
		if _, ok := snapshot.Resolve(alias); !ok && directory.aliasDelayLocked(alias, now) == 0 {
			due = true
		}
	}
	if due {
		return false
	}
	directory.finishLocked(cycle, nil)
	return true
}
