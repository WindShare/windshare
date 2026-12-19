package networkdirectory

import (
	"context"
	"time"

	"github.com/windshare/windshare/core/nodedirectory"
)

// Joined requests may strengthen the goal, but never relax it. Alias lookups
// can accept an in-flight cached answer if it already resolves every target.
type refreshGoal uint8

const (
	maintainDirectory refreshGoal = iota
	resolveAliases
	revalidateDirectory
)

type refreshCycle struct {
	done              chan struct{}
	targets           map[string]struct{}
	networkGeneration uint64
	initialCursor     nodedirectory.Cursor
	triggered         bool
	goal              refreshGoal
	err               error
}

// RefreshAliases joins the current pass, including startup maintenance, and
// asks it to continue past usable snapshots that still lack these aliases.
func (directory *Directory) RefreshAliases(ctx context.Context, aliases []string) error {
	if len(aliases) == 0 {
		return directory.Refresh(ctx)
	}
	return directory.requestRefresh(ctx, resolveAliases, aliases)
}

func (directory *Directory) requestRefresh(ctx context.Context, goal refreshGoal, aliases []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	directory.mu.Lock()
	if err := directory.ctx.Err(); err != nil {
		directory.mu.Unlock()
		return err
	}
	cycle := directory.refreshing
	now := directory.config.Now()
	if cycle == nil {
		scheduled := goal == maintainDirectory
		if scheduled && now.Before(directory.nextRefresh) {
			directory.mu.Unlock()
			return nil
		}
		if !scheduled && !directory.retryAtLocked(now).IsZero() {
			err := directory.unavailableLocked(now)
			directory.mu.Unlock()
			directory.emitRefreshDeferred(now, err)
			return err
		}
		if goal == resolveAliases && directory.aliasMiss.covers(aliases, now) {
			directory.mu.Unlock()
			return nil
		}
		triggered := scheduled && directory.triggerPending
		if triggered {
			goal = revalidateDirectory
		}
		directory.triggerPending = false
		cycle = &refreshCycle{
			done:              make(chan struct{}),
			targets:           make(map[string]struct{}),
			networkGeneration: directory.networkGeneration,
			initialCursor:     directory.highest,
			triggered:         triggered,
		}
		directory.refreshing = cycle
		go directory.refresh(cycle)
	}
	cycle.goal = max(cycle.goal, goal)
	for _, alias := range aliases {
		cycle.targets[alias] = struct{}{}
	}
	directory.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-directory.ctx.Done():
		return directory.ctx.Err()
	case <-cycle.done:
		return cycle.err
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
		if cycle.triggered && cycle.networkGeneration == directory.networkGeneration && directory.highest == cycle.initialCursor {
			directory.unchangedTriggers = min(directory.unchangedTriggers+1, maxBackoffShift)
		} else {
			directory.unchangedTriggers = 0
		}
		triggerCooldown := min(MinimumBackoff<<directory.unchangedTriggers, MaximumTriggerBackoff)
		directory.nextRefresh = now.Add(RefreshInterval)
		directory.earliestTrigger = now.Add(triggerCooldown)
		if cycle.networkGeneration == directory.networkGeneration {
			directory.recordAliasMissLocked(cycle.targets, now)
		}
		directory.explicitRetryAt = time.Time{}
	case cycle.networkGeneration != directory.networkGeneration:
		// A network transition occurred while this pass was in flight, so its
		// failure reflects the previous network rather than the current one.
		directory.failures = 0
		directory.unchangedTriggers = 0
		directory.triggerPending = false
		directory.nextRefresh = now
		directory.explicitRetryAt = time.Time{}
	default:
		directory.failures = min(directory.failures+1, maxBackoffShift)
		directory.triggerPending = false
		backoff := min(MinimumBackoff*time.Duration(1<<(directory.failures-1)), MaximumBackoff)
		directory.nextRefresh = now.Add(backoff)
		directory.explicitRetryAt = now.Add(min(backoff, ExplicitRetryCooldown))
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

func (directory *Directory) finishIfResolved(cycle *refreshCycle, read mirrorRead, snapshot nodedirectory.Snapshot) bool {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	if read.allowsCachedLive() && cycle.goal == revalidateDirectory {
		return false
	}
	for alias := range cycle.targets {
		if _, ok := snapshot.Resolve(alias); !ok {
			return false
		}
	}
	directory.finishLocked(cycle, nil)
	return true
}
