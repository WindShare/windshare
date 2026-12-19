package peerset

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/session"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer/lanes"
)

func turnPressure(delivered uint64) lanes.SchedulingDemand {
	return lanes.SchedulingDemand{NetworkWaitingBytes: 1, RemainingBytes: 32 << 20, UsefulBytes: delivered}
}

func TestTURNRenewalRequestsFreshCredentialsWhenNetworkWorkResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.runtime.attach(session.LaneIdentity{ID: 100})
		grant := turnGrant("home")
		grant.ValidForMS, grant.RenewAfterMS = 60_000, 45_000
		f.connect(grant, false)
		synctest.Wait()
		first := receive(t, f.attempts)
		f.admit(first)
		tail := lanes.SchedulingDemand{InFlightBytes: 4096, UnfinishedBytes: 4096, RemainingBytes: 4096}
		f.step(44*time.Second, tail)
		f.step(45*time.Second, lanes.SchedulingDemand{CapacityWaitingBytes: 4096})
		if len(f.runtime.requests) != 0 {
			t.Fatal("requested an early or sink-bound renewal")
		}
		f.step(46*time.Second, tail)
		f.reply(f.request(p.TURNAll, "home"), p.TURNOK, "home")
		f.step(46*time.Second, tail)
		renewed := receive(t, f.attempts)
		if renewed.binding.PeerPathID != first.binding.PeerPathID || renewed.binding.AttemptSequence != 2 {
			t.Fatal("normal renewal abandoned the service's established binding")
		}
	})
}

func TestTURNQuotaRecheckIsIndependentOfFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		d := turnPressure(0)
		f.step(0, d)
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK)
		for _, sec := range []int{3, 5, 15, 45} {
			elapsed := time.Duration(sec) * time.Second
			f.step(elapsed, d)
			request := f.request(p.TURNAll, "")
			f.manager.accept(f.origin.Add(elapsed), p.TURNGrants{RequestID: request.RequestID, Status: p.TURNRetryLater, Recheck: p.TURNRecheck{FallbackMS: uint64(120-sec) * 1000}})
		}
		f.step(119*time.Second, d)
		if len(f.runtime.requests) != 0 {
			t.Fatal("retried before the quota window reopened")
		}
		f.step(120*time.Second, d)
		req := f.request(p.TURNAll, "")
		f.manager.accept(f.origin.Add(120*time.Second), p.TURNGrants{
			RequestID: req.RequestID, Status: p.TURNRetryLater, Recheck: p.TURNRecheck{FallbackMS: 60_000},
		})
		f.step(179*time.Second, d)
		if len(f.runtime.requests) != 0 {
			t.Fatal("quota denial rearmed an unrelated exhausted issuer")
		}
		f.step(180*time.Second, d)
		f.reply(f.request(p.TURNAll, ""), p.TURNOK, "recovered")
		f.step(180*time.Second, d)
		if got := receive(t, f.attempts); got.grant.ServiceID != "recovered" {
			t.Fatal("lost quota wakeup after other failures")
		}
	})
}

func TestTURNReboundUsesIssuerDeadlineAndKeepsLiveLaneDuringCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		g := turnGrant("home")
		g.ValidForMS, g.RenewAfterMS = 31_000, 1_000
		f.connect(g, false)
		f.admit(receive(t, f.attempts))
		d := lanes.SchedulingDemand{UnfinishedBytes: 1}
		f.step(time.Second, d)
		req := f.request(p.TURNAll, "home")
		f.manager.accept(f.origin.Add(time.Second), p.TURNGrants{RequestID: req.RequestID, Status: p.TURNOK, Recheck: p.TURNRecheck{FallbackMS: 120_000}})
		f.step(120*time.Second, d)
		if len(f.runtime.requests) != 0 || len(f.manager.services) != 1 {
			t.Fatal("renewal ignored the cooldown or retired a live lane")
		}
		f.step(121*time.Second, d)
		f.request(p.TURNAll, "home")
	})
}

func TestFullTURNRequestEscalationWaitsOnlyForTheOutstandingRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		d := turnPressure(0)
		f.step(0, d)
		parallel := f.request(p.TURNParallel, "")
		f.step(3*time.Second, d)
		if len(f.runtime.requests) != 0 {
			t.Fatal("parallel and all requests were outstanding together")
		}
		f.reply(parallel, p.TURNRetryLater)
		f.step(3*time.Second, d)
		all := f.request(p.TURNAll, "")
		if all.RequestID == parallel.RequestID {
			t.Fatal("stronger request reused the outstanding request ID")
		}
	})
}

