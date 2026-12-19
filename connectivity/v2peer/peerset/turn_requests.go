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
	// The receiver retries incomplete control exchanges. The sender owns
	// individual issuers, so a scheduled recheck survives a lost exchange.
	if b.complete {
		b.retry = turnRetry{}
		b.complete = false
	}
	if b.due(now) {
		b.recheck = time.Time{}
	}
	if mode == p.TURNAll {
		// Escalation supersedes control retries but keeps parallel deadlines.
		f.parallel.complete = true
		if f.parallel.due(now) {
			f.parallel.recheck = time.Time{}
		}
	}
}

func (f *turnRequestPlan) observe(now time.Time, mode p.TURNMode, delays p.TURNRecheck) {
	f.parallel.recheck = recheckDeadline(now, delays.ParallelMS)
	fallback := recheckDeadline(now, delays.FallbackMS)
	// Parallel requests can defer an exhausted issuer to slow transfers.
	// Only an all response sees every outstanding fallback deadline.
	if mode == p.TURNAll || (!fallback.IsZero() && (f.all.recheck.IsZero() || fallback.Before(f.all.recheck))) {
		f.all.recheck = fallback
	}
}

func recheckDeadline(now time.Time, ms uint64) time.Time {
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
		return turnCooldown{p.TURNParallel, recheckDeadline(now, delays.ParallelMS)}
	}
	return turnCooldown{p.TURNAll, recheckDeadline(now, delays.FallbackMS)}
}

func (f *turnRequestPlan) vacant(c turnCooldown) {
	b := f.batch(c.mode)
	if b.recheck.IsZero() || c.until.Before(b.recheck) {
		b.recheck = c.until
	}
	// Backfill only within the current level of network demand.
	f.parallel.complete, f.all.complete = false, false
}
