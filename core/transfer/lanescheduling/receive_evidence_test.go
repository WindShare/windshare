package lanescheduling

import (
	"testing"
	"time"
)

func TestDeliveryProgressExcludesNewerReservationsAndReceivedBytes(t *testing.T) {
	const block = uint64(1 << 20)
	now := time.Unix(1, 0)
	var window ReceiveWindow
	first := window.TryReserve(block, now)
	defer first.Close()
	now = now.Add(100 * time.Millisecond)
	first.Receive(block/2, now)
	if got := window.EstimateCompletion(block, now); got.Evidence != DeliveryRecent || got.Duration != 300*time.Millisecond {
		t.Fatal(got)
	}
	before := first.Progress(now).Remaining
	next := window.TryReserve(block, now)
	if next == nil {
		t.Fatal("receipt did not replenish supply")
	}
	defer next.Close()
	if first.Progress(now).Remaining != before {
		t.Fatal("newer work postponed the original attempt")
	}
	now = now.Add(100 * time.Millisecond)
	first.Receive(block/2, now)
	progress := first.Progress(now)
	if progress.RemainingBytes != 0 || progress.Completed || window.UnfinishedBytes() != block {
		t.Fatal("exhausted plaintext budget prematurely completed permit or charged authentication as network work")
	}
	// Trailing record framing after RemainingBytes hits zero must refresh
	// liveness without feeding tiny overhead tails into throughput sampling.
	beforeTrailing := window.Load(now)
	now = now.Add(50 * time.Millisecond)
	first.Receive(128, now)
	if after := window.Load(now); after.BytesPerSecond != beforeTrailing.BytesPerSecond || after.Startup != beforeTrailing.Startup {
		t.Fatalf("trailing receipt altered delivery load: before=%+v after=%+v", beforeTrailing, after)
	}
	trailing := first.Progress(now.Add(10 * time.Millisecond))
	if trailing.RemainingBytes != 0 || trailing.Completed || trailing.Silent != 10*time.Millisecond {
		t.Fatalf("trailing receipt progress = %+v; want RemainingBytes=0 Completed=false Silent=10ms", trailing)
	}
	first.Complete(now.Add(20 * time.Millisecond))
	if !first.Progress(now.Add(30 * time.Millisecond)).Completed {
		t.Fatal("Complete did not mark DeliveryProgress completed")
	}
	first.Close()
	next.Close()
	if window.Load(now).PendingResponses != 0 {
		t.Fatal("closed reservations retained network work")
	}
}

func TestIdleDeliveryEvidenceExpiresWithoutPreventingColdStart(t *testing.T) {
	for _, closed := range []bool{true, false} {
		const block = uint64(1 << 20)
		now := time.Unix(1, 0)
		var window ReceiveWindow
		warm := window.TryReserve(block, now)
		now = now.Add(10 * time.Millisecond)
		warm.Receive(block, now)
		if closed {
			warm.Close()
		}
		defer warm.Close()
		now = now.Add(EvidenceLifetime + time.Millisecond)
		if window.Load(now).Evidence != DeliveryStale {
			t.Fatal("old receipt retained current authority")
		}
		first := window.TryReserve(block, now)
		if first == nil {
			t.Fatal("cold start waited for evidence")
		}
		defer first.Close()
		if window.Load(now).Evidence != DeliveryUnknown || window.TryReserve(block, now) != nil {
			t.Fatal("stale capacity admitted a backlog")
		}
	}
}

func TestRecentEvidenceOutranksBootstrapButNotOtherMeasuredCapacity(t *testing.T) {
	recent := DeliveryEstimate{Evidence: DeliveryRecent, Duration: time.Second}
	unknown := DeliveryEstimate{Evidence: DeliveryUnknown, Duration: InitialBlockTime}
	stale := DeliveryEstimate{Evidence: DeliveryStale, Duration: time.Millisecond}
	if CompareDelivery(recent, unknown) >= 0 || CompareDelivery(recent, stale) != 0 ||
		ConservativeDuration(stale) != 2*time.Millisecond ||
		CompareDelivery(recent, DeliveryEstimate{Evidence: DeliveryRecent, Duration: time.Millisecond}) != 0 {
		t.Fatal("bootstrap must rank after observations; stale observations require conservative cost")
	}
}

func TestStreamingCapacitySurvivesStartupButRespondsToSlowerFragments(t *testing.T) {
	const block = uint64(1 << 20)
	now := time.Unix(1, 0)
	var receive ReceiveWindow
	first := receive.TryReserve(block, now)
	now = now.Add(100 * time.Millisecond)
	first.Receive(block/2, now)
	now = now.Add(10 * time.Millisecond)
	first.Receive(block/2, now)
	first.Close()
	before := receive.Load(now)
	next := receive.TryReserve(block, now)
	defer next.Close()
	now = now.Add(100 * time.Millisecond)
	next.Receive(block/2, now)
	if got := receive.Load(now); got.BytesPerSecond != before.BytesPerSecond || got.Startup != before.Startup {
		t.Fatal("new response latency corrupted streaming capacity")
	}
	now = now.Add(100 * time.Millisecond)
	next.Receive(block/4, now)
	if receive.Load(now).BytesPerSecond >= before.BytesPerSecond {
		t.Fatal("slower streaming fragments did not reduce capacity")
	}
}

func TestTrailingOverheadPreservesRateAcrossStreamingAndNextStartup(t *testing.T) {
	const block = uint64(1 << 20)
	now := time.Unix(1, 0)
	var single ReceiveWindow
	first := single.TryReserve(block, now)
	now = now.Add(100 * time.Millisecond)
	first.Receive(block, now)
	baseline := single.Load(now)
	// Cover trailing receipts arriving both within and beyond the measured
	// response delay so neither streaming nor whole-response sampling runs.
	now = now.Add(60 * time.Millisecond)
	first.Receive(128, now)
	if got := single.Load(now); got.BytesPerSecond != baseline.BytesPerSecond || got.Startup != baseline.Startup {
		t.Fatalf("within-delay trailing receipt collapsed rate: before=%+v after=%+v", baseline, got)
	}
	now = now.Add(150 * time.Millisecond)
	first.Receive(64, now)
	if got := single.Load(now); got.BytesPerSecond != baseline.BytesPerSecond || got.Startup != baseline.Startup {
		t.Fatalf("late trailing receipt collapsed rate: before=%+v after=%+v", baseline, got)
	}
	first.Complete(now)
	first.Close()

	// Ensure trailing overhead does not advance window lastReceipt and trick
	// the next response's first fragment into bypassing startup protection.
	var stream ReceiveWindow
	now = time.Unix(2, 0)
	a := stream.TryReserve(block, now)
	now = now.Add(100 * time.Millisecond)
	a.Receive(block/2, now)
	now = now.Add(10 * time.Millisecond)
	a.Receive(block/2, now)
	established := stream.Load(now)
	now = now.Add(10 * time.Millisecond)
	b := stream.TryReserve(block, now)
	defer b.Close()
	now = now.Add(50 * time.Millisecond)
	a.Receive(128, now)
	a.Complete(now)
	a.Close()

	now = now.Add(50 * time.Millisecond)
	b.Receive(block/2, now)
	if got := stream.Load(now); got.BytesPerSecond != established.BytesPerSecond || got.Startup != established.Startup {
		t.Fatalf("trailing receipt broke next response startup retention: want=%+v got=%+v", established, got)
	}
}
