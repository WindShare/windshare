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
	complete  bool
	discovery turnRetry
	recheck   turnRetry
}

func (f *turnRequestPlan) batch(mode p.TURNMode) *turnBatch {
	if mode == p.TURNParallel {
		return &f.parallel
	}
	return &f.all
}

func (b *turnBatch) recheckDue(now time.Time) bool {
	return !b.recheck.due.IsZero() && b.recheck.ready(now)
}

func (b *turnBatch) ready(now time.Time) bool {
	return !b.complete && b.discovery.ready(now)
}

// Discovery can start a new batch. Recovery can only revisit a scheduled one.
// A parallel deadline alone must not reissue abandoned fallback credentials.
func (f *turnRequestPlan) next(now time.Time, need turnsession.Need) p.TURNMode {
	if (need.Discovery == p.TURNAll && f.all.ready(now)) || (need.Recover(p.TURNRoleFallback) && f.all.recheckDue(now)) {
		return p.TURNAll
	}
	if (need.Discovery != 0 && f.parallel.ready(now)) || (need.Recover(p.TURNRoleParallel) && f.parallel.recheckDue(now)) {
		return p.TURNParallel
	}
	return 0
}

func (f *turnRequestPlan) begin(mode p.TURNMode) {
	b := f.batch(mode)
	if b.complete {
		b.discovery = turnRetry{}
		b.complete = false
	}
	if mode == p.TURNAll {
		f.parallel.complete = true
	}
}

// Only a reply replaces the sender's schedule. An unanswered request backs
// off the deadlines it covered, never one that opened while it was in flight.
func (f *turnRequestPlan) missed(mode p.TURNMode, sent, now time.Time) {
	f.batch(mode).discovery.failed(now)
	if f.parallel.recheckDue(sent) {
		f.parallel.recheck.failed(now)
	}
	if mode == p.TURNAll && f.all.recheckDue(sent) {
		f.all.recheck.failed(now)
	}
}

func (f *turnRequestPlan) observe(now time.Time, mode p.TURNMode, reply p.TURNGrants) {
	b := f.batch(mode)
	if reply.Status == p.TURNRetryLater || reply.Status == p.TURNPartialRetryable {
		b.discovery.failed(now)
	} else {
		b.complete = true
	}

	f.parallel.recheck = turnRetry{due: recheckDeadline(now, reply.Recheck.ParallelMS)}
	fallback := recheckDeadline(now, reply.Recheck.FallbackMS)
	// Parallel requests can defer an exhausted issuer to slow transfers.
	// Only an all response sees every outstanding fallback deadline.
	previous := f.all.recheck
	if mode == p.TURNAll || (!fallback.IsZero() && (previous.due.IsZero() || previous.exhausted() || fallback.Before(previous.due))) {
		f.all.recheck = turnRetry{due: fallback}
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
