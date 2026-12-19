package peerset

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/peerslot"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer/lanes"
)

func (f *turnFixture) fallback() *testTURNAttempt {
	f.runtime.attach(session.LaneIdentity{ID: 100})
	grant := turnGrant("backup")
	grant.Role = p.TURNRoleFallback
	grant.ValidForMS, grant.RenewAfterMS = 31000, 1000
	f.connect(grant, false)
	synctest.Wait()
	a := receive(f.t, f.attempts)
	f.admit(a)
	return a
}

func (f *turnFixture) deferFallback(at time.Duration) {
	f.manager.accept(f.origin.Add(at), p.TURNGrants{
		RequestID: f.request(p.TURNAll, "backup").RequestID,
		Status:    p.TURNOK, Recheck: p.TURNRecheck{FallbackMS: 6000},
	})
}

func (f *turnFixture) deferInitialFallback() {
	f.step(0, turnPressure(0))
	f.reply(f.request(p.TURNParallel, ""), p.TURNOK)
	f.step(3*time.Second, turnPressure(0))
	f.manager.accept(f.origin.Add(3*time.Second), p.TURNGrants{
		RequestID: f.request(p.TURNAll, "").RequestID,
		Status:    p.TURNOK, Recheck: p.TURNRecheck{FallbackMS: 6000},
	})
}

func TestTURNInitialQuotaWaitsForTailStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.deferInitialFallback()
		tail := lanes.SchedulingDemand{UnfinishedBytes: 4096, InFlightBytes: 4096, RemainingBytes: 4096}
		for second := 4; second <= 10; second++ {
			tail.UnfinishedBytes -= 128
			f.step(time.Duration(second)*time.Second, tail)
		}
		f.step(13*time.Second-time.Millisecond, tail)
		if len(f.runtime.requests) != 0 {
			t.Fatal("progressing tail spent a deferred grant")
		}
		f.step(13*time.Second, tail)
		grant := turnGrant("backup")
		grant.Role = p.TURNRoleFallback
		f.manager.accept(f.origin.Add(13*time.Second), p.TURNGrants{
			RequestID: f.request(p.TURNAll, "").RequestID,
			Status:    p.TURNOK, Grants: []p.TURNGrant{grant},
		})
		f.step(14*time.Second, tail)
		if got := receive(t, f.attempts); got.grant.ServiceID != "backup" || len(f.runtime.requests) != 0 {
			t.Fatal("expected one fallback attempt for the stalled tail")
		}
	})
}

func TestTURNLostFallbackRecheckWaitsForRenewedTailStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.deferInitialFallback()
		tail := lanes.SchedulingDemand{UnfinishedBytes: 4096, InFlightBytes: 4096, RemainingBytes: 4096}
		f.step(6*time.Second, tail)
		f.step(9*time.Second, tail)
		lost := f.request(p.TURNAll, "")
		f.step(17*time.Second, tail)
		f.step(19*time.Second-time.Millisecond, tail)
		tail.UnfinishedBytes -= 128
		f.step(19*time.Second, tail)
		f.reply(lost, p.TURNOK)
		f.step(22*time.Second-time.Millisecond, tail)
		if len(f.runtime.requests) != 0 {
			t.Fatal("retried during backoff or while tail fragments advanced")
		}
		f.step(22*time.Second, tail)
		if len(f.runtime.requests) != 1 {
			t.Fatal("lost fallback recheck after a control timeout")
		}
		f.reply(f.request(p.TURNAll, ""), p.TURNOK)
		f.step(23*time.Second, tail)
		f.step(time.Minute, tail)
		if len(f.runtime.requests) != 0 {
			t.Fatal("retried an answered recheck")
		}
	})
}

func TestTURNLostParallelRecheckUsesBoundedBackoffWithoutRoute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.step(0, turnPressure(0))
		f.respond(p.TURNGrants{
			RequestID: f.request(p.TURNParallel, "").RequestID,
			Status:    p.TURNOK, Recheck: p.TURNRecheck{ParallelMS: 6000},
		})
		blocked := lanes.SchedulingDemand{QueuedBytes: 1, RemainingBytes: 1}
		at := 6 * time.Second
		f.step(at, blocked)
		f.request(p.TURNParallel, "")
		for _, delay := range turnBackoff {
			at += grantResponseTimeout
			f.step(at, blocked)
			at += delay
			f.step(at-time.Millisecond, blocked)
			if len(f.runtime.requests) != 0 {
				t.Fatal("recheck skipped backoff")
			}
			f.step(at, blocked)
			if len(f.runtime.requests) != 1 {
				t.Fatalf("missing parallel recheck at %s", at)
			}
			f.request(p.TURNParallel, "")
		}
		f.step(at+grantResponseTimeout, blocked)
		f.step(at+time.Hour, blocked)
		if len(f.runtime.requests) != 0 {
			t.Fatal("lost replies restarted the retry budget")
		}
	})
}

