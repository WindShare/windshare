package lanescheduling

import (
	"testing"
	"time"
)

func TestReplySpacingRequiresAttributablePayload(t *testing.T) {
	const small, large, fragment = 1024, 80 << 10, 64 << 10
	start := time.Unix(1, 0)
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	for _, tc := range []struct {
		name           string
		started, first int
		interleaved    bool
		timed          bool
	}{
		{name: "later payload spans the interval", first: 45, timed: true},
		{name: "completion order reversed", started: -1, first: 45},
		{name: "prefix arrived before the interval", first: 35},
		{name: "spacing accounted for by dispatch", started: 10, first: 45},
		{name: "third response shares the interval", first: 45, interleaved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var samples deliverySamples
			prefix := func() { samples.first(at(tc.first), at(tc.started), fragment, false) }
			if tc.first < 40 {
				prefix()
			}
			samples.first(at(40), start, small, tc.first < 40)
			samples.delivered(at(40), start, at(40), small)
			if tc.first > 40 {
				prefix()
			}
			if tc.interleaved {
				samples.first(at(47), start, small, true)
			}
			samples.continuation(at(50), large-fragment, !tc.interleaved)
			samples.delivered(at(50), at(tc.started), at(tc.first), large)
			if samples.run.creditStep != small {
				t.Fatal("unequal responses expanded receive credit")
			}
			var want float64
			if tc.timed {
				want = (10 * time.Millisecond).Seconds() / large
			}
			if samples.replySecondsPerByte != want {
				t.Fatalf("pace %g, want %g seconds per byte", samples.replySecondsPerByte, want)
			}
		})
	}
}

func TestIsolatedReplyEndsOverlapWithoutRenewingFrontierEvidence(t *testing.T) {
	const small, block = 4096, 1 << 20
	const delay = 40 * time.Millisecond
	now := time.Unix(1, 0)
	var w ReceiveWindow
	deliver := func(p *ReceivePermit, elapsed time.Duration) {
		now = now.Add(elapsed)
		p.Complete(now)
		p.Close()
	}
	deliver(w.TryReserve(small, now), delay)
	first, second := w.TryReserve(small, now), w.TryReserve(small, now)
	deliver(first, delay)
	deliver(second, 16*time.Millisecond)
	paired := now
	deliver(w.TryReserve(small, now), delay)
	load := w.Load(now)
	if load.Evidence != DeliveryResponse || requestCost(load, small).startup != 0 {
		t.Fatal("isolated reply retained overlap credit or granted service")
	}
	later := w.Load(paired.Add(EvidenceLifetime + time.Millisecond))
	queued := DeliveryLoad{Evidence: DeliveryService, RemainingBytes: block / 8, BytesPerSecond: 3 * block / 4, FirstReceiptDelay: delay}
	fresh := CompareFrontier(queued, load, block)
	if fresh.Current <= EvidenceLifetime || fresh.Current >= fresh.Trial {
		t.Fatalf("sample lifetime capped a fresh comparison: %+v", fresh)
	}
	if CompareFrontier(queued, later, block).Basis != ProtectMeasured {
		t.Fatal("a queue shorter than the trial reservation should stay protected")
	}
	queued.RemainingBytes = block / 4
	expired := CompareFrontier(queued, later, block)
	if later.Evidence != DeliveryResponse || expired.Basis != "" {
		t.Fatal("reply spacing must expire independently of the latest response")
	}
}

func TestIncompleteReplyNeedsAHeadStartOnMeasuredQueue(t *testing.T) {
	const block = 1 << 20
	const startup = 500 * time.Millisecond
	var w ReceiveWindow
	start := time.Unix(1, 0)
	small := w.TryReserve(4096, start)
	now := start.Add(40 * time.Millisecond)
	small.Settle(SampleCompleted, now)
	trial := w.TryReserve(block, now)
	trial.Receive(block/16, now.Add(startup))
	trial.Settle(SampleSuperseded, now.Add(startup))

	// The small reply has expired but the interrupted transfer is still recent.
	load := w.Load(now.Add(EvidenceLifetime + time.Millisecond))
	if load.Evidence != DeliveryResponse || load.Response.Bytes != 0 || EstimateForRanking(load, block).Duration >= startup {
		t.Fatalf("expected a cheaper ordinary ranking without a complete reply: %+v", load)
	}
	stream := DeliveryLoad{Evidence: DeliveryService, BytesPerSecond: block, RemainingBytes: block / 2}
	if CompareFrontier(stream, load, block).Basis != ProtectMeasured {
		t.Fatal("the queue drains before the alternative can get a head start")
	}
	stream.RemainingBytes = block
	if CompareFrontier(stream, load, block).Basis != "" {
		t.Fatal("a longer queue should leave the trial eligible")
	}
}