func TestEscalationCanRecoverAfterParallelExhaustsItsBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		for _, second := range []int{0, 2, 12, 42} {
			elapsed := time.Duration(second) * time.Second
			fast := turnPressure(uint64(second) * (2 << 20))
			f.step(elapsed, fast)
			f.reply(f.request(p.TURNParallel, ""), p.TURNRetryLater)
			f.step(elapsed, fast)
		}
		f.step(44*time.Second, turnPressure(88<<20))
		if len(f.runtime.requests) != 0 {
			t.Fatal("parallel demand exceeded its bounded retries")
		}
		f.step(47*time.Second, turnPressure(88<<20))
		all := f.request(p.TURNAll, "")
		f.reply(all, p.TURNRetryLater)
		f.step(47*time.Second, turnPressure(88<<20))
		f.step(49*time.Second, turnPressure(88<<20))
		f.request(p.TURNAll, "")
	})
}

func TestPartialTURNGrantsAdmitAvailableServicesAndBoundMissingRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		d := turnPressure(0)
		f.step(0, d)
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK, "parallel")
		f.step(0, d)
		parallel := receive(t, f.attempts)
		f.admit(parallel)

		f.step(3*time.Second, d)
		f.reply(f.request(p.TURNAll, ""), p.TURNPartialRetryable, "parallel", "first-fallback")
		f.step(3*time.Second, d)
		fallback := receive(t, f.attempts)
		if fallback.grant.ServiceID != "first-fallback" || len(f.attempts) != 0 {
			t.Fatal("partial reply restarted a retained service or withheld a fresh one")
		}
		f.admit(fallback)
		// Pressure weakens before backoff ends. The outstanding all budget can
		// resume only when aggregate delivery needs fallback again.
		d.UsefulBytes = 16 << 20
		f.step(5*time.Second, d)
		if len(f.runtime.requests) != 0 {
			t.Fatal("partial fallback retry spent quota on a fast relay")
		}
		for _, second := range []int{8, 18, 48} {
			elapsed := time.Duration(second) * time.Second
			f.step(elapsed-time.Millisecond, d)
			if len(f.runtime.requests) != 0 {
				t.Fatal("repeated partial reply reset or skipped backoff")
			}
			f.step(elapsed, d)
			f.reply(f.request(p.TURNAll, ""), p.TURNPartialRetryable, "parallel", "first-fallback")
			f.step(elapsed, d)
			if len(f.attempts) != 0 {
				t.Fatal("a retained grant restarted its healthy path")
			}
		}
		f.step(90*time.Second, d)
		if len(f.runtime.requests) != 0 {
			t.Fatal("repeated partial responses bypassed the full-request budget")
		}
	})
}

func TestExhaustedTURNServiceFreesItsPlaceForNewlyDiscoveredFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.step(0, turnPressure(0))
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK, "dead", "a", "b", "c")
		f.step(0, turnPressure(0))
		var dead *testTURNAttempt
		for range p.MaxGrantsPerMessage {
			a := receive(t, f.attempts)
			if a.grant.ServiceID == "dead" {
				dead = a
				a.Close()
			} else {
				f.admit(a)
			}
		}
		synctest.Wait()
		f.step(0, turnPressure(0))
		for _, second := range []int{2, 12, 42} {
			elapsed := time.Duration(second) * time.Second
			fast := turnPressure(uint64(second) * (2 << 20))
			f.step(elapsed, fast)
			f.reply(f.request(p.TURNAll, "dead"), p.TURNRetryLater)
			f.step(elapsed, fast)
		}
		if len(f.manager.services) != 3 {
			t.Fatal("exhausted service still occupied a place")
		}
		f.step(45*time.Second, turnPressure(84<<20))
		f.reply(f.request(p.TURNAll, ""), p.TURNPartialRetryable, "dead", "a", "b", "new-fallback")
		f.step(45*time.Second, turnPressure(84<<20))
		next := receive(t, f.attempts)
		if next.grant.ServiceID != "new-fallback" || len(f.attempts) != 0 || len(f.manager.services) != 4 {
			t.Fatal("a duplicate resurrected the dead service or displaced a healthy one")
		}
		if next.binding.PeerSlot != dead.binding.PeerSlot || next.binding.PeerPathID != dead.binding.PeerPathID ||
			next.binding.AttemptSequence != dead.binding.AttemptSequence+1 {
			t.Fatal("released slot did not retain its path identity and sequence")
		}
		f.admit(next)
		f.step(90*time.Second, turnPressure(84<<20))
		if len(f.runtime.requests) != 0 {
			t.Fatal("partial response retried with four services already active")
		}
	})
}

