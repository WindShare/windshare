package lanescheduling

import "time"

func (w *ReceiveWindow) Load(now time.Time) DeliveryLoad {
	return w.loadBefore(now, nil)
}

// Freeze only the request's own cost at admission. Until service is known,
// a small reply on the same lane cannot reprice an outstanding large block.
func (p *ReceivePermit) remainingCost(now time.Time) deliveryCost {
	var startup time.Duration
	if p.firstReceipt.IsZero() {
		startup = max(0, p.reserved.startup-max(0, now.Sub(p.started)))
	}
	return deliveryCost{startup: startup, work: time.Duration(float64(p.reserved.work) * float64(p.remaining) / float64(p.totalBytes))}
}

func (w *ReceiveWindow) loadBefore(now time.Time, stop *ReceivePermit) DeliveryLoad {
	load := w.samples.load(now)
	if stop == nil && load.Evidence.HasService() {
		load.RemainingBytes = w.remaining
		return load
	}
	for _, response := range w.responses {
		if response == stop {
			break
		}
		load.RemainingBytes += response.remaining
		if !load.Evidence.HasService() {
			load.ReservedTime = response.remainingCost(now).after(load.ReservedTime)
			if response.receiving && load.prefixSecondsPerByte == 0 {
				// The oldest live prefix includes startup. Silence beyond that
				// interval must weaken the observation even before it expires.
				elapsed := response.lastReceipt.Sub(response.started)
				if elapsed >= MinimumSampleTime {
					load.prefixSecondsPerByte = max(elapsed, now.Sub(response.lastReceipt)).Seconds() / float64(response.totalBytes-response.remaining)
				}
			}
		}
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
	// Newer reservations must not postpone an older attempt's prediction.
	load := p.window.loadBefore(now, p)
	elapsed := max(time.Duration(0), now.Sub(p.started))
	var remaining DeliveryEstimate
	if load.Evidence.HasService() {
		load.FirstReceiptDelay = max(0, load.FirstReceiptDelay-elapsed)
		if !p.firstReceipt.IsZero() {
			load.FirstReceiptDelay = 0
		}
		remaining = EstimateCompletion(load, p.remaining)
	} else {
		own := p.remainingCost(now)
		// Before first receipt the attempt approaches its predicted arrival.
		// That countdown cannot release work charged to later requests.
		if p.firstReceipt.IsZero() {
			own.work = max(0, own.work-max(0, elapsed-p.reserved.startup))
		}
		remaining = queuedEstimate(load, own)
	}
	progressAt := p.lastReceipt
	var unanswered time.Duration
	if progressAt.IsZero() {
		progressAt = p.started
		unanswered = max(0, min(elapsed, now.Sub(p.window.samples.lastReceipt)))
	}
	return DeliveryProgress{
		RemainingBytes: p.remaining, UnansweredFor: unanswered, Completed: p.completed || p.closed,
		Elapsed: elapsed, Silent: max(0, now.Sub(progressAt)),
		Remaining: remaining,
	}
}