func TestFrontierPrefixRequiresLiveTimedProgress(t *testing.T) {
	const block = 1 << 20
	now := time.Unix(1, 0)
	var w ReceiveWindow
	p := w.TryReserve(block, now)
	defer p.Close()
	now = now.Add(100 * time.Millisecond)
	p.Receive(block/16, now)
	alternative := DeliveryLoad{Evidence: DeliveryResponse, replySecondsPerByte: 4.0 / block}
	load := w.Load(now)
	fresh := CompareFrontier(load, alternative, block)
	if fresh.Basis != ComparePrefix || fresh.Current >= fresh.Trial || load.Evidence != DeliveryResponse || load.BytesPerSecond != 0 {
		t.Fatalf("prefix should only inform selection: %+v, costs %+v", load, fresh)
	}
	if CompareFrontier(load, DeliveryLoad{Evidence: DeliveryResponse}, block).Basis != "" {
		t.Fatal("a lone reply offered no timed comparison")
	}
	now = now.Add(400 * time.Millisecond)
	if silent := CompareFrontier(w.Load(now), alternative, block); silent.Current <= silent.Trial {
		t.Fatal("silent prefix held the frontier")
	}
	p.Complete(now)
	if CompareFrontier(w.Load(now), alternative, block).Basis != "" {
		t.Fatal("settled response retained a live prefix")
	}
}

func TestQueuedFirstReceiptRaceUsesLaneProgressWithoutHidingBlockSilence(t *testing.T) {
	const block = 1 << 20
	var w ReceiveWindow
	now := time.Unix(1, 0)
	older := w.TryReserve(block, now)
	defer older.Close()
	now = now.Add(50 * time.Millisecond)
	older.Receive(block/4, now)
	initial := w.EstimateCompletion(block, now)
	next := w.TryReserve(block, now)
	defer next.Close()
	alternative := RescueCandidate{DeliveryEstimate: DeliveryEstimate{Evidence: DeliveryResponse, Duration: InitialBlockTime}}
	decide := func() RescueReason { return RescueDecision(next.Progress(now), initial, alternative) }

	now = now.Add(InitialBlockTime)
	older.Receive(block/4, now)
	if reason := decide(); reason != "" {
		t.Fatalf("older work is still arriving, got %q", reason)
	}
	now = now.Add(InitialBlockTime)
	if reason := decide(); reason != RescueFasterDelivery {
		t.Fatalf("unanswered lane did not permit a race, got %q", reason)
	}
	older.Receive(block/4, now)
	if reason := decide(); reason != RescueNoProgress {
		t.Fatalf("unrelated receipt masked block silence, got %q", reason)
	}
}

func TestSmallResponseCannotRepriceStreamingLane(t *testing.T) {
	const block = 200 << 10
	now := time.Unix(1, 0)
	var w ReceiveWindow
	stream := w.TryReserve(128000, now)
	now = now.Add(70 * time.Millisecond)
	stream.Receive(65448, now)
	now = now.Add(5 * time.Millisecond)
	stream.Receive(62600, now)
	stream.Close()
	before := w.EstimateCompletion(block, now)
	tiny := w.TryReserve(152, now)
	now = now.Add(70 * time.Millisecond)
	tiny.Receive(200, now)
	tiny.Close()
	if got := w.EstimateCompletion(block, now); got != before {
		t.Fatalf("tiny response changed forecast from %+v to %+v", before, got)
	}
	p := w.TryReserve(block, now)
	defer p.Close()
	if queue := w.EstimateQueue(now); queue >= 70*time.Millisecond {
		t.Fatalf("mispriced content backlog: %s", queue)
	}
}

func TestParallelSingleReceiptsDoNotMeasureService(t *testing.T) {
	now := time.Unix(1, 0)
	var w ReceiveWindow
	warm := w.TryReserve(1024, now)
	now = now.Add(70 * time.Millisecond)
	warm.Complete(now)
	warm.Close()
	first, second := w.TryReserve(200, now), w.TryReserve(200, now)
	now = now.Add(70 * time.Millisecond)
	first.Complete(now)
	now = now.Add(time.Millisecond)
	second.Complete(now)
	first.Close()
	second.Close()
	estimate := w.EstimateCompletion(1024, now)
	if estimate.Evidence != DeliveryResponse || estimate.Duration <= 70*time.Millisecond || estimate.Duration >= 71*time.Millisecond {
		t.Fatalf("parallel replies lost the recent response latency: %+v", estimate)
	}
	if got := w.EstimateCompletion(1<<20, now); got.Duration != InitialBlockTime {
		t.Fatalf("tiny responses priced an unobserved size: %+v", got)
	}
	p := w.TryReserve(1<<20, now)
	defer p.Close()
	if w.EstimateQueue(now) != InitialBlockTime || w.Available() {
		t.Fatal("a large reservation must retain its own cost until receipt")
	}
}