func TestTURNLostEscalationOnlyBacksOffCoveredRechecks(t *testing.T) {
	for _, tc := range []struct {
		name       string
		parallelMS uint64
		wait       time.Duration
	}{
		{"due at send", 6000, 2 * time.Second},
		{"due in flight", 7000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newTURNFixture(t)
				f.step(0, turnPressure(0))
				f.reply(f.request(p.TURNParallel, ""), p.TURNOK)
				f.step(3*time.Second, turnPressure(0))
				f.respond(p.TURNGrants{
					RequestID: f.request(p.TURNAll, "").RequestID, Status: p.TURNOK,
					Recheck: p.TURNRecheck{ParallelMS: tc.parallelMS, FallbackMS: 6000},
				})
				f.step(9*time.Second, lanes.SchedulingDemand{QueuedBytes: 1, RemainingBytes: 1})
				f.request(p.TURNAll, "")
				parallelOnly := lanes.SchedulingDemand{QueuedBytes: 1, NetworkWaitingBytes: 1, RemainingBytes: 1}
				f.step(17*time.Second, parallelOnly)
				if tc.wait > 0 && len(f.runtime.requests) != 0 {
					t.Fatal("parallel recheck bypassed the lost joint request's backoff")
				}
				f.step(17*time.Second+tc.wait, parallelOnly)
				f.request(p.TURNParallel, "")
			})
		})
	}
}

func TestTURNInitialQuotaRequiresEligibleRouteDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.deferInitialFallback()
		blocked := lanes.SchedulingDemand{QueuedBytes: 1, RemainingBytes: 1}
		f.step(9*time.Second-time.Millisecond, blocked)
		f.step(9*time.Second, lanes.SchedulingDemand{QueuedBytes: 1, CapacityWaitingBytes: 1})
		f.step(10*time.Second, lanes.SchedulingDemand{QueuedBytes: 1, NetworkWaitingBytes: 1, RemainingBytes: 1})
		if len(f.runtime.requests) != 0 {
			t.Fatal("early, sink-bound or parallel-only demand spent the fallback recheck")
		}
		f.step(11*time.Second, blocked)
		f.manager.accept(f.origin.Add(11*time.Second), p.TURNGrants{
			RequestID: f.request(p.TURNAll, "").RequestID,
			Status:    p.TURNOK, Recheck: p.TURNRecheck{FallbackMS: 6000},
		})
		f.manager.step(f.origin.Add(12*time.Second), false, blocked, nil)
		f.step(17*time.Second, blocked)
		if len(f.runtime.requests) != 0 {
			t.Fatal("quota recheck leaked into a new activation")
		}
	})
}

func TestTURNInitialQuotaRechecksOnlyScheduledParallelCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.step(0, turnPressure(0))
		f.manager.accept(f.origin, p.TURNGrants{
			RequestID: f.request(p.TURNParallel, "").RequestID,
			Status:    p.TURNOK, Recheck: p.TURNRecheck{ParallelMS: 6000},
		})
		blocked := lanes.SchedulingDemand{QueuedBytes: 1, RemainingBytes: 1}
		f.step(6*time.Second-time.Millisecond, blocked)
		if len(f.runtime.requests) != 0 {
			t.Fatal("route loss forced early discovery")
		}
		f.step(6*time.Second, blocked)
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK)
		f.step(7*time.Second, blocked)
		if len(f.runtime.requests) != 0 {
			t.Fatal("parallel recheck triggered unsolicited fallback discovery")
		}
	})
}

func TestTURNRecoveryAloneNeverStartsDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.step(0, lanes.SchedulingDemand{QueuedBytes: 1, NetworkWaitingBytes: 1, RemainingBytes: 1 << 20})
		f.step(time.Second, lanes.SchedulingDemand{QueuedBytes: 1, RemainingBytes: 1})
		tail := lanes.SchedulingDemand{InFlightBytes: 1, UnfinishedBytes: 1, RemainingBytes: 1}
		f.step(2*time.Second, tail)
		f.step(5*time.Second, tail)
		if len(f.runtime.requests) != 0 {
			t.Fatal("short transfer initiated discovery without a prior recheck")
		}
	})
}

