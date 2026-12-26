package lanescheduling

import (
	"testing"
	"time"
)

func TestFrontierRescuePolicy(t *testing.T) {
	cold := DeliveryEstimate{Evidence: DeliveryUnknown, Duration: InitialBlockTime}
	recent := func(duration time.Duration) DeliveryEstimate {
		return DeliveryEstimate{Evidence: DeliveryService, Duration: duration}
	}
	stale := func(duration time.Duration) DeliveryEstimate {
		return DeliveryEstimate{Evidence: DeliveryStaleService, Duration: duration}
	}
	tests := []struct {
		name        string
		progress    DeliveryProgress
		initial     DeliveryEstimate
		alternative DeliveryEstimate
		unfinished  uint64
		reason      RescueReason
	}{
		{
			name:     "latency alone cannot beat a moving stream",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: 100 * time.Millisecond, Remaining: recent(500 * time.Millisecond)},
			initial:  recent(600 * time.Millisecond), alternative: DeliveryEstimate{Evidence: DeliveryResponse, Duration: 10 * time.Millisecond},
		},
		{
			name:     "overdue stream is already near completion",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: time.Second, Remaining: recent(100 * time.Millisecond)},
			initial:  cold, alternative: DeliveryEstimate{Evidence: DeliveryResponse, Duration: 10 * time.Millisecond},
		},
		{
			name:     "steady narrow transfer is past bootstrap with less than half the wait left",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: 750 * time.Millisecond, Remaining: recent(700 * time.Millisecond)},
			initial:  cold, alternative: DeliveryEstimate{Evidence: DeliveryResponse, Duration: InitialBlockTime},
		},
		{
			name:     "unmeasured progress cannot spend a trial",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: time.Second, Remaining: DeliveryEstimate{Evidence: DeliveryResponse, Duration: time.Second}},
			initial:  cold, alternative: DeliveryEstimate{Evidence: DeliveryResponse, Duration: 10 * time.Millisecond},
		},
		{
			name: "minimum delay protects transient startup",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: MinimumRescueDelay - time.Millisecond,
				Silent: MinimumRescueDelay - time.Millisecond, Remaining: cold},
			initial: cold, alternative: recent(time.Millisecond),
		},
		{
			name: "measured alternative helps before bootstrap expires",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: MinimumRescueDelay,
				Silent: MinimumRescueDelay, Remaining: cold},
			initial: cold, alternative: recent(time.Millisecond), reason: RescueFasterDelivery,
		},
		{
			name: "ongoing receipt can outlive the initial forecast",
			progress: DeliveryProgress{RemainingBytes: 10, Elapsed: 10 * time.Second,
				Silent: 10 * time.Millisecond, Remaining: recent(20 * time.Millisecond)},
			initial: recent(100 * time.Millisecond), alternative: recent(100 * time.Millisecond),
		},
		{
			name:     "completed block needs no network rescue",
			progress: DeliveryProgress{Completed: true, Elapsed: 5 * time.Second, Silent: time.Second, Remaining: recent(time.Millisecond)},
			initial:  cold, alternative: recent(20 * time.Millisecond),
		},
		{
			name: "exhausted byte budget without completion does not trigger faster delivery",
			progress: DeliveryProgress{Elapsed: 300 * time.Millisecond, Silent: 50 * time.Millisecond,
				Remaining: recent(time.Second)},
			initial: recent(300 * time.Millisecond), alternative: recent(100 * time.Millisecond),
		},
		{
			name: "exhausted byte budget rescues once silence outlives forecast",
			progress: DeliveryProgress{Elapsed: 400 * time.Millisecond, Silent: 300 * time.Millisecond,
				Remaining: recent(time.Millisecond)},
			initial: recent(300 * time.Millisecond), alternative: recent(100 * time.Millisecond), reason: RescueNoProgress,
		},
		{
			name: "exhausted byte budget rescues on cold alternative after bootstrap overdue",
			progress: DeliveryProgress{Elapsed: HedgeDelayFactor * InitialBlockTime,
				Silent: HedgeDelayFactor * InitialBlockTime, Remaining: cold},
			initial: cold, alternative: cold, reason: RescueBootstrapOverdue,
		},
		{
			name: "retired carrier still waits surviving hedge delay before rescuing",
			progress: DeliveryProgress{CarrierRetired: true, Elapsed: 500 * time.Millisecond,
				Silent: 200*time.Millisecond - time.Millisecond, Remaining: recent(time.Millisecond)},
			initial: recent(5 * time.Second), alternative: recent(100 * time.Millisecond),
		},
		{
			name: "retired carrier bounds silence wait to surviving alternative",
			progress: DeliveryProgress{CarrierRetired: true, Elapsed: 500 * time.Millisecond,
				Silent: 200 * time.Millisecond, Remaining: recent(time.Millisecond)},
			initial: recent(5 * time.Second), alternative: recent(100 * time.Millisecond), reason: RescueNoProgress,
		},
		{
			name: "retired carrier ignores dead initial forecast for cold alternative",
			progress: DeliveryProgress{CarrierRetired: true, Elapsed: 500 * time.Millisecond,
				Silent: HedgeDelayFactor * InitialBlockTime, Remaining: cold},
			initial: recent(5 * time.Second), alternative: cold, reason: RescueBootstrapOverdue,
		},
		{
			name: "completed block on retired carrier never rescues",
			progress: DeliveryProgress{Completed: true, CarrierRetired: true,
				Elapsed: 5 * time.Second, Silent: 5 * time.Second, Remaining: cold},
			initial: cold, alternative: recent(20 * time.Millisecond),
		},
		{
			name: "silent frontier does not wait for twice an old forecast",
			progress: DeliveryProgress{RemainingBytes: 131072, Elapsed: 8824 * time.Millisecond,
				Silent: 8824 * time.Millisecond, Remaining: stale(250 * time.Millisecond)},
			initial: recent(5056 * time.Millisecond), alternative: recent(439 * time.Millisecond), reason: RescueNoProgress,
		},
		{
			name: "unknown alternative cannot win by bootstrap score",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: HedgeDelayFactor*InitialBlockTime - time.Millisecond,
				Silent: HedgeDelayFactor*InitialBlockTime - time.Millisecond, Remaining: cold},
			initial: cold, alternative: cold,
		},
		{
			name: "unknown alternative retains bounded cold-start liveness",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: HedgeDelayFactor * InitialBlockTime,
				Silent: HedgeDelayFactor * InitialBlockTime, Remaining: cold},
			initial: cold, alternative: cold, reason: RescueBootstrapOverdue,
		},
		{
			name: "fresh progress prevents an unmeasured rescue",
			progress: DeliveryProgress{RemainingBytes: 100, Elapsed: 300 * time.Millisecond,
				Remaining: recent(100 * time.Millisecond)},
			initial: recent(100 * time.Millisecond), alternative: cold,
		},
		{
			name: "startup gets one alternative delivery interval",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: 99 * time.Millisecond,
				Silent: 99 * time.Millisecond, Remaining: recent(time.Second)},
			initial: recent(time.Second), alternative: recent(100 * time.Millisecond),
		},
		{
			name: "old fast evidence can revalidate a slow frontier",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: 400 * time.Millisecond,
				Silent: 5 * time.Millisecond, Remaining: recent(time.Second)},
			initial: recent(time.Second), alternative: stale(100 * time.Millisecond), reason: RescueFasterDelivery,
		},
		{
			name: "a stale alternative can rescue a trickle before the savings disappear",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: 1500 * time.Millisecond,
				Silent: 50 * time.Millisecond, Remaining: recent(7 * time.Second)},
			initial: cold, alternative: stale(1400 * time.Millisecond), reason: RescueFasterDelivery,
		},
		{
			name: "idle measured capacity can recover a proven slowdown before a full alternative interval",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: time.Second,
				Silent: 10 * time.Millisecond, Remaining: recent(5 * time.Second)},
			initial: cold, alternative: recent(2 * time.Second), reason: RescueFasterDelivery,
		},
		{
			name: "early rescue cannot displace independent work on a busy stream",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: time.Second,
				Silent: 10 * time.Millisecond, Remaining: recent(5 * time.Second)},
			initial: cold, alternative: recent(2 * time.Second), unfinished: 1000,
		},
		{
			name: "an expired rate pays its uncertainty penalty only once",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: time.Second,
				Silent: 10 * time.Millisecond, Remaining: recent(7 * time.Second)},
			initial: cold, alternative: stale(2 * time.Second), reason: RescueFasterDelivery,
		},
		{
			name: "stale speed is not counted at face value",
			progress: DeliveryProgress{RemainingBytes: 1000, Elapsed: 400 * time.Millisecond,
				Silent: 5 * time.Millisecond, Remaining: recent(300 * time.Millisecond)},
			initial: recent(time.Second), alternative: stale(100 * time.Millisecond),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := RescueCandidate{DeliveryEstimate: tt.alternative, UnfinishedBytes: tt.unfinished}
			if got := RescueDecision(tt.progress, tt.initial, candidate); got != tt.reason {
				t.Fatalf("rescue: %q, want %q", got, tt.reason)
			}
		})
	}
}
