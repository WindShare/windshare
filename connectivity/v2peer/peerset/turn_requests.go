package peerset

import (
	"time"

	"github.com/windshare/windshare/connectivity/turnsession"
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

func (b *turnBatch) ready(now time.Time) bool {
	return !b.complete && b.retry.ready(now)
}

// Discovery can start a new batch. Recovery can only revisit a scheduled one.
// A parallel deadline alone must not reissue abandoned fallback credentials.
func (f *turnRequestPlan) next(now time.Time, need turnsession.Need) p.TURNMode {
	if (need.Discovery == p.TURNAll && f.all.ready(now)) || (need.Recover(p.TURNRoleFallback) && f.all.due(now)) {
		return p.TURNAll
	}
	if (need.Discovery != 0 && f.parallel.ready(now)) || (need.Recover(p.TURNRoleParallel) && f.parallel.due(now)) {
		return p.TURNParallel
	}
	return 0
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

// Backfill does not own the deadline for a targeted recovery.
func (f *turnRequestPlan) backfill() {
	f.parallel.complete, f.all.complete = false, false
}