func TestParallelFailureDefersProbeUntilDeliverySlows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		respond := func(sec int, mode p.TURNMode, delays p.TURNRecheck) {
			d := f.request(mode, "")
			f.manager.accept(f.origin.Add(time.Duration(sec)*time.Second), p.TURNGrants{
				RequestID: d.RequestID, Status: p.TURNOK, Recheck: delays,
			})
		}
		f.step(0, turnPressure(0))
		respond(0, p.TURNParallel, p.TURNRecheck{ParallelMS: 5000})
		f.step(3*time.Second, turnPressure(0))
		respond(3, p.TURNAll, p.TURNRecheck{ParallelMS: 2000, FallbackMS: 600_000})
		f.step(5*time.Second, turnPressure(10<<20))
		respond(5, p.TURNParallel, p.TURNRecheck{FallbackMS: 300_000})
		f.step(305*time.Second, turnPressure(610<<20))
		if len(f.runtime.requests) != 0 {
			t.Fatal("slow probe interrupted fast delivery")
		}
		f.step(308*time.Second, turnPressure(610<<20))
		f.request(p.TURNAll, "")
	})
}

func TestParallelQuotaSurvivesFallbackEscalation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		f.step(0, turnPressure(0))
		initial := f.request(p.TURNParallel, "")
		f.manager.accept(f.origin, p.TURNGrants{RequestID: initial.RequestID, Status: p.TURNOK, Recheck: p.TURNRecheck{ParallelMS: 60000}})
		f.step(3*time.Second, turnPressure(0))
		escalated := f.request(p.TURNAll, "")
		f.manager.accept(f.origin.Add(3*time.Second), p.TURNGrants{RequestID: escalated.RequestID, Status: p.TURNOK, Recheck: p.TURNRecheck{ParallelMS: 57000, FallbackMS: 90000}})
		for sec := 4; sec <= 60; sec++ {
			f.step(time.Duration(sec)*time.Second, turnPressure(uint64(sec-3)*(2<<20)))
			if sec < 60 && len(f.runtime.requests) > 0 {
				t.Fatal("early quota retry")
			}
		}
		f.reply(f.request(p.TURNParallel, ""), p.TURNOK)
		f.step(93*time.Second, turnPressure(180<<20))
		if len(f.runtime.requests) != 0 {
			t.Fatal("fast delivery spent fallback quota")
		}
		f.step(96*time.Second, turnPressure(180<<20))
		f.request(p.TURNAll, "")
	})
}

func TestTURNParallelRecheckDoesNotReissueExhaustedFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTURNFixture(t)
		d := turnPressure(0)
		f.step(0, d)
		f.manager.accept(f.origin, p.TURNGrants{RequestID: f.request(p.TURNParallel, "").RequestID, Status: p.TURNOK, Recheck: p.TURNRecheck{ParallelMS: 60000}})
		f.step(3*time.Second, d)
		grant := turnGrant("backup")
		grant.Role = p.TURNRoleFallback
		f.manager.accept(f.origin.Add(3*time.Second), p.TURNGrants{
			RequestID: f.request(p.TURNAll, "").RequestID, Status: p.TURNOK, Recheck: p.TURNRecheck{ParallelMS: 57000}, Grants: []p.TURNGrant{grant},
		})
		f.step(3*time.Second, d)
		receive(t, f.attempts).Close()
		synctest.Wait()
		f.step(3*time.Second, d)
		for _, sec := range []int{5, 15, 45} {
			elapsed := time.Duration(sec) * time.Second
			f.step(elapsed, d)
			f.reply(f.request(p.TURNAll, "backup"), p.TURNRetryLater)
			f.step(elapsed, d)
		}
		f.step(60*time.Second, d)
		f.reply(f.request(p.TURNParallel, ""), p.TURNRetryLater)
		f.step(60*time.Second, d)
		f.step(62*time.Second, d)
		f.request(p.TURNParallel, "")
	})
}
