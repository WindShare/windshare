package lanescheduling

import "time"

func (w *ReceiveWindow) Load(now time.Time) DeliveryLoad {
	load := DeliveryLoad{RemainingBytes: w.remaining, Evidence: w.samples.evidence(now), Startup: w.samples.response}
	for _, response := range w.responses {
		if response.remaining > 0 {
			load.PendingResponses++
		}
	}
	if load.Evidence.HasService() {
		load.Startup = w.samples.baseDelay
		load.BytesPerSecond = w.samples.rate
	} else if w.samples.largestAt.Equal(w.samples.lastReceipt) || now.Sub(w.samples.largestAt) <= w.samples.lifetime() {
		load.ObservedBytes = w.samples.largestFirst
	}
	return load
}

func (w *ReceiveWindow) EstimateCompletion(bytes uint64, now time.Time) DeliveryEstimate {
	return EstimateCompletion(w.Load(now), bytes)
}

func (w *ReceiveWindow) EstimateQueue(now time.Time) time.Duration {
	return EstimateQueue(w.Load(now))
}

func (p *ReceivePermit) Progress(now time.Time) DeliveryProgress {
	load := p.window.Load(now)
	load.RemainingBytes, load.PendingResponses = 0, 0
	// Newer reservations must not postpone an older attempt's prediction.
	for _, earlier := range p.window.responses {
		if earlier == p {
			break
		}
		load.RemainingBytes += earlier.remaining
		if earlier.remaining > 0 {
			load.PendingResponses++
		}
	}
	elapsed := max(time.Duration(0), now.Sub(p.started))
	var startup time.Duration
	if p.first {
		startup = max(0, EstimateStartup(load, p.remaining)-elapsed)
	}
	progressAt := p.lastReceipt
	if progressAt.IsZero() {
		progressAt = p.started
	}
	return DeliveryProgress{
		RemainingBytes: p.remaining, AwaitingFirstReceipt: p.first, Completed: p.completed || p.closed,
		Elapsed: elapsed, Silent: max(0, now.Sub(progressAt)),
		Remaining: estimateRemaining(load, p.remaining, startup),
	}
}