func TestServiceExpiresWhileSmallResponsesKeepLaneActive(t *testing.T) {
	now := time.Unix(1, 0)
	var w ReceiveWindow
	stream := w.TryReserve(128<<10, now)
	now = now.Add(70 * time.Millisecond)
	stream.Receive(64<<10, now)
	now = now.Add(5 * time.Millisecond)
	stream.Receive(64<<10, now)
	stream.Close()
	if w.Load(now).Evidence != DeliveryService {
		t.Fatal("missing service sample")
	}
	now = now.Add(EvidenceLifetime / 2)
	tiny := w.TryReserve(200, now)
	now = now.Add(70 * time.Millisecond)
	tiny.Complete(now)
	tiny.Close()
	now = now.Add(EvidenceLifetime / 2)
	if got := w.Load(now); got.Evidence != DeliveryResponse || got.BytesPerSecond != 0 {
		t.Fatalf("single receipt refreshed service: %+v", got)
	}
	if got := w.EstimateCompletion(200, now); got.Duration != 70*time.Millisecond {
		t.Fatalf("expiring the large sample also discarded the recent small reply: %+v", got)
	}
	recheck := w.TryReserve(1<<20, now)
	defer recheck.Close()
	if w.Available() {
		t.Fatal("old service refilled pipeline")
	}
}

func TestOnlyTimedContinuationsMeasureService(t *testing.T) {
	now := time.Unix(1, 0)
	var w ReceiveWindow
	p := w.TryReserve(4096, now)
	defer p.Close()
	now = now.Add(10 * time.Millisecond)
	p.Receive(1024, now)
	p.Receive(1024, now)
	now = now.Add(100 * time.Millisecond)
	p.Complete(now)
	if got := w.Load(now); got.Evidence != DeliveryResponse || w.UnfinishedBytes() != 0 {
		t.Fatalf("settlement manufactured a service interval: %+v", got)
	}
}

func TestCompleteBurstsAndShortTailsProvideSizeButNotCapacity(t *testing.T) {
	const fragment = 65448
	start := time.Unix(1, 0)
	first := start.Add(10 * time.Millisecond)
	for _, tc := range []struct {
		bytes uint64
		gap   time.Duration
	}{
		{fragment + 1, 2 * time.Millisecond},
		{64 << 10, 2 * time.Millisecond},
		{128000, time.Millisecond / 2},
	} {
		var w ReceiveWindow
		p := w.TryReserve(tc.bytes, start)
		p.Receive(fragment, first)
		end := first.Add(tc.gap)
		p.Receive(tc.bytes-fragment+64, end)
		p.Close()
		got := w.EstimateCompletion(tc.bytes, end)
		if got.Evidence != DeliveryResponse || got.Duration != end.Sub(start) {
			t.Fatalf("lost complete response for %d bytes: %+v", tc.bytes, got)
		}
		if bulk := w.EstimateCompletion(1<<20, end); bulk.Duration > InitialBlockTime {
			t.Fatalf("short tail repriced unrelated work: %+v", bulk)
		}
	}
}

func TestShortIntervalsInfluenceRankingWithoutRenewingOldService(t *testing.T) {
	const fragment = 65448
	const bytes = fragment + fragment/2 - 1
	var w ReceiveWindow
	now := time.Unix(1, 0)
	burst := func() {
		p := w.TryReserve(bytes, now)
		now = now.Add(70 * time.Millisecond)
		p.Receive(fragment, now)
		now = now.Add(3 * time.Millisecond)
		p.Receive(bytes-fragment, now)
		p.Close()
	}
	burst()
	partial := EstimateForRanking(w.Load(now), bytes)
	if partial.Evidence != DeliveryResponse || partial.Duration < 78*time.Millisecond || partial.Duration > 80*time.Millisecond {
		t.Fatalf("expected a smooth transition toward the measured projection: %+v", partial)
	}
	now = now.Add(EvidenceLifetime / 2)
	tiny := w.TryReserve(1, now)
	now = now.Add(70 * time.Millisecond)
	tiny.Complete(now)
	tiny.Close()
	now = now.Add(EvidenceLifetime / 2)
	burst()
	if w.Load(now).Evidence != DeliveryResponse {
		t.Fatal("tiny keepalive refreshed a short interval")
	}
	burst()
	if w.Load(now).Evidence != DeliveryService {
		t.Fatal("fresh timed intervals did not establish service")
	}
}

