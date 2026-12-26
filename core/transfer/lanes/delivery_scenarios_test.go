package lanes

import (
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/windshare/windshare/core/transfer/lanescheduling"
)

// Shared traffic shapes exercise policy outcomes, not wire-level timing contracts.
func TestDeliveryScenarios(t *testing.T) {
	var scenarios struct {
		Frontier struct {
			BlockBytes, SmallBytes                        uint64
			SmallMs, FirstMs, GapMs, FastGapMs, SlowGapMs int
			Pairs                                         []struct {
				SpacingMs                    float64
				UseRelay, UseRelayWhenQueued bool
				WaitForCredit                bool
			}
		}
		Ranking struct {
			ReplyBytes, RequestBytes                        uint64
			FastMs, SlowMs, FirstFragmentMs, NextFragmentMs int
		}
		FragmentBytes uint64
		Bursts        []struct {
			Name         string
			Bytes        uint64
			GapMs, Count int
			Service      bool
		}
	}
	data, err := os.ReadFile("../../../testdata/transfer/delivery.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &scenarios); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1, 0)
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	t.Run("small replies and measured streams compete for real work", func(t *testing.T) {
		r := scenarios.Frontier
		now := start
		stream := func(lane *laneState, gap int) {
			p := lane.receive.TryReserve(2*scenarios.FragmentBytes, now)
			now = now.Add(ms(r.FirstMs))
			p.Receive(scenarios.FragmentBytes, now)
			now = now.Add(ms(gap))
			p.Receive(scenarios.FragmentBytes, now)
			p.Close()
		}
		descriptor, _ := benchmarkTransferData(t, uint32(r.BlockBytes), 2)
		direct, relay := &laneState{route: RouteDirect}, &laneState{route: RouteRelay}
		set := Set{lanes: map[uint32]*laneState{2: relay}, now: func() time.Time { return now }}
		selectLane := func(path *laneState, order WorkOrder) (*laneState, lanescheduling.Purpose) {
			set.lanes[1] = path
			pending := pendingAdmission{request: Request{Demand: validDemand(t, descriptor, order.Distance)}, order: order}
			ordered := []*laneState{path, relay}
			set.orderLanesLocked(ordered, r.BlockBytes)
			choice := set.pendingCandidateLocked(&pending, ordered, set.allocationPassLocked(now))
			return choice.lane, choice.purpose
		}
		stream(direct, r.GapMs)
		relay.performance.LastAttempt = now
		now = now.Add(ms(r.SmallMs))
		seedDelivery(relay, r.SmallBytes, ms(r.SmallMs), now)
		for _, priority := range []WorkPriority{Download, Preview} {
			if got, purpose := selectLane(direct, WorkOrder{Priority: priority}); got != direct || purpose != lanescheduling.Content {
				t.Errorf("a small response took the %v frontier", priority)
			}
		}
		nearby := r.SmallBytes + r.SmallBytes/2
		ordered := []*laneState{direct, relay}
		set.orderLanesLocked(ordered, nearby)
		if primaryLane(ordered, nearby, 0, now).lane != relay {
			t.Error("measured throughput displaced a faster nearby reply")
		}
		// Three fragments still fit the receive window but take longer than
		// startup. Only a timed comparison can justify adding to that queue.
		withQueue := func() *laneState {
			p := direct.receive.TryReserve(3*scenarios.FragmentBytes, now)
			defer p.Close()
			if !direct.receive.Available() {
				t.Fatal("fixture must leave receive credit")
			}
			got, _ := selectLane(direct, WorkOrder{})
			return got
		}
		if withQueue() != relay {
			t.Error("a busy stream suppressed a trial on an unmeasured lane")
		}
		for _, pair := range r.Pairs {
			first, second := relay.receive.TryReserve(r.SmallBytes, now), relay.receive.TryReserve(r.SmallBytes, now)
			now = now.Add(ms(r.SmallMs))
			first.Complete(now)
			first.Close()
			now = now.Add(time.Duration(pair.SpacingMs * float64(time.Millisecond)))
			second.Complete(now)
			second.Close()
			got, purpose := selectLane(direct, WorkOrder{})
			if (got == relay) != pair.UseRelay || purpose != lanescheduling.Content || got == nil {
				t.Errorf("unexpected frontier choice for replies spaced %gms apart", pair.SpacingMs)
			}
			if queued := withQueue(); queued == nil || (queued == relay) != pair.UseRelayWhenQueued {
				t.Errorf("unexpected queued frontier choice for replies spaced %gms apart", pair.SpacingMs)
			}
			if relay.receive.Load(now).Evidence != lanescheduling.DeliveryResponse {
				t.Fatal("overlapping replies promoted to sustained delivery")
			}
			// With a whole block ahead, even a slower alternative can finish first.
			backlog := direct.receive.TryReserve(r.BlockBytes, now)
			want := relay
			if pair.WaitForCredit {
				want = nil
			}
			if got, _ := selectLane(direct, WorkOrder{}); got != want {
				t.Errorf("unexpected dispatch with a full queue and %gms reply spacing", pair.SpacingMs)
			}
			backlog.Close()
		}
		slow := &laneState{route: RouteDirect}
		stream(slow, r.SlowGapMs)
		if got, _ := selectLane(slow, WorkOrder{}); got != relay {
			t.Error("slow measured path monopolized the frontier")
		}
		// With the frontier in flight, an independent block can measure the
		// other lane before the ordinary idle-lane timer would fire.
		fast := &laneState{route: RouteDirect, inflight: 1}
		stream(fast, r.FastGapMs)
		active := fast.receive.TryReserve(r.BlockBytes, now)
		defer active.Close()
		relay.performance.Begin(now, r.SmallBytes)
		if _, purpose := selectLane(fast, WorkOrder{Distance: 1}); purpose == lanescheduling.Probe {
			t.Error("a lane with unsettled work received another probe")
		}
		relay.performance.Complete(now, r.SmallBytes, true)
		if got, purpose := selectLane(fast, WorkOrder{Distance: 1}); got != relay || purpose != lanescheduling.Probe {
			t.Error("small reply delayed a spare block's first bulk trial")
		}
		set.exploration.Acquire(lanescheduling.Probe, now)
		set.exploration.Release(lanescheduling.Probe)
		if _, purpose := selectLane(fast, WorkOrder{Distance: 1}); purpose == lanescheduling.Probe {
			t.Error("a second probe bypassed the shared cooldown")
		}
		stream(relay, r.FastGapMs)
		if got, purpose := selectLane(direct, WorkOrder{}); got != relay || purpose != lanescheduling.Content {
			t.Error("fast relay did not graduate to ordinary delivery")
		}
	})
	t.Run("a measured relay keeps the frontier but leaves read-ahead to a cheaper direct reply", func(t *testing.T) {
		r := scenarios.Frontier
		direct, relay := &laneState{route: RouteDirect}, &laneState{route: RouteRelay}
		stream := relay.receive.TryReserve(2*scenarios.FragmentBytes, start)
		first := start.Add(ms(r.FirstMs))
		measured := first.Add(ms(r.SlowGapMs))
		stream.Receive(scenarios.FragmentBytes, first)
		stream.Receive(scenarios.FragmentBytes, measured)
		stream.Close()
		now := measured.Add(ms(r.SmallMs))
		seedDelivery(direct, r.SmallBytes, ms(r.SmallMs), now)
		ordered := []*laneState{direct, relay}
		if compareLaneDelivery(direct, relay, r.BlockBytes, now) >= 0 || primaryLane(ordered, r.BlockBytes, 1, now).lane != direct {
			t.Fatal("independent work should still use ordinary ranking")
		}
		if primaryLane(ordered, r.BlockBytes, 0, now).lane != relay {
			t.Fatal("an isolated direct reply displaced an idle measured relay")
		}
		expired := measured.Add(lanescheduling.EvidenceLifetime + time.Millisecond)
		if primaryLane(ordered, r.BlockBytes, 0, expired).lane != direct {
			t.Fatal("stale throughput retained the frontier")
		}
	})
	t.Run("capped reservations retain ordering and a bounded fallback", func(t *testing.T) {
		r := scenarios.Ranking
		slow, fast := &laneState{route: RouteRelay}, &laneState{route: RouteRelay}
		seedDelivery(slow, r.ReplyBytes, ms(r.SlowMs), start)
		seedDelivery(fast, r.ReplyBytes, ms(r.FastMs), start)
		for _, id := range []uint32{1, 2} {
			slow.identity.ID, fast.identity.ID = id, 3-id
			if compareLaneDelivery(fast, slow, r.RequestBytes, start) >= 0 {
				t.Fatalf("slow lane %d won by identity", id)
			}
		}
		initial := slow.receive.EstimateCompletion(r.RequestBytes, start)
		primary := slow.receive.TryReserve(r.RequestBytes, start)
		defer primary.Close()
		if slow.receive.EstimateQueue(start) != lanescheduling.InitialBlockTime {
			t.Fatal("selection penalty charged to queue")
		}
		for _, step := range []struct {
			at   int
			want lanescheduling.RescueReason
		}{
			{r.FirstFragmentMs, ""}, {r.NextFragmentMs, lanescheduling.RescueForecastOverdue},
		} {
			now := start.Add(ms(step.at))
			primary.Receive(scenarios.FragmentBytes, now)
			alt := fast.receive.EstimateCompletion(r.RequestBytes, now)
			if got := lanescheduling.RescueDecision(primary.Progress(now), initial, alt); got != step.want {
				t.Fatalf("after %d ms got %q, want %q", step.at, got, step.want)
			}
		}
	})
	t.Run("an earlier first receipt cannot hide a late completion", func(t *testing.T) {
		r := scenarios.Ranking
		var fast, slow lanescheduling.ReceiveWindow
		first, last := start.Add(ms(r.FastMs)), start.Add(ms(r.SlowMs))
		p := fast.TryReserve(r.ReplyBytes, start)
		p.Complete(first.Add(time.Millisecond))
		p.Close()
		p = slow.TryReserve(r.ReplyBytes, start)
		p.Receive(r.ReplyBytes-1, first)
		p.Receive(1, last)
		p.Close()
		if fast.EstimateCompletion(r.RequestBytes, last) != slow.EstimateCompletion(r.RequestBytes, last) {
			t.Fatal("fixture must reach the same reservation cap")
		}
		rank := func(w *lanescheduling.ReceiveWindow) time.Duration {
			return lanescheduling.EstimateForRanking(w.Load(last), r.RequestBytes).Duration
		}
		if rank(&fast) >= rank(&slow) {
			t.Fatal("delayed completion disappeared behind the first receipt")
		}
	})
	for _, burst := range scenarios.Bursts {
		t.Run(burst.Name, func(t *testing.T) {
			var w lanescheduling.ReceiveWindow
			now := start
			for range burst.Count {
				p := w.TryReserve(burst.Bytes, now)
				now = now.Add(70 * time.Millisecond)
				p.Receive(scenarios.FragmentBytes, now)
				now = now.Add(ms(burst.GapMs))
				p.Receive(burst.Bytes-scenarios.FragmentBytes, now)
				p.Close()
				now = now.Add(100 * time.Millisecond)
			}
			load := w.Load(now)
			if (load.Evidence == lanescheduling.DeliveryService) != burst.Service {
				t.Fatalf("incorrect authority: %+v", load)
			}
			if burst.Service {
				want := float64(burst.Bytes-scenarios.FragmentBytes) / ms(burst.GapMs).Seconds()
				if math.Abs(load.BytesPerSecond-want) > 1 {
					t.Fatalf("gaps contaminated rate: %v, want %v", load.BytesPerSecond, want)
				}
			}
		})
	}
}