func TestTURNDetachedQuotaRecoveryTracksTailProgress(t *testing.T) {
	for _, order := range []string{"quota-first", "loss-first"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newTURNFixture(t)
				a := f.fallback()
				tail := lanes.SchedulingDemand{UnfinishedBytes: 4096, InFlightBytes: 4096, RemainingBytes: 4096}
				f.step(0, tail)
				lose := func() { f.runtime.DetachLane(a.lane); synctest.Wait() }
				if order == "loss-first" {
					lose()
					f.step(time.Second, tail)
				}
				f.step(3*time.Second, tail)
				f.deferFallback(3 * time.Second)
				if order == "quota-first" {
					lose()
				}
				f.step(4*time.Second, tail)
				if f.manager.pool.Available() != peerslot.Count {
					t.Fatal("detached service holds a slot")
				}
				for second := 5; second <= 10; second++ {
					tail.UnfinishedBytes -= 128
					f.step(time.Duration(second)*time.Second, tail)
				}
				f.step(12*time.Second, tail)
				if len(f.runtime.requests) != 0 {
					t.Fatal("recovering while the final block was still progressing")
				}
				f.step(13*time.Second, tail)
				req := f.request(p.TURNAll, "backup")
				f.reply(req, p.TURNOK, "backup")
				f.step(13*time.Second, tail)
				if got := receive(t, f.attempts); got.grant.ServiceID != "backup" {
					t.Fatal("missing targeted recovery")
				}
			})
		})
	}
}

func TestTURNQuotaRecoveryYieldsToBackfillAndConsumerPressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		a := f.fallback()
		blocked := lanes.SchedulingDemand{QueuedBytes: 2048}
		f.step(time.Second, blocked)
		f.deferFallback(time.Second)
		f.runtime.DetachLane(a.lane)
		synctest.Wait()
		f.step(2*time.Second, blocked)
		f.step(3*time.Second, turnPressure(0))
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK, "a", "b", "c", "d")
		f.step(3*time.Second, turnPressure(0))
		var first *testTURNAttempt
		for range p.MaxGrantsPerMessage {
			leg := receive(t, f.attempts)
			f.admit(leg)
			if first == nil {
				first = leg
			}
		}
		f.step(8*time.Second, blocked)
		if len(f.runtime.requests) != 0 {
			t.Fatal("displaced backfill after quota recovery")
		}
		f.runtime.DetachLane(first.lane)
		synctest.Wait()
		idle := lanes.SchedulingDemand{QueuedBytes: 2048, CapacityWaitingBytes: 2048}
		f.step(9*time.Second, idle)
		f.step(11*time.Second, idle)
		if len(f.runtime.requests) != 0 {
			t.Fatal("consumer wait spent credentials")
		}
		f.manager.step(f.origin.Add(12*time.Second), false, blocked, nil)
		f.step(13*time.Second, blocked)
		if len(f.runtime.requests) != 0 || f.manager.pool.Available() != peerslot.Count {
			t.Fatal("recovery leaked across activation")
		}
	})
}

func TestTURNFastDeliveryDefersLostFallbackOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		d := turnPressure(0)
		f.step(0, d)
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK)
		f.step(3*time.Second, d)
		req := f.request(p.TURNAll, "")
		backup := turnGrant("backup")
		backup.Role = p.TURNRoleFallback
		f.manager.accept(f.origin.Add(3*time.Second), p.TURNGrants{RequestID: req.RequestID, Status: p.TURNOK, Grants: []p.TURNGrant{backup, turnGrant("parallel")}})
		f.step(3*time.Second, d)
		for range 2 {
			a := receive(t, f.attempts)
			f.admit(a)
			f.runtime.DetachLane(a.lane)
		}
		synctest.Wait()
		f.step(4*time.Second, turnPressure(16<<20))
		f.step(6*time.Second, turnPressure(24<<20))
		f.reply(f.request(p.TURNAll, "parallel"), p.TURNOK, "parallel")
		if len(f.runtime.requests) != 0 {
			t.Fatal("healthy delivery rebuilt fallback")
		}
		f.step(9*time.Second, turnPressure(24<<20))
		f.deferFallback(9 * time.Second)
		f.step(10*time.Second, turnPressure(24<<20))
		f.reply(f.request(p.TURNAll, ""), p.TURNOK, "extra")
		f.step(10*time.Second, turnPressure(24<<20))
		if got := receive(t, f.attempts); got.grant.ServiceID != "parallel" {
			t.Fatal("lost parallel recovery")
		}
		if got := receive(t, f.attempts); got.grant.ServiceID != "extra" {
			t.Fatal("quota after slot release suppressed backfill")
		}
	})
}

