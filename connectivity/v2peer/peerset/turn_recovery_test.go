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
	f.manager.acceptService(f.origin, grant, false)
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
		synctest.Wait()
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