func TestDelayedTinyTailCannotDominateSubstantialTimedPayload(t *testing.T) {
	const fragment = 65448
	var w ReceiveWindow
	now := time.Unix(1, 0)
	burst := func(tail uint64, gap time.Duration) {
		p := w.TryReserve(fragment+tail, now)
		now = now.Add(70 * time.Millisecond)
		p.Receive(fragment, now)
		now = now.Add(gap)
		p.Receive(tail, now)
		p.Close()
	}
	burst(88, 300*time.Millisecond)
	burst(fragment/2-1, 3*time.Millisecond)
	if load := w.Load(now); load.Evidence != DeliveryService || load.BytesPerSecond < 10<<20 {
		t.Fatalf("short delayed tail collapsed throughput: %+v", load)
	}
}

func TestReservationExcludesOtherWorkAndDrainsOnReceipt(t *testing.T) {
	const small = 8192
	now := time.Unix(1, 0)
	var w ReceiveWindow
	seed := w.TryReserve(small, now.Add(-10*time.Millisecond))
	seed.Complete(now)
	seed.Close()
	one := w.TryReserve(small, now)
	defer one.Close()
	two := w.TryReserve(1<<20, now)
	defer two.Close()
	if queue := w.EstimateQueue(now); queue != 10*time.Millisecond+InitialBlockTime {
		t.Fatalf("earlier work counted twice: %v", queue)
	}
	now = now.Add(20 * time.Millisecond)
	one.Complete(now)
	if queue := w.EstimateQueue(now); queue != InitialBlockTime {
		t.Fatalf("other reply repriced the outstanding reservation: %v", queue)
	}
	two.Receive(1<<19, now)
	if queue := w.EstimateQueue(now); queue != InitialBlockTime/2 || two.Progress(now).Remaining.Duration != queue {
		t.Fatalf("remaining budget doesn't match progress: %v, %+v", queue, two.Progress(now))
	}
	two.Close()
	if queue := w.EstimateQueue(now); queue != 0 {
		t.Fatalf("cancelled work remains charged: %v", queue)
	}
}

func TestDeliveryProgressExcludesNewerReservationsAndReceivedBytes(t *testing.T) {
	const block = uint64(1 << 20)
	now := time.Unix(1, 0)
	var window ReceiveWindow
	first := window.TryReserve(block, now)
	defer first.Close()
	now = now.Add(100 * time.Millisecond)
	first.Receive(block/2, now)
	if got := window.EstimateCompletion(block, now); got.Evidence != DeliveryResponse || got.Duration != InitialBlockTime/2+InitialBlockTime {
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
	if after := window.Load(now); after.BytesPerSecond != beforeTrailing.BytesPerSecond || after.FirstReceiptDelay != beforeTrailing.FirstReceiptDelay {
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
	if window.Load(now).ReservedTime != 0 {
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
		if window.Load(now).Evidence != DeliveryStaleResponse {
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
	recent := DeliveryEstimate{Evidence: DeliveryService, Duration: time.Second}
	unknown := DeliveryEstimate{Evidence: DeliveryUnknown, Duration: InitialBlockTime}
	stale := DeliveryEstimate{Evidence: DeliveryStaleService, Duration: time.Millisecond}
	if CompareDelivery(recent, unknown) >= 0 || CompareDelivery(recent, stale) != 0 ||
		ConservativeDuration(stale) != 2*time.Millisecond ||
		CompareDelivery(recent, DeliveryEstimate{Evidence: DeliveryService, Duration: time.Millisecond}) != 0 {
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
	if got := receive.Load(now); got.BytesPerSecond != before.BytesPerSecond || got.FirstReceiptDelay != before.FirstReceiptDelay {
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
	if got := single.Load(now); got.BytesPerSecond != baseline.BytesPerSecond || got.FirstReceiptDelay != baseline.FirstReceiptDelay {
		t.Fatalf("within-delay trailing receipt collapsed rate: before=%+v after=%+v", baseline, got)
	}
	now = now.Add(150 * time.Millisecond)
	first.Receive(64, now)
	if got := single.Load(now); got.BytesPerSecond != baseline.BytesPerSecond || got.FirstReceiptDelay != baseline.FirstReceiptDelay {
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
	if got := stream.Load(now); got.BytesPerSecond != established.BytesPerSecond || got.FirstReceiptDelay != established.FirstReceiptDelay {
		t.Fatalf("trailing receipt broke next response startup retention: want=%+v got=%+v", established, got)
	}
}
