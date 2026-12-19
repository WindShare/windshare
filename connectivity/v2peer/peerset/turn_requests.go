package peerset

import (
	"time"

	p "github.com/windshare/windshare/core/session/protocolsession"
)

type turnRequestPlan struct {
	parallel, all turnBatch
}

type turnBatch struct {
	complete bool
	recheck  time.Time
	retry    turnRetry
}

func (f *turnRequestPlan) batch(mode p.TURNMode) *turnBatch {
	if mode == p.TURNParallel {
		return &f.parallel
	}
	return &f.all
}

func (b *turnBatch) due(now time.Time) bool {
	return !b.recheck.IsZero() && !now.Before(b.recheck)
}

func (f *turnRequestPlan) needed(now time.Time, mode p.TURNMode) bool {
	if mode == 0 {
		return false
	}
	b := f.batch(mode)
	return f.parallel.due(now) || b.due(now) || (!b.complete && b.retry.ready(now))
}

func (f *turnRequestPlan) begin(now time.Time, mode p.TURNMode) {
	b := f.batch(mode)
	// A quota wakeup permits one check even after transient failures.
	// It must not refill the retry budget of an unrelated failing issuer.
	if b.complete {
		b.retry = turnRetry{}
		b.complete = false
	}
	if b.due(now) {
		b.recheck = time.Time{}
	}
	if mode == p.TURNAll {
		// Escalation takes over transient retries. A parallel issuer's own
		// quota deadline survives even if delivery improves during escalation.
		f.parallel.complete = true
		if f.parallel.due(now) {
			f.parallel.recheck = time.Time{}
		}
	}
}

func (f *turnRequestPlan) observe(now time.Time, mode p.TURNMode, delays p.TURNRecheck) {
	f.parallel.recheck = quotaDeadline(now, delays.ParallelMS)
	if mode == p.TURNAll {
		f.all.recheck = quotaDeadline(now, delays.FallbackMS)
	}
}

func quotaDeadline(now time.Time, ms uint64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return now.Add(time.Duration(ms) * time.Millisecond)
}

type turnCooldown struct {
	mode  p.TURNMode
	until time.Time
}

// Targeted requests select one service and therefore one quota window.
func serviceCooldown(now time.Time, delays p.TURNRecheck) turnCooldown {
	if delays.ParallelMS > 0 {
		return turnCooldown{p.TURNParallel, quotaDeadline(now, delays.ParallelMS)}
	}
	return turnCooldown{p.TURNAll, quotaDeadline(now, delays.FallbackMS)}
}

func (f *turnRequestPlan) vacant(c turnCooldown) {
	b := f.batch(c.mode)
	if b.recheck.IsZero() || c.until.Before(b.recheck) {
		b.recheck = c.until
	}
	// Backfill only within the current level of network demand.
	f.parallel.complete, f.all.complete = false, false
}