func TestTURNLateRenewalUsesCurrentDemandAndOriginalDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume time.Duration
	}{{"reuse", 6 * time.Second}, {"renewal-due", 13 * time.Second}, {"expired", 40 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newTURNFixture(t)
				a := f.fallback()
				f.step(0, turnPressure(0))
				f.reply(f.request(p.TURNParallel, ""), p.TURNOK)
				f.step(time.Second, turnPressure(4<<20))
				req := f.request(p.TURNAll, "backup")
				f.runtime.DetachLane(a.lane)
				synctest.Wait()
				f.step(2*time.Second, turnPressure(8<<20))
				grant := turnGrant("backup")
				grant.Role = p.TURNRoleFallback
				// One second in the receive queue plus the time waiting for demand.
				grant.ValidForMS, grant.RenewAfterMS = 31_000, 11_000
				f.respond(p.TURNGrants{RequestID: req.RequestID, Status: p.TURNOK, Grants: []p.TURNGrant{grant}})
				f.step(3*time.Second, turnPressure(12<<20))
				if len(f.attempts) != 0 || f.manager.pool.Available() != peerslot.Count {
					t.Fatal("late renewal rebuilt an idle fallback or reserved a slot")
				}
				blocked := lanes.SchedulingDemand{QueuedBytes: 4096, RemainingBytes: 4096}
				f.step(tc.resume, blocked)
				if tc.resume >= 13*time.Second {
					if len(f.attempts) != 0 {
						t.Fatal("used a grant past its renewal deadline")
					}
					f.request(p.TURNAll, "backup")
					return
				}
				if len(f.runtime.requests) != 0 {
					t.Fatal("requested a second credential while the deferred grant was reusable")
				}
				next := receive(t, f.attempts)
				if next.grant.ValidForMS != 27000 || next.grant.RenewAfterMS != 7000 {
					t.Fatalf("remaining lifetime %d, renewal %d", next.grant.ValidForMS, next.grant.RenewAfterMS)
				}
				f.admit(next)
				f.step(13*time.Second-time.Millisecond, blocked)
				if len(f.runtime.requests) != 0 {
					t.Fatal("early renewal")
				}
				f.step(13*time.Second, blocked)
				f.request(p.TURNAll, "backup")
			})
		})
	}
}

func TestTURNLateMixedGrantsAdmitOnlyUsefulServices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.step(0, turnPressure(0))
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK)
		f.step(3*time.Second, turnPressure(0))
		req := f.request(p.TURNAll, "")
		backup := turnGrant("backup")
		backup.Role = p.TURNRoleFallback
		f.respond(p.TURNGrants{RequestID: req.RequestID, Status: p.TURNOK, Grants: []p.TURNGrant{backup, turnGrant("parallel")}})
		f.step(4*time.Second, turnPressure(16<<20))
		if len(f.attempts) != 1 || receive(t, f.attempts).grant.ServiceID != "parallel" {
			t.Fatal("fast transfer should admit only parallel capacity")
		}
		f.step(7*time.Second, turnPressure(16<<20))
		if len(f.runtime.requests) != 0 || receive(t, f.attempts).grant.ServiceID != "backup" {
			t.Fatal("did not reuse the static fallback on stall")
		}
	})
}

func TestTURNDeferredGrantCannotOutliveDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.step(0, turnPressure(0))
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK, "home")
		f.step(time.Second, lanes.SchedulingDemand{QueuedBytes: 1, CapacityWaitingBytes: 1})
		if len(f.attempts) != 0 || f.manager.pool.Available() != peerslot.Count {
			t.Fatal("sink pressure started a connection or reserved a slot")
		}
		f.manager.step(f.origin.Add(time.Second), false, lanes.SchedulingDemand{}, nil)
		f.step(2*time.Second, lanes.SchedulingDemand{QueuedBytes: 1})
		if len(f.attempts) != 0 || len(f.runtime.requests) != 0 {
			t.Fatal("a later download inherited a deferred grant")
		}
	})
}
